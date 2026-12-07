package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUsabilityInputScopeStaleAndIdempotency(t *testing.T) {
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) <= 2 {
			return ModelResponse{Text: "ask", Complete: true}, nil
		}
		return ModelResponse{Text: r.Messages[len(r.Messages)-1].Text, Complete: true}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "two facts"})
	first := await(t, h)
	if first.Run.Reason != ReasonInput {
		t.Fatal(first.Run)
	}
	wrong := Scope{Namespace: testScope.Namespace, Subject: "mallory"}
	for _, scope := range []Scope{wrong, {Namespace: "other", Subject: testScope.Subject}, {}} {
		if _, err := h.Snapshot(context.Background(), scope); !errors.Is(err, ErrNotFound) {
			t.Fatalf("snapshot scope: %v", err)
		}
		if _, err := e.OpenRun(context.Background(), h.RunID(), scope); !errors.Is(err, ErrNotFound) {
			t.Fatalf("open scope: %v", err)
		}
		if _, err := h.ProvideInput(context.Background(), scope, first, "answer-1", "one"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("signal scope: %v", err)
		}
	}
	if _, err := h.Approve(context.Background(), testScope, first, "bad-approval", "not input"); !errors.Is(err, ErrConflict) {
		t.Fatalf("approval substituted for input: %v", err)
	}
	if _, err := h.Continue(context.Background(), testScope, first, "bad-continue"); !errors.Is(err, ErrConflict) {
		t.Fatalf("continue substituted for input: %v", err)
	}
	if _, err := h.Reconcile(context.Background(), testScope, first, "bad-reconcile", ToolResult{Text: "not input"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reconcile substituted for input: %v", err)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, first, "", "one"); err == nil {
		t.Fatal("missing stable ID accepted")
	}
	if _, err := h.ProvideInput(context.Background(), testScope, first, "empty", ""); err == nil {
		t.Fatal("empty input accepted")
	}
	next, err := h.ProvideInput(context.Background(), testScope, first, "answer-1", "one")
	if err != nil {
		t.Fatal(err)
	}
	second := await(t, next)
	if second.Run.Pending == nil || second.Run.Pending.ID == first.Run.Pending.ID {
		t.Fatal("second input boundary missing")
	}
	// Replaying the same old handle/ID/payload returns the accepted segment,
	// even though the unit is already suspended at a DIFFERENT input request.
	again, err := h.ProvideInput(context.Background(), testScope, first, "answer-1", "one")
	if err != nil || again.SegmentID() != next.SegmentID() {
		t.Fatalf("retry: %v", err)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, first, "answer-1", "changed"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed payload retry: %v", err)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, first, "stale-new-id", "stale"); !errors.Is(err, ErrConflict) {
		t.Fatalf("old handle acted on newer Pending: %v", err)
	}
	current, err := h.Snapshot(context.Background(), testScope)
	if err != nil || current.Run.SegmentID != next.SegmentID() || current.Boundary == nil || current.Boundary.SegmentID != next.SegmentID() {
		t.Fatalf("snapshot did not observe current segment: %+v %v", current, err)
	}
	if historical := await(t, h); historical.Run.Pending.ID != first.Run.Pending.ID {
		t.Fatal("AwaitBoundary changed old segment semantics")
	}
	opened, err := e.OpenRun(context.Background(), h.RunID(), testScope)
	if err != nil || opened.SegmentID() != next.SegmentID() {
		t.Fatalf("open current: %v", err)
	}
	end, err := opened.ProvideInput(context.Background(), testScope, second, "answer-2", "two")
	if err != nil {
		t.Fatal(err)
	}
	if b := await(t, end); b.Run.State != Completed || b.Run.Result.Text != "two facts: two" {
		t.Fatal(b.Run)
	}
}

