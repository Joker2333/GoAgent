package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testScope = Scope{Namespace: "test", Subject: "alice"}

func allowAll(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
	return AuthorizationDecision{Decision: Allow, Basis: "test"}, nil
}
func finalModel(text string) Model {
	return ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Text: text, Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
}
func newTestEngine(t *testing.T, cfg EngineConfig, def AgentDefinition) (*Engine, *Session) {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = NewMemoryStore()
	}
	if cfg.Models == nil {
		cfg.Models = map[string]Model{"main": finalModel("done")}
	}
	if cfg.Authorizer == nil {
		cfg.Authorizer = AuthorizerFunc(allowAll)
	}
	e, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if def.ID == "" {
		def.ID = "agent"
	}
	if def.Version == "" {
		def.Version = "1"
	}
	if def.Model == "" {
		def.Model = "main"
	}
	if err = e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "session", Scope: testScope, AgentID: def.ID, AgentVersion: def.Version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return e, s
}
func await(t *testing.T, h *RunHandle) Boundary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func start(t *testing.T, s *Session, in Input) *RunHandle {
	t.Helper()
	h, err := s.Start(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func TestTransitions(t *testing.T) {
	states := []RunState{Created, Running, Suspended, Cancelling, Completed, Failed, Cancelled}
	for _, from := range states {
		for _, to := range states {
			r := Run{State: from}
			err := transition(&r, to)
			if from.Terminal() && err == nil {
				t.Fatalf("terminal transition %s -> %s", from, to)
			}
			if (err == nil) != validTransition(from, to) {
				t.Fatal("inconsistent transition")
			}
		}
	}
}
func TestAdmissionIdempotencyAndSingleSession(t *testing.T) {
	gate := make(chan struct{})
	model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		select {
		case <-gate:
			return ModelResponse{Text: "ok", Complete: true}, nil
		case <-ctx.Done():
			return ModelResponse{}, ctx.Err()
		}
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{ID: "one", Goal: "goal"})
	dup, err := s.Start(context.Background(), Input{ID: "one", Goal: "goal"})
	if err != nil || dup.RunID() != h.RunID() {
		t.Fatalf("idempotent admission %v", err)
	}
	if _, err = s.Start(context.Background(), Input{ID: "two", Goal: "other"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("want busy got %v", err)
	}
	if _, err = s.Start(context.Background(), Input{ID: "one", Goal: "changed"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict %v", err)
	}
	close(gate)
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatal(b.Run.State)
	}
	if _, err = e.Inspect(context.Background(), h.RunID(), Scope{Namespace: "other", Subject: "alice"}); !errors.Is(err, ErrNotFound) {
		t.Fatal("scope leak")
	}
}

type inputStrategy struct{}

func (inputStrategy) Decide(_ context.Context, dc DecisionContext, r ModelResponse) (Decision, error) {
	if r.Text == "ask" {
		return Decision{NeedInput: "provide fact"}, nil
	}
	return Decision{Final: dc.Goal + ": " + r.Text}, nil
}
func TestSignalsOldHandleAndDefensiveCopies(t *testing.T) {
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Text: "ask", Complete: true}, nil
		}
		return ModelResponse{Text: r.Messages[len(r.Messages)-1].Text, Complete: true}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "original"})
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonInput {
		t.Fatal(b.Run)
	}
	e := s.engine
	sig := Signal{ID: "answer", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalInput, Text: "fact"}
	bad := sig
	bad.Checkpoint--
	if _, err := e.Signal(context.Background(), h.RunID(), bad); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	next, err := e.Signal(context.Background(), h.RunID(), sig)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.Signal(context.Background(), h.RunID(), sig)
	if err != nil || next.SegmentID() != again.SegmentID() {
		t.Fatalf("duplicate signal %v", err)
	}
	if next.SegmentID() == h.SegmentID() {
		t.Fatal("segment unchanged")
	}
	if b2 := await(t, h); b2.Run.State != Suspended {
		t.Fatal("old handle followed new segment")
	}
	end := await(t, next)
	if end.Run.State != Completed || end.Run.Result.Text != "original: fact" {
		t.Fatal(end.Run)
	}
	snapshot, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Messages[0].Text = "mutated"
	snapshot2, _ := s.Snapshot(context.Background())
	if snapshot2.Messages[0].Text == "mutated" {
		t.Fatal("snapshot leaked mutable slice")
	}
}
func TestConcurrentSignalsCommitOnce(t *testing.T) {
	model := finalModel("ask")
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "goal"})
	b := await(t, h)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.Signal(context.Background(), h.RunID(), Signal{ID: fmt.Sprint(i), RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalInput, Text: "answer"})
			if err == nil {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d racing signals won", wins.Load())
	}
}
func TestAwaitAndSubscriptionDoNotCancel(t *testing.T) {
	release := make(chan struct{})
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		<-release
		return ModelResponse{Text: "done", Complete: true}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{Goal: "goal"})
	sub, err := h.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err = h.AwaitBoundary(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	r, _ := e.Inspect(context.Background(), h.RunID(), testScope)
	if r.State != Running {
		t.Fatal("observer cancelled execution")
	}
	close(release)
	if await(t, h).Run.State != Completed {
		t.Fatal("not completed")
	}
}
func callThenFinal(tool string) Model {
	return ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		for _, m := range r.Messages {
			if m.Role == "tool" {
				return ModelResponse{Text: "done", Complete: true}, nil
			}
		}
		return ModelResponse{Calls: []ToolCall{{ID: "call", Name: tool, Arguments: json.RawMessage(`{}`)}}, Complete: true}, nil
	})
}
func TestCancelNoncooperativeToolDoesNotLie(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		close(entered)
		<-release
		return ToolResult{Text: "committed"}, nil
	}}
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}})
	h := start(t, s, Input{Goal: "write"})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("not dispatched")
	}
	if err := e.RequestCancel(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	r, _ := e.Inspect(context.Background(), h.RunID(), testScope)
	if r.State != Cancelling {
		t.Fatalf("falsely settled: %s", r.State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := h.AwaitBoundary(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("tool incorrectly reported stopped %v", err)
	}
	if _, err := s.Start(context.Background(), Input{Goal: "conflict"}); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	close(release)
	b := await(t, h)
	if b.Run.State != Cancelled {
		t.Fatal(b.Run)
	}
	ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
	if len(ops) != 1 || ops[0].State != Succeeded {
		t.Fatal(ops)
	}
}
func TestPauseAtSafeBoundary(t *testing.T) {
	entered := make(chan struct{})
	model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		close(entered)
		<-ctx.Done()
		return ModelResponse{}, ctx.Err()
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{Goal: "goal"})
	<-entered
	if err := e.RequestPause(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonPause {
		t.Fatal(b.Run)
	}
}
func TestTruncatedResponseCannotExecute(t *testing.T) {
	var executed atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "x", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) { executed.Add(1); return ToolResult{}, nil }}
	m := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Calls: []ToolCall{{ID: "x", Name: "x", Arguments: json.RawMessage(`{}`)}}, Usage: Usage{InputTokens: 13}}, ErrStreamIncomplete
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "x", Version: "1"}}})
	b := await(t, start(t, s, Input{Goal: "goal"}))
	if b.Run.State != Failed || executed.Load() != 0 || b.Run.Counters.Usage.InputTokens != 13 {
		t.Fatal(b.Run)
	}
}
func TestModelTimeoutAndTokenBudget(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		m := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			<-ctx.Done()
			return ModelResponse{}, ctx.Err()
		})
		_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}}, AgentDefinition{})
		b := await(t, start(t, s, Input{Goal: "goal", Budget: Budget{RequestTimeout: 10 * time.Millisecond}}))
		if b.Run.State != Failed || !b.Run.Counters.Usage.Unknown {
			t.Fatal(b.Run)
		}
	})
	t.Run("reservation", func(t *testing.T) {
		_, s := newTestEngine(t, EngineConfig{}, AgentDefinition{})
		b := await(t, start(t, s, Input{Goal: "goal", Budget: Budget{Tokens: 1}}))
		if b.Run.Reason != ReasonBudget || b.Run.Counters.ModelRequests != 0 {
			t.Fatal(b.Run)
		}
	})
}
func TestIndependentSupervisorBudgetAndEvidence(t *testing.T) {
	var verified atomic.Int32
	main := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if r.Purpose != "main" {
			t.Error("wrong main purpose")
		}
		return ModelResponse{Text: "answer", Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 2}}, nil
	})
	super := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		verified.Add(1)
		if len(r.Tools) != 0 || len(r.Messages) != 1 {
			t.Error("supervisor received global context or tools")
		}
		var evidence EvidenceBundle
		if err := json.Unmarshal([]byte(r.Messages[0].Text), &evidence); err != nil || evidence.Goal != "goal" || evidence.Final != "answer" {
			t.Error("bad evidence", err)
		}
		return ModelResponse{Text: `{"kind":"pass","reason":"checked answer"}`, Complete: true, Usage: Usage{InputTokens: 8, OutputTokens: 3}}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": main, "independent": super}}, AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "independent", Acceptance: []string{"correct"}})
	h := start(t, s, Input{Goal: "goal"})
	b := await(t, h)
	if b.Run.Result.Verification != "verified" || b.Run.Counters.ModelRequests != 2 || b.Run.Counters.Usage.Tokens() != 23 || verified.Load() != 1 {
		t.Fatal(b.Run)
	}
	requests, err := e.Requests(context.Background(), h.RunID(), testScope)
	if err != nil || len(requests) != 2 || requests[0].SnapshotDigest == "" {
		t.Fatal(requests, err)
	}
}
func TestSupervisorFailureStrictlySuspends(t *testing.T) {
	super := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{}, errors.New("unavailable")
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("answer"), "super": super}}, AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "super"})
	b := await(t, start(t, s, Input{Goal: "goal"}))
	if b.Run.State != Suspended || b.Run.Reason != ReasonSupervisor || b.Run.Result.Verification == "verified" {
		t.Fatal(b.Run)
	}
}
func TestVerifierReplanPreservesGoalAndNoProgress(t *testing.T) {
	var checks atomic.Int32
	v := VerifierFunc(func(_ context.Context, b EvidenceBundle) (Verdict, error) {
		if b.Goal != "unchanged original" {
			t.Error("goal changed")
		}
		checks.Add(1)
		return Verdict{Kind: Replan, Reason: "evidence insufficient", Checklist: []string{"get actual evidence"}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Verifier: v}, AgentDefinition{Supervision: StrictSupervision, MaxCorrections: 2})
	b := await(t, start(t, s, Input{Goal: "unchanged original"}))
	if b.Run.State != Suspended || b.Run.Reason != ReasonNoProgress || b.Run.ChecklistVersion != 3 || checks.Load() != 2 {
		t.Fatal(b.Run)
	}
}
func TestDefinitionIsFrozen(t *testing.T) {
	d := AgentDefinition{Acceptance: []string{"original"}}
	_, s := newTestEngine(t, EngineConfig{}, d)
	d.Acceptance[0] = "mutated"
	h := start(t, s, Input{Goal: "goal"})
	b := await(t, h)
	if b.Run.Definition.Acceptance[0] != "original" {
		t.Fatal("definition leaked")
	}
}
func TestSlowSubscriberReportsLag(t *testing.T) {
	_, s := newTestEngine(t, EngineConfig{EventBuffer: 1}, AgentDefinition{})
	h := start(t, s, Input{Goal: "goal"})
	await(t, h)
	sub, err := h.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	select {
	case err := <-sub.Errors:
		var lag *LagError
		if !errors.As(err, &lag) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing lag")
	}
	if _, err = h.Subscribe(context.Background(), Cursor(1<<60)); !errors.Is(err, ErrCursorExpired) {
		t.Fatal(err)
	}
}
func TestMemoryStoreRollbackAndCopies(t *testing.T) {
	m := NewMemoryStore()
	defer m.Close()
	sentinel := errors.New("rollback")
	if err := m.Update(context.Background(), func(s *State) error { s.Sessions["x"] = SessionRecord{ID: "x"}; return sentinel }); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	st, _ := m.Load(context.Background())
	if len(st.Sessions) != 0 {
		t.Fatal("rollback failed")
	}
	if err := m.Update(context.Background(), func(s *State) error {
		s.Sessions["x"] = SessionRecord{ID: "x", Messages: []Message{{Text: "original"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Load(context.Background())
	x := st.Sessions["x"]
	x.Messages[0].Text = "bad"
	st2, _ := m.Load(context.Background())
	if st2.Sessions["x"].Messages[0].Text != "original" {
		t.Fatal("mutable store view")
	}
}

// The default clock never steps back inside one engine, even when two
// readings land in the same wall-clock tick or the host clock is corrected.
func TestMonotonicClockNeverMovesBackwards(t *testing.T) {
	c := &monotonicClock{}
	prev := c.Now()
	for i := 0; i < 20000; i++ {
		now := c.Now()
		if !now.After(prev) {
			t.Fatalf("reading %d did not advance: %v then %v", i, prev, now)
		}
		prev = now
	}
}
