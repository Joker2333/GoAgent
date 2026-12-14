package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
)

// UpgradeState fills v0.2's missing containers, identities and accounting. It
// does not recover, authorize, schedule, resume, or alter any side effect. It is
// safe to call again on a v0.2 snapshot. Errors leave the supplied state intact.
func UpgradeState(st *State) error {
	if st == nil {
		return fmt.Errorf("nil state")
	}
	// Copy only containers that the migration writes. A JSON round trip would
	// change legacy nil RawMessages into literal null and normalize unrelated
	// persisted facts, which is not a migration's authority.
	next := *st
	next.Runs = maps.Clone(st.Runs)
	for id, r := range next.Runs {
		r.Messages = slices.Clone(r.Messages)
		next.Runs[id] = r
	}
	next.Sessions = maps.Clone(st.Sessions)
	for id, session := range next.Sessions {
		session.Messages = slices.Clone(session.Messages)
		next.Sessions[id] = session
	}
	next.Boundaries = maps.Clone(st.Boundaries)
	for id, boundary := range next.Boundaries {
		boundary.Run.Messages = slices.Clone(boundary.Run.Messages)
		next.Boundaries[id] = boundary
	}
	next.Requests = maps.Clone(st.Requests)
	for id, request := range next.Requests {
		request.Request.Messages = slices.Clone(request.Request.Messages)
		next.Requests[id] = request
	}
	next.BudgetAccounts = maps.Clone(st.BudgetAccounts)
	for id, account := range next.BudgetAccounts {
		account.Operations = maps.Clone(account.Operations)
		next.BudgetAccounts[id] = account
	}
	next.Reservations = maps.Clone(st.Reservations)
	if err := upgradeStateV02(&next); err != nil {
		return err
	}
	*st = next
	return nil
}

func migrationMessageIDs(messages []Message, owner string) {
	for i := range messages {
		if messages[i].ID != "" {
			continue
		}
		sum := sha256.Sum256([]byte("agent-sdk/v02/message\x00" + owner + "\x00" + strconv.Itoa(i)))
		messages[i].ID = MessageID("legacy-" + hex.EncodeToString(sum[:]))
	}
}

// Legacy sessions have one append-only canonical sequence. Identity follows
// session + position, never equality of text (identical adjacent messages are
// distinct). Main request snapshots and boundary copies use the same positions.
func migrationHistoryOwner(r Run) string {
	if r.SessionID != "" {
		return "session:" + r.SessionID
	}
	return "run:" + string(r.ID)
}

