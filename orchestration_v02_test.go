package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These fixtures intentionally use NewEngine and the real Gateway/controller/
// scheduler. They do not dispatch runtime controls or mutate State themselves.
func orchestrationV02Engine(t *testing.T, cfg EngineConfig, root AgentDefinition, roles ...AgentDefinition) (*Engine, *Session) {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = NewMemoryStore()
	}
	if cfg.Authorizer == nil {
		cfg.Authorizer = AuthorizerFunc(allowAll)
	}
	e, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("tree engine cleanup: %v", err)
		}
	})
	// All child roles must be registered before a root is admitted.
	for _, role := range roles {
		if err := e.Register(role); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Register(root); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "orchestration-v02", Scope: testScope, AgentID: root.ID, AgentVersion: root.Version})
	if err != nil {
		t.Fatal(err)
	}
	return e, s
}
func orchestrationV02Policy(roles ...AgentRef) DelegationPolicy {
	return DelegationPolicy{Enabled: true, AllowedRoles: roles, MaxConcurrent: 2, MaxTotalSpawns: 8, MaxDepth: 2, MaxControlOps: 32, MaxInboxMessages: 8, MaxMessageBytes: 1024}
}
func orchestrationV02Root(roles ...AgentRef) AgentDefinition {
	return AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Delegation: orchestrationV02Policy(roles...)}, ID: "root-v02", Version: "1", Model: "root"}
}
func orchestrationV02Leaf() AgentDefinition {
	return AgentDefinition{ID: "leaf-v02", Version: "1", Model: "leaf"}
}
func orchestrationV02Budget() Budget {
	return Budget{ModelRequests: 24, ToolOperations: 48, Tokens: 1000000}
}
func orchestrationV02Call(id, name string, args any) ToolCall {
	if spec, ok := args.(SpawnSpec); ok && spec.CommandID == "" {
		spec.CommandID = id
		args = spec
	}
	b, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return ToolCall{ID: id, Name: name, Arguments: b}
}
func orchestrationV02Response(calls ...ToolCall) ModelResponse {
	return ModelResponse{Calls: calls, Complete: true, Usage: Usage{InputTokens: 7, OutputTokens: 3}}
}
func orchestrationV02Final(text string) ModelResponse {
	return ModelResponse{Text: text, Complete: true, Usage: Usage{InputTokens: 7, OutputTokens: 3}}
}
func orchestrationV02Receipts(req ModelRequest) ([]ChildReceipt, error) {
	out := []ChildReceipt{}
	for _, m := range req.Messages {
		if m.Role != "tool" || len(m.JSON) == 0 {
			continue
		}
		var r ChildReceipt
		if err := json.Unmarshal(m.JSON, &r); err != nil {
			return nil, err
		}
		if r.ChildRunID != "" {
			out = append(out, r)
		}
	}
	return out, nil
}
func orchestrationV02Snapshot(t *testing.T, e *Engine) State {
	t.Helper()
	st, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}
