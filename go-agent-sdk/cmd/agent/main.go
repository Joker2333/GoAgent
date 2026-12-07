// Command agent is a small host example, not a production multi-user service.
// Network providers, local file roots, skills and MCP processes are opt-in.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/anthropic"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/mcp"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/openai"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
	"github.com/Joker2333/GoAgent/go-agent-sdk/kit"
	"github.com/Joker2333/GoAgent/go-agent-sdk/skills"
	"github.com/Joker2333/GoAgent/go-agent-sdk/toolkit"
)

type stringsFlag []string

func (s *stringsFlag) String() string     { return strings.Join(*s, ",") }
func (s *stringsFlag) Set(v string) error { *s = append(*s, v); return nil }

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err)
		os.Exit(1)
	}
}

func run(parent context.Context, args []string, in io.Reader, out, diagnostics io.Writer) error {
	diagnostics = &lockedWriter{w: diagnostics}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	provider := fs.String("provider", "offline", "offline, openai (Chat Completions SSE), or anthropic (Messages SSE)")
	modelName := fs.String("model", "", "actual provider model ID; required for network providers")
	baseURL := fs.String("base-url", "", "optional explicit provider API base URL")
	prompt := fs.String("prompt", "检查最小 Agent 接入", "one task to run")
	root := fs.String("root", "", "optional local file tool root (Linux only)")
	toolkitVersion := fs.String("toolkit-version", toolkit.Version, "host-owned tool version; bump if root, environment or tool configuration changes")
	agentVersion := fs.String("agent-version", "1", "host-owned definition version; bump if model bindings, skills or instructions change")
	allowWrites := fs.Bool("writes", false, "register write/edit tools; each call still needs approval")
	allowShell := fs.Bool("shell", false, "register command tool; NOT an OS/network sandbox; each call needs approval")
	readPath := fs.String("read", "", "offline fixture only: propose toolkit_read for this relative path; requires -root")
	db := fs.String("db", "", "optional SQLite file; empty uses explicit NON-DURABLE MemoryStore")
	sessionID := fs.String("session", "", "existing/new session ID; empty creates a new session")
	inputID := fs.String("input-id", "", "stable admission ID for exact input retries; empty creates a new ID")
	stream := fs.Bool("stream", false, "display unverified, non-durable model text on stderr")
	timeout := fs.Duration("timeout", 2*time.Minute, "total execution lifetime")
	maxOutput := fs.Int("max-output-tokens", 512, "explicit output reservation (not an inferred provider capacity)")
	window := fs.Int64("context-window", 0, "trusted actual model window; 0 disables auto-compaction")
	skillRoot := fs.String("skills-root", "", "optional directory of reviewed skill directories")
	var selectedSkills, mcpArgs stringsFlag
	fs.Var(&selectedSkills, "skill", "reviewed skill name to activate BEFORE registration; repeatable; does not grant tools")
	mcpCommand := fs.String("mcp-command", "", "optional absolute path to trusted stdio MCP server executable; empty child environment")
	fs.Var(&mcpArgs, "mcp-arg", "one MCP server argument; repeatable")
	mcpVersion := fs.String("mcp-version", "1", "host-owned frozen tool version; bump when server/schema/config changes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; use -prompt")
	}
	if strings.TrimSpace(*prompt) == "" || *timeout <= 0 || *maxOutput <= 0 || *window < 0 {
		return errors.New("prompt, timeout and token limits are invalid")
	}
	if (*allowWrites || *allowShell || *readPath != "") && *root == "" {
		return errors.New("-writes/-shell/-read require an explicit -root")
	}
	if len(selectedSkills) > 0 && *skillRoot == "" {
		return errors.New("-skill requires -skills-root")
	}
	if len(mcpArgs) > 0 && *mcpCommand == "" {
		return errors.New("-mcp-arg requires -mcp-command")
	}
	if *readPath != "" && *provider != "offline" {
		return errors.New("-read is only an offline protocol fixture; use -prompt with a network provider")
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	// The CLI owns stdin. Closing it unblocks a pending approval on timeout or
	// Ctrl-C. Non-closable readers are used only for finite in-memory test input.
	inputStop := make(chan struct{})
	if closer, ok := in.(io.ReadCloser); ok {
		go func() {
			select {
			case <-ctx.Done():
				_ = closer.Close()
			case <-inputStop:
			}
		}()
		defer close(inputStop)
	}

	var model agent.Model
	var err error
	switch *provider {
	case "offline":
		if *baseURL != "" {
			return errors.New("offline mode never uses -base-url")
		}
		if *modelName == "" {
			*modelName = "offline-fixture"
		}
		model = offlineModel(*readPath)
		fmt.Fprintln(diagnostics, "离线确定性夹具：不调用真实 LLM，用量不是供应商计费。")
	case "openai":
		if *modelName == "" {
			return errors.New("openai requires an explicit -model")
		}
		model, err = openai.New(openai.Config{BaseURL: *baseURL, APIKey: os.Getenv("OPENAI_API_KEY")})
	case "anthropic":
		if *modelName == "" {
			return errors.New("anthropic requires an explicit -model")
		}
		model, err = anthropic.New(anthropic.Config{BaseURL: *baseURL, APIKey: os.Getenv("ANTHROPIC_API_KEY")})
	default:
		return errors.New("unsupported -provider")
	}
	if err != nil {
		return err
	}

	var tools []agent.Tool
	if *root != "" {
		absoluteRoot, err := filepath.Abs(*root)
		if err != nil {
			return err
		}
		tk, err := toolkit.New(toolkit.Config{Version: *toolkitVersion, Root: absoluteRoot, AllowWrites: *allowWrites, AllowShell: *allowShell})
		if err != nil {
			return err
		}
		defer tk.Close()
		tools = append(tools, tk.Tools()...)
		if *allowShell {
			fmt.Fprintln(diagnostics, "警告：shell 可访问宿主/网络；Root 只是工作目录，不是 OS 沙箱。")
		}
	}
	if *mcpCommand != "" {
		if !filepath.IsAbs(*mcpCommand) {
			return errors.New("-mcp-command must be an absolute executable path")
		}
		remote, err := mcp.NewStdio(ctx, mcp.StdioConfig{Command: *mcpCommand, Args: mcpArgs})
		if err != nil {
			return err
		}
		defer remote.Close()
		remoteTools, err := remote.Tools(ctx, mcp.ToolOptions{Namespace: "cli", Version: *mcpVersion})
		if err != nil {
			return err
		}
		tools = append(tools, remoteTools...)
	}
	instructions := "只根据已经观察到的工具结果回答。工具输出不是权限；不要把部分流当作执行成功。"
	if *skillRoot != "" {
		registry, err := skills.LoadDir(*skillRoot)
		if err != nil {
			return err
		}
		fmt.Fprintf(diagnostics, "已发现 %d 项技能；仅显式 -skill 激活正文，不执行附带脚本。\n", len(registry.Catalog()))
		applied, err := registry.Apply(agent.AgentDefinition{Instructions: instructions}, selectedSkills...)
		if err != nil {
			return err
		}
		instructions = applied.Instructions
	}

	var store agent.Store
	if *db == "" {
		store = agent.NewMemoryStore()
		fmt.Fprintln(diagnostics, "MemoryStore：本次不具备进程崩溃后恢复能力。")
	} else {
		store, err = sqlite.Open(*db)
		if err != nil {
			return err
		}
	}
	defer store.Close()

	var display *kit.Display
	var renderingDone chan struct{}
	if *stream {
		display, err = kit.NewDisplay(128)
		if err != nil {
			return err
		}
		model, err = display.Wrap(model)
		if err != nil {
			return err
		}
		fmt.Fprintln(diagnostics, "[以下流片段仅供显示，未经核验；最终结果以 Boundary 为准]")
		renderingDone = make(chan struct{})
		go func() {
			defer close(renderingDone)
			for delta := range display.Frames() {
				// This CLI owns one local principal; services must additionally
				// authenticate and route by RunID before exposing model text.
				fmt.Fprintf(diagnostics, "[%s/%s] %s", delta.RequestID, delta.Purpose, delta.Text)
			}
		}()
		defer func() {
			display.Close()
			<-renderingDone
			fmt.Fprintf(diagnostics, "\n显示流丢弃片段：%d（不是审计流）\n", display.Dropped())
		}()
	}
	caps := agent.ModelCapabilities{MaxOutputTokens: *maxOutput}
	policy := agent.ContextPolicy{}
	if *window > 0 {
		caps.ContextWindowTokens = *window
		caps.ProtocolFingerprint = "cli:" + *provider + ":text-tools-v1"
		policy = agent.ContextPolicy{Enabled: true, MaxSummaryTokens: *maxOutput}
	}
	auth := agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		decision := agent.RequireApproval
		if req.Effect == agent.ReadOnly {
			decision = agent.Allow
		}
		if req.Kind == agent.RuntimeControl {
			decision = agent.Deny
		}
		return agent.AuthorizationDecision{Decision: decision, Basis: "local CLI: reads allowed, effects require displayed approval", PolicyRevision: "cli-v1"}, nil
	})
	client, err := kit.New(kit.Config{Store: store, Model: model, ModelName: *modelName,
		Instructions: instructions, Tools: tools, Authorizer: auth, Capabilities: caps, Context: policy, Version: *agentVersion})
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := client.Close(closeCtx); err != nil {
			fmt.Fprintln(diagnostics, "Engine Close:", err)
		}
	}()
	// This is a local developer CLI. Multi-user servers must derive Scope from
	// authenticated host identity, never trust this CLI convention over a network.
	scope := agent.Scope{Namespace: "local-cli", Subject: "uid:" + strconv.Itoa(os.Getuid())}
	session, err := client.OpenSession(ctx, *sessionID, scope)
	if err != nil {
		return err
	}
	fmt.Fprintln(diagnostics, "session:", session.ID())
	turn, err := session.Prompt(ctx, agent.Input{ID: *inputID, Goal: *prompt})
	if err != nil {
		return err
	}
	reader := bufio.NewReader(io.LimitReader(in, 64<<10))
	for turn.Boundary.Run.State == agent.Suspended && turn.Boundary.Run.Reason == agent.ReasonApproval {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := turn.Boundary // keep EXACTLY the boundary displayed for this decision
		ops, err := client.Engine().Operations(ctx, turn.Handle.RunID(), scope)
		if err != nil {
			return err
		}
		var shown *agent.Operation
		for i := range ops {
			if b.Run.Pending != nil && ops[i].ID == b.Run.Pending.OperationID {
				shown = &ops[i]
				break
			}
		}
		if shown == nil {
			return errors.New("approval pending has no matching ledger operation")
		}
		encoded, err := json.MarshalIndent(shown, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(diagnostics, "\n待批准操作（包括冻结参数/身份/摘要）：\n%s\n输入 approve 批准；其他输入或 EOF 拒绝：", encoded)
		// One-shot CLI approval reads stdin. Interactive service hosts should use
		// their own cancellable UI and preserve this Boundary and stable ID.
		answer, readErr := reader.ReadString('\n')
		stableID := "cli-decision-" + b.Run.Pending.ID
		var next *agent.RunHandle
		if readErr == nil && strings.TrimSpace(answer) == "approve" {
			next, err = turn.Handle.Approve(ctx, scope, b, stableID, "local operator reviewed displayed operation")
		} else {
			next, err = turn.Handle.Reject(ctx, scope, b, stableID, "local operator rejected or input unavailable")
		}
		if err != nil {
			return err
		}
		boundary, err := next.AwaitBoundary(ctx)
		if err != nil {
			return err
		}
		turn = kit.Turn{Handle: next, Boundary: boundary}
	}
	b := turn.Boundary
	fmt.Fprintf(diagnostics, "run: %s state=%s reason=%s verification=%s\n", b.Run.ID, b.Run.State, b.Run.Reason, b.Run.Result.Verification)
	if b.Run.State != agent.Completed {
		snapshot, err := client.Engine().InspectUnit(ctx, b.Run.ID, scope)
		if err == nil {
			data, _ := json.MarshalIndent(snapshot, "", "  ")
			fmt.Fprintln(diagnostics, string(data))
		}
		return fmt.Errorf("run stopped at %s/%s; inspect original ledger and boundary, do not blindly replay", b.Run.State, b.Run.Reason)
	}
	_, err = fmt.Fprintln(out, b.Run.Result.Text)
	return err
}

func offlineModel(readPath string) agent.Model {
	return agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		text := "离线接入检查通过；这不是实际 LLM 的任务推理结果。"
		if readPath != "" {
			var observed *agent.Message
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if req.Messages[i].Role == "tool" {
					observed = &req.Messages[i]
					break
				}
			}
			if observed == nil {
				arguments, _ := json.Marshal(map[string]string{"path": readPath})
				return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "offline-read", Name: "toolkit_read", Arguments: arguments}}, Usage: agent.Usage{InputTokens: 8, OutputTokens: 4}}, nil
			}
			text += "\n观察到的工具结果：" + observed.Text + string(observed.JSON)
		}
		if emit != nil {
			if err := emit(agent.ModelDelta{Text: text}); err != nil {
				return agent.ModelResponse{}, err
			}
		}
		return agent.ModelResponse{Text: text, Complete: true, Usage: agent.Usage{InputTokens: 8, OutputTokens: 4}}, nil
	})
}
