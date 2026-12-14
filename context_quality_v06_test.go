package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func contextQualityV06Fixture() (CompactionInput, ContextSummary) {
	messages := []Message{
		{ID: "m1", Role: "tool", Text: "count=42; writes are forbidden.", OperationID: "op1", Artifacts: []Artifact{{ID: "a1"}}},
		{ID: "m2", Role: "tool", Text: "Retry failed after three attempts.", JSON: json.RawMessage(`{"status":"failed","retries":3}`), OperationID: "op2", Artifacts: []Artifact{{ID: "a2"}}},
	}
	in := CompactionInput{Snapshot: ContextSnapshot{Messages: messages}, Messages: stateCloneSlice(messages, cloneMessage), SourceMessageIDs: []MessageID{"m1", "m2"}}
	candidate := ContextSummary{SchemaVersion: 1, Summary: "count=42; writes are forbidden. Retry failed.", References: []ContextReference{{MessageID: "m1"}, {MessageID: "m2"}}}
	return in, candidate
}

func contextQualityV06Default(t *testing.T) SummaryQualityPolicy {
	t.Helper()
	p, err := NormalizeSummaryQuality(nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func contextQualityV06WantError(t *testing.T, err error) {
	t.Helper()
	var runtime *RuntimeError
	if !errors.As(err, &runtime) || runtime.Code != "compaction_quality" {
		t.Fatalf("want compaction_quality, got %T %v", err, err)
	}
}

func TestContextQualityV06NormalizeDefaultsAndExplicitPositiveLimits(t *testing.T) {
	p := contextQualityV06Default(t)
	if p.MinSummaryRunes != 16 || p.MaxSummaryGenerations != 4 || p.RequireSourceCoverage || len(p.RequiredFacts) != 0 {
		t.Fatalf("wrong nil defaults: %+v", p)
	}
	explicit, err := NormalizeSummaryQuality(&SummaryQualityPolicy{})
	if err != nil || !reflect.DeepEqual(explicit, p) {
		t.Fatalf("explicit zero policy did not retain safe defaults: %+v %v", explicit, err)
	}
	original := SummaryQualityPolicy{MinSummaryRunes: 1, MaxSummaryGenerations: 7, RequireSourceCoverage: true,
		RequiredFacts: []SummaryFact{{ID: "n", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}}}
	copied, err := NormalizeSummaryQuality(&original)
	if err != nil || !reflect.DeepEqual(copied, original) {
		t.Fatalf("valid policy changed: %+v %v", copied, err)
	}
	copied.RequiredFacts[0].SourceMessageIDs[0] = "changed"
	copied.RequiredFacts[0].ExactText = "changed"
	if original.RequiredFacts[0].SourceMessageIDs[0] != "m1" || original.RequiredFacts[0].ExactText != "count=42" {
		t.Fatal("normalization aliases caller's facts")
	}
	factsOnly, err := NormalizeSummaryQuality(&SummaryQualityPolicy{RequiredFacts: original.RequiredFacts})
	if err != nil || factsOnly.MinSummaryRunes != 16 || factsOnly.MaxSummaryGenerations != 4 {
		t.Fatalf("facts-only policy silently disabled default gates: %+v %v", factsOnly, err)
	}
}

func TestContextQualityV06RejectMalformedPolicy(t *testing.T) {
	good := SummaryFact{ID: "fact", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}
	cases := []SummaryQualityPolicy{
		{MinSummaryRunes: -1}, {MaxSummaryGenerations: -1},
		{RequiredFacts: []SummaryFact{{ExactText: "a", SourceMessageIDs: []MessageID{"m1"}}}},
		{RequiredFacts: []SummaryFact{{ID: " ", ExactText: "a", SourceMessageIDs: []MessageID{"m1"}}}},
		{RequiredFacts: []SummaryFact{{ID: "f", SourceMessageIDs: []MessageID{"m1"}}}},
		{RequiredFacts: []SummaryFact{{ID: "f", ExactText: " \n ", SourceMessageIDs: []MessageID{"m1"}}}},
		{RequiredFacts: []SummaryFact{{ID: "f", ExactText: "a"}}},
		{RequiredFacts: []SummaryFact{{ID: "f", ExactText: "a", SourceMessageIDs: []MessageID{""}}}},
		{RequiredFacts: []SummaryFact{{ID: "f", ExactText: "a", SourceMessageIDs: []MessageID{" \t"}}}},
		{RequiredFacts: []SummaryFact{good, good}},
	}
	in, candidate := contextQualityV06Fixture()
	for i, policy := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			_, err := NormalizeSummaryQuality(&policy)
			contextQualityV06WantError(t, err)
			// Policy validation is not skipped just because a fact is unrelated.
			contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
		})
	}
}

