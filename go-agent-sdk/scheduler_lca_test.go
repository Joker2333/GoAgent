package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
)

func lcaFixture() State {
	st := NewState()
	for _, v := range []struct {
		id, parent string
		requests   int
	}{{"r", "", 10}, {"A", "r", 10}, {"B", "r", 0}, {"a1", "A", 0}, {"a2", "A", 0}, {"b1", "B", 0}} {
		r := Run{ID: RunID(v.id), RunV02: RunV02{RootRunID: "r", ParentRunID: RunID(v.parent)}}
		if v.parent != "" {
			r.Depth = 1
			if v.parent != "r" {
				r.Depth = 2
			}
		}
		st.Runs[r.ID] = r
		st.BudgetAccounts[r.ID] = BudgetAccount{RunID: r.ID, Counters: Counters{ModelRequests: v.requests}}
	}
	return st
}

func TestLCACostOrderAndTies(t *testing.T) {
	st := lcaFixture()
	ids := []RunID{"a2", "a1", "b1"}
	sortLCASchedule(st, ids)
	if !reflect.DeepEqual(ids, []RunID{"b1", "a1", "a2"}) {
		t.Fatal(ids)
	}
	st.BudgetAccounts["A"] = BudgetAccount{RunID: "A"}
	ids = []RunID{"A", "a2", "a1", "r", "B", "b1"}
	sortLCASchedule(st, ids)
	if !reflect.DeepEqual(ids, []RunID{"a1", "a2", "b1", "A", "B", "r"}) {
		t.Fatalf("equal cost depth/ID order=%v", ids)
	}
}

func TestLCAUsesOneSettledUnitPerTree(t *testing.T) {
	st := lcaFixture()
	for id, a := range st.BudgetAccounts {
		a.Counters.Usage = Usage{InputTokens: 100}
		st.BudgetAccounts[id] = a
	}
	a := st.BudgetAccounts["A"]
	a.Counters.Usage.InputTokens = 1
	st.BudgetAccounts["A"] = a
	b := st.BudgetAccounts["B"]
	b.Counters.Usage.InputTokens = 99
	st.BudgetAccounts["B"] = b
	ids := []RunID{"b1", "a1"}
	sortLCASchedule(st, ids)
	if ids[0] != "a1" {
		t.Fatalf("tokens not used: %v", ids)
	}
	st.Requests["pending"] = RequestRecord{Request: ModelRequest{RunID: "a1"}, UsageSettled: false}
	ids = []RunID{"a1", "b1"}
	sortLCASchedule(st, ids)
	if ids[0] != "b1" {
		t.Fatalf("inflight usage did not force uniform request fallback: %v", ids)
	}
	delete(st.Requests, "pending")
	a = st.BudgetAccounts["r"]
	a.UnknownExposure = true
	a.ReservedTokens = 1000000
	st.BudgetAccounts["r"] = a
	ids = []RunID{"a1", "b1"}
	sortLCASchedule(st, ids)
	if ids[0] != "b1" {
		t.Fatalf("unknown usage/reservations became settled cost: %v", ids)
	}
}

// Exhaustive triples include mixed-depth ancestors/cousins and multiple roots.
func TestLCAStrictOrderingProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(918273))
	for iteration := 0; iteration < 35; iteration++ {
		st := NewState()
		ids := make([]RunID, 24)
		for i := range ids {
			id := RunID(fmt.Sprintf("node-%02d", i))
			ids[i] = id
			r := Run{ID: id, RunV02: RunV02{RootRunID: id}}
			if i > 1 {
				p := st.Runs[ids[rng.Intn(i)]]
				r.ParentRunID = p.ID
				r.RootRunID = p.RootRunID
				r.Depth = p.Depth + 1
			}
			st.Runs[id] = r
			st.BudgetAccounts[id] = BudgetAccount{RunID: id, Counters: Counters{ModelRequests: rng.Intn(4)}}
		}
		keys := lcaScheduleKeys(st)
		less := func(a, b RunID) bool { return lcaKeyLess(keys[a], keys[b]) }
		for _, a := range ids {
			if less(a, a) {
				t.Fatalf("irreflexivity %s", a)
			}
			for _, b := range ids {
				if a != b && less(a, b) == less(b, a) {
					t.Fatalf("not total/asymmetric %s %s", a, b)
				}
				for _, c := range ids {
					if less(a, b) && less(b, c) && !less(a, c) {
						t.Fatalf("comparison cycle: %s %s %s keys=%+v %+v %+v", a, b, c, keys[a], keys[b], keys[c])
					}
				}
			}
		}
		sortLCASchedule(st, ids)
		if !sort.SliceIsSorted(ids, func(i, j int) bool { return less(ids[i], ids[j]) }) {
			t.Fatal("not sorted")
		}
	}
}

