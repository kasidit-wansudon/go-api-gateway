// Package proxy implements a dynamic reverse proxy that routes incoming requests
// to configured upstream services by path and applies the rules of the matched
// route: allowed methods, JWT authentication, rate limit, timeout and circuit
// breaker.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/auth"
	"github.com/kasidit-wansudon/go-api-gateway/internal/circuit"
	"github.com/kasidit-wansudon/go-api-gateway/internal/config"
	"github.com/kasidit-wansudon/go-api-gateway/internal/metrics"
	"github.com/kasidit-wansudon/go-api-gateway/internal/middleware"
	"github.com/kasidit-wansudon/go-api-gateway/internal/ratelimit"
)

// Options are the shared services that routes need. All fields are optional,
// but a route with auth_required cannot be added without a Validator.
type Options struct {
	Validator *auth.Validator
	Recorder  *metrics.Recorder
	// NewLimiter creates the limiter of a route. Defaults to an in-memory
	// token bucket.
	NewLimiter func(route string, rule config.RateLimitRule) ratelimit.Limiter
	// TrustForwardedFor keeps X-Forwarded-* headers sent by the client.
	TrustForwardedFor bool
	// ReadTimeout and WriteTimeout are those of the server. A route without a
	// timeout of its own has to answer before they end the connection.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// Router manages dynamic route registration and reverse proxy dispatch.
type Router struct {
	mu        sync.RWMutex
	routes    map[string]*Route
	logger    zerolog.Logger
	transport http.RoundTripper
	opts      Options
}

// Route represents a single proxy route with its upstream target.
type Route struct {
	Config  config.RouteConfig
	handler http.Handler
	limiter ratelimit.Limiter
}

// NewRouter creates a new reverse proxy router.
func NewRouter(logger zerolog.Logger, opts Options) *Router {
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
	}

	if opts.NewLimiter == nil {
		opts.NewLimiter = func(_ string, rule config.RateLimitRule) ratelimit.Limiter {
			return ratelimit.NewTokenBucket(rule.Rate, rule.Burst, rule.Window)
		}
	}

	return &Router{
		routes:    make(map[string]*Route),
		logger:    logger,
		transport: transport,
		opts:      opts,
	}
}

// AddRoute registers a new route, replacing a route with the same path.
func (r *Router) AddRoute(cfg config.RouteConfig) error {
	route, err := r.newRoute(cfg)
	if err != nil {
		return err
	}

	r.mu.Lock()
	r.routes[cfg.Path] = route
	r.mu.Unlock()

	r.logRoute(cfg)
	return nil
}

// newRoute builds the handler chain of a route:
// methods -> auth -> rate limit -> timeout -> circuit breaker -> upstream.
func (r *Router) newRoute(cfg config.RouteConfig) (*Route, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.AuthRequired && (r.opts.Validator == nil || !r.opts.Validator.Configured()) {
		return nil, errors.New("auth_required needs auth.jwt_secret to be set")
	}
	target, err := url.Parse(cfg.Upstream)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream URL %q: %w", cfg.Upstream, err)
	}

	transport := r.transport
	if cfg.Timeout == 0 {
		transport = answerTimeout{next: transport, timeout: r.defaultTimeout()}
	}
	transport = bodyTransport{next: transport}
	if cfg.CircuitBreaker.Enabled {
		transport = &breakerTransport{
			next:     transport,
			breaker:  circuit.NewBreaker(cfg.CircuitBreaker.MaxFailures, cfg.CircuitBreaker.ResetTimeout),
			recorder: r.opts.Recorder,
			route:    cfg.Path,
		}
	}

	route := &Route{Config: cfg}
	route.handler = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			if cfg.StripPrefix {
				stripPrefix(pr.Out.URL, cfg.Path)
			}
			pr.SetURL(target)
			if r.opts.TrustForwardedFor {
				pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			}
			pr.SetXForwarded()
			if r.opts.TrustForwardedFor {
				// The proxy in front knows whether the client came with HTTPS.
				for _, name := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
					if v := pr.In.Header.Get(name); v != "" {
						pr.Out.Header.Set(name, v)
					}
				}
			}
			pr.Out.Header.Set("X-Gateway-Request-Time", time.Now().UTC().Format(time.RFC3339Nano))
		},
		ModifyResponse: func(resp *http.Response) error {
			for _, name := range ownHeaders {
				resp.Header.Del(name)
			}
			return nil
		},
		ErrorLog: log.New(r.logger, "", 0), // answers that break off half way
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			r.handleError(w, req, cfg, err)
		},
	}

	if cfg.Timeout > 0 {
		route.handler = withTimeout(route.handler, cfg.Timeout)
	} else if wait := r.defaultTimeout(); r.opts.ReadTimeout <= 0 || wait < r.opts.ReadTimeout {
		route.handler = withBodyDeadline(route.handler, wait)
	}
	if cfg.RateLimit.Enabled {
		route.limiter = r.opts.NewLimiter(cfg.Path, cfg.RateLimit)
		route.handler = middleware.RateLimit(route.limiter, r.clientKey)(route.handler)
	}
	if cfg.AuthRequired {
		route.handler = r.opts.Validator.Middleware(route.handler)
	}
	return route, nil
}

