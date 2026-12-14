package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func v08Verify(result func() ToolResult) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: "verify", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"script":{"type":"string"}},"required":["script"],"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) { return result(), nil }}
}

func v08RecoveryEngine(t *testing.T, model Model, tool Tool, authorizer Authorizer, mutate func(*AgentDefinition)) (*Engine, *Session, *MemoryStore) {
	t.Helper()
	store := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": model}, Tools: []Tool{tool}, Authorizer: authorizer})
	if err != nil {
		t.Fatal(err)
	}
	def := AgentDefinition{ID: "agent", Version: "1", Model: "main", Tools: []ToolRef{{"verify", "1"}}}
	if mutate != nil {
		mutate(&def)
	}
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "session", Scope: testScope, AgentID: def.ID, AgentVersion: def.Version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return e, s, store
}

// A known business failure on an opted-in tool is observed as FailedKnown and
// the run continues: four recoverable failures, then the model finishes.
func TestRecoverableFailureContinues(t *testing.T) {
	var calls int
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		calls++
		if calls <= 4 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
		}
		seen := false
		for _, m := range req.Messages {
			if strings.Contains(m.Text, "verify_failed") {
				seen = true
			}
		}
		if !seen {
			return ModelResponse{}, errors.New("model never saw the failure text")
		}
		return ModelResponse{Text: "completed after 4 recoverable failures", Complete: true}, nil
	})
	tool := v08Verify(func() ToolResult {
		return ToolResult{JSON: json.RawMessage(`{"exit_code":1}`), Error: &RuntimeError{Code: "verify_failed", Message: "known negative result"}}
	})
	_, s, store := v08RecoveryEngine(t, model, tool, AuthorizerFunc(allowAll), func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if calls != 5 {
		t.Fatalf("model calls=%d", calls)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Operations) != 4 {
		t.Fatalf("operations=%d", len(st.Operations))
	}
	for id, op := range st.Operations {
		if op.State != FailedKnown || !op.Observed {
			t.Fatalf("op %s state=%s observed=%v", id, op.State, op.Observed)
		}
	}
}

// Without the opt-in the default fail-fast behavior is unchanged.
func TestUnlistedFailureStillFailsRun(t *testing.T) {
	var calls int
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		calls++
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
	})
	tool := v08Verify(func() ToolResult {
		return ToolResult{JSON: json.RawMessage(`{"exit_code":1}`), Error: &RuntimeError{Code: "verify_failed", Message: "known negative result"}}
	})
	_, s, store := v08RecoveryEngine(t, model, tool, AuthorizerFunc(allowAll), nil)
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Failed || b.Run.Reason != ReasonTool {
		t.Fatalf("run=%s/%s", b.Run.State, b.Run.Reason)
	}
	if calls != 1 {
		t.Fatalf("model calls=%d", calls)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range st.Operations {
		if op.State != FailedKnown {
			t.Fatalf("op=%s", op.State)
		}
	}
}

// Unknown side effects keep their reconciliation semantics even for opted-in
// tools: the run suspends for lookup/reconcile instead of continuing.
func TestUnknownStillSuspendsForReconcile(t *testing.T) {
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
	})
	tool := v08Verify(func() ToolResult {
		return ToolResult{Error: &RuntimeError{Code: "verify_failed", Message: "uncertain result"}, Unknown: true}
	})
	_, s, _ := v08RecoveryEngine(t, model, tool, AuthorizerFunc(allowAll), func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonReconcile {
		t.Fatalf("run=%s/%s", b.Run.State, b.Run.Reason)
	}
}

// Authorization denials are Denied, not FailedKnown, and stay fatal.
func TestDeniedStillFailsWithRecoveryConfigured(t *testing.T) {
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
	})
	tool := v08Verify(func() ToolResult { return ToolResult{Text: "ok"} })
	_, s, _ := v08RecoveryEngine(t, model, tool, AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: Deny, Basis: "test deny"}, nil
	}), func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Failed || b.Run.Reason != ReasonDenied {
		t.Fatalf("run=%s/%s", b.Run.State, b.Run.Reason)
	}
}

// Tool panics are infrastructure faults, not business negatives: they remain
// fatal even for opted-in tools.
func TestPanicNotRecoverable(t *testing.T) {
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "verify", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"script":{"type":"string"}},"required":["script"]}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) { panic("defective tool") }}
	_, s, _ := v08RecoveryEngine(t, model, tool, AuthorizerFunc(allowAll), func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 16, ToolOperations: 16, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Failed {
		t.Fatalf("run=%s/%s", b.Run.State, b.Run.Reason)
	}
}

func TestRecoverableFailureDefinitionValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refs    []ToolRef
		wantErr string
	}{
		{"undeclared_tool", []ToolRef{{"nope", "1"}}, "not declared"},
		{"empty_name", []ToolRef{{"", "1"}}, "requires name"},
		{"duplicate", []ToolRef{{"verify", "1"}, {"verify", "1"}}, "duplicate"},
		{"valid", []ToolRef{{"verify", "1"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := v08Verify(func() ToolResult { return ToolResult{Text: "ok"} })
			e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": finalModel("done")}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(allowAll)})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close(context.Background())
			def := AgentDefinition{ID: "a", Version: "1", Model: "main", Tools: []ToolRef{{"verify", "1"}},
				AgentDefinitionV02: AgentDefinitionV02{RecoverableFailures: tc.refs}}
			err = e.Register(def)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestRecoverableFailureGuards(t *testing.T) {
	d := AgentDefinition{Tools: []ToolRef{{"verify", "1"}}, AgentDefinitionV02: AgentDefinitionV02{RecoverableFailures: []ToolRef{{"verify", "1"}}}}
	op := Operation{ID: "op", RunID: "run", Tool: ToolRef{"verify", "1"}, OperationV02: OperationV02{Kind: ExternalOperation, BusinessFailure: true}}
	if !recoverableFailure(d, op) {
		t.Fatal("listed business failure should recover")
	}
	purpose := op
	purpose.Purpose = "verification"
	if recoverableFailure(d, purpose) {
		t.Fatal("verification purpose must not recover")
	}
	control := op
	control.Kind = RuntimeControl
	if recoverableFailure(d, control) {
		t.Fatal("runtime control must not recover")
	}
	// Kernel-classified failures never carry the persisted business flag:
	// protocol faults, final authorization denials, panics and reconciled
	// lookups all reach consume with BusinessFailure=false.
	for _, name := range []string{"protocol", "denied", "tool_panic", "execution"} {
		kernel := op
		kernel.BusinessFailure = false
		kernel.Result.Error = &RuntimeError{Code: name}
		if recoverableFailure(d, kernel) {
			t.Fatalf("kernel failure %q must not recover", name)
		}
	}
	unlisted := op
	unlisted.Tool = ToolRef{"other", "1"}
	if recoverableFailure(d, unlisted) {
		t.Fatal("unlisted tool must not recover")
	}
}

// A kernel protocol fault (e.g. invalid tool-result JSON) must fail the run
// even when the tool is on the recoverable list: the error was classified by
// the kernel, not reported by the tool as a business negative.
func TestProtocolFaultDoesNotRecover(t *testing.T) {
	var calls int
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		calls++
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "verify", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"script":{"type":"string"}},"required":["script"],"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			return ToolResult{JSON: json.RawMessage(`{broken`)}, nil
		}}
	_, s, store := v08RecoveryEngine(t, model, tool, AuthorizerFunc(allowAll), func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Failed || calls != 1 {
		t.Fatalf("protocol fault was recovered: run=%s calls=%d", b.Run.State, calls)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range st.Operations {
		if op.BusinessFailure {
			t.Fatal("protocol fault must not be classified as a business failure")
		}
	}
}

// A denial at the final pre-execute authorization re-check must stop the run
// even when the tool is on the recoverable list. The tool never executes.
func TestFinalAuthorizationDenialDoesNotRecover(t *testing.T) {
	var modelCalls, authCalls, toolCalls int
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		modelCalls++
		if modelCalls == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "check", Name: "verify", Arguments: json.RawMessage(`{"script":"probe"}`)}}}, nil
		}
		return ModelResponse{Text: "completed after revoked permission", Complete: true}, nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "verify", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"script":{"type":"string"}},"required":["script"],"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			toolCalls++
			return ToolResult{Text: "must not execute"}, nil
		}}
	authCalls = 0
	authorizer := AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		authCalls++
		decision := Allow
		if authCalls >= 3 {
			decision = Deny
		}
		return AuthorizationDecision{Decision: decision}, nil
	})
	_, s, store := v08RecoveryEngine(t, model, tool, authorizer, func(d *AgentDefinition) {
		d.RecoverableFailures = []ToolRef{{"verify", "1"}}
	})
	h := start(t, s, Input{ID: "in", Goal: "probe", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if toolCalls != 0 {
		t.Fatal("revoked tool executed")
	}
	if b.Run.State != Failed || modelCalls != 1 {
		t.Fatalf("final authorization denial was recovered: run=%s model_calls=%d", b.Run.State, modelCalls)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range st.Operations {
		if op.BusinessFailure {
			t.Fatal("authorization denial must not be classified as a business failure")
		}
		if op.State == FailedKnown && (op.Result.Error == nil || op.Result.Error.Code != "denied") {
			t.Fatalf("denial should persist as FailedKnown with denied code: %v", op.Result.Error)
		}
	}
}
