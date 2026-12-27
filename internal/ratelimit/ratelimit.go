// Package ratelimit implements a token bucket per key.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// maxKeys bounds the memory: a limiter keeps at most two times this number of
// buckets, about 30 MB.
const maxKeys = 100_000

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter holds one token bucket per key. It is safe for concurrent use.
type Limiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	// A bucket that nobody used for burst/rate seconds is full again, and a
	// full bucket is the same as no bucket. So the limiter keeps two maps. After
	// that time the old map is dropped as a whole and the current one becomes
	// the old one. No request ever pays for a scan of all keys.
	mu       sync.Mutex
	cur, old map[string]*bucket
	full     time.Duration // time to fill an empty bucket
	since    time.Time     // start of cur
}

// New returns a limiter. now is the clock; nil means time.Now.
func New(rate float64, burst int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{rate: rate, burst: float64(burst), now: now, cur: map[string]*bucket{},
		full: time.Duration(float64(burst) / rate * float64(time.Second)), since: now()}
}

// Allow takes one token for key. When it refuses, retryAfter is the time until
// a token is available.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.since) >= l.full || len(l.cur) >= maxKeys {
		l.cur, l.old, l.since = map[string]*bucket{}, l.cur, now
	}
	b := l.cur[key]
	if b == nil {
		if b = l.old[key]; b == nil {
			b = &bucket{tokens: l.burst, last: now}
		}
		l.cur[key] = b
		delete(l.old, key)
	}
	l.refill(b, now)
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	secs := (1 - b.tokens) / l.rate
	return false, time.Duration(math.Ceil(secs * float64(time.Second)))
}

func (l *Limiter) refill(b *bucket, now time.Time) {
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(l.burst, b.tokens+el*l.rate)
		b.last = now
	}
}

// Len returns the number of tracked keys.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.cur) + len(l.old)
}
