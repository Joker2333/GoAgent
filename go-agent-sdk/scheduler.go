package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"
)

func (e *Engine) notifyScheduler() {
	select {
	case e.schedulerWake <- struct{}{}:
	default:
	}
}

// Execution-context callbacks only publish a hint. The current ledger and
// current context are rechecked under Engine.mu, so a retired segment's callback
// cannot cancel its replacement.
type executionWatch struct {
	ctx     context.Context
	epoch   uint64
	segment SegmentID
	stop    func() bool
}

func sameExecutionContext(a, b context.Context) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b) && reflect.TypeOf(a).Comparable() && a == b
}

func (e *Engine) syncExecutionWatchesLocked(runs map[RunID]Run) {
	if e.executionWatches == nil {
		e.executionWatches = map[RunID]executionWatch{}
	}
	for id, watch := range e.executionWatches {
		r, exists := runs[id]
		ctx := e.rootContexts[id]
		if !exists || r.State.Terminal() || ctx == nil || ctx.Err() != nil || r.ExecutionEpoch != watch.epoch || r.SegmentID != watch.segment || !sameExecutionContext(ctx, watch.ctx) {
			watch.stop()
			delete(e.executionWatches, id)
		}
	}
	{
		e.rootCtxMu.RLock()
		snapshot := make(map[RunID]context.Context, len(e.rootContexts))
		for id, ctx := range e.rootContexts {
			snapshot[id] = ctx
		}
		e.rootCtxMu.RUnlock()
		for id, ctx := range snapshot {
			r, exists := runs[id]
			if !exists || r.State.Terminal() || ctx == nil || ctx.Done() == nil || ctx.Err() != nil {
				continue
			}
			if _, exists := e.executionWatches[id]; !exists {
				e.executionWatches[id] = executionWatch{ctx: ctx, epoch: r.ExecutionEpoch, segment: r.SegmentID, stop: context.AfterFunc(ctx, e.notifyScheduler)}
			}
		}
	}
}

func (e *Engine) executionCancelled(r Run) bool {
	for _, id := range []RunID{r.ID, rootID(r)} {
		e.rootCtxMu.RLock()
		ctx := e.rootContexts[id]
		e.rootCtxMu.RUnlock()
		if ctx != nil && ctx.Err() != nil {
			return true
		}
	}
	return false
}
func (e *Engine) asyncError(ids ...RunID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.schedulerErr != nil {
		return e.schedulerErr
	}
	for _, id := range ids {
		if err := e.runErrors[id]; err != nil {
			return err
		}
	}
	return nil
}
func (e *Engine) schedulerLoop() {
	defer close(e.schedulerDone)
	defer func() {
		e.mu.Lock()
		for id, watch := range e.executionWatches {
			watch.stop()
			delete(e.executionWatches, id)
		}
		e.mu.Unlock()
		e.notifyObserverErrors()
	}()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		err := e.schedule()
		e.mu.Lock()
		hadError := e.schedulerErr != nil
		e.schedulerErr = err
		next := e.schedulerNext
		e.mu.Unlock()
		if err != nil || hadError {
			e.notifyObserverErrors()
		}
		var tick <-chan time.Time
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		if !next.IsZero() {
			d := next.Sub(e.cfg.Clock.Now())
			if d < 0 {
				d = 0
			}
			timer = time.NewTimer(d)
			tick = timer.C
		}
		select {
		case <-e.schedulerStop:
			return
		case <-e.schedulerWake:
		case <-tick:
		}
	}
}
func canSchedule(st State, r Run) bool {
	if r.ParentRunID == "" {
		return true
	}
	for id := r.ParentRunID; id != ""; {
		ancestor, ok := st.Runs[id]
		if !ok || ancestor.State.Terminal() {
			return false
		}
		cap := ancestor.Definition.Delegation.MaxConcurrent
		if cap > 0 {
			active := 0
			for rid, other := range st.Runs {
				if rid != id && rid != r.ID && descendant(st, rid, id) && (other.State == Running || other.State == Cancelling) {
					active++
				}
			}
			if active >= cap {
				return false
			}
		}
		id = ancestor.ParentRunID
	}
	return true
}

