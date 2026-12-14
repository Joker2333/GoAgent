package agent

import "sort"

// lcaScheduleKeys freezes paths and a single accounting unit per tree for one
// scheduling pass. A pair-dependent choice of tokens vs requests is invalid:
// it can create comparison cycles. Ancestor accounts already include descendants
// and must not be summed again. Reservations are not settled token usage.
type lcaScheduleKey struct {
	root  RunID
	costs []int64
	id    RunID
}

func lcaScheduleKeys(st State) map[RunID]lcaScheduleKey {
	useTokens := map[RunID]bool{}
	for id, r := range st.Runs {
		if r.ParentRunID != "" {
			continue
		}
		a, ok := st.BudgetAccounts[id]
		u := a.Counters.Usage
		useTokens[id] = ok && !a.UnknownExposure && !u.Unknown && u.Tokens() > 0
	}
	for _, q := range st.Requests {
		r := st.Runs[q.Request.RunID]
		if !q.UsageSettled || q.Response.Usage.Unknown || (q.Response.Usage.Tokens() == 0 && q.Response.Metering != MeteringSettled) {
			useTokens[rootID(r)] = false
		}
	}
	out := make(map[RunID]lcaScheduleKey, len(st.Runs))
	for id, r := range st.Runs {
		path, err := budgetPath(&st, r)
		if err != nil {
			// Invalid trees are rejected by admission/recovery. Still give a total,
			// deterministic order here rather than looping on a corrupt parent cycle.
			out[id] = lcaScheduleKey{root: id, id: id}
			continue
		}
		key := lcaScheduleKey{root: rootID(r), id: id, costs: make([]int64, len(path))}
		for i, node := range path {
			a, ok := st.BudgetAccounts[node.ID]
			c := node.Counters
			if ok {
				c = a.Counters
			}
			cost := int64(c.ModelRequests)
			if useTokens[key.root] {
				cost = c.Usage.Tokens()
			}
			key.costs[len(path)-1-i] = cost
		}
		out[id] = key
	}
	return out
}

// lcaKeyLess is lexicographic on the ROOT-TO-NODE cost vector, with END
// greater than every numeric cost. Shared ancestor costs cancel, leaving the
// first differing cost after the LCA. Equal prefixes put descendants first;
// equal vectors put IDs first. This explicit key is a strict total order even
// for ancestor/cousin triples and mixed-depth, equal-cost branches. Never fall
// back to pairwise depth when an earlier path element already decided order.
func lcaKeyLess(a, b lcaScheduleKey) bool {
	if a.root != b.root {
		return a.root < b.root
	}
	n := len(a.costs)
	if len(b.costs) < n {
		n = len(b.costs)
	}
	for i := 0; i < n; i++ {
		if a.costs[i] != b.costs[i] {
			return a.costs[i] < b.costs[i]
		}
	}
	if len(a.costs) != len(b.costs) {
		return len(a.costs) > len(b.costs)
	}
	return a.id < b.id
}

func sortLCASchedule(st State, ids []RunID) {
	keys := lcaScheduleKeys(st)
	sort.Slice(ids, func(i, j int) bool { return lcaKeyLess(keys[ids[i]], keys[ids[j]]) })
}
