package agent

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func budgetTestTree(t *testing.T, limit Budget) (State, Run, Run, Run, time.Time) {
	t.Helper()
	st := NewState()
	now := time.Unix(1700000000, 0).UTC()
	root := Run{ID: "budget-root", State: Waiting, Budget: limit, RunV02: RunV02{RootRunID: "budget-root", ExecutionEpoch: 1}}
	a := Run{ID: "budget-a", State: Running, Budget: limit, RunV02: RunV02{RootRunID: root.ID, ParentRunID: root.ID, ExecutionEpoch: 1}}
	b := a
	b.ID = "budget-b"
	for _, r := range []Run{root, a, b} {
		st.Runs[r.ID] = r
		initBudgetAccount(&st, r, now)
	}
	budgetRefreshActivity(&st, now)
	return st, root, a, b, now
}

func budgetTestAdmit(st *State, r Run, id string, input int64, output int, now time.Time) error {
	return budgetAdmitRequest(st, r, ModelRequest{ID: RequestID(id), RunID: r.ID, MaxOutputTokens: output}, input, now)
}

func TestBudgetV02LastBudgetContendedInsideStore(t *testing.T) {
	st, root, a, b, now := budgetTestTree(t, Budget{ModelRequests: 1, Tokens: 10})
	store := NewMemoryStore()
	defer store.Close()
	if err := store.Update(context.Background(), func(s *State) error { *s = st; return nil }); err != nil {
		t.Fatal(err)
	}
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i, r := range []Run{a, b} {
		wg.Add(1)
		go func(i int, r Run) {
			defer wg.Done()
			id := []string{"last-a", "last-b"}[i]
			err := store.Update(context.Background(), func(s *State) error { return budgetTestAdmit(s, r, id, 6, 4, now) })
			if err == nil {
				admitted.Add(1)
			}
		}(i, r)
	}
	wg.Wait()
	got, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Load() != 1 || got.BudgetAccounts[root.ID].Counters.ModelRequests != 1 || got.BudgetAccounts[root.ID].ReservedTokens != 10 || len(got.Reservations) != 1 {
		t.Fatalf("non-atomic last budget: %+v", got.BudgetAccounts)
	}
	for _, r := range got.Runs {
		if r.Counters != (Counters{}) {
			t.Fatalf("local counters changed: %+v", r)
		}
	}
	if len(got.Requests) != 0 {
		t.Fatal("budget helper persisted request records")
	}
}

func TestBudgetV02LocalAndAncestorCaps(t *testing.T) {
	st, root, a, b, now := budgetTestTree(t, Budget{ModelRequests: 3, ToolOperations: 3, Tokens: 20})
	a.Budget.ModelRequests = 1
	st.Runs[a.ID] = a
	aa := st.BudgetAccounts[a.ID]
	aa.Limit = a.Budget
	st.BudgetAccounts[a.ID] = aa
	if err := budgetTestAdmit(&st, a, "a1", 2, 2, now); err != nil {
		t.Fatal(err)
	}
	before := clone(st)
	if err := budgetTestAdmit(&st, a, "a2", 2, 2, now); err == nil {
		t.Fatal("local cap bypassed")
	}
	if !reflect.DeepEqual(before, clone(st)) {
		t.Fatal("rejected admission mutated state")
	}
	if err := budgetTestAdmit(&st, b, "b1", 8, 8, now); err != nil {
		t.Fatal(err)
	}
	if err := budgetTestAdmit(&st, b, "b2", 0, 1, now); err == nil {
		t.Fatal("ancestor token cap bypassed")
	}
	if st.BudgetAccounts[root.ID].ReservedTokens != 20 {
		t.Fatal("incorrect shared reservation")
	}
}

