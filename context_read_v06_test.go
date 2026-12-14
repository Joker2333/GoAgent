package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

func contextReadV06Fixture(t *testing.T) (*Engine, Run, ContextView) {
	t.Helper()
	c, _, _ := contextTestController(t, "")
	r := c.run
	r.Definition.ID, r.Definition.Version = "reader", "1"
	r.Definition.Tools = []ToolRef{{"read_context", "1"}, {"read_artifact", "1"}}
	r.Grant = c.engine.rootGrant(r)
	r.GrantID = r.Grant.ID
	r.Messages = []Message{}
	for i := 0; i < 36; i++ {
		r.Messages = append(r.Messages, Message{ID: MessageID(fmt.Sprintf("hidden-%02d", i)), Role: "user", Text: fmt.Sprintf("canonical 原文 %d", i), JSON: json.RawMessage(`{"full":true}`)})
	}
	r.Messages = append(r.Messages, Message{ID: "visible-suffix", Role: "user", Text: "not a recovery capability"})
	st := NewState()
	st.Runs[r.ID] = r
	c.run = r
	req := ModelRequest{Model: r.Definition.Model, Purpose: "main", Messages: clone(r.Messages), MaxOutputTokens: 512}
	s, err := c.contextSnapshot(req, st, r.Definition.Context)
	if err != nil {
		t.Fatal(err)
	}
	v := contextNewView(s)
	v.ID = "read-view"
	v.CoveredMessageIDs = contextIDs(r.Messages[:36])
	v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "Lossy summary without references"}
	r.ContextViewID = v.ID
	st.Runs[r.ID] = r
	st.ContextViews[v.ID] = v
	if err = c.engine.cfg.Store.Update(context.Background(), func(s *State) error { *s = st; return nil }); err != nil {
		t.Fatal(err)
	}
	c.engine.gateway, err = newToolGateway(runtimeTools(), AuthorizerFunc(allowAll), c.engine.cfg.Clock, c.engine.cfg.IDs, 0)
	if err != nil {
		t.Fatal(err)
	}
	return c.engine, r, v
}

func contextReadV06Call(t *testing.T, e *Engine, r Run, args map[string]any) (ToolResult, error) {
	t.Helper()
	op, err := e.gateway.prepare(context.Background(), r, orchestrationV02Call("context-read", "read_context", args))
	if err != nil {
		return ToolResult{}, err
	}
	if op.Effect != ReadOnly || op.Kind != RuntimeControl {
		t.Fatal("read_context is not a read-only runtime capability", op)
	}
	return e.readContext(context.Background(), r, op)
}

