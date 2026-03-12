// Package admin provides a REST API for managing gateway routes, health checks,
// and runtime configuration.
package admin

import (
	"encoding/json"
	"net/http"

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

	// Public health endpoint (no auth required)
	s.router.HandleFunc("/health", s.healthHandler).Methods(http.MethodGet)
}

// authMiddleware validates the admin API key.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiKey == "" {
			next.ServeHTTP(w, r)
			return
		}

		key := r.Header.Get("X-API-Key")
		if key != s.apiKey {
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
	routes := s.proxy.ListRoutes()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"routes": routes,
		"count":  len(routes),
	})
}

// RouteRequest represents a request to add a new route.
type RouteRequest struct {
	Path        string   `json:"path"`
	Upstream    string   `json:"upstream"`
	Methods     []string `json:"methods"`
	StripPrefix bool     `json:"strip_prefix"`
}

// addRouteHandler adds a new route dynamically.
func (s *Server) addRouteHandler(w http.ResponseWriter, r *http.Request) {
	var req RouteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if req.Path == "" || req.Upstream == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path and upstream are required"})
		return
	}

	cfg := config.RouteConfig{
		Path:        req.Path,
		Upstream:    req.Upstream,
		Methods:     req.Methods,
		StripPrefix: req.StripPrefix,
	}

	if err := s.proxy.AddRoute(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	s.logger.Info().Str("path", req.Path).Str("upstream", req.Upstream).Msg("route added via admin API")
	writeJSON(w, http.StatusCreated, map[string]string{"status": "route added"})
}

// removeRouteHandler removes a route by path.
func (s *Server) removeRouteHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	path := "/" + vars["path"]

	s.proxy.RemoveRoute(path)
	s.logger.Info().Str("path", path).Msg("route removed via admin API")
	writeJSON(w, http.StatusOK, map[string]string{"status": "route removed"})
}

// reloadConfigHandler reloads the configuration from disk.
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
	json.NewEncoder(w).Encode(data)
}
