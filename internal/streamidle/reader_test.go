package streamidle

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeBody returns one chunk per send and blocks otherwise. Like a real HTTP
// body it unblocks every pending read with an error once the request context
// is cancelled.
type fakeBody struct {
	ctx chan struct{}
	ch  chan []byte
}

func newFakeBody() *fakeBody {
	return &fakeBody{ctx: make(chan struct{}), ch: make(chan []byte, 8)}
}

func (f *fakeBody) Read(p []byte) (int, error) {
	select {
	case <-f.ctx:
		return 0, errors.New("body closed")
	case chunk := <-f.ch:
		copy(p, chunk)
		return len(chunk), nil
	case <-time.After(5 * time.Second):
		return 0, errors.New("test reader timed out")
	}
}

func TestIdleTimerCancelsASilentStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := newFakeBody()
	go func() {
		<-ctx.Done()
		close(body.ctx)
	}()
	r := New(body, 80*time.Millisecond, cancel)
	body.ch <- []byte("data: x\n\n")
	if _, err := r.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if r.TimedOut() {
		t.Fatal("a read that returned bytes must not count as idle")
	}
	// The provider sends nothing more: the pending read must end through
	// cancel, well before the 5s fallback of the fake body.
	start := time.Now()
	_, err := r.Read(make([]byte, 16))
	if err == nil {
		t.Fatal("expected the idle read to fail")
	}
	if !r.TimedOut() || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("idle must cancel the request context: timed_out=%v ctx=%v", r.TimedOut(), ctx.Err())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle read took %s; the timer did not unblock it", elapsed)
	}
}

func TestActiveStreamIsNeverCut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := newFakeBody()
	go func() {
		<-ctx.Done()
		close(body.ctx)
	}()
	r := New(body, 150*time.Millisecond, cancel)
	for i := 0; i < 6; i++ {
		body.ch <- []byte("data: x\n\n")
		if _, err := r.Read(make([]byte, 64)); err != nil {
			t.Fatal(err)
		}
		// Well under the idle timeout: each returned read re-arms the timer.
		time.Sleep(40 * time.Millisecond)
	}
	if r.TimedOut() || ctx.Err() != nil {
		t.Fatalf("an active stream must not be cut: timed_out=%v ctx=%v", r.TimedOut(), ctx.Err())
	}
}
