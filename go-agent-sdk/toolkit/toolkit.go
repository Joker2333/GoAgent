// Package toolkit supplies optional local tools for agent.Engine. It does not
// authorize calls, install an agent loop, or provide an operating-system sandbox.
// Register Tools with EngineConfig.Tools and explicitly authorize them at the host.
package toolkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Version is the tool schema/behavior version, independent of the SDK version.
const Version = "v1"

// Config is host configuration, never model-provided authority. Root must be an
// explicit absolute directory with no symlink components. Zero limits use the
// documented defaults; negative limits are errors. ShellEnv is an exact explicit
// environment, not an addition to os.Environ. No network tool is installed.
type Config struct {
	// Version is host-owned registration identity (default toolkit.Version).
	// Reusing a version MUST preserve Root, switches, environment and limits.
	// Change it when reopening a durable Store with changed host configuration;
	// old approvals must not silently acquire a different root/environment.
	Version            string
	Root               string
	AllowWrites        bool
	AllowShell         bool
	MaxReadBytes       int64         // per file and aggregate grep reads; default 1 MiB
	MaxWriteBytes      int64         // resulting file size; default 1 MiB
	MaxOutputBytes     int           // encoded result JSON; default 64 KiB, minimum 512
	PageBytes          int           // optional PagingTools raw-byte page cap; default min(2000, MaxReadBytes, MaxOutputBytes)
	MaxPageResultBytes int           // COMPLETE serialized PagingTools ToolResult cap; default min(4096, MaxOutputBytes), minimum 512
	MaxEntries         int           // entries examined per traversal; default 1024
	MaxDepth           int           // directory levels per traversal; default 32
	ShellTimeout       time.Duration // maximum command duration; default 30 seconds
	ShellEnv           []string      // exact environment; default empty
}

// Toolkit owns an anchored root descriptor. Close waits for active operations;
// callers should cancel their contexts before closing. Writes are serialized
// within this instance only. Other processes and other instances are not locked.
type Toolkit struct {
	cfg    Config
	mu     sync.RWMutex
	root   *os.File
	closed bool
	writer chan struct{}
	fs     writeFS
}

// New fails closed on unsupported platforms; it never falls back to
// EvalSymlinks followed by a path-based open. Currently only Linux is supported.
func New(c Config) (*Toolkit, error) {
	if c.Root == "" {
		return nil, errors.New("toolkit: explicit Root is required")
	}
	if c.Version == "" {
		c.Version = Version
	}
	if strings.TrimSpace(c.Version) != c.Version || len(c.Version) > 128 || strings.ContainsAny(c.Version, "\x00\r\n") {
		return nil, errors.New("toolkit: Version must be a nonempty trimmed host-owned identity of at most 128 bytes")
	}
	if c.MaxReadBytes < 0 || c.MaxWriteBytes < 0 || c.MaxOutputBytes < 0 || c.PageBytes < 0 || c.MaxPageResultBytes < 0 || c.MaxEntries < 0 || c.MaxDepth < 0 || c.ShellTimeout < 0 {
		return nil, errors.New("toolkit: negative limit")
	}
	if c.MaxReadBytes == 0 {
		c.MaxReadBytes = 1 << 20
	}
	if c.MaxWriteBytes == 0 {
		c.MaxWriteBytes = 1 << 20
	}
	if c.MaxOutputBytes == 0 {
		c.MaxOutputBytes = 64 << 10
	}
	if c.MaxEntries == 0 {
		c.MaxEntries = 1024
	}
	if c.MaxDepth == 0 {
		c.MaxDepth = 32
	}
	if c.ShellTimeout == 0 {
		c.ShellTimeout = 30 * time.Second
	}
	if c.MaxOutputBytes < 512 {
		return nil, errors.New("toolkit: MaxOutputBytes must be at least 512")
	}
	// Avoid overflow in limit+1 and unbounded recursion by configuration accident.
	if c.MaxReadBytes > 1<<30 || c.MaxWriteBytes > 1<<30 || c.MaxDepth > 256 {
		return nil, errors.New("toolkit: byte limits must be <= 1 GiB and MaxDepth <= 256")
	}
	if c.MaxPageResultBytes == 0 {
		c.MaxPageResultBytes = min(4096, c.MaxOutputBytes)
	}
	if c.MaxPageResultBytes < 512 || c.MaxPageResultBytes > c.MaxOutputBytes {
		return nil, errors.New("toolkit: MaxPageResultBytes must be >= 512 and <= MaxOutputBytes")
	}
	// Raw-byte pages are only an upper limit. PagingTools adaptively shorten
	// pages on UTF-8 boundaries after measuring the complete JSON ToolResult,
	// including the worst case of six-byte JSON escapes for one source byte.
	pageCap := min(c.MaxOutputBytes, int(c.MaxReadBytes))
	if c.PageBytes == 0 {
		c.PageBytes = min(2000, pageCap)
	} else if c.PageBytes > pageCap {
		return nil, errors.New("toolkit: PageBytes exceeds MaxOutputBytes/MaxReadBytes budget")
	}
	seen := map[string]bool{}
	for _, e := range c.ShellEnv {
		k, _, ok := strings.Cut(e, "=")
		if !ok || k == "" || strings.ContainsAny(e, "\x00") || seen[k] {
			return nil, errors.New("toolkit: invalid or duplicate ShellEnv key")
		}
		seen[k] = true
	}
	c.ShellEnv = append([]string{}, c.ShellEnv...)
	root, err := openRoot(c.Root)
	if err != nil {
		return nil, fmt.Errorf("toolkit root: %w", err)
	}
	return &Toolkit{cfg: c, root: root, writer: make(chan struct{}, 1), fs: defaultWriteFS()}, nil
}