func orchestrationV02Eventually(t *testing.T, e *Engine, what string, pred func(State) bool) State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		st := orchestrationV02Snapshot(t, e)
		if pred(st) {
			return st
		}
		select {
		case <-ctx.Done():
			e.mu.Lock()
			schedulerErr := e.schedulerErr
			e.mu.Unlock()
			summary := map[RunID]string{}
			for id, r := range st.Runs {
				summary[id] = fmt.Sprintf("%s/%s epoch=%d pending=%v result_error=%v", r.State, r.Reason, r.ExecutionEpoch, r.Pending, r.Result.Error)
			}
			t.Fatalf("waiting for %s: %v; runs=%v waits=%+v scheduler=%v", what, ctx.Err(), summary, st.Waits, schedulerErr)
		case <-ticker.C:
		}
	}
}
func orchestrationV02Receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case x := <-ch:
		return x
	case <-time.After(4 * time.Second):
		t.Fatalf("waiting for %s", what)
		var zero T
		return zero
	}
}
func orchestrationV02Gate(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}
func orchestrationV02WaitGate(ctx context.Context, gate <-chan struct{}) bool {
	select {
	case <-gate:
		return true
	case <-ctx.Done():
		return false
	}
}
func orchestrationV02Context(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func orchestrationV02AssertBudget(t *testing.T, st State, root RunID) {
	t.Helper()
	var requests, tools int
	var usage Usage
	for _, r := range st.Runs {
		if r.RootRunID != root {
			continue
		}
		requests += r.Counters.ModelRequests
		tools += r.Counters.ToolOperations
		usage.InputTokens += r.Counters.Usage.InputTokens
		usage.OutputTokens += r.Counters.Usage.OutputTokens
	}
	a := st.BudgetAccounts[root]
	if a.Counters.ModelRequests != requests || a.Counters.ToolOperations != tools || a.Counters.Usage.InputTokens != usage.InputTokens || a.Counters.Usage.OutputTokens != usage.OutputTokens || a.ReservedTokens != 0 {
		t.Fatalf("shared budget double/missing charge: account=%+v local requests=%d tools=%d usage=%+v", a, requests, tools, usage)
	}
	if len(st.Reservations) != requests {
		t.Fatalf("reservation count=%d want %d", len(st.Reservations), requests)
	}
	for id, res := range st.Reservations {
		q := st.Requests[id]
		if !res.Settled || res.Remaining != 0 || !q.UsageSettled || q.Status != "settled" || res.Usage != q.Response.Usage {
			t.Errorf("unsettled/duplicate request %s: %+v %+v", id, res, q)
		}
	}
}

func TestOrchestrationV02SpawnWaitAnyAll(t *testing.T) {
	for _, cap := range []int{1, 2} {
		t.Run(fmt.Sprintf("concurrency_%d", cap), func(t *testing.T) {
			leaf := orchestrationV02Leaf()
			root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
			root.Delegation.MaxConcurrent = cap
			gates := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{})}
			var releases sync.Once
			// Unblock cooperative fixtures before the engine cleanup, including assertion failures.
			entered := make(chan string, 2)
			leafModel := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				task := req.Messages[len(req.Messages)-1].Text
				if len(req.Messages) != 1 || req.Messages[0].Origin != "delegation_brief" {
					t.Errorf("isolated child inherited parent transcript: %+v", req.Messages)
				}
				entered <- task
				if !orchestrationV02WaitGate(ctx, gates[task]) {
					return orchestrationV02Final("stopped"), nil
				}
				return orchestrationV02Final(task + " result"), nil
			})
			var calls atomic.Int32
			main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
				n := calls.Add(1)
				if n == 1 {
					for _, tool := range req.Tools {
						if runtimeToolNames[tool.Name] && tool.Version != "1" {
							t.Errorf("runtime version=%q", tool.Version)
						}
					}
					return orchestrationV02Response(
						orchestrationV02Call("spawn-1", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "first"}),
						orchestrationV02Call("spawn-2", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "second"})), nil
				}
				receipts, err := orchestrationV02Receipts(req)
				if err != nil || len(receipts) != 2 {
					return ModelResponse{}, fmt.Errorf("two durable child receipts required: %+v %v", receipts, err)
				}
				targets := []RunID{receipts[0].ChildRunID, receipts[1].ChildRunID}
				if receipts[0].ParentRunID != req.RunID || receipts[0].OperationID == "" || targets[0] == targets[1] {
					t.Errorf("invalid child receipts %+v", receipts)
				}
				switch n {
				case 2:
					return orchestrationV02Response(orchestrationV02Call("wait-any", "wait_agents", WaitSpec{Targets: targets, Mode: WaitAny, Timeout: time.Minute})), nil
				case 3:
					return orchestrationV02Response(orchestrationV02Call("wait-all", "wait_agents", WaitSpec{Targets: targets, Mode: WaitAll, Timeout: time.Minute})), nil
				default:
					return orchestrationV02Final("joined both"), nil
				}
			})
			e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": leafModel}}, root, leaf)
			t.Cleanup(func() {
				releases.Do(func() {
					for _, gate := range gates {
						select {
						case <-gate:
						default:
							close(gate)
						}
					}
				})
			})
			h := start(t, s, Input{Goal: "root secret must not leak", Budget: orchestrationV02Budget()})
			st := orchestrationV02Eventually(t, e, "persistent wait-any with two accepted children", func(st State) bool {
				return len(st.AgentLinks) == 2 && st.Runs[h.RunID()].State == Waiting && st.Waits[h.RunID()].Mode == WaitAny
			})
			initialEpoch := st.Runs[h.RunID()].ExecutionEpoch
			firstTask := orchestrationV02Receive(t, entered, "first scheduled leaf")
			if cap == 1 {
				active, queued := 0, 0
				for _, r := range st.Runs {
					if r.ParentRunID == h.RunID() {
						if r.State == Running {
							active++
						}
						if r.State == Created {
							queued++
						}
					}
				}
				// Re-snapshot after the entry handshake (the wait may commit before the scheduler runs).
				st = orchestrationV02Snapshot(t, e)
				active, queued = 0, 0
				for _, r := range st.Runs {
					if r.ParentRunID == h.RunID() {
						if r.State == Running {
							active++
						}
						if r.State == Created {
							queued++
						}
					}
				}
				if active != 1 || queued != 1 {
					t.Fatalf("MaxConcurrent=1 not enforced: active=%d queued=%d", active, queued)
				}
			} else {
				orchestrationV02Receive(t, entered, "second concurrent leaf")
			}
			close(gates[firstTask])
			st = orchestrationV02Eventually(t, e, "wait-any woke and parent parked in wait-all", func(st State) bool { return st.Runs[h.RunID()].State == Waiting && st.Waits[h.RunID()].Mode == WaitAll })
			if st.Runs[h.RunID()].SegmentID != h.SegmentID() || st.Runs[h.RunID()].ExecutionEpoch <= initialEpoch {
				t.Fatalf("internal wake must retain segment and advance epoch: %+v", st.Runs[h.RunID()])
			}
			if cap == 1 {
				orchestrationV02Receive(t, entered, "queued leaf after released slot")
			}
			for task, gate := range gates {
				if task != firstTask {
					close(gate)
				}
			}
			b := await(t, h)
			if b.Run.State != Completed || b.Run.Result.Text != "joined both" || b.SegmentID != h.SegmentID() || b.Run.ExecutionEpoch <= initialEpoch+1 {
				t.Fatalf("join boundary=%+v", b)
			}
			st = orchestrationV02Snapshot(t, e)
			if len(st.Waits) != 0 || len(st.WakeIntents) != 0 {
				t.Fatalf("wait/permit cleanup: waits=%+v wake=%+v", st.Waits, st.WakeIntents)
			}
			for _, r := range st.Runs {
				if r.ParentRunID != "" && (r.State != Completed || r.SessionID == b.Run.SessionID || r.RootRunID != h.RunID() || r.Scope != testScope || r.Depth != 1) {
					t.Errorf("invalid child isolation/lifecycle %+v", r)
				}
			}
			orchestrationV02AssertBudget(t, st, h.RunID())
			if calls.Load() != 4 {
				t.Fatalf("waits must not poll the model: calls=%d", calls.Load())
			}
			for _, op := range st.Operations {
				if op.Tool.Name == "wait_agents" {
					var wr WaitResult
					if err := json.Unmarshal(op.Result.JSON, &wr); err != nil || wr.TimedOut || len(wr.Results) == 0 {
						t.Errorf("invalid wait result %+v %v", op, err)
					}
				}
			}
		})
	}
}

