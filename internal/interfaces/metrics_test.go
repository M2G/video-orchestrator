package interfaces_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"video-orchestrator/internal/interfaces"
)

type fakeCounter struct {
	counts map[string]int64
	err    error
}

func (f fakeCounter) CountByStatus(context.Context) (map[string]int64, error) {
	return f.counts, f.err
}

func scrape(t *testing.T, m *interfaces.Metrics) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Code, rec.Body.String()
}

func TestMetrics_RouteLabelIsPatternNotURL(t *testing.T) {
	m := interfaces.NewMetrics(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {})

	h := m.Middleware(mux)
	for _, path := range []string{"/jobs/1", "/jobs/2", "/nope"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	_, body := scrape(t, m)
	for _, want := range []string{
		`http_requests_total{code="200",method="GET",route="GET /jobs/{id}"} 2`,
		`http_requests_total{code="404",method="other",route="unmatched"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/jobs/1") {
		t.Error("raw URL must not appear as a label")
	}
}

func TestMetrics_JobsGaugeHasAllStatuses(t *testing.T) {
	m := interfaces.NewMetrics(fakeCounter{counts: map[string]int64{"DONE": 3}})

	_, body := scrape(t, m)
	for _, want := range []string{`video_jobs{status="DONE"} 3`, `video_jobs{status="FAILED"} 0`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestMetrics_DBErrorKeepsOtherMetrics(t *testing.T) {
	m := interfaces.NewMetrics(fakeCounter{err: errors.New("db down")})

	code, body := scrape(t, m)
	if code != http.StatusOK || !strings.Contains(body, "go_goroutines") {
		t.Errorf("expected 200 with go metrics, got %d", code)
	}
}

func TestMetrics_JobCounters_NilSafe(t *testing.T) {
	var nilMetrics *interfaces.Metrics
	nilMetrics.JobCreated() // ne doit pas paniquer
	nilMetrics.JobCompleted()

	m := interfaces.NewMetrics(nil)
	m.JobCreated()
	_, body := scrape(t, m)
	if !strings.Contains(body, "video_jobs_created_total 1") {
		t.Errorf("created counter not incremented:\n%s", body)
	}
}

func TestMetrics_CleanerMetrics(t *testing.T) {
	var nilMetrics *interfaces.Metrics
	nilMetrics.CleanerDeleted(1) // ne doit pas paniquer
	nilMetrics.CleanerWouldDelete(1)
	nilMetrics.CleanerError()
	nilMetrics.CleanerBlocked()
	nilMetrics.SetCleanerDryRun(true)

	m := interfaces.NewMetrics(nil)
	m.SetCleanerDryRun(true)
	m.CleanerWouldDelete(3)
	m.CleanerDeleted(2)
	m.CleanerBlocked()

	_, body := scrape(t, m)
	for _, want := range []string{
		"video_cleaner_dry_run 1",
		"video_cleaner_would_delete_total 3",
		"video_cleaner_deleted_total 2",
		"video_cleaner_blocked_total 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in metrics:\n%s", want, body)
		}
	}
}
