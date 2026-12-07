package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func legacySnapshot(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/v1-state.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Build a real v1 SQLite file with v1 DDL and v1 JSON, without ever invoking the
// current Open/NewState initialization. The old projections are populated too.
func createV1(t *testing.T, path string, data []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE state_snapshot (singleton INTEGER PRIMARY KEY CHECK(singleton=1), snapshot BLOB NOT NULL)`,
		`CREATE TABLE operation_journal (operation_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, state TEXT NOT NULL, operation BLOB NOT NULL)`,
		`CREATE TABLE audit_events (ordinal INTEGER PRIMARY KEY, cursor TEXT NOT NULL UNIQUE, run_id TEXT NOT NULL, operation_id TEXT NOT NULL, kind TEXT NOT NULL, event BLOB NOT NULL)`,
		`PRAGMA user_version=1`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO state_snapshot VALUES (1, ?)", data); err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Operations map[string]json.RawMessage `json:"operations"`
		Events     []json.RawMessage          `json:"events"`
	}
	if json.Unmarshal(data, &fields) != nil {
		return
	}
	for id, raw := range fields.Operations {
		var op agent.Operation
		if json.Unmarshal(raw, &op) != nil {
			continue
		}
		if _, err := db.Exec("INSERT INTO operation_journal VALUES (?, ?, ?, ?)", id, string(op.RunID), string(op.State), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for i, raw := range fields.Events {
		var event agent.Event
		if json.Unmarshal(raw, &event) != nil {
			continue
		}
		if _, err := db.Exec("INSERT INTO audit_events VALUES (?, ?, ?, ?, ?, ?)", i, jsonNumber(int(event.Cursor)), string(event.RunID), string(event.OperationID), event.Kind, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
}

func rawState(t *testing.T, path string) (int, []byte, []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	var snapshot, operation []byte
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT snapshot FROM state_snapshot WHERE singleton=1").Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT operation FROM operation_journal WHERE operation_id='op'").Scan(&operation); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return version, snapshot, operation
}

func TestRealV1MigrationPreservesLedgerAndStableIdentities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	original := legacySnapshot(t)
	createV1(t, path, original)
	var before agent.State
	if err := json.Unmarshal(original, &before); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version=%d: %v", version, err)
	}
	if got.Runs["run"].RootRunID != "run" || got.Runs["run"].ParentRunID != "" || got.Runs["run"].ExecutionEpoch == 0 || got.ContextViews == nil || got.Compactions == nil || got.AgentLinks == nil || got.Grants == nil || got.Waits == nil || got.Inboxes == nil || got.WakeIntents == nil || got.Trees == nil || got.StopIntents == nil || got.Commands == nil || got.Reservations == nil {
		t.Fatalf("missing v2 state: %+v", got)
	}
	account, ok := got.BudgetAccounts["run"]
	if !ok || account.RunID != "run" || !account.UnknownExposure || !account.Counters.Usage.Unknown || account.Counters.Usage.InputTokens != 11 || account.Counters.Usage.OutputTokens != 2 || account.ReservedTokens == 0 {
		t.Fatalf("root budget lost unknown exposure/known consumption: %+v", account)
	}
	if !reflect.DeepEqual(before.Operations["op"], got.Operations["op"]) || got.Operations["op"].State != agent.Unknown || got.Operations["op"].IdempotencyKey != "do-not-regenerate" {
		t.Fatalf("operation/approval was rewritten: %+v", got.Operations["op"])
	}
	old, run := before.Runs["run"], got.Runs["run"]
	if run.State != old.State || run.Checkpoint != old.Checkpoint || run.SegmentID != old.SegmentID || run.CancellationRequested != old.CancellationRequested || !reflect.DeepEqual(run.Pending, old.Pending) || !reflect.DeepEqual(run.Queue, old.Queue) || !reflect.DeepEqual(run.Counters, old.Counters) || got.Requests["req"].SnapshotDigest != before.Requests["req"].SnapshotDigest || !got.Requests["req"].Response.Usage.Unknown || !reflect.DeepEqual(got.Signals, before.Signals) || !reflect.DeepEqual(got.Artifacts, before.Artifacts) {
		t.Fatalf("migration changed authoritative legacy state: %+v", got)
	}
	first, second := run.Messages[0].ID, run.Messages[1].ID
	if first == "" || second == "" || first == second {
		t.Fatalf("identical text merged or lacks identity: %q %q", first, second)
	}
	for _, messages := range [][]agent.Message{got.Sessions["session"].Messages, got.Requests["req"].Request.Messages, got.Boundaries["original-segment"].Run.Messages} {
		if messages[0].ID != first || messages[1].ID != second {
			t.Fatalf("source mapping inconsistent: %+v", messages)
		}
	}
	assertProjection(t, store, got)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	again, err := store.Load(context.Background())
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("v2 reopened state changed: %v\n%+v", err, again)
	}
}

func TestMigrationFailuresRollBackVersionSnapshotAndJournal(t *testing.T) {
	for _, name := range []string{"malformed JSON", "null", "missing container", "identity mismatch", "negative budget", "journal mismatch", "snapshot SQL failure", "audit SQL failure"} {
		t.Run(name, func(t *testing.T) {
			data := legacySnapshot(t)
			switch name {
			case "malformed JSON":
				data = []byte(`{"runs":`)
			case "null":
				data = []byte(`null`)
			case "missing container":
				data = []byte(`{}`)
			case "identity mismatch":
				data = []byte(strings.Replace(string(data), `"id":"run", "session_id"`, `"id":"different", "session_id"`, 1))
			case "negative budget":
				data = []byte(strings.Replace(string(data), `"tokens":1000`, `"tokens":-1`, 1))
			case "journal mismatch":
				data = []byte(strings.Replace(string(data), `"id":"op", "run_id"`, `"id":"other-op", "run_id"`, 1))
			}
			path := filepath.Join(t.TempDir(), "v1.db")
			createV1(t, path, data)
			if name == "snapshot SQL failure" || name == "audit SQL failure" {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				statement := `CREATE TRIGGER reject_snapshot BEFORE UPDATE ON state_snapshot BEGIN SELECT RAISE(ABORT, 'migration write failure'); END`
				if name == "audit SQL failure" {
					statement = `CREATE TRIGGER reject_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'migration audit failure'); END`
				}
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			_, before, opBefore := rawState(t, path)
			if store, err := Open(path); err == nil {
				store.Close()
				t.Fatal("accepted invalid/migration-failing v1 database")
			}
			version, after, opAfter := rawState(t, path)
			if version != 1 || string(after) != string(before) || string(opAfter) != string(opBefore) {
				t.Fatalf("failed migration wrote data: version=%d", version)
			}
			// Open failure releases the ownership lock, even on migration failure.
			lock, err := acquireLock(path)
			if err != nil {
				t.Fatal(err)
			}
			lock.Close()
		})
	}
}

func TestV2AllMapsRoundTripWithoutReadTimeReconstruction(t *testing.T) {
	store, path := openTest(t)
	var version int
	if err := store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("new version=%d %v", version, err)
	}
	state := agent.NewState()
	// Nonempty values in every new map. Some deliberately do not describe a live
	// tree: a Store round trip must not invoke UpgradeState to invent missing
	// accounts, count usage again or overwrite already persisted exposure.
	patch := `{
		"context_views":{"view":{"id":"view","run_id":"run","revision":9,"source_message_ids":["m1"],"covered_message_ids":["m1"]}},
		"compactions":{"compact":{"id":"compact","run_id":"run","status":"committed"}},
		"agent_links":{"child":{"parent_run_id":"run","child_run_id":"child","operation_id":"spawn"}},
		"grants":{"grant":{"id":"grant","scope":{"namespace":"tenant","subject":"alice"},"allow_writes":false}},
		"waits":{"run":{"run_id":"run","targets":["child"],"mode":"all"}},
		"inboxes":{"child":[{"id":"msg","sender":"run","receiver":"child","sequence":3,"text":"hello","delivered":true,"processed":false}]},
		"wake_intents":{"child":{"run_id":"child","epoch":8}},
		"trees":{"run":{"root_run_id":"run","version":12,"total_spawns":7,"recovery_hold":true}},
		"stop_intents":{"child":"cancel"},
		"commands":{"command":{"digest":"original","operation_id":"spawn","result":{"text":"receipt"}}},
		"budget_accounts":{"run":{"run_id":"run","reserved_tokens":987,"unknown_exposure":true,"counters":{"model_requests":5,"usage":{"input_tokens":20,"output_tokens":4,"unknown":true}}}},
		"reservations":{"request":{"request_id":"request","run_id":"run","amount":1000,"remaining":987,"unknown":true,"settled":true,"usage":{"input_tokens":20,"output_tokens":4,"unknown":true},"accounts":["run"]}}
	}`
	if err := json.Unmarshal([]byte(patch), &state); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(context.Background(), func(s *agent.State) error { *s = state; return nil }); err != nil {
		t.Fatal(err)
	}
	first, err := store.Load(context.Background())
	if err != nil || !reflect.DeepEqual(first, state) {
		t.Fatalf("v2 roundtrip changed state: %v\n%+v", err, first)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	second, err := store.Load(context.Background())
	if err != nil || !reflect.DeepEqual(second, state) {
		t.Fatalf("v2 reopen changed state: %v\n%+v", err, second)
	}
}

func TestV2BadSnapshotsAreNotSilentlyReinitialized(t *testing.T) {
	for _, data := range []string{`null`, `[]`, `{}`, `{"runs":null}`, `{"runs":[]}`, `{"runs":`, `false`} {
		t.Run(data, func(t *testing.T) {
			store, path := openTest(t)
			if _, err := store.db.Exec("UPDATE state_snapshot SET snapshot=?", []byte(data)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load(context.Background()); err == nil {
				t.Fatal("Load silently rebuilt corrupt state")
			}
			store.Close()
			if reopened, err := Open(path); err == nil {
				reopened.Close()
				t.Fatal("Open accepted corrupt v2 state")
			}
			version, persisted, _ := rawState(t, path)
			if version != 2 || string(persisted) != data {
				t.Fatalf("bad data was overwritten: %d %s", version, persisted)
			}
		})
	}
}

func TestV2MissingNewContainersFailClosed(t *testing.T) {
	for _, name := range []string{"context_views", "compactions", "agent_links", "grants", "waits", "inboxes", "wake_intents", "trees", "stop_intents", "commands", "budget_accounts", "reservations"} {
		t.Run(name, func(t *testing.T) {
			store, path := openTest(t)
			encoded, err := json.Marshal(agent.NewState())
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			fields[name] = json.RawMessage(`null`)
			corrupt, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec("UPDATE state_snapshot SET snapshot=?", corrupt); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load(context.Background()); err == nil {
				t.Fatal("read rebuilt missing v2 container")
			}
			store.Close()
			if reopened, err := Open(path); err == nil {
				reopened.Close()
				t.Fatal("open rebuilt missing v2 container")
			}
			version, data, _ := rawState(t, path)
			if version != 2 || string(data) != string(corrupt) {
				t.Fatal("corruption was silently overwritten")
			}
		})
	}
}

func TestIncompleteV2UpdateCannotPoisonStore(t *testing.T) {
	store, _ := openTest(t)
	want, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(context.Background(), func(state *agent.State) error { state.BudgetAccounts = nil; return nil }); err == nil {
		t.Fatal("committed state without v2 accounting containers")
	}
	got, err := store.Load(context.Background())
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid state update was not rolled back: %+v %v", got, err)
	}
}
