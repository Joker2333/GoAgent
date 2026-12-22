package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// A micro step writes at most one body, then measures its real manifest before
// committing. This deliberately avoids archiving every eligible historical body
// just because a single context threshold was reached.
func planContextMicro(s ContextSnapshot, p ContextPolicy, groups []contextGroup, covered map[MessageID]bool, plan ContextPlan) (ContextPlan, bool, error) {
	if s.DisableMicrocompaction {
		return plan, false, nil
	}
	v := contextNewView(s)
	baseReplacements := len(v.Replacements)
	var candidates []Message
	for _, g := range groups {
		for _, m := range s.Messages[g.start:g.end] {
			if covered[m.ID] || m.Role != "tool" {
				continue
			}
			// Age-based pruning (PruneToolResults) stubs every old tool result:
			// code reads and test output are usually 2-8 KB each, so a size-only
			// threshold never touches the bulk of a source-audit history.
			if !p.PruneToolResults && !s.FallbackCompaction && !p.MicrocompactOnly && len(m.Text)+len(m.JSON) <= p.MicrocompactThresholdBytes {
				continue
			}
			if _, exists := v.Replacements[m.ID]; !exists {
				candidates = append(candidates, m)
			}
		}
	}
	// Largest old results first reduces the number of bodies hidden. Stable ties
	// preserve canonical order; no protected or recent group enters this list.
	sort.SliceStable(candidates, func(i, j int) bool {
		return len(candidates[i].Text)+len(candidates[i].JSON) > len(candidates[j].Text)+len(candidates[j].JSON)
	})
	writePending := false
	for _, m := range candidates {
		a, stored := s.ToolArtifacts[m.ID]
		if !stored {
			if !writePending {
				body, err := microContent(m)
				if err != nil {
					return plan, true, err
				}
				plan.Action = "artifacts"
				plan.ArtifactWrites = []ContextArtifactWrite{{MessageID: m.ID, ContentType: "application/json", Content: body}}
				writePending = true
			}
			continue
		}
		if a.ID == "" || a.Scope != s.Scope || a.Size < 0 || a.SHA256 == "" {
			return plan, true, fmt.Errorf("invalid stored microcompaction artifact")
		}
		if !p.PruneToolResults && !s.FallbackCompaction && !p.MicrocompactOnly {
			// Legacy size-gated microcompaction: one body at a time, and only
			// when that single replacement already reduces the request.
			replacement := microMessage(m, a, p.MicrocompactPreviewBytes, s.OperationStates[m.OperationID])
			if !microPreservesRequiredFacts(m, replacement, p.Quality) {
				continue
			}
			v.Replacements[m.ID] = replacement
			messages, n, err := estimateContextView(s, v)
			if err != nil {
				return plan, true, err
			}
			if n < plan.EstimatedInputTokens {
				plan.Action, plan.View, plan.Messages, plan.EstimatedInputTokens = "project", &v, messages, n
				return plan, true, nil
			}
			delete(v.Replacements, m.ID)
			continue
		}
		replacement := prunedToolMessage(s, m, a, p.MicrocompactPreviewBytes, s.OperationStates[m.OperationID])
		if !microPreservesRequiredFacts(m, replacement, p.Quality) {
			continue
		}
		// Never replace a body with a larger one. The one-time recovery notice
		// that accompanies the first replacement is amortized across the batch
		// of stubs below: requiring the very first stub alone to beat that fixed
		// overhead used to block age-based pruning of 1-3 KB tool results.
		if len(replacement.Text)+len(replacement.JSON) >= len(m.Text)+len(m.JSON) {
			continue
		}
		v.Replacements[m.ID] = replacement
	}
	if (p.PruneToolResults || s.FallbackCompaction || p.MicrocompactOnly) && len(v.Replacements) > baseReplacements {
		messages, n, err := estimateContextView(s, v)
		if err != nil {
			return plan, true, err
		}
		if n < plan.EstimatedInputTokens {
			plan.Action, plan.View, plan.Messages, plan.EstimatedInputTokens = "project", &v, messages, n
			return plan, true, nil
		}
	}
	if writePending {
		return plan, true, nil
	}
	return plan, false, nil
}

