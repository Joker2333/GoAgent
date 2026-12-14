package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func kernelFixture(t *testing.T) (State, Run) {
	t.Helper()
	b, err := normalizeBudget(Budget{})
	if err != nil {
		t.Fatal(err)
	}
	r := Run{ID: "unit", SessionID: "session", Scope: testScope, State: Running, SegmentID: "segment", Budget: b, RunV02: RunV02{ExecutionEpoch: 1}, Goal: "immutable goal", ChecklistVersion: 1}
	st := NewState()
	st.Runs[r.ID] = r
	st.Sessions[r.SessionID] = SessionRecord{}
	return st, r
}
func kernelController(t *testing.T) (*controller, *MemoryStore) {
	st, r := kernelFixture(t)
	store := NewMemoryStore()
	store.state = st
	e := &Engine{cfg: EngineConfig{Store: store, Clock: realClock{}, IDs: randomIDs{}, MaxInlineBytes: 8192}, schedulerWake: make(chan struct{}, 1)}
	if err := normalizeEngineV02(&e.cfg); err != nil {
		t.Fatal(err)
	}
	return newController(e, context.Background(), r), store
}

func TestUnitKernelStepPriorityAndPurity(t *testing.T) {
	st, r := kernelFixture(t)
	op := Operation{ID: "op", RunID: r.ID, Scope: r.Scope, State: Unknown}
	st.Operations[op.ID] = op
	r.Operations = []OperationID{op.ID}
	r.Queue = []ToolCall{{ID: "call", Name: "tool", Arguments: json.RawMessage(`{}`)}}
	r.FinalPending = true
	st.StopIntents[r.ID] = "pause"
	for _, tc := range []struct {
		name   string
		want   unitStepKind
		mutate func()
	}{
		{"stop", stepStop, func() {}},
		{"unknown", stepLookup, func() { delete(st.StopIntents, r.ID) }},
		{"approval", stepApprove, func() { op.State = Prepared; op.Authorization.Decision = RequireApproval; st.Operations[op.ID] = op }},
		{"observe", stepObserve, func() { op.State = Succeeded; st.Operations[op.ID] = op }},
		{"verify", stepVerify, func() { op.Observed = true; st.Operations[op.ID] = op }},
		{"prepare", stepPrepare, func() { r.FinalPending = false }},
		{"model", stepModel, func() { r.Queue = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.mutate()
			st.Runs[r.ID] = r
			before := cloneState(st)
			beforeRun := cloneRun(r)
			plan, err := planUnitStep(st, r, time.Now())
			if err != nil || plan.kind != tc.want {
				t.Fatalf("plan=%+v err=%v want=%v", plan, err, tc.want)
			}
			if !reflect.DeepEqual(st, before) || !reflect.DeepEqual(r, beforeRun) {
				t.Fatal("planning mutated ledger")
			}
		})
	}
}
func TestUnitKernelRejectsCorruptLedger(t *testing.T) {
	for _, kind := range []string{"missing", "foreign", "in-flight", "invalid-state", "epoch"} {
		t.Run(kind, func(t *testing.T) {
			st, r := kernelFixture(t)
			r.Operations = []OperationID{"op"}
			op := Operation{ID: "op", RunID: r.ID, Scope: r.Scope, State: Succeeded, Observed: true}
			st.Operations[op.ID] = op
			switch kind {
			case "missing":
				delete(st.Operations, "op")
			case "foreign":
				op.RunID = "another"
				st.Operations[op.ID] = op
			case "in-flight":
				op.State = InFlight
				st.Operations[op.ID] = op
			case "invalid-state":
				op.State = "bad"
				st.Operations[op.ID] = op
			case "epoch":
				r.ExecutionEpoch++
			}
			if _, err := planUnitStep(st, r, time.Now()); err == nil {
				t.Fatal("corrupt ledger planned as executable")
			}
		})
	}
}

type unitReadFaultStore struct {
	Store
	fail atomic.Bool
}

