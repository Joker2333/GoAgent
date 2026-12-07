package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Keep the ordinary database/sql convenience methods for internal maintenance
// and existing fault-injection tests, while pinning the physical connection.
type storeConn struct{ *sql.Conn }

func (c *storeConn) Exec(query string, args ...any) (sql.Result, error) {
	return c.ExecContext(context.Background(), query, args...)
}

func (c *storeConn) QueryRow(query string, args ...any) *sql.Row {
	return c.QueryRowContext(context.Background(), query, args...)
}

// data_version is connection-local and excludes writes on that connection.
// total_changes also catches direct writes through the pinned connection (for
// example maintenance and fault-injection tests). A replacement connection must
// invalidate the cache even when its numeric data_version happens to match.
// These counters are not persisted State revisions or audit cursors.
type dbRevision struct {
	dataVersion  int64
	totalChanges int64
}

func (s *Store) ensureConnection(ctx context.Context) error {
	err := s.db.PingContext(ctx)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !errors.Is(err, sql.ErrConnDone) && !errors.Is(err, driver.ErrBadConn) {
		return err
	}
	// database/sql may discard a connection after a canceled transaction. Never
	// compare data_version across physical connections or re-run a callback.
	_ = s.db.Close()
	s.cacheValid = false
	s.projectionsValid = false
	conn, err := s.pool.Conn(ctx)
	if err != nil {
		return err
	}
	s.db = &storeConn{conn}
	return nil
}

func (s *Store) commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		// database/sql marks Tx done even when the driver's COMMIT fails. SQLite
		// can still have an open transaction (for example a deferred FK failure),
		// so tx.Rollback alone is insufficient. Do not trust the old cache after
		// an uncertain commit outcome, and explicitly release any SQLite tx.
		s.cacheValid = false
		s.projectionsValid = false
		_, _ = s.db.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	return nil
}

func readRevision(ctx context.Context, tx *sql.Tx) (dbRevision, error) {
	// Establish the read snapshot first, before asking for its data_version.
	// Otherwise an external WAL commit between the version check and the first
	// real table read could make a stale cache appear to belong to a newer tx.
	var singleton int
	if err := tx.QueryRowContext(ctx, "SELECT singleton FROM state_snapshot WHERE singleton=1").Scan(&singleton); err != nil {
		return dbRevision{}, err
	}
	return connectionRevision(ctx, tx)
}

func connectionRevision(ctx context.Context, q rowQuerier) (dbRevision, error) {
	var revision dbRevision
	err := q.QueryRowContext(ctx, "SELECT data_version, total_changes() FROM pragma_data_version").Scan(&revision.dataVersion, &revision.totalChanges)
	return revision, err
}

func (s *Store) transactionState(ctx context.Context, tx *sql.Tx) (agent.State, dbRevision, bool, error) {
	revision, err := readRevision(ctx, tx)
	if err != nil {
		return agent.State{}, revision, false, err
	}
	if s.cacheValid && revision == s.revision {
		return s.cache, revision, true, nil
	}
	state, err := readState(ctx, tx)
	return state, revision, false, err
}

func (s *Store) publish(state agent.State, revision dbRevision) {
	s.cache = state
	s.revision = revision
	s.cacheValid = true
}

// loadCommitted returns an immutable adapter-owned value; callers must detach
// any exported graph. The Store mutex is held by Load or LoadBoundary.
func (s *Store) loadCommitted(ctx context.Context) (agent.State, error) {
	if err := s.ensureConnection(ctx); err != nil {
		return agent.State{}, err
	}
	// A cache hit is a read linearized at this version query; a later external
	// commit is detected by the next read. Only cache misses need a read tx to
	// bind the decoded snapshot and revision to the same WAL snapshot.
	revision, err := connectionRevision(ctx, s.db)
	if err != nil {
		return agent.State{}, err
	}
	if s.cacheValid && revision == s.revision {
		return s.cache, nil
	}
	// Own rollback synchronously, including cancellation on a cache miss.
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return agent.State{}, err
	}
	defer tx.Rollback()
	state, revision, cached, err := s.transactionState(ctx, tx)
	if err != nil {
		return agent.State{}, err
	}
	if err := ctx.Err(); err != nil {
		return agent.State{}, err
	}
	if err := s.commit(tx); err != nil {
		return agent.State{}, err
	}
	if !cached {
		// An external connection may have changed a projection independently of
		// the snapshot. The next Update conservatively rebuilds both projections.
		s.projectionsValid = false
		s.publish(state, revision)
	}
	return state, nil
}

var _ agent.BoundaryStore = (*Store)(nil)

// LoadBoundary returns one detached boundary from the committed snapshot. A
// warmed cache avoids decoding/copying the rest of State, but still checks for
// external SQLite commits; corruption never falls back to the old cached value.
func (s *Store) LoadBoundary(ctx context.Context, segment agent.SegmentID) (agent.Boundary, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.Boundary{}, false, agent.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return agent.Boundary{}, false, err
	}
	state, err := s.loadCommitted(ctx)
	if err != nil {
		return agent.Boundary{}, false, err
	}
	boundary, ok := state.Boundaries[segment]
	return boundary.Clone(), ok, nil
}

// WatchBoundary registers a one-shot in-process hint. Register before reading,
// cancel every registration, and re-read durable state after wake. It does not
// monitor unsupported writers that bypass Open's lifetime ownership lock.
func (s *Store) WatchBoundary(segment agent.SegmentID) (<-chan struct{}, func()) {
	return s.boundaries.Watch(string(segment))
}

func (s *Store) notifyBoundaries(before, after agent.State) {
	for _, key := range s.boundaries.Keys() {
		segment := agent.SegmentID(key)
		old, had := before.Boundaries[segment]
		next, has := after.Boundaries[segment]
		if had != has || !reflect.DeepEqual(old, next) {
			s.boundaries.Notify(key)
		}
	}
}
