package agent

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

var errCapabilityTerminalCommit = errors.New("injected capability terminal commit failure")

type capabilityRollbackStore struct {
	Store
	kind string
	fail atomic.Bool
}

func (s *capabilityRollbackStore) Update(ctx context.Context, fn func(*State) error) error {
	return s.Store.Update(ctx, func(st *State) error {
		before := len(st.Events)
		if err := fn(st); err != nil {
			return err
		}
		for _, ev := range st.Events[before:] {
			if ev.Kind == s.kind && s.fail.CompareAndSwap(true, false) {
				return errCapabilityTerminalCommit
			}
		}
		return nil
	})
}

func TestCapabilityVerifiedOnlyFromKernelVerdict(t *testing.T) {
	root := orchestrationV02Root()
	root.Supervision = FinalSupervision
	root.SupervisorModel = "supervisor"
	var verifies atomic.Int32
	verifier := VerifierFunc(func(_ context.Context, b EvidenceBundle) (Verdict, error) {
		verifies.Add(1)
		if b.Final != `{"delivery":{"produces":["k"]}}` {
			t.Errorf("verifier missing actual final: %q", b.Final)
		}
		return Verdict{Kind: Pass, Reason: "trusted deterministic host verification passed"}, nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ResultAdapter: capabilityJSONAdapter}, Models: map[string]Model{"root": finalModel(`{"delivery":{"produces":["k"]}}`), "supervisor": finalModel("independent supervisor registration")}, Verifier: verifier}, root)
	h := start(t, s, Input{Goal: "verified capability", Budget: orchestrationV02Budget()})
	b := await(t, h)
	st := orchestrationV02Snapshot(t, e)
	if b.Run.State != Completed || b.Run.Result.Verification != "verified" || verifies.Load() != 1 || len(st.Capabilities["k"]) != 1 || !st.Capabilities["k"][0].Verified {
		t.Fatalf("kernel verification lost %+v %+v verifies=%d", b.Run.Result, st.Capabilities, verifies.Load())
	}
}

func TestCapabilityFinishAtomicRollback(t *testing.T) {
	store := &capabilityRollbackStore{Store: NewMemoryStore(), kind: "run_completed"}
	store.fail.Store(true)
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{ResultAdapter: capabilityJSONAdapter}, Store: store, Models: map[string]Model{"root": finalModel(`{"delivery":{"produces":["k"]}}`)}}, orchestrationV02Root())
	h := start(t, s, Input{Goal: "rollback final and index together", Budget: orchestrationV02Budget()})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := h.AwaitBoundary(ctx); !errors.Is(err, errCapabilityTerminalCommit) {
		t.Fatalf("did not surface failed commit: %v", err)
	}
	st := orchestrationV02Snapshot(t, e)
	if st.Runs[h.RunID()].State.Terminal() || len(st.Capabilities) != 0 || st.Sessions[s.ID()].ActiveRun != h.RunID() {
		t.Fatalf("partial terminal commit: state=%s caps=%+v", st.Runs[h.RunID()].State, st.Capabilities)
	}
	if _, exists := st.Boundaries[h.SegmentID()]; exists {
		t.Fatal("rolled back final published a boundary")
	}
}

func TestCapabilityFinishStoppedWaitAtomicRollback(t *testing.T) {
	store := &capabilityRollbackStore{Store: NewMemoryStore(), kind: "run_cancelled"}
	root := orchestrationV02Root()
	model := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return orchestrationV02Response(orchestrationV02Call("wait", "wait_capability", CapabilityWaitSpec{Requires: []string{"never"}})), nil
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Store: store, Models: map[string]Model{"root": model}}, root)
	h := start(t, s, Input{Goal: "stopped explicit capability wait", Budget: orchestrationV02Budget()})
	st := orchestrationV02Eventually(t, e, "wait controller retired", func(st State) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return st.Runs[h.RunID()].State == Waiting && e.controllers[h.RunID()] == nil
	})
	// Exercise the narrow controller callback against a real Gateway-admitted,
	// parked operation. No State injection bypasses operation identity/ownership.
	r := st.Runs[h.RunID()]
	w := st.Waits[r.ID]
	c := newController(e, context.Background(), r)
	result := Result{Text: "partial evidence", Completeness: "partial", Verification: "unverified", Produces: []string{" K ", "k"}}
	store.fail.Store(true)
	if err := c.finishStoppedWait(Cancelled, ReasonCancel, result); !errors.Is(err, errCapabilityTerminalCommit) {
		t.Fatalf("rollback not surfaced: %v", err)
	}
	rolled := orchestrationV02Snapshot(t, e)
	if !reflect.DeepEqual(rolled.Waits[r.ID], w) || rolled.Operations[w.OperationID].State != InFlight || rolled.Runs[r.ID].State != Waiting || len(rolled.Capabilities) != 0 {
		t.Fatal("stopped-wait transaction partially published")
	}
	if err := c.finishStoppedWait(Cancelled, ReasonCancel, result); err != nil {
		t.Fatal(err)
	}
	done := orchestrationV02Snapshot(t, e)
	op := done.Operations[w.OperationID]
	if done.Runs[r.ID].State != Cancelled || len(done.Waits) != 0 || len(done.Capabilities["k"]) != 1 || done.Capabilities["k"][0].Verified || op.State != FailedKnown || !op.Observed || op.Result.Error == nil || op.Result.Error.Code != "wait_cancelled" {
		t.Fatalf("stopped-wait not atomic: run=%s waits=%+v caps=%+v op=%+v", done.Runs[r.ID].State, done.Waits, done.Capabilities, op)
	}
	if err := ValidateCapabilityState(done); err != nil {
		t.Fatal(err)
	}
}
