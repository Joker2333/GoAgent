//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type countedTool struct {
	agent.Tool
	executions *atomic.Int32
}

func (c countedTool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	c.executions.Add(1)
	return c.Tool.Execute(ctx, x)
}

func realEngine(t *testing.T, tools []agent.Tool, call agent.ToolCall, auth agent.Authorizer) (*agent.Engine, *agent.Session, *agent.MemoryStore) {
	t.Helper()
	store := agent.NewMemoryStore()
	model := agent.ModelFunc(func(_ context.Context, r agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		for _, spec := range r.Tools {
			if spec.Name == "toolkit_shell" && call.Name != "toolkit_shell" {
				t.Error("shell advertised without configuration")
			}
		}
		for _, m := range r.Messages {
			if m.Role == "tool" {
				return agent.ModelResponse{Text: "fixture done", Complete: true}, nil
			}
		}
		return agent.ModelResponse{Calls: []agent.ToolCall{call}, Complete: true}, nil
	})
	e, err := agent.NewEngine(agent.EngineConfig{Store: store, Models: map[string]agent.Model{"fixture": model}, Tools: tools, Authorizer: auth, MaxInlineBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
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
	if err := e.Register(agent.AgentDefinition{ID: "toolkit-fixture", Version: "1", Model: "fixture", Tools: refs}); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), agent.SessionSpec{ID: "fixture", Scope: agent.Scope{Namespace: "test", Subject: "host"}, AgentID: "toolkit-fixture", AgentVersion: "1"})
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
func begin(t *testing.T, s *agent.Session) *agent.RunHandle {
	t.Helper()
	h, err := s.Start(context.Background(), agent.Input{Goal: "local deterministic fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestEngineReadStillRequiresAuthorizationAndNoDefaultShell(t *testing.T) {
	k := newFixture(t, Config{})
	put(t, k.cfg.Root, "secret", "fixture private")
	var reads atomic.Int32
	tools := k.Tools()
	for i, v := range tools {
		if v.Definition().Name == "toolkit_read" {
			tools[i] = countedTool{v, &reads}
		}
		if v.Definition().Name == "toolkit_shell" {
			t.Fatal("default shell installed")
		}
	}
	_, s, store := realEngine(t, tools, agent.ToolCall{ID: "read", Name: "toolkit_read", Arguments: json.RawMessage(`{"path":"secret"}`)}, nil)
	b := boundary(t, begin(t, s))
	if b.Run.State != agent.Failed || b.Run.Reason != agent.ReasonDenied {
		t.Fatalf("read without authorizer not denied: %s/%s", b.Run.State, b.Run.Reason)
	}
	if reads.Load() != 0 {
		t.Fatal("unauthorized ReadOnly dispatched")
	}
	state, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Operations) != 1 {
		t.Fatalf("operations=%d", len(state.Operations))
	}
	for _, op := range state.Operations {
		if op.State != agent.Denied || op.Effect != agent.ReadOnly {
			t.Fatalf("operation=%+v", op)
		}
	}
}

func TestEngineWriteRequiresApprovalAndDispatchesExactlyOnce(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true, Version: "fixture-root-policy-1"})
	var writes atomic.Int32
	tools := k.Tools()
	for i, v := range tools {
		if v.Definition().Name == "toolkit_write" {
			tools[i] = countedTool{v, &writes}
		}
	}
	auth := agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		if r.Effect == agent.ReadOnly {
			return agent.AuthorizationDecision{Decision: agent.Allow, PolicyRevision: "fixture-1"}, nil
		}
		return agent.AuthorizationDecision{Decision: agent.RequireApproval, PolicyRevision: "fixture-1"}, nil
	})
	e, s, store := realEngine(t, tools, agent.ToolCall{ID: "write", Name: "toolkit_write", Arguments: json.RawMessage(`{"path":"approved","content":"once","create_only":true}`)}, auth)
	h := begin(t, s)
	b := boundary(t, h)
	if b.Run.State != agent.Suspended || b.Run.Reason != agent.ReasonApproval || b.Run.Pending == nil {
		t.Fatalf("not awaiting approval: %+v", b.Run)
	}
	if writes.Load() != 0 {
		t.Fatal("write ran before approval")
	}
	if _, err := os.Stat(filepath.Join(k.cfg.Root, "approved")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("write occurred before approval")
	}
	sig := agent.Signal{ID: "host-approved", Kind: agent.SignalApprove, Scope: b.Run.Scope, RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, OperationID: b.Run.Pending.OperationID}
	next, err := e.Signal(context.Background(), h.RunID(), sig)
	if err != nil {
		t.Fatal(err)
	}
	end := boundary(t, next)
	if end.Run.State != agent.Completed {
		t.Fatalf("write did not complete %+v", end.Run)
	}
	again, err := e.Signal(context.Background(), h.RunID(), sig)
	if err != nil {
		t.Fatal(err)
	}
	_ = boundary(t, again)
	if writes.Load() != 1 {
		t.Fatalf("write dispatched %d times", writes.Load())
	}
	if b, _ := os.ReadFile(filepath.Join(k.cfg.Root, "approved")); string(b) != "once" {
		t.Fatalf("approved write %q", b)
	}
	state, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Operations) != 1 {
		t.Fatal("unexpected operation count")
	}
	for _, op := range state.Operations {
		if op.State != agent.Succeeded || op.Effect != agent.NonIdempotent || len(op.Attempts) != 1 || op.Approval == nil || op.Tool.Version != "fixture-root-policy-1" {
			t.Fatalf("write operation %+v", op)
		}
	}
}

func TestAllSchemasCompileThroughOriginalGatewayAndVersionIsHostOwned(t *testing.T) {
	env := []string{"SECRET=not-in-definition"}
	k := newFixture(t, Config{AllowWrites: true, AllowShell: true, Version: "workspace-A-policy-5", ShellEnv: env})
	env[0] = "SECRET=changed"
	if k.cfg.ShellEnv[0] != "SECRET=not-in-definition" {
		t.Fatal("host env slice alias")
	}
	for _, tool := range k.Tools() {
		d := tool.Definition()
		if d.Version != "workspace-A-policy-5" {
			t.Fatal("Version ignored")
		}
		if strings.Contains(string(d.Schema)+d.Description, "not-in-definition") {
			t.Fatal("secret leaked to model metadata")
		}
	}
	store := agent.NewMemoryStore()
	e, err := agent.NewEngine(agent.EngineConfig{Store: store, Tools: k.Tools()})
	if err != nil {
		t.Fatalf("Gateway rejected registered schemas: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEngineSchemaRejectsUnsafeWriteBeforeAuthorization(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	var authorized atomic.Int32
	auth := agent.AuthorizerFunc(func(_ context.Context, _ agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		authorized.Add(1)
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})
	_, s, store := realEngine(t, k.Tools(), agent.ToolCall{ID: "missing-cas", Name: "toolkit_write", Arguments: json.RawMessage(`{"path":"unsafe","content":"no CAS"}`)}, auth)
	b := boundary(t, begin(t, s))
	if b.Run.State == agent.Completed || authorized.Load() != 0 {
		t.Fatalf("unsafe schema reached authorizer/completion %+v", b.Run)
	}
	state, e := store.Load(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if len(state.Operations) != 0 {
		t.Fatal("invalid write journaled as dispatchable operation")
	}
	if _, e := os.Stat(filepath.Join(k.cfg.Root, "unsafe")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("invalid write executed")
	}
}
