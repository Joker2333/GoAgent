package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Count complete projected requests deterministically, rather than guessing the
// compression ratio of the text fixture. Compact requests have an independent
// large-enough capacity; only visible canonical tool bodies dominate main input.
func contextV06Estimate(r ModelRequest) (int64, error) {
	if r.Purpose != "main" {
		return 100, nil
	}
	n := int64(500)
	for _, m := range r.Messages {
		switch {
		case m.Origin == "microcompact_projection":
			n += 50
		case m.Role == "tool":
			n += 700
		case m.Origin == "context_summary":
			if strings.Contains(m.Text, "actual-long") {
				n += 2000
			} else {
				n += 100
			}
		}
	}
	return n, nil
}

func contextV06Fixture(groups int) (ContextSnapshot, ContextPolicy) {
	p := contextTestPolicy()
	p.ProtectionMode, p.KeepRecentExchanges = ContextProtectionSettledExchange, 1
	p.MaxSummaryTokens, p.HeadroomTokens = 100, 100
	p.MicrocompactThresholdBytes, p.MicrocompactPreviewBytes = 100, 16
	s := ContextSnapshot{RunID: "v06-run", Scope: Scope{Namespace: "v06", Subject: "alice"},
		Request:                ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 100, Instructions: "immutable host instructions"},
		Capabilities:           ModelCapabilities{ContextWindowTokens: 10000, MaxOutputTokens: 100, ProtocolFingerprint: "v06-main"},
		CompressorCapabilities: ModelCapabilities{ContextWindowTokens: 100000, MaxOutputTokens: 100, ProtocolFingerprint: "v06-compact"},
		CompressorModel:        "summary", Estimator: TokenEstimatorFunc(contextV06Estimate), DisableMicrocompaction: true,
		OperationStates: map[OperationID]OperationState{}, OperationObserved: map[OperationID]bool{}}
	s.Messages = []Message{{ID: "goal", Role: "user", Origin: "host_input", Pinned: true, Text: "Do not modify the protected original goal."}}
	for i := 1; i <= groups; i++ {
		decision := Message{ID: MessageID(fmt.Sprintf("a%d", i)), Role: "assistant"}
		var siblings []Message
		for j := 1; j <= 2; j++ {
			callID := fmt.Sprintf("c%d-%d", i, j)
			opID := OperationID(fmt.Sprintf("o%d-%d", i, j))
			decision.ToolCalls = append(decision.ToolCalls, ToolCall{ID: callID, Name: "read", Arguments: json.RawMessage(`{}`)})
			siblings = append(siblings, Message{ID: MessageID(fmt.Sprintf("t%d-%d", i, j)), Role: "tool", ToolCallID: callID, OperationID: opID,
				Text: strings.Repeat("full canonical evidence; ", 80) + fmt.Sprintf("exact-tail-%d-%d", i, j)})
			s.OperationStates[opID], s.OperationObserved[opID] = Succeeded, true
		}
		s.Messages = append(s.Messages, decision)
		s.Messages = append(s.Messages, siblings...)
	}
	contextV06Freeze(&s, p)
	return s, p
}

func contextV06Freeze(s *ContextSnapshot, p ContextPolicy) {
	s.SourceDigest = digest(s.Messages)
	s.Request.Messages = clone(s.Messages)
	s.Configuration, s.ConfigFingerprint = ContextConfiguration{}, ""
	s.Configuration = contextConfiguration(*s, p)
	s.ConfigFingerprint = digest(s.Configuration)
}

func contextV06Prior(s *ContextSnapshot, generation int) {
	v := contextNewView(*s)
	v.ID = "prior-view"
	v.CoveredMessageIDs = contextExchangeIDs(1, 1)
	v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "OLD-SUMMARY-NOT-CANONICAL previous derived evidence"}
	v.SummaryGeneration = generation
	s.View, s.ViewRevision, s.ContinueToTarget = &v, v.Revision, true
}

