// Package kit provides an optional, thin entry point to the agent runtime.
// It does not implement an agent loop. All execution, approvals, persistence,
// cancellation and recovery are delegated to the original Engine.
package kit

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Config configures a single-model agent. Store and ModelName are deliberately
// explicit. ModelName is also sent to the provider; do not use a fictional alias
// with an adapter that forwards ModelRequest.Model. Nil Authorizer denies tools.
// For independent supervision, multiple roles/models or custom runtime plugins,
// construct an Engine normally and call Attach instead of growing this facade.
type Config struct {
	Store        agent.Store
	Model        agent.Model
	ModelName    string
	Instructions string
	Tools        []agent.Tool
	Authorizer   agent.Authorizer
	Context      agent.ContextPolicy
	Capabilities agent.ModelCapabilities
	AgentID      string
	Version      string
}

// Client binds one registered definition to an Engine. Engine and Store remain
// explicit: Close closes the Engine, NOT the caller-owned Store, tools or MCP
// connections. Close those resources separately after the Engine has settled.
type Client struct {
	engine *agent.Engine
	ref    agent.AgentRef
}

func nilPlugin(v any) bool {
	if v == nil {
		return true
	}
	switch reflect.ValueOf(v).Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflect.ValueOf(v).IsNil()
	default:
		return false
	}
}

// New constructs and preflights the same Engine used by low-level callers.
// MemoryStore is never chosen implicitly; capacities are never guessed.
func New(cfg Config) (*Client, error) {
	if nilPlugin(cfg.Store) || nilPlugin(cfg.Model) {
		return nil, fmt.Errorf("kit: explicit Store and Model are required")
	}
	if strings.TrimSpace(cfg.ModelName) == "" || strings.TrimSpace(cfg.ModelName) != cfg.ModelName {
		return nil, fmt.Errorf("kit: an explicit provider ModelName is required")
	}
	if cfg.AgentID == "" {
		cfg.AgentID = "agent"
	}
	if cfg.Version == "" {
		cfg.Version = "1"
	}
	refs := make([]agent.ToolRef, 0, len(cfg.Tools))
	for _, t := range cfg.Tools {
		if nilPlugin(t) {
			return nil, fmt.Errorf("kit: nil tool")
		}
		d := t.Definition()
		refs = append(refs, agent.ToolRef{Name: d.Name, Version: d.Version})
	}
	e, err := agent.NewEngine(agent.EngineConfig{
		Store: cfg.Store, Models: map[string]agent.Model{cfg.ModelName: cfg.Model},
		Tools: append([]agent.Tool(nil), cfg.Tools...), Authorizer: cfg.Authorizer,
		EngineConfigV02: agent.EngineConfigV02{
			ModelCapabilities: map[string]agent.ModelCapabilities{cfg.ModelName: cfg.Capabilities},
		},
	})
	if err != nil {
		return nil, err
	}
	d := agent.AgentDefinition{
		ID: cfg.AgentID, Version: cfg.Version, Model: cfg.ModelName,
		Instructions: cfg.Instructions, Tools: refs,
		AgentDefinitionV02: agent.AgentDefinitionV02{Context: cfg.Context},
	}
	if err = e.Register(d); err == nil {
		err = e.ValidateRegistry()
	}
	if err != nil {
		_ = e.Close(context.Background())
		return nil, err
	}
	return &Client{engine: e, ref: agent.AgentRef{ID: cfg.AgentID, Version: cfg.Version}}, nil
}

// Attach binds an already-configured Engine without changing its registry or
// recovering/resuming any Run. The reference is checked by OpenSession. Calling
// Client.Close closes this Engine too; it never closes the caller-owned Store.
func Attach(e *agent.Engine, ref agent.AgentRef) (*Client, error) {
	if e == nil || ref.ID == "" || ref.Version == "" {
		return nil, fmt.Errorf("kit: Engine and complete agent reference are required")
	}
	return &Client{engine: e, ref: ref}, nil
}

// Engine exposes the original runtime for inspection, tree control and recovery.
func (c *Client) Engine() *agent.Engine           { return c.engine }
func (c *Client) Close(ctx context.Context) error { return c.engine.Close(ctx) }

// Session embeds the original session. Start and Run have their original
// contracts. Scope must come from host authentication, not from a model/tool.
type Session struct{ *agent.Session }

// OpenSession creates or reopens a session. An empty id requests a new runtime ID.
// Reusing an id with another scope or definition remains a conflict.
func (c *Client) OpenSession(ctx context.Context, id string, scope agent.Scope) (*Session, error) {
	s, err := c.engine.OpenSession(ctx, agent.SessionSpec{
		ID: id, Scope: scope, AgentID: c.ref.ID, AgentVersion: c.ref.Version,
	})
	if err != nil {
		return nil, err
	}
	return &Session{Session: s}, nil
}

// Turn preserves both the displayed Boundary and its original segment Handle.
// Suspended/Failed/Cancelled boundaries are NOT success. Use Boundary.Run.State
// and Result. Only approve a displayed Boundary with a stable signal ID.
type Turn struct {
	Handle   *agent.RunHandle
	Boundary agent.Boundary
}

// Prompt starts one input and waits for its first boundary, not necessarily
// completion. The context owns execution as well as this wait. For independent
// observer cancellation, use Start(execCtx, input), then AwaitBoundary(viewCtx).
// If observation fails, the nonnil Handle is still returned for inspection; no
// implicit retry, approval, replenishment or continuation is performed.
func (s *Session) Prompt(ctx context.Context, in agent.Input) (Turn, error) {
	h, err := s.Start(ctx, in)
	if err != nil {
		return Turn{}, err
	}
	b, err := h.AwaitBoundary(ctx)
	return Turn{Handle: h, Boundary: b}, err
}
