package ratelimit

import (
	"testing"
	"time"
)

func TestTokenBucket_Allow(t *testing.T) {
	// 10 requests per second, burst of 5
	tb := NewTokenBucket(10, 5, time.Second)

	// First 5 requests should be allowed (burst)
	for i := 0; i < 5; i++ {
		allowed, remaining, _ := tb.Allow("client-1")
		if !allowed {
			t.Errorf("request %d should be allowed", i+1)
		}
		if remaining < 0 {
			t.Errorf("remaining should be non-negative, got %d", remaining)
		}
	}

	// 6th request should be denied (burst exhausted)
	allowed, _, _ := tb.Allow("client-1")
	if allowed {
		t.Error("6th request should be denied after burst exhausted")
	}
}

func TestTokenBucket_DifferentKeys(t *testing.T) {
	tb := NewTokenBucket(10, 2, time.Second)

	// Exhaust client-1's bucket
	tb.Allow("client-1")
	tb.Allow("client-1")
	allowed, _, _ := tb.Allow("client-1")
	if allowed {
		t.Error("client-1 should be rate limited")
	}

	// client-2 should still have tokens
	allowed, _, _ = tb.Allow("client-2")
	if !allowed {
		t.Error("client-2 should not be rate limited")
	}
}

func TestTokenBucket_TokenRefill(t *testing.T) {
	// 100 requests per 100ms, burst of 1
	tb := NewTokenBucket(100, 1, 100*time.Millisecond)

	// Use the single token
	allowed, _, _ := tb.Allow("client-1")
	if !allowed {
		t.Error("first request should be allowed")
	}

	// Should be denied
	allowed, _, _ = tb.Allow("client-1")
	if allowed {
		t.Error("second request should be denied")
	}

	// Wait for refill
	time.Sleep(15 * time.Millisecond)

	// Should be allowed again after refill
	allowed, _, _ = tb.Allow("client-1")
	if !allowed {
		t.Error("request after refill should be allowed")
	}
}

func TestTokenBucket_ResetAt(t *testing.T) {
	tb := NewTokenBucket(10, 1, time.Second)

	// Use the token
	tb.Allow("client-1")

	// Get the reset time
	_, _, resetAt := tb.Allow("client-1")
	if resetAt.Before(time.Now()) {
		t.Error("reset time should be in the future")
	}
}

func TestTokenBucket_Cleanup(t *testing.T) {
	tb := NewTokenBucket(10000, 5, time.Second) // full again at once

	tb.Allow("client-1")
	tb.Allow("client-2")
	tb.Allow("client-3")

	if tb.Len() != 3 {
		t.Errorf("expected 3 buckets, got %d", tb.Len())
	}

	// Cleanup with a very short TTL should remove all
	tb.Cleanup(0)

	// All entries should still be there since they were just accessed
	// Wait a tiny bit and cleanup with 0 TTL
	time.Sleep(2 * time.Millisecond)
	tb.Cleanup(time.Millisecond)

	if tb.Len() != 0 {
		t.Errorf("expected 0 buckets after cleanup, got %d", tb.Len())
	}
}

func TestTokenBucket_CleanupKeepsUsedUpLimits(t *testing.T) {
	tb := NewTokenBucket(5, 5, time.Hour)
	for i := 0; i < 5; i++ {
		tb.Allow("client")
	}
	idle := func(d time.Duration) {
		tb.buckets["client"].lastCheck = tb.buckets["client"].lastCheck.Add(-d)
		tb.Cleanup(10 * time.Minute)
	}

	idle(11 * time.Minute) // 5 per hour: not even one token is back
	if allowed, _, _ := tb.Allow("client"); allowed {
		t.Error("the clean-up gave a client its limit back")
	}
	idle(61 * time.Minute)
	if tb.Len() != 0 {
		t.Error("a full bucket was not removed")
	}
}

func TestTokenBucket_Len(t *testing.T) {
	tb := NewTokenBucket(10, 5, time.Second)

	if tb.Len() != 0 {
		t.Errorf("expected 0 initial buckets, got %d", tb.Len())
	}

	tb.Allow("a")
	tb.Allow("b")

	if tb.Len() != 2 {
		t.Errorf("expected 2 buckets, got %d", tb.Len())
	}

	// Same key shouldn't create new bucket
	tb.Allow("a")
	if tb.Len() != 2 {
		t.Errorf("expected still 2 buckets, got %d", tb.Len())
	}
}

func BenchmarkTokenBucket_Allow(b *testing.B) {
	tb := NewTokenBucket(1000000, 1000000, time.Second)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tb.Allow("bench-key")
		}
	})
}
