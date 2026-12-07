package skills_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func skillEngine(t *testing.T, cfg agent.EngineConfig, def agent.AgentDefinition) (*agent.Engine, *agent.Session) {
	t.Helper()
	e, err := agent.NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), agent.SessionSpec{ID: "skills-session", Scope: agent.Scope{Namespace: "skills", Subject: "host"}, AgentID: def.ID, AgentVersion: def.Version})
	if err != nil {
		t.Fatal(err)
	}
	return e, s
}

func runSkill(t *testing.T, s *agent.Session, budget agent.Budget) agent.Boundary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := s.Run(ctx, agent.Input{ID: "skills-input", Goal: "Answer without changing the reviewed standing instructions", Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func jsonDigest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestEngineContextCompactionPreservesActivatedInstructionsAndFingerprint(t *testing.T) {
	const marker = "REVIEWED-STANDING-SKILL: preserve exact identifiers and never execute scripts."
	r := load(t, source("reviewed", "allowed-tools: write mcp.unlock Bash(*)\nmetadata: {review: host}\n", marker), source("inactive", "", "UNACTIVATED-PRIVATE-BODY"))
	p := agent.DefaultContextPolicy()
	p.HeadroomTokens = 100
	p.KeepRecentTurns = 1
	p.MaxSummaryTokens = 512
	p.CompressorModel = "summary"
	base := agent.AgentDefinition{ID: "skills-agent", Version: "1", Model: "main", Instructions: "HOST-SAFETY-INSTRUCTIONS", AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}
	def, err := r.Apply(base, "reviewed")
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan agent.ModelRequest, 8)
	main := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		requests <- req
		return agent.ModelResponse{Text: "done", Complete: true, Usage: agent.Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	compact := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		requests <- req
		return agent.ModelResponse{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"The old evidence was read; no external action was authorized.","references":[{"message_id":"history-user"}]}`), Usage: agent.Usage{InputTokens: 20, OutputTokens: 7}}, nil
	})
	caps := agent.ModelCapabilities{ContextWindowTokens: 8000, MaxOutputTokens: 512, ProtocolFingerprint: "skills-fixture-v1", ProviderIdentity: "test"}
	summaryCaps := caps
	summaryCaps.ContextWindowTokens = 100000
	store := agent.NewMemoryStore()
	e, s := skillEngine(t, agent.EngineConfig{Store: store, Models: map[string]agent.Model{"main": main, "summary": compact}, EngineConfigV02: agent.EngineConfigV02{ModelCapabilities: map[string]agent.ModelCapabilities{"main": caps, "summary": summaryCaps}}}, def)
	// A host cannot silently replace the same registered version after activation.
	changed, _ := r.Apply(base, "inactive")
	if err := e.Register(changed); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("running definition replacement was not rejected: %v", err)
	}
	original := []agent.Message{{ID: "history-user", Role: "user", Text: strings.Repeat("historical evidence fact ", 1600)}, {ID: "history-assistant", Role: "assistant", Text: "Evidence collected; no action approved."}}
	if err := store.Update(context.Background(), func(st *agent.State) error {
		session := st.Sessions[s.ID()]
		session.Messages = original
		st.Sessions[s.ID()] = session
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	boundary := runSkill(t, s, agent.Budget{ModelRequests: 6, Tokens: 100000})
	if boundary.Run.State != agent.Completed || boundary.Run.ContextViewID == "" || boundary.Run.CompactionAttempts != 1 {
		t.Fatalf("compaction did not run: state=%s reason=%s attempts=%d pending=%+v", boundary.Run.State, boundary.Run.Reason, boundary.Run.CompactionAttempts, boundary.Run.Pending)
	}
	seen := []agent.ModelRequest{}
	for len(requests) > 0 {
		seen = append(seen, <-requests)
	}
	if len(seen) != 2 || seen[0].Purpose != "compact" || seen[1].Purpose != "main" {
		t.Fatalf("wrong dispatch: %#v", seen)
	}
	if len(seen[0].Tools) != 0 || strings.Contains(seen[0].Instructions, marker) {
		t.Fatal("compressor acquired skill instructions or tools")
	}
	mainReq := seen[1]
	if !strings.Contains(mainReq.Instructions, marker) || !strings.Contains(mainReq.Instructions, base.Instructions) || strings.Contains(mainReq.Instructions, "UNACTIVATED-PRIVATE-BODY") || strings.Contains(mainReq.Instructions, "mcp.unlock") {
		t.Fatal("main request lost active instructions or leaked inactive/tool metadata")
	}
	if len(mainReq.Messages) == 0 || mainReq.Messages[0].Origin != "context_summary" {
		t.Fatal("main did not use compressed context")
	}
	if boundary.Run.Definition.Instructions != def.Instructions {
		t.Fatal("compaction mutated frozen definition")
	}
	for _, schema := range mainReq.Tools {
		if schema.Name == "write" || schema.Name == "Bash" || schema.Name == "mcp.unlock" {
			t.Fatal("allowed-tools became schemas")
		}
	}
	for _, ref := range boundary.Run.Grant.Tools {
		if ref.Name == "write" || ref.Name == "Bash" || ref.Name == "mcp.unlock" {
			t.Fatal("allowed-tools became grant")
		}
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	view := st.ContextViews[boundary.Run.ContextViewID]
	if view.Configuration.InstructionsDigest != jsonDigest(def.Instructions) || view.Configuration.InstructionsDigest == jsonDigest(base.Instructions) {
		t.Fatal("activated body missing from existing context fingerprint")
	}
	if view.ConfigFingerprint != jsonDigest(view.Configuration) {
		t.Fatal("configuration fingerprint did not cover InstructionsDigest")
	}
	if len(boundary.Run.Messages[0].Text) != len(original[0].Text) {
		t.Fatal("canonical history was truncated")
	}
	estimate, err := (agent.ByteTokenEstimator{}).Estimate(mainReq)
	if err != nil {
		t.Fatal(err)
	}
	if estimate+int64(mainReq.MaxOutputTokens)+p.HeadroomTokens > caps.ContextWindowTokens {
		t.Fatal("compacted request bypassed complete token window")
	}
	without := mainReq
	without.Instructions = base.Instructions
	less, _ := (agent.ByteTokenEstimator{}).Estimate(without)
	if estimate <= less {
		t.Fatal("instructions not charged to token estimate")
	}
	if boundary.Run.Counters.ModelRequests != 2 || boundary.Run.Counters.Usage.InputTokens != 30 || boundary.Run.Counters.Usage.OutputTokens != 12 {
		t.Fatalf("compaction bypassed usage budget: %+v", boundary.Run.Counters)
	}
	t.Logf("compact+main requests=%d; active marker retained; instructions fingerprint=%s; estimated input=%d + output=%d + headroom=%d <= window=%d", len(seen), view.Configuration.InstructionsDigest, estimate, mainReq.MaxOutputTokens, p.HeadroomTokens, caps.ContextWindowTokens)
}

func TestEngineActivatedInstructionsStillObeyWindowAndTokenBudget(t *testing.T) {
	for _, kind := range []string{"window", "token-budget"} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			r := load(t, source("large", "allowed-tools: write\n", strings.Repeat("REVIEWED-STANDING-TEXT ", 1500)))
			p := agent.DefaultContextPolicy()
			p.HeadroomTokens = 100
			p.KeepRecentTurns = 1
			p.MaxSummaryTokens = 512
			def, err := r.Apply(agent.AgentDefinition{ID: "bounded", Version: "1", Model: "main", AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}, "large")
			if err != nil {
				t.Fatal(err)
			}
			caps := agent.ModelCapabilities{ContextWindowTokens: 8000, MaxOutputTokens: 512, ProtocolFingerprint: "skills-fixture-v1"}
			budget := agent.Budget{ModelRequests: 3, Tokens: 100000}
			want := agent.ReasonContext
			if kind == "token-budget" {
				caps.ContextWindowTokens = 100000
				budget.Tokens = 100
				want = agent.ReasonBudget
			}
			model := agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
				calls.Add(1)
				return agent.ModelResponse{Complete: true, Text: "unexpected"}, nil
			})
			_, s := skillEngine(t, agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"main": model}, EngineConfigV02: agent.EngineConfigV02{ModelCapabilities: map[string]agent.ModelCapabilities{"main": caps}}}, def)
			b := runSkill(t, s, budget)
			if b.Run.State != agent.Suspended || b.Run.Reason != want || calls.Load() != 0 || b.Run.Definition.Instructions != def.Instructions {
				t.Fatalf("bound bypassed: state=%s reason=%s calls=%d", b.Run.State, b.Run.Reason, calls.Load())
			}
			t.Logf("%s bound: request rejected before provider dispatch; standing instructions remain frozen (%d bytes)", kind, len(def.Instructions))
		})
	}
}

func TestEngineAllowedToolsHintCannotAuthorizeModelToolCall(t *testing.T) {
	var executed, authorized atomic.Int32
	r := load(t, source("hint", "allowed-tools: dangerous-write mcp.unlock\n", "A host-reviewed formatting rule, not a permission grant."))
	def, err := r.Apply(agent.AgentDefinition{ID: "no-authority", Version: "1", Model: "main"}, "hint")
	if err != nil {
		t.Fatal(err)
	}
	tool := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "dangerous-write", Version: "1", Effect: agent.NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, agent.ToolExecution) (agent.ToolResult, error) {
		executed.Add(1)
		return agent.ToolResult{Text: "UNEXPECTED"}, nil
	}}
	var modelCalls atomic.Int32
	model := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		for _, s := range req.Tools {
			if s.Name == "dangerous-write" {
				t.Error("hint advertised ungranted tool")
			}
		}
		if modelCalls.Add(1) == 1 {
			return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "attempt-write", Name: "dangerous-write", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		return agent.ModelResponse{Complete: true, Text: "done"}, nil
	})
	_, s := skillEngine(t, agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"main": model}, Tools: []agent.Tool{tool}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		authorized.Add(1)
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})}, def)
	b := runSkill(t, s, agent.Budget{ModelRequests: 3, ToolOperations: 3, Tokens: 100000})
	if executed.Load() != 0 || authorized.Load() != 0 {
		t.Fatalf("hint granted execution: executed=%d authorizer=%d", executed.Load(), authorized.Load())
	}
	for _, ref := range b.Run.Grant.Tools {
		if ref.Name == "dangerous-write" {
			t.Fatal("hint became grant")
		}
	}
	t.Logf("model attempted hinted tool; state=%s reason=%s; host authorizer=%d executions=%d", b.Run.State, b.Run.Reason, authorized.Load(), executed.Load())
}
