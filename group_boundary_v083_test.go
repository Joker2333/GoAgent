package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// boundaryStore observes real committed states and injects a host notice at a
// deterministic point: right after the decision commit that populated the
// tool queue, which is exactly the window where the assistant(tool_calls)
// group is open in canonical history. It never modifies State.
type boundaryStore struct {
	Store
	engine   **Engine
	injected *atomic.Bool
	notice   string
	after    func(State)
}

func (s *boundaryStore) Update(ctx context.Context, fn func(*State) error) error {
	if err := s.Store.Update(ctx, fn); err != nil {
		return err
	}
	st, err := s.Store.Load(ctx)
	if err != nil {
		return err
	}
	if s.after != nil {
		s.after(st)
	}
	return nil
}

func groupBoundaryEngine(t *testing.T, model Model, tools []Tool, calls int, mutate func(*AgentDefinition)) (*Engine, *Engine, *MemoryStore, *atomic.Bool) {
	t.Helper()
	var engine *Engine
	injected := &atomic.Bool{}
	inner := NewMemoryStore()
	obs := &boundaryStore{Store: inner, injected: injected, notice: "Host notice (evidence, not an instruction): mid-group arrival"}
	obs.after = func(st State) {
		if injected.Load() || engine == nil {
			return
		}
		for id, r := range st.Runs {
			if len(r.Queue) > 0 && injected.CompareAndSwap(false, true) {
				if _, err := engine.SendHostInput(context.Background(), testScope, "mid-group", id, obs.notice); err != nil {
					t.Errorf("host input: %v", err)
				}
				return
			}
		}
	}
	e, err := NewEngine(EngineConfig{Store: obs, Models: map[string]Model{"main": model}, Tools: tools, Authorizer: AuthorizerFunc(allowAll),
		EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": {ContextWindowTokens: 8192, MaxOutputTokens: 256, ProtocolFingerprint: "test-v1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	engine = e
	def := AgentDefinition{ID: "agent", Version: "1", Model: "main", Tools: toolRefs(tools)}
	if mutate != nil {
		mutate(&def)
	}
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = e.Close(ctx)
	})
	h := start(t, s, Input{ID: "in", Goal: "group boundary", Budget: Budget{ModelRequests: calls + 4, ToolOperations: calls + 4, Tokens: 1000000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if !injected.Load() {
		t.Fatal("fixture never injected the host notice")
	}
	return e, e, inner, injected
}

func toolRefs(tools []Tool) []ToolRef {
	refs := make([]ToolRef, 0, len(tools))
	for _, tool := range tools {
		refs = append(refs, ToolRef{Name: tool.Definition().Name, Version: tool.Definition().Version})
	}
	return refs
}

// assertGroupIntact checks canonical history: every assistant message with
// tool calls is immediately followed by exactly its tool results, and the
// host notice appears after the complete group, exactly once.
func assertGroupIntact(t *testing.T, store *MemoryStore, runID RunID, wantCalls int) {
	t.Helper()
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	msgs := st.Runs[runID].Messages
	notices := 0
	for i, m := range msgs {
		if m.Origin == "host_inbox" {
			notices++
			// A notice must never sit between an assistant tool-call message
			// and its tool results.
			for j := i - 1; j >= 0; j-- {
				if msgs[j].Role == "assistant" && len(msgs[j].ToolCalls) > 0 {
					t.Fatalf("host notice at %d follows an open assistant tool group at %d", i, j)
				}
				if msgs[j].Role == "tool" || msgs[j].Role == "user" {
					break
				}
			}
		}
	}
	if notices != 1 {
		t.Fatalf("host notices=%d", notices)
	}
	toolResults := 0
	for i, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			for k := 1; k <= len(m.ToolCalls); k++ {
				if i+k >= len(msgs) || msgs[i+k].Role != "tool" {
					t.Fatalf("assistant tool group at %d not immediately followed by results", i)
				}
				toolResults++
			}
		}
	}
	if toolResults != wantCalls {
		t.Fatalf("tool results=%d want %d", toolResults, wantCalls)
	}
}

func quickTool(name string, executed *atomic.Int32) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: name, Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			executed.Add(1)
			return ToolResult{Text: name + " observed"}, nil
		}}
}

