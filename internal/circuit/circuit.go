// Package circuit implements the circuit breaker pattern
// to protect upstream services from cascading failures.
package circuit

import (
	"context"
	"errors"
	"sync"
	"time"
)

// State represents the current state of the circuit breaker.
type State int

const (
	StateClosed   State = iota // Normal operation, requests pass through
	StateOpen                  // Failures exceeded threshold, requests are blocked
	StateHalfOpen              // Testing if upstream has recovered
)

func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

var (
	ErrCircuitOpen = errors.New("circuit breaker is open")
	// ErrCaller marks failures of whoever asked, not of the protected service.
	ErrCaller = errors.New("failure of the caller")
)

// Breaker implements the circuit breaker pattern.
type Breaker struct {
	mu           sync.RWMutex
	state        State
	failures     int
	successes    int
	maxFailures  int
	resetTimeout time.Duration
	lastFailure  time.Time
	halfOpenMax  int // max probe requests in flight in half-open state
	probes       int // probe requests in flight
}

// NewBreaker creates a new circuit breaker.
// maxFailures: number of consecutive failures before opening the circuit.
// resetTimeout: duration to wait before transitioning from open to half-open.
func NewBreaker(maxFailures int, resetTimeout time.Duration) *Breaker {
	return &Breaker{
		state:        StateClosed,
		maxFailures:  maxFailures,
		resetTimeout: resetTimeout,
		halfOpenMax:  1,
	}
}

// Execute runs the given function through the circuit breaker.
// If the circuit is open, it returns ErrCircuitOpen without calling fn.
// An error that wraps context.Canceled means the caller gave up, one that wraps
// ErrCaller that the caller made a mistake; they say nothing about the upstream and
// are counted neither as success nor as failure.
func (b *Breaker) Execute(fn func() error) error {
	probe, ok := b.allowRequest()
	if !ok {
		return ErrCircuitOpen
	}

	err := fn()
	b.record(probe, err)
	return err
}

// allowRequest checks if a request is allowed based on the current state and
// whether it is a probe that decides if the circuit closes again.
func (b *Breaker) allowRequest() (probe, allowed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == StateOpen {
		if time.Since(b.lastFailure) <= b.resetTimeout {
			return false, false
		}
		b.state = StateHalfOpen
		b.successes = 0
		b.probes = 0
	}

	if b.state == StateHalfOpen {
		if b.probes >= b.halfOpenMax {
			return false, false
		}
		b.probes++
		return true, true
	}

	return false, true
}

// record applies the result of a request to the breaker state.
func (b *Breaker) record(probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if probe && b.state == StateHalfOpen {
		b.probes--
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrCaller) {
		return
	}
	if !probe && b.state != StateClosed {
		// Started before the circuit opened: too old to decide anything.
		return
	}

	if err == nil {
		b.failures = 0
		if b.state == StateHalfOpen {
			b.successes++
			if b.successes >= b.halfOpenMax {
				b.state = StateClosed
				b.successes = 0
			}
		}
		return
	}

	b.failures++
	b.lastFailure = time.Now()
	if b.state == StateHalfOpen || b.failures >= b.maxFailures {
		b.state = StateOpen
		b.failures = 0
	}
}

// CurrentState returns the current state of the circuit breaker.
func (b *Breaker) CurrentState() State {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.state
}

// Failures returns the current failure count.
func (b *Breaker) Failures() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.failures
}

// Reset manually resets the circuit breaker to closed state.
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = StateClosed
	b.failures = 0
	b.successes = 0
	b.probes = 0
}
