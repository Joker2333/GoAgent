package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

type readContextV06SQLiteManager struct{}

func (readContextV06SQLiteManager) Plan(s agent.ContextSnapshot, _ agent.ContextPolicy) (agent.ContextPlan, error) {
	if s.View == nil && len(s.Messages) >= 3 {
		ids := make([]agent.MessageID, len(s.Messages))
		for i, m := range s.Messages {
			ids[i] = m.ID
		}
		v := agent.ContextView{RunID: s.RunID, Scope: s.Scope, GrantID: s.GrantID, Revision: s.ViewRevision + 1,
			SourceDigest: s.SourceDigest, ConfigFingerprint: s.ConfigFingerprint, Configuration: s.Configuration,
			SourceMessageIDs: ids, CoveredMessageIDs: append([]agent.MessageID(nil), ids[1:3]...),
			Summary: &agent.ContextSummary{SchemaVersion: 1, Summary: "Lossy history without original facts or references"}}
		return agent.ContextPlan{Action: "project", View: &v}, nil
	}
	messages, err := agent.ProjectContext(s)
	return agent.ContextPlan{Action: "none", Messages: messages, EstimatedInputTokens: 100, CapacityTokens: 100000}, err
}

func TestReadContextV06SQLiteReadApprovalRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "read-context-v06.sqlite")
	scope := agent.Scope{Namespace: "read-context-v06", Subject: "alice"}
	var calls, recovered atomic.Int32
	secret := "canonical SQLite original 原文"
	call := func(id, name string, arguments any) agent.ModelResponse {
		data, _ := json.Marshal(arguments)
		return agent.ModelResponse{Calls: []agent.ToolCall{{ID: id, Name: name, Arguments: data}}, Complete: true}
	}
	model := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		switch calls.Add(1) {
		case 1:
			return call("seed", "sqlite_context_seed", map[string]any{}), nil
		case 2:
			return call("index", "read_context", map[string]any{"action": "index", "view_id": req.ContextViewID}), nil
		case 3:
			for _, m := range req.Messages {
				if m.ToolCallID != "index" {
					continue
				}
				var page struct {
					ViewID   string `json:"view_id"`
					Revision uint64 `json:"revision"`
					Items    []struct {
						MessageID string `json:"message_id"`
						Role      string `json:"role"`
					} `json:"items"`
				}
				if err := json.Unmarshal(m.JSON, &page); err != nil {
					return agent.ModelResponse{}, err
				}
				for _, item := range page.Items {
					if item.Role == "tool" {
						return call("read", "read_context", map[string]any{"action": "read", "view_id": page.ViewID, "revision": page.Revision, "message_id": item.MessageID}), nil
					}
				}
			}
			return agent.ModelResponse{}, fmt.Errorf("index lost canonical original")
		default:
			for _, m := range req.Messages {
				if m.ToolCallID == "read" && strings.Contains(string(m.JSON), secret) {
					recovered.Add(1)
				}
			}
			return agent.ModelResponse{Text: "recovered after SQLite restart", Complete: true}, nil
		}
	})
	open := func() *agent.Engine {
		t.Helper()
		store, err := sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg := agent.EngineConfig{Store: store, Models: map[string]agent.Model{"main": model}, Authorizer: agent.AuthorizerFunc(func(_ context.Context, request agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			decision := agent.Allow
			if request.Tool.Name == "read_context" {
				if request.Effect != agent.ReadOnly || request.Kind != agent.RuntimeControl {
					t.Error("read_context lost read-only effect")
				}
				decision = agent.RequireApproval
			}
			return agent.AuthorizationDecision{Decision: decision, PolicyRevision: "sqlite-read-v06"}, nil
		}), Tools: []agent.Tool{agent.ToolFunc{Spec: agent.ToolDefinition{Name: "sqlite_context_seed", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, agent.ToolExecution) (agent.ToolResult, error) {
			return agent.ToolResult{Text: secret}, nil
		}}}}
		cfg.ContextManager = readContextV06SQLiteManager{}
		cfg.ModelCapabilities = map[string]agent.ModelCapabilities{"main": {ContextWindowTokens: 20000, MaxOutputTokens: 1024, ProtocolFingerprint: "sqlite-v06"}}
		e, err := agent.NewEngine(cfg)
		if err != nil {
			t.Fatal(err)
		}
		p := agent.DefaultContextPolicy()
		p.MaxSummaryTokens = 512
		if err = e.Register(agent.AgentDefinition{ID: "sqlite-reader", Version: "1", Model: "main", Tools: []agent.ToolRef{{Name: "sqlite_context_seed", Version: "1"}}, AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	session, err := e.OpenSession(ctx, agent.SessionSpec{ID: "read-session", Scope: scope, AgentID: "sqlite-reader", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := session.Start(ctx, agent.Input{Goal: "recover original from summary", Budget: agent.Budget{ToolOperations: 8, ModelRequests: 8}})
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := h.AwaitBoundary(ctx)
	if err != nil || boundary.Run.Reason != agent.ReasonApproval {
		t.Fatal("index approval missing", boundary.Run.Reason, err)
	}
	h, err = e.Signal(ctx, h.RunID(), agent.Signal{ID: "approve-index", RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint, Scope: scope, Kind: agent.SignalApprove})
	if err != nil {
		t.Fatal(err)
	}
	boundary, err = h.AwaitBoundary(ctx)
	if err != nil || boundary.Run.Reason != agent.ReasonApproval {
		t.Fatal("read approval missing", boundary.Run.Reason, err)
	}
	pending := boundary.Run.Pending
	operations, err := e.Operations(ctx, h.RunID(), scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range operations {
		if op.ID == pending.OperationID && (op.State != agent.Prepared || len(op.Result.JSON) != 0) {
			t.Fatal("unapproved read already executed")
		}
	}
	runID, checkpoint, viewID := h.RunID(), boundary.Run.Checkpoint, boundary.Run.ContextViewID
	if err = e.Close(ctx); err != nil {
		t.Fatal(err)
	}
	e = open()
	defer e.Close(context.Background())
	restored, err := e.Inspect(ctx, runID, scope)
	if err != nil || restored.ContextViewID != viewID || restored.Pending == nil || restored.Pending.ID != pending.ID {
		t.Fatal("SQLite lost view/approval provenance", err)
	}
	h, err = e.Signal(ctx, runID, agent.Signal{ID: "approve-restored-read", RequestID: pending.ID, Checkpoint: checkpoint, Scope: scope, Kind: agent.SignalApprove})
	if err != nil {
		t.Fatal(err)
	}
	boundary, err = h.AwaitBoundary(ctx)
	if err != nil || boundary.Run.State != agent.Completed || recovered.Load() != 1 {
		t.Fatal("approved restored read did not recover original", boundary.Run.State, boundary.Run.Reason, recovered.Load(), err)
	}
}