// ownHeaders are set by the gateway for every answer. The same header from the
// upstream would be a second value, and browsers refuse two allowed origins.
var ownHeaders = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers",
	"Access-Control-Max-Age",
	"X-Request-Id",
}

// clientKey identifies the client of a route limit: the token's subject when the
// request is authenticated, its address otherwise.
func (r *Router) clientKey(req *http.Request) string {
	if claims, ok := auth.ClaimsFromContext(req.Context()); ok && claims.Subject != "" {
		return "sub:" + claims.Subject
	}
	return "ip:" + middleware.ClientIP(req, r.opts.TrustForwardedFor)
}

// stripPrefix removes the route path from the URL, also in its escaped form.
func stripPrefix(u *url.URL, prefix string) {
	prefix = strings.TrimSuffix(prefix, "/")
	u.Path = ensureSlash(strings.TrimPrefix(u.Path, prefix))
	if u.RawPath != "" {
		u.RawPath = ensureSlash(strings.TrimPrefix(u.RawPath, prefix))
	}
}

func ensureSlash(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

// withTimeout limits a request, and moves the server's deadlines so that a route may
// take longer than server.read_timeout and server.write_timeout.
func withTimeout(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		withBodyDeadline(next, timeout).ServeHTTP(w, req.WithContext(ctx))
	})
}

// withBodyDeadline ends waiting for the body of the client a little after the
// timeout, which has to be the one that is noticed.
func withBodyDeadline(next http.Handler, timeout time.Duration) http.Handler {
	timeout += min(timeout/50, 100*time.Millisecond)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Body != nil && req.Body != http.NoBody {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
		}
		next.ServeHTTP(w, req)
	})
}

// defaultTimeout is how long a route without a timeout waits for the upstream to
// begin its answer: a little less than the server's write timeout, so that the
// client still gets an answer from the gateway.
func (r *Router) defaultTimeout() time.Duration {
	limit := r.opts.WriteTimeout
	if limit <= 0 {
		return 30 * time.Second
	}
	return limit - min(limit/10, time.Second)
}

// answerTimeout limits the time until the upstream begins to answer, but not the
// answer itself: event streams and WebSockets stay open.
type answerTimeout struct {
	next    http.RoundTripper
	timeout time.Duration
}

func (t answerTimeout) RoundTrip(req *http.Request) (*http.Response, error) {
	// The context ends with that of the request, at the latest when it is answered.
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(t.timeout, func() { cancel(context.DeadlineExceeded) })
	resp, err := t.next.RoundTrip(req.WithContext(ctx))
	if !timer.Stop() && req.Context().Err() == nil {
		if err == nil {
			_ = resp.Body.Close()
		}
		return nil, context.DeadlineExceeded
	}
	if err != nil {
		cancel(err)
	}
	return resp, err
}

// errUpstreamStatus marks a 5xx answer as a failure for the circuit breaker.
var errUpstreamStatus = errors.New("upstream answered with a server error")

// breakerTransport sends requests through a circuit breaker. Connection errors,
// timeouts and 5xx answers count as failures, broken or slow requests do not.
type breakerTransport struct {
	next     http.RoundTripper
	breaker  *circuit.Breaker
	recorder *metrics.Recorder
	route    string
}

func (t *breakerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var resp *http.Response
	err := t.breaker.Execute(func() error {
		var err error
		resp, err = t.next.RoundTrip(req)
		if err == nil && resp.StatusCode >= http.StatusInternalServerError {
			return errUpstreamStatus
		}
		return err
	})
	if t.recorder != nil {
		t.recorder.SetCircuitState(t.route, int(t.breaker.CurrentState()))
	}
	if errors.Is(err, errUpstreamStatus) {
		return resp, nil
	}
	return resp, err
}

// RemoveRoute unregisters a route by path and reports whether it existed.
func (r *Router) RemoveRoute(path string) bool {
	r.mu.Lock()
	_, ok := r.routes[path]
	delete(r.routes, path)
	r.mu.Unlock()

	if ok {
		r.logger.Info().Str("path", path).Msg("route removed")
	}
	return ok
}

// GetRoute returns the route matching the given request path.
// A route matches its own path and everything below it: /users matches /users/1
// but not /users-export.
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
		if len(prefix) > bestLen && matchesPrefix(path, prefix) {
			bestMatch = route
			bestLen = len(prefix)
		}
	}

	return bestMatch, bestMatch != nil
}

func matchesPrefix(path, prefix string) bool {
	return strings.HasPrefix(path, prefix) &&
		(len(path) == len(prefix) || strings.HasSuffix(prefix, "/") || path[len(prefix)] == '/')
}

// RouteLabel returns the path of the matching route for logs and metrics.
func (r *Router) RouteLabel(req *http.Request) string {
	if route, ok := r.GetRoute(req.URL.Path); ok {
		return route.Config.Path
	}
	return "unmatched"
}

