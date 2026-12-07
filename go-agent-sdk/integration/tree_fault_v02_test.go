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
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

// 本文件仅使用本地 SQLite 与 fsync 磁盘工具，不调用外部 API。
// 单独执行：go test ./integration -run '^TestTreeV02Crash' -count=1 -v
// 真崩溃由 TestTreeV02CrashHelper 的 os.Exit(71) 产生，绝不以 Close 模拟。
// spawn 闭环保留 child/控制操作身份；Waiting 闭环保留原审批或 Unknown，
// 经 ResumeTree、child Signal 与账本对账后汇总，磁盘业务副作用始终仅一次。
const treeFaultHelperEnv = "AGENT_RUNTIME_TREE_V02_CRASH_HELPER"

func treeFaultDefinitions() (agent.AgentDefinition, agent.AgentDefinition) {
	child := agent.AgentDefinition{
		ID: "worker1", Version: "1", Model: "tree-fault-child", Strategy: "react",
		Instructions: "Perform the durable action once, then report its persisted observation.",
		Tools:        []agent.ToolRef{{Name: "durable-action", Version: "1"}}, Supervision: agent.NoSupervision,
	}
	// A non-delegating leaf must still explicitly accept delegated writes.
	child.Delegation = agent.DelegationPolicy{Enabled: false, AllowWrites: true}
	root := agent.AgentDefinition{
		ID: "tree-fault-root", Version: "1", Model: "tree-fault-root", Strategy: "react",
		Instructions: "Spawn one worker, wait for it, and summarize its actual result.",
		Tools:        []agent.ToolRef{{Name: "durable-action", Version: "1"}}, Supervision: agent.NoSupervision,
	}
	root.Delegation = agent.DelegationPolicy{
		Enabled: true, AllowedRoles: []agent.AgentRef{{ID: child.ID, Version: child.Version}}, AllowWrites: true,
		MaxConcurrent: 1, MaxTotalSpawns: 1, MaxDepth: 1, MaxControlOps: 8,
	}
	return root, child
}

func treeFaultInput() agent.Input {
	return agent.Input{ID: "tree-crash-input", Goal: "Delegate one durable action and join its receipt", Budget: agent.Budget{
		ModelRequests: 16, ToolOperations: 16, ActiveDuration: time.Minute,
		RequestTimeout: 3 * time.Second, ToolTimeout: 3 * time.Second,
	}}
}

func treeFaultCall(id, name string, args any) agent.ModelResponse {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	// Zero usage is known; there is deliberately no token-limit workaround here.
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: id, Name: name, Arguments: raw}}}
}

// Both models are stateless: only durable model-visible history determines the
// next step, including the child ID used by wait_all. No test-side phase counter.
func treeFaultRootModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	var receipt agent.ChildReceipt
	for _, message := range req.Messages {
		if message.Role != "tool" {
			continue
		}
		switch message.ToolCallID {
		case "spawn-leaf":
			if err := json.Unmarshal(message.JSON, &receipt); err != nil {
				return agent.ModelResponse{}, fmt.Errorf("spawn receipt: %w", err)
			}
			if receipt.ChildRunID == "" || receipt.OperationID == "" || receipt.ParentRunID != req.RunID {
				return agent.ModelResponse{}, fmt.Errorf("invalid spawn receipt: %+v", receipt)
			}
		case "wait-all":
			var result agent.WaitResult
			if err := json.Unmarshal(message.JSON, &result); err != nil {
				return agent.ModelResponse{}, fmt.Errorf("wait receipt: %w", err)
			}
			if result.TimedOut || len(result.Results) != 1 || result.Results[0].State != agent.Completed || result.Results[0].Result.Text != "done" {
				return agent.ModelResponse{}, fmt.Errorf("cannot summarize incomplete child: %+v", result)
			}
			return agent.ModelResponse{Complete: true, Text: "joined child: done", JSON: message.JSON}, nil
		}
	}
	if receipt.ChildRunID == "" {
		return treeFaultCall("spawn-leaf", "spawn_agent", agent.SpawnSpec{
			CommandID: "one-leaf", Role: agent.AgentRef{ID: "worker1", Version: "1"}, Task: "Perform one durable action", SeedMode: agent.SeedIsolated,
		}), nil
	}
	return treeFaultCall("wait-all", "wait_agents", agent.WaitSpec{Targets: []agent.RunID{receipt.ChildRunID}, Mode: agent.WaitAll}), nil
}

