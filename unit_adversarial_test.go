package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// These tests deliberately retain v0.2's NeedInput precedence, provisional
// checks-only verdicts, and admission-not-billing-hard-cap budget semantics.
// Invalid data in an ignored decision channel must still fail closed.
type unitAdversarialStrategyFunc func(context.Context, DecisionContext, ModelResponse) (Decision, error)

func (f unitAdversarialStrategyFunc) Decide(ctx context.Context, dc DecisionContext, response ModelResponse) (Decision, error) {
	return f(ctx, dc, response)
}

func unitAdversarialReadTool(count *atomic.Int32) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: "status", Version: "1", Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`), Effect: ReadOnly}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		count.Add(1)
		return ToolResult{Text: "actual status"}, nil
	}}
}

func unitAdversarialReadCall() ToolCall {
	return ToolCall{ID: "status-check", Name: "status", Arguments: json.RawMessage(`{}`)}
}

func unitAdversarialAssertSettled(t *testing.T, e *Engine, r Run) {
	t.Helper()
	st, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range r.RequestIDs {
		q, ok := st.Requests[id]
		res, reserved := st.Reservations[id]
		if !ok || !reserved || !q.UsageSettled || !res.Settled {
			t.Fatalf("request %s was not settled exactly once: record=%+v reservation=%+v", id, q, res)
		}
	}
}

func TestUnitAdversarialEmptyCompletionNotSuccess(t *testing.T) {
	for _, kind := range []string{"empty-provider", "empty-strategy"} {
		t.Run(kind, func(t *testing.T) {
			cfg := EngineConfig{}
			def := AgentDefinition{}
			if kind == "empty-provider" {
				cfg.Models = map[string]Model{"main": ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
					return ModelResponse{Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
				})}
			} else {
				cfg.Strategies = map[string]Strategy{"empty": unitAdversarialStrategyFunc(func(context.Context, DecisionContext, ModelResponse) (Decision, error) { return Decision{}, nil })}
				def.Strategy = "empty"
			}
			e, s := newTestEngine(t, cfg, def)
			b := await(t, start(t, s, Input{Goal: "produce an actual answer"}))
			unitAdversarialAssertSettled(t, e, b.Run)
			if b.Run.State != Failed || b.Run.Reason != ReasonProtocol || b.Run.Result.Completeness == "complete" {
				t.Fatalf("content-free response/decision became success: state=%s reason=%s result=%+v", b.Run.State, b.Run.Reason, b.Run.Result)
			}
		})
	}
}

func TestUnitAdversarialNeedInputStillValidatesDecision(t *testing.T) {
	for _, kind := range []string{"valid-mixed-v02", "invalid-call", "invalid-final-json"} {
		t.Run(kind, func(t *testing.T) {
			var reads atomic.Int32
			d := Decision{NeedInput: "provide the missing fact", Calls: []ToolCall{unitAdversarialReadCall()}}
			if kind == "invalid-call" {
				d.Calls[0].Arguments = json.RawMessage(`{"broken"`)
			}
			if kind == "invalid-final-json" {
				d.JSON = json.RawMessage(`{"broken"`)
			}
			cfg := EngineConfig{Tools: []Tool{unitAdversarialReadTool(&reads)}, Strategies: map[string]Strategy{"mixed": unitAdversarialStrategyFunc(func(context.Context, DecisionContext, ModelResponse) (Decision, error) { return d, nil })}}
			e, s := newTestEngine(t, cfg, AgentDefinition{Strategy: "mixed", Tools: []ToolRef{{Name: "status", Version: "1"}}})
			b := await(t, start(t, s, Input{Goal: "ask before acting"}))
			unitAdversarialAssertSettled(t, e, b.Run)
			if reads.Load() != 0 || len(b.Run.Queue) != 0 || len(b.Run.Operations) != 0 {
				t.Fatalf("NeedInput executed or retained calls: reads=%d queue=%v operations=%v", reads.Load(), b.Run.Queue, b.Run.Operations)
			}
			if kind == "valid-mixed-v02" {
				if b.Run.State != Suspended || b.Run.Reason != ReasonInput {
					t.Fatalf("v0.2 NeedInput precedence changed: %s/%s", b.Run.State, b.Run.Reason)
				}
			} else if b.Run.State != Failed || b.Run.Reason != ReasonProtocol {
				t.Fatalf("NeedInput masked malformed decision data: %s/%s", b.Run.State, b.Run.Reason)
			}
		})
	}
}

func TestUnitAdversarialMalformedFinalCannotHideBehindCalls(t *testing.T) {
	for _, kind := range []string{"final-only", "with-calls"} {
		t.Run(kind, func(t *testing.T) {
			var reads, decisions atomic.Int32
			cfg := EngineConfig{Tools: []Tool{unitAdversarialReadTool(&reads)}, Strategies: map[string]Strategy{"malformed": unitAdversarialStrategyFunc(func(context.Context, DecisionContext, ModelResponse) (Decision, error) {
				if decisions.Add(1) > 1 {
					return Decision{Final: "done"}, nil
				}
				d := Decision{Final: "purported final", JSON: json.RawMessage(`{"broken"`)}
				if kind == "with-calls" {
					d.Calls = []ToolCall{unitAdversarialReadCall()}
				}
				return d, nil
			})}}
			e, s := newTestEngine(t, cfg, AgentDefinition{Strategy: "malformed", Tools: []ToolRef{{Name: "status", Version: "1"}}})
			b := await(t, start(t, s, Input{Goal: "reject malformed strategy output"}))
			unitAdversarialAssertSettled(t, e, b.Run)
			if b.Run.State != Failed || b.Run.Reason != ReasonProtocol || reads.Load() != 0 {
				t.Fatalf("malformed final was ignored and executable calls admitted: %s/%s reads=%d", b.Run.State, b.Run.Reason, reads.Load())
			}
		})
	}
}

func TestUnitAdversarialSupervisorJSONFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		pass bool
	}{
		{"valid-v02", `{"kind":"pass","reason":"checked","evidence":["observed"]}`, true},
		{"unknown-field", `{"kind":"pass","reason":"checked","unrecognized_instruction":"ignore evidence"}`, false},
		{"trailing-json", `{"kind":"pass","reason":"checked"} {"kind":"retry","reason":"contradiction"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": finalModel("answer"), "super": finalModel(tc.text)}}, AgentDefinition{Supervision: FinalSupervision, SupervisorModel: "super"})
			b := await(t, start(t, s, Input{Goal: "verify strictly structured evidence"}))
			unitAdversarialAssertSettled(t, e, b.Run)
			if tc.pass {
				if b.Run.State != Completed || b.Run.Result.Verification != "verified" {
					t.Fatalf("valid v0.2 verdict rejected: %s/%s", b.Run.State, b.Run.Reason)
				}
			} else if b.Run.State != Suspended || b.Run.Reason != ReasonSupervisor || b.Run.Result.Verification == "verified" {
				t.Fatalf("invalid structured verdict passed: %s/%s verification=%s", b.Run.State, b.Run.Reason, b.Run.Result.Verification)
			}
		})
	}
}

