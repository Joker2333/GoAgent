// Command unit demonstrates one agent definition used as both root and child.
// Models below are deterministic host functions, NOT real LLMs. No network,
// credentials, external tools or durable store are used.
// Run from the module root: go run ./examples/unit
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type offlineStrategy struct{}

func (offlineStrategy) Decide(_ context.Context, _ agent.DecisionContext, response agent.ModelResponse) (agent.Decision, error) {
	if !response.Complete {
		return agent.Decision{}, agent.ErrStreamIncomplete
	}
	if len(response.JSON) != 0 {
		var request struct {
			NeedInput string `json:"need_input"`
		}
		if err := json.Unmarshal(response.JSON, &request); err != nil {
			return agent.Decision{}, err
		}
		if request.NeedInput != "" {
			return agent.Decision{NeedInput: request.NeedInput}, nil
		}
	}
	return agent.Decision{Calls: response.Calls, Final: response.Text}, nil
}

func call(id, name string, args any) (agent.ModelResponse, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return agent.ModelResponse{}, err
	}
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: id, Name: name, Arguments: raw}}}, nil
}

// Both root and child use this exact same model registration and definition.
// Progress comes from SDK messages, not a hidden counter or another runtime.
func offlineModel(_ context.Context, request agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	child := false
	for _, message := range request.Messages {
		if message.Origin == "delegation_brief" {
			child = true
		}
	}
	if child {
		for _, message := range request.Messages {
			if message.Origin == "host_input" && message.Role == "user" {
				return agent.ModelResponse{Complete: true, Text: "offline child received label: " + message.Text}, nil
			}
		}
		return agent.ModelResponse{Complete: true, JSON: json.RawMessage(`{"need_input":"Which label should the offline child use?"}`)}, nil
	}
	var receipt agent.ChildReceipt
	for _, message := range request.Messages {
		if message.Role != "tool" || len(message.JSON) == 0 {
			continue
		}
		var joined agent.WaitResult
		if err := json.Unmarshal(message.JSON, &joined); err != nil {
			return agent.ModelResponse{}, err
		}
		if len(joined.Results) != 0 {
			if joined.TimedOut || len(joined.Results) != 1 || joined.Results[0].State != agent.Completed {
				return agent.ModelResponse{}, errors.New("offline child did not complete")
			}
			return agent.ModelResponse{Complete: true, Text: "root joined same-unit child: " + joined.Results[0].Result.Text}, nil
		}
		if err := json.Unmarshal(message.JSON, &receipt); err != nil {
			return agent.ModelResponse{}, err
		}
	}
	if receipt.ChildRunID == "" {
		return call("spawn", "spawn_agent", agent.SpawnSpec{CommandID: "offline-child", Role: agent.AgentRef{ID: "unit", Version: "1"}, Task: "offline child: ask the host for a label", SeedMode: agent.SeedIsolated})
	}
	return call("join", "wait_agents", agent.WaitSpec{Targets: []agent.RunID{receipt.ChildRunID}, Mode: agent.WaitAll})
}

func printDiagnostic(label string, snapshot agent.UnitSnapshot) {
	fmt.Printf("%s: agent=%s@%s state=%s reason=%s active_requests=%d unknown=%d queue=%d host_actions=%v budget_accounts=%d\n",
		label, snapshot.Run.Definition.ID, snapshot.Run.Definition.Version,
		snapshot.Run.State, snapshot.Run.Reason, len(snapshot.ActiveRequests),
		len(snapshot.UnknownOperations), len(snapshot.Run.Queue), snapshot.HostActions, len(snapshot.Budgets))
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	scope := agent.Scope{Namespace: "offline-example", Subject: "host"}
	engine, err := agent.NewEngine(agent.EngineConfig{
		Store:      agent.NewMemoryStore(),
		Models:     map[string]agent.Model{"offline": agent.ModelFunc(offlineModel)},
		Strategies: map[string]agent.Strategy{"offline": offlineStrategy{}},
		// Explicitly allow only these in-process runtime-control tools. This is
		// an example host policy, not a new SDK default or external permission.
		Authorizer: agent.AuthorizerFunc(func(_ context.Context, request agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			if request.Kind == agent.RuntimeControl {
				return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "offline runtime controls only", PolicyRevision: "example-1"}, nil
			}
			return agent.AuthorizationDecision{Decision: agent.Deny, Basis: "external actions not permitted"}, nil
		}),
	})
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		err = errors.Join(err, engine.Close(closeCtx))
	}()
	definition := agent.AgentDefinition{
		ID: "unit", Version: "1", Model: "offline", Strategy: "offline",
		Instructions: "Deterministic offline example; child asks for one host label.",
		AgentDefinitionV02: agent.AgentDefinitionV02{
			Delegation: agent.DelegationPolicy{
				Enabled: true, AllowedRoles: []agent.AgentRef{{ID: "unit", Version: "1"}},
				MaxConcurrent: 1, MaxTotalSpawns: 1, MaxDepth: 1,
			},
		},
	}
	if err := engine.Register(definition); err != nil {
		return err
	}
	if err := engine.ValidateRegistry(); err != nil {
		return err
	}
	session, err := engine.OpenSession(ctx, agent.SessionSpec{ID: "offline-session", Scope: scope, AgentID: "unit", AgentVersion: "1"})
	if err != nil {
		return err
	}
	root, err := session.Start(ctx, agent.Input{ID: "offline-input", Goal: "Delegate to the same agent unit, obtain a host label, and join the child."})
	if err != nil {
		return err
	}
	stopped, err := engine.AwaitTreeBoundary(ctx, root.RunID(), scope)
	if err != nil {
		return err
	}
	boundary := stopped.Node // Preserve the exact boundary actually shown to host.
	if boundary.Run.ParentRunID != root.RunID() || boundary.Run.Reason != agent.ReasonInput {
		return fmt.Errorf("expected child NeedInput, got %s/%s", boundary.Run.State, boundary.Run.Reason)
	}
	fmt.Println("Deterministic host functions, not a real LLM; no network or external effects.")
	fmt.Println("child prompt:", boundary.Run.Pending.Prompt)
	child, err := engine.OpenRun(ctx, boundary.Run.ID, scope)
	if err != nil {
		return err
	}
	snapshot, err := child.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	printDiagnostic("before host input", snapshot)
	// Scope, displayed Boundary, stable ID, and typed payload are explicit.
	// No hand-written checkpoint, automatic approval, or inbox ACK is needed.
	resumed, err := child.ProvideInput(ctx, scope, boundary, "host-label-1", "blue")
	if err != nil {
		return err
	}
	retry, err := child.ProvideInput(ctx, scope, boundary, "host-label-1", "blue")
	if err != nil || retry.SegmentID() != resumed.SegmentID() {
		return fmt.Errorf("stable-ID retry did not return same segment: %w", err)
	}
	if _, err := resumed.AwaitBoundary(ctx); err != nil {
		return err
	}
	if _, err := root.AwaitBoundary(ctx); err != nil {
		return err
	}
	childDone, err := resumed.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	rootDone, err := root.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	if childDone.Run.State != agent.Completed || rootDone.Run.State != agent.Completed {
		return errors.New("root or child failed to complete")
	}
	printDiagnostic("completed child", childDone)
	printDiagnostic("completed root", rootDone)
	fmt.Println(rootDone.Run.Result.Text)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