func contextV06Plan(t *testing.T, s ContextSnapshot, p ContextPolicy) ContextPlan {
	t.Helper()
	plan, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestContextV06StopsAtSmallestOptimisticCompletePrefix(t *testing.T) {
	s, p := contextV06Fixture(6)
	before := digest(s)
	plan := contextV06Plan(t, s, p)
	if plan.Action != "compact" || plan.Compaction == nil {
		t.Fatalf("expected semantic candidate: action=%s reason=%s", plan.Action, plan.Reason)
	}
	// Three of five eligible exchanges are enough. Selecting all eligible bodies
	// would hide evidence unnecessarily. Each decision retains BOTH tool siblings.
	want := contextExchangeIDs(1, 3)
	if !reflect.DeepEqual(plan.Compaction.SourceMessageIDs, want) {
		t.Fatalf("not the minimum complete canonical prefix: got=%v want=%v", plan.Compaction.SourceMessageIDs, want)
	}
	for selected := 1; selected <= 3; selected++ {
		v := candidateContextView(plan.Compaction.Snapshot, contextExchangeIDs(1, selected), ContextSummary{SchemaVersion: 1, Summary: "Pending summary."}, 1)
		_, n, err := estimateContextView(plan.Compaction.Snapshot, v)
		if err != nil {
			t.Fatal(err)
		}
		if (n <= plan.TargetTokens) != (selected == 3) {
			t.Fatalf("prefix %d target boundary wrong: estimate=%d target=%d", selected, n, plan.TargetTokens)
		}
	}
	if digest(s) != before {
		t.Fatal("planning mutated the caller's canonical snapshot")
	}
}

func TestContextV06ActualSummaryCanExpandTheOptimisticBatch(t *testing.T) {
	s, p := contextV06Fixture(6)
	first := contextV06Plan(t, s, p)
	v := candidateContextView(first.Compaction.Snapshot, first.Compaction.SourceMessageIDs, ContextSummary{SchemaVersion: 1, Summary: "actual-long summary needs more visible space"}, 1)
	v.ID = "actual-first"
	s.View, s.ViewRevision, s.ContinueToTarget = &v, v.Revision, true
	_, actual, err := estimateContextView(s, v)
	if err != nil || actual <= first.TargetTokens {
		t.Fatalf("fixture must exceed target after the actual summary: %d %v", actual, err)
	}
	next := contextV06Plan(t, s, p)
	if next.Action != "compact" || !reflect.DeepEqual(next.Compaction.SourceMessageIDs, contextExchangeIDs(1, 4)) {
		t.Fatalf("actual over-target projection must add the next complete group only: action=%s input=%+v", next.Action, next.Compaction)
	}
}

func TestContextV06SemanticMaximumBatchAndDefaultEight(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit, want int
	}{{"explicit-one", 1, 1}, {"explicit-two", 2, 2}, {"default-eight", 0, 8}} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := contextV06Fixture(12)
			p.MaxGroupsPerBatch = tc.limit
			s.Estimator = TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
				if r.Purpose == "compact" {
					return 100, nil
				}
				return 9000, nil // Even the optimistic projection cannot reach target.
			})
			contextV06Freeze(&s, p)
			plan := contextV06Plan(t, s, p)
			if plan.Action != "compact" || !reflect.DeepEqual(plan.Compaction.SourceMessageIDs, contextExchangeIDs(1, tc.want)) {
				t.Fatalf("batch cap was ignored: limit=%d action=%s input=%+v", tc.limit, plan.Action, plan.Compaction)
			}
		})
	}
}

func TestContextV06ProjectionPreservesSuffixSiblingsAndPins(t *testing.T) {
	s, p := contextV06Fixture(6)
	s.PinnedMessageIDs = []MessageID{"t2-2"}
	contextV06Freeze(&s, p)
	plan := contextV06Plan(t, s, p)
	want := append(contextExchangeIDs(1, 1), contextExchangeIDs(3, 4)...)
	if plan.Compaction == nil || !reflect.DeepEqual(plan.Compaction.SourceMessageIDs, want) {
		t.Fatalf("pinned group must remain entirely raw: %+v", plan.Compaction)
	}
	v := candidateContextView(plan.Compaction.Snapshot, want, ContextSummary{SchemaVersion: 1, Summary: "Preserved prior complete evidence."}, 1)
	v.ID = "installed"
	s.View, s.ViewRevision = &v, v.Revision
	s.Messages = append(s.Messages, Message{ID: "appended", Role: "user", Origin: "host_input", Text: "Exact newly appended instruction"})
	before := digest(s.Messages)
	out, err := ProjectContext(s)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[MessageID]Message{}
	for _, m := range out {
		byID[m.ID] = m
	}
	for _, original := range s.Messages {
		if original.ID == "goal" || original.ID == "appended" || strings.HasPrefix(string(original.ID), "a2") || strings.HasPrefix(string(original.ID), "t2-") || strings.HasPrefix(string(original.ID), "a5") || strings.HasPrefix(string(original.ID), "t5-") || strings.HasPrefix(string(original.ID), "a6") || strings.HasPrefix(string(original.ID), "t6-") {
			if !reflect.DeepEqual(byID[original.ID], original) {
				t.Fatalf("protected/suffix message changed: %s", original.ID)
			}
		}
	}
	if _, ok := byID["t1-1"]; ok {
		t.Fatal("covered canonical body unexpectedly remained visible")
	}
	// A new pin restores the whole old exchange, not just the pinned sibling.
	s.PinnedMessageIDs = append(s.PinnedMessageIDs, "t1-2")
	out, err = ProjectContext(s)
	if err != nil {
		t.Fatal(err)
	}
	byID = map[MessageID]Message{}
	for _, m := range out {
		byID[m.ID] = m
	}
	for _, original := range s.Messages[1:4] {
		if !reflect.DeepEqual(byID[original.ID], original) {
			t.Fatalf("new pin did not restore complete original: %s", original.ID)
		}
	}
	if digest(s.Messages) != before {
		t.Fatal("projection changed canonical messages")
	}
}

