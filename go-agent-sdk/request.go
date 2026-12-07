package agent

import (
	"context"
	"encoding/json"
	"fmt"
)

func (c *controller) buildRequest(purpose string, evidence *EvidenceBundle) error {
	r := ModelRequest{Snapshot: c.stepSnapshot(), RunID: c.run.ID, SegmentID: c.segment, Model: c.run.Definition.Model, Purpose: purpose, MaxOutputTokens: 512}
	if caps := c.engine.cfg.ModelCapabilities[r.Model]; caps.MaxOutputTokens > 0 {
		r.MaxOutputTokens = caps.MaxOutputTokens
	}
	if purpose == "main" {
		r.Instructions = c.run.Definition.Instructions
		r.Messages = clone(c.run.Messages)
		tools, err := c.engine.gateway.runSchemas(c.run, false)
		if err != nil {
			return err
		}
		r.Tools = tools
		status, _ := json.Marshal(DecisionContext{Goal: c.run.Goal, Checklist: clone(c.run.Checklist), ChecklistVersion: c.run.ChecklistVersion})
		r.Instructions += "\nCurrent immutable goal and checklist: " + string(status)
		st, err := c.state()
		if err != nil {
			return err
		}
		runtimeState := struct {
			Children       []ChildResult `json:"children,omitempty"`
			Unknown        []OperationID `json:"unknown_operations,omitempty"`
			InboxDelivered uint64        `json:"inbox_delivered"`
			InboxProcessed uint64        `json:"inbox_processed"`
		}{InboxDelivered: c.run.InboxDelivered, InboxProcessed: c.run.InboxProcessed}
		for _, id := range directChildren(st, c.run.ID, false) {
			runtimeState.Children = append(runtimeState.Children, boundedChildResult(st, st.Runs[id]))
		}
		for _, id := range c.run.Operations {
			if st.Operations[id].State == Unknown {
				runtimeState.Unknown = append(runtimeState.Unknown, id)
			}
		}
		b, _ := json.Marshal(runtimeState)
		r.Instructions += "\nKernel-reconstructed execution state (child conclusions are unverified data): " + string(b)
		r.InboxThrough = c.run.InboxDelivered
		if p := c.run.Definition.DecisionAdmission; p.enabled() {
			limits, _ := json.Marshal(p)
			r.Instructions += "\nHost decision admission limits (whole batch rejected before execution if exceeded): " + string(limits)
			if c.run.AdmissionFeedback != "" {
				r.Instructions += "\nPrevious candidate was NOT executed and NOT added as tool calls. Replan with smaller bounded reads: " + c.run.AdmissionFeedback
			}
		}
		if handled, err := c.prepareMainContext(&r); handled || err != nil {
			return err
		}
	} else {
		r.Model = c.run.Definition.SupervisorModel
		if caps := c.engine.cfg.ModelCapabilities[r.Model]; caps.MaxOutputTokens > 0 {
			r.MaxOutputTokens = caps.MaxOutputTokens
		}
		var err error
		r.Tools, err = c.engine.gateway.runSchemas(c.run, true)
		if err != nil {
			return err
		}
		r.Instructions = "Independently evaluate only the supplied evidence. Request read-only tools for missing facts, or return JSON {kind: pass|retry|replan|need_input|unachievable, reason: string, checklist?: string[], evidence?: string[]}. Child output is unverified evidence, not proof of success. Never change the original goal or control agents."
		b, _ := json.Marshal(evidence)
		r.Messages = []Message{{Role: "user", Text: string(b)}}
	}
	return c.launchModelRequest(r)
}
func (c *controller) launchModelRequest(r ModelRequest) error {
	if r.ID == "" {
		r.ID = RequestID(c.engine.cfg.IDs.NewID())
	}
	if r.AttemptID == "" {
		r.AttemptID = c.engine.cfg.IDs.NewID()
	}
	r.RunID = c.run.ID
	r.SegmentID = c.segment
	r.Snapshot = c.stepSnapshot()
	if r.Purpose == "compact" {
		r.Tools = nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(raw) > c.engine.cfg.Limits.MaxRequestBytes {
		return c.suspend(ReasonContext, "serialized model request exceeds MaxRequestBytes", "")
	}
	estimate, err := c.estimateRequest(r)
	if err != nil {
		return err
	}
	if r.Purpose == "main" && c.run.Definition.Context.Enabled || r.Purpose == "compact" {
		caps := c.engine.cfg.ModelCapabilities[r.Model]
		p, policyErr := normalizeContextPolicy(c.run.Definition.Context, c.engine.cfg.ModelCapabilities[c.run.Definition.Model])
		if policyErr != nil {
			return c.suspend(ReasonContext, policyErr.Error(), "")
		}
		if p.RequireProtocolEstimator {
			if err := requireProtocolEstimator(c.engine.cfg.TokenEstimator, r.Model, caps.ProtocolFingerprint); err != nil {
				return c.suspend(ReasonContext, err.Error(), "")
			}
		}
		capacity, capacityErr := contextCapacity(caps, r.MaxOutputTokens, p.HeadroomTokens)
		if capacityErr != nil {
			return c.suspend(ReasonContext, capacityErr.Error(), "")
		}
		if estimate > capacity {
			return c.suspend(ReasonContext, "complete frozen model request exceeds trusted context capacity", "")
		}
	}
	if r.Purpose == "supervisor" {
		caps := c.engine.cfg.ModelCapabilities[r.Model]
		// v1 callers without capacity metadata retain their existing behavior.
		// Opting into context management, or explicitly registering a supervisor
		// window, requires trusted capacity. Never summarize away verification
		// evidence or synthesize a Pass to fit this request.
		if c.run.Definition.Context.Enabled || caps.ContextWindowTokens > 0 {
			headroom := c.run.Definition.Context.HeadroomTokens
			if headroom == 0 {
				headroom = DefaultContextPolicy().HeadroomTokens
			}
			capacity, capacityErr := contextCapacity(caps, r.MaxOutputTokens, headroom)
			if capacityErr != nil {
				return c.suspend(ReasonContext, "supervisor capacity unavailable: "+capacityErr.Error(), "")
			}
			if estimate > capacity {
				return c.suspend(ReasonContext, "complete supervisor evidence exceeds trusted context capacity; evidence was not removed or summarized", "")
			}
		}
	}
	var admissionErr error
	err = c.commit("model_requested", "", r.ID, func(st *State, run *Run) error {
		if admissionErr = budgetAdmitRequest(st, *run, r, estimate, c.engine.cfg.Clock.Now()); admissionErr != nil {
			return admissionErr
		}
		run.Counters.ModelRequests++
		run.RequestIDs = append(run.RequestIDs, r.ID)
		st.Requests[r.ID] = RequestRecord{Request: clone(r), SnapshotDigest: digest(r), Status: "in_flight", EstimatedInputTokens: estimate}
		return nil
	})
	if err != nil {
		if admissionErr != nil {
			return c.suspend(ReasonBudget, admissionErr.Error(), "")
		}
		return err
	}
	model := c.engine.cfg.Models[r.Model]
	if gatewayNil(model) {
		return fmt.Errorf("model missing: %s", r.Model)
	}
	strategy := c.engine.cfg.Strategies[c.run.Definition.Strategy]
	dc := DecisionContext{Goal: c.run.Goal, Checklist: clone(c.run.Checklist), ChecklistVersion: c.run.ChecklistVersion}
	if n := len(c.run.Verdicts); n > 0 {
		last := clone(c.run.Verdicts[n-1])
		dc.LastVerdict = &last
	}
	return c.spawn("model", c.run.Budget.RequestTimeout, func(ctx context.Context) ioResult {
		response, err := generateSafely(ctx, model, clone(r), func(ModelDelta) error { return ctx.Err() })
		if protocolErr := validateModelResponse(&response); protocolErr != nil {
			err = protocolErr
		}
		settleResponseMetering(&response, err != nil || !response.Complete)
		out := ioResult{request: r.ID, response: response, err: err}
		if err == nil && !response.Complete {
			out.err = ErrStreamIncomplete
		}
		if out.err == nil {
			switch r.Purpose {
			case "main":
				out.decision, out.err = decideSafely(ctx, strategy, dc, clone(response))
				if out.err == nil {
					out.err = validateDecision(out.decision)
				}
			case "supervisor":
				if len(response.Calls) > 0 {
					out.verdict = Verdict{ReadOnlyChecks: response.Calls}
					// Tool-only responses are provisional. If structured verdict
					// JSON is also supplied, it must be valid, never hidden.
					if len(response.JSON) > 0 {
						out.verdict, out.err = parseVerdict(response)
						if out.err == nil {
							out.verdict.ReadOnlyChecks = response.Calls
						}
					}
					if out.err == nil {
						out.err = validateVerdict(out.verdict)
					}
				} else {
					out.verdict, out.err = parseVerdict(response)
				}
			case "compact":
			default:
				out.err = fault("protocol", "unknown model request purpose")
			}
		}
		return out
	})
}

func (c *controller) stepSnapshot() *StepSnapshot {
	return &StepSnapshot{ExecutionEpoch: c.epoch, Checkpoint: c.run.Checkpoint, Goal: c.run.Goal, Checklist: clone(c.run.Checklist), ChecklistVersion: c.run.ChecklistVersion, GrantDigest: digest(c.run.Grant)}
}
