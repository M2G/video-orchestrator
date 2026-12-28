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

func (r *SQLCRepository) DeleteDoneOlderThan(ctx context.Context, days int) ([]int64, error) {
	ids, err := r.q.DeleteOldDoneJobs(ctx, int32(days))
	if err != nil {
		return nil, fmt.Errorf("delete old done jobs: %w", err)
	}
	return ids, nil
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
