package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type boundaryCountingStore struct {
	*MemoryStore
	loads     atomic.Int64
	reads     atomic.Int64
	read      chan struct{}
	once      sync.Once
	afterRead func()
}

func (s *boundaryCountingStore) Load(ctx context.Context) (State, error) {
	s.loads.Add(1)
	return s.MemoryStore.Load(ctx)
}
func (s *boundaryCountingStore) LoadBoundary(ctx context.Context, segment SegmentID) (Boundary, bool, error) {
	s.reads.Add(1)
	b, ok, err := s.MemoryStore.LoadBoundary(ctx, segment)
	s.once.Do(func() {
		if s.read != nil {
			close(s.read)
		}
		if s.afterRead != nil {
			s.afterRead()
		}
	})
	return b, ok, err
}
func boundaryTestHandle(store Store) *RunHandle {
	return &RunHandle{engine: &Engine{cfg: EngineConfig{Store: store}, runErrors: map[RunID]error{}}, runID: "run", segment: "segment"}
}
func waitBoundaryResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("boundary observer failed to wake")
		return nil
	}
}

func TestV04AwaitBoundaryNoIdlePollingAndUnrelatedCommit(t *testing.T) {
	s := &boundaryCountingStore{MemoryStore: NewMemoryStore(), read: make(chan struct{})}
	h := boundaryTestHandle(s)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		b, err := h.awaitBoundary(ctx)
		if err == nil && b.Run.ID != "run" {
			err = errors.New("wrong boundary")
		}
		done <- err
	}()
	<-s.read
	if err := s.Update(ctx, func(st *State) error { st.Boundaries["other"] = Boundary{SegmentID: "other"}; return nil }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if n := s.reads.Load(); n != 1 {
		t.Fatalf("idle/unrelated reads = %d, want one initial narrow read", n)
	}
	if n := s.loads.Load(); n != 0 {
		t.Fatalf("full State loaded %d times", n)
	}
	if err := s.Update(ctx, func(st *State) error {
		st.Boundaries["segment"] = Boundary{Run: Run{ID: "run", State: Completed}, SegmentID: "segment"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := waitBoundaryResult(t, done); err != nil {
		t.Fatal(err)
	}
	if len(s.boundaries.Keys()) != 0 {
		t.Fatal("completed observer leaked subscription")
	}
}

func TestV04AwaitBoundaryReadRegisterRace(t *testing.T) {
	s := &boundaryCountingStore{MemoryStore: NewMemoryStore()}
	s.afterRead = func() {
		if err := s.Update(context.Background(), func(st *State) error {
			st.Boundaries["segment"] = Boundary{Run: Run{ID: "run"}, SegmentID: "segment"}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := boundaryTestHandle(s).awaitBoundary(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestV04AwaitBoundaryErrorAndCloseWake(t *testing.T) {
	for _, which := range []string{"actor-error", "scheduler-error", "engine-close", "store-close", "observer-cancel"} {
		t.Run(which, func(t *testing.T) {
			s := &boundaryCountingStore{MemoryStore: NewMemoryStore(), read: make(chan struct{})}
			h := boundaryTestHandle(s)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := h.awaitBoundary(ctx); done <- err }()
			<-s.read
			want := errors.New("injected actor failure")
			switch which {
			case "actor-error":
				h.engine.mu.Lock()
				h.engine.runErrors[h.runID] = want
				h.engine.mu.Unlock()
				h.engine.notifyObserverErrors(h.runID)
			case "scheduler-error":
				h.engine.mu.Lock()
				h.engine.schedulerErr = want
				h.engine.mu.Unlock()
				h.engine.notifyObserverErrors()
			case "engine-close":
				want = ErrClosed
				h.engine.mu.Lock()
				h.engine.closed = true
				h.engine.mu.Unlock()
				h.engine.notifyObserverErrors()
			case "store-close":
				want = ErrClosed
				_ = s.Close()
			case "observer-cancel":
				want = context.Canceled
				cancel()
			}
			if err := waitBoundaryResult(t, done); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if len(s.boundaries.Keys()) != 0 {
				t.Fatal("observer leaked boundary subscription")
			}
		})
	}
}

func TestV04MemoryBoundaryIsolationAndRollback(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	wake, off := s.WatchBoundary("s")
	defer off()
	boom := errors.New("rollback")
	if err := s.Update(ctx, func(st *State) error { st.Boundaries["s"] = Boundary{SegmentID: "s"}; return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	select {
	case <-wake:
		t.Fatal("rollback published wake")
	default:
	}
	cancelled, cancel := context.WithCancel(ctx)
	if err := s.Update(cancelled, func(st *State) error { st.Boundaries["s"] = Boundary{SegmentID: "s"}; cancel(); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-wake:
		t.Fatal("cancelled commit published wake")
	default:
	}
	if err := s.Update(ctx, func(st *State) error {
		st.Boundaries["s"] = Boundary{SegmentID: "s", Run: Run{Messages: []Message{{Text: "original", JSON: []byte(`{"ok":true}`)}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("committed boundary failed to notify")
	}
	b, ok, err := s.LoadBoundary(ctx, "s")
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	b.Run.Messages[0].Text = "mutated"
	b.Run.Messages[0].JSON[0] = 'x'
	b2, _, _ := s.LoadBoundary(ctx, "s")
	if b2.Run.Messages[0].Text != "original" || string(b2.Run.Messages[0].JSON) != `{"ok":true}` {
		t.Fatal("narrow read leaked mutable state")
	}
}

func TestV04AwaitBoundaryYieldedActorDoesNotSpin(t *testing.T) {
	s := &boundaryCountingStore{MemoryStore: NewMemoryStore(), read: make(chan struct{})}
	h := boundaryTestHandle(s)
	c := &controller{done: make(chan struct{})}
	close(c.done)
	h.controller = c
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := h.awaitBoundary(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if n := s.reads.Load(); n > 2 {
		t.Fatalf("yielded actor caused spin: %d reads", n)
	}
}
