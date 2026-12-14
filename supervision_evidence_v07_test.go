package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func supervisionV07Verdicts() []Verdict {
	return []Verdict{
		{Kind: Pass, Reason: "old pass 原文", Evidence: []string{"old proof"}},
		{Kind: Retry, Reason: "unresolved retry", Checklist: []string{"retry check"}},
		{Kind: Pass, Reason: "middle pass"},
		{Kind: Replan, Reason: "unresolved replan"},
		{Kind: NeedInput, Reason: "still needs input"},
		{Kind: Pass, Reason: "recent pass"},
		{Kind: Unachievable, Reason: "unresolved impossibility"},
	}
}

func TestSupervisionEvidenceV07ConservativeProjection(t *testing.T) {
	for _, tc := range []struct {
		recent  int
		indices []int
	}{{0, []int{0, 1, 2, 3, 4, 5, 6}}, {1, []int{1, 3, 4, 5, 6}}, {2, []int{1, 2, 3, 4, 5, 6}}, {100, []int{0, 1, 2, 3, 4, 5, 6}}} {
		t.Run(fmt.Sprint(tc.recent), func(t *testing.T) {
			r := Run{ID: "projection", Scope: testScope, Definition: AgentDefinition{SupervisionHistoryRecent: tc.recent}, Verdicts: supervisionV07Verdicts()}
			before := digest(r)
			active, locator, err := supervisionEvidenceHistory(r)
			if err != nil || len(active) != len(tc.indices) {
				t.Fatal(active, locator, err)
			}
			for i, index := range tc.indices {
				if !reflect.DeepEqual(active[i], r.Verdicts[index]) {
					t.Fatal("projection removed/reordered/mutated evidence", active)
				}
			}
			if tc.recent == 0 {
				if locator != nil {
					t.Fatal("legacy behavior gained a locator")
				}
			} else {
				data, _ := json.Marshal(r.Verdicts)
				if locator.RunID != r.ID || locator.Scope != r.Scope || locator.Total != len(r.Verdicts) || locator.Digest != gatewayDigest(data) || locator.PolicyVersion != VerdictHistoryPolicyVersion {
					t.Fatal("locator is not bound to complete canonical history", locator)
				}
			}
			active[0].Reason = "mutated"
			for i := range active {
				if len(active[i].Checklist) > 0 {
					active[i].Checklist[0] = "mutated"
				}
			}
			if before != digest(r) {
				t.Fatal("projection aliases or changed canonical verdicts")
			}
		})
	}
	for _, verdicts := range [][]Verdict{nil, {}} {
		r := Run{ID: "empty", Scope: testScope, Definition: AgentDefinition{SupervisionHistoryRecent: 1}, Verdicts: verdicts}
		active, locator, err := supervisionEvidenceHistory(r)
		if err != nil || len(active) != 0 || locator.Total != 0 || locator.Digest != gatewayDigest([]byte("[]")) {
			t.Fatal("empty frozen history is not stable", active, locator, err)
		}
	}
}

func supervisionV07Fixture(t *testing.T) (*Engine, Run, VerdictHistoryLocator) {
	t.Helper()
	e, _ := newTestEngine(t, EngineConfig{}, AgentDefinition{SupervisionHistoryRecent: 2})
	r := Run{ID: "history-run", SegmentID: "history-segment", Scope: testScope, Definition: clone(e.definitions[defKey("agent", "1")]), State: Running, Verdicts: supervisionV07Verdicts(), Budget: Budget{ToolOperations: 1000, ModelRequests: 1000}}
	r.ExecutionEpoch = 1
	r.Grant = e.rootGrant(r)
	r.GrantID = r.Grant.ID
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		st.Runs[r.ID] = r
		st.Grants[r.GrantID] = r.Grant
		initBudgetAccount(st, r, e.cfg.Clock.Now())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, history, err := supervisionEvidenceHistory(r)
	if err != nil {
		t.Fatal(err)
	}
	return e, r, *history
}

