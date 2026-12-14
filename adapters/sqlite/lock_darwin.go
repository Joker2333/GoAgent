//go:build darwin

package sqlite

import "errors"

// Darwin integrates flock() and fcntl() record locks in one table, so the
// ownership flock this Store takes on the database file itself conflicts with
// SQLite's own locks and the very first statement fails with
// "enable WAL: database is locked (5) (SQLITE_BUSY)". That error names the
// symptom, not the cause, and costs an hour of misdirected debugging on every
// native macOS run. Fail here instead, with the reason and the way out.
var errDarwinLocks = errors.New("sqlite Store is unsupported on darwin: flock() and SQLite's fcntl() locks share one table, so the ownership lock deadlocks WAL setup (SQLITE_BUSY); run the sqlite Store on Linux (container or VM), or use MemoryStore for local runs")

func acquireLock(string) (*fileLock, error) {
	return nil, errDarwinLocks
}
