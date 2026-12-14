package agent

import (
	"encoding/json"
	"strings"
)

// A decision may carry narration alongside calls; it is not a final answer
// until calls are exhausted. NeedInput retains v0.2 precedence, but never hides
// malformed data in another channel. Empty output is not successful completion.
func validateDecision(d Decision) error {
	if err := validateCalls(d.Calls); err != nil {
		return err
	}
	if len(d.JSON) > 0 && !json.Valid(d.JSON) {
		return fault("protocol", "invalid final JSON")
	}
	if len(d.Calls) == 0 && strings.TrimSpace(d.NeedInput) == "" && strings.TrimSpace(d.Final) == "" && (len(d.JSON) == 0 || strings.TrimSpace(string(d.JSON)) == "null") {
		return fault("protocol", "empty decision cannot complete a run")
	}
	if d.NeedInput != "" && strings.TrimSpace(d.NeedInput) == "" {
		return fault("protocol", "input prompt must not be blank")
	}
	return nil
}

func validateCalls(calls []ToolCall) error {
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] || strings.TrimSpace(call.Name) == "" || !json.Valid(call.Arguments) {
			return fault("protocol", "invalid or duplicate tool call")
		}
		seen[call.ID] = true
	}
	return nil
}

func validateVerdict(v Verdict) error {
	if err := validateCalls(v.ReadOnlyChecks); err != nil {
		return fault("supervisor_protocol", err.Error())
	}
	if v.Kind != "" {
		switch v.Kind {
		case Pass, Retry, Replan, NeedInput, Unachievable:
		default:
			return fault("supervisor_protocol", "invalid verdict kind")
		}
	}
	if len(v.ReadOnlyChecks) > 0 {
		// Provisional checks are not a Pass and do not clear final verification.
		if v.Kind != "" && strings.TrimSpace(v.Reason) == "" {
			return fault("supervisor_protocol", "reason required")
		}
		return nil
	}
	if v.Kind == "" || strings.TrimSpace(v.Reason) == "" {
		return fault("supervisor_protocol", "verdict kind and reason required")
	}
	return nil
}

func ownsRequest(q RequestRecord, r Run, segment SegmentID, epoch uint64) bool {
	if q.Request.ID == "" || q.Request.RunID != r.ID || q.Request.SegmentID != segment || q.Status != "in_flight" || q.UsageSettled || q.SnapshotDigest != digest(q.Request) {
		return false
	}
	if snap := q.Request.Snapshot; snap != nil && (snap.ExecutionEpoch != epoch || snap.Goal != r.Goal || snap.ChecklistVersion != r.ChecklistVersion || snap.GrantDigest != digest(r.Grant)) {
		return false
	}
	for _, id := range r.RequestIDs {
		if id == q.Request.ID {
			return true
		}
	}
	return false
}

// Attempts and frozen arguments are part of the operation lease. SegmentID may
// legitimately precede the actor segment when resuming an approved operation.
func sameOperationLease(current, expected Operation) bool {
	return current.ID != "" && current.ID == expected.ID && current.RunID == expected.RunID && current.Scope == expected.Scope && current.State == expected.State && current.Digest == expected.Digest && current.SchemaDigest == expected.SchemaDigest && current.Tool == expected.Tool && current.IdempotencyKey == expected.IdempotencyKey && digest(current.Attempts) == digest(expected.Attempts)
}
