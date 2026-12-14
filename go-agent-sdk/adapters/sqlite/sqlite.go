// Package sqlite implements agent.Store on SQLite with atomic state, audit, and
// operation-journal commits. Open owns an exclusive lifetime advisory lock, not
// merely SQLite's transaction lock. It requires a reliable local Unix filesystem
// supporting flock, file/directory fsync, and SQLite WAL; network filesystems and
// multi-host execution are unsupported. The host must protect the database and
// its parent directory from untrusted replacement and must give each Engine its
// own Store. Lock files must not be removed while any process may use the store.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/internal/notify"
	_ "modernc.org/sqlite"
)

const schemaVersion = 2

// ErrLocked means another Store owns this database's execution identity.
var ErrLocked = errors.New("sqlite store is already owned")

// Options configures opening a store. A v1 database is upgraded atomically to v2.
type Options struct {
	// MigrationBackupPath, when nonempty, requires a successful SQLite online
	// snapshot of a v1 database before migration. The destination must not exist
	// and its parent directory must exist. Backup failure prevents migration.
	// Empty means the host has arranged its own backup; Open never copies a live
	// database file (which could omit committed WAL contents).
	MigrationBackupPath string
}

// Store is a durable, serialized transaction store. Do not copy a Store.
// Callbacks must not call methods on this Store and must not mutate their State
// concurrently; retaining it after Update returns cannot mutate persisted state.
type Store struct {
	mu               sync.Mutex
	db               *storeConn // Pin data_version to one SQLite connection.
	pool             *sql.DB
	lock             *fileLock
	path             string
	closed           bool
	claimed          bool
	cache            agent.State
	revision         dbRevision
	cacheValid       bool
	projectionsValid bool
	boundaries       notify.Hub
}

var _ agent.Store = (*Store)(nil)

// Open opens or initializes a local database, acquiring execution ownership until
// Close or process death. Symlink and relative aliases resolve to one identity;
// hard-linked database files are rejected because their WAL names can diverge.
// The parent directory must already exist.
func Open(path string) (*Store, error) {
	return OpenWithOptions(path, Options{})
}

