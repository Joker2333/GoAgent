package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type gatewayTestClock struct{ now time.Time }

func (c *gatewayTestClock) Now() time.Time { return c.now }

type gatewayTestIDs struct{ n int }

func (s *gatewayTestIDs) NewID() string {
	s.n++
	return fmt.Sprintf("gateway-op-%d", s.n)
}

type gatewayTestTool struct {
	spec    ToolDefinition
	execute func(context.Context, ToolExecution) (ToolResult, error)
}

func (t *gatewayTestTool) Definition() ToolDefinition { return t.spec }
func (t *gatewayTestTool) Execute(ctx context.Context, x ToolExecution) (ToolResult, error) {
	if t.execute == nil {
		return ToolResult{Text: "ok"}, nil
	}
	return t.execute(ctx, x)
}

type gatewayTestQueryable struct {
	*gatewayTestTool
	lookup func(context.Context, ToolExecution) (ToolResult, bool, error)
}

func (t *gatewayTestQueryable) Lookup(ctx context.Context, x ToolExecution) (ToolResult, bool, error) {
	return t.lookup(ctx, x)
}

func gatewayTestAllow(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
	return AuthorizationDecision{Decision: Allow}, nil
}

func gatewayTestFixture(t *testing.T, spec ToolDefinition, auth Authorizer) (*ToolGateway, Run, *gatewayTestTool, *gatewayTestClock) {
	t.Helper()
	if spec.Name == "" {
		spec.Name = "business"
	}
	if spec.Version == "" {
		spec.Version = "v1"
	}
	if spec.Schema == nil {
		spec.Schema = json.RawMessage(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`)
	}
	if spec.Effect == "" {
		spec.Effect = ReadOnly
	}
	tool := &gatewayTestTool{spec: spec}
	clock := &gatewayTestClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	g, err := newToolGateway([]Tool{tool}, auth, clock, &gatewayTestIDs{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	run := Run{ID: "run-1", SegmentID: "segment-1", Scope: Scope{Namespace: "tenant", Subject: "alice"}, Definition: AgentDefinition{Tools: []ToolRef{{Name: spec.Name, Version: spec.Version}}}}
	return g, run, tool, clock
}

func gatewayTestPrepare(t *testing.T, g *ToolGateway, run Run, args string) Operation {
	t.Helper()
	op, err := g.prepare(context.Background(), run, ToolCall{ID: "provider-call", Name: run.Definition.Tools[0].Name, Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func gatewayTestApproval(op Operation) *Approval {
	return &Approval{RequestID: "approval-request", Subject: op.Scope.Subject, Scope: op.Scope, Tool: op.Tool, Digest: op.Digest, OperationID: op.ID, ExpiresAt: op.CreatedAt.Add(time.Hour), Basis: "host approved"}
}

func TestGatewayFullSchemaValidation(t *testing.T) {
	schema := json.RawMessage(`{
		"$schema":"https://json-schema.org/draft/2020-12/schema",
		"type":"object",
		"$defs":{"amount":{"type":"integer","minimum":1,"maximum":10}},
		"properties":{
			"amount":{"$ref":"#/$defs/amount"},
			"code":{"type":"string","pattern":"^[A-Z]+$","minLength":2,"maxLength":4},
			"kind":{"enum":["a","b"]},
			"items":{"type":"array","items":{"type":"integer"},"minItems":1,"maxItems":2,"uniqueItems":true}
		},
		"required":["amount","code","kind","items"],"additionalProperties":false
	}`)
	g, run, _, _ := gatewayTestFixture(t, ToolDefinition{Schema: schema}, AuthorizerFunc(gatewayTestAllow))
	valid := `{"amount":3,"code":"AB","kind":"a","items":[1,2]}`
	if _, err := g.prepare(context.Background(), run, ToolCall{Name: "business", Arguments: json.RawMessage(valid)}); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	for name, args := range map[string]string{
		"additionalProperties": `{"amount":3,"code":"AB","kind":"a","items":[1],"extra":1}`,
		"type":                 `{"amount":"3","code":"AB","kind":"a","items":[1]}`,
		"ref minimum":          `{"amount":0,"code":"AB","kind":"a","items":[1]}`,
		"ref maximum":          `{"amount":11,"code":"AB","kind":"a","items":[1]}`,
		"integer":              `{"amount":1.5,"code":"AB","kind":"a","items":[1]}`,
		"required":             `{"amount":3,"kind":"a","items":[1]}`,
		"pattern":              `{"amount":3,"code":"ab","kind":"a","items":[1]}`,
		"minLength":            `{"amount":3,"code":"A","kind":"a","items":[1]}`,
		"maxLength":            `{"amount":3,"code":"ABCDE","kind":"a","items":[1]}`,
		"enum":                 `{"amount":3,"code":"AB","kind":"c","items":[1]}`,
		"array item type":      `{"amount":3,"code":"AB","kind":"a","items":["1"]}`,
		"uniqueItems":          `{"amount":3,"code":"AB","kind":"a","items":[1,1]}`,
		"minItems":             `{"amount":3,"code":"AB","kind":"a","items":[]}`,
		"maxItems":             `{"amount":3,"code":"AB","kind":"a","items":[1,2,3]}`,
		"trailing JSON":        valid + ` {}`,
		"malformed":            `{"amount":`,
		"null":                 `null`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := g.prepare(context.Background(), run, ToolCall{Name: "business", Arguments: json.RawMessage(args)}); err == nil {
				t.Fatal("invalid arguments accepted")
			}
		})
	}
}

func TestGatewayDraft2020Composition(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","allOf":[{"properties":{"mode":{"const":"write"}},"required":["mode"]}],"properties":{"value":{"type":"number","multipleOf":0.1},"list":{"type":"array","prefixItems":[{"const":"first"}],"items":false}},"dependentRequired":{"value":["list"]},"if":{"required":["value"]},"then":{"properties":{"value":{"exclusiveMinimum":0}}},"unevaluatedProperties":false}`)
	g, run, _, _ := gatewayTestFixture(t, ToolDefinition{Schema: schema}, AuthorizerFunc(gatewayTestAllow))
	for _, args := range []string{`{"mode":"write","value":0.3,"list":["first"]}`, `{"mode":"write"}`} {
		gatewayTestPrepare(t, g, run, args)
	}
	for _, args := range []string{`{"mode":"read"}`, `{"mode":"write","extra":1}`, `{"mode":"write","value":0.3}`, `{"mode":"write","value":0,"list":["first"]}`, `{"mode":"write","value":0.35,"list":["first"]}`, `{"mode":"write","list":["first",2]}`} {
		if _, err := g.prepare(context.Background(), run, ToolCall{Name: "business", Arguments: json.RawMessage(args)}); err == nil {
			t.Fatalf("composition constraint ignored: %s", args)
		}
	}
}

func TestGatewayRejectsBadRegistrationsAndDialects(t *testing.T) {
	for name, schema := range map[string]string{
		"boolean root":        `true`,
		"array root":          `[]`,
		"null root":           `null`,
		"bad keyword type":    `{"type":"object","required":"value"}`,
		"unknown dialect":     `{"$schema":"https://example.com/custom-draft","type":"object"}`,
		"older dialect":       `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`,
		"nested dialect":      `{"$defs":{"x":{"$schema":"https://json-schema.org/draft/2019-09/schema"}},"$ref":"#/$defs/x"}`,
		"malformed dialect":   `{"$schema":42}`,
		"unresolved ref":      `{"$ref":"#/$defs/missing"}`,
		"external file ref":   `{"$ref":"file:///etc/passwd"}`,
		"external remote ref": `{"$ref":"https://example.com/input.json"}`,
		"invalid JSON":        `{`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newToolGateway([]Tool{&gatewayTestTool{spec: ToolDefinition{Name: "x", Version: "1", Schema: json.RawMessage(schema), Effect: ReadOnly}}}, nil, nil, nil, 0)
			if err == nil {
				t.Fatal("invalid schema accepted")
			}
		})
	}
	for _, spec := range []ToolDefinition{
		{Version: "1", Schema: json.RawMessage(`{}`), Effect: ReadOnly},
		{Name: "x", Schema: json.RawMessage(`{}`), Effect: ReadOnly},
		{Name: "x", Version: "1", Schema: json.RawMessage(`{}`)},
		{Name: "x", Version: "1", Schema: json.RawMessage(`{}`), Effect: Effect("untrusted")},
		{Name: "x", Version: "1", Schema: json.RawMessage(`{}`), Effect: Idempotent, IdempotencyWindow: -1},
	} {
		if _, err := newToolGateway([]Tool{&gatewayTestTool{spec: spec}}, nil, nil, nil, 0); err == nil {
			t.Fatalf("bad tool registration accepted: %+v", spec)
		}
	}
	var nilTool *gatewayTestTool
	if _, err := newToolGateway([]Tool{nilTool}, nil, nil, nil, 0); err == nil {
		t.Fatal("typed nil tool accepted")
	}
	tool := &gatewayTestTool{spec: ToolDefinition{Name: "x", Version: "1", Schema: json.RawMessage(`{}`), Effect: ReadOnly}}
	if _, err := newToolGateway([]Tool{tool, tool}, nil, nil, nil, 0); err == nil {
		t.Fatal("duplicate tool registration accepted")
	}
	// A data object's $schema is not a declaration of the enclosing dialect.
	tool.spec.Schema = json.RawMessage(`{"type":"object","const":{"$schema":"ordinary user data"}}`)
	if _, err := newToolGateway([]Tool{tool}, nil, nil, nil, 0); err != nil {
		t.Fatalf("data keyword mistaken for schema location: %v", err)
	}
}