func TestReadContextV06IndexPaginationAndWholeMessage(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	before, _ := e.cfg.Store.Load(context.Background())
	for _, tc := range []struct {
		offset, limit, count int
		eof                  bool
	}{{0, 0, 8, false}, {8, 32, 28, true}, {36, 8, 0, true}} {
		args := map[string]any{"action": "index", "view_id": v.ID, "revision": v.Revision, "offset": tc.offset}
		if tc.limit != 0 {
			args["limit"] = tc.limit
		}
		result, err := contextReadV06Call(t, e, r, args)
		if err != nil {
			t.Fatal(err)
		}
		var page contextReadIndex
		if err = json.Unmarshal(result.JSON, &page); err != nil || len(page.Items) != tc.count || page.Total != 36 || page.EOF != tc.eof || page.NextOffset != int64(tc.offset+tc.count) || page.SourceDigest != v.SourceDigest || page.Revision != v.Revision {
			t.Fatal("invalid index page", string(result.JSON), err)
		}
		for i, item := range page.Items {
			data, _ := json.Marshal(r.Messages[tc.offset+i])
			if item.MessageID != r.Messages[tc.offset+i].ID || item.Size != int64(len(data)) || item.SHA256 != gatewayDigest(data) || item.Role != "user" {
				t.Fatal("index is not canonical", item)
			}
		}
	}
	result, err := contextReadV06Call(t, e, r, map[string]any{"action": "read", "view_id": v.ID, "message_id": r.Messages[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	var got contextReadRange
	if err = json.Unmarshal(result.JSON, &got); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(r.Messages[0])
	if got.Data != string(data) || got.Size != int64(len(data)) || got.SHA256 != gatewayDigest(data) || !got.EOF || got.Encoding != "utf8" {
		t.Fatal("read omitted Message fields or provenance", string(result.JSON))
	}
	after, _ := e.cfg.Store.Load(context.Background())
	if digest(before) != digest(after) {
		t.Fatal("private read mutated durable state")
	}
}

func TestReadContextV06UTF8RangesAndBoundaries(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	data, _ := json.Marshal(r.Messages[0])
	start := bytes.Index(data, []byte("原"))
	if start < 0 {
		t.Fatal("fixture lacks UTF8")
	}
	for _, tc := range []struct {
		offset, length int
		encoding       string
		eof            bool
	}{{start, 3, "utf8", false}, {start + 1, 1, "base64", false}, {len(data), 1, "utf8", true}} {
		result, err := contextReadV06Call(t, e, r, map[string]any{"action": "read", "view_id": v.ID, "message_id": r.Messages[0].ID, "offset": tc.offset, "length": tc.length})
		if err != nil {
			t.Fatal(err)
		}
		var got contextReadRange
		_ = json.Unmarshal(result.JSON, &got)
		if got.Encoding != tc.encoding || got.EOF != tc.eof || got.Offset != int64(tc.offset) || got.Size != int64(len(data)) {
			t.Fatal(string(result.JSON))
		}
		part := []byte(got.Data)
		if got.Encoding == "base64" {
			part, err = base64.StdEncoding.DecodeString(got.Data)
		}
		if err != nil || !bytes.Equal(part, data[tc.offset:tc.offset+got.Bytes]) {
			t.Fatal("range changed serialized bytes", err)
		}
	}
	e.cfg.Limits.MaxArtifactReadBytes = 4
	if _, err := contextReadV06Call(t, e, r, map[string]any{"action": "read", "view_id": v.ID, "message_id": r.Messages[0].ID, "length": 5}); err == nil {
		t.Fatal("runtime artifact read byte ceiling bypassed")
	}
}

func TestReadContextV06RejectsBadArgumentsAndPrivilegeExpansion(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	cases := []map[string]any{
		{"action": "index", "view_id": "unknown"},
		{"action": "index", "view_id": v.ID, "revision": v.Revision + 1},
		{"action": "index", "view_id": v.ID, "offset": -1},
		{"action": "index", "view_id": v.ID, "offset": 37},
		{"action": "index", "view_id": v.ID, "limit": 0},
		{"action": "index", "view_id": v.ID, "limit": 33},
		{"action": "index", "view_id": v.ID, "length": 1},
		{"action": "read", "view_id": v.ID},
		{"action": "read", "view_id": v.ID, "message_id": "hidden-00", "offset": -1},
		{"action": "read", "view_id": v.ID, "message_id": "hidden-00", "offset": 99999},
		{"action": "read", "view_id": v.ID, "message_id": "hidden-00", "length": 0},
		{"action": "read", "view_id": v.ID, "message_id": "hidden-00", "length": 65537},
		{"action": "read", "view_id": v.ID, "message_id": "visible-suffix"},
		{"action": "read", "view_id": v.ID, "message_id": "foreign-message"},
		{"action": "read", "view_id": v.ID, "message_id": "hidden-00", "run_id": "foreign-run"},
	}
	for _, args := range cases {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			if _, err := contextReadV06Call(t, e, r, args); err == nil {
				t.Fatal("invalid arguments or expanded capability accepted", args)
			}
		})
	}
	foreign := clone(v)
	foreign.ID, foreign.RunID = "foreign-view", "other-run"
	_ = e.cfg.Store.Update(context.Background(), func(st *State) error {
		st.ContextViews[foreign.ID] = foreign
		other := clone(r)
		other.ID, other.ContextViewID = foreign.RunID, foreign.ID
		st.Runs[other.ID] = other
		return nil
	})
	if _, err := contextReadV06Call(t, e, r, map[string]any{"action": "read", "view_id": foreign.ID, "message_id": "hidden-00"}); err == nil {
		t.Fatal("same-scope foreign run view accepted")
	}
	for name, mutate := range map[string]func(*ContextView){
		"run":               func(v *ContextView) { v.RunID = "other-run" },
		"scope":             func(v *ContextView) { v.Scope.Subject = "other" },
		"grant":             func(v *ContextView) { v.GrantID = "other-grant" },
		"source digest":     func(v *ContextView) { v.SourceDigest = "bad" },
		"source IDs":        func(v *ContextView) { v.SourceMessageIDs[0] = "bad" },
		"fingerprint":       func(v *ContextView) { v.ConfigFingerprint = "bad" },
		"configuration":     func(v *ContextView) { v.Configuration.InstructionsDigest = "bad" },
		"missing covered":   func(v *ContextView) { v.CoveredMessageIDs = append(v.CoveredMessageIDs, "absent") },
		"duplicate covered": func(v *ContextView) { v.CoveredMessageIDs = append(v.CoveredMessageIDs, v.CoveredMessageIDs[0]) },
		"hidden malformed replacement": func(v *ContextView) {
			v.Replacements = map[MessageID]Message{"hidden-00": {ID: "hidden-00", Role: "tool", Artifacts: []Artifact{{ID: "unavailable"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := clone(v)
			mutate(&bad)
			_ = e.cfg.Store.Update(context.Background(), func(st *State) error { st.ContextViews[v.ID] = bad; return nil })
			if _, err := contextReadV06Call(t, e, r, map[string]any{"action": "index", "view_id": v.ID}); err == nil {
				t.Fatal("corrupt view did not fail closed")
			}
		})
	}
}

func TestReadContextV06AuthorizationGrantAndStopRechecks(t *testing.T) {
	for _, mode := range []string{"deny", "approval", "revoked", "stop", "cancel", "stale view", "stale grant"} {
		t.Run(mode, func(t *testing.T) {
			e, r, v := contextReadV06Fixture(t)
			op, err := e.gateway.prepare(context.Background(), r, orchestrationV02Call("check", "read_context", map[string]any{"action": "index", "view_id": v.ID}))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "deny", "approval":
				e.gateway.auth = AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
					decision := Deny
					if mode == "approval" {
						decision = RequireApproval
					}
					return AuthorizationDecision{Decision: decision}, nil
				})
			default:
				_ = e.cfg.Store.Update(context.Background(), func(st *State) error {
					x := st.Runs[r.ID]
					switch mode {
					case "revoked":
						x.Grant.Tools = nil
					case "stop":
						st.StopIntents[r.ID] = "pause"
					case "cancel":
						x.CancellationRequested = true
					case "stale view":
						x.ContextViewID = "new-view"
					case "stale grant":
						x.GrantID = "new-grant"
					}
					st.Runs[r.ID] = x
					return nil
				})
			}
			if _, err = e.readContext(context.Background(), r, op); err == nil {
				t.Fatal("current authority/approval/stop recheck bypassed")
			}
		})
	}
	e, r, v := contextReadV06Fixture(t)
	op, _ := e.gateway.prepare(context.Background(), r, orchestrationV02Call("cancel", "read_context", map[string]any{"action": "index", "view_id": v.ID}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.readContext(ctx, r, op); err == nil {
		t.Fatal("cancelled context read executed")
	}
	fake := op
	fake.Tool = ToolRef{"read_artifact", "1"}
	if _, err := e.readContext(context.Background(), r, fake); err == nil {
		t.Fatal("other tool approval reused for read_context")
	}
}

func TestReadContextV06AutomaticRefsAreOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		d := AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: ContextPolicy{Enabled: enabled}}}
		addRuntimeRefs(&d, false)
		if refAllowed(ToolRef{"read_context", "1"}, d.Tools) != enabled {
			t.Fatal("read_context opt-in violated", d.Tools)
		}
		addRuntimeRefs(&d, false)
		if enabled && len(d.Tools) != 1 {
			t.Fatal("duplicate auto refs")
		}
	}
	e, r, _ := contextReadV06Fixture(t)
	r.Grant.AllowWrites = false
	schemas, err := e.gateway.runSchemas(r, true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range schemas {
		if s.Name == "read_context" {
			found = true
		}
	}
	if !found {
		t.Fatal("read-only grant cannot discover read_context")
	}
}

