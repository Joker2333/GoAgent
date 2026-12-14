// Package openai adapts OpenAI-compatible chat-completions SSE to agent.Model.
//
// Only text and native function calls are supported. Tool arguments are checked
// for JSON syntax here; schema validation, normalization, authorization and tool
// execution remain the runtime's responsibility. Artifact references are encoded
// as bounded, metadata-only text manifests; this adapter never reads their body.
// A manifest may contain at most 128 references and 64 KiB of encoded JSON, with
// at most 1 MiB of manifests per request. Oversized manifests fail, not truncate.
//
// Each Generate makes exactly one HTTP attempt. Automatic retries and redirects
// are disabled: MaxRetries must be zero. Retryable HTTP errors are classified,
// but a caller must record a new attempt before retrying. A custom RoundTripper
// must likewise not hide retries if precise attempt accounting is required.
// Known usage counters are cumulative provider snapshots, not per-chunk deltas.
// Missing usage, and every failed attempt, are marked Unknown while preserving
// all counters received. Complete does not imply usage was reported.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/internal/streamidle"
)

// Config configures an immutable, concurrently usable Model. BaseURL defaults to
// https://api.openai.com/v1 and must include the API version path, if required.
// APIKey may be empty for local compatible servers. Request.Model overrides
// Model. A nil Client uses http.DefaultClient; use context deadlines or a client
// timeout to bound request duration. The client is shallow-copied, not mutated.
// MaxRetries currently must be zero (including negative values being invalid).
type Config struct {
	BaseURL    string
	APIKey     string
	Model      string
	Client     *http.Client
	MaxRetries int
	// DisableThinking asks a reasoning-capable compatible server not to
	// reason before answering ("thinking": {"type": "disabled"}, the parameter
	// DeepSeek- and GLM-style servers accept). It is sent only when set: other
	// servers reject unknown fields. For a summarizer this is exactly right —
	// a compaction summary does not need a chain of thought, and reasoning
	// models spent the whole output budget on one and returned the summary
	// cut off. Callers must know their server accepts the field.
	DisableThinking bool
	// StreamIdleTimeout bounds how long a streaming response may deliver no
	// bytes before the attempt is abandoned. A gateway that accepted the
	// request and then went silent would otherwise hold the run until the
	// overall request deadline. The failure is reported as a retryable
	// provider error (the class of a failed transport attempt), never as a
	// caller cancellation and never with a partial result. Keep it below the
	// request deadline or it never fires; a reasoning server that streams no
	// reasoning tokens can legitimately stay silent for minutes before its
	// first byte. Zero (the default) installs no idle bound.
	StreamIdleTimeout time.Duration
}

// Model implements agent.Model using net/http, with no provider SDK.
type Model struct {
	endpoint          string
	apiKey            string
	model             string
	client            *http.Client
	disableThinking   bool
	streamIdleTimeout time.Duration
}

var _ agent.Model = (*Model)(nil)

// New validates configuration without making any network requests.
func New(cfg Config) (*Model, error) {
	if cfg.MaxRetries != 0 {
		return nil, fmt.Errorf("openai: MaxRetries must be zero; automatic retries are not supported")
	}
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	u, err := url.Parse(base)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("openai: BaseURL must be an absolute HTTP(S) API base URL without credentials, query or fragment")
	}
	if strings.ContainsAny(cfg.APIKey, "\r\n") {
		return nil, fmt.Errorf("openai: APIKey contains an invalid header character")
	}
	if cfg.StreamIdleTimeout < 0 {
		return nil, fmt.Errorf("openai: StreamIdleTimeout must not be negative")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"
	u.RawPath = ""
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Model{endpoint: u.String(), apiKey: cfg.APIKey, model: cfg.Model, client: &copyClient, disableThinking: cfg.DisableThinking, streamIdleTimeout: cfg.StreamIdleTimeout}, nil
}

