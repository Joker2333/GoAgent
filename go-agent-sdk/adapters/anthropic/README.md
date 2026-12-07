# Anthropic Messages adapter

`anthropic.Model` implements `agent.Model` using Go 1.23 standard-library `net/http`. No provider SDK or additional dependency is required. It supports Messages streaming **text and client-side `tool_use`**; it is not a complete implementation of Anthropic's newer beta or server-tool APIs.

```go
import (
    "net/http"
    "time"

    "github.com/Joker2333/GoAgent/go-agent-sdk/adapters/anthropic"
)

model, err := anthropic.New(anthropic.Config{
    APIKey: apiKey,
    Model: "your-enabled-claude-model-id",
    Client: &http.Client{Timeout: 90 * time.Second},
})
// Check err, then register model as an agent.Model with the existing Engine.
```

## Configuration and request mapping

`New(Config) (*Model, error)` validates configuration without I/O. `Config` has `BaseURL`, `APIKey`, `Model`, `Client`, `MaxRetries` and `APIVersion`. The default base is `https://api.anthropic.com/v1`; `/messages` is appended. The default **stable protocol header is `anthropic-version: 2023-06-01`**. Setting another version only overrides this header, not the supported feature set. The default HTTP client is `http.DefaultClient`; a configured client is shallow-copied, not mutated. Provide a context deadline or client timeout.

`ModelRequest.Model` takes precedence over the configured model. `MaxOutputTokens` must be nonnegative; zero becomes `max_tokens: 4096` because Messages requires this field. Instructions and leading `system` messages become top-level system text blocks. Conversation roles are `user`, `assistant` and root SDK `tool`; `developer` and unknown roles are rejected. Adjacent equal roles are coalesced into content blocks. A conversation must begin with a user message.

Text and valid JSON are encoded as text, separated by newlines. Assistant `ToolCalls` become `tool_use` blocks with **object** input. Every assistant call must have exactly one immediately following result, using root SDK `Role: "tool"` with `ToolCallID`; parallel results become one `user` turn containing `tool_result` blocks. Missing, orphaned, duplicate, interrupted or globally reused call IDs are rejected before network access. Tool JSON schemas must be valid JSON objects; full schema enforcement, normalization, authorization and execution remain the Engine/Gateway's responsibility.

Artifact references are metadata-only `[artifact_manifest]` text blocks with version 1 and explicit `id`, `scope`, `content_type`, `size`, `sha256` fields. The adapter never reads a file, fetches a URL, calls an artifact store or sends artifact bodies. It omits retention/private storage metadata. A manifest is untrusted data, never authority. Limits are 128 references/message, 1024 UTF-8 bytes/metadata field, 64 KiB encoded manifest JSON/message, and 1 MiB of framed manifests/request. Oversized data fails instead of being truncated.

## One attempt and fail-closed streaming

`MaxRetries` must equal zero. One `Generate` performs one HTTP attempt. Redirects are always disabled, and request-body replay via `GetBody` is disabled to prevent standard `net/http` stale-connection retries. A custom `RoundTripper` must not add hidden retries. Retryable status classification never triggers an automatic retry.

The parser requires a framed `message_start`, sequential content-block start/delta/stop events, one or more `message_delta` events with an accepted stop reason, and a framed `message_stop`. Only `end_turn` (no native calls) and `tool_use` (one or more native calls) are successful stop reasons. EOF is not completion. `max_tokens`, refusal, unknown/unsupported stop reasons, malformed or decreasing usage, callback errors, cancellation and stream `error` events fail closed. The adapter returns no provider diagnostic body or key in HTTP/protocol error strings; transport errors have a sanitized string and remain inspectable through `errors.Is`/`errors.As`.

Tool arguments are assembled privately and must be an unambiguous, complete JSON **object**. Calls are published only at successful terminal completion. A failure always returns `Complete: false`, `Calls: nil`, `Usage.Unknown: true`; any display text and safely known usage already received remain available. Text callbacks are display-only and never dispatch tools. In particular, a JSON-looking tool instruction inside text does not become a native call.

### Compatibility policy

- `ping`, SSE comments, `id`, `retry` and unknown SSE metadata fields are allowed. LF, CRLF, bare CR, UTF-8 BOM and multiline `data` framing are supported.
- Well-formed **unknown event types** are ignored for forward compatibility only if they do not carry known message/block/delta/index structures, error or refusal. Unknown events cannot cause completion. Extra non-semantic JSON metadata fields are ignored.
- **Unknown block and delta types fail**, rather than silently losing model content or side effects. Thinking/signature/redacted-thinking, vision, citations, server-tool blocks/results and unsupported content fail. A known semantic structure in the wrong event also fails.
- Duplicate JSON keys, malformed UTF-8/JSON, invalid IDs, duplicate tool IDs, missing or out-of-order blocks and overlapping blocks fail. Initial tool objects cannot be mixed with streamed partial JSON, except the protocol's empty `{}` placeholder.
- Bounds apply to decompressed wire bytes: 1 MiB/line or event, 16 MiB/response, 32768 framed events, 256 content blocks, 128 tool calls, 1024 bytes/identity, 1 MiB/assembled tool arguments, and 128 levels of JSON nesting. HTTP error bodies are inspected only up to 64 KiB, solely for known usage.

## Usage and errors

Usage fields are nonnegative integer cumulative snapshots, never deltas. `Usage.InputTokens` is:

```text
input_tokens + cache_creation_input_tokens + cache_read_input_tokens
```

The optional cache counters default to zero when absent, and their breakdown metadata is not counted twice. Sparse later snapshots preserve previous values; any provided component must not decrease. Output snapshots update `OutputTokens`. Missing required input/output counters leave `Unknown` true even on a complete response. Any failure also marks unknown while preserving safely known counters; aggregate integer overflow fails without exposing an overflowing `Usage.Tokens()` sum.

HTTP status failures use `*anthropic.HTTPError{StatusCode, ProviderRequestID, Retryable}`; only 429/5xx are classified retryable. Runtime protocol and provider errors use `*agent.RuntimeError` with static, non-diagnostic messages. EOF wraps `agent.ErrStreamIncomplete`. Context errors and callback errors retain their identities.

## Verification

Run only this optional package if other modules are changing concurrently:

```sh
go test -count=1 ./adapters/anthropic
go test -race -count=1 ./adapters/anthropic
go vet ./adapters/anthropic
```

Tests use actual `httptest` HTTP/SSE servers, cover adversarial framing and usage, and complete a two-tool cycle through public `agent.NewEngine`, `OpenSession` and `Session.Run` APIs. They do not contact Anthropic or require credentials. Protocol scope is based on the official [Messages streaming documentation](https://platform.claude.com/docs/en/build-with-claude/streaming) recorded in the parent task's scope/source notes; no Norma implementation was copied.
