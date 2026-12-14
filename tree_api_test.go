package agent

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtendBudgetRevivesBudgetSuspendedTree(t *testing.T) {
	root := orchestrationV02Root()
	root.Tools = append(root.Tools, ToolRef{Name: "bash", Version: "1"})
	var calls atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("op1", "bash", map[string]string{"cmd": "true"})), nil
		}
		if calls.Load() == 2 {
			// Admission of this turn must suspend on the tool-operation budget.
			return orchestrationV02Response(orchestrationV02Call("op2", "bash", map[string]string{"cmd": "true"})), nil
		}
		return orchestrationV02Final("done after renewal"), nil
	})
	budget := orchestrationV02Budget()
	budget.ToolOperations = 1 // one op burns the whole budget; the next admission suspends
	tool := ToolFunc{Spec: ToolDefinition{Name: "bash", Version: "1", Effect: Idempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{JSON: json.RawMessage(`{"exit_code":0}`)}, nil
	}}
	e, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}, Tools: []Tool{tool}}, root)
	h := start(t, sess, Input{Goal: "renew me", Budget: budget})

	deadline := time.Now().Add(5 * time.Second)
	var tree TreeSnapshot
	for {
		tr, err := e.InspectTree(context.Background(), h.RunID(), testScope)
		if err != nil {
			t.Fatal(err)
		}
		tree = tr
		if tree.Root.State == Suspended && tree.Root.Reason == ReasonBudget {
			break
		}
		if tree.Root.State.Terminal() {
			t.Fatalf("tree terminated instead of suspending on budget: %s/%s err=%v", tree.Root.State, tree.Root.Reason, tree.Root.Result.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("no budget suspension observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	used := tree.Budget.Counters.ToolOperations
	if used == 0 {
		t.Fatal("fixture should have burned tool operations")
	}
	before := tree.Root.Budget

	h2, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{ModelRequests: 8, ToolOperations: 10, ActiveDuration: time.Minute}, tree.Version)
	if err != nil {
		t.Fatal(err)
	}
	if h2 == nil {
		t.Fatal("expected a handle for the revived tree")
	}
	end := await(t, h2)
	if end.Run.State != Completed {
		t.Fatalf("renewed tree did not complete: %s/%s %v", end.Run.State, end.Run.Reason, end.Run.Result.Error)
	}
	after, err := e.InspectTree(context.Background(), h.RunID(), testScope)
	if err != nil {
		t.Fatal(err)
	}
	if after.Root.Budget.ToolOperations != before.ToolOperations+10 {
		t.Fatalf("root budget not extended: %+v", after.Root.Budget)
	}
	if after.Budget.Limit.ToolOperations != before.ToolOperations+10 {
		t.Fatalf("account limit not extended: %+v", after.Budget.Limit)
	}
	// Usage is kept, not refunded: the counter only grows after renewal (op2 runs
	// on the revived tree). A refund would have reset it below the pre-renewal 1.
	if after.Budget.Counters.ToolOperations < used {
		t.Fatalf("usage must be kept across renewal: %d -> %d", used, after.Budget.Counters.ToolOperations)
	}
}

func TestExtendBudgetRejectsNonBudgetSuspensionAndBadDeltas(t *testing.T) {
	root := orchestrationV02Root()
	var calls atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		n := calls.Add(1)
		if n == 1 {
			return orchestrationV02Response(orchestrationV02Call("bad", "bash", map[string]string{"cmd": "false"})), nil
		}
		return orchestrationV02Final("unreachable"), nil
	})
	e, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
	h := start(t, sess, Input{Goal: "tool failure", Budget: orchestrationV02Budget()})
	end := await(t, h)
	if end.Run.State != Failed {
		t.Fatalf("expected a tool failure, got %s/%s", end.Run.State, end.Run.Reason)
	}
	tree, err := e.InspectTree(context.Background(), h.RunID(), testScope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{ToolOperations: 10}, tree.Version); err == nil {
		t.Fatal("a failed (non-budget) tree must not be revivable")
	}
	if _, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{ToolOperations: -1}, tree.Version); err == nil {
		t.Fatal("negative delta accepted")
	}
	if _, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{}, tree.Version); err == nil {
		t.Fatal("empty delta accepted")
	}
	if _, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{ActiveDuration: time.Minute, Deadline: time.Now().Add(time.Hour)}, tree.Version); err == nil {
		t.Fatal("absolute deadline extension accepted")
	}
}