// HTTPError classifies a failed HTTP attempt. Retryable is true only for 429 and
// 5xx responses, not permission errors, redirects or malformed SSE. No response
// body is included in Error, to avoid leaking provider diagnostics or prompts.
type HTTPError struct {
	StatusCode        int
	ProviderRequestID string
	Retryable         bool
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("openai: HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// Generate emits display-only text. Calls are populated only when all calls
// validate and a successful finish_reason has been followed by a framed [DONE]
// event. EOF, a callback error or cancellation always leaves Complete false.
func (m *Model) Generate(ctx context.Context, req agent.ModelRequest, emit func(agent.ModelDelta) error) (result agent.ModelResponse, err error) {
	result.Usage.Unknown = true
	result.Metering = agent.MeteringUnknown
	defer func() {
		if err != nil {
			result.Complete = false
			result.Calls = nil
			if result.Metering != agent.MeteringSettled {
				result.Usage.Unknown = true
			}
		}
	}()
	if err = ctx.Err(); err != nil {
		return result, err
	}
	body, err := m.requestBody(req)
	if err != nil {
		return result, err
	}
	// With an idle bound the request gets its own cancellable context: the
	// idle timer cancels it (which closes the body and unblocks the read)
	// while the caller's ctx stays untouched, so the adapter can tell the two
	// apart. Without the bound nothing changes.
	reqCtx := ctx
	var idleCancel context.CancelFunc
	if m.streamIdleTimeout > 0 {
		reqCtx, idleCancel = context.WithCancel(ctx)
		defer idleCancel()
	}
	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, m.endpoint, bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	hreq.GetBody = nil // A POST attempt must never be replayed by net/http.
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	if m.apiKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+m.apiKey)
	}
	// This is a trace header, not an idempotency promise or retry authorization.
	clientID := req.AttemptID
	if clientID == "" {
		clientID = string(req.ID)
	}
	if clientID != "" {
		hreq.Header.Set("X-Client-Request-Id", clientID)
	}
	hresp, err := m.client.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		// A failed attempt is classified, not passed through: hosts retry a
		// class, and the raw transport error (`Post "…": EOF`) reached the
		// ledger as an unclassified provider error that ended runs a second
		// attempt would have carried. The non-stream adapter already reports
		// this class the same way.
		return result, &agent.RuntimeError{Code: "provider_error", Message: "openai: HTTP transport failed", Retryable: true}
	}
	defer hresp.Body.Close()
	result.ProviderRequestID = hresp.Header.Get("X-Request-Id")
	if result.ProviderRequestID == "" {
		result.ProviderRequestID = hresp.Header.Get("Request-Id")
	}
	if hresp.StatusCode < 200 || hresp.StatusCode >= 300 {
		// Even error responses may contain known usage. Read only a small bounded
		// body and preserve any valid counters without trusting the diagnostic.
		data, _ := io.ReadAll(io.LimitReader(hresp.Body, maxErrorBodyBytes+1))
		if len(data) <= maxErrorBodyBytes {
			var envelope struct {
				Usage json.RawMessage `json:"usage"`
				Error json.RawMessage `json:"error"`
			}
			if validJSON(data) && json.Unmarshal(data, &envelope) == nil {
				result.RawUsage = append(json.RawMessage(nil), envelope.Usage...)
				u := usageState{}
				_ = u.apply(envelope.Usage, &result.Usage)
				if ctx.Err() == nil && contextWindowExceeded(envelope.Error) {
					return result, contextWindowError()
				}
			}
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &HTTPError{StatusCode: hresp.StatusCode, ProviderRequestID: result.ProviderRequestID, Retryable: hresp.StatusCode == 429 || hresp.StatusCode >= 500 && hresp.StatusCode <= 599}
	}
	mediaType, _, parseErr := mime.ParseMediaType(hresp.Header.Get("Content-Type"))
	if parseErr != nil || mediaType != "text/event-stream" {
		return result, protocol("expected text/event-stream response")
	}
	var idle *streamidle.Reader
	streamBody := io.Reader(hresp.Body)
	if idleCancel != nil {
		idle = streamidle.New(hresp.Body, m.streamIdleTimeout, idleCancel)
		streamBody = idle
	}
	err = readStream(ctx, streamBody, &result, emit)
	if idle != nil && idle.TimedOut() && ctx.Err() == nil {
		// The provider accepted the request and then stopped sending bytes.
		// Reported like a failed transport attempt: a class a host may retry,
		// never a caller cancellation and never a partial result.
		return result, &agent.RuntimeError{Code: "provider_error", Message: fmt.Sprintf("openai: HTTP transport failed: stream idle for %s with no bytes from the provider", m.streamIdleTimeout), Retryable: true}
	}
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return result, err
}

func protocol(message string) error {
	return &agent.RuntimeError{Code: "protocol_error", Message: "openai: " + message}
}

func invalidRequest(message string) error {
	return &agent.RuntimeError{Code: "model_request_invalid", Message: "openai: " + message}
}

// Only the exact structured provider code is authoritative. Status codes,
// diagnostic text, finish_reason=length, timeouts and broken streams are not
// evidence of an input context-window overflow. Usage remains Unknown and no
// retry is attempted, including for this dedicated error classification.
func contextWindowExceeded(raw json.RawMessage) bool {
	var provider struct {
		Code string `json:"code"`
	}
	return present(raw) && strings.HasPrefix(strings.TrimSpace(string(raw)), "{") &&
		json.Unmarshal(raw, &provider) == nil && provider.Code == "context_length_exceeded"
}

