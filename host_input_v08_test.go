package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func v08Marshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// v08BlockTool parks one tool call until the test releases it, so the host
// can inject input while the run is autonomously active.
func v08BlockTool(release <-chan struct{}) Tool {
	return ToolFunc{Spec: ToolDefinition{Name: "block", Version: "1", Effect: ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			<-release
			return ToolResult{Text: "released"}, nil
		}}
}

// v08SpawnWaitModel spawns one child, waits for it, then finishes once; on the
// final call it counts host notices it observed in its message history.
func v08SpawnWaitModel(child string, notices *atomic.Int32) Model {
	var stage int
	return ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		stage++
		switch stage {
		case 1:
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "spawn", Name: "spawn_agent",
				Arguments: mustJSON(SpawnSpec{CommandID: "spawn-" + child, Role: AgentRef{ID: child, Version: "1"}, Task: child})}}}, nil
		case 2:
			for _, m := range req.Messages {
				if m.Role != "tool" {
					continue
				}
				var receipt ChildReceipt
				if json.Unmarshal(m.JSON, &receipt) == nil && receipt.ChildRunID != "" {
					return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "wait", Name: "wait_agents",
						Arguments: mustJSON(WaitSpec{Targets: []RunID{receipt.ChildRunID}, Mode: WaitAll})}}}, nil
				}
			}
			return ModelResponse{}, errors.New("missing child receipt")
		default:
			for _, m := range req.Messages {
				if strings.Contains(m.Text, "Authenticated host notice") {
					notices.Add(1)
				}
			}
			return ModelResponse{Text: "final", Complete: true}, nil
		}
	})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func v08Policy(child string) DelegationPolicy {
	return DelegationPolicy{Enabled: true, AllowedRoles: []AgentRef{{ID: child, Version: "1"}}, MaxConcurrent: 2, MaxTotalSpawns: 4, MaxDepth: 3, MaxControlOps: 16}
}

func v08TreeEngine(t *testing.T, release chan struct{}, mutateRoot, mutateLeaf func(*AgentDefinition)) (*Engine, *MemoryStore, *RunHandle) {
	t.Helper()
	var rootNotices, middleNotices, leafNotices atomic.Int32
	leafModel := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if leafNotices.Load() == 0 && len(req.Messages) == 1 {
			return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "park", Name: "block", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Text, "Authenticated host notice") {
				leafNotices.Add(1)
			}
		}
		return ModelResponse{Text: "leaf-final", Complete: true}, nil
	})
	store := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: store,
		Models:     map[string]Model{"root": v08SpawnWaitModel("middle", &rootNotices), "middle": v08SpawnWaitModel("leaf", &middleNotices), "leaf": leafModel},
		Tools:      []Tool{v08BlockTool(release)},
		Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	rootDef := AgentDefinition{ID: "root", Version: "1", Model: "root", Tools: []ToolRef{{"block", "1"}}, AgentDefinitionV02: AgentDefinitionV02{Delegation: v08Policy("middle")}}
	middleDef := AgentDefinition{ID: "middle", Version: "1", Model: "middle", Tools: []ToolRef{{"block", "1"}}, AgentDefinitionV02: AgentDefinitionV02{Delegation: v08Policy("leaf")}}
	leafDef := AgentDefinition{ID: "leaf", Version: "1", Model: "leaf", Tools: []ToolRef{{"block", "1"}}}
	if mutateRoot != nil {
		mutateRoot(&rootDef)
	}
	if mutateLeaf != nil {
		mutateLeaf(&leafDef)
	}
	for _, d := range []AgentDefinition{leafDef, middleDef, rootDef} {
		if err := e.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "session", Scope: testScope, AgentID: "root", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "tree", Budget: Budget{ModelRequests: 32, ToolOperations: 32, Tokens: 1000000, ActiveDuration: time.Minute}})
	return e, store, h
}

func v08PollState(t *testing.T, store *MemoryStore, pred func(State) bool) State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		st, err := store.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if pred(st) {
			return st
		}
		select {
		case <-ctx.Done():
			latest, lerr := store.Load(context.Background())
			if lerr == nil {
				for id, r := range latest.Runs {
					t.Logf("run %s def=%s state=%s/%s inbox=%d err=%v", id, r.Definition.ID, r.State, r.Reason, len(latest.Inboxes[id]), r.Result.Error)
				}
				for id, w := range latest.Waits {
					t.Logf("wait %s op=%s targets=%v", id, w.OperationID, w.Targets)
				}
			}
			t.Fatal("state condition not reached")
		case <-tick.C:
		}
	}
}

