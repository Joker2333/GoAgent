package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func contextV04Policy() ContextPolicy {
	p := contextTestPolicy()
	p.ProtectionMode = ContextProtectionSettledExchange
	p.KeepRecentExchanges = 1
	return p
}

func contextV04Snapshot() ContextSnapshot {
	s := contextAutonomousSnapshot()
	s.Messages[0].Origin = "host_input"
	s.Messages[0].Text = "Immutable original goal and input"
	s.OperationObserved = map[OperationID]bool{}
	for id := range s.OperationStates {
		s.OperationObserved[id] = true
	}
	contextV04Refresh(&s)
	return s
}

func contextV04Refresh(s *ContextSnapshot) {
	s.SourceDigest = digest(s.Messages)
	s.Configuration = ContextConfiguration{}
	s.ConfigFingerprint = ""
}

func TestContextV04PolicyAndLegacyFingerprint(t *testing.T) {
	// This is the exact pre-v0.4 default policy encoding used in fingerprints.
	const legacy = `{"enabled":true,"trigger_percent":80,"target_percent":50,"headroom_tokens":1024,"keep_recent_turns":3,"max_summary_tokens":1024,"max_requests_per_cycle":2,"max_requests_per_run":8,"microcompact_threshold_bytes":8192,"microcompact_preview_bytes":512,"max_failures":3}`
	p, err := normalizeContextPolicy(DefaultContextPolicy(), contextTestCaps())
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil || string(b) != legacy {
		t.Fatalf("legacy policy fingerprint encoding changed: %s %v", b, err)
	}
	explicit := p
	explicit.ProtectionMode = ContextProtectionWholeUserTurn
	explicit, err = normalizeContextPolicy(explicit, contextTestCaps())
	if err != nil || digest(explicit) != digest(p) {
		t.Fatalf("explicit legacy mode changed fingerprint: %+v %v", explicit, err)
	}
	var oldPolicy ContextPolicy
	if err = json.Unmarshal([]byte(legacy), &oldPolicy); err != nil || digest(oldPolicy) != digest(p) {
		t.Fatalf("old policy cannot round trip: %v", err)
	}
	settled := p
	settled.ProtectionMode = ContextProtectionSettledExchange
	settled.KeepRecentTurns = 19
	settled, err = normalizeContextPolicy(settled, contextTestCaps())
	if err != nil || settled.KeepRecentExchanges != 3 || settled.KeepRecentTurns != 19 {
		t.Fatalf("exchange default coupled to user turns: %+v %v", settled, err)
	}
	s := contextV04Snapshot()
	if digest(contextConfiguration(s, settled)) == digest(contextConfiguration(s, p)) {
		t.Fatal("new strategy did not invalidate configuration fingerprint")
	}
	changed := settled
	changed.KeepRecentExchanges++
	if digest(contextConfiguration(s, changed)) == digest(contextConfiguration(s, settled)) {
		t.Fatal("exchange retention missing from fingerprint")
	}
	for _, bad := range []ContextPolicy{{ProtectionMode: "guess"}, {KeepRecentExchanges: -1}} {
		if _, err := normalizeContextPolicy(bad, contextTestCaps()); err == nil {
			t.Fatalf("accepted invalid new policy: %+v", bad)
		}
	}
}

func TestContextV04SettledModeIsExplicitAndIndependent(t *testing.T) {
	for _, keep := range []int{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprintf("keep-%d", keep), func(t *testing.T) {
			s := contextV04Snapshot()
			p := contextV04Policy()
			p.KeepRecentTurns = 99 // Must not control the opt-in exchange window.
			p.KeepRecentExchanges = keep
			before := digest(s.Messages)
			plan, err := (DefaultContextManager{}).Plan(s, p)
			if err != nil {
				t.Fatal(err)
			}
			if keep >= 4 {
				if plan.Action != "blocked" || plan.Compaction != nil || len(plan.ArtifactWrites) != 0 {
					t.Fatalf("too few complete exchanges lost protection: %+v", plan)
				}
			} else if plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(contextExchangeIDs(1, 4-keep)) {
				t.Fatalf("wrong retention or partial siblings: %+v", plan)
			}
			if digest(s.Messages) != before {
				t.Fatal("canonical source changed")
			}
			// Zero and explicit whole_user_turn retain the old real-user rule.
			for _, legacy := range []ContextProtectionMode{"", ContextProtectionWholeUserTurn} {
				p.ProtectionMode = legacy
				plan, err = (DefaultContextManager{}).Plan(s, p)
				if err != nil || plan.Action != "blocked" || plan.Compaction != nil {
					t.Fatalf("old user-turn behavior weakened: %+v %v", plan, err)
				}
			}
		})
	}
}

