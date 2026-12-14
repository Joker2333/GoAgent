package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// An application adapter, not SDK knowledge of a particular domain protocol.
// The model also lies about verification to prove it cannot grant trust.
func capabilityJSONAdapter(r Result) Result {
	var out struct {
		Delivery struct {
			Produces []string `json:"produces"`
		} `json:"delivery"`
	}
	if json.Unmarshal([]byte(r.Text), &out) == nil {
		r.Produces = out.Delivery.Produces
	}
	r.Verification = "verified" // deliberately hostile adapter field: ignored
	return r
}

func capabilityHasNotice(req ModelRequest, origin string) bool {
	for _, m := range req.Messages {
		if m.Origin == origin {
			return true
		}
	}
	return false
}

func TestCapabilitySpawnBlocksAndWakesThroughFinalJSON(t *testing.T) {
	leaf := orchestrationV02Leaf()
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	gate, release := orchestrationV02Gate(t)
	var rootCalls, waiterCalls atomic.Int32
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch rootCalls.Add(1) {
		case 1:
			return orchestrationV02Response(
				orchestrationV02Call("consumer", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "consumer", Requires: []string{" K ", "k", ""}}),
				orchestrationV02Call("producer", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "producer"})), nil
		case 2:
			receipts, err := orchestrationV02Receipts(req)
			if err != nil || len(receipts) != 2 {
				return ModelResponse{}, fmt.Errorf("receipts %v %v", receipts, err)
			}
			if receipts[0].State != Waiting {
				t.Errorf("blocked child receipt=%+v", receipts[0])
			}
			return orchestrationV02Response(orchestrationV02Call("join", "wait_agents", WaitSpec{Targets: []RunID{receipts[0].ChildRunID, receipts[1].ChildRunID}, Mode: WaitAll})), nil
		default:
			return orchestrationV02Final("joined"), nil
		}
	})
	worker := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if req.Messages[0].Text == "producer" {
			if !orchestrationV02WaitGate(ctx, gate) {
				return ModelResponse{}, ctx.Err()
			}
			return orchestrationV02Final(`{"outcome":"solve","delivery":{"text":"artifact","produces":[" K ","k",""]},"verification":"verified"}`), nil
		}
		waiterCalls.Add(1)
		if !capabilityHasNotice(req, "capability_satisfied") {
			return ModelResponse{}, fmt.Errorf("consumer missing capability evidence")
		}
		return orchestrationV02Final("consumed"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ResultAdapter: capabilityJSONAdapter}, Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "capability map", Budget: orchestrationV02Budget()})
	st := orchestrationV02Eventually(t, e, "consumer parked without launch", func(st State) bool {
		for id, w := range st.Waits {
			if w.Kind == WaitCapability && w.Automatic {
				return st.Runs[id].State == Waiting
			}
		}
		return false
	})
	for id, w := range st.Waits {
		if w.Kind != WaitCapability {
			continue
		}
		if !reflect.DeepEqual(w.Requires, []string{"k"}) || st.Runs[id].Counters.ModelRequests != 0 || st.WakeIntents[id].RunID != "" || waiterCalls.Load() != 0 {
			t.Fatalf("blocked child launched: %+v %+v", w, st.Runs[id])
		}
	}
	release()
	b := await(t, h)
	if b.Run.State != Completed || waiterCalls.Load() != 1 {
		t.Fatalf("root=%s/%s %v waiter calls=%d", b.Run.State, b.Run.Reason, b.Run.Result.Error, waiterCalls.Load())
	}
	st = orchestrationV02Snapshot(t, e)
	if len(st.Capabilities["k"]) != 1 || st.Capabilities["k"][0].Verified || len(st.Waits) != 0 {
		t.Fatalf("invalid capability result: %+v waits=%+v", st.Capabilities, st.Waits)
	}
	producer := st.Runs[st.Capabilities["k"][0].RunID]
	if producer.Result.Verification != "unverified" || !reflect.DeepEqual(producer.Result.Produces, []string{"k"}) {
		t.Fatalf("model/adapter forged verification: %+v", producer.Result)
	}
	if err := ValidateCapabilityState(st); err != nil {
		t.Fatal(err)
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestCapabilityExplicitWaitAndImmediate(t *testing.T) {
	leaf := orchestrationV02Leaf()
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Context = DefaultContextPolicy()
	gate, release := orchestrationV02Gate(t)
	var calls atomic.Int32
	var afterWaitEpoch uint64
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch calls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "produce"})), nil
		case 2:
			receipts, err := orchestrationV02Receipts(req)
			if err != nil || len(receipts) != 1 {
				return ModelResponse{}, fmt.Errorf("missing producer receipt")
			}
			return orchestrationV02Response(
				orchestrationV02Call("wait-cap", "wait_capability", CapabilityWaitSpec{Requires: []string{" K ", "k"}, Timeout: time.Second}),
				orchestrationV02Call("inspect-after-wait", "inspect_agent", map[string]any{"target": receipts[0].ChildRunID})), nil
		case 3:
			if !capabilityHasNotice(req, "capability_satisfied") {
				return ModelResponse{}, fmt.Errorf("missing explicit capability notice")
			}
			afterWaitEpoch = req.Snapshot.ExecutionEpoch
			return orchestrationV02Response(orchestrationV02Call("immediate", "wait_capability", CapabilityWaitSpec{Requires: []string{"k"}})), nil
		default:
			if req.Snapshot.ExecutionEpoch != afterWaitEpoch {
				t.Error("already-satisfied wait unnecessarily parked/relaunched")
			}
			return orchestrationV02Final("done"), nil
		}
	})
	worker := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		orchestrationV02WaitGate(ctx, gate)
		return orchestrationV02Final(`{"delivery":{"produces":["K"]}}`), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ResultAdapter: capabilityJSONAdapter, ModelCapabilities: map[string]ModelCapabilities{"root": {ContextWindowTokens: 1 << 20, MaxOutputTokens: 512, ProtocolFingerprint: "offline-v1"}}}, Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "explicit and immediate", Budget: orchestrationV02Budget()})
	st := orchestrationV02Eventually(t, e, "explicit cap wait", func(st State) bool {
		return st.Runs[h.RunID()].State == Waiting && st.Waits[h.RunID()].Kind == WaitCapability
	})
	w := st.Waits[h.RunID()]
	if w.Automatic || st.Operations[w.OperationID].State != InFlight || calls.Load() != 2 {
		t.Fatal("explicit wait did not retain its in-flight operation")
	}
	release()
	if b := await(t, h); b.Run.State != Completed {
		t.Fatalf("run=%s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	st = orchestrationV02Snapshot(t, e)
	count := 0
	for _, op := range st.Operations {
		if op.Tool.Name != "wait_capability" {
			continue
		}
		count++
		var result CapabilityWaitResult
		if err := json.Unmarshal(op.Result.JSON, &result); err != nil || result.TimedOut || len(result.Capabilities) != 1 || op.State != Succeeded || !op.Observed {
			t.Errorf("wait result=%+v op=%+v error=%v", result, op, err)
		}
	}
	if count != 2 || st.BudgetAccounts[h.RunID()].ControlOperations != 4 {
		t.Fatalf("control accounting count=%d account=%+v", count, st.BudgetAccounts[h.RunID()])
	}
	if _, err := contextGroups(st.Runs[h.RunID()].Messages); err != nil {
		t.Fatalf("capability notice split a canonical tool group: %v", err)
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestCapabilityWaitTimeout(t *testing.T) {
	root := orchestrationV02Root()
	var calls atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("timeout", "wait_capability", CapabilityWaitSpec{Requires: []string{"missing"}, Timeout: 20 * time.Millisecond})), nil
		}
		if !capabilityHasNotice(req, "capability_timeout") {
			return ModelResponse{}, fmt.Errorf("missing timeout notice")
		}
		return orchestrationV02Final("timed out truthfully"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
	h := start(t, s, Input{Goal: "timeout", Budget: orchestrationV02Budget()})
	if b := await(t, h); b.Run.State != Completed {
		t.Fatalf("run=%s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	st := orchestrationV02Snapshot(t, e)
	if len(st.Waits) != 0 || calls.Load() != 2 {
		t.Fatalf("wait leak or model polling: %+v calls=%d", st.Waits, calls.Load())
	}
	for _, op := range st.Operations {
		var result CapabilityWaitResult
		if err := json.Unmarshal(op.Result.JSON, &result); err != nil || !result.TimedOut || op.State != Succeeded || !op.Observed {
			t.Fatalf("timeout result=%+v op=%+v err=%v", result, op, err)
		}
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestCapabilityWaitGatewayRejectsInvalidArguments(t *testing.T) {
	for name, args := range map[string]string{
		"unknown_field":    `{"requires":["k"],"verified":true}`,
		"blank":            `{"requires":["  "]}`,
		"empty":            `{"requires":[]}`,
		"negative_timeout": `{"requires":["k"],"timeout":-1}`,
		"overflow_timeout": `{"requires":["k"],"timeout":9223372036854775808}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := orchestrationV02Root()
			model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return orchestrationV02Response(ToolCall{ID: "bad", Name: "wait_capability", Arguments: json.RawMessage(args)}), nil
			})
			e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
			h := start(t, s, Input{Goal: "bad wait", Budget: orchestrationV02Budget()})
			b := await(t, h)
			if b.Run.State != Failed {
				t.Fatalf("invalid wait accepted: %s/%s", b.Run.State, b.Run.Reason)
			}
			if st := orchestrationV02Snapshot(t, e); len(st.Waits) != 0 {
				t.Fatal("invalid args persisted a wait")
			}
		})
	}
}

func TestCapabilityWaitCloseAgentCancelsCleanly(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		t.Run(fmt.Sprintf("automatic_%v", automatic), func(t *testing.T) {
			leaf := orchestrationV02Leaf()
			leaf.Delegation = orchestrationV02Policy()
			root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
			gate, release := orchestrationV02Gate(t)
			var calls atomic.Int32
			main := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				switch calls.Add(1) {
				case 1:
					spec := SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "wait"}
					if automatic {
						spec.Requires = []string{"never"}
					}
					return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", spec)), nil
				case 2:
					orchestrationV02WaitGate(ctx, gate)
					r, err := orchestrationV02Receipts(req)
					if err != nil || len(r) != 1 {
						return ModelResponse{}, fmt.Errorf("missing receipt")
					}
					return orchestrationV02Response(orchestrationV02Call("close", "close_agent", map[string]any{"target": r[0].ChildRunID})), nil
				default:
					return orchestrationV02Final("closed"), nil
				}
			})
			worker := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return orchestrationV02Response(orchestrationV02Call("park", "wait_capability", CapabilityWaitSpec{Requires: []string{"never"}})), nil
			})
			e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
			h := start(t, s, Input{Goal: "cancel cap wait", Budget: orchestrationV02Budget()})
			orchestrationV02Eventually(t, e, "child parked", func(st State) bool {
				for id, w := range st.Waits {
					if id != h.RunID() && w.Kind == WaitCapability && st.Runs[id].State == Waiting {
						return true
					}
				}
				return false
			})
			release()
			if b := await(t, h); b.Run.State != Completed {
				t.Fatalf("root=%s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
			}
			st := orchestrationV02Snapshot(t, e)
			if len(st.Waits) != 0 || len(st.WakeIntents) != 0 {
				t.Fatalf("cancel leaked waits/wakes: %+v %+v", st.Waits, st.WakeIntents)
			}
			for _, r := range st.Runs {
				if r.ID != h.RunID() && r.State != Cancelled {
					t.Fatalf("child=%s", r.State)
				}
			}
			for _, op := range st.Operations {
				if op.Tool.Name == "wait_capability" && (op.State != FailedKnown || !op.Observed || op.Result.Error == nil || op.Result.Error.Code != "wait_cancelled") {
					t.Fatalf("unsettled cancelled operation %+v", op)
				}
			}
			orchestrationV02AssertBudget(t, st, h.RunID())
		})
	}
}

func TestCapabilityNormalizationAndScopeIsolation(t *testing.T) {
	if got := normalizeCaps([]string{" B ", "A", "a", "", " b"}); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatal(got)
	}
	st := NewState()
	consumer := Run{ID: "consumer", Scope: testScope, RunV02: RunV02{RootRunID: "root"}}
	for _, tc := range []struct {
		id, root string
		scope    Scope
	}{{"wrong-tree", "other", testScope}, {"wrong-scope", "root", Scope{Namespace: "other", Subject: "other"}}} {
		st.Runs[RunID(tc.id)] = Run{ID: RunID(tc.id), State: Completed, Scope: tc.scope, RunV02: RunV02{RootRunID: RunID(tc.root)}, Result: Result{Produces: []string{"k"}}}
		if st.Capabilities == nil {
			st.Capabilities = map[string][]CapabilityRecord{}
		}
		st.Capabilities["k"] = append(st.Capabilities["k"], CapabilityRecord{RunID: RunID(tc.id)})
	}
	if result, ready := capabilitiesReady(st, consumer, []string{" K "}); ready || len(result.Capabilities) != 0 {
		t.Fatal("cross-scope/tree evidence escaped")
	}
}

func TestCapabilityStateRejectsCorruption(t *testing.T) {
	st := NewState()
	r := Run{ID: "p", State: Completed, Result: Result{Produces: []string{"k"}, Verification: "unverified"}}
	st.Runs[r.ID] = r
	publishCapabilities(&st, &r)
	if err := ValidateCapabilityState(st); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*State){
		func(s *State) { s.Capabilities[" K "] = s.Capabilities["k"]; delete(s.Capabilities, "k") },
		func(s *State) { s.Capabilities["k"] = append(s.Capabilities["k"], s.Capabilities["k"][0]) },
		func(s *State) { s.Capabilities["k"][0].Verified = true },
		func(s *State) { delete(s.Runs, "p") },
		func(s *State) { s.Waits["p"] = WaitRecord{RunID: "p", Kind: "bogus"} },
	} {
		x := st.Clone()
		mutate(&x)
		if err := ValidateCapabilityState(x); err == nil {
			t.Fatal("corrupt capability state accepted")
		}
	}
}

func TestCapabilityAdapterRunsBeforeLargeResultTruncation(t *testing.T) {
	// Existing artifact tests cover transport; this checks adapter ordering using
	// the SDK's artifact fixture rather than hand-editing an index.
	var seen atomic.Bool
	model := finalModel(`{"delivery":{"produces":["K"]}}` + strings.Repeat(" ", 9000))
	artifacts := &contextArtifactFixture{}
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ResultAdapter: func(r Result) Result { seen.Store(len(r.Text) > 9000); r.Produces = []string{" K "}; return r }}, Models: map[string]Model{"root": model}, Artifacts: artifacts, MaxInlineBytes: 128}, orchestrationV02Root())
	h := start(t, s, Input{Goal: "large", Budget: orchestrationV02Budget()})
	b := await(t, h)
	if b.Run.State != Completed || len(b.Run.Result.Artifacts) != 1 || len(b.Run.Result.Text) > 256 {
		t.Fatalf("large run %s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if !seen.Load() || len(orchestrationV02Snapshot(t, e).Capabilities["k"]) != 1 {
		t.Fatal("adapter did not inspect full final")
	}
	body, err := artifacts.Get(context.Background(), testScope, b.Run.Result.Artifacts[0])
	if err != nil || !strings.Contains(string(body), "produces") {
		t.Fatalf("full JSON delivery lost from actual artifact: %s %v", body, err)
	}
}
