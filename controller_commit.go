package agent

import (
	"context"
	"fmt"
)

func (c *controller) commit(kind string, op OperationID, req RequestID, fn func(*State, *Run) error) error {
	var committed Run
	now := c.engine.cfg.Clock.Now()
	elapsed := now.Sub(c.lastActive)
	if elapsed < 0 {
		elapsed = 0
	}
	err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r, ok := st.Runs[c.run.ID]
		if !ok || r.SegmentID != c.segment || r.ExecutionEpoch != c.epoch {
			return ErrConflict
		}
		if r.State.Terminal() {
			return ErrConflict
		}
		r.Counters.ActiveDuration += elapsed
		if fn != nil {
			if err := fn(st, &r); err != nil {
				return err
			}
		}
		ensureMessageIDs(&r)
		if err := checkHistoryLimits(*st, r, c.engine.cfg.Limits); err != nil {
			return err
		}
		r.Checkpoint++
		r.UpdatedAt = now
		st.Runs[r.ID] = r
		budgetRefreshActivity(st, now)
		if r.State == Suspended || r.State.Terminal() {
			st.Boundaries[c.segment] = Boundary{Run: clone(r), SegmentID: c.segment}
		}
		appendEvent(st, r, kind, "", c.engine.cfg.Clock, op, req)
		if err := checkStateBytes(*st, c.engine.cfg.Limits); err != nil {
			return err
		}
		committed = clone(r)
		return nil
	})
	if err != nil {
		return fmt.Errorf("persist %s: %w", kind, err)
	}
	c.run = committed
	c.lastActive = now
	c.engine.notifyScheduler()
	return nil
}
func (c *controller) acceptControl(kind string) error {
	if c.stop == "cancel" {
		return nil
	}
	if kind != "pause" && kind != "cancel" {
		return ErrConflict
	}
	c.stop = kind
	err := c.commit("stop_requested", "", "", func(st *State, r *Run) error {
		changed := false
		for id, node := range st.Runs {
			if descendant(*st, id, r.ID) && !node.State.Terminal() && st.StopIntents[id] != "cancel" && st.StopIntents[id] != kind {
				st.StopIntents[id] = kind
				changed = true
			}
		}
		if changed {
			tree := st.Trees[rootID(*r)]
			tree.Version++
			st.Trees[rootID(*r)] = tree
		}
		if kind == "cancel" {
			r.CancellationRequested = true
		}
		if kind == "cancel" && r.State == Running {
			return transition(r, Cancelling)
		}
		return nil
	})
	if c.ioCancel != nil {
		c.ioCancel()
	}
	return err
}
func (c *controller) suspend(reason StopReason, prompt string, op OperationID) error {
	return c.suspendInbox(reason, prompt, op, 0)
}
func (c *controller) suspendInbox(reason StopReason, prompt string, op OperationID, through uint64) error {
	return c.commit("run_suspended", op, "", func(st *State, r *Run) error {
		if err := transition(r, Suspended); err != nil {
			return err
		}
		if through > 0 {
			markInboxProcessed(st, r, through)
		}
		r.Reason = reason
		if reason == ReasonBudget || reason == ReasonContext {
			if r.Diagnostic.Message != prompt {
				r.Diagnostic = basicStopDiagnostic(reason, prompt)
			}
		}
		r.Pending = &PendingRequest{ID: c.engine.cfg.IDs.NewID(), Kind: reason, OperationID: op, Prompt: prompt}
		if reason == ReasonApproval {
			r.Pending.ExpiresAt = c.engine.cfg.Clock.Now().Add(c.engine.cfg.ApprovalTTL)
		}
		r.Checkpoint++
		st.Boundaries[c.segment] = Boundary{Run: clone(*r), SegmentID: c.segment}
		return nil
	})
}