func TestUsabilityConcurrentSameID(t *testing.T) {
	var count atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if count.Add(1) == 1 {
			return ModelResponse{Text: "ask", Complete: true}, nil
		}
		return ModelResponse{Text: "done", Complete: true}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "goal"})
	boundary := await(t, h)
	var wg sync.WaitGroup
	segments := make(chan SegmentID, 12)
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, err := h.ProvideInput(context.Background(), testScope, boundary, "stable", "fact")
			if err != nil {
				errs <- err
				return
			}
			segments <- next.SegmentID()
		}()
	}
	wg.Wait()
	close(errs)
	close(segments)
	for err := range errs {
		t.Fatal(err)
	}
	var segment SegmentID
	for got := range segments {
		if segment != "" && segment != got {
			t.Fatal("same signal ID resumed multiple segments")
		}
		segment = got
	}
	if count.Load() > 2 {
		t.Fatal("duplicate model dispatch")
	}
}

func TestUsabilityApprovalAndReject(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(map[bool]string{false: "approve", true: "reject"}[reject], func(t *testing.T) {
			var executions atomic.Int32
			tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
				executions.Add(1)
				return ToolResult{Text: "receipt"}, nil
			}}
			e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
				return AuthorizationDecision{Decision: RequireApproval, PolicyRevision: "test-policy", Basis: "host gate"}, nil
			})}, AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}})
			h := start(t, s, Input{Goal: "write once"})
			b := await(t, h)
			if b.Run.Reason != ReasonApproval || executions.Load() != 0 {
				t.Fatal("tool dispatched before approval")
			}
			if _, err := h.ProvideInput(context.Background(), testScope, b, "bad-input", "not approval"); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			if _, err := h.Continue(context.Background(), testScope, b, "bad-continue"); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			method := h.Approve
			if reject {
				method = h.Reject
			}
			next, err := method(context.Background(), testScope, b, "decision", "host review")
			if err != nil {
				t.Fatal(err)
			}
			await(t, next)
			again, err := method(context.Background(), testScope, b, "decision", "host review")
			if err != nil || again.SegmentID() != next.SegmentID() {
				t.Fatalf("approval retry %v", err)
			}
			want := int32(1)
			if reject {
				want = 0
			}
			if executions.Load() != want {
				t.Fatalf("executions = %d, want %d", executions.Load(), want)
			}
			st, _ := e.cfg.Store.Load(context.Background())
			op := st.Operations[b.Run.Pending.OperationID]
			if !reject && (op.Approval == nil || op.Approval.Basis != "host review" || op.Approval.RequestID != b.Run.Pending.ID) {
				t.Fatal("approval payload not scoped to pending operation")
			}
		})
	}
}

func TestUsabilityReconcileUnknownExactlyOnce(t *testing.T) {
	var executions atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "uncertain", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		executions.Add(1)
		return ToolResult{Unknown: true}, nil
	}}
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("uncertain")}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "uncertain", Version: "1"}}})
	h := start(t, s, Input{Goal: "observe effect"})
	b := await(t, h)
	if b.Run.Reason != ReasonReconcile {
		t.Fatal(b.Run)
	}
	diagnostic, err := h.Snapshot(context.Background(), testScope)
	if err != nil || len(diagnostic.UnknownOperations) != 1 || !reflect.DeepEqual(diagnostic.HostActions, []string{"reconcile"}) {
		t.Fatalf("unknown diagnostic %+v %v", diagnostic, err)
	}
	if _, err := h.Approve(context.Background(), testScope, b, "approval", "not resolution"); !errors.Is(err, ErrConflict) {
		t.Fatal("approval bypassed unknown", err)
	}
	if _, err := h.Continue(context.Background(), testScope, b, "continue"); !errors.Is(err, ErrConflict) {
		t.Fatal("continue bypassed unknown", err)
	}
	if _, err := h.Reconcile(context.Background(), testScope, b, "unknown", ToolResult{Unknown: true}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := h.Reconcile(context.Background(), testScope, b, "invalid", ToolResult{JSON: json.RawMessage(`{`)}); err == nil {
		t.Fatal("invalid resolution JSON accepted")
	}
	resolution := ToolResult{Text: "host observed receipt", JSON: json.RawMessage(`{"ok":true}`)}
	next, err := h.Reconcile(context.Background(), testScope, b, "observed", resolution)
	if err != nil {
		t.Fatal(err)
	}
	if end := await(t, next); end.Run.State != Completed {
		t.Fatal(end.Run)
	}
	again, err := h.Reconcile(context.Background(), testScope, b, "observed", resolution)
	if err != nil || again.SegmentID() != next.SegmentID() {
		t.Fatal("reconciliation retry", err)
	}
	resolution.JSON[0] = '['
	st, _ := e.cfg.Store.Load(context.Background())
	op := st.Operations[b.Run.Pending.OperationID]
	if executions.Load() != 1 || op.State != Succeeded || string(op.Result.JSON) != `{"ok":true}` {
		t.Fatal("resolution mutated or redispatched", op)
	}
}

