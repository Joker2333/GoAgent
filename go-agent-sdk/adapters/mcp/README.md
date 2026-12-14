# Optional MCP stdio tools adapter

This package implements the MCP **2025-06-18 stdio tools subset**, using only Go's standard library for transport. It does not implement HTTP/SSE, prompts, resources, sampling, roots, elicitation, or a second agent execution loop. It adds no module dependencies. Earlier protocol versions are rejected rather than claimed compatible without tests.

## Host assembly

```go
import (
    "context"
    agent "github.com/Joker2333/GoAgent/go-agent-sdk"
    "github.com/Joker2333/GoAgent/go-agent-sdk/adapters/mcp"
)

// Keep lifetimeCtx alive until the host is finished using these tools.
client, err := mcp.NewStdio(lifetimeCtx, mcp.StdioConfig{
    Command: "/absolute/path/to/mcp-server",
    Args:    []string{"--stdio"},
    Dir:     "/host/chosen/workspace",
    // Complete allowlist, NOT additions to the parent environment.
    Env:     []string{"PATH=/usr/bin:/bin"},
})
if err != nil { return err }
defer client.Close()

tools, err := client.Tools(context.Background(), mcp.ToolOptions{
    Namespace: "inventory",
    Version:   "host-reviewed-v1",
    Effects: map[string]agent.Effect{
        "lookup_item": agent.ReadOnly, // host-reviewed, not a server hint
    },
})
if err != nil { return err }

// Append these ordinary tools to agent.EngineConfig.Tools and add their
// Definition().Name / Version to the normal AgentDefinition.Tools allowlist.
// Authorizer, approval flow, budgets, operation ledger, and reconciliation remain
// the existing Engine's responsibility. Even ReadOnly requires authorization.
```

`Env: nil` means an empty child environment. Nothing calls `os.Environ()` implicitly. For program lookup, an absolute `Command` is recommended; a relative command name uses Go's normal host-side executable search. No shell is inserted. Commands, arguments, working directories, namespace, version and effect declarations are trusted host configuration, never server/model-controlled input. Starting a process is not sandboxing it: use an appropriate OS sandbox for untrusted executables.

The generated name is exactly `mcp__<namespace>__<remote-name>`. Each segment must be 1–64 ASCII characters, start with an alphanumeric, and contain only alphanumerics, `_` or `-`, without `__`. The complete generated name must also fit 64 bytes for compatibility with the bundled native function-call adapters; choose shorter names rather than silently hashing or truncating them. Unsafe or overlong names are rejected, never lossy-normalized. Duplicate names across pages, repeated or empty pagination cursors, and configured page/tool/byte limit violations reject discovery. `Version` is required, nonblank, and host-owned; `serverInfo.version` does not determine trusted registrations. `Effects` keys use the exact remote name; unknown keys and invalid effects are errors.

Unspecified effects always default to `agent.NonIdempotent`. All server annotations, including `readOnlyHint`, `destructiveHint` and `idempotentHint`, are ignored for authority. A host authorizer can allow explicitly reviewed ReadOnly tools and require approval for everything else. This adapter itself does not grant authority or solicit approval.

`Allow` (optional) is the host's complete exposure allowlist keyed by exact remote name: only those tools are materialized, an allowed name the server does not offer is an assembly error (never a silent gap), and only allowed tools count against `MaxTools` — a server that advertises hundreds of tools (REA lists 285) is usable while the host exposes a reviewed subset. `Effects` may still describe tools outside `Allow`. Without `Allow` every discovered tool is materialized, as before.

## Frozen schemas and changes

`Tools` discovers once per client and caches that exact snapshot, including a discovery failure. It does not silently retry discovery. Returned tool definitions defensively copy schema bytes. The existing Engine Gateway compiles the frozen JSON Schema using its current draft, reference-loader and format policy, and validates arguments before authorization/approval. This package does not introduce a divergent schema validator or external schema loader. Use the tools via the Engine, not by directly calling `Execute`, to obtain the kernel's full validation and security guarantees.

