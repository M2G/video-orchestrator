package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	"video-orchestrator/internal/domain"
	"video-orchestrator/internal/infrastructure/lock"
	"video-orchestrator/internal/infrastructure/logger"
	"video-orchestrator/internal/infrastructure/repository"
	"video-orchestrator/internal/interfaces"

	"video-orchestrator/internal/infrastructure/db"

	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

func main() {
	log := logger.New(logLevel())

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	connString := requireEnv("DATABASE_URL", log)
	uploadDir := requireEnv("UPLOAD_DIR", log)
	streamsDir := requireEnv("STREAMS_DIR", log)

	if err := os.MkdirAll(uploadDir, 0755); err != nil {
		log.WithError(err).Fatal("cannot create upload dir")
	}

	pool, err := db.NewPool(ctx, connString, int32(envInt("DB_MAX_CONNS", 10, log)))
	if err != nil {
		log.WithError(err).Fatal("database init failed")
	}
	defer pool.Close()

	repo := repository.New(pool)
	metrics := interfaces.NewMetrics(repo)
	metrics.RegisterPool(pool)

	app := &app{log: log, repo: repo, metrics: metrics, streamsDir: streamsDir, uploadDir: uploadDir}
	app.startBackgroundJobs(ctx)

	httpServer := interfaces.NewHTTPServer(repo, uploadDir, streamsDir, log)
	httpServer.SetMetrics(metrics)
	configureHTTP(httpServer, log)

	metricsServer := startMetricsServer(log, metrics)
	go shutdownOnDone(ctx, log, httpServer, metricsServer)

	log.Info("video_orchestrator_started")
	if err := httpServer.Start(getEnv("HTTP_ADDR", ":8181")); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.WithError(err).Fatal("http_server_error")
	}
}

// app regroupe ce que partagent les tâches de fond.
type app struct {
	log        *logrus.Logger
	repo       *repository.SQLCRepository
	metrics    *interfaces.Metrics
	streamsDir string
	uploadDir  string
}

// startBackgroundJobs lance le reaper, le watcher et (si activé) le cleaner.
func (a *app) startBackgroundJobs(ctx context.Context) {
	reaper := interfaces.NewReaper(a.repo, envDuration("PENDING_TIMEOUT", time.Hour, a.log), time.Minute)
	go reaper.Start(ctx, a.log)

	watcher := interfaces.NewWatcher(a.streamsDir, a.repo)
	watcher.SetMetrics(a.metrics)
	go watcher.Start(ctx, a.log)

	if !envBool("CLEANER_ENABLED", true, a.log) {
		return
	}
	cleaner := newCleaner(ctx, a.log, a.repo, cleanerConfigFromEnv(a.streamsDir, a.uploadDir, a.log))
	cleaner.SetMetrics(a.metrics)
	go cleaner.Start(ctx, a.log)
}

// configureHTTP applique les réglages optionnels de l'environnement au serveur HTTP.
func configureHTTP(httpServer *interfaces.HTTPServer, log *logrus.Logger) {
	httpServer.SetMaxConcurrentUploads(envInt("MAX_CONCURRENT_UPLOADS", 4, log))

	// API_KEY non vide : l'en-tête X-API-Key devient obligatoire sur /jobs/* (les flux HLS restent publics)
	if key := os.Getenv("API_KEY"); key != "" {
		httpServer.SetAPIKey(key)
		log.Info("api_key_enabled")
	}

	if v := os.Getenv("MAX_UPLOAD_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			log.WithField("value", v).Fatal("invalid MAX_UPLOAD_BYTES")
		}
		httpServer.SetMaxUploadBytes(n)
	}
}

// startMetricsServer expose /metrics sur un port à part, non publié dans le compose :
// pas exposé avec l'API.
func startMetricsServer(log *logrus.Logger, metrics *interfaces.Metrics) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	server := &http.Server{
		Addr:              getEnv("METRICS_ADDR", ":9091"),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.WithError(err).Error("metrics_server_error")
		}
	}()
	return server
}