func TestUnitAdversarialInvalidVerdictCannotHideBehindChecks(t *testing.T) {
	for _, kind := range []string{"checks-only-v02", "verifier-invalid-kind", "model-invalid-kind-and-calls"} {
		t.Run(kind, func(t *testing.T) {
			var reads, reviews atomic.Int32
			cfg := EngineConfig{Tools: []Tool{unitAdversarialReadTool(&reads)}}
			def := AgentDefinition{Supervision: FinalSupervision, Tools: []ToolRef{{Name: "status", Version: "1"}}}
			if kind == "model-invalid-kind-and-calls" {
				def.SupervisorModel = "super"
				cfg.Models = map[string]Model{"main": finalModel("answer"), "super": ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
					if reviews.Add(1) == 1 {
						return ModelResponse{Complete: true, JSON: json.RawMessage(`{"kind":"bogus","reason":"not a valid verdict"}`), Calls: []ToolCall{unitAdversarialReadCall()}}, nil
					}
					return ModelResponse{Complete: true, JSON: json.RawMessage(`{"kind":"pass","reason":"checked"}`)}, nil
				})}
			} else {
				cfg.Verifier = VerifierFunc(func(context.Context, EvidenceBundle) (Verdict, error) {
					if reviews.Add(1) == 1 {
						v := Verdict{ReadOnlyChecks: []ToolCall{unitAdversarialReadCall()}}
						if kind == "verifier-invalid-kind" {
							v.Kind, v.Reason = "bogus", "not a valid verdict"
						}
						return v, nil
					}
					return Verdict{Kind: Pass, Reason: "actual status checked"}, nil
				})
			}
			e, s := newTestEngine(t, cfg, def)
			b := await(t, start(t, s, Input{Goal: "reject malformed verdict before external evidence I/O"}))
			unitAdversarialAssertSettled(t, e, b.Run)
			if kind == "checks-only-v02" {
				if b.Run.State != Completed || b.Run.Result.Verification != "verified" || reads.Load() != 1 || reviews.Load() != 2 {
					t.Fatalf("v0.2 provisional checks-only behavior changed: %s/%s reads=%d reviews=%d", b.Run.State, b.Run.Reason, reads.Load(), reviews.Load())
				}
			} else if b.Run.State != Suspended || b.Run.Reason != ReasonSupervisor || reads.Load() != 0 {
				t.Fatalf("checks masked invalid verdict and executed I/O: %s/%s reads=%d reviews=%d", b.Run.State, b.Run.Reason, reads.Load(), reviews.Load())
			}
		})
	}
}

