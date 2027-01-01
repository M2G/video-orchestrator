package interfaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"video-orchestrator/internal/domain"

	"github.com/sirupsen/logrus"
)

const (
	// MinRetention : une rétention plus courte est refusée au démarrage (faute de frappe dans le .env, etc.)
	MinRetention = time.Hour

	// le garde-fou sur la proportion de jobs ne s'applique qu'à partir de ce nombre de jobs
	minJobsForGuard = 20

	cleanupLockKey = "lock:cleanup"
	trashDirName   = ".trash"
)

// entrées valides de la corbeille des flux : "<id>-<horodatage en ns>" (répertoire)
var trashEntry = regexp.MustCompile(`^\d+-\d+$`)

// entrées valides de la corbeille des uploads : "<id>-<horodatage en ns>.mp4.del" (fichier).
// L'extension .del évite qu'un MP4 mis à la corbeille soit repris par video_segmenter.
var uploadTrashEntry = regexp.MustCompile(`^\d+-\d+\.mp4\.del$`)

// JobPurger : accès base du cleaner. Ne supprime que des jobs DONE.
type JobPurger interface {
	ListOldDone(ctx context.Context, retentionHours, limit int) ([]int64, error)
	CountOldDone(ctx context.Context, retentionHours int) (int64, error)
	CountByStatus(ctx context.Context) (map[string]int64, error)
	DeleteDoneJob(ctx context.Context, id int64) (bool, error)
}

type CleanerConfig struct {
	StreamsDir string
	UploadDir  string // optionnel : si renseigné, le MP4 d'origine {id}.mp4 est aussi mis à la corbeille
	Interval   time.Duration
	Retention  time.Duration // âge minimum d'un job DONE avant purge (>= MinRetention)
	DryRun     bool          // true : log et métrique seulement, rien n'est supprimé
	MaxPerRun  int           // plafond de jobs traités par passage
	MaxRatio   float64       // arrêt si plus de cette part des jobs est éligible (0 < x <= 1)
	TrashTTL   time.Duration // durée de conservation dans la corbeille avant suppression définitive
}

// Cleaner purge les anciens jobs DONE : répertoire HLS (et MP4 d'origine) déplacés dans une corbeille,
// puis ligne supprimée en base. Un verrou (Redis) évite que deux instances purgent en même temps.
type Cleaner struct {
	repo    JobPurger
	locker  domain.Locker
	cfg     CleanerConfig
	metrics *Metrics
	now     func() time.Time
}

func NewCleaner(repo JobPurger, locker domain.Locker, cfg CleanerConfig) (*Cleaner, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Cleaner{repo: repo, locker: locker, cfg: cfg, now: time.Now}, nil
}

// validate refuse les réglages dangereux ou absurdes, avant toute suppression.
func (cfg CleanerConfig) validate() error {
	checks := []struct {
		invalid bool
		msg     string
	}{
		{cfg.StreamsDir == "", "cleaner: streams dir is required"},
		{cfg.Interval <= 0, "cleaner: interval must be positive"},
		{cfg.Retention < MinRetention,
			fmt.Sprintf("cleaner: retention %s is below the minimum %s", cfg.Retention, MinRetention)},
		{cfg.MaxPerRun <= 0, "cleaner: max per run must be positive"},
		{cfg.MaxRatio <= 0 || cfg.MaxRatio > 1, "cleaner: max ratio must be in ]0, 1]"},
		{cfg.TrashTTL <= 0, "cleaner: trash ttl must be positive"},
	}
	for _, check := range checks {
		if check.invalid {
			return errors.New(check.msg)
		}
	}
	return nil
}

// SetMetrics doit être appelé avant Start.
func (c *Cleaner) SetMetrics(m *Metrics) { c.metrics = m }

func (c *Cleaner) Start(ctx context.Context, log *logrus.Logger) {
	log.WithFields(logrus.Fields{
		"dry_run":   c.cfg.DryRun,
		"retention": c.cfg.Retention.String(),
		"max":       c.cfg.MaxPerRun,
	}).Info("cleaner_started")
	c.metrics.SetCleanerDryRun(c.cfg.DryRun)

	// un premier passage tout de suite : en mode simulation, le résultat est visible dans les logs sans attendre
	c.RunOnce(ctx, log)

	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("cleaner_stopped")
			return
		case <-ticker.C:
			c.RunOnce(ctx, log)
		}
	}
}