func schedulerReady(st State, r Run, now time.Time) bool {
	if r.State == Created {
		return true
	}
	if r.State != Waiting {
		return false
	}
	w, exists := st.Waits[r.ID]
	if !exists || len(st.HostCommands[r.ID]) > 0 || budgetTimeExceeded(st, r, now) {
		return true
	}
	_, ready := waitReady(st, w, now)
	return ready
}

// This mirrors stopInactive's idempotent cases without settling budget ticks.
// Invalid interrupted ledgers still enter the transaction and surface errors.
func inactiveStopNeeded(st State, r Run, kind string) bool {
	var unknown OperationID
	for _, id := range r.Operations {
		op, ok := st.Operations[id]
		if !ok || op.ID != id || op.RunID != r.ID || op.Scope != r.Scope {
			return true
		}
		if op.State == InFlight && op.Kind != RuntimeControl {
			return true
		}
		if op.State == Unknown {
			unknown = id
		}
	}
	for _, id := range r.RequestIDs {
		q, ok := st.Requests[id]
		if !ok || q.Request.ID != id || q.Request.RunID != r.ID || q.Status == "in_flight" {
			return true
		}
	}
	if kind == "cancel" {
		if !r.CancellationRequested {
			return true
		}
		if w, exists := st.Waits[r.ID]; exists && w.OperationID != "" {
			return true
		}
	}
	if unknown != "" {
		return r.State != Suspended || r.Reason != ReasonReconcile || r.Pending == nil || r.Pending.OperationID != unknown
	}
	if kind == "pause" {
		return r.State != Suspended
	}
	children := directChildren(st, r.ID, true)
	if len(children) == 0 {
		return true
	}
	w, exists := st.Waits[r.ID]
	return r.State != Waiting || r.Pending != nil || r.DeferredFinish == nil || r.DeferredFinish.State != Cancelled || r.DeferredFinish.Reason != ReasonCancel || !exists || !w.Automatic || w.Drain != "cancel" || w.OperationID != "" || !reflect.DeepEqual(w.Targets, children)
}

func (e *Engine) schedulerNeedsUpdate(st State, now time.Time) bool {
	needed := false
	for id, r := range st.Runs {
		if r.State.Terminal() {
			continue
		}
		if e.executionCancelled(r) {
			for target, node := range st.Runs {
				if descendant(st, target, id) && !node.State.Terminal() && st.StopIntents[target] != "cancel" {
					needed = true
					break
				}
			}
		}
		kind := st.StopIntents[id]
		if c := e.controllers[id]; c != nil {
			if kind != "" || budgetTimeExceeded(st, r, now) {
				c.notifyControl()
			}
			continue
		}
		if kind != "" {
			if inactiveStopNeeded(st, r, kind) {
				needed = true
			}
			continue
		}
		if !e.closing && !st.Trees[rootID(r)].RecoveryHold && schedulerReady(st, r, now) && canSchedule(st, r) {
			needed = true
		}
	}
	return needed
}

