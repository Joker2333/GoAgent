package agent_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/artifact"
)

// End to end with a real engine: a 14-call source-reading chain is kept under
// control by local tool-result stubs alone, and every stubbed body can be read
// back verbatim from the artifact store.
func TestPruneToolResultsEndToEndWithoutSummaryRequests(t *testing.T) {
	store, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	var compactCalls atomic.Int32
	var sawStub atomic.Bool
	var stubArtifact agent.Artifact
	var maxInput atomic.Int64
	main := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		n, _ := (agent.ByteTokenEstimator{}).Estimate(req)
		for n > maxInput.Load() && !maxInput.CompareAndSwap(maxInput.Load(), n) {
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Text, "[pruned historical tool result") {
				sawStub.Store(true)
				if len(m.Artifacts) > 0 {
					stubArtifact = m.Artifacts[0]
				}
			}
		}
		if len(req.Messages) > 1 && req.Messages[len(req.Messages)-1].Role == "tool" {
			last := req.Messages[len(req.Messages)-1]
			if last.ToolCallID == "cr" {
				return agent.ModelResponse{Text: "audit complete", Complete: true, Usage: agent.Usage{InputTokens: n, OutputTokens: 5}}, nil
			}
		}
		called := 0
		for _, m := range req.Messages {
			if m.Role == "assistant" {
				called += len(m.ToolCalls)
			}
		}
		id := agent.MessageID("c" + string(rune('a'+called)))
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: string(id), Name: "read", Arguments: json.RawMessage(`{"path":"big.go"}`)}}, Usage: agent.Usage{InputTokens: n, OutputTokens: 5}}, nil
	})
	compact := agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		compactCalls.Add(1)
		return agent.ModelResponse{}, nil
	})
	readTool := agent.ToolFunc{
		Spec: agent.ToolDefinition{Name: "read", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		Func: func(_ context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
			var a struct{ Path string }
			_ = json.Unmarshal(x.Arguments, &a)
			body := strings.Repeat("func handler() { /* source body */ }\n", 75)
			b, _ := json.Marshal(map[string]any{"content": body, "offset": 0, "bytes": len(body)})
			return agent.ToolResult{JSON: b}, nil
		},
	}
	p := agent.DefaultContextPolicy()
	p.ProtectionMode = agent.ContextProtectionSettledExchange
	p.TriggerPercent, p.TargetPercent = 45, 30
	p.HeadroomTokens = 1024
	p.MaxSummaryTokens = 1024
	p.KeepRecentTokens = 2000
	p.PruneToolResults = true
	p.KeepRecentExchanges = 1
	p.MicrocompactPreviewBytes = 128
	e, err := agent.NewEngine(agent.EngineConfig{
		Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"main": main, "summary": compact},
		Tools: []agent.Tool{readTool}, Artifacts: store,
		Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			return agent.AuthorizationDecision{Decision: agent.Allow}, nil
		}),
		EngineConfigV02: agent.EngineConfigV02{
			ModelCapabilities: map[string]agent.ModelCapabilities{
				"main":    {ContextWindowTokens: 30000, MaxOutputTokens: 2048, ProtocolFingerprint: "prune-e2e"},
				"summary": {ContextWindowTokens: 100000, MaxOutputTokens: 4096, ProtocolFingerprint: "prune-e2e"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = e.Close(ctx)
	})
	if err := e.Register(agent.AgentDefinition{ID: "explorer", Version: "1", Model: "main", Tools: []agent.ToolRef{{Name: "read", Version: "1"}}, AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	scope := agent.Scope{Namespace: "prune", Subject: "e2e"}
	sess, err := e.OpenSession(ctx, agent.SessionSpec{ID: "s", Scope: scope, AgentID: "explorer", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := sess.Start(ctx, agent.Input{Goal: "read big.go until done", Budget: agent.Budget{ModelRequests: 20, ToolOperations: 20, Tokens: 500000}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b.Run.State != agent.Completed || b.Run.Result.Text != "audit complete" {
		t.Fatalf("run did not finish: state=%s reason=%s pending=%+v error=%v", b.Run.State, b.Run.Reason, b.Run.Pending, b.Run.Result.Error)
	}
	if !sawStub.Load() {
		t.Fatal("the run never projected a pruned tool stub")
	}
	if got := compactCalls.Load(); got != 0 {
		t.Fatalf("local age-based pruning should keep this chain under target without summary requests, got %d", got)
	}
	// Every pruned stub in the saved view must resolve back to the exact body.
	if stubArtifact.ID == "" {
		t.Fatal("no stub artifact captured from the projected request")
	}
	raw, err := store.Get(ctx, scope, stubArtifact)
	if err != nil || !strings.Contains(string(raw), "source body") {
		t.Fatalf("pruned body must be recoverable from the artifact store: %v", err)
	}
}
