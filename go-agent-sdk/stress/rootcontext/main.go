// Command rootcontext reproduces the ordinary-user-turn compression boundary.
// It reports a safe suspension as a reproduced limitation, not a long-run pass.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func main() {
	out := flag.String("out", "root-context.json", "exclusive-create JSON result")
	mode := flag.String("mode", "whole_user_turn", "context protection: whole_user_turn (legacy default) or settled_exchange (opt-in)")
	flag.Parse()
	if *mode != "whole_user_turn" && *mode != "settled_exchange" {
		fatal(fmt.Errorf("unknown context protection mode %q", *mode))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := agent.NewMemoryStore()
	const goal = "Keep collecting evidence for one ordinary user request without delegating."
	payload := strings.Repeat("e", 4096)
	mainCalls, summaryCalls, toolCalls := 0, 0, 0
	mainModel := agent.ModelFunc(func(_ context.Context, r agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		mainCalls++
		if mainCalls > 20 {
			return agent.ModelResponse{Complete: true, Text: "twenty tool exchanges finished", Usage: agent.Usage{InputTokens: 10, OutputTokens: 5}}, nil
		}
		return agent.ModelResponse{Complete: true, Usage: agent.Usage{InputTokens: 10, OutputTokens: 5}, Calls: []agent.ToolCall{{ID: fmt.Sprintf("call-%d", mainCalls), Name: "read", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	summaryModel := agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		summaryCalls++
		return agent.ModelResponse{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"Collected prior evidence."}`), Usage: agent.Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	tool := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "read", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, agent.ToolExecution) (agent.ToolResult, error) {
		toolCalls++
		return agent.ToolResult{Text: payload}, nil
	}}
	policy := agent.DefaultContextPolicy()
	policy.KeepRecentTurns = 1
	policy.CompressorModel = "summary"
	policy.HeadroomTokens = 128
	policy.MaxSummaryTokens = 512
	policy.TriggerPercent = 70
	policy.TargetPercent = 45
	if *mode == "settled_exchange" {
		policy.ProtectionMode = agent.ContextProtectionSettledExchange
		policy.KeepRecentExchanges = 1
		// Long-run test allowance is explicit; SDK and legacy defaults stay intact.
		policy.MaxRequestsPerRun = 64
	}
	caps := func(window int64) agent.ModelCapabilities {
		return agent.ModelCapabilities{ContextWindowTokens: window, MaxOutputTokens: 512, ProtocolFingerprint: "offline-json-v1", ProviderIdentity: "offline-root-boundary"}
	}
	engine, err := agent.NewEngine(agent.EngineConfig{Store: store, MaxInlineBytes: 8192, Models: map[string]agent.Model{"main": mainModel, "summary": summaryModel}, Tools: []agent.Tool{tool}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	}), EngineConfigV02: agent.EngineConfigV02{ModelCapabilities: map[string]agent.ModelCapabilities{"main": caps(7000), "summary": caps(262144)}}})
	if err != nil {
		fatal(err)
	}
	defer engine.Close(context.Background())
	err = engine.Register(agent.AgentDefinition{ID: "root", Version: "1", Model: "main", Tools: []agent.ToolRef{{Name: "read", Version: "1"}}, AgentDefinitionV02: agent.AgentDefinitionV02{Context: policy}})
	if err != nil {
		fatal(err)
	}
	scope := agent.Scope{Namespace: "root-context-stress", Subject: "host"}
	session, err := engine.OpenSession(ctx, agent.SessionSpec{ID: "ordinary-user-session", Scope: scope, AgentID: "root", AgentVersion: "1"})
	if err != nil {
		fatal(err)
	}
	start := time.Now()
	handle, err := session.Start(ctx, agent.Input{Goal: goal, Budget: agent.Budget{ModelRequests: 100, ToolOperations: 100, Tokens: 1000000}})
	if err != nil {
		fatal(err)
	}
	boundary, err := handle.AwaitBoundary(ctx)
	if err != nil {
		fatal(err)
	}
	state, err := store.Load(ctx)
	if err != nil {
		fatal(err)
	}
	settled, exact, observed := true, true, true
	for _, r := range state.Requests {
		settled = settled && r.UsageSettled && !r.Response.Usage.Unknown
	}
	for _, operation := range state.Operations {
		exact = exact && operation.Result.Text == payload && operation.State == agent.Succeeded
		observed = observed && operation.Observed
	}
	ordinaryUser := false
	for _, message := range boundary.Run.Messages {
		ordinaryUser = ordinaryUser || (message.Role == "user" && message.Origin != "delegation_brief")
	}
	reproduced := boundary.Run.State == agent.Suspended && boundary.Run.Reason == agent.ReasonContext && summaryCalls == 0 && len(state.Compactions) == 0 && toolCalls < 20 && boundary.Run.Goal == goal && ordinaryUser && settled && exact && observed
	doc := map[string]any{"case": "ordinary-root-single-user-tool-loop", "observed_at": time.Now().UTC(), "elapsed_ms": time.Since(start).Seconds() * 1000, "limitation_reproduced_and_safe": reproduced, "state": boundary.Run.State, "reason": boundary.Run.Reason, "pending": boundary.Run.Pending, "main_calls": mainCalls, "summary_calls": summaryCalls, "tool_calls": toolCalls, "requested_tool_exchanges": 20, "compactions": len(state.Compactions), "context_window_tokens": 7000, "keep_recent_user_turns": 1, "ordinary_user_goal_preserved": ordinaryUser && boundary.Run.Goal == goal, "all_requests_settled": settled, "all_payloads_exact": exact, "all_operations_observed": observed, "note": "Ordinary single-user autonomous root protects the whole current user turn. This is a safe context boundary and a long-run usability limitation, not a successful 20-exchange run. No runtime was modified."}
	passed := reproduced
	doc["protection_mode"] = *mode
	if *mode == "settled_exchange" {
		passed = boundary.Run.State == agent.Completed && toolCalls == 20 && mainCalls == 21 && summaryCalls > 0 && boundary.Run.Goal == goal && ordinaryUser && settled && exact && observed
		doc["twenty_exchanges_completed_and_safe"] = passed
		doc["keep_recent_exchanges"] = policy.KeepRecentExchanges
		doc["explicit_max_summary_requests_per_run"] = policy.MaxRequestsPerRun
		doc["note"] = "Opt-in settled_exchange retains the exact goal and canonical evidence while projecting old observed terminal exchanges; the explicit stress summary budget does not change SDK defaults."
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fatal(err)
	}
	file, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		fatal(err)
	}
	_, err = file.Write(append(raw, '\n'))
	if err != nil {
		fatal(err)
	}
	if err = file.Close(); err != nil {
		fatal(err)
	}
	fmt.Println(string(raw))
	if !passed {
		os.Exit(1)
	}
}

func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(2) }