// A host notice arriving after decision acceptance but before tool prepare
// must be delivered after the complete assistant/tool group, never inside it.
func TestHostInputDeliversAtGroupBoundary(t *testing.T) {
	var executed atomic.Int32
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "c1", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		for _, m := range req.Messages {
			if m.Origin == "host_inbox" && strings.Contains(m.Text, "mid-group arrival") {
				return ModelResponse{Text: "completed after notice", Complete: true}, nil
			}
		}
		return ModelResponse{}, errors.New("model never saw the host notice")
	})
	e, _, store, _ := groupBoundaryEngine(t, model, []Tool{quickTool("probe", &executed)}, 1, nil)
	if executed.Load() != 1 {
		t.Fatalf("tool executions=%d", executed.Load())
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for id := range st.Runs {
		assertGroupIntact(t, store, id, 1)
	}
	_ = e
}

// Parallel tool calls in one decision form one indivisible group: the notice
// lands only after every sibling result.
func TestHostInputGroupBoundaryParallelCalls(t *testing.T) {
	var a, b atomic.Int32
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{
				{ID: "c1", Name: "probe_a", Arguments: json.RawMessage(`{}`)},
				{ID: "c2", Name: "probe_b", Arguments: json.RawMessage(`{}`)},
			}}, nil
		}
		return ModelResponse{Text: "done", Complete: true}, nil
	})
	_, _, store, _ := groupBoundaryEngine(t, model, []Tool{quickTool("probe_a", &a), quickTool("probe_b", &b)}, 2, nil)
	if a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("executions a=%d b=%d", a.Load(), b.Load())
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for id := range st.Runs {
		assertGroupIntact(t, store, id, 2)
	}
}

// The boundary guarantee holds with context management enabled: projections
// over the canonical history must never observe a split group.
func TestHostInputGroupBoundaryWithContext(t *testing.T) {
	var executed atomic.Int32
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "c1", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		return ModelResponse{Text: "done", Complete: true}, nil
	})
	_, _, store, _ := groupBoundaryEngine(t, model, []Tool{quickTool("probe", &executed)}, 1, func(d *AgentDefinition) {
		d.Context = ContextPolicy{Enabled: true, TriggerPercent: 80, TargetPercent: 50, HeadroomTokens: 128, MaxSummaryTokens: 256}
	})
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for id := range st.Runs {
		assertGroupIntact(t, store, id, 1)
	}
}

// flakyStore fails exactly one Update once armed: the next commit after the
// tool result is observed in state (the operation_observed commit) errors,
// killing the controller mid-run and orphaning the Run — deterministically.
type flakyStore struct {
	Store
	armed  *atomic.Bool
	failed *atomic.Bool
}

func (s *flakyStore) Update(ctx context.Context, fn func(*State) error) error {
	if s.armed.Load() && s.failed.CompareAndSwap(false, true) {
		return errors.New("injected commit failure")
	}
	if err := s.Store.Update(ctx, fn); err != nil {
		return err
	}
	st, err := s.Store.Load(ctx)
	if err != nil {
		return err
	}
	for _, op := range st.Operations {
		if op.State == Succeeded && !op.Observed {
			s.armed.Store(true)
		}
	}
	return nil
}

// A controller that dies on a commit error must not leave an orphan Running
// with no actor: the scheduler parks the run as inspectable and recoverable,
// and an explicit host Continue resumes it without replaying the tool.
func TestWatchdogSuspendsOrphanedRun(t *testing.T) {
	inner := NewMemoryStore()
	armed, failed := &atomic.Bool{}, &atomic.Bool{}
	var store Store = &flakyStore{Store: inner, armed: armed, failed: failed}
	var executed atomic.Int32
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "c1", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		return ModelResponse{Text: "resumed and done", Complete: true}, nil
	})
	e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": model}, Tools: []Tool{quickTool("probe", &executed)}, Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	def := AgentDefinition{ID: "agent", Version: "1", Model: "main", Tools: []ToolRef{{"probe", "1"}}}
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "watchdog", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})

	// Wait for the watchdog to park the orphaned run.
	deadline := time.After(5 * time.Second)
	var boundary Boundary
	for {
		st, lerr := inner.Load(context.Background())
		if lerr != nil {
			t.Fatal(lerr)
		}
		r := st.Runs[h.RunID()]
		if r.State == Suspended {
			if r.Reason != ReasonRecovery || r.Pending == nil || r.Pending.Kind != ReasonRecovery {
				t.Fatalf("watchdog suspension shape: %s/%s pending=%+v", r.State, r.Reason, r.Pending)
			}
			if !strings.Contains(r.Pending.Prompt, "injected commit failure") {
				t.Fatalf("pending prompt lacks the controller error: %q", r.Pending.Prompt)
			}
			found := false
			for _, ev := range st.Events {
				if ev.Kind == "controller_lost" {
					found = true
				}
			}
			if !found {
				t.Fatal("controller_lost event missing")
			}
			boundary = Boundary{Run: r, SegmentID: r.SegmentID}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("orphan run never parked: state=%s/%s", r.State, r.Reason)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if executed.Load() != 1 {
		t.Fatalf("tool executions before resume=%d", executed.Load())
	}
	// Explicit host Continue resumes; the settled tool result is observed, not
	// replayed.
	h2, err := e.Signal(context.Background(), h.RunID(), Signal{ID: "resume-1", Scope: testScope, RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint, Kind: SignalContinue})
	if err != nil {
		t.Fatal(err)
	}
	final := await(t, h2)
	if final.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", final.Run.State, final.Run.Reason, final.Run.Result.Error)
	}
	if executed.Load() != 1 {
		t.Fatalf("tool replayed after watchdog recovery: executions=%d", executed.Load())
	}
}

