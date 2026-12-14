package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

var errNoObservation = errors.New("expected tool observation is missing from the request")

func firstLink(st State) RunID {
	for id := range st.AgentLinks {
		return id
	}
	return ""
}

// A delegation-policy rejection (forbidden role, exhausted spawn quota, depth
// limit) is a mistake in the model's request, not a runtime fault. For a role
// that opted into decision admission the rejection is returned as the tool
// observation and the run goes on; without the opt-in the original fail-closed
// behavior is unchanged.
func TestControlPolicyRejectionIsFedBackWithDecisionAdmission(t *testing.T) {
	leaf := orchestrationV02Leaf()
	forbidden := AgentRef{ID: "stranger", Version: "1"}

	t.Run("forbidden_role_is_an_observation", func(t *testing.T) {
		root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
		root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 16, MaxReplans: 4}
		var calls atomic.Int32
		var sawRejection atomic.Bool
		main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			if calls.Add(1) == 1 {
				return orchestrationV02Response(orchestrationV02Call("spawn-stranger", "spawn_agent", SpawnSpec{Role: forbidden, Task: "not allowed"})), nil
			}
			for _, m := range req.Messages {
				if m.Role == "tool" && m.ToolCallID == "spawn-stranger" && strings.Contains(m.Text, "role is not allowed to spawn") {
					sawRejection.Store(true)
				}
			}
			return orchestrationV02Final("proceeding alone"), nil
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": finalModel("must not run")}}, root, leaf)
		h := start(t, s, Input{Goal: "policy", Budget: orchestrationV02Budget()})
		b := await(t, h)
		st := orchestrationV02Snapshot(t, e)
		if b.Run.State != Completed || b.Run.Result.Text != "proceeding alone" {
			t.Fatalf("one rejected spawn ended the run: state=%s reason=%s error=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
		}
		if !sawRejection.Load() {
			t.Fatal("the model never saw the policy rejection")
		}
		if st.Trees[h.RunID()].TotalSpawns != 0 || len(st.AgentLinks) != 0 {
			t.Fatalf("rejected spawn created an identity: tree=%+v links=%+v", st.Trees[h.RunID()], st.AgentLinks)
		}
		found := false
		for _, op := range st.Operations {
			if op.CallID == "spawn-stranger" {
				found = op.State == FailedKnown && op.Result.Error != nil && op.Result.Error.Code == "capability"
			}
		}
		if !found {
			t.Fatal("missing truthful capability failure in the ledger")
		}
		orchestrationV02AssertBudget(t, st, h.RunID())
	})

	t.Run("spawn_quota_is_an_observation", func(t *testing.T) {
		leaf := orchestrationV02Leaf()
		root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
		root.Delegation.MaxTotalSpawns = 1
		root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 16, MaxReplans: 4}
		var calls atomic.Int32
		main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			switch calls.Add(1) {
			case 1:
				return orchestrationV02Response(orchestrationV02Call("spawn-one", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "first"})), nil
			case 2:
				r, err := orchestrationV02Receipts(req)
				if err != nil || len(r) != 1 {
					return ModelResponse{}, err
				}
				return orchestrationV02Response(orchestrationV02Call("close", "close_agent", map[string]any{"target": r[0].ChildRunID})), nil
			case 3:
				return orchestrationV02Response(orchestrationV02Call("spawn-two", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "second"})), nil
			}
			for _, m := range req.Messages {
				if m.Role == "tool" && m.ToolCallID == "spawn-two" && strings.Contains(m.Text, "spawn limit") {
					return orchestrationV02Final("quota spent, proceeding alone"), nil
				}
			}
			return ModelResponse{}, errNoObservation
		})
		worker := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			<-ctx.Done()
			return orchestrationV02Final("canceled"), nil
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
		h := start(t, s, Input{Goal: "quota", Budget: orchestrationV02Budget()})
		b := await(t, h)
		st := orchestrationV02Snapshot(t, e)
		if b.Run.State != Completed || b.Run.Result.Text != "quota spent, proceeding alone" {
			t.Fatalf("quota rejection ended the run: state=%s reason=%s error=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
		}
		if st.Trees[h.RunID()].TotalSpawns != 1 || len(st.AgentLinks) != 1 || !st.AgentLinks[firstLink(st)].Closed {
			t.Fatalf("quota refunded or child not closed: tree=%+v links=%+v", st.Trees[h.RunID()], st.AgentLinks)
		}
		found := false
		for _, op := range st.Operations {
			if op.CallID == "spawn-two" {
				found = op.State == FailedKnown && op.Result.Error != nil && op.Result.Error.Code == "spawn_limit"
			}
		}
		if !found {
			t.Fatal("missing truthful spawn_limit failure")
		}
		orchestrationV02AssertBudget(t, st, h.RunID())
	})

	t.Run("without_admission_the_run_still_fails_closed", func(t *testing.T) {
		root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
		main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			return orchestrationV02Response(orchestrationV02Call("spawn-stranger", "spawn_agent", SpawnSpec{Role: forbidden, Task: "not allowed"})), nil
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": finalModel("must not run")}}, root, leaf)
		h := start(t, s, Input{Goal: "policy", Budget: orchestrationV02Budget()})
		b := await(t, h)
		if b.Run.State != Failed || b.Run.Reason != ReasonTool || b.Run.Result.Error == nil || b.Run.Result.Error.Code != "capability" {
			t.Fatalf("fail-closed semantics changed: state=%s reason=%s error=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
		}
		if st := orchestrationV02Snapshot(t, e); st.Trees[h.RunID()].TotalSpawns != 0 {
			t.Fatal("rejected spawn created an identity without admission")
		}
	})
}

