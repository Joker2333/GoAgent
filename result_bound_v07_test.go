package agent

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
)

func TestV07ResultBoundBreachKeepsCommittedObservationAndStopsTail(t *testing.T) {
	var count atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "bad-bound", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`), MaxResultBytes: 1}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		count.Add(1)
		return ToolResult{Text: "real committed effect, not rolled back"}, nil
	}}
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Usage: Usage{InputTokens: 1, OutputTokens: 1}, Calls: []ToolCall{{ID: "first", Name: "bad-bound", Arguments: json.RawMessage(`{}`)}, {ID: "tail", Name: "bad-bound", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Tools: []Tool{tool}, Models: map[string]Model{"main": model}}, AgentDefinition{Tools: []ToolRef{{"bad-bound", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 2}})
	b := await(t, start(t, s, Input{Goal: "test host breach"}))
	if b.Run.State != Suspended || b.Run.Diagnostic.Code != "tool_result_bound_breached" || count.Load() != 1 || len(b.Run.Operations) != 1 || len(b.Run.Queue) != 1 {
		t.Fatalf("tail dispatched or result lost %+v", b.Run)
	}
	ops, err := e.Operations(context.Background(), b.Run.ID, testScope)
	if err != nil {
		t.Fatal(err)
	}
	if ops[0].State != Succeeded || !ops[0].Observed || ops[0].Result.Unknown || ops[0].Result.Text != "real committed effect, not rolled back" || ops[0].ResultBytes <= ops[0].ResultBoundBytes {
		t.Fatal("falsified observed effect", ops[0])
	}
}