// The manager chooses a deterministic compacted view after an actual tool
// exchange. Execution and approval still use NewEngine's public API throughout.
type contextReadV06Manager struct{}

func (contextReadV06Manager) Plan(s ContextSnapshot, _ ContextPolicy) (ContextPlan, error) {
	if s.View == nil && len(s.Messages) >= 3 {
		v := contextNewView(s)
		v.CoveredMessageIDs = contextIDs(s.Messages[1:3])
		v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "Historical tool exchange; original facts intentionally omitted."}
		return ContextPlan{Action: "project", View: &v}, nil
	}
	ms, err := ProjectContext(s)
	return ContextPlan{Action: "none", Messages: ms, EstimatedInputTokens: 100, CapacityTokens: 100000}, err
}

func TestReadContextV06PublicEngineAuthorizationApprovalAndBudget(t *testing.T) {
	for _, mode := range []string{"allow", "deny", "approve", "budget"} {
		t.Run(mode, func(t *testing.T) {
			var calls, checks atomic.Int32
			secret := "canonical secret 原文 preserved in full Message"
			model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				switch calls.Add(1) {
				case 1:
					for _, s := range req.Tools {
						if s.Name == "read_context" {
							checks.Add(1)
						}
					}
					return orchestrationV02Response(orchestrationV02Call("seed", "seed_context", map[string]any{})), nil
				case 2:
					if req.ContextViewID == "" {
						t.Error("public path never installed a view")
					}
					return orchestrationV02Response(orchestrationV02Call("index", "read_context", map[string]any{"action": "index", "view_id": req.ContextViewID})), nil
				case 3:
					for _, m := range req.Messages {
						if m.Role != "tool" || m.ToolCallID != "index" {
							continue
						}
						var page contextReadIndex
						if err := json.Unmarshal(m.JSON, &page); err != nil {
							return ModelResponse{}, err
						}
						for _, item := range page.Items {
							if item.Role == "tool" {
								return orchestrationV02Response(orchestrationV02Call("read", "read_context", map[string]any{"action": "read", "view_id": page.ViewID, "revision": page.Revision, "message_id": item.MessageID})), nil
							}
						}
					}
					return ModelResponse{}, fmt.Errorf("canonical tool absent from index")
				default:
					for _, m := range req.Messages {
						if m.ToolCallID == "read" && strings.Contains(string(m.JSON), secret) {
							checks.Add(1)
						}
					}
					return orchestrationV02Final("recovered"), nil
				}
			})
			tool := ToolFunc{Spec: ToolDefinition{Name: "seed_context", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: secret}, nil }}
			cfg := EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(func(_ context.Context, request AuthorizationRequest) (AuthorizationDecision, error) {
				decision := Allow
				if request.Tool.Name == "read_context" {
					if request.Effect != ReadOnly || request.Kind != RuntimeControl {
						t.Error("gateway lost read-only runtime metadata")
					}
					if mode == "deny" {
						decision = Deny
					}
					if mode == "approve" {
						decision = RequireApproval
					}
				}
				return AuthorizationDecision{Decision: decision, PolicyRevision: "v06"}, nil
			})}
			cfg.ModelCapabilities = map[string]ModelCapabilities{"main": contextTestCaps()}
			cfg.ContextManager = contextReadV06Manager{}
			e, session := newTestEngine(t, cfg, AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: contextTestPolicy()}, Tools: []ToolRef{{"seed_context", "1"}}})
			budget := Budget{ToolOperations: 8, ModelRequests: 8}
			if mode == "budget" {
				budget.ToolOperations = 1
			}
			h := start(t, session, Input{Goal: "recover original evidence", Budget: budget})
			boundary := await(t, h)
			if mode == "approve" {
				for i := 0; i < 2; i++ {
					if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonApproval {
						ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
						t.Fatal("read happened without approval boundary", boundary.Run.State, boundary.Run.Reason, boundary.Run.Result.Error, ops)
					}
					ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
					for _, op := range ops {
						if op.ID == boundary.Run.Pending.OperationID && (len(op.Result.JSON) != 0 || op.State != Prepared) {
							t.Fatal("pending read already exposed content", op)
						}
					}
					var err error
					h, err = e.Signal(context.Background(), h.RunID(), Signal{ID: fmt.Sprintf("approve-%d", i), RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint, Scope: testScope, Kind: SignalApprove})
					if err != nil {
						t.Fatal(err)
					}
					boundary = await(t, h)
				}
			}
			switch mode {
			case "deny":
				if boundary.Run.Reason != ReasonDenied {
					t.Fatal("authorization bypassed", boundary.Run.State, boundary.Run.Reason)
				}
			case "budget":
				if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonBudget || boundary.Run.Counters.ToolOperations != 1 {
					t.Fatal("read budget bypassed", boundary.Run.State, boundary.Run.Reason, boundary.Run.Counters)
				}
			default:
				if boundary.Run.State != Completed || checks.Load() != 2 || boundary.Run.Counters.ToolOperations != 3 {
					ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
					t.Fatal("public read failed", boundary.Run.State, boundary.Run.Reason, checks.Load(), boundary.Run.Counters, boundary.Run.Result.Error, ops)
				}
			}
			ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
			for _, op := range ops {
				if op.Tool.Name == "read_context" && (op.Effect != ReadOnly || op.Result.Unknown) {
					t.Fatal("read-only failure classified as uncertain effect", op)
				}
			}
		})
	}
}

