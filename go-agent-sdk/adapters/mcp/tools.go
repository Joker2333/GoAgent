package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// ToolOptions is host policy. Effects keys are exact remote names, not generated
// names. Unspecified tools are NonIdempotent regardless of server annotations.
// Namespace and Version are required. Reassembly after server changes requires
// a new Client and a new host-owned Version; no server version is trusted here.
//
// Allow, when non-nil, is the host's complete exposure allowlist: only those
// remote tools are materialized, every allowed name must be offered by the
// server, and only allowed tools count against MaxTools — a server with a
// large catalog (REA advertises 285) is usable while the host exposes a
// reviewed subset. Effects may still name tools outside Allow.
type ToolOptions struct {
	Namespace string
	Version   string
	Effects   map[string]agent.Effect
	Allow     map[string]bool
}

type remoteTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type tool struct {
	client     *Client
	remote     string
	definition agent.ToolDefinition
}

// Tools discovers at most once per Client, with bounded pagination. Subsequent
// calls reuse the exact frozen snapshot. It does not register, authorize or call
// a tool. Pass the returned values to agent.NewEngine's Tools configuration:
// the existing Gateway compiles schemas and validates inputs before approval.
func (c *Client) Tools(ctx context.Context, opts ToolOptions) ([]agent.Tool, error) {
	if ctx == nil {
		return nil, errors.New("mcp: nil discovery context")
	}
	if !safeSegment(opts.Namespace) || strings.TrimSpace(opts.Version) == "" || len(opts.Version) > 128 {
		return nil, errors.New("mcp: safe Namespace and explicit Version are required")
	}
	effects := make(map[string]agent.Effect, len(opts.Effects))
	for name, effect := range opts.Effects {
		if effect != agent.ReadOnly && effect != agent.Idempotent && effect != agent.NonIdempotent {
			return nil, fmt.Errorf("mcp: invalid host effect for %q", name)
		}
		effects[name] = effect
	}
	allow := opts.Allow
	for name := range allow {
		if !safeSegment(name) {
			return nil, fmt.Errorf("mcp: unsafe remote name %q in host allowlist", name)
		}
	}
	c.mu.Lock()
	first := !c.discoveryStarted
	if first {
		c.discoveryStarted = true
	}
	c.mu.Unlock()
	if first {
		list, err := c.discover(ctx, allow)
		c.mu.Lock()
		c.discovered = list
		c.discoveryErr = err
		close(c.discoveryDone)
		c.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, c.failure()
	case <-c.discoveryDone:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause != nil {
		return nil, c.cause
	}
	if c.stale {
		return nil, ErrToolsChanged
	}
	if c.discoveryErr != nil {
		return nil, c.discoveryErr
	}
	known := make(map[string]bool, len(c.discovered))
	out := make([]agent.Tool, 0, len(c.discovered))
	for _, remote := range c.discovered {
		known[remote.Name] = true
		if allow != nil && !allow[remote.Name] {
			continue // offered by the server, not exposed by the host
		}
		effect := agent.NonIdempotent
		if explicit, ok := effects[remote.Name]; ok {
			effect = explicit
		}
		name := "mcp__" + opts.Namespace + "__" + remote.Name
		// Native function names in the bundled model adapters are limited to 64
		// ASCII characters. Reject rather than discover successfully and fail at
		// provider dispatch, or silently map two remote tools onto a lossy name.
		if len(name) > 64 {
			return nil, fmt.Errorf("mcp: generated tool name exceeds 64 bytes; choose a shorter namespace or server tool name")
		}
		def := agent.ToolDefinition{Name: name, Version: opts.Version,
			Description: remote.Description, Schema: append(json.RawMessage(nil), remote.InputSchema...), Effect: effect}
		out = append(out, &tool{client: c, remote: remote.Name, definition: def})
	}
	for name := range effects {
		if !known[name] {
			return nil, fmt.Errorf("mcp: host Effects references undiscovered tool %q", name)
		}
	}
	for name := range allow {
		if !known[name] {
			return nil, fmt.Errorf("mcp: host allowlist references undiscovered tool %q", name)
		}
	}
	return out, nil
}
func safeSegment(s string) bool {
	if len(s) == 0 || len(s) > 64 || strings.Contains(s, "__") {
		return false
	}
	for i, c := range []byte(s) {
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || c != '_' && c != '-') {
			return false
		}
	}
	return true
}