func TestOrchestrationV02ForgottenJoinRequiresNewDecision(t *testing.T) {
	gate, release := orchestrationV02Gate(t)
	leaf := orchestrationV02Leaf()
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	var calls atomic.Int32
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch calls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("spawn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "worker"})), nil
		case 2:
			return orchestrationV02Final("premature final"), nil
		default:
			found := false
			for _, m := range req.Messages {
				if m.Origin == "child_results" {
					found = true
				}
			}
			if !found {
				return ModelResponse{}, errors.New("auto-join omitted child results before redecision")
			}
			return orchestrationV02Final("reconsidered with result"), nil
		}
	})
	worker := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		orchestrationV02WaitGate(ctx, gate)
		return orchestrationV02Final("evidence"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "auto join", Budget: orchestrationV02Budget()})
	st := orchestrationV02Eventually(t, e, "automatic join", func(st State) bool { return st.Runs[h.RunID()].State == Waiting && st.Waits[h.RunID()].Automatic })
	if st.Sessions[s.ID()].ActiveRun != h.RunID() || calls.Load() != 2 {
		t.Fatal("premature final released root session or polled model")
	}
	if _, err := s.Start(context.Background(), Input{Goal: "must remain busy"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("auto-join session not protected: %v", err)
	}
	release()
	b := await(t, h)
	if b.Run.State != Completed || b.Run.Result.Text != "reconsidered with result" || calls.Load() != 3 {
		t.Fatalf("not reconsidered %+v calls=%d", b.Run, calls.Load())
	}
	orchestrationV02AssertBudget(t, orchestrationV02Snapshot(t, e), h.RunID())
}

