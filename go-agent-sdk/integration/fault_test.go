package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

const faultHelperEnv = "AGENT_RUNTIME_CRASH_HELPER"

var faultScope = agent.Scope{Namespace: "crash-tests", Subject: "local-host"}

func faultDefinition() agent.AgentDefinition {
	return agent.AgentDefinition{
		ID: "crash-agent", Version: "1", Model: "history-model", Strategy: "react",
		Instructions: "Perform the durable action once, then report its tool result.",
		Tools:        []agent.ToolRef{{Name: "durable-action", Version: "1"}},
		Supervision:  agent.NoSupervision, MaxCorrections: 3,
	}
}

func faultInput() agent.Input {
	return agent.Input{ID: "crash-input", Goal: "perform one durable action", Budget: agent.Budget{
		ModelRequests: 4, ToolOperations: 2, ActiveDuration: time.Minute,
		RequestTimeout: time.Second, ToolTimeout: time.Second,
	}}
}

// The model is stateless across process restarts. A persisted tool observation,
// not an in-memory call counter, is what makes its next response final.
func faultHistoryModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	for _, message := range req.Messages {
		if message.Role == "tool" {
			if message.Text != "durable action committed" {
				return agent.ModelResponse{}, fmt.Errorf("unexpected tool observation: %q", message.Text)
			}
			return agent.ModelResponse{Text: "done", Complete: true}, nil
		}
	}
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{
		ID: "durable-call", Name: "durable-action", Arguments: json.RawMessage(`{"value":1}`),
	}}}, nil
}

type faultExecution struct {
	OperationID agent.OperationID `json:"operation_id"`
	AttemptID   string            `json:"attempt_id"`
	Key         string            `json:"key"`
}

// faultDiskTool deliberately does not implement QueryableTool. Non-idempotent
// effects therefore cannot be inferred from a convenient test-only lookup.
// Both the append and its directory entry are synced before Execute returns.
type faultDiskTool struct {
	dir    string
	effect agent.Effect
}