// RunOnce effectue un passage complet (verrou, garde-fous, purge).
func (c *Cleaner) RunOnce(ctx context.Context, log *logrus.Logger) {
	release, ok := c.acquireLock(ctx, log)
	if !ok {
		return
	}
	defer release()

	hours := int(c.cfg.Retention / time.Hour)

	eligible, total, err := c.countJobs(ctx, hours)
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_count_failed")
		return
	}
	if c.blockedByGuard(log, eligible, total) {
		return
	}

	ids, err := c.repo.ListOldDone(ctx, hours, c.cfg.MaxPerRun)
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_list_failed")
		return
	}

	if c.cfg.DryRun {
		c.metrics.CleanerWouldDelete(len(ids))
		log.WithFields(logrus.Fields{"would_delete": len(ids), "eligible": eligible, "job_ids": ids}).
			Info("cleanup_dry_run")
		return
	}
	c.purgeAll(ctx, log, ids, eligible)
}

// acquireLock prend le verrou distribué. ok=false : ne rien faire (autre instance, ou Redis en panne).
func (c *Cleaner) acquireLock(ctx context.Context, log *logrus.Logger) (release func(), ok bool) {
	unlock, err := c.locker.Acquire(ctx, cleanupLockKey, 5*time.Minute)
	if errors.Is(err, domain.ErrLockNotAcquired) {
		log.Debug("cleanup_skipped_lock_held")
		return nil, false
	}
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_lock_failed")
		return nil, false
	}
	return func() {
		if err := unlock(context.WithoutCancel(ctx)); err != nil {
			log.WithError(err).Warn("cleanup_unlock_failed")
		}
	}, true
}

// countJobs retourne le nombre de jobs éligibles et le nombre total de jobs.
func (c *Cleaner) countJobs(ctx context.Context, hours int) (eligible, total int64, err error) {
	eligible, err = c.repo.CountOldDone(ctx, hours)
	if err != nil {
		return 0, 0, err
	}
	counts, err := c.repo.CountByStatus(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, n := range counts {
		total += n
	}
	return eligible, total, nil
}

// blockedByGuard : une règle mal réglée viserait une grande partie des jobs d'un coup.
func (c *Cleaner) blockedByGuard(log *logrus.Logger, eligible, total int64) bool {
	if total < minJobsForGuard || float64(eligible) <= c.cfg.MaxRatio*float64(total) {
		return false
	}
	c.metrics.CleanerBlocked()
	log.WithFields(logrus.Fields{"eligible": eligible, "total": total, "max_ratio": c.cfg.MaxRatio}).
		Error("cleanup_blocked_too_many_jobs")
	return true
}

// purgeAll vide la corbeille périmée puis purge les jobs, en s'arrêtant si le contexte est annulé.
func (c *Cleaner) purgeAll(ctx context.Context, log *logrus.Logger, ids []int64, eligible int64) {
	c.purgeTrash(log)

	deleted := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if c.purgeJob(ctx, log, id) {
			deleted++
		}
	}

	c.metrics.CleanerDeleted(deleted)
	log.WithFields(logrus.Fields{"deleted": deleted, "eligible": eligible}).Info("cleanup_done")
}

// purgeJob : fichiers d'abord (déplacés dans la corbeille), ligne en base ensuite.
// Si le processus s'arrête entre les deux, le job reste DONE et sera repris au passage suivant.
func (c *Cleaner) purgeJob(ctx context.Context, log *logrus.Logger, id int64) bool {
	if id <= 0 {
		return false
	}
	entry := log.WithField("job_id", id)

	if err := c.moveToTrash(id); err != nil {
		c.metrics.CleanerError()
		entry.WithError(err).Error("cleanup_trash_failed")
		return false
	}
	if err := c.moveUploadToTrash(id); err != nil {
		c.metrics.CleanerError()
		entry.WithError(err).Error("cleanup_upload_trash_failed")
		return false
	}

	deleted, err := c.repo.DeleteDoneJob(ctx, id)
	if err != nil {
		c.metrics.CleanerError()
		entry.WithError(err).Error("cleanup_db_failed")
		return false
	}
	return deleted
}