func TestContextV06MicroOneBodyThenRealReduction(t *testing.T) {
	s, p := contextV06Fixture(6)
	s.DisableMicrocompaction, s.Estimator = false, ByteTokenEstimator{}
	s.Capabilities.ContextWindowTokens = 3000
	contextV06Freeze(&s, p)
	before := digest(s.Messages)
	write := contextV06Plan(t, s, p)
	if write.Action != "artifacts" || len(write.ArtifactWrites) != 1 || write.View != nil {
		t.Fatalf("must request one body, never install an unverified reference: action=%s writes=%d", write.Action, len(write.ArtifactWrites))
	}
	w := write.ArtifactWrites[0]
	store := &contextArtifactFixture{}
	a, err := store.Put(context.Background(), s.Scope, w.ContentType, w.Content)
	if err != nil {
		t.Fatal(err)
	}
	if err = validateMicroArtifact(store, s.Scope, a, w.ContentType, w.Content); err != nil {
		t.Fatal(err)
	}
	s.ToolArtifacts = map[MessageID]Artifact{w.MessageID: a}
	project := contextV06Plan(t, s, p)
	if project.Action != "project" || project.View == nil || len(project.View.Replacements) != 1 || len(project.ArtifactWrites) != 0 {
		t.Fatalf("verified body must be measured and projected alone: action=%s view=%+v", project.Action, project.View)
	}
	r := clone(s.Request)
	r.Messages = project.Messages
	actual, err := (ByteTokenEstimator{}).Estimate(r)
	if err != nil || actual != project.EstimatedInputTokens || actual >= write.EstimatedInputTokens {
		t.Fatalf("complete rendered manifest did not actually shrink input: before=%d measured=%d plan=%d err=%v", write.EstimatedInputTokens, actual, project.EstimatedInputTokens, err)
	}
	if digest(s.Messages) != before {
		t.Fatal("microcompaction changed canonical body")
	}
}

func TestContextV06MicroNonReducingManifestIsNotInstalled(t *testing.T) {
	s, p := contextV06Fixture(6)
	s.DisableMicrocompaction, s.Estimator = false, ByteTokenEstimator{}
	s.Capabilities.ContextWindowTokens = 1000
	p.MicrocompactThresholdBytes, p.MicrocompactPreviewBytes = 32, 8
	s.ToolArtifacts = map[MessageID]Artifact{}
	for i := range s.Messages {
		m := &s.Messages[i]
		if m.Role != "tool" {
			continue
		}
		m.Text = strings.Repeat("x", 64)
		s.ToolArtifacts[m.ID] = Artifact{ID: strings.Repeat("manifest-id-", 100), Scope: s.Scope, ContentType: "application/json", Size: 64, SHA256: strings.Repeat("a", 64)}
	}
	contextV06Freeze(&s, p)
	before := digest(s)
	plan := contextV06Plan(t, s, p)
	if plan.View != nil || plan.Action == "project" || len(plan.ArtifactWrites) != 0 {
		t.Fatalf("larger manifest was installed or redundantly written: action=%s view=%+v", plan.Action, plan.View)
	}
	if plan.Action != "compact" {
		t.Fatalf("must fall back to semantic source, got %s (%s)", plan.Action, plan.Reason)
	}
	if digest(s) != before {
		t.Fatal("failed trial polluted original view or canonical state")
	}
}

func TestContextV06MicroRequiredFactFallsBackToCanonicalSemanticSource(t *testing.T) {
	s, p := contextV06Fixture(6)
	p.Quality = &SummaryQualityPolicy{MinSummaryRunes: 16, MaxSummaryGenerations: 4, RequiredFacts: []SummaryFact{{ID: "tail", SourceMessageIDs: []MessageID{"t1-1"}, ExactText: "exact-tail-1-1"}}}
	contextV06Freeze(&s, p)
	a := Artifact{ID: "verified-body", Scope: s.Scope, ContentType: "application/json", Size: 2000, SHA256: "hash"}
	v := contextNewView(s)
	v.ID = "micro-view"
	v.Replacements["t1-1"] = microMessage(s.Messages[2], a, 16, Succeeded)
	s.View, s.ViewRevision = &v, v.Revision
	s.ContinueToTarget = true
	plan := contextV06Plan(t, s, p)
	if plan.Compaction == nil {
		t.Fatalf("expected semantic candidate, got %s", plan.Action)
	}
	found := false
	for _, m := range plan.Compaction.Messages {
		if m.ID == "t1-1" {
			found = true
			if !reflect.DeepEqual(m, s.Messages[2]) || !strings.Contains(m.Text, "exact-tail-1-1") || m.Origin == "microcompact_projection" {
				t.Fatal("semantic compressor saw a micro preview instead of complete canonical evidence")
			}
		}
	}
	if !found {
		t.Fatal("canonical first-group body omitted from semantic input")
	}
	// Without an existing replacement, a verified preview that drops a required
	// exact fact is skipped. A different body may still be safely microcompacted.
	s.View, s.ViewRevision, s.DisableMicrocompaction = nil, 0, false
	s.ToolArtifacts = map[MessageID]Artifact{"t1-1": a, "t1-2": a}
	plan = contextV06Plan(t, s, p)
	if plan.Action != "project" || plan.View == nil {
		t.Fatalf("safe second body was not selected: %s", plan.Action)
	}
	if _, ok := plan.View.Replacements["t1-1"]; ok {
		t.Fatal("required fact lost in installed preview")
	}
	if _, ok := plan.View.Replacements["t1-2"]; !ok {
		t.Fatal("planner failed to continue after unsuitable exact-fact preview")
	}
}