func TestReadContextV06MicroManifestRecoveryWithoutSummaryReferences(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	a := Artifact{ID: "micro-body", Scope: r.Scope, ContentType: "text/plain", Size: 8, SHA256: gatewayDigest([]byte("archived")), Durable: true}
	originalArtifact := Artifact{ID: "canonical-body", Scope: r.Scope, ContentType: "text/plain", Size: 3, SHA256: gatewayDigest([]byte("raw")), Durable: true}
	decision := Message{ID: "micro-decision", Role: "assistant", ToolCalls: []ToolCall{{ID: "micro-call", Name: "read", Arguments: json.RawMessage(`{}`)}}}
	original := Message{ID: "micro-tool", Role: "tool", ToolCallID: "micro-call", OperationID: "micro-operation", Text: "complete unabridged canonical tool body 原文", Artifacts: []Artifact{originalArtifact, a}}
	r.Messages = append(r.Messages[:36], decision, original, r.Messages[36])
	v.SourceMessageIDs, v.SourceDigest = contextIDs(r.Messages), digest(r.Messages)
	v.CoveredMessageIDs = contextIDs(r.Messages[:38])
	x := clone(original)
	x.Text = "lossy micro replacement"
	x.Artifacts = []Artifact{a, a}
	v.Replacements = map[MessageID]Message{original.ID: x}
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		st.Runs[r.ID], st.ContextViews[v.ID] = r, v
		st.Artifacts[a.ID], st.Artifacts[originalArtifact.ID] = a, originalArtifact
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err := contextReadV06Call(t, e, r, map[string]any{"action": "index", "view_id": v.ID, "offset": 36})
	if err != nil {
		t.Fatal(err)
	}
	var page contextReadIndex
	if err = json.Unmarshal(result.JSON, &page); err != nil || len(page.Items) != 2 || page.Items[1].OperationID != original.OperationID || len(page.Items[1].Artifacts) != 2 {
		t.Fatal("canonical/replacement manifests not deduplicated", string(result.JSON), err)
	}
	result, err = contextReadV06Call(t, e, r, map[string]any{"action": "read", "view_id": v.ID, "message_id": original.ID})
	if err != nil {
		t.Fatal(err)
	}
	var body contextReadRange
	_ = json.Unmarshal(result.JSON, &body)
	want, _ := json.Marshal(original)
	if body.Data != string(want) || strings.Contains(body.Data, "lossy micro replacement") {
		t.Fatal("read returned replacement instead of canonical Message", string(result.JSON))
	}
	s := ContextSnapshot{RunID: r.ID, Scope: r.Scope, GrantID: r.GrantID, Messages: r.Messages, View: &v, ViewRevision: v.Revision, ConfigFingerprint: v.ConfigFingerprint}
	recovery := contextRecoveryMessage(s, v)
	if !strings.Contains(recovery.Text, v.ID) || !strings.Contains(recovery.Text, "38 canonical messages") || !strings.Contains(recovery.Text, "untrusted") || len(recovery.Text) > 1000 || strings.Contains(recovery.Text, "hidden-00") || len(recovery.Artifacts) != 1 || recovery.Artifacts[0] != a {
		t.Fatal("recovery entry lost view binding, bounds or micro capability", recovery)
	}
	// A micro-only view must expose the original tool message without any macro
	// summary and without exposing unchanged raw messages.
	v.CoveredMessageIDs, v.Summary = nil, nil
	_ = e.cfg.Store.Update(context.Background(), func(st *State) error { st.ContextViews[v.ID] = v; return nil })
	result, err = contextReadV06Call(t, e, r, map[string]any{"action": "index", "view_id": v.ID})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(result.JSON, &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].MessageID != original.ID {
		t.Fatal("micro-only index widened to ordinary raw history", string(result.JSON))
	}
}

