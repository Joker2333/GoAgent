package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func waitCancelV04Fixture(t *testing.T) (*Engine, State, Run, Operation) {
	t.Helper()
	e, _, st, r := schedulerV04Fixture(t)
	args, _ := json.Marshal(WaitSpec{Targets: []RunID{"child"}, Mode: WaitAll})
	op := Operation{OperationV02: OperationV02{RootRunID: r.ID, GrantID: r.GrantID, Kind: RuntimeControl}, ID: "wait-op", RunID: r.ID, SegmentID: r.SegmentID, Scope: r.Scope, CallID: "wait-call", Tool: ToolRef{Name: "wait_agents", Version: "1"}, Arguments: args, State: InFlight}
	r.Operations = []OperationID{op.ID}
	r.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: op.CallID, Name: "wait_agents", Arguments: args}}}}
	st.Runs[r.ID] = r
	st.Operations[op.ID] = op
	w := st.Waits[r.ID]
	w.Automatic = false
	w.OperationID = op.ID
	st.Waits[r.ID] = w
	return e, st, r, op
}

func waitCancelV04AssertAborted(t *testing.T, st State, r Run, id OperationID) {
	t.Helper()
	op := st.Operations[id]
	if op.State != FailedKnown || op.Result.Error == nil || op.Result.Error.Code != "wait_cancelled" || op.Result.Unknown || !op.Observed {
		t.Fatalf("internal wait not accurately closed and observed: %+v", op)
	}
	matched := 0
	for _, m := range r.Messages {
		if m.Role == "tool" && m.OperationID == id && m.ToolCallID == op.CallID && m.Origin == "runtime_wait_aborted" {
			matched++
		}
	}
	if matched != 1 {
		t.Fatalf("cancel observation count=%d messages=%+v", matched, r.Messages)
	}
	audited := 0
	for _, event := range st.Events {
		if event.Kind == "runtime_wait_aborted" && event.OperationID == id {
			audited++
		}
	}
	if audited != 1 {
		t.Fatalf("cancel audit count=%d", audited)
	}
}

func TestWaitCancelV04InactiveClosesBeforeDrainOverwrite(t *testing.T) {
	e, st, r, op := waitCancelV04Fixture(t)
	if err := e.stopInactive(&st, &r, "cancel"); err != nil {
		t.Fatal(err)
	}
	waitCancelV04AssertAborted(t, st, r, op.ID)
	if w := st.Waits[r.ID]; !w.Automatic || w.OperationID != "" || w.Drain != "cancel" {
		t.Fatalf("missing automatic drain: %+v", w)
	}
	if err := e.stopInactive(&st, &r, "cancel"); err != nil {
		t.Fatal(err)
	}
	waitCancelV04AssertAborted(t, st, r, op.ID)
}

func TestWaitCancelV04InactiveTerminalAndPause(t *testing.T) {
	for _, kind := range []string{"cancel", "pause"} {
		t.Run(kind, func(t *testing.T) {
			e, st, r, op := waitCancelV04Fixture(t)
			child := st.Runs["child"]
			child.State = Completed
			st.Runs[child.ID] = child
			if err := e.stopInactive(&st, &r, kind); err != nil {
				t.Fatal(err)
			}
			if kind == "pause" {
				if st.Operations[op.ID].State != InFlight || st.Waits[r.ID].OperationID != op.ID {
					t.Fatal("pause destroyed a resumable internal wait")
				}
			} else {
				waitCancelV04AssertAborted(t, st, r, op.ID)
				if r.State != Cancelled || r.Reason != ReasonCancel {
					t.Fatalf("cancel reason changed: %+v", r)
				}
				if _, exists := st.Waits[r.ID]; exists {
					t.Fatal("terminal wait retained")
				}
			}
		})
	}
}

func TestWaitCancelV04LateSettleCannotOverwriteCancellation(t *testing.T) {
	e, st, r, op := waitCancelV04Fixture(t)
	r.State = Running
	st.Runs[r.ID] = r
	child := st.Runs["child"]
	child.State = Completed
	st.Runs[child.ID] = child
	op.State = FailedKnown
	op.Result.Error = fault("wait_cancelled", "internal wait cancelled")
	op.Observed = true
	st.Operations[op.ID] = op
	schedulerV04Save(t, e, st)
	c := newController(e, context.Background(), r)
	_, _ = c.settleWait()
	after, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Operations[op.ID]; got.State != FailedKnown || got.Result.Error == nil || got.Result.Error.Code != "wait_cancelled" || !got.Observed {
		t.Fatalf("late settle overwrote cancelled result: %+v", got)
	}
}