func treeFaultNewEngine(t *testing.T, store agent.Store, dir, mode string, injector agent.FaultInjector) *agent.Engine {
	t.Helper()
	effect := agent.NonIdempotent
	if mode == "spawn" {
		effect = agent.Idempotent
	}
	engine, err := agent.NewEngine(agent.EngineConfig{
		Store: store, Tools: []agent.Tool{&faultDiskTool{dir: dir, effect: effect}}, Faults: injector,
		Models: map[string]agent.Model{
			"tree-fault-root": agent.ModelFunc(treeFaultRootModel), "tree-fault-child": agent.ModelFunc(faultHistoryModel),
		},
		Authorizer: agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			decision := agent.Allow
			if req.Tool.Name == "durable-action" && mode != "unknown" {
				decision = agent.RequireApproval
			}
			return agent.AuthorizationDecision{Decision: decision, Basis: "authenticated local tree test host", PolicyRevision: "tree-test-v1"}, nil
		}),
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := engine.Close(ctx); err != nil {
			t.Errorf("close tree engine: %v", err)
		}
	})
	root, child := treeFaultDefinitions()
	for _, definition := range []agent.AgentDefinition{child, root} {
		if err := engine.Register(definition); err != nil {
			t.Fatal(err)
		}
	}
	return engine
}