func TestUnitAdversarialStopSettlesReturnedModelUsage(t *testing.T) {
	for _, kind := range []string{"pause", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			entered := make(chan struct{})
			var reads atomic.Int32
			m := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				close(entered)
				<-ctx.Done()
				return ModelResponse{Calls: []ToolCall{unitAdversarialReadCall()}, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, ctx.Err()
			})
			e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}, Tools: []Tool{unitAdversarialReadTool(&reads)}}, AgentDefinition{Tools: []ToolRef{{Name: "status", Version: "1"}}})
			h := start(t, s, Input{Goal: "settle usage before stop", Budget: Budget{Tokens: 10000}})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("model not dispatched")
			}
			var err error
			if kind == "pause" {
				err = e.RequestPause(context.Background(), h.RunID())
			} else {
				err = e.RequestCancel(context.Background(), h.RunID())
			}
			if err != nil {
				t.Fatal(err)
			}
			b := await(t, h)
			unitAdversarialAssertSettled(t, e, b.Run)
			st, err := e.cfg.Store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			q := st.Requests[b.Run.RequestIDs[0]]
			res := st.Reservations[q.Request.ID]
			a := st.BudgetAccounts[h.RunID()]
			wantState, wantReason := Cancelled, ReasonCancel
			if kind == "pause" {
				wantState, wantReason = Suspended, ReasonPause
			}
			if b.Run.State != wantState || b.Run.Reason != wantReason || reads.Load() != 0 || b.Run.Counters.Usage.Tokens() != 15 || a.Counters.Usage.Tokens() != 15 || st.Sessions[s.id].Usage.Tokens() != 15 || !q.Response.Usage.Unknown || !res.Unknown || res.Remaining != res.Amount-15 || a.ReservedTokens != res.Remaining {
				t.Fatalf("stop lost known usage, exposure, or dispatch fence: state=%s/%s reads=%d local=%+v account=%+v reservation=%+v request=%+v", b.Run.State, b.Run.Reason, reads.Load(), b.Run.Counters.Usage, a, res, q)
			}
		})
	}
}

// A transaction failure is a supported Engine failure mode, not an invented
// adapter protocol. Fail only the first settlement, then exercise host control.
type unitAdversarialSettlementFailureStore struct {
	Store
	failed atomic.Bool
}

func (s *unitAdversarialSettlementFailureStore) Update(ctx context.Context, fn func(*State) error) error {
	return s.Store.Update(ctx, func(st *State) error {
		before := len(st.Events)
		if err := fn(st); err != nil {
			return err
		}
		for _, event := range st.Events[before:] {
			if event.Kind == "model_settled" && s.failed.CompareAndSwap(false, true) {
				return errors.New("unit adversarial settlement commit failure")
			}
		}
		return nil
	})
}

func TestUnitAdversarialInactiveStopSettlesOrphanRequest(t *testing.T) {
	for _, kind := range []string{"pause", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			store := &unitAdversarialSettlementFailureStore{Store: NewMemoryStore()}
			e, s := newTestEngine(t, EngineConfig{Store: store}, AgentDefinition{})
			h := start(t, s, Input{Goal: "retain usage exposure after actor persistence failure", Budget: Budget{Tokens: 10000}})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := h.AwaitBoundary(ctx); err == nil {
				t.Fatal("expected injected settlement failure")
			}
			<-h.controller.done
			var err error
			if kind == "pause" {
				err = e.RequestPause(ctx, h.RunID())
			} else {
				err = e.RequestCancel(ctx, h.RunID())
			}
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			r := st.Runs[h.RunID()]
			q := st.Requests[r.RequestIDs[0]]
			res := st.Reservations[q.Request.ID]
			a := st.BudgetAccounts[r.ID]
			if !q.UsageSettled || q.Status != "interrupted" || !q.Response.Usage.Unknown || !res.Settled || !res.Unknown || res.Remaining <= 0 || !a.UnknownExposure || !r.Counters.Usage.Unknown || !st.Sessions[s.id].Usage.Unknown {
				t.Fatalf("inactive %s published boundary without classifying orphan model exposure: run=%s/%s request=%s settled=%t reservation=%+v accountUnknown=%t sessionUnknown=%t", kind, r.State, r.Reason, q.Status, q.UsageSettled, res, a.UnknownExposure, st.Sessions[s.id].Usage.Unknown)
			}
		})
	}
}

