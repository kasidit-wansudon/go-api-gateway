package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kasidit-wansudon/go-api-gateway/internal/circuit"
)

// Failures of the client while it sends its body. They say nothing about the
// upstream, so the circuit breaker does not count them.
var (
	errBrokenBody = fmt.Errorf("request body is broken: %w", circuit.ErrCaller)
	errSlowBody   = fmt.Errorf("request body came too slowly: %w", circuit.ErrCaller)
)

// bodyTransport tells failures of the client's own body from those of the upstream.
type bodyTransport struct {
	next http.RoundTripper
}

func (t bodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return t.next.RoundTrip(req)
	}
	body := &clientBody{ReadCloser: req.Body, start: time.Now()}
	out := *req
	out.Body = body
	resp, err := t.next.RoundTrip(&out)
	if err != nil {
		err = body.explain(err)
	}
	return resp, err
}

// clientBody passes on the body of a client and remembers how reading it went.
type clientBody struct {
	io.ReadCloser
	start time.Time

	mu      sync.Mutex
	reading time.Time     // when the read in progress began, zero without one
	waited  time.Duration // spent in finished reads, waiting for the client
	closed  time.Time
	err     error
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	b.reading = time.Now()
	b.mu.Unlock()

	n, err := b.ReadCloser.Read(p)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed.IsZero() {
		b.waited += time.Since(b.reading)
		b.reading = time.Time{}
	}
	// Reading a closed body fails too, which is nobody's fault.
	if err != nil && err != io.EOF && (b.closed.IsZero() || errors.Is(err, os.ErrDeadlineExceeded)) {
		b.err = err
	}
	return n, err
}

func (b *clientBody) Close() error {
	b.mu.Lock()
	if b.closed.IsZero() {
		b.closed = time.Now()
	}
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

// explain returns the failure of the client if that is why the request failed, and
// err otherwise. A timeout is blamed on the client if it used up more than half of
// the time for sending its body.
func (b *clientBody) explain(err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	end, waited := b.closed, b.waited
	if end.IsZero() {
		end = time.Now()
	}
	if !b.reading.IsZero() {
		waited += end.Sub(b.reading)
	}
	switch {
	case errors.Is(b.err, os.ErrDeadlineExceeded),
		errors.Is(err, context.DeadlineExceeded) && waited > end.Sub(b.start)/2:
		return errSlowBody
	case errors.Is(err, context.Canceled):
		return err
	case b.err != nil:
		return fmt.Errorf("%w (%v)", errBrokenBody, b.err)
	}
	return err
}