func TestContextV04SettledEligibilitySharedByMicroAndSemantic(t *testing.T) {
	cases := []struct {
		name   string
		change func(*ContextSnapshot)
	}{
		{"pinned decision", func(s *ContextSnapshot) { s.Messages[1].Pinned = true }},
		{"pinned sibling", func(s *ContextSnapshot) { s.Messages[3].Pinned = true }},
		{"snapshot pin", func(s *ContextSnapshot) { s.PinnedMessageIDs = []MessageID{"t1-2"} }},
		{"unsafe decision", func(s *ContextSnapshot) { s.UnsafeMessageIDs = []MessageID{"a1"} }},
		{"unsafe sibling", func(s *ContextSnapshot) { s.UnsafeMessageIDs = []MessageID{"t1-2"} }},
		{"unknown", func(s *ContextSnapshot) { s.OperationStates["o1-2"] = Unknown }},
		{"prepared", func(s *ContextSnapshot) { s.OperationStates["o1-2"] = Prepared }},
		{"inflight", func(s *ContextSnapshot) { s.OperationStates["o1-2"] = InFlight }},
		{"missing state", func(s *ContextSnapshot) { delete(s.OperationStates, "o1-2") }},
		{"future state", func(s *ContextSnapshot) { s.OperationStates["o1-2"] = "future" }},
		{"missing operation", func(s *ContextSnapshot) { s.Messages[3].OperationID = "" }},
		{"unobserved", func(s *ContextSnapshot) { s.OperationObserved["o1-2"] = false }},
		{"missing observation", func(s *ContextSnapshot) { delete(s.OperationObserved, "o1-2") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := contextV04Snapshot()
			tc.change(&s)
			contextV04Refresh(&s)
			p := contextV04Policy()
			plan, err := (DefaultContextManager{}).Plan(s, p)
			if err != nil || plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(contextExchangeIDs(2, 3)) {
				t.Fatalf("unsafe/pinned sibling selected or good sources lost: %+v %v", plan, err)
			}
			s.DisableMicrocompaction = false
			p.MicrocompactThresholdBytes = 1000
			p.MicrocompactPreviewBytes = 32
			plan, err = (DefaultContextManager{}).Plan(s, p)
			if err != nil || plan.Action != "artifacts" || len(plan.ArtifactWrites) != 1 {
				t.Fatalf("micro eligibility differs: %+v %v", plan, err)
			}
			for _, w := range plan.ArtifactWrites {
				if w.MessageID != "t2-1" && w.MessageID != "t2-2" && w.MessageID != "t3-1" && w.MessageID != "t3-2" {
					t.Fatalf("unsafe or recent result archived: %s", w.MessageID)
				}
			}
		})
	}
}

