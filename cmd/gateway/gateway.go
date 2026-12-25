package main

import (
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/auth"
	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
	"github.com/kasidit-wansudon/go-api-gateway/internal/metrics"
	"github.com/kasidit-wansudon/go-api-gateway/internal/middleware"
	"github.com/kasidit-wansudon/go-api-gateway/internal/proxy"
	"github.com/kasidit-wansudon/go-api-gateway/internal/ratelimit"
)

// gateway is everything behind the proxy port.
type gateway struct {
	handler  http.Handler
	router   *proxy.Router
	recorder *metrics.Recorder // nil when metrics are disabled
	limiter  ratelimit.Limiter // nil when the global limit is disabled
	redis    *redis.Client     // nil when Redis is disabled
}

// newGateway wires routes, limits, authentication and metrics from the configuration.
func newGateway(cfg *config.Config, logger zerolog.Logger) (*gateway, error) {
	warnAboutSampleSecrets(cfg, logger)

	gw := &gateway{}
	if cfg.Metrics.Enabled {
		gw.recorder = metrics.NewRecorder("gateway")
	}
	if cfg.Redis.Enabled {
		gw.redis = redis.NewClient(&redis.Options{
			Addr:     cfg.Redis.Addr(),
			Password: cfg.Redis.Password,
			DB:       cfg.Redis.DB,
			// Without this a Redis that hangs would hold every request for seconds,
			// although the limiters wait only a moment before they count in memory.
			ContextTimeoutEnabled: true,
		})
	}

	newLimiter := func(name string, rule config.RateLimitRule) ratelimit.Limiter {
		if gw.redis == nil {
			return ratelimit.NewTokenBucket(rule.Rate, rule.Burst, rule.Window)
		}
		return ratelimit.NewRedisTokenBucket(gw.redis, name, rule.Rate, rule.Burst, rule.Window, func(err error) {
			logger.Warn().Err(err).Str("limit", name).Msg("redis unavailable, limiting in memory")
		})
	}

	gw.router = proxy.NewRouter(logger, proxy.Options{
		Validator:         auth.NewValidator(cfg.Auth.JWTSecret, cfg.Auth.JWTIssuer),
		Recorder:          gw.recorder,
		NewLimiter:        newLimiter,
		TrustForwardedFor: cfg.Server.TrustForwardedFor,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
	})
	if err := gw.router.LoadRoutes(cfg.Routes); err != nil {
		gw.Close()
		return nil, err
	}

	middlewares := []func(http.Handler) http.Handler{
		middleware.Recovery(logger),
		middleware.RequestID,
		middleware.Logging(logger),
	}
	if gw.recorder != nil {
		middlewares = append(middlewares, middleware.Metrics(gw.recorder, gw.router.RouteLabel))
	}
	middlewares = append(middlewares, middleware.CORS([]string{"*"}, nil))
	if cfg.RateLimit.Enabled {
		gw.limiter = newLimiter("global", cfg.RateLimit)
		middlewares = append(middlewares, middleware.RateLimit(gw.limiter, func(r *http.Request) string {
			return middleware.ClientIP(r, cfg.Server.TrustForwardedFor)
		}))
	}
	gw.handler = middleware.Chain(gw.router, middlewares...)
	return gw, nil
}

// Cleanup drops in-memory rate limit entries not used within ttl.
func (gw *gateway) Cleanup(ttl time.Duration) {
	if c, ok := gw.limiter.(ratelimit.Cleaner); ok {
		c.Cleanup(ttl)
	}
	gw.router.CleanupLimiters(ttl)
}

// Close releases connections to Redis.
func (gw *gateway) Close() {
	if gw.redis != nil {
		_ = gw.redis.Close()
	}
}

func warnAboutSampleSecrets(cfg *config.Config, logger zerolog.Logger) {
	if strings.HasPrefix(cfg.Auth.JWTSecret, "change-me") {
		logger.Warn().Msg("auth.jwt_secret is the public sample value, set GATEWAY_AUTH_JWT_SECRET")
	}
	if cfg.Admin.Enabled && strings.HasPrefix(cfg.Admin.APIKey, "change-me") {
		logger.Warn().Msg("admin.api_key is the public sample value, set GATEWAY_ADMIN_API_KEY")
	}
}
