package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the Cairn public-API reproducer's exact decision-commit/inbox/prepare
// interleaving inside the SDK suite. boundaryStore observes a committed Queue
// and invokes SendHostInput; it never edits State, waits, or receipts.
func TestCapabilityHostNoticeGroupBoundaryV084(t *testing.T) {
	for _, tc := range []struct {
		name     string
		managed  bool
		parallel bool
	}{
		{name: "single_wait"},
		{name: "single_wait_context", managed: true},
		{name: "parallel_wait_and_probe_context", managed: true, parallel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, executed atomic.Int32
			tools := []Tool{}
			wantResults := 1
			if tc.parallel {
				tools = append(tools, quickTool("probe", &executed))
				wantResults++
			}
			model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				if calls.Add(1) == 1 {
					args, err := json.Marshal(CapabilityWaitSpec{Requires: []string{"missing"}, Timeout: 10 * time.Millisecond})
					if err != nil {
						return ModelResponse{}, err
					}
					toolCalls := []ToolCall{{ID: "wait", Name: "wait_capability", Arguments: args}}
					if tc.parallel {
						toolCalls = append(toolCalls, ToolCall{ID: "probe", Name: "probe", Arguments: json.RawMessage(`{}`)})
					}
					return ModelResponse{Complete: true, Calls: toolCalls}, nil
				}
				if _, err := contextGroups(req.Messages); err != nil {
					return ModelResponse{}, fmt.Errorf("next request has split canonical group: %w", err)
				}
				host, evidence, toolResults := 0, 0, 0
				for _, msg := range req.Messages {
					if msg.Role == "tool" {
						toolResults++
						if msg.ToolCallID == "wait" {
							var receipt CapabilityWaitResult
							if err := json.Unmarshal(msg.JSON, &receipt); err != nil || !receipt.TimedOut {
								return ModelResponse{}, fmt.Errorf("missing real timeout receipt: %s (%v)", msg.JSON, err)
							}
						}
					}
					if msg.Origin == "host_inbox" {
						host++
						if toolResults != wantResults || !strings.Contains(msg.Text, "mid-group arrival") {
							return ModelResponse{}, fmt.Errorf("host notice before complete tool group: results=%d", toolResults)
						}
					}
					if msg.Origin == "capability_timeout" {
						evidence++
						if toolResults != wantResults || msg.OperationID == "" {
							return ModelResponse{}, fmt.Errorf("capability notice lacks closed group/durable receipt: %+v", msg)
						}
					}
				}
				if host != 1 || evidence != 1 || toolResults != wantResults {
					return ModelResponse{}, fmt.Errorf("next request host=%d evidence=%d results=%d", host, evidence, toolResults)
				}
				return ModelResponse{Text: "completed after timed-out wait and real host notice", Complete: true}, nil
			})
			_, _, store, injected := groupBoundaryEngine(t, model, tools, wantResults, func(d *AgentDefinition) {
				d.Delegation = DelegationPolicy{Enabled: true, AllowedRoles: []AgentRef{{ID: d.ID, Version: d.Version}}, MaxConcurrent: 1, MaxTotalSpawns: 2, MaxDepth: 2, MaxControlOps: 4}
				if tc.managed {
					d.Context = ContextPolicy{Enabled: true, TriggerPercent: 80, TargetPercent: 50, HeadroomTokens: 128, MaxSummaryTokens: 256}
				}
			})
			if !injected.Load() || calls.Load() != 2 || tc.parallel && executed.Load() != 1 {
				t.Fatalf("host_injected=%t model_calls=%d probe_executed=%d", injected.Load(), calls.Load(), executed.Load())
			}
			st, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Waits) != 0 || len(st.WakeIntents) != 0 {
				t.Fatalf("settled wait leaked: waits=%+v wakes=%+v", st.Waits, st.WakeIntents)
			}
			for id, r := range st.Runs {
				if r.State != Completed || len(r.Queue) != 0 {
					t.Fatalf("run=%s queue=%d", r.State, len(r.Queue))
				}
				assertGroupIntact(t, store, id, wantResults)
			}
			for _, op := range st.Operations {
				if op.State != Succeeded || !op.Observed {
					t.Fatalf("operation not actually settled/observed: %+v", op)
				}
			}
		})
	}
}
