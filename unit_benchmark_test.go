package agent

import (
	"context"
	"encoding/json"
	"testing"
)

// This benchmark uses v0.2 public APIs and the same actor-completion wait in
// both source trees. It includes engine/store setup, execution, settlement and
// shutdown, but excludes AwaitBoundary's polling interval and network latency.
func BenchmarkUnitRoundTrip(b *testing.B) {
	for _, toolTurns := range []int{0, 4} {
		name := "Final"
		if toolTurns > 0 {
			name = "Tools4"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				turn := 0
				model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
					turn++
					if turn <= toolTurns {
						return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "read", Name: "read", Arguments: json.RawMessage(`{}`)}}, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
					}
					return ModelResponse{Complete: true, Text: "complete", Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
				})
				store := NewMemoryStore()
				e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": model}, Tools: []Tool{ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: "observed"}, nil }}}, Authorizer: AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
					return AuthorizationDecision{Decision: Allow}, nil
				})})
				if err != nil {
					b.Fatal(err)
				}
				if err = e.Register(AgentDefinition{ID: "unit", Version: "1", Model: "main", Tools: []ToolRef{{Name: "read", Version: "1"}}}); err != nil {
					b.Fatal(err)
				}
				s, err := e.OpenSession(context.Background(), SessionSpec{ID: "session", Scope: Scope{Namespace: "bench", Subject: "host"}, AgentID: "unit", AgentVersion: "1"})
				if err != nil {
					b.Fatal(err)
				}
				h, err := s.Start(context.Background(), Input{ID: "input", Goal: "complete a bounded unit"})
				if err != nil {
					b.Fatal(err)
				}
				<-h.controller.done
				if h.controller.err != nil {
					b.Fatal(h.controller.err)
				}
				st, err := store.Load(context.Background())
				if err != nil || st.Runs[h.RunID()].State != Completed {
					b.Fatalf("not complete: %v", err)
				}
				if err = e.Close(context.Background()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