Calls do not rediscover schemas. `notifications/tools/list_changed` invalidates the client tools: subsequent calls and assembly fail with `ErrToolsChanged`. Reconnect and assemble a **new host version** after reviewing changes; reconnect/version discipline remains the host's responsibility across separate clients. Unannounced server-side changes cannot be detected by a stdio client, and local freezing does not attest remote implementation behavior. Server instructions are ignored. Optional server `outputSchema` is not compiled or enforced by this subset; only the bounded structured JSON shape is validated.

## Cancellation, failure, and lifecycle

The context passed to `NewStdio` owns the **entire client/process lifetime**, not only initialization. Do not cancel a short initialization context and then retain the client. `Tools` uses its own context for discovery, and `Execute` uses its operation context for a call. Each request also has the configured maximum timeout, including time waiting for in-flight capacity or the outbound queue.

Requests have unique string IDs and concurrent responses route to one bounded pending table. Outbound messages are serialized through a bounded queue. Once a request is accepted into that queue it may have been dispatched. Cancellation after that point attempts an ordered `notifications/cancelled`, returns `Unknown`, ignores late responses, and never retries. A broken or saturated transport may prevent cancellation delivery; queue saturation fails the connection closed. An initialization timeout terminates the child rather than cancelling the initialize request.

Transport death, malformed frames/results, and JSON-RPC errors after possible dispatch return `ToolResult.Unknown = true`, even for a host-reviewed read. A JSON-RPC error alone is not proof that no side effect happened. MCP `isError: true` is a **known business failure** (`ToolResult.Error.Code == "mcp_tool"`, nil Go error), not a transport failure. All errors are nonretryable by this adapter. Because MCP provides no authoritative operation lookup or operation idempotency token, the wrapper's `QueryableTool.Lookup` returns an explicit unavailable error without making a remote request. This keeps the original Engine's Unknown reconciliation boundary and prevents even its normal ReadOnly replay policy from automatically reissuing an MCP call. Host reconciliation remains explicit.

`Close()` is concurrent-safe and idempotent. It fails pending requests, closes child stdin, waits `CloseTimeout`, kills a child that has not exited, reaps it, closes protocol/stderr pipes and joins transport goroutines. The default shutdown interval is 250 ms. During normal host shutdown, close the Engine first so its in-flight ledger can settle, then close the client. Cancellation can instead interrupt pending work and correctly leave Unknown observations. The client owns only the launched direct child; it is not a general descendant-process sandbox or process supervisor.

## Bounds and supported result data

Zero config values select defaults: 1 MiB per newline-delimited UTF-8 JSON-RPC frame, 256 KiB per tool result, 32 in-flight requests, 64 queued outbound messages, 256 discovered tools (counted over the whole catalog, or over the `Allow` exposure when one is given), 64 pages, 4 MiB total discovery response bytes, 16 KiB stderr tail, and a 30-second maximum per request. Bounds have finite implementation ceilings. Duplicate JSON keys, nesting beyond 64 levels, invalid UTF-8, batches, unterminated frames, and invalid response IDs are rejected. Unknown server requests receive JSON-RPC `-32601`; they never trigger local tools, sampling or filesystem access.

Text blocks become `ToolResult.Text`; bounded object-valued `structuredContent` becomes `ToolResult.JSON`. Images, audio, resource links and embedded resources are replaced by explicit omitted-content markers. They do not create artifacts and **no returned URI is fetched or executed**. Unknown content types and malformed shapes are uncertain protocol failures. Both stdout and stdin are protocol-only. Stderr is drained into a bounded diagnostic tail, accessible through `StderrTail()`; it is never parsed as MCP or injected into a model. Hosts should avoid indiscriminately logging it because server logs may contain secrets.

## Tests and protocol sources

All protocol tests launch this package's actual compiled test binary as a local subprocess. They use no public network, HTTP test server, or external MCP installation. Integration tests run the real Engine to prove write approval before dispatch, exactly one postapproval dispatch, authorization for reads, frozen schema validation, budget enforcement, known business failures and Unknown without automatic replay.

Protocol references:

- https://modelcontextprotocol.io/specification/2025-06-18/basic/transports
- https://modelcontextprotocol.io/specification/2025-06-18/server/tools
- https://modelcontextprotocol.io/specification/2025-06-18/basic/lifecycle