// A host pause cancels the request it interrupts. The interrupted request
// must never be recorded as a provider failure: whichever the controller
// observes first, the request's error or the stop, the run ends suspended on
// the host's pause, ready to be resumed by the next start.
func TestPauseOwnsTheOutcomeOfTheRequestItInterrupts(t *testing.T) {
	for round := 0; round < 12; round++ {
		root := orchestrationV02Root()
		model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			<-ctx.Done()
			return ModelResponse{}, ctx.Err()
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
		h := start(t, s, Input{Goal: "interrupt me", Budget: orchestrationV02Budget()})
		if err := e.RequestPause(context.Background(), h.RunID()); err != nil {
			t.Fatal(err)
		}
		b := await(t, h)
		if b.Run.State != Suspended || b.Run.Reason != ReasonPause || b.Run.Result.Error != nil {
			t.Fatalf("round %d: an interrupted request was blamed on the provider: state=%s reason=%s error=%v pending=%+v", round, b.Run.State, b.Run.Reason, b.Run.Result.Error, b.Run.Pending)
		}
	}
}

// A dispatcher stop records a pause and cancels the task context right after.
// Whichever the controller notices first, the run must end suspended on the
// host's pause; a cancelled context alone still cancels.
func TestRecordedPauseWinsOverACancelledContext(t *testing.T) {
	t.Run("pause_recorded_first", func(t *testing.T) {
		for round := 0; round < 12; round++ {
			root := orchestrationV02Root()
			model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				<-ctx.Done()
				return ModelResponse{}, ctx.Err()
			})
			e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
			ctx, cancel := context.WithCancel(context.Background())
			h, err := s.Start(ctx, Input{Goal: "park me", Budget: orchestrationV02Budget()})
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			if err := e.RequestPause(context.Background(), h.RunID()); err != nil {
				cancel()
				t.Fatal(err)
			}
			cancel()
			b := await(t, h)
			if b.Run.State != Suspended || b.Run.Reason != ReasonPause {
				t.Fatalf("round %d: state=%s reason=%s error=%v", round, b.Run.State, b.Run.Reason, b.Run.Result.Error)
			}
		}
	})
	t.Run("cancel_without_pause_cancels", func(t *testing.T) {
		root := orchestrationV02Root()
		model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			<-ctx.Done()
			return ModelResponse{}, ctx.Err()
		})
		_, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
		ctx, cancel := context.WithCancel(context.Background())
		h, err := s.Start(ctx, Input{Goal: "stop me", Budget: orchestrationV02Budget()})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		b := await(t, h)
		if b.Run.State != Cancelled {
			t.Fatalf("state=%s reason=%s", b.Run.State, b.Run.Reason)
		}
	})
}