func TestContextQualityV06ShortProtocolValidSummaryAndLength(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	candidate.Summary = "ok"
	if err := validateSummaryReferences(candidate, in); err != nil {
		t.Fatalf("short candidate should be protocol/reference legal: %v", err)
	}
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), nil))
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{}, nil))
	if err := ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{MinSummaryRunes: 1}, nil); err != nil {
		t.Fatalf("explicit positive relaxed length gate should accept short legal text: %v", err)
	}
	for _, tc := range []struct {
		name string
		text string
		ok   bool
	}{
		{"fifteen unicode runes", strings.Repeat("数", 15), false},
		{"sixteen unicode runes", strings.Repeat("数", 16), true},
		{"padding", "  ok  \n\t", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate.Summary = tc.text
			err := ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), nil)
			if tc.ok && err != nil {
				t.Fatal(err)
			}
			if !tc.ok {
				contextQualityV06WantError(t, err)
			}
		})
	}
	// References/metadata are not summary text and cannot satisfy the length gate.
	candidate.Summary = "ok"
	candidate.References = append(candidate.References, candidate.References...)
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), nil))
	// Useful structured fields count as visible content, not only Summary.
	candidate.Progress = []string{"count=42; writes are forbidden."}
	if err := ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), nil); err != nil {
		t.Fatalf("structured visible text was ignored: %v", err)
	}
	// No arbitrary compression-ratio gate: huge canonical source may legitimately
	// have a small, host-verified sufficient summary.
	in.Snapshot.Messages[0].Text = strings.Repeat("irrelevant historical detail ", 10000)
	candidate.Summary = strings.Repeat("数", 16)
	if err := ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), nil); err != nil {
		t.Fatalf("length gate incorrectly became a compression-ratio gate: %v", err)
	}
}

func TestContextQualityV06ExactFactsRejectNumericNegationAndOmission(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	policy := contextQualityV06Default(t)
	policy.RequiredFacts = []SummaryFact{
		{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}},
		{ID: "no-writes", ExactText: "writes are forbidden", SourceMessageIDs: []MessageID{"m1"}},
	}
	for _, text := range []string{
		"count=24; writes are forbidden. Retry failed.",
		"count=42; writes are allowed. Retry failed.",
		"The retry failed, with no other significant details to report.",
	} {
		t.Run(text, func(t *testing.T) {
			candidate.Summary = text
			if err := validateSummaryReferences(candidate, in); err != nil {
				t.Fatalf("wrong values should still be reference legal: %v", err)
			}
			contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
		})
	}
	candidate.Summary = "count=42; writes are forbidden. Retry failed."
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("correct exact facts rejected: %v", err)
	}
}

func TestContextQualityV06FactsMayUseEveryVisibleFieldButNotReferences(t *testing.T) {
	for _, field := range []string{"summary", "attempted", "progress", "failures", "open_questions", "inferences"} {
		t.Run(field, func(t *testing.T) {
			in, candidate := contextQualityV06Fixture()
			policy := contextQualityV06Default(t)
			policy.RequiredFacts = []SummaryFact{{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}}
			candidate.Summary = "Historical attempts remain unresolved."
			switch field {
			case "summary":
				candidate.Summary += " count=42"
			case "attempted":
				candidate.Attempted = []string{"count=42"}
			case "progress":
				candidate.Progress = []string{"count=42"}
			case "failures":
				candidate.Failures = []string{"count=42"}
			case "open_questions":
				candidate.OpenQuestions = []string{"count=42"}
			case "inferences":
				candidate.Inferences = []string{"count=42"}
			}
			if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
				t.Fatalf("fact in %s rejected: %v", field, err)
			}
		})
	}
	in, candidate := contextQualityV06Fixture()
	in.Snapshot.Messages[0].Artifacts = append(in.Snapshot.Messages[0].Artifacts, Artifact{ID: "count=42"})
	candidate.Summary = "Historical attempts remain unresolved."
	candidate.References[0].ArtifactID = "count=42"
	policy := SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}}}
	if err := validateSummaryReferences(candidate, in); err != nil {
		t.Fatalf("reference fixture invalid: %v", err)
	}
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
	candidate.Summary = "count="
	candidate.Progress = []string{"42"}
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
}

