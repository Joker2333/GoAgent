package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

func receiptKey(kind string, parent RunID, id string) string {
	return kind + ":" + digest(struct {
		Parent RunID
		ID     string
	}{parent, id})
}

// submitControl persists an intent only. A canceled observation does not revoke
// an accepted command; callers retry with the same command ID to obtain its receipt.
func (e *Engine) submitControl(ctx context.Context, parent RunID, scope Scope, id, name string, args any) (ToolResult, error) {
	if id == "" {
		return ToolResult{}, fault("command", "command ID is required")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return ToolResult{}, err
	}
	if len(raw) > e.cfg.Limits.MaxRequestBytes {
		return ToolResult{}, fault("command_limit", "host command payload exceeds MaxRequestBytes")
	}
	command := HostCommandRecord{ID: id, Call: ToolCall{ID: "host/" + id, Name: name, Arguments: raw}}
	command.Digest = digest(command.Call)
	key := receiptKey("host", parent, id)
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return ToolResult{}, ErrClosed
	}
	err = e.cfg.Store.Update(ctx, func(st *State) error {
		r, ok := st.Runs[parent]
		if !ok || r.Scope != scope {
			return ErrNotFound
		}
		if old, ok := st.Commands[key]; ok {
			if old.Digest != command.Digest {
				return ErrConflict
			}
			return nil
		}
		for _, old := range st.HostCommands[parent] {
			if old.ID == id {
				if old.Digest != command.Digest {
					return ErrConflict
				}
				return nil
			}
		}
		if r.State != Running && r.State != Waiting {
			return fault("state", "parent must be autonomously active to accept control commands")
		}
		if st.StopIntents[parent] != "" || st.Trees[rootID(r)].RecoveryHold {
			return fault("stopped", "tree is not accepting commands")
		}
		if len(st.HostCommands[parent]) >= 64 {
			return fault("command_limit", "host command queue is full")
		}
		st.HostCommands[parent] = append(st.HostCommands[parent], command)
		appendEvent(st, r, "host_command_accepted", name, e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
	e.mu.Unlock()
	if err != nil {
		return ToolResult{}, err
	}
	e.notifyScheduler()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		st, err := e.cfg.Store.Load(ctx)
		if err != nil {
			return ToolResult{}, err
		}
		if receipt, ok := st.Commands[key]; ok {
			result := clone(receipt.Result)
			if result.Error != nil {
				return result, result.Error
			}
			return result, nil
		}
		if err := e.asyncError(parent); err != nil {
			return ToolResult{}, err
		}
		select {
		case <-ctx.Done():
			return ToolResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
func (e *Engine) SpawnAgent(ctx context.Context, parent RunID, scope Scope, spec SpawnSpec) (ChildReceipt, error) {
	result, err := e.submitControl(ctx, parent, scope, spec.CommandID, "spawn_agent", spec)
	if err != nil {
		return ChildReceipt{}, err
	}
	var receipt ChildReceipt
	err = json.Unmarshal(result.JSON, &receipt)
	return receipt, err
}
func (e *Engine) SendAgentInput(ctx context.Context, parent RunID, scope Scope, commandID string, target RunID, text string) (AgentMessage, error) {
	result, err := e.submitControl(ctx, parent, scope, commandID, "send_input", struct {
		Target RunID  `json:"target"`
		Text   string `json:"text"`
	}{target, text})
	if err != nil {
		return AgentMessage{}, err
	}
	var msg AgentMessage
	err = json.Unmarshal(result.JSON, &msg)
	return msg, err
}
func (e *Engine) CloseAgent(ctx context.Context, parent RunID, scope Scope, commandID string, target RunID) error {
	_, err := e.submitControl(ctx, parent, scope, commandID, "close_agent", struct {
		Target RunID `json:"target"`
	}{target})
	return err
}
func (c *controller) prepareHostCommand(st State) (bool, error) {
	queue := st.HostCommands[c.run.ID]
	if len(queue) == 0 {
		return false, nil
	}
	command := clone(queue[0])
	if command.OperationID != "" {
		return false, nil
	}
	run := clone(c.run)
	err := c.spawn("prepare_host", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
		op, err := c.engine.gateway.preparePurpose(ctx, run, command.Call, "host_control")
		return ioResult{op: op, err: err}
	})
	return true, err
}
func settleHostCommand(st *State, r *Run, op Operation) {
	queue := st.HostCommands[r.ID]
	for i, command := range queue {
		if command.OperationID == op.ID {
			key := receiptKey("host", r.ID, command.ID)
			st.Commands[key] = CommandReceipt{Digest: command.Digest, OperationID: op.ID, Result: clone(op.Result)}
			st.HostCommands[r.ID] = append(queue[:i], queue[i+1:]...)
			return
		}
	}
}
func (c *controller) rejectHostCommand(err error) error {
	return c.commit("host_command_rejected", "", "", func(st *State, r *Run) error {
		queue := st.HostCommands[r.ID]
		if len(queue) == 0 {
			return ErrConflict
		}
		command := queue[0]
		st.Commands[receiptKey("host", r.ID, command.ID)] = CommandReceipt{Digest: command.Digest, Result: ToolResult{Error: asRuntimeError(err, "host_control")}}
		st.HostCommands[r.ID] = queue[1:]
		return nil
	})
}
func rejectPendingHost(st *State, r Run, err error) {
	for _, command := range st.HostCommands[r.ID] {
		st.Commands[receiptKey("host", r.ID, command.ID)] = CommandReceipt{Digest: command.Digest, OperationID: command.OperationID, Result: ToolResult{Error: asRuntimeError(err, "stopped")}}
	}
	delete(st.HostCommands, r.ID)
}
func (e *Engine) InspectTree(ctx context.Context, id RunID, scope Scope) (TreeSnapshot, error) {
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return TreeSnapshot{}, err
	}
	node, ok := st.Runs[id]
	if !ok || node.Scope != scope {
		return TreeSnapshot{}, ErrNotFound
	}
	root, ok := st.Runs[rootID(node)]
	if !ok || root.Scope != scope {
		return TreeSnapshot{}, ErrNotFound
	}
	out := TreeSnapshot{Root: root, Version: st.Trees[root.ID].Version, Budget: st.BudgetAccounts[root.ID]}
	for rid, r := range st.Runs {
		if rootID(r) == root.ID {
			out.Runs = append(out.Runs, r)
			if link, ok := st.AgentLinks[rid]; ok {
				out.Links = append(out.Links, link)
			}
		}
	}
	sort.Slice(out.Runs, func(i, j int) bool { return out.Runs[i].ID < out.Runs[j].ID })
	sort.Slice(out.Links, func(i, j int) bool { return out.Links[i].ChildRunID < out.Links[j].ChildRunID })
	return out, nil
}

// WaitAgents is an observer, not the model's persistent wait operation. It does
// not acknowledge inbox messages, resume suspended children or cancel on timeout.
func (e *Engine) WaitAgents(ctx context.Context, parent RunID, scope Scope, spec WaitSpec) (WaitResult, error) {
	if len(spec.Targets) == 0 || spec.Mode != WaitAny && spec.Mode != WaitAll || spec.Timeout < 0 {
		return WaitResult{}, fault("wait", "invalid wait specification")
	}
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return WaitResult{}, err
	}
	r, ok := st.Runs[parent]
	if !ok || r.Scope != scope {
		return WaitResult{}, ErrNotFound
	}
	for _, id := range spec.Targets {
		if _, err := childOf(st, r, id); err != nil {
			return WaitResult{}, err
		}
		args, _ := json.Marshal(struct {
			Target RunID `json:"target"`
		}{id})
		op, err := e.gateway.preparePurpose(ctx, r, ToolCall{ID: "host-observe", Name: "inspect_agent", Arguments: args}, "host_observer")
		if err != nil {
			return WaitResult{}, err
		}
		if err = e.gateway.check(ctx, r, op); err != nil {
			return WaitResult{}, err
		}
	}
	w := WaitRecord{RunID: parent, Targets: clone(spec.Targets), Mode: spec.Mode}
	if spec.Timeout > 0 {
		w.Deadline = e.cfg.Clock.Now().Add(spec.Timeout)
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		st, err = e.cfg.Store.Load(ctx)
		if err != nil {
			return WaitResult{}, err
		}
		if result, ready := waitReady(st, w, e.cfg.Clock.Now()); ready {
			return result, nil
		}
		ids := append([]RunID{parent}, spec.Targets...)
		if err := e.asyncError(ids...); err != nil {
			return WaitResult{}, err
		}
		select {
		case <-ctx.Done():
			return WaitResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
func (h *RunHandle) AwaitTreeBoundary(ctx context.Context) (TreeBoundary, error) {
	st, err := h.engine.cfg.Store.Load(ctx)
	if err != nil {
		return TreeBoundary{}, err
	}
	r, ok := st.Runs[h.runID]
	if !ok {
		return TreeBoundary{}, ErrNotFound
	}
	return h.engine.AwaitTreeBoundary(ctx, h.runID, r.Scope)
}

// A handle already authenticates its admitted scope. Engine callers must pass it.
func (e *Engine) AwaitTreeBoundary(ctx context.Context, id RunID, scope Scope) (TreeBoundary, error) {
	if scope == (Scope{}) {
		return TreeBoundary{}, ErrNotFound
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		tree, err := e.InspectTree(ctx, id, scope)
		if err != nil {
			return TreeBoundary{}, err
		}
		ids := make([]RunID, 0, len(tree.Runs))
		for _, r := range tree.Runs {
			ids = append(ids, r.ID)
		}
		// Actor errors take precedence over parked boundaries (see awaitBoundary).
		if err := e.asyncError(ids...); err != nil {
			return TreeBoundary{}, err
		}
		for _, r := range tree.Runs {
			if r.State == Suspended || r.ID == tree.Root.ID && r.State.Terminal() {
				return TreeBoundary{Tree: tree, Node: Boundary{Run: r, SegmentID: r.SegmentID}}, nil
			}
		}
		select {
		case <-ctx.Done():
			return TreeBoundary{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// ResumeTree removes only a crash recovery hold. Human approvals/input still use
// Signal on the actual child. expectedVersion fences stale tree controls.
func (e *Engine) ResumeTree(ctx context.Context, id RunID, scope Scope, expectedVersion uint64) (*RunHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	var root Run
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		node, ok := st.Runs[id]
		if !ok || node.Scope != scope {
			return ErrNotFound
		}
		root = st.Runs[rootID(node)]
		tree := st.Trees[root.ID]
		if expectedVersion != tree.Version || !tree.RecoveryHold {
			return ErrConflict
		}
		for rid, r := range st.Runs {
			if rootID(r) != root.ID {
				continue
			}
			if err := e.validateDefinition(r.Definition); err != nil {
				return err
			}
			if r.State == Suspended && r.Reason == ReasonRecovery {
				r.SegmentID = SegmentID(e.cfg.IDs.NewID())
				r.ExecutionEpoch++
				r.Checkpoint++
				r.Pending = nil
				r.Reason = ""
				if _, waiting := st.Waits[rid]; waiting {
					r.State = Waiting
				} else {
					r.State = Created
				}
				st.Runs[rid] = r
				st.WakeIntents[rid] = WakeIntent{RunID: rid, Epoch: r.ExecutionEpoch}
			}
		}
		tree.RecoveryHold = false
		tree.Version++
		st.Trees[root.ID] = tree
		root = st.Runs[root.ID]
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return nil, err
	}
	e.rootContexts[root.ID] = ctx
	e.notifyScheduler()
	return e.handleLocked(root.ID, root.SegmentID), nil
}

// ExtendBudget authorizes additional budget for a tree and revives it in the
// same operation. It is the host-side half of budget renewal: the budget is an
// authority boundary, so renewal is always an explicit host decision (Cairn
// gates it behind a per-intent cap), never something the engine does on its
// own. The whole tree's accounts move together — each account meters its
// subtree — and usage counters are kept, so a renewed tree cannot re-spend
// what it already burned.
//
// The addressed run (root or descendant) must itself be suspended on
// ReasonBudget: an exhausted child under a root that is still running or
// waiting on it is renewed the same way, otherwise the tree would wait on a
// cell that can never schedule again. Other suspension reasons keep their
// existing semantics. expectedVersion must match the current tree version,
// same as ResumeTree.
func (e *Engine) ExtendBudget(ctx context.Context, id RunID, scope Scope, extra Budget, expectedVersion uint64) (*RunHandle, error) {
	if err := budgetDeltaValid(extra); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	var root Run
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		node, ok := st.Runs[id]
		if !ok || node.Scope != scope {
			return ErrNotFound
		}
		root = st.Runs[rootID(node)]
		tree := st.Trees[root.ID]
		if expectedVersion != tree.Version {
			return ErrConflict
		}
		if node.State != Suspended || node.Reason != ReasonBudget {
			return fmt.Errorf("extend budget: %s is %s/%s, only a %s/%s suspension is revivable", id, node.State, node.Reason, Suspended, ReasonBudget)
		}
		for rid, r := range st.Runs {
			if rootID(r) != root.ID {
				continue
			}
			a, ok := st.BudgetAccounts[rid]
			if !ok {
				return fmt.Errorf("extend budget: account missing for %s", rid)
			}
			a.Limit = addBudget(a.Limit, extra)
			st.BudgetAccounts[rid] = a
			// Every persisted run budget moves with its account limit: the
			// controller's own pre-admission check reads run.Budget, so a
			// renewed child whose budget stayed behind would revive and
			// re-suspend on the same request without one attempt. The host
			// metadata carries the root's value for reopen consistency.
			r.Budget = addBudget(r.Budget, extra)
			if r.State == Suspended && (r.Reason == ReasonRecovery || r.Reason == ReasonBudget) {
				r.SegmentID = SegmentID(e.cfg.IDs.NewID())
				r.ExecutionEpoch++
				r.Checkpoint++
				r.Pending = nil
				r.Reason = ""
				if _, waiting := st.Waits[rid]; waiting {
					r.State = Waiting
				} else {
					r.State = Created
				}
				st.WakeIntents[rid] = WakeIntent{RunID: rid, Epoch: r.ExecutionEpoch}
			}
			st.Runs[rid] = r
		}
		tree.RecoveryHold = false
		tree.Version++
		st.Trees[root.ID] = tree
		root = st.Runs[root.ID]
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return nil, err
	}
	e.rootContexts[root.ID] = ctx
	e.notifyScheduler()
	return e.handleLocked(root.ID, root.SegmentID), nil
}

// budgetDeltaValid rejects non-additive deltas. Absolute deadlines are not
// extendable; extend ActiveDuration instead.
func budgetDeltaValid(b Budget) error {
	if b.ModelRequests < 0 || b.ToolOperations < 0 || b.Tokens < 0 || b.ActiveDuration < 0 || b.RequestTimeout < 0 || b.ToolTimeout < 0 {
		return fmt.Errorf("extend budget: negative fields are not allowed")
	}
	if !b.Deadline.IsZero() {
		return fmt.Errorf("extend budget: absolute Deadline is not extendable; extend ActiveDuration")
	}
	if b.ModelRequests == 0 && b.ToolOperations == 0 && b.Tokens == 0 && b.ActiveDuration == 0 {
		return fmt.Errorf("extend budget: at least one field must be positive")
	}
	return nil
}

func addBudget(a, b Budget) Budget {
	a.ModelRequests += b.ModelRequests
	a.ToolOperations += b.ToolOperations
	a.Tokens += b.Tokens
	a.ActiveDuration += b.ActiveDuration
	return a
}

// StopRequested reports whether a whole-tree stop (RequestCancel) is recorded
// for the run's tree. Hosts use it to refuse resuming a cancelled tree instead
// of re-attaching to a zombie that can never schedule again.
func (e *Engine) StopRequested(ctx context.Context, id RunID, scope Scope) (string, bool, error) {
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return "", false, err
	}
	node, ok := st.Runs[id]
	if !ok || node.Scope != scope {
		return "", false, ErrNotFound
	}
	reason, stopped := st.StopIntents[rootID(node)]
	return reason, stopped, nil
}
