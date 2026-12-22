package agent

import (
	"encoding/json"
	"errors"
	"strings"
)

func (c *controller) observeModel(out ioResult) error {
	if protocolErr := validateModelResponse(&out.response); protocolErr != nil {
		out.err = protocolErr
	}
	settleResponseMetering(&out.response, out.err != nil || !out.response.Complete)
	st, err := c.state()
	if err != nil {
		return err
	}
	req, exists := st.Requests[out.request]
	if !exists || !ownsRequest(req, c.run, c.segment, c.epoch) {
		return ErrConflict
	}
	supervisor := req.Request.Purpose == "supervisor"
	interrupted := false
	if err = c.commit("model_settled", "", out.request, func(st *State, r *Run) error {
		q, exists := st.Requests[out.request]
		if !exists || !ownsRequest(q, *r, c.segment, c.epoch) {
			return ErrConflict
		}
		if q.UsageSettled {
			return ErrConflict
		}
		q.Status = "settled"
		q.Response = clone(out.response)
		if out.err != nil {
			q.Error = asRuntimeError(out.err, "provider")
			if out.response.Usage.Tokens() == 0 && out.response.Metering != MeteringSettled {
				q.Response.Usage.Unknown = true
			}
		}
		if q.Response.Usage.InputTokens < 0 || q.Response.Usage.OutputTokens < 0 {
			return fault("protocol", "negative usage")
		}
		if err := budgetSettleRequest(st, *r, out.request, q.Response.Usage); err != nil {
			return err
		}
		q.UsageSettled = true
		st.Requests[out.request] = q
		r.Counters.Usage.InputTokens += q.Response.Usage.InputTokens
		r.Counters.Usage.OutputTokens += q.Response.Usage.OutputTokens
		r.Counters.Usage.Unknown = r.Counters.Usage.Unknown || q.Response.Usage.Unknown
		session := st.Sessions[r.SessionID]
		session.Usage.InputTokens += q.Response.Usage.InputTokens
		session.Usage.OutputTokens += q.Response.Usage.OutputTokens
		session.Usage.Unknown = session.Usage.Unknown || q.Response.Usage.Unknown
		st.Sessions[r.SessionID] = session
		// A host stop (pause or cancel) cancels in-flight I/O. When this
		// request's failure is observed before the controller reads the stop,
		// the provider would be blamed for it and the run would end Failed
		// instead of paused or cancelled — a parked tree that is failed by
		// its own parking. The persisted stop intent is the authority: the
		// stop owns the outcome and is applied on the next step.
		interrupted = out.err != nil && st.StopIntents[r.ID] != ""
		return nil
	}); err != nil {
		return err
	}
	if req.Request.Purpose == "compact" {
		return c.observeCompaction(out, req.Request)
	}
	if c.stop != "" || interrupted {
		return nil
	}
	if out.err != nil {
		if supervisor {
			return c.suspend(ReasonSupervisor, out.err.Error(), c.run.NeedsVerification)
		}
		if re := asRuntimeError(out.err, ""); re.Code == "context_window_exceeded" {
			return c.suspend(ReasonContext, "provider rejected the context window; inspect capacity/projection and usage before explicitly resuming", "")
		}
		reason := ReasonProvider
		var protocolErr *RuntimeError
		if errors.As(out.err, &protocolErr) && protocolErr.Code == "protocol" {
			reason = ReasonProtocol
		}
		if errors.Is(out.err, ErrStreamIncomplete) {
			reason = ReasonProtocol
		}
		return c.fail(reason, out.err)
	}
	if supervisor {
		return c.applyVerdict(out.verdict)
	}
	d := out.decision
	if err := validateDecision(d); err != nil {
		return c.fail(ReasonProtocol, err)
	}
	if d.NeedInput != "" {
		return c.suspendInbox(ReasonInput, d.NeedInput, "", req.Request.InboxThrough)
	}
	// Strategies cannot make an incomplete or malformed provider response executable.
	seen := map[string]bool{}
	for _, call := range d.Calls {
		if call.ID == "" || seen[call.ID] || call.Name == "" || !json.Valid(call.Arguments) {
			return c.fail(ReasonProtocol, fault("protocol", "invalid or duplicate tool call"))
		}
		seen[call.ID] = true
	}
	if len(d.Calls) > 0 && req.Request.WrapUp {
		// The host announced the last decision; tool calls would not finish
		// inside the budget. Record them as not executed (keeping the
		// assistant/tool pairing intact for providers) and complete with the
		// model's own text, marked partial so nobody reads it as a full result.
		text := strings.TrimSpace(out.response.Text)
		if text == "" {
			text = "run reached its time budget before completing; the final decision proposed tool calls that were not executed"
		}
		if err := c.commit("wrap_up_final", "", out.request, func(st *State, r *Run) error {
			markInboxProcessed(st, r, req.Request.InboxThrough)
			r.Messages = append(r.Messages, Message{Role: "assistant", Text: out.response.Text, ToolCalls: clone(d.Calls)})
			r.Queue = clone(d.Calls)
			discardQueuedCalls(r, "time budget exhausted before execution (wrap-up decision)")
			return nil
		}); err != nil {
			return err
		}
		return c.finish(Completed, "", Result{Text: text, Completeness: "partial", Verification: "unverified"})
	}
	if len(d.Calls) > 0 {
		diagnostic, err := c.decisionAdmission(req.Request, out.response, d.Calls)
		if errors.Is(err, errForbiddenTool) {
			// The tools the role was given are its contract: this is the
			// denial such a call gets without admission, not a re-plan.
			return c.fail(ReasonTool, fault("denied", err.Error()))
		}
		if err != nil {
			return c.suspend(ReasonContext, "decision admission unavailable: "+err.Error(), "")
		}
		if diagnostic.Code != "" {
			return c.rejectDecision(req.Request, diagnostic)
		}
		return c.commit("decision_accepted", "", "", func(st *State, r *Run) error {
			markInboxProcessed(st, r, req.Request.InboxThrough)
			r.AdmissionRetryCount = 0
			r.AdmissionFeedback = ""
			r.Diagnostic = Diagnostic{}
			r.Queue = clone(d.Calls)
			r.Messages = append(r.Messages, Message{Role: "assistant", Text: out.response.Text, ToolCalls: clone(d.Calls)})
			return nil
		})
	}
	if len(d.JSON) > 0 && !json.Valid(d.JSON) {
		return c.fail(ReasonProtocol, fault("protocol", "invalid final JSON"))
	}
	if err := c.commit("decision_processed", "", out.request, func(st *State, r *Run) error { markInboxProcessed(st, r, req.Request.InboxThrough); return nil }); err != nil {
		return err
	}
	result := Result{Text: d.Final, JSON: clone(d.JSON), Completeness: "complete", Verification: "unverified"}
	if c.run.Definition.Supervision != NoSupervision {
		return c.commit("final_proposed", "", "", func(_ *State, r *Run) error {
			r.Result = result
			r.FinalPending = true
			r.VerificationChecks = nil
			return nil
		})
	}
	return c.finish(Completed, "", result)
}
