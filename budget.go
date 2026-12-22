package agent

import (
	"fmt"
	"math"
	"time"
)

// BudgetAccount meters the entire subtree rooted at RunID. It is independent of
// Run.Counters, which remains the owning controller's local-only accounting.
// All budget mutations must be made inside the same Store.Update transaction as
// the corresponding request/operation admission or settlement.
type BudgetAccount struct {
	RunID           RunID     `json:"run_id"`
	Limit           Budget    `json:"limit"`
	Counters        Counters  `json:"counters"`
	ReservedTokens  int64     `json:"reserved_tokens"`
	UnknownExposure bool      `json:"unknown_exposure"`
	Overrun         bool      `json:"overrun"`
	LastTick        time.Time `json:"last_tick"`
	Active          bool      `json:"active"`
	// Presence, rather than the bool value, proves an operation was charged;
	// the value identifies runtime control operations.
	Operations        map[OperationID]bool `json:"operations,omitempty"`
	ControlOperations int                  `json:"control_operations"`
}

// TokenReservation is an exactly-once usage ledger, not a RequestRecord. Amount
// is the original input+maximum-output reservation. Remaining stays charged for
// unknown exposure, even after the response has been settled or the run stopped.
type TokenReservation struct {
	RequestID RequestID `json:"request_id"`
	RunID     RunID     `json:"run_id"`
	Amount    int64     `json:"amount"`
	Remaining int64     `json:"remaining"`
	Settled   bool      `json:"settled"`
	Unknown   bool      `json:"unknown"`
	Usage     Usage     `json:"usage"`
	Accounts  []RunID   `json:"accounts,omitempty"`
}

func rootID(r Run) RunID {
	if r.RootRunID != "" {
		return r.RootRunID
	}
	return r.ID
}

func budgetFault(message string) error { return fault("budget", message) }

func budgetValid(b Budget) error {
	if b.ModelRequests < 0 || b.ToolOperations < 0 || b.Tokens < 0 || b.ActiveDuration < 0 || b.RequestTimeout < 0 || b.ToolTimeout < 0 || b.WrapUpBefore < 0 {
		return fmt.Errorf("budget values must be nonnegative")
	}
	return nil
}

func budgetAdd(a, b int64) (int64, error) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, budgetFault("negative or overflowing budget value")
	}
	return a + b, nil
}

func budgetUsageTokens(u Usage) (int64, error) { return budgetAdd(u.InputTokens, u.OutputTokens) }

// budgetPath returns leaf first. Missing parents and cycles fail closed; no
// caller can bypass an ancestor by supplying an incomplete tree.
func budgetPath(st *State, r Run) ([]Run, error) {
	if r.ID == "" {
		return nil, ErrConflict
	}
	path := []Run{}
	seen := map[RunID]bool{}
	for {
		if seen[r.ID] {
			return nil, ErrConflict
		}
		seen[r.ID] = true
		path = append(path, r)
		if r.ParentRunID == "" {
			break
		}
		p, ok := st.Runs[r.ParentRunID]
		if !ok {
			return nil, ErrNotFound
		}
		r = p
	}
	for _, node := range path {
		if node.RootRunID != "" && node.RootRunID != r.ID {
			return nil, ErrConflict
		}
	}
	return path, nil
}

func initBudgetAccount(st *State, r Run, now time.Time) {
	if st.BudgetAccounts == nil {
		st.BudgetAccounts = map[RunID]BudgetAccount{}
	}
	if st.Reservations == nil {
		st.Reservations = map[RequestID]TokenReservation{}
	}
	if _, ok := st.BudgetAccounts[r.ID]; ok {
		return
	}
	st.BudgetAccounts[r.ID] = BudgetAccount{RunID: r.ID, Limit: r.Budget, Counters: r.Counters, UnknownExposure: r.Counters.Usage.Unknown, LastTick: now, Active: r.State == Running || r.State == Cancelling, Operations: map[OperationID]bool{}}
}

func budgetAccountValid(a BudgetAccount) error {
	if err := budgetValid(a.Limit); err != nil {
		return err
	}
	if a.Counters.ModelRequests < 0 || a.Counters.ToolOperations < 0 || a.Counters.ActiveDuration < 0 || a.ControlOperations < 0 || a.ReservedTokens < 0 {
		return budgetFault("negative budget counters")
	}
	_, err := budgetUsageTokens(a.Counters.Usage)
	return err
}