func treeFaultSession(t *testing.T, engine *agent.Engine) *agent.Session {
	t.Helper()
	root, _ := treeFaultDefinitions()
	session, err := engine.OpenSession(context.Background(), agent.SessionSpec{
		ID: "tree-crash-session", Scope: faultScope, AgentID: root.ID, AgentVersion: root.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func treeFaultNodes(t *testing.T, state agent.State) (agent.Run, agent.Run) {
	t.Helper()
	if len(state.Runs) != 2 || len(state.AgentLinks) != 1 {
		t.Fatalf("expected one root and its one durable child: runs=%+v links=%+v", state.Runs, state.AgentLinks)
	}
	for _, link := range state.AgentLinks {
		root, child := state.Runs[link.ParentRunID], state.Runs[link.ChildRunID]
		if root.ID == "" || child.ParentRunID != root.ID || child.RootRunID != root.ID || child.ID == root.ID {
			t.Fatalf("broken tree identity: root=%+v child=%+v link=%+v", root, child, link)
		}
		return root, child
	}
	panic("unreachable")
}

func treeFaultEventually(t *testing.T, store agent.Store, what string, predicate func(agent.State) bool) agent.State {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		state := faultLoad(t, store)
		if predicate(state) {
			return state
		}
		select {
		case <-deadline.C:
			runs := map[agent.RunID]string{}
			operations := map[agent.OperationID]string{}
			for id, run := range state.Runs {
				runs[id] = fmt.Sprintf("%s/%s pending=%+v error=%v", run.State, run.Reason, run.Pending, run.Result.Error)
			}
			for id, operation := range state.Operations {
				operations[id] = fmt.Sprintf("%s/%s error=%v", operation.Tool.Name, operation.State, operation.Result.Error)
			}
			t.Fatalf("waiting for %s: runs=%v operations=%v waits=%+v", what, runs, operations, state.Waits)
		case <-ticker.C:
		}
	}
}

// The fault callback writes a durable handshake and then exits the entire Go
// test process. Deferred Engine/Store cleanup cannot turn Waiting into Cancelled.
func TestTreeV02CrashHelper(t *testing.T) {
	if os.Getenv(treeFaultHelperEnv) != "1" {
		t.Skip("subprocess-only real crash helper")
	}
	dir, mode := os.Getenv("TREE_V02_CRASH_DIR"), os.Getenv("TREE_V02_CRASH_MODE")
	store, err := sqlite.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	point := agent.BeforeChildLaunch
	if mode == "approval" {
		point = agent.AfterRuntimeCommit
	} else if mode == "unknown" {
		point = agent.AfterToolReturn
	}
	engine := treeFaultNewEngine(t, store, dir, mode, func(at agent.FaultPoint, op agent.Operation) error {
		if at != point || mode == "approval" && op.Tool.Name != "wait_agents" || mode == "unknown" && op.Tool.Name != "durable-action" {
			return nil
		}
		if mode != "spawn" {
			state := treeFaultEventually(t, store, "root Waiting and child crash gate", func(state agent.State) bool {
				root, child := treeFaultNodes(t, state)
				if root.State.Terminal() || child.State.Terminal() {
					return true
				}
				if root.State != agent.Waiting || state.Waits[root.ID].Mode != agent.WaitAll {
					return false
				}
				return mode == "unknown" || child.State == agent.Suspended && child.Reason == agent.ReasonApproval && child.Pending != nil
			})
			root, child := treeFaultNodes(t, state)
			if root.State.Terminal() || child.State.Terminal() {
				return fmt.Errorf("tree terminated before crash gate: root=%s error=%v child=%s error=%v", root.State, root.Result.Error, child.State, child.Result.Error)
			}
		}
		if err := faultAppend(filepath.Join(dir, "ready.jsonl"), op); err != nil {
			return err
		}
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			if _, err := os.Stat(filepath.Join(dir, "exit-now")); err == nil {
				os.Exit(71)
			}
			select {
			case <-deadline.C:
				return errors.New("parent did not release tree crash handshake")
			case <-time.After(time.Millisecond):
			}
		}
	})
	handle, err := treeFaultSession(t, engine).Start(context.Background(), treeFaultInput())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	// A child approval is intentionally not the root boundary.
	boundary, err := handle.AwaitBoundary(ctx)
	t.Fatalf("helper did not os.Exit(71): mode=%s root=%s result_error=%v err=%v", mode, boundary.Run.State, boundary.Run.Result.Error, err)
}

func treeFaultCrash(t *testing.T, mode string, effects int) (string, agent.Operation) {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTreeV02CrashHelper$", "-test.timeout=12s")
	cmd.Env = append(os.Environ(), treeFaultHelperEnv+"=1", "TREE_V02_CRASH_DIR="+dir, "TREE_V02_CRASH_MODE="+mode)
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
	var interrupted agent.Operation
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(dir, "ready.jsonl"))
		if err == nil && json.Unmarshal(bytes.TrimSpace(data), &interrupted) == nil {
			break
		}
		select {
		case <-deadline.C:
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			waited = true
			t.Fatalf("tree child did not reach %s crash: %s", mode, output.String())
		case <-time.After(2 * time.Millisecond):
		}
	}
	other, err := sqlite.Open(filepath.Join(dir, "ledger.db"))
	if other != nil {
		_ = other.Close()
	}
	if !errors.Is(err, sqlite.ErrLocked) {
		t.Fatalf("SQLite ownership released before real process death: %v", err)
	}
	faultRecords(t, dir, "effects", effects)
	if err := faultWriteSynced(filepath.Join(dir, "exit-now"), []byte("exit\n"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 71 {
		t.Fatalf("tree child exit=%v, want os.Exit(71): %s", err, output.String())
	}
	faultRecords(t, dir, "effects", effects)
	return dir, interrupted
}

func treeFaultSignal(run agent.Run, id string, kind agent.SignalKind) agent.Signal {
	return agent.Signal{ID: id, Kind: kind, Scope: faultScope, RequestID: run.Pending.ID,
		Checkpoint: run.Checkpoint, OperationID: run.Pending.OperationID, Text: "authenticated local test operator"}
}

func treeFaultRecover(t *testing.T, store agent.Store, dir, mode string, effects int) (*agent.Engine, agent.TreeSnapshot) {
	t.Helper()
	before := faultLoad(t, store)
	oldRoot, oldChild := treeFaultNodes(t, before)
	engine := treeFaultNewEngine(t, store, dir, mode, nil)
	tree, err := engine.InspectTree(context.Background(), oldRoot.ID, faultScope)
	if err != nil {
		t.Fatal(err)
	}
	recovered := faultLoad(t, store)
	root, child := treeFaultNodes(t, recovered)
	if tree.Root.ID != oldRoot.ID || len(tree.Links) != 1 || tree.Links[0] != before.AgentLinks[oldChild.ID] ||
		!recovered.Trees[root.ID].RecoveryHold || tree.Version != recovered.Trees[root.ID].Version {
		t.Fatalf("InspectTree lost tree identity/recovery hold: tree=%+v control=%+v", tree, recovered.Trees[root.ID])
	}
	if root.State != agent.Suspended || root.Reason != agent.ReasonRecovery || root.Pending == nil {
		t.Fatalf("root not held for explicit recovery: %+v", root)
	}
	for _, run := range []agent.Run{root, child} {
		if run.Pending == nil {
			t.Fatalf("recovered node missing pending gate: %+v", run)
		}
		_, err := engine.Signal(context.Background(), run.ID, treeFaultSignal(run, "blocked-by-tree-hold", agent.SignalContinue))
		var runtimeErr *agent.RuntimeError
		if !errors.As(err, &runtimeErr) || runtimeErr.Code != "recovery_hold" {
			t.Fatalf("Signal bypassed tree recovery hold for %s: %v", run.ID, err)
		}
	}
	// Duplicate admission and scheduler ticks must not auto-execute recovered work.
	handle, err := treeFaultSession(t, engine).Start(context.Background(), treeFaultInput())
	if err != nil || handle.RunID() != root.ID {
		t.Fatalf("duplicate Start lost recovered root: handle=%v err=%v", handle, err)
	}
	time.Sleep(120 * time.Millisecond)
	after := faultLoad(t, store)
	if !reflect.DeepEqual(after.Runs, recovered.Runs) || !reflect.DeepEqual(after.Operations, recovered.Operations) || !reflect.DeepEqual(after.Requests, recovered.Requests) {
		t.Fatal("NewEngine/duplicate Start/scheduler silently executed a held tree")
	}
	faultRecords(t, dir, "effects", effects)
	faultRecords(t, dir, "executions", effects)
	if _, err := engine.ResumeTree(context.Background(), root.ID, faultScope, tree.Version-1); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("stale ResumeTree accepted: %v", err)
	}
	return engine, tree
}