func upgradeStateV02(st *State) error {
	defaults := NewState()
	if err := ValidateCapabilityState(*st); err != nil {
		return err
	}
	if st.Capabilities == nil {
		st.Capabilities = defaults.Capabilities
	}
	if st.Sessions == nil {
		st.Sessions = defaults.Sessions
	}
	if st.Runs == nil {
		st.Runs = defaults.Runs
	}
	if st.Operations == nil {
		st.Operations = defaults.Operations
	}
	if st.Requests == nil {
		st.Requests = defaults.Requests
	}
	if st.Artifacts == nil {
		st.Artifacts = defaults.Artifacts
	}
	if st.Signals == nil {
		st.Signals = defaults.Signals
	}
	if st.Boundaries == nil {
		st.Boundaries = defaults.Boundaries
	}
	if st.ContextViews == nil {
		st.ContextViews = defaults.ContextViews
	}
	if st.Compactions == nil {
		st.Compactions = defaults.Compactions
	}
	if st.AgentLinks == nil {
		st.AgentLinks = defaults.AgentLinks
	}
	if st.Grants == nil {
		st.Grants = defaults.Grants
	}
	if st.Waits == nil {
		st.Waits = defaults.Waits
	}
	if st.Inboxes == nil {
		st.Inboxes = defaults.Inboxes
	}
	if st.WakeIntents == nil {
		st.WakeIntents = defaults.WakeIntents
	}
	if st.Trees == nil {
		st.Trees = defaults.Trees
	}
	if st.StopIntents == nil {
		st.StopIntents = defaults.StopIntents
	}
	if st.Commands == nil {
		st.Commands = defaults.Commands
	}
	if st.HostCommands == nil {
		st.HostCommands = defaults.HostCommands
	}
	if st.BudgetAccounts == nil {
		st.BudgetAccounts = defaults.BudgetAccounts
	}
	if st.Reservations == nil {
		st.Reservations = defaults.Reservations
	}

	// Resolve legacy root identities without changing states, public segments,
	// checkpoints, pending approvals, queue entries, or execution ownership.
	for id, r := range st.Runs {
		if r.ID == "" {
			r.ID = id
		}
		if r.ID != id {
			return ErrConflict
		}
		if r.ExecutionEpoch == 0 {
			r.ExecutionEpoch = 1
		}
		if r.RootRunID == "" {
			p := r
			seen := map[RunID]bool{}
			for p.ParentRunID != "" {
				if seen[p.ID] {
					return ErrConflict
				}
				seen[p.ID] = true
				parent, ok := st.Runs[p.ParentRunID]
				if !ok {
					return ErrNotFound
				}
				if parent.ID == "" {
					parent.ID = p.ParentRunID
				}
				p = parent
			}
			r.RootRunID = p.ID
		}
		migrationMessageIDs(r.Messages, migrationHistoryOwner(r))
		st.Runs[id] = r
	}
	for id, s := range st.Sessions {
		migrationMessageIDs(s.Messages, "session:"+id)
		st.Sessions[id] = s
	}
	for id, b := range st.Boundaries {
		r := b.Run
		if r.ID == "" {
			return fmt.Errorf("boundary %s: missing run identity: %w", id, ErrConflict)
		}
		if r.ExecutionEpoch == 0 {
			r.ExecutionEpoch = 1
		}
		if r.RootRunID == "" {
			if canonical, ok := st.Runs[r.ID]; ok {
				r.RootRunID = canonical.RootRunID
			} else {
				r.RootRunID = r.ID
			}
		}
		migrationMessageIDs(r.Messages, migrationHistoryOwner(r))
		b.Run = r
		st.Boundaries[id] = b
	}
	for id, q := range st.Requests {
		owner := "request:" + string(id)
		if r, ok := st.Runs[q.Request.RunID]; ok && q.Request.Purpose == "main" && q.Request.ContextViewID == "" {
			owner = migrationHistoryOwner(r)
		}
		migrationMessageIDs(q.Request.Messages, owner)
		// SnapshotDigest is historical evidence, not a hash to silently rewrite.
		st.Requests[id] = q
	}

	missing := map[RunID]bool{}
	for id, r := range st.Runs {
		if _, ok := st.BudgetAccounts[id]; !ok {
			if err := budgetValid(r.Budget); err != nil {
				return err
			}
			missing[id] = true
			// A legacy snapshot has no durable union-time checkpoint. Preserve its
			// accumulated duration, but do not invent elapsed time across an upgrade.
			st.BudgetAccounts[id] = BudgetAccount{RunID: id, Limit: r.Budget, Operations: map[OperationID]bool{}}
		}
	}

	// Requests establish lower bounds if a legacy custom store omitted counters.
	locals := map[RunID]Counters{}
	requestCounts := map[RunID]int{}
	recordedUsage := map[RunID]Usage{}
	for id, q := range st.Requests {
		rid := q.Request.RunID
		if _, ok := st.Runs[rid]; !ok {
			return fmt.Errorf("request %s: missing run: %w", id, ErrNotFound)
		}
		if requestCounts[rid] == math.MaxInt {
			return budgetFault("request count overflow")
		}
		requestCounts[rid]++
		if q.UsageSettled {
			u := recordedUsage[rid]
			var err error
			u.InputTokens, err = budgetAdd(u.InputTokens, q.Response.Usage.InputTokens)
			if err != nil {
				return err
			}
			u.OutputTokens, err = budgetAdd(u.OutputTokens, q.Response.Usage.OutputTokens)
			if err != nil {
				return err
			}
			if _, err = budgetUsageTokens(u); err != nil {
				return err
			}
			u.Unknown = u.Unknown || q.Response.Usage.Unknown
			recordedUsage[rid] = u
		}
		if _, exists := st.Reservations[id]; exists {
			continue
		}
		amount, err := budgetAdd(q.EstimatedInputTokens, int64(q.Request.MaxOutputTokens))
		if err != nil {
			return err
		}
		u := q.Response.Usage
		tokens, err := budgetUsageTokens(u)
		if err != nil {
			return err
		}
		remaining := amount
		if q.UsageSettled {
			remaining = 0
			if u.Unknown && amount > tokens {
				remaining = amount - tokens
			}
		}
		path, err := budgetPath(st, st.Runs[rid])
		if err != nil {
			return err
		}
		accounts := make([]RunID, 0, len(path))
		for _, node := range path {
			accounts = append(accounts, node.ID)
		}
		st.Reservations[id] = TokenReservation{RequestID: id, RunID: rid, Amount: amount, Remaining: remaining, Settled: q.UsageSettled, Unknown: u.Unknown, Usage: u, Accounts: accounts}
		// Existing accounts must not have their previously charged usage recounted.
		// A newly reconstructed reservation, however, must never lose its exposure.
		for _, aid := range accounts {
			if missing[aid] {
				continue
			}
			a := st.BudgetAccounts[aid]
			a.ReservedTokens, err = budgetAdd(a.ReservedTokens, remaining)
			if err != nil {
				return err
			}
			a.UnknownExposure = a.UnknownExposure || u.Unknown
			a.Counters.Usage.Unknown = a.Counters.Usage.Unknown || u.Unknown
			st.BudgetAccounts[aid] = a
		}
	}

	opCounts := map[RunID]int{}
	for _, op := range st.Operations {
		if opCounts[op.RunID] == math.MaxInt {
			return budgetFault("operation count overflow")
		}
		opCounts[op.RunID]++
	}
	for id, r := range st.Runs {
		c := r.Counters
		if c.ModelRequests < 0 || c.ToolOperations < 0 || c.ActiveDuration < 0 {
			return budgetFault("negative legacy counters")
		}
		if _, err := budgetUsageTokens(c.Usage); err != nil {
			return err
		}
		if requestCounts[id] > c.ModelRequests {
			c.ModelRequests = requestCounts[id]
		}
		if opCounts[id] > c.ToolOperations {
			c.ToolOperations = opCounts[id]
		}
		u := recordedUsage[id]
		if u.InputTokens > c.Usage.InputTokens {
			c.Usage.InputTokens = u.InputTokens
		}
		if u.OutputTokens > c.Usage.OutputTokens {
			c.Usage.OutputTokens = u.OutputTokens
		}
		c.Usage.Unknown = c.Usage.Unknown || u.Unknown
		if _, err := budgetUsageTokens(c.Usage); err != nil {
			return err
		}
		locals[id] = c
	}
	for id, r := range st.Runs {
		path, err := budgetPath(st, r)
		if err != nil {
			return err
		}
		c := locals[id]
		for _, node := range path {
			if !missing[node.ID] {
				continue
			}
			a := st.BudgetAccounts[node.ID]
			if a.Counters.ModelRequests > math.MaxInt-c.ModelRequests || a.Counters.ToolOperations > math.MaxInt-c.ToolOperations {
				return budgetFault("legacy counter overflow")
			}
			a.Counters.ModelRequests += c.ModelRequests
			a.Counters.ToolOperations += c.ToolOperations
			a.Counters.Usage.InputTokens, err = budgetAdd(a.Counters.Usage.InputTokens, c.Usage.InputTokens)
			if err != nil {
				return err
			}
			a.Counters.Usage.OutputTokens, err = budgetAdd(a.Counters.Usage.OutputTokens, c.Usage.OutputTokens)
			if err != nil {
				return err
			}
			if _, err = budgetUsageTokens(a.Counters.Usage); err != nil {
				return err
			}
			a.Counters.Usage.Unknown = a.Counters.Usage.Unknown || c.Usage.Unknown
			a.UnknownExposure = a.UnknownExposure || c.Usage.Unknown
			// Parallel child active times cannot be summed into union wall time. For
			// partial v2 snapshots only a conservative known lower bound is available.
			if c.ActiveDuration > a.Counters.ActiveDuration {
				a.Counters.ActiveDuration = c.ActiveDuration
			}
			a.Active = a.Active || r.State == Running || r.State == Cancelling
			st.BudgetAccounts[node.ID] = a
		}
	}
	for _, res := range st.Reservations {
		r, ok := st.Runs[res.RunID]
		if !ok {
			return ErrNotFound
		}
		path, err := budgetPath(st, r)
		if err != nil {
			return err
		}
		for _, node := range path {
			if !missing[node.ID] {
				continue
			}
			a := st.BudgetAccounts[node.ID]
			a.ReservedTokens, err = budgetAdd(a.ReservedTokens, res.Remaining)
			if err != nil {
				return err
			}
			a.UnknownExposure = a.UnknownExposure || res.Unknown
			st.BudgetAccounts[node.ID] = a
		}
	}
	for id, op := range st.Operations {
		r, ok := st.Runs[op.RunID]
		if !ok {
			return fmt.Errorf("operation %s: missing run: %w", id, ErrNotFound)
		}
		path, err := budgetPath(st, r)
		if err != nil {
			return err
		}
		for _, node := range path {
			a := st.BudgetAccounts[node.ID]
			if a.Operations == nil {
				a.Operations = map[OperationID]bool{}
			}
			if _, charged := a.Operations[id]; !charged {
				a.Operations[id] = op.Kind == RuntimeControl
				if op.Kind == RuntimeControl {
					if a.ControlOperations == math.MaxInt {
						return budgetFault("control counter overflow")
					}
					a.ControlOperations++
				}
			}
			st.BudgetAccounts[node.ID] = a
		}
	}
	for id, a := range st.BudgetAccounts {
		if err := budgetAccountValid(a); err != nil {
			return err
		}
		used, err := budgetUsageTokens(a.Counters.Usage)
		if err != nil {
			return err
		}
		total, err := budgetAdd(used, a.ReservedTokens)
		if err != nil {
			return err
		}
		a.Overrun = a.Overrun || (a.Limit.Tokens > 0 && total > a.Limit.Tokens) || (a.Limit.ModelRequests > 0 && a.Counters.ModelRequests > a.Limit.ModelRequests) || (a.Limit.ToolOperations > 0 && a.Counters.ToolOperations > a.Limit.ToolOperations)
		st.BudgetAccounts[id] = a
	}
	return nil
}
