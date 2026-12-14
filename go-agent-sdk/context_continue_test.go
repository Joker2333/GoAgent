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

// A host that inspected a context suspension and explicitly continues asserts
// the cause is repaired. The resume must actually retry context repair: the
// failure cooldown is lifted for it, so a transient compressor outage costs
// one more summary request instead of a suspension no signal can clear.
func TestContinueOnContextSuspensionRetriesCompaction(t *testing.T) {
	for _, repaired := range []bool{true, false} {
		name := "cause_repaired_run_completes"
		if !repaired {
			name = "cause_persists_run_resuspends_after_a_real_retry"
		}
		t.Run(name, func(t *testing.T) {
			var broken atomic.Bool
			broken.Store(true)
			var compactCalls atomic.Int32
			main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				return ModelResponse{Text: "done", Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
			})
			compact := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				compactCalls.Add(1)
				response := ModelResponse{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"Historical evidence was read; answer the current question using the immutable goal","references":[{"message_id":"history-user"}]}`), Usage: Usage{InputTokens: 20, OutputTokens: 7}}
				if broken.Load() {
					response.JSON = json.RawMessage(`{"schema_version":1,"summary":""}`)
				}
				return response, nil
			})
			p := contextTestPolicy()
			p.CompressorModel = "summary"
			mainCaps := contextTestCaps()
			mainCaps.ContextWindowTokens = 8000
			mainCaps.MaxOutputTokens = 512
			compactCaps := contextTestCaps()
			compactCaps.ContextWindowTokens = 100000
			e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": main, "summary": compact},
				EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": mainCaps, "summary": compactCaps}}},
				AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: p}})
			original := []Message{{ID: "history-user", Role: "user", Text: strings.Repeat("historical evidence fact ", 1600)}, {ID: "history-assistant", Role: "assistant", Text: "Evidence collection finished; no external action was approved."}}
			if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
				session := st.Sessions[s.ID()]
				session.Messages = clone(original)
				st.Sessions[session.ID] = session
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h := start(t, s, Input{Goal: "Answer the current bounded question without changing the goal", Budget: Budget{ModelRequests: 6, Tokens: 100000}})
			b := await(t, h)
			if b.Run.State != Suspended || b.Run.Reason != ReasonContext || b.Run.CompactionFailures != 1 || compactCalls.Load() != 1 {
				t.Fatalf("fixture must suspend on a failed summary: state=%s reason=%s failures=%d compact calls=%d", b.Run.State, b.Run.Reason, b.Run.CompactionFailures, compactCalls.Load())
			}
			broken.Store(!repaired)
			h2, err := h.Continue(context.Background(), testScope, b, "host-continue-1")
			if err != nil {
				t.Fatal(err)
			}
			end := await(t, h2)
			if compactCalls.Load() != 2 {
				t.Fatalf("continue did not retry context repair: compact calls=%d", compactCalls.Load())
			}
			if repaired {
				if end.Run.State != Completed || end.Run.Result.Text != "done" || end.Run.CompactionFailures != 0 || end.Run.ContextViewID == "" {
					t.Fatalf("repaired cause did not complete after continue: state=%s reason=%s failures=%d view=%q", end.Run.State, end.Run.Reason, end.Run.CompactionFailures, end.Run.ContextViewID)
				}
				return
			}
			if end.Run.State != Suspended || end.Run.Reason != ReasonContext || end.Run.CompactionFailures != 1 || end.Run.ContextViewID != "" {
				t.Fatalf("persistent cause must resuspend after the paid retry: state=%s reason=%s failures=%d", end.Run.State, end.Run.Reason, end.Run.CompactionFailures)
			}
		})
	}
	_ = time.Second
}

// A host compressor may ask for more output room than the policy's summary
// bound; the kernel keeps it (capped at the compressor model's declaration)
// instead of resetting it to the bound. A summary asked for exactly the bound
// came back cut off, and the run had nothing left but to suspend.
func TestCompactionKeepsTheHostCompressorsOutputRoom(t *testing.T) {
	var sent int
	roomy := roomyCompressor{room: 16384}
	main := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if r.Purpose == "compact" {
			sent = r.MaxOutputTokens
		}
		return ModelResponse{Text: "done", Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	compact := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		sent = r.MaxOutputTokens
		return ModelResponse{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"Historical evidence was read; answer the current question using the immutable goal","references":[{"message_id":"history-user"}]}`), Usage: Usage{InputTokens: 20, OutputTokens: 7}}, nil
	})
	for _, declared := range []int{32768, 8192} {
		sent = 0
		p := contextTestPolicy()
		p.CompressorModel = "summary"
		mainCaps := contextTestCaps()
		mainCaps.ContextWindowTokens = 8000
		mainCaps.MaxOutputTokens = 512
		compactCaps := contextTestCaps()
		compactCaps.ContextWindowTokens = 100000
		compactCaps.MaxOutputTokens = declared
		e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": main, "summary": compact},
			EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": mainCaps, "summary": compactCaps}, Compressor: roomy}},
			AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: p}})
		original := []Message{{ID: "history-user", Role: "user", Text: strings.Repeat("historical evidence fact ", 1600)}, {ID: "history-assistant", Role: "assistant", Text: "Evidence collection finished; no external action was approved."}}
		if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
			session := st.Sessions[s.ID()]
			session.Messages = clone(original)
			st.Sessions[session.ID] = session
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h := start(t, s, Input{Goal: "Answer the current bounded question without changing the goal", Budget: Budget{ModelRequests: 6, Tokens: 100000}})
		b := await(t, h)
		want := 16384
		if declared < want {
			want = declared
		}
		if sent != want || b.Run.State != Completed {
			t.Fatalf("declared=%d: compaction request room=%d want %d, state=%s reason=%s", declared, sent, want, b.Run.State, b.Run.Reason)
		}
	}
}