func treeFaultResume(t *testing.T, engine *agent.Engine, tree agent.TreeSnapshot) {
	t.Helper()
	if _, err := engine.ResumeTree(context.Background(), tree.Root.ID, faultScope, tree.Version); err != nil {
		t.Fatalf("explicit ResumeTree: %v", err)
	}
	if _, err := engine.ResumeTree(context.Background(), tree.Root.ID, faultScope, tree.Version); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("duplicate/stale ResumeTree accepted: %v", err)
	}
}

func treeFaultAssertCompleted(t *testing.T, store agent.Store, dir string, rootID, childID agent.RunID, spawn agent.Operation, external agent.Operation) {
	t.Helper()
	state := treeFaultEventually(t, store, "root summary of completed child", func(st agent.State) bool { return st.Runs[rootID].State.Terminal() })
	root, child := treeFaultNodes(t, state)
	if root.ID != rootID || child.ID != childID || root.State != agent.Completed || root.Result.Text != "joined child: done" || child.State != agent.Completed || child.Result.Text != "done" {
		t.Fatalf("tree did not complete original root/child: root=%+v child=%+v", root, child)
	}
	var summary agent.WaitResult
	if err := json.Unmarshal(root.Result.JSON, &summary); err != nil || len(summary.Results) != 1 || summary.Results[0].RunID != childID {
		t.Fatalf("root did not summarize original child's wait receipt: %+v err=%v", summary, err)
	}
	if state.Trees[rootID].RecoveryHold || state.Trees[rootID].TotalSpawns != 1 || len(state.Waits) != 0 || len(state.Operations) != 3 {
		t.Fatalf("leaked wait, hold, or duplicate operation: trees=%+v waits=%+v ops=%+v", state.Trees, state.Waits, state.Operations)
	}
	for _, id := range root.Operations {
		op := state.Operations[id]
		if op.Kind != agent.RuntimeControl || op.State != agent.Succeeded || !op.Observed {
			t.Fatalf("root control was not durably observed: %+v", op)
		}
	}
	settledSpawn := state.Operations[spawn.ID]
	if settledSpawn.IdempotencyKey != spawn.IdempotencyKey || settledSpawn.Digest != spawn.Digest || !reflect.DeepEqual(settledSpawn.Attempts, spawn.Attempts) {
		t.Fatalf("spawn operation identity/attempt changed: before=%+v after=%+v", spawn, settledSpawn)
	}
	settled := state.Operations[external.ID]
	if len(child.Operations) != 1 || child.Operations[0] != external.ID || settled.Kind != agent.ExternalOperation || settled.State != agent.Succeeded || !settled.Observed || settled.Result.Unknown ||
		settled.IdempotencyKey != external.IdempotencyKey || settled.Digest != external.Digest || len(settled.Attempts) != 1 {
		t.Fatalf("child operation identity or execution count changed: before=%+v after=%+v", external, settled)
	}
	records := faultRecords(t, dir, "executions", 1)
	if records[0].OperationID != external.ID || records[0].Key != external.IdempotencyKey || records[0].AttemptID != settled.Attempts[0] {
		t.Fatalf("disk execution lost ledger identity: execution=%+v operation=%+v", records, settled)
	}
	faultRecords(t, dir, "effects", 1)
}

