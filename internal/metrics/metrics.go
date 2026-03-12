// Package metrics provides Prometheus metric collection for the API gateway.
package metrics

import (
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Recorder wraps Prometheus metrics for gateway request tracking.
type Recorder struct {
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
			[]string{"upstream"},
		),
	}

	prometheus.MustRegister(
		r.requestsTotal,
		r.requestDuration,
		r.activeRequests,
		r.responseSize,
		r.upstreamErrors,
		r.circuitState,
	)

	return r
}

// RecordRequest records metrics for a completed HTTP request.
func (r *Recorder) RecordRequest(method, path string, status int, duration time.Duration) {
	statusStr := fmt.Sprintf("%d", status)
	r.requestsTotal.WithLabelValues(method, path, statusStr).Inc()
	r.requestDuration.WithLabelValues(method, path).Observe(duration.Seconds())
}

// RecordUpstreamError records an upstream error event.
func (r *Recorder) RecordUpstreamError(upstream, errorType string) {
	r.upstreamErrors.WithLabelValues(upstream, errorType).Inc()
}

// SetCircuitState sets the circuit breaker state gauge for an upstream.
func (r *Recorder) SetCircuitState(upstream string, state int) {
	r.circuitState.WithLabelValues(upstream).Set(float64(state))
}

// Handler returns the Prometheus metrics HTTP handler.
func Handler() http.Handler {
	return promhttp.Handler()
}