// roomyCompressor is a host compressor that asks for more output room than
// the policy's summary bound, the way Cairn's does for reasoning models.
type roomyCompressor struct{ room int }

func (c roomyCompressor) BuildRequest(in CompactionInput) (ModelRequest, error) {
	req, err := (DefaultCompressor{}).BuildRequest(in)
	req.MaxOutputTokens = c.room
	return req, err
}

func (c roomyCompressor) ParseResponse(r ModelResponse) (ContextSummary, error) {
	return (DefaultCompressor{}).ParseResponse(r)
}

// Planning sizes a compaction batch against the output room the launch
// admits with. Sized against the policy's smaller bound, a batch that fit
// planning was rejected at launch ("exceeds compressor capacity") and every
// later plan selected the same batch — a long run had nothing left to retry.
func TestCompactionPlanningUsesTheRoomTheLaunchAdmits(t *testing.T) {
	main := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Text: "done", Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	compact := ModelFunc(func(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"Earlier exchanges were read in full; the goal is unchanged.","references":[]}`), Usage: Usage{InputTokens: 20, OutputTokens: 7}}, nil
	})
	p := contextTestPolicy()
	p.CompressorModel = "summary"
	p.MaxSummaryTokens = 1024
	p.HeadroomTokens = 1024
	// Each exchange below is about 8k estimated tokens. Against the host's
	// 16384-token room the 46000-token compressor window admits three
	// exchanges (~25k), not the four of a batch (~33k); against the policy's
	// 1024 bound it would admit the whole batch.
	mainCaps := contextTestCaps()
	mainCaps.ContextWindowTokens = 45000
	mainCaps.MaxOutputTokens = 512
	compactCaps := contextTestCaps()
	compactCaps.ContextWindowTokens = 46000
	compactCaps.MaxOutputTokens = 16384
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": main, "summary": compact},
		EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": mainCaps, "summary": compactCaps}, Compressor: roomyCompressor{room: 16384}}},
		AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Context: p}})
	var original []Message
	// Seven past exchanges plus the current goal.
	for i := 0; i < 7; i++ {
		original = append(original,
			Message{ID: MessageID(fmt.Sprintf("history-user-%d", i)), Role: "user", Text: strings.Repeat(fmt.Sprintf("evidence%d ", i), 2400)},
			Message{ID: MessageID(fmt.Sprintf("history-assistant-%d", i)), Role: "assistant", Text: "Noted."})
	}
	if err := e.cfg.Store.Update(context.Background(), func(st *State) error {
		session := st.Sessions[s.ID()]
		session.Messages = clone(original)
		st.Sessions[session.ID] = session
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{Goal: "Answer using the summarized history", Budget: Budget{ModelRequests: 12, Tokens: 400000}})
	b := await(t, h)
	if b.Run.State != Completed {
		pend := ""
		if b.Run.Pending != nil {
			pend = b.Run.Pending.Prompt
		}
		t.Fatalf("state=%s reason=%s pending=%q error=%v", b.Run.State, b.Run.Reason, pend, b.Run.Result.Error)
	}
}