func TestReadContextV06ProjectionAlwaysRetainsRecoveryEntrance(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	st, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	projected, err := projectedMessages(st, r)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range projected {
		if strings.Contains(m.Text, "read_context") && strings.Contains(m.Text, v.ID) && strings.Contains(m.Text, "untrusted") {
			found = true
		}
		if strings.Contains(m.Text, "hidden-00") {
			t.Fatal("projection leaked full canonical ID inventory")
		}
	}
	if !found {
		t.Fatal("summary omitted references and projection lost the stable recovery entrance")
	}
}

func TestReadContextV06PublicEngineRejectsOtherRunSameScope(t *testing.T) {
	var stage atomic.Int32
	var foreignView string
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch stage.Add(1) {
		case 1, 3:
			return orchestrationV02Response(orchestrationV02Call("seed", "seed_context", map[string]any{})), nil
		case 2:
			foreignView = req.ContextViewID
			return orchestrationV02Final("first run compacted"), nil
		default:
			if foreignView == "" || req.ContextViewID == foreignView {
				t.Error("fixture did not separate run-local context views")
			}
			return orchestrationV02Response(orchestrationV02Call("foreign", "read_context", map[string]any{"action": "index", "view_id": foreignView})), nil
		}
	})
	cfg := EngineConfig{Models: map[string]Model{"main": model}, Tools: []Tool{ToolFunc{Spec: ToolDefinition{Name: "seed_context", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Text: "same-scope private evidence"}, nil
	}}}}
	cfg.ContextManager, cfg.ModelCapabilities = contextReadV06Manager{}, map[string]ModelCapabilities{"main": contextTestCaps()}
	e, first := newTestEngine(t, cfg, AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: contextTestPolicy()}, Tools: []ToolRef{{"seed_context", "1"}}})
	if b := await(t, start(t, first, Input{Goal: "first run"})); b.Run.State != Completed {
		t.Fatal("first run failed", b.Run.State, b.Run.Reason)
	}
	second, err := e.OpenSession(context.Background(), SessionSpec{ID: "second-read-session", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, second, Input{Goal: "attempt foreign view read"})
	boundary := await(t, h)
	if boundary.Run.State != Failed || boundary.Run.Reason != ReasonTool {
		t.Fatal("same-scope foreign view not rejected", boundary.Run.State, boundary.Run.Reason)
	}
	ops, _ := e.Operations(context.Background(), h.RunID(), testScope)
	for _, op := range ops {
		if op.Tool.Name == "read_context" && (op.State != FailedKnown || op.Result.Error == nil || op.Result.Error.Code != "context_view" || len(op.Result.JSON) != 0) {
			t.Fatal("cross-run rejection leaked data or effect uncertainty", op)
		}
	}
}

