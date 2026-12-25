// Package middleware provides common HTTP middleware for the API gateway,
// including logging, CORS, panic recovery, and request ID injection.
package middleware

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/kasidit-wansudon/go-api-gateway/internal/metrics"
)

// Chain applies a sequence of middleware to a handler.
func Chain(h http.Handler, middlewares ...func(http.Handler) http.Handler) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		h = middlewares[i](h)
	}
	return h
}

// WriteError answers with a JSON error body.
func WriteError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// ClientIP returns the address of the client without its port. X-Forwarded-For is
// used only if trustForwarded is set, because any client can send that header. Its
// last entry is the one that the proxy in front of the gateway has added; those
// before it may come from the client.
func ClientIP(r *http.Request, trustForwarded bool) string {
	if trustForwarded {
		// The header may be sent in several lines, which form one list.
		list := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		if last := strings.TrimSpace(list[strings.LastIndex(list, ",")+1:]); last != "" {
			return last
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// RequestID injects a unique request ID into each request via the X-Request-ID header.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" || len(requestID) > 128 {
			requestID = uuid.New().String()
		}

		w.Header().Set("X-Request-ID", requestID)
		r.Header.Set("X-Request-ID", requestID)

		next.ServeHTTP(w, r)
	})
}

// responseWriter wraps http.ResponseWriter to capture the status code.
type responseWriter struct {
	http.ResponseWriter
	status      int
	size        int
	wroteHeader bool
}

func wrapResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{ResponseWriter: w, status: http.StatusOK}
}

func (rw *responseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}
	if code >= 200 || code == http.StatusSwitchingProtocols {
		rw.status = code
		rw.wroteHeader = true
	}
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Write(b []byte) (int, error) {
	rw.wroteHeader = true
	n, err := rw.ResponseWriter.Write(b)
	rw.size += n
	return n, err
}

// Unwrap lets http.ResponseController reach the connection, which streaming
// answers and WebSocket upgrades need.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// finish calls next and then done, also when next panics: the proxy ends an answer
// that broke off half way with a panic, and other panics are answered by Recovery.
func finish(next http.Handler, w *responseWriter, r *http.Request, done func(aborted bool)) {
	aborted := true
	defer func() {
		if aborted && !w.wroteHeader {
			w.status = http.StatusInternalServerError
		}
		done(aborted)
	}()
	next.ServeHTTP(w, r)
	aborted = false
}

// Logging returns a middleware that logs request details using zerolog.
func Logging(logger zerolog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			wrapped := wrapResponseWriter(w)

			finish(next, wrapped, r, func(aborted bool) {
				event, message := logger.Info(), "request completed"
				if aborted {
					event, message = logger.Warn(), "request aborted"
				}
				event.
					Str("method", r.Method).
					Str("path", r.URL.Path).
					Str("remote_addr", r.RemoteAddr).
					Int("status", wrapped.status).
					Dur("duration", time.Since(start)).
					Str("request_id", w.Header().Get("X-Request-ID")).
					Str("user_agent", r.UserAgent()).
					Msg(message)
			})
		})
	}
}

// Recovery returns a middleware that recovers from panics and returns a 500 error.
func Recovery(logger zerolog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
						// The proxy aborts an answer that broke off half way.
						panic(rec)
					}
					logger.Error().
						Str("method", r.Method).
						Str("path", r.URL.Path).
						Str("stack", string(debug.Stack())).
						Interface("panic", rec).
						Msg("panic recovered")

					WriteError(w, http.StatusInternalServerError, "internal server error")
				}
			}()

			next.ServeHTTP(w, r)
		})
	}
}

// CORS returns a middleware that handles Cross-Origin Resource Sharing.
func CORS(allowedOrigins []string, allowedMethods []string) func(http.Handler) http.Handler {
	originsSet := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		originsSet[o] = struct{}{}
	}

	methods := "GET, POST, PUT, DELETE, OPTIONS, PATCH"
	if len(allowedMethods) > 0 {
		methods = ""
		for i, m := range allowedMethods {
			if i > 0 {
				methods += ", "
			}
			methods += m
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			_, wildcard := originsSet["*"]

			if !wildcard {
				w.Header().Add("Vary", "Origin")
			}
			if wildcard || origin == "" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else if _, ok := originsSet[origin]; ok {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}

			w.Header().Set("Access-Control-Allow-Methods", methods)
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID")
			w.Header().Set("Access-Control-Max-Age", "86400")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// RateLimit returns a middleware that applies rate limiting using the provided limiter.
// key names the client a request belongs to.
func RateLimit(limiter interface {
	Allow(key string) (bool, int, time.Time)
}, key func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed, remaining, resetAt := limiter.Allow(key(r))

			w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", resetAt.Unix()))

			if !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(time.Until(resetAt).Seconds())+1))
				WriteError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// Metrics returns a middleware that records request metrics to Prometheus.
// label returns the route a request belongs to.
func Metrics(recorder *metrics.Recorder, label func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			defer recorder.RequestStarted(r.Method)()
			wrapped := wrapResponseWriter(w)
			route := label(r)

			finish(next, wrapped, r, func(bool) {
				recorder.RecordRequest(r.Method, route, wrapped.status, wrapped.size, time.Since(start))
			})
		})
	}
}