// prunedToolMessage replaces an old tool result with a deterministic,
// recoverable stub. Cairn tools carry their payload in JSON (stdout / content)
// rather than Text, so previewing only m.Text (as the legacy size-based
// microcompaction does) would leave the model no clue what the call returned.
func prunedToolMessage(s ContextSnapshot, m Message, a Artifact, preview int, state OperationState) Message {
	x := clone(m)
	exitCode, body := toolResultPreview(m, preview)
	callName, callArgs := "", ""
	for i := len(s.Messages) - 1; i >= 0; i-- {
		found := false
		for _, tc := range s.Messages[i].ToolCalls {
			if tc.ID == m.ToolCallID {
				callName = tc.Name
				callArgs = clipLookupBytes(string(tc.Arguments), 240)
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if state == "" {
		state = "recorded_result_status_not_inferred"
	}
	header := fmt.Sprintf("[pruned historical tool result; tool=%s; args=%s; operation=%s; operation_state=%s", callName, callArgs, m.OperationID, state)
	if exitCode != nil {
		header += fmt.Sprintf("; exit_code=%d", *exitCode)
	}
	header += fmt.Sprintf("; artifact=%s; bytes=%d; sha256=%s; retrieve only through authorized read_artifact]", a.ID, a.Size, a.SHA256)
	x.Text = header
	if body != "" {
		x.Text += "\n" + body
	}
	x.JSON = nil
	x.Artifacts = append(x.Artifacts, a)
	x.Origin = "microcompact_projection"
	return x
}

func toolResultPreview(m Message, preview int) (*int, string) {
	text := m.Text
	var exitCode *int
	if len(m.JSON) > 0 {
		var payload struct {
			ExitCode *int   `json:"exit_code"`
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			Content  string `json:"content"`
		}
		if json.Unmarshal(m.JSON, &payload) == nil {
			exitCode = payload.ExitCode
			if text == "" {
				switch {
				case payload.Content != "":
					text = payload.Content
				case payload.Stdout != "" && payload.Stderr != "":
					text = payload.Stdout + "\n[stderr]\n" + payload.Stderr
				case payload.Stdout != "":
					text = payload.Stdout
				case payload.Stderr != "":
					text = "[stderr]\n" + payload.Stderr
				}
			}
		}
	}
	if text == "" && len(m.JSON) > 0 {
		text = string(m.JSON)
	}
	return exitCode, clipLookupBytes(text, preview)
}

func clipLookupBytes(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	s = s[:limit]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

func estimateContextView(s ContextSnapshot, v ContextView) ([]Message, int64, error) {
	t := s
	t.View, t.ViewRevision = &v, v.Revision
	messages, err := ProjectContext(t)
	if err != nil {
		return nil, 0, err
	}
	req := clone(s.Request)
	req.Messages = messages
	n, err := estimateContextRequest(s.Estimator, req)
	return messages, n, err
}

func contextSummaryGeneration(v *ContextView) int {
	if v == nil || v.Summary == nil {
		return 0
	}
	if v.SummaryGeneration <= 0 {
		return 1 // legacy persisted summary
	}
	return v.SummaryGeneration
}

// candidateContextView is shared by planning and commit validation. Selected IDs
// and previous coverage are always canonical-order, and appended suffixes remain
// untouched. The placeholder used by planning is only an optimistic lower bound;
// it is never committed as a summary.
func candidateContextView(s ContextSnapshot, ids []MessageID, summary ContextSummary, generation int) ContextView {
	v := contextNewView(s)
	v.Summary = clone(&summary)
	v.SummaryGeneration = generation
	covered := map[MessageID]bool{}
	for _, id := range v.CoveredMessageIDs {
		covered[id] = true
	}
	for _, id := range ids {
		covered[id] = true
	}
	v.CoveredMessageIDs = nil
	for _, m := range s.Messages {
		if covered[m.ID] {
			v.CoveredMessageIDs = append(v.CoveredMessageIDs, m.ID)
		} else if v.RawSuffixStart == "" {
			v.RawSuffixStart = m.ID
		}
	}
	return v
}

func planContextSemantic(s ContextSnapshot, p ContextPolicy, groups []contextGroup, covered map[MessageID]bool, plan ContextPlan) (ContextPlan, error) {
	quality, err := normalizeSummaryQuality(p.Quality)
	if err != nil {
		return plan, err
	}
	input := CompactionInput{Snapshot: s, Model: s.CompressorModel, MaxOutputTokens: p.MaxSummaryTokens, TemplateVersion: contextTemplateVersion,
		SummaryGeneration: contextSummaryGeneration(s.View) + 1}
	// Every persisted input is data-only; no closure, tokenizer or host plugin is
	// serialized, and no prewritten artifact payload is retained here.
	input.Snapshot.Estimator, input.Snapshot.Compressor, input.Snapshot.ToolArtifacts = nil, nil, nil
	if s.View != nil && s.View.Summary != nil {
		input.SourceMessageIDs = clone(s.View.CoveredMessageIDs)
		if quality.MaxSummaryGenerations > 0 && contextSummaryGeneration(s.View) >= quality.MaxSummaryGenerations {
			input.RebuildFromCanonical, input.SummaryGeneration = true, 1
			for _, m := range s.Messages {
				if covered[m.ID] {
					input.Messages = append(input.Messages, clone(m))
				}
			}
		} else {
			input.Messages = append(input.Messages, summaryMessage(*s.View.Summary))
		}
	}
	compressor := s.Compressor
	if compressor == nil {
		compressor = DefaultCompressor{}
	}
	// A batch is sized and admitted against the output room the launch uses
	// for the very same request (compactionOutputRoom). Sized against a
	// smaller room it was rejected at launch ("structured compaction request
	// exceeds compressor capacity") with nothing left to retry: every later
	// plan selected the same batch.
	fits := func(in CompactionInput) (bool, error) {
		req, err := safeBuildCompaction(compressor, in)
		if err != nil {
			return false, err
		}
		capacity, err := contextCapacity(s.CompressorCapabilities, compactionOutputRoom(req, in, s.CompressorCapabilities), p.HeadroomTokens)
		if err != nil {
			return false, err
		}
		// Match launchCompaction's kernel-owned envelope before counting it.
		req.Model, req.Purpose, req.Tools, req.MaxOutputTokens = in.Model, "compact", nil, in.MaxOutputTokens
		n, err := estimateContextRequest(s.Estimator, req)
		return n <= capacity, err
	}
	if input.RebuildFromCanonical && len(input.Messages) > 0 {
		ok, err := fits(input)
		if err != nil {
			return plan, err
		}
		if !ok {
			plan.Action, plan.Reason = "blocked", "summary generation limit reached; canonical rebuild exceeds compressor capacity"
			return plan, nil
		}
	}
	limit := p.MaxGroupsPerBatch
	if limit == 0 {
		limit = 8
	}
	selected := 0
	for _, g := range groups {
		if covered[s.Messages[g.start].ID] {
			continue
		}
		trial := input
		trial.Messages = clone(input.Messages)
		trial.SourceMessageIDs = clone(input.SourceMessageIDs)
		for _, m := range s.Messages[g.start:g.end] {
			// Semantic summaries read the canonical source, not a micro preview.
			// A preview alone is insufficient to preserve an exact business fact.
			trial.Messages = append(trial.Messages, clone(m))
			trial.SourceMessageIDs = append(trial.SourceMessageIDs, m.ID)
		}
		ok, err := fits(trial)
		if err != nil {
			return plan, err
		}
		if !ok {
			break
		}
		input = trial
		selected++
		v := candidateContextView(s, input.SourceMessageIDs, ContextSummary{SchemaVersion: 1, Summary: "Pending summary."}, input.SummaryGeneration)
		_, optimistic, err := estimateContextView(s, v)
		if err != nil {
			return plan, err
		}
		// No token prediction can know the future summary. Stop at the smallest
		// complete prefix that could meet target, then use the actual candidate
		// at the next planning boundary; cycle/run budgets bound any expansion.
		if optimistic <= plan.TargetTokens || selected >= limit {
			break
		}
	}
	// A generation boundary is not permission to recompress identical coverage
	// again in the same cycle. With no newly eligible complete group, keep the
	// accepted view (or block if it no longer fits) instead of chasing target.
	if selected == 0 {
		plan.Action, plan.Reason = "blocked", "protected context or first complete group cannot be compressed within model capacity"
		return plan, nil
	}
	if len(input.Messages) == 0 || len(input.SourceMessageIDs) == 0 {
		plan.Action, plan.Reason = "blocked", "no canonical source available for bounded compaction"
		return plan, nil
	}
	plan.Action, plan.Compaction = "compact", &input
	return plan, nil
}

// compactionOutputRoom is the output room a compaction request built as
// `built` from `in` is admitted with: the policy's summary bound, unless the
// host compressor asked for more, and never more than the compressor model
// declares. Planning and launching size and admit against this same room,
// each with the request it built itself (a host compressor may refuse to
// build an empty input, so the room is read off a real request).
func compactionOutputRoom(built ModelRequest, in CompactionInput, caps ModelCapabilities) int {
	room := in.MaxOutputTokens
	if built.MaxOutputTokens > room {
		room = built.MaxOutputTokens
	}
	// Reserve room for hidden reasoning on top of the visible summary bound.
	// normalizeContextPolicy has already verified the sum fits the declared
	// output, so this never exceeds caps when ReasoningTokens is configured.
	room += in.Snapshot.Configuration.Policy.ReasoningTokens
	if caps.MaxOutputTokens > 0 && room > caps.MaxOutputTokens {
		room = caps.MaxOutputTokens
	}
	return room
}

func compactionRequiredFacts(in CompactionInput) []SummaryFact {
	policy := in.Snapshot.Configuration.Policy.Quality
	if policy == nil {
		return nil
	}
	selected := map[MessageID]bool{}
	for _, id := range in.SourceMessageIDs {
		selected[id] = true
	}
	var facts []SummaryFact
	for _, fact := range policy.RequiredFacts {
		applies := len(fact.SourceMessageIDs) > 0
		for _, id := range fact.SourceMessageIDs {
			applies = applies && selected[id]
		}
		if applies {
			facts = append(facts, clone(fact))
		}
	}
	return facts
}

func microPreservesRequiredFacts(original, replacement Message, quality *SummaryQualityPolicy) bool {
	if quality == nil {
		return true
	}
	for _, fact := range quality.RequiredFacts {
		for _, id := range fact.SourceMessageIDs {
			if id == original.ID && !strings.Contains(replacement.Text+string(replacement.JSON), fact.ExactText) {
				return false
			}
		}
	}
	return true
}