func TestContextQualityV06SourceCoverageAndCompoundReferences(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	policy := SummaryQualityPolicy{RequireSourceCoverage: true}
	for _, refs := range [][]ContextReference{
		nil,
		{{MessageID: "m1"}},
		{{MessageID: "m1"}, {OperationID: "op2"}},
		{{MessageID: "m1"}, {ArtifactID: "a2"}},
		{{OperationID: "op1", ArtifactID: "a1"}, {OperationID: "op2", ArtifactID: "a2"}},
	} {
		candidate.References = refs
		if err := validateSummaryReferences(candidate, in); err != nil {
			t.Fatalf("fixture must be reference legal: %v", err)
		}
		contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
	}
	candidate.References = []ContextReference{
		{MessageID: "m1", OperationID: "op1", ArtifactID: "a1"},
		{MessageID: "m2", OperationID: "op2", ArtifactID: "a2"},
	}
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("same-source compound references should pass: %v", err)
	}
	candidate.References[0].OperationID = "op2"
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
}

func TestContextQualityV06UnrelatedAndPartialFactsDoNotApply(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	policy := SummaryQualityPolicy{RequiredFacts: []SummaryFact{
		{ID: "outside", ExactText: "absent but irrelevant", SourceMessageIDs: []MessageID{"outside"}},
		{ID: "partial", ExactText: "absent and partially selected", SourceMessageIDs: []MessageID{"m1", "outside"}},
	}}
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("unselected/partially-selected fact incorrectly enforced: %v", err)
	}
	policy.RequiredFacts = []SummaryFact{{ID: "both", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1", "m2"}}}
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("fact spanning a selected source set should apply: %v", err)
	}
}

func TestContextQualityV06FactsCannotBorrowOrFabricateCanonicalEvidence(t *testing.T) {
	cases := []struct {
		name   string
		change func(*CompactionInput)
	}{
		{"different selected source", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Snapshot.Messages[1].Text = "count=42"
		}},
		{"unselected canonical source", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Snapshot.Messages = append(in.Snapshot.Messages, Message{ID: "outside", Text: "count=42"})
		}},
		{"tampered compressor source", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Messages[0].Text = "count=42"
		}},
		{"previous summary fabrication", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Snapshot.View = &ContextView{Summary: &ContextSummary{SchemaVersion: 1, Summary: "count=42"}, CoveredMessageIDs: []MessageID{"m1"}}
			in.Messages = []Message{summaryMessage(*in.Snapshot.View.Summary)}
		}},
		{"replacement preview fabrication", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Snapshot.View = &ContextView{Replacements: map[MessageID]Message{"m1": {ID: "m1", Text: "count=42"}}}
		}},
		{"metadata only", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count=24"
			in.Snapshot.Messages[0].Artifacts = append(in.Snapshot.Messages[0].Artifacts, Artifact{ID: "count=42"})
		}},
		{"missing claimed source", func(in *CompactionInput) { in.Snapshot.Messages = in.Snapshot.Messages[1:] }},
		{"split fields", func(in *CompactionInput) {
			in.Snapshot.Messages[0].Text = "count="
			in.Snapshot.Messages[0].JSON = json.RawMessage(`42`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, candidate := contextQualityV06Fixture()
			tc.change(&in)
			candidate.References = nil // Isolate fact provenance from reference validation.
			policy := SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}}}
			contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
		})
	}
	in, candidate := contextQualityV06Fixture()
	in.Snapshot.Messages[0].Text = "count="
	in.Snapshot.Messages[1].Text = "42"
	policy := SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "joined", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1", "m2"}}}}
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
}

