package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	modernsqlite "modernc.org/sqlite"
)

// Wrap the real driver, not database/sql internals. A rollback gate lets the
// test prove that Update cannot finish before the driver finishes ROLLBACK.
// No sleep, deadline, retry, or probabilistic scheduler ordering is involved.
type cancellationObservation struct {
	begins          chan context.Context
	rollbackEntered chan struct{}
	rollbackRelease chan struct{}
	rollbackOnce    sync.Once
	queryCancel     context.CancelFunc
}

type cancellationConnInterfaces interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type cancellationConnector struct {
	path string
	obs  *cancellationObservation
}

func (c *cancellationConnector) Driver() driver.Driver { return &modernsqlite.Driver{} }

func (c *cancellationConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.path)
	if err != nil {
		return nil, err
	}
	interfaces, ok := conn.(cancellationConnInterfaces)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("sqlite cancellation test: unexpected driver interfaces %T", conn)
	}
	return &cancellationConn{cancellationConnInterfaces: interfaces, obs: c.obs}, nil
}

type cancellationConn struct {
	cancellationConnInterfaces
	obs *cancellationObservation
}

func (c *cancellationConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.cancellationConnInterfaces.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.obs.begins <- ctx
	return &cancellationTx{Tx: tx, obs: c.obs}, nil
}

func (c *cancellationConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.cancellationConnInterfaces.QueryContext(ctx, query, args)
	if c.obs.queryCancel != nil && query == "SELECT snapshot FROM state_snapshot WHERE singleton=1" {
		c.obs.queryCancel()
	}
	return rows, err
}

type cancellationTx struct {
	driver.Tx
	obs *cancellationObservation
}

func (tx *cancellationTx) Rollback() error {
	tx.obs.rollbackOnce.Do(func() {
		close(tx.obs.rollbackEntered)
		<-tx.obs.rollbackRelease
	})
	return tx.Tx.Rollback()
}

func observeCancellation(t *testing.T, s *Store, path string) *cancellationObservation {
	t.Helper()
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.Close(); err != nil {
		t.Fatal(err)
	}
	obs := &cancellationObservation{
		begins:          make(chan context.Context, 16),
		rollbackEntered: make(chan struct{}),
		rollbackRelease: make(chan struct{}),
	}
	s.pool = sql.OpenDB(&cancellationConnector{path: path, obs: obs})
	s.pool.SetMaxOpenConns(1)
	s.pool.SetMaxIdleConns(1)
	conn, err := s.pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.db = &storeConn{conn}
	s.cacheValid = false
	s.projectionsValid = false
	return obs
}

func TestCanceledUpdateWaitsForDriverRollback(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm-cache=%v", warm), func(t *testing.T) {
			s, path := openTest(t)
			obs := observeCancellation(t, s, path)
			if warm {
				if _, err := s.Load(context.Background()); err != nil {
					t.Fatal(err)
				}
				<-obs.begins
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			beginCancelable := make(chan bool, 1)
			done := make(chan error, 1)
			calls := 0
			go func() {
				done <- s.Update(ctx, func(state *agent.State) error {
					calls++
					addState(state, "must-not-persist")
					cancelable := (<-obs.begins).Done() != nil
					beginCancelable <- cancelable
					cancel()
					if cancelable {
						// On the old code, force automatic rollback to own Tx.done
						// before the deferred explicit Rollback can run.
						<-obs.rollbackEntered
					}
					return nil
				})
			}()
			cancelable := <-beginCancelable
			<-obs.rollbackEntered
			var err error
			received := false
			if cancelable {
				// This return happens while driver ROLLBACK is still gated.
				err = <-done
				received = true
			} else {
				select {
				case err = <-done:
					received = true
					t.Error("Update returned before driver ROLLBACK completed")
				default:
				}
			}
			close(obs.rollbackRelease)
			if !received {
				err = <-done
			}
			if cancelable {
				t.Error("BeginTx inherited cancellation: ErrTxDone did not wait for driver ROLLBACK")
			}
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Fatalf("canceled update: calls=%d err=%v", calls, err)
			}
			state, err := s.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Sessions) != 0 || len(state.Operations) != 0 || len(state.Events) != 0 {
				t.Fatal("canceled callback published state")
			}
			if err := s.Update(context.Background(), func(state *agent.State) error { state.NextCursor = 77; return nil }); err != nil {
				t.Fatalf("immediate next Update: %v", err)
			}
			state, err = s.Load(context.Background())
			if err != nil || state.NextCursor != 77 {
				t.Fatalf("next committed state: cursor=%d err=%v", state.NextCursor, err)
			}
			assertProjection(t, s, state)
		})
	}
}

func TestCanceledCacheMissOwnsRollback(t *testing.T) {
	s, path := openTest(t)
	obs := observeCancellation(t, s, path)
	close(obs.rollbackRelease)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	obs.queryCancel = cancel
	if _, err := s.Load(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("load canceled during snapshot read: %v", err)
	}
	if (<-obs.begins).Done() != nil {
		t.Error("cache-miss BeginTx inherited cancellation")
	}
	obs.queryCancel = nil
	state, err := s.Load(context.Background())
	if err != nil || len(state.Sessions) != 0 {
		t.Fatalf("immediate Load after canceled cache miss: %+v %v", state, err)
	}
	if err := s.Update(context.Background(), func(state *agent.State) error { state.NextCursor = 88; return nil }); err != nil {
		t.Fatalf("immediate Update after canceled cache miss: %v", err)
	}
}
