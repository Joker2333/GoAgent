package sqlite

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s, path
}

func addState(state *agent.State, text string) {
	state.Sessions["session"] = agent.SessionRecord{ID: "session", Scope: agent.Scope{Namespace: "tenant", Subject: "alice"}, Messages: []agent.Message{{Text: text, JSON: json.RawMessage(`{"nested":true}`)}}}
	state.Operations["op"] = agent.Operation{ID: "op", RunID: "run", State: agent.InFlight, Arguments: json.RawMessage(`{"amount":10}`), Attempts: []string{"attempt"}, Approval: &agent.Approval{Subject: "alice"}}
	state.Runs["run"] = agent.Run{ID: "run", State: agent.Running, Operations: []agent.OperationID{"op"}, Queue: []agent.ToolCall{{ID: "call", Arguments: json.RawMessage(`{"x":1}`)}}}
	state.Events = []agent.Event{{Cursor: 1, RunID: "run", OperationID: "op", Kind: text}}
	state.NextCursor = 1
}

func TestRestartAndCopies(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	if !s.Durable() {
		t.Fatal("store must be durable")
	}
	var retained *agent.State
	if err := s.Update(ctx, func(state *agent.State) error { addState(state, "committed"); retained = state; return nil }); err != nil {
		t.Fatal(err)
	}
	want, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	retained.Events[0].Kind = "mutated callback"
	retained.Sessions["session"].Messages[0].Text = "mutated callback"
	copy, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	copy.Sessions["session"].Messages[0].JSON[0] = '!'
	copy.Runs["run"].Queue[0].Arguments[0] = '!'
	copy.Operations["op"].Approval.Subject = "mallory"
	delete(copy.Operations, "op")
	copy.Events[0].Kind = "mutated load"
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("state changed across copies/restart:\n got %#v\nwant %#v", got, want)
	}
	assertProjection(t, s, got)
	var mode string
	var syncMode int
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" || syncMode != 2 {
		t.Fatalf("durability: mode=%s synchronous=%d", mode, syncMode)
	}
}

func assertProjection(t *testing.T, s *Store, state agent.State) {
	t.Helper()
	var ops, events int
	if err := s.db.QueryRow("SELECT count(*) FROM operation_journal").Scan(&ops); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM audit_events").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if ops != len(state.Operations) || events != len(state.Events) {
		t.Fatalf("projection counts operations=%d events=%d", ops, events)
	}
	for id, want := range state.Operations {
		var encoded []byte
		if err := s.db.QueryRow("SELECT operation FROM operation_journal WHERE operation_id=?", string(id)).Scan(&encoded); err != nil {
			t.Fatal(err)
		}
		var got agent.Operation
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("journal mismatch: %#v != %#v", got, want)
		}
	}
	for i, want := range state.Events {
		var encoded []byte
		if err := s.db.QueryRow("SELECT event FROM audit_events WHERE ordinal=?", i).Scan(&encoded); err != nil {
			t.Fatal(err)
		}
		var got agent.Event
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("audit mismatch: %#v != %#v", got, want)
		}
	}
}

