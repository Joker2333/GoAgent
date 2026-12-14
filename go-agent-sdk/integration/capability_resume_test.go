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
	"strings"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

const capabilityCrashEnv = "AGENT_CAPABILITY_CRASH_HELPER"

func capabilityCrashAdapter(r agent.Result) agent.Result {
	var out struct {
		Delivery struct {
			Produces []string `json:"produces"`
		} `json:"delivery"`
	}
	if json.Unmarshal([]byte(r.Text), &out) == nil {
		r.Produces = out.Delivery.Produces
	}
	return r
}

func capabilityCrashDefinitions() (agent.AgentDefinition, agent.AgentDefinition) {
	leaf := agent.AgentDefinition{ID: "cap-leaf", Version: "1", Model: "cap-leaf"}
	root := agent.AgentDefinition{ID: "cap-root", Version: "1", Model: "cap-root", AgentDefinitionV02: agent.AgentDefinitionV02{Delegation: agent.DelegationPolicy{Enabled: true, AllowedRoles: []agent.AgentRef{{ID: leaf.ID, Version: leaf.Version}}, MaxConcurrent: 2, MaxTotalSpawns: 4, MaxDepth: 2, MaxControlOps: 16}}}
	return root, leaf
}

func capabilityCrashEngine(t *testing.T, store agent.Store, mode, dir string, helper bool) *agent.Engine {
	t.Helper()
	root, leaf := capabilityCrashDefinitions()
	var engine *agent.Engine
	main := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		hasSummary := false
		for _, m := range req.Messages {
			hasSummary = hasSummary || m.Origin == "host_tree_context" && strings.Contains(m.Text, "durable-before-crash")
		}
		if !hasSummary {
			if !helper {
				return agent.ModelResponse{}, fmt.Errorf("recovered root lost durable host summary")
			}
			if err := engine.SetTreeContext(context.Background(), req.RunID, faultScope, "summary", "durable-before-crash"); err != nil {
				return agent.ModelResponse{}, err
			}
		}
		for _, m := range req.Messages {
			if m.Origin == "capability_satisfied" || m.Origin == "capability_timeout" || m.Role == "tool" && m.ToolCallID == "joined-all" {
				return agent.ModelResponse{Text: "resumed " + mode, Complete: true, Usage: agent.Usage{InputTokens: 2, OutputTokens: 1}}, nil
			}
		}
		if mode == "timeout" {
			return treeFaultCall("timeout", "wait_capability", agent.CapabilityWaitSpec{Requires: []string{"never"}, Timeout: time.Second}), nil
		}
		var receipts []agent.ChildReceipt
		for _, m := range req.Messages {
			if m.Role == "tool" {
				var c agent.ChildReceipt
				if json.Unmarshal(m.JSON, &c) == nil && c.ChildRunID != "" {
					receipts = append(receipts, c)
				}
			}
		}
		if len(receipts) == 0 {
			a, _ := json.Marshal(agent.SpawnSpec{CommandID: "consumer", Role: agent.AgentRef{ID: leaf.ID, Version: leaf.Version}, Task: "consumer", Requires: []string{" K ", "k"}})
			b, _ := json.Marshal(agent.SpawnSpec{CommandID: "producer", Role: agent.AgentRef{ID: leaf.ID, Version: leaf.Version}, Task: "producer"})
			return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "consumer", Name: "spawn_agent", Arguments: a}, {ID: "producer", Name: "spawn_agent", Arguments: b}}, Usage: agent.Usage{InputTokens: 2, OutputTokens: 1}}, nil
		}
		if mode == "satisfied" {
			targets := make([]agent.RunID, 0, len(receipts))
			for _, receipt := range receipts {
				targets = append(targets, receipt.ChildRunID)
			}
			return treeFaultCall("joined-all", "wait_agents", agent.WaitSpec{Targets: targets, Mode: agent.WaitAll}), nil
		}
		return treeFaultCall("cap-wait", "wait_capability", agent.CapabilityWaitSpec{Requires: []string{"k"}}), nil
	})
	worker := agent.ModelFunc(func(ctx context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		hasSummary := false
		for _, m := range req.Messages {
			hasSummary = hasSummary || m.Origin == "host_tree_context" && strings.Contains(m.Text, "durable-before-crash")
		}
		if !hasSummary {
			return agent.ModelResponse{}, fmt.Errorf("newborn/recovered leaf lost durable host summary")
		}
		task := req.Messages[0].Text
		if task == "producer" {
			if helper && mode == "unsatisfied" {
				<-ctx.Done()
				return agent.ModelResponse{}, ctx.Err()
			}
			return agent.ModelResponse{Complete: true, Text: `{"outcome":"solve","delivery":{"text":"real model delivery","produces":["K"," k "]},"verification":"verified"}`, Usage: agent.Usage{InputTokens: 2, OutputTokens: 1}}, nil
		}
		seen := false
		for _, m := range req.Messages {
			seen = seen || m.Origin == "capability_satisfied"
		}
		if !seen {
			return agent.ModelResponse{}, fmt.Errorf("resumed consumer has no capability evidence")
		}
		return agent.ModelResponse{Complete: true, Text: "consumed", Usage: agent.Usage{InputTokens: 2, OutputTokens: 1}}, nil
	})
	cfg := agent.EngineConfig{EngineConfigV02: agent.EngineConfigV02{ResultAdapter: capabilityCrashAdapter}, Store: store, Models: map[string]agent.Model{"cap-root": main, "cap-leaf": worker}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.Allow}, nil
	})}
	if helper && mode != "timeout" {
		cfg.Faults = func(at agent.FaultPoint, op agent.Operation) error {
			if at != agent.BeforeChildLaunch {
				return nil
			}
			var spec agent.SpawnSpec
			target := "consumer"
			if mode == "unsatisfied" {
				target = "producer"
			}
			if json.Unmarshal(op.Arguments, &spec) != nil || spec.Task != target {
				return nil
			}
			if mode == "unsatisfied" {
				// Crash after launch commitment but before the producer's first
				// request. Killing a dispatched finite-token request correctly
				// retains unknown exposure and blocks new requests; that existing
				// budget safety boundary is not capability-wait recovery failure.
				treeFaultEventually(t, store, "two committed capability waits", func(st agent.State) bool {
					n := 0
					for _, w := range st.Waits {
						if w.Kind == agent.WaitCapability {
							n++
						}
					}
					return n == 2
				})
			} else {
				treeFaultEventually(t, store, "root joined while consumer capability launch is frozen", func(st agent.State) bool {
					for id, r := range st.Runs {
						if r.ParentRunID == "" {
							return r.State == agent.Waiting && st.Waits[id].Mode == agent.WaitAll
						}
					}
					return false
				})
			}
			if err := capabilityWriteMarker(filepath.Join(dir, "ready")); err != nil {
				return err
			}
			select {} // Parent sends SIGKILL. No defer, Close, or return can clean up.
		}
	}
	e, err := agent.NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	engine = e
	for _, d := range []agent.AgentDefinition{leaf, root} {
		if err := e.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	if !helper {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := e.Close(ctx); err != nil {
				t.Errorf("close recovered engine: %v", err)
			}
		})
	}
	return e
}

