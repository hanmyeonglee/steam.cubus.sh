package crawler

import (
	"context"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TokenBucketLimiter is a concurrency-safe polite token bucket with dynamically updatable interval
// and shared 429 cooldown support.
type TokenBucketLimiter struct {
	mu            sync.Mutex
	interval      time.Duration
	capacity      float64
	tokens        float64
	lastRefill    time.Time
	cooldownUntil time.Time
	nowFn         func() time.Time
	sleepFn       func(context.Context, time.Duration) error
}

// NewTokenBucketLimiter constructs a token bucket with the given minimum interval in ms.
func NewTokenBucketLimiter(minIntervalMS int, nowFn func() time.Time, sleepFn func(context.Context, time.Duration) error) *TokenBucketLimiter {
	if minIntervalMS <= 0 {
		minIntervalMS = 1500
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	return &TokenBucketLimiter{
		interval:   time.Duration(minIntervalMS) * time.Millisecond,
		capacity:   1.0,
		tokens:     1.0,
		lastRefill: nowFn(),
		nowFn:      nowFn,
		sleepFn:    sleepFn,
	}
}

func (l *TokenBucketLimiter) MinIntervalMS() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int(l.interval.Milliseconds())
}

func (l *TokenBucketLimiter) SetMinIntervalMS(ms int) {
	if ms <= 0 {
		return
	}
	l.mu.Lock()
	l.interval = time.Duration(ms) * time.Millisecond
	l.mu.Unlock()
}

func (l *TokenBucketLimiter) PushCooldown(d time.Duration) {
	if d <= 0 {
		return
	}
	l.mu.Lock()
	target := l.nowFn().Add(d)
	if target.After(l.cooldownUntil) {
		l.cooldownUntil = target
	}
	l.mu.Unlock()
}

// Acquire blocks until a token is available or ctx is cancelled.
func (l *TokenBucketLimiter) Acquire(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := l.nowFn()
		if l.cooldownUntil.After(now) {
			wait := l.cooldownUntil.Sub(now)
			l.mu.Unlock()
			if err := l.sleepFn(ctx, wait); err != nil {
				return err
			}
			continue
		}

		elapsed := now.Sub(l.lastRefill).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		rate := 1.0 / l.interval.Seconds()
		l.tokens = math.Min(l.capacity, l.tokens+elapsed*rate)
		l.lastRefill = now

		if l.tokens >= 1.0 {
			l.tokens -= 1.0
			l.mu.Unlock()
			return nil
		}

		needed := time.Duration(((1.0 - l.tokens) / rate) * float64(time.Second))
		l.mu.Unlock()
		if err := l.sleepFn(ctx, needed); err != nil {
			return err
		}
	}
}

// BackoffTracker computes bounded exponential backoff + jitter and tracks HTTP 429 telemetry.
type BackoffTracker struct {
	mu             sync.Mutex
	baseDelay      time.Duration
	maxDelay       time.Duration
	jitterFn       func(maxJitter time.Duration) time.Duration
	nowFn          func() time.Time
	last429At      *time.Time
	total429Count  int
	consecutive429 int
}

func NewBackoffTracker(baseDelay, maxDelay time.Duration, jitterFn func(time.Duration) time.Duration) *BackoffTracker {
	if baseDelay <= 0 {
		baseDelay = 2 * time.Second
	}
	if maxDelay <= 0 {
		maxDelay = 300 * time.Second
	}
	if jitterFn == nil {
		jitterFn = func(maxJ time.Duration) time.Duration {
			if maxJ <= 0 {
				return 0
			}
			return time.Duration(rand.Float64() * float64(maxJ))
		}
	}
	return &BackoffTracker{
		baseDelay: baseDelay,
		maxDelay:  maxDelay,
		jitterFn:  jitterFn,
		nowFn:     time.Now,
	}
}

func (b *BackoffTracker) RecordSuccess() {
	b.mu.Lock()
	b.consecutive429 = 0
	b.mu.Unlock()
}

// ParseRetryAfter parses RFC 9110 Retry-After (numeric delta-seconds or HTTP-date).
func (b *BackoffTracker) ParseRetryAfter(headerVal string) time.Duration {
	cleaned := strings.TrimSpace(headerVal)
	if cleaned == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(cleaned, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
			return 0
		}
		if secs >= b.maxDelay.Seconds() {
			return b.maxDelay
		}
		return time.Duration(secs * float64(time.Second))
	}
	if target, err := http.ParseTime(cleaned); err == nil {
		d := target.Sub(b.nowFn().UTC())
		if d <= 0 {
			return 0
		}
		if d > b.maxDelay {
			return b.maxDelay
		}
		return d
	}
	return 0
}

func (b *BackoffTracker) Record429(retryAfterHeader string) (time.Duration, time.Time) {
	b.mu.Lock()
	now := b.nowFn().UTC()
	b.last429At = &now
	b.total429Count++
	b.consecutive429++
	attempt := b.consecutive429 - 1
	b.mu.Unlock()
	return b.ComputeDelay(attempt, retryAfterHeader), now
}

func (b *BackoffTracker) ComputeDelay(attempt int, retryAfterHeader string) time.Duration {
	var base time.Duration
	if ra := b.ParseRetryAfter(retryAfterHeader); ra > 0 {
		base = ra
	} else {
		exp := min(max(attempt, 0), 10)
		base = min(b.baseDelay<<exp, b.maxDelay)
	}
	maxJ := min(time.Second, base/4)
	jitter := b.jitterFn(maxJ)
	if jitter < 0 {
		jitter = 0
	}
	return min(base+jitter, b.maxDelay)
}

func (b *BackoffTracker) Snapshot() (*time.Time, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ts *time.Time
	if b.last429At != nil {
		cp := *b.last429At
		ts = &cp
	}
	return ts, b.total429Count
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
