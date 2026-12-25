// Package metrics provides Prometheus metric collection for the API gateway.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Recorder wraps Prometheus metrics for gateway request tracking.
type Recorder struct {
	registry        *prometheus.Registry
	requestsTotal   *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	activeRequests  *prometheus.GaugeVec
	responseSize    *prometheus.HistogramVec
	upstreamErrors  *prometheus.CounterVec
	circuitState    *prometheus.GaugeVec
}

// NewRecorder creates and registers Prometheus metrics.
func NewRecorder(namespace string) *Recorder {
	r := &Recorder{
		registry: prometheus.NewRegistry(),
		requestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "http_requests_total",
				Help:      "Total number of HTTP requests processed.",
			},
			[]string{"method", "path", "status"},
		),
		requestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: namespace,
				Name:      "http_request_duration_seconds",
				Help:      "HTTP request duration in seconds.",
				Buckets:   []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
			},
			[]string{"method", "path"},
		),
		activeRequests: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "http_active_requests",
				Help:      "Number of active HTTP requests.",
			},
			[]string{"method"},
		),
		responseSize: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: namespace,
				Name:      "http_response_size_bytes",
				Help:      "HTTP response size in bytes.",
				Buckets:   prometheus.ExponentialBuckets(100, 10, 7),
			},
			[]string{"method", "path"},
		),
		upstreamErrors: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "upstream_errors_total",
				Help:      "Total number of upstream errors.",
			},
			[]string{"upstream", "error_type"},
		),
		circuitState: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "circuit_breaker_state",
				Help:      "Circuit breaker state (0=closed, 1=open, 2=half-open).",
			},
			[]string{"route"},
		),
	}

	r.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		r.requestsTotal,
		r.requestDuration,
		r.activeRequests,
		r.responseSize,
		r.upstreamErrors,
		r.circuitState,
	)

	return r
}

// RecordRequest records metrics for a completed HTTP request. path should be the
// path of the matched route, not of the request, to keep the number of series small.
func (r *Recorder) RecordRequest(method, path string, status, size int, duration time.Duration) {
	method = methodLabel(method)
	r.requestsTotal.WithLabelValues(method, path, strconv.Itoa(status)).Inc()
	r.requestDuration.WithLabelValues(method, path).Observe(duration.Seconds())
	r.responseSize.WithLabelValues(method, path).Observe(float64(size))
}

// RequestStarted counts a request as active until the returned function is called.
func (r *Recorder) RequestStarted(method string) (done func()) {
	gauge := r.activeRequests.WithLabelValues(methodLabel(method))
	gauge.Inc()
	return gauge.Dec
}

// RecordUpstreamError records an upstream error event.
func (r *Recorder) RecordUpstreamError(upstream, errorType string) {
	r.upstreamErrors.WithLabelValues(upstream, errorType).Inc()
}

// SetCircuitState sets the circuit breaker state gauge of a route.
func (r *Recorder) SetCircuitState(route string, state int) {
	r.circuitState.WithLabelValues(route).Set(float64(state))
}

// Handler returns the Prometheus metrics HTTP handler.
func (r *Recorder) Handler() http.Handler {
	return promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{})
}

// methodLabel maps methods invented by clients to one label.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "OTHER"
}