// OpenWithOptions is Open with an optional, verified-before-migration backup.
// Open performs no automatic backup when MigrationBackupPath is empty.
func OpenWithOptions(path string, options Options) (*Store, error) {
	canonical, err := canonicalPath(path)
	if err != nil {
		return nil, err
	}
	lock, err := acquireLock(canonical)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = lock.Close()
		}
	}()
	u := url.URL{Scheme: "file", Path: canonical}
	q := u.Query()
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	defer func() {
		if !ok {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx := context.Background()
	var mode string
	if err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return nil, fmt.Errorf("enable WAL: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return nil, fmt.Errorf("sqlite journal mode %q is not WAL", mode)
	}
	var synchronous int
	if err = db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return nil, err
	}
	if synchronous != 2 {
		return nil, fmt.Errorf("sqlite synchronous=%d is not FULL", synchronous)
	}
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	if version == 1 && options.MigrationBackupPath != "" {
		if err = backupDatabase(ctx, db, options.MigrationBackupPath); err != nil {
			return nil, fmt.Errorf("backup before sqlite migration: %w", err)
		}
	}
	if err = initialize(ctx, db); err != nil {
		return nil, err
	}
	// Persist the directory entries for a newly created DB/WAL and lock file.
	dir, err := os.Open(filepath.Dir(canonical))
	if err != nil {
		return nil, err
	}
	err = dir.Sync()
	closeErr := dir.Close()
	if err != nil {
		return nil, fmt.Errorf("sync database directory: %w", err)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	ok = true
	return &Store{db: &storeConn{conn}, pool: db, lock: lock, path: canonical}, nil
}

// New is an alias for Open.
func New(path string) (*Store, error) { return Open(path) }

func canonicalPath(path string) (string, error) {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") || strings.ContainsRune(path, '\x00') {
		return "", errors.New("sqlite requires a local database path, not a URI or memory database")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("resolve database directory: %w", err)
	}
	// A dangling database symlink is not a new database path.
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("dangling database symlink")
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

func initialize(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > schemaVersion {
		return fmt.Errorf("unsupported sqlite store schema version %d (want %d)", version, schemaVersion)
	}
	if version == 0 {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("refusing unversioned nonempty sqlite database")
		}
		for _, statement := range []string{
			`CREATE TABLE state_snapshot (singleton INTEGER PRIMARY KEY CHECK(singleton=1), snapshot BLOB NOT NULL)`,
			`CREATE TABLE operation_journal (operation_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, state TEXT NOT NULL, operation BLOB NOT NULL)`,
			`CREATE TABLE audit_events (ordinal INTEGER PRIMARY KEY, cursor TEXT NOT NULL UNIQUE, run_id TEXT NOT NULL, operation_id TEXT NOT NULL, kind TEXT NOT NULL, event BLOB NOT NULL)`,
			`PRAGMA user_version=2`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("initialize sqlite schema: %w", err)
			}
		}
		data, err := json.Marshal(agent.NewState())
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO state_snapshot VALUES (1, ?)", data); err != nil {
			return err
		}
		version = schemaVersion
	}
	// Check even versioned databases before admitting an Engine.
	for _, statement := range []string{
		"SELECT snapshot FROM state_snapshot WHERE singleton=1",
		"SELECT operation_id, run_id, state, operation FROM operation_journal LIMIT 0",
		"SELECT ordinal, cursor, run_id, operation_id, kind, event FROM audit_events LIMIT 0",
	} {
		rows, err := tx.QueryContext(ctx, statement)
		if err != nil {
			return fmt.Errorf("invalid sqlite store schema: %w", err)
		}
		if err = rows.Close(); err != nil {
			return err
		}
	}
	state, err := readStateVersion(ctx, tx, version)
	if err != nil {
		return fmt.Errorf("invalid sqlite state: %w", err)
	}
	if version == 1 {
		// Upgrade only here, never on Load. Otherwise a read could silently rebuild
		// authoritative v2 state or expose identities not yet durably committed.
		if err := agent.UpgradeState(&state); err != nil {
			return fmt.Errorf("upgrade sqlite state v1 to v2: %w", err)
		}
		if err := writeState(ctx, tx, state); err != nil {
			return fmt.Errorf("migrate sqlite state v1 to v2: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=2"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readState(ctx context.Context, q rowQuerier) (agent.State, error) {
	return readStateVersion(ctx, q, schemaVersion)
}

func readStateVersion(ctx context.Context, q rowQuerier, version int) (agent.State, error) {
	var data []byte
	if err := q.QueryRowContext(ctx, "SELECT snapshot FROM state_snapshot WHERE singleton=1").Scan(&data); err != nil {
		return agent.State{}, err
	}
	return decodeState(data, version)
}

func decodeState(data []byte, version int) (agent.State, error) {
	// In particular, null/{} must not become an apparently empty NewState. V2
	// containers are persisted data: missing/null containers are corruption, not
	// an invitation for reads to reconstruct budgets, identities or tree state.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return agent.State{}, errors.New("sqlite state must be a JSON object")
	}
	required := []string{"sessions", "runs", "operations", "requests", "artifacts", "signals", "boundaries"}
	if version == schemaVersion {
		required = append(required, "context_views", "compactions", "agent_links", "grants", "waits", "inboxes", "wake_intents", "trees", "stop_intents", "commands", "budget_accounts", "reservations")
	}
	// Optional for pre-capability schema-2 snapshots; if present it is a real
	// persisted container, not permission to silently reconstruct a corrupt one.
	if _, present := fields["capabilities"]; present {
		required = append(required, "capabilities")
	}
	if _, present := fields["tree_contexts"]; present {
		required = append(required, "tree_contexts")
	}
	for _, name := range required {
		value := strings.TrimSpace(string(fields[name]))
		if !strings.HasPrefix(value, "{") {
			return agent.State{}, fmt.Errorf("missing or invalid sqlite state container %q", name)
		}
	}
	var s agent.State
	if err := json.Unmarshal(data, &s); err != nil {
		return agent.State{}, fmt.Errorf("decode sqlite state: %w", err)
	}
	if err := agent.ValidateCapabilityState(s); err != nil {
		return agent.State{}, fmt.Errorf("invalid sqlite capability state: %w", err)
	}
	if err := agent.ValidateTreeContextState(s); err != nil {
		return agent.State{}, fmt.Errorf("invalid sqlite tree context state: %w", err)
	}
	return s, nil
}

// Load returns a deep, detached snapshot of the last committed state.
func (s *Store) Load(ctx context.Context) (agent.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.State{}, agent.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return agent.State{}, err
	}
	state, err := s.loadCommitted(ctx)
	if err != nil {
		return agent.State{}, err
	}
	return state.Clone(), nil
}

// Update commits the callback's state and its journal/audit projection in one
// transaction. Callback errors, encoding/SQL errors, cancellation, and panics
// roll back. No in-memory state is published before the database commits.
func (s *Store) Update(ctx context.Context, fn func(*agent.State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if fn == nil {
		return errors.New("nil state update callback")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ensureConnection(ctx); err != nil {
		return err
	}
	// The Store owns transaction completion. A cancelable BeginTx lets
	// database/sql race this defer: ErrTxDone does not await driver rollback.
	// Keep individual SQL calls cancelable using the original ctx.
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, revision, cached, err := s.transactionState(ctx, tx)
	if err != nil {
		return err
	}
	state := before.Clone()
	if err = fn(&state); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	var previous *agent.State
	if cached && s.projectionsValid {
		previous = &before
	}
	committed, err := writeStateDelta(ctx, tx, previous, state)
	if err != nil {
		return err
	}
	// Capture this transaction's revision before releasing its writer lock. An
	// external commit after our Commit must invalidate, not bless, this cache.
	if revision, err = readRevision(ctx, tx); err != nil {
		return err
	}
	// BeginTx no longer checks caller cancellation implicitly at Commit.
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = s.commit(tx); err != nil {
		return err
	}
	s.publish(committed, revision)
	s.projectionsValid = true
	s.notifyBoundaries(before, committed)
	return nil
}

// writeState updates all projections in the caller's transaction, including
// during migration, so journal data cannot lag newly added operation metadata.
func writeState(ctx context.Context, tx *sql.Tx, state agent.State) error {
	_, err := writeStateDelta(ctx, tx, nil, state)
	return err
}

// Durable reports that successful updates are committed with WAL/FULL syncing.
func (*Store) Durable() bool { return true }

// Path is the canonical database file this store owns: symlink and relative
// aliases resolve to it. It lets a host tell two sessions' ledgers apart
// without reaching into the store.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Acquire binds this Store object to a single Engine. The core Engine should
// call this optional hook before recovery, in addition to Open's path/process
// lock; otherwise reusing one Store pointer in two Engines cannot be identified
// through the Store interface's Load/Update methods alone. Release the claim if
// Engine construction fails; successful Engines own the Store until Close.
func (s *Store) Acquire() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if s.claimed {
		return fmt.Errorf("%w: Store already belongs to an Engine", ErrLocked)
	}
	s.claimed = true
	return nil
}

// Release releases only the Engine-object claim, not Open's process/path lock.
// It is for trusted Engine lifecycle code, particularly construction rollback.
// Only the Engine that successfully called Acquire may call Release.
func (s *Store) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimed = false
}

// Close is idempotent and releases execution ownership only after DB closure.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.cache = agent.State{}
	s.cacheValid = false
	s.boundaries.Close()
	return errors.Join(s.db.Close(), s.pool.Close(), s.lock.Close())
}

type fileLock struct{ files []*os.File }

func (l *fileLock) Close() error {
	var err error
	for i := len(l.files) - 1; i >= 0; i-- {
		err = errors.Join(err, l.files[i].Close())
	}
	return err
}