func TestOrchestrationV02TypedHostRetryConflictAndObserverCancellation(t *testing.T) {
	rootResponses := make(chan ModelResponse, 8)
	rootEntered := make(chan struct{}, 8)
	leafEntered := make(chan struct{}, 1)
	var rootRequests atomic.Int32
	main := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if rootRequests.Add(1) == 2 {
			return orchestrationV02Final("join the accepted host child"), nil
		}
		rootEntered <- struct{}{}
		select {
		case r := <-rootResponses:
			return r, nil
		case <-ctx.Done():
			return orchestrationV02Final("stopped"), nil
		}
	})
	worker := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		leafEntered <- struct{}{}
		<-ctx.Done()
		return orchestrationV02Final("closed"), nil
	})
	leaf := orchestrationV02Leaf()
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "host commands", Budget: orchestrationV02Budget()})
	orchestrationV02Receive(t, rootEntered, "root initial request")
	spec := SpawnSpec{CommandID: "stable-spawn", Role: AgentRef{leaf.ID, leaf.Version}, Task: "host child"}
	observer, stopObserver := context.WithCancel(context.Background())
	spawnErr := make(chan error, 1)
	go func() { _, err := e.SpawnAgent(observer, h.RunID(), testScope, spec); spawnErr <- err }()
	orchestrationV02Eventually(t, e, "persisted host intent before observation cancellation", func(st State) bool { return len(st.HostCommands[h.RunID()]) == 1 })
	stopObserver()
	if err := orchestrationV02Receive(t, spawnErr, "canceled command observer"); !errors.Is(err, context.Canceled) {
		t.Fatalf("observer error=%v", err)
	}
	if orchestrationV02Snapshot(t, e).Runs[h.RunID()].CancellationRequested {
		t.Fatal("observer canceled execution")
	}
	rootResponses <- orchestrationV02Final("first prospective final")
	ctx := orchestrationV02Context(t)
	receipt, err := e.SpawnAgent(ctx, h.RunID(), testScope, spec)
	if err != nil {
		t.Fatal(err)
	}
	orchestrationV02Receive(t, leafEntered, "accepted child execution")
	again, err := e.SpawnAgent(ctx, h.RunID(), testScope, spec)
	if err != nil || again != receipt {
		t.Fatalf("spawn retry changed receipt: %+v %+v %v", receipt, again, err)
	}
	bad := spec
	bad.Task = "changed"
	if _, err := e.SpawnAgent(ctx, h.RunID(), testScope, bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("spawn conflict=%v", err)
	}
	msg, err := e.SendAgentInput(ctx, h.RunID(), testScope, "stable-send", receipt.ChildRunID, "guidance")
	if err != nil {
		t.Fatal(err)
	}
	dup, err := e.SendAgentInput(ctx, h.RunID(), testScope, "stable-send", receipt.ChildRunID, "guidance")
	if err != nil || dup != msg || msg.Delivered || msg.Processed {
		t.Fatalf("send retry/accepted status: %+v %+v %v", msg, dup, err)
	}
	if _, err := e.SendAgentInput(ctx, h.RunID(), testScope, "stable-send", receipt.ChildRunID, "altered"); !errors.Is(err, ErrConflict) {
		t.Fatalf("send conflict=%v", err)
	}
	observation, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.WaitAgents(observation, h.RunID(), testScope, WaitSpec{Targets: []RunID{receipt.ChildRunID}, Mode: WaitAll}); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait observer=%v", err)
	}
	if orchestrationV02Snapshot(t, e).Runs[receipt.ChildRunID].CancellationRequested {
		t.Fatal("wait observer canceled child")
	}
	if err := e.CloseAgent(ctx, h.RunID(), testScope, "stable-close", receipt.ChildRunID); err != nil {
		t.Fatal(err)
	}
	if err := e.CloseAgent(ctx, h.RunID(), testScope, "stable-close", receipt.ChildRunID); err != nil {
		t.Fatalf("close retry=%v", err)
	}
	if err := e.CloseAgent(ctx, h.RunID(), testScope, "stable-close", RunID("other-child")); !errors.Is(err, ErrConflict) {
		t.Fatalf("close conflict=%v", err)
	}
	orchestrationV02Receive(t, rootEntered, "root redecision after close")
	rootResponses <- orchestrationV02Final("closed and joined")
	if b := await(t, h); b.Run.State != Completed {
		t.Fatalf("root final %+v", b.Run)
	}
	st := orchestrationV02Snapshot(t, e)
	if st.Trees[h.RunID()].TotalSpawns != 1 || len(st.Inboxes[receipt.ChildRunID]) != 1 || !st.AgentLinks[receipt.ChildRunID].Closed {
		t.Fatalf("host retry duplicated side effects: %+v", st.Trees[h.RunID()])
	}
	counts := map[string]int{}
	for _, op := range st.Operations {
		if op.Purpose == "host_control" {
			counts[op.Tool.Name]++
		}
	}
	if counts["spawn_agent"] != 1 || counts["send_input"] != 1 || counts["close_agent"] != 1 {
		t.Fatalf("duplicate command operation charges: %v", counts)
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestOrchestrationV02CumulativeSpawnAndDepthLimits(t *testing.T) {
	t.Run("close_does_not_refund_total_spawns", func(t *testing.T) {
		leaf := orchestrationV02Leaf()
		root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
		root.Delegation.MaxTotalSpawns = 1
		var calls atomic.Int32
		main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			switch calls.Add(1) {
			case 1:
				return orchestrationV02Response(orchestrationV02Call("spawn-one", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "first"})), nil
			case 2:
				r, err := orchestrationV02Receipts(req)
				if err != nil || len(r) != 1 {
					return ModelResponse{}, errors.New("missing spawn receipt")
				}
				return orchestrationV02Response(orchestrationV02Call("close", "close_agent", map[string]any{"target": r[0].ChildRunID})), nil
			default:
				return orchestrationV02Response(orchestrationV02Call("spawn-two", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "second"})), nil
			}
		})
		worker := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
			<-ctx.Done()
			return orchestrationV02Final("canceled"), nil
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
		h := start(t, s, Input{Goal: "quota", Budget: orchestrationV02Budget()})
		b := await(t, h)
		st := orchestrationV02Snapshot(t, e)
		if b.Run.State != Failed || b.Run.Reason != ReasonTool || st.Trees[h.RunID()].TotalSpawns != 1 || len(st.AgentLinks) != 1 {
			t.Fatalf("cumulative quota refunded: state=%s reason=%s tree=%+v links=%+v", b.Run.State, b.Run.Reason, st.Trees[h.RunID()], st.AgentLinks)
		}
		found := false
		for _, op := range st.Operations {
			if op.CallID == "spawn-two" {
				found = op.State == FailedKnown && op.Result.Error != nil && op.Result.Error.Code == "spawn_limit"
			}
		}
		if !found {
			t.Fatal("missing truthful spawn_limit failure")
		}
		for _, l := range st.AgentLinks {
			if !l.Closed {
				t.Error("close receipt failed to retain closed identity")
			}
		}
	})
	t.Run("root_depth_caps_nested_coordinator", func(t *testing.T) {
		leaf := orchestrationV02Leaf()
		coordinator := AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Delegation: orchestrationV02Policy(AgentRef{leaf.ID, leaf.Version})}, ID: "coordinator-v02", Version: "1", Model: "coordinator"}
		root := orchestrationV02Root(AgentRef{coordinator.ID, coordinator.Version})
		root.Delegation.MaxDepth = 1
		var rootCalls atomic.Int32
		main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			if rootCalls.Add(1) == 1 {
				return orchestrationV02Response(orchestrationV02Call("spawn-coordinator", "spawn_agent", SpawnSpec{Role: AgentRef{coordinator.ID, coordinator.Version}, Task: "coordinate"})), nil
			}
			return orchestrationV02Final("child failure is reported"), nil
		})
		coord := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
			return orchestrationV02Response(orchestrationV02Call("too-deep", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "forbidden grandchild"})), nil
		})
		e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "coordinator": coord, "leaf": finalModel("must not run")}}, root, leaf, coordinator)
		h := start(t, s, Input{Goal: "depth", Budget: orchestrationV02Budget()})
		await(t, h)
		st := orchestrationV02Snapshot(t, e)
		if st.Trees[h.RunID()].TotalSpawns != 1 || len(st.AgentLinks) != 1 {
			t.Fatalf("depth created forbidden identity: %+v", st.AgentLinks)
		}
		found := false
		for _, op := range st.Operations {
			if op.CallID == "too-deep" {
				found = op.State == FailedKnown && op.Result.Error != nil && op.Result.Error.Code == "depth_limit"
			}
		}
		if !found {
			for _, child := range st.Runs {
				if child.ParentRunID == h.RunID() {
					t.Fatalf("missing depth_limit control failure: coordinator=%s/%s error=%v operations=%v", child.State, child.Reason, child.Result.Error, child.Operations)
				}
			}
			t.Fatal("missing depth_limit control failure and coordinator")
		}
	})
}

