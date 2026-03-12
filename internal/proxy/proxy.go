// Package proxy implements a dynamic reverse proxy that routes incoming requests
// to configured upstream services with support for path-based routing, header
// manipulation, and request/response transformation.
package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
)

// Router manages dynamic route registration and reverse proxy dispatch.
type Router struct {
	mu       sync.RWMutex
	routes   map[string]*Route
	logger   zerolog.Logger
	transport http.RoundTripper
}

// Route represents a single proxy route with its upstream target.
type Route struct {
	Config config.RouteConfig
	Proxy  *httputil.ReverseProxy
}

// NewRouter creates a new reverse proxy router.
func NewRouter(logger zerolog.Logger) *Router {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}

	return &Router{
		routes:    make(map[string]*Route),
		logger:    logger,
		transport: transport,
	}
}

// AddRoute registers a new route with the given configuration.
func (r *Router) AddRoute(cfg config.RouteConfig) error {
	target, err := url.Parse(cfg.Upstream)
	if err != nil {
		return fmt.Errorf("invalid upstream URL %q: %w", cfg.Upstream, err)
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = r.transport
	proxy.ErrorHandler = r.errorHandler

	// Customize the director to handle path rewriting
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		if cfg.StripPrefix {
			req.URL.Path = strings.TrimPrefix(req.URL.Path, cfg.Path)
			if req.URL.Path == "" {
				req.URL.Path = "/"
			}
		}
		req.Header.Set("X-Forwarded-Host", req.Host)
		req.Header.Set("X-Gateway-Request-Time", time.Now().UTC().Format(time.RFC3339Nano))
	}

	route := &Route{
		Config: cfg,
		Proxy:  proxy,
	}

	r.mu.Lock()
	r.routes[cfg.Path] = route
	r.mu.Unlock()

	r.logger.Info().
		Str("path", cfg.Path).
		Str("upstream", cfg.Upstream).
		Bool("strip_prefix", cfg.StripPrefix).
		Msg("route registered")

	return nil
}

// RemoveRoute unregisters a route by path.
func (r *Router) RemoveRoute(path string) {
	r.mu.Lock()
	delete(r.routes, path)
	r.mu.Unlock()

	r.logger.Info().Str("path", path).Msg("route removed")
}

// GetRoute returns the route matching the given request path.
func (r *Router) GetRoute(path string) (*Route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Exact match first
	if route, ok := r.routes[path]; ok {
		return route, true
	}

	// Prefix match (longest prefix wins)
	var bestMatch *Route
	bestLen := 0
	for prefix, route := range r.routes {
		if strings.HasPrefix(path, prefix) && len(prefix) > bestLen {
			bestMatch = route
			bestLen = len(prefix)
		}
	}

	return bestMatch, bestMatch != nil
}

// ListRoutes returns all registered routes.
func (r *Router) ListRoutes() []config.RouteConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()

	routes := make([]config.RouteConfig, 0, len(r.routes))
	for _, route := range r.routes {
		routes = append(routes, route.Config)
	}
	return routes
}

// ServeHTTP dispatches incoming requests to the appropriate upstream.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	route, found := r.GetRoute(req.URL.Path)
	if !found {
		http.Error(w, `{"error":"no route matched"}`, http.StatusBadGateway)
		return
	}

	// Check allowed methods
	if len(route.Config.Methods) > 0 {
		allowed := false
		for _, m := range route.Config.Methods {
			if strings.EqualFold(m, req.Method) {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
	}

	// Apply per-route timeout
	if route.Config.Timeout > 0 {
		ctx, cancel := context.WithTimeout(req.Context(), route.Config.Timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}

	route.Proxy.ServeHTTP(w, req)
}

// errorHandler handles upstream proxy errors.
func (r *Router) errorHandler(w http.ResponseWriter, req *http.Request, err error) {
	r.logger.Error().Err(err).
		Str("method", req.Method).
		Str("path", req.URL.Path).
		Msg("proxy error")

	http.Error(w, `{"error":"upstream service unavailable"}`, http.StatusBadGateway)
}

// LoadRoutes initializes routes from configuration.
func (r *Router) LoadRoutes(routes []config.RouteConfig) error {
	for _, cfg := range routes {
		if err := r.AddRoute(cfg); err != nil {
			return fmt.Errorf("failed to add route %s: %w", cfg.Path, err)
		}
	}
	return nil
}