func TestContextV06SummaryGenerationsAndControlledCanonicalRebuild(t *testing.T) {
	for _, tc := range []struct {
		name           string
		previous, want int
		prior, rebuild bool
	}{
		{"first", 0, 1, false, false}, {"legacy-zero", 0, 2, true, false}, {"continued", 1, 2, true, false},
		{"last-recursive", 3, 4, true, false}, {"limit-rebuild", 4, 1, true, true}, {"past-limit-rebuild", 7, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := contextV06Fixture(6)
			if tc.prior {
				contextV06Prior(&s, tc.previous)
			}
			before := digest(s)
			plan := contextV06Plan(t, s, p)
			in := plan.Compaction
			if plan.Action != "compact" || in == nil || in.SummaryGeneration != tc.want || in.RebuildFromCanonical != tc.rebuild {
				t.Fatalf("wrong generation transition: action=%s input=%+v", plan.Action, in)
			}
			if tc.rebuild {
				if len(in.SourceMessageIDs) <= len(s.View.CoveredMessageIDs) {
					t.Fatal("canonical rebuild must add at least one new complete eligible group, not repeat identical coverage")
				}
				if !summaryQualityCanonicalRebuild(*in) {
					t.Fatal("generation reset lacks complete canonical proof")
				}
				for _, m := range in.Messages {
					if m.Origin == "context_summary" || strings.Contains(m.Text, "OLD-SUMMARY-NOT-CANONICAL") {
						t.Fatal("canonical rebuild recursively consumed old summary")
					}
				}
				for _, id := range s.View.CoveredMessageIDs {
					found := false
					for _, m := range in.Messages {
						found = found || m.ID == id
					}
					if !found {
						t.Fatalf("rebuild dropped previously covered original %s", id)
					}
				}
			} else if tc.prior {
				if len(in.Messages) == 0 || in.Messages[0].Origin != "context_summary" {
					t.Fatal("ordinary continuation did not preserve prior summary input")
				}
			}
			if digest(s) != before {
				t.Fatal("planning prematurely changed persisted generation/view")
			}
		})
	}
}

func TestContextV06ExplicitGenerationLimitOverridesDefault(t *testing.T) {
	s, p := contextV06Fixture(6)
	p.Quality = &SummaryQualityPolicy{MinSummaryRunes: 16, MaxSummaryGenerations: 6}
	contextV06Freeze(&s, p)
	contextV06Prior(&s, 5)
	plan := contextV06Plan(t, s, p)
	if plan.Compaction == nil || plan.Compaction.RebuildFromCanonical || plan.Compaction.SummaryGeneration != 6 {
		if plan.Compaction == nil {
			t.Fatalf("host generation limit must allow continuation: action=%s reason=%s", plan.Action, plan.Reason)
		}
		t.Fatalf("default limit must not override host limit: action=%s generation=%d rebuild=%t", plan.Action, plan.Compaction.SummaryGeneration, plan.Compaction.RebuildFromCanonical)
	}
	contextV06Prior(&s, 6)
	plan = contextV06Plan(t, s, p)
	if plan.Compaction == nil || !plan.Compaction.RebuildFromCanonical || plan.Compaction.SummaryGeneration != 1 {
		t.Fatal("reaching the host limit must request a controlled canonical rebuild")
	}
}

func TestContextV06OversizedCanonicalRebuildBlocksWithoutChangingView(t *testing.T) {
	s, p := contextV06Fixture(6)
	s.Estimator = TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
		if r.Purpose == "compact" {
			for _, m := range r.Messages {
				if strings.Contains(m.Text, `"id":"t1-1"`) {
					return 200000, nil
				}
			}
			return 100, nil
		}
		return 9000, nil
	})
	contextV06Freeze(&s, p)
	contextV06Prior(&s, 4)
	before := digest(s)
	plan := contextV06Plan(t, s, p)
	if plan.Action != "blocked" || plan.Compaction != nil || plan.View != nil || len(plan.ArtifactWrites) != 0 || !strings.Contains(plan.Reason, "canonical") {
		t.Fatalf("unfittable originals must block, never summarize a summary again: action=%s reason=%s", plan.Action, plan.Reason)
	}
	if digest(s) != before || s.View.SummaryGeneration != 4 || s.View.ID != "prior-view" {
		t.Fatal("blocked rebuild damaged original view")
	}
}