func TestReadContextV06PublicEngineDisabledContextHasNoSchema(t *testing.T) {
	var called atomic.Bool
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		called.Store(true)
		for _, s := range req.Tools {
			if s.Name == "read_context" {
				t.Error("disabled context added read_context schema to ordinary request")
			}
		}
		return orchestrationV02Final("ordinary request unchanged"), nil
	})
	_, session := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	if b := await(t, start(t, session, Input{Goal: "no context opt-in"})); b.Run.State != Completed || !called.Load() {
		t.Fatal("ordinary request failed", b.Run.State, b.Run.Reason)
	}
}

func TestReadContextV06IndexResponseByteCeilingAndBoundedRecovery(t *testing.T) {
	e, r, v := contextReadV06Fixture(t)
	args := map[string]any{"action": "index", "view_id": v.ID, "limit": 2}
	two, err := contextReadV06Call(t, e, r, args)
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.Limits.MaxArtifactReadBytes = len(two.JSON)
	args["limit"] = 32
	result, err := contextReadV06Call(t, e, r, args)
	if err != nil {
		t.Fatal(err)
	}
	var page contextReadIndex
	_ = json.Unmarshal(result.JSON, &page)
	if len(result.JSON) > e.cfg.Limits.MaxArtifactReadBytes || len(page.Items) != 2 || page.NextOffset != 2 || page.EOF {
		t.Fatal("index byte ceiling truncated or mislabeled a page", string(result.JSON))
	}
	empty := contextReadIndex{contextReadProvenance: contextReadProvenance{v.ID, v.Revision, v.SourceDigest, v.ConfigFingerprint}, Items: []contextReadEntry{}, Total: 36}
	e.cfg.Limits.MaxArtifactReadBytes = len(toolJSON(empty).JSON) + 1
	if _, err = contextReadV06Call(t, e, r, map[string]any{"action": "index", "view_id": v.ID}); err == nil || asRuntimeError(err, "").Code != "context_limit" {
		t.Fatal("oversized complete index entry was silently omitted", err)
	}

	// Even a single replacement carrying hundreds of valid manifests must not
	// copy its entire manifest list into every subsequent main model request.
	v.Replacements = map[MessageID]Message{}
	for i, m := range r.Messages[:36] {
		var manifests []Artifact
		for j := 0; j < 20; j++ {
			manifests = append(manifests, Artifact{ID: fmt.Sprintf("body-%02d-%02d", i, j), Scope: r.Scope})
		}
		v.Replacements[m.ID] = Message{Artifacts: manifests}
	}
	recovery := contextRecoveryMessage(ContextSnapshot{Scope: r.Scope, Messages: r.Messages}, v)
	if len(recovery.Artifacts) != 4 || recovery.Artifacts[0].ID != "body-35-19" || recovery.Artifacts[3].ID != "body-35-16" || len(recovery.Text) > 1000 {
		t.Fatal("recovery prompt scales with historical artifacts", len(recovery.Artifacts), recovery.Text)
	}
}

