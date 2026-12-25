// Package ratelimit implements a token bucket rate limiter, in memory for a single
// gateway or in Redis for several gateways that share their limits.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter defines the interface for rate limiting.
type Limiter interface {
	// Allow checks if a request identified by key is allowed.
	// Returns true if allowed, along with remaining tokens and reset time.
	Allow(key string) (allowed bool, remaining int, resetAt time.Time)
}

// Cleaner is implemented by limiters that keep entries in memory.
type Cleaner interface {
	Cleanup(ttl time.Duration)
}

// TokenBucket implements a token bucket rate limiter with in-memory storage.
type TokenBucket struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	rate    int           // tokens added per window
	burst   int           // max tokens
	window  time.Duration // refill window
}

type bucket struct {
	tokens    float64
	lastCheck time.Time
}

// NewTokenBucket creates a new in-memory token bucket limiter.
// rate: number of requests allowed per window.
// burst: maximum burst capacity.
// window: time window for rate calculation.
func NewTokenBucket(rate, burst int, window time.Duration) *TokenBucket {
	return &TokenBucket{
		buckets: make(map[string]*bucket),
		rate:    rate,
		burst:   burst,
		window:  window,
	}
}

// Allow checks if the request identified by key is permitted under the rate limit.
func (tb *TokenBucket) Allow(key string) (bool, int, time.Time) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	now := time.Now()
	b, exists := tb.buckets[key]
	if !exists {
		b = &bucket{
			tokens:    float64(tb.burst),
			lastCheck: now,
		}
		tb.buckets[key] = b
	}

	// Calculate tokens to add based on elapsed time
	b.tokens = tb.tokensAt(b, now)
	b.lastCheck = now

	if b.tokens < 1 {
		// Calculate when the next token will be available
		deficit := 1 - b.tokens
		waitDuration := time.Duration(deficit / float64(tb.rate) * tb.window.Seconds() * float64(time.Second))
		resetAt := now.Add(waitDuration)
		return false, int(b.tokens), resetAt
	}

	b.tokens--
	resetAt := now.Add(tb.window)
	return true, int(b.tokens), resetAt
}

// tokensAt returns what a bucket holds at the given time.
func (tb *TokenBucket) tokensAt(b *bucket, now time.Time) float64 {
	added := now.Sub(b.lastCheck).Seconds() / tb.window.Seconds() * float64(tb.rate)
	return math.Min(float64(tb.burst), b.tokens+added)
}

// Cleanup removes buckets that haven't been accessed within the given TTL. One that
// is not full again stays: without it the client would start with a full one.
func (tb *TokenBucket) Cleanup(ttl time.Duration) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-ttl)
	for key, b := range tb.buckets {
		if b.lastCheck.Before(cutoff) && tb.tokensAt(b, now) >= float64(tb.burst) {
			delete(tb.buckets, key)
		}
	}
}

// Len returns the number of tracked keys.
func (tb *TokenBucket) Len() int {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return len(tb.buckets)
}
