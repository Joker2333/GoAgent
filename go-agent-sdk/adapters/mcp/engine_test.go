package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func engineFixture(t *testing.T, tools []agent.Tool, calls []agent.ToolCall, auth agent.Authorizer) (*agent.Engine, *agent.Session, *agent.MemoryStore) {
	t.Helper()
	var n atomic.Int32
	model := agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		if n.Add(1) == 1 {
			return agent.ModelResponse{Complete: true, Calls: calls}, nil
		}
		return agent.ModelResponse{Complete: true, Text: "done"}, nil
	})
	store := agent.NewMemoryStore()
	e, err := agent.NewEngine(agent.EngineConfig{Store: store, Tools: tools, Models: map[string]agent.Model{"fixture": model}, Authorizer: auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	refs := make([]agent.ToolRef, 0, len(tools))
	for _, tool := range tools {
		d := tool.Definition()
		refs = append(refs, agent.ToolRef{Name: d.Name, Version: d.Version})
	}
	if err := e.Register(agent.AgentDefinition{ID: "mcp-agent", Version: "1", Model: "fixture", Tools: refs}); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), agent.SessionSpec{ID: "mcp-session", Scope: agent.Scope{Namespace: "tenant", Subject: "alice"}, AgentID: "mcp-agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	return e, s, store
}
func boundary(t *testing.T, h *agent.RunHandle) agent.Boundary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func startRun(t *testing.T, s *agent.Session, budget agent.Budget) *agent.RunHandle {
	t.Helper()
	h, err := s.Start(context.Background(), agent.Input{Goal: "call ordinary MCP tool", Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func engineCall(name, action string) agent.ToolCall {
	return agent.ToolCall{ID: "call-" + name, Name: "mcp__test__" + name, Arguments: json.RawMessage(fmt.Sprintf(`{"value":1,"action":%q}`, action))}
}
func TestEngineWriteApprovalBeforeExactlyOneDispatch(t *testing.T) {
	c, log := newFixture(t, "", nil)
	tools := toolsFor(t, c)
	var authCalls atomic.Int32
	auth := agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		authCalls.Add(1)
		if r.Effect != agent.NonIdempotent {
			t.Error("server hint changed effect", r.Effect)
		}
		return agent.AuthorizationDecision{Decision: agent.RequireApproval, PolicyRevision: "host-policy-v1"}, nil
	})
	e, s, store := engineFixture(t, tools, []agent.ToolCall{engineCall("write", "")}, auth)
	h := startRun(t, s, agent.Budget{})
	b := boundary(t, h)
	if b.Run.State != agent.Suspended || b.Run.Reason != agent.ReasonApproval || b.Run.Pending == nil {
		t.Fatal("not awaiting approval", b.Run)
	}
	if strings.Contains(logText(log), "tools/call") {
		t.Fatal("remote write ran before approval")
	}
	next, err := e.Signal(context.Background(), h.RunID(), agent.Signal{ID: "approve-once", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: b.Run.Scope, Kind: agent.SignalApprove})
	if err != nil {
		t.Fatal(err)
	}
	end := boundary(t, next)
	if end.Run.State != agent.Completed {
		t.Fatal(end.Run)
	}
	if got := strings.Count(logText(log), "call write \n"); got != 1 {
		t.Fatal("expected exactly one remote write", got, logText(log))
	}
	if authCalls.Load() < 2 {
		t.Fatal("normal Gateway authorization bypassed")
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(end.Run.Operations) != 1 {
		t.Fatal("operation not ledgered")
	}
	op := st.Operations[end.Run.Operations[0]]
	if op.State != agent.Succeeded || op.Effect != agent.NonIdempotent || op.Approval == nil || len(op.Attempts) != 1 {
		t.Fatal(op)
	}
	if end.Run.Counters.ToolOperations != 1 {
		t.Fatal("operation budget not charged")
	}
}
func TestEngineReadStillRequiresAuthorization(t *testing.T) {
	for _, withAuthorizer := range []bool{false, true} {
		t.Run(fmt.Sprint(withAuthorizer), func(t *testing.T) {
			c, log := newFixture(t, "", nil)
			tools, err := c.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "host-v1", Effects: map[string]agent.Effect{"read": agent.ReadOnly}})
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			var auth agent.Authorizer
			if withAuthorizer {
				auth = agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
					calls.Add(1)
					if r.Effect != agent.ReadOnly {
						t.Error(r.Effect)
					}
					return agent.AuthorizationDecision{Decision: agent.Deny}, nil
				})
			}
			_, s, _ := engineFixture(t, tools, []agent.ToolCall{engineCall("read", "")}, auth)
			end := boundary(t, startRun(t, s, agent.Budget{}))
			if end.Run.State != agent.Failed || end.Run.Reason != agent.ReasonDenied {
				t.Fatal(end.Run)
			}
			if strings.Contains(logText(log), "tools/call") {
				t.Fatal("read bypassed authorization")
			}
			if withAuthorizer && calls.Load() == 0 {
				t.Fatal("authorizer never checked read")
			}
		})
	}
}
func TestEngineSchemaValidationBeforeAuthorizationAndRemoteCall(t *testing.T) {
	c, log := newFixture(t, "", nil)
	tools := toolsFor(t, c)
	var calls atomic.Int32
	auth := agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		calls.Add(1)
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})
	bad := engineCall("write", "")
	bad.Arguments = json.RawMessage(`{"value":"wrong type"}`)
	_, s, _ := engineFixture(t, tools, []agent.ToolCall{bad}, auth)
	end := boundary(t, startRun(t, s, agent.Budget{}))
	if end.Run.State != agent.Failed || strings.Contains(logText(log), "tools/call") || calls.Load() != 0 {
		t.Fatal("schema guard bypassed", end.Run, calls.Load())
	}
}
func TestEngineRejectsInvalidOrExternalSchema(t *testing.T) {
	for _, mode := range []string{"schema_bad", "external_schema"} {
		t.Run(mode, func(t *testing.T) {
			c, log := newFixture(t, mode, nil)
			tools := toolsFor(t, c)
			e, err := agent.NewEngine(agent.EngineConfig{Store: agent.NewMemoryStore(), Tools: tools})
			if err == nil {
				e.Close(context.Background())
				t.Fatal("invalid schema accepted")
			}
			if strings.Contains(logText(log), "tools/call") {
				t.Fatal("schema discovery executed tool")
			}
		})
	}
}
func TestEngineMCPUnknownNeverAutomaticallyReplayed(t *testing.T) {
	for _, effect := range []agent.Effect{agent.NonIdempotent, agent.ReadOnly} {
		t.Run(string(effect), func(t *testing.T) {
			c, log := newFixture(t, "", nil)
			tools, err := c.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "1", Effects: map[string]agent.Effect{"write": effect}})
			if err != nil {
				t.Fatal(err)
			}
			auth := agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
				return agent.AuthorizationDecision{Decision: agent.Allow}, nil
			})
			_, s, store := engineFixture(t, tools, []agent.ToolCall{engineCall("write", "rpc_error")}, auth)
			end := boundary(t, startRun(t, s, agent.Budget{}))
			if end.Run.State != agent.Suspended || end.Run.Reason != agent.ReasonReconcile {
				t.Fatal("uncertain result escaped reconciliation", end.Run)
			}
			st, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			op := st.Operations[end.Run.Operations[0]]
			if op.State != agent.Unknown || !op.Result.Unknown {
				t.Fatal(op)
			}
			if strings.Count(logText(log), "call write rpc_error\n") != 1 {
				t.Fatal("MCP automatically replayed", logText(log))
			}
		})
	}
}
func TestEngineBusinessErrorIsKnownFailure(t *testing.T) {
	c, log := newFixture(t, "", nil)
	tools := toolsFor(t, c)
	auth := agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})
	_, s, store := engineFixture(t, tools, []agent.ToolCall{engineCall("write", "business_error")}, auth)
	end := boundary(t, startRun(t, s, agent.Budget{}))
	if end.Run.State != agent.Failed || end.Run.Reason != agent.ReasonTool {
		t.Fatal(end.Run)
	}
	st, _ := store.Load(context.Background())
	op := st.Operations[end.Run.Operations[0]]
	if op.State != agent.FailedKnown || op.Result.Unknown || op.Result.Error.Code != "mcp_tool" {
		t.Fatal(op)
	}
	if strings.Count(logText(log), "call write business_error\n") != 1 {
		t.Fatal("retried business error")
	}
}
func TestEngineBudgetPreventsSecondRemoteDispatch(t *testing.T) {
	c, log := newFixture(t, "", nil)
	tools := toolsFor(t, c)
	auth := agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})
	_, s, _ := engineFixture(t, tools, []agent.ToolCall{engineCall("write", ""), engineCall("read", "")}, auth)
	end := boundary(t, startRun(t, s, agent.Budget{ToolOperations: 1}))
	if end.Run.State != agent.Suspended || end.Run.Reason != agent.ReasonBudget {
		t.Fatal(end.Run)
	}
	if strings.Count(logText(log), "tools/call\n") != 1 {
		t.Fatal("remote calls escaped normal operation budget", logText(log))
	}
}
