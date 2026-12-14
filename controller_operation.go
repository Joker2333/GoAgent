package agent

import (
	"context"
	"encoding/json"
)

func (c *controller) consume(op Operation) error {
	err := c.commit("operation_observed", op.ID, "", func(st *State, r *Run) error {
		o, ok := st.Operations[op.ID]
		if !ok || o.ID != op.ID || o.RunID != r.ID || o.Scope != r.Scope || o.Observed || (o.State != Succeeded && o.State != FailedKnown && o.State != Denied) {
			return ErrConflict
		}
		o.Observed = true
		st.Operations[op.ID] = o
		if op.Purpose == "host_control" {
			settleHostCommand(st, r, o)
			b, _ := json.Marshal(o.Result)
			r.Messages = append(r.Messages, Message{Role: "user", Origin: "host_control_result", Text: "Authenticated host control observation (not a model instruction): " + string(b), Artifacts: clone(o.Result.Artifacts)})
			return nil
		}
		if op.Purpose == "verification" {
			r.VerificationChecks = append(r.VerificationChecks, op.ID)
			return nil
		}
		text := op.Result.Text
		if op.Result.Error != nil {
			text = op.Result.Error.Error()
		}
		r.Messages = append(r.Messages, Message{Role: "tool", Text: text, JSON: clone(op.Result.JSON), ToolCallID: op.CallID, OperationID: op.ID, Artifacts: clone(op.Result.Artifacts)})
		if r.Definition.Supervision == StrictSupervision && op.State == Succeeded {
			r.NeedsVerification = op.ID
			r.VerificationChecks = nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	if op.Purpose == "host_control" {
		return nil
	}
	if op.Purpose == "verification" && op.State != Succeeded {
		return c.suspend(ReasonSupervisor, "read-only verification check did not succeed", c.run.NeedsVerification)
	}
	if op.State == Denied {
		return c.fail(ReasonDenied, op.Result.Error)
	}
	if op.State == FailedKnown {
		if recoverableFailure(c.run.Definition, op) || recoverableControlRejection(c.run.Definition, op) {
			// The failure stays FailedKnown in the ledger (observed above, with
			// the error text in the tool message); the model reads the observed
			// negative result and decides the next step.
			return nil
		}
		return c.fail(ReasonTool, op.Result.Error)
	}
	return nil
}

// recoverableControlRejection reports whether a failed runtime-control
// operation is a delegation-policy rejection the model itself can correct:
// spawning a role the policy does not allow, exceeding a depth or spawn
// quota, messaging a closed child or overfilling an inbox. Such a rejection
// says nothing about the health of the runtime, so for a role that opted into
// decision admission it is returned as a tool observation ("role is not
// allowed to spawn") and the next decision may pick an allowed role or
// proceed alone. Ending the run here discarded every paid call of a
// long-lived tree over one malformed request.
//
// Only policy codes qualify. Infrastructure outcomes (stopped trees, seed or
// decode faults, conflicts, authorization, verification and host control)
// keep their fatal or suspended semantics, and a role without decision
// admission keeps the original fail-closed behavior. The bound is the
// tree's control-operation and tool-operation budgets plus the host's
// progress watchdogs; this never grants a capability.
func recoverableControlRejection(d AgentDefinition, op Operation) bool {
	if op.Kind != RuntimeControl || op.Purpose != "" || op.Result.Error == nil || d.DecisionAdmission.MaxReplans <= 0 {
		return false
	}
	switch op.Result.Error.Code {
	case "capability", "role", "depth_limit", "spawn_limit", "inbox_limit", "closed":
		return true
	}
	return false
}

// recoverableFailure reports whether a FailedKnown operation may be consumed
// as an observation instead of failing the run. Eligibility needs both the
// role's explicit opt-in and the persisted proof that this row is a genuine
// tool-reported business negative (BusinessFailure). Kernel-owned failures
// stay fatal regardless of configuration: verification checks, host control,
// runtime control, execution/authorization errors, protocol faults, panics
// and reconciled lookups never carry the flag.
func recoverableFailure(d AgentDefinition, op Operation) bool {
	if op.Purpose != "" || op.Kind == RuntimeControl || !op.BusinessFailure {
		return false
	}
	for _, ref := range d.RecoverableFailures {
		if ref == op.Tool {
			return true
		}
	}
	return false
}
func (c *controller) observePrepared(out ioResult) error {
	if c.stop != "" {
		return nil
	}
	if out.err != nil {
		if out.kind == "prepare_host" {
			return c.rejectHostCommand(out.err)
		}
		if out.kind == "prepare_check" {
			return c.suspend(ReasonSupervisor, out.err.Error(), c.run.NeedsVerification)
		}
		return c.fail(ReasonTool, out.err)
	}
	if err := c.faultAt(BeforePrepared, out.op); err != nil {
		return err
	}
	var admissionErr error
	recordedStop := ""
	if err := c.commit("operation_prepared", out.op.ID, "", func(st *State, r *Run) error {
		if admissionErr = budgetAdmitOperation(st, *r, out.op.ID, out.op.Kind == RuntimeControl); admissionErr != nil {
			recordedStop = st.StopIntents[r.ID]
			return admissionErr
		}
		tree := st.Trees[rootID(*r)]
		if out.op.Kind == RuntimeControl {
			limit := st.Runs[rootID(*r)].Definition.Delegation.MaxControlOps
			if limit > 0 && tree.ControlOperations >= limit {
				admissionErr = fault("budget", "tree runtime control limit reached")
				return admissionErr
			}
			tree.ControlOperations++
			st.Trees[rootID(*r)] = tree
		}
		st.Operations[out.op.ID] = clone(out.op)
		r.Operations = append(r.Operations, out.op.ID)
		if out.kind == "prepare_check" {
			r.VerificationQueue = r.VerificationQueue[1:]
		} else if out.kind == "prepare_host" {
			queue := st.HostCommands[r.ID]
			if len(queue) == 0 {
				return ErrConflict
			}
			queue[0].OperationID = out.op.ID
			st.HostCommands[r.ID] = queue
		} else {
			r.Queue = r.Queue[1:]
		}
		r.Counters.ToolOperations++
		return nil
	}); err != nil {
		if admissionErr != nil {
			if out.kind == "prepare_host" {
				if err := c.rejectHostCommand(admissionErr); err != nil {
					return err
				}
			}
			if recordedStop != "" {
				return c.applyRecordedStop(recordedStop)
			}
			return c.suspend(ReasonBudget, admissionErr.Error(), "")
		}
		return err
	}
	return c.faultAt(AfterPrepared, out.op)
}
func (c *controller) observeAuthorized(out ioResult) error {
	if out.op.State != Prepared || out.op.RunID != c.run.ID || out.op.Scope != c.run.Scope {
		return ErrConflict
	}
	if c.stop != "" {
		return nil
	}
	if out.err != nil {
		if err := c.commit("operation_denied", out.op.ID, "", func(st *State, _ *Run) error {
			op, ok := st.Operations[out.op.ID]
			if !ok || !sameOperationLease(op, out.op) {
				return ErrConflict
			}
			op.State = Denied
			op.Result = ToolResult{Error: asRuntimeError(out.err, "authorization")}
			st.Operations[op.ID] = op
			return nil
		}); err != nil {
			return err
		}
		if out.op.Purpose == "verification" {
			return c.suspend(ReasonSupervisor, out.err.Error(), c.run.NeedsVerification)
		}
		if out.op.Purpose == "host_control" {
			return nil
		}
		return c.fail(ReasonDenied, out.err)
	}
	if out.op.Kind == RuntimeControl {
		return c.executeRuntime(out.op)
	}
	op := clone(out.op)
	op.State = InFlight
	op.Attempts = append(op.Attempts, c.engine.cfg.IDs.NewID())
	op.UpdatedAt = c.engine.cfg.Clock.Now()
	if err := c.commit("operation_dispatched", op.ID, "", func(st *State, r *Run) error {
		if st.StopIntents[r.ID] != "" {
			return fault("stopped", "tree is stopping")
		}
		current, ok := st.Operations[op.ID]
		if !ok || !sameOperationLease(current, out.op) {
			return ErrConflict
		}
		st.Operations[op.ID] = op
		return nil
	}); err != nil {
		if re := asRuntimeError(err, ""); re.Code == "stopped" {
			st, loadErr := c.state()
			if loadErr != nil {
				return loadErr
			}
			return c.acceptControl(st.StopIntents[c.run.ID])
		}
		return err
	}
	if err := c.faultAt(AfterInFlight, op); err != nil {
		return err
	}
	run := clone(c.run)
	return c.spawn("tool", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
		r, err := c.engine.gateway.execute(ctx, run, op)
		return ioResult{op: op, result: r, err: err}
	})
}
func (c *controller) observeTool(out ioResult) error {
	runtimeRead := out.op.Kind == RuntimeControl && out.op.Effect == ReadOnly && (out.op.Tool.Name == "read_artifact" || out.op.Tool.Name == "read_context" || out.op.Tool.Name == "read_verdicts")
	if out.op.RunID != c.run.ID || out.op.Scope != c.run.Scope || (out.op.State != InFlight && !(runtimeRead && out.op.State == Prepared)) {
		return ErrConflict
	}
	if err := c.faultAt(AfterToolReturn, out.op); err != nil {
		return err
	}
	// A business negative result is an error the tool itself reported from a
	// real execution; kernel-wrapped failures, protocol rewrites and Unknown
	// outcomes (which await reconciliation) all clear it.
	business := out.err == nil && out.result.Error != nil && !out.result.Unknown
	if out.err != nil && out.result.Error == nil {
		out.result.Error = asRuntimeError(out.err, "execution")
		out.result.Unknown = out.op.Effect != ReadOnly
	}
	if c.stop != "" && out.err != nil && out.op.Effect != ReadOnly {
		out.result.Unknown = true
	}
	if err := validateToolResult(&out.result, c.run.Scope); err != nil {
		out.result.Error = asRuntimeError(err, "protocol")
		out.result.Unknown = out.op.Effect != ReadOnly
		business = false
	}
	encodedResult, err := json.Marshal(out.result)
	if err != nil {
		return err
	}
	result, err := c.limitResult(out.result)
	if err != nil {
		return err
	}
	if err = c.faultAt(BeforeResultCommit, out.op); err != nil {
		return err
	}
	return c.commit("operation_settled", out.op.ID, "", func(st *State, _ *Run) error {
		op, ok := st.Operations[out.op.ID]
		if !ok || !sameOperationLease(op, out.op) {
			return ErrConflict
		}
		op.Result = clone(result)
		op.ResultBytes = len(encodedResult)
		op.BusinessFailure = business
		if result.Unknown {
			op.State = Unknown
		} else if result.Error != nil {
			op.State = FailedKnown
		} else {
			op.State = Succeeded
		}
		op.UpdatedAt = c.engine.cfg.Clock.Now()
		st.Operations[op.ID] = op
		for _, a := range result.Artifacts {
			st.Artifacts[a.ID] = a
		}
		return nil
	})
}
func (c *controller) observeLookup(out ioResult) error {
	if out.op.State != Unknown || out.op.RunID != c.run.ID || out.op.Scope != c.run.Scope {
		return ErrConflict
	}
	if err := validateToolResult(&out.result, c.run.Scope); err != nil {
		out.err = err
	}
	if out.err == nil && out.found && !out.result.Unknown {
		limited, err := c.limitResult(out.result)
		if err != nil {
			return err
		}
		out.result = limited
		return c.commit("operation_reconciled", out.op.ID, "", func(st *State, _ *Run) error {
			op, ok := st.Operations[out.op.ID]
			if !ok || !sameOperationLease(op, out.op) {
				return ErrConflict
			}
			op.Result = clone(out.result)
			if op.Result.Error != nil {
				op.State = FailedKnown
			} else {
				op.State = Succeeded
			}
			// A reconciled lookup is a trusted query answer, not a tool's
			// self-reported known negative; it must never qualify for
			// RecoverableFailures. This also clears any stale flag persisted
			// by v0.8.1 on an Unknown row before reconciliation.
			op.BusinessFailure = false
			op.UpdatedAt = c.engine.cfg.Clock.Now()
			st.Operations[op.ID] = op
			return nil
		})
	}
	if c.stop != "" {
		return nil
	}
	if c.engine.gateway.canRetry(out.op) && out.err == nil && len(out.op.Attempts) < 3 {
		return c.commit("operation_retry_prepared", out.op.ID, "", func(st *State, _ *Run) error {
			op, ok := st.Operations[out.op.ID]
			if !ok || !sameOperationLease(op, out.op) {
				return ErrConflict
			}
			op.State = Prepared
			op.Result = ToolResult{}
			op.BusinessFailure = false
			st.Operations[op.ID] = op
			return nil
		})
	}
	return c.suspend(ReasonReconcile, "unknown result: query unavailable or safe replay not supported", out.op.ID)
}
