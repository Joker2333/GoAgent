package agent

import (
	"context"
	"encoding/json"
)

// verificationSchemas exposes only host-classified read capabilities. This is
// discovery, not authorization; every use is checked again by ToolGateway.
func (g *ToolGateway) verificationSchemas(def AgentDefinition) ([]ToolSchema, error) {
	all, err := g.schemas(def)
	if err != nil {
		return nil, err
	}
	out := make([]ToolSchema, 0, len(all))
	for _, s := range all {
		if g.tools[ToolRef{Name: s.Name, Version: s.Version}].definition.Effect == ReadOnly {
			out = append(out, s)
		}
	}
	return out, nil
}
func (c *controller) prepareVerificationCheck() error {
	if c.run.Counters.ToolOperations >= c.run.Budget.ToolOperations {
		return c.suspend(ReasonBudget, "verification operation budget exhausted", "")
	}
	call := clone(c.run.VerificationQueue[0])
	run := clone(c.run)
	return c.spawn("prepare_check", c.run.Budget.ToolTimeout, func(ctx context.Context) ioResult {
		op, err := c.engine.gateway.preparePurpose(ctx, run, call, "verification")
		if err == nil && op.Effect != ReadOnly {
			err = fault("verification_capability", "supervisors may request only read-only tools")
		}
		if runtimeToolNames[call.Name] && call.Name != "read_artifact" && call.Name != "read_context" && call.Name != "read_verdicts" && call.Name != "inspect_agent" && call.Name != "read_agent_result" {
			err = fault("verification_capability", "supervisors may not invoke orchestration controls")
		}
		return ioResult{op: op, err: err}
	})
}
func (c *controller) queueVerificationChecks(calls []ToolCall) error {
	seen := map[string]bool{}
	for _, call := range calls {
		if call.ID == "" || seen[call.ID] || call.Name == "" || !json.Valid(call.Arguments) {
			return c.suspend(ReasonSupervisor, "invalid read-only verification tool call", c.run.NeedsVerification)
		}
		seen[call.ID] = true
	}
	return c.commit("verification_checks_requested", c.run.NeedsVerification, "", func(_ *State, r *Run) error { r.VerificationQueue = clone(calls); return nil })
}
