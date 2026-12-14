package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type schedulerV04CountingStore struct {
	Store
	loads   atomic.Int64
	updates atomic.Int64
}

func (s *schedulerV04CountingStore) Load(ctx context.Context) (State, error) {
	s.loads.Add(1)
	return s.Store.Load(ctx)
}
func (s *schedulerV04CountingStore) Update(ctx context.Context, fn func(*State) error) error {
	s.updates.Add(1)
	return s.Store.Update(ctx, fn)
}

func schedulerV04Fixture(t *testing.T) (*Engine, *schedulerV04CountingStore, State, Run) {
	t.Helper()
	store := &schedulerV04CountingStore{Store: NewMemoryStore()}
	e := &Engine{cfg: EngineConfig{EngineConfigV02: EngineConfigV02{Limits: RuntimeLimits{MaxStateBytes: 1 << 30, MaxHistoryBytes: 1 << 20, MaxTreeHistoryBytes: 1 << 22}}, Store: store, Clock: realClock{}, IDs: randomIDs{}}, controllers: map[RunID]*controller{}, rootContexts: map[RunID]context.Context{}, schedulerWake: make(chan struct{}, 1), runErrors: map[RunID]error{}}
	st, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := Run{ID: "parent", SessionID: "session", Scope: testScope, State: Waiting, SegmentID: "segment", Budget: Budget{ActiveDuration: time.Hour}, RunV02: RunV02{RootRunID: "parent", GrantID: "grant", ExecutionEpoch: 1}}
	st.Runs[r.ID] = r
	st.Sessions[r.SessionID] = SessionRecord{ID: r.SessionID, ActiveRun: r.ID, Scope: r.Scope}
	st.Trees[r.ID] = TreeControl{RootRunID: r.ID, Version: 1}
	st.Runs["child"] = Run{ID: "child", State: Suspended, Scope: testScope, RunV02: RunV02{RootRunID: r.ID, ParentRunID: r.ID, Depth: 1}}
	st.AgentLinks["child"] = AgentLink{ParentRunID: r.ID, ChildRunID: "child"}
	st.Waits[r.ID] = WaitRecord{RunID: r.ID, Targets: []RunID{"child"}, Mode: WaitAll, Automatic: true}
	initBudgetAccount(&st, r, e.cfg.Clock.Now())
	return e, store, st, r
}