func capabilityWriteMarker(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString("committed\n"); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// Called as a real separate process. It neither fabricates State nor mutates
// a wait/index: all work goes through Engine and the runtime ToolGateway.
func TestCapabilityCrashHelper(t *testing.T) {
	if os.Getenv(capabilityCrashEnv) != "1" {
		return
	}
	dir, mode := os.Getenv("AGENT_CAP_CRASH_DIR"), os.Getenv("AGENT_CAP_CRASH_MODE")
	store, err := sqlite.Open(filepath.Join(dir, "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	e := capabilityCrashEngine(t, store, mode, dir, true)
	root, _ := capabilityCrashDefinitions()
	s, err := e.OpenSession(context.Background(), agent.SessionSpec{ID: "cap-session", Scope: faultScope, AgentID: root.ID, AgentVersion: root.Version})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(context.Background(), agent.Input{ID: "cap-input", Goal: "resume actual cap waits", Budget: agent.Budget{ModelRequests: 32, ToolOperations: 32, Tokens: 1000000, ActiveDuration: time.Minute}}); err != nil {
		t.Fatal(err)
	}
	if mode == "timeout" {
		treeFaultEventually(t, store, "durable capability waits", func(st agent.State) bool {
			n := 0
			for _, w := range st.Waits {
				if w.Kind == agent.WaitCapability {
					n++
				}
			}
			return n == 1
		})
		if err := capabilityWriteMarker(filepath.Join(dir, "ready")); err != nil {
			t.Fatal(err)
		}
	}
	select {}
}

func TestCapabilitySIGKILLResumeTree(t *testing.T) {
	for _, mode := range []string{"unsatisfied", "satisfied", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCapabilityCrashHelper$", "-test.timeout=18s")
			cmd.Env = append(os.Environ(), capabilityCrashEnv+"=1", "AGENT_CAP_CRASH_DIR="+dir, "AGENT_CAP_CRASH_MODE="+mode)
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			ready, cancelReady := context.WithTimeout(ctx, 8*time.Second)
			defer cancelReady()
			for {
				if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
					break
				}
				select {
				case <-ready.Done():
					t.Fatalf("helper marker: %v %s", ready.Err(), output.String())
				case <-time.After(2 * time.Millisecond):
				}
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			waited = true
			var killed *exec.ExitError
			if !errors.As(err, &killed) || !strings.Contains(killed.Error(), "killed") {
				t.Fatalf("not killed: %v %s", err, output.String())
			}
			store, err := sqlite.Open(filepath.Join(dir, "engine.db"))
			if err != nil {
				t.Fatal(err)
			}
			before, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := agent.ValidateCapabilityState(before); err != nil {
				t.Fatal(err)
			}
			for id, request := range before.Requests {
				if request.Status == "in_flight" {
					t.Fatalf("SIGKILL fixture left dispatched request %s; finite-token unknown exposure must remain fail-closed", id)
				}
			}
			var rootID agent.RunID
			for id, r := range before.Runs {
				if r.ParentRunID == "" {
					rootID = id
				}
			}
			if rootID == "" {
				t.Fatal("missing durable root")
			}
			if before.TreeContexts[rootID]["summary"] != "durable-before-crash" {
				t.Fatal("host summary slot not durable before recovery")
			}
			if mode == "satisfied" && (len(before.Capabilities["k"]) != 1 || before.Capabilities["k"][0].Verified) {
				t.Fatalf("capability not atomically durable / self-reported trust accepted: %+v", before.Capabilities)
			}
			if mode == "unsatisfied" && len(before.Capabilities) != 0 {
				t.Fatal("producer completed before crash")
			}
			if mode == "timeout" {
				deadline := before.Waits[rootID].Deadline
				if deadline.IsZero() {
					t.Fatal("deadline not persisted")
				}
				if d := time.Until(deadline); d > 0 {
					time.Sleep(d + 5*time.Millisecond)
				}
			}
			e := capabilityCrashEngine(t, store, mode, dir, false)
			held, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !held.Trees[rootID].RecoveryHold {
				t.Fatal("recovery failed to hold tree")
			}
			for id, w := range before.Waits {
				if !reflect.DeepEqual(held.Waits[id], w) {
					t.Fatalf("wait changed during recovery: %+v vs %+v", w, held.Waits[id])
				}
			}
			tree, err := e.InspectTree(ctx, rootID, faultScope)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.ResumeTree(ctx, rootID, faultScope, tree.Version+1); !errors.Is(err, agent.ErrConflict) {
				t.Fatalf("stale version accepted: %v", err)
			}
			h, err := e.ResumeTree(ctx, rootID, faultScope, tree.Version)
			if err != nil {
				t.Fatal(err)
			}
			b, err := h.AwaitBoundary(ctx)
			if err != nil {
				debug, loadErr := store.Load(context.Background())
				for id, r := range debug.Runs {
					t.Logf("blocked run %s goal=%q state=%s/%s epoch=%d result=%+v pending=%+v budget=%+v", id, r.Goal, r.State, r.Reason, r.ExecutionEpoch, r.Result, r.Pending, debug.BudgetAccounts[id])
				}
				t.Fatalf("await: %v load=%v waits=%+v caps=%+v operations=%+v", err, loadErr, debug.Waits, debug.Capabilities, debug.Operations)
			}
			if b.Run.State != agent.Completed || b.Run.Result.Text != "resumed "+mode {
				t.Fatalf("recovered root=%s/%s %v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
			}
			after, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(after.Waits) != 0 || len(after.WakeIntents) != 0 {
				t.Fatalf("resume leaked waits/wakes: %+v %+v", after.Waits, after.WakeIntents)
			}
			if !reflect.DeepEqual(before.TreeContexts, after.TreeContexts) {
				t.Fatal("recovery mutated or dropped durable summary slots")
			}
			for id, r := range after.Runs {
				if r.State != agent.Completed {
					t.Errorf("run %s not complete: %s/%s", id, r.State, r.Reason)
				}
				if old := before.Runs[id]; old.State.Terminal() && r.ExecutionEpoch != old.ExecutionEpoch {
					t.Errorf("terminal producer relaunched: %s", id)
				}
			}
			for id, op := range after.Operations {
				if !op.Observed || op.State != agent.Succeeded {
					t.Errorf("unsettled runtime op %s: %+v", id, op)
				}
				if old, ok := before.Operations[id]; ok {
					if op.Digest != old.Digest {
						t.Errorf("operation digest changed: %s", id)
					}
					if old.State == agent.Prepared {
						if len(op.Attempts) != len(old.Attempts)+1 || !reflect.DeepEqual(op.Attempts[:len(old.Attempts)], old.Attempts) && len(old.Attempts) > 0 {
							t.Errorf("prepared operation not first-dispatched exactly once: %s before=%v after=%v", id, old.Attempts, op.Attempts)
						}
					} else if !reflect.DeepEqual(op.Attempts, old.Attempts) {
						t.Errorf("committed operation replayed: %s", id)
					}
				}
			}
			if mode != "timeout" && (len(after.Capabilities["k"]) != 1 || after.Capabilities["k"][0].Verified) {
				t.Fatalf("duplicate or forged cap index %+v", after.Capabilities)
			}
			if err := agent.ValidateCapabilityState(after); err != nil {
				t.Fatal(err)
			}
		})
	}
}