func TestBudgetV02KnownUnknownOverrunAndDuplicateSettlement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		usage            Usage
		reserved         int64
		unknown, overrun bool
	}{
		{"known", Usage{InputTokens: 3, OutputTokens: 2}, 0, false, false},
		{"unknown_partial", Usage{InputTokens: 3, Unknown: true}, 7, true, false},
		{"known_above_estimate", Usage{InputTokens: 8, OutputTokens: 9}, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, root, a, _, now := budgetTestTree(t, Budget{ModelRequests: 5, Tokens: 12})
			if err := budgetTestAdmit(&st, a, "req", 5, 5, now); err != nil {
				t.Fatal(err)
			}
			if err := budgetSettleRequest(&st, a, "req", tc.usage); err != nil {
				t.Fatal(err)
			}
			for _, id := range []RunID{root.ID, a.ID} {
				got := st.BudgetAccounts[id]
				if got.Counters.Usage != tc.usage || got.ReservedTokens != tc.reserved || got.UnknownExposure != tc.unknown || got.Overrun != tc.overrun {
					t.Fatalf("unexpected account: %+v", got)
				}
			}
			if st.Runs[a.ID].Counters != (Counters{}) {
				t.Fatal("settlement changed local counters")
			}
			before := clone(st)
			if err := budgetSettleRequest(&st, a, "req", Usage{InputTokens: 999}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, clone(st)) {
				t.Fatal("duplicate settlement changed ledger")
			}
			if tc.unknown || tc.overrun {
				if err := budgetTestAdmit(&st, a, "next", 0, 1, now); err == nil {
					t.Fatal("unsafe follow-up admitted")
				}
			}
		})
	}
}

func TestBudgetV02StopDoesNotReleaseUnknown(t *testing.T) {
	st, root, a, _, now := budgetTestTree(t, Budget{Tokens: 100})
	if err := budgetTestAdmit(&st, a, "req", 10, 20, now); err != nil {
		t.Fatal(err)
	}
	st.StopIntents[root.ID] = "cancel"
	if err := budgetSettleRequest(&st, a, "req", Usage{Unknown: true}); err != nil {
		t.Fatal(err)
	}
	if st.BudgetAccounts[root.ID].ReservedTokens != 30 || !st.BudgetAccounts[root.ID].UnknownExposure {
		t.Fatal("stopping refunded unknown exposure")
	}
	if err := budgetTestAdmit(&st, a, "next", 0, 1, now); err == nil {
		t.Fatal("stopped tree admitted")
	}
}

func TestBudgetV02NegativeAndOverflowAreAtomic(t *testing.T) {
	for _, tc := range []struct {
		input  int64
		output int
	}{{-1, 1}, {1, -1}, {math.MaxInt64, 1}} {
		st, _, a, _, now := budgetTestTree(t, Budget{})
		before := clone(st)
		if err := budgetTestAdmit(&st, a, "bad", tc.input, tc.output, now); err == nil {
			t.Fatal("invalid reserve admitted")
		}
		if !reflect.DeepEqual(before, clone(st)) {
			t.Fatal("invalid reserve changed state")
		}
	}
	for _, usage := range []Usage{{InputTokens: -1}, {OutputTokens: -1}, {InputTokens: math.MaxInt64, OutputTokens: 1}} {
		st, _, a, _, now := budgetTestTree(t, Budget{})
		if err := budgetTestAdmit(&st, a, "ok", 1, 1, now); err != nil {
			t.Fatal(err)
		}
		before := clone(st)
		if err := budgetSettleRequest(&st, a, "ok", usage); err == nil {
			t.Fatal("invalid usage settled")
		}
		if !reflect.DeepEqual(before, clone(st)) {
			t.Fatal("invalid usage changed state")
		}
	}
	st, root, a, _, now := budgetTestTree(t, Budget{})
	if err := budgetTestAdmit(&st, a, "ok", 1, 0, now); err != nil {
		t.Fatal(err)
	}
	acct := st.BudgetAccounts[root.ID]
	acct.Counters.Usage.InputTokens = math.MaxInt64
	st.BudgetAccounts[root.ID] = acct
	before := clone(st)
	if err := budgetSettleRequest(&st, a, "ok", Usage{InputTokens: 1}); err == nil {
		t.Fatal("cumulative overflow accepted")
	}
	if !reflect.DeepEqual(before, clone(st)) {
		t.Fatal("ancestor overflow partially settled leaf")
	}
}

