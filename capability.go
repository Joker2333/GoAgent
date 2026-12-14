package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

const runtimeVersion = "1"

func resourcePresent(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

var runtimeToolNames = map[string]bool{"spawn_agent": true, "send_input": true, "wait_agents": true, "wait_capability": true, "close_agent": true, "inspect_agent": true, "read_agent_result": true, "read_artifact": true, "read_context": true, "read_verdicts": true}

type runtimeTool struct{ spec ToolDefinition }

func (t runtimeTool) Definition() ToolDefinition { return t.spec }
func (t runtimeTool) Execute(context.Context, ToolExecution) (ToolResult, error) {
	return ToolResult{}, fault("runtime_dispatch", "runtime tools must be dispatched by the controller")
}
func runtimeTools() []Tool {
	defs := []struct {
		name, description, schema string
		effect                    Effect
	}{
		{"spawn_agent", "Delegate a bounded task to an allowed child role. Returns a durable child receipt.", `{"type":"object","properties":{"command_id":{"type":"string","minLength":1},"role":{"type":"object","properties":{"id":{"type":"string","minLength":1},"version":{"type":"string","minLength":1}},"required":["id","version"],"additionalProperties":false},"task":{"type":"string","minLength":1},"seed_mode":{"enum":["isolated","fork_projection"]},"evidence":{"type":"array","maxItems":32,"items":{"type":"object"}},"budget":{"type":"object"},"resource_limits":{}},"required":["role","task"],"additionalProperties":false}`, Idempotent},
		{"wait_capability", "Wait for named capability evidence from any run in this tree; timeout does not cancel producers. Timeout is an integer nanosecond duration.", `{"type":"object","properties":{"requires":{"type":"array","minItems":1,"maxItems":128,"items":{"type":"string"}},"timeout":{"type":"integer","minimum":0,"maximum":9223372036854775807}},"required":["requires"],"additionalProperties":false}`, Idempotent},
		{"send_input", "Durably enqueue guidance for a direct child. This does not approve tools or imply processing.", `{"type":"object","properties":{"target":{"type":"string","minLength":1},"text":{"type":"string","minLength":1}},"required":["target","text"],"additionalProperties":false}`, Idempotent},
		{"wait_agents", "Wait for any or all direct children to terminate; timeout does not cancel them.", `{"type":"object","properties":{"targets":{"type":"array","minItems":1,"maxItems":32,"uniqueItems":true,"items":{"type":"string","minLength":1}},"mode":{"enum":["any","all"]},"timeout":{"type":"integer","minimum":0}},"required":["targets","mode"],"additionalProperties":false}`, Idempotent},
		{"close_agent", "Request cooperative cancellation of a direct child subtree. No rollback is promised.", `{"type":"object","properties":{"target":{"type":"string","minLength":1}},"required":["target"],"additionalProperties":false}`, Idempotent},
		{"inspect_agent", "Read a direct child's status without waking it or acknowledging messages.", `{"type":"object","properties":{"target":{"type":"string","minLength":1}},"required":["target"],"additionalProperties":false}`, ReadOnly},
		{"read_agent_result", "Read a direct child's bounded result without waking it.", `{"type":"object","properties":{"target":{"type":"string","minLength":1}},"required":["target"],"additionalProperties":false}`, ReadOnly},
		{"read_artifact", "Read a bounded byte range from an artifact explicitly visible to this run.", `{"type":"object","properties":{"id":{"type":"string","minLength":1},"offset":{"type":"integer","minimum":0},"length":{"type":"integer","minimum":1,"maximum":65536}},"required":["id"],"additionalProperties":false}`, ReadOnly},
		{"read_context", "Recover untrusted canonical messages hidden by this run's current context view. Index pages use message offsets; read uses byte offsets into the complete JSON Message. Use the exact current view_id from the recovery notice.", contextReadSchema, ReadOnly},
		{"read_verdicts", "Read bounded bytes of this run's complete canonical JSON Verdict array. Copy run_id, total, digest and policy_version from evidence.history; use byte offset and length (default 4096), then next_offset until eof. A locator binds a frozen prefix, not authority. Earlier non-Pass verdicts are never inferred resolved; historical Passes do not verify current work.", verdictReadSchema, ReadOnly},
	}
	out := make([]Tool, 0, len(defs))
	for _, d := range defs {
		schema := json.RawMessage(d.schema)
		if d.name == "spawn_agent" {
			var object map[string]any
			_ = json.Unmarshal(schema, &object)
			object["properties"].(map[string]any)["requires"] = map[string]any{"type": "array", "maxItems": 128, "items": map[string]any{"type": "string"}}
			schema, _ = json.Marshal(object)
		}
		out = append(out, runtimeTool{ToolDefinition{Name: d.name, Version: runtimeVersion, Description: d.description, Schema: runtimeSchema(d.name, schema), Effect: d.effect}})
	}
	return out
}
func normalizeDelegation(p DelegationPolicy) (DelegationPolicy, error) {
	if !p.Enabled {
		return p, nil
	}
	if p.MaxConcurrent < 0 || p.MaxTotalSpawns < 0 || p.MaxDepth < 0 || p.MaxControlOps < 0 || p.MaxInboxMessages < 0 || p.MaxMessageBytes < 0 {
		return p, fmt.Errorf("negative delegation limit")
	}
	if p.MaxConcurrent == 0 {
		p.MaxConcurrent = 4
	}
	if p.MaxTotalSpawns == 0 {
		p.MaxTotalSpawns = 16
	}
	if p.MaxDepth == 0 {
		p.MaxDepth = 2
	}
	if p.MaxControlOps == 0 {
		p.MaxControlOps = 64
	}
	if p.MaxInboxMessages == 0 {
		p.MaxInboxMessages = 64
	}
	if p.MaxMessageBytes == 0 {
		p.MaxMessageBytes = 16 * 1024
	}
	if p.MaxDepth > 16 || p.MaxTotalSpawns > 1024 || p.MaxConcurrent > 128 {
		return p, fmt.Errorf("delegation limits exceed local runtime bounds")
	}
	seen := map[AgentRef]bool{}
	for _, r := range p.AllowedRoles {
		if r.ID == "" || r.Version == "" || seen[r] {
			return p, fmt.Errorf("invalid or duplicate delegation role")
		}
		seen[r] = true
	}
	return p, nil
}
func addRuntimeRefs(d *AgentDefinition, artifacts bool) {
	names := []string{}
	if d.Delegation.Enabled {
		names = []string{"spawn_agent", "send_input", "wait_agents", "wait_capability", "close_agent", "inspect_agent", "read_agent_result"}
	}
	if artifacts {
		names = append(names, "read_artifact")
	}
	// A delegating parent must retain the ref so a context-enabled child can
	// receive it through narrowedGrant's intersection. No view means no data.
	if d.Context.Enabled || d.Delegation.Enabled {
		names = append(names, "read_context")
	}
	if d.SupervisionHistoryRecent > 0 {
		names = append(names, "read_verdicts")
	}
	for _, n := range names {
		found := false
		for _, r := range d.Tools {
			if r.Name == n {
				found = true
			}
		}
		if !found {
			d.Tools = append(d.Tools, ToolRef{Name: n, Version: runtimeVersion})
		}
	}
}
func refAllowed(ref ToolRef, refs []ToolRef) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}
func roleAllowed(ref AgentRef, refs []AgentRef) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}
func authorityFor(op Operation) Authority {
	return Authority{RootRunID: op.RootRunID, ParentRunID: op.ParentRunID, Agent: op.Agent, GrantID: op.GrantID, Kind: op.Kind, Purpose: op.Purpose, Resources: clone(op.Resources)}
}
func authorizationFor(op Operation, effect Effect) AuthorizationRequest {
	return AuthorizationRequest{Authority: authorityFor(op), RunID: op.RunID, OperationID: op.ID, Scope: op.Scope, Tool: op.Tool, Effect: effect, Arguments: clone(op.Arguments), Digest: op.Digest}
}
func (g *ToolGateway) checkGrant(run Run, op Operation) error {
	if run.GrantID == "" {
		return nil
	} // legacy standalone gateway fixtures have no grant
	if run.Grant.ID != run.GrantID || op.GrantID != run.GrantID || run.Grant.Scope != run.Scope || op.RootRunID != rootID(run) || op.ParentRunID != run.ParentRunID || op.Agent != (AgentRef{run.Definition.ID, run.Definition.Version}) {
		return fault("capability", "operation authority changed")
	}
	if !refAllowed(op.Tool, run.Grant.Tools) {
		return fault("capability", "tool version is outside the effective grant")
	}
	if digest(op.Resources) != digest(run.Grant.Resources) {
		return fault("capability", "resource grant changed")
	}
	if (op.Kind == RuntimeControl) != runtimeToolNames[op.Tool.Name] {
		return fault("capability", "operation kind does not match trusted registration")
	}
	if op.Kind != RuntimeControl && !run.Grant.AllowWrites && op.Effect != ReadOnly {
		return fault("capability", "child role has no write capability")
	}
	return nil
}
func (g *ToolGateway) runSchemas(run Run, verification bool) ([]ToolSchema, error) {
	all, err := g.schemas(run.Definition)
	if err != nil {
		return nil, err
	}
	out := make([]ToolSchema, 0, len(all))
	for _, s := range all {
		ref := ToolRef{s.Name, s.Version}
		entry := g.tools[ref]
		if run.GrantID != "" && !refAllowed(ref, run.Grant.Tools) {
			continue
		}
		if run.GrantID != "" && !run.Grant.AllowWrites && !runtimeToolNames[s.Name] && entry.definition.Effect != ReadOnly {
			continue
		}
		if verification && (entry.definition.Effect != ReadOnly || runtimeToolNames[s.Name] && s.Name != "read_artifact" && s.Name != "read_context" && s.Name != "read_verdicts" && s.Name != "inspect_agent" && s.Name != "read_agent_result") {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}
func (e *Engine) rootGrant(r Run) CapabilityGrant {
	return CapabilityGrant{ID: e.cfg.IDs.NewID(), Scope: r.Scope, Tools: clone(r.Definition.Tools), Resources: clone(r.Definition.ResourceLimits), AllowWrites: true}
}
func (e *Engine) narrowedGrant(parent Run, role AgentDefinition, spec SpawnSpec) (CapabilityGrant, error) {
	g := CapabilityGrant{ID: e.cfg.IDs.NewID(), ParentID: parent.GrantID, Scope: parent.Scope, Artifacts: clone(spec.Evidence), AllowWrites: parent.Grant.AllowWrites && parent.Definition.Delegation.AllowWrites && role.Delegation.AllowWrites}
	for _, t := range role.Tools {
		if refAllowed(t, parent.Grant.Tools) {
			g.Tools = append(g.Tools, t)
		}
	}
	if resourcePresent(parent.Grant.Resources) || resourcePresent(role.ResourceLimits) || resourcePresent(spec.ResourceLimits) {
		if e.cfg.ResourcePolicy == nil {
			return g, fault("capability", "resource restrictions require a host ResourcePolicy")
		}
		var err error
		g.Resources, err = e.cfg.ResourcePolicy.Intersect(clone(parent.Grant.Resources), clone(role.ResourceLimits), clone(spec.ResourceLimits))
		if err != nil {
			return g, err
		}
		if !resourcePresent(g.Resources) || !json.Valid(g.Resources) {
			return g, fault("capability", "resource intersection must be explicit valid JSON")
		}
	}
	return g, nil
}
func (e *Engine) visibleArtifact(st State, r Run, id string) (Artifact, bool) {
	if r.ContextViewID != "" {
		if messages, err := projectedMessages(st, r); err == nil {
			for _, replacement := range st.ContextViews[r.ContextViewID].Replacements {
				messages = append(messages, replacement)
			}
			for _, m := range messages {
				for _, a := range m.Artifacts {
					if a.ID == id && a.Scope == r.Scope {
						stored, ok := st.Artifacts[id]
						return a, ok && stored == a
					}
				}
			}
		}
	}
	for _, a := range r.Grant.Artifacts {
		if a.ID == id && a.Scope == r.Scope {
			stored, ok := st.Artifacts[id]
			return a, ok && stored == a
		}
	}
	for _, m := range r.Messages {
		for _, a := range m.Artifacts {
			if a.ID == id && a.Scope == r.Scope {
				stored, ok := st.Artifacts[id]
				return a, ok && stored == a
			}
		}
	}
	// A forked child sees a projection of its ancestors' context, including
	// artifact manifests they received; those artifacts stay readable for the
	// descendant (same scope, same tree). Without this a child that follows a
	// parent's "stored as artifact <id>" reference hits a fatal capability fault.
	for oid, seen := r.ParentRunID, 0; oid != "" && seen < 64; seen++ {
		anc, ok := st.Runs[oid]
		if !ok || anc.Scope != r.Scope || rootID(anc) != rootID(r) {
			break
		}
		if a, ok := e.visibleArtifact(st, anc, id); ok {
			return a, true
		}
		oid = anc.ParentRunID
	}
	for _, oid := range r.Operations {
		op := st.Operations[oid]
		for _, a := range op.Result.Artifacts {
			if a.ID == id && a.Scope == r.Scope {
				stored, ok := st.Artifacts[id]
				return a, ok && stored == a
			}
		}
	}
	return Artifact{}, false
}
func ensureMessageIDs(r *Run) {
	for i := range r.Messages {
		if r.Messages[i].ID == "" {
			r.Messages[i].ID = MessageID("msg-" + digest(struct {
				Run     RunID
				Index   int
				Message Message
			}{r.ID, i, r.Messages[i]}))
		}
	}
}
func checkHistoryLimits(st State, r Run, l RuntimeLimits) error {
	b, _ := json.Marshal(r.Messages)
	if len(b) > l.MaxHistoryBytes {
		return fault("history_limit", "canonical run history limit reached")
	}
	total := len(b)
	for id, other := range st.Runs {
		if id != r.ID && rootID(other) == rootID(r) {
			data, _ := json.Marshal(other.Messages)
			total += len(data)
		}
	}
	if total > l.MaxTreeHistoryBytes {
		return fault("history_limit", "canonical tree history limit reached")
	}
	return nil
}