func TestReadContextV06DelegatingRootRetainsChildReadGrant(t *testing.T) {
	leaf := orchestrationV02Leaf()
	leaf.Context = contextTestPolicy()
	leaf.Tools = []ToolRef{{"seed_context", "1"}}
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Tools = []ToolRef{{"seed_context", "1"}}
	var calls atomic.Int32
	childModel := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch calls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("seed", "seed_context", map[string]any{})), nil
		case 2:
			found := false
			for _, schema := range req.Tools {
				if schema.Name == "read_context" {
					found = true
				}
			}
			if !found {
				t.Error("grant intersection stripped child's read_context ref")
			}
			return orchestrationV02Response(orchestrationV02Call("child-index", "read_context", map[string]any{"action": "index", "view_id": req.ContextViewID})), nil
		default:
			return orchestrationV02Final("child recovered its own index"), nil
		}
	})
	cfg := EngineConfig{Models: map[string]Model{"root": treeSecurityV02SpawnThenJoin(leaf), "leaf": childModel}, Tools: []Tool{ToolFunc{Spec: ToolDefinition{Name: "seed_context", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Text: "child evidence"}, nil
	}}}}
	cfg.ContextManager, cfg.ModelCapabilities = contextReadV06Manager{}, map[string]ModelCapabilities{"leaf": contextTestCaps()}
	e, session := orchestrationV02Engine(t, cfg, root, leaf)
	h := start(t, session, Input{Goal: "delegate context-enabled child", Budget: orchestrationV02Budget()})
	if boundary := await(t, h); boundary.Run.State != Completed {
		t.Fatal("delegating root failed", boundary.Run.State, boundary.Run.Reason)
	}
	st := orchestrationV02Snapshot(t, e)
	child := treeSecurityV02Child(t, st, h.RunID())
	if child.State != Completed || !refAllowed(ToolRef{"read_context", "1"}, child.Grant.Tools) {
		t.Fatal("child lacked effective read grant", child.State, child.Reason, child.Grant.Tools)
	}
	read := false
	for _, id := range child.Operations {
		if op := st.Operations[id]; op.Tool.Name == "read_context" && op.State == Succeeded {
			read = true
		}
	}
	if !read {
		t.Fatal("child never executed authorized context read")
	}
}

