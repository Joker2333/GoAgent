package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ToolGateway is the runtime's only tool dispatch path. It owns immutable
// registration metadata, not the operation ledger: the controller must commit
// Prepared and InFlight before dispatch and persist the returned observation.
// Its dispatch methods are intentionally unavailable outside package agent.
type ToolGateway struct {
	tools       map[ToolRef]gatewayTool
	auth        Authorizer
	clock       Clock
	ids         IDSource
	idMu        sync.Mutex
	approvalTTL time.Duration
	resources   ResourcePolicy
}

type gatewayTool struct {
	tool         Tool
	definition   ToolDefinition
	schema       *jsonschema.Schema
	schemaDigest string
}

type gatewayClock struct{}

func (gatewayClock) Now() time.Time { return time.Now() }

type gatewayIDs struct{}

func (gatewayIDs) NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// Schemas are self-contained: references to embedded resources are supported,
// but registration cannot read arbitrary files or fetch mutable remote schemas.
type gatewaySchemaLoader struct{}

func (gatewaySchemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema resource is not registered: %s", url)
}

func newToolGateway(tools []Tool, auth Authorizer, clock Clock, ids IDSource, approvalTTL time.Duration) (*ToolGateway, error) {
	if gatewayNil(clock) {
		clock = gatewayClock{}
	}
	if gatewayNil(ids) {
		ids = gatewayIDs{}
	}
	if approvalTTL <= 0 {
		approvalTTL = 15 * time.Minute
	}
	g := &ToolGateway{tools: make(map[ToolRef]gatewayTool), auth: auth, clock: clock, ids: ids, approvalTTL: approvalTTL}
	for _, tool := range tools {
		if gatewayNil(tool) {
			return nil, fault("tool_definition", "nil tool registration")
		}
		def := tool.Definition()
		if strings.TrimSpace(def.Name) == "" || strings.TrimSpace(def.Version) == "" {
			return nil, fault("tool_definition", "tool name and version must be nonempty")
		}
		if def.Effect != ReadOnly && def.Effect != Idempotent && def.Effect != NonIdempotent {
			return nil, fault("tool_definition", "tool effect must be explicitly declared")
		}
		if def.IdempotencyWindow < 0 {
			return nil, fault("tool_definition", "negative idempotency window")
		}
		if def.MaxResultBytes < 0 {
			return nil, fault("tool_definition", "negative result bound")
		}
		ref := ToolRef{Name: def.Name, Version: def.Version}
		if _, exists := g.tools[ref]; exists {
			return nil, fault("tool_definition", "duplicate tool name and version")
		}
		doc, canonical, err := gatewayJSON(def.Schema)
		if err != nil {
			return nil, fault("schema", fmt.Sprintf("%s: %v", def.Name, err))
		}
		obj, ok := doc.(map[string]any)
		if !ok {
			return nil, fault("schema", "tool schema must be a JSON object")
		}
		if err := gatewayDialect(obj); err != nil {
			return nil, err
		}
		compiler := jsonschema.NewCompiler()
		compiler.DefaultDraft(jsonschema.Draft2020)
		compiler.UseLoader(gatewaySchemaLoader{})
		// Format is an annotation in the default 2020-12 dialect. Enforcing it
		// here is a deliberate, conservative tool-input validation policy.
		compiler.AssertFormat()
		url := "https://agent-runtime.invalid/tool/" + gatewayDigest(canonical)
		if err := compiler.AddResource(url, doc); err != nil {
			return nil, fault("schema", err.Error())
		}
		schema, err := compiler.Compile(url)
		if err != nil {
			return nil, fault("schema", err.Error())
		}
		def.Schema = canonical
		g.tools[ref] = gatewayTool{tool: tool, definition: def, schema: schema, schemaDigest: gatewayDigest(canonical)}
	}
	return g, nil
}