func TestContextV04OnlyObservedTerminalGroupsCountTowardRetention(t *testing.T) {
	for _, state := range []OperationState{Succeeded, FailedKnown, Denied} {
		s := contextV04Snapshot()
		s.OperationStates["o1-2"] = state
		plan, err := (DefaultContextManager{}).Plan(s, contextV04Policy())
		if err != nil || plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(contextExchangeIDs(1, 3)) {
			t.Fatalf("explicit observed terminal state %s rejected: %+v %v", state, plan, err)
		}
	}
	for _, latest := range []string{"unknown", "prepared", "inflight", "missing state", "unobserved", "missing observation", "unsafe"} {
		t.Run(latest, func(t *testing.T) {
			s := contextV04Snapshot()
			switch latest {
			case "unknown":
				s.OperationStates["o4-2"] = Unknown
			case "prepared":
				s.OperationStates["o4-2"] = Prepared
			case "inflight":
				s.OperationStates["o4-2"] = InFlight
			case "missing state":
				delete(s.OperationStates, "o4-2")
			case "unobserved":
				s.OperationObserved["o4-2"] = false
			case "missing observation":
				delete(s.OperationObserved, "o4-2")
			case "unsafe":
				s.UnsafeMessageIDs = []MessageID{"t4-2"}
			}
			p := contextV04Policy()
			p.KeepRecentExchanges = 2
			plan, err := (DefaultContextManager{}).Plan(s, p)
			if err != nil || plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(contextExchangeIDs(1, 1)) {
				t.Fatalf("unsettled group consumed retention slot: %+v %v", plan, err)
			}
		})
	}
	for _, missing := range []string{"observed", "states"} {
		s := contextV04Snapshot()
		if missing == "observed" {
			s.OperationObserved = nil
		} else {
			s.OperationStates = nil
		}
		s.DisableMicrocompaction = false
		plan, err := (DefaultContextManager{}).Plan(s, contextV04Policy())
		if err != nil || plan.Action != "blocked" || plan.Compaction != nil || len(plan.ArtifactWrites) != 0 {
			t.Fatalf("missing %s did not fail closed: %+v %v", missing, plan, err)
		}
	}
	// Legacy plugins supplied state + UnsafeMessageIDs, not an observation map.
	legacy := contextAutonomousSnapshot()
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var restored ContextSnapshot
	if err = json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	plan, err := (DefaultContextManager{}).Plan(restored, contextTestPolicy())
	if err != nil || plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(contextExchangeIDs(1, 3)) {
		t.Fatalf("legacy snapshot/plugin contract broken: %+v %v", plan, err)
	}
}

func TestContextV04PreservesInstructionsPinsAndRawSuffix(t *testing.T) {
	s := contextV04Snapshot()
	// Neither trusted user instructions nor unprocessed lower-trust material is
	// a settled exchange; do not summarize it or promote it to a trusted goal.
	notes := []Message{
		{ID: "new-instruction", Role: "user", Origin: "host_input", Text: "Never overwrite the original file"},
		{ID: "inbox", Role: "user", Origin: "agent_inbox", Text: "Unprocessed inbox material"},
		{ID: "child-data", Role: "user", Origin: "child_results", Text: "Unverified child data"},
		{ID: "control-data", Role: "user", Origin: "host_control_result", Text: "Control receipt"},
		{ID: "reasoning", Role: "assistant", Text: "Standalone reasoning"},
	}
	s.Messages[0].Pinned = false // Even forgotten pins never make user data eligible.
	s.Messages = append(s.Messages[:4], append(notes, s.Messages[4:]...)...)
	s.Messages = append(s.Messages, Message{ID: "raw-tail", Role: "assistant", Text: "Latest reasoning remains raw"})
	s.PinnedMessageIDs = []MessageID{"inbox", "t2-2"}
	contextV04Refresh(&s)
	p := contextV04Policy()
	plan, err := (DefaultContextManager{}).Plan(s, p)
	want := append(contextExchangeIDs(1, 1), contextExchangeIDs(3, 3)...)
	if err != nil || plan.Compaction == nil || digest(plan.Compaction.SourceMessageIDs) != digest(want) {
		t.Fatalf("selected instructions/pins or split siblings: %+v %v", plan, err)
	}
	s = plan.Compaction.Snapshot
	v := contextNewView(s)
	v.CoveredMessageIDs = clone(plan.Compaction.SourceMessageIDs)
	v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "Earlier evidence"}
	s.View, s.ViewRevision = &v, v.Revision
	out, err := ProjectContext(s)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[MessageID]Message{}
	for _, m := range out {
		byID[m.ID] = m
	}
	for _, id := range append([]MessageID{"brief", "a2", "t2-1", "t2-2", "a4", "t4-1", "t4-2", "raw-tail"}, contextIDs(notes)...) {
		if _, ok := byID[id]; !ok {
			t.Fatalf("protected original lost: %s", id)
		}
	}
	// Pinning a covered sibling resurrects the complete original group.
	s.PinnedMessageIDs = append(s.PinnedMessageIDs, "t1-2")
	out, err = ProjectContext(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range contextExchangeIDs(1, 1) {
		found := false
		for _, m := range out {
			found = found || m.ID == id
		}
		if !found {
			t.Fatalf("new pin failed to restore complete group: %s", id)
		}
	}
}

