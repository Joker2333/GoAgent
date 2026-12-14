package agent

import (
	"context"
	"time"
)

// unitStep is a kernel plan, not an LLM plan. Planning reads one defensive
// ledger snapshot; only controller.commit may mutate an active Run.
type unitStepKind uint8

const (
	stepStop unitStepKind = iota
	stepBudget
	stepLookup
	stepApprove
	stepDispatch
	stepObserve
	stepHost
	stepWait
	stepInbox
	stepDeferred
	stepCheck
	stepVerify
	stepPrepare
	stepModel
)

type unitStep struct {
	kind unitStepKind
	op   Operation
}

func planUnitStep(st State, r Run, now time.Time) (unitStep, error) {
	live, ok := st.Runs[r.ID]
	if !ok || live.SegmentID != r.SegmentID || live.ExecutionEpoch != r.ExecutionEpoch || live.State.Terminal() {
		return unitStep{}, ErrConflict
	}
	if st.StopIntents[r.ID] != "" {
		return unitStep{kind: stepStop}, nil
	}
	if budgetTimeExceeded(st, r, now) {
		return unitStep{kind: stepBudget}, nil
	}
	for _, id := range r.Operations {
		op, ok := st.Operations[id]
		if !ok || op.ID != id || op.RunID != r.ID || op.Scope != r.Scope {
			return unitStep{}, fault("invariant", "missing or foreign operation in run ledger")
		}
		switch op.State {
		case Unknown:
			return unitStep{kind: stepLookup, op: op}, nil
		case Prepared:
			if op.Authorization.Decision == RequireApproval && op.Approval == nil {
				return unitStep{kind: stepApprove, op: op}, nil
			}
			return unitStep{kind: stepDispatch, op: op}, nil
		case InFlight:
			w, waiting := st.Waits[r.ID]
			if op.Kind != RuntimeControl || !waiting || w.OperationID != id {
				return unitStep{}, fault("invariant", "unowned in-flight operation; recover or reconcile before proceeding")
			}
		case Succeeded, FailedKnown, Denied:
			if !op.Observed {
				return unitStep{kind: stepObserve, op: op}, nil
			}
		default:
			return unitStep{}, fault("invariant", "invalid operation state")
		}
	}
	if q := st.HostCommands[r.ID]; len(q) > 0 && q[0].OperationID == "" {
		return unitStep{kind: stepHost}, nil
	}
	if _, ok := st.Waits[r.ID]; ok {
		return unitStep{kind: stepWait}, nil
	}
	// Inbox notices are delivered only at a complete assistant/tool group
	// boundary. While accepted calls are still queued, canonical history has
	// an open assistant(tool_calls) group; inserting a user notice here would
	// split it before the tool results arrive. Settled-but-unobserved ops
	// already returned stepObserve above, so an empty queue means the group is
	// complete (or none is open).
	if len(r.Queue) == 0 {
		for _, m := range st.Inboxes[r.ID] {
			if !m.Delivered {
				return unitStep{kind: stepInbox}, nil
			}
		}
	}
	if r.DeferredFinish != nil && len(st.HostCommands[r.ID]) == 0 {
		return unitStep{kind: stepDeferred}, nil
	}
	if len(r.VerificationQueue) > 0 {
		return unitStep{kind: stepCheck}, nil
	}
	if r.NeedsVerification != "" || r.FinalPending {
		return unitStep{kind: stepVerify}, nil
	}
	if len(r.Queue) > 0 {
		return unitStep{kind: stepPrepare}, nil
	}
	return unitStep{kind: stepModel}, nil
}

func (c *controller) state() (State, error) { return c.engine.cfg.Store.Load(context.Background()) }

// Unknown is a ledger property, never inferred from a failed read.
func unresolvedOperation(st State, r Run) (OperationID, error) {
	for _, id := range r.Operations {
		op, ok := st.Operations[id]
		if !ok || op.ID != id || op.RunID != r.ID || op.Scope != r.Scope {
			return "", fault("invariant", "missing or foreign operation in run ledger")
		}
		if op.State == Unknown || (op.State == InFlight && op.Kind != RuntimeControl) {
			return id, nil
		}
	}
	return "", nil
}