func TestContextV06CloneStateQualityMatchesJSONAndIsolatesFacts(t *testing.T) {
	quality := &SummaryQualityPolicy{MinSummaryRunes: 17, MaxSummaryGenerations: 3, RequiredFacts: []SummaryFact{{ID: "fact", SourceMessageIDs: []MessageID{"m1", "m2"}, ExactText: "exact 12 kg"}}}
	policy := ContextPolicy{Quality: quality}
	def := AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: policy}}
	view := ContextView{ID: "view", SummaryGeneration: 3, Configuration: ContextConfiguration{Policy: policy}}
	s := NewState()
	s.Runs["r"] = Run{Definition: def, RunV02: RunV02{Roles: map[string]AgentDefinition{"worker": def}}}
	s.Boundaries["b"] = Boundary{Run: Run{Definition: def}}
	s.ContextViews[view.ID] = view
	s.Compactions["c"] = CompactionRecord{Input: CompactionInput{SummaryGeneration: 1, RebuildFromCanonical: true, Snapshot: ContextSnapshot{Configuration: ContextConfiguration{Policy: policy}, View: &view}}}
	paths := map[string]func(State) *SummaryQualityPolicy{
		"run definition": func(v State) *SummaryQualityPolicy { return v.Runs["r"].Definition.Context.Quality },
		"run role":       func(v State) *SummaryQualityPolicy { return v.Runs["r"].Roles["worker"].Context.Quality },
		"boundary":       func(v State) *SummaryQualityPolicy { return v.Boundaries["b"].Run.Definition.Context.Quality },
		"view":           func(v State) *SummaryQualityPolicy { return v.ContextViews["view"].Configuration.Policy.Quality },
		"compaction snapshot": func(v State) *SummaryQualityPolicy {
			return v.Compactions["c"].Input.Snapshot.Configuration.Policy.Quality
		},
		"compaction prior view": func(v State) *SummaryQualityPolicy {
			return v.Compactions["c"].Input.Snapshot.View.Configuration.Policy.Quality
		},
	}
	before := digest(s)
	for name, get := range paths {
		t.Run(name, func(t *testing.T) {
			fast := cloneState(s)
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var roundtrip State
			if err = json.Unmarshal(b, &roundtrip); err != nil {
				t.Fatal(err)
			}
			if digest(fast) != digest(roundtrip) {
				t.Fatal("cloneState and persisted JSON disagree before mutation")
			}
			for _, copy := range []State{fast, roundtrip} {
				q := get(copy)
				q.MinSummaryRunes = 999
				q.RequiredFacts[0].ExactText = "changed"
				q.RequiredFacts[0].SourceMessageIDs[0] = "changed-source"
				q.RequiredFacts = append(q.RequiredFacts, SummaryFact{ID: "extra"})
			}
			if digest(s) != before {
				t.Fatal("mutable policy pointer, fact slice or nested source IDs alias original state")
			}
		})
	}
	for _, q := range []*SummaryQualityPolicy{nil, {}} {
		s.Runs["nil-or-empty"] = Run{Definition: AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: ContextPolicy{Quality: q}}}}
		copy := cloneState(s)
		if (copy.Runs["nil-or-empty"].Definition.Context.Quality == nil) != (q == nil) {
			t.Fatal("nil and explicit empty quality collapsed")
		}
	}
}

func TestContextV06ControllerMicroStopsAtTargetWithoutArchivingAll(t *testing.T) {
	c, _, _ := contextTestController(t, "")
	s, p := contextV06Fixture(6)
	artifacts := &contextArtifactFixture{}
	c.engine.cfg.Artifacts, c.engine.cfg.TokenEstimator = artifacts, TokenEstimatorFunc(contextV06Estimate)
	c.engine.cfg.ModelCapabilities["main"], c.engine.cfg.ModelCapabilities["summary"] = s.Capabilities, s.CompressorCapabilities
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.Messages, r.Definition.Context = clone(s.Messages), p
		for _, m := range s.Messages {
			if m.Role == "tool" {
				st.Operations[m.OperationID] = Operation{ID: m.OperationID, State: Succeeded, Observed: true}
				r.Operations = append(r.Operations, m.OperationID)
			}
		}
		st.Compactions = map[string]CompactionRecord{}
		st.Runs[r.ID], c.run = r, r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := digest(c.run.Messages)
	req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 100, Messages: clone(c.run.Messages)}
	handled, err := c.prepareMainContext(&req)
	if err != nil || handled {
		t.Fatalf("target should be reached without semantic dispatch: handled=%t err=%v", handled, err)
	}
	st, err := c.state()
	if err != nil {
		t.Fatal(err)
	}
	v := st.ContextViews[c.run.ContextViewID]
	// Initial 8900, each real micro projection saves 650: seven bodies reach
	// 4350 <= 4900. There are ten eligible bodies; the eighth must NOT be written.
	if len(artifacts.data) != 7 || len(st.Artifacts) != 7 || len(v.Replacements) != 7 {
		t.Fatalf("must stop exactly at target, one body per verified install: puts=%d registered=%d replacements=%d", len(artifacts.data), len(st.Artifacts), len(v.Replacements))
	}
	if len(st.ContextViews) != 7 || len(st.Compactions) != 0 {
		t.Fatalf("unexpected multi-body install or semantic request: views=%d summaries=%d", len(st.ContextViews), len(st.Compactions))
	}
	actual, _ := contextV06Estimate(req)
	if actual > 4900 || digest(c.run.Messages) != original {
		t.Fatalf("actual projection missed target or rewrote originals: estimate=%d", actual)
	}
	for id, m := range v.Replacements {
		if id == "t6-1" || id == "t6-2" || len(m.Artifacts) != 1 {
			t.Fatalf("recent group or recovery metadata damaged: %s", id)
		}
	}
}

func TestContextV06ControllerQualityFailureRetainsExistingView(t *testing.T) {
	text := `{"schema_version":1,"summary":"tiny"}`
	c, record, req := contextTestController(t, text)
	v := contextNewView(record.Input.Snapshot)
	v.ID, v.SummaryGeneration = "prior-unchanged", 3
	v.Summary = &ContextSummary{SchemaVersion: 1, Summary: "The previous valid summary must remain unchanged."}
	v.CoveredMessageIDs = []MessageID{"old"}
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.ContextViewID = v.ID
		st.ContextViews[v.ID], st.Runs[r.ID], c.run = v, r, r
		s, err := c.contextSnapshot(record.Input.Snapshot.Request, *st, contextTestPolicy())
		if err != nil {
			return err
		}
		q := st.Compactions[record.ID]
		q.BaseViewID, q.BaseViewRevision, q.Input.Snapshot = v.ID, v.Revision, s
		st.Compactions[q.ID] = q
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := digest(c.run.Messages)
	if err := c.observeCompaction(ioResult{request: req.ID, response: ModelResponse{Complete: true, Text: text}}, req); err != nil {
		t.Fatal(err)
	}
	st, _ := c.state()
	q := st.Compactions[record.ID]
	if q.Status != "failed" || q.Error == nil || q.Error.Code != "compaction_quality" || c.run.ContextViewID != v.ID || !reflect.DeepEqual(st.ContextViews[v.ID], v) || digest(c.run.Messages) != original {
		t.Fatalf("quality rejection must not switch/damage prior view: record=%+v view=%s", q, c.run.ContextViewID)
	}
}