func supervisionV07Args(h VerdictHistoryLocator, offset int64, length int) map[string]any {
	args := map[string]any{"run_id": h.RunID, "total": h.Total, "digest": h.Digest, "policy_version": h.PolicyVersion, "offset": offset}
	if length > 0 {
		args["length"] = length
	}
	return args
}

func supervisionV07Prepare(t *testing.T, e *Engine, r Run, args map[string]any, admit bool) (Operation, error) {
	t.Helper()
	op, err := e.gateway.preparePurpose(context.Background(), r, orchestrationV02Call("history-read", "read_verdicts", args), "verification")
	if err != nil || !admit {
		return op, err
	}
	err = e.cfg.Store.Update(context.Background(), func(st *State) error {
		current := st.Runs[r.ID]
		if err := budgetAdmitOperation(st, current, op.ID, true); err != nil {
			return err
		}
		st.Operations[op.ID] = op
		current.Operations = append(current.Operations, op.ID)
		current.Counters.ToolOperations++
		st.Runs[current.ID] = current
		return nil
	})
	return op, err
}

func supervisionV07Read(t *testing.T, e *Engine, r Run, args map[string]any) (ToolResult, error) {
	t.Helper()
	op, err := supervisionV07Prepare(t, e, r, args, true)
	if err != nil {
		return ToolResult{}, err
	}
	return e.readVerdicts(context.Background(), r, op)
}

func TestSupervisionEvidenceV07HistoryReconstructionAndUTF8(t *testing.T) {
	e, r, locator := supervisionV07Fixture(t)
	want, _ := json.Marshal(r.Verdicts)
	var rebuilt []byte
	for offset := int64(0); ; {
		// One-byte pages also exercise split multi-byte UTF-8 and JSON syntax.
		result, err := supervisionV07Read(t, e, r, supervisionV07Args(locator, offset, 1))
		if err != nil {
			t.Fatal(err)
		}
		var page verdictReadRange
		if err := json.Unmarshal(result.JSON, &page); err != nil {
			t.Fatal(err)
		}
		if page.VerdictHistoryLocator != locator || page.Size != int64(len(want)) || page.Offset != offset || page.Bytes != 1 || page.NextOffset != offset+1 {
			t.Fatal("lost range or frozen prefix provenance", page)
		}
		part := []byte(page.Data)
		if page.Encoding == "base64" {
			part, err = base64.StdEncoding.DecodeString(page.Data)
			if err != nil {
				t.Fatal(err)
			}
		} else if page.Encoding != "utf8" {
			t.Fatal("unknown page encoding", page)
		}
		rebuilt = append(rebuilt, part...)
		if page.EOF {
			break
		}
		offset = page.NextOffset
	}
	var verdicts []Verdict
	if !bytes.Equal(rebuilt, want) || gatewayDigest(rebuilt) != locator.Digest || json.Unmarshal(rebuilt, &verdicts) != nil || !reflect.DeepEqual(verdicts, r.Verdicts) {
		t.Fatal("historical verdicts cannot be completely reconstructed", string(rebuilt))
	}
	result, err := supervisionV07Read(t, e, r, supervisionV07Args(locator, int64(len(want)), 1))
	var eof verdictReadRange
	if err != nil || json.Unmarshal(result.JSON, &eof) != nil || !eof.EOF || eof.Bytes != 0 || eof.Data != "" {
		t.Fatal("invalid exact EOF page", eof, err)
	}
	op, err := supervisionV07Prepare(t, e, r, supervisionV07Args(locator, 0, 10), true)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := e.cfg.Store.Load(context.Background())
	if _, err = e.readVerdicts(context.Background(), r, op); err != nil {
		t.Fatal(err)
	}
	after, _ := e.cfg.Store.Load(context.Background())
	if digest(before) != digest(after) {
		t.Fatal("read mutated the canonical store")
	}
}

