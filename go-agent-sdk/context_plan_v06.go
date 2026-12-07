package agent

import (
	"fmt"
	"sort"
	"strings"
)

// A micro step writes at most one body, then measures its real manifest before
// committing. This deliberately avoids archiving every eligible historical body
// just because a single context threshold was reached.
func planContextMicro(s ContextSnapshot, p ContextPolicy, groups []contextGroup, covered map[MessageID]bool, plan ContextPlan) (ContextPlan, bool, error) {
	if s.DisableMicrocompaction {
		return plan, false, nil
	}
	v := contextNewView(s)
	var candidates []Message
	for _, g := range groups {
		for _, m := range s.Messages[g.start:g.end] {
			if covered[m.ID] || m.Role != "tool" || len(m.Text)+len(m.JSON) <= p.MicrocompactThresholdBytes {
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
	for _, m := range candidates {
		a, stored := s.ToolArtifacts[m.ID]
		if !stored {
			body, err := microContent(m)
			if err != nil {
				return plan, true, err
			}
			plan.Action = "artifacts"
			plan.ArtifactWrites = []ContextArtifactWrite{{MessageID: m.ID, ContentType: "application/json", Content: body}}
			return plan, true, nil
		}
		if a.ID == "" || a.Scope != s.Scope || a.Size < 0 || a.SHA256 == "" {
			return plan, true, fmt.Errorf("invalid stored microcompaction artifact")
		}
		v.Replacements[m.ID] = microMessage(m, a, p.MicrocompactPreviewBytes, s.OperationStates[m.OperationID])
		if !microPreservesRequiredFacts(m, v.Replacements[m.ID], p.Quality) {
			delete(v.Replacements, m.ID)
			continue
		}
		messages, n, err := estimateContextView(s, v)
		if err != nil {
			return plan, true, err
		}
		if n < plan.EstimatedInputTokens {
			plan.Action, plan.View, plan.Messages, plan.EstimatedInputTokens = "project", &v, messages, n
			return plan, true, nil
		}
		// A manifest can be larger than a small original body. Never install a
		// non-reducing replacement and never let it pollute the next trial.
		delete(v.Replacements, m.ID)
	}
	return plan, false, nil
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
	capacity, err := contextCapacity(s.CompressorCapabilities, p.MaxSummaryTokens, p.HeadroomTokens)
	if err != nil {
		plan.Action, plan.Reason = "blocked", err.Error()
		return plan, nil
	}
	fits := func(in CompactionInput) (bool, error) {
		req, err := safeBuildCompaction(compressor, in)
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