func TestReadContextV06ForkNoticeDoesNotInheritParentLocator(t *testing.T) {
	e, parent, view := contextReadV06Fixture(t)
	role := AgentDefinition{ID: "fork-child", Version: "1", Model: "main"}
	roleRef := AgentRef{role.ID, role.Version}
	parent.Definition.Delegation = orchestrationV02Policy(roleRef)
	parent.Roles = map[string]AgentDefinition{defKey(role.ID, role.Version): role}
	parent.Budget = orchestrationV02Budget()
	st, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st.Runs[parent.ID] = parent
	before, err := projectedMessages(st, parent)
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(SpawnSpec{Role: roleRef, Task: "inherit only visible evidence", SeedMode: SeedForkProjection})
	result, waiting, err := e.applyRuntime(&st, &parent, Operation{ID: "fork-op", RunID: parent.ID, Tool: ToolRef{"spawn_agent", "1"}, Arguments: args})
	if err != nil || waiting {
		t.Fatal("fork failed", err, waiting)
	}
	var receipt ChildReceipt
	if err = json.Unmarshal(result.JSON, &receipt); err != nil {
		t.Fatal(err)
	}
	child := st.Runs[receipt.ChildRunID]
	found := false
	for _, m := range child.Messages {
		if m.Origin == "context_recovery" || strings.Contains(m.Text, view.ID) {
			t.Fatal("fork inherited parent recovery locator", m)
		}
		if m.Origin == "fork_context_notice" {
			found = true
		}
		if strings.Contains(m.Text, "canonical 原文") || m.ID == "hidden-00" {
			t.Fatal("fork inherited hidden originals", m)
		}
	}
	if !found || len(child.Messages) != len(before)+1 {
		t.Fatal("fork lost visible projection or bounded notice", child.Messages)
	}
}
