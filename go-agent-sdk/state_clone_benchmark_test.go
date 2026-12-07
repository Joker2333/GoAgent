package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// Keep the pre-change JSON roundtrip in the benchmark binary, rather than
// running a reference repository or comparing dissimilar machines/builds.
var stateCloneBenchmarkSink State
var stateCloneRunBenchmarkSink Run
var stateCloneMessagesBenchmarkSink []Message
var stateCloneRawBenchmarkSink json.RawMessage

func stateCloneBenchmarkFixture(runs, messages int) State {
	s := NewState()
	stamp := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	scope := Scope{Namespace: "bench", Subject: "host"}
	artifact := Artifact{ID: "artifact", Scope: scope, ContentType: "application/json", Size: 256, SHA256: "digest", Durable: true}
	s.Artifacts[artifact.ID] = artifact
	raw := json.RawMessage(`{"value":9007199254740993,"payload":"` + strings.Repeat("x", 256) + `"}`)
	for i := 0; i < runs; i++ {
		id := RunID(fmt.Sprintf("run-%04d", i))
		requestID := RequestID("req-" + string(id))
		opID := OperationID("op-" + string(id))
		grant := CapabilityGrant{ID: "grant-" + string(id), Scope: scope, Tools: []ToolRef{{Name: "lookup", Version: "1"}}, Artifacts: []Artifact{artifact}, Resources: raw}
		definition := AgentDefinition{ID: "agent", Version: "1", Model: "main", Instructions: "instructions", Tools: grant.Tools, Acceptance: []string{"correct", "complete"},
			AgentDefinitionV02: AgentDefinitionV02{ResourceLimits: raw, Delegation: DelegationPolicy{AllowedRoles: []AgentRef{{ID: "worker", Version: "1"}}}}}
		run := Run{ID: id, SessionID: "session-" + string(id), Scope: scope, Definition: definition, Input: raw, State: Running, SegmentID: SegmentID("segment-" + string(id)),
			Operations: []OperationID{opID}, RequestIDs: []RequestID{requestID}, Checklist: []string{"correct", "complete"}, CreatedAt: stamp, UpdatedAt: stamp,
			RunV02:   RunV02{RootRunID: id, GrantID: grant.ID, Grant: grant, Roles: map[string]AgentDefinition{"worker": definition}, PinnedMessageIDs: []MessageID{"first"}},
			Verdicts: []Verdict{{Kind: Retry, Reason: "more evidence", Evidence: []string{"source"}, ReadOnlyChecks: []ToolCall{{ID: "check", Name: "lookup", Arguments: raw}}}},
			Result:   Result{Text: "partial", JSON: raw, Artifacts: []Artifact{artifact}}}
		for j := 0; j < messages; j++ {
			m := Message{ID: MessageID(fmt.Sprintf("m-%04d-%04d", i, j)), Role: "user", Text: strings.Repeat("history ", 32), JSON: raw, Artifacts: []Artifact{artifact}}
			if j%3 == 1 {
				m.Role = "assistant"
				m.ToolCalls = []ToolCall{{ID: fmt.Sprintf("call-%d", j), Name: "lookup", Arguments: raw}}
			}
			if j%3 == 2 {
				m.Role = "tool"
				m.ToolCallID = fmt.Sprintf("call-%d", j-1)
				m.OperationID = opID
			}
			run.Messages = append(run.Messages, m)
			s.Events = append(s.Events, Event{Cursor: Cursor(len(s.Events) + 1), RunID: id, Kind: "message", Time: stamp})
		}
		run.Queue = []ToolCall{{ID: "queued", Name: "lookup", Arguments: raw}}
		run.Pending = &PendingRequest{ID: "pending", Prompt: "continue?", ExpiresAt: stamp}
		s.Runs[id] = run
		s.Sessions[run.SessionID] = SessionRecord{ID: run.SessionID, Scope: scope, Messages: run.Messages}
		s.Boundaries[run.SegmentID] = Boundary{Run: run, SegmentID: run.SegmentID}
		s.Grants[grant.ID] = grant
		s.Operations[opID] = Operation{ID: opID, RunID: id, Scope: scope, Arguments: raw, Attempts: []string{"attempt"}, Approval: &Approval{RequestID: "approval", Scope: scope},
			OperationV02: OperationV02{RootRunID: id, Resources: raw}, Result: ToolResult{Text: "ok", JSON: raw, Artifacts: []Artifact{artifact}, Error: &RuntimeError{Code: "retry", Message: "temporary"}}}
		req := ModelRequest{ID: requestID, RunID: id, Model: "main", Purpose: "main", Messages: run.Messages, Tools: []ToolSchema{{Name: "lookup", Version: "1", Schema: raw}}}
		req.Snapshot = &StepSnapshot{ExecutionEpoch: 1, Checkpoint: 2, Goal: "benchmark", Checklist: []string{"correct", "complete"}, ChecklistVersion: 1, GrantDigest: "grant-digest"}
		s.Requests[requestID] = RequestRecord{Request: req, Status: "complete", Response: ModelResponse{Text: "answer", JSON: raw, Calls: run.Queue, Complete: true}}
		view := ContextView{ID: "view-" + string(id), RunID: id, Scope: scope, SourceMessageIDs: []MessageID{run.Messages[0].ID},
			Summary:    &ContextSummary{SchemaVersion: 1, Summary: "history", Attempted: []string{"lookup"}, References: []ContextReference{{MessageID: run.Messages[0].ID, ArtifactID: artifact.ID}}},
			SummaryRef: &artifact, Replacements: map[MessageID]Message{run.Messages[0].ID: run.Messages[0]}, CreatedAt: stamp}
		s.ContextViews[view.ID] = view
		s.Compactions["compact-"+string(id)] = CompactionRecord{ID: "compact-" + string(id), RunID: id, Status: "committed", Summary: view.Summary,
			Input: CompactionInput{Messages: run.Messages, SourceMessageIDs: view.SourceMessageIDs, Snapshot: ContextSnapshot{RunID: id, Messages: run.Messages, Request: req, View: &view,
				PinnedMessageIDs: run.PinnedMessageIDs, OperationStates: map[OperationID]OperationState{opID: Succeeded}}}, CreatedAt: stamp}
		s.Signals[string(id)] = SignalReceipt{RunID: id, Signal: Signal{ID: "signal", Resolution: &ToolResult{JSON: raw, Artifacts: []Artifact{artifact}}}}
		s.Waits[id] = WaitRecord{RunID: id, Targets: []RunID{id}}
		s.Inboxes[id] = []AgentMessage{{ID: "inbox", Sender: id, Receiver: id, Text: "progress"}}
		s.HostCommands[id] = []HostCommandRecord{{ID: "host", Call: run.Queue[0]}}
		s.Commands[string(id)] = CommandReceipt{Digest: "digest", Result: ToolResult{JSON: raw}}
		s.BudgetAccounts[id] = BudgetAccount{RunID: id, Operations: map[OperationID]bool{opID: false}}
		s.Reservations[requestID] = TokenReservation{RequestID: requestID, RunID: id, Accounts: []RunID{id}, Amount: 1024}
		s.Trees[id] = TreeControl{RootRunID: id, Version: 1}
		s.WakeIntents[id] = WakeIntent{RunID: id, Epoch: 1}
		s.StopIntents[id] = "pause"
		s.AgentLinks[id] = AgentLink{ParentRunID: id, ChildRunID: id}
	}
	s.NextCursor = Cursor(len(s.Events))
	return s
}

