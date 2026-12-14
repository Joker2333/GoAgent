package agent

import "encoding/json"

func checkStateBytes(st State, limits RuntimeLimits) error {
	if err := ValidateCapabilityState(st); err != nil {
		return err
	}
	if err := ValidateTreeContextState(st); err != nil {
		return err
	}
	if limits.MaxStateBytes <= 0 {
		return nil
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if len(raw) > limits.MaxStateBytes {
		return fault("state_limit", "serialized state exceeds MaxStateBytes; transaction rejected, inspect durable ledger before recovery")
	}
	return nil
}
func runtimeSchema(name string, raw json.RawMessage) json.RawMessage {
	if name != "spawn_agent" {
		return raw
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		panic(err)
	}
	props := schema["properties"].(map[string]any)
	properties := map[string]any{}
	for _, key := range []string{"model_requests", "tool_operations", "tokens", "active_duration", "request_timeout", "tool_timeout"} {
		properties[key] = map[string]any{"type": "integer", "minimum": 0}
	}
	properties["deadline"] = map[string]any{"type": "string", "format": "date-time"}
	props["budget"] = map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	props["evidence"] = map[string]any{"type": "array", "maxItems": 32, "items": map[string]any{"type": "object", "required": []string{"id"}, "additionalProperties": false, "properties": map[string]any{"id": map[string]any{"type": "string", "minLength": 1}, "scope": map[string]any{"type": "object", "properties": map[string]any{"namespace": map[string]any{"type": "string"}, "subject": map[string]any{"type": "string"}}, "required": []string{"namespace", "subject"}, "additionalProperties": false}, "content_type": map[string]any{"type": "string"}, "size": map[string]any{"type": "integer", "minimum": 0}, "sha256": map[string]any{"type": "string"}, "retention": map[string]any{"type": "string"}, "durable": map[string]any{"type": "boolean"}}}}
	out, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return out
}