func TestSupervisionEvidenceV07FrozenPrefixStaleness(t *testing.T) {
	for _, mutation := range []string{"append", "change-reason", "change-evidence", "reorder", "truncate"} {
		t.Run(mutation, func(t *testing.T) {
			e, r, locator := supervisionV07Fixture(t)
			op, err := supervisionV07Prepare(t, e, r, supervisionV07Args(locator, 0, 65536), true)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
				current := st.Runs[r.ID]
				switch mutation {
				case "append":
					current.Verdicts = append(current.Verdicts, Verdict{Kind: Pass, Reason: "new independent check"})
				case "change-reason":
					current.Verdicts[0].Reason = "changed"
				case "change-evidence":
					current.Verdicts[0].Evidence[0] = "changed"
				case "reorder":
					current.Verdicts[0], current.Verdicts[1] = current.Verdicts[1], current.Verdicts[0]
				case "truncate":
					current.Verdicts = current.Verdicts[:len(current.Verdicts)-1]
				}
				st.Runs[r.ID] = current
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			result, err := e.readVerdicts(context.Background(), r, op)
			if mutation != "append" {
				if err == nil || asRuntimeError(err, "").Code != "verdict_history" || len(result.JSON) != 0 {
					t.Fatal("stale frozen source was readable", result, err)
				}
				return
			}
			var page verdictReadRange
			original, _ := json.Marshal(r.Verdicts)
			if err != nil || json.Unmarshal(result.JSON, &page) != nil || page.Data != string(original) || page.Total != len(r.Verdicts) || !page.EOF {
				t.Fatal("suffix append changed frozen source", page, err)
			}
		})
	}
}

