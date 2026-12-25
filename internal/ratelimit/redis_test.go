package ratelimit

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisTokenBucket_SharedBetweenGateways(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.SetTime(time.Unix(1_700_000_000, 0))
	newLimiter := func() *RedisTokenBucket {
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		return NewRedisTokenBucket(rdb, "r", 60, 2, time.Minute, func(err error) { t.Errorf("redis: %v", err) })
	}
	a, b := newLimiter(), newLimiter()

	if ok, left, _ := a.Allow("c"); !ok || left != 1 {
		t.Errorf("first: %v, %d left", ok, left)
	}
	if ok, left, _ := b.Allow("c"); !ok || left != 0 {
		t.Errorf("second, other gateway: %v, %d left", ok, left)
	}
	ok, _, reset := a.Allow("c")
	if wait := time.Until(reset); ok || wait < 500*time.Millisecond || wait > 1100*time.Millisecond {
		t.Errorf("third: allowed=%v, wait %s, want a wait of about 1s", ok, wait)
	}
	if ok, _, _ := a.Allow("other"); !ok {
		t.Error("another client was limited")
	}

	mr.SetTime(time.Unix(1_700_000_001, 0)) // 60 per minute: one token back
	if ok, _, _ := b.Allow("c"); !ok {
		t.Error("token was not refilled")
	}
	if ok, _, _ := b.Allow("c"); ok {
		t.Error("more tokens than the rate allows")
	}
}

func TestRedisTokenBucket_LimitsInMemoryWhenRedisIsDown(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	defer rdb.Close()
	failures := 0
	l := NewRedisTokenBucket(rdb, "r", 1, 1, time.Hour, func(error) { failures++ })
	mr.Close()

	first, _, _ := l.Allow("c")
	second, _, _ := l.Allow("c")
	if !first || second || failures != 2 {
		t.Errorf("first=%v second=%v failures=%d, want true false 2", first, second, failures)
	}
}
