package interfaces

import (
	"context"
	"path/filepath"
	"strconv"
	"time"

	"video-orchestrator/internal/domain"

	"github.com/sirupsen/logrus"
)

const watcherInterval = 2 * time.Second

type Watcher struct {
	streamsDir string
	repo       domain.Repository
	metrics    *Metrics
}

func NewWatcher(streamsDir string, repo domain.Repository) *Watcher {
	return &Watcher{
		streamsDir: streamsDir,
		repo:       repo,
	}
}

// SetMetrics doit être appelé avant Start.
func (w *Watcher) SetMetrics(m *Metrics) { w.metrics = m }

// Start scanne streamsDir toutes les 2 s. Un seul goroutine, traitement séquentiel :
// un fichier .m3u8 = un UPDATE en base, ce n'est pas un travail qui justifie du parallélisme.
func (w *Watcher) Start(ctx context.Context, log *logrus.Logger) {
	log.Info("watcher_started")

	seen := make(map[string]struct{})
	ticker := time.NewTicker(watcherInterval)
	defer ticker.Stop()

	for {
		w.scan(ctx, log, seen)

		select {
		case <-ctx.Done():
			log.Info("watcher_stopped")
			return
		case <-ticker.C:
		}
	}
}

func (w *Watcher) scan(ctx context.Context, log *logrus.Logger, seen map[string]struct{}) {
	matches, err := filepath.Glob(filepath.Join(w.streamsDir, "*", "*.m3u8"))
	if err != nil {
		log.WithError(err).Error("glob_failed")
		return
	}

	current := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		current[match] = struct{}{}
		if _, already := seen[match]; already {
			continue
		}
		seen[match] = struct{}{}

		if !w.completePlaylist(ctx, log, match) {
			delete(seen, match) // retry au prochain tick
		}
	}
	forgetMissing(seen, current)
}

// completePlaylist marque DONE le job d'une playlist. Retourne false si l'opération
// doit être retentée (erreur de base) ; true si elle est traitée ou sans suite possible.
func (w *Watcher) completePlaylist(ctx context.Context, log *logrus.Logger, playlist string) bool {
	dir := filepath.Dir(playlist)
	id, err := strconv.ParseInt(filepath.Base(dir), 10, 64)
	if err != nil {
		log.WithField("dir", dir).Warn("invalid_video_id")
		return true
	}

	exists, err := w.repo.Exists(ctx, id)
	if err != nil {
		log.WithError(err).WithField("job_id", id).Error("exists_check_failed")
		return false
	}
	if !exists {
		log.WithField("job_id", id).Warn("job_not_found")
		return true
	}

	if err := w.repo.MarkDone(ctx, id); err != nil {
		log.WithError(err).WithField("job_id", id).Error("mark_done_failed")
		return false
	}

	w.metrics.JobCompleted()
	log.WithField("job_id", id).Info("job_complete")
	return true
}

// forgetMissing oublie les fichiers disparus (nettoyage des anciens jobs) :
// la map ne grossit pas indéfiniment.
func forgetMissing(seen, current map[string]struct{}) {
	for path := range seen {
		if _, ok := current[path]; !ok {
			delete(seen, path)
		}
	}
}