func TestSupervisionEvidenceV07CapabilityAndLedgerBoundaries(t *testing.T) {
	for _, tc := range []string{"foreign-run", "foreign-scope", "disabled", "grant-revoked", "definition-revoked", "lease-changed", "no-ledger", "no-budget", "unlisted", "settled", "stopped", "terminated", "tamper-arguments", "host-denied", "wrong-kind", "wrong-effect"} {
		t.Run(tc, func(t *testing.T) {
			e, r, locator := supervisionV07Fixture(t)
			args := supervisionV07Args(locator, 0, 1024)
			if tc == "foreign-run" {
				args["run_id"] = "another-run-in-the-same-scope"
				if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
					other := clone(r)
					other.ID = "another-run-in-the-same-scope"
					other.Verdicts[0].Reason = "foreign secret"
					st.Runs[other.ID] = other
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			op, err := supervisionV07Prepare(t, e, r, args, tc != "no-ledger")
			if err != nil {
				t.Fatal(err)
			}
			if tc == "tamper-arguments" {
				op.Arguments = json.RawMessage(`{"run_id":"another-run"}`)
			}
			if tc == "wrong-kind" {
				op.Kind = ExternalOperation
			}
			if tc == "wrong-effect" {
				op.Effect = Idempotent
			}
			if tc == "host-denied" {
				e.gateway.auth = AuthorizerFunc(func(context.Context, AuthorizationRequest) (AuthorizationDecision, error) {
					return AuthorizationDecision{Decision: Deny}, nil
				})
			}
			if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
				current := st.Runs[r.ID]
				switch tc {
				case "foreign-scope":
					current.Scope.Subject = "other"
				case "disabled":
					current.Definition.SupervisionHistoryRecent = 0
				case "grant-revoked":
					current.Grant.Tools = nil
				case "definition-revoked":
					current.Definition.Tools = nil
				case "lease-changed":
					current.ExecutionEpoch++
				case "no-budget":
					account := st.BudgetAccounts[r.ID]
					delete(account.Operations, op.ID)
					st.BudgetAccounts[r.ID] = account
				case "unlisted":
					current.Operations = nil
				case "settled":
					stored := st.Operations[op.ID]
					stored.State = Succeeded
					st.Operations[op.ID] = stored
				case "stopped":
					st.StopIntents[r.ID] = "pause"
				case "terminated":
					current.State = Completed
				}
				st.Runs[r.ID] = current
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			result, err := e.readVerdicts(context.Background(), r, op)
			if err == nil || len(result.JSON) != 0 {
				t.Fatal("read bypassed run authority, budget or operation ledger", result, err)
			}
		})
	}
}

func TestSupervisionEvidenceV07RuntimeRegistrationAndRanges(t *testing.T) {
	e, r, locator := supervisionV07Fixture(t)
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"negative-offset", func(a map[string]any) { a["offset"] = -1 }},
		{"zero-length", func(a map[string]any) { a["length"] = 0 }},
		{"oversize-length", func(a map[string]any) { a["length"] = 65537 }},
		{"negative-total", func(a map[string]any) { a["total"] = -1 }},
		{"wrong-policy", func(a map[string]any) { a["policy_version"] = "unknown" }},
		{"bad-digest", func(a map[string]any) { a["digest"] = "forged" }},
		{"unknown-property", func(a map[string]any) { a["scope"] = testScope }},
		{"past-eof", func(a map[string]any) { a["offset"] = 1 << 30 }},
		{"future-prefix", func(a map[string]any) { a["total"] = locator.Total + 1 }},
		{"wrong-digest", func(a map[string]any) { a["digest"] = strings.Repeat("0", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := supervisionV07Args(locator, 0, 1024)
			tc.change(args)
			result, err := supervisionV07Read(t, e, r, args)
			if err == nil || len(result.JSON) != 0 {
				t.Fatal("invalid schema/range/prefix accepted", result, err)
			}
		})
	}
	e.cfg.Limits.MaxArtifactReadBytes = 8
	if result, err := supervisionV07Read(t, e, r, supervisionV07Args(locator, 0, 9)); err == nil || len(result.JSON) != 0 {
		t.Fatal("runtime byte bound bypassed", result, err)
	}
	e.cfg.Limits.MaxArtifactReadBytes = 65536
	op, err := supervisionV07Prepare(t, e, r, supervisionV07Args(locator, 0, 10), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.gateway.execute(context.Background(), r, op); err == nil || asRuntimeError(err, "").Code != "runtime_dispatch" {
		t.Fatal("external Execute bypassed the runtime controller", err)
	}
	for _, tool := range runtimeTools() {
		if tool.Definition().Name == "read_verdicts" {
			if tool.Definition().Effect != ReadOnly {
				t.Fatal("runtime history tool is not read-only")
			}
			if _, err := tool.Execute(context.Background(), ToolExecution{}); err == nil {
				t.Fatal("raw exported Tool.Execute returned history")
			}
		}
	}
	legacy := AgentDefinition{}
	addRuntimeRefs(&legacy, false)
	if refAllowed(ToolRef{"read_verdicts", "1"}, legacy.Tools) {
		t.Fatal("legacy definition gained history authority")
	}
	legacy = AgentDefinition{SupervisionHistoryRecent: 1}
	addRuntimeRefs(&legacy, false)
	addRuntimeRefs(&legacy, false)
	if len(legacy.Tools) != 1 || legacy.Tools[0] != (ToolRef{"read_verdicts", "1"}) {
		t.Fatal("opt-in runtime ref missing or duplicated", legacy.Tools)
	}
	reserved := ToolFunc{Spec: ToolDefinition{Name: "read_verdicts", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object"}`)}}
	if _, err := NewEngine(EngineConfig{Models: map[string]Model{"main": finalModel("unused")}, Tools: []Tool{reserved}}); err == nil {
		t.Fatal("host can override reserved runtime history reader")
	}
}

// The end-to-end tests below use only deterministic local ModelFunc fixtures.
// They do not contact any external model or reuse a cached passing verdict.
func TestSupervisionEvidenceV07IndependentModelHistoryChecks(t *testing.T) {
	for _, mode := range []string{"allow", "approval", "deny", "budget"} {
		t.Run(mode, func(t *testing.T) {
			var mainCalls, reviews, authChecks, returned atomic.Int32
			var frozen VerdictHistoryLocator
			var expected []Verdict
			main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				n := mainCalls.Add(1)
				if n <= 3 {
					return orchestrationV02Response(orchestrationV02Call(fmt.Sprintf("fact-%d", n), "fact", map[string]any{})), nil
				}
				return ModelResponse{Complete: true, Text: "final answer still needs fresh verification"}, nil
			})
			super := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				reviews.Add(1)
				if req.Purpose != "supervisor" || req.Model != "independent" || len(req.Messages) != 1 {
					return ModelResponse{}, fmt.Errorf("not isolated independent supervision")
				}
				var bundle EvidenceBundle
				if err := json.Unmarshal([]byte(req.Messages[0].Text), &bundle); err != nil {
					return ModelResponse{}, err
				}
				if bundle.History == nil || bundle.History.RunID != req.RunID || bundle.History.PolicyVersion != VerdictHistoryPolicyVersion {
					return ModelResponse{}, fmt.Errorf("missing frozen history locator")
				}
				found := false
				for _, schema := range req.Tools {
					if schema.Name == "read_verdicts" && schema.Version == "1" && json.Valid(schema.Schema) {
						found = true
					}
				}
				if !found {
					return ModelResponse{}, fmt.Errorf("runtime history schema not discoverable by verifier")
				}
				if bundle.Operation != nil {
					if bundle.Operation.Tool.Name != "fact" || bundle.Operation.State != Succeeded || !bundle.Operation.Observed || bundle.Operation.Result.Text != "complete operation evidence" {
						return ModelResponse{}, fmt.Errorf("operation evidence lost or substituted")
					}
					verdict := Verdict{Kind: Pass, Reason: fmt.Sprintf("independently checked operation %d", len(expected)+1)}
					expected = append(expected, verdict)
					b, _ := json.Marshal(verdict)
					return ModelResponse{Complete: true, JSON: b}, nil
				}
				if bundle.Final == "" || len(bundle.Previous) != 1 || !reflect.DeepEqual(bundle.Previous[0], expected[2]) || bundle.History.Total != 3 {
					return ModelResponse{}, fmt.Errorf("recent Pass projection or final evidence incorrect: %+v", bundle)
				}
				if len(bundle.Checks) == 0 {
					frozen = *bundle.History
					return orchestrationV02Response(orchestrationV02Call("verify-history", "read_verdicts", supervisionV07Args(frozen, 0, 4096))), nil
				}
				if len(bundle.Checks) != 1 || *bundle.History != frozen {
					return ModelResponse{}, fmt.Errorf("verification changed frozen history")
				}
				op := bundle.Checks[0]
				if op.Purpose != "verification" || op.Kind != RuntimeControl || op.State != Succeeded || !op.Observed || op.Effect != ReadOnly || op.Result.Unknown || op.Result.Error != nil {
					return ModelResponse{}, fmt.Errorf("history did not pass operation ledger: %+v", op)
				}
				var page verdictReadRange
				if err := json.Unmarshal(op.Result.JSON, &page); err != nil {
					return ModelResponse{}, err
				}
				var all []Verdict
				if !page.EOF || page.Encoding != "utf8" || gatewayDigest([]byte(page.Data)) != frozen.Digest || json.Unmarshal([]byte(page.Data), &all) != nil || !reflect.DeepEqual(all, expected) {
					return ModelResponse{}, fmt.Errorf("complete canonical history did not reach independent verifier")
				}
				return ModelResponse{Complete: true, JSON: json.RawMessage(`{"kind":"pass","reason":"fresh final check after complete history recovery"}`)}, nil
			})
			fact := ToolFunc{Spec: ToolDefinition{Name: "fact", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
				return ToolResult{Text: "complete operation evidence"}, nil
			}}
			cfg := EngineConfig{Models: map[string]Model{"main": main, "independent": super}, Tools: []Tool{fact}, Authorizer: AuthorizerFunc(func(_ context.Context, req AuthorizationRequest) (AuthorizationDecision, error) {
				decision := Allow
				if req.Tool.Name == "read_verdicts" {
					authChecks.Add(1)
					if req.Effect != ReadOnly || req.Kind != RuntimeControl || req.Purpose != "verification" || req.Scope != testScope {
						t.Error("history lost trusted authorization metadata", req)
					}
					if mode == "approval" {
						decision = RequireApproval
					}
					if mode == "deny" {
						decision = Deny
					}
				}
				return AuthorizationDecision{Decision: decision, PolicyRevision: "history-v07"}, nil
			}), Faults: func(point FaultPoint, op Operation) error {
				if op.Tool.Name == "read_verdicts" && point == AfterToolReturn {
					returned.Add(1)
					if op.State != Prepared || op.Kind != RuntimeControl || op.Purpose != "verification" {
						t.Error("runtime read bypassed expected ledger state", op)
					}
				}
				return nil
			}}
			e, session := newTestEngine(t, cfg, AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "independent", SupervisionHistoryRecent: 1, Tools: []ToolRef{{"fact", "1"}}})
			toolBudget := 8
			if mode == "budget" {
				toolBudget = 3
			}
			h := start(t, session, Input{Goal: "freshly verify every action and final", Budget: Budget{ToolOperations: toolBudget, ModelRequests: 16}})
			boundary := await(t, h)
			if mode == "approval" {
				if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonApproval || returned.Load() != 0 {
					t.Fatal("history read bypassed required approval", boundary.Run)
				}
				var err error
				h, err = e.Signal(context.Background(), h.RunID(), Signal{ID: "approve-history", Kind: SignalApprove, Scope: testScope, RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint})
				if err != nil {
					t.Fatal(err)
				}
				boundary = await(t, h)
			}
			switch mode {
			case "deny", "budget":
				wantReason := ReasonSupervisor
				if mode == "budget" {
					wantReason = ReasonBudget
				}
				if boundary.Run.State != Suspended || boundary.Run.Reason != wantReason || boundary.Run.Result.Verification == "verified" || returned.Load() != 0 || len(boundary.Run.Verdicts) != 3 {
					t.Fatal("history checks bypassed denial/budget or reused previous Pass", boundary.Run)
				}
			default:
				if boundary.Run.State != Completed || boundary.Run.Result.Verification != "verified" || len(boundary.Run.Verdicts) != 4 || boundary.Run.Verdicts[3].Reason != "fresh final check after complete history recovery" || returned.Load() != 1 || reviews.Load() != 5 || authChecks.Load() < 3 {
					t.Fatal("final check was not genuinely independent", boundary.Run, reviews.Load(), authChecks.Load())
				}
				if boundary.Run.Counters.ToolOperations != 4 || boundary.Run.Counters.ModelRequests != 9 {
					t.Fatal("runtime history read was not budgeted", boundary.Run.Counters)
				}
			}
			if mainCalls.Load() != 4 {
				t.Fatal("main/final rerun unexpectedly", mainCalls.Load())
			}
			ops, err := e.Operations(context.Background(), h.RunID(), testScope)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range ops {
				if op.Tool.Name != "read_verdicts" {
					continue
				}
				if op.GrantID != boundary.Run.GrantID || op.Scope != testScope || op.Authorization.PolicyRevision != "history-v07" {
					t.Fatal("history ledger authority changed", op)
				}
				if mode == "approval" && (op.Approval == nil || op.Approval.OperationID != op.ID || op.Approval.Digest != op.Digest) {
					t.Fatal("approval not bound to exact history check", op)
				}
			}
			st, _ := e.cfg.Store.Load(context.Background())
			account := st.BudgetAccounts[h.RunID()]
			if account.Counters.ToolOperations != boundary.Run.Counters.ToolOperations || len(account.Operations) != len(ops) {
				t.Fatal("tool budget ledger and run diverged", account, boundary.Run.Counters, ops)
			}
			for _, m := range boundary.Run.Messages {
				if m.ToolCallID == "verify-history" {
					t.Fatal("supervisor history read leaked into main history")
				}
			}
		})
	}
}

