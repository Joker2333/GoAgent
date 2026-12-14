package agent

import "strings"

func basicStopDiagnostic(reason StopReason, prompt string) Diagnostic {
	d := Diagnostic{Message: prompt, Code: string(reason)}
	if reason == ReasonBudget {
		d.SuggestedAction = "Inspect the ancestor budget ledger before explicitly resuming; unknown exposure is not refunded."
		switch {
		case strings.Contains(prompt, "unknown exposure"):
			d.Code = "usage_unknown_exposure"
		case strings.Contains(prompt, "token"):
			d.Code = "token_budget_unavailable"
		case strings.Contains(prompt, "model request"):
			d.Code = "model_request_limit"
		case strings.Contains(prompt, "tool operation"):
			d.Code = "tool_operation_limit"
		case strings.Contains(prompt, "duration") || strings.Contains(prompt, "deadline"):
			d.Code = "time_budget_exhausted"
		}
	} else if reason == ReasonContext {
		d.SuggestedAction = "Use smaller bounded pages or explicitly revise host capacity; protected history was not removed."
		switch {
		case strings.Contains(prompt, "summary request limit"):
			d.Code = "summary_request_limit"
		case strings.Contains(prompt, "generation"):
			d.Code = "summary_generation_limit"
		case strings.Contains(prompt, "cooldown"):
			d.Code = "summary_failure_cooldown"
		case strings.Contains(prompt, "supervisor evidence"):
			d.Code = "supervisor_evidence_capacity"
		case strings.Contains(prompt, "protected"):
			d.Code = "protected_context_capacity"
		case strings.Contains(prompt, "decision admission"):
			d.Code = "decision_replan_limit"
		default:
			d.Code = "context_capacity"
		}
	}
	return d
}

// protectedContextFloor is a diagnostic planning estimate, not a proof that a
// provider accepts the request. It measures complete fixed framing plus every
// canonical group that policy forbids compressing, omitting only eligible groups.
func protectedContextFloor(s ContextSnapshot, p ContextPolicy) (fixed, floor int64, err error) {
	groups, err := contextEligible(s, p)
	if err != nil {
		return 0, 0, err
	}
	eligible := map[MessageID]bool{}
	for _, g := range groups {
		for _, m := range s.Messages[g.start:g.end] {
			eligible[m.ID] = true
		}
	}
	req := clone(s.Request)
	req.Messages = nil
	fixed, err = estimateContextRequest(s.Estimator, req)
	if err != nil {
		return 0, 0, err
	}
	for _, m := range s.Messages {
		if !eligible[m.ID] {
			req.Messages = append(req.Messages, clone(m))
		}
	}
	floor, err = estimateContextRequest(s.Estimator, req)
	return
}
func (c *controller) suspendContextPlan(plan ContextPlan, s ContextSnapshot, p ContextPolicy, code, prompt string) error {
	fixed, floor, _ := protectedContextFloor(s, p)
	d := basicStopDiagnostic(ReasonContext, prompt)
	if code != "" {
		d.Code = code
	}
	d.CapacityTokens = plan.CapacityTokens
	d.EstimatedInputTokens = plan.EstimatedInputTokens
	d.FixedTokens = fixed
	d.ProtectedTokens = floor
	d.Estimator = DescribeTokenEstimator(c.engine.cfg.TokenEstimator, s.Request.Model)
	if err := c.commit("context_diagnosed", "", "", func(_ *State, r *Run) error { r.Diagnostic = d; return nil }); err != nil {
		return err
	}
	return c.suspend(ReasonContext, prompt, "")
}
func contextLowYield(st State, r Run, cycle string, percent int) bool {
	if percent <= 0 || r.ContextViewID == "" {
		return false
	}
	for _, q := range st.Compactions {
		if q.RunID == r.ID && q.CycleID == cycle && q.Status == "committed" && q.ViewID == r.ContextViewID && q.EstimatedBeforeTokens > 0 {
			saved := q.EstimatedBeforeTokens - q.EstimatedAfterTokens
			// Division avoids multiplication overflow; comparison is conservative by
			// at most one token at an integer percentage boundary.
			return saved < contextPercent(q.EstimatedBeforeTokens, percent)
		}
	}
	return false
}