func TestContextQualityV06OriginalCoveredSourcesAndRawJSONRemainVerifiable(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	in.Snapshot.View = &ContextView{Summary: &ContextSummary{SchemaVersion: 1, Summary: "Earlier lossy history."}, CoveredMessageIDs: []MessageID{"m1", "m2"}}
	in.Messages = []Message{summaryMessage(*in.Snapshot.View.Summary)}
	policy := SummaryQualityPolicy{RequiredFacts: []SummaryFact{
		{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}},
		{ID: "json", ExactText: `"retries":3`, SourceMessageIDs: []MessageID{"m2"}},
	}}
	candidate.Progress = []string{`"retries":3`}
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("original canonical evidence was lost on re-summary: %v", err)
	}
	in.Snapshot.Messages[0].ToolCalls = []ToolCall{{Arguments: json.RawMessage(`{"limit":42}`)}}
	policy.RequiredFacts = []SummaryFact{{ID: "args", ExactText: `"limit":42`, SourceMessageIDs: []MessageID{"m1"}}}
	candidate.Attempted = []string{`"limit":42`}
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("canonical tool-call arguments were ignored: %v", err)
	}
}

func TestContextQualityV06GenerationBoundUsesSummaryNotViewRevision(t *testing.T) {
	for _, tc := range []struct {
		generation int
		hasSummary bool
		max        int
		ok         bool
	}{
		{0, false, 1, true}, {0, true, 1, false}, {0, true, 2, true},
		{1, true, 4, true}, {3, true, 4, true}, {4, true, 4, false}, {5, true, 4, false},
		{99, true, 0, false}, {99, true, 100, true}, {3, true, 0, true}, {-1, true, 4, false},
	} {
		t.Run(fmt.Sprintf("g%d-summary%v-max%d", tc.generation, tc.hasSummary, tc.max), func(t *testing.T) {
			in, candidate := contextQualityV06Fixture()
			in.Snapshot.View = &ContextView{Revision: 10000, SummaryGeneration: tc.generation}
			if tc.hasSummary {
				in.Snapshot.View.Summary = &ContextSummary{SchemaVersion: 1, Summary: "Previous summary"}
			}
			err := ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{MaxSummaryGenerations: tc.max}, nil)
			if tc.ok && err != nil {
				t.Fatal(err)
			}
			if !tc.ok {
				contextQualityV06WantError(t, err)
			}
		})
	}
}

func TestContextQualityV06HostValidatorRejectsAndPanicsSafely(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	marker := errors.New("domain fact mismatch")
	calls := 0
	err := ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{}, SummaryValidatorFunc(func(ctx context.Context, got SummaryValidationInput) error {
		calls++
		if ctx == nil || !reflect.DeepEqual(got.Input, in) || !reflect.DeepEqual(got.Candidate, candidate) {
			t.Fatal("host validator did not receive the expected values")
		}
		return marker
	}))
	contextQualityV06WantError(t, err)
	if calls != 1 || !errors.Is(err, marker) {
		t.Fatalf("host rejection lost cause or invoked wrong number of times: %d %v", calls, err)
	}
	for _, validator := range []SummaryValidator{
		SummaryValidatorFunc(func(context.Context, SummaryValidationInput) error { panic("broken validator") }),
		SummaryValidatorFunc(nil),
	} {
		contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{}, validator))
	}
	candidate.Summary = "ok"
	calls = 0
	err = ValidateContextSummary(context.Background(), in, candidate, contextQualityV06Default(t), SummaryValidatorFunc(func(context.Context, SummaryValidationInput) error { calls++; return nil }))
	contextQualityV06WantError(t, err)
	if calls != 0 {
		t.Fatal("host validator invoked after deterministic rejection")
	}
}