func TestContextV06EngineQualityRejectionStillSettlesUsage(t *testing.T) {
	for _, kind := range []string{"short-default", "short-explicit-zero", "exact-fact", "host-validator"} {
		t.Run(kind, func(t *testing.T) {
			var mainCalls, compactCalls atomic.Int32
			main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				mainCalls.Add(1)
				return ModelResponse{Complete: true, Text: "must not dispatch"}, nil
			})
			compact := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				compactCalls.Add(1)
				if req.Purpose != "compact" || len(req.Tools) != 0 {
					return ModelResponse{}, errors.New("wrong compact dispatch envelope")
				}
				text := "A long candidate that omits the required business fact."
				if strings.HasPrefix(kind, "short-") {
					text = "tiny"
				}
				b, _ := json.Marshal(ContextSummary{SchemaVersion: 1, Summary: text})
				return ModelResponse{Complete: true, JSON: b, Usage: Usage{InputTokens: 37, OutputTokens: 11}}, nil
			})
			p := contextTestPolicy()
			p.CompressorModel = "summary"
			if kind == "short-explicit-zero" {
				p.Quality = &SummaryQualityPolicy{}
			}
			if kind == "exact-fact" {
				p.Quality = &SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "business", SourceMessageIDs: []MessageID{"history"}, ExactText: "12 kg; never 21 kg"}}}
			}
			caps := contextTestCaps()
			caps.ContextWindowTokens, caps.MaxOutputTokens = 8000, 512
			compactCaps := contextTestCaps()
			compactCaps.ContextWindowTokens = 100000
			cfg := EngineConfig{Models: map[string]Model{"main": main, "summary": compact}, EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps, "summary": compactCaps}}}
			if kind == "host-validator" {
				cfg.SummaryValidator = SummaryValidatorFunc(func(context.Context, SummaryValidationInput) error { return errors.New("domain contradiction") })
			}
			e, session := newTestEngine(t, cfg, AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: p}})
			original := Message{ID: "history", Role: "user", Text: strings.Repeat("canonical historical evidence ", 1600) + "12 kg; never 21 kg"}
			if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
				s := st.Sessions[session.ID()]
				s.Messages = []Message{original}
				st.Sessions[s.ID] = s
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h := start(t, session, Input{Goal: "Preserve exact business facts", Budget: Budget{ModelRequests: 6, Tokens: 100000}})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			boundary, err := h.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			r := boundary.Run
			st, err := e.cfg.Store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != Suspended || r.Reason != ReasonContext || r.ContextViewID != "" || len(st.ContextViews) != 0 || r.CompactionFailures != 1 || mainCalls.Load() != 0 || compactCalls.Load() != 1 {
				t.Fatalf("quality failure leaked candidate or repeated paid work: state=%s reason=%s view=%s main=%d compact=%d failures=%d", r.State, r.Reason, r.ContextViewID, mainCalls.Load(), compactCalls.Load(), r.CompactionFailures)
			}
			if !reflect.DeepEqual(r.Messages[0], original) || r.Counters.ModelRequests != 1 || r.Counters.Usage != (Usage{InputTokens: 37, OutputTokens: 11}) {
				t.Fatalf("rejected model usage/history lost: %+v", r.Counters)
			}
			account := st.BudgetAccounts[rootID(r)]
			if account.Counters.Usage != r.Counters.Usage || account.Counters.ModelRequests != 1 || account.ReservedTokens != 0 {
				t.Fatalf("root budget did not settle failed summary: %+v", account)
			}
			for _, record := range st.Compactions {
				if record.Status != "failed" || record.Error == nil || record.Error.Code != "compaction_quality" {
					t.Fatalf("missing persistent quality failure: %+v", record)
				}
				q, reservation := st.Requests[record.RequestID], st.Reservations[record.RequestID]
				if !q.UsageSettled || !reservation.Settled || reservation.Remaining != 0 || reservation.Usage != r.Counters.Usage {
					t.Fatalf("failed candidate was not billed exactly once: request=%+v reservation=%+v", q, reservation)
				}
			}
		})
	}
}

