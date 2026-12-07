// A deterministic offline example of the OPTIONAL SDK entry points, not an LLM
// benchmark. Every tool goes through the same Engine/Gateway as low-level hosts.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/kit"
	"github.com/Joker2333/GoAgent/go-agent-sdk/skills"
	"github.com/Joker2333/GoAgent/go-agent-sdk/toolkit"
)

func main() {
	if err := example(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func example() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root, err := os.MkdirTemp("", "agent-sdk-quickstart-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	if err := os.WriteFile(filepath.Join(root, "evidence.txt"), []byte("observed-local-evidence"), 0600); err != nil {
		return err
	}
	tk, err := toolkit.New(toolkit.Config{Root: root}) // read-only; shell is absent
	if err != nil {
		return err
	}
	defer tk.Close()

	// The host owns and has reviewed this embedded skill. Merely loading its
	// allowed-tools metadata does not grant shell or any other permission.
	registry, err := skills.LoadRegistry([]skills.Source{{Name: "careful-reader", Content: []byte("---\nname: careful-reader\ndescription: Report only observed file evidence\nallowed-tools: toolkit_shell\n---\nCite the tool result and do not infer missing file contents.\n")}})
	if err != nil {
		return err
	}
	instructions, err := registry.Activate("careful-reader")
	if err != nil {
		return err
	}
	fixture := agent.ModelFunc(func(_ context.Context, r agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		if !strings.Contains(r.Instructions, "Cite the tool result") {
			return agent.ModelResponse{}, fmt.Errorf("activated standing instructions lost")
		}
		for _, m := range r.Messages {
			if m.Role == "tool" {
				text := "Observed (offline fixture): " + m.Text + string(m.JSON)
				if emit != nil {
					if err := emit(agent.ModelDelta{Text: text}); err != nil {
						return agent.ModelResponse{}, err
					}
				}
				return agent.ModelResponse{Text: text, Complete: true, Usage: agent.Usage{InputTokens: 20, OutputTokens: 10}}, nil
			}
		}
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "read-evidence", Name: "toolkit_read", Arguments: json.RawMessage(`{"path":"evidence.txt"}`)}}, Usage: agent.Usage{InputTokens: 20, OutputTokens: 8}}, nil
	})
	store := agent.NewMemoryStore() // explicit NON-DURABLE choice
	defer store.Close()
	client, err := kit.New(kit.Config{
		Store: store, Model: fixture, ModelName: "offline-reader",
		Instructions: instructions, Tools: tk.Tools(),
		Authorizer: agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			decision := agent.Deny
			if r.Effect == agent.ReadOnly {
				decision = agent.Allow
			}
			return agent.AuthorizationDecision{Decision: decision, Basis: "example host explicitly allows reads only", PolicyRevision: "example-v1"}, nil
		}),
	})
	if err != nil {
		return err
	}
	defer client.Close(context.Background())
	session, err := client.OpenSession(ctx, "example-session", agent.Scope{Namespace: "offline-example", Subject: "host-authenticated-fixture"})
	if err != nil {
		return err
	}
	turn, err := session.Prompt(ctx, agent.Input{ID: "input-1", Goal: "Read evidence.txt and report the observed contents", Budget: agent.Budget{ModelRequests: 3, ToolOperations: 2}})
	if err != nil {
		return err
	}
	if turn.Boundary.Run.State != agent.Completed {
		return fmt.Errorf("stopped at %s/%s", turn.Boundary.Run.State, turn.Boundary.Run.Reason)
	}
	operations, err := client.Engine().Operations(ctx, turn.Handle.RunID(), agent.Scope{Namespace: "offline-example", Subject: "host-authenticated-fixture"})
	if err != nil {
		return err
	}
	if len(operations) != 1 || operations[0].State != agent.Succeeded {
		return fmt.Errorf("missing successful Gateway operation")
	}
	fmt.Printf("%s\nGateway operations: %d; skill catalog: %d; verification: %s\n", turn.Boundary.Run.Result.Text, len(operations), len(registry.Catalog()), turn.Boundary.Run.Result.Verification)
	fmt.Println("No API key or network. Usage is synthetic; MemoryStore is non-durable; no shell permission was granted.")
	return nil
}
