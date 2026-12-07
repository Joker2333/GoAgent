package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestBackupIncludesCommittedWALAndIsIndependent(t *testing.T) {
	store, path := openTest(t)
	if _, err := store.db.Exec("PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(context.Background(), func(state *agent.State) error { addState(state, "only in live WAL"); return nil }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() == 0 {
		t.Fatalf("test must have an uncheckpointed WAL: %v", err)
	}
	want, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "backup.db")
	if err := store.Backup(context.Background(), destination); err != nil {
		t.Fatal(err)
	}
	backup, err := Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	got, err := backup.Load(context.Background())
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("backup omitted WAL state: %v\n%+v", err, got)
	}
	assertProjection(t, backup, got)
	if err := store.Update(context.Background(), func(state *agent.State) error { addState(state, "later"); return nil }); err != nil {
		t.Fatal(err)
	}
	again, err := backup.Load(context.Background())
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatalf("backup changed with source: %v", err)
	}
	if err := store.Backup(context.Background(), destination); err == nil {
		t.Fatal("overwrote existing/live backup")
	}
	if err := store.Backup(context.Background(), path); err == nil {
		t.Fatal("overwrote source")
	}
}

func TestMigrationBackupRetainsV1AndPrecedesMigration(t *testing.T) {
	for _, failMigration := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "migration failure"}[failMigration], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source.db")
			data := legacySnapshot(t)
			createV1(t, path, data)
			if failMigration {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`CREATE TRIGGER reject_snapshot BEFORE UPDATE ON state_snapshot BEGIN SELECT RAISE(ABORT, 'migration failure'); END`)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			destination := filepath.Join(t.TempDir(), "before-v2.db")
			store, err := OpenWithOptions(path, Options{MigrationBackupPath: destination})
			if failMigration && err == nil || !failMigration && err != nil {
				t.Fatalf("migration result: %v", err)
			}
			if store != nil {
				store.Close()
			}
			version, snapshot, _ := rawState(t, destination)
			if version != 1 || string(snapshot) != string(data) {
				t.Fatalf("not an original v1 backup: version=%d\n%s", version, snapshot)
			}
			version, _, _ = rawState(t, path)
			want := 2
			if failMigration {
				want = 1
			}
			if version != want {
				t.Fatalf("source version %d != %d", version, want)
			}
		})
	}
}

func TestMigrationBackupFailurePreventsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.db")
	data := legacySnapshot(t)
	createV1(t, path, data)
	destination := filepath.Join(t.TempDir(), "already-exists")
	if err := os.WriteFile(destination, []byte("do not replace"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{destination, path, filepath.Join(t.TempDir(), "missing-parent", "backup.db"), ":memory:"} {
		if store, err := OpenWithOptions(path, Options{MigrationBackupPath: target}); err == nil {
			store.Close()
			t.Fatalf("migrated without required backup %q", target)
		}
		version, snapshot, _ := rawState(t, path)
		if version != 1 || string(snapshot) != string(data) {
			t.Fatalf("backup failure still migrated: version=%d", version)
		}
	}
	got, err := os.ReadFile(destination)
	if err != nil || string(got) != "do not replace" {
		t.Fatalf("clobbered backup destination: %q %v", got, err)
	}
}

func TestBackupRequiresSourceOwnershipAndSerializesUpdates(t *testing.T) {
	store, path := openTest(t)
	destination := filepath.Join(t.TempDir(), "backup.db")
	if other, err := OpenWithOptions(path, Options{MigrationBackupPath: destination}); !errors.Is(err, ErrLocked) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("second writer/backup admitted: %v", err)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("backup ran without ownership: %v", err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	updated, backedUp := make(chan error, 1), make(chan error, 1)
	go func() {
		updated <- store.Update(context.Background(), func(state *agent.State) error {
			close(entered)
			<-release
			addState(state, "atomic update before backup")
			return nil
		})
	}()
	<-entered
	go func() { backedUp <- store.Backup(context.Background(), destination) }()
	select {
	case err := <-backedUp:
		t.Fatalf("Backup did not serialize with Update: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	if err := <-backedUp; err != nil {
		t.Fatal(err)
	}
	backup, err := Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	got, err := backup.Load(context.Background())
	if err != nil || got.Events[0].Kind != "atomic update before backup" {
		t.Fatalf("backup saw partial update: %+v %v", got, err)
	}
}

func TestBackupCancellationCloseAndFailureCleanup(t *testing.T) {
	store, _ := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "canceled.db")
	if err := store.Backup(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Backup: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("canceled backup created file: %v", err)
	}
	// Simulate a SQLite failure after destination reservation, without touching
	// the source. Failure must remove the incomplete output, not call it success.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	path = filepath.Join(t.TempDir(), "failed.db")
	if err := backupDatabase(context.Background(), db, path); err == nil {
		t.Fatal("closed db backup succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed backup retained incomplete output: %v", err)
	}
	store.Close()
	if err := store.Backup(context.Background(), path); !errors.Is(err, agent.ErrClosed) {
		t.Fatalf("closed Backup: %v", err)
	}
}