func TestUsabilitySnapshotActiveAndDefensiveCopies(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		close(entered)
		select {
		case <-release:
			return ModelResponse{Text: "done", Complete: true}, nil
		case <-ctx.Done():
			return ModelResponse{}, ctx.Err()
		}
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{Goal: "wait for observation"})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("model did not enter")
	}
	before, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.Snapshot(context.Background(), testScope)
	if err != nil || snapshot.Run.State != Running || snapshot.Boundary != nil || len(snapshot.ActiveRequests) != 1 || len(snapshot.Budgets) != 1 || snapshot.Budgets[0].ReservedTokens <= 0 {
		t.Fatalf("active diagnostic %+v %v", snapshot, err)
	}
	after, _ := e.cfg.Store.Load(context.Background())
	if !reflect.DeepEqual(before, after) {
		t.Fatal("observation mutated state")
	}
	snapshot.Run.Messages[0].Text = "tampered"
	snapshot.ActiveRequests[0].Request.Messages[0].Text = "tampered request"
	if snapshot.Budgets[0].Operations == nil {
		snapshot.Budgets[0].Operations = make(map[OperationID]bool)
	}
	snapshot.Budgets[0].Operations["fake"] = true
	again, err := h.Snapshot(context.Background(), testScope)
	if err != nil || again.Run.Messages[0].Text == "tampered" || again.ActiveRequests[0].Request.Messages[0].Text == "tampered request" || again.Budgets[0].Operations["fake"] {
		t.Fatal("snapshot leaked mutable data", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Snapshot(ctx, testScope); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	active := Boundary{Run: snapshot.Run, SegmentID: snapshot.Run.SegmentID}
	if _, err := h.Continue(context.Background(), testScope, active, "not-suspended"); !errors.Is(err, ErrConflict) {
		t.Fatal("active run accepted Continue", err)
	}
}

func TestUsabilityContinuePause(t *testing.T) {
	entered := make(chan struct{})
	var calls atomic.Int32
	model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return ModelResponse{}, ctx.Err()
		}
		return ModelResponse{Text: "resumed", Complete: true}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{Goal: "pause and continue"})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("model did not enter")
	}
	if err := e.RequestPause(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	boundary := await(t, h)
	if boundary.Run.Reason != ReasonPause {
		t.Fatal(boundary.Run)
	}
	next, err := h.Continue(context.Background(), testScope, boundary, "resume")
	if err != nil {
		t.Fatal(err)
	}
	if b := await(t, next); b.Run.State != Completed {
		t.Fatal(b.Run)
	}
	again, err := h.Continue(context.Background(), testScope, boundary, "resume")
	if err != nil || again.SegmentID() != next.SegmentID() {
		t.Fatal("continue retry", err)
	}
}

