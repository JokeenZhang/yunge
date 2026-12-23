package auth

import (
	"sync"
	"time"
)

// LoginLimiter enforces a thread-safe sliding-window failure cap per key (IP / username).
type LoginLimiter struct {
	mu       sync.Mutex
	maxFails int
	window   time.Duration
	nowFn    func() time.Time
	buckets  map[string][]time.Time
	lastGC   time.Time
}

// NewLoginLimiter constructs a sliding-window limiter allowing up to maxFails
// failures within window per key.
func NewLoginLimiter(maxFails int, window time.Duration) *LoginLimiter {
	if maxFails < 1 {
		maxFails = 10
	}
	if window <= 0 {
		window = 5 * time.Minute
	}
	return &LoginLimiter{
		maxFails: maxFails,
		window:   window,
		nowFn:    time.Now,
		buckets:  make(map[string][]time.Time),
	}
}

// Allow reports whether key is currently permitted to attempt authentication.
func (l *LoginLimiter) Allow(key string) bool {
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFn()
	l.maybeGC(now)
	kept := l.pruneLocked(key, now)
	return len(kept) < l.maxFails
}

// RecordFailure appends a failed authentication attempt timestamp for key.
func (l *LoginLimiter) RecordFailure(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFn()
	l.maybeGC(now)
	kept := l.pruneLocked(key, now)
	l.buckets[key] = append(kept, now)
}

// Reset clears failure history for key after a successful authentication.
func (l *LoginLimiter) Reset(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

func (l *LoginLimiter) pruneLocked(key string, now time.Time) []time.Time {
	cutoff := now.Add(-l.window)
	ts := l.buckets[key]
	if len(ts) == 0 {
		return nil
	}
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	if i == len(ts) {
		delete(l.buckets, key)
		return nil
	}
	if i > 0 {
		ts = append([]time.Time(nil), ts[i:]...)
		l.buckets[key] = ts
	}
	return ts
}

const maxLimiterBuckets = 4096

func (l *LoginLimiter) maybeGC(now time.Time) {
	if now.Sub(l.lastGC) < l.window && len(l.buckets) < maxLimiterBuckets {
		return
	}
	l.lastGC = now
	cutoff := now.Add(-l.window)
	for k, ts := range l.buckets {
		i := 0
		for i < len(ts) && ts[i].Before(cutoff) {
			i++
		}
		if i == len(ts) {
			delete(l.buckets, k)
		} else if i > 0 {
			l.buckets[k] = append([]time.Time(nil), ts[i:]...)
		}
	}
	// Hard bound against random-username spray within a single window.
	if len(l.buckets) >= maxLimiterBuckets {
		evict := len(l.buckets) - maxLimiterBuckets + 256
		for k := range l.buckets {
			delete(l.buckets, k)
			evict--
			if evict <= 0 {
				break
			}
		}
	}
}