func TestTreeV02CrashSpawnCommittedBeforeChildLaunch(t *testing.T) {
	dir, interrupted := treeFaultCrash(t, "spawn", 0)
	store := faultOpen(t, dir)
	before := faultLoad(t, store)
	root, child := treeFaultNodes(t, before)
	spawn := before.Operations[interrupted.ID]
	if spawn.Tool.Name != "spawn_agent" || spawn.Kind != agent.RuntimeControl || spawn.State != agent.Succeeded ||
		before.AgentLinks[child.ID].OperationID != spawn.ID || len(child.RequestIDs) != 0 || len(child.Operations) != 0 || len(spawn.Attempts) != 1 {
		t.Fatalf("crash was not after durable spawn and before child model/tool launch: child=%+v spawn=%+v", child, spawn)
	}
	var receipt agent.ChildReceipt
	if err := json.Unmarshal(spawn.Result.JSON, &receipt); err != nil || receipt.ChildRunID != child.ID || receipt.OperationID != spawn.ID {
		t.Fatalf("spawn lost durable child receipt: %+v err=%v", receipt, err)
	}
	engine, tree := treeFaultRecover(t, store, dir, "spawn", 0)
	treeFaultResume(t, engine, tree)
	state := treeFaultEventually(t, store, "resumed child approval and root wait", func(st agent.State) bool {
		return st.Runs[root.ID].State == agent.Waiting && st.Runs[child.ID].Reason == agent.ReasonApproval
	})
	paused := state.Runs[child.ID]
	external := state.Operations[paused.Pending.OperationID]
	faultRecords(t, dir, "executions", 0)
	if _, err := engine.Signal(context.Background(), child.ID, treeFaultSignal(paused, "approve-original-child", agent.SignalApprove)); err != nil {
		t.Fatal(err)
	}
	treeFaultAssertCompleted(t, store, dir, root.ID, child.ID, spawn, external)
}