func TestGatewayNormalizationCanonicalizationAndFrozenRegistration(t *testing.T) {
	var normalized json.RawMessage
	var seen AuthorizationRequest
	g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{
		Schema: json.RawMessage(`{"type":"object","properties":{"a":{"const":9007199254740993},"z":{"const":2}},"required":["a","z"],"additionalProperties":false}`),
		Normalize: func(args json.RawMessage) (json.RawMessage, error) {
			args[0] = ' ' // cannot change the caller's buffer
			normalized = json.RawMessage(` { "z": 2, "a": 9007199254740993 } `)
			return normalized, nil
		},
	}, AuthorizerFunc(func(_ context.Context, req AuthorizationRequest) (AuthorizationDecision, error) {
		seen = req
		return AuthorizationDecision{Decision: Allow}, nil
	}))
	tool.spec.Name, tool.spec.Version, tool.spec.Effect = "changed", "v2", NonIdempotent
	for i := range tool.spec.Schema {
		tool.spec.Schema[i] = ' '
	}
	tool.spec.Normalize = func(json.RawMessage) (json.RawMessage, error) { return nil, errors.New("changed normalizer") }
	input := json.RawMessage(`{"anything":true}`)
	op, err := g.prepare(context.Background(), run, ToolCall{ID: "provider", Name: "business", Arguments: input})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":9007199254740993,"z":2}`
	if string(input) != `{"anything":true}` || string(op.Arguments) != want || string(seen.Arguments) != want || op.Tool.Version != "v1" || op.Effect != ReadOnly {
		t.Fatalf("arguments or identity were not frozen: %+v", op)
	}
	hash := sha256.Sum256([]byte(want))
	if op.Digest != hex.EncodeToString(hash[:]) || op.Digest != seen.Digest {
		t.Fatal("digest does not cover the final canonical arguments")
	}
	normalized[0] = '!'
	seen.Arguments[0] = '!'
	if string(op.Arguments) != want {
		t.Fatal("normalizer/authorizer retained a mutable alias")
	}
	schemas, err := g.schemas(run.Definition)
	if err != nil {
		t.Fatal(err)
	}
	schemas[0].Schema[0] = '!'
	more, _ := g.schemas(run.Definition)
	if !json.Valid(more[0].Schema) {
		t.Fatal("schema discovery exposed registration storage")
	}
}

