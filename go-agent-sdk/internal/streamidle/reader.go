// Package streamidle bounds how long a streaming response may stay silent.
//
// A streaming provider request has an overall deadline (the SDK budget's
// RequestTimeout). A gateway that accepted the request and then stopped
// sending bytes is otherwise indistinguishable from a model that is slowly
// producing a long answer: both run until the deadline, and every retry pays
// the full wait. Codex handles this with a stream idle timeout; this reader
// gives the SDK adapters the same knob. It is installed only for a positive
// timeout, so the default behaviour of every adapter is unchanged.
package streamidle

import (
	"context"
	"io"
	"sync"
	"time"
)

// Reader fails the body read after timeout without bytes. The first Read arms
// the timer and every returned Read re-arms it, so a stream that keeps sending
// (tokens, keep-alive comments) is never cut. When the timer fires it calls
// cancel — which closes the HTTP body and unblocks the pending Read — and
// records the cause, so the adapter can report it as a retryable provider
// failure instead of a caller cancellation.
type Reader struct {
	r       io.Reader
	timeout time.Duration
	cancel  context.CancelFunc

	mu    sync.Mutex
	timer *time.Timer
	fired bool
}

// New wraps r. timeout must be positive; cancel must close r (a request
// context's CancelFunc does, through the transport).
func New(r io.Reader, timeout time.Duration, cancel context.CancelFunc) *Reader {
	return &Reader{r: r, timeout: timeout, cancel: cancel}
}

func (s *Reader) Read(p []byte) (int, error) {
	s.mu.Lock()
	if s.fired {
		// The body is already closed by cancel; the pending read returns at
		// once with the transport's error, which the adapter replaces.
		s.mu.Unlock()
		return s.r.Read(p)
	}
	if s.timer == nil {
		s.timer = time.AfterFunc(s.timeout, s.onIdle)
	} else {
		s.timer.Reset(s.timeout)
	}
	s.mu.Unlock()
	n, err := s.r.Read(p)
	s.timer.Stop()
	return n, err
}

func (s *Reader) onIdle() {
	s.mu.Lock()
	s.fired = true
	s.mu.Unlock()
	s.cancel()
}

// TimedOut reports whether the idle timer ended the read. The adapter must
// still check the caller's context: a caller cancellation that happens to
// race the timer stays the caller's error.
func (s *Reader) TimedOut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fired
}