// ListRoutes returns all registered routes, sorted by path.
func (r *Router) ListRoutes() []config.RouteConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()

	routes := make([]config.RouteConfig, 0, len(r.routes))
	for _, route := range r.routes {
		routes = append(routes, route.Config)
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Path < routes[j].Path })
	return routes
}

// ambiguousPath reports whether an upstream that tidies paths could read p as the
// path of another route than the gateway does: /files/x/../secret or /files//secret
// must not get past the rules of a route /files/secret. Some servers also read \ as /
// and drop what follows a semicolon in a segment.
func (r *Router) ambiguousPath(p string) bool {
	segments := strings.Split(strings.ReplaceAll(p, `\`, "/"), "/")
	for i, segment := range segments {
		segments[i], _, _ = strings.Cut(segment, ";")
		if segments[i] == "." || segments[i] == ".." {
			return true
		}
	}
	tidy := strings.Join(segments, "/")
	if tidy == p && !strings.Contains(p, "//") {
		return false
	}
	clean := path.Clean(tidy)
	if strings.HasSuffix(tidy, "/") && clean != "/" {
		clean += "/"
	}
	asSent, _ := r.GetRoute(p)
	tidied, _ := r.GetRoute(clean)
	return asSent != tidied
}

// ServeHTTP dispatches incoming requests to the appropriate upstream.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.ambiguousPath(req.URL.Path) {
		middleware.WriteError(w, http.StatusBadRequest, "path must not contain . or .. segments or lead to another route")
		return
	}
	route, found := r.GetRoute(req.URL.Path)
	if !found {
		middleware.WriteError(w, http.StatusNotFound, "no route matched")
		return
	}

	if len(route.Config.Methods) > 0 && !methodAllowed(route.Config.Methods, req.Method) {
		w.Header().Set("Allow", strings.Join(route.Config.Methods, ", "))
		middleware.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	route.handler.ServeHTTP(w, req)
}

func methodAllowed(methods []string, method string) bool {
	for _, m := range methods {
		if strings.EqualFold(m, method) {
			return true
		}
	}
	return false
}

// handleError answers requests that got no response from the upstream.
func (r *Router) handleError(w http.ResponseWriter, req *http.Request, cfg config.RouteConfig, err error) {
	status, kind, message := http.StatusBadGateway, "connection", "upstream service unavailable"
	switch {
	case errors.Is(err, circuit.ErrCircuitOpen):
		status, kind, message = http.StatusServiceUnavailable, "circuit_open", "upstream temporarily disabled after repeated failures"
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(cfg.CircuitBreaker.ResetTimeout.Seconds()))))
	case errors.Is(err, errBrokenBody):
		status, kind, message = http.StatusBadRequest, "client_body", "request body could not be read"
	case errors.Is(err, errSlowBody):
		status, kind, message = http.StatusRequestTimeout, "client_timeout", "request body took too long"
	case errors.Is(err, context.DeadlineExceeded):
		status, kind, message = http.StatusGatewayTimeout, "timeout", "upstream timed out"
	case errors.Is(err, context.Canceled):
		kind = "client_closed"
	}

	r.logger.Error().Err(err).
		Str("method", req.Method).
		Str("path", req.URL.Path).
		Str("upstream", cfg.Upstream).
		Str("type", kind).
		Msg("proxy error")
	if r.opts.Recorder != nil {
		r.opts.Recorder.RecordUpstreamError(cfg.Upstream, kind)
	}

	middleware.WriteError(w, status, message)
}

// LoadRoutes replaces all routes with the given ones. Nothing changes when one of
// them is invalid. Routes whose configuration is unchanged keep their rate limit
// and circuit breaker state.
func (r *Router) LoadRoutes(routes []config.RouteConfig) error {
	r.mu.RLock()
	current := r.routes
	next := make(map[string]*Route, len(routes))
	for _, cfg := range routes {
		if old, ok := current[cfg.Path]; ok && reflect.DeepEqual(old.Config, cfg) {
			next[cfg.Path] = old
		}
	}
	r.mu.RUnlock()

	for _, cfg := range routes {
		if _, kept := next[cfg.Path]; kept {
			continue
		}
		route, err := r.newRoute(cfg)
		if err != nil {
			return fmt.Errorf("failed to add route %s: %w", cfg.Path, err)
		}
		next[cfg.Path] = route
	}

	r.mu.Lock()
	r.routes = next
	r.mu.Unlock()

	for _, cfg := range routes {
		r.logRoute(cfg)
	}
	return nil
}

// CleanupLimiters drops in-memory rate limit entries not used within ttl.
func (r *Router) CleanupLimiters(ttl time.Duration) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, route := range r.routes {
		if c, ok := route.limiter.(ratelimit.Cleaner); ok {
			c.Cleanup(ttl)
		}
	}
}

func (r *Router) logRoute(cfg config.RouteConfig) {
	r.logger.Info().
		Str("path", cfg.Path).
		Str("upstream", cfg.Upstream).
		Bool("strip_prefix", cfg.StripPrefix).
		Bool("auth_required", cfg.AuthRequired).
		Msg("route registered")
}
