package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func v07Call(id string) ToolCall {
	return ToolCall{ID: id, Name: "bounded", Arguments: json.RawMessage(`{}`)}
}
func v07Tool(bound int, dispatch *atomic.Int32) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: "bounded", Version: "1", Effect: NonIdempotent, Schema: json.RawMessage(`{"type":"object"}`), MaxResultBytes: bound}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		dispatch.Add(1)
		return ToolResult{Text: "observed"}, nil
	}}
}
func v07Response(calls ...ToolCall) ModelResponse {
	return ModelResponse{Complete: true, Calls: calls, Usage: Usage{InputTokens: 10, OutputTokens: 2}}
}

func TestV07AdmissionRejectsWholeBatchBeforeAnyEffect(t *testing.T) {
	var sent, dispatch atomic.Int32
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		n := sent.Add(1)
		if n > 1 && !strings.Contains(r.Instructions, "NOT executed") {
			t.Error("missing honest rejection feedback")
		}
		return v07Response(v07Call("1"), v07Call("2"), v07Call("3"), v07Call("4")), nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{v07Tool(2000, &dispatch)}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 1, MaxReplans: 2}})
	b := await(t, start(t, s, Input{Goal: "test", Budget: Budget{Tokens: 100000}}))
	if b.Run.State != Suspended || b.Run.Reason != ReasonContext || dispatch.Load() != 0 || b.Run.Counters.ModelRequests != 3 || len(b.Run.Operations) != 0 || len(b.Run.Queue) != 0 {
		t.Fatalf("unsafe rejection: %+v dispatch=%d", b.Run, dispatch.Load())
	}
	for _, m := range b.Run.Messages {
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			t.Fatal("rejected calls became canonical", m)
		}
	}
	qs, err := e.Requests(context.Background(), b.Run.ID, testScope)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[RequestID]bool{}
	for _, q := range qs {
		if ids[q.Request.ID] || !q.UsageSettled || len(q.Response.Calls) != 4 || q.DecisionRejection.Code != "decision_call_limit" {
			t.Fatal("missing raw billable rejection", q)
		}
		ids[q.Request.ID] = true
	}
}

func TestV07AdmissionReplansWithoutTrimmingAcceptedCalls(t *testing.T) {
	var sent, dispatch atomic.Int32
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch sent.Add(1) {
		case 1:
			return v07Response(v07Call("reject1"), v07Call("reject2")), nil
		case 2:
			return v07Response(v07Call("accepted")), nil
		default:
			v := v07Response()
			v.Text = "done"
			return v, nil
		}
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{v07Tool(1000, &dispatch)}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 1, MaxReplans: 1}})
	b := await(t, start(t, s, Input{Goal: "test"}))
	if b.Run.State != Completed || dispatch.Load() != 1 || len(b.Run.Operations) != 1 || b.Run.AdmissionRejections != 1 {
		t.Fatalf("bad replan %+v", b.Run)
	}
	for _, m := range b.Run.Messages {
		for _, call := range m.ToolCalls {
			if call.ID != "accepted" {
				t.Fatal("silently retained rejected call", call)
			}
		}
	}
}

func TestV07AdmissionCompleteNextRequestAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound int
		want  string
	}{{"missing", 0, "decision_result_bound_missing"}, {"large", 10000, "decision_next_context"}} {
		t.Run(tc.name, func(t *testing.T) {
			var dispatch atomic.Int32
			cfg := EngineConfig{Models: map[string]Model{"main": ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return v07Response(v07Call("one")), nil
			})}, Tools: []Tool{v07Tool(tc.bound, &dispatch)}, EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": {ContextWindowTokens: 5000, MaxOutputTokens: 256, ProtocolFingerprint: "test"}}}}
			_, s := newTestEngine(t, cfg, AgentDefinition{Instructions: strings.Repeat("fixed", 100), Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 1, RequireResultBounds: true, CheckNextRequest: true}})
			b := await(t, start(t, s, Input{Goal: "test"}))
			if b.Run.State != Suspended || dispatch.Load() != 0 {
				t.Fatalf("unsafe %+v", b.Run)
			}
			// Detailed rejection stays on the request, while boundary distinguishes the
			// finite replan limit from the rejected candidate's resource cause.
			if b.Run.AdmissionRejections != 1 {
				t.Fatal(b.Run)
			}
		})
	}
}

func TestV07ContentFailureAndMeteringAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		meter       MeteringStatus
		unknown     bool
		wantUnknown bool
	}{{"legacy", "", false, true}, {"trusted_length", MeteringSettled, false, false}, {"contradictory", MeteringSettled, true, true}, {"partial", MeteringPartial, false, true}, {"unknown", MeteringUnknown, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var dispatch atomic.Int32
			model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return ModelResponse{Text: "truncated", Complete: false, Calls: []ToolCall{v07Call("never")}, Metering: tc.meter, Usage: Usage{InputTokens: 10, OutputTokens: 20, Unknown: tc.unknown}, RawUsage: json.RawMessage(`{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}`)}, errors.New("length")
			})
			e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{v07Tool(1000, &dispatch)}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}})
			b := await(t, start(t, s, Input{Goal: "test", Budget: Budget{Tokens: 100000}}))
			if b.Run.State != Failed || dispatch.Load() != 0 || b.Run.Counters.Usage.Unknown != tc.wantUnknown {
				t.Fatalf("content became executable or wrong accounting %+v", b.Run)
			}
			st, _ := e.cfg.Store.Load(context.Background())
			a := st.BudgetAccounts[b.Run.ID]
			if a.UnknownExposure != tc.wantUnknown {
				t.Fatal("wrong exposure", a)
			}
		})
	}
}

