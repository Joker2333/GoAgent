package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
)

func parseVerdict(response ModelResponse) (Verdict, error) {
	b := response.JSON
	if len(b) == 0 {
		b = []byte(response.Text)
	}
	var v Verdict
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fault("supervisor_protocol", err.Error())
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return v, fault("supervisor_protocol", "trailing verdict data")
	}
	if err := validateVerdict(v); err != nil {
		return v, err
	}
	if len(v.ReadOnlyChecks) > 0 {
		return v, nil
	}
	if v.Reason == "" {
		return v, fault("supervisor_protocol", "reason required")
	}
	switch v.Kind {
	case Pass, Retry, Replan, NeedInput, Unachievable:
		return v, nil
	default:
		return v, fault("supervisor_protocol", "invalid verdict")
	}
}
func (c *controller) verify() error {
	st, err := c.state()
	if err != nil {
		return err
	}
	previous, history, err := supervisionEvidenceHistory(c.run)
	if err != nil {
		return err
	}
	bundle := EvidenceBundle{Goal: c.run.Goal, Acceptance: clone(c.run.Definition.Acceptance), Checklist: clone(c.run.Checklist), Previous: previous, History: history}
	for _, id := range c.run.VerificationChecks {
		op, ok := st.Operations[id]
		if !ok || op.RunID != c.run.ID || op.State != Succeeded || !op.Observed || op.Purpose != "verification" {
			return fault("invariant", "invalid verification evidence")
		}
		bundle.Checks = append(bundle.Checks, clone(op))
	}
	if c.run.NeedsVerification != "" {
		op, ok := st.Operations[c.run.NeedsVerification]
		if !ok || op.RunID != c.run.ID || op.State != Succeeded || !op.Observed {
			return fault("invariant", "invalid operation evidence")
		}
		op = clone(op)
		bundle.Operation = &op
	} else {
		bundle.Final = c.run.Result.Text
		bundle.FinalJSON = clone(c.run.Result.JSON)
	}
	if c.engine.cfg.Verifier != nil {
		v := c.engine.cfg.Verifier
		return c.spawn("verify", c.run.Budget.RequestTimeout, func(ctx context.Context) ioResult {
			verdict, err := v.Verify(ctx, clone(bundle))
			return ioResult{verdict: verdict, err: err}
		})
	}
	return c.request("supervisor", &bundle)
}
func (c *controller) applyVerdict(v Verdict) error {
	if err := validateVerdict(v); err != nil {
		return c.suspend(ReasonSupervisor, err.Error(), c.run.NeedsVerification)
	}
	if len(v.ReadOnlyChecks) > 0 {
		return c.queueVerificationChecks(v.ReadOnlyChecks)
	}
	switch v.Kind {
	case Pass, Retry, Replan, NeedInput, Unachievable:
	default:
		return c.suspend(ReasonSupervisor, "invalid supervisor verdict", c.run.NeedsVerification)
	}
	if v.Reason == "" {
		return c.suspend(ReasonSupervisor, "missing supervisor rationale", c.run.NeedsVerification)
	}
	committedEffect := false
	if (v.Kind == Retry || v.Kind == Replan) && c.run.NeedsVerification != "" {
		st, err := c.state()
		if err != nil {
			return err
		}
		op := st.Operations[c.run.NeedsVerification]
		committedEffect = op.State == Succeeded && op.Effect != ReadOnly
	}
	final := c.run.FinalPending
	err := c.commit("verification_recorded", c.run.NeedsVerification, "", func(_ *State, r *Run) error {
		r.Verdicts = append(r.Verdicts, clone(v))
		if v.Kind == Pass {
			r.NeedsVerification = ""
			r.FinalPending = false
		} else if v.Kind == Retry || v.Kind == Replan {
			r.Corrections++
			r.NeedsVerification = ""
			r.FinalPending = false
			discardQueuedCalls(r, "supervisor requested a revised plan")
			if len(v.Checklist) > 0 {
				r.Checklist = clone(v.Checklist)
				r.ChecklistVersion++
			}
			b, _ := json.Marshal(v)
			r.Messages = append(r.Messages, Message{Role: "user", Text: "Independent evaluation (original goal unchanged): " + string(b)})
		}
		return nil
	})
	if err != nil {
		return err
	}
	switch v.Kind {
	case Pass:
		if final {
			result := clone(c.run.Result)
			result.Verification = "verified"
			return c.finish(Completed, "", result)
		}
		return nil
	case NeedInput:
		return c.suspend(ReasonInput, v.Reason, c.run.NeedsVerification)
	case Unachievable:
		return c.suspend(ReasonUnachievable, v.Reason, c.run.NeedsVerification)
	default:
		if committedEffect {
			return c.suspend(ReasonInput, "effect is already committed; obtain external status or human direction, never replay it because verification requested retry: "+v.Reason, "")
		}
		if c.run.Corrections >= c.run.Definition.MaxCorrections {
			return c.suspend(ReasonNoProgress, "correction limit reached: "+v.Reason, "")
		}
		return nil
	}
}
func (c *controller) observeVerification(out ioResult) error {
	if c.stop != "" {
		return nil
	}
	if out.err != nil {
		return c.suspend(ReasonSupervisor, out.err.Error(), c.run.NeedsVerification)
	}
	return c.applyVerdict(out.verdict)
}