func TestGatewayNormalizationFailures(t *testing.T) {
	for _, normalize := range []func(json.RawMessage) (json.RawMessage, error){
		func(json.RawMessage) (json.RawMessage, error) { return nil, errors.New("no defaults") },
		func(json.RawMessage) (json.RawMessage, error) { panic("bad trusted normalizer") },
		func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"value":"wrong type"}`), nil },
	} {
		g, run, _, _ := gatewayTestFixture(t, ToolDefinition{Normalize: normalize}, AuthorizerFunc(gatewayTestAllow))
		if _, err := g.prepare(context.Background(), run, ToolCall{Name: "business", Arguments: json.RawMessage(`{"value":1}`)}); err == nil {
			t.Fatal("normalization failure ignored")
		}
	}
}

func TestGatewayAuthorizationFailClosed(t *testing.T) {
	for name, auth := range map[string]Authorizer{
		"missing": nil,
		"deny": AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
			return AuthorizationDecision{Decision: Deny}, nil
		}),
		"error despite allow": AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
			return AuthorizationDecision{Decision: Allow}, errors.New("policy service unavailable")
		}),
		"invalid decision": AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
			return AuthorizationDecision{Decision: "something"}, nil
		}),
		"panic": AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
			panic("policy failure")
		}),
	} {
		t.Run(name, func(t *testing.T) {
			g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{}, auth)
			called := false
			tool.execute = func(context.Context, ToolExecution) (ToolResult, error) { called = true; return ToolResult{}, nil }
			op := gatewayTestPrepare(t, g, run, `{"value":1}`)
			if op.State != Denied || op.Result.Error == nil || op.Authorization.Decision != Deny {
				t.Fatalf("authorization failure did not yield a denied observation: %+v", op)
			}
			if _, err := g.execute(context.Background(), run, op); err == nil || called {
				t.Fatal("denied operation reached tool execution")
			}
		})
	}
}

func TestGatewayFrozenApprovalCurrentPolicyAndIntegrity(t *testing.T) {
	decision := RequireApproval
	g, run, tool, clock := gatewayTestFixture(t, ToolDefinition{Effect: NonIdempotent}, AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: decision, Basis: "sensitive write"}, nil
	}))
	called := 0
	tool.execute = func(context.Context, ToolExecution) (ToolResult, error) { called++; return ToolResult{}, nil }
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	if op.State != Prepared || op.Approval != nil {
		t.Fatalf("approval request should be created later by the Engine: %+v", op)
	}
	decision = Allow
	if err := g.check(context.Background(), run, op); err == nil {
		t.Fatal("current allow bypassed approval required at preparation")
	}
	op.Approval = gatewayTestApproval(op)
	run.Pending = &PendingRequest{ID: op.Approval.RequestID, Kind: ReasonApproval, OperationID: op.ID, ExpiresAt: op.Approval.ExpiresAt}
	if err := g.check(context.Background(), run, op); err != nil {
		t.Fatalf("valid bound approval rejected: %v", err)
	}
	for name, mutate := range map[string]func(*Operation){
		"arguments":        func(o *Operation) { o.Arguments = json.RawMessage(`{"value":2}`) },
		"digest":           func(o *Operation) { o.Digest = "changed" },
		"schema digest":    func(o *Operation) { o.SchemaDigest = "changed" },
		"version":          func(o *Operation) { o.Tool.Version = "v2" },
		"scope":            func(o *Operation) { o.Scope.Namespace = "other" },
		"run":              func(o *Operation) { o.RunID = "other" },
		"effect":           func(o *Operation) { o.Effect = ReadOnly },
		"key":              func(o *Operation) { o.IdempotencyKey = "different" },
		"approval subject": func(o *Operation) { o.Approval.Subject = "bob" },
		"approval scope":   func(o *Operation) { o.Approval.Scope.Namespace = "other" },
		"approval tool":    func(o *Operation) { o.Approval.Tool.Version = "v2" },
		"approval digest":  func(o *Operation) { o.Approval.Digest = "changed" },
		"approval op":      func(o *Operation) { o.Approval.OperationID = "other" },
		"approval request": func(o *Operation) { o.Approval.RequestID = "different" },
		"empty request":    func(o *Operation) { o.Approval.RequestID = "" },
		"approval lifetime": func(o *Operation) {
			o.Approval.ExpiresAt = o.CreatedAt.Add(2 * time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			copy := gatewayOperationCopy(op)
			mutate(&copy)
			if _, err := g.execute(context.Background(), run, copy); err == nil {
				t.Fatal("tampered operation reached execution")
			}
		})
	}
	if called != 0 {
		t.Fatal("integrity failures invoked tool")
	}
	decision = Deny
	if _, err := g.execute(context.Background(), run, op); err == nil || called != 0 {
		t.Fatal("old approval overrode a current deny")
	}
	decision = Allow
	clock.now = op.Approval.ExpiresAt
	if err := g.check(context.Background(), run, op); !errors.Is(err, ErrSignalExpired) {
		t.Fatalf("approval did not expire at its exact boundary: %v", err)
	}
}

func TestGatewayApprovalRequiredByCurrentPolicy(t *testing.T) {
	decision := Allow
	g, run, _, _ := gatewayTestFixture(t, ToolDefinition{}, AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: decision}, nil
	}))
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	decision = RequireApproval
	if err := g.check(context.Background(), run, op); err == nil {
		t.Fatal("new approval requirement ignored")
	}
	op.Approval = gatewayTestApproval(op)
	if err := g.check(context.Background(), run, op); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayApprovalRequestLifetimeStartsAtIssuance(t *testing.T) {
	g, run, _, clock := gatewayTestFixture(t, ToolDefinition{}, AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
		return AuthorizationDecision{Decision: RequireApproval}, nil
	}))
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	// The controller commits Prepared before issuing the pending request.
	clock.now = clock.now.Add(time.Minute)
	op.Approval = gatewayTestApproval(op)
	op.Approval.ExpiresAt = clock.now.Add(time.Hour)
	run.Pending = &PendingRequest{ID: op.Approval.RequestID, Kind: ReasonApproval, OperationID: op.ID, ExpiresAt: op.Approval.ExpiresAt}
	if err := g.check(context.Background(), run, op); err != nil {
		t.Fatalf("approval TTL incorrectly started at operation preparation: %v", err)
	}
	// Engine.Signal authenticates and consumes the exact request before resume.
	run.Pending = nil
	run.SegmentID = "resumed-segment"
	if err := g.check(context.Background(), run, op); err != nil {
		t.Fatalf("approved operation could not continue in a new execution segment: %v", err)
	}
}

func TestGatewayDiscoveryAndWrapperCannotBypassAuthorization(t *testing.T) {
	g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{}, AuthorizerFunc(gatewayTestAllow))
	if _, err := g.schemas(AgentDefinition{Tools: []ToolRef{{Name: "business", Version: "v2"}}}); err == nil {
		t.Fatal("unavailable version was discoverable")
	}
	if _, err := g.schemas(AgentDefinition{Tools: []ToolRef{{Name: "business", Version: "v1"}, {Name: "business", Version: "v1"}}}); err == nil {
		t.Fatal("ambiguous discovery accepted")
	}
	if _, err := g.prepare(context.Background(), run, ToolCall{Name: "deferred.business", Arguments: json.RawMessage(`{"value":1}`)}); err == nil {
		t.Fatal("deferred alias bypassed frozen tool allowlist")
	}
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	run.Definition.Tools = nil
	called := false
	tool.execute = func(context.Context, ToolExecution) (ToolResult, error) { called = true; return ToolResult{}, nil }
	if _, err := g.execute(context.Background(), run, op); err == nil || called {
		t.Fatal("prepared operation bypassed current run tool allowlist")
	}
	// A registered wrapper remains a separate tool and receives its own policy
	// decision. Discovering it never expands capability to another tool name.
	wrapper := &gatewayTestTool{spec: ToolDefinition{Name: "wrapper", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}}
	g, err := newToolGateway([]Tool{wrapper}, AuthorizerFunc(func(_ context.Context, r AuthorizationRequest) (AuthorizationDecision, error) {
		if r.Tool.Name == "business" {
			return AuthorizationDecision{Decision: Allow}, nil
		}
		return AuthorizationDecision{Decision: Deny}, nil
	}), nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	run.Definition.Tools = []ToolRef{{Name: "wrapper", Version: "1"}}
	if _, err := g.schemas(run.Definition); err != nil {
		t.Fatal(err)
	}
	op = gatewayTestPrepare(t, g, run, `{}`)
	if op.State != Denied {
		t.Fatal("wrapper discovery expanded callable permission")
	}
}

func TestGatewayExecutionCopiesArgumentsAndUsesLastAttempt(t *testing.T) {
	g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{}, AuthorizerFunc(gatewayTestAllow))
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	op.Attempts = []string{"attempt-1", "attempt-2"}
	var retained json.RawMessage
	tool.execute = func(_ context.Context, x ToolExecution) (ToolResult, error) {
		if x.AttemptID != "attempt-2" || x.OperationID != op.ID || x.IdempotencyKey != op.IdempotencyKey || x.Scope != run.Scope {
			t.Errorf("wrong dispatch identity: %+v", x)
		}
		retained = x.Arguments
		x.Arguments[0] = '!'
		return ToolResult{JSON: json.RawMessage(`{"answer":1}`)}, nil
	}
	if _, err := g.execute(context.Background(), run, op); err != nil {
		t.Fatal(err)
	}
	retained[1] = '!'
	if string(op.Arguments) != `{"value":1}` {
		t.Fatal("tool execution mutated the prepared/approved arguments")
	}
	if err := g.check(context.Background(), run, op); err != nil {
		t.Fatal(err)
	}
	other := gatewayTestPrepare(t, g, run, `{"value":1}`)
	if op.ID == other.ID || op.IdempotencyKey == other.IdempotencyKey {
		t.Fatal("separate logical actions shared operation identity/idempotency key")
	}
	if gatewayKey(op) == gatewayKey(Operation{ID: op.ID, RunID: op.RunID, Tool: op.Tool, Scope: Scope{Namespace: "different", Subject: run.Scope.Subject}}) {
		t.Fatal("idempotency key is not scope-bound")
	}
}

func TestGatewayExecutionFailureClassification(t *testing.T) {
	for _, effect := range []Effect{ReadOnly, Idempotent, NonIdempotent} {
		for _, mode := range []string{"panic", "error", "known", "unknown", "timeout", "known timeout", "cancel error"} {
			t.Run(string(effect)+"/"+mode, func(t *testing.T) {
				g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{Effect: effect}, AuthorizerFunc(gatewayTestAllow))
				op := gatewayTestPrepare(t, g, run, `{"value":1}`)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				tool.execute = func(context.Context, ToolExecution) (ToolResult, error) {
					switch mode {
					case "panic":
						panic("adapter crashed")
					case "known":
						return ToolResult{Error: &RuntimeError{Code: "rejected", Message: "no effect"}}, errors.New("rejected before dispatch")
					case "unknown":
						return ToolResult{Error: &RuntimeError{Code: "remote", Message: "unknown"}, Unknown: true}, errors.New("transport lost")
					case "timeout":
						return ToolResult{}, context.DeadlineExceeded
					case "known timeout":
						return ToolResult{Error: &RuntimeError{Code: "timeout", Message: "transport timed out"}}, context.DeadlineExceeded
					case "cancel error":
						cancel()
						return ToolResult{}, context.Canceled
					default:
						return ToolResult{}, errors.New("transport lost")
					}
				}
				result, err := g.execute(ctx, run, op)
				if err == nil || result.Error == nil {
					t.Fatalf("missing structured failure: %+v, %v", result, err)
				}
				wantUnknown := mode == "unknown" || (effect != ReadOnly && mode != "known")
				if result.Unknown != wantUnknown {
					t.Fatalf("unknown=%v, want %v: %+v", result.Unknown, wantUnknown, result)
				}
			})
		}
	}
}

func TestGatewayAuthoritativeSuccessSurvivesCancellation(t *testing.T) {
	for _, effect := range []Effect{ReadOnly, Idempotent, NonIdempotent} {
		g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{Effect: effect}, AuthorizerFunc(gatewayTestAllow))
		op := gatewayTestPrepare(t, g, run, `{"value":1}`)
		ctx, cancel := context.WithCancel(context.Background())
		tool.execute = func(context.Context, ToolExecution) (ToolResult, error) {
			cancel()
			return ToolResult{Text: "committed"}, nil
		}
		result, err := g.execute(ctx, run, op)
		cancel()
		if err != nil || result.Error != nil || result.Unknown || result.Text != "committed" {
			t.Fatalf("definitive %s success erased by cancelled context: %+v %v", effect, result, err)
		}
	}
}

func TestGatewayLookupFreshReadOnlyAuthorization(t *testing.T) {
	decision := Allow
	var requests []AuthorizationRequest
	clock := &gatewayTestClock{now: time.Now()}
	tool := &gatewayTestQueryable{gatewayTestTool: &gatewayTestTool{spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}}}
	executions, lookups := 0, 0
	tool.execute = func(context.Context, ToolExecution) (ToolResult, error) { executions++; return ToolResult{}, nil }
	tool.lookup = func(_ context.Context, x ToolExecution) (ToolResult, bool, error) {
		lookups++
		x.Arguments[0] = '!'
		return ToolResult{Text: "committed"}, true, nil
	}
	g, err := newToolGateway([]Tool{tool}, AuthorizerFunc(func(_ context.Context, req AuthorizationRequest) (AuthorizationDecision, error) {
		requests = append(requests, req)
		return AuthorizationDecision{Decision: decision}, nil
	}), clock, &gatewayTestIDs{}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	run := Run{ID: "r", Scope: Scope{Namespace: "tenant", Subject: "alice"}, Definition: AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}}}
	op := gatewayTestPrepare(t, g, run, `{}`)
	result, found, err := g.lookup(context.Background(), run, op)
	if err != nil || !found || result.Text != "committed" || executions != 0 || lookups != 1 {
		t.Fatalf("lookup dispatched a write or failed status query: %+v %v %v", result, found, err)
	}
	if len(requests) != 2 || requests[0].Effect != NonIdempotent || requests[1].Effect != ReadOnly || string(op.Arguments) != `{}` {
		t.Fatalf("status query lacked fresh read-only auth or copied arguments: %+v", requests)
	}
	decision = Deny
	if _, _, err := g.lookup(context.Background(), run, op); err == nil || lookups != 1 {
		t.Fatal("query bypassed current deny")
	}
	decision = RequireApproval
	if _, _, err := g.lookup(context.Background(), run, op); err == nil || lookups != 1 {
		t.Fatal("query bypassed approval policy")
	}
	decision = Allow
	tool.lookup = func(context.Context, ToolExecution) (ToolResult, bool, error) { panic("status adapter panic") }
	if result, found, err := g.lookup(context.Background(), run, op); err == nil || found || result.Unknown || result.Error == nil {
		t.Fatalf("status panic not classified as failed read: %+v %v %v", result, found, err)
	}
}

func TestGatewayLookupWithoutQueryCapability(t *testing.T) {
	g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{Effect: NonIdempotent}, AuthorizerFunc(gatewayTestAllow))
	tool.execute = func(context.Context, ToolExecution) (ToolResult, error) {
		t.Fatal("lookup called Execute")
		return ToolResult{}, nil
	}
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	if _, found, err := g.lookup(context.Background(), run, op); found || err != nil {
		t.Fatalf("non-queryable tool should not be dispatched: %v %v", found, err)
	}
}

func TestGatewayRetryUsesFrozenTrustedWindow(t *testing.T) {
	for _, effect := range []Effect{ReadOnly, Idempotent, NonIdempotent} {
		g, run, tool, clock := gatewayTestFixture(t, ToolDefinition{Effect: effect, IdempotencyWindow: time.Minute}, AuthorizerFunc(gatewayTestAllow))
		op := gatewayTestPrepare(t, g, run, `{"value":1}`)
		tool.spec.Effect, tool.spec.IdempotencyWindow = ReadOnly, 24*time.Hour
		if g.canRetry(op) != (effect != NonIdempotent) {
			t.Fatalf("initial retry classification wrong for %s", effect)
		}
		clock.now = op.CreatedAt.Add(time.Minute)
		if g.canRetry(op) != (effect == ReadOnly) {
			t.Fatalf("retry exceeded frozen idempotency window for %s", effect)
		}
		clock.now = op.CreatedAt.Add(-time.Second)
		if effect == Idempotent && g.canRetry(op) {
			t.Fatal("clock regression extended retry window")
		}
		op.Effect = Effect("forged")
		if g.canRetry(op) {
			t.Fatal("forged operation effect enabled retries")
		}
	}
	g, run, _, _ := gatewayTestFixture(t, ToolDefinition{Effect: Idempotent}, AuthorizerFunc(gatewayTestAllow))
	if g.canRetry(gatewayTestPrepare(t, g, run, `{"value":1}`)) {
		t.Fatal("unspecified idempotency window must not permit retry")
	}
}

func TestGatewayCanceledContextNeverDispatches(t *testing.T) {
	g, run, tool, _ := gatewayTestFixture(t, ToolDefinition{}, AuthorizerFunc(gatewayTestAllow))
	op := gatewayTestPrepare(t, g, run, `{"value":1}`)
	tool.execute = func(context.Context, ToolExecution) (ToolResult, error) {
		t.Fatal("cancelled operation dispatched")
		return ToolResult{}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := g.execute(ctx, run, op)
	if err == nil || result.Unknown || result.Error == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("cancelled pre-dispatch operation misclassified: %+v %v", result, err)
	}
}
