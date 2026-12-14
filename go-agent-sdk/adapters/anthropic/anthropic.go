// Package anthropic adapts Anthropic Messages text/tool_use SSE to agent.Model
// using only net/http. The default API version is the stable 2023-06-01 text and
// client-tool protocol, not a promise of support for newer beta capabilities.
// Thinking, images, citations, server tools and refusal are unsupported and fail
// closed. Text deltas are display-only; only the runtime may execute tool calls.
//
// Generate performs one HTTP attempt, without redirects or automatic retries.
// A custom RoundTripper must not hide retries if exact accounting is required.
// Calls become visible only after a fully framed, valid message_stop. Any failure
// leaves Complete false, Calls nil and Usage.Unknown true, retaining known usage.
// InputTokens includes uncached, cache-creation and cache-read input tokens;
// provider usage is cumulative snapshots, not per-event increments.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// Config is copied by New. BaseURL defaults to https://api.anthropic.com/v1;
// /messages is appended. APIKey may be empty for compatible local servers.
// ModelRequest.Model overrides Model. A nil Client uses http.DefaultClient.
// The client is shallow-copied and its redirect policy is always disabled.
// MaxRetries must be zero. APIVersion defaults to 2023-06-01; overriding the
// header does not enable unsupported content types or beta features.
// Use a context deadline or Client.Timeout to bound duration.
// MaxOutputTokens=0 selects 4096, since Messages requires max_tokens.
// Model is immutable and safe for concurrent Generate calls.
type Config struct {
	BaseURL    string
	APIKey     string
	Model      string
	Client     *http.Client
	MaxRetries int
	APIVersion string
	// StreamIdleTimeout bounds how long a streaming response may deliver no
	// bytes before the attempt is abandoned (the openai adapter documents the
	// same knob). The failure is reported as a retryable provider error, the
	// class of a failed transport attempt. Zero installs no idle bound.
	StreamIdleTimeout time.Duration
}

// Model implements agent.Model without a provider SDK.
type Model struct {
	endpoint, apiKey, model, version string
	client                           *http.Client
	streamIdleTimeout                time.Duration
}

var _ agent.Model = (*Model)(nil)

// New validates configuration without performing network I/O.
func New(cfg Config) (*Model, error) {
	if cfg.MaxRetries != 0 {
		return nil, fmt.Errorf("anthropic: MaxRetries must be zero; automatic retries are not supported")
	}
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.anthropic.com/v1"
	}
	u, err := url.Parse(base)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("anthropic: BaseURL must be an absolute HTTP(S) API base URL without credentials, query or fragment")
	}
	version := cfg.APIVersion
	if version == "" {
		version = "2023-06-01"
	}
	if !validHeader(cfg.APIKey) || !validHeader(version) || strings.TrimSpace(version) == "" {
		return nil, fmt.Errorf("anthropic: APIKey or APIVersion contains invalid header characters")
	}
	if cfg.StreamIdleTimeout < 0 {
		return nil, fmt.Errorf("anthropic: StreamIdleTimeout must not be negative")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/messages"
	u.RawPath = ""
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Model{endpoint: u.String(), apiKey: cfg.APIKey, model: cfg.Model, version: version, client: &copyClient, streamIdleTimeout: cfg.StreamIdleTimeout}, nil
}

func validHeader(s string) bool {
	for i := range s {
		if s[i] < 32 && s[i] != '\t' || s[i] == 127 {
			return false
		}
	}
	return true
}

