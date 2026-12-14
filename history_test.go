package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func assertPaired(t *testing.T, messages []Message) {
	t.Helper()
	pending := map[string]bool{}
	for _, m := range messages {
		if m.Role != "tool" && len(pending) > 0 {
			t.Fatalf("unpaired calls before %s: %v", m.Role, pending)
		}
		if m.Role == "assistant" {
			for _, call := range m.ToolCalls {
				pending[call.ID] = true
			}
		}
		if m.Role == "tool" {
			delete(pending, m.ToolCallID)
		}
	}
	if len(pending) > 0 {
		t.Fatal("unpaired calls", pending)
	}
}
func TestFinalAssistantFactCarriesToNextRun(t *testing.T) {
	var seen bool
	m := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if r.Messages[len(r.Messages)-1].Text == "second" {
			for _, m := range r.Messages {
				if m.Role == "assistant" && m.Text == "first answer" {
					seen = true
				}
			}
			assertPaired(t, r.Messages)
			return ModelResponse{Text: "second answer", Complete: true}, nil
		}
		return ModelResponse{Text: "first answer", Complete: true}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}}, AgentDefinition{})
	await(t, start(t, s, Input{Goal: "first"}))
	b := await(t, start(t, s, Input{Goal: "second"}))
	if b.Run.State != Completed || !seen {
		t.Fatal("prior final answer missing")
	}
}
func TestDeniedQueuedCallsReceiveExplicitNotExecutedResults(t *testing.T) {
	tool := ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		t.Error("denied tool executed")
		return ToolResult{}, nil
	}}
	m := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "a", Name: "read", Arguments: json.RawMessage(`{}`)}, {ID: "b", Name: "read", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: Deny}, nil
	})}, AgentDefinition{Tools: []ToolRef{{Name: "read", Version: "1"}}})
	b := await(t, start(t, s, Input{Goal: "goal"}))
	if b.Run.State != Failed {
		t.Fatal(b.Run)
	}
	assertPaired(t, b.Run.Messages)
	var tail string
	for _, m := range b.Run.Messages {
		if m.ToolCallID == "b" {
			tail = m.Text
		}
	}
	if !strings.HasPrefix(tail, "not_executed:") {
		t.Fatal(tail)
	}
}
func TestToolMalformedJSONBecomesKnownReadFailure(t *testing.T) {
	tool := ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{JSON: json.RawMessage(`{`)}, nil
	}}
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("read")}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "read", Version: "1"}}})
	b := await(t, start(t, s, Input{Goal: "goal"}))
	if b.Run.State != Failed || b.Run.Reason != ReasonTool || b.Run.Result.Error == nil || b.Run.Result.Error.Code != "protocol" {
		t.Fatal(b.Run)
	}
	assertPaired(t, b.Run.Messages)
}
func TestTerminalHistoryRetainsUnobservedReconciledEffect(t *testing.T) {
	r := Run{Operations: []OperationID{"op"}, Messages: []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "write", Arguments: json.RawMessage(`{}`)}}}}}
	st := NewState()
	st.Operations["op"] = Operation{ID: "op", CallID: "a", State: Succeeded, Result: ToolResult{Text: "confirmed committed"}}
	terminalHistory(&st, &r)
	assertPaired(t, r.Messages)
	if len(r.Messages) != 2 || r.Messages[1].Text != "confirmed committed" || !st.Operations["op"].Observed {
		t.Fatal(r.Messages)
	}
}
