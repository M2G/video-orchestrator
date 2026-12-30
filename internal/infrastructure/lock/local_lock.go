package lock

import (
	"context"
	"sync"
	"time"

	"video-orchestrator/internal/domain"
)

// LocalLocker : verrou en mémoire, pour une instance unique (REDIS_ADDR non défini).
type LocalLocker struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func NewLocalLocker() *LocalLocker {
	return &LocalLocker{until: make(map[string]time.Time)}
}

func (l *LocalLocker) Acquire(_ context.Context, key string, ttl time.Duration) (func(context.Context) error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if t, ok := l.until[key]; ok && time.Now().Before(t) {
		return nil, domain.ErrLockNotAcquired
	}
	l.until[key] = time.Now().Add(ttl)

	return func(context.Context) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.until, key)
		return nil
	}, nil
}