// A decision the admission keeps rejecting suspends the run at the replan
// limit. A host Continue asks for one more bounded round: the limit is
// consecutive rejections, so it starts over instead of re-suspending on the
// very next decision.
func TestContinueRestartsTheAdmissionReplanLimit(t *testing.T) {
	root := orchestrationV02Root()
	root.Tools = append(root.Tools, ToolRef{Name: "bash", Version: "1"})
	root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 16, MaxReplans: 1}
	var requests atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		requests.Add(1)
		return orchestrationV02Response(orchestrationV02Call("bad", "bash", map[string]any{"cmd": "", "unknown": 1})), nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "bash", Version: "1", Effect: Idempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string","minLength":1}},"required":["cmd"],"additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{}, errors.New("must not run")
	}}
	_, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}, Tools: []Tool{tool}}, root)
	h := start(t, sess, Input{Goal: "keep failing admission", Budget: orchestrationV02Budget()})
	first := await(t, h)
	if first.Run.State != Suspended || first.Run.Reason != ReasonContext || !strings.Contains(first.Run.Pending.Prompt, "replan limit") {
		t.Fatalf("fixture must suspend at the replan limit: state=%s reason=%s pending=%+v", first.Run.State, first.Run.Reason, first.Run.Pending)
	}
	before := requests.Load()
	h2, err := h.Continue(context.Background(), testScope, first, "host-continue-1")
	if err != nil {
		t.Fatal(err)
	}
	second := await(t, h2)
	if second.Run.State != Suspended || second.Run.Reason != ReasonContext || requests.Load() <= before {
		t.Fatalf("continue must ask the model again under a fresh limit: state=%s reason=%s requests %d -> %d", second.Run.State, second.Run.Reason, before, requests.Load())
	}
}

// With admission on and StrictTools set, a call to a tool the role was not
// given is still denied, as it is without admission, while a call that
// violates a permitted tool's schema is fed back for a bounded re-plan.
// An independent reviewer's permitted tools are its contract; a slip in their
// arguments is not — it used to end the review as a kernel fault.
func TestAdmissionFeedsBackArgumentSlipsButNotForbiddenTools(t *testing.T) {
	bash := ToolFunc{Spec: ToolDefinition{Name: "bash", Version: "1", Effect: Idempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string","minLength":1}},"required":["cmd"],"additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Text: "ran"}, nil
	}}
	// Registered for the engine, but not given to the role below.
	hidden := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Effect: Idempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: "wrote"}, nil }}
	t.Run("forbidden tool is denied when prepared", func(t *testing.T) {
		var requests atomic.Int32
		root := orchestrationV02Root()
		root.Tools = []ToolRef{{Name: "bash", Version: "1"}}
		root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 4, MaxReplans: 3, StrictTools: true}
		model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			requests.Add(1)
			return orchestrationV02Response(orchestrationV02Call("x", "write", map[string]any{"path": "a"})), nil
		})
		_, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}, Tools: []Tool{bash, hidden}}, root)
		b := await(t, start(t, sess, Input{Goal: "stay inside your tools", Budget: orchestrationV02Budget()}))
		if b.Run.State != Failed || b.Run.Result.Error == nil || b.Run.Result.Error.Code != "denied" || requests.Load() != 1 {
			t.Fatalf("a forbidden call must be denied without a re-plan: state=%s reason=%s requests=%d error=%v", b.Run.State, b.Run.Reason, requests.Load(), b.Run.Result.Error)
		}
	})
	t.Run("argument slip is fed back", func(t *testing.T) {
		var requests atomic.Int32
		root := orchestrationV02Root()
		root.Tools = []ToolRef{{Name: "bash", Version: "1"}}
		root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 4, MaxReplans: 3, StrictTools: true}
		model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			if requests.Add(1) == 1 {
				return orchestrationV02Response(orchestrationV02Call("x", "bash", map[string]any{"command": "ls"})), nil
			}
			return ModelResponse{Text: `{"outcome":"dead","reason":"done"}`, Complete: true}, nil
		})
		_, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}, Tools: []Tool{bash}}, root)
		b := await(t, start(t, sess, Input{Goal: "run one command", Budget: orchestrationV02Budget()}))
		if b.Run.State != Completed || requests.Load() != 2 {
			t.Fatalf("an argument slip must be fed back once: state=%s reason=%s requests=%d pending=%+v", b.Run.State, b.Run.Reason, requests.Load(), b.Run.Pending)
		}
	})
}