// An exhausted child under a root that is still live is renewed through the
// same call: addressing the root would be rejected (it is not the suspended
// unit) and the tree would wait on a cell that can never schedule again.
func TestExtendBudgetRevivesAnExhaustedChild(t *testing.T) {
	leaf := orchestrationV02Leaf()
	leaf.Tools = append(leaf.Tools, ToolRef{Name: "bash", Version: "1"})
	leaf.Delegation.AllowWrites = true
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Tools = append(root.Tools, ToolRef{Name: "bash", Version: "1"})
	root.Delegation.AllowWrites = true
	root.DecisionAdmission = DecisionAdmissionPolicy{MaxCalls: 16, MaxReplans: 4}
	var rootCalls atomic.Int32
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch rootCalls.Add(1) {
		case 1:
			// The child may run exactly one tool operation; its next one is refused.
			return orchestrationV02Response(orchestrationV02Call("spawn-leaf", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "work", Budget: Budget{ModelRequests: 4, ToolOperations: 1}})), nil
		case 2:
			r, err := orchestrationV02Receipts(req)
			if err != nil || len(r) != 1 {
				return ModelResponse{}, err
			}
			return orchestrationV02Response(orchestrationV02Call("join", "wait_agents", WaitSpec{Targets: []RunID{r[0].ChildRunID}, Mode: WaitAll, Timeout: time.Minute})), nil
		}
		return orchestrationV02Final("root done"), nil
	})
	var leafCalls atomic.Int32
	worker := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		switch leafCalls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("only-op", "bash", map[string]string{"cmd": "true"})), nil
		case 2:
			return orchestrationV02Response(orchestrationV02Call("second-op", "bash", map[string]string{"cmd": "true"})), nil
		}
		return orchestrationV02Final("leaf done"), nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "bash", Version: "1", Effect: Idempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"],"additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{JSON: json.RawMessage(`{"exit_code":0}`)}, nil
	}}
	e, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}, Tools: []Tool{tool}}, root, leaf)
	h := start(t, sess, Input{Goal: "renew my child", Budget: Budget{ModelRequests: 24, ToolOperations: 48, Tokens: 1000000}})
	deadline := time.Now().Add(5 * time.Second)
	var tree TreeSnapshot
	for {
		tr, err := e.InspectTree(context.Background(), h.RunID(), testScope)
		if err != nil {
			t.Fatal(err)
		}
		tree = tr
		done := false
		for _, r := range tree.Runs {
			if r.ParentRunID != "" && r.State == Suspended && r.Reason == ReasonBudget {
				done = true
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child never suspended on its budget: root=%s/%s runs=%d", tree.Root.State, tree.Root.Reason, len(tree.Runs))
		}
		time.Sleep(5 * time.Millisecond)
	}
	var child Run
	for _, r := range tree.Runs {
		if r.ParentRunID != "" && r.State == Suspended && r.Reason == ReasonBudget {
			child = r
		}
	}
	if child.Counters.ToolOperations != 1 {
		t.Fatalf("fixture must have spent the child budget: %+v", child.Counters)
	}
	if _, err := e.ExtendBudget(context.Background(), h.RunID(), testScope, Budget{ToolOperations: 4}, tree.Version); err == nil {
		t.Fatal("renewal addressed at the non-suspended root must be rejected")
	}
	var h2 *RunHandle
	var err error
	for attempt := 0; attempt < 50; attempt++ {
		// The live tree advances its version; a stale read is a plain conflict.
		tree, err = e.InspectTree(context.Background(), h.RunID(), testScope)
		if err != nil {
			t.Fatal(err)
		}
		h2, err = e.ExtendBudget(context.Background(), child.ID, testScope, Budget{ToolOperations: 4}, tree.Version)
		if err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("child renewal failed: %v", err)
	}
	end := await(t, h2)
	if end.Run.State != Completed || end.Run.Result.Text != "root done" {
		t.Fatalf("tree did not finish after the child renewal: state=%s reason=%s error=%v", end.Run.State, end.Run.Reason, end.Run.Result.Error)
	}
	after, err := e.InspectTree(context.Background(), h.RunID(), testScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range after.Runs {
		if r.ID == child.ID && (r.State != Completed || r.Counters.ToolOperations != 2) {
			t.Fatalf("child must finish on renewed budget with usage kept: state=%s/%s counters=%+v", r.State, r.Reason, r.Counters)
		}
	}
}
