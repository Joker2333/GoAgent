package agent

import "encoding/json"

// An explicit wait's result is first observed as its matching tool response.
// Only once the entire model tool group is closed may user evidence be appended.
// Inserting it in applyRuntime/settleWait would split assistant/tool messages and
// break both provider protocols and Context.Enabled's canonical group validator.
// OperationID on the notice is the durable deduplication receipt across recovery.
func pendingCapabilityNotices(st State, r Run) []Operation {
	delivered := map[OperationID]bool{}
	for _, m := range r.Messages {
		if m.Origin == "capability_satisfied" || m.Origin == "capability_timeout" {
			delivered[m.OperationID] = true
		}
	}
	var out []Operation
	for _, id := range r.Operations {
		op, ok := st.Operations[id]
		if ok && op.Tool == (ToolRef{Name: "wait_capability", Version: runtimeVersion}) && op.Kind == RuntimeControl && op.State == Succeeded && op.Observed && !delivered[id] {
			out = append(out, op)
		}
	}
	return out
}

func (c *controller) deliverCapabilityNotices() error {
	usesCapabilityWait := false
	for _, m := range c.run.Messages {
		for _, call := range m.ToolCalls {
			usesCapabilityWait = usesCapabilityWait || call.Name == "wait_capability"
		}
	}
	if !usesCapabilityWait {
		return nil
	}
	st, err := c.state()
	if err != nil {
		return err
	}
	if len(pendingCapabilityNotices(st, c.run)) == 0 {
		return nil
	}
	return c.commit("capability_evidence_delivered", "", "", func(st *State, r *Run) error {
		if len(r.Queue) > 0 {
			return fault("invariant", "capability notice attempted before tool group completion")
		}
		if _, err := contextGroups(r.Messages); err != nil {
			return err
		}
		for _, op := range pendingCapabilityNotices(*st, *r) {
			var result CapabilityWaitResult
			if err := json.Unmarshal(op.Result.JSON, &result); err != nil {
				return fault("invariant", "capability wait observation has invalid result JSON")
			}
			capabilityNotice(r, result)
			r.Messages[len(r.Messages)-1].OperationID = op.ID
		}
		return nil
	})
}
