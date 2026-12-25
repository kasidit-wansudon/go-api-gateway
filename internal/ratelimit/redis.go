package ratelimit

import (
	"context"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
)

// tokenBucketScript is the token bucket of this package run inside Redis, so that
// several gateways share one bucket. It uses the clock of the Redis server.
// Returns {allowed, tokens left, milliseconds until the next token}.
var tokenBucketScript = redis.NewScript(`
local rate_per_ms = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)

local saved = redis.call('HMGET', KEYS[1], 'tokens', 'at')
local tokens = tonumber(saved[1]) or burst
local at = tonumber(saved[2]) or now
tokens = math.min(burst, tokens + math.max(0, now - at) * rate_per_ms)

local allowed, wait = 0, 0
if tokens >= 1 then
  allowed = 1
  tokens = tokens - 1
else
  wait = math.ceil((1 - tokens) / rate_per_ms)
end

redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'at', now)
redis.call('PEXPIRE', KEYS[1], math.ceil(burst / rate_per_ms) + 1000)
return {allowed, math.floor(tokens), wait}
`)

// RedisTokenBucket is a token bucket shared by all gateways that use the same
// Redis. While Redis cannot be reached, each gateway limits on its own.
type RedisTokenBucket struct {
	rdb      redis.Scripter
	prefix   string
	rate     int
	burst    int
	window   time.Duration
	timeout  time.Duration
	fallback *TokenBucket
	onError  func(error)
}

// NewRedisTokenBucket creates a shared limiter. name separates the buckets of
// different rules; onError is called when Redis fails and may be nil.
func NewRedisTokenBucket(rdb redis.Scripter, name string, rate, burst int, window time.Duration, onError func(error)) *RedisTokenBucket {
	return &RedisTokenBucket{
		rdb:      rdb,
		prefix:   "gateway:ratelimit:" + name + ":",
		rate:     rate,
		burst:    burst,
		window:   window,
		timeout:  250 * time.Millisecond,
		fallback: NewTokenBucket(rate, burst, window),
		onError:  onError,
	}
}

// Allow checks if the request identified by key is permitted under the rate limit.
func (rb *RedisTokenBucket) Allow(key string) (bool, int, time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), rb.timeout)
	defer cancel()

	ratePerMs := float64(rb.rate) / (float64(rb.window) / float64(time.Millisecond))
	res, err := tokenBucketScript.Run(ctx, rb.rdb, []string{rb.prefix + key}, ratePerMs, rb.burst).Int64Slice()
	if err != nil || len(res) != 3 {
		if rb.onError != nil {
			rb.onError(err)
		}
		return rb.fallback.Allow(key)
	}

	now := time.Now()
	if res[0] == 0 {
		return false, 0, now.Add(time.Duration(math.Max(1, float64(res[2]))) * time.Millisecond)
	}
	return true, int(res[1]), now.Add(rb.window)
}

// Cleanup removes stale entries of the in-memory fallback.
func (rb *RedisTokenBucket) Cleanup(ttl time.Duration) {
	rb.fallback.Cleanup(ttl)
}
