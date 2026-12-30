package repository

import (
	"context"
	"errors"
	"fmt"

	"video-orchestrator/db"
	"video-orchestrator/internal/domain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SQLCRepository struct {
	q *db.Queries
}

func New(pool *pgxpool.Pool) *SQLCRepository {
	return &SQLCRepository{
		q: db.New(pool),
	}
}

func (r *SQLCRepository) CreateJob(ctx context.Context, filename string) (domain.VideoJob, error) {
	row, err := r.q.CreateJob(ctx, filename)
	if err != nil {
		return domain.VideoJob{}, fmt.Errorf("create job: %w", err)
	}

	return domain.VideoJob{
		ID:       row.ID,
		Filename: row.Filename,
	}, nil
}

func (r *SQLCRepository) MarkDone(ctx context.Context, id int64) error {
	return r.q.MarkDone(ctx, id)
}

func (r *SQLCRepository) Exists(ctx context.Context, id int64) (bool, error) {
	exists, err := r.q.JobExists(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return exists, nil
}

func (r *SQLCRepository) GetJobByID(ctx context.Context, id int64) (domain.VideoJobDetails, error) {
	row, err := r.q.GetJobByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.VideoJobDetails{}, fmt.Errorf("%w: %d", domain.ErrJobNotFound, id)
		}
		return domain.VideoJobDetails{}, err
	}

	return domain.VideoJobDetails{
		VideoJob: domain.VideoJob{
			ID:       row.ID,
			Filename: row.Filename,
		},
		Status: domain.JobStatus(row.Status),
	}, nil
}

func (r *SQLCRepository) ListOldDone(ctx context.Context, retentionHours, limit int) ([]int64, error) {
	ids, err := r.q.ListOldDone(ctx, db.ListOldDoneParams{
		RetentionHours: int32(retentionHours),
		MaxRows:        int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list old done jobs: %w", err)
	}
	return ids, nil
}

func (r *SQLCRepository) CountOldDone(ctx context.Context, retentionHours int) (int64, error) {
	n, err := r.q.CountOldDone(ctx, int32(retentionHours))
	if err != nil {
		return 0, fmt.Errorf("count old done jobs: %w", err)
	}
	return n, nil
}

// DeleteDoneJob ne supprime qu'un job DONE ; renvoie false si rien n'a été supprimé.
func (r *SQLCRepository) DeleteDoneJob(ctx context.Context, id int64) (bool, error) {
	n, err := r.q.DeleteDoneJob(ctx, id)
	if err != nil {
		return false, fmt.Errorf("delete done job %d: %w", id, err)
	}
	return n > 0, nil
}

func (r *SQLCRepository) CountByStatus(ctx context.Context) (map[string]int64, error) {
	rows, err := r.q.CountByStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("count jobs by status: %w", err)
	}

	counts := make(map[string]int64, len(rows))
	for _, row := range rows {
		counts[row.Status] = row.Count
	}
	return counts, nil
}

func (r *SQLCRepository) ListStalePending(ctx context.Context, timeoutMinutes int) ([]int64, error) {
	ids, err := r.q.ListStalePending(ctx, int32(timeoutMinutes))
	if err != nil {
		return nil, fmt.Errorf("list stale pending jobs: %w", err)
	}
	return ids, nil
}

func (r *SQLCRepository) MarkPendingFailed(ctx context.Context, id int64) error {
	return r.q.MarkPendingFailed(ctx, id)
}
