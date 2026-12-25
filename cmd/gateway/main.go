// Package main provides the entry point for the Go API Gateway.
// It initializes configuration, sets up middleware chains, starts the proxy
// server, admin API, and metrics endpoint, and handles graceful shutdown.
package main

import (
	"context"
	"errors"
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
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	configPath := flag.String("config", "configs/gateway.yaml", "path to configuration file")
	showVersion := flag.Bool("version", false, "show version information")
	healthcheck := flag.Bool("healthcheck", false, "ask the running gateway's admin API for its health and exit (for containers)")
	issueToken := flag.String("issue-token", "", "print a JWT for this `subject`, signed with the configured secret, and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("go-api-gateway %s (built %s)\n", version, buildTime)
		os.Exit(0)
	}

	// Initialize logger
	logger := setupLogger("info", "json")

	// Load configuration
	cfgMgr, err := config.NewManager(*configPath)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to load configuration")
	}
	cfg := cfgMgr.Get()

	if *healthcheck {
		os.Exit(checkHealth(cfg))
	}
	if *issueToken != "" {
		token, err := newToken(cfg, *issueToken)
		if err != nil {
			logger.Fatal().Err(err).Msg("cannot issue a token")
		}
		fmt.Println(token)
		return
	}

	// Re-initialize logger with configured settings
	logger = setupLogger(cfg.Logging.Level, cfg.Logging.Format)

	logger.Info().
		Str("version", version).
		Str("build_time", buildTime).
		Msg("starting go-api-gateway")

	gw, err := newGateway(cfg, logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to load routes")
	}
	defer gw.Close()

	// Create main HTTP server
	server := &http.Server{
		Addr:         cfg.Server.Address(),
		Handler:      gw.handler,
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
		metricsMux.Handle(cfg.Metrics.Path, gw.recorder.Handler())
		metricsServer = &http.Server{
			Addr:              fmt.Sprintf(":%d", cfg.Metrics.Port),
			Handler:           metricsMux,
			ReadHeaderTimeout: 5 * time.Second,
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
		adminSvc := admin.NewServer(gw.router, cfgMgr, cfg.Admin.APIKey, logger)
		adminServer = &http.Server{
			Addr:              fmt.Sprintf(":%d", cfg.Admin.Port),
			Handler:           adminSvc.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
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
			gw.Cleanup(10 * time.Minute)
		}
	}()

	// Graceful shutdown. A server that fails to start ends the process with an error.
	failed := false
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-quit:
		logger.Info().Str("signal", sig.String()).Msg("shutdown signal received")
	case err := <-errCh:
		logger.Error().Err(err).Msg("server error")
		failed = true
	}

	logger.Info().Msg("shutting down servers gracefully...")

	shutdownTimeout := cfg.Server.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Drain the proxy first, then stop metrics and admin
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

	if failed {
		gw.Close()
		os.Exit(1)
	}

}

// checkHealth asks the admin API of a gateway running with the same configuration.
func checkHealth(cfg *config.Config) int {
	if !cfg.Admin.Enabled {
		fmt.Fprintln(os.Stderr, "healthcheck needs the admin API (admin.enabled)")
		return 1
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", cfg.Admin.Port))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unhealthy:", resp.Status)
		return 1
	}
	return 0
}

// newToken signs a JWT that the gateway accepts.
func newToken(cfg *config.Config, subject string) (string, error) {
	validator := auth.NewValidator(cfg.Auth.JWTSecret, cfg.Auth.JWTIssuer)
	if !validator.Configured() {
		return "", errors.New("auth.jwt_secret is not set")
	}
	return validator.GenerateToken(subject, "", "", cfg.Auth.TokenExpiry)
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
