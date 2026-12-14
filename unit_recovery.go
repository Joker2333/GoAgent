package agent

// classifyInterruptedIO is used only when no actor owns this run's I/O. It
// records uncertainty; it never replays an effect or refunds unknown exposure.
func (e *Engine) classifyInterruptedIO(st *State, r *Run) (OperationID, error) {
	var unknown OperationID
	for _, id := range r.Operations {
		op, ok := st.Operations[id]
		if !ok || op.ID != id || op.RunID != r.ID || op.Scope != r.Scope {
			return "", fault("invariant", "missing or foreign operation during recovery")
		}
		if op.State == InFlight && op.Kind != RuntimeControl {
			op.State = Unknown
			op.Result = ToolResult{Unknown: true, Error: fault("unknown", "executor stopped after dispatch commitment")}
			op.UpdatedAt = e.cfg.Clock.Now()
			st.Operations[id] = op
			appendEvent(st, *r, "operation_unknown", "executor interrupted", e.cfg.Clock, id, "")
		}
		if op.State == Unknown {
			unknown = id
		}
	}
	for _, id := range r.RequestIDs {
		q, ok := st.Requests[id]
		if !ok || q.Request.ID != id || q.Request.RunID != r.ID {
			return "", fault("invariant", "missing or foreign model request during recovery")
		}
		if q.Status != "in_flight" {
			continue
		}
		if q.UsageSettled {
			return "", fault("invariant", "in-flight model request is already settled")
		}
		q.Status = "interrupted"
		q.Response.Usage.Unknown = true
		if err := budgetSettleRequest(st, *r, id, q.Response.Usage); err != nil {
			return "", err
		}
		q.UsageSettled = true
		st.Requests[id] = q
		r.Counters.Usage.InputTokens += q.Response.Usage.InputTokens
		r.Counters.Usage.OutputTokens += q.Response.Usage.OutputTokens
		r.Counters.Usage.Unknown = true
		session := st.Sessions[r.SessionID]
		session.Usage.InputTokens += q.Response.Usage.InputTokens
		session.Usage.OutputTokens += q.Response.Usage.OutputTokens
		session.Usage.Unknown = true
		st.Sessions[r.SessionID] = session
		appendEvent(st, *r, "model_interrupted", "usage exposure retained", e.cfg.Clock, "", id)
	}
	return unknown, nil
}