func v08TreeIDs(t *testing.T, store *MemoryStore, rootID RunID) (middle, leaf RunID) {
	t.Helper()
	st := v08PollState(t, store, func(st State) bool {
		if len(st.Runs) != 3 {
			return false
		}
		for _, r := range st.Runs {
			if r.ID != rootID && r.ParentRunID == "" {
				return false
			}
		}
		return true
	})
	for id, r := range st.Runs {
		if r.Definition.ID == "middle" {
			middle = id
		}
		if r.Definition.ID == "leaf" {
			leaf = id
		}
	}
	return middle, leaf
}

// Host input reaches the tree root (C0) and a deep node; both are delivered as
// authenticated host evidence before the recipients' next decision.
func TestSendHostInputToRootAndDeepNodes(t *testing.T) {
	release := make(chan struct{})
	e, store, h := v08TreeEngine(t, release, nil, nil)
	rootID := h.RunID()
	middleID, leafID := v08TreeIDs(t, store, rootID)
	// Wait until the leaf's block tool is in flight: root and middle are
	// Waiting, leaf is Running.
	v08PollState(t, store, func(st State) bool {
		if st.Runs[rootID].State != Waiting || st.Runs[middleID].State != Waiting {
			return false
		}
		for _, op := range st.Operations {
			if op.RunID == leafID && op.State == InFlight {
				return true
			}
		}
		return false
	})
	msgRoot, err := e.SendHostInput(context.Background(), testScope, "note-root", rootID, "hint to C0")
	if err != nil {
		t.Fatal(err)
	}
	if msgRoot.Sender != "" || msgRoot.Receiver != rootID || msgRoot.Sequence != 1 {
		t.Fatalf("msg=%+v", msgRoot)
	}
	msgLeaf, err := e.SendHostInput(context.Background(), testScope, "note-leaf", leafID, "hint to leaf")
	if err != nil {
		t.Fatal(err)
	}
	if msgLeaf.Receiver != leafID || msgLeaf.Sequence != 1 {
		t.Fatalf("msg=%+v", msgLeaf)
	}
	close(release)
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hostNotices := 0
	for _, m := range st.Runs[rootID].Messages {
		if m.Origin == "host_inbox" {
			hostNotices++
			if !strings.Contains(m.Text, "hint to C0") {
				t.Fatalf("notice text=%q", m.Text)
			}
		}
	}
	if hostNotices != 1 {
		t.Fatalf("host notices in root history=%d", hostNotices)
	}
	if len(st.Runs[leafID].Messages) == 0 {
		t.Fatal("leaf has no messages")
	}
	sawLeaf := false
	for _, m := range st.Runs[leafID].Messages {
		if m.Origin == "host_inbox" && strings.Contains(m.Text, "hint to leaf") {
			sawLeaf = true
		}
	}
	if !sawLeaf {
		t.Fatal("leaf never received the host notice")
	}
}

// Scope authentication, durable idempotency and payload-conflict behavior.
func TestSendHostInputAuthIdempotencyConflict(t *testing.T) {
	release := make(chan struct{})
	e, store, h := v08TreeEngine(t, release, nil, nil)
	rootID := h.RunID()
	_, leafID := v08TreeIDs(t, store, rootID)
	v08PollState(t, store, func(st State) bool {
		for _, op := range st.Operations {
			if op.RunID == leafID && op.State == InFlight {
				return true
			}
		}
		return false
	})
	if _, err := e.SendHostInput(context.Background(), Scope{Namespace: "other", Subject: "mallory"}, "x", rootID, "hi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-scope: %v", err)
	}
	if _, err := e.SendHostInput(context.Background(), testScope, "x", RunID("no-such-run"), "hi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown target: %v", err)
	}
	first, err := e.SendHostInput(context.Background(), testScope, "cmd-1", rootID, "same payload")
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.SendHostInput(context.Background(), testScope, "cmd-1", rootID, "same payload")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("idempotent retry minted a new message: %s vs %s", first.ID, second.ID)
	}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := len(st.Inboxes[rootID]); n != 1 {
		t.Fatalf("inbox messages=%d", n)
	}
	if _, err := e.SendHostInput(context.Background(), testScope, "cmd-1", rootID, "different payload"); !errors.Is(err, ErrConflict) {
		t.Fatalf("payload conflict: %v", err)
	}
	close(release)
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s", b.Run.State, b.Run.Reason)
	}
}