func TestLCARealSchedulerChoosesCheaperBranch(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled_%v", enabled), func(t *testing.T) {
			leaf := orchestrationV02Leaf()
			coord := AgentDefinition{ID: "coord", Version: "1", Model: "coord", Tools: []ToolRef{{Name: "noop", Version: "1"}}, AgentDefinitionV02: AgentDefinitionV02{Delegation: orchestrationV02Policy(AgentRef{leaf.ID, leaf.Version})}}
			root := orchestrationV02Root(AgentRef{coord.ID, coord.Version}, AgentRef{leaf.ID, leaf.Version})
			root.Tools = []ToolRef{{Name: "noop", Version: "1"}}
			root.Delegation.MaxConcurrent = 1
			root.Delegation.MaxDepth = 3
			spawnGate, spawnRelease := orchestrationV02Gate(t)
			produceGate, produceRelease := orchestrationV02Gate(t)
			var roots atomic.Int32
			main := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				switch roots.Add(1) {
				case 1:
					return orchestrationV02Response(
						orchestrationV02Call("A", "spawn_agent", SpawnSpec{Role: AgentRef{coord.ID, coord.Version}, Task: "A"}),
						orchestrationV02Call("B", "spawn_agent", SpawnSpec{Role: AgentRef{coord.ID, coord.Version}, Task: "B"})), nil
				case 2:
					orchestrationV02WaitGate(ctx, spawnGate)
					return orchestrationV02Response(orchestrationV02Call("producer", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "producer"})), nil
				default:
					return orchestrationV02Final("done"), nil
				}
			})
			coordinator := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				brief := ""
				noops := 0
				for _, m := range req.Messages {
					if m.Origin == "delegation_brief" {
						brief = m.Text
					}
					if m.Role == "tool" && m.ToolCallID == "noop" {
						noops++
					}
				}
				// A consumes six extra real Gateway/model round trips before spawning.
				if brief == "A" && noops < 6 {
					return orchestrationV02Response(orchestrationV02Call("noop", "noop", map[string]any{})), nil
				}
				receipts, _ := orchestrationV02Receipts(req)
				if len(receipts) == 0 {
					return orchestrationV02Response(orchestrationV02Call("leaf", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: brief, Requires: []string{"go"}})), nil
				}
				return orchestrationV02Final("coord done"), nil
			})
			entered := make(chan string, 4)
			worker := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				task := req.Messages[0].Text
				if task == "producer" {
					orchestrationV02WaitGate(ctx, produceGate)
					return orchestrationV02Final(`{"delivery":{"produces":["go"]}}`), nil
				}
				if !capabilityHasNotice(req, "capability_satisfied") {
					return ModelResponse{}, fmt.Errorf("leaf omitted capability evidence")
				}
				entered <- task
				return orchestrationV02Final("leaf done"), nil
			})
			noop := ToolFunc{Spec: ToolDefinition{Name: "noop", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: "observed"}, nil }}
			e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{LCASchedule: enabled, ResultAdapter: capabilityJSONAdapter}, Models: map[string]Model{"root": main, "coord": coordinator, "leaf": worker}, Tools: []Tool{noop}}, root, leaf, coord)
			budget := orchestrationV02Budget()
			budget.ModelRequests = 64
			h := start(t, s, Input{Goal: "LCA real", Budget: budget})
			st := orchestrationV02Eventually(t, e, "both branch leaves parked", func(st State) bool {
				n := 0
				for id, w := range st.Waits {
					if w.Kind == WaitCapability && st.Runs[id].State == Waiting {
						n++
					}
				}
				if n != 2 {
					return false
				}
				for _, r := range st.Runs {
					if r.Definition.ID == coord.ID && r.State != Waiting {
						return false
					}
				}
				return true
			})
			expected := "B"
			var minID RunID
			costs := map[string]int{}
			for id, r := range st.Runs {
				if r.Definition.ID == coord.ID {
					costs[r.Goal] = st.BudgetAccounts[id].Counters.ModelRequests
				}
				if r.Definition.ID == leaf.ID && (minID == "" || id < minID) {
					minID = id
					if !enabled {
						expected = r.Goal
					}
				}
			}
			if costs["A"] <= costs["B"] {
				t.Fatalf("fixture did not consume greater A cost: %v", costs)
			}
			spawnRelease()
			orchestrationV02Eventually(t, e, "producer holding sole slot", func(st State) bool {
				for _, r := range st.Runs {
					if r.Goal == "producer" && r.State == Running {
						return true
					}
				}
				return false
			})
			produceRelease()
			first := orchestrationV02Receive(t, entered, "first contending leaf")
			if first != expected {
				t.Fatalf("enabled=%v first leaf=%s want=%s costs=%v", enabled, first, expected, costs)
			}
			second := orchestrationV02Receive(t, entered, "second contending leaf")
			if second == first {
				t.Fatalf("same leaf executed twice: %s", first)
			}
			if b := await(t, h); b.Run.State != Completed {
				t.Fatalf("tree %s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
			}
			orchestrationV02AssertBudget(t, orchestrationV02Snapshot(t, e), h.RunID())
		})
	}
}