func budgetCheckAdmission(st *State, path []Run) error {
	for _, r := range path {
		if r.CancellationRequested || r.State.Terminal() || st.StopIntents[r.ID] != "" {
			return budgetFault("run subtree is stopped")
		}
		a, ok := st.BudgetAccounts[r.ID]
		if !ok {
			return budgetFault("missing budget account")
		}
		if err := budgetAccountValid(a); err != nil {
			return err
		}
		if a.Limit.Tokens > 0 && (a.UnknownExposure || a.Counters.Usage.Unknown) {
			return budgetFault("budget has unknown exposure")
		}
		if a.Overrun {
			return budgetFault("settled token usage exceeds budget (overrun)")
		}
	}
	return nil
}

// estimate is input tokens only; the maximum output is always reserved too.
// This function intentionally neither persists req nor changes Run.Counters.
func budgetAdmitRequest(st *State, r Run, req ModelRequest, estimate int64, now time.Time) error {
	if req.ID == "" || (req.RunID != "" && req.RunID != r.ID) {
		return ErrConflict
	}
	amount, err := budgetAdd(estimate, int64(req.MaxOutputTokens))
	if err != nil {
		return err
	}
	if old, ok := st.Reservations[req.ID]; ok {
		if old.RunID != r.ID || old.Amount != amount {
			return ErrConflict
		}
		return nil
	}
	path, err := budgetPath(st, r)
	if err != nil {
		return err
	}
	if err = budgetCheckAdmission(st, path); err != nil {
		return err
	}
	if budgetTimeExceeded(*st, r, now) {
		return budgetFault("active duration or deadline exhausted")
	}
	ids := make([]RunID, 0, len(path))
	for _, node := range path {
		a := st.BudgetAccounts[node.ID]
		if a.Counters.ModelRequests == math.MaxInt || (a.Limit.ModelRequests > 0 && a.Counters.ModelRequests >= a.Limit.ModelRequests) {
			return budgetFault("model request budget exhausted")
		}
		used, e := budgetUsageTokens(a.Counters.Usage)
		if e != nil {
			return e
		}
		total, e := budgetAdd(used, a.ReservedTokens)
		if e != nil {
			return e
		}
		total, e = budgetAdd(total, amount)
		if e != nil {
			return e
		}
		if a.Limit.Tokens > 0 && total > a.Limit.Tokens {
			return budgetFault("token reservation unavailable")
		}
		ids = append(ids, node.ID)
	}
	for _, id := range ids {
		a := st.BudgetAccounts[id]
		a.Counters.ModelRequests++
		a.ReservedTokens += amount
		st.BudgetAccounts[id] = a
	}
	if st.Reservations == nil {
		st.Reservations = map[RequestID]TokenReservation{}
	}
	st.Reservations[req.ID] = TokenReservation{RequestID: req.ID, RunID: r.ID, Amount: amount, Remaining: amount, Accounts: ids}
	return nil
}

func budgetSettleRequest(st *State, r Run, id RequestID, usage Usage) error {
	tokens, err := budgetUsageTokens(usage)
	if err != nil {
		return err
	}
	res, ok := st.Reservations[id]
	if !ok {
		return ErrNotFound
	}
	if res.RunID != r.ID {
		return ErrConflict
	}
	if res.Settled {
		return nil
	}
	path, err := budgetPath(st, r)
	if err != nil {
		return err
	}
	ids := res.Accounts
	if len(ids) == 0 {
		for _, node := range path {
			ids = append(ids, node.ID)
		}
	}
	if len(ids) != len(path) {
		return ErrConflict
	}
	remaining := int64(0)
	if usage.Unknown && res.Amount > tokens {
		remaining = res.Amount - tokens
	}
	if res.Remaining < 0 || res.Remaining > res.Amount || res.Amount < 0 {
		return budgetFault("invalid reservation")
	}
	release := res.Remaining - remaining
	if release < 0 {
		return budgetFault("invalid reservation remainder")
	}
	updates := make(map[RunID]BudgetAccount, len(ids))
	for i, aid := range ids {
		if aid != path[i].ID {
			return ErrConflict
		}
		a, ok := st.BudgetAccounts[aid]
		if !ok {
			return budgetFault("missing budget account")
		}
		if err = budgetAccountValid(a); err != nil {
			return err
		}
		if a.ReservedTokens < release {
			return budgetFault("reservation accounting mismatch")
		}
		a.Counters.Usage.InputTokens, err = budgetAdd(a.Counters.Usage.InputTokens, usage.InputTokens)
		if err != nil {
			return err
		}
		a.Counters.Usage.OutputTokens, err = budgetAdd(a.Counters.Usage.OutputTokens, usage.OutputTokens)
		if err != nil {
			return err
		}
		used, e := budgetUsageTokens(a.Counters.Usage)
		if e != nil {
			return e
		}
		a.ReservedTokens -= release
		total, e := budgetAdd(used, a.ReservedTokens)
		if e != nil {
			return e
		}
		a.Counters.Usage.Unknown = a.Counters.Usage.Unknown || usage.Unknown
		a.UnknownExposure = a.UnknownExposure || usage.Unknown
		a.Overrun = a.Overrun || (a.Limit.Tokens > 0 && total > a.Limit.Tokens)
		updates[aid] = a
	}
	for aid, a := range updates {
		st.BudgetAccounts[aid] = a
	}
	res.Settled = true
	res.Unknown = usage.Unknown
	res.Usage = usage
	res.Remaining = remaining
	res.Accounts = append([]RunID(nil), ids...)
	st.Reservations[id] = res
	return nil
}