// Terminal targets reject with "closed" durably; inbox backlog and message
// size limits reject with "inbox_limit" using the target's delegation limits.
func TestSendHostInputTerminalAndLimits(t *testing.T) {
	// Terminal target: run to completion, then deliver.
	store := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": finalModel("done")}, Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	def := AgentDefinition{ID: "agent", Version: "1", Model: "main"}
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "finish", Budget: Budget{ModelRequests: 4, ToolOperations: 4, Tokens: 10000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatal(b.Run.State)
	}
	var closed *RuntimeError
	_, err = e.SendHostInput(context.Background(), testScope, "late-notice", h.RunID(), "too late")
	if !errors.As(err, &closed) || closed.Code != "closed" {
		t.Fatalf("terminal: %v", err)
	}
	_, err = e.SendHostInput(context.Background(), testScope, "late-notice", h.RunID(), "too late")
	if !errors.As(err, &closed) || closed.Code != "closed" {
		t.Fatalf("terminal retry should return the durable rejection: %v", err)
	}

	// Backlog and size limits come from the target's delegation policy.
	release := make(chan struct{})
	e2, store2, h2 := v08TreeEngine(t, release, func(d *AgentDefinition) {
		d.Delegation.MaxInboxMessages = 1
		d.Delegation.MaxMessageBytes = 16
	}, nil)
	root2 := h2.RunID()
	_, leaf2 := v08TreeIDs(t, store2, root2)
	v08PollState(t, store2, func(st State) bool {
		for _, op := range st.Operations {
			if op.RunID == leaf2 && op.State == InFlight {
				return true
			}
		}
		return false
	})
	if _, err := e2.SendHostInput(context.Background(), testScope, "n1", root2, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.SendHostInput(context.Background(), testScope, "n2", root2, "two"); err == nil {
		t.Fatal("expected backlog limit")
	} else {
		var re *RuntimeError
		if !errors.As(err, &re) || re.Code != "inbox_limit" {
			t.Fatalf("backlog: %v", err)
		}
	}
	if _, err := e2.SendHostInput(context.Background(), testScope, "n3", root2, "this message is far too long"); err == nil {
		t.Fatal("expected size limit")
	} else {
		var re *RuntimeError
		if !errors.As(err, &re) || re.Code != "inbox_limit" {
			t.Fatalf("size: %v", err)
		}
	}
	close(release)
	b2 := await(t, h2)
	if b2.Run.State != Completed {
		t.Fatalf("run=%s/%s", b2.Run.State, b2.Run.Reason)
	}
}

// Host input to a Waiting run never drops or interrupts the persistent wait:
// the notice stays queued until the wait releases, then is delivered before
// the run's next decision.
func TestSendHostInputWaitingKeepsPersistentWait(t *testing.T) {
	release := make(chan struct{})
	e, store, h := v08TreeEngine(t, release, nil, nil)
	rootID := h.RunID()
	_, _ = v08TreeIDs(t, store, rootID)
	st := v08PollState(t, store, func(st State) bool {
		w, ok := st.Waits[rootID]
		r := st.Runs[rootID]
		return ok && w.OperationID != "" && r.State == Waiting && len(st.Inboxes[rootID]) == 0
	})
	waitOp := st.Waits[rootID].OperationID
	if _, err := e.SendHostInput(context.Background(), testScope, "wrap-up", rootID, "timeout notice"); err != nil {
		t.Fatal(err)
	}
	st = v08PollState(t, store, func(st State) bool { return len(st.Inboxes[rootID]) == 1 })
	if w := st.Waits[rootID]; w.OperationID != waitOp {
		t.Fatalf("persistent wait changed: %+v", w)
	}
	for _, m := range st.Runs[rootID].Messages {
		if strings.Contains(m.Text, "timeout notice") {
			t.Fatal("notice delivered while the run was still Waiting")
		}
	}
	close(release)
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	saw := false
	for _, m := range b.Run.Messages {
		if m.Origin == "host_inbox" && strings.Contains(m.Text, "timeout notice") {
			saw = true
		}
	}
	if !saw {
		t.Fatal("notice not delivered after the wait released")
	}
}

// Rejection receipts occupy state space: when persisting one would push the
// store past MaxStateBytes, the whole rejection transaction must roll back
// with state_limit, leaving Commands/Events/bytes unchanged — otherwise
// repeated rejections wedge every later operation on the same store.
func TestSendHostInputRejectionRespectsStateLimit(t *testing.T) {
	const maxBytes = 32768
	store := NewMemoryStore()
	e, err := NewEngine(EngineConfig{Store: store, Models: map[string]Model{"main": finalModel("done")},
		EngineConfigV02: EngineConfigV02{Limits: RuntimeLimits{MaxStateBytes: maxBytes}}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	def := AgentDefinition{ID: "agent", Version: "1", Model: "main"}
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "finish", Budget: Budget{ModelRequests: 4, ToolOperations: 4, Tokens: 10000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatal(b.Run.State)
	}
	size := func(st State) int {
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	var hitLimit bool
	for i := 1; i <= 2000; i++ {
		before, lerr := store.Load(context.Background())
		if lerr != nil {
			t.Fatal(lerr)
		}
		_, err := e.SendHostInput(context.Background(), testScope, fmt.Sprintf("late-%d", i), h.RunID(), "late notice")
		var re *RuntimeError
		switch {
		case err == nil:
			t.Fatalf("rejection %d unexpectedly accepted", i)
		case errors.As(err, &re) && re.Code == "closed":
			// expected rejection; state must stay under the cap
			if after := sizeOf(t, store); after > maxBytes {
				t.Fatalf("rejection %d pushed state to %d > %d", i, after, maxBytes)
			}
		case errors.As(err, &re) && re.Code == "state_limit":
			hitLimit = true
			after, lerr := store.Load(context.Background())
			if lerr != nil {
				t.Fatal(lerr)
			}
			if len(after.Commands) != len(before.Commands) || len(after.Events) != len(before.Events) || size(after) != size(before) {
				t.Fatalf("rolled-back rejection mutated state: commands %d->%d events %d->%d bytes %d->%d",
					len(before.Commands), len(after.Commands), len(before.Events), len(after.Events), size(before), size(after))
			}
		default:
			t.Fatalf("rejection %d: %v", i, err)
		}
		if hitLimit {
			break
		}
	}
	if !hitLimit {
		t.Fatal("expected a state_limit rejection within 2000 attempts")
	}
	// The store must remain intact after rolled-back rejections. Do NOT assert
	// that a NEW session fits: a rolled-back rejection guarantees the ledger is
	// unchanged, not that spare headroom remains for new state.
	final, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := size(final); n > maxBytes {
		t.Fatalf("committed state %d exceeds MaxStateBytes %d", n, maxBytes)
	}
	if _, err := e.InspectTree(context.Background(), h.RunID(), testScope); err != nil {
		t.Fatalf("ledger unreadable after rolled-back rejections: %v", err)
	}
	// An existing rejection receipt stays idempotently queryable.
	if _, err := e.SendHostInput(context.Background(), testScope, "late-1", h.RunID(), "late notice"); err == nil {
		t.Fatal("expected the durable closed rejection receipt")
	} else {
		var re *RuntimeError
		if !errors.As(err, &re) || re.Code != "closed" {
			t.Fatalf("existing receipt lookup: %v", err)
		}
	}
	if again := sizeOf(t, store); again > maxBytes {
		t.Fatalf("idempotent receipt query grew state to %d", again)
	}
}

func sizeOf(t *testing.T, store *MemoryStore) int {
	t.Helper()
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

type v08UncertainTool struct {
	lookupReady atomic.Bool
	executions  atomic.Int32
	lookups     atomic.Int32
}

func (*v08UncertainTool) Definition() ToolDefinition {
	return ToolDefinition{Name: "verify", Version: "1", Effect: NonIdempotent,
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
}
func (u *v08UncertainTool) Execute(context.Context, ToolExecution) (ToolResult, error) {
	u.executions.Add(1)
	return ToolResult{Unknown: true, Error: &RuntimeError{Code: "uncertain", Message: "outcome not yet known"}}, nil
}
func (u *v08UncertainTool) Lookup(context.Context, ToolExecution) (ToolResult, bool, error) {
	u.lookups.Add(1)
	if !u.lookupReady.Load() {
		return ToolResult{}, false, nil
	}
	return ToolResult{Error: &RuntimeError{Code: "lookup_negative", Message: "lookup reconciled negative outcome"}}, true, nil
}

// A reconciled lookup failure must not inherit recovery eligibility from the
// Unknown row it settles — including a flag persisted by v0.8.1 before the
// fix, exercised here through a full JSON round-trip of the public State.
func TestUnknownLookupDoesNotInheritBusinessFailure(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same_engine"
		if restart {
			name = "json_restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tool := &v08UncertainTool{}
			var modelCalls atomic.Int32
			model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
				if modelCalls.Add(1) == 1 {
					return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "verify-1", Name: "verify", Arguments: json.RawMessage(`{}`)}}}, nil
				}
				return ModelResponse{Complete: true, Text: "incorrectly continued past reconciled failure"}, nil
			})
			def := AgentDefinition{ID: "agent", Version: "1", Model: "main", Tools: []ToolRef{{"verify", "1"}},
				AgentDefinitionV02: AgentDefinitionV02{RecoverableFailures: []ToolRef{{"verify", "1"}}}}
			store := NewMemoryStore()
			makeEngine := func(s *MemoryStore) *Engine {
				e, err := NewEngine(EngineConfig{Store: s, Models: map[string]Model{"main": model}, Tools: []Tool{tool},
					Authorizer: AuthorizerFunc(allowAll)})
				if err != nil {
					t.Fatal(err)
				}
				if err := e.Register(def); err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := makeEngine(store)
			defer func() { _ = e.Close(context.Background()) }()
			s, err := e.OpenSession(ctx, SessionSpec{ID: "session", Scope: testScope, AgentID: "agent", AgentVersion: "1"})
			if err != nil {
				t.Fatal(err)
			}
			h, err := s.Start(ctx, Input{ID: "input", Goal: "check failure classification", Budget: Budget{ModelRequests: 4, ToolOperations: 4, Tokens: 100000, ActiveDuration: time.Minute}})
			if err != nil {
				t.Fatal(err)
			}
			b, err := h.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if b.Run.State != Suspended || b.Run.Reason != ReasonReconcile {
				t.Fatalf("fixture run=%s/%s", b.Run.State, b.Run.Reason)
			}
			st, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range st.Operations {
				if op.State != Unknown || op.BusinessFailure {
					t.Fatalf("unknown settle must not be a business failure: state=%s flag=%v", op.State, op.BusinessFailure)
				}
			}
			if restart {
				// Simulate a v0.8.1 row: the pre-fix build persisted
				// BusinessFailure=true on Unknown rows; the JSON round-trip
				// keeps it, and reconciliation must still clear it.
				raw, err := json.Marshal(st)
				if err != nil {
					t.Fatal(err)
				}
				var restored State
				if err := json.Unmarshal(raw, &restored); err != nil {
					t.Fatal(err)
				}
				for id, op := range restored.Operations {
					op.BusinessFailure = true
					restored.Operations[id] = op
				}
				if err := e.Close(ctx); err != nil {
					t.Fatal(err)
				}
				store = NewMemoryStore()
				if err := store.Update(ctx, func(s *State) error { *s = restored; return nil }); err != nil {
					t.Fatal(err)
				}
				e = makeEngine(store)
			}
			tool.lookupReady.Store(true)
			h, err = e.Signal(ctx, b.Run.ID, Signal{ID: "continue", Scope: testScope, RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Kind: SignalContinue})
			if err != nil {
				t.Fatal(err)
			}
			b, err = h.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			st, err = store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range st.Operations {
				if op.State != FailedKnown || op.BusinessFailure || !op.Observed {
					t.Fatalf("reconciled failure misclassified: state=%s flag=%v observed=%v", op.State, op.BusinessFailure, op.Observed)
				}
			}
			if b.Run.State != Failed || modelCalls.Load() != 1 {
				t.Fatalf("lookup inherited recovery eligibility: want Failed and one model call, got %s and %d", b.Run.State, modelCalls.Load())
			}
		})
	}
}