func TestOrchestrationV02PauseContinueTree(t *testing.T) {
	leaf := orchestrationV02Leaf()
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	entered := make(chan RunID, 2)
	var mu sync.Mutex
	seen := map[RunID]int{}
	worker := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		mu.Lock()
		seen[req.RunID]++
		n := seen[req.RunID]
		mu.Unlock()
		if n == 1 {
			entered <- req.RunID
			<-ctx.Done()
			return orchestrationV02Final("paused response"), nil
		}
		return orchestrationV02Final("continued result"), nil
	})
	var n atomic.Int32
	main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if n.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("one", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "one"}), orchestrationV02Call("two", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "two"})), nil
		}
		return orchestrationV02Final("joined"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "pause tree", Budget: orchestrationV02Budget()})
	orchestrationV02Receive(t, entered, "first child before pause")
	orchestrationV02Receive(t, entered, "second child before pause")
	orchestrationV02Eventually(t, e, "root waiting before pause", func(st State) bool { return st.Runs[h.RunID()].State == Waiting })
	before := orchestrationV02Snapshot(t, e)
	if err := e.RequestPause(orchestrationV02Context(t), h.RunID()); err != nil {
		t.Fatal(err)
	}
	paused := orchestrationV02Eventually(t, e, "all nodes paused", func(st State) bool {
		for _, r := range st.Runs {
			if r.State != Suspended || r.Reason != ReasonPause {
				return false
			}
		}
		return len(st.Runs) == 3
	})
	b := await(t, h)
	if b.Run.Pending == nil {
		t.Fatal("pause lacks authenticated continuation boundary")
	}
	next, err := e.Signal(context.Background(), h.RunID(), Signal{ID: "continue-tree", RequestID: b.Run.Pending.ID, Checkpoint: b.Run.Checkpoint, Scope: testScope, Kind: SignalContinue})
	if err != nil {
		t.Fatal(err)
	}
	end := await(t, next)
	if end.Run.State != Completed || next.SegmentID() == h.SegmentID() {
		t.Fatalf("continue root %+v", end.Run)
	}
	st := orchestrationV02Snapshot(t, e)
	for id, r := range st.Runs {
		if r.State != Completed || r.SegmentID == paused.Runs[id].SegmentID || r.ExecutionEpoch <= before.Runs[id].ExecutionEpoch || r.Counters.ModelRequests < before.Runs[id].Counters.ModelRequests || st.StopIntents[id] != "" {
			t.Errorf("tree continuation lost lifecycle/budget: before=%+v after=%+v", before.Runs[id], r)
		}
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestOrchestrationV02NestedCoordinatorSingleSlot(t *testing.T) {
	leaf := orchestrationV02Leaf()
	coordinator := AgentDefinition{AgentDefinitionV02: AgentDefinitionV02{Delegation: orchestrationV02Policy(AgentRef{leaf.ID, leaf.Version})}, ID: "nested-coordinator-v02", Version: "1", Model: "coordinator"}
	coordinator.Delegation.MaxConcurrent = 1
	root := orchestrationV02Root(AgentRef{coordinator.ID, coordinator.Version})
	root.Delegation.MaxConcurrent = 1
	var rootCalls, coordinatorCalls, leafCalls atomic.Int32
	main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		if rootCalls.Add(1) == 1 {
			return orchestrationV02Response(orchestrationV02Call("spawn-coordinator", "spawn_agent", SpawnSpec{Role: AgentRef{coordinator.ID, coordinator.Version}, Task: "join leaf without retaining the only slot"})), nil
		}
		return orchestrationV02Final("root joined coordinator"), nil
	})
	coord := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		switch coordinatorCalls.Add(1) {
		case 1:
			return orchestrationV02Response(orchestrationV02Call("spawn-leaf", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "nested leaf"})), nil
		case 2:
			receipts, err := orchestrationV02Receipts(req)
			if err != nil || len(receipts) != 1 {
				return ModelResponse{}, errors.New("coordinator missing nested receipt")
			}
			return orchestrationV02Response(orchestrationV02Call("join-leaf", "wait_agents", WaitSpec{Targets: []RunID{receipts[0].ChildRunID}, Mode: WaitAll, Timeout: time.Minute})), nil
		default:
			return orchestrationV02Final("coordinator joined leaf"), nil
		}
	})
	worker := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		leafCalls.Add(1)
		return orchestrationV02Final("leaf evidence"), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": main, "coordinator": coord, "leaf": worker}}, root, leaf, coordinator)
	h := start(t, s, Input{Goal: "single-slot nested tree", Budget: orchestrationV02Budget()})
	// This observer traverses three real actors, repeated State clones and two
	// joins. Race instrumentation must not turn its completion assertion into a
	// three-second performance benchmark. The runtime budget is unchanged.
	observe, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b, err := h.AwaitBoundary(observe)
	if err != nil {
		st := orchestrationV02Snapshot(t, e)
		t.Fatalf("nested tree observation: %v; runs=%+v waits=%+v", err, st.Runs, st.Waits)
	}
	st := orchestrationV02Snapshot(t, e)
	if b.Run.State != Completed || len(st.AgentLinks) != 2 || st.Trees[h.RunID()].TotalSpawns != 2 || leafCalls.Load() != 1 {
		details := []string{}
		for _, r := range st.Runs {
			details = append(details, fmt.Sprintf("%s depth=%d %s/%s %v", r.Definition.ID, r.Depth, r.State, r.Reason, r.Result.Error))
		}
		t.Fatalf("nested coordinator did not release the sole slot: %v leaf calls=%d", details, leafCalls.Load())
	}
	for _, r := range st.Runs {
		if r.State != Completed {
			t.Errorf("nested tree did not join: %s/%s", r.State, r.Reason)
		}
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}