func budgetAdmitOperation(st *State, r Run, id OperationID, control bool) error {
	if id == "" {
		return ErrConflict
	}
	path, err := budgetPath(st, r)
	if err != nil {
		return err
	}
	if a, ok := st.BudgetAccounts[r.ID]; ok {
		if prior, charged := a.Operations[id]; charged {
			if prior != control {
				return ErrConflict
			}
			return nil
		}
	}
	// A persisted operation predating this ledger was already charged to local
	// counters. UpgradeState populates its account receipt; never charge it again.
	if op, ok := st.Operations[id]; ok {
		if op.RunID != r.ID || (op.Kind == RuntimeControl) != control {
			return ErrConflict
		}
		return nil
	}
	for _, node := range path[1:] {
		if _, charged := st.BudgetAccounts[node.ID].Operations[id]; charged {
			return ErrConflict
		}
	}
	if err = budgetCheckAdmission(st, path); err != nil {
		return err
	}
	for _, node := range path {
		a := st.BudgetAccounts[node.ID]
		if a.Counters.ToolOperations == math.MaxInt || (a.Limit.ToolOperations > 0 && a.Counters.ToolOperations >= a.Limit.ToolOperations) {
			return budgetFault("tool operation budget exhausted")
		}
		if a.Limit.ModelRequests > 0 && a.Counters.ModelRequests >= a.Limit.ModelRequests {
			return budgetFault("model request budget exhausted")
		}
		used, e := budgetUsageTokens(a.Counters.Usage)
		if e != nil {
			return e
		}
		total, e := budgetAdd(used, a.ReservedTokens)
		if e != nil {
			return e
		}
		if a.Limit.Tokens > 0 && total >= a.Limit.Tokens {
			return budgetFault("token budget exhausted")
		}
		cap := node.Definition.Delegation.MaxControlOps
		if control && (a.ControlOperations == math.MaxInt || (cap > 0 && a.ControlOperations >= cap)) {
			return budgetFault("control operation budget exhausted")
		}
	}
	for _, node := range path {
		a := st.BudgetAccounts[node.ID]
		ops := make(map[OperationID]bool, len(a.Operations)+1)
		for k, v := range a.Operations {
			ops[k] = v
		}
		ops[id] = control
		a.Operations = ops
		a.Counters.ToolOperations++
		if control {
			a.ControlOperations++
		}
		st.BudgetAccounts[node.ID] = a
	}
	return nil
}

// budgetRefreshActivity settles the preceding interval using its stored union
// activity bit, then records the current subtree activity. Call at every state
// transition (after persisting the new run state) and at periodic checkpoints.
// Waiting alone is idle, but a Running/Cancelling descendant keeps ancestors on.
func budgetRefreshActivity(st *State, now time.Time) {
	active := map[RunID]bool{}
	for _, r := range st.Runs {
		if r.State != Running && r.State != Cancelling {
			continue
		}
		path, err := budgetPath(st, r)
		if err != nil {
			continue
		}
		for _, node := range path {
			active[node.ID] = true
		}
	}
	for id, a := range st.BudgetAccounts {
		if !a.LastTick.IsZero() && now.Before(a.LastTick) {
			continue
		} // clocks must not refund time
		if a.Active && !a.LastTick.IsZero() {
			elapsed := now.Sub(a.LastTick)
			total, err := budgetAdd(int64(a.Counters.ActiveDuration), int64(elapsed))
			if err != nil {
				total = math.MaxInt64
				a.Overrun = true
			}
			a.Counters.ActiveDuration = time.Duration(total)
		}
		a.LastTick = now
		a.Active = active[id]
		st.BudgetAccounts[id] = a
	}
}

