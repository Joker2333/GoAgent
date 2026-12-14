package agent

import "encoding/json"

// validateModelResponse runs before defensive JSON copying. Malformed partial
// JSON must become an explicit protocol error, not a serialization panic.
func validateModelResponse(r *ModelResponse) error {
	var result error
	if len(r.RawUsage) > 0 && !json.Valid(r.RawUsage) {
		r.RawUsage = nil
		r.Usage.Unknown = true
		result = fault("protocol", "invalid raw usage JSON")
	}
	switch r.Metering {
	case "", MeteringSettled, MeteringPartial, MeteringUnknown:
	default:
		r.Metering = MeteringUnknown
		r.Usage.Unknown = true
		result = fault("protocol", "invalid metering status")
	}
	if _, err := budgetUsageTokens(r.Usage); err != nil {
		r.Usage = Usage{Unknown: true}
		result = fault("protocol", "invalid or overflowing model usage")
	}
	if r.Usage.InputTokens < 0 || r.Usage.OutputTokens < 0 {
		r.Usage = Usage{Unknown: true}
		result = fault("protocol", "negative model usage")
	}
	if len(r.JSON) > 0 && !json.Valid(r.JSON) {
		r.JSON = nil
		result = fault("protocol", "invalid response JSON")
	}
	seen := map[string]bool{}
	for i, call := range r.Calls {
		if call.ID == "" || seen[call.ID] || call.Name == "" || !json.Valid(call.Arguments) {
			r.Calls[i].Arguments = json.RawMessage(`null`)
			result = fault("protocol", "invalid or duplicate tool call")
		}
		seen[call.ID] = true
	}
	return result
}

func validateToolResult(r *ToolResult, scope Scope) error {
	if len(r.JSON) > 0 && !json.Valid(r.JSON) {
		r.JSON = nil
		return fault("protocol", "tool returned invalid JSON")
	}
	for _, a := range r.Artifacts {
		if a.ID == "" || a.Scope != scope || a.Size < 0 || a.ContentType == "" {
			r.Artifacts = nil
			return fault("protocol", "tool returned an invalid or cross-scope artifact reference")
		}
	}
	return nil
}