func TestUsabilityPreflightRolesCapacityAndNoMutation(t *testing.T) {
	models := map[string]Model{"main": finalModel("done"), "supervisor": finalModel("unused"), "compact": finalModel("unused")}
	caps := ModelCapabilities{ContextWindowTokens: 8192, MaxOutputTokens: 512, ProtocolFingerprint: "test-v1"}
	e, _ := newTestEngine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps}}, Models: models}, AgentDefinition{})
	before, _ := e.cfg.Store.Load(context.Background())
	def := AgentDefinition{ID: "parent", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Delegation: DelegationPolicy{Enabled: true, AllowedRoles: []AgentRef{{ID: "worker", Version: "1"}}}}}
	if err := e.ValidateAgent(def); err == nil || !strings.Contains(err.Error(), "worker@1") {
		t.Fatalf("missing role not preflighted: %v", err)
	}
	if err := e.Register(def); err != nil {
		t.Fatal(err) // Registration permits forward role references.
	}
	if err := e.ValidateRegistry(); err == nil {
		t.Fatal("incomplete registry accepted")
	}
	if err := e.Register(AgentDefinition{ID: "worker", Version: "1", Model: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateRegistry(); err != nil {
		t.Fatal(err)
	}
	// Legacy supervised agents may omit metadata if context management is off.
	strict := AgentDefinition{ID: "strict", Version: "1", Model: "main", SupervisorModel: "supervisor", Supervision: FinalSupervision}
	if err := e.ValidateAgent(strict); err != nil {
		t.Fatal("v1 opt-out broken", err)
	}
	strict.Context = ContextPolicy{Enabled: true}
	if err := e.ValidateAgent(strict); err == nil || !strings.Contains(err.Error(), "supervisor") {
		t.Fatal("missing supervisor capacity accepted", err)
	}
	compact := AgentDefinition{ID: "compact-user", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Context: ContextPolicy{Enabled: true, CompressorModel: "compact"}}}
	if err := e.ValidateAgent(compact); err == nil {
		t.Fatal("missing compressor capacity accepted")
	}
	invalid := AgentDefinition{ID: "invalid", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{ResourceLimits: json.RawMessage(`{`)}}
	if err := e.ValidateAgent(invalid); err == nil {
		t.Fatal("malformed restrictions accepted")
	}
	if err := e.ValidateAgent(AgentDefinition{ID: "bad", Version: "1", Model: "missing"}); err == nil {
		t.Fatal("missing model accepted")
	}
	original := clone(def)
	if err := e.ValidateAgent(def); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(def, original) {
		t.Fatal("preflight mutated caller definition")
	}
	after, _ := e.cfg.Store.Load(context.Background())
	if !reflect.DeepEqual(before, after) {
		t.Fatal("preflight started or persisted work")
	}
	if _, ok := e.definitions[defKey(strict.ID, strict.Version)]; ok {
		t.Fatal("ValidateAgent registered a prospective definition")
	}
}

func TestUsabilityPreflightSupervisorAndCompressorHeadroom(t *testing.T) {
	mainCaps := ModelCapabilities{ContextWindowTokens: 8192, MaxOutputTokens: 512, ProtocolFingerprint: "test-v1"}
	badCaps := ModelCapabilities{ContextWindowTokens: 1024, MaxOutputTokens: 512, ProtocolFingerprint: "test-v1"}
	e, _ := newTestEngine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": mainCaps, "small": badCaps}}, Models: map[string]Model{"main": finalModel("done"), "small": finalModel("unused")}}, AgentDefinition{})
	for _, d := range []AgentDefinition{
		{ID: "supervised", Version: "1", Model: "main", SupervisorModel: "small", Supervision: StrictSupervision},
		{ID: "compressed", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Context: ContextPolicy{Enabled: true, CompressorModel: "small"}}},
	} {
		if err := e.ValidateAgent(d); err == nil || !strings.Contains(err.Error(), "capacity") {
			t.Fatalf("headroom not preflighted: %v", err)
		}
	}
}