func TestBudgetV02OperationReceiptAndAllCaps(t *testing.T) {
	st, root, a, b, _ := budgetTestTree(t, Budget{ModelRequests: 3, ToolOperations: 1, Tokens: 10})
	if err := budgetAdmitOperation(&st, a, "op", true); err != nil {
		t.Fatal(err)
	}
	before := clone(st)
	if err := budgetAdmitOperation(&st, a, "op", true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, clone(st)) {
		t.Fatal("duplicate operation double charged")
	}
	if err := budgetAdmitOperation(&st, b, "other", false); err == nil {
		t.Fatal("ancestor operation cap bypassed")
	}
	if st.BudgetAccounts[root.ID].Counters.ToolOperations != 1 || st.BudgetAccounts[a.ID].ControlOperations != 1 {
		t.Fatal("incorrect operation accounting")
	}
	if err := budgetAdmitOperation(&st, a, "op", false); err == nil {
		t.Fatal("operation kind conflict accepted")
	}
	for _, field := range []string{"requests", "tokens", "control"} {
		st, root, a, _, _ := budgetTestTree(t, Budget{ModelRequests: 1, Tokens: 1})
		acct := st.BudgetAccounts[root.ID]
		switch field {
		case "requests":
			acct.Counters.ModelRequests = 1
		case "tokens":
			acct.ReservedTokens = 1
		case "control":
			root.Definition.Delegation.MaxControlOps = 1
			st.Runs[root.ID] = root
			acct.ControlOperations = 1
		}
		st.BudgetAccounts[root.ID] = acct
		if err := budgetAdmitOperation(&st, a, "blocked", true); err == nil {
			t.Fatalf("%s cap bypassed", field)
		}
	}
}

