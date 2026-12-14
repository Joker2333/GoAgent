package agent

import (
	"context"
	"testing"
)

func TestV07ProtectedFloorPausesWithoutWastingSummary(t *testing.T) {
	s, p := contextV06Fixture(4)
	p.DiagnoseProtectedFloor = true
	fixed, floor, err := protectedContextFloor(s, p)
	if err != nil || fixed != 500 || floor != 1900 {
		t.Fatalf("floor %d/%d %v", fixed, floor, err)
	}
	c, _, _ := contextTestController(t, "")
	r := c.run
	r.Messages = clone(s.Messages)
	r.Definition.Context = p
	r.Operations = nil
	c.engine.cfg.TokenEstimator = s.Estimator
	c.engine.cfg.ModelCapabilities["main"] = ModelCapabilities{ContextWindowTokens: 1600, MaxOutputTokens: 100, ProtocolFingerprint: "floor-test"}
	st, _ := c.state()
	st.Runs[r.ID] = r
	st.Compactions = map[string]CompactionRecord{}
	for id, state := range s.OperationStates {
		op := Operation{ID: id, RunID: r.ID, Scope: r.Scope, State: state, Observed: true}
		st.Operations[id] = op
		r.Operations = append(r.Operations, id)
	}
	st.Runs[r.ID] = r
	c.run = r
	if err := c.engine.cfg.Store.Update(context.Background(), func(out *State) error { *out = st; return nil }); err != nil {
		t.Fatal(err)
	}
	req := s.Request
	req.Messages = clone(r.Messages)
	before := digest(r.Messages)
	handled, err := c.prepareMainContext(&req)
	if err != nil || !handled || c.inflight || c.run.State != Suspended || c.run.Diagnostic.Code != "protected_context_capacity" || c.run.Diagnostic.CapacityTokens != 1400 || c.run.Diagnostic.ProtectedTokens != 1900 || c.run.CompactionAttempts != 0 || digest(c.run.Messages) != before {
		t.Fatalf("bad feasibility protection handled=%v err=%v run=%+v", handled, err, c.run)
	}
}

type v07LowYieldPlanner struct{ estimate int64 }

func (m v07LowYieldPlanner) Plan(s ContextSnapshot, p ContextPolicy) (ContextPlan, error) {
	return ContextPlan{Action: "compact", Messages: clone(s.Messages), EstimatedInputTokens: m.estimate, CapacityTokens: 1000, Compaction: &CompactionInput{}}, nil
}
func TestV07LowYieldDoesNotPermitAnOverCapacityRequest(t *testing.T) {
	for _, estimate := range []int64{900, 1100} {
		c, _, _ := contextTestController(t, "")
		r := c.run
		r.ContextViewID = "view"
		r.Definition.Context.MinSavingsPercent = 5
		r.CompactionAttempts = r.Definition.Context.MaxRequestsPerRun
		st, _ := c.state()
		st.Runs[r.ID] = r
		st.ContextViews["view"] = ContextView{ID: "view", RunID: r.ID, Scope: r.Scope, Revision: 1}
		cycle := string(c.segment) + ":initial"
		st.Compactions = map[string]CompactionRecord{"last": {RunID: r.ID, CycleID: cycle, Status: "committed", ViewID: "view", EstimatedBeforeTokens: 1000, EstimatedAfterTokens: 990}}
		c.run = r
		c.engine.cfg.ContextManager = v07LowYieldPlanner{estimate}
		if err := c.engine.cfg.Store.Update(context.Background(), func(out *State) error { *out = st; return nil }); err != nil {
			t.Fatal(err)
		}
		req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512}
		handled, err := c.prepareMainContext(&req)
		if err != nil {
			t.Fatal(err)
		}
		if estimate <= 1000 {
			if handled || c.run.State != Running {
				t.Fatal("chased low yield target", c.run)
			}
		} else {
			if !handled || c.run.State != Suspended || c.run.Diagnostic.Code != "summary_request_limit" {
				t.Fatal("overcapacity skipped protection", c.run)
			}
		}
	}
}