func budgetRemainingDuration(st State, r Run, now time.Time) time.Duration {
	path, err := budgetPath(&st, r)
	if err != nil {
		return 0
	}
	remaining := time.Duration(math.MaxInt64)
	for _, node := range path {
		limit := node.Budget
		used := node.Counters.ActiveDuration
		if a, ok := st.BudgetAccounts[node.ID]; ok {
			limit = a.Limit
			used = a.Counters.ActiveDuration
			if a.Active && !a.LastTick.IsZero() && now.After(a.LastTick) {
				n, e := budgetAdd(int64(used), int64(now.Sub(a.LastTick)))
				if e != nil {
					return 0
				}
				used = time.Duration(n)
			}
		}
		if used < 0 || budgetValid(limit) != nil {
			return 0
		}
		if limit.ActiveDuration > 0 {
			left := limit.ActiveDuration - used
			if left < remaining {
				remaining = left
			}
		}
		if !limit.Deadline.IsZero() {
			left := limit.Deadline.Sub(now)
			if left < remaining {
				remaining = left
			}
		}
	}
	if remaining < 0 {
		return 0
	}
	return remaining
}

func budgetTimeExceeded(st State, r Run, now time.Time) bool {
	return budgetRemainingDuration(st, r, now) <= 0
}

// wrapUpWindow reports whether the run has entered its Budget.WrapUpBefore
// window (remaining time <= WrapUpBefore > 0). It reads the live ledger so
// the inherited tree budget (parent deadline, ancestor active duration) is
// honored, and returns the remaining duration for the notice text.
func (c *controller) wrapUpWindow() (bool, time.Duration) {
	if c.run.Budget.WrapUpBefore <= 0 || c.run.WrapUpNotified {
		return false, 0
	}
	st, err := c.state()
	if err != nil || c.stop != "" {
		return false, 0
	}
	r, ok := st.Runs[c.run.ID]
	if !ok {
		return false, 0
	}
	left := budgetRemainingDuration(st, r, c.engine.cfg.Clock.Now())
	return left > 0 && left <= c.run.Budget.WrapUpBefore, left
}

// inheritBudget deliberately does not normalize: zero means inherit the
// parent's effective limit (and unlimited stays unlimited).
func inheritBudget(parent Budget, child Budget) (Budget, error) {
	if err := budgetValid(parent); err != nil {
		return child, err
	}
	if err := budgetValid(child); err != nil {
		return child, err
	}
	inherit := func(p, c int64) (int64, error) {
		if c == 0 {
			return p, nil
		}
		if p > 0 && c > p {
			return 0, budgetFault("child budget cannot exceed parent")
		}
		return c, nil
	}
	m, err := inherit(int64(parent.ModelRequests), int64(child.ModelRequests))
	if err != nil {
		return child, err
	}
	child.ModelRequests = int(m)
	t, err := inherit(int64(parent.ToolOperations), int64(child.ToolOperations))
	if err != nil {
		return child, err
	}
	child.ToolOperations = int(t)
	child.Tokens, err = inherit(parent.Tokens, child.Tokens)
	if err != nil {
		return child, err
	}
	for _, pair := range []struct {
		p time.Duration
		c *time.Duration
	}{{parent.ActiveDuration, &child.ActiveDuration}, {parent.RequestTimeout, &child.RequestTimeout}, {parent.ToolTimeout, &child.ToolTimeout}} {
		n, e := inherit(int64(pair.p), int64(*pair.c))
		if e != nil {
			return child, e
		}
		*pair.c = time.Duration(n)
	}
	if child.Deadline.IsZero() {
		child.Deadline = parent.Deadline
	} else if !parent.Deadline.IsZero() && child.Deadline.After(parent.Deadline) {
		return child, budgetFault("child deadline cannot exceed parent")
	}
	return child, nil
}