func TestBudgetV02InheritanceZeroDoesNotNormalize(t *testing.T) {
	parent := Budget{ModelRequests: 2, ToolOperations: 3, Tokens: 42, ActiveDuration: time.Second, Deadline: time.Unix(1700000100, 0), RequestTimeout: time.Millisecond, ToolTimeout: 2 * time.Millisecond}
	got, err := inheritBudget(parent, Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if got != parent {
		t.Fatalf("zero child reset defaults: %+v", got)
	}
	got, err = inheritBudget(Budget{}, Budget{})
	if err != nil || got != (Budget{}) {
		t.Fatal("unlimited parent changed")
	}
	for _, child := range []Budget{{ModelRequests: 3}, {ToolOperations: 4}, {Tokens: 43}, {ActiveDuration: 2 * time.Second}, {RequestTimeout: 2 * time.Millisecond}, {ToolTimeout: 3 * time.Millisecond}, {Deadline: parent.Deadline.Add(time.Second)}, {Tokens: -1}} {
		if _, err := inheritBudget(parent, child); err == nil {
			t.Fatalf("expanded/negative child accepted: %+v", child)
		}
	}
}

func TestBudgetV02ActivityIsSubtreeUnion(t *testing.T) {
	st, root, a, b, now := budgetTestTree(t, Budget{ActiveDuration: 10 * time.Second, Deadline: time.Unix(1700000020, 0)})
	budgetRefreshActivity(&st, now.Add(3*time.Second))
	if got := st.BudgetAccounts[root.ID].Counters.ActiveDuration; got != 3*time.Second {
		t.Fatalf("parallel durations summed: %s", got)
	}
	a.State = Suspended
	st.Runs[a.ID] = a
	budgetRefreshActivity(&st, now.Add(3*time.Second))
	budgetRefreshActivity(&st, now.Add(5*time.Second))
	if got := st.BudgetAccounts[root.ID].Counters.ActiveDuration; got != 5*time.Second {
		t.Fatalf("waiting parent lost running child: %s", got)
	}
	b.State = Suspended
	st.Runs[b.ID] = b
	budgetRefreshActivity(&st, now.Add(5*time.Second))
	budgetRefreshActivity(&st, now.Add(9*time.Second))
	if got := st.BudgetAccounts[root.ID].Counters.ActiveDuration; got != 5*time.Second {
		t.Fatalf("paused tree charged: %s", got)
	}
	if got := budgetRemainingDuration(st, b, now.Add(9*time.Second)); got != 5*time.Second {
		t.Fatalf("wrong ancestor remaining: %s", got)
	}
	if !budgetTimeExceeded(st, a, now.Add(20*time.Second)) {
		t.Fatal("absolute deadline paused")
	}
	b.State = Running
	st.Runs[b.ID] = b
	budgetRefreshActivity(&st, now.Add(9*time.Second))
	if !budgetTimeExceeded(st, b, now.Add(14*time.Second)) {
		t.Fatal("uncheckpointed active time ignored")
	}
	// A regressing clock neither refunds duration nor moves the tick backwards.
	budgetRefreshActivity(&st, now.Add(8*time.Second))
	if st.BudgetAccounts[root.ID].LastTick != now.Add(9*time.Second) {
		t.Fatal("backwards tick")
	}
}

func TestBudgetV02UpgradePreservesSideEffectIdentityAndUnknown(t *testing.T) {
	run := Run{ID: "old", SessionID: "session", State: Suspended, SegmentID: "segment", Checkpoint: 7, Reason: ReasonReconcile, Pending: &PendingRequest{ID: "approval-request", Kind: ReasonReconcile, OperationID: "op"}, Budget: Budget{Tokens: 100}, Counters: Counters{ModelRequests: 2, ToolOperations: 1, Usage: Usage{InputTokens: 4, Unknown: true}, ActiveDuration: time.Second}, Messages: []Message{{Role: "user", Text: "same"}, {Role: "user", Text: "same"}}, Operations: []OperationID{"op"}, RequestIDs: []RequestID{"known", "pending"}}
	op := Operation{ID: "op", RunID: run.ID, SegmentID: run.SegmentID, State: Unknown, Effect: NonIdempotent, IdempotencyKey: "do-not-change", Digest: "approved-digest", Attempts: []string{"attempt"}, Approval: &Approval{RequestID: "approval-request", OperationID: "op", Digest: "approved-digest", Subject: "host"}, Result: ToolResult{Unknown: true}}
	st := State{Runs: map[RunID]Run{run.ID: run}, Operations: map[OperationID]Operation{"op": op}, Sessions: map[string]SessionRecord{"session": {ID: "session", Messages: clone(run.Messages)}}, Requests: map[RequestID]RequestRecord{
		"known":   {Request: ModelRequest{ID: "known", RunID: run.ID, MaxOutputTokens: 10, Purpose: "main", Messages: clone(run.Messages)}, EstimatedInputTokens: 2, UsageSettled: true, Response: ModelResponse{Usage: Usage{InputTokens: 4}}},
		"pending": {Request: ModelRequest{ID: "pending", RunID: run.ID, MaxOutputTokens: 10}, EstimatedInputTokens: 3, Status: "in_flight"},
	}}
	original := clone(st)
	if err := UpgradeState(&st); err != nil {
		t.Fatal(err)
	}
	got := st.Runs[run.ID]
	if got.RootRunID != run.ID || got.ExecutionEpoch != 1 || got.State != run.State || got.SegmentID != run.SegmentID || got.Checkpoint != 7 || !reflect.DeepEqual(got.Pending, run.Pending) || !reflect.DeepEqual(st.Operations["op"], op) {
		t.Fatal("migration rewrote recovery/side-effect identity")
	}
	if got.Messages[0].ID == "" || got.Messages[0].ID == got.Messages[1].ID || st.Sessions["session"].Messages[0].ID != got.Messages[0].ID || st.Requests["known"].Request.Messages[1].ID != got.Messages[1].ID {
		t.Fatal("message provenance identity unstable or text deduplicated")
	}
	acct := st.BudgetAccounts[run.ID]
	if acct.Counters != run.Counters || acct.ReservedTokens != 13 || !acct.UnknownExposure || acct.Active {
		t.Fatalf("legacy exposure lost: %+v", acct)
	}
	if st.Requests["pending"].Status != "in_flight" || st.Reservations["pending"].Settled || st.Reservations["pending"].Remaining != 13 {
		t.Fatal("upgrade performed recovery or dropped in-flight reservation")
	}
	before := clone(st)
	if err := UpgradeState(&st); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, clone(st)) {
		t.Fatal("upgrade not idempotent")
	}
	if err := UpgradeState(&original); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(clone(original), clone(st)) {
		t.Fatal("migration identities nondeterministic")
	}
	if err := budgetAdmitOperation(&st, got, "op", false); err != nil {
		t.Fatal(err)
	}
	if st.BudgetAccounts[run.ID].Counters.ToolOperations != 1 {
		t.Fatal("legacy operation double charged")
	}
}