func TestTreeV02CrashWaitingPreservesChildGate(t *testing.T) {
	for _, mode := range []string{"approval", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			effects := 0
			if mode == "unknown" {
				effects = 1
			}
			dir, interrupted := treeFaultCrash(t, mode, effects)
			store := faultOpen(t, dir)
			before := faultLoad(t, store)
			root, child := treeFaultNodes(t, before)
			wait := before.Waits[root.ID]
			if root.State != agent.Waiting || wait.OperationID == "" || wait.Mode != agent.WaitAll || !reflect.DeepEqual(wait.Targets, []agent.RunID{child.ID}) || before.Operations[wait.OperationID].State != agent.InFlight {
				t.Fatalf("root was not durably Waiting at process death: root=%+v wait=%+v", root, wait)
			}
			spawn := before.Operations[before.AgentLinks[child.ID].OperationID]
			if len(child.Operations) != 1 {
				t.Fatalf("child external ledger missing: %+v", child)
			}
			external := before.Operations[child.Operations[0]]
			if mode == "approval" {
				if interrupted.ID != wait.OperationID || child.Reason != agent.ReasonApproval || child.Pending == nil || external.State != agent.Prepared || len(external.Attempts) != 0 {
					t.Fatalf("approval was not original pre-crash gate: child=%+v operation=%+v", child, external)
				}
			} else if interrupted.ID != external.ID || external.State != agent.InFlight || len(external.Attempts) != 1 {
				t.Fatalf("crash was not child AfterToolReturn: interrupted=%+v external=%+v", interrupted, external)
			}
			engine, tree := treeFaultRecover(t, store, dir, mode, effects)
			recovered := faultLoad(t, store).Runs[child.ID]
			wantReason := agent.ReasonReconcile
			if mode == "approval" {
				wantReason = agent.ReasonApproval
				if !reflect.DeepEqual(recovered, child) {
					t.Fatalf("restart rewrote original approval: before=%+v after=%+v", child, recovered)
				}
			}
			if recovered.State != agent.Suspended || recovered.Reason != wantReason || recovered.Pending == nil || recovered.Pending.OperationID != external.ID {
				t.Fatalf("child lost its original operation gate: %+v", recovered)
			}
			treeFaultResume(t, engine, tree)
			state := treeFaultEventually(t, store, "ResumeTree restores only root's persistent wait", func(st agent.State) bool { return st.Runs[root.ID].State == agent.Waiting })
			if state.Trees[root.ID].RecoveryHold || !reflect.DeepEqual(state.Runs[child.ID], recovered) || !reflect.DeepEqual(state.Waits[root.ID], wait) {
				t.Fatalf("ResumeTree consumed child approval/Unknown or changed wait: child=%+v wait=%+v", state.Runs[child.ID], state.Waits[root.ID])
			}
			faultRecords(t, dir, "effects", effects)
			faultRecords(t, dir, "executions", effects)
			if mode == "approval" {
				if _, err := engine.Signal(context.Background(), child.ID, treeFaultSignal(recovered, "continue-is-not-approval", agent.SignalContinue)); !errors.Is(err, agent.ErrConflict) {
					t.Fatalf("Continue bypassed original child approval: %v", err)
				}
				if _, err := engine.Signal(context.Background(), child.ID, treeFaultSignal(recovered, "approve-preserved-child", agent.SignalApprove)); err != nil {
					t.Fatal(err)
				}
			} else {
				// Non-idempotent, non-QueryableTool: Continue can neither infer the
				// receipt nor replay Execute, even when the effect is visible on disk.
				for i := 0; i < 2; i++ {
					handle, err := engine.Signal(context.Background(), child.ID, treeFaultSignal(recovered, fmt.Sprintf("continue-unknown-%d", i), agent.SignalContinue))
					if err != nil {
						t.Fatal(err)
					}
					recovered = faultAwait(t, handle).Run
					state = faultLoad(t, store)
					op := state.Operations[external.ID]
					if recovered.State != agent.Suspended || recovered.Reason != agent.ReasonReconcile || op.State != agent.Unknown || !op.Result.Unknown ||
						op.IdempotencyKey != external.IdempotencyKey || !reflect.DeepEqual(op.Attempts, external.Attempts) || recovered.Counters.ModelRequests != child.Counters.ModelRequests || len(state.Operations) != 3 || state.Runs[root.ID].State != agent.Waiting {
						t.Fatalf("Unknown child was replayed/settled or root advanced: child=%+v op=%+v root=%+v", recovered, op, state.Runs[root.ID])
					}
					faultRecords(t, dir, "effects", 1)
					faultRecords(t, dir, "executions", 1)
				}
				// Query the durable local business ledger, then provide an explicit
				// authenticated host reconciliation; the tool intentionally has no Lookup.
				receipts := faultRecords(t, dir, "effects", 1)
				if receipts[0].OperationID != external.ID || receipts[0].Key != external.IdempotencyKey || receipts[0].AttemptID != external.Attempts[0] {
					t.Fatalf("business receipt does not identify original unknown operation: %+v", receipts)
				}
				signal := treeFaultSignal(recovered, "reconcile-disk-receipt", agent.SignalReconcile)
				signal.Resolution = &agent.ToolResult{Text: "durable action committed"}
				wrong := signal
				wrong.Scope.Subject = "unauthenticated-other-host"
				if _, err := engine.Signal(context.Background(), child.ID, wrong); !errors.Is(err, agent.ErrNotFound) {
					t.Fatalf("foreign scope reconciled Unknown: %v", err)
				}
				if _, err := engine.Signal(context.Background(), child.ID, signal); err != nil {
					t.Fatalf("authenticated reconciliation: %v", err)
				}
			}
			treeFaultAssertCompleted(t, store, dir, root.ID, child.ID, spawn, external)
		})
	}
}
