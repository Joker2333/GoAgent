package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
)

type v02ResourcePolicy struct{}

func (v02ResourcePolicy) Intersect(parent, role, requested json.RawMessage) (json.RawMessage, error) {
	var allowed map[string]bool
	for _, raw := range []json.RawMessage{parent, role, requested} {
		if !resourcePresent(raw) {
			continue
		}
		var spec struct {
			Accounts []string `json:"accounts"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&spec); err != nil {
			return nil, err
		}
		next := map[string]bool{}
		for _, account := range spec.Accounts {
			if allowed == nil || allowed[account] {
				next[account] = true
			}
		}
		allowed = next
	}
	if len(allowed) == 0 {
		return nil, fault("resource", "empty resource intersection")
	}
	list := []string{}
	for account := range allowed {
		list = append(list, account)
	}
	sort.Strings(list)
	return json.Marshal(struct {
		Accounts []string `json:"accounts"`
	}{list})
}
func (v02ResourcePolicy) Check(_ context.Context, r AuthorizationRequest, raw json.RawMessage) error {
	if r.Kind == RuntimeControl {
		return nil
	}
	var spec struct {
		Accounts []string `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return err
	}
	var args struct {
		Account string `json:"account"`
	}
	if err := json.Unmarshal(r.Arguments, &args); err != nil {
		return err
	}
	for _, account := range spec.Accounts {
		if account == args.Account {
			return nil
		}
	}
	return fault("resource", "account is outside the effective intersection")
}
func TestV02ResourceIntersectionEnforcedAtGateway(t *testing.T) {
	for _, account := range []string{"a", "b"} {
		t.Run(account, func(t *testing.T) {
			leaf := orchestrationV02Leaf()
			root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
			ref := ToolRef{"account_query", "1"}
			root.Tools = []ToolRef{ref}
			leaf.Tools = []ToolRef{ref}
			root.ResourceLimits = json.RawMessage(`{"accounts":["a","b"]}`)
			leaf.ResourceLimits = json.RawMessage(`{"accounts":["a"]}`)
			var executed atomic.Int32
			tool := ToolFunc{Spec: ToolDefinition{Name: ref.Name, Version: ref.Version, Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","properties":{"account":{"type":"string"}},"required":["account"],"additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
				executed.Add(1)
				return ToolResult{Text: "authorized account"}, nil
			}}
			var childCalls atomic.Int32
			childModel := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				if childCalls.Add(1) == 1 {
					return orchestrationV02Response(orchestrationV02Call("account", ref.Name, map[string]string{"account": account})), nil
				}
				return orchestrationV02Final("query complete"), nil
			})
			cfg := EngineConfig{Models: map[string]Model{"root": treeSecurityV02SpawnThenJoin(leaf), "leaf": childModel}, Tools: []Tool{tool}}
			cfg.ResourcePolicy = v02ResourcePolicy{}
			e, s := orchestrationV02Engine(t, cfg, root, leaf)
			h := start(t, s, Input{Goal: "intersect resources", Budget: orchestrationV02Budget()})
			end := await(t, h)
			if end.Run.State != Completed {
				t.Fatal(end.Run.State, end.Run.Reason)
			}
			st := orchestrationV02Snapshot(t, e)
			child := treeSecurityV02Child(t, st, h.RunID())
			if string(child.Grant.Resources) != `{"accounts":["a"]}` {
				t.Fatal("resource grant broadened", string(child.Grant.Resources))
			}
			want := int32(0)
			if account == "a" {
				want = 1
			}
			if executed.Load() != want {
				t.Fatal("resource policy was bypassed", executed.Load())
			}
			if account == "b" && child.Reason != ReasonDenied {
				t.Fatal("denied resource was not recorded", child.State, child.Reason)
			}
		})
	}
	p := v02ResourcePolicy{}
	if _, err := p.Intersect(json.RawMessage(`{"unknown":true}`), nil, nil); err == nil {
		t.Fatal("unknown constraint dialect accepted")
	}
}
func TestV02MicroArtifactReadIsVisibleButSameScopeIsNotEnough(t *testing.T) {
	c, _, _ := contextTestController(t, "")
	artifacts := &contextArtifactFixture{}
	c.engine.cfg.Artifacts = artifacts
	caps := contextTestCaps()
	caps.ContextWindowTokens = 7000
	c.engine.cfg.ModelCapabilities["main"] = caps
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.Messages = contextTestHistory()
		r.Definition.Tools = []ToolRef{{"read_artifact", "1"}}
		st.Runs[r.ID] = r
		c.run = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gateway, err := newToolGateway(runtimeTools(), AuthorizerFunc(allowAll), c.engine.cfg.Clock, c.engine.cfg.IDs, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.engine.gateway = gateway
	req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512, Messages: clone(c.run.Messages)}
	handled, err := c.prepareMainContext(&req)
	if err != nil || handled {
		t.Fatal("micro projection failed", handled, err)
	}
	st, _ := c.state()
	view := st.ContextViews[c.run.ContextViewID]
	a := view.Replacements["t1"].Artifacts[0]
	call := orchestrationV02Call("read", "read_artifact", map[string]any{"id": a.ID, "length": 40})
	op, err := gateway.prepare(context.Background(), c.run, call)
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.engine.readArtifact(context.Background(), c.run, op)
	if err != nil || len(result.JSON) == 0 {
		t.Fatal("projected manifest is not readable", err)
	}
	// A later summary can cover this exchange without explicitly citing its
	// archived body. The current, validated replacement is still a run-local
	// capability; a random artifact in the same scope is not.
	if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		v := st.ContextViews[c.run.ContextViewID]
		v.CoveredMessageIDs = []MessageID{"a1", "t1", "t2"}
		v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "historical first exchange"}
		st.ContextViews[v.ID] = v
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.engine.readArtifact(context.Background(), c.run, op); err != nil {
		t.Fatal("covered archived body lost its validated reference", err)
	}
	secret, err := artifacts.Put(context.Background(), c.run.Scope, "text/plain", []byte("same scope, different task secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error { st.Artifacts[secret.ID] = secret; return nil }); err != nil {
		t.Fatal(err)
	}
	call = orchestrationV02Call("private", "read_artifact", map[string]any{"id": secret.ID})
	op, err = gateway.prepare(context.Background(), c.run, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.engine.readArtifact(context.Background(), c.run, op); err == nil || asRuntimeError(err, "").Code != "capability" {
		t.Fatal("same-scope artifact escaped the run grant", err)
	}
	call = orchestrationV02Call("range", "read_artifact", map[string]any{"id": a.ID, "offset": a.Size + 1})
	op, err = gateway.prepare(context.Background(), c.run, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.engine.readArtifact(context.Background(), c.run, op); err == nil {
		t.Fatal("out of range read accepted")
	}
}
func TestV02UnknownExposureWithoutTokenLimitStillRecordsDebt(t *testing.T) {
	st, _, leaf, _, now := budgetTestTree(t, Budget{ModelRequests: 3})
	if err := budgetTestAdmit(&st, leaf, "unknown-free", 10, 20, now); err != nil {
		t.Fatal(err)
	}
	if err := budgetSettleRequest(&st, leaf, "unknown-free", Usage{InputTokens: 2, Unknown: true}); err != nil {
		t.Fatal(err)
	}
	if err := budgetTestAdmit(&st, leaf, "explicit-resume", 1, 1, now); err != nil {
		t.Fatal("unlimited token policy should not pretend an exact balance is required", err)
	}
	account := st.BudgetAccounts[leaf.ID]
	if !account.UnknownExposure || account.ReservedTokens < 28 || account.Counters.Usage.InputTokens != 2 {
		t.Fatal("unknown debt was erased", account)
	}
}
func TestV02ProviderContextWindowFailurePausesWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		calls.Add(1)
		return ModelResponse{Usage: Usage{InputTokens: 3, Unknown: true}}, fault("context_window_exceeded", "verified provider code")
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": model}}, AgentDefinition{})
	h := start(t, s, Input{Goal: "do not retry uncertain provider charges"})
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonContext || calls.Load() != 1 {
		t.Fatal(b.Run.State, b.Run.Reason, calls.Load())
	}
	st, _ := e.cfg.Store.Load(context.Background())
	account := st.BudgetAccounts[h.RunID()]
	if !account.UnknownExposure || account.Counters.Usage.InputTokens != 3 {
		t.Fatal("provider exposure lost", account)
	}
}
func TestV02ByteBoundsRejectBeforeSideEffects(t *testing.T) {
	for _, kind := range []string{"history", "state", "request"} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			cfg := EngineConfig{Models: map[string]Model{"main": ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				calls.Add(1)
				return ModelResponse{Complete: true, Text: "done"}, nil
			})}}
			switch kind {
			case "history":
				cfg.Limits.MaxHistoryBytes = 64
			case "state":
				cfg.Limits.MaxStateBytes = 3000
			case "request":
				cfg.Limits.MaxRequestBytes = 64
			}
			_, s := newTestEngine(t, cfg, AgentDefinition{})
			h, err := s.Start(context.Background(), Input{Goal: strings.Repeat("bounded input ", 100)})
			if kind == "request" {
				if err != nil {
					t.Fatal(err)
				}
				b := await(t, h)
				if b.Run.State != Suspended || b.Run.Reason != ReasonContext {
					t.Fatal(b.Run.State, b.Run.Reason)
				}
			} else if err == nil {
				t.Fatal("oversized atomic admission succeeded")
			}
			if calls.Load() != 0 {
				t.Fatal("model called before byte admission", calls.Load())
			}
		})
	}
}
func TestV02BuiltinNestedSchemasAndReservedNames(t *testing.T) {
	g, err := newToolGateway(runtimeTools(), AuthorizerFunc(allowAll), realClock{}, randomIDs{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	run := Run{ID: "root", Scope: testScope, Definition: AgentDefinition{Tools: []ToolRef{{"spawn_agent", "1"}}}}
	for _, args := range []string{`{"role":{"id":"leaf","version":"1"},"task":"task","budget":{"new_allowance":true}}`, `{"role":{"id":"leaf","version":"1"},"task":"task","evidence":[{"id":"artifact","fake_scope":"root"}]}`} {
		if _, err = g.prepare(context.Background(), run, ToolCall{ID: "bad", Name: "spawn_agent", Arguments: json.RawMessage(args)}); err == nil {
			t.Fatal("unknown nested control field accepted", args)
		}
	}
	tool := ToolFunc{Spec: ToolDefinition{Name: "spawn_agent", Version: "custom", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object"}`)}}
	if e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Tools: []Tool{tool}}); err == nil {
		_ = e.Close(context.Background())
		t.Fatal("host overrode reserved runtime action")
	}
}

// A forked child that follows a parent's "stored as artifact" reference must
// be able to read it: the parent's artifacts are inherited evidence for the
// descendant, while unrelated same-scope artifacts stay private.
func TestV02DescendantReadsAncestorArtifacts(t *testing.T) {
	c, _, _ := contextTestController(t, "")
	artifacts := &contextArtifactFixture{}
	c.engine.cfg.Artifacts = artifacts
	caps := contextTestCaps()
	caps.ContextWindowTokens = 7000
	c.engine.cfg.ModelCapabilities["main"] = caps
	var parent Artifact
	var child Run
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.Messages = contextTestHistory()
		r.Definition.Tools = []ToolRef{{"read_artifact", "1"}}
		var err error
		parent, err = artifacts.Put(context.Background(), r.Scope, "text/plain", []byte("parent evidence"))
		if err != nil {
			return err
		}
		st.Artifacts[parent.ID] = parent
		// The parent received the artifact inside a tool message.
		r.Messages = append(r.Messages, Message{ID: "t-parent", Role: "tool", Artifacts: []Artifact{parent}})
		r.Messages[len(r.Messages)-1].OperationID = "op-parent"
		st.Runs[r.ID] = r
		// A forked child in the same scope/tree, with no artifact of its own.
		child = clone(r)
		child.ID = "run-child"
		child.ParentRunID = r.ID
		child.RootRunID = r.ID
		child.Messages = []Message{{ID: "c1", Role: "user", Text: "stored as artifact " + parent.ID}}
		child.Operations = nil
		child.Queue = nil
		child.State = Running
		st.Runs[child.ID] = child
		st.AgentLinks[child.ID] = AgentLink{ParentRunID: r.ID, ChildRunID: child.ID}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gateway, err := newToolGateway(runtimeTools(), AuthorizerFunc(allowAll), c.engine.cfg.Clock, c.engine.cfg.IDs, 0)
	if err != nil {
		t.Fatal(err)
	}
	c.engine.gateway = gateway
	call := orchestrationV02Call("read", "read_artifact", map[string]any{"id": parent.ID, "length": 64})
	op, err := gateway.prepare(context.Background(), child, call)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.engine.readArtifact(context.Background(), child, op)
	if err != nil || len(res.JSON) == 0 {
		t.Fatalf("descendant could not read the ancestor's artifact: %v", err)
	}
	// An unrelated same-scope artifact remains invisible to the child.
	secret, err := artifacts.Put(context.Background(), child.Scope, "text/plain", []byte("other task"))
	if err != nil {
		t.Fatal(err)
	}
	if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error { st.Artifacts[secret.ID] = secret; return nil }); err != nil {
		t.Fatal(err)
	}
	call = orchestrationV02Call("private", "read_artifact", map[string]any{"id": secret.ID})
	op, err = gateway.prepare(context.Background(), child, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.engine.readArtifact(context.Background(), child, op); err == nil || asRuntimeError(err, "").Code != "capability" {
		t.Fatal("unrelated artifact leaked to the descendant", err)
	}
}