func contextWindowError() error {
	return &agent.RuntimeError{Code: "context_window_exceeded", Message: "openai: provider rejected the context window"}
}

type wireRequest struct {
	Model         string        `json:"model"`
	Messages      []wireMessage `json:"messages"`
	Tools         []wireTool    `json:"tools,omitempty"`
	MaxTokens     int           `json:"max_tokens,omitempty"`
	N             int           `json:"n"`
	Stream        bool          `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Thinking *wireThinking `json:"thinking,omitempty"`
}

// wireThinking is the DeepSeek/GLM-style reasoning switch.
type wireThinking struct {
	Type string `json:"type"`
}

type wireMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []wireCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func (m *Model) requestBody(req agent.ModelRequest) ([]byte, error) {
	model := req.Model
	if model == "" {
		model = m.model
	}
	if strings.TrimSpace(model) == "" {
		return nil, invalidRequest("model is required")
	}
	if req.MaxOutputTokens < 0 {
		return nil, invalidRequest("MaxOutputTokens cannot be negative")
	}
	w := wireRequest{Model: model, MaxTokens: req.MaxOutputTokens, N: 1, Stream: true, Messages: make([]wireMessage, 0, len(req.Messages)+1)}
	if m.disableThinking {
		w.Thinking = &wireThinking{Type: "disabled"}
	}
	w.StreamOptions.IncludeUsage = true
	if req.Instructions != "" {
		text := req.Instructions
		w.Messages = append(w.Messages, wireMessage{Role: "system", Content: &text})
	}
	manifestBytes := 0
	for _, message := range req.Messages {
		switch message.Role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return nil, invalidRequest("unsupported message role")
		}
		if len(message.ToolCalls) != 0 && message.Role != "assistant" {
			return nil, invalidRequest("only assistant messages can contain tool calls")
		}
		if message.Role == "tool" && strings.TrimSpace(message.ToolCallID) == "" {
			return nil, invalidRequest("tool result requires a tool-call ID")
		}
		if message.Role != "tool" && message.ToolCallID != "" {
			return nil, invalidRequest("tool-call ID is only valid on tool results")
		}
		text := message.Text
		if len(message.JSON) != 0 {
			if !validJSON(message.JSON) {
				return nil, invalidRequest("invalid message JSON")
			}
			if text != "" {
				text += "\n"
			}
			text += string(message.JSON)
		}
		if len(message.Artifacts) != 0 {
			manifest, err := artifactManifest(message.Artifacts)
			if err != nil {
				return nil, err
			}
			manifestBytes += len(manifest)
			if manifestBytes > maxRequestManifestBytes {
				return nil, invalidRequest("request artifact manifests exceed byte limit")
			}
			if text != "" {
				text += "\n"
			}
			text += manifest
		}
		wm := wireMessage{Role: message.Role, Content: &text, ToolCallID: message.ToolCallID}
		if text == "" && len(message.ToolCalls) != 0 {
			wm.Content = nil
		}
		ids := make(map[string]bool)
		for _, call := range message.ToolCalls {
			if strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || !validJSON(call.Arguments) || ids[call.ID] {
				return nil, invalidRequest("assistant tool calls require unique nonempty IDs, names and valid JSON arguments")
			}
			ids[call.ID] = true
			wc := wireCall{ID: call.ID, Type: "function"}
			wc.Function.Name, wc.Function.Arguments = call.Name, string(call.Arguments)
			wm.ToolCalls = append(wm.ToolCalls, wc)
		}
		w.Messages = append(w.Messages, wm)
	}
	if len(w.Messages) == 0 {
		return nil, invalidRequest("at least one message or instructions is required")
	}
	names := make(map[string]bool)
	for _, tool := range req.Tools {
		if strings.TrimSpace(tool.Name) == "" || names[tool.Name] {
			return nil, invalidRequest("tool schemas require unique nonempty names")
		}
		// OpenAI parameters must be a JSON object. Full JSON Schema dialect and
		// constraint validation belongs to the runtime, not this wire adapter.
		var schema map[string]json.RawMessage
		if !validJSON(tool.Schema) || json.Unmarshal(tool.Schema, &schema) != nil || schema == nil {
			return nil, invalidRequest("tool parameters must be a valid JSON schema object")
		}
		names[tool.Name] = true
		wt := wireTool{Type: "function"}
		wt.Function.Name, wt.Function.Description, wt.Function.Parameters = tool.Name, tool.Description, tool.Schema
		w.Tools = append(w.Tools, wt)
	}
	body, err := json.Marshal(w)
	if err != nil {
		return nil, invalidRequest("cannot encode request JSON")
	}
	return body, nil
}
