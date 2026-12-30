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
	switch {
	case cfg.StreamsDir == "":
		return nil, errors.New("cleaner: streams dir is required")
	case cfg.Interval <= 0:
		return nil, errors.New("cleaner: interval must be positive")
	case cfg.Retention < MinRetention:
		return nil, fmt.Errorf("cleaner: retention %s is below the minimum %s", cfg.Retention, MinRetention)
	case cfg.MaxPerRun <= 0:
		return nil, errors.New("cleaner: max per run must be positive")
	case cfg.MaxRatio <= 0 || cfg.MaxRatio > 1:
		return nil, errors.New("cleaner: max ratio must be in ]0, 1]")
	case cfg.TrashTTL <= 0:
		return nil, errors.New("cleaner: trash ttl must be positive")
	}
	return &Cleaner{repo: repo, locker: locker, cfg: cfg, now: time.Now}, nil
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
	release, err := c.locker.Acquire(ctx, cleanupLockKey, 5*time.Minute)
	if errors.Is(err, domain.ErrLockNotAcquired) {
		log.Debug("cleanup_skipped_lock_held")
		return
	}
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_lock_failed")
		return
	}
	defer func() {
		if err := release(context.WithoutCancel(ctx)); err != nil {
			log.WithError(err).Warn("cleanup_unlock_failed")
		}
	}()

	hours := int(c.cfg.Retention / time.Hour)

	eligible, err := c.repo.CountOldDone(ctx, hours)
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_count_failed")
		return
	}
	counts, err := c.repo.CountByStatus(ctx)
	if err != nil {
		c.metrics.CleanerError()
		log.WithError(err).Error("cleanup_count_failed")
		return
	}
	var total int64
	for _, n := range counts {
		total += n
	}

	// garde-fou : une règle mal réglée viserait une grande partie des jobs d'un coup
	if total >= minJobsForGuard && float64(eligible) > c.cfg.MaxRatio*float64(total) {
		c.metrics.CleanerBlocked()
		log.WithFields(logrus.Fields{"eligible": eligible, "total": total, "max_ratio": c.cfg.MaxRatio}).
			Error("cleanup_blocked_too_many_jobs")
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

// moveUploadToTrash met le MP4 d'origine (uploads/{id}.mp4) dans uploads/.trash/{id}-{ns}.mp4.del.
// Absent (déjà supprimé par video_segmenter, par exemple) : rien à faire.
func (c *Cleaner) moveUploadToTrash(id int64) error {
	if c.cfg.UploadDir == "" {
		return nil
	}
	src := filepath.Join(c.cfg.UploadDir, fmt.Sprintf("%d.mp4", id))

	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// ni lien symbolique, ni répertoire : on ne touche qu'à un vrai fichier
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}

	trash := filepath.Join(c.cfg.UploadDir, trashDirName)
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(trash, fmt.Sprintf("%d-%d.mp4.del", id, c.now().UnixNano()))
	return os.Rename(src, dst)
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
		if e.Type()&os.ModeSymlink != 0 || !valid.MatchString(e.Name()) {
			continue
		}
		if wantDir != e.IsDir() {
			continue
		}
		_, ts, _ := strings.Cut(strings.TrimSuffix(e.Name(), ".mp4.del"), "-")
		nanos, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			continue
		}
		if c.now().Sub(time.Unix(0, nanos)) < c.cfg.TrashTTL {
			continue
		}
		path := filepath.Join(trash, e.Name())
		if err := os.RemoveAll(path); err != nil {
			c.metrics.CleanerError()
			log.WithError(err).WithField("path", path).Warn("cleanup_trash_remove_failed")
		}
	}
}