func TestSupervisionEvidenceV07CapacityNeverDropsObjections(t *testing.T) {
	for _, mode := range []string{"legacy-pass", "project-pass", "project-nonpass"} {
		t.Run(mode, func(t *testing.T) {
			var mainCalls, reviews atomic.Int32
			var previous []Verdict
			const actions = 6
			main := ModelFunc(func(_ context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				n := mainCalls.Add(1)
				if mode != "project-nonpass" && n <= actions {
					return orchestrationV02Response(orchestrationV02Call(fmt.Sprintf("bounded-%d", n), "fact", map[string]any{})), nil
				}
				return ModelResponse{Complete: true, Text: "candidate answer"}, nil
			})
			super := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				reviews.Add(1)
				var b EvidenceBundle
				if err := json.Unmarshal([]byte(req.Messages[0].Text), &b); err != nil {
					return ModelResponse{}, err
				}
				if mode == "legacy-pass" {
					if b.History != nil || !reflect.DeepEqual(b.Previous, previous) {
						return ModelResponse{}, fmt.Errorf("legacy evidence behavior changed")
					}
				} else if mode == "project-nonpass" {
					if !reflect.DeepEqual(b.Previous, previous) && !(len(b.Previous) == 0 && len(previous) == 0) {
						return ModelResponse{}, fmt.Errorf("projection erased an unresolved objection")
					}
				} else if len(previous) > 0 && (len(b.Previous) != 1 || !reflect.DeepEqual(b.Previous[0], previous[len(previous)-1])) {
					return ModelResponse{}, fmt.Errorf("bounded projection did not retain exactly the latest Pass")
				}
				v := Verdict{Kind: Pass, Reason: strings.Repeat("independent canonical rationale ", 250)}
				if mode == "project-nonpass" {
					v.Kind = Replan
				}
				previous = append(previous, v)
				raw, _ := json.Marshal(v)
				return ModelResponse{Complete: true, JSON: raw}, nil
			})
			fact := ToolFunc{Spec: ToolDefinition{Name: "fact", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
				return ToolResult{Text: "actual observation"}, nil
			}}
			cfg := EngineConfig{Models: map[string]Model{"main": main, "super": super}, Tools: []Tool{fact}, EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"super": {ContextWindowTokens: 6000, MaxOutputTokens: 512, ProtocolFingerprint: "fixture-json-v1"}}}}
			def := AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "super", MaxCorrections: 16, Tools: []ToolRef{{"fact", "1"}}}
			if mode != "legacy-pass" {
				def.SupervisionHistoryRecent = 1
			}
			e, s := newTestEngine(t, cfg, def)
			h := start(t, s, Input{Goal: "preserve every canonical objection"})
			boundary := await(t, h)
			if mode == "project-pass" {
				if boundary.Run.State != Completed || boundary.Run.Result.Verification != "verified" || reviews.Load() != actions+1 || len(boundary.Run.Verdicts) != actions+1 {
					t.Fatal("bounded active Pass evidence did not fit or final verifier was bypassed", boundary.Run, reviews.Load())
				}
			} else {
				if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonContext || boundary.Run.Result.Verification == "verified" || reviews.Load() < 1 || int(reviews.Load()) != len(boundary.Run.Verdicts) {
					t.Fatal("oversized evidence did not pause conservatively", boundary.Run, reviews.Load())
				}
				if !reflect.DeepEqual(previous, boundary.Run.Verdicts) {
					t.Fatal("capacity handling changed canonical verdicts")
				}
				if mode == "project-nonpass" {
					active, _, err := supervisionEvidenceHistory(boundary.Run)
					if err != nil || !reflect.DeepEqual(active, boundary.Run.Verdicts) {
						t.Fatal("capacity pause discarded non-Pass evidence", active, err)
					}
				}
			}
			requests, err := e.Requests(context.Background(), h.RunID(), testScope)
			if err != nil {
				t.Fatal(err)
			}
			for _, record := range requests {
				if record.Request.Purpose != "supervisor" {
					continue
				}
				var b EvidenceBundle
				if err := json.Unmarshal([]byte(record.Request.Messages[0].Text), &b); err != nil {
					t.Fatal(err)
				}
				if mode != "legacy-pass" && b.History == nil {
					t.Fatal("saved request lost frozen history metadata")
				}
			}
		})
	}
}

