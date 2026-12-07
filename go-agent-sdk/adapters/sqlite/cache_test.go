package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func boundaryFor(text string) agent.Boundary {
	return agent.Boundary{SegmentID: "segment", Run: agent.Run{ID: "run", Messages: []agent.Message{{Text: text, JSON: json.RawMessage(`{"value":1}`)}}}}
}

func assertNotNotified(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal("unexpected boundary notification")
	default:
	}
}

func assertNotified(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatal("missing boundary notification")
	}
}

func TestBoundaryCacheCopiesNotificationsAndClose(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	changed, cancel := s.WatchBoundary("segment")
	defer cancel()
	unrelated, stop := s.WatchBoundary("other")
	defer stop()
	var retained *agent.State
	if err := s.Update(ctx, func(state *agent.State) error {
		state.Boundaries["segment"] = boundaryFor("committed")
		retained = state
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertNotified(t, changed)
	assertNotNotified(t, unrelated)
	retained.Boundaries["segment"].Run.Messages[0].Text = "escaped callback"
	b, ok, err := s.LoadBoundary(ctx, "segment")
	if err != nil || !ok || b.Run.Messages[0].Text != "committed" {
		t.Fatalf("boundary: %+v %v %v", b, ok, err)
	}
	b.Run.Messages[0].Text = "escaped load"
	b.Run.Messages[0].JSON[0] = '!'
	b, ok, err = s.LoadBoundary(ctx, "segment")
	if err != nil || !ok || b.Run.Messages[0].Text != "committed" || string(b.Run.Messages[0].JSON) != `{"value":1}` {
		t.Fatalf("boundary was not detached: %+v %v", b, err)
	}
	if _, ok, err := s.LoadBoundary(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing boundary: %v %v", ok, err)
	}
	unchanged, stopUnchanged := s.WatchBoundary("segment")
	defer stopUnchanged()
	if err := s.Update(ctx, func(state *agent.State) error { state.NextCursor++; return nil }); err != nil {
		t.Fatal(err)
	}
	assertNotNotified(t, unchanged)
	if err := s.Update(ctx, func(state *agent.State) error { delete(state.Boundaries, "segment"); return nil }); err != nil {
		t.Fatal(err)
	}
	assertNotified(t, unchanged)
	for i := 0; i < 100; i++ {
		_, release := s.WatchBoundary("cancelled")
		release()
		release()
	}
	for _, key := range s.boundaries.Keys() {
		if key == "cancelled" {
			t.Fatal("canceled watch retained registration")
		}
	}
	cancelCtx, cancelCtxFn := context.WithCancel(ctx)
	cancelCtxFn()
	if _, _, err := s.LoadBoundary(cancelCtx, "segment"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled boundary read: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertNotified(t, unrelated)
	closed, closedCancel := s.WatchBoundary("after-close")
	closedCancel()
	assertNotified(t, closed)
	if _, _, err := s.LoadBoundary(ctx, "segment"); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("closed boundary read: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, ok, err := reopened.LoadBoundary(ctx, "segment"); err != nil || ok {
		t.Fatalf("deleted boundary resurrected: %v %v", ok, err)
	}
}

func TestBoundaryRollbackNeverPublishes(t *testing.T) {
	for _, mode := range []string{"callback", "encoding", "cancel", "panic", "sql", "duplicate cursor"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := openTest(t)
			ctx := context.Background()
			if err := s.Update(ctx, func(state *agent.State) error {
				addState(state, "baseline")
				state.Boundaries["segment"] = boundaryFor("baseline")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want, err := s.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ch, stop := s.WatchBoundary("segment")
			defer stop()
			if mode == "sql" {
				if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_snapshot BEFORE UPDATE ON state_snapshot BEGIN SELECT RAISE(ABORT, 'failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			updateCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			func() {
				defer func() {
					if value := recover(); value != nil && mode != "panic" {
						t.Fatalf("unexpected panic: %v", value)
					}
				}()
				err = s.Update(updateCtx, func(state *agent.State) error {
					state.Boundaries["segment"] = boundaryFor("uncommitted")
					switch mode {
					case "callback":
						return errors.New("callback failure")
					case "encoding":
						state.Runs["bad"] = agent.Run{Input: json.RawMessage(`{`)}
					case "cancel":
						cancel()
					case "panic":
						panic("callback failure")
					case "duplicate cursor":
						state.Events = append(state.Events, state.Events[0])
					}
					return nil
				})
				if err == nil {
					t.Fatal("failed update succeeded")
				}
			}()
			assertNotNotified(t, ch)
			got, err := s.Load(ctx)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("rollback changed cached state: %v", err)
			}
			b, ok, err := s.LoadBoundary(ctx, "segment")
			if err != nil || !ok || b.Run.Messages[0].Text != "baseline" {
				t.Fatalf("rollback changed narrow read: %+v %v", b, err)
			}
			assertProjection(t, s, want)
		})
	}
}

func TestCachedReadsDetectExternalAndSameConnectionChanges(t *testing.T) {
	for _, external := range []bool{false, true} {
		t.Run(map[bool]string{false: "same connection", true: "external connection"}[external], func(t *testing.T) {
			s, path := openTest(t)
			ctx := context.Background()
			if err := s.Update(ctx, func(state *agent.State) error { addState(state, "baseline"); return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Load(ctx); err != nil {
				t.Fatal(err)
			}
			other, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			exec := func(query string, args ...any) {
				t.Helper()
				var err error
				if external {
					_, err = other.ExecContext(ctx, query, args...)
				} else {
					_, err = s.db.ExecContext(ctx, query, args...)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			newState := agent.NewState()
			newState.NextCursor = 77
			newState.Boundaries["segment"] = boundaryFor("external")
			data, _ := json.Marshal(newState)
			exec("UPDATE state_snapshot SET snapshot=? WHERE singleton=1", data)
			b, ok, err := s.LoadBoundary(ctx, "segment")
			if err != nil || !ok || b.Run.Messages[0].Text != "external" {
				t.Fatalf("stale boundary after external commit: %+v %v", b, err)
			}
			if err := s.Update(ctx, func(state *agent.State) error {
				if state.NextCursor != 77 {
					t.Fatalf("stale update: %d", state.NextCursor)
				}
				state.NextCursor++
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := s.Load(ctx)
			if err != nil || got.NextCursor != 78 {
				t.Fatalf("external state lost: %v", err)
			}
			assertProjection(t, s, got)
			for _, bad := range []string{`null`, `{}`, `{"runs":null}`} {
				exec("UPDATE state_snapshot SET snapshot=? WHERE singleton=1", []byte(bad))
				if _, err := s.Load(ctx); err == nil {
					t.Fatal("cached Load hid corruption")
				}
				if _, _, err := s.LoadBoundary(ctx, "segment"); err == nil {
					t.Fatal("narrow read hid corruption")
				}
				called := false
				if err := s.Update(ctx, func(*agent.State) error { called = true; return nil }); err == nil || called {
					t.Fatalf("Update hid corruption: called=%v err=%v", called, err)
				}
			}
		})
	}
}

func TestIncrementalProjectionsAndHistoricalEventRewrite(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if err := s.Update(ctx, func(state *agent.State) error {
		addState(state, "first")
		state.Operations["other"] = agent.Operation{ID: "other", RunID: "run", State: agent.Prepared}
		state.Events = append(state.Events, agent.Event{Cursor: 2, Kind: "second"}, agent.Event{Cursor: 3, Kind: "third"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"operation_journal", "audit_events"} {
		for _, action := range []string{"INSERT", "UPDATE", "DELETE"} {
			statement := "CREATE TRIGGER reject_" + table + action + " BEFORE " + action + " ON " + table + " BEGIN SELECT RAISE(ABORT, 'unchanged projection written'); END"
			if _, err := s.db.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Update(ctx, func(state *agent.State) error { state.NextCursor++; return nil }); err != nil {
		t.Fatalf("rewrote unchanged projections: %v", err)
	}
	for _, table := range []string{"operation_journal", "audit_events"} {
		for _, action := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := s.db.ExecContext(ctx, "DROP TRIGGER reject_"+table+action); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Update(ctx, func(state *agent.State) error {
		delete(state.Operations, "other")
		op := state.Operations["op"]
		op.State = agent.Succeeded
		state.Operations["op"] = op
		state.Events[0], state.Events[1] = state.Events[1], state.Events[0]
		state.Events[0].Detail = "historical rewrite"
		state.Events = state.Events[:2]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertProjection(t, s, got)
}

func TestWarmCacheDetachedStateAndConnectionReplacement(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	var retained *agent.State
	if err := s.Update(ctx, func(state *agent.State) error { addState(state, "baseline"); retained = state; return nil }); err != nil {
		t.Fatal(err)
	}
	retained.Sessions["session"].Messages[0].JSON[0] = '!'
	got, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got.Sessions["session"].Messages[0].Text = "escaped full load"
	got.Operations["op"].Arguments[0] = '!'
	got.Events[0].Kind = "escaped event"
	if err := s.Update(ctx, func(state *agent.State) error {
		if state.Sessions["session"].Messages[0].Text != "baseline" || state.Events[0].Kind != "baseline" || string(state.Operations["op"].Arguments) != `{"amount":10}` {
			t.Fatal("warm cache aliases public state")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A canceled transaction may cause database/sql to discard its connection.
	// Explicitly replace one too, ensuring equal numeric data_versions on a new
	// connection cannot revive the old cached state.
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	state := agent.NewState()
	state.NextCursor = 991
	data, _ := json.Marshal(state)
	if _, err := external.Exec("UPDATE state_snapshot SET snapshot=? WHERE singleton=1", data); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx)
	if err != nil || got.NextCursor != 991 {
		t.Fatalf("replacement connection reused stale cache: %+v %v", got, err)
	}
}

func TestExternalWriteDuringCallbackDoesNotRetryOrOverwrite(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	if _, err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	calls := 0
	err = s.Update(ctx, func(state *agent.State) error {
		calls++
		other := agent.NewState()
		other.NextCursor = 55
		encoded, _ := json.Marshal(other)
		if _, err := external.Exec("UPDATE state_snapshot SET snapshot=? WHERE singleton=1", encoded); err != nil {
			t.Fatal(err)
		}
		state.NextCursor = 123
		return nil
	})
	if err == nil || calls != 1 {
		t.Fatalf("conflicting callback retried or committed: calls=%d err=%v", calls, err)
	}
	got, err := s.Load(ctx)
	if err != nil || got.NextCursor != 55 {
		t.Fatalf("external commit was overwritten: %+v %v", got, err)
	}
}

func TestCommitFailureDoesNotPublishCacheOrBoundary(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if err := s.Update(ctx, func(state *agent.State) error { state.Boundaries["segment"] = boundaryFor("baseline"); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`PRAGMA foreign_keys=ON`,
		`CREATE TABLE commit_parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE commit_child (id INTEGER REFERENCES commit_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		`CREATE TRIGGER fail_commit AFTER UPDATE ON state_snapshot BEGIN INSERT INTO commit_child VALUES (999); END`,
	} {
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	ch, cancel := s.WatchBoundary("segment")
	defer cancel()
	if err := s.Update(ctx, func(state *agent.State) error { state.Boundaries["segment"] = boundaryFor("uncommitted"); return nil }); err == nil {
		t.Fatal("deferred constraint did not fail commit")
	}
	assertNotNotified(t, ch)
	got, ok, err := s.LoadBoundary(ctx, "segment")
	if err != nil || !ok || got.Run.Messages[0].Text != "baseline" {
		t.Fatalf("failed commit published cache: %+v %v", got, err)
	}
	var children int
	if err := s.db.QueryRow("SELECT count(*) FROM commit_child").Scan(&children); err != nil || children != 0 {
		t.Fatalf("failed commit leaked SQL writes: %d %v", children, err)
	}
}

func TestBoundaryWatchRegisterThenReadConcurrentCommit(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	for i := 0; i < 30; i++ {
		ch, stop := s.WatchBoundary("segment")
		done := make(chan error, 1)
		go func() {
			done <- s.Update(ctx, func(state *agent.State) error {
				state.Boundaries["segment"] = boundaryFor("ready")
				return nil
			})
		}()
		_, _, readErr := s.LoadBoundary(ctx, "segment")
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		assertNotified(t, ch)
		stop()
		if err := s.Update(ctx, func(state *agent.State) error { delete(state.Boundaries, "segment"); return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCanceledUpdateCanCloseImmediately(t *testing.T) {
	s, path := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Update(ctx, func(state *agent.State) error { addState(state, "canceled"); cancel(); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close after cancellation: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	state, err := reopened.Load(context.Background())
	if err != nil || len(state.Sessions) != 0 {
		t.Fatalf("canceled update persisted on reopen: %+v %v", state, err)
	}
}

func TestDataVersionTracksAnchoredWALSnapshot(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	before, err := readRevision(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	state := agent.NewState()
	state.NextCursor = 812
	encoded, _ := json.Marshal(state)
	if _, err := external.Exec("UPDATE state_snapshot SET snapshot=? WHERE singleton=1", encoded); err != nil {
		t.Fatal(err)
	}
	during, err := connectionRevision(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	old, err := readState(ctx, tx)
	if err != nil || old.NextCursor != 0 {
		t.Fatalf("read snapshot advanced: %+v %v", old, err)
	}
	if during != before {
		t.Fatalf("revision advanced inside old read snapshot: before=%+v during=%+v", before, during)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after, err := connectionRevision(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if after.dataVersion == during.dataVersion {
		t.Fatalf("external WAL commit not detected after read transaction: during=%+v after=%+v", during, after)
	}
}