// shutdownOnDone arrête proprement les deux serveurs quand ctx est annulé.
func shutdownOnDone(ctx context.Context, log *logrus.Logger, httpServer *interfaces.HTTPServer, metricsServer *http.Server) {
	<-ctx.Done()
	log.Info("shutting_down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Stop(shutdownCtx); err != nil {
		log.WithError(err).Error("http_shutdown_error")
	}
	if err := metricsServer.Shutdown(shutdownCtx); err != nil {
		log.WithError(err).Error("metrics_shutdown_error")
	}
	log.Info("shutdown_complete")
}

// cleanerConfigFromEnv lit les réglages du cleaner. Par défaut en mode simulation (CLEANER_DRY_RUN=true) :
// il faut passer explicitement CLEANER_DRY_RUN=false pour que quelque chose soit supprimé.
func cleanerConfigFromEnv(streamsDir, uploadDir string, log *logrus.Logger) interfaces.CleanerConfig {
	return interfaces.CleanerConfig{
		StreamsDir: streamsDir,
		UploadDir:  uploadDir,
		Interval:   envDuration("CLEANER_INTERVAL", time.Hour, log),
		Retention:  envDuration("CLEANER_RETENTION", 7*24*time.Hour, log),
		DryRun:     envBool("CLEANER_DRY_RUN", true, log),
		MaxPerRun:  envInt("CLEANER_MAX_PER_RUN", 50, log),
		MaxRatio:   envFloat("CLEANER_MAX_RATIO", 0.5, log),
		TrashTTL:   envDuration("CLEANER_TRASH_TTL", 24*time.Hour, log),
	}
}

func newCleaner(ctx context.Context, log *logrus.Logger, repo interfaces.JobPurger, cfg interfaces.CleanerConfig) *interfaces.Cleaner {
	cleaner, err := interfaces.NewCleaner(repo, newLocker(ctx, log), cfg)
	if err != nil {
		log.WithError(err).Fatal("invalid cleaner config")
	}
	return cleaner
}

// newLocker : Redis si REDIS_ADDR est défini (plusieurs instances possibles), sinon verrou en mémoire (instance unique).
func newLocker(ctx context.Context, log *logrus.Logger) domain.Locker {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		log.Info("cleaner_lock_local")
		return lock.NewLocalLocker()
	}

	rdb := redis.NewClient(&redis.Options{Addr: addr})
	go func() {
		<-ctx.Done()
		_ = rdb.Close()
	}()

	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		// pas fatal : sans verrou le cleaner ne supprime rien (échec fermé), et réessaie à chaque passage
		log.WithError(err).WithField("addr", addr).Warn("redis_unreachable")
	}

	log.WithField("addr", addr).Info("cleaner_lock_redis")
	return lock.NewRedisLocker(rdb)
}

func requireEnv(key string, log *logrus.Logger) string {
	val := os.Getenv(key)
	if val == "" {
		log.WithField("key", key).Fatal("missing required env var")
	}
	return val
}

func envInt(key string, fallback int, log *logrus.Logger) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		log.WithField("key", key).WithField("value", v).Fatal("invalid integer env var")
	}
	return n
}

func envDuration(key string, fallback time.Duration, log *logrus.Logger) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.WithField("key", key).WithField("value", v).Fatal("invalid duration env var")
	}
	return d
}

func envBool(key string, fallback bool, log *logrus.Logger) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		log.WithField("key", key).WithField("value", v).Fatal("invalid boolean env var")
	}
	return b
}

func envFloat(key string, fallback float64, log *logrus.Logger) float64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		log.WithField("key", key).WithField("value", v).Fatal("invalid number env var")
	}
	return f
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

func logLevel() logrus.Level {
	level, err := logrus.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return logrus.InfoLevel
	}
	return level
}