func waitCancelV04ParkedTree(t *testing.T, ctx context.Context, timeout time.Duration) (*Engine, *RunHandle, OperationID, *schedulerV04CountingStore) {
	t.Helper()
	leaf := orchestrationV02Leaf()
	leaf.Strategy = "ask"
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	var calls atomic.Int32
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch calls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "wait for input"})), nil
		case 2:
			receipts, err := orchestrationV02Receipts(req)
			if err != nil || len(receipts) != 1 {
				return ModelResponse{}, errors.New("missing child receipt")
			}
			return orchestrationV02Response(orchestrationV02Call("wait", "wait_agents", WaitSpec{Targets: []RunID{receipts[0].ChildRunID}, Mode: WaitAll, Timeout: timeout})), nil
		default:
			return orchestrationV02Final("timeout observed; join child"), nil
		}
	})
	store := &schedulerV04CountingStore{Store: NewMemoryStore()}
	e, s := orchestrationV02Engine(t, EngineConfig{Store: store, Models: map[string]Model{"root": main, "leaf": finalModel("ask")}, Strategies: map[string]Strategy{"ask": inputStrategy{}}}, root, leaf)
	h, err := s.Start(ctx, Input{Goal: "wait without a polling scheduler", Budget: orchestrationV02Budget()})
	if err != nil {
		t.Fatal(err)
	}
	st := orchestrationV02Eventually(t, e, "explicit wait with inactive input-gated child", func(st State) bool {
		if st.Runs[h.RunID()].State != Waiting || st.Waits[h.RunID()].OperationID == "" {
			return false
		}
		for _, child := range st.Runs {
			if child.ParentRunID == h.RunID() && child.State == Suspended && child.Reason == ReasonInput {
				return true
			}
		}
		return false
	})
	// Ensure the old actor has yielded; the timer or AfterFunc must wake it.
	deadline := time.After(time.Second)
	for {
		e.mu.Lock()
		active := e.controllers[h.RunID()] != nil
		e.mu.Unlock()
		if !active {
			break
		}
		select {
		case <-deadline:
			t.Fatal("wait actor did not yield")
		case <-time.After(time.Millisecond):
		}
	}
	return e, h, st.Waits[h.RunID()].OperationID, store
}

func TestWaitCancelV04WaitingExecutionContextEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e, h, oid, store := waitCancelV04ParkedTree(t, ctx, 0)
	time.Sleep(20 * time.Millisecond)
	loads, updates := store.loads.Load(), store.updates.Load()
	time.Sleep(70 * time.Millisecond)
	if store.loads.Load() != loads || store.updates.Load() != updates {
		t.Fatalf("idle waiting polled or wrote: loads=%d updates=%d", store.loads.Load()-loads, store.updates.Load()-updates)
	}
	cancel()
	st := orchestrationV02Eventually(t, e, "Waiting execution context cancellation", func(st State) bool { return st.Runs[h.RunID()].State == Cancelled })
	waitCancelV04AssertAborted(t, st, st.Runs[h.RunID()], oid)
	if len(st.Waits) != 0 {
		t.Fatalf("terminal waits remain: %+v", st.Waits)
	}
}

func TestWaitCancelV04WaitTimeoutFiresWithoutOtherEvents(t *testing.T) {
	e, h, oid, _ := waitCancelV04ParkedTree(t, context.Background(), 120*time.Millisecond)
	st := orchestrationV02Eventually(t, e, "one-shot wait timeout without child progress", func(st State) bool { return st.Operations[oid].State == Succeeded && st.Operations[oid].Observed })
	var result WaitResult
	if err := json.Unmarshal(st.Operations[oid].Result.JSON, &result); err != nil || !result.TimedOut {
		t.Fatalf("missing authoritative timeout result: %+v %v", result, err)
	}
	if st.Runs[h.RunID()].ExecutionEpoch <= 1 {
		t.Fatal("wait timeout did not resume actor")
	}
}

