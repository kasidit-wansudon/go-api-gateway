// Package config provides YAML-based configuration loading with environment variable
// overrides and reload on demand (see Manager.Reload).
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
)

// Config represents the top-level gateway configuration.
type Config struct {
	Server ServerConfig  `mapstructure:"server"`
	Routes []RouteConfig `mapstructure:"routes"`
	// RateLimit applies to every request before routing, per client.
	RateLimit RateLimitRule `mapstructure:"rate_limit"`
	Redis     RedisConfig   `mapstructure:"redis"`
	Auth      AuthConfig    `mapstructure:"auth"`
	Metrics   MetricsConfig `mapstructure:"metrics"`
	Admin     AdminConfig   `mapstructure:"admin"`
	Logging   LoggingConfig `mapstructure:"logging"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Host            string        `mapstructure:"host"`
	Port            int           `mapstructure:"port"`
	ReadTimeout     time.Duration `mapstructure:"read_timeout"`
	WriteTimeout    time.Duration `mapstructure:"write_timeout"`
	IdleTimeout     time.Duration `mapstructure:"idle_timeout"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout"`
	// TrustForwardedFor makes the gateway take the client address from the last
	// entry of X-Forwarded-For. Only safe behind a proxy that sets the header itself.
	TrustForwardedFor bool `mapstructure:"trust_forwarded_for"`
}

// RouteConfig defines a single upstream route.
type RouteConfig struct {
	Path           string        `mapstructure:"path"`
	Upstream       string        `mapstructure:"upstream"`
	Methods        []string      `mapstructure:"methods"`
	StripPrefix    bool          `mapstructure:"strip_prefix"`
	RateLimit      RateLimitRule `mapstructure:"rate_limit"`
	CircuitBreaker CircuitConfig `mapstructure:"circuit_breaker"`
	AuthRequired   bool          `mapstructure:"auth_required"`
	Timeout        time.Duration `mapstructure:"timeout"`
}

// RateLimitRule configures rate limiting for a route.
type RateLimitRule struct {
	Enabled bool          `mapstructure:"enabled"`
	Rate    int           `mapstructure:"rate"`  // requests per window
	Burst   int           `mapstructure:"burst"` // max burst size
	Window  time.Duration `mapstructure:"window"`
}

// CircuitConfig configures the circuit breaker for a route.
type CircuitConfig struct {
	Enabled      bool          `mapstructure:"enabled"`
	MaxFailures  int           `mapstructure:"max_failures"`
	ResetTimeout time.Duration `mapstructure:"reset_timeout"`
}

// RedisConfig holds Redis connection settings.
type RedisConfig struct {
	Enabled  bool   `mapstructure:"enabled"` // share rate limits between gateways
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
}

// AuthConfig holds JWT authentication settings.
type AuthConfig struct {
	JWTSecret   string        `mapstructure:"jwt_secret"`
	JWTIssuer   string        `mapstructure:"jwt_issuer"`
	TokenExpiry time.Duration `mapstructure:"token_expiry"`
}

// MetricsConfig holds Prometheus metrics settings.
type MetricsConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Path    string `mapstructure:"path"`
	Port    int    `mapstructure:"port"`
}

// AdminConfig holds admin API settings.
type AdminConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Port    int    `mapstructure:"port"`
	APIKey  string `mapstructure:"api_key"`
}

// LoggingConfig holds structured logging settings.
type LoggingConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"` // "json" or "console"
}

// Address returns the formatted server listen address.
func (s ServerConfig) Address() string {
	return fmt.Sprintf("%s:%d", s.Host, s.Port)
}

// Addr returns the formatted Redis address.
func (r RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%d", r.Host, r.Port)
}

// Manager handles configuration loading and hot-reload.
type Manager struct {
	mu     sync.RWMutex
	config *Config
	v      *viper.Viper
}