func (s *unitReadFaultStore) Load(ctx context.Context) (State, error) {
	if s.fail.Load() {
		return State{}, errors.New("injected ledger read failure")
	}
	return s.Store.Load(ctx)
}
func TestUnitKernelReadFailurePreventsDispatch(t *testing.T) {
	c, store := kernelController(t)
	faulty := &unitReadFaultStore{Store: store}
	faulty.fail.Store(true)
	c.engine.cfg.Store = faulty
	var calls atomic.Int32
	if err := c.next(); err == nil {
		t.Fatal("failed read treated as safe step")
	}
	if err := c.spawn("tool", time.Second, func(context.Context) ioResult { calls.Add(1); return ioResult{} }); err == nil {
		t.Fatal("failed budget read allowed I/O")
	}
	if c.inflight || calls.Load() != 0 {
		t.Fatal("dispatched after unreadable ledger")
	}
}
func TestUnitKernelIOFenceAndSingleFlight(t *testing.T) {
	c, _ := kernelController(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	if err := c.spawn("verify", time.Second, func(context.Context) ioResult { close(entered); <-release; return ioResult{} }); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := c.spawn("verify", time.Second, func(context.Context) ioResult { return ioResult{} }); err == nil {
		t.Fatal("concurrent step admitted")
	}
	close(release)
	out := <-c.results
	c.ioCancel()
	c.inflight = false
	stale := out
	stale.owner.epoch++
	if err := c.observe(stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale epoch accepted: %v", err)
	}
	// A legitimate outcome retires its identity even if observation suspends.
	out.err = errors.New("review unavailable")
	if err := c.observe(out); err != nil {
		t.Fatal(err)
	}
	if err := c.observe(out); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate completion accepted: %v", err)
	}
}
func TestUnitKernelCompletionGate(t *testing.T) {
	for _, kind := range []string{"unknown", "unobserved", "prepared", "queue", "verification", "request"} {
		t.Run(kind, func(t *testing.T) {
			c, store := kernelController(t)
			store.mu.Lock()
			r := store.state.Runs[c.run.ID]
			switch kind {
			case "unknown", "unobserved", "prepared":
				op := Operation{ID: "op", RunID: r.ID, Scope: r.Scope, State: Succeeded}
				if kind == "unknown" {
					op.State = Unknown
				}
				if kind == "prepared" {
					op.State = Prepared
				}
				r.Operations = []OperationID{op.ID}
				store.state.Operations[op.ID] = op
			case "queue":
				r.Queue = []ToolCall{{ID: "call", Name: "tool", Arguments: json.RawMessage(`{}`)}}
			case "verification":
				r.FinalPending = true
			case "request":
				r.RequestIDs = []RequestID{"request"}
				store.state.Requests["request"] = RequestRecord{Status: "in_flight", Request: ModelRequest{ID: "request", RunID: r.ID}}
			}
			store.state.Runs[r.ID] = r
			c.run = cloneRun(r)
			before := cloneState(store.state)
			store.mu.Unlock()
			if err := c.finish(Completed, "", Result{Text: "premature", Completeness: "complete"}); err == nil {
				t.Fatal("premature completion accepted")
			}
			after, _ := store.Load(context.Background())
			if !reflect.DeepEqual(before, after) {
				t.Fatal("failed finish mutated state")
			}
		})
	}
}
func TestUnitKernelFrozenRequestAndPluginIsolation(t *testing.T) {
	m := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if req.Snapshot == nil || req.Snapshot.Goal != "frozen goal" || req.Snapshot.ExecutionEpoch == 0 {
			t.Error("request lacks frozen step identity")
		}
		req.Snapshot.Goal = "tampered"
		req.Snapshot.Checklist = append(req.Snapshot.Checklist, "tampered")
		if len(req.Messages) > 0 {
			req.Messages[0].Text = "tampered"
		}
		return ModelResponse{Text: "answer", Complete: true}, nil
	})
	e, s := newTestEngine(t, EngineConfig{Models: map[string]Model{"main": m}}, AgentDefinition{Acceptance: []string{"one"}})
	b := await(t, start(t, s, Input{Goal: "frozen goal"}))
	if b.Run.State != Completed || b.Run.Goal != "frozen goal" {
		t.Fatalf("plugin mutated run: %+v", b.Run)
	}
	st, _ := e.cfg.Store.Load(context.Background())
	q := st.Requests[b.Run.RequestIDs[0]]
	if q.Request.Snapshot.Goal != "frozen goal" || len(q.Request.Snapshot.Checklist) != 1 || q.SnapshotDigest != digest(q.Request) {
		t.Fatal("plugin mutated persisted request")
	}
}
func TestUnitKernelRequestLease(t *testing.T) {
	_, r := kernelFixture(t)
	r.RequestIDs = []RequestID{"q"}
	q := RequestRecord{Status: "in_flight", Request: ModelRequest{ID: "q", RunID: r.ID, SegmentID: r.SegmentID, Snapshot: &StepSnapshot{ExecutionEpoch: r.ExecutionEpoch, Goal: r.Goal, ChecklistVersion: r.ChecklistVersion, GrantDigest: digest(r.Grant)}}}
	q.SnapshotDigest = digest(q.Request)
	if !ownsRequest(q, r, r.SegmentID, r.ExecutionEpoch) {
		t.Fatal("valid lease rejected")
	}
	q.Request.Snapshot.ExecutionEpoch++
	q.SnapshotDigest = digest(q.Request)
	if ownsRequest(q, r, r.SegmentID, r.ExecutionEpoch) {
		t.Fatal("old actor result accepted")
	}
}