// Timers are hints just like commit events. Only future actionable deadlines
// are armed: an already exhausted, blocked/held run waits for a capacity/host
// event instead of spinning on a zero-duration timer.
func (e *Engine) nextSchedulerTime(st State, now time.Time) time.Time {
	var next time.Time
	include := func(at time.Time) {
		if at.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	for id, r := range st.Runs {
		if r.State.Terminal() || r.State == Suspended || st.StopIntents[id] != "" || st.Trees[rootID(r)].RecoveryHold || e.closing {
			continue
		}
		if r.State == Waiting {
			if w, ok := st.Waits[id]; ok {
				include(w.Deadline)
			}
		}
		path, err := budgetPath(&st, r)
		if err != nil {
			continue
		}
		for _, node := range path {
			limit, used := node.Budget, node.Counters.ActiveDuration
			active := node.State == Running || node.State == Cancelling
			base := now
			if a, ok := st.BudgetAccounts[node.ID]; ok {
				limit, used, active = a.Limit, a.Counters.ActiveDuration, a.Active
				if !a.LastTick.IsZero() {
					base = a.LastTick
				}
			}
			include(limit.Deadline)
			if active && limit.ActiveDuration > used {
				include(base.Add(limit.ActiveDuration - used))
			}
		}
	}
	return next
}

var errSchedulerUnchanged = errors.New("scheduler: no state change")

func (e *Engine) schedule() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	// The previous timer may be what triggered this pass. A failed read must
	// surface its error and wait for a new event, not re-arm an expired timer.
	e.schedulerNext = time.Time{}
	now := e.cfg.Clock.Now()
	snapshot, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		return err
	}
	e.syncExecutionWatchesLocked(snapshot.Runs)
	// Stale-I/O watchdog: a provider-side hang can outlive the step's own
	// deadline without ever tripping it. Abort steps past deadline+grace; the
	// controller then records the failure through the normal ledger path.
	for _, c := range e.controllers {
		if c.staleIO(now) {
			c.abortStaleIO()
		}
	}
	e.schedulerNext = e.nextSchedulerTime(snapshot, now)
	if e.anyIOActive() && (e.schedulerNext.IsZero() || e.schedulerNext.Sub(now) > 30*time.Second) {
		// Keep waking while any I/O is in flight so the watchdog can fire even
		// when nothing else would schedule a tick.
		e.schedulerNext = now.Add(30 * time.Second)
	}
	if !e.schedulerNeedsUpdate(snapshot, now) && !e.orphanedActorPresent(snapshot) {
		return nil
	}
	launch := []Run{}
	var committed State
	err = e.cfg.Store.Update(context.Background(), func(st *State) error {
		changed := false
		budgetRefreshActivity(st, now)
		for id, r := range st.Runs {
			if e.executionCancelled(r) && !r.State.Terminal() {
				stopChanged := false
				for target, node := range st.Runs {
					// A recorded pause is left alone: the host asked to park this
					// subtree and then dropped its context (a dispatcher stop); an
					// explicit cancel still overrides a pause elsewhere.
					if descendant(*st, target, id) && !node.State.Terminal() && st.StopIntents[target] == "" {
						st.StopIntents[target] = "cancel"
						stopChanged = true
					}
				}
				if stopChanged {
					tree := st.Trees[rootID(r)]
					tree.Version++
					st.Trees[rootID(r)] = tree
					changed = true
				}
			}
		}
		ids := make([]RunID, 0, len(st.Runs))
		for id := range st.Runs {
			ids = append(ids, id)
		}
		if e.cfg.LCASchedule {
			sortLCASchedule(*st, ids)
		} else {
			sort.Slice(ids, func(i, j int) bool {
				a, b := st.Runs[ids[i]], st.Runs[ids[j]]
				if a.Depth != b.Depth {
					return a.Depth > b.Depth
				}
				return ids[i] < ids[j]
			})
		}
		for _, id := range ids {
			r := st.Runs[id]
			if r.State.Terminal() {
				continue
			}
			kind := st.StopIntents[id]
			if c := e.controllers[id]; c != nil {
				if kind != "" || budgetTimeExceeded(*st, r, now) {
					c.notifyControl()
				}
				continue
			}
			if kind != "" {
				if inactiveStopNeeded(*st, r, kind) {
					if err := e.stopInactive(st, &r, kind); err != nil {
						return err
					}
					changed = true
				}
				continue
			}
			if r.State == Running && !e.closing && !st.Trees[rootID(r)].RecoveryHold {
				// No live controller, no stop intent, no recovery hold: the
				// actor died on an error (its last commit failed). Never leave
				// an orphan Running with no executor — park it exactly like a
				// crash so the host can inspect the ledger and explicitly
				// continue. Interrupted I/O is classified, never replayed.
				detail := "controller exited without settling the run"
				if cerr := e.runErrors[id]; cerr != nil {
					detail = cerr.Error()
				}
				opID, cerr := e.classifyInterruptedIO(st, &r)
				if cerr != nil {
					return cerr
				}
				reason := ReasonRecovery
				if opID != "" {
					reason = ReasonReconcile
				}
				if err := transition(&r, Suspended); err != nil {
					return err
				}
				r.Reason = reason
				r.Checkpoint++
				r.UpdatedAt = now
				r.Pending = &PendingRequest{ID: e.cfg.IDs.NewID(), Kind: reason, OperationID: opID, Prompt: "controller lost: " + detail + "; inspect ledger before continuing"}
				st.Runs[id] = r
				// No boundary at park time: the failed settlement must not
				// publish a receipt. In-process observers surface the actor
				// error (error precedence); recover() rebuilds the durable
				// observation boundary for parked runs on the next Engine
				// start, and SignalContinue resumes from the run's Pending.
				appendEvent(st, r, "controller_lost", detail, e.cfg.Clock, opID, "")
				changed = true
				continue
			}
			if e.closing || st.Trees[rootID(r)].RecoveryHold || !schedulerReady(*st, r, now) || !canSchedule(*st, r) {
				continue
			}
			if err := e.validateDefinition(r.Definition); err != nil {
				return fmt.Errorf("resume %s: %w", id, err)
			}
			if err := transition(&r, Running); err != nil {
				return err
			}
			r.ExecutionEpoch++
			r.UpdatedAt = now
			st.Runs[id] = r
			delete(st.WakeIntents, id)
			appendEvent(st, r, "scheduler_resumed", "", e.cfg.Clock, "", "")
			launch = append(launch, r)
			changed = true
		}
		if !changed {
			return errSchedulerUnchanged
		}
		budgetRefreshActivity(st, now)
		if err := checkStateBytes(*st, e.cfg.Limits); err != nil {
			return err
		}
		committed = *st
		return nil
	})
	if errors.Is(err, errSchedulerUnchanged) {
		return nil
	}
	if err != nil {
		return err
	}
	e.syncExecutionWatchesLocked(committed.Runs)
	e.schedulerNext = e.nextSchedulerTime(committed, now)
	for _, r := range launch {
		if r.ParentRunID != "" && e.cfg.Faults != nil {
			st, loadErr := e.cfg.Store.Load(context.Background())
			if loadErr != nil {
				return loadErr
			}
			link := st.AgentLinks[r.ID]
			if err := e.cfg.Faults(BeforeChildLaunch, clone(st.Operations[link.OperationID])); err != nil {
				return err
			}
		}
		e.rootCtxMu.RLock()
		ctx := e.rootContexts[r.ID]
		if ctx == nil {
			ctx = e.rootContexts[rootID(r)]
		}
		e.rootCtxMu.RUnlock()
		if ctx == nil {
			ctx = context.Background()
		}
		e.launchLocked(ctx, r)
	}
	return nil
}