// discover reads the whole catalog once. allow, when non-nil, is the host's
// exposure allowlist: only allowed tools count against MaxTools, so a large
// server catalog is bounded by what the host exposes rather than by what the
// server advertises. Every offered name is still returned so the caller can
// tell "not offered" from "not allowed".
func (c *Client) discover(ctx context.Context, allow map[string]bool) ([]remoteTool, error) {
	var all []remoteTool
	names := map[string]bool{}
	cursors := map[string]bool{}
	cursor := ""
	total, exposed := 0, 0
	for page := 0; page < c.cfg.MaxPages; page++ {
		c.mu.Lock()
		stale := c.stale
		c.mu.Unlock()
		if stale {
			return nil, ErrToolsChanged
		}
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, _, err := c.request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		total += len(raw)
		if total > c.cfg.MaxDiscoveryBytes {
			return nil, errors.New("mcp: tool discovery exceeds byte limit")
		}
		var result struct {
			Tools      []remoteTool `json:"tools"`
			NextCursor *string      `json:"nextCursor"`
		}
		if !object(raw) || json.Unmarshal(raw, &result) != nil || result.Tools == nil {
			return nil, errors.New("mcp: malformed tools/list result")
		}
		for _, remote := range result.Tools {
			if !safeSegment(remote.Name) {
				return nil, fmt.Errorf("mcp: unsafe remote name %q; names are never lossy-normalized", remote.Name)
			}
			if names[remote.Name] {
				return nil, fmt.Errorf("mcp: duplicate remote tool %q", remote.Name)
			}
			if !object(remote.InputSchema) {
				return nil, fmt.Errorf("mcp: tool %q requires an object inputSchema", remote.Name)
			}
			var schema map[string]json.RawMessage
			var typ string
			if json.Unmarshal(remote.InputSchema, &schema) != nil || json.Unmarshal(schema["type"], &typ) != nil || typ != "object" {
				return nil, fmt.Errorf("mcp: tool %q inputSchema type must be object", remote.Name)
			}
			names[remote.Name] = true
			all = append(all, remote)
			if allow == nil || allow[remote.Name] {
				exposed++
				if exposed > c.cfg.MaxTools {
					return nil, errors.New("mcp: tool count exceeds limit")
				}
			}
		}
		if result.NextCursor == nil {
			return all, nil
		}
		cursor = *result.NextCursor
		if cursor == "" || cursors[cursor] {
			return nil, errors.New("mcp: empty or repeated pagination cursor")
		}
		cursors[cursor] = true
	}
	return nil, errors.New("mcp: pagination exceeds page limit")
}

func (t *tool) Definition() agent.ToolDefinition {
	def := t.definition
	def.Schema = append(json.RawMessage(nil), def.Schema...)
	return def
}

// Lookup never sends a remote request. MCP tools/call provides no authoritative
// operation-status API or idempotency token. Reporting lookup as unavailable
// with an error preserves Unknown and prevents the Engine's otherwise safe
// ReadOnly replay policy from automatically reissuing an MCP call.
func (t *tool) Lookup(context.Context, agent.ToolExecution) (agent.ToolResult, bool, error) {
	return agent.ToolResult{}, false, errors.New("mcp: authoritative status lookup unavailable; automatic replay disabled")
}

func localFailure(err error) (agent.ToolResult, error) {
	return agent.ToolResult{Error: &agent.RuntimeError{Code: "mcp_local", Message: err.Error()}}, err
}
func uncertain(err error, dispatched bool) (agent.ToolResult, error) {
	return agent.ToolResult{Error: &agent.RuntimeError{Code: "mcp_transport", Message: err.Error()}, Unknown: dispatched}, err
}
func (t *tool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	if ctx == nil {
		return localFailure(errors.New("mcp: nil call context"))
	}
	if err := ctx.Err(); err != nil {
		return localFailure(err)
	}
	// Full schema validation belongs to the Engine's one Gateway. This minimal
	// framing guard also makes direct host misuse fail locally before dispatch.
	if !object(x.Arguments) {
		return localFailure(errors.New("mcp: arguments must be a JSON object"))
	}
	if err := strictJSON(x.Arguments); err != nil {
		return localFailure(err)
	}
	t.client.mu.Lock()
	stale := t.client.stale
	t.client.mu.Unlock()
	if stale {
		return localFailure(ErrToolsChanged)
	}
	raw, dispatched, err := t.client.request(ctx, "tools/call", map[string]any{"name": t.remote, "arguments": x.Arguments})
	if err != nil {
		return uncertain(err, dispatched)
	}
	if len(raw) > t.client.cfg.MaxResultBytes {
		return uncertain(errors.New("mcp: tool result exceeds byte limit"), true)
	}
	var result struct {
		Content []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    json.RawMessage `json:"isError"`
	}
	if !object(raw) || json.Unmarshal(raw, &result) != nil || result.Content == nil {
		return uncertain(errors.New("mcp: malformed tools/call result"), true)
	}
	var isError bool
	if result.IsError != nil {
		if strings.TrimSpace(string(result.IsError)) == "null" || json.Unmarshal(result.IsError, &isError) != nil {
			return uncertain(errors.New("mcp: isError must be a boolean when present"), true)
		}
	}
	if result.Structured != nil && !object(result.Structured) {
		return uncertain(errors.New("mcp: structuredContent must be an object"), true)
	}
	var text strings.Builder
	for i, item := range result.Content {
		if i > 0 {
			text.WriteByte('\n')
		}
		switch item.Type {
		case "text":
			if item.Text == nil {
				return uncertain(errors.New("mcp: text content requires text"), true)
			}
			text.WriteString(*item.Text)
		case "image", "audio", "resource_link", "resource":
			// No URI fetch, filesystem access, artifact creation, or nested calls.
			text.WriteString("[MCP " + item.Type + " content omitted; no resource fetched]")
		default:
			return uncertain(errors.New("mcp: unsupported content type"), true)
		}
		if text.Len()+len(result.Structured) > t.client.cfg.MaxResultBytes {
			return uncertain(errors.New("mcp: decoded result exceeds byte limit"), true)
		}
	}
	out := agent.ToolResult{Text: text.String(), JSON: append(json.RawMessage(nil), result.Structured...)}
	if isError {
		message := out.Text
		if message == "" {
			message = "MCP tool reported a business failure"
		}
		out.Error = &agent.RuntimeError{Code: "mcp_tool", Message: message}
	}
	return out, nil
}
