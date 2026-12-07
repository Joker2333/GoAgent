package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var sqliteBenchmarkSink agent.State
var sqliteBoundaryBenchmarkSink agent.Boundary

func sqliteBenchmarkFixture(runs, messages, operations, events int) agent.State {
	s := agent.NewState()
	payload := strings.Repeat("durable history ", 32)
	for i := 0; i < runs; i++ {
		id := agent.RunID(fmt.Sprintf("run-%04d", i))
		segment := agent.SegmentID(fmt.Sprintf("segment-%04d", i))
		run := agent.Run{ID: id, State: agent.Completed, SegmentID: segment}
		for j := 0; j < messages; j++ {
			run.Messages = append(run.Messages, agent.Message{ID: agent.MessageID(fmt.Sprintf("m-%04d-%04d", i, j)), Role: "user", Text: payload, JSON: json.RawMessage(`{"nested":[1,2,3]}`)})
		}
		s.Runs[id] = run
		s.Sessions[string(id)] = agent.SessionRecord{ID: string(id), Messages: run.Messages}
		s.Boundaries[segment] = agent.Boundary{SegmentID: segment, Run: run}
	}
	for i := 0; i < operations; i++ {
		id := agent.OperationID(fmt.Sprintf("op-%04d", i))
		s.Operations[id] = agent.Operation{ID: id, RunID: "run-0000", State: agent.Succeeded, Arguments: json.RawMessage(`{"amount":10}`), Attempts: []string{"attempt"}, Result: agent.ToolResult{Text: "done"}}
	}
	for i := 0; i < events; i++ {
		s.Events = append(s.Events, agent.Event{Cursor: agent.Cursor(i + 1), RunID: "run-0000", Kind: "committed", Detail: "audit detail"})
	}
	s.NextCursor = agent.Cursor(events)
	return s
}

// Exact pre-optimization writer, retained only as a benchmark control. Both
// paths use the same WAL/FULL database, fixtures, driver, machine and binary.
func writeStateBaseline(ctx context.Context, tx *sql.Tx, state agent.State) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err = decodeState(data, schemaVersion); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM operation_journal"); err != nil {
		return err
	}
	for id, op := range state.Operations {
		if id != op.ID {
			return fmt.Errorf("operation journal identity mismatch")
		}
		encoded, err := json.Marshal(op)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO operation_journal VALUES (?, ?, ?, ?)", string(id), string(op.RunID), string(op.State), encoded); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM audit_events"); err != nil {
		return err
	}
	for i, event := range state.Events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO audit_events VALUES (?, ?, ?, ?, ?, ?)", i, strconv.FormatUint(uint64(event.Cursor), 10), string(event.RunID), string(event.OperationID), event.Kind, encoded); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE state_snapshot SET snapshot=? WHERE singleton=1", data)
	return err
}

func baselineLoad(s *Store, ctx context.Context) (agent.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readState(ctx, s.db)
}

func baselineUpdate(s *Store, ctx context.Context, fn func(*agent.State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, err := readState(ctx, tx)
	if err != nil {
		return err
	}
	if err = fn(&state); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = writeStateBaseline(ctx, tx, state); err != nil {
		return err
	}
	return tx.Commit()
}

func BenchmarkSQLiteConservative(b *testing.B) {
	ctx := context.Background()
	for _, size := range []struct {
		name                        string
		runs, messages, ops, events int
	}{
		{"Small", 1, 8, 16, 64},
		{"Medium", 8, 32, 128, 512},
		{"History", 32, 64, 512, 2048},
	} {
		fixture := sqliteBenchmarkFixture(size.runs, size.messages, size.ops, size.events)
		encoded, err := json.Marshal(fixture)
		if err != nil {
			b.Fatal(err)
		}
		for _, operation := range []string{"FullLoad", "BoundaryRead", "UpdateMetadata", "UpdateOperationAudit"} {
			for _, optimized := range []bool{false, true} {
				method := "Before"
				if optimized {
					method = "After"
				}
				b.Run(size.name+"/"+operation+"/"+method, func(b *testing.B) {
					s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
					if err != nil {
						b.Fatal(err)
					}
					defer s.Close()
					if err := s.Update(ctx, func(state *agent.State) error { *state = fixture; return nil }); err != nil {
						b.Fatal(err)
					}
					b.ReportAllocs()
					b.ResetTimer()
					b.ReportMetric(float64(len(encoded)), "snapshot_bytes")
					for i := 0; i < b.N; i++ {
						switch operation {
						case "FullLoad", "BoundaryRead":
							if optimized && operation == "BoundaryRead" {
								sqliteBoundaryBenchmarkSink, _, err = s.LoadBoundary(ctx, "segment-0000")
							} else {
								if optimized {
									sqliteBenchmarkSink, err = s.Load(ctx)
								} else {
									sqliteBenchmarkSink, err = baselineLoad(s, ctx)
								}
								if operation == "BoundaryRead" {
									sqliteBoundaryBenchmarkSink = sqliteBenchmarkSink.Boundaries["segment-0000"]
								}
							}
						default:
							fn := func(state *agent.State) error {
								state.NextCursor++
								if operation == "UpdateOperationAudit" {
									op := state.Operations["op-0000"]
									op.Observed = !op.Observed
									state.Operations["op-0000"] = op
									state.Events[0].Detail = strconv.Itoa(i)
								}
								return nil
							}
							if optimized {
								err = s.Update(ctx, fn)
							} else {
								err = baselineUpdate(s, ctx, fn)
							}
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}