func TestContextV06CommittedSummaryGenerationMatchesCanonicalProvenance(t *testing.T) {
	for _, tc := range []struct {
		name           string
		previous, want int
		prior, rebuild bool
	}{
		{"first", 0, 1, false, false},
		{"legacy", 0, 2, true, false},
		{"continued", 3, 4, true, false},
		{"controlled-rebuild", 4, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := contextTestController(t, "")
			fixture, p := contextV06Fixture(6)
			c.engine.cfg.TokenEstimator = TokenEstimatorFunc(contextV06Estimate)
			c.engine.cfg.ModelCapabilities["main"], c.engine.cfg.ModelCapabilities["summary"] = fixture.Capabilities, fixture.CompressorCapabilities
			if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
				r := st.Runs[c.run.ID]
				r.Messages, r.Definition.Context = clone(fixture.Messages), p
				for _, m := range fixture.Messages {
					if m.Role == "tool" {
						st.Operations[m.OperationID] = Operation{ID: m.OperationID, State: Succeeded, Observed: true}
						r.Operations = append(r.Operations, m.OperationID)
					}
				}
				st.Runs[r.ID], c.run = r, r
				st.Compactions, st.Requests = map[string]CompactionRecord{}, map[RequestID]RequestRecord{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			main := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 100, Messages: clone(c.run.Messages)}
			st, err := c.state()
			if err != nil {
				t.Fatal(err)
			}
			s, err := c.contextSnapshot(main, st, p)
			if err != nil {
				t.Fatal(err)
			}
			if tc.prior {
				contextV06Prior(&s, tc.previous)
				if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
					r := st.Runs[c.run.ID]
					r.ContextViewID = s.View.ID
					st.ContextViews[s.View.ID] = cloneContextView(*s.View)
					st.Runs[r.ID], c.run = r, r
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				st, err = c.state()
				if err != nil {
					t.Fatal(err)
				}
				s, err = c.contextSnapshot(main, st, p)
				if err != nil {
					t.Fatal(err)
				}
				s.ContinueToTarget = true
			}
			plan := contextV06Plan(t, s, p)
			if plan.Compaction == nil {
				t.Fatalf("missing compaction: action=%s reason=%s", plan.Action, plan.Reason)
			}
			in := *plan.Compaction
			if in.SummaryGeneration != tc.want || in.RebuildFromCanonical != tc.rebuild {
				t.Fatalf("planned provenance wrong: generation=%d rebuild=%t", in.SummaryGeneration, in.RebuildFromCanonical)
			}
			req, err := (DefaultCompressor{}).BuildRequest(in)
			if err != nil {
				t.Fatal(err)
			}
			req.ID = "v06-generation-request"
			record := CompactionRecord{ID: "v06-generation-record", RunID: c.run.ID, RequestID: req.ID, Status: "planned", SourceDigest: s.SourceDigest,
				BaseViewID: c.run.ContextViewID, BaseViewRevision: s.ViewRevision, ConfigFingerprint: s.ConfigFingerprint, Input: in, EstimatedBeforeTokens: plan.EstimatedInputTokens}
			if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
				st.Compactions[record.ID] = record
				st.Requests[req.ID] = RequestRecord{Request: req, UsageSettled: true, Status: "settled"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			original := digest(c.run.Messages)
			body, _ := json.Marshal(ContextSummary{SchemaVersion: 1, Summary: "Earlier canonical evidence was collected without changing the protected goal."})
			if err = c.observeCompaction(ioResult{request: req.ID, response: ModelResponse{Complete: true, JSON: body}}, req); err != nil {
				t.Fatal(err)
			}
			st, err = c.state()
			if err != nil {
				t.Fatal(err)
			}
			committed := st.Compactions[record.ID]
			view, ok := st.ContextViews[c.run.ContextViewID]
			if committed.Status != "committed" || !ok || view.SummaryGeneration != tc.want || committed.ViewID != view.ID || view.ID == record.BaseViewID {
				t.Fatalf("successful commit lost/incremented generation incorrectly: status=%s error=%+v view=%s generation=%d want=%d", committed.Status, committed.Error, view.ID, view.SummaryGeneration, tc.want)
			}
			if digest(c.run.Messages) != original || !reflect.DeepEqual(view.CoveredMessageIDs, in.SourceMessageIDs) {
				t.Fatal("generation commit changed canonical history or lost coverage provenance")
			}
			if tc.prior {
				prior := st.ContextViews[record.BaseViewID]
				if prior.SummaryGeneration != tc.previous {
					t.Fatal("commit mutated prior immutable view generation")
				}
			}
		})
	}
}

func TestContextV06GenerationLimitWithoutNewEligibleGroupBlocks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		covered      int
		pinRemaining bool
	}{
		{"all-eligible-already-covered", 5, false},
		{"remaining-old-group-is-pinned", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := contextV06Fixture(6)
			s.Estimator = TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
				if r.Purpose == "main" {
					return 9000, nil
				}
				return 100, nil // Canonical rebuild WOULD fit, but has no new source.
			})
			contextV06Freeze(&s, p)
			contextV06Prior(&s, 4)
			s.View.CoveredMessageIDs = contextExchangeIDs(1, tc.covered)
			if tc.pinRemaining {
				s.PinnedMessageIDs = []MessageID{"t5-2"}
			}
			s.Messages = append(s.Messages, Message{ID: "protected-suffix", Role: "user", Text: "New protected suffix cannot be summarized just to reach target."})
			s.SourceDigest = digest(s.Messages)
			s.ContinueToTarget = true
			before := digest(s)
			plan := contextV06Plan(t, s, p)
			if plan.EstimatedInputTokens <= plan.TargetTokens || plan.EstimatedInputTokens > plan.CapacityTokens {
				t.Fatalf("fixture must fit main capacity but not target: input=%d target=%d capacity=%d", plan.EstimatedInputTokens, plan.TargetTokens, plan.CapacityTokens)
			}
			if plan.Action != "blocked" || plan.Compaction != nil || plan.View != nil || len(plan.ArtifactWrites) != 0 {
				t.Fatalf("generation limit is not permission to re-summarize identical coverage: action=%s input=%+v", plan.Action, plan.Compaction)
			}
			if digest(s) != before || s.View.ID != "prior-view" || s.View.SummaryGeneration != 4 {
				t.Fatal("blocked no-new-source rebuild changed old view or generation")
			}
		})
	}
}