// gatewayDialect checks dialect declarations only at schema locations, not
// inside data keywords such as const/default/examples. Validation of schema
// structure and every assertion keyword is delegated to the maintained library.
func gatewayDialect(obj map[string]any) error {
	if raw, present := obj["$schema"]; present {
		dialect, ok := raw.(string)
		if !ok || (dialect != "https://json-schema.org/draft/2020-12/schema" && dialect != "http://json-schema.org/draft/2020-12/schema") {
			return fault("schema_dialect", "only JSON Schema draft 2020-12 is supported")
		}
	}
	visit := func(v any) error {
		if child, ok := v.(map[string]any); ok {
			return gatewayDialect(child)
		}
		return nil
	}
	for _, keyword := range []string{"$defs", "properties", "patternProperties", "dependentSchemas"} {
		if children, ok := obj[keyword].(map[string]any); ok {
			for _, child := range children {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
	}
	for _, keyword := range []string{"prefixItems", "allOf", "anyOf", "oneOf"} {
		if children, ok := obj[keyword].([]any); ok {
			for _, child := range children {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
	}
	for _, keyword := range []string{"items", "contains", "not", "if", "then", "else", "additionalProperties", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "contentSchema"} {
		if err := visit(obj[keyword]); err != nil {
			return err
		}
	}
	return nil
}

func (g *ToolGateway) schemas(def AgentDefinition) ([]ToolSchema, error) {
	out := make([]ToolSchema, 0, len(def.Tools))
	seen := make(map[string]bool, len(def.Tools))
	for _, ref := range def.Tools {
		entry, exists := g.tools[ref]
		if !exists {
			return nil, fault("tool_definition", "agent references an unavailable tool version")
		}
		if seen[ref.Name] {
			return nil, fault("tool_definition", "agent tool names must be unambiguous")
		}
		seen[ref.Name] = true
		out = append(out, ToolSchema{Name: ref.Name, Version: ref.Version, Description: entry.definition.Description, Schema: gatewayBytes(entry.definition.Schema)})
	}
	return out, nil
}

func (g *ToolGateway) resolve(def AgentDefinition, name string) (ToolRef, gatewayTool, error) {
	var ref ToolRef
	found := false
	for _, candidate := range def.Tools {
		if candidate.Name == name {
			if found {
				return ToolRef{}, gatewayTool{}, fault("tool_definition", "ambiguous tool name")
			}
			ref, found = candidate, true
		}
	}
	if !found {
		return ToolRef{}, gatewayTool{}, fault("denied", "tool is not allowed by the frozen agent definition")
	}
	entry, exists := g.tools[ref]
	if !exists {
		return ToolRef{}, gatewayTool{}, fault("tool_definition", "required tool version is unavailable")
	}
	return ref, entry, nil
}

// validateArguments checks raw model arguments exactly the way prepare does
// (host normalization, canonical JSON, schema validation) without creating an
// operation. Decision admission uses it to feed an invalid call back to the
// model as a rejected batch instead of letting prepare raise a kernel fault
// that ends the run.
func (g *ToolGateway) validateArguments(def AgentDefinition, call ToolCall) error {
	_, entry, err := g.resolve(def, call.Name)
	if err != nil {
		// Unavailable/forbidden tools keep their existing path (admission's
		// decision_tool_unavailable, or prepare's deny/fail).
		return nil
	}
	args := gatewayBytes(call.Arguments)
	if entry.definition.Normalize != nil {
		if args, err = gatewayNormalize(entry.definition.Normalize, args); err != nil {
			return err
		}
	}
	doc, _, err := gatewayJSON(args)
	if err != nil {
		return err
	}
	if err := entry.schema.Validate(doc); err != nil {
		return fmt.Errorf("%s", describeSchemaViolation(err))
	}
	return nil
}

// describeSchemaViolation flattens a jsonschema validation error into the
// leaf causes only ("at /timeout: type: expected integer, but got number"),
// dropping the root "validation failed with <schema url>" line that carries
// no information a model can act on. Bounded so feedback stays a single line.
func describeSchemaViolation(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return err.Error()
	}
	var leaves []string
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			if line := strings.TrimSpace(e.Error()); line != "" {
				leaves = append(leaves, line)
			}
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	if len(leaves) == 0 {
		return err.Error()
	}
	if len(leaves) > 3 {
		leaves = append(leaves[:3], "…")
	}
	return strings.Join(leaves, "; ")
}

func (g *ToolGateway) prepare(ctx context.Context, run Run, call ToolCall) (Operation, error) {
	return g.preparePurpose(ctx, run, call, "")
}

func (g *ToolGateway) preparePurpose(ctx context.Context, run Run, call ToolCall, purpose string) (Operation, error) {
	ref, entry, err := g.resolve(run.Definition, call.Name)
	if err != nil {
		return Operation{}, err
	}
	args := gatewayBytes(call.Arguments)
	if entry.definition.Normalize != nil {
		args, err = gatewayNormalize(entry.definition.Normalize, args)
		if err != nil {
			return Operation{}, fault("schema", "tool normalization failed: "+err.Error())
		}
	}
	doc, canonical, err := gatewayJSON(args)
	if err != nil {
		return Operation{}, fault("schema", err.Error())
	}
	if err := entry.schema.Validate(doc); err != nil {
		return Operation{}, fault("schema", err.Error())
	}
	g.idMu.Lock()
	id := g.ids.NewID()
	g.idMu.Unlock()
	if id == "" {
		return Operation{}, fault("operation_identity", "ID source returned an empty operation ID")
	}
	now := g.clock.Now()
	op := Operation{ID: OperationID(id), RunID: run.ID, SegmentID: run.SegmentID, CallID: call.ID, Tool: ref, SchemaDigest: entry.schemaDigest, Scope: run.Scope, Effect: entry.definition.Effect, Arguments: canonical, Digest: gatewayDigest(canonical), State: Prepared, CreatedAt: now, UpdatedAt: now}
	op.ResultBoundBytes = entry.definition.MaxResultBytes
	op.OperationV02 = OperationV02{RootRunID: rootID(run), ParentRunID: run.ParentRunID, Agent: AgentRef{run.Definition.ID, run.Definition.Version}, GrantID: run.GrantID, Kind: ExternalOperation, Resources: clone(run.Grant.Resources)}
	if runtimeToolNames[ref.Name] {
		op.Kind = RuntimeControl
	}
	op.Purpose = purpose
	op.IdempotencyKey = gatewayKey(op)
	if err := g.checkGrant(run, op); err != nil {
		return Operation{}, err
	}
	decision, authErr := g.authorize(ctx, op, op.Effect)
	op.Authorization = decision
	if authErr != nil || decision.Decision == Deny {
		op.State = Denied
		op.Authorization.Decision = Deny
		if authErr != nil {
			op.Result.Error = gatewayRuntimeError(authErr, "authorization")
		} else {
			op.Result.Error = fault("denied", "tool authorization denied")
		}
	}
	// Approval requests and all operation persistence belong to the Engine.
	return op, nil
}

func (g *ToolGateway) validate(run Run, op Operation) (gatewayTool, error) {
	entry, exists := g.tools[op.Tool]
	if !exists {
		return gatewayTool{}, fault("tool_definition", "operation tool version is unavailable")
	}
	ref, _, err := g.resolve(run.Definition, op.Tool.Name)
	if err != nil {
		return gatewayTool{}, err
	}
	if ref != op.Tool || op.ID == "" || op.RunID != run.ID || op.Scope != run.Scope {
		return gatewayTool{}, fault("operation_identity", "operation does not belong to this run, scope, or tool version")
	}
	if op.SchemaDigest != entry.schemaDigest || op.Effect != entry.definition.Effect || op.IdempotencyKey != gatewayKey(op) {
		return gatewayTool{}, fault("operation_integrity", "operation registration metadata changed")
	}
	if err := g.checkGrant(run, op); err != nil {
		return gatewayTool{}, err
	}
	if op.State == Denied || (op.Authorization.Decision != Allow && op.Authorization.Decision != RequireApproval) {
		return gatewayTool{}, fault("denied", "operation was not authorized at preparation")
	}
	doc, canonical, err := gatewayJSON(op.Arguments)
	if err != nil {
		return gatewayTool{}, fault("schema", err.Error())
	}
	if !bytes.Equal(canonical, op.Arguments) || gatewayDigest(canonical) != op.Digest {
		return gatewayTool{}, fault("operation_integrity", "final operation arguments or digest changed")
	}
	if err := entry.schema.Validate(doc); err != nil {
		return gatewayTool{}, fault("schema", err.Error())
	}
	return entry, nil
}

func (g *ToolGateway) authorize(ctx context.Context, op Operation, effect Effect) (decision AuthorizationDecision, err error) {
	decision.Decision = Deny
	defer func() {
		if recover() != nil {
			decision = AuthorizationDecision{Decision: Deny}
			err = fault("authorization", "authorizer panicked")
		}
	}()
	if err := ctx.Err(); err != nil {
		return decision, err
	}
	if gatewayNil(g.auth) {
		return decision, nil
	}
	request := authorizationFor(op, effect)
	if resourcePresent(op.Resources) {
		if g.resources == nil {
			return decision, fault("capability", "resource policy is unavailable")
		}
		if err := g.resources.Check(ctx, request, clone(op.Resources)); err != nil {
			return decision, err
		}
	}
	decision, err = g.auth.Authorize(ctx, request)
	if err != nil {
		decision.Decision = Deny
		return decision, err
	}
	if decision.Decision != Allow && decision.Decision != Deny && decision.Decision != RequireApproval {
		return AuthorizationDecision{Decision: Deny}, fault("authorization", "authorizer returned an unsupported decision")
	}
	if err := ctx.Err(); err != nil {
		return AuthorizationDecision{Decision: Deny}, err
	}
	return decision, nil
}

func (g *ToolGateway) approval(run Run, op Operation) error {
	a := op.Approval
	if a == nil {
		return fault("approval_required", "operation requires approval")
	}
	if a.RequestID == "" || a.OperationID != op.ID || a.Subject != run.Scope.Subject || a.Scope != run.Scope || a.Tool != op.Tool || a.Digest != op.Digest {
		return fault("approval_invalid", "approval does not bind this operation, subject, scope, tool, and final arguments")
	}
	if a.GrantID != op.GrantID || a.PolicyRevision != op.Authorization.PolicyRevision || (op.GrantID != "" && a.ResourceDigest != digest(op.Resources)) {
		return fault("approval_invalid", "approval does not bind the capability, policy revision and resources")
	}
	if !g.clock.Now().Before(a.ExpiresAt) {
		return ErrSignalExpired
	}
	// Requests are issued by the controller after Prepared is committed. Their
	// TTL starts then, not at CreatedAt (even ordinary commit latency differs).
	// Approval has no issued-at field; enforce its remaining configured lifetime
	// and, when available, the exact request lifetime from the frozen run.
	if a.ExpiresAt.After(g.clock.Now().Add(g.approvalTTL)) {
		return fault("approval_invalid", "approval exceeds the operation approval lifetime")
	}
	if pending := run.Pending; pending != nil {
		if pending.Kind != ReasonApproval || pending.OperationID != op.ID || pending.ID != a.RequestID || a.ExpiresAt.After(pending.ExpiresAt) {
			return fault("approval_invalid", "approval does not match the pending request")
		}
	}
	return nil
}

func (g *ToolGateway) check(ctx context.Context, run Run, op Operation) error {
	op = gatewayOperationCopy(op)
	if _, err := g.validate(run, op); err != nil {
		return err
	}
	decision, err := g.authorize(ctx, op, op.Effect)
	if err != nil {
		return gatewayRuntimeError(err, "authorization")
	}
	if decision.Decision == Deny {
		return fault("denied", "current tool authorization denied")
	}
	if op.Authorization.Decision == RequireApproval || decision.Decision == RequireApproval {
		if decision.PolicyRevision != op.Authorization.PolicyRevision {
			return fault("approval_invalid", "authorization policy revision changed")
		}
		return g.approval(run, op)
	}
	return nil
}

func (g *ToolGateway) execute(ctx context.Context, run Run, op Operation) (result ToolResult, err error) {
	op = gatewayOperationCopy(op)
	if err := g.check(ctx, run, op); err != nil {
		return ToolResult{Error: gatewayRuntimeError(err, "authorization")}, err
	}
	entry := g.tools[op.Tool]
	defer func() {
		if recover() != nil {
			err = fault("tool_panic", "tool execution panicked")
			result = ToolResult{Error: gatewayRuntimeError(err, "tool_panic"), Unknown: entry.definition.Effect != ReadOnly}
		}
	}()
	result, err = entry.tool.Execute(ctx, gatewayExecution(op))
	result = gatewayResultCopy(result)
	knownFailure := result.Error != nil && !result.Unknown
	if err != nil {
		if result.Error == nil {
			result.Error = gatewayRuntimeError(err, "tool_error")
		}
		if entry.definition.Effect != ReadOnly && !knownFailure {
			result.Unknown = true
		}
	}
	if entry.definition.Effect != ReadOnly && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		result.Unknown = true
	}
	// Cancellation requests cannot erase definitive evidence from a tool that
	// has actually settled. A cooperative timeout/error can be uncertain; an
	// authoritative successful return remains success even after cancellation.
	knownSuccess := err == nil && result.Error == nil && !result.Unknown
	if ctxErr := ctx.Err(); ctxErr != nil && !knownSuccess {
		if err == nil {
			err = ctxErr
		}
		if result.Error == nil {
			result.Error = gatewayRuntimeError(ctxErr, "tool_error")
		}
		if entry.definition.Effect != ReadOnly {
			result.Unknown = true
		}
	}
	return result, err
}

// lookup queries status, never Execute. Its current authorization request is
// explicitly ReadOnly; a historic write approval is not a capability to query,
// nor must an expired historic approval prevent an independently allowed query.
func (g *ToolGateway) lookup(ctx context.Context, run Run, op Operation) (result ToolResult, found bool, err error) {
	op = gatewayOperationCopy(op)
	entry, err := g.validate(run, op)
	if err != nil {
		return ToolResult{}, false, err
	}
	query, ok := entry.tool.(QueryableTool)
	if !ok {
		return ToolResult{}, false, nil
	}
	decision, err := g.authorize(ctx, op, ReadOnly)
	if err != nil {
		return ToolResult{}, false, gatewayRuntimeError(err, "authorization")
	}
	if decision.Decision == Deny {
		return ToolResult{}, false, fault("denied", "current status-query authorization denied")
	}
	if decision.Decision == RequireApproval {
		if err := g.approval(run, op); err != nil {
			return ToolResult{}, false, err
		}
	}
	defer func() {
		if recover() != nil {
			err = fault("tool_panic", "tool status lookup panicked")
			result, found = ToolResult{Error: gatewayRuntimeError(err, "tool_panic")}, false
		}
	}()
	result, found, err = query.Lookup(ctx, gatewayExecution(op))
	result = gatewayResultCopy(result)
	if err != nil && result.Error == nil {
		result.Error = gatewayRuntimeError(err, "tool_error")
	}
	return result, found, err
}

func (g *ToolGateway) canRetry(op Operation) bool {
	if op.Kind == RuntimeControl {
		return false
	}
	entry, ok := g.tools[op.Tool]
	if !ok || op.Effect != entry.definition.Effect || op.SchemaDigest != entry.schemaDigest {
		return false
	}
	switch entry.definition.Effect {
	case ReadOnly:
		return true
	case Idempotent:
		now := g.clock.Now()
		return entry.definition.IdempotencyWindow > 0 && !op.CreatedAt.IsZero() && !now.Before(op.CreatedAt) && now.Before(op.CreatedAt.Add(entry.definition.IdempotencyWindow))
	default:
		return false
	}
}

func gatewayJSON(raw json.RawMessage) (any, json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc any
	if err := decoder.Decode(&doc); err != nil {
		return nil, nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return nil, nil, err
	}
	canonical, err := json.Marshal(doc)
	return doc, canonical, err
}

func gatewayDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func gatewayKey(op Operation) string {
	identity, _ := json.Marshal(struct {
		Scope Scope
		RunID RunID
		ID    OperationID
		Tool  ToolRef
	}{op.Scope, op.RunID, op.ID, op.Tool})
	return "op-" + gatewayDigest(identity)
}

func gatewayBytes(raw []byte) []byte { return append([]byte(nil), raw...) }

func gatewayExecution(op Operation) ToolExecution {
	var attempt string
	if len(op.Attempts) != 0 {
		attempt = op.Attempts[len(op.Attempts)-1]
	}
	return ToolExecution{OperationID: op.ID, AttemptID: attempt, IdempotencyKey: op.IdempotencyKey, Scope: op.Scope, Arguments: gatewayBytes(op.Arguments),
		RunID: op.RunID, RootRunID: op.RootRunID, ParentRunID: op.ParentRunID}
}

func gatewayOperationCopy(op Operation) Operation {
	op.Arguments = gatewayBytes(op.Arguments)
	op.Attempts = append([]string(nil), op.Attempts...)
	if op.Approval != nil {
		a := *op.Approval
		op.Approval = &a
	}
	op.Result = gatewayResultCopy(op.Result)
	return op
}

func gatewayResultCopy(result ToolResult) ToolResult {
	result.JSON = gatewayBytes(result.JSON)
	result.Artifacts = append([]Artifact(nil), result.Artifacts...)
	if result.Error != nil {
		e := *result.Error
		result.Error = &e
	}
	return result
}

func gatewayRuntimeError(err error, code string) *RuntimeError {
	var runtimeErr *RuntimeError
	if errors.As(err, &runtimeErr) && runtimeErr != nil {
		copy := *runtimeErr
		return &copy
	}
	return fault(code, err.Error())
}

func gatewayNormalize(normalize func(json.RawMessage) (json.RawMessage, error), args json.RawMessage) (out json.RawMessage, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, errors.New("normalizer panicked")
		}
	}()
	return normalize(args)
}

func gatewayNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
