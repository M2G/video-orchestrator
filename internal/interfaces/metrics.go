package interfaces

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// statuts connus : on émet toujours les 4 séries (même à 0) pour que les graphes et alertes ne "disparaissent" pas
var jobStatuses = []string{"PENDING", "PROCESSING", "DONE", "FAILED"}

// JobCounter donne le nombre de jobs par statut (lu en base à chaque scrape).
type JobCounter interface {
	CountByStatus(ctx context.Context) (map[string]int64, error)
}

// Metrics regroupe les métriques Prometheus de l'API.
// Les méthodes JobCreated/JobCompleted sont sans effet sur un *Metrics nil.
type Metrics struct {
	registry      *prometheus.Registry
	requests      *prometheus.CounterVec
	duration      *prometheus.HistogramVec
	inFlight      prometheus.Gauge
	jobsCreated   prometheus.Counter
	jobsCompleted prometheus.Counter

	cleanerDeleted     prometheus.Counter
	cleanerWouldDelete prometheus.Counter
	cleanerErrors      prometheus.Counter
	cleanerBlocked     prometheus.Counter
	cleanerDryRun      prometheus.Gauge
}

func NewMetrics(counter JobCounter) *Metrics {
	reg := prometheus.NewRegistry()
	f := promauto.With(reg)

	m := &Metrics{registry: reg}
	m.initHTTP(f)
	m.initJobs(f)
	m.initCleaner(f)

	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	if counter != nil {
		reg.MustRegister(newJobsCollector(counter))
	}
	return m
}

func newCounter(f promauto.Factory, name, help string) prometheus.Counter {
	return f.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
}

func newGauge(f promauto.Factory, name, help string) prometheus.Gauge {
	return f.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
}

func (m *Metrics) initHTTP(f promauto.Factory) {
	m.requests = f.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "HTTP requests by method, route pattern and status code.",
	}, []string{"method", "route", "code"})
	m.duration = f.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds",
		Help: "HTTP request duration (uploads and downloads included).",
		// peu de buckets : uploads/téléchargements de plusieurs Go => durées longues
		Buckets: []float64{0.005, 0.025, 0.1, 0.5, 1, 5, 30, 120},
	}, []string{"method", "route"})
	m.inFlight = newGauge(f, "http_requests_in_flight", "HTTP requests currently being served.")
}

func (m *Metrics) initJobs(f promauto.Factory) {
	m.jobsCreated = newCounter(f, "video_jobs_created_total", "Jobs created by uploads.")
	m.jobsCompleted = newCounter(f, "video_jobs_completed_total", "Jobs marked DONE by the watcher.")
}

func (m *Metrics) initCleaner(f promauto.Factory) {
	m.cleanerDeleted = newCounter(f, "video_cleaner_deleted_total", "Old DONE jobs purged by the cleaner.")
	m.cleanerWouldDelete = newCounter(f, "video_cleaner_would_delete_total",
		"Jobs the cleaner would have purged (dry-run mode).")
	m.cleanerErrors = newCounter(f, "video_cleaner_errors_total", "Errors met by the cleaner.")
	m.cleanerBlocked = newCounter(f, "video_cleaner_blocked_total",
		"Cleaner runs aborted because too many jobs were eligible.")
	m.cleanerDryRun = newGauge(f, "video_cleaner_dry_run", "1 when the cleaner runs in dry-run mode.")
}

// PoolStater : *pgxpool.Pool.
type PoolStater interface {
	Stat() *pgxpool.Stat
}

// RegisterPool expose l'état du pool de connexions PostgreSQL.
func (m *Metrics) RegisterPool(p PoolStater) {
	m.registry.MustRegister(&poolCollector{
		pool:      p,
		acquired:  prometheus.NewDesc("db_pool_acquired_connections", "Connections currently in use.", nil, nil),
		idle:      prometheus.NewDesc("db_pool_idle_connections", "Idle connections.", nil, nil),
		max:       prometheus.NewDesc("db_pool_max_connections", "Maximum pool size.", nil, nil),
		emptyWait: prometheus.NewDesc("db_pool_empty_acquires_total", "Acquires that had to wait for a free connection (pool saturation).", nil, nil),
	})
}

func (m *Metrics) JobCreated() {
	if m != nil {
		m.jobsCreated.Inc()
	}
}

func (m *Metrics) JobCompleted() {
	if m != nil {
		m.jobsCompleted.Inc()
	}
}

func (m *Metrics) CleanerDeleted(n int) {
	if m != nil {
		m.cleanerDeleted.Add(float64(n))
	}
}

func (m *Metrics) CleanerWouldDelete(n int) {
	if m != nil {
		m.cleanerWouldDelete.Add(float64(n))
	}
}

func (m *Metrics) CleanerError() {
	if m != nil {
		m.cleanerErrors.Inc()
	}
}

func (m *Metrics) CleanerBlocked() {
	if m != nil {
		m.cleanerBlocked.Inc()
	}
}

func (m *Metrics) SetCleanerDryRun(dry bool) {
	if m == nil {
		return
	}
	v := 0.0
	if dry {
		v = 1
	}
	m.cleanerDryRun.Set(v)
}

// Handler sert /metrics. ContinueOnError : si la base ne répond pas, les autres métriques restent servies.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
	})
}

// Middleware mesure chaque requête. Le label "route" est le pattern du mux
// (ex. "GET /jobs/{id}"), jamais l'URL brute : cardinalité bornée.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// le mux renseigne r.Pattern sur la requête pendant next.ServeHTTP
		route, method := r.Pattern, r.Method
		if route == "" {
			// URL inconnue : méthode et route fixes, sinon un client pourrait créer des séries à volonté
			route, method = "unmatched", "other"
		}

		m.requests.WithLabelValues(method, route, strconv.Itoa(rec.status)).Inc()
		m.duration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
	})
}

// statusRecorder retient le code HTTP. ReadFrom et Unwrap conservent
// l'optimisation sendfile de http.ServeFile et l'accès à http.ResponseController.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.wrote = true
	if rf, ok := r.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(struct{ io.Writer }{r.ResponseWriter}, src)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// jobsCollector lit la base au moment du scrape (gauge "video_jobs" par statut).
type jobsCollector struct {
	counter JobCounter
	desc    *prometheus.Desc
}

func newJobsCollector(c JobCounter) *jobsCollector {
	return &jobsCollector{
		counter: c,
		desc:    prometheus.NewDesc("video_jobs", "Number of jobs by status.", []string{"status"}, nil),
	}
}

func (c *jobsCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *jobsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	counts, err := c.counter.CountByStatus(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.desc, err)
		return
	}
	for _, s := range jobStatuses {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(counts[s]), s)
	}
}

type poolCollector struct {
	pool                           PoolStater
	acquired, idle, max, emptyWait *prometheus.Desc
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.acquired
	ch <- c.idle
	ch <- c.max
	ch <- c.emptyWait
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(c.acquired, prometheus.GaugeValue, float64(s.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(s.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.max, prometheus.GaugeValue, float64(s.MaxConns()))
	ch <- prometheus.MustNewConstMetric(c.emptyWait, prometheus.CounterValue, float64(s.EmptyAcquireCount()))
}