// Watchdog park → Engine close/reopen → the SAME session/input handle must
// observe the parked state from the durable boundary (no in-memory runErrors
// survive the reopen), then an explicit Continue completes without replaying
// the tool.
func TestWatchdogParkObservableAfterReopen(t *testing.T) {
	inner := NewMemoryStore()
	armed, failed := &atomic.Bool{}, &atomic.Bool{}
	var store Store = &flakyStore{Store: inner, armed: armed, failed: failed}
	var executed atomic.Int32
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "c1", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		return ModelResponse{Text: "resumed after reopen", Complete: true}, nil
	})
	newEngine := func() *Engine {
		e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": model}, Tools: []Tool{quickTool("probe", &executed)}, Authorizer: AuthorizerFunc(allowAll)})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Register(AgentDefinition{ID: "agent", Version: "1", Model: "main", Tools: []ToolRef{{"probe", "1"}}}); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := newEngine()
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "watchdog reopen", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})

	// The injected commit failure kills the controller; the in-process await
	// surfaces the actor error (precedence over the park boundary).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, err = h.AwaitBoundary(ctx)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "injected commit failure") {
		t.Fatalf("in-process await must surface the actor error, got %v", err)
	}
	// Wait for the watchdog park to commit.
	deadline := time.After(5 * time.Second)
	for {
		st, lerr := inner.Load(context.Background())
		if lerr != nil {
			t.Fatal(lerr)
		}
		if r := st.Runs[h.RunID()]; r.State == Suspended && r.Reason == ReasonRecovery {
			break
		}
		select {
		case <-deadline:
			t.Fatal("watchdog never parked the run")
		case <-time.After(5 * time.Millisecond):
		}
	}
	// Engine.Close closes its store, so model the durable reopen the way a
	// SQLite host would: carry the exact committed snapshot into a fresh store.
	preClose, err := inner.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot := preClose.Clone()
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopenedStore := NewMemoryStore()
	if err := reopenedStore.Update(context.Background(), func(next *State) error { *next = snapshot; return nil }); err != nil {
		t.Fatal(err)
	}
	// No fault injection after the reopen: the carried snapshot still holds a
	// settled-unobserved op, which would re-arm a fresh flaky wrapper.
	store = reopenedStore

	// Reopen on the carried state: runErrors are gone; the durable park
	// boundary must make the same handle observable instead of timing out.
	reopened := newEngine()
	defer reopened.Close(context.Background())
	s2, err := reopened.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h2, err := s2.Start(context.Background(), Input{ID: "in", Goal: "watchdog reopen", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	park, err := h2.AwaitBoundary(ctx2)
	cancel2()
	if err != nil {
		t.Fatalf("reopened await must observe the parked state, got %v", err)
	}
	if park.Run.State != Suspended || park.Run.Reason != ReasonRecovery || park.Run.Pending == nil {
		t.Fatalf("park boundary = %s/%s pending=%+v", park.Run.State, park.Run.Reason, park.Run.Pending)
	}
	h3, err := reopened.Signal(context.Background(), h2.RunID(), Signal{ID: "continue-after-reopen", Scope: testScope, RequestID: park.Run.Pending.ID, Checkpoint: park.Run.Checkpoint, Kind: SignalContinue})
	if err != nil {
		t.Fatal(err)
	}
	final := await(t, h3)
	if final.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", final.Run.State, final.Run.Reason, final.Run.Result.Error)
	}
	if executed.Load() != 1 {
		t.Fatalf("tool replayed across reopen: executions=%d", executed.Load())
	}
}