func (c *Cleaner) moveToTrash(id int64) error {
	src := filepath.Join(c.cfg.StreamsDir, strconv.FormatInt(id, 10))

	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil // rien à déplacer
	}
	if err != nil {
		return err
	}
	// ni lien symbolique, ni fichier : on ne touche qu'à un vrai répertoire
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a regular directory", src)
	}

	trash := filepath.Join(c.cfg.StreamsDir, trashDirName)
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(trash, fmt.Sprintf("%d-%d", id, c.now().UnixNano()))
	return os.Rename(src, dst) // même système de fichiers : instantané et atomique
}

// uploadSubdirs : où peut se trouver le MP4 d'origine. video_segmenter le range dans "done"
// une fois traité ; "" désigne la racine du dossier d'upload.
var uploadSubdirs = []string{"", "done"}

// moveUploadToTrash met le MP4 d'origine du job dans uploads/.trash/{id}-{ns}.mp4.del.
// Absent (déjà supprimé) : rien à faire.
func (c *Cleaner) moveUploadToTrash(id int64) error {
	if c.cfg.UploadDir == "" {
		return nil
	}
	for i, sub := range uploadSubdirs {
		src := filepath.Join(c.cfg.UploadDir, sub, fmt.Sprintf("%d.mp4", id))
		// "+ i" : deux originaux du même job ne doivent pas écraser le même nom
		name := fmt.Sprintf("%d-%d.mp4.del", id, c.now().UnixNano()+int64(i))
		if err := moveRegularFile(src, filepath.Join(c.cfg.UploadDir, trashDirName), name); err != nil {
			return err
		}
	}
	return nil
}

// moveRegularFile déplace src vers trashDir/name. Absent : rien à faire.
// Refuse les liens symboliques et les répertoires : on ne touche qu'à un vrai fichier.
func moveRegularFile(src, trashDir, name string) error {
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return err
	}
	return os.Rename(src, filepath.Join(trashDir, name))
}

// purgeTrash supprime définitivement les entrées plus vieilles que TrashTTL (flux et uploads).
func (c *Cleaner) purgeTrash(log *logrus.Logger) {
	c.purgeTrashDir(log, filepath.Join(c.cfg.StreamsDir, trashDirName), true, trashEntry)
	if c.cfg.UploadDir != "" {
		c.purgeTrashDir(log, filepath.Join(c.cfg.UploadDir, trashDirName), false, uploadTrashEntry)
	}
}

// purgeTrashDir : wantDir indique si les entrées sont des répertoires (flux) ou des fichiers (uploads).
func (c *Cleaner) purgeTrashDir(log *logrus.Logger, trash string, wantDir bool, valid *regexp.Regexp) {
	entries, err := os.ReadDir(trash)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.WithError(err).Warn("cleanup_trash_read_failed")
		}
		return
	}

	for _, e := range entries {
		if !c.isExpiredTrashEntry(e, wantDir, valid) {
			continue
		}
		path := filepath.Join(trash, e.Name())
		if err := os.RemoveAll(path); err != nil {
			c.metrics.CleanerError()
			log.WithError(err).WithField("path", path).Warn("cleanup_trash_remove_failed")
		}
	}
}

// isExpiredTrashEntry : entrée valide (nom attendu, bon type, pas un lien) plus vieille que TrashTTL.
func (c *Cleaner) isExpiredTrashEntry(e os.DirEntry, wantDir bool, valid *regexp.Regexp) bool {
	if e.Type()&os.ModeSymlink != 0 || !valid.MatchString(e.Name()) || wantDir != e.IsDir() {
		return false
	}
	_, ts, _ := strings.Cut(strings.TrimSuffix(e.Name(), ".mp4.del"), "-")
	nanos, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	return c.now().Sub(time.Unix(0, nanos)) >= c.cfg.TrashTTL
}