func (t *Toolkit) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	return t.root.Close()
}

// Tools returns fresh wrappers implementing agent.Tool, with immutable metadata.
// Merely listing a tool never grants authority: the Engine's original Gateway
// still validates its schema, authorizes it, and journals execution.
func (t *Toolkit) Tools() []agent.Tool {
	out := []agent.Tool{localTool{t, "read"}, localTool{t, "list"}, localTool{t, "glob"}, localTool{t, "grep"}}
	if t.cfg.AllowWrites {
		out = append(out, localTool{t, "write"}, localTool{t, "edit"})
	}
	if t.cfg.AllowShell {
		out = append(out, localTool{t, "shell"})
	}
	return out
}

type localTool struct {
	t    *Toolkit
	kind string
}

func (l localTool) Definition() agent.ToolDefinition {
	spec := definitions[l.kind]
	return agent.ToolDefinition{Name: "toolkit_" + l.kind, Version: l.t.cfg.Version, Description: spec.description, Schema: json.RawMessage(spec.schema), Effect: spec.effect}
}

func (l localTool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	l.t.mu.RLock()
	defer l.t.mu.RUnlock()
	if l.t.closed {
		return failure("closed", errors.New("toolkit is closed"), false)
	}
	switch l.kind {
	case "read":
		return l.t.read(ctx, x.Arguments)
	case "list", "glob", "grep":
		return l.t.search(ctx, l.kind, x.Arguments)
	case "write", "edit":
		return l.t.mutate(ctx, l.kind, x.Arguments)
	case "shell":
		return l.t.shell(ctx, x.Arguments)
	default:
		return failure("tool", errors.New("unknown tool"), false)
	}
}

func decode(raw json.RawMessage, v any) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("arguments must be an object")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("arguments contain trailing data")
	}
	return nil
}

// Relative paths use clean slash notation, with "." allowed only for directories.
// Reject before normalization, so a/../b is never silently accepted.
func validPath(p string, directory bool) error {
	if p == "." && directory {
		return nil
	}
	if p == "" || strings.ContainsAny(p, "\x00\\") || strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return errors.New("path must be a clean relative slash path")
	}
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." || s == "" {
			return errors.New("path traversal is forbidden")
		}
	}
	return nil
}