func TestUsabilityNilHandles(t *testing.T) {
	var h *RunHandle
	if _, err := h.Snapshot(context.Background(), testScope); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, Boundary{}, "id", "text"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestUsabilityApprovalDisplayedBoundaryCannotApproveNextOperation(t *testing.T) {
	var executions atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "two-writes", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		executions.Add(1)
		return ToolResult{Text: "receipt"}, nil
	}}
	model := ModelFunc(func(_ context.Context, request ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		completed := 0
		for _, message := range request.Messages {
			if message.Role == "tool" {
				completed++
			}
		}
		if completed >= 2 {
			return ModelResponse{Text: "done", Complete: true}, nil
		}
		id := "first"
		if completed == 1 {
			id = "second"
		}
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: id, Name: "two-writes", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: RequireApproval}, nil
	})}, AgentDefinition{Tools: []ToolRef{{Name: "two-writes", Version: "1"}}})
	h := start(t, s, Input{Goal: "two separately approved operations"})
	first := await(t, h)
	next, err := h.Approve(context.Background(), testScope, first, "first-decision", "reviewed first")
	if err != nil {
		t.Fatal(err)
	}
	second := await(t, next)
	if second.Run.Reason != ReasonApproval || second.Run.Pending.OperationID == first.Run.Pending.OperationID || executions.Load() != 1 {
		t.Fatal("second approval not separately suspended")
	}
	if _, err := h.Approve(context.Background(), testScope, first, "late-first-decision", "late review"); !errors.Is(err, ErrConflict) {
		t.Fatal("old displayed approval resumed another operation", err)
	}
	if _, err := next.Approve(context.Background(), testScope, first, "late-boundary-new-handle", "late review"); err == nil {
		t.Fatal("new handle accepted old displayed boundary")
	}
	again, err := h.Approve(context.Background(), testScope, first, "first-decision", "reviewed first")
	if err != nil || again.SegmentID() != next.SegmentID() || executions.Load() != 1 {
		t.Fatal("old decision retry dispatched second operation", err)
	}
	end, err := next.Approve(context.Background(), testScope, second, "second-decision", "reviewed second")
	if err != nil {
		t.Fatal(err)
	}
	if b := await(t, end); b.Run.State != Completed || executions.Load() != 2 {
		t.Fatal(b.Run)
	}
}

func TestUsabilityBoundaryIntegrityAndScopeRecheck(t *testing.T) {
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "ask"})
	boundary := await(t, h)
	for _, mutate := range []func(*Boundary){
		func(b *Boundary) { b.Run.Checkpoint++ },
		func(b *Boundary) { b.Run.Pending.ID = "other-request" },
		func(b *Boundary) { b.Run.Pending.OperationID = "other-operation" },
		func(b *Boundary) { b.Run.Pending.Kind = ReasonApproval },
		func(b *Boundary) { b.Run.Reason = ReasonApproval },
	} {
		bad := clone(boundary)
		mutate(&bad)
		if _, err := h.ProvideInput(context.Background(), testScope, bad, "decision", "fact"); !errors.Is(err, ErrConflict) {
			t.Fatalf("modified displayed boundary accepted: %v", err)
		}
	}
	// Even an already obtained handle must recheck stored scope; it never
	// infers the new subject from the store or trusts the displayed boundary.
	changed := Scope{Namespace: testScope.Namespace, Subject: "different-owner"}
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[h.RunID()]
		r.Scope = changed
		st.Runs[r.ID] = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Snapshot(context.Background(), testScope); !errors.Is(err, ErrNotFound) {
		t.Fatal("snapshot failed to recheck scope", err)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, boundary, "decision", "fact"); !errors.Is(err, ErrNotFound) {
		t.Fatal("signal failed to recheck scope", err)
	}
}

func TestUsabilitySnapshotQueuesInboxWaitAndNoACK(t *testing.T) {
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "ask"})
	await(t, h)
	<-h.controller.done
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[h.RunID()]
		r.Queue = []ToolCall{{ID: "queued", Name: "unused", Arguments: json.RawMessage(`{"x":1}`)}}
		r.VerificationQueue = clone(r.Queue)
		r.InboxDelivered = 1
		st.Runs[r.ID] = r
		st.Inboxes[r.ID] = []AgentMessage{{ID: "inbox-1", Sender: "sender", Receiver: r.ID, Sequence: 1, Text: "guidance", Delivered: true}}
		st.Waits[r.ID] = WaitRecord{RunID: r.ID, Targets: []RunID{"target"}, Mode: WaitAll}
		st.HostCommands[r.ID] = []HostCommandRecord{{ID: "command-1", Call: r.Queue[0]}}
		account := st.BudgetAccounts[r.ID]
		account.Operations = map[OperationID]bool{"charged": false}
		st.BudgetAccounts[r.ID] = account
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := e.cfg.Store.Load(context.Background())
	snapshot, err := h.Snapshot(context.Background(), testScope)
	if err != nil || snapshot.Wait == nil || len(snapshot.Inbox) != 1 || len(snapshot.HostCommands) != 1 || len(snapshot.Run.Queue) != 1 || len(snapshot.Run.VerificationQueue) != 1 {
		t.Fatalf("diagnostic omitted state: %+v %v", snapshot, err)
	}
	snapshot.Run.Queue[0].Arguments[0] = '['
	snapshot.Run.VerificationQueue[0].Name = "tampered"
	snapshot.Inbox[0].Processed = true
	snapshot.Wait.Targets[0] = "tampered"
	snapshot.HostCommands[0].Call.Arguments[0] = '['
	snapshot.Boundary.Run.Pending.Prompt = "tampered"
	snapshot.Budgets[0].Operations["charged"] = true
	after, _ := e.cfg.Store.Load(context.Background())
	if !reflect.DeepEqual(before, after) || after.Inboxes[h.RunID()][0].Processed || after.Runs[h.RunID()].InboxProcessed != 0 {
		t.Fatal("diagnostic mutated queue, budget, boundary or acknowledged inbox")
	}
}