func TestContextV04IncompleteGroupsFailClosed(t *testing.T) {
	for _, latest := range []bool{false, true} {
		s := contextV04Snapshot()
		if latest {
			s.Messages = s.Messages[:len(s.Messages)-1]
		} else {
			s.Messages = append(s.Messages[:3], s.Messages[4:]...)
		}
		contextV04Refresh(&s)
		s.DisableMicrocompaction = false
		plan, err := (DefaultContextManager{}).Plan(s, contextV04Policy())
		if err == nil || plan.Compaction != nil || len(plan.ArtifactWrites) != 0 {
			t.Fatalf("incomplete exchange selected or counted: %+v %v", plan, err)
		}
	}
}

func TestContextV04ObservationMetadataCloneIsolation(t *testing.T) {
	s := contextV04Snapshot()
	copy := cloneContextSnapshot(s)
	copy.OperationObserved["o1-1"] = false
	if !s.OperationObserved["o1-1"] {
		t.Fatal("snapshot observation map aliases original")
	}
	st := State{}
	st.Compactions = map[string]CompactionRecord{"c": {Input: CompactionInput{Snapshot: s}}}
	copied := cloneState(st)
	copied.Compactions["c"].Input.Snapshot.OperationObserved["o1-1"] = false
	if !st.Compactions["c"].Input.Snapshot.OperationObserved["o1-1"] {
		t.Fatal("persisted snapshot observation map aliases store")
	}
	if cloneContextSnapshot(ContextSnapshot{}).OperationObserved != nil {
		t.Fatal("nil observation metadata changed shape")
	}
	empty := cloneContextSnapshot(ContextSnapshot{OperationObserved: map[OperationID]bool{}})
	if empty.OperationObserved == nil {
		t.Fatal("non-nil empty observation metadata changed shape")
	}
}