func schedulerV04Save(t *testing.T, e *Engine, st State) {
	t.Helper()
	if err := e.cfg.Store.Update(context.Background(), func(dst *State) error { *dst = st; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerV04UnreadyWaitDoesNotUpdate(t *testing.T) {
	e, store, st, _ := schedulerV04Fixture(t)
	schedulerV04Save(t, e, st)
	before := store.updates.Load()
	for i := 0; i < 5; i++ {
		if err := e.schedule(); err != nil {
			t.Fatal(err)
		}
	}
	if got := store.updates.Load() - before; got != 0 {
		t.Fatalf("unready wait caused %d full Updates without a state change", got)
	}
}

func TestSchedulerV04IdleHasNoPolling(t *testing.T) {
	store := &schedulerV04CountingStore{Store: NewMemoryStore()}
	e, err := NewEngine(EngineConfig{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := e.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	time.Sleep(25 * time.Millisecond)
	before := store.loads.Load()
	time.Sleep(180 * time.Millisecond)
	if got := store.loads.Load() - before; got != 0 {
		t.Fatalf("idle scheduler polled Store.Load %d times", got)
	}
}

func schedulerV04Loop(t *testing.T, e *Engine) {
	t.Helper()
	e.schedulerStop = make(chan struct{})
	e.schedulerDone = make(chan struct{})
	go e.schedulerLoop()
	t.Cleanup(func() { close(e.schedulerStop); <-e.schedulerDone })
}

func TestSchedulerV04CreatedContextCancellationWithoutPolling(t *testing.T) {
	e, _, st, r := schedulerV04Fixture(t)
	r.State = Created
	st.Runs[r.ID] = r
	tree := st.Trees[r.ID]
	tree.RecoveryHold = true
	st.Trees[r.ID] = tree
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.rootContexts[r.ID] = ctx
	schedulerV04Save(t, e, st)
	schedulerV04Loop(t, e)
	deadline := time.After(time.Second)
	for {
		e.mu.Lock()
		n := len(e.executionWatches)
		e.mu.Unlock()
		if n == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Created execution context was not watched")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	orchestrationV02Eventually(t, e, "Created cancellation event under RecoveryHold", func(st State) bool { return st.Runs[r.ID].State == Cancelled })
	e.mu.Lock()
	n := len(e.executionWatches)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("terminal run retained %d cancellation watches", n)
	}
}

func TestSchedulerV04ContextReplacementRetiresOldSegment(t *testing.T) {
	e, _, st, r := schedulerV04Fixture(t)
	old, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	next, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()
	e.rootContexts[r.ID] = old
	e.syncExecutionWatchesLocked(st.Runs)
	r.ExecutionEpoch++
	r.SegmentID = "new-segment"
	st.Runs[r.ID] = r
	e.rootContexts[r.ID] = next
	e.syncExecutionWatchesLocked(st.Runs)
	cancelOld()
	select {
	case <-e.schedulerWake:
		t.Fatal("retired context still registered")
	case <-time.After(20 * time.Millisecond):
	}
	cancelNext()
	select {
	case <-e.schedulerWake:
	case <-time.After(time.Second):
		t.Fatal("replacement context cancellation lost")
	}
	r.State = Cancelled
	st.Runs[r.ID] = r
	e.syncExecutionWatchesLocked(st.Runs)
	if len(e.executionWatches) != 0 {
		t.Fatal("terminal watcher not released")
	}
}

func TestSchedulerV04ReliableStopMailboxMergesCancelOverPause(t *testing.T) {
	e, store, st, r := schedulerV04Fixture(t)
	r.State = Running
	st.Runs[r.ID] = r
	c := newController(e, context.Background(), r)
	cancelledIO := false
	c.ioCancel = func() { cancelledIO = true }
	e.controllers[r.ID] = c
	st.StopIntents[r.ID] = "pause"
	schedulerV04Save(t, e, st)
	before := store.updates.Load()
	if err := e.schedule(); err != nil {
		t.Fatal(err)
	}
	if store.updates.Load() != before {
		t.Fatal("control delivery wrote a no-op full state")
	}
	st.StopIntents[r.ID] = "cancel"
	schedulerV04Save(t, e, st)
	if err := e.schedule(); err != nil {
		t.Fatal(err)
	}
	// The actor was not receiving during either schedule, and the wake channel
	// was already full. A single receive must nevertheless observe cancellation.
	select {
	case <-c.controlWake:
	default:
		t.Fatal("busy actor lost durable stop notification")
	}
	if err := c.receiveControlWake(); err != nil {
		t.Fatal(err)
	}
	if c.stop != "cancel" || !cancelledIO || !c.run.CancellationRequested {
		t.Fatalf("mailbox lost cancel upgrade: stop=%s run=%+v", c.stop, c.run)
	}
}

func TestSchedulerV04NearestWaitDeadlineAndSubtreeUnion(t *testing.T) {
	st, root, a, b, now := budgetTestTree(t, Budget{ActiveDuration: 10 * time.Second, Deadline: time.Unix(1700000020, 0)})
	e := &Engine{}
	if got := e.nextSchedulerTime(st, now); !got.Equal(now.Add(10 * time.Second)) {
		t.Fatalf("active ancestor timer=%s", got)
	}
	st.Waits[root.ID] = WaitRecord{RunID: root.ID, Deadline: now.Add(2 * time.Second)}
	if got := e.nextSchedulerTime(st, now); !got.Equal(now.Add(2 * time.Second)) {
		t.Fatalf("nearest wait timer=%s", got)
	}
	delete(st.Waits, root.ID)
	a.State = Suspended
	b.State = Suspended
	st.Runs[a.ID] = a
	st.Runs[b.ID] = b
	budgetRefreshActivity(&st, now)
	if got := e.nextSchedulerTime(st, now); !got.Equal(root.Budget.Deadline) {
		t.Fatalf("idle Waiting must retain absolute but not active timer: %s", got)
	}
}
