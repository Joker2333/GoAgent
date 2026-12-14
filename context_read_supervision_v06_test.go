package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise the independent model through NewEngine, not only the runtime
// whitelist: checks must survive prepare, authorization, runtime read settlement,
// verification evidence assembly, and the final passing verdict.
func TestReadContextSupervisionV06IndependentModel(t *testing.T) {
	for _, mode := range []string{"allow", "approve", "deny-read"} {
		t.Run(mode, func(t *testing.T) {
			const secret = "canonical supervision evidence 原文"
			var mainCalls, reviews, authorizedIndex, authorizedRead atomic.Int32
			var prepared, returned atomic.Int32
			main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				if mainCalls.Add(1) == 1 {
					return orchestrationV02Response(orchestrationV02Call("seed", "seed_context", map[string]any{})), nil
				}
				if req.ContextViewID == "" {
					return ModelResponse{}, fmt.Errorf("main did not receive compacted view")
				}
				for _, m := range req.Messages {
					if strings.Contains(m.Text, secret) {
						t.Error("canonical evidence was not hidden by the view")
					}
				}
				b, _ := json.Marshal(map[string]any{"view_id": req.ContextViewID})
				return ModelResponse{Complete: true, Text: "answer awaiting independent evidence", JSON: b}, nil
			})
			super := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				reviews.Add(1)
				if req.Purpose != "supervisor" || req.Model != "independent" || len(req.Messages) != 1 {
					return ModelResponse{}, fmt.Errorf("not an isolated independent supervisor request")
				}
				found := false
				for _, schema := range req.Tools {
					if schema.Name == "read_context" {
						found = schema.Version == "1" && json.Valid(schema.Schema)
					}
				}
				if !found {
					return ModelResponse{}, fmt.Errorf("supervisor cannot discover read_context schema")
				}
				var evidence EvidenceBundle
				if err := json.Unmarshal([]byte(req.Messages[0].Text), &evidence); err != nil {
					return ModelResponse{}, err
				}
				var locator struct {
					ViewID string `json:"view_id"`
				}
				if err := json.Unmarshal(evidence.FinalJSON, &locator); err != nil || locator.ViewID == "" {
					return ModelResponse{}, fmt.Errorf("missing explicitly supplied view locator: %v", err)
				}
				for _, op := range evidence.Checks {
					if op.Purpose != "verification" || op.State != Succeeded || !op.Observed || op.Effect != ReadOnly || op.Kind != RuntimeControl || op.Result.Unknown || op.Result.Error != nil {
						return ModelResponse{}, fmt.Errorf("unsettled verification evidence: %+v", op)
					}
				}
				switch len(evidence.Checks) {
				case 0:
					return orchestrationV02Response(orchestrationV02Call("verify-index", "read_context", map[string]any{"action": "index", "view_id": locator.ViewID})), nil
				case 1:
					var page contextReadIndex
					if err := json.Unmarshal(evidence.Checks[0].Result.JSON, &page); err != nil {
						return ModelResponse{}, err
					}
					if page.ViewID != locator.ViewID || page.Revision == 0 || page.SourceDigest == "" {
						return ModelResponse{}, fmt.Errorf("index lost current view provenance")
					}
					for _, item := range page.Items {
						if item.Role == "tool" {
							return orchestrationV02Response(orchestrationV02Call("verify-read", "read_context", map[string]any{"action": "read", "view_id": page.ViewID, "revision": page.Revision, "message_id": item.MessageID})), nil
						}
					}
					return ModelResponse{}, fmt.Errorf("index omitted canonical tool message")
				case 2:
					var body contextReadRange
					if err := json.Unmarshal(evidence.Checks[1].Result.JSON, &body); err != nil {
						return ModelResponse{}, err
					}
					var original Message
					if err := json.Unmarshal([]byte(body.Data), &original); err != nil || original.Text != secret || original.Role != "tool" || original.ToolCallID != "seed" || !body.EOF || body.Encoding != "utf8" || body.SHA256 != gatewayDigest([]byte(body.Data)) {
						return ModelResponse{}, fmt.Errorf("canonical Message did not reach verification result: %+v, %v", body, err)
					}
					return ModelResponse{Complete: true, JSON: json.RawMessage(`{"kind":"pass","reason":"checked recovered canonical evidence"}`)}, nil
				default:
					return ModelResponse{}, fmt.Errorf("unexpected verification checks: %d", len(evidence.Checks))
				}
			})
			tool := ToolFunc{Spec: ToolDefinition{Name: "seed_context", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, ToolExecution) (ToolResult, error) { return ToolResult{Text: secret}, nil }}
			cfg := EngineConfig{
				Models: map[string]Model{"main": main, "independent": super}, Tools: []Tool{tool},
				EngineConfigV02: EngineConfigV02{
					ModelCapabilities: map[string]ModelCapabilities{"main": contextTestCaps(), "independent": contextTestCaps()},
					ContextManager:    contextReadV06Manager{},
				},
				Authorizer: AuthorizerFunc(func(_ context.Context, req AuthorizationRequest) (AuthorizationDecision, error) {
					decision := Allow
					if req.Tool.Name == "read_context" {
						if req.Effect != ReadOnly || req.Kind != RuntimeControl || req.Scope != testScope {
							t.Error("supervisor read lost authorization metadata", req)
						}
						var args struct {
							Action string `json:"action"`
						}
						_ = json.Unmarshal(req.Arguments, &args)
						if args.Action == "index" {
							authorizedIndex.Add(1)
						} else {
							authorizedRead.Add(1)
						}
						if mode == "approve" {
							decision = RequireApproval
						}
						if mode == "deny-read" && args.Action == "read" {
							decision = Deny
						}
					}
					return AuthorizationDecision{Decision: decision, PolicyRevision: "supervision-v06"}, nil
				}),
				Faults: func(point FaultPoint, op Operation) error {
					if op.Tool.Name != "read_context" {
						return nil
					}
					if point == AfterPrepared || point == AfterToolReturn {
						deniedAtPrepare := mode == "deny-read" && point == AfterPrepared && op.CallID == "verify-read" && op.State == Denied
						if (op.State != Prepared && !deniedAtPrepare) || op.Purpose != "verification" || op.Effect != ReadOnly || op.Kind != RuntimeControl {
							t.Error("runtime verification did not execute from Prepared", point, op)
						}
						if point == AfterPrepared {
							prepared.Add(1)
						} else {
							returned.Add(1)
						}
					}
					return nil
				},
			}
			e, session := newTestEngine(t, cfg, AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: contextTestPolicy()}, Supervision: FinalSupervision, SupervisorModel: "independent", Tools: []ToolRef{{"seed_context", "1"}}})
			h := start(t, session, Input{Goal: "independently recover hidden evidence", Budget: Budget{ModelRequests: 8, ToolOperations: 8}})
			boundary := await(t, h)
			if mode == "approve" {
				for i := 0; i < 2; i++ {
					if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonApproval {
						t.Fatalf("missing check approval %d: %s/%s", i, boundary.Run.State, boundary.Run.Reason)
					}
					st, err := e.cfg.Store.Load(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					op := st.Operations[boundary.Run.Pending.OperationID]
					if op.State != Prepared || op.Purpose != "verification" || len(op.Result.JSON) != 0 || returned.Load() != int32(i) {
						t.Fatal("check executed before bound approval", op)
					}
					h, err = e.Signal(context.Background(), h.RunID(), Signal{ID: fmt.Sprintf("approve-supervision-%d", i), RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint, Scope: testScope, Kind: SignalApprove})
					if err != nil {
						t.Fatal(err)
					}
					boundary = await(t, h)
				}
			}
			if mode == "deny-read" {
				if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonSupervisor || boundary.Run.Result.Verification == "verified" || reviews.Load() != 2 || returned.Load() != 1 {
					t.Fatal("supervisor bypassed denied read", boundary.Run, reviews.Load(), returned.Load())
				}
			} else if boundary.Run.State != Completed || boundary.Run.Result.Verification != "verified" || reviews.Load() != 3 || returned.Load() != 2 || boundary.Run.Counters.ModelRequests != 5 || boundary.Run.Counters.ToolOperations != 3 {
				t.Fatal("verification checks did not continue to completion", boundary.Run, reviews.Load(), returned.Load())
			}
			if prepared.Load() != 2 || authorizedIndex.Load() < 2 || authorizedRead.Load() < 1 || mainCalls.Load() != 2 {
				t.Fatal("gateway or prepared lifecycle bypassed", prepared.Load(), authorizedIndex.Load(), authorizedRead.Load(), mainCalls.Load())
			}
			ops, err := e.Operations(context.Background(), h.RunID(), testScope)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range ops {
				if op.Tool.Name != "read_context" {
					continue
				}
				if op.Purpose != "verification" || op.GrantID != boundary.Run.GrantID || op.Scope != boundary.Run.Scope || op.Authorization.PolicyRevision != "supervision-v06" || op.Result.Unknown {
					t.Fatal("verification changed authority or lost authorization", op)
				}
				if mode != "deny-read" && (op.State != Succeeded || !op.Observed) {
					t.Fatal("unsettled verification operation", op)
				}
				if mode == "approve" && (op.Approval == nil || op.Approval.OperationID != op.ID || op.Approval.Digest != op.Digest) {
					t.Fatal("approval not bound to individual check", op)
				}
			}
			for _, m := range boundary.Run.Messages {
				if m.ToolCallID == "verify-index" || m.ToolCallID == "verify-read" {
					t.Fatal("verification evidence leaked into main history", m)
				}
			}
		})
	}
}
