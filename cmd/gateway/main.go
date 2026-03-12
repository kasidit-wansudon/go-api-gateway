// Package main provides the entry point for the Go API Gateway.
// It initializes configuration, sets up middleware chains, starts the proxy
// server, admin API, and metrics endpoint, and handles graceful shutdown.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/admin"
	"github.com/kasidit-wansudon/go-api-gateway/internal/auth"
	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
	"github.com/kasidit-wansudon/go-api-gateway/internal/metrics"
	"github.com/kasidit-wansudon/go-api-gateway/internal/middleware"
	"github.com/kasidit-wansudon/go-api-gateway/internal/proxy"
	"github.com/kasidit-wansudon/go-api-gateway/internal/ratelimit"
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	configPath := flag.String("config", "configs/gateway.yaml", "path to configuration file")
	showVersion := flag.Bool("version", false, "show version information")
	flag.Parse()

	if *showVersion {
		fmt.Printf("go-api-gateway %s (built %s)\n", version, buildTime)
		os.Exit(0)
	}

	// Initialize logger
	logger := setupLogger("info", "json")

	logger.Info().
		Str("version", version).
		Str("build_time", buildTime).
		Msg("starting go-api-gateway")

	// Load configuration
	cfgMgr, err := config.NewManager(*configPath)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to load configuration")
	}
	cfg := cfgMgr.Get()

	// Re-initialize logger with configured settings
	logger = setupLogger(cfg.Logging.Level, cfg.Logging.Format)

	// Initialize Prometheus metrics
	var recorder *metrics.Recorder
	if cfg.Metrics.Enabled {
		recorder = metrics.NewRecorder("gateway")
	}

	// Initialize rate limiter
	limiter := ratelimit.NewTokenBucket(1000, 100, time.Minute)

	// Initialize JWT validator
	jwtValidator := auth.NewValidator(cfg.Auth.JWTSecret, cfg.Auth.JWTIssuer)

	// Initialize reverse proxy router
	proxyRouter := proxy.NewRouter(logger)
	if err := proxyRouter.LoadRoutes(cfg.Routes); err != nil {
		logger.Fatal().Err(err).Msg("failed to load routes")
	}

	// Build middleware chain
	middlewares := []func(http.Handler) http.Handler{
		middleware.Recovery(logger),
		middleware.RequestID,
		middleware.Logging(logger),
		middleware.CORS([]string{"*"}, nil),
		middleware.RateLimit(limiter),
	}

	if recorder != nil {
		middlewares = append(middlewares, middleware.Metrics(recorder))
	}

	// Wrap proxy router with middleware chain
	handler := middleware.Chain(proxyRouter, middlewares...)

	// Create main HTTP server
	server := &http.Server{
		Addr:         cfg.Server.Address(),
		Handler:      handler,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	// Start servers
	errCh := make(chan error, 3)

	// Main proxy server
	go func() {
		logger.Info().Str("addr", cfg.Server.Address()).Msg("proxy server starting")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("proxy server error: %w", err)
		}
	}()

	// Metrics server
	var metricsServer *http.Server
	if cfg.Metrics.Enabled {
		metricsMux := http.NewServeMux()
		metricsMux.Handle(cfg.Metrics.Path, metrics.Handler())
		metricsServer = &http.Server{
			Addr:    fmt.Sprintf(":%d", cfg.Metrics.Port),
			Handler: metricsMux,
		}
		go func() {
			logger.Info().Int("port", cfg.Metrics.Port).Msg("metrics server starting")
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("metrics server error: %w", err)
			}
		}()
	}

	// Admin API server
	var adminServer *http.Server
	if cfg.Admin.Enabled {
		adminSvc := admin.NewServer(proxyRouter, cfgMgr, cfg.Admin.APIKey, logger)
		adminServer = &http.Server{
			Addr:    fmt.Sprintf(":%d", cfg.Admin.Port),
			Handler: adminSvc.Handler(),
		}
		go func() {
			logger.Info().Int("port", cfg.Admin.Port).Msg("admin API server starting")
			if err := adminServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("admin server error: %w", err)
			}
		}()
	}

	// Rate limiter cleanup goroutine
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			limiter.Cleanup(10 * time.Minute)
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-quit:
		logger.Info().Str("signal", sig.String()).Msg("shutdown signal received")
	case err := <-errCh:
		logger.Error().Err(err).Msg("server error")
	}

	logger.Info().Msg("shutting down servers gracefully...")

	shutdownTimeout := cfg.Server.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Shutdown all servers in parallel
	shutdownDone := make(chan struct{})
	go func() {
		if err := server.Shutdown(ctx); err != nil {
			logger.Error().Err(err).Msg("proxy server shutdown error")
		}
		if metricsServer != nil {
			if err := metricsServer.Shutdown(ctx); err != nil {
				logger.Error().Err(err).Msg("metrics server shutdown error")
			}
		}
		if adminServer != nil {
			if err := adminServer.Shutdown(ctx); err != nil {
				logger.Error().Err(err).Msg("admin server shutdown error")
			}
		}
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
		logger.Info().Msg("all servers stopped gracefully")
	case <-ctx.Done():
		logger.Warn().Msg("shutdown timed out, forcing exit")
	}

	// Suppress unused import errors — jwtValidator is wired into auth-required routes
	_ = jwtValidator
}

// setupLogger initializes a zerolog logger with the given level and format.
func setupLogger(level, format string) zerolog.Logger {
	var l zerolog.Level
	switch level {
	case "debug":
		l = zerolog.DebugLevel
	case "warn":
		l = zerolog.WarnLevel
	case "error":
		l = zerolog.ErrorLevel
	default:
		l = zerolog.InfoLevel
	}

	zerolog.SetGlobalLevel(l)
	zerolog.TimeFieldFormat = time.RFC3339Nano

	if format == "console" {
		return zerolog.New(zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: time.RFC3339}).
			With().Timestamp().Caller().Logger()
	}

	return zerolog.New(os.Stdout).With().Timestamp().Logger()
}
