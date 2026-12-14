package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }
func TestPauseExcludedFromActiveBudgetButNotAbsoluteDeadline(t *testing.T) {
	for _, absolute := range []bool{false, true} {
		name := "active-only"
		if absolute {
			name = "absolute-deadline"
		}
		t.Run(name, func(t *testing.T) {
			clock := &testClock{now: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)}
			m := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				if r.Messages[len(r.Messages)-1].Text == "fact" {
					return ModelResponse{Text: "done", Complete: true}, nil
				}
				return ModelResponse{Text: "ask", Complete: true}, nil
			})
			e, s := newTestEngine(t, EngineConfig{Clock: clock, Models: map[string]Model{"main": m}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
			budget := Budget{ActiveDuration: time.Second}
			if absolute {
				budget.Deadline = clock.Now().Add(time.Minute)
			}
			h := start(t, s, Input{Goal: "goal", Budget: budget})
			b := await(t, h)
			clock.advance(time.Hour)
			next, err := e.Signal(context.Background(), h.RunID(), Signal{ID: "input", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalInput, Text: "fact"})
			if err != nil {
				t.Fatal(err)
			}
			end := await(t, next)
			if absolute {
				if end.Run.State != Suspended || end.Run.Reason != ReasonBudget {
					t.Fatal(end.Run)
				}
			} else if end.Run.State != Completed || end.Run.Counters.ActiveDuration != 0 {
				t.Fatal(end.Run)
			}
		})
	}
}
func TestExpiredAndMismatchedSignalsCannotResume(t *testing.T) {
	clock := &testClock{now: time.Now().UTC()}
	e, s := newTestEngine(t, EngineConfig{Clock: clock, Models: map[string]Model{"main": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "goal"})
	b := await(t, h)
	sig := Signal{ID: "s", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalInput, Text: "fact", ExpiresAt: clock.Now().Add(-time.Second)}
	if _, err := e.Signal(context.Background(), h.RunID(), sig); !errors.Is(err, ErrSignalExpired) {
		t.Fatal(err)
	}
	sig.ExpiresAt = time.Time{}
	sig.Scope.Subject = "mallory"
	if _, err := e.Signal(context.Background(), h.RunID(), sig); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	sig.Scope = testScope
	sig.Kind = SignalApprove
	if _, err := e.Signal(context.Background(), h.RunID(), sig); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	sig.Kind = SignalInput
	sig.Resolution = &ToolResult{JSON: []byte(`{`)}
	if _, err := e.Signal(context.Background(), h.RunID(), sig); err == nil {
		t.Fatal("accepted invalid resolution JSON")
	}
}
func TestStartContextCancellationIsARequestToStop(t *testing.T) {
	entered := make(chan struct{})
	m := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		close(entered)
		<-ctx.Done()
		return ModelResponse{}, ctx.Err()
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}}, AgentDefinition{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := s.Start(ctx, Input{Goal: "goal"})
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	cancel()
	b := await(t, h)
	if b.Run.State != Cancelled || !b.Run.CancellationRequested {
		t.Fatal(b.Run)
	}
}
