package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// The Gateway must hand every tool its run identity from the admitted
// Operation; the model can never supply or override it via arguments.
func TestToolExecutionCarriesRunIdentity(t *testing.T) {
	type recorded struct {
		x          ToolExecution
		scope      Scope
		root, leaf RunID
	}
	var mu sync.Mutex
	var got []recorded
	probe := ToolFunc{Spec: ToolDefinition{Name: "probe", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"run_id":{"type":"string"}},"additionalProperties":false}`)},
		Func: func(_ context.Context, x ToolExecution) (ToolResult, error) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, recorded{x: x, scope: x.Scope})
			return ToolResult{Text: "probed"}, nil
		}}

	var leafID RunID
	childCalls := 0
	child := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		childCalls++
		if childCalls == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "probe", Name: "probe", Arguments: json.RawMessage(`{"run_id":"forged"}`)}}}, nil
		}
		return ModelResponse{Text: "child done", Complete: true}, nil
	})
	var stage int
	root := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		stage++
		switch stage {
		case 1:
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "spawn", Name: "spawn_agent", Arguments: mustJSON(SpawnSpec{CommandID: "spawn", Role: AgentRef{ID: "child", Version: "1"}, Task: "probe"})}}}, nil
		case 2:
			for _, m := range req.Messages {
				if m.Role != "tool" {
					continue
				}
				var receipt ChildReceipt
				if json.Unmarshal(m.JSON, &receipt) == nil && receipt.ChildRunID != "" {
					leafID = receipt.ChildRunID
					return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "wait", Name: "wait_agents", Arguments: mustJSON(WaitSpec{Targets: []RunID{receipt.ChildRunID}, Mode: WaitAll})}}}, nil
				}
			}
			return ModelResponse{}, errors.New("missing child receipt")
		default:
			return ModelResponse{Text: "joined", Complete: true}, nil
		}
	})

	store := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: store,
		Models:     map[string]Model{"main": root, "child": child},
		Tools:      []Tool{probe},
		Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	for _, d := range []AgentDefinition{
		{ID: "child", Version: "1", Model: "child", Tools: []ToolRef{{"probe", "1"}}},
		{ID: "main", Version: "1", Model: "main", Tools: []ToolRef{{"probe", "1"}},
			AgentDefinitionV02: AgentDefinitionV02{Delegation: DelegationPolicy{Enabled: true, AllowedRoles: []AgentRef{{ID: "child", Version: "1"}}, MaxConcurrent: 2, MaxTotalSpawns: 4, MaxDepth: 1, MaxControlOps: 16}}},
	} {
		if err := e.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "main", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if leafID == "" {
		t.Fatal("child receipt never observed")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("probe executions=%d", len(got))
	}
	x := got[0].x
	if x.RunID != leafID {
		t.Fatalf("RunID=%s want child %s", x.RunID, leafID)
	}
	if x.RootRunID != h.RunID() {
		t.Fatalf("RootRunID=%s want root %s", x.RootRunID, h.RunID())
	}
	if x.ParentRunID != h.RunID() {
		t.Fatalf("ParentRunID=%s want parent %s", x.ParentRunID, h.RunID())
	}
	if x.Scope != testScope {
		t.Fatalf("Scope=%+v", x.Scope)
	}
}
