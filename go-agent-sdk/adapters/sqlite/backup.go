package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Backup writes a consistent SQLite snapshot, including committed WAL contents,
// to a new local database file using VACUUM INTO. It serializes with Load/Update
// and holds the Store's lifetime ownership lock. The destination must not exist;
// neither a previous backup nor the source database is ever overwritten. Its
// parent directory must already exist and be protected from hostile replacement.
// The returned backup retains the source's user_version and can be opened with
// SQLite without copying any -wal/-shm sidecars. It is not a state downgrade.
func (s *Store) Backup(ctx context.Context, destination string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return agent.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ensureConnection(ctx); err != nil {
		return err
	}
	return backupDatabase(ctx, s.db, destination)
}

// Called only while the source ownership lock is held, outside a transaction.
func backupDatabase(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, destination string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := canonicalPath(destination)
	if err != nil {
		return err
	}
	// Reserve a private empty destination without clobbering a file (including a
	// live source or a symlink). SQLite permits VACUUM INTO an empty file. Keeping
	// the descriptor also lets us fsync the exact output inode before success.
	output, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("reserve sqlite backup destination: %w", err)
	}
	success := false
	defer func() {
		err = errors.Join(err, output.Close())
		if !success {
			// An interrupted VACUUM may leave an incomplete file; never present it
			// as a completed backup. Ownership lock sidecars are never unlinked.
			err = errors.Join(err, os.Remove(path))
		}
	}()
	lock, err := acquireLock(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if _, err = db.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return fmt.Errorf("sqlite online backup: %w", err)
	}
	if err = output.Sync(); err != nil {
		return fmt.Errorf("sync sqlite backup: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return fmt.Errorf("sync sqlite backup directory: %w", err)
	}
	success = true
	return nil
}