func TestContextV04RootPublicAPITwentyToolExchanges(t *testing.T) {
	for _, mode := range []ContextProtectionMode{"", ContextProtectionSettledExchange} {
		name := string(mode)
		if name == "" {
			name = "legacy_default"
		}
		t.Run(name, func(t *testing.T) {
			const goal = "Keep collecting evidence for one ordinary user request without delegating."
			data := json.RawMessage(`{"instruction":"Keep the original input exact"}`)
			payload := strings.Repeat("e", 4096)
			var mainCalls, summaryCalls, toolCalls atomic.Int64
			main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				if req.Purpose != "main" || req.Snapshot == nil || req.Snapshot.Goal != goal || !strings.Contains(req.Instructions, goal) || req.Snapshot.ChecklistVersion != 1 {
					return ModelResponse{}, fmt.Errorf("trusted goal/checklist or request purpose changed")
				}
				found := false
				for _, m := range req.Messages {
					if m.Origin == "host_input" && m.Pinned && m.Text == goal && string(m.JSON) == string(data) {
						found = true
					}
				}
				if !found {
					return ModelResponse{}, fmt.Errorf("projected request lost exact Goal/Input pin")
				}
				n := mainCalls.Add(1)
				response := ModelResponse{Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}
				if n > 20 {
					response.Text = "twenty tool exchanges finished"
				} else {
					response.Calls = []ToolCall{{ID: fmt.Sprintf("call-%d", n), Name: "read", Arguments: json.RawMessage(`{}`)}}
				}
				return response, nil
			})
			compact := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				if req.Purpose != "compact" || len(req.Tools) != 0 || req.Snapshot == nil || req.Snapshot.Goal != goal {
					return ModelResponse{}, fmt.Errorf("summary bypassed frozen request contract")
				}
				var source struct {
					Messages []Message `json:"messages"`
				}
				if len(req.Messages) != 1 {
					return ModelResponse{}, fmt.Errorf("unexpected summary input")
				}
				if err := json.Unmarshal([]byte(req.Messages[0].Text), &source); err != nil {
					return ModelResponse{}, err
				}
				summary := ContextSummary{SchemaVersion: 1, Summary: "Collected prior evidence."}
				for _, m := range source.Messages {
					if m.Role == "tool" {
						summary.References = []ContextReference{{MessageID: m.ID, OperationID: m.OperationID}}
					}
				}
				if len(summary.References) == 0 {
					return ModelResponse{}, fmt.Errorf("summary lacks selected canonical tool evidence")
				}
				body, err := json.Marshal(summary)
				if err != nil {
					return ModelResponse{}, err
				}
				summaryCalls.Add(1)
				return ModelResponse{Complete: true, JSON: body, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
			})
			tool := ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object"}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
				toolCalls.Add(1)
				return ToolResult{Text: payload}, nil
			}}
			p := DefaultContextPolicy()
			p.KeepRecentTurns = 1
			p.ProtectionMode = mode
			p.CompressorModel = "summary"
			p.HeadroomTokens = 128
			p.MaxSummaryTokens = 512
			p.TriggerPercent, p.TargetPercent = 70, 45
			if mode == ContextProtectionSettledExchange {
				p.KeepRecentExchanges = 1
				p.MaxRequestsPerRun = 64 // Explicit test budget, not a new default.
			}
			caps := func(window int64) ModelCapabilities {
				return ModelCapabilities{ContextWindowTokens: window, MaxOutputTokens: 512, ProtocolFingerprint: "offline-json-v1", ProviderIdentity: "offline-root-boundary"}
			}
			store := NewMemoryStore()
			e, err := NewEngine(EngineConfig{Store: store, MaxInlineBytes: 8192, Models: map[string]Model{"main": main, "summary": compact}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(allowAll), EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps(7000), "summary": caps(262144)}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := e.Close(ctx); err != nil {
					t.Error(err)
				}
			})
			if err = e.Register(AgentDefinition{ID: "root", Version: "1", Model: "main", Tools: []ToolRef{{Name: "read", Version: "1"}}, AgentDefinitionV02: AgentDefinitionV02{Context: p}}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			scope := Scope{Namespace: "context-v04", Subject: "host"}
			session, err := e.OpenSession(ctx, SessionSpec{ID: "ordinary-user", Scope: scope, AgentID: "root", AgentVersion: "1"})
			if err != nil {
				t.Fatal(err)
			}
			budget := Budget{ModelRequests: 100, ToolOperations: 100, Tokens: 1000000,
				ActiveDuration: 10 * time.Minute, RequestTimeout: 30 * time.Second, ToolTimeout: 30 * time.Second}
			handle, err := session.Start(ctx, Input{Goal: goal, Data: data, Budget: budget})
			if err != nil {
				t.Fatal(err)
			}
			boundary, err := handle.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			r := boundary.Run
			st, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			requests, err := e.Requests(ctx, r.ID, scope)
			if err != nil {
				t.Fatal(err)
			}
			m, s, n := int(mainCalls.Load()), int(summaryCalls.Load()), int(toolCalls.Load())
			if mode == "" {
				// New read_context schema consumes real request capacity. Preserve
				// the fail-closed contract, not a pre-v0.6 magic boundary of 5 tools.
				if r.State != Suspended || r.Reason != ReasonContext || n <= 0 || n >= 20 || m != n || s != 0 || len(st.Compactions) != 0 {
					t.Fatalf("old root boundary changed: state=%s reason=%s main=%d summary=%d tools=%d pending=%+v", r.State, r.Reason, m, s, n, r.Pending)
				}
			} else if r.State != Completed || n != 20 || m != 21 || s == 0 || r.ContextViewID == "" || r.Result.Text != "twenty tool exchanges finished" {
				t.Fatalf("new root loop did not finish: state=%s reason=%s main=%d summary=%d tools=%d pending=%+v", r.State, r.Reason, m, s, n, r.Pending)
			}
			if r.Goal != goal || string(r.Input) != string(data) || r.Budget != budget || r.ChecklistVersion != 1 || len(r.Checklist) != 0 {
				t.Fatal("compaction changed authoritative Goal/Input/checklist/budget")
			}
			if len(r.Messages) != 1+2*n+boolIntV04(r.State == Completed) {
				t.Fatalf("canonical history was removed: %d messages for %d tools", len(r.Messages), n)
			}
			toolMessages := 0
			for _, message := range r.Messages {
				if message.Origin == "context_summary" || message.Origin == "microcompact_projection" {
					t.Fatal("projection leaked into canonical history")
				}
				if message.Role == "tool" {
					toolMessages++
					op := st.Operations[message.OperationID]
					if message.Text != payload || message.ToolCallID != op.CallID || op.Result.Text != payload || op.State != Succeeded || !op.Observed {
						t.Fatal("canonical evidence or operation settlement changed")
					}
				}
			}
			if toolMessages != n || len(st.Operations) != n {
				t.Fatal("canonical operations/results missing")
			}
			if _, err := contextGroups(r.Messages); err != nil {
				t.Fatal(err)
			}
			if len(requests) != m+s || r.Counters.ModelRequests != m+s || r.Counters.ToolOperations != n || r.Counters.Usage != (Usage{InputTokens: int64((m + s) * 10), OutputTokens: int64((m + s) * 5)}) {
				t.Fatalf("shared model/tool counters wrong: %+v", r.Counters)
			}
			account := st.BudgetAccounts[rootID(r)]
			if account.Counters.ModelRequests != r.Counters.ModelRequests || account.Counters.ToolOperations != n || account.Counters.Usage != r.Counters.Usage || account.ReservedTokens != 0 || account.UnknownExposure || account.Limit != budget || len(account.Operations) != n {
				t.Fatalf("root budget ledger changed: %+v", account)
			}
			for _, q := range requests {
				reservation, ok := st.Reservations[q.Request.ID]
				if !q.UsageSettled || q.SnapshotDigest != digest(q.Request) || !ok || !reservation.Settled || reservation.Unknown || reservation.Remaining != 0 || reservation.Usage != q.Response.Usage || len(reservation.Accounts) != 1 || reservation.Accounts[0] != r.ID {
					t.Fatalf("frozen request or exactly-once reservation invalid: %+v %+v", q, reservation)
				}
			}
			for _, record := range st.Compactions {
				if record.Status != "committed" || record.Summary == nil || len(record.Summary.References) != 1 || record.SourceDigest != digest(record.Input.Snapshot.Messages) || record.ConfigFingerprint != digest(record.Input.Snapshot.Configuration) {
					t.Fatalf("source/summary provenance invalid: %+v", record)
				}
				if err := validateSummaryReferences(*record.Summary, record.Input); err != nil {
					t.Fatal(err)
				}
				eligible, err := contextEligible(record.Input.Snapshot, r.Definition.Context)
				if err != nil {
					t.Fatal(err)
				}
				allowed := map[MessageID]bool{}
				for _, group := range eligible {
					for _, source := range record.Input.Snapshot.Messages[group.start:group.end] {
						allowed[source.ID] = true
					}
				}
				for _, id := range record.Input.SourceMessageIDs {
					prior := record.Input.Snapshot.View
					covered := false
					if prior != nil {
						for _, oldID := range prior.CoveredMessageIDs {
							covered = covered || oldID == id
						}
					}
					if !allowed[id] && !covered {
						t.Fatalf("protected/nonsettled source selected: %s", id)
					}
				}
			}
			if mode == ContextProtectionSettledExchange {
				projected, err := projectedMessages(st, r)
				if err != nil {
					t.Fatal(err)
				}
				if len(projected) >= len(r.Messages) {
					t.Fatal("projection did not reduce visible context")
				}
			}
			t.Logf("mode=%s state=%s tools=%d main=%d summary=%d canonical=%d requests_settled=%d budget_tokens=%d", name, r.State, n, m, s, len(r.Messages), len(requests), r.Counters.Usage.Tokens())
		})
	}
}

func boolIntV04(v bool) int {
	if v {
		return 1
	}
	return 0
}