func BenchmarkStateClone(b *testing.B) {
	for _, size := range []struct {
		name           string
		runs, messages int
	}{{"Small", 1, 8}, {"Medium", 8, 32}, {"History", 32, 64}} {
		s := stateCloneBenchmarkFixture(size.runs, size.messages)
		encoded, err := json.Marshal(s)
		if err != nil {
			b.Fatal(err)
		}
		for _, method := range []struct {
			name  string
			clone func(State) State
		}{{"JSONRoundTrip", stateCloneJSONBaseline[State]}, {"Directed", clone[State]}} {
			b.Run(size.name+"/"+method.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(encoded)))
				b.ResetTimer()
				b.ReportMetric(float64(len(encoded)), "json_bytes")
				for i := 0; i < b.N; i++ {
					stateCloneBenchmarkSink = method.clone(s)
				}
			})
		}
	}
}

func BenchmarkStateCloneHotValues(b *testing.B) {
	s := stateCloneBenchmarkFixture(1, 32)
	r := s.Runs["run-0000"]
	for _, directed := range []bool{false, true} {
		name := "JSONRoundTrip"
		if directed {
			name = "Directed"
		}
		b.Run("Run/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if directed {
					stateCloneRunBenchmarkSink = clone(r)
				} else {
					stateCloneRunBenchmarkSink = stateCloneJSONBaseline(r)
				}
			}
		})
		b.Run("Messages/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if directed {
					stateCloneMessagesBenchmarkSink = clone(r.Messages)
				} else {
					stateCloneMessagesBenchmarkSink = stateCloneJSONBaseline(r.Messages)
				}
			}
		})
		b.Run("RawJSON/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if directed {
					stateCloneRawBenchmarkSink = clone(r.Input)
				} else {
					stateCloneRawBenchmarkSink = stateCloneJSONBaseline(r.Input)
				}
			}
		})
	}
}

// Match MemoryStore's pre-change mutex, load copy and two transaction copies.
// This baseline is benchmark-only, not a different exported Store implementation.
type stateCloneJSONStore struct {
	mu    sync.Mutex
	state State
}

func (s *stateCloneJSONStore) load() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return stateCloneJSONBaseline(s.state)
}
func (s *stateCloneJSONStore) update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := stateCloneJSONBaseline(s.state)
	if err := fn(&state); err != nil {
		return err
	}
	s.state = stateCloneJSONBaseline(state)
	return nil
}

func BenchmarkStateCloneMemoryStore(b *testing.B) {
	for _, size := range []struct {
		name           string
		runs, messages int
	}{{"Small", 1, 8}, {"History", 32, 64}} {
		s := stateCloneBenchmarkFixture(size.runs, size.messages)
		for _, directed := range []bool{false, true} {
			name := "JSONRoundTrip"
			if directed {
				name = "Directed"
			}
			b.Run(size.name+"/Load/"+name, func(b *testing.B) {
				b.ReportAllocs()
				legacy := &stateCloneJSONStore{state: s}
				store := &MemoryStore{state: s}
				ctx := context.Background()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if directed {
						var err error
						stateCloneBenchmarkSink, err = store.Load(ctx)
						if err != nil {
							b.Fatal(err)
						}
					} else {
						stateCloneBenchmarkSink = legacy.load()
					}
				}
			})
			b.Run(size.name+"/Update/"+name, func(b *testing.B) {
				b.ReportAllocs()
				legacy := &stateCloneJSONStore{state: s}
				store := &MemoryStore{state: s}
				ctx := context.Background()
				fn := func(s *State) error { s.NextCursor++; return nil }
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var err error
					if directed {
						err = store.Update(ctx, fn)
					} else {
						err = legacy.update(fn)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