// orphanedActorPresent reports whether any Running run has lost its
// controller without a stop intent or recovery hold. Such runs contribute no
// scheduler wake time and are never scheduler-launchable, so the early exit
// above must not skip them. Created runs relaunch via the resume branch and
// Waiting runs wake with their wait; only Running orphans need the watchdog.
func (e *Engine) orphanedActorPresent(st State) bool {
	if e.closing {
		return false
	}
	for id, r := range st.Runs {
		if r.State != Running {
			continue
		}
		if st.StopIntents[id] != "" || st.Trees[rootID(r)].RecoveryHold {
			continue
		}
		if e.controllers[id] == nil {
			return true
		}
	}
	return false
}

func (e *Engine) stopInactive(st *State, r *Run, kind string) error {
	if r.State.Terminal() {
		return nil
	}
	now := e.cfg.Clock.Now()
	if kind == "cancel" {
		if err := e.abortOwnedWait(st, r); err != nil {
			return err
		}
		r.CancellationRequested = true
	}
	unknown, err := e.classifyInterruptedIO(st, r)
	if err != nil {
		return err
	}
	if unknown != "" {
		if r.State != Suspended || r.Reason != ReasonReconcile || r.Pending == nil || r.Pending.OperationID != unknown {
			r.State = Suspended
			r.Reason = ReasonReconcile
			r.Checkpoint++
			r.UpdatedAt = now
			r.Pending = &PendingRequest{ID: e.cfg.IDs.NewID(), Kind: ReasonReconcile, OperationID: unknown, Prompt: "executor interrupted; reconcile unknown effect before continuing or releasing the tree"}
			st.Boundaries[r.SegmentID] = Boundary{Run: clone(*r), SegmentID: r.SegmentID}
			appendEvent(st, *r, "stop_pending_reconciliation", kind, e.cfg.Clock, unknown, "")
		}
		st.Runs[r.ID] = *r
		return nil
	}
	if kind == "pause" {
		if r.State == Suspended {
			st.Runs[r.ID] = *r
			return nil
		}
		r.State = Suspended
		r.Reason = ReasonPause
		r.Checkpoint++
		r.Pending = &PendingRequest{ID: e.cfg.IDs.NewID(), Kind: ReasonPause, Prompt: "subtree paused by host"}
		r.UpdatedAt = now
		st.Runs[r.ID] = *r
		st.Boundaries[r.SegmentID] = Boundary{Run: clone(*r), SegmentID: r.SegmentID}
		appendEvent(st, *r, "run_suspended", "tree pause", e.cfg.Clock, "", "")
		return nil
	}
	children := directChildren(*st, r.ID, true)
	if len(children) > 0 {
		r.State = Waiting
		r.Pending = nil
		r.DeferredFinish = &DeferredFinish{State: Cancelled, Reason: ReasonCancel, Result: clone(r.Result)}
		st.Waits[r.ID] = WaitRecord{RunID: r.ID, Targets: children, Mode: WaitAll, Automatic: true, Drain: "cancel"}
		st.Runs[r.ID] = *r
		return nil
	}
	r.State = Cancelled
	r.Reason = ReasonCancel
	r.Pending = nil
	r.Checkpoint++
	r.UpdatedAt = now
	terminalHistory(st, r)
	ensureMessageIDs(r)
	st.Runs[r.ID] = *r
	session := st.Sessions[r.SessionID]
	session.ActiveRun = ""
	session.Messages = clone(r.Messages)
	st.Sessions[r.SessionID] = session
	if _, exists := st.Boundaries[r.SegmentID]; !exists {
		st.Boundaries[r.SegmentID] = Boundary{Run: clone(*r), SegmentID: r.SegmentID}
	}
	delete(st.Waits, r.ID)
	delete(st.WakeIntents, r.ID)
	rejectPendingHost(st, *r, fault("stopped", "task canceled before command execution"))
	appendEvent(st, *r, "run_cancelled", "tree cancellation", e.cfg.Clock, "", "")
	return nil
}
func (e *Engine) persistTreeStop(ctx context.Context, id RunID, kind string) error {
	if kind != "pause" && kind != "cancel" {
		return ErrConflict
	}
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		r, ok := st.Runs[id]
		if !ok {
			return ErrNotFound
		}
		if r.State.Terminal() {
			return nil
		}
		tree := st.Trees[rootID(r)]
		tree.Version++
		st.Trees[rootID(r)] = tree
		for target, node := range st.Runs {
			if descendant(*st, target, id) && !node.State.Terminal() && st.StopIntents[target] != "cancel" {
				st.StopIntents[target] = kind
			}
		}
		appendEvent(st, r, "tree_stop_requested", kind, e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err == nil {
		e.notifyScheduler()
	}
	return err
}