func TestV07RawUsageCloneAndInvalidMetering(t *testing.T) {
	r := ModelResponse{RawUsage: json.RawMessage(`{"x":1}`)}
	copy := cloneModelResponse(r)
	copy.RawUsage[2] = 'y'
	if string(r.RawUsage) != `{"x":1}` {
		t.Fatal("aliased usage")
	}
	for _, r := range []ModelResponse{{RawUsage: json.RawMessage(`{`), Metering: MeteringSettled}, {Metering: "invented"}, {Usage: Usage{InputTokens: 1<<63 - 1, OutputTokens: 1}}} {
		if validateModelResponse(&r) == nil || !r.Usage.Unknown {
			t.Fatal("invalid accounting accepted", r)
		}
	}
}

func TestV07StopDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		reason        StopReason
		message, code string
	}{{ReasonBudget, "budget has overrun or unknown exposure", "usage_unknown_exposure"}, {ReasonBudget, "token reservation unavailable", "token_budget_unavailable"}, {ReasonContext, "summary request limit reached (cycle/run)", "summary_request_limit"}, {ReasonContext, "protected context too large", "protected_context_capacity"}} {
		if d := basicStopDiagnostic(tc.reason, tc.message); d.Code != tc.code {
			t.Fatal(d)
		}
	}
}

// A model that emits schema-invalid arguments gets the batch rejected with a
// precise message, no effect, and may correct itself within MaxReplans; the
// run must not die at prepare time with a kernel schema fault.
func TestV07AdmissionFeedsBackSchemaInvalidArguments(t *testing.T) {
	var sent, dispatch atomic.Int32
	schema := json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string","minLength":1}},"required":["cmd"],"additionalProperties":false}`)
	tool := ToolFunc{Spec: ToolDefinition{Name: "bounded", Version: "1", Effect: NonIdempotent, Schema: schema, MaxResultBytes: 1000}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		dispatch.Add(1)
		return ToolResult{Text: "observed"}, nil
	}}
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch sent.Add(1) {
		case 1:
			return v07Response(ToolCall{ID: "bad", Name: "bounded", Arguments: json.RawMessage(`{"cmd":123,"extra":true}`)}), nil
		case 2:
			if !strings.Contains(r.Instructions, "arguments violate the tool schema") || !strings.Contains(r.Instructions, "no calls executed") {
				t.Error("missing schema rejection feedback")
			}
			return v07Response(ToolCall{ID: "good", Name: "bounded", Arguments: json.RawMessage(`{"cmd":"ls"}`)}), nil
		}
		return ModelResponse{Complete: true, Text: "done", Usage: Usage{InputTokens: 10, OutputTokens: 2}}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 4, MaxReplans: 2}})
	b := await(t, start(t, s, Input{Goal: "test", Budget: Budget{Tokens: 100000}}))
	if b.Run.State != Completed || dispatch.Load() != 1 {
		t.Fatalf("schema slip should be corrected, not fatal: state=%s reason=%s dispatch=%d", b.Run.State, b.Run.Reason, dispatch.Load())
	}
	qs, err := e.Requests(context.Background(), b.Run.ID, testScope)
	if err != nil {
		t.Fatal(err)
	}
	var rejected int
	for _, q := range qs {
		if q.DecisionRejection.Code == "decision_arguments_invalid" {
			rejected++
		}
	}
	if rejected != 1 {
		t.Fatalf("expected one recorded schema rejection, got %d", rejected)
	}
	// Exhausting MaxReplans on persistent invalid arguments suspends cleanly.
	sent.Store(0)
	var dispatch2 atomic.Int32
	stubborn := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return v07Response(ToolCall{ID: "bad", Name: "bounded", Arguments: json.RawMessage(`{"nope":1}`)}), nil
	})
	_, s2 := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": stubborn}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 4, MaxReplans: 1}})
	b2 := await(t, start(t, s2, Input{Goal: "test", Budget: Budget{Tokens: 100000}}))
	if b2.Run.State != Suspended || b2.Run.Reason != ReasonContext || dispatch2.Load() != 0 || b2.Run.Counters.ModelRequests != 2 {
		t.Fatalf("persistent schema slips: state=%s reason=%s requests=%d", b2.Run.State, b2.Run.Reason, b2.Run.Counters.ModelRequests)
	}
}

func TestV07SchemaViolationFeedbackIsPrecise(t *testing.T) {
	var sent atomic.Int32
	schema := json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"},"timeout":{"type":"integer","minimum":1}},"required":["cmd"],"additionalProperties":false}`)
	tool := ToolFunc{Spec: ToolDefinition{Name: "bounded", Version: "1", Effect: NonIdempotent, Schema: schema, MaxResultBytes: 1000}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Text: "observed"}, nil
	}}
	var feedback string
	model := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if sent.Add(1) == 1 {
			return v07Response(ToolCall{ID: "bad", Name: "bounded", Arguments: json.RawMessage(`{"cmd":"ls","timeout":2.5,"zzz":1}`)}), nil
		}
		feedback = r.Instructions
		return ModelResponse{Complete: true, Text: "done", Usage: Usage{InputTokens: 10, OutputTokens: 2}}, nil
	})
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{"bounded", "1"}}, DecisionAdmission: DecisionAdmissionPolicy{MaxCalls: 4, MaxReplans: 2}})
	await(t, start(t, s, Input{Goal: "test", Budget: Budget{Tokens: 100000}}))
	for _, want := range []string{"'/timeout'", "want integer", "additional properties 'zzz' not allowed"} {
		if !strings.Contains(feedback, want) {
			t.Fatalf("feedback lacks %q: %q", want, feedback)
		}
	}
	if strings.Contains(feedback, "agent-runtime.invalid") {
		t.Fatalf("feedback leaks the opaque schema url: %q", feedback)
	}
}
