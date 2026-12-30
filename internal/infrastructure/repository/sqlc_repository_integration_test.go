package repository_test

import (
	"context"
	"os"
	"slices"
	"testing"

	"video-orchestrator/internal/infrastructure/db"
	"video-orchestrator/internal/infrastructure/repository"
)

func setupDB(t *testing.T) *repository.SQLCRepository {
	t.Helper()

	connString := os.Getenv("TEST_DATABASE_URL")
	if connString == "" {
		t.Skip("TEST_DATABASE_URL not set, skipping integration tests")
	}

	ctx := context.Background()
	pool, err := db.NewPool(ctx, connString, 0)
	if err != nil {
		t.Fatalf("failed to connect to database: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()
	})

	return repository.New(pool)
}

func TestCreateJob(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	job, err := repo.CreateJob(ctx, "test.mp4")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if job.ID == 0 {
		t.Error("expected non-zero job ID")
	}

	if job.Filename != "test.mp4" {
		t.Errorf("expected filename test.mp4, got %s", job.Filename)
	}
}

func TestExists_True(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	job, err := repo.CreateJob(ctx, "exists.mp4")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	exists, err := repo.Exists(ctx, job.ID)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if !exists {
		t.Error("expected job to exist")
	}
}

func TestExists_False(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	exists, err := repo.Exists(ctx, 999999)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if exists {
		t.Error("expected job to not exist")
	}
}

func TestMarkDone(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	job, err := repo.CreateJob(ctx, "done.mp4")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if err := repo.MarkDone(ctx, job.ID); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	details, err := repo.GetJobByID(ctx, job.ID)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if details.Status != "DONE" {
		t.Errorf("expected status DONE, got %s", details.Status)
	}
}

func TestGetJobByID_NotFound(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	_, err := repo.GetJobByID(ctx, 999999)
	if err == nil {
		t.Error("expected error for non-existent job")
	}
}

func TestOldDone_ListCountDelete(t *testing.T) {
	repo := setupDB(t)
	ctx := context.Background()

	done, err := repo.CreateJob(ctx, "done.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkDone(ctx, done.ID); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.CreateJob(ctx, "pending.mp4")
	if err != nil {
		t.Fatal(err)
	}

	// Un job terminé à l'instant n'est pas éligible avec 7 jours de rétention.
	ids, err := repo.ListOldDone(ctx, 168, 100)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ids, done.ID) {
		t.Error("a job done just now must not be listed with a 168h retention")
	}

	// Avec 0 h, il l'est ; le job PENDING jamais.
	ids, err = repo.ListOldDone(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ids, done.ID) {
		t.Error("expected the done job to be listed with a 0h retention")
	}
	if slices.Contains(ids, pending.ID) {
		t.Error("a pending job must never be listed")
	}

	n, err := repo.CountOldDone(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Errorf("expected at least 1 old done job, got %d", n)
	}

	// DeleteDoneJob refuse un job non DONE.
	deleted, err := repo.DeleteDoneJob(ctx, pending.ID)
	if err != nil || deleted {
		t.Errorf("pending job must not be deleted (deleted=%v, err=%v)", deleted, err)
	}
	exists, err := repo.Exists(ctx, pending.ID)
	if err != nil || !exists {
		t.Errorf("pending job must still exist (exists=%v, err=%v)", exists, err)
	}

	deleted, err = repo.DeleteDoneJob(ctx, done.ID)
	if err != nil || !deleted {
		t.Errorf("done job must be deleted (deleted=%v, err=%v)", deleted, err)
	}
}