func TestContextV06ControllerKeepsFittingViewWhenNoNewRebuildSource(t *testing.T) {
	c, _, _ := contextTestController(t, "")
	fixture, p := contextV06Fixture(6)
	c.engine.cfg.TokenEstimator = TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
		if r.Purpose == "main" {
			return 9000, nil
		}
		return 100, nil
	})
	c.engine.cfg.ModelCapabilities["main"], c.engine.cfg.ModelCapabilities["summary"] = fixture.Capabilities, fixture.CompressorCapabilities
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.Messages, r.Definition.Context = clone(fixture.Messages), p
		for _, m := range fixture.Messages {
			if m.Role == "tool" {
				st.Operations[m.OperationID] = Operation{ID: m.OperationID, State: Succeeded, Observed: true}
				r.Operations = append(r.Operations, m.OperationID)
			}
		}
		st.Runs[r.ID], c.run = r, r
		st.Compactions, st.Requests = map[string]CompactionRecord{}, map[RequestID]RequestRecord{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	main := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 100, Messages: clone(c.run.Messages)}
	st, err := c.state()
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.contextSnapshot(main, st, p)
	if err != nil {
		t.Fatal(err)
	}
	contextV06Prior(&s, 4)
	s.View.CoveredMessageIDs = contextExchangeIDs(1, 5)
	view := cloneContextView(*s.View)
	if err = c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.ContextViewID = view.ID
		st.Runs[r.ID], c.run = r, r
		st.ContextViews[view.ID] = view
		// A successful summary earlier in THIS cycle keeps ContinueToTarget true.
		st.Compactions["earlier-commit"] = CompactionRecord{ID: "earlier-commit", RunID: r.ID, CycleID: c.contextCycle(*st), Status: "committed", ViewID: view.ID}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original, counters, failures := digest(c.run.Messages), c.run.Counters, c.run.CompactionFailures
	handled, err := c.prepareMainContext(&main)
	if err != nil || handled {
		t.Fatalf("fitting prior view should proceed without another paid rebuild: handled=%t err=%v", handled, err)
	}
	st, err = c.state()
	if err != nil {
		t.Fatal(err)
	}
	if c.run.State != Running || c.run.ContextViewID != view.ID || c.run.CompactionFailures != failures || c.run.Counters != counters || len(st.Compactions) != 1 || len(st.Requests) != 0 || !reflect.DeepEqual(st.ContextViews[view.ID], view) || digest(c.run.Messages) != original {
		t.Fatalf("no-new-source boundary dispatched, charged, or damaged existing view: state=%s view=%s failures=%d compactions=%d requests=%d", c.run.State, c.run.ContextViewID, c.run.CompactionFailures, len(st.Compactions), len(st.Requests))
	}
	visible := 0
	for _, m := range main.Messages {
		if m.Role == "tool" {
			visible++
		}
	}
	if visible != 2 || main.ContextViewID != view.ID {
		t.Fatal("fitting main request must retain only the complete protected recent exchange plus the prior summary")
	}
}

func TestContextV06ExplicitZeroQualityUsesSixteenRunesAndFourGenerations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		quality *SummaryQualityPolicy
	}{
		{"nil", nil},
		{"explicit-empty", &SummaryQualityPolicy{}},
		{"fact-only", &SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "fact", SourceMessageIDs: []MessageID{"t1-1"}, ExactText: "exact-tail-1-1"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := digest(tc.quality)
			quality, err := NormalizeSummaryQuality(tc.quality)
			if err != nil {
				t.Fatal(err)
			}
			if quality.MinSummaryRunes != 16 || quality.MaxSummaryGenerations != 4 {
				t.Fatalf("zero fields must retain default safety gates: %+v", quality)
			}
			s, p := contextV06Fixture(6)
			p.Quality = tc.quality
			contextV06Freeze(&s, p)
			in := CompactionInput{Snapshot: s, Messages: clone(s.Messages[1:4]), SourceMessageIDs: contextExchangeIDs(1, 1), SummaryGeneration: 1}
			if err = ValidateContextSummary(context.Background(), in, ContextSummary{SchemaVersion: 1, Summary: "tiny"}, quality, nil); err == nil {
				t.Fatal("explicit zero minimum silently disabled the sixteen-rune gate")
			}
			candidate := ContextSummary{SchemaVersion: 1, Summary: "A sufficiently long historical summary preserves exact-tail-1-1."}
			if err = ValidateContextSummary(context.Background(), in, candidate, quality, nil); err != nil {
				t.Fatalf("valid first-generation summary rejected: %v", err)
			}
			contextV06Prior(&s, 4)
			plan := contextV06Plan(t, s, p)
			if plan.Compaction == nil || !plan.Compaction.RebuildFromCanonical || plan.Compaction.SummaryGeneration != 1 || len(plan.Compaction.SourceMessageIDs) <= len(s.View.CoveredMessageIDs) {
				t.Fatal("explicit zero maximum silently disabled canonical rebuild at generation four")
			}
			if digest(tc.quality) != before {
				t.Fatal("defaulting mutated host-owned explicit policy")
			}
		})
	}
}