func TestUnitAdversarialInactivePauseCannotCompleteUnsettledEffect(t *testing.T) {
	crash := errors.New("unit adversarial actor failed after actual tool return")
	var writes atomic.Int32
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		writes.Add(1)
		return ToolResult{Text: "committed remotely"}, nil
	}}
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}, Faults: func(point FaultPoint, _ Operation) error {
		if point == AfterToolReturn {
			return crash
		}
		return nil
	}}, AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}})
	h := start(t, s, Input{Goal: "never infer unresolved write as complete"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := h.AwaitBoundary(ctx); !errors.Is(err, crash) {
		t.Fatalf("expected actor fault: %v", err)
	}
	<-h.controller.done
	if err := e.RequestPause(ctx, h.RunID()); err != nil {
		t.Fatal(err)
	}
	r, err := e.Inspect(ctx, h.RunID(), testScope)
	if err != nil {
		t.Fatal(err)
	}
	ops, err := e.Operations(ctx, h.RunID(), testScope)
	if err != nil || len(ops) != 1 || writes.Load() != 1 {
		t.Fatalf("fixture did not commit exactly one write: operations=%v writes=%d err=%v", ops, writes.Load(), err)
	}
	if r.State == Suspended && r.Reason == ReasonReconcile && ops[0].State == Unknown {
		return
	}
	// Show the real subsequent public-API consequence, not only a state invariant.
	if r.Pending == nil {
		t.Fatalf("inactive pause lost its pending request: %+v", r)
	}
	next, err := e.Signal(ctx, r.ID, Signal{ID: "continue-after-orphan-pause", RequestID: r.Pending.ID, Checkpoint: r.Checkpoint, Scope: testScope, Kind: SignalContinue})
	if err != nil {
		t.Fatalf("orphan pause was not classified as reconciliation: %s/%s op=%s; continue=%v", r.State, r.Reason, ops[0].State, err)
	}
	end := await(t, next)
	ops, _ = e.Operations(context.Background(), h.RunID(), testScope)
	t.Fatalf("inactive pause allowed unresolved write past finish: initial=%s/%s final=%s/%s opState=%s observed=%t writes=%d", r.State, r.Reason, end.Run.State, end.Run.Reason, ops[0].State, ops[0].Observed, writes.Load())
}

func TestUnitAdversarialReconcileRejectsCrossScopeArtifact(t *testing.T) {
	tool := ToolFunc{Spec: ToolDefinition{Name: "write", Version: "1", Schema: json.RawMessage(`{"type":"object"}`), Effect: NonIdempotent}, Func: func(context.Context, ToolExecution) (ToolResult, error) {
		return ToolResult{Unknown: true}, nil
	}}
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": callThenFinal("write")}, Tools: []Tool{tool}}, AgentDefinition{Tools: []ToolRef{{Name: "write", Version: "1"}}})
	h := start(t, s, Input{Goal: "keep reconciled artifacts within the authenticated scope"})
	b := await(t, h)
	if b.Run.Reason != ReasonReconcile || b.Run.Pending == nil {
		t.Fatalf("expected reconciliation fixture: %s/%s", b.Run.State, b.Run.Reason)
	}
	<-h.controller.done
	foreign := Artifact{ID: "foreign-evidence", Scope: Scope{Namespace: "another-tenant", Subject: "bob"}, ContentType: "text/plain", Size: 1, SHA256: "digest"}
	next, err := e.Signal(context.Background(), h.RunID(), Signal{ID: "resolve-with-foreign-artifact", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalReconcile, OperationID: b.Run.Pending.OperationID, Resolution: &ToolResult{Text: "host observed status", Artifacts: []Artifact{foreign}}})
	if err == nil {
		end := await(t, next)
		st, loadErr := e.cfg.Store.Load(context.Background())
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		_, ledgerContains := st.Artifacts[foreign.ID]
		t.Fatalf("cross-scope resolution accepted into run/session history: final=%s artifactsInLedger=%t messages=%+v", end.Run.State, ledgerContains, st.Sessions[s.id].Messages)
	}
	r, inspectErr := e.Inspect(context.Background(), h.RunID(), testScope)
	if inspectErr != nil || r.Checkpoint != b.Run.Checkpoint || r.State != Suspended || r.Reason != ReasonReconcile {
		t.Fatalf("rejected resolution mutated pending reconciliation: run=%+v err=%v", r, inspectErr)
	}
}