func (tool *faultDiskTool) Definition() agent.ToolDefinition {
	return agent.ToolDefinition{
		Name: "durable-action", Version: "1", Description: "Append a durable local side effect",
		Schema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`),
		Effect: tool.effect, IdempotencyWindow: time.Hour,
	}
}

func (tool *faultDiskTool) Execute(ctx context.Context, execution agent.ToolExecution) (agent.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{}, err
	}
	record := faultExecution{OperationID: execution.OperationID, AttemptID: execution.AttemptID, Key: execution.IdempotencyKey}
	if record.OperationID == "" || record.AttemptID == "" || record.Key == "" {
		return agent.ToolResult{}, errors.New("missing operation, attempt, or idempotency identity")
	}
	if err := faultAppend(filepath.Join(tool.dir, "executions.jsonl"), record); err != nil {
		return agent.ToolResult{}, err
	}
	if tool.effect == agent.Idempotent {
		records, err := faultReadExecutions(filepath.Join(tool.dir, "effects.jsonl"))
		if err != nil {
			return agent.ToolResult{}, err
		}
		for _, previous := range records {
			if previous.Key == record.Key {
				return agent.ToolResult{Text: "durable action committed"}, nil
			}
		}
	}
	if err := faultAppend(filepath.Join(tool.dir, "effects.jsonl"), record); err != nil {
		return agent.ToolResult{}, err
	}
	return agent.ToolResult{Text: "durable action committed"}, nil
}

type faultNotFoundTool struct{ *faultDiskTool }

func (tool *faultNotFoundTool) Lookup(_ context.Context, execution agent.ToolExecution) (agent.ToolResult, bool, error) {
	if err := faultAppend(filepath.Join(tool.dir, "lookups.jsonl"), faultExecution{
		OperationID: execution.OperationID, AttemptID: execution.AttemptID, Key: execution.IdempotencyKey,
	}); err != nil {
		return agent.ToolResult{}, false, err
	}
	// A successful-looking payload with found=false is NOT evidence of success.
	return agent.ToolResult{Text: "misleading lookup payload"}, false, nil
}

func faultTool(dir, mode string) agent.Tool {
	if mode == "idempotent-not-found" {
		return &faultNotFoundTool{&faultDiskTool{dir: dir, effect: agent.Idempotent}}
	}
	return &faultDiskTool{dir: dir, effect: agent.NonIdempotent}
}

func faultAppend(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return faultWriteSynced(path, append(data, '\n'), os.O_WRONLY|os.O_CREATE|os.O_APPEND)
}

func faultWriteSynced(path string, data []byte, flags int) error {
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func faultReadExecutions(path string) ([]faultExecution, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []faultExecution
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var record faultExecution
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

func faultRecords(t *testing.T, dir, name string, count int) []faultExecution {
	t.Helper()
	records, err := faultReadExecutions(filepath.Join(dir, name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != count {
		t.Fatalf("%s records = %d, want %d: %+v", name, len(records), count, records)
	}
	return records
}

func faultNewEngine(t *testing.T, store agent.Store, tool agent.Tool, injector agent.FaultInjector) *agent.Engine {
	t.Helper()
	engine, err := agent.NewEngine(agent.EngineConfig{
		Store: store, Tools: []agent.Tool{tool}, Faults: injector,
		Models: map[string]agent.Model{"history-model": agent.ModelFunc(faultHistoryModel)},
		Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "authenticated local test host"}, nil
		}),
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := engine.Close(ctx); err != nil {
			t.Errorf("close engine: %v", err)
		}
	})
	if err := engine.Register(faultDefinition()); err != nil {
		t.Fatal(err)
	}
	return engine
}

func faultSession(t *testing.T, engine *agent.Engine) *agent.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	session, err := engine.OpenSession(ctx, agent.SessionSpec{
		ID: "crash-session", Scope: faultScope, AgentID: faultDefinition().ID, AgentVersion: faultDefinition().Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func faultAwait(t *testing.T, handle *agent.RunHandle) agent.Boundary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	boundary, err := handle.AwaitBoundary(ctx)
	if err != nil {
		t.Fatalf("await boundary: %v", err)
	}
	return boundary
}

func faultContinue(t *testing.T, engine *agent.Engine, run agent.Run, signalID string) agent.Boundary {
	t.Helper()
	if run.Pending == nil {
		t.Fatal("suspended run has no pending request")
	}
	handle, err := engine.Signal(context.Background(), run.ID, agent.Signal{
		ID: signalID, Kind: agent.SignalContinue, Scope: faultScope,
		RequestID: run.Pending.ID, Checkpoint: run.Checkpoint,
	})
	if err != nil {
		t.Fatalf("continue at %s: %v", run.Reason, err)
	}
	return faultAwait(t, handle)
}

// TestCrashHelper is invoked only in a subprocess with an explicit environment
// opt-in. os.Exit bypasses every deferred cleanup, including SQLite Close.
func TestCrashHelper(t *testing.T) {
	if os.Getenv(faultHelperEnv) != "1" {
		t.Skip("subprocess crash helper")
	}
	dir := os.Getenv("AGENT_RUNTIME_CRASH_DIR")
	point := agent.FaultPoint(os.Getenv("AGENT_RUNTIME_CRASH_POINT"))
	mode := os.Getenv("AGENT_RUNTIME_CRASH_MODE")
	store, err := sqlite.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	engine := faultNewEngine(t, store, faultTool(dir, mode), func(at agent.FaultPoint, op agent.Operation) error {
		if at != point {
			return nil
		}
		encoded, err := json.Marshal(op)
		if err != nil {
			return err
		}
		if err := faultWriteSynced(filepath.Join(dir, "ready.json"), encoded, os.O_WRONLY|os.O_CREATE|os.O_TRUNC); err != nil {
			return err
		}
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(filepath.Join(dir, "exit-now")); err == nil {
				os.Exit(71)
			}
			select {
			case <-deadline.C:
				return errors.New("parent did not release crash handshake")
			case <-ticker.C:
			}
		}
	})
	handle, err := faultSession(t, engine).Start(context.Background(), faultInput())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	boundary, err := handle.AwaitBoundary(ctx)
	t.Fatalf("helper did not exit at %s: boundary=%s error=%v", point, boundary.Run.State, err)
}

func faultCrash(t *testing.T, point agent.FaultPoint, mode string, effects int) (string, agent.Operation) {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashHelper$", "-test.timeout=8s")
	cmd.Env = append(os.Environ(), faultHelperEnv+"=1", "AGENT_RUNTIME_CRASH_DIR="+dir,
		"AGENT_RUNTIME_CRASH_POINT="+string(point), "AGENT_RUNTIME_CRASH_MODE="+mode)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer readyCancel()
	var interrupted agent.Operation
	for {
		data, err := os.ReadFile(filepath.Join(dir, "ready.json"))
		if err == nil && json.Unmarshal(data, &interrupted) == nil {
			break
		}
		select {
		case <-readyCtx.Done():
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			waited = true
			t.Fatalf("child did not reach %s: %v\n%s", point, readyCtx.Err(), output.String())
		case <-time.After(time.Millisecond):
		}
	}
	// The engine is still alive and holding its original SQLite store here.
	other, err := sqlite.Open(filepath.Join(dir, "ledger.db"))
	if other != nil {
		_ = other.Close()
	}
	if !errors.Is(err, sqlite.ErrLocked) {
		t.Fatalf("SQLite ownership released before process death: %v", err)
	}
	faultRecords(t, dir, "effects", effects)
	if err := faultWriteSynced(filepath.Join(dir, "exit-now"), []byte("exit\n"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 71 {
		t.Fatalf("child exit = %v, want os.Exit(71)\n%s", err, output.String())
	}
	faultRecords(t, dir, "effects", effects)
	return dir, interrupted
}

func faultLoad(t *testing.T, store agent.Store) agent.State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	state, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func faultOnlyRun(t *testing.T, state agent.State) agent.Run {
	t.Helper()
	if len(state.Runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(state.Runs))
	}
	for _, run := range state.Runs {
		return run
	}
	panic("unreachable")
}

func faultOpen(t *testing.T, dir string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("reopen SQLite after process death: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func faultRecovered(t *testing.T, store agent.Store, dir, mode string) (*agent.Engine, agent.Run) {
	t.Helper()
	engine := faultNewEngine(t, store, faultTool(dir, mode), nil)
	// Opening the same session and starting the identical input only retrieves a
	// handle; neither recovery nor duplicate Start may silently dispatch work.
	handle, err := faultSession(t, engine).Start(context.Background(), faultInput())
	if err != nil {
		t.Fatal(err)
	}
	boundary := faultAwait(t, handle)
	run := boundary.Run
	if run.State != agent.Suspended || run.Pending == nil ||
		(run.Reason != agent.ReasonRecovery && run.Reason != agent.ReasonReconcile) {
		t.Fatalf("recovered run = %s/%s, pending=%+v", run.State, run.Reason, run.Pending)
	}
	if !reflect.DeepEqual(run.Definition, faultDefinition()) {
		t.Fatalf("recovery changed frozen definition: %+v", run.Definition)
	}
	return engine, run
}

func faultAssertCompleted(t *testing.T, store agent.Store, dir string, boundary agent.Boundary) {
	t.Helper()
	if boundary.Run.State != agent.Completed || boundary.Run.Result.Text != "done" {
		t.Fatalf("continued run = %s/%s: %+v", boundary.Run.State, boundary.Run.Reason, boundary.Run.Result)
	}
	state := faultLoad(t, store)
	if len(state.Operations) != 1 || len(boundary.Run.Operations) != 1 {
		t.Fatalf("safe continuation created duplicate operations: %+v", state.Operations)
	}
	op := state.Operations[boundary.Run.Operations[0]]
	if op.State != agent.Succeeded || !op.Observed {
		t.Fatalf("completed operation = %+v", op)
	}
	faultRecords(t, dir, "effects", 1)
}

func TestCrashRecoveryNonIdempotent(t *testing.T) {
	for _, test := range []struct {
		point   agent.FaultPoint
		state   agent.OperationState
		effects int
		safe    bool
	}{
		{agent.BeforePrepared, "", 0, true},
		{agent.AfterPrepared, agent.Prepared, 0, true},
		{agent.AfterInFlight, agent.InFlight, 0, false},
		{agent.AfterToolReturn, agent.InFlight, 1, false},
		{agent.BeforeResultCommit, agent.InFlight, 1, false},
	} {
		t.Run(string(test.point), func(t *testing.T) {
			dir, interrupted := faultCrash(t, test.point, "non-idempotent", test.effects)
			store := faultOpen(t, dir)
			before := faultLoad(t, store)
			crashed := faultOnlyRun(t, before)
			if crashed.State != agent.Running {
				t.Fatalf("pre-recovery run = %s, want Running", crashed.State)
			}
			if test.state == "" {
				if len(before.Operations) != 0 || len(crashed.Operations) != 0 || crashed.Counters.ToolOperations != 0 {
					t.Fatalf("BeforePrepared durably recorded an operation: %+v", before.Operations)
				}
			} else if op, ok := before.Operations[interrupted.ID]; !ok || op.State != test.state || len(before.Operations) != 1 {
				t.Fatalf("pre-recovery operation = %+v, exists=%v, want %s", op, ok, test.state)
			}
			engine, recovered := faultRecovered(t, store, dir, "non-idempotent")
			faultRecords(t, dir, "effects", test.effects)
			if test.safe {
				if recovered.Reason != agent.ReasonRecovery {
					t.Fatalf("safe recovery reason = %s", recovered.Reason)
				}
				boundary := faultContinue(t, engine, recovered, "continue-safe")
				faultAssertCompleted(t, store, dir, boundary)
				executions := faultRecords(t, dir, "executions", 1)
				op := faultLoad(t, store).Operations[boundary.Run.Operations[0]]
				if len(op.Attempts) != 1 || executions[0].Key != op.IdempotencyKey {
					t.Fatalf("safe operation dispatched incorrectly: %+v / %+v", op, executions)
				}
				if test.point == agent.AfterPrepared && op.ID != interrupted.ID {
					t.Fatalf("Prepared operation identity replaced: %s != %s", op.ID, interrupted.ID)
				}
				return
			}
			if recovered.Reason != agent.ReasonReconcile || recovered.Pending.OperationID != interrupted.ID {
				t.Fatalf("unknown recovery = %s, pending=%+v", recovered.Reason, recovered.Pending)
			}
			// Repeated Continue is never an authenticated resolution of an unknown
			// non-idempotent result, even if the first attempt caused no effect.
			for i := 0; i < 2; i++ {
				boundary := faultContinue(t, engine, recovered, fmt.Sprintf("continue-unknown-%d", i))
				recovered = boundary.Run
				if recovered.State != agent.Suspended || recovered.Reason != agent.ReasonReconcile {
					t.Fatalf("unknown Continue = %s/%s", recovered.State, recovered.Reason)
				}
				state := faultLoad(t, store)
				op := state.Operations[interrupted.ID]
				if len(state.Operations) != 1 || op.State != agent.Unknown || !op.Result.Unknown ||
					op.IdempotencyKey != interrupted.IdempotencyKey || !reflect.DeepEqual(op.Attempts, interrupted.Attempts) {
					t.Fatalf("unknown non-idempotent operation was replayed or settled: %+v", op)
				}
				if recovered.Counters.ModelRequests != crashed.Counters.ModelRequests {
					t.Fatal("unknown operation reached a fresh model request before reconciliation")
				}
				faultRecords(t, dir, "effects", test.effects)
				faultRecords(t, dir, "executions", test.effects)
			}
		})
	}
}

func TestCrashRecoveryIdempotentNotFoundRetriesSameKey(t *testing.T) {
	// The crash occurs after a durable effect, but before its result is recorded.
	// The recovered provider reports found=false; only its idempotency contract
	// permits another Execute, with the original operation/key and a new attempt.
	dir, interrupted := faultCrash(t, agent.AfterToolReturn, "idempotent-not-found", 1)
	store := faultOpen(t, dir)
	engine, recovered := faultRecovered(t, store, dir, "idempotent-not-found")
	if recovered.Reason != agent.ReasonReconcile {
		t.Fatalf("idempotent recovery reason = %s", recovered.Reason)
	}
	boundary := faultContinue(t, engine, recovered, "retry-idempotent")
	faultAssertCompleted(t, store, dir, boundary)
	op := faultLoad(t, store).Operations[interrupted.ID]
	if op.ID != interrupted.ID || op.IdempotencyKey != interrupted.IdempotencyKey || len(op.Attempts) != 2 || op.Attempts[0] == op.Attempts[1] {
		t.Fatalf("retry changed operation/key or failed to allocate an attempt: %+v", op)
	}
	executions := faultRecords(t, dir, "executions", 2)
	for i, execution := range executions {
		if execution.OperationID != interrupted.ID || execution.Key != interrupted.IdempotencyKey || execution.AttemptID != op.Attempts[i] {
			t.Fatalf("retry execution %d = %+v, operation=%+v", i, execution, op)
		}
	}
	lookups := faultRecords(t, dir, "lookups", 1)
	if lookups[0].Key != interrupted.IdempotencyKey {
		t.Fatalf("lookup did not use original key: %+v", lookups)
	}
}

var errFaultCommit = errors.New("injected durable operation commit failure")

type faultFailingStore struct {
	agent.Store
	state agent.OperationState
	fired atomic.Bool
}

func (store *faultFailingStore) Update(ctx context.Context, update func(*agent.State) error) error {
	return store.Store.Update(ctx, func(state *agent.State) error {
		if err := update(state); err != nil {
			return err
		}
		for _, operation := range state.Operations {
			if operation.State == store.state && store.fired.CompareAndSwap(false, true) {
				// Fail inside the real SQLite transaction, after the runtime has
				// produced its write set, so all state/audit mutations roll back.
				return errFaultCommit
			}
		}
		return nil
	})
}

func TestStoreCommitFailurePreventsToolDispatch(t *testing.T) {
	for _, target := range []agent.OperationState{agent.Prepared, agent.InFlight} {
		t.Run(string(target), func(t *testing.T) {
			dir := t.TempDir()
			store := faultOpen(t, dir)
			failing := &faultFailingStore{Store: store, state: target}
			engine := faultNewEngine(t, failing, faultTool(dir, "non-idempotent"), nil)
			handle, err := faultSession(t, engine).Start(context.Background(), faultInput())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, err = handle.AwaitBoundary(ctx)
			cancel()
			if !errors.Is(err, errFaultCommit) || !failing.fired.Load() {
				t.Fatalf("failed %s commit: got %v, injected=%v", target, err, failing.fired.Load())
			}
			// The scheduler watchdog parks the actor-less run as a recoverable
			// suspension; the failed settlement itself stays rolled back. Park
			// is asynchronous relative to the observer error, so poll for it.
			var state agent.State
			var run agent.Run
			parkDeadline := time.Now().Add(5 * time.Second)
			for {
				state = faultLoad(t, store)
				run = faultOnlyRun(t, state)
				if run.State == agent.Suspended {
					break
				}
				if run.State != agent.Running {
					t.Fatalf("failed commit changed run to %s", run.State)
				}
				if time.Now().After(parkDeadline) {
					t.Fatal("watchdog never parked the orphaned run")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if run.Reason != agent.ReasonRecovery || run.Pending == nil || run.Pending.Kind != agent.ReasonRecovery {
				t.Fatalf("watchdog park shape: %s/%s pending=%+v", run.State, run.Reason, run.Pending)
			}
			if target == agent.Prepared {
				if len(state.Operations) != 0 || run.Counters.ToolOperations != 0 {
					t.Fatalf("failed Prepared transaction leaked: %+v", state.Operations)
				}
			} else {
				if len(state.Operations) != 1 {
					t.Fatalf("operations = %d, want one Prepared", len(state.Operations))
				}
				for _, operation := range state.Operations {
					if operation.State != agent.Prepared || len(operation.Attempts) != 0 {
						t.Fatalf("failed InFlight transaction leaked: %+v", operation)
					}
				}
			}
			for _, event := range state.Events {
				if event.Kind == "operation_dispatched" || (target == agent.Prepared && event.Kind == "operation_prepared") {
					t.Fatalf("rolled-back commit leaked audit event: %+v", event)
				}
			}
			faultRecords(t, dir, "executions", 0)
			faultRecords(t, dir, "effects", 0)
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
			err = engine.Close(closeCtx)
			closeCancel()
			if err != nil {
				t.Fatal(err)
			}
			// Reopening proves the rollback is durable and the undispatched
			// operation can still be safely completed exactly once.
			reopened := faultOpen(t, dir)
			restarted, recovered := faultRecovered(t, reopened, dir, "non-idempotent")
			if recovered.Reason != agent.ReasonRecovery {
				t.Fatalf("failed commit required unknown reconciliation: %s", recovered.Reason)
			}
			faultAssertCompleted(t, reopened, dir, faultContinue(t, restarted, recovered, "continue-after-store-failure"))
			faultRecords(t, dir, "executions", 1)
		})
	}
}
