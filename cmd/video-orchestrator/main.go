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
	addr := getEnv("HTTP_ADDR", ":8181")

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

	reaper := interfaces.NewReaper(repo, envDuration("PENDING_TIMEOUT", time.Hour, log), time.Minute)
	go reaper.Start(ctx, log)

	watcher := interfaces.NewWatcher(streamsDir, repo)
	watcher.SetMetrics(metrics)
	go watcher.Start(ctx, log)

	if envBool("CLEANER_ENABLED", true, log) {
		startCleaner(ctx, log, repo, metrics, streamsDir, uploadDir)
	}

	httpServer := interfaces.NewHTTPServer(repo, uploadDir, streamsDir, log)
	httpServer.SetMetrics(metrics)
	httpServer.SetMaxConcurrentUploads(envInt("MAX_CONCURRENT_UPLOADS", 4, log))
	// API_KEY non vide : l'en-tête X-API-Key devient obligatoire sur /jobs/* (les flux HLS restent publics)
	if key := os.Getenv("API_KEY"); key != "" {
		httpServer.SetAPIKey(key)
		log.Info("api_key_enabled")
	}

	// /metrics sur un port à part, non publié dans le compose : pas exposé avec l'API
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", metrics.Handler())
	metricsServer := &http.Server{
		Addr:              getEnv("METRICS_ADDR", ":9091"),
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.WithError(err).Error("metrics_server_error")
		}
	}()

	if v := os.Getenv("MAX_UPLOAD_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			log.WithField("value", v).Fatal("invalid MAX_UPLOAD_BYTES")
		}
		httpServer.SetMaxUploadBytes(n)
	}

	go func() {
		<-ctx.Done()
		log.Info("shutting_down")

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()

		if err := httpServer.Stop(shutdownCtx); err != nil {
			log.WithError(err).Error("http_shutdown_error")
		}
		if err := metricsServer.Shutdown(shutdownCtx); err != nil {
			log.WithError(err).Error("metrics_shutdown_error")
		}

		log.Info("shutdown_complete")
	}()

	log.Info("video_orchestrator_started")

	if err := httpServer.Start(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.WithError(err).Fatal("http_server_error")
	}
}

// startCleaner purge les anciens jobs DONE. Par défaut en mode simulation (CLEANER_DRY_RUN=true) :
// il faut passer explicitement CLEANER_DRY_RUN=false pour que quelque chose soit supprimé.
func startCleaner(ctx context.Context, log *logrus.Logger, repo interfaces.JobPurger, metrics *interfaces.Metrics, streamsDir, uploadDir string) {
	// Redis si REDIS_ADDR est défini (plusieurs instances possibles), sinon verrou en mémoire (instance unique)
	var locker domain.Locker = lock.NewLocalLocker()
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: addr})
		go func() {
			<-ctx.Done()
			_ = rdb.Close()
		}()

		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if err := rdb.Ping(pingCtx).Err(); err != nil {
			// pas fatal : sans verrou le cleaner ne supprime rien (échec fermé), et réessaie à chaque passage
			log.WithError(err).WithField("addr", addr).Warn("redis_unreachable")
		}
		cancel()

		locker = lock.NewRedisLocker(rdb)
		log.WithField("addr", addr).Info("cleaner_lock_redis")
	} else {
		log.Info("cleaner_lock_local")
	}

	cleaner, err := interfaces.NewCleaner(repo, locker, interfaces.CleanerConfig{
		StreamsDir: streamsDir,
		UploadDir:  uploadDir,
		Interval:   envDuration("CLEANER_INTERVAL", time.Hour, log),
		Retention:  envDuration("CLEANER_RETENTION", 7*24*time.Hour, log),
		DryRun:     envBool("CLEANER_DRY_RUN", true, log),
		MaxPerRun:  envInt("CLEANER_MAX_PER_RUN", 50, log),
		MaxRatio:   envFloat("CLEANER_MAX_RATIO", 0.5, log),
		TrashTTL:   envDuration("CLEANER_TRASH_TTL", 24*time.Hour, log),
	})
	if err != nil {
		log.WithError(err).Fatal("invalid cleaner config")
	}
	cleaner.SetMetrics(metrics)
	go cleaner.Start(ctx, log)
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
