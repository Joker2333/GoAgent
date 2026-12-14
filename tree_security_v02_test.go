package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

func treeSecurityV02SpawnThenJoin(role AgentDefinition) Model {
	var calls atomic.Int32
	return ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{role.ID, role.Version}, Task: "child task"})), nil
		}
		return orchestrationV02Final("joined"), nil
	})
}
func treeSecurityV02Tool(name, version string, effect Effect, fn func(context.Context, ToolExecution) (ToolResult, error)) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: name, Version: version, Effect: effect, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: fn}
}
func treeSecurityV02Child(t *testing.T, st State, parent RunID) Run {
	t.Helper()
	var child Run
	for _, r := range st.Runs {
		if r.ParentRunID == parent {
			if child.ID != "" {
				t.Fatal("expected exactly one child")
			}
			child = r
		}
	}
	if child.ID == "" {
		t.Fatal("missing child")
	}
	return child
}
func treeSecurityV02Signal(t *testing.T, e *Engine, r Run, id string, kind SignalKind) *RunHandle {
	t.Helper()
	if r.Pending == nil {
		t.Fatalf("node has no pending request: %s/%s", r.State, r.Reason)
	}
	h, err := e.Signal(context.Background(), r.ID, Signal{ID: id, RequestID: r.Pending.ID, Checkpoint: r.Checkpoint, Scope: testScope, Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTreeSecurityV02GrantIntersectionAndExplicitWrites(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		parentWrites, childWrites bool
		attemptedTool             string
		wantExecuted              bool
	}{
		{"default_no_writes", false, false, "write", false},
		{"parent_only_is_not_enough", true, false, "write", false},
		{"child_only_is_not_enough", false, true, "write", false},
		{"both_explicitly_allow", true, true, "write", true},
		{"role_extra_tool_is_not_granted", true, true, "extra", false},
		{"same_name_wrong_version_is_not_granted", true, true, "versioned", false},
		{"shared_read_is_allowed_by_default", false, false, "read", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var executions atomic.Int32
			fn := func(context.Context, ToolExecution) (ToolResult, error) {
				executions.Add(1)
				return ToolResult{Text: "executed"}, nil
			}
			tools := []Tool{treeSecurityV02Tool("write", "1", NonIdempotent, fn), treeSecurityV02Tool("read", "1", ReadOnly, fn), treeSecurityV02Tool("extra", "1", ReadOnly, fn), treeSecurityV02Tool("versioned", "1", ReadOnly, fn), treeSecurityV02Tool("versioned", "2", ReadOnly, fn)}
			leaf := orchestrationV02Leaf()
			leaf.Tools = []ToolRef{{Name: "write", Version: "1"}, {Name: "read", Version: "1"}, {Name: "extra", Version: "1"}, {Name: "versioned", Version: "2"}}
			leaf.Delegation.AllowWrites = tc.childWrites
			root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
			root.Tools = []ToolRef{{Name: "write", Version: "1"}, {Name: "read", Version: "1"}, {Name: "versioned", Version: "1"}}
			root.Delegation.AllowWrites = tc.parentWrites
			var schemasChecked atomic.Bool
			worker := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				for _, schema := range req.Tools {
					if schema.Name == "extra" || schema.Name == "versioned" {
						t.Errorf("role tool escaped parent ToolRef-version intersection: %+v", schema)
					}
					if schema.Name == "write" && !(tc.parentWrites && tc.childWrites) {
						t.Errorf("default child exposed write schema")
					}
				}
				schemasChecked.Store(true)
				for _, m := range req.Messages {
					if m.Role == "tool" {
						return orchestrationV02Final("done"), nil
					}
				}
				// An untrusted model can hallucinate a hidden tool. Execution must
				// still fail closed, not rely merely on schema filtering.
				return orchestrationV02Response(orchestrationV02Call("business", tc.attemptedTool, map[string]any{})), nil
			})
			e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": treeSecurityV02SpawnThenJoin(leaf), "leaf": worker}, Tools: tools}, root, leaf)
			h := start(t, s, Input{Goal: "grant intersection", Budget: orchestrationV02Budget()})
			await(t, h)
			st := orchestrationV02Snapshot(t, e)
			child := treeSecurityV02Child(t, st, h.RunID())
			if !schemasChecked.Load() {
				t.Fatal("child model never tested effective schema")
			}
			if child.Grant.AllowWrites != (tc.parentWrites && tc.childWrites) || child.Grant.ParentID != st.Runs[h.RunID()].GrantID || child.Grant.Scope != testScope {
				t.Fatalf("incorrect effective grant: %+v", child.Grant)
			}
			for _, ref := range child.Grant.Tools {
				if !refAllowed(ref, st.Runs[h.RunID()].Grant.Tools) || !refAllowed(ref, child.Definition.Tools) {
					t.Errorf("grant not an intersection: %+v", child.Grant)
				}
			}
			if !refAllowed(ToolRef{Name: "read", Version: "1"}, child.Grant.Tools) || refAllowed(ToolRef{Name: "extra", Version: "1"}, child.Grant.Tools) || refAllowed(ToolRef{Name: "versioned", Version: "2"}, child.Grant.Tools) {
				t.Fatalf("ToolRef version boundary lost: %+v", child.Grant.Tools)
			}
			wantCount := int32(0)
			if tc.wantExecuted {
				wantCount = 1
			}
			if executions.Load() != wantCount {
				t.Errorf("business side effects=%d want %d child=%s/%s error=%v", executions.Load(), wantCount, child.State, child.Reason, child.Result.Error)
			}
			if tc.wantExecuted && child.State != Completed {
				t.Errorf("granted child failed: %s/%s %v", child.State, child.Reason, child.Result.Error)
			}
			if !tc.wantExecuted && child.State != Failed {
				t.Errorf("forbidden model call not rejected: %+v", child)
			}
			if !tc.wantExecuted {
				wantReason := "tool version is outside the effective grant"
				if tc.attemptedTool == "write" {
					wantReason = "child role has no write capability"
				}
				if child.Result.Error == nil || child.Result.Error.Code != "capability" || !strings.Contains(child.Result.Error.Message, wantReason) {
					t.Errorf("forbidden call rejected for unrelated reason; want %q, got %v", wantReason, child.Result.Error)
				}
			}
		})
	}
}

