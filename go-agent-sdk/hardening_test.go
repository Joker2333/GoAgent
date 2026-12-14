package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorReadChecksUseGatewayLedgerAndBudgets(t *testing.T) {
	var reads, writes atomic.Int32
	reader := ToolFunc{Spec: ToolDefinition{Name: "status", Version: "1", Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		reads.Add(1)
		return ToolResult{JSON: json.RawMessage(`{"status":"actual"}`)}, nil
	}}
	writer := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) { writes.Add(1); return ToolResult{}, nil }}
	var checked atomic.Bool
	supervisor := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if len(r.Tools) != 1 || r.Tools[0].Name != "status" {
			t.Error("supervisor write capability leaked")
		}
		var b EvidenceBundle
		if err := json.Unmarshal([]byte(r.Messages[0].Text), &b); err != nil {
			t.Error(err)
		}
		if len(b.Checks) == 0 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "verify-1", Name: "status", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		if b.Checks[0].Purpose != "verification" || b.Checks[0].State != Succeeded || string(b.Checks[0].Result.JSON) != `{"status":"actual"}` {
			t.Error("bad verification ledger", b.Checks)
		}
		checked.Store(true)
		return ModelResponse{Complete: true, JSON: json.RawMessage(`{"kind":"pass","reason":"observed actual state"}`)}, nil
	})
	var authorized atomic.Int32
	auth := AuthorizerFunc(func(_ context.Context, r AuthorizationRequest) (AuthorizationDecision, error) {
		if r.Tool.Name == "status" {
			authorized.Add(1)
		}
		return AuthorizationDecision{Decision: Allow}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("answer"), "super": supervisor}, Tools: []Tool{reader, writer}, Authorizer: auth}, AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "super", Tools: []ToolRef{{Name: "status", Version: "1"}, {Name: "write", Version: "1"}}})
	h := start(t, s, Input{Goal: "verify independently"})
	b := await(t, h)
	if b.Run.State != Completed || b.Run.Result.Verification != "verified" || b.Run.Counters.ModelRequests != 3 || b.Run.Counters.ToolOperations != 1 || reads.Load() != 1 || writes.Load() != 0 || !checked.Load() || authorized.Load() < 2 {
		t.Fatal(b.Run)
	}
	ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
	if len(ops) != 1 || ops[0].Purpose != "verification" {
		t.Fatal(ops)
	}
	for _, m := range b.Run.Messages {
		if m.ToolCallID == "verify-1" {
			t.Fatal("supervisor evidence leaked into main history")
		}
	}
}
func TestVerifierCannotEscalateReadChecksToWrite(t *testing.T) {
	var executed atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) { executed.Add(1); return ToolResult{}, nil }}
	v := VerifierFunc(func(context.Context, EvidenceBundle) (Verdict, error) {
		return Verdict{ReadOnlyChecks: []ToolCall{{ID: "check", Name: "write", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Verifier: v, Tools: []Tool{tool}}, AgentDefinition{Supervision: StrictSupervision, Tools: []ToolRef{{Name: "write", Version: "1"}}})
	b := await(t, start(t, s, Input{Goal: "goal"}))
	if b.Run.State != Suspended || b.Run.Reason != ReasonSupervisor || executed.Load() != 0 {
		t.Fatal(b.Run)
	}
}
func TestSupervisorRetryDoesNotReplayCommittedEffect(t *testing.T) {
	var writes atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		writes.Add(1)
		return ToolResult{Text: "committed"}, nil
	}}
	v := VerifierFunc(func(context.Context, EvidenceBundle) (Verdict, error) {
		return Verdict{Kind: Retry, Reason: "receipt not enough to prove goal", Checklist: []string{"query status"}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Verifier: v, Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}}, AgentDefinition{Supervision: StrictSupervision, Tools: []ToolRef{{Name: "write", Version: "1"}}})
	b := await(t, start(t, s, Input{Goal: "mutate once"}))
	if b.Run.State != Suspended || b.Run.Reason != ReasonInput || writes.Load() != 1 || b.Run.Counters.ModelRequests != 1 {
		t.Fatal(b.Run)
	}
}
func TestCancelUnknownRetainsSessionUntilAuthenticatedReconciliation(t *testing.T) {
	var writes atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		writes.Add(1)
		return ToolResult{}, context.DeadlineExceeded
	}}
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}})
	h := start(t, s, Input{Goal: "write"})
	b := await(t, h)
	if b.Run.Reason != ReasonReconcile {
		t.Fatal(b.Run)
	}
	// Wait for the old controller's exit, independent of persisted boundary publication.
	if h.controller != nil {
		<-h.controller.done
	}
	if err := e.RequestCancel(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	r, err := e.Inspect(context.Background(), h.RunID(), testScope)
	if err != nil || r.State != Suspended || !r.CancellationRequested {
		t.Fatal(r, err)
	}
	if _, err = s.Start(context.Background(), Input{Goal: "conflicting write"}); !errors.Is(err, ErrBusy) {
		t.Fatal("released unknown session", err)
	}
	sig := Signal{ID: "resolved", RequestID: r.Pending.ID, Checkpoint: r.Checkpoint, Scope: testScope, Kind: SignalReconcile, OperationID: r.Pending.OperationID, Resolution: &ToolResult{Text: "host confirmed committed"}}
	next, err := e.Signal(context.Background(), h.RunID(), sig)
	if err != nil {
		t.Fatal(err)
	}
	end := await(t, next)
	if end.Run.State != Cancelled || writes.Load() != 1 {
		t.Fatal(end.Run)
	}
	if old := await(t, h); old.Run.Reason != ReasonReconcile || old.Run.Checkpoint != b.Run.Checkpoint {
		t.Fatal("old segment boundary changed")
	}
}
func TestCancelSuspendedPreservesOldBoundary(t *testing.T) {
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "goal"})
	b := await(t, h)
	if h.controller != nil {
		<-h.controller.done
	}
	if err := e.RequestCancel(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	r, _ := e.Inspect(context.Background(), h.RunID(), testScope)
	if r.State != Cancelled {
		t.Fatal(r.State)
	}
	if old := await(t, h); old.Run.Checkpoint != b.Run.Checkpoint || old.Run.State != Suspended {
		t.Fatal("boundary mutated")
	}
	if err := e.RequestCancel(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
}
func TestProtocolInvalidResponseCannotPanicOrExecute(t *testing.T) {
	tests := []ModelResponse{{Complete: true, JSON: json.RawMessage(`{"broken"`)}, {Complete: true, Calls: []ToolCall{{ID: "x", Name: "t", Arguments: json.RawMessage(`{`)}}}, {Complete: true, Usage: Usage{InputTokens: -1}}, {Complete: true, Calls: []ToolCall{{ID: "x", Name: "t", Arguments: json.RawMessage(`{}`)}, {ID: "x", Name: "t", Arguments: json.RawMessage(`{}`)}}}}
	for i, response := range tests {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			m := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return response, nil
			})
			_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}}, AgentDefinition{})
			b := await(t, start(t, s, Input{Goal: "goal"}))
			if b.Run.State != Failed || b.Run.Reason != ReasonProtocol {
				t.Fatal(b.Run)
			}
		})
	}
}
func TestEngineConfigurationAndLifecycleValidation(t *testing.T) {
	if _, err := NewEngine(EngineConfig{}); err == nil {
		t.Fatal("implicit memory store")
	}
	m := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: m, Models: map[string]Model{"main": finalModel("ok")}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	if _, err := NewEngine(EngineConfig{Store: m}); !errors.Is(err, ErrBusy) {
		t.Fatal("two engines share store", err)
	}
	for _, d := range []AgentDefinition{{}, {ID: "a", Version: "1", Model: "missing"}, {ID: "a", Version: "1", Model: "main", Strategy: "missing"}, {ID: "a", Version: "1", Model: "main", Supervision: "invalid"}, {ID: "a", Version: "1", Model: "main", Supervision: StrictSupervision}, {ID: "a", Version: "1", Model: "main", Supervision: StrictSupervision, SupervisorModel: "main"}, {ID: "a", Version: "1", Model: "main", MaxCorrections: -1}} {
		if err := e.Register(d); err == nil {
			t.Fatal("accepted invalid definition", d)
		}
	}
	d := AgentDefinition{ID: "a", Version: "1", Model: "main"}
	if err = e.Register(d); err != nil {
		t.Fatal(err)
	}
	if err = e.Register(d); err != nil {
		t.Fatal("idempotent registration", err)
	}
	d.Instructions = "changed"
	if err = e.Register(d); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err = e.OpenSession(context.Background(), SessionSpec{Scope: Scope{Subject: "a"}, AgentID: "a", AgentVersion: "1"}); err == nil {
		t.Fatal("missing namespace")
	}
}
func TestInputAndScopeValidation(t *testing.T) {
	e, s := newTestEngine(t, EngineConfig{}, AgentDefinition{})
	if s.ID() == "" {
		t.Fatal("missing session ID")
	}
	for _, in := range []Input{{}, {Goal: "x", Data: json.RawMessage(`{`)}, {Goal: "x", Budget: Budget{ModelRequests: -1}}} {
		if _, err := s.Start(context.Background(), in); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Start(ctx, Input{Goal: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := e.OpenSession(context.Background(), SessionSpec{ID: s.ID(), Scope: Scope{Namespace: "other", Subject: "alice"}, AgentID: "agent", AgentVersion: "1"}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := e.Operations(context.Background(), "missing", testScope); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.Requests(context.Background(), "missing", testScope); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
func TestMultiSessionConcurrentExecution(t *testing.T) {
	e, _ := newTestEngine(t, EngineConfig{}, AgentDefinition{})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := e.OpenSession(context.Background(), SessionSpec{Scope: testScope, AgentID: "agent", AgentVersion: "1"})
			if err != nil {
				t.Error(err)
				return
			}
			// Race instrumentation plus snapshot copying is intentionally slower
			// than the uninstrumented runtime; this is not a latency benchmark.
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			b, err := s.Run(ctx, Input{Goal: "parallel independent session"})
			if err != nil || b.Run.State != Completed {
				t.Error(b.Run.State, err)
			}
		}()
	}
	wg.Wait()
}
func TestActiveDeadlineAndLogicalOperationBudget(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		_, s := newTestEngine(t, EngineConfig{}, AgentDefinition{})
		b := await(t, start(t, s, Input{Goal: "goal", Budget: Budget{Deadline: time.Now().Add(-time.Second)}}))
		if b.Run.Reason != ReasonBudget || b.Run.Counters.ModelRequests != 0 {
			t.Fatal(b.Run)
		}
	})
	t.Run("toolops", func(t *testing.T) {
		var count atomic.Int32
		tool := ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
			count.Add(1)
			return ToolResult{Text: "ok"}, nil
		}}
		m := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "1", Name: "read", Arguments: json.RawMessage(`{}`)}, {ID: "2", Name: "read", Arguments: json.RawMessage(`{}`)}}}, nil
		})
		_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "read", Version: "1"}}})
		b := await(t, start(t, s, Input{Goal: "two reads", Budget: Budget{ToolOperations: 1}}))
		if b.Run.Reason != ReasonBudget || count.Load() != 1 {
			t.Fatal(b.Run)
		}
	})
}
func TestSupervisorNeedInputAndUnachievable(t *testing.T) {
	for _, kind := range []VerdictKind{NeedInput, Unachievable} {
		t.Run(string(kind), func(t *testing.T) {
			v := VerifierFunc(func(context.Context, EvidenceBundle) (Verdict, error) {
				return Verdict{Kind: kind, Reason: "missing real-world evidence"}, nil
			})
			_, s := newTestEngine(t, EngineConfig{Verifier: v}, AgentDefinition{Supervision: FinalSupervision})
			b := await(t, start(t, s, Input{Goal: "goal"}))
			if b.Run.State != Suspended || b.Run.Pending.Prompt == "" {
				t.Fatal(b.Run)
			}
		})
	}
}
func TestInvalidSupervisorVerdictsSuspend(t *testing.T) {
	for _, text := range []string{`no-json`, `{"kind":"bogus","reason":"x"}`, `{"kind":"pass"}`} {
		t.Run(strings.ReplaceAll(text, "/", "_"), func(t *testing.T) {
			_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("answer"), "super": finalModel(text)}}, AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "super"})
			b := await(t, start(t, s, Input{Goal: "goal"}))
			if b.Run.Reason != ReasonSupervisor {
				t.Fatal(b.Run)
			}
		})
	}
}

