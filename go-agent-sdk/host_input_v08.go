package agent

import (
	"context"
	"encoding/json"
)

// hostInputArgs is the durable payload of a host-directed inbox notice. The
// digest binds command ID and payload for idempotent retries and conflicts.
type hostInputArgs struct {
	Target RunID  `json:"target"`
	Text   string `json:"text"`
}

// SendHostInput delivers an authenticated host notice into the target run's
// durable inbox. Unlike SendAgentInput (which drives the model send_input
// tool and therefore keeps its direct-child addressing), this is a host
// control-plane write in the Signal tradition:
//
//   - the target may be ANY run admitted under scope, including the tree
//     root (C0) and deep nodes; no direct-child link is required;
//   - the message is host evidence: on delivery it is rendered as an
//     authenticated host notice, never disguised as a parent-model
//     instruction, and AgentMessage.Sender is empty to mark the origin;
//   - no operation ledger row is created and neither tool nor control
//     budget is charged; a host notice is the host's own action, not the
//     agent's spend. High-frequency broadcasts should still be sized by the
//     application rather than assumed free of queue backpressure.
//
// Delivery is durable but asynchronous. A Running target observes the notice
// before its next model decision. A Suspended target observes it after an
// explicit resume. A Waiting target keeps its persistent wait untouched —
// the notice is queued and observed only after the wait releases — because
// host input must never interrupt or replace a kernel wait. Terminal
// targets reject with "closed"; an over-limit message or backlog rejects
// with "inbox_limit". Retrying the same command ID and payload returns the
// original receipt; the same ID with a different payload conflicts.
func (e *Engine) SendHostInput(ctx context.Context, scope Scope, commandID string, target RunID, text string) (AgentMessage, error) {
	if commandID == "" {
		return AgentMessage{}, fault("command", "command ID is required")
	}
	if text == "" {
		return AgentMessage{}, fault("command", "message text is required")
	}
	if scope == (Scope{}) {
		return AgentMessage{}, ErrNotFound
	}
	args := hostInputArgs{Target: target, Text: text}
	sum := digest(args)
	key := receiptKey("host-input", target, commandID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return AgentMessage{}, ErrClosed
	}
	var result ToolResult
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		r, ok := st.Runs[target]
		if !ok || r.Scope != scope {
			return ErrNotFound
		}
		if old, ok := st.Commands[key]; ok {
			if old.Digest != sum {
				return ErrConflict
			}
			result = clone(old.Result)
			return nil
		}
		// Rejections are durable receipts too: retrying the same command
		// returns the same failure instead of re-evaluating against a newer
		// run state, which could make one intent succeed and fail at once.
		reject := func(code, msg string) error {
			result = ToolResult{Error: fault(code, msg)}
			st.Commands[key] = CommandReceipt{Digest: sum, Result: clone(result)}
			appendEvent(st, r, "host_input_rejected", code, e.cfg.Clock, "", "")
			// A rejection receipt occupies state space like any other commit:
			// over-limit rejection must roll back the whole transaction instead
			// of persisting a receipt that pushes the store past MaxStateBytes.
			return checkStateBytes(*st, e.cfg.Limits)
		}
		if r.State.Terminal() {
			return reject("closed", "cannot deliver host input to a terminal run")
		}
		// Limits follow model send_input semantics: the normalized delegation
		// defaults apply when the target role has no enabled delegation (the
		// normalizer leaves disabled policies at zero).
		maxBytes := r.Definition.Delegation.MaxMessageBytes
		if maxBytes == 0 {
			maxBytes = 16 * 1024
		}
		if len(text) > maxBytes {
			return reject("inbox_limit", "message exceeds byte limit")
		}
		queue := st.Inboxes[target]
		pending := 0
		for _, m := range queue {
			if !m.Processed {
				pending++
			}
		}
		maxBacklog := r.Definition.Delegation.MaxInboxMessages
		if maxBacklog == 0 {
			maxBacklog = 64
		}
		if pending >= maxBacklog {
			return reject("inbox_limit", "inbox backlog limit reached")
		}
		seq := uint64(1)
		if len(queue) > 0 {
			seq = queue[len(queue)-1].Sequence + 1
		}
		// Sender "" marks host origin; deliverInbox renders it as host
		// evidence rather than "guidance from parent".
		msg := AgentMessage{ID: MessageID(e.cfg.IDs.NewID()), Receiver: target, Sequence: seq, Text: text}
		st.Inboxes[target] = append(queue, msg)
		result = toolJSON(msg)
		st.Commands[key] = CommandReceipt{Digest: sum, Result: clone(result)}
		appendEvent(st, r, "host_input_accepted", "", e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return AgentMessage{}, err
	}
	if result.Error != nil {
		return AgentMessage{}, result.Error
	}
	var msg AgentMessage
	if err := json.Unmarshal(result.JSON, &msg); err != nil {
		return AgentMessage{}, err
	}
	return msg, nil
}