// NewManager creates a new config Manager and loads from the given file path.
func NewManager(path string) (*Manager, error) {
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("yaml")

	// Environment variable overrides
	v.SetEnvPrefix("GATEWAY")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	// Defaults. A key needs one here (or in the file) for its environment
	// variable to be seen.
	v.SetDefault("server.host", "0.0.0.0")
	v.SetDefault("server.port", 8080)
	v.SetDefault("server.read_timeout", "15s")
	v.SetDefault("server.write_timeout", "15s")
	v.SetDefault("server.idle_timeout", "60s")
	v.SetDefault("server.shutdown_timeout", "30s")
	v.SetDefault("server.trust_forwarded_for", false)
	v.SetDefault("rate_limit.enabled", true)
	v.SetDefault("rate_limit.rate", 1000)
	v.SetDefault("rate_limit.burst", 100)
	v.SetDefault("rate_limit.window", "1m")
	v.SetDefault("redis.enabled", false)
	v.SetDefault("redis.host", "localhost")
	v.SetDefault("redis.password", "")
	v.SetDefault("redis.port", 6379)
	v.SetDefault("redis.db", 0)
	v.SetDefault("auth.jwt_secret", "")
	v.SetDefault("auth.jwt_issuer", "")
	v.SetDefault("auth.token_expiry", "24h")
	v.SetDefault("metrics.enabled", true)
	v.SetDefault("metrics.path", "/metrics")
	v.SetDefault("metrics.port", 9090)
	v.SetDefault("admin.enabled", true)
	v.SetDefault("admin.port", 9091)
	v.SetDefault("admin.api_key", "")
	v.SetDefault("logging.level", "info")
	v.SetDefault("logging.format", "json")

	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("failed to read config: %w", err)
	}

	cfg, err := decode(v)
	if err != nil {
		return nil, err
	}

	return &Manager{config: cfg, v: v}, nil
}

func decode(v *viper.Viper) (*Config, error) {
	cfg := &Config{}
	// Exact: a misspelled auth_required must not open a route.
	if err := v.UnmarshalExact(cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// Validate rejects configurations that would start an unprotected or broken gateway.
func (c *Config) Validate() error {
	if c.Admin.Enabled && c.Admin.APIKey == "" {
		return errors.New("admin.api_key is required while the admin API is enabled")
	}
	if err := c.RateLimit.Validate(); err != nil {
		return fmt.Errorf("rate_limit: %w", err)
	}
	seen := make(map[string]bool, len(c.Routes))
	for _, r := range c.Routes {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("route %q: %w", r.Path, err)
		}
		if seen[r.Path] {
			return fmt.Errorf("route %q is defined twice", r.Path)
		}
		seen[r.Path] = true
		if r.AuthRequired && c.Auth.JWTSecret == "" {
			return fmt.Errorf("route %q needs auth.jwt_secret because auth_required is set", r.Path)
		}
	}
	return nil
}

// Validate checks a single route.
func (r RouteConfig) Validate() error {
	if !strings.HasPrefix(r.Path, "/") {
		return errors.New("path must start with /")
	}
	u, err := url.Parse(r.Upstream)
	if err != nil {
		return fmt.Errorf("invalid upstream URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("upstream %q must be an http:// or https:// URL", r.Upstream)
	}
	if r.Timeout < 0 {
		return errors.New("timeout must not be negative")
	}
	if err := r.RateLimit.Validate(); err != nil {
		return fmt.Errorf("rate_limit: %w", err)
	}
	if r.CircuitBreaker.Enabled && (r.CircuitBreaker.MaxFailures < 1 || r.CircuitBreaker.ResetTimeout <= 0) {
		return errors.New("circuit_breaker needs max_failures and reset_timeout above zero")
	}
	return nil
}

// Validate checks that an enabled rule can let requests through.
func (r RateLimitRule) Validate() error {
	if r.Enabled && (r.Rate < 1 || r.Burst < 1 || r.Window <= 0) {
		return errors.New("rate, burst and window must be above zero")
	}
	return nil
}

// Get returns the current configuration (thread-safe).
func (m *Manager) Get() *Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config
}

// Reload re-reads the configuration file and updates the in-memory config.
// An invalid file is rejected and the current configuration stays in place.
func (m *Manager) Reload() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.v.ReadInConfig(); err != nil {
		return fmt.Errorf("failed to re-read config: %w", err)
	}

	cfg, err := decode(m.v)
	if err != nil {
		return err
	}

	m.config = cfg
	return nil
}