// staleIO fires only past deadline+grace and only while a step is active. The
// deadline is the one captured at launch (ioLimit); run.Budget is owned by the
// controller goroutine and must not influence the scheduler's decision.
func TestStaleIOWatchdogBounds(t *testing.T) {
	now := time.Now()
	mk := func(kind string, started time.Time, limit time.Duration) *controller {
		return &controller{inflight: true, ioStarted: started, ioLimit: limit, activeIO: ioIdentity{kind: kind},
			run: Run{Budget: Budget{RequestTimeout: 24 * time.Hour, ToolTimeout: 24 * time.Hour}}}
	}
	if mk("model", now.Add(-time.Minute), 8*time.Minute).staleIO(now) {
		t.Fatal("fresh I/O must not be stale")
	}
	if mk("model", now.Add(-(8*time.Minute + staleIOGrace - time.Second)), 8*time.Minute).staleIO(now) {
		t.Fatal("grace must be honored")
	}
	if !mk("model", now.Add(-(8*time.Minute + staleIOGrace + time.Second)), 8*time.Minute).staleIO(now.Add(time.Second)) {
		t.Fatal("I/O past deadline+grace must be stale")
	}
	if !mk("tool", now.Add(-(4*time.Minute + staleIOGrace + time.Second)), 4*time.Minute).staleIO(now) {
		t.Fatal("tool steps use the ToolTimeout they were launched with")
	}
	if !mk("lookup", now.Add(-(4*time.Minute + staleIOGrace + time.Second)), 4*time.Minute).staleIO(now) {
		t.Fatal("every tool-class step uses the deadline it was launched with, not RequestTimeout")
	}
	if mk("model", now.Add(-time.Hour), 0).staleIO(now) {
		t.Fatal("a step launched without a configured deadline is never stale")
	}
	idle := mk("model", now.Add(-time.Hour), time.Minute)
	idle.inflight = false
	if idle.staleIO(now) {
		t.Fatal("idle controller must not be stale")
	}
}
