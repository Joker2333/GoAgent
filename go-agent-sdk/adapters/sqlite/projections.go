package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// writeStateDelta still writes the complete schema-2 snapshot and validates its
// encoded form exactly as the original writer did. The decoded result is also
// the detached, normalized graph published only after durable Commit. This is
// not a record-level State store: only its journal/audit projections are dirty.
// A nil previous state requests a conservative full projection rebuild (open,
// migration, or an externally modified database).
func writeStateDelta(ctx context.Context, tx *sql.Tx, previous *agent.State, state agent.State) (agent.State, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return agent.State{}, fmt.Errorf("encode sqlite state: %w", err)
	}
	committed, err := decodeState(data, schemaVersion)
	if err != nil {
		return agent.State{}, fmt.Errorf("invalid sqlite state update: %w", err)
	}
	for id, op := range committed.Operations {
		if id != op.ID {
			return agent.State{}, fmt.Errorf("operation journal identity mismatch: %q != %q", id, op.ID)
		}
	}
	if previous == nil {
		if _, err = tx.ExecContext(ctx, "DELETE FROM operation_journal"); err != nil {
			return agent.State{}, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
			return agent.State{}, err
		}
	} else {
		for id := range previous.Operations {
			if _, exists := committed.Operations[id]; !exists {
				if _, err = tx.ExecContext(ctx, "DELETE FROM operation_journal WHERE operation_id=?", string(id)); err != nil {
					return agent.State{}, err
				}
			}
		}
		// Delete every changed/removed ordinal before inserting any replacement:
		// arbitrary callbacks may swap historical cursors, which are UNIQUE.
		for i, old := range previous.Events {
			if i >= len(committed.Events) || old != committed.Events[i] {
				if _, err = tx.ExecContext(ctx, "DELETE FROM audit_events WHERE ordinal=?", i); err != nil {
					return agent.State{}, err
				}
			}
		}
	}
	for id, op := range committed.Operations {
		if previous != nil {
			if old, exists := previous.Operations[id]; exists && reflect.DeepEqual(old, op) {
				continue
			}
		}
		encoded, err := json.Marshal(op)
		if err != nil {
			return agent.State{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO operation_journal VALUES (?, ?, ?, ?)
			ON CONFLICT(operation_id) DO UPDATE SET run_id=excluded.run_id, state=excluded.state, operation=excluded.operation`, string(id), string(op.RunID), string(op.State), encoded); err != nil {
			return agent.State{}, err
		}
	}
	for i, event := range committed.Events {
		if previous != nil && i < len(previous.Events) && previous.Events[i] == event {
			continue
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			return agent.State{}, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO audit_events VALUES (?, ?, ?, ?, ?, ?)", i, strconv.FormatUint(uint64(event.Cursor), 10), string(event.RunID), string(event.OperationID), event.Kind, encoded); err != nil {
			return agent.State{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE state_snapshot SET snapshot=? WHERE singleton=1", data); err != nil {
		return agent.State{}, err
	}
	return committed, nil
}