func TestUsabilityPreflightTypedNilPlugins(t *testing.T) {
	var nilModel ModelFunc
	var nilStrategy *inputStrategy
	var nilVerifier VerifierFunc
	for _, cfg := range []EngineConfig{
		{Models: map[string]Model{"nil-model": nilModel}},
		{Strategies: map[string]Strategy{"nil-strategy": nilStrategy}},
		{Verifier: nilVerifier},
	} {
		cfg.Store = NewMemoryStore()
		if e, err := NewEngine(cfg); err == nil {
			_ = e.Close(context.Background())
			t.Fatal("typed nil plugin accepted during construction")
		}
	}
}

func TestUsabilityApprovalExpiryStillUsesSignal(t *testing.T) {
	clock := &testClock{now: time.Now().UTC()}
	var executions atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "expiry-write", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		executions.Add(1)
		return ToolResult{}, nil
	}}
	_, s := newTestEngine(t, EngineConfig{Clock: clock, ApprovalTTL: time.Second, Models: map[string]Model{"main": callThenFinal("expiry-write")}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: RequireApproval}, nil
	})}, AgentDefinition{Tools: []ToolRef{{Name: "expiry-write", Version: "1"}}})
	h := start(t, s, Input{Goal: "expired approval"})
	boundary := await(t, h)
	clock.advance(2 * time.Second)
	if _, err := h.Approve(context.Background(), testScope, boundary, "late", "host review"); !errors.Is(err, ErrSignalExpired) {
		t.Fatal("helper did not preserve original Signal expiry check", err)
	}
	if executions.Load() != 0 {
		t.Fatal("expired approval dispatched effect")
	}
}

func TestUsabilityRecoveryHoldIsObservableNotImplicitlyCleared(t *testing.T) {
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, AgentDefinition{Strategy: "ask"})
	h := start(t, s, Input{Goal: "recovery hold"})
	boundary := await(t, h)
	<-h.controller.done
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		tree := st.Trees[h.RunID()]
		tree.RecoveryHold = true
		tree.Version++
		st.Trees[h.RunID()] = tree
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := e.cfg.Store.Load(context.Background())
	snapshot, err := h.Snapshot(context.Background(), testScope)
	if err != nil || !snapshot.RecoveryHold || !reflect.DeepEqual(snapshot.HostActions, []string{"resume_tree", "provide_input"}) {
		t.Fatal("recovery action missing", err, snapshot)
	}
	if _, err := h.ProvideInput(context.Background(), testScope, boundary, "answer", "fact"); err == nil {
		t.Fatal("helper implicitly cleared recovery hold")
	} else {
		var runtimeError *RuntimeError
		if !errors.As(err, &runtimeError) || runtimeError.Code != "recovery_hold" {
			t.Fatal("helper did not use original Signal recovery check", err)
		}
	}
	after, _ := e.cfg.Store.Load(context.Background())
	if !reflect.DeepEqual(before, after) {
		t.Fatal("observer or failed helper mutated recovery-held state")
	}
}
