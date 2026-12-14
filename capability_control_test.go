package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestCapabilityWaitCountsAgainstMaxControlOps(t *testing.T) {
	root := orchestrationV02Root()
	root.Delegation.MaxControlOps = 1
	var calls atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		n := calls.Add(1)
		return orchestrationV02Response(orchestrationV02Call(string(rune('a'+n)), "wait_capability", CapabilityWaitSpec{Requires: []string{"missing"}, Timeout: time.Millisecond})), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
	h := start(t, s, Input{Goal: "control quota", Budget: orchestrationV02Budget()})
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonBudget || calls.Load() != 2 {
		t.Fatalf("control quota not enforced: %s/%s calls=%d error=%v", b.Run.State, b.Run.Reason, calls.Load(), b.Run.Result.Error)
	}
	st := orchestrationV02Snapshot(t, e)
	if len(st.Operations) != 1 || st.BudgetAccounts[h.RunID()].ControlOperations != 1 || len(st.Waits) != 0 {
		t.Fatalf("control quota duplicated charge or leaked wait: ops=%d account=%+v waits=%+v", len(st.Operations), st.BudgetAccounts[h.RunID()], st.Waits)
	}
	for _, op := range st.Operations {
		if op.Tool.Name != "wait_capability" || op.Kind != RuntimeControl || op.State != Succeeded || !op.Observed {
			t.Fatalf("bad control operation %+v", op)
		}
	}
}

func TestCapabilityWaitLegacyChildrenKindStillDefaults(t *testing.T) {
	st := NewState()
	st.Runs["child"] = Run{ID: "child", State: Completed}
	for _, kind := range []WaitKind{"", WaitChildren} {
		result, ready := waitReady(st, WaitRecord{RunID: "parent", Kind: kind, Targets: []RunID{"child"}, Mode: WaitAll}, time.Now())
		if !ready || result.TimedOut || len(result.Results) != 1 {
			t.Fatalf("legacy child wait kind %q changed", kind)
		}
	}
}