func TestBudgetV02UpgradePreservesV2MapsAndSubtreeCounters(t *testing.T) {
	st, root, a, b, now := budgetTestTree(t, Budget{ModelRequests: 4, Tokens: 100})
	st.StopIntents[root.ID] = "pause"
	st.WakeIntents[a.ID] = WakeIntent{RunID: a.ID, Epoch: 9}
	st.Commands["command"] = CommandReceipt{Digest: "receipt"}
	st.Grants["grant"] = CapabilityGrant{ID: "grant"}
	st.StopIntents = map[RunID]string{}
	if err := budgetTestAdmit(&st, a, "a", 2, 3, now); err != nil {
		t.Fatal(err)
	}
	if err := budgetSettleRequest(&st, a, "a", Usage{InputTokens: 2}); err != nil {
		t.Fatal(err)
	}
	st.StopIntents[root.ID] = "pause"
	before := clone(st)
	if err := UpgradeState(&st); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, clone(st)) {
		t.Fatal("complete v2 budget/maps overwritten")
	}
	// Rebuild a missing subtree account from local counters and existing ledger.
	st, root, a, b, _ = budgetTestTree(t, Budget{Tokens: 100})
	a.Counters = Counters{ModelRequests: 1, Usage: Usage{InputTokens: 2}, ActiveDuration: 3 * time.Second}
	st.Runs[a.ID] = a
	b.Counters = Counters{ModelRequests: 2, Usage: Usage{OutputTokens: 4}, ActiveDuration: 5 * time.Second}
	st.Runs[b.ID] = b
	st.BudgetAccounts = nil
	if err := UpgradeState(&st); err != nil {
		t.Fatal(err)
	}
	acct := st.BudgetAccounts[root.ID]
	if acct.Counters.ModelRequests != 3 || acct.Counters.Usage.InputTokens != 2 || acct.Counters.Usage.OutputTokens != 4 || acct.Counters.ActiveDuration != 5*time.Second {
		t.Fatalf("subtree reconstruction wrong: %+v", acct)
	}
}

func TestBudgetV02UpgradeUnknownSettledReservationAndAtomicError(t *testing.T) {
	st, _, a, _, _ := budgetTestTree(t, Budget{Tokens: 50})
	st.BudgetAccounts = nil
	st.Requests["unknown"] = RequestRecord{Request: ModelRequest{ID: "unknown", RunID: a.ID, MaxOutputTokens: 8}, EstimatedInputTokens: 2, UsageSettled: true, Response: ModelResponse{Usage: Usage{InputTokens: 3, Unknown: true}}}
	if err := UpgradeState(&st); err != nil {
		t.Fatal(err)
	}
	if res := st.Reservations["unknown"]; !res.Settled || !res.Unknown || res.Remaining != 7 {
		t.Fatalf("unknown exposure refunded: %+v", res)
	}
	if st.BudgetAccounts[a.ID].Counters.Usage.InputTokens != 3 || !st.BudgetAccounts[a.ID].UnknownExposure {
		t.Fatal("known portion of unknown usage lost")
	}
	bad := State{Runs: map[RunID]Run{"bad": {ID: "bad", Budget: Budget{Tokens: -1}}}}
	before, _ := json.Marshal(bad)
	if err := UpgradeState(&bad); err == nil {
		t.Fatal("bad legacy state accepted")
	}
	after, _ := json.Marshal(bad)
	if string(before) != string(after) {
		t.Fatal("failed migration changed original state")
	}
}