// HTTPError classifies status failures without exposing provider response bodies.
// Retryable is descriptive only (429 or 5xx); the adapter never retries.
type HTTPError struct {
	StatusCode        int
	ProviderRequestID string
	Retryable         bool
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("anthropic: HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

type transportError struct{ cause error }

func (e *transportError) Error() string { return ErrTransportFailed.Error() }
func (e *transportError) Unwrap() error { return e.cause }
func (e *transportError) Is(target error) bool {
	return target == ErrTransportFailed
}

// ErrTransportFailed marks a failed HTTP attempt (connection, TLS, EOF before
// headers). The adapter never retries; a host matches it with errors.Is to
// decide whether another attempt is worth recording. It is exported because
// the cairn retry layer classifies failures by error identity, and a
// transport failure is the class most worth retrying.
var ErrTransportFailed = errors.New("anthropic: HTTP transport failed")

// Generate emits display-only text; tool arguments and calls are not emitted.
func (m *Model) Generate(ctx context.Context, req agent.ModelRequest, emit func(agent.ModelDelta) error) (result agent.ModelResponse, err error) {
	result.Usage.Unknown = true
	defer func() {
		if err != nil {
			result.Complete = false
			result.Calls = nil
			result.Usage.Unknown = true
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
	// idle timer cancels it (closing the body and unblocking the read) while
	// the caller's ctx stays untouched. Without the bound nothing changes.
	reqCtx := ctx
	var idleCancel context.CancelFunc
	if m.streamIdleTimeout > 0 {
		reqCtx, idleCancel = context.WithCancel(ctx)
		defer idleCancel()
	}
	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, m.endpoint, bytes.NewReader(body))
	if err != nil {
		return result, invalidRequest("cannot construct HTTP request")
	}
	// Even net/http can retry a replayable POST on a stale connection before
	// writing bytes. Disable GetBody so one Generate cannot replay its body.
	hreq.GetBody = nil
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	hreq.Header.Set("Anthropic-Version", m.version)
	if m.apiKey != "" {
		hreq.Header.Set("X-Api-Key", m.apiKey)
	}
	trace := req.AttemptID
	if trace == "" {
		trace = string(req.ID)
	}
	if !validHeader(trace) {
		return result, invalidRequest("invalid attempt trace header")
	}
	if trace != "" {
		hreq.Header.Set("X-Client-Request-Id", trace)
	}
	resp, err := m.client.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &transportError{cause: err}
	}
	defer resp.Body.Close()
	result.ProviderRequestID = resp.Header.Get("Request-Id")
	if result.ProviderRequestID == "" {
		result.ProviderRequestID = resp.Header.Get("X-Request-Id")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
		if len(data) <= maxErrorBodyBytes && validJSON(data) {
			var envelope struct {
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(data, &envelope) == nil {
				u := usageState{}
				_ = u.apply(envelope.Usage, &result.Usage)
			}
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &HTTPError{StatusCode: resp.StatusCode, ProviderRequestID: result.ProviderRequestID, Retryable: resp.StatusCode == 429 || resp.StatusCode >= 500 && resp.StatusCode <= 599}
	}
	media, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if parseErr != nil || media != "text/event-stream" {
		return result, protocol("expected text/event-stream response")
	}
	var idle *streamidle.Reader
	streamBody := io.Reader(resp.Body)
	if idleCancel != nil {
		idle = streamidle.New(resp.Body, m.streamIdleTimeout, idleCancel)
		streamBody = idle
	}
	err = readStream(ctx, streamBody, &result, emit)
	if idle != nil && idle.TimedOut() && ctx.Err() == nil {
		// The provider accepted the request and then stopped sending bytes:
		// a failed attempt, not a caller cancellation and not a partial
		// result. Reported in the same retryable class as a transport
		// failure so a host records a new attempt before retrying.
		return result, &agent.RuntimeError{Code: "provider_error", Message: fmt.Sprintf("anthropic: HTTP transport failed: stream idle for %s with no bytes from the provider", m.streamIdleTimeout), Retryable: true}
	}
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return result, err
}

func protocol(message string) error {
	return &agent.RuntimeError{Code: "protocol_error", Message: "anthropic: " + message}
}
func invalidRequest(message string) error {
	return &agent.RuntimeError{Code: "model_request_invalid", Message: "anthropic: " + message}
}
func providerFailure(message string) error {
	return &agent.RuntimeError{Code: "provider_error", Message: "anthropic: " + message}
}