func TestSupervisionEvidenceV07HostVerifierFreshFinalAndNonPass(t *testing.T) {
	var mainCalls, verified atomic.Int32
	var canonical []Verdict
	main := ModelFunc(func(_ context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		n := mainCalls.Add(1)
		if n <= 3 {
			return orchestrationV02Response(orchestrationV02Call(fmt.Sprintf("host-fact-%d", n), "fact", map[string]any{})), nil
		}
		return ModelResponse{Complete: true, Text: "fresh final candidate"}, nil
	})
	verifier := VerifierFunc(func(_ context.Context, b EvidenceBundle) (Verdict, error) {
		n := verified.Add(1)
		if b.History == nil || b.History.Total != len(canonical) {
			return Verdict{}, fmt.Errorf("host verifier did not receive full-history locator")
		}
		if n == 4 {
			if b.Operation != nil || b.Final != "fresh final candidate" || len(b.Previous) != 2 || b.Previous[0].Kind != Replan || b.Previous[1].Reason != "fresh operation 3" {
				return Verdict{}, fmt.Errorf("host final verifier lost unresolved objection or recent Pass: %+v", b)
			}
			v := Verdict{Kind: Pass, Reason: "fresh independent host final check"}
			canonical = append(canonical, v)
			return v, nil
		}
		if b.Operation == nil || !b.Operation.Observed || b.Operation.State != Succeeded {
			return Verdict{}, fmt.Errorf("operation is not complete structured evidence")
		}
		v := Verdict{Kind: Pass, Reason: fmt.Sprintf("fresh operation %d", n)}
		if n == 1 {
			v = Verdict{Kind: Replan, Reason: "unresolved objection must survive later Passes"}
		}
		canonical = append(canonical, v)
		// Mutating a supplied projection must not mutate canonical storage or the
		// locator captured in the actual model/verifier request.
		if len(b.Previous) > 0 {
			b.Previous[0].Reason = "mutated verifier input"
		}
		b.History.Digest = "mutated verifier input"
		return v, nil
	})
	fact := ToolFunc{Spec: ToolDefinition{Name: "fact", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Text: "complete structured evidence"}, nil
	}}
	_, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": main}, Tools: []Tool{fact}, Verifier: verifier}, AgentDefinition{Supervision: StrictSupervision, SupervisionHistoryRecent: 1, MaxCorrections: 5, Tools: []ToolRef{{"fact", "1"}}})
	boundary := await(t, start(t, s, Input{Goal: "host verification remains independent"}))
	if boundary.Run.State != Completed || boundary.Run.Result.Verification != "verified" || verified.Load() != 4 || !reflect.DeepEqual(boundary.Run.Verdicts, canonical) || len(boundary.Run.Verdicts) != 4 {
		t.Fatal("host verifier was cached, lost objections, or mutated canonical evidence", boundary.Run, verified.Load())
	}
}