func TestRollbackAndAtomicAudit(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if err := s.Update(ctx, func(state *agent.State) error { addState(state, "baseline"); return nil }); err != nil {
		t.Fatal(err)
	}
	want, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T) {
		t.Helper()
		got, err := s.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("failed update changed state: %#v", got)
		}
		assertProjection(t, s, want)
	}
	t.Run("callback", func(t *testing.T) {
		sentinel := errors.New("callback failed")
		err := s.Update(ctx, func(state *agent.State) error { addState(state, "failed"); return sentinel })
		if !errors.Is(err, sentinel) {
			t.Fatalf("got %v", err)
		}
		check(t)
	})
	t.Run("encoding", func(t *testing.T) {
		err := s.Update(ctx, func(state *agent.State) error {
			addState(state, "bad json")
			state.Runs["bad"] = agent.Run{Input: json.RawMessage(`{`)}
			return nil
		})
		if err == nil {
			t.Fatal("expected JSON encoding error")
		}
		check(t)
	})
	t.Run("database audit failure", func(t *testing.T) {
		if _, err := s.db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`); err != nil {
			t.Fatal(err)
		}
		err := s.Update(ctx, func(state *agent.State) error {
			addState(state, "new audit")
			op := state.Operations["op"]
			op.State = agent.Succeeded
			state.Operations["op"] = op
			return nil
		})
		if err == nil {
			t.Fatal("expected database error")
		}
		if _, err := s.db.Exec("DROP TRIGGER reject_audit"); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
	t.Run("database snapshot failure", func(t *testing.T) {
		if _, err := s.db.Exec(`CREATE TRIGGER reject_snapshot BEFORE UPDATE ON state_snapshot BEGIN SELECT RAISE(ABORT, 'injected snapshot failure'); END`); err != nil {
			t.Fatal(err)
		}
		err := s.Update(ctx, func(state *agent.State) error { addState(state, "uncommitted audit"); return nil })
		if err == nil {
			t.Fatal("expected database error")
		}
		if _, err := s.db.Exec("DROP TRIGGER reject_snapshot"); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
	t.Run("panic", func(t *testing.T) {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("panic not propagated")
				}
			}()
			_ = s.Update(ctx, func(state *agent.State) error { addState(state, "panic"); panic("callback panic") })
		}()
		check(t)
	})
}

func TestContextAndClose(t *testing.T) {
	s, _ := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Load(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("load canceled: %v", err)
	}
	if err := s.Update(ctx, func(*agent.State) error { t.Error("callback invoked with canceled context"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("update canceled: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(context.Background()); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("load closed: %v", err)
	}
	if err := s.Update(context.Background(), nil); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("update closed: %v", err)
	}
}

func TestConcurrentUpdates(t *testing.T) {
	s, _ := openTest(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Update(context.Background(), func(state *agent.State) error { state.NextCursor++; return nil }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	state, err := s.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if state.NextCursor != 20 {
		t.Fatalf("lost updates: %d", state.NextCursor)
	}
}

func TestExclusiveAliasesAndRelease(t *testing.T) {
	s, path := openTest(t)
	assertLocked := func(path string) {
		t.Helper()
		other, err := Open(path)
		if other != nil {
			other.Close()
			t.Fatalf("opened second store: %s", path)
		}
		if !errors.Is(err, ErrLocked) {
			t.Fatalf("expected locked for %s: %v", path, err)
		}
	}
	assertLocked(path)
	rel, err := filepath.Rel(mustGetwd(t), path)
	if err != nil {
		t.Fatal(err)
	}
	assertLocked(rel)
	link := filepath.Join(t.TempDir(), "alias.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	assertLocked(link)
	dirLink := filepath.Join(t.TempDir(), "alias-dir")
	if err := os.Symlink(filepath.Dir(path), dirLink); err != nil {
		t.Fatal(err)
	}
	assertLocked(filepath.Join(dirLink, filepath.Base(path)))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(link)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	other.Close()
	hard := filepath.Join(t.TempDir(), "hard.db")
	if err := os.Link(path, hard); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(hard); err == nil {
		store.Close()
		t.Fatal("hard-linked database accepted")
	}
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLockSubprocessHelper(t *testing.T) {
	mode := os.Getenv("AGENT_SQLITE_LOCK_HELPER")
	if mode == "" {
		return
	}
	store, err := Open(os.Getenv("AGENT_SQLITE_LOCK_PATH"))
	if mode == "blocked" {
		if !errors.Is(err, ErrLocked) {
			if store != nil {
				store.Close()
			}
			t.Fatalf("subprocess expected locked: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	os.Stdout.WriteString("LOCKED\n")
	for {
		time.Sleep(time.Second)
	}
}

func helperCommand(ctx context.Context, mode, path string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockSubprocessHelper$")
	cmd.Env = append(os.Environ(), "AGENT_SQLITE_LOCK_HELPER="+mode, "AGENT_SQLITE_LOCK_PATH="+path)
	return cmd
}

func TestExclusiveSubprocessAndProcessDeath(t *testing.T) {
	s, path := openTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if output, err := helperCommand(ctx, "blocked", path).CombinedOutput(); err != nil {
		t.Fatalf("subprocess: %v\n%s", err, output)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := helperCommand(ctx, "hold", path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		t.Fatalf("child lock: %q %v", line, err)
	}
	if other, err := Open(path); !errors.Is(err, ErrLocked) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("parent expected locked: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	other, err := Open(path)
	if err != nil {
		t.Fatalf("process-death lock not released: %v", err)
	}
	other.Close()
}

func TestRejectSchemaVersionsAndNonlocalPaths(t *testing.T) {
	for _, version := range []int{-1, 3, 999} {
		path := filepath.Join(t.TempDir(), "version.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("PRAGMA user_version=" + strings.TrimSpace(jsonNumber(version))); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if store, err := Open(path); err == nil {
			store.Close()
			t.Fatalf("accepted schema version %d", version)
		}
	}
	for _, path := range []string{"", ":memory:", "file:test.db?mode=memory"} {
		if store, err := Open(path); err == nil {
			store.Close()
			t.Fatalf("accepted nonlocal path %q", path)
		}
	}
	path := filepath.Join(t.TempDir(), "foreign.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE unrelated (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if store, err := Open(path); err == nil {
		store.Close()
		t.Fatal("accepted unversioned foreign DB")
	}
}

func jsonNumber(value int) string { encoded, _ := json.Marshal(value); return string(encoded) }

func TestEngineClaim(t *testing.T) {
	store, path := openTest(t)
	if err := store.Acquire(); err != nil {
		t.Fatal(err)
	}
	if err := store.Acquire(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Engine claim: %v", err)
	}
	store.Release()
	if err := store.Acquire(); err != nil {
		t.Fatalf("construction rollback did not release claim: %v", err)
	}
	store.Release()
	if other, err := Open(path); !errors.Is(err, ErrLocked) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("Release must not release process/path lock: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Acquire(); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("closed Store claim: %v", err)
	}
}

func TestCanceledCallbackRollsBack(t *testing.T) {
	store, _ := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := store.Update(ctx, func(state *agent.State) error { addState(state, "canceled"); cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update: %v", err)
	}
	state, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Sessions) != 0 || len(state.Operations) != 0 || len(state.Events) != 0 {
		t.Fatalf("canceled state committed: %#v", state)
	}
	assertProjection(t, store, state)
}
