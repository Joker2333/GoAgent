package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

func TestContextV06SQLiteSummaryGenerationRecoveryAndNoDuplicateCharge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "context-v06.sqlite")
	scope := agent.Scope{Namespace: "context-v06-sqlite", Subject: "alice"}
	const exact = "exact 12 kg; never 21 kg"
	original := agent.Message{ID: "canonical-history", Role: "user", Text: exact + "; " + strings.Repeat("original canonical business evidence; ", 1200)}
	var mainCalls, summaryCalls, recovered atomic.Int32
	var persistedView string
	usageMain := agent.Usage{InputTokens: 11, OutputTokens: 3}
	usageCompact := agent.Usage{InputTokens: 29, OutputTokens: 7}
	call := func(id, name string, args any) agent.ModelResponse {
		b, _ := json.Marshal(args)
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: id, Name: name, Arguments: b}}, Usage: usageMain}
	}
	main := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		if req.Purpose != "main" || req.ContextViewID == "" {
			return agent.ModelResponse{}, fmt.Errorf("main lost its validated context view")
		}
		if persistedView != "" && req.ContextViewID != persistedView {
			return agent.ModelResponse{}, fmt.Errorf("restart unnecessarily replaced an adequate projection")
		}
		switch mainCalls.Add(1) {
		case 1:
			return call("checkpoint", "context_checkpoint", map[string]any{}), nil
		case 2:
			return call("index", "read_context", map[string]any{"action": "index", "view_id": req.ContextViewID, "revision": req.ContextRevision}), nil
		case 3:
			for _, message := range req.Messages {
				if message.ToolCallID != "index" {
					continue
				}
				var index struct {
					ViewID   string `json:"view_id"`
					Revision uint64 `json:"revision"`
					Items    []struct {
						MessageID string `json:"message_id"`
					} `json:"items"`
				}
				if err := json.Unmarshal(message.JSON, &index); err != nil {
					return agent.ModelResponse{}, err
				}
				for _, item := range index.Items {
					if item.MessageID == string(original.ID) {
						return call("recover", "read_context", map[string]any{"action": "read", "view_id": index.ViewID, "revision": index.Revision, "message_id": item.MessageID, "length": 512}), nil
					}
				}
			}
			return agent.ModelResponse{}, fmt.Errorf("reopened context index lost original history")
		default:
			for _, message := range req.Messages {
				if message.ToolCallID == "recover" && strings.Contains(string(message.JSON), exact) {
					recovered.Add(1)
				}
			}
			if recovered.Load() != 1 {
				return agent.ModelResponse{}, fmt.Errorf("read_context did not recover bounded original JSON after restart")
			}
			return agent.ModelResponse{Complete: true, Text: "Recovered canonical business evidence after restart.", Usage: usageMain}, nil
		}
	})
	compact := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		summaryCalls.Add(1)
		if req.Purpose != "compact" || len(req.Tools) != 0 || len(req.Messages) != 1 {
			return agent.ModelResponse{}, fmt.Errorf("invalid compact envelope")
		}
		var source struct {
			Messages []agent.Message `json:"messages"`
		}
		if err := json.Unmarshal([]byte(req.Messages[0].Text), &source); err != nil {
			return agent.ModelResponse{}, err
		}
		found := false
		for _, message := range source.Messages {
			if message.ID == original.ID {
				found = reflect.DeepEqual(message, original)
				if message.Origin == "microcompact_projection" {
					return agent.ModelResponse{}, fmt.Errorf("semantic source was only a micro preview")
				}
			}
		}
		if !found {
			return agent.ModelResponse{}, fmt.Errorf("semantic source did not include full canonical text")
		}
		b, _ := json.Marshal(agent.ContextSummary{SchemaVersion: 1, Summary: "Prior business evidence says " + exact + ". No approval was performed.", References: []agent.ContextReference{{MessageID: original.ID}}})
		return agent.ModelResponse{Complete: true, JSON: b, Usage: usageCompact}, nil
	})
	p := agent.DefaultContextPolicy()
	p.CompressorModel, p.KeepRecentTurns, p.HeadroomTokens, p.MaxSummaryTokens = "summary", 1, 100, 512
	p.Quality = &agent.SummaryQualityPolicy{MinSummaryRunes: 16, MaxSummaryGenerations: 4,
		RequiredFacts: []agent.SummaryFact{{ID: "weight", SourceMessageIDs: []agent.MessageID{original.ID}, ExactText: exact}}}
	def := agent.AgentDefinition{ID: "context-v06", Version: "1", Model: "main", Tools: []agent.ToolRef{{Name: "context_checkpoint", Version: "1"}}, AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}
	open := func() (*agent.Engine, *sqlite.Store) {
		t.Helper()
		store, err := sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg := agent.EngineConfig{Store: store, Models: map[string]agent.Model{"main": main, "summary": compact},
			Authorizer: agent.AuthorizerFunc(func(_ context.Context, request agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
				decision := agent.Allow
				if request.Tool.Name == "context_checkpoint" {
					decision = agent.RequireApproval
				}
				return agent.AuthorizationDecision{Decision: decision, PolicyRevision: "context-v06"}, nil
			}), Tools: []agent.Tool{agent.ToolFunc{Spec: agent.ToolDefinition{Name: "context_checkpoint", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, agent.ToolExecution) (agent.ToolResult, error) {
				return agent.ToolResult{Text: "checkpoint approved"}, nil
			}}}}
		cfg.ModelCapabilities = map[string]agent.ModelCapabilities{
			"main":    {ContextWindowTokens: 8000, MaxOutputTokens: 512, ProtocolFingerprint: "context-v06-main"},
			"summary": {ContextWindowTokens: 100000, MaxOutputTokens: 1024, ProtocolFingerprint: "context-v06-summary"},
		}
		e, err := agent.NewEngine(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = e.Register(def); err != nil {
			t.Fatal(err)
		}
		return e, store
	}
	e, store := open()
	session, err := e.OpenSession(ctx, agent.SessionSpec{ID: "summary-restart", Scope: scope, AgentID: def.ID, AgentVersion: def.Version})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(ctx, func(st *agent.State) error {
		s := st.Sessions[session.ID()]
		s.Messages = []agent.Message{original}
		st.Sessions[s.ID] = s
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h, err := session.Start(ctx, agent.Input{Goal: "Recover historical facts only through authorized context reads.", Budget: agent.Budget{ModelRequests: 10, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	paused, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Run.State != agent.Suspended || paused.Run.Reason != agent.ReasonApproval || paused.Run.Pending == nil || summaryCalls.Load() != 1 || mainCalls.Load() != 1 {
		t.Fatalf("expected one committed summary before approval: state=%s reason=%s main=%d compact=%d", paused.Run.State, paused.Run.Reason, mainCalls.Load(), summaryCalls.Load())
	}
	before, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	persistedView = paused.Run.ContextViewID
	view := before.ContextViews[persistedView]
	if view.SummaryGeneration != 1 || len(before.Compactions) != 1 || !reflect.DeepEqual(paused.Run.Messages[0], original) {
		t.Fatalf("first summary generation/canonical history incorrect: generation=%d records=%d", view.SummaryGeneration, len(before.Compactions))
	}
	for _, record := range before.Compactions {
		if record.Status != "committed" || record.Input.SummaryGeneration != 1 || record.Input.RebuildFromCanonical || record.ViewID != persistedView {
			t.Fatalf("wrong persisted first-generation provenance: %+v", record)
		}
	}
	beforeCounters, pending := paused.Run.Counters, *paused.Run.Pending
	if beforeCounters.ModelRequests != 2 || beforeCounters.Usage != (agent.Usage{InputTokens: 40, OutputTokens: 10}) {
		t.Fatalf("first settlement wrong: %+v", beforeCounters)
	}
	if err = e.Close(ctx); err != nil {
		t.Fatal(err)
	}
	e, store = open()
	defer e.Close(context.Background())
	restored, err := e.Inspect(ctx, paused.Run.ID, scope)
	if err != nil {
		t.Fatal(err)
	}
	afterOpen, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Counters != beforeCounters || restored.ContextViewID != persistedView || restored.Pending == nil || restored.Pending.ID != pending.ID || !reflect.DeepEqual(afterOpen.ContextViews[persistedView], view) {
		t.Fatal("SQLite restart lost generation/view/pending metadata or charged usage again")
	}
	h, err = e.Signal(ctx, restored.ID, agent.Signal{ID: "approve-after-restart", RequestID: pending.ID, Checkpoint: restored.Checkpoint, Scope: scope, Kind: agent.SignalApprove})
	if err != nil {
		t.Fatal(err)
	}
	completed, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := completed.Run
	final, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != agent.Completed || recovered.Load() != 1 || summaryCalls.Load() != 1 || mainCalls.Load() != 4 || r.ContextViewID != persistedView || final.ContextViews[persistedView].SummaryGeneration != 1 || len(final.Compactions) != 1 {
		for _, op := range final.Operations {
			t.Logf("operation %s tool=%s state=%s result_error=%+v", op.ID, op.Tool.Name, op.State, op.Result.Error)
		}
		t.Logf("run result=%+v pending=%+v", r.Result, r.Pending)
		t.Fatalf("restart repeated summary or failed canonical recovery: state=%s reason=%s summaries=%d main=%d recovered=%d generation=%d", r.State, r.Reason, summaryCalls.Load(), mainCalls.Load(), recovered.Load(), final.ContextViews[persistedView].SummaryGeneration)
	}
	wantUsage := agent.Usage{InputTokens: 73, OutputTokens: 19}
	if r.Counters.ModelRequests != 5 || r.Counters.ToolOperations != 3 || r.Counters.Usage != wantUsage || !reflect.DeepEqual(r.Messages[0], original) {
		t.Fatalf("reopened run double-charged or lost originals: %+v", r.Counters)
	}
	account := final.BudgetAccounts[r.ID]
	if account.Counters.Usage != wantUsage || account.Counters.ModelRequests != 5 || account.ReservedTokens != 0 {
		t.Fatalf("root ledger did not preserve exactly-once settlement: %+v", account)
	}
	requests, err := e.Requests(ctx, r.ID, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 5 {
		t.Fatalf("unexpected re-dispatch count: %d", len(requests))
	}
	for _, request := range requests {
		reservation := final.Reservations[request.Request.ID]
		if !request.UsageSettled || !reservation.Settled || reservation.Remaining != 0 || reservation.Usage != request.Response.Usage {
			t.Fatalf("request settlement not durable: %+v %+v", request, reservation)
		}
	}
	// Redelivering the approval must refer to the same segment without any model
	// or compaction re-dispatch, including after a full Store/Engine reopen.
	duplicate, err := e.Signal(ctx, restored.ID, agent.Signal{ID: "approve-after-restart", RequestID: pending.ID, Checkpoint: restored.Checkpoint, Scope: scope, Kind: agent.SignalApprove})
	if err != nil {
		t.Fatal(err)
	}
	if duplicate.SegmentID() != h.SegmentID() {
		t.Fatal("duplicate approval started another segment")
	}
	if _, err = duplicate.AwaitBoundary(ctx); err != nil {
		t.Fatal(err)
	}
	if summaryCalls.Load() != 1 || mainCalls.Load() != 4 {
		t.Fatal("redelivered signal repeated paid model requests")
	}
	t.Logf("SQLite reopen: generation=1, canonical read recovered, compact_requests=1, main_requests=4, usage=%+v, all reservations settled", wantUsage)
}

func TestContextV06SQLiteGenerationMetadataRoundTrip(t *testing.T) {
	ctx := testContext(t)
	path := filepath.Join(t.TempDir(), "generation-v06.sqlite")
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	quality := &agent.SummaryQualityPolicy{MinSummaryRunes: 16, MaxSummaryGenerations: 4, RequiredFacts: []agent.SummaryFact{{ID: "fact", SourceMessageIDs: []agent.MessageID{"source"}, ExactText: "business exact fact"}}}
	views := map[string]agent.ContextView{
		"legacy": {ID: "legacy", Summary: &agent.ContextSummary{SchemaVersion: 1, Summary: "Legacy persisted inline summary."}},
		"limit":  {ID: "limit", SummaryGeneration: 4, Summary: &agent.ContextSummary{SchemaVersion: 1, Summary: "Fourth generation."}, Configuration: agent.ContextConfiguration{Policy: agent.ContextPolicy{Quality: quality}}},
	}
	input := agent.CompactionInput{SummaryGeneration: 1, RebuildFromCanonical: true, SourceMessageIDs: []agent.MessageID{"source"}, Messages: []agent.Message{{ID: "source", Role: "user", Text: "business exact fact"}}, Snapshot: agent.ContextSnapshot{View: &agent.ContextView{ID: "limit", SummaryGeneration: 4}, Configuration: agent.ContextConfiguration{Policy: agent.ContextPolicy{Quality: quality}}}}
	if err = store.Update(ctx, func(s *agent.State) error {
		for id, view := range views {
			s.ContextViews[id] = view
		}
		s.Compactions["rebuild"] = agent.CompactionRecord{ID: "rebuild", Input: input}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.ContextViews, views) || !reflect.DeepEqual(s.Compactions["rebuild"].Input, input) {
		t.Fatal("SQLite discarded legacy zero, generation limit, rebuild flag, or nested quality/fact data")
	}
	// Mutating an independently loaded copy must not change the persisted policy.
	s.ContextViews["limit"].Configuration.Policy.Quality.RequiredFacts[0].SourceMessageIDs[0] = "tampered"
	s, err = store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.ContextViews["limit"].Configuration.Policy.Quality.RequiredFacts[0].SourceMessageIDs[0] != "source" {
		t.Fatal("SQLite load returned mutable shared quality policy state")
	}
}
