package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// largeOutputNoticePrefix starts the text that stands in for a result too
// large to keep inline; the result itself is the artifact named after it.
const largeOutputNoticePrefix = "large tool output stored as artifact "

// ResultText returns the answer of a finished run in full. A run's final
// answer larger than the inline limit is stored as an artifact and its place
// holds the notice; a host that reads the answer as data (a task's JSON
// deliverable) must get the answer, not the notice — an explore in the first
// unattended soak delivered 8.8 KB of answer and was thrown away as "no
// complete JSON object found".
func (e *Engine) ResultText(ctx context.Context, scope Scope, res Result) (Result, error) {
	if !strings.HasPrefix(res.Text, largeOutputNoticePrefix) || len(res.Artifacts) == 0 || e == nil || e.cfg.Artifacts == nil {
		return res, nil
	}
	b, err := e.cfg.Artifacts.Get(ctx, scope, res.Artifacts[len(res.Artifacts)-1])
	if err != nil {
		return res, err
	}
	var stored struct {
		Text string          `json:"text"`
		JSON json.RawMessage `json:"json,omitempty"`
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return res, err
	}
	out := res
	out.Text, out.JSON = stored.Text, stored.JSON
	return out, nil
}

func (c *controller) finish(state RunState, reason StopReason, result Result) error {
	result = c.engine.adaptResult(result)
	if len(result.Text)+len(result.JSON) > c.engine.cfg.MaxInlineBytes && c.engine.cfg.Artifacts != nil {
		limited, err := c.limitResult(ToolResult{Text: result.Text, JSON: result.JSON})
		if err != nil {
			return err
		}
		result.Text = limited.Text
		result.JSON = limited.JSON
		result.Artifacts = append(result.Artifacts, limited.Artifacts...)
	}
	if handled, err := c.guardFinish(state, reason, result); handled || err != nil {
		return err
	}
	return c.commit("run_"+string(state), "", "", func(st *State, r *Run) error {
		if unknown, err := unresolvedOperation(*st, *r); err != nil {
			return err
		} else if unknown != "" {
			return fault("invariant", "cannot terminate with an unresolved external operation")
		}
		for _, id := range r.RequestIDs {
			q, ok := st.Requests[id]
			if !ok || q.Request.RunID != r.ID || !q.UsageSettled || q.Status == "in_flight" {
				return fault("invariant", "cannot terminate with an unsettled model request")
			}
		}
		if state == Completed {
			if len(r.Queue) > 0 || len(r.VerificationQueue) > 0 || r.NeedsVerification != "" || r.FinalPending {
				return fault("invariant", "cannot complete before actions and verification are settled")
			}
			for _, id := range r.Operations {
				op := st.Operations[id]
				if !op.Observed || op.State == Prepared || op.State == InFlight {
					return fault("invariant", "cannot complete before operation observation")
				}
			}
		}
		if err := transition(r, state); err != nil {
			return err
		}
		r.Reason = reason
		r.Pending = nil
		r.Result = clone(result)
		publishCapabilities(st, r)
		for _, a := range result.Artifacts {
			st.Artifacts[a.ID] = a
		}
		rejectPendingHost(st, *r, fault("stopped", "run reached terminal state"))
		delete(st.Waits, r.ID)
		terminalHistory(st, r)
		if state == Completed {
			r.Messages = append(r.Messages, Message{Role: "assistant", Text: result.Text, JSON: clone(result.JSON), Artifacts: clone(result.Artifacts)})
		}
		r.Checkpoint++
		session := st.Sessions[r.SessionID]
		session.ActiveRun = ""
		session.Messages = clone(r.Messages)
		st.Sessions[r.SessionID] = session
		st.Boundaries[c.segment] = Boundary{Run: clone(*r), SegmentID: c.segment}
		return nil
	})
}
func (c *controller) fail(reason StopReason, err error) error {
	result := clone(c.run.Result)
	result.Completeness = "partial"
	result.Error = asRuntimeError(err, string(reason))
	return c.finish(Failed, reason, result)
}
func asRuntimeError(err error, code string) *RuntimeError {
	if err == nil {
		return nil
	}
	var re *RuntimeError
	if errors.As(err, &re) {
		return clone(re)
	}
	return fault(code, err.Error())
}
func (c *controller) limitResult(r ToolResult) (ToolResult, error) {
	bytes := len(r.Text) + len(r.JSON)
	if bytes <= c.engine.cfg.MaxInlineBytes {
		return r, nil
	}
	if c.engine.cfg.Artifacts == nil {
		return ToolResult{}, fmt.Errorf("large output requires an ArtifactStore")
	}
	b, _ := json.Marshal(struct {
		Text string          `json:"text"`
		JSON json.RawMessage `json:"json,omitempty"`
	}{r.Text, r.JSON})
	a, err := c.engine.cfg.Artifacts.Put(context.Background(), c.run.Scope, "application/json", b)
	if err != nil {
		return ToolResult{}, err
	}
	r.Text = fmt.Sprintf(largeOutputNoticePrefix+"%s (%d bytes, sha256 %s)", a.ID, a.Size, a.SHA256)
	r.JSON = nil
	r.Artifacts = append(r.Artifacts, a)
	return r, nil
}
