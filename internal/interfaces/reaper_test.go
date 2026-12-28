package interfaces_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"video-orchestrator/internal/interfaces"
)

type fakeFailer struct {
	ids     []int64
	listErr error
	failErr map[int64]error
	failed  []int64
	minutes int
}

func (f *fakeFailer) ListStalePending(_ context.Context, minutes int) ([]int64, error) {
	f.minutes = minutes
	return f.ids, f.listErr
}

func (f *fakeFailer) MarkPendingFailed(_ context.Context, id int64) error {
	if err := f.failErr[id]; err != nil {
		return err
	}
	f.failed = append(f.failed, id)
	return nil
}

func TestReaper_FailsStaleJobs(t *testing.T) {
	f := &fakeFailer{ids: []int64{1, 2}}
	r := interfaces.NewReaper(f, 90*time.Second, time.Minute)

	if got := r.RunOnce(context.Background(), noopLogger()); got != 2 {
		t.Errorf("expected 2 failed, got %d", got)
	}
	if f.minutes != 2 {
		t.Errorf("90s must round up to 2 minutes, got %d", f.minutes)
	}
}

func TestReaper_OneFailureDoesNotStopOthers(t *testing.T) {
	f := &fakeFailer{ids: []int64{1, 2, 3}, failErr: map[int64]error{2: errors.New("boom")}}
	r := interfaces.NewReaper(f, time.Hour, time.Minute)

	if got := r.RunOnce(context.Background(), noopLogger()); got != 2 {
		t.Errorf("expected 2 failed, got %d", got)
	}
}

func TestReaper_ListErrorReturnsZero(t *testing.T) {
	f := &fakeFailer{listErr: errors.New("db down")}
	r := interfaces.NewReaper(f, time.Hour, time.Minute)

	if got := r.RunOnce(context.Background(), noopLogger()); got != 0 {
		t.Errorf("expected 0, got %d", got)
	}
}
