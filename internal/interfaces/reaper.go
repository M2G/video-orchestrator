package interfaces

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
)

// StaleJobFailer marque FAILED les jobs restés PENDING trop longtemps.
type StaleJobFailer interface {
	ListStalePending(ctx context.Context, timeoutMinutes int) ([]int64, error)
	MarkPendingFailed(ctx context.Context, id int64) error
}

// Reaper évite qu'un job dont le traitement a planté reste PENDING pour toujours.
type Reaper struct {
	repo     StaleJobFailer
	timeout  time.Duration
	interval time.Duration
}

func NewReaper(repo StaleJobFailer, timeout, interval time.Duration) *Reaper {
	return &Reaper{repo: repo, timeout: timeout, interval: interval}
}

func (r *Reaper) Start(ctx context.Context, log *logrus.Logger) {
	log.WithField("timeout", r.timeout.String()).Info("reaper_started")

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("reaper_stopped")
			return
		case <-ticker.C:
			r.RunOnce(ctx, log)
		}
	}
}

// RunOnce renvoie le nombre de jobs passés en FAILED.
func (r *Reaper) RunOnce(ctx context.Context, log *logrus.Logger) int {
	// minutes arrondies au supérieur, minimum 1
	minutes := int((r.timeout + time.Minute - 1) / time.Minute)
	if minutes < 1 {
		minutes = 1
	}

	ids, err := r.repo.ListStalePending(ctx, minutes)
	if err != nil {
		log.WithError(err).Error("reaper_list_failed")
		return 0
	}

	failed := 0
	for _, id := range ids {
		if err := r.repo.MarkPendingFailed(ctx, id); err != nil {
			log.WithError(err).WithField("job_id", id).Error("reaper_mark_failed")
			continue
		}
		failed++
		log.WithField("job_id", id).Warn("job_timed_out")
	}
	return failed
}
