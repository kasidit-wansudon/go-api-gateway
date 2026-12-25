// Package admin provides a REST API for managing gateway routes, health checks,
// and runtime configuration.
package admin

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
	"github.com/kasidit-wansudon/go-api-gateway/internal/proxy"
)

// Server implements the admin REST API.
type Server struct {
	router    *mux.Router
	proxy     *proxy.Router
	configMgr *config.Manager
	apiKey    string
	logger    zerolog.Logger
}

// NewServer creates a new admin API server.
func NewServer(proxyRouter *proxy.Router, configMgr *config.Manager, apiKey string, logger zerolog.Logger) *Server {
	s := &Server{
		router:    mux.NewRouter(),
		proxy:     proxyRouter,
		configMgr: configMgr,
		apiKey:    apiKey,
		logger:    logger,
	}

	s.registerRoutes()
	return s
}

// Handler returns the admin API HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.router
}

func (s *Server) registerRoutes() {
	api := s.router.PathPrefix("/api/v1").Subrouter()
	api.Use(s.authMiddleware)

	api.HandleFunc("/health", s.healthHandler).Methods(http.MethodGet)
	api.HandleFunc("/ready", s.readinessHandler).Methods(http.MethodGet)
	api.HandleFunc("/routes", s.listRoutesHandler).Methods(http.MethodGet)
	api.HandleFunc("/routes", s.addRouteHandler).Methods(http.MethodPost)
	api.HandleFunc("/routes/{path:.*}", s.removeRouteHandler).Methods(http.MethodDelete)
	api.HandleFunc("/config/reload", s.reloadConfigHandler).Methods(http.MethodPost)

	// Public probes for orchestrators (no key required)
	s.router.HandleFunc("/health", s.healthHandler).Methods(http.MethodGet)
	s.router.HandleFunc("/ready", s.readinessHandler).Methods(http.MethodGet)
}

// authMiddleware validates the admin API key.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An empty key locks the API instead of opening it.
		key := r.Header.Get("X-API-Key")
		if s.apiKey == "" || subtle.ConstantTimeCompare([]byte(key), []byte(s.apiKey)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
			return
		}

		next.ServeHTTP(w, r)
	})
}

// healthHandler returns the gateway health status.
func (s *Server) healthHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": "go-api-gateway",
	})
}

// readinessHandler returns whether the gateway is ready to serve traffic.
func (s *Server) readinessHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ready",
		"routes": len(s.proxy.ListRoutes()),
	})
}

// listRoutesHandler returns all registered routes.
func (s *Server) listRoutesHandler(w http.ResponseWriter, _ *http.Request) {
	routes := []Route{}
	for _, cfg := range s.proxy.ListRoutes() {
		routes = append(routes, fromConfig(cfg))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"routes": routes,
		"count":  len(routes),
	})
}

// Duration is written as text in JSON, like in the YAML file: "10s", "1m".
type Duration time.Duration

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	*d = Duration(v)
	return err
}

// Route is a route as the admin API reads and writes it. The fields are those of
// the configuration file.
type Route struct {
	Path           string          `json:"path"`
	Upstream       string          `json:"upstream"`
	Methods        []string        `json:"methods,omitempty"`
	StripPrefix    bool            `json:"strip_prefix"`
	AuthRequired   bool            `json:"auth_required"`
	Timeout        Duration        `json:"timeout,omitempty"`
	RateLimit      *RateLimit      `json:"rate_limit,omitempty"`
	CircuitBreaker *CircuitBreaker `json:"circuit_breaker,omitempty"`
}

// RateLimit is the rate limit of a route.
type RateLimit struct {
	Enabled bool     `json:"enabled"`
	Rate    int      `json:"rate"`
	Burst   int      `json:"burst"`
	Window  Duration `json:"window"`
}

// CircuitBreaker is the circuit breaker of a route.
type CircuitBreaker struct {
	Enabled      bool     `json:"enabled"`
	MaxFailures  int      `json:"max_failures"`
	ResetTimeout Duration `json:"reset_timeout"`
}

func fromConfig(cfg config.RouteConfig) Route {
	route := Route{
		Path:         cfg.Path,
		Upstream:     cfg.Upstream,
		Methods:      cfg.Methods,
		StripPrefix:  cfg.StripPrefix,
		AuthRequired: cfg.AuthRequired,
		Timeout:      Duration(cfg.Timeout),
	}
	if r := cfg.RateLimit; r.Enabled {
		route.RateLimit = &RateLimit{Enabled: true, Rate: r.Rate, Burst: r.Burst, Window: Duration(r.Window)}
	}
	if c := cfg.CircuitBreaker; c.Enabled {
		route.CircuitBreaker = &CircuitBreaker{Enabled: true, MaxFailures: c.MaxFailures, ResetTimeout: Duration(c.ResetTimeout)}
	}
	return route
}

func (r Route) toConfig() config.RouteConfig {
	cfg := config.RouteConfig{
		Path:         r.Path,
		Upstream:     r.Upstream,
		Methods:      r.Methods,
		StripPrefix:  r.StripPrefix,
		AuthRequired: r.AuthRequired,
		Timeout:      time.Duration(r.Timeout),
	}
	if l := r.RateLimit; l != nil {
		cfg.RateLimit = config.RateLimitRule{Enabled: l.Enabled, Rate: l.Rate, Burst: l.Burst, Window: time.Duration(l.Window)}
	}
	if c := r.CircuitBreaker; c != nil {
		cfg.CircuitBreaker = config.CircuitConfig{Enabled: c.Enabled, MaxFailures: c.MaxFailures, ResetTimeout: time.Duration(c.ResetTimeout)}
	}
	return cfg
}

// addRouteHandler adds a new route dynamically.
func (s *Server) addRouteHandler(w http.ResponseWriter, r *http.Request) {
	var req Route
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields() // a misspelled auth_required must not open a route
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
		return
	}

	if req.Path == "" || req.Upstream == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path and upstream are required"})
		return
	}

	if err := s.proxy.AddRoute(req.toConfig()); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	s.logger.Info().Str("path", req.Path).Str("upstream", req.Upstream).Msg("route added via admin API")
	writeJSON(w, http.StatusCreated, map[string]string{"status": "route added"})
}

// removeRouteHandler removes a route by path.
func (s *Server) removeRouteHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	path := "/" + vars["path"]

	if !s.proxy.RemoveRoute(path) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such route"})
		return
	}
	s.logger.Info().Str("path", path).Msg("route removed via admin API")
	writeJSON(w, http.StatusOK, map[string]string{"status": "route removed"})
}

// reloadConfigHandler makes the routes equal to those in the file on disk. Routes
// added through this API are dropped; settings other than routes need a restart.
func (s *Server) reloadConfigHandler(w http.ResponseWriter, _ *http.Request) {
	if err := s.configMgr.Reload(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Re-load routes from the new config
	cfg := s.configMgr.Get()
	if err := s.proxy.LoadRoutes(cfg.Routes); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	s.logger.Info().Msg("configuration reloaded via admin API")
	writeJSON(w, http.StatusOK, map[string]string{"status": "configuration reloaded"})
}

// writeJSON writes a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