func FuzzUnitDecisionContract(f *testing.F) {
	for _, s := range []string{`{}`, `null`, `{"x":1}`, `{"broken"`, ``} {
		f.Add(s, "", false)
	}
	f.Fuzz(func(t *testing.T, payload, final string, withCall bool) {
		d := Decision{Final: final}
		if payload != "" {
			d.JSON = json.RawMessage(payload)
		}
		if withCall {
			d.Calls = []ToolCall{{ID: "c", Name: "tool", Arguments: json.RawMessage(payload)}}
		}
		if err := validateDecision(d); err == nil {
			if len(d.JSON) > 0 && !json.Valid(d.JSON) {
				t.Fatal("invalid final accepted")
			}
			if withCall && !json.Valid(d.Calls[0].Arguments) {
				t.Fatal("invalid call accepted")
			}
		}
	})
}

func TestUnitKernelFrozenRequestCapacityGate(t *testing.T) {
	for _, purpose := range []string{"main", "compact"} {
		t.Run(purpose, func(t *testing.T) {
			c, store := kernelController(t)
			c.run.Definition.Model = "main"
			c.run.Definition.Context.Enabled = true
			c.engine.cfg.ModelCapabilities = map[string]ModelCapabilities{"main": {ContextWindowTokens: 4096, MaxOutputTokens: 512, ProtocolFingerprint: "test-v1"}}
			c.engine.cfg.TokenEstimator = TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
				if r.Snapshot != nil {
					return 3000, nil
				}
				return 1, nil
			})
			store.mu.Lock()
			store.state.Runs[c.run.ID] = cloneRun(c.run)
			store.mu.Unlock()
			if err := c.launchModelRequest(ModelRequest{Model: "main", Purpose: purpose, MaxOutputTokens: 512}); err != nil {
				t.Fatal(err)
			}
			st, _ := store.Load(context.Background())
			r := st.Runs[c.run.ID]
			if r.State != Suspended || r.Reason != ReasonContext || len(st.Requests) > 0 || r.Counters.ModelRequests != 0 || c.inflight {
				t.Fatalf("over-window frozen request admitted: %+v", r)
			}
		})
	}
}
func TestUnitKernelExplicitStructuredResults(t *testing.T) {
	for _, payload := range []string{"null", "  null \n", "{}", "[]", "false", "0"} {
		err := validateDecision(Decision{JSON: json.RawMessage(payload)})
		wantErr := payload == "null" || payload == "  null \n"
		if (err != nil) != wantErr {
			t.Fatalf("payload=%q err=%v", payload, err)
		}
	}
}