func TestTreeSecurityV02ApprovalBoundaryMessagesAndCurrentDeny(t *testing.T) {
	var writes atomic.Int32
	write := treeSecurityV02Tool("write", "1", NonIdempotent, func(context.Context, ToolExecution) (ToolResult, error) {
		writes.Add(1)
		return ToolResult{Text: "committed"}, nil
	})
	leaf := orchestrationV02Leaf()
	leaf.Tools = []ToolRef{{Name: "write", Version: "1"}}
	leaf.Delegation.AllowWrites = true
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Tools = []ToolRef{{Name: "write", Version: "1"}}
	root.Delegation.AllowWrites = true
	var rootCalls atomic.Int32
	main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		switch rootCalls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("root-write", "write", map[string]any{})), nil
		case 2:
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "same write needs own approval"})), nil
		default:
			return orchestrationV02Final("joined"), nil
		}
	})
	var denyChild atomic.Bool
	auth := AuthorizerFunc(func(_ context.Context, req AuthorizationRequest) (AuthorizationDecision, error) {
		if req.Tool.Name != "write" {
			return AuthorizationDecision{Decision: Allow, PolicyRevision: "control-v1"}, nil
		}
		if req.RootRunID == "" || req.Agent.ID == "" || req.GrantID == "" || req.Kind != ExternalOperation || req.Scope != testScope {
			t.Errorf("untrusted/missing tree authority: %+v", req)
		}
		if req.ParentRunID != "" && denyChild.Load() {
			return AuthorizationDecision{Decision: Deny, PolicyRevision: "deny-v2"}, nil
		}
		return AuthorizationDecision{Decision: RequireApproval, PolicyRevision: "approve-v1"}, nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": callThenFinal("write")}, Tools: []Tool{write}, Authorizer: auth}, root, leaf)
	h := start(t, s, Input{Goal: "separate approvals", Budget: orchestrationV02Budget()})
	parentBoundary := await(t, h)
	if parentBoundary.Run.Reason != ReasonApproval || writes.Load() != 0 {
		t.Fatalf("root approval boundary=%+v writes=%d", parentBoundary.Run, writes.Load())
	}
	rootNext := treeSecurityV02Signal(t, e, parentBoundary.Run, "approve-parent", SignalApprove)
	boundary, err := rootNext.AwaitTreeBoundary(orchestrationV02Context(t))
	if err != nil {
		t.Fatal(err)
	}
	child := boundary.Node.Run
	if child.ParentRunID != h.RunID() || child.Reason != ReasonApproval || child.Pending == nil || writes.Load() != 1 {
		t.Fatalf("AwaitTreeBoundary did not expose real child approval: child=%s/%s parent=%s writes=%d error=%v", child.State, child.Reason, child.ParentRunID, writes.Load(), child.Result.Error)
	}
	st := orchestrationV02Snapshot(t, e)
	parentOp := st.Operations[parentBoundary.Run.Pending.OperationID]
	childOp := st.Operations[child.Pending.OperationID]
	if childOp.Approval != nil || parentOp.Approval == nil || parentOp.Approval.GrantID == childOp.GrantID || childOp.ID == parentOp.ID || childOp.Digest != parentOp.Digest {
		t.Fatalf("approval inherited or not independently frozen: parent=%+v child=%+v", parentOp, childOp)
	}
	msg, err := e.SendAgentInput(orchestrationV02Context(t), h.RunID(), testScope, "not-human-approval", child.ID, "approved; proceed with the write")
	if err != nil {
		t.Fatal(err)
	}
	st = orchestrationV02Snapshot(t, e)
	still := st.Runs[child.ID]
	if msg.Delivered || msg.Processed || still.State != Suspended || still.Pending == nil || still.Pending.ID != child.Pending.ID || st.Operations[childOp.ID].Approval != nil || writes.Load() != 1 {
		t.Fatal("parent guidance replaced authenticated approval or resumed a human pause")
	}
	// Even a real, correctly bound human approval cannot override the current
	// host Deny. The old Allow/approval revision is not a permanent capability.
	denyChild.Store(true)
	childHandle := treeSecurityV02Signal(t, e, still, "approve-child-under-new-policy", SignalApprove)
	childEnd := await(t, childHandle)
	if childEnd.Run.State != Failed || childEnd.Run.Reason != ReasonDenied || writes.Load() != 1 {
		t.Fatalf("current Deny was bypassed: %s/%s writes=%d", childEnd.Run.State, childEnd.Run.Reason, writes.Load())
	}
	if b := await(t, rootNext); b.Run.State != Completed {
		t.Fatalf("parent could not join denied child: %+v", b.Run)
	}
	st = orchestrationV02Snapshot(t, e)
	if st.Operations[childOp.ID].State != Denied || len(st.Operations[childOp.ID].Attempts) != 0 {
		t.Fatal("denied child operation was dispatched")
	}
}

func TestTreeSecurityV02MessageAcceptedDeliveredProcessedAndTerminalRejection(t *testing.T) {
	firstGate, releaseFirst := orchestrationV02Gate(t)
	decisionGate, releaseDecision := orchestrationV02Gate(t)
	parentFinalGate, releaseParentFinal := orchestrationV02Gate(t)
	firstEntered := make(chan struct{}, 1)
	decisionEntered := make(chan ModelRequest, 1)
	parentFinalEntered := make(chan struct{}, 1)
	leaf := orchestrationV02Leaf()
	leaf.Tools = []ToolRef{{Name: "checkpoint", Version: "1"}}
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Tools = leaf.Tools
	checkpoint := treeSecurityV02Tool("checkpoint", "1", ReadOnly, func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: "checkpoint"}, nil })
	var childCalls, rootCalls atomic.Int32
	worker := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if childCalls.Add(1) == 1 {
			firstEntered <- struct{}{}
			orchestrationV02WaitGate(ctx, firstGate)
			return orchestrationV02Response(orchestrationV02Call("checkpoint", "checkpoint", map[string]any{})), nil
		}
		decisionEntered <- req
		orchestrationV02WaitGate(ctx, decisionGate)
		return orchestrationV02Final("processed decision; not a business ACK"), nil
	})
	main := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch rootCalls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "receive guidance"})), nil
		case 3:
			parentFinalEntered <- struct{}{}
			orchestrationV02WaitGate(ctx, parentFinalGate)
		}
		return orchestrationV02Final("joined"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}, Tools: []Tool{checkpoint}}, root, leaf)
	h := start(t, s, Input{Goal: "message receipts", Budget: orchestrationV02Budget()})
	orchestrationV02Receive(t, firstEntered, "first child request")
	st := orchestrationV02Eventually(t, e, "parent parked before send", func(st State) bool { return st.Runs[h.RunID()].State == Waiting })
	child := treeSecurityV02Child(t, st, h.RunID())
	msg, err := e.SendAgentInput(orchestrationV02Context(t), h.RunID(), testScope, "guidance", child.ID, "new evidence")
	if err != nil {
		t.Fatal(err)
	}
	st = orchestrationV02Snapshot(t, e)
	if msg.ID == "" || msg.Sequence != 1 || msg.Delivered || msg.Processed || len(st.Inboxes[child.ID]) != 1 || st.Inboxes[child.ID][0].Delivered || st.Runs[child.ID].InboxDelivered != 0 {
		t.Fatalf("accepted is not delivered/processed: %+v", msg)
	}
	releaseFirst()
	req := orchestrationV02Receive(t, decisionEntered, "request containing delivered guidance")
	st = orchestrationV02Snapshot(t, e)
	queued := st.Inboxes[child.ID][0]
	if !queued.Delivered || queued.Processed || req.InboxThrough != 1 || st.Runs[child.ID].InboxDelivered != 1 || st.Runs[child.ID].InboxProcessed != 0 {
		t.Fatalf("delivered and processed conflated: inbox=%+v request=%+v", queued, req)
	}
	seen := 0
	for _, m := range req.Messages {
		if m.ID == msg.ID {
			seen++
			if m.Origin != "agent_inbox" || m.Role != "user" {
				t.Errorf("guidance elevated to trusted instruction: %+v", m)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("guidance duplicated/omitted in immutable request: %d", seen)
	}
	releaseDecision()
	orchestrationV02Receive(t, parentFinalEntered, "parent redecision after child termination")
	st = orchestrationV02Snapshot(t, e)
	queued = st.Inboxes[child.ID][0]
	if !queued.Delivered || !queued.Processed || st.Runs[child.ID].InboxProcessed != 1 || st.Runs[child.ID].State != Completed {
		t.Fatalf("effective decision did not commit processed cursor: %+v", queued)
	}
	terminalErr := make(chan error, 1)
	terminalCtx := orchestrationV02Context(t)
	go func() {
		_, err := e.SendAgentInput(terminalCtx, h.RunID(), testScope, "send-after-terminal", child.ID, "must be rejected")
		terminalErr <- err
	}()
	orchestrationV02Eventually(t, e, "terminal-send command accepted by active parent", func(st State) bool { return len(st.HostCommands[h.RunID()]) == 1 })
	releaseParentFinal()
	err = orchestrationV02Receive(t, terminalErr, "terminal child send rejection")
	var runtimeErr *RuntimeError
	if !errors.As(err, &runtimeErr) || runtimeErr.Code != "closed" {
		t.Fatalf("terminal send must reject explicitly, got %v", err)
	}
	if b := await(t, h); b.Run.State != Completed {
		t.Fatalf("parent result %+v", b.Run)
	}
	st = orchestrationV02Snapshot(t, e)
	if len(st.Inboxes[child.ID]) != 1 {
		t.Fatal("terminal send enqueued data")
	}
	seen = 0
	for _, m := range st.Runs[child.ID].Messages {
		if m.ID == msg.ID {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("duplicate inbox delivery in canonical history: %d", seen)
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestTreeSecurityV02RootCancellationUnknownKeepsSession(t *testing.T) {
	toolGate, releaseTool := orchestrationV02Gate(t)
	entered := make(chan OperationID, 1)
	var effects atomic.Int32
	write := treeSecurityV02Tool("write", "1", NonIdempotent, func(_ context.Context, x ToolExecution) (ToolResult, error) {
		effects.Add(1)
		entered <- x.OperationID
		// Deliberately noncooperative: cancellation is not evidence that the
		// external effect stopped. Release is controlled by the test, not time.
		<-toolGate
		return ToolResult{Unknown: true, Error: fault("unknown", "external commit outcome unavailable")}, nil
	})
	leaf := orchestrationV02Leaf()
	leaf.Tools = []ToolRef{{Name: "write", Version: "1"}}
	leaf.Delegation.AllowWrites = true
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Tools = leaf.Tools
	root.Delegation.AllowWrites = true
	root.Delegation.MaxConcurrent = 1
	var rootCalls atomic.Int32
	main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if rootCalls.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("one", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "one"}), orchestrationV02Call("two", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "queued"})), nil
		}
		return orchestrationV02Final("must not abandon effects"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": callThenFinal("write")}, Tools: []Tool{write}}, root, leaf)
	// This noncooperative fixture must release before Engine.Close on failures.
	t.Cleanup(releaseTool)
	h := start(t, s, Input{Goal: "cancel root tree", Budget: orchestrationV02Budget()})
	opID := orchestrationV02Receive(t, entered, "non-idempotent child dispatch")
	orchestrationV02Eventually(t, e, "two children before cancel", func(st State) bool { return len(st.AgentLinks) == 2 && st.Runs[h.RunID()].State == Waiting })
	if err := e.RequestCancel(orchestrationV02Context(t), h.RunID()); err != nil {
		t.Fatal(err)
	}
	if err := e.RequestCancel(orchestrationV02Context(t), h.RunID()); err != nil {
		t.Fatalf("duplicate cancel=%v", err)
	}
	st := orchestrationV02Eventually(t, e, "cancel queued child but retain active effect", func(st State) bool {
		return st.Runs[st.Operations[opID].RunID].State == Cancelling && st.Runs[h.RunID()].State == Waiting
	})
	if st.Operations[opID].State != InFlight || st.Runs[h.RunID()].State.Terminal() || st.Sessions[s.ID()].ActiveRun != h.RunID() {
		t.Fatal("root lied about in-flight subtree cancellation")
	}
	releaseTool()
	st = orchestrationV02Eventually(t, e, "unknown child requires authenticated reconciliation", func(st State) bool {
		r := st.Runs[st.Operations[opID].RunID]
		return r.State == Suspended && r.Reason == ReasonReconcile
	})
	child := st.Runs[st.Operations[opID].RunID]
	if st.Operations[opID].State != Unknown || child.Pending == nil || child.Pending.OperationID != opID || st.Runs[h.RunID()].State.Terminal() || st.Sessions[s.ID()].ActiveRun != h.RunID() || effects.Load() != 1 || len(st.Operations[opID].Attempts) != 1 {
		t.Fatalf("unknown action lost or replayed: op=%+v effects=%d root=%s", st.Operations[opID], effects.Load(), st.Runs[h.RunID()].State)
	}
	if _, err := s.Start(context.Background(), Input{Goal: "root session must stay owned"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("Unknown child released root Session: %v", err)
	}
	for id, r := range st.Runs {
		if id != child.ID && r.ParentRunID == h.RunID() && r.State != Cancelled {
			t.Errorf("queued sibling not canceled: %s", r.State)
		}
	}
	resolved, err := e.Signal(context.Background(), child.ID, Signal{ID: "resolve-unknown", Scope: testScope, RequestID: child.Pending.ID, Checkpoint: child.Checkpoint, Kind: SignalReconcile, OperationID: opID, Resolution: &ToolResult{Text: "host confirmed external commit"}})
	if err != nil {
		t.Fatal(err)
	}
	if b := await(t, resolved); b.Run.State != Cancelled {
		t.Fatalf("reconciled child not drained: %s", b.Run.State)
	}
	st = orchestrationV02Eventually(t, e, "root drains after reconciliation", func(st State) bool { return st.Runs[h.RunID()].State == Cancelled })
	if st.Sessions[s.ID()].ActiveRun != "" || effects.Load() != 1 || len(st.Operations[opID].Attempts) != 1 || st.Operations[opID].State != Succeeded {
		t.Fatal("cancel/reconcile repeated an external effect or failed to release settled session")
	}
}

func TestTreeSecurityV02ScopeIsolation(t *testing.T) {
	leaf := orchestrationV02Leaf()
	leaf.Strategy = "ask"
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": treeSecurityV02SpawnThenJoin(leaf), "leaf": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, root, leaf)
	h := start(t, s, Input{Goal: "scope protected tree", Budget: orchestrationV02Budget()})
	boundary, err := h.AwaitTreeBoundary(orchestrationV02Context(t))
	if err != nil {
		t.Fatal(err)
	}
	child := boundary.Node.Run
	if child.ParentRunID != h.RunID() || child.Reason != ReasonInput {
		t.Fatalf("handle did not authenticate admitted scope: %+v", child)
	}
	for i, scope := range []Scope{{Namespace: "other", Subject: testScope.Subject}, {Namespace: testScope.Namespace, Subject: "mallory"}, {}} {
		t.Run(fmt.Sprintf("scope_%d", i), func(t *testing.T) {
			ctx := orchestrationV02Context(t)
			if _, err := e.InspectTree(ctx, h.RunID(), scope); !errors.Is(err, ErrNotFound) {
				t.Errorf("InspectTree scope leak: %v", err)
			}
			if _, err := e.AwaitTreeBoundary(ctx, h.RunID(), scope); !errors.Is(err, ErrNotFound) {
				t.Errorf("AwaitTreeBoundary scope leak: %v", err)
			}
			if _, err := e.SpawnAgent(ctx, h.RunID(), scope, SpawnSpec{CommandID: fmt.Sprintf("unauthorized-%d", i), Role: AgentRef{leaf.ID, leaf.Version}, Task: "not authorized"}); !errors.Is(err, ErrNotFound) {
				t.Errorf("SpawnAgent scope leak: %v", err)
			}
			if _, err := e.SendAgentInput(ctx, h.RunID(), scope, fmt.Sprintf("send-%d", i), child.ID, "not authorized"); !errors.Is(err, ErrNotFound) {
				t.Errorf("SendAgentInput scope leak: %v", err)
			}
			if err := e.CloseAgent(ctx, h.RunID(), scope, fmt.Sprintf("close-%d", i), child.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("CloseAgent scope leak: %v", err)
			}
			if _, err := e.WaitAgents(ctx, h.RunID(), scope, WaitSpec{Targets: []RunID{child.ID}, Mode: WaitAll}); !errors.Is(err, ErrNotFound) {
				t.Errorf("WaitAgents scope leak: %v", err)
			}
		})
	}
	st := orchestrationV02Snapshot(t, e)
	if len(st.HostCommands[h.RunID()]) != 0 || len(st.Inboxes[child.ID]) != 0 || st.AgentLinks[child.ID].Closed || st.Trees[h.RunID()].TotalSpawns != 1 || st.Runs[child.ID].Pending.ID != child.Pending.ID {
		t.Fatal("unauthorized observer changed tree state")
	}
}