func (c *controller) ioContext(timeout time.Duration) (context.Context, context.CancelFunc, error) {
	st, err := c.state()
	if err != nil {
		return nil, nil, err
	}
	remaining := budgetRemainingDuration(st, c.run, c.engine.cfg.Clock.Now())
	if remaining < timeout {
		timeout = remaining
	}
	if timeout <= 0 {
		timeout = time.Nanosecond
	}
	// I/O deadlines are deliberately independent of the caller's context:
	// the SDK registers that context as the caller's INTENT (its cancellation
	// stops scheduling via executionCancelled), while an in-flight step is
	// bounded by its own budget deadline and aborted by the scheduler's
	// stale-I/O watchdog. Deriving from the caller context here coupled the
	// two and changed stop semantics (M5 regression). Keep Background.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	return ctx, cancel, nil
}
func (c *controller) faultAt(point FaultPoint, op Operation) error {
	if c.engine.cfg.Faults != nil {
		return c.engine.cfg.Faults(point, clone(op))
	}
	return nil
}
func (c *controller) next() error {
	st, err := c.state()
	if err != nil {
		return err
	}
	if st.StopIntents[c.run.ID] == "" && c.run.Definition.DecisionAdmission.enabled() {
		for _, id := range c.run.Operations {
			op := st.Operations[id]
			if op.Observed && op.ResultBoundBytes > 0 && op.ResultBytes > op.ResultBoundBytes {
				prompt := "trusted tool exceeded its declared result bound; actual effect/result retained; correct the host tool and inspect before starting new work"
				if err := c.commit("tool_result_bound_breached", op.ID, "", func(_ *State, r *Run) error {
					r.Diagnostic = Diagnostic{Code: "tool_result_bound_breached", Message: prompt, ResultBytes: int64(op.ResultBytes), SuggestedAction: "Inspect the committed observation; do not replay effects. Cancel this run and repair the host's bounded receipt contract."}
					return nil
				}); err != nil {
					return err
				}
				return c.suspend(ReasonContext, prompt, op.ID)
			}
		}
	}
	step, err := planUnitStep(st, c.run, c.engine.cfg.Clock.Now())
	if err != nil {
		return err
	}
	switch step.kind {
	case stepStop:
		return c.acceptControl(st.StopIntents[c.run.ID])
	case stepBudget:
		return c.suspend(ReasonBudget, "active duration or deadline exhausted", "")
	case stepLookup:
		run, op := clone(c.run), step.op
		return c.spawn("lookup", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
			r, found, err := c.engine.gateway.lookup(ctx, run, op)
			return ioResult{op: op, result: r, found: found, err: err}
		})
	case stepApprove:
		return c.suspend(ReasonApproval, "approve frozen tool arguments", step.op.ID)
	case stepDispatch:
		return c.dispatch(step.op)
	case stepObserve:
		return c.consume(step.op)
	case stepHost:
		_, err := c.prepareHostCommand(st)
		return err
	case stepWait:
		_, err := c.settleWait()
		return err
	case stepInbox:
		return c.deliverInbox()
	case stepDeferred:
		d := *c.run.DeferredFinish
		if d.State != Completed {
			return c.finish(d.State, d.Reason, d.Result)
		}
		return c.commit("deferred_final_reconsidered", "", "", func(_ *State, r *Run) error { r.DeferredFinish = nil; return nil })
	case stepCheck:
		return c.prepareVerificationCheck()
	case stepVerify:
		return c.verify()
	case stepPrepare:
		if c.run.Counters.ToolOperations >= c.run.Budget.ToolOperations {
			return c.suspend(ReasonBudget, "tool operation budget exhausted", "")
		}
		run := clone(c.run)
		call := clone(run.Queue[0])
		return c.spawn("prepare", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
			op, err := c.engine.gateway.prepare(ctx, run, call)
			return ioResult{op: op, err: err}
		})
	case stepModel:
		return c.request("main", nil)
	default:
		return fault("invariant", "invalid unit step")
	}
}
func (c *controller) dispatch(op Operation) error {
	run := clone(c.run)
	return c.spawn("authorize", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
		return ioResult{op: op, err: c.engine.gateway.check(ctx, run, op)}
	})
}
func (c *controller) request(purpose string, evidence *EvidenceBundle) error {
	return c.buildRequest(purpose, evidence)
}