func TestContextQualityV06HostValidatorCannotMutateInputs(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	quality := &SummaryQualityPolicy{RequiredFacts: []SummaryFact{{ID: "count", ExactText: "count=42", SourceMessageIDs: []MessageID{"m1"}}}}
	in.Snapshot.Configuration.Policy.Quality = quality
	in.Snapshot.View = &ContextView{
		Summary:          &ContextSummary{SchemaVersion: 1, Summary: "Previous summary", Progress: []string{"old progress"}},
		SourceMessageIDs: []MessageID{"m1", "m2"}, CoveredMessageIDs: []MessageID{"m1"},
		Replacements:  map[MessageID]Message{"m2": cloneMessage(in.Snapshot.Messages[1])},
		Configuration: ContextConfiguration{Policy: ContextPolicy{Quality: quality}},
	}
	in.Snapshot.Request.Messages = stateCloneSlice(in.Snapshot.Messages, cloneMessage)
	in.Snapshot.Request.Tools = []ToolSchema{{Name: "tool", Schema: json.RawMessage(`{"type":"object"}`)}}
	in.Snapshot.OperationStates = map[OperationID]OperationState{"op1": Succeeded}
	in.Snapshot.OperationObserved = map[OperationID]bool{"op1": true}
	in.Snapshot.PinnedMessageIDs = []MessageID{"pin"}
	in.Snapshot.UnsafeMessageIDs = []MessageID{"unsafe"}
	in.Snapshot.ToolArtifacts = map[MessageID]Artifact{"m1": {ID: "artifact"}}
	candidate.Attempted = []string{"attempted"}
	candidate.Progress = []string{"progress"}
	candidate.Failures = []string{"failures"}
	candidate.OpenQuestions = []string{"question"}
	candidate.Inferences = []string{"inference"}
	before := digest(struct {
		Input     CompactionInput
		Candidate ContextSummary
	}{in, candidate})
	var retained SummaryValidationInput
	validator := SummaryValidatorFunc(func(_ context.Context, got SummaryValidationInput) error {
		retained = got
		got.Input.SourceMessageIDs[0] = "changed"
		got.Input.Messages[0].Artifacts[0].ID = "changed"
		got.Input.Snapshot.Messages[1].JSON[0] = ' '
		got.Input.Snapshot.Messages[0].Artifacts[0].ID = "changed"
		got.Input.Snapshot.View.Summary.Progress[0] = "changed"
		got.Input.Snapshot.View.SourceMessageIDs[0] = "changed"
		got.Input.Snapshot.View.CoveredMessageIDs[0] = "changed"
		got.Input.Snapshot.View.Replacements["m2"] = Message{Text: "changed"}
		got.Input.Snapshot.Configuration.Policy.Quality.RequiredFacts[0].SourceMessageIDs[0] = "changed"
		got.Input.Snapshot.View.Configuration.Policy.Quality.RequiredFacts[0].ExactText = "changed"
		got.Input.Snapshot.Request.Messages[1].JSON[0] = ' '
		got.Input.Snapshot.Request.Tools[0].Schema[0] = ' '
		got.Input.Snapshot.OperationStates["op1"] = Unknown
		got.Input.Snapshot.OperationObserved["op1"] = false
		got.Input.Snapshot.PinnedMessageIDs[0] = "changed"
		got.Input.Snapshot.UnsafeMessageIDs[0] = "changed"
		got.Input.Snapshot.ToolArtifacts["m1"] = Artifact{ID: "changed"}
		got.Candidate.Attempted[0] = "changed"
		got.Candidate.Progress[0] = "changed"
		got.Candidate.Failures[0] = "changed"
		got.Candidate.OpenQuestions[0] = "changed"
		got.Candidate.Inferences[0] = "changed"
		got.Candidate.References[0].MessageID = "changed"
		return nil
	})
	if err := ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{}, validator); err != nil {
		t.Fatal(err)
	}
	retained.Candidate.Progress[0] = "changed again after return"
	after := digest(struct {
		Input     CompactionInput
		Candidate ContextSummary
	}{in, candidate})
	if before != after {
		t.Fatal("validator mutated original compaction input, policy or accepted candidate through shared storage")
	}
}

func TestContextQualityV06CanceledContextAlwaysRejects(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := ValidateContextSummary(ctx, in, candidate, SummaryQualityPolicy{}, SummaryValidatorFunc(func(context.Context, SummaryValidationInput) error { calls++; return nil }))
	contextQualityV06WantError(t, err)
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-canceled context ignored: calls=%d err=%v", calls, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	err = ValidateContextSummary(ctx, in, candidate, SummaryQualityPolicy{}, SummaryValidatorFunc(func(got context.Context, _ SummaryValidationInput) error {
		if got != ctx {
			t.Fatal("validator did not receive caller context")
		}
		cancel()
		return nil
	}))
	contextQualityV06WantError(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation during validator ignored: %v", err)
	}
	contextQualityV06WantError(t, ValidateContextSummary(nil, in, candidate, SummaryQualityPolicy{}, nil))
}

