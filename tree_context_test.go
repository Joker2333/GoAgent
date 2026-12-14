package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

func treeContextText(req ModelRequest) (string, int) {
	var text string
	n := 0
	for _, m := range req.Messages {
		if m.Origin == "host_tree_context" {
			if m.Role != "user" {
				return "wrong role", -1
			}
			text += m.Text
			n++
		}
	}
	return text, n
}

func TestTreeContextLatestOverlayIncludesNewbornFirstRequest(t *testing.T) {
	leaf := orchestrationV02Leaf()
	leaf.Context = DefaultContextPolicy()
	leaf.Context.RequireProtocolEstimator = true
	root := orchestrationV02Root(AgentRef{leaf.ID, leaf.Version})
	root.Context = leaf.Context
	gate, release := orchestrationV02Gate(t)
	entered := make(chan ModelRequest, 1)
	var calls, leafCalls atomic.Int32
	main := ModelFunc(func(ctx context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if calls.Add(1) == 1 {
			entered <- req
			orchestrationV02WaitGate(ctx, gate)
			return orchestrationV02Response(orchestrationV02Call("newborn", "spawn_agent", SpawnSpec{Role: AgentRef{leaf.ID, leaf.Version}, Task: "born after latest summary"})), nil
		}
		text, n := treeContextText(req)
		if n != 1 || !strings.Contains(text, "latest-29") {
			return ModelResponse{}, fmt.Errorf("current parent context absent/stale: n=%d %s", n, text)
		}
		return orchestrationV02Final("latest summary considered"), nil
	})
	worker := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		leafCalls.Add(1)
		text, n := treeContextText(req)
		if n != 1 || !strings.Contains(text, "latest-29") || strings.Contains(text, "latest-28") {
			return ModelResponse{}, fmt.Errorf("newborn first request context absent/stale n=%d %s", n, text)
		}
		return orchestrationV02Final("newborn saw summary"), nil
	})
	var estimatesWithHost atomic.Int32
	estimator, err := NewProtocolTokenEstimator("summary-accounting-v1", map[string]string{"root": "offline-v1", "leaf": "offline-v1"}, TokenEstimatorFunc(func(req ModelRequest) (int64, error) {
		if _, n := treeContextText(req); n > 0 {
			estimatesWithHost.Add(1)
		}
		return (ByteTokenEstimator{}).Estimate(req)
	}))
	if err != nil {
		t.Fatal(err)
	}
	caps := map[string]ModelCapabilities{"root": {ContextWindowTokens: 1 << 20, MaxOutputTokens: 512, ProtocolFingerprint: "offline-v1"}, "leaf": {ContextWindowTokens: 1 << 20, MaxOutputTokens: 512, ProtocolFingerprint: "offline-v1"}}
	e, s := orchestrationV02Engine(t, EngineConfig{EngineConfigV02: EngineConfigV02{TokenEstimator: estimator, ModelCapabilities: caps}, Models: map[string]Model{"root": main, "leaf": worker}}, root, leaf)
	h := start(t, s, Input{Goal: "bounded host summary", Budget: orchestrationV02Budget()})
	frozen := orchestrationV02Receive(t, entered, "first frozen parent request")
	if _, n := treeContextText(frozen); n != 0 {
		t.Fatal("pre-summary frozen request unexpectedly contains a future value")
	}
	for i := 0; i < 30; i++ {
		if err := e.SetTreeContext(context.Background(), h.RunID(), testScope, "summary", fmt.Sprintf("latest-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	st := orchestrationV02Snapshot(t, e)
	if len(st.TreeContexts[h.RunID()]) != 1 || len(st.Runs[h.RunID()].Messages) != 1 || calls.Load() != 1 {
		t.Fatal("summary replacement appended canonical history or restarted model")
	}
	if _, n := treeContextText(frozen); n != 0 {
		t.Fatal("frozen request mutated after host update")
	}
	if err := e.SetTreeContext(context.Background(), h.RunID(), Scope{Namespace: "wrong", Subject: "scope"}, "summary", "leak"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scope bypass: %v", err)
	}
	release()
	b := await(t, h)
	if b.Run.State != Completed || leafCalls.Load() != 1 || estimatesWithHost.Load() < 2 {
		t.Fatalf("summary path %s/%s %v leaf=%d counted=%d", b.Run.State, b.Run.Reason, b.Run.Result.Error, leafCalls.Load(), estimatesWithHost.Load())
	}
	st = orchestrationV02Snapshot(t, e)
	for _, r := range st.Runs {
		for _, m := range r.Messages {
			if m.Origin == "host_tree_context" {
				t.Fatal("ephemeral summary leaked into growing canonical transcript")
			}
		}
	}
	for _, q := range st.Requests {
		if q.Request.ID == frozen.ID {
			continue
		}
		if text, n := treeContextText(q.Request); n != 1 || !strings.Contains(text, "latest-29") {
			t.Fatalf("durable request snapshot lost host overlay: %s", text)
		}
		estimated, err := estimator.Estimate(q.Request)
		if err != nil || estimated != q.EstimatedInputTokens {
			t.Fatalf("actual overlay unmetered: estimated=%d ledger=%d err=%v", estimated, q.EstimatedInputTokens, err)
		}
	}
	orchestrationV02AssertBudget(t, st, h.RunID())
}

func TestTreeContextBoundsIdempotencyDeletionAndPause(t *testing.T) {
	entered := make(chan struct{}, 1)
	model := ModelFunc(func(ctx context.Context, _ ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return ModelResponse{}, ctx.Err()
	})
	e, s := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, orchestrationV02Root())
	h := start(t, s, Input{Goal: "paused summary", Budget: orchestrationV02Budget()})
	orchestrationV02Receive(t, entered, "active model")
	if err := e.RequestPause(context.Background(), h.RunID()); err != nil {
		t.Fatal(err)
	}
	b := await(t, h)
	if b.Run.State != Suspended || b.Run.Reason != ReasonPause {
		t.Fatalf("pause=%s/%s", b.Run.State, b.Run.Reason)
	}
	before := orchestrationV02Snapshot(t, e)
	for i := 0; i < treeContextMaxSlots; i++ {
		if err := e.SetTreeContext(context.Background(), h.RunID(), testScope, fmt.Sprintf("slot-%d", i), "evidence"); err != nil {
			t.Fatal(err)
		}
	}
	st := orchestrationV02Snapshot(t, e)
	events := len(st.Events)
	if err := e.SetTreeContext(context.Background(), h.RunID(), testScope, "slot-0", "evidence"); err != nil {
		t.Fatal(err)
	}
	if got := len(orchestrationV02Snapshot(t, e).Events); got != events {
		t.Fatal("idempotent replacement appended audit events")
	}
	for _, tc := range []struct{ key, text string }{{"overflow", "evidence"}, {strings.Repeat("x", 129), "evidence"}, {"slot-0", strings.Repeat("x", treeContextMaxTextBytes+1)}, {" leading", "evidence"}} {
		if err := e.SetTreeContext(context.Background(), h.RunID(), testScope, tc.key, tc.text); err == nil {
			t.Fatalf("invalid slot admitted: %q len=%d", tc.key, len(tc.text))
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.SetTreeContext(ctx, h.RunID(), testScope, "slot-0", "cancelled update"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	st = orchestrationV02Snapshot(t, e)
	if st.Runs[h.RunID()].State != Suspended || st.Runs[h.RunID()].Counters.ModelRequests != before.Runs[h.RunID()].Counters.ModelRequests || len(st.Runs[h.RunID()].Messages) != len(before.Runs[h.RunID()].Messages) {
		t.Fatal("setting summary continued suspension or grew history")
	}
	st.TreeContexts[h.RunID()]["slot-0"] = "mutated read"
	if got := orchestrationV02Snapshot(t, e).TreeContexts[h.RunID()]["slot-0"]; got != "evidence" {
		t.Fatal("tree context map aliases Store.Load")
	}
	for i := 0; i < treeContextMaxSlots; i++ {
		if err := e.SetTreeContext(context.Background(), h.RunID(), testScope, fmt.Sprintf("slot-%d", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := orchestrationV02Snapshot(t, e).TreeContexts; got != nil {
		t.Fatalf("delete retained stale slots: %+v", got)
	}
}