func TestWaitCancelV04ActorFailureAndFinalizationAreAtomic(t *testing.T) {
	for _, liveChild := range []bool{false, true} {
		t.Run(map[bool]string{false: "terminal", true: "drain"}[liveChild], func(t *testing.T) {
			e, st, r, op := waitCancelV04Fixture(t)
			r.State = Running
			st.Runs[r.ID] = r
			if !liveChild {
				child := st.Runs["child"]
				child.State = Completed
				st.Runs[child.ID] = child
			}
			schedulerV04Save(t, e, st)
			c := newController(e, context.Background(), r)
			if err := c.finish(Failed, ReasonProtocol, Result{Error: fault("model", "original failure")}); err != nil {
				t.Fatal(err)
			}
			after, err := e.cfg.Store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			waitCancelV04AssertAborted(t, after, after.Runs[r.ID], op.ID)
			if liveChild {
				if after.Runs[r.ID].State != Waiting || after.Waits[r.ID].Drain != "cancel" || after.Runs[r.ID].DeferredFinish.Reason != ReasonProtocol {
					t.Fatal("failure did not preserve deferred drain reason")
				}
			} else if after.Runs[r.ID].State != Failed || after.Runs[r.ID].Reason != ReasonProtocol {
				t.Fatal("wait cancellation replaced original failure reason")
			}
		})
	}
	// A rejected audit commit must roll back operation, observation and drain.
	e, st, r, op := waitCancelV04Fixture(t)
	r.State = Running
	st.Runs[r.ID] = r
	schedulerV04Save(t, e, st)
	failure := errors.New("reject wait abortion audit")
	e.cfg.Store = &v02EventFailureStore{Store: e.cfg.Store, kind: "runtime_wait_aborted", failure: failure}
	c := newController(e, context.Background(), r)
	if err := c.finish(Failed, ReasonProtocol, Result{}); !errors.Is(err, failure) {
		t.Fatalf("missing rollback failure: %v", err)
	}
	after, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.Operations[op.ID], st.Operations[op.ID]) || !reflect.DeepEqual(after.Waits[r.ID], st.Waits[r.ID]) || !reflect.DeepEqual(after.Runs[r.ID], st.Runs[r.ID]) {
		t.Fatal("failed cancellation commit partially changed ledger")
	}
}

func TestWaitCancelV04ExternalUnknownUnchangedAndNoRefund(t *testing.T) {
	e, st, r, op := waitCancelV04Fixture(t)
	external := Operation{OperationV02: OperationV02{Kind: ExternalOperation}, ID: "external", RunID: r.ID, Scope: r.Scope, State: Unknown, Result: ToolResult{Unknown: true, Error: fault("unknown", "external effect uncertain")}}
	r.Operations = append(r.Operations, external.ID)
	st.Runs[r.ID] = r
	st.Operations[external.ID] = external
	a := st.BudgetAccounts[r.ID]
	a.ReservedTokens = 100
	a.UnknownExposure = true
	st.BudgetAccounts[r.ID] = a
	if err := e.stopInactive(&st, &r, "cancel"); err != nil {
		t.Fatal(err)
	}
	waitCancelV04AssertAborted(t, st, r, op.ID)
	if !reflect.DeepEqual(st.Operations[external.ID], external) || !reflect.DeepEqual(st.BudgetAccounts[r.ID], a) {
		t.Fatal("internal wait cancellation rewrote external Unknown or refunded exposure")
	}
	if r.State != Suspended || r.Reason != ReasonReconcile || r.Pending.OperationID != external.ID {
		t.Fatal("external Unknown gate lost")
	}
}

func TestWaitCancelV04RejectsForeignOwnerWithoutRepair(t *testing.T) {
	for _, field := range []string{"tool", "kind", "scope", "run", "call", "grant", "root", "targets"} {
		t.Run(field, func(t *testing.T) {
			e, st, r, op := waitCancelV04Fixture(t)
			switch field {
			case "tool":
				op.Tool.Name = "spawn_agent"
			case "kind":
				op.Kind = ExternalOperation
			case "scope":
				op.Scope.Subject = "other"
			case "run":
				op.RunID = "other"
			case "call":
				op.CallID = "other"
			case "grant":
				op.GrantID = "other"
			case "root":
				op.RootRunID = "other"
			case "targets":
				op.Arguments = json.RawMessage(`{"targets":["other"],"mode":"all"}`)
			}
			st.Operations[op.ID] = op
			before := clone(st)
			if err := e.abortOwnedWait(&st, &r); err == nil {
				t.Fatal("foreign or mismatched owner was cancelled")
			}
			if !reflect.DeepEqual(st, before) {
				t.Fatal("invariant rejection repaired foreign state")
			}
		})
	}
}
