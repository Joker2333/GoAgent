package agent

// discardQueuedCalls preserves provider protocol pairing when supervision or
// human input abandons the unexecuted tail of a complete model decision.
func discardQueuedCalls(r *Run, reason string) {
	for _, call := range r.Queue {
		r.Messages = append(r.Messages, Message{Role: "tool", ToolCallID: call.ID, Text: "not_executed: " + reason})
	}
	r.Queue = nil
}

// terminalHistory pairs remaining assistant calls with recorded observations or
// explicit not-executed results. It never invokes a tool or infers Unknown as
// success. This keeps later Runs from forgetting effects on cancellation/failure.
func terminalHistory(st *State, r *Run) {
	output := make([]Message, 0, len(r.Messages)+len(r.Queue)+1)
	var pending []ToolCall
	answered := map[string]bool{}
	flush := func() {
		for _, call := range pending {
			if answered[call.ID] {
				continue
			}
			m := Message{Role: "tool", ToolCallID: call.ID, Text: "not_executed: run stopped before dispatch"}
			for i := len(r.Operations) - 1; i >= 0; i-- {
				op := st.Operations[r.Operations[i]]
				if op.Purpose == "verification" || op.CallID != call.ID {
					continue
				}
				if op.State == Succeeded || op.State == FailedKnown || op.State == Denied || op.State == Unknown {
					m.OperationID = op.ID
					m.Text = op.Result.Text
					m.JSON = clone(op.Result.JSON)
					m.Artifacts = clone(op.Result.Artifacts)
					if op.Result.Error != nil {
						m.Text = op.Result.Error.Error()
					}
					if op.State == Unknown {
						m.Text = "unknown: " + m.Text
					}
					op.Observed = true
					st.Operations[op.ID] = op
				}
				break
			}
			output = append(output, m)
		}
		pending = nil
		answered = map[string]bool{}
	}
	for _, m := range r.Messages {
		if m.Role != "tool" && len(pending) > 0 {
			flush()
		}
		output = append(output, m)
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			pending = m.ToolCalls
		}
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
		}
	}
	flush()
	r.Messages = output
	r.Queue = nil
}
