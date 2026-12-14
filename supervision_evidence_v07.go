package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"unicode/utf8"
)

// VerdictHistoryPolicyVersion identifies the conservative active projection:
// retain every non-Pass verdict and the most recent configured number of Passes.
// A later Pass never implies that an earlier objection has been resolved.
const VerdictHistoryPolicyVersion = "nonpass-and-recent-pass/v1"

// VerdictHistoryLocator binds a frozen canonical verdict prefix, not a grant.
// Total is a verdict count; Digest is the SHA-256 of the complete JSON array of
// those verdicts (the empty array is []). Appending verdicts leaves this locator
// valid, while changing or truncating its prefix invalidates it. read_verdicts
// requires this run's own runtime capability and current host authorization.
type VerdictHistoryLocator struct {
	RunID         RunID  `json:"run_id"`
	Scope         Scope  `json:"scope"`
	Total         int    `json:"total"`
	Digest        string `json:"digest"`
	PolicyVersion string `json:"policy_version"`
}

// Requests use byte offsets into the complete frozen JSON Verdict array. Scope
// is supplied by the authenticated operation rather than model-controlled args.
const verdictReadSchema = `{"type":"object","properties":{"run_id":{"type":"string","minLength":1},"total":{"type":"integer","minimum":0},"digest":{"type":"string","pattern":"^[0-9a-f]{64}$"},"policy_version":{"const":"nonpass-and-recent-pass/v1"},"offset":{"type":"integer","minimum":0},"length":{"type":"integer","minimum":1,"maximum":65536}},"required":["run_id","total","digest","policy_version"],"additionalProperties":false}`

type verdictReadArgs struct {
	RunID         RunID  `json:"run_id"`
	Total         int    `json:"total"`
	Digest        string `json:"digest"`
	PolicyVersion string `json:"policy_version"`
	Offset        int64  `json:"offset,omitempty"`
	Length        int    `json:"length,omitempty"`
}

type verdictReadRange struct {
	VerdictHistoryLocator
	Size       int64  `json:"size"`
	Offset     int64  `json:"offset"`
	Bytes      int    `json:"bytes"`
	NextOffset int64  `json:"next_offset"`
	Encoding   string `json:"encoding"`
	Data       string `json:"data"`
	EOF        bool   `json:"eof"`
}

func verdictPrefixJSON(verdicts []Verdict, total int) ([]byte, error) {
	if total < 0 || total > len(verdicts) {
		return nil, fault("verdict_history", "frozen verdict prefix is unavailable")
	}
	if total == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(verdicts[:total])
}

func supervisionEvidenceHistory(r Run) ([]Verdict, *VerdictHistoryLocator, error) {
	if r.Definition.SupervisionHistoryRecent <= 0 {
		return clone(r.Verdicts), nil, nil
	}
	data, err := verdictPrefixJSON(r.Verdicts, len(r.Verdicts))
	if err != nil {
		return nil, nil, err
	}
	locator := &VerdictHistoryLocator{r.ID, r.Scope, len(r.Verdicts), gatewayDigest(data), VerdictHistoryPolicyVersion}
	remaining := r.Definition.SupervisionHistoryRecent
	firstRecentPass := len(r.Verdicts)
	for i := len(r.Verdicts) - 1; i >= 0 && remaining > 0; i-- {
		if r.Verdicts[i].Kind == Pass {
			firstRecentPass = i
			remaining--
		}
	}
	active := make([]Verdict, 0)
	for i, v := range r.Verdicts {
		if v.Kind != Pass || i >= firstRecentPass {
			active = append(active, clone(v))
		}
	}
	return active, locator, nil
}

// readVerdicts is deliberately unexported. Runtime tools' Execute methods cannot
// invoke it; a real, budget-admitted operation must already be in the ledger.
func (e *Engine) readVerdicts(ctx context.Context, run Run, op Operation) (ToolResult, error) {
	if op.Tool != (ToolRef{Name: "read_verdicts", Version: runtimeVersion}) || op.Kind != RuntimeControl || op.Effect != ReadOnly || run.Definition.SupervisionHistoryRecent <= 0 {
		return ToolResult{}, fault("capability", "read_verdicts requires an opted-in read-only runtime capability")
	}
	if err := e.gateway.check(ctx, run, op); err != nil {
		return ToolResult{}, err
	}
	var args verdictReadArgs
	if err := json.Unmarshal(op.Arguments, &args); err != nil {
		return ToolResult{}, err
	}
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return ToolResult{}, err
	}
	current, ok := st.Runs[run.ID]
	if !ok || current.ID != run.ID || current.Scope != run.Scope || current.GrantID != run.GrantID || current.SegmentID != run.SegmentID || current.ExecutionEpoch != run.ExecutionEpoch || current.Definition.SupervisionHistoryRecent <= 0 {
		return ToolResult{}, fault("capability", "verdict run authority or execution lease changed")
	}
	if st.StopIntents[current.ID] != "" || current.CancellationRequested || current.State.Terminal() {
		return ToolResult{}, fault("stopped", "verdict run is stopping or terminated")
	}
	stored, exists := st.Operations[op.ID]
	listed := false
	for _, id := range current.Operations {
		if id == op.ID {
			listed = true
			break
		}
	}
	account, admitted := st.BudgetAccounts[current.ID]
	if !exists || !listed || !admitted || !account.Operations[op.ID] || stored.State != Prepared || stored.Observed || !sameOperationLease(stored, op) {
		return ToolResult{}, fault("capability", "verdict read has no matching budget-admitted operation")
	}
	// Recheck the durable definition/grant and live host policy, not just the
	// controller's captured authority. Approval/resource policy remain unchanged.
	if err := e.gateway.check(ctx, current, op); err != nil {
		return ToolResult{}, err
	}
	if args.RunID != current.ID {
		return ToolResult{}, fault("capability", "verdict history belongs to a different run")
	}
	if args.PolicyVersion != VerdictHistoryPolicyVersion {
		return ToolResult{}, fault("verdict_history", "unsupported verdict history policy")
	}
	data, err := verdictPrefixJSON(current.Verdicts, args.Total)
	if err != nil {
		return ToolResult{}, err
	}
	if gatewayDigest(data) != args.Digest {
		return ToolResult{}, fault("verdict_history", "frozen canonical verdict prefix changed")
	}
	if args.Length == 0 {
		args.Length = 4096
	}
	if args.Offset < 0 || args.Offset > int64(len(data)) || args.Length < 1 || args.Length > 65536 || args.Length > e.cfg.Limits.MaxArtifactReadBytes {
		return ToolResult{}, fault("verdict_range", "invalid verdict byte range or runtime byte limit")
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	end := args.Offset + int64(args.Length)
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	part := data[args.Offset:end]
	encoding, text := "utf8", string(part)
	if !utf8.Valid(part) {
		encoding, text = "base64", base64.StdEncoding.EncodeToString(part)
	}
	locator := VerdictHistoryLocator{current.ID, current.Scope, args.Total, args.Digest, args.PolicyVersion}
	return toolJSON(verdictReadRange{locator, int64(len(data)), args.Offset, len(part), end, encoding, text, end == int64(len(data))}), nil
}