func failure(code string, err error, unknown bool) (agent.ToolResult, error) {
	// Error text is deliberately bounded independently of user argument length.
	msg := err.Error()
	if len(msg) > 240 {
		msg = "toolkit operation failed (detail exceeds error limit)"
	}
	return agent.ToolResult{Error: &agent.RuntimeError{Code: "toolkit_" + code, Message: msg}, Unknown: unknown}, err
}

func (t *Toolkit) result(v any) (agent.ToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return failure("encoding", err, false)
	}
	if len(b) > t.cfg.MaxOutputBytes {
		return failure("output_limit", errors.New("encoded output exceeds MaxOutputBytes; no complete result returned"), false)
	}
	return agent.ToolResult{JSON: b}, nil
}

func (t *Toolkit) fits(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && len(b) <= t.cfg.MaxOutputBytes
}

type toolSpec struct {
	description, schema string
	effect              agent.Effect
}

var definitions = map[string]toolSpec{
	"read":  {"Read a complete UTF-8 regular file below Root, with SHA-256. Binary or oversized input is an explicit error, never a fabricated complete read.", `{"type":"object","properties":{"path":{"type":"string","minLength":1}},"required":["path"],"additionalProperties":false}`, agent.ReadOnly},
	"list":  {"List immediate entries below a relative directory (default .). Never follows symlinks; complete=false explains bounded or skipped traversal.", `{"type":"object","properties":{"path":{"type":"string","minLength":1}},"additionalProperties":false}`, agent.ReadOnly},
	"glob":  {"Bounded recursive traversal below path (default .), matching full Root-relative paths with Go path.Match syntax (* does not cross /; no ** extension). Reports incomplete results explicitly.", `{"type":"object","properties":{"path":{"type":"string","minLength":1},"pattern":{"type":"string","minLength":1}},"required":["pattern"],"additionalProperties":false}`, agent.ReadOnly},
	"grep":  {"Bounded recursive literal UTF-8 substring search (not regex) below path (default .). Reports line numbers and incomplete/skipped files; no symlinks followed.", `{"type":"object","properties":{"path":{"type":"string","minLength":1},"query":{"type":"string","minLength":1}},"required":["query"],"additionalProperties":false}`, agent.ReadOnly},
	"write": {"Atomically replace a UTF-8 regular file using expected_sha256, or create it exclusively with create_only=true. Serialized only within this Toolkit, not against external writers. Host authorization required.", `{"type":"object","properties":{"path":{"type":"string","minLength":1},"content":{"type":"string"},"expected_sha256":{"type":"string","pattern":"^[0-9a-f]{64}$"},"create_only":{"const":true}},"required":["path","content"],"oneOf":[{"required":["expected_sha256"],"not":{"required":["create_only"]}},{"required":["create_only"],"not":{"required":["expected_sha256"]}}],"additionalProperties":false}`, agent.NonIdempotent},
	"edit":  {"Exact single-occurrence replacement in a complete UTF-8 file, guarded by expected_sha256. Zero or multiple matches are conflicts. Host authorization required.", `{"type":"object","properties":{"path":{"type":"string","minLength":1},"old":{"type":"string","minLength":1},"new":{"type":"string"},"expected_sha256":{"type":"string","pattern":"^[0-9a-f]{64}$"}},"required":["path","old","new","expected_sha256"],"additionalProperties":false}`, agent.NonIdempotent},
	"shell": {"Explicit opt-in foreground process execution: command is an absolute executable, args are literal argv, cwd is relative to Root. Root is only a working directory, NOT a sandbox; process may access network/host. Exact host-configured environment; time/output bounded. Non-idempotent; host approval policy required.", `{"type":"object","properties":{"command":{"type":"string","minLength":1},"args":{"type":"array","items":{"type":"string"},"maxItems":256},"cwd":{"type":"string","minLength":1}},"required":["command"],"additionalProperties":false}`, agent.NonIdempotent},
}
