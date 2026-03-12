package circuit

import (
	"errors"
	"testing"
	"time"
)

var errUpstream = errors.New("upstream failure")

func TestBreaker_ClosedState(t *testing.T) {
	cb := NewBreaker(3, time.Second)

	if cb.CurrentState() != StateClosed {
		t.Errorf("expected initial state closed, got %s", cb.CurrentState())
	}

	// Successful requests should keep state closed
	err := cb.Execute(func() error { return nil })
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	if cb.CurrentState() != StateClosed {
		t.Errorf("expected state closed after success, got %s", cb.CurrentState())
	}
}

func TestBreaker_OpensAfterMaxFailures(t *testing.T) {
	cb := NewBreaker(3, time.Second)

	// Cause 3 failures to trip the circuit
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return errUpstream })
	}

	if cb.CurrentState() != StateOpen {
		t.Errorf("expected state open after %d failures, got %s", 3, cb.CurrentState())
	}

	// Next request should be blocked immediately
	err := cb.Execute(func() error { return nil })
	if !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("expected ErrCircuitOpen, got %v", err)
	}
}

func TestBreaker_TransitionsToHalfOpen(t *testing.T) {
	cb := NewBreaker(2, 50*time.Millisecond)

	// Trip the circuit
	cb.Execute(func() error { return errUpstream })
	cb.Execute(func() error { return errUpstream })

	if cb.CurrentState() != StateOpen {
		t.Fatalf("expected state open, got %s", cb.CurrentState())
	}

	// Wait for reset timeout
	time.Sleep(60 * time.Millisecond)

	// Next request should transition to half-open and succeed
	err := cb.Execute(func() error { return nil })
	if err != nil {
		t.Errorf("expected nil error in half-open test, got %v", err)
	}

	// After success in half-open, should be closed
	if cb.CurrentState() != StateClosed {
		t.Errorf("expected state closed after half-open success, got %s", cb.CurrentState())
	}
}

func TestBreaker_HalfOpenFailureReopens(t *testing.T) {
	cb := NewBreaker(2, 50*time.Millisecond)

	// Trip the circuit
	cb.Execute(func() error { return errUpstream })
	cb.Execute(func() error { return errUpstream })

	// Wait for reset timeout to enter half-open
	time.Sleep(60 * time.Millisecond)

	// Fail in half-open state — should reopen
	_ = cb.Execute(func() error { return errUpstream })

	if cb.CurrentState() != StateOpen {
		t.Errorf("expected state open after half-open failure, got %s", cb.CurrentState())
	}
}

func TestBreaker_Reset(t *testing.T) {
	cb := NewBreaker(1, time.Hour)

	// Trip the circuit
	cb.Execute(func() error { return errUpstream })

	if cb.CurrentState() != StateOpen {
		t.Fatalf("expected state open, got %s", cb.CurrentState())
	}

	// Manual reset
	cb.Reset()

	if cb.CurrentState() != StateClosed {
		t.Errorf("expected state closed after reset, got %s", cb.CurrentState())
	}

	if cb.Failures() != 0 {
		t.Errorf("expected 0 failures after reset, got %d", cb.Failures())
	}
}

func TestBreaker_FailureCountResets(t *testing.T) {
	cb := NewBreaker(3, time.Second)

	// 2 failures
	cb.Execute(func() error { return errUpstream })
	cb.Execute(func() error { return errUpstream })

	// 1 success should reset failure count
	cb.Execute(func() error { return nil })

	if cb.Failures() != 0 {
		t.Errorf("expected 0 failures after success, got %d", cb.Failures())
	}

	// Need 3 more failures to trip
	cb.Execute(func() error { return errUpstream })
	cb.Execute(func() error { return errUpstream })

	if cb.CurrentState() != StateClosed {
		t.Error("should still be closed after only 2 failures")
	}
}

func TestState_String(t *testing.T) {
	tests := []struct {
		state State
		want  string
	}{
		{StateClosed, "closed"},
		{StateOpen, "open"},
		{StateHalfOpen, "half-open"},
		{State(99), "unknown"},
	}

	for _, tt := range tests {
		if got := tt.state.String(); got != tt.want {
			t.Errorf("State(%d).String() = %q, want %q", tt.state, got, tt.want)
		}
	}
}