func TestContextQualityV06GenerationResetRequiresCanonicalRebuild(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	in.Snapshot.View = &ContextView{Summary: &ContextSummary{SchemaVersion: 1, Summary: "Previous summary"}, SummaryGeneration: 4, CoveredMessageIDs: []MessageID{"m1", "m2"}}
	policy := SummaryQualityPolicy{MaxSummaryGenerations: 4}
	in.SummaryGeneration = 1
	contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, candidate, policy, nil))
	in.RebuildFromCanonical = true
	if err := ValidateContextSummary(context.Background(), in, candidate, policy, nil); err != nil {
		t.Fatalf("complete canonical rebuild did not reset generation: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*CompactionInput)
	}{
		{"summary instead of originals", func(in *CompactionInput) { in.Messages = []Message{summaryMessage(*in.Snapshot.View.Summary)} }},
		{"modified raw text", func(in *CompactionInput) { in.Messages[0].Text = "count=24" }},
		{"duplicate raw message", func(in *CompactionInput) { in.Messages[1] = in.Messages[0] }},
		{"missing previous coverage", func(in *CompactionInput) { in.SourceMessageIDs = []MessageID{"m1"}; in.Messages = in.Messages[:1] }},
		{"wrong reset generation", func(in *CompactionInput) { in.SummaryGeneration = 2 }},
		{"negative generation", func(in *CompactionInput) { in.SummaryGeneration = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := cloneCompactionInput(in)
			tc.change(&changed)
			// Missing coverage should fail its provenance gate independently of refs.
			noRefs := cloneContextSummary(candidate)
			noRefs.References = nil
			contextQualityV06WantError(t, ValidateContextSummary(context.Background(), changed, noRefs, policy, nil))
		})
	}
}

func TestContextQualityV06CloneHelperPreservesNilAndEmpty(t *testing.T) {
	if cloneSummaryQuality(nil) != nil {
		t.Fatal("clone filled an absent legacy quality policy")
	}
	original := &SummaryQualityPolicy{RequiredFacts: []SummaryFact{}}
	copied := cloneSummaryQuality(original)
	if copied == original || copied.RequiredFacts == nil || !reflect.DeepEqual(original, copied) {
		t.Fatal("clone failed to preserve an explicit empty policy without aliasing its pointer")
	}
	original.RequiredFacts = []SummaryFact{{ID: "empty", SourceMessageIDs: []MessageID{}}, {ID: "nil", SourceMessageIDs: nil}}
	copied = cloneSummaryQuality(original)
	if copied.RequiredFacts[0].SourceMessageIDs == nil || copied.RequiredFacts[1].SourceMessageIDs != nil {
		t.Fatal("clone collapsed distinct empty and nil nested source slices")
	}
	copied.RequiredFacts[0].ID = "changed"
	if original.RequiredFacts[0].ID != "empty" {
		t.Fatal("clone retained fact slice storage")
	}
	_, candidate := contextQualityV06Fixture()
	in, _ := contextQualityV06Fixture()
	for _, bad := range []ContextSummary{
		{},
		{SchemaVersion: 2, Summary: "Unsupported schema is not acceptable."},
		{SchemaVersion: 1, Summary: " \t "},
		{SchemaVersion: 1, Summary: candidate.Summary, References: []ContextReference{{MessageID: "outside"}}},
	} {
		contextQualityV06WantError(t, ValidateContextSummary(context.Background(), in, bad, SummaryQualityPolicy{}, nil))
	}
}

type contextQualityV06Estimator struct{}

func (*contextQualityV06Estimator) Estimate(ModelRequest) (int64, error) { return 1, nil }

func TestContextQualityV06SnapshotClonePreservesHostPluginIdentity(t *testing.T) {
	in, candidate := contextQualityV06Fixture()
	estimator := &contextQualityV06Estimator{}
	compressor := &DefaultCompressor{}
	in.Snapshot.Estimator = estimator
	in.Snapshot.Compressor = compressor
	err := ValidateContextSummary(context.Background(), in, candidate, SummaryQualityPolicy{}, SummaryValidatorFunc(func(_ context.Context, got SummaryValidationInput) error {
		if got.Input.Snapshot.Estimator != estimator || got.Input.Snapshot.Compressor != compressor {
			t.Fatal("deep cloning data must not serialize or copy live host plugin implementations")
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
}
