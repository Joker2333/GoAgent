package openai

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// NonStreamMaxBodyBytes bounds both complete requests and decompressed responses.
const NonStreamMaxBodyBytes = 2 << 20

// NonStreamConfig opts into complete-JSON chat completions without changing New's
// SSE API. Model is the provider's model and is required; ModelRequest.Model is a
// routing alias and never overrides it. MaxCompletionTokens, when nonzero, is a
// default and ceiling for MaxOutputTokens. ReasoningEffort is omitted unless
// explicitly set (for example, "low"). ParallelToolCalls is omitted when nil;
// a pointer to false explicitly sends parallel_tool_calls=false.
//
// Timeout defaults to 60s. MaxRetries must be zero. A nil Client gets a private,
// TLS-verifying HTTP/1.1 transport without environment proxies. For a supplied
// *http.Transport we copy public settings into a fresh HTTP/1 transport, never
// cloning cached HTTP/2 state. A custom RoundTripper must enforce TLS verification
// and HTTP/1 itself and must not hide retries. The caller's client is not mutated.
// A cookie jar is deliberately not used. Close releases idle connections.
type NonStreamConfig struct {
	BaseURL, APIKey, Model string
	Client                 *http.Client
	Timeout                time.Duration
	MaxRetries             int
	MaxCompletionTokens    int
	ReasoningEffort        string
	ParallelToolCalls      *bool
}

// NonStreamModel implements agent.Model. Generate never invokes emit: neither
// partial text nor partial tool calls are executable or emitted.
type NonStreamModel struct {
	config   NonStreamConfig
	endpoint string
	client   *http.Client
}

var _ agent.Model = (*NonStreamModel)(nil)

func validateNonStreamConfig(cfg NonStreamConfig) error {
	if strings.TrimSpace(cfg.Model) == "" || cfg.MaxCompletionTokens < 0 || cfg.Timeout < 0 {
		return invalidRequest("provider model is required and token limit/timeout must not be negative")
	}
	if cfg.MaxRetries != 0 {
		return invalidRequest("MaxRetries must be zero; automatic retries are not supported")
	}
	if strings.ContainsAny(cfg.ReasoningEffort, "\r\n") {
		return invalidRequest("invalid reasoning effort")
	}
	return nil
}

// NewNonStream performs no network I/O and keeps New(Config) streaming by default.
func NewNonStream(cfg NonStreamConfig) (*NonStreamModel, error) {
	if err := validateNonStreamConfig(cfg); err != nil {
		return nil, err
	}
	base, err := New(Config{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Model: cfg.Model})
	if err != nil {
		return nil, err
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 60 * time.Second
	}
	client := http.Client{Timeout: cfg.Timeout}
	var source *http.Transport
	if cfg.Client != nil {
		client = *cfg.Client
		client.Jar = nil
		if client.Timeout == 0 {
			client.Timeout = cfg.Timeout
		}
		if cfg.Client.Transport != nil {
			var ok bool
			source, ok = cfg.Client.Transport.(*http.Transport)
			if !ok {
				client.Transport = cfg.Client.Transport
			}
		}
	}
	if cfg.Client == nil || cfg.Client.Transport == nil || source != nil {
		tr, err := nonStreamTransport(source, cfg.Timeout)
		if err != nil {
			return nil, err
		}
		client.Transport = tr
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cfg.ParallelToolCalls != nil {
		v := *cfg.ParallelToolCalls
		cfg.ParallelToolCalls = &v
	}
	return &NonStreamModel{config: cfg, endpoint: base.endpoint, client: &client}, nil
}

func nonStreamTransport(source *http.Transport, timeout time.Duration) (*http.Transport, error) {
	// Do not use DefaultTransport.Clone: Go 1.27 can retain initialized h2 state.
	tr := &http.Transport{
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second,
		MaxIdleConns: 8, MaxIdleConnsPerHost: 4,
		ResponseHeaderTimeout: timeout, MaxResponseHeaderBytes: 64 << 10,
	}
	if source != nil {
		// Only copy exported, protocol-independent settings, never connection pools,
		// Protocols/HTTP2 configuration or TLSNextProto callbacks.
		tr.Proxy, tr.OnProxyConnectResponse = source.Proxy, source.OnProxyConnectResponse
		tr.DialContext, tr.Dial = source.DialContext, source.Dial
		if source.DialTLS != nil || source.DialTLSContext != nil {
			return nil, invalidRequest("custom TLS dialers must be supplied as a TLS-verifying HTTP/1 RoundTripper")
		}
		tr.DisableKeepAlives, tr.DisableCompression = source.DisableKeepAlives, source.DisableCompression
		tr.MaxIdleConns, tr.MaxIdleConnsPerHost = source.MaxIdleConns, source.MaxIdleConnsPerHost
		tr.MaxConnsPerHost, tr.IdleConnTimeout = source.MaxConnsPerHost, source.IdleConnTimeout
		tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout = source.TLSHandshakeTimeout, source.ResponseHeaderTimeout
		tr.ExpectContinueTimeout, tr.MaxResponseHeaderBytes = source.ExpectContinueTimeout, source.MaxResponseHeaderBytes
		tr.ProxyConnectHeader, tr.GetProxyConnectHeader = source.ProxyConnectHeader.Clone(), source.GetProxyConnectHeader
		tr.WriteBufferSize, tr.ReadBufferSize = source.WriteBufferSize, source.ReadBufferSize
		if source.TLSClientConfig != nil {
			tr.TLSClientConfig = source.TLSClientConfig.Clone()
		}
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		return nil, invalidRequest("TLS certificate verification cannot be disabled")
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return tr, nil
}

// Close only closes idle connections; it does not cancel an in-flight attempt.
func (m *NonStreamModel) Close() error {
	m.client.CloseIdleConnections()
	return nil
}

type nonStreamRequest struct {
	Model               string        `json:"model"`
	Messages            []wireMessage `json:"messages"`
	Tools               []wireTool    `json:"tools,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Reasoning           *struct {
		Effort string `json:"effort"`
	} `json:"reasoning,omitempty"`
	ParallelToolCalls *bool `json:"parallel_tool_calls,omitempty"`
	Stream            bool  `json:"stream"`
	N                 int   `json:"n"`
}

// EncodeNonStreamRequest is the same bounded encoder used by NewNonStream. It is
// exported for wrappers that need their own transport/trace policy. cfg.Model is
// always the provider model. It validates complete native tool-call/result pairs.
func EncodeNonStreamRequest(req agent.ModelRequest, cfg NonStreamConfig) ([]byte, error) {
	if err := validateNonStreamConfig(cfg); err != nil {
		return nil, err
	}
	if req.MaxOutputTokens < 0 {
		return nil, invalidRequest("MaxOutputTokens cannot be negative")
	}
	if err := validateNonStreamHistory(req.Messages); err != nil {
		return nil, err
	}
	// Validate before RenderMessages' generic clone, so malformed RawMessages
	// cannot be silently dropped during cloning.
	for _, msg := range req.Messages {
		if len(msg.JSON) > 0 && !validJSON(msg.JSON) {
			return nil, invalidRequest("invalid message JSON")
		}
		for _, call := range msg.ToolCalls {
			if !validJSON(call.Arguments) {
				return nil, invalidRequest("invalid history tool-call arguments")
			}
		}
	}
	messages, err := agent.RenderMessages(req.Messages)
	if err != nil {
		return nil, invalidRequest("invalid artifact reference")
	}
	req.Messages, req.Model = messages, cfg.Model
	if cfg.MaxCompletionTokens > 0 && (req.MaxOutputTokens == 0 || req.MaxOutputTokens > cfg.MaxCompletionTokens) {
		req.MaxOutputTokens = cfg.MaxCompletionTokens
	}
	builder := Model{model: cfg.Model}
	body, err := builder.requestBody(req)
	if err != nil {
		return nil, err
	}
	var common wireRequest
	if json.Unmarshal(body, &common) != nil {
		return nil, invalidRequest("cannot encode request JSON")
	}
	w := nonStreamRequest{Model: common.Model, Messages: common.Messages, Tools: common.Tools,
		MaxCompletionTokens: common.MaxTokens, N: 1, ParallelToolCalls: cfg.ParallelToolCalls}
	if cfg.ReasoningEffort != "" {
		w.Reasoning = &struct {
			Effort string `json:"effort"`
		}{Effort: cfg.ReasoningEffort}
	}
	body, err = json.Marshal(w)
	if err != nil || len(body) > NonStreamMaxBodyBytes {
		return nil, invalidRequest("request cannot be encoded within 2 MiB")
	}
	return body, nil
}

func validateNonStreamHistory(messages []agent.Message) error {
	pending, seen := map[string]bool{}, map[string]bool{}
	for _, message := range messages {
		if message.Role == "tool" {
			if !pending[message.ToolCallID] {
				return invalidRequest("orphan or duplicate tool result")
			}
			delete(pending, message.ToolCallID)
			continue
		}
		if len(pending) != 0 {
			return invalidRequest("tool results must follow their assistant calls")
		}
		for _, call := range message.ToolCalls {
			if strings.TrimSpace(call.ID) == "" || seen[call.ID] {
				return invalidRequest("duplicate or empty history tool-call ID")
			}
			seen[call.ID], pending[call.ID] = true, true
		}
	}
	if len(pending) != 0 {
		return invalidRequest("history contains tool calls without results")
	}
	return nil
}

// Generate performs exactly one non-replayable POST, without redirects/retries.
// Only a bounded complete JSON response can settle metering. A length/refusal
// terminal is an error with Complete=false and no Calls, independently of usage.
func (m *NonStreamModel) Generate(ctx context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (out agent.ModelResponse, err error) {
	out.Usage.Unknown, out.Metering = true, agent.MeteringUnknown
	if err := ctx.Err(); err != nil {
		return out, err
	}
	body, err := EncodeNonStreamRequest(req, m.config)
	if err != nil {
		return out, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(body))
	if err != nil {
		return out, invalidRequest("cannot create HTTP request")
	}
	hreq.GetBody = nil // net/http must not replay this POST on a stale connection.
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	if m.config.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+m.config.APIKey)
	}
	clientID := req.AttemptID
	if clientID == "" {
		clientID = string(req.ID)
	}
	if clientID != "" {
		hreq.Header.Set("X-Client-Request-Id", clientID)
	}
	resp, err := m.client.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, &agent.RuntimeError{Code: "provider_error", Message: "openai: HTTP transport failed"}
	}
	defer resp.Body.Close()
	providerID := resp.Header.Get("X-Request-Id")
	if providerID == "" {
		providerID = resp.Header.Get("Request-Id")
	}
	out.ProviderRequestID = providerID
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, NonStreamMaxBodyBytes+1))
	if len(data) > NonStreamMaxBodyBytes {
		return out, protocol("response exceeds 2 MiB")
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// Even syntactically valid JSON followed by a read error is not terminal.
		partial, _ := DecodeNonStreamResponse(data)
		out.Usage, out.RawUsage = partial.Usage, partial.RawUsage
		out.Usage.Unknown = true
		return out, fmt.Errorf("openai: %w: response read failed", agent.ErrStreamIncomplete)
	}
	out, err = DecodeNonStreamResponse(data)
	if providerID != "" {
		out.ProviderRequestID = providerID
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Complete, out.Calls, out.Usage.Unknown, out.Metering = false, nil, true, agent.MeteringUnknown
		var env struct {
			Error json.RawMessage `json:"error"`
		}
		if validJSON(data) && json.Unmarshal(data, &env) == nil && contextWindowExceeded(env.Error) {
			return out, contextWindowError()
		}
		return out, &HTTPError{StatusCode: resp.StatusCode, ProviderRequestID: out.ProviderRequestID,
			Retryable: resp.StatusCode == 429 || resp.StatusCode >= 500 && resp.StatusCode <= 599}
	}
	if ctx.Err() != nil {
		out.Complete, out.Calls, out.Usage.Unknown, out.Metering = false, nil, true, agent.MeteringUnknown
		return out, ctx.Err()
	}
	return out, err
}

type nonStreamChoice struct {
	Index   *int            `json:"index"`
	Finish  string          `json:"finish_reason"`
	Message json.RawMessage `json:"message"`
}

// DecodeNonStreamResponse validates one complete, bounded JSON chat completion.
// It preserves RawUsage and all individually valid counters even on errors.
// MeteringSettled asserts a recognized protocol terminal plus consistent usage,
// not content success: length/content_filter/refusal can settle without Calls.
// HTTP wrappers must clear this assertion on non-2xx, cancellation or read errors.
func DecodeNonStreamResponse(data []byte) (out agent.ModelResponse, err error) {
	out.Usage.Unknown, out.Metering = true, agent.MeteringUnknown
	defer func() {
		if err != nil {
			out.Complete, out.Calls = false, nil
			if out.Metering != agent.MeteringSettled {
				out.Usage.Unknown = true
			}
		}
	}()
	if len(data) > NonStreamMaxBodyBytes || !validJSON(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return out, protocol("expected bounded complete JSON object")
	}
	var env struct {
		ID      json.RawMessage `json:"id"`
		Object  json.RawMessage `json:"object"`
		Error   json.RawMessage `json:"error"`
		Usage   json.RawMessage `json:"usage"`
		Choices json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &env) != nil {
		return out, protocol("malformed response envelope")
	}
	out.RawUsage = append(json.RawMessage(nil), env.Usage...)
	out.Usage = NormalizeUsage(env.Usage)
	if present(env.ID) {
		if json.Unmarshal(env.ID, &out.ProviderRequestID) != nil || strings.TrimSpace(out.ProviderRequestID) == "" || len(out.ProviderRequestID) > maxIdentityBytes {
			out.ProviderRequestID = ""
			return out, protocol("invalid response ID")
		}
	}
	if present(env.Error) {
		if contextWindowExceeded(env.Error) {
			return out, contextWindowError()
		}
		return out, &agent.RuntimeError{Code: "provider_error", Message: "openai: provider returned an error"}
	}
	if present(env.Object) {
		var object string
		if json.Unmarshal(env.Object, &object) != nil || object != "chat.completion" {
			return out, protocol("expected a chat completion")
		}
	}
	var choices []nonStreamChoice
	if json.Unmarshal(env.Choices, &choices) != nil || len(choices) != 1 || choices[0].Index == nil || *choices[0].Index != 0 {
		return out, protocol("expected one complete JSON choice at index zero")
	}
	choice := choices[0]
	var message struct {
		Role         string          `json:"role"`
		Content      *string         `json:"content"`
		Refusal      *string         `json:"refusal"`
		ToolCalls    json.RawMessage `json:"tool_calls"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	if json.Unmarshal(choice.Message, &message) != nil || message.Role != "assistant" {
		return out, protocol("expected assistant response")
	}
	if choice.Finish != "stop" && choice.Finish != "tool_calls" && choice.Finish != "length" && choice.Finish != "content_filter" {
		return out, protocol("unsuccessful or missing finish reason")
	}
	if present(message.FunctionCall) {
		return out, protocol("legacy function_call responses are unsupported")
	}
	var calls []wireCall
	if present(message.ToolCalls) && json.Unmarshal(message.ToolCalls, &calls) != nil {
		return out, protocol("invalid native tool calls")
	}
	settle := func() {
		if !out.Usage.Unknown {
			out.Metering = agent.MeteringSettled
		}
	}
	if choice.Finish == "length" || choice.Finish == "content_filter" || message.Refusal != nil && *message.Refusal != "" {
		// A length terminal often contains incomplete function arguments. Do not
		// parse or publish them, but complete usage can independently be settled.
		settle()
		re := &agent.RuntimeError{Code: "provider_error", Message: "openai: response terminated without successful content"}
		if choice.Finish == "length" && message.Content != nil {
			re.Partial = *message.Content // hosts may stitch a continuation
		}
		return out, re
	}
	if len(calls) > maxCalls || choice.Finish == "tool_calls" && len(calls) == 0 || choice.Finish == "stop" && len(calls) != 0 {
		return out, protocol("finish reason does not match native tool calls")
	}
	ids := make(map[string]bool)
	for index, call := range calls {
		if call.Type != "function" || strings.TrimSpace(call.Function.Name) == "" || len(call.Function.Name) > maxIdentityBytes || !validJSON([]byte(call.Function.Arguments)) {
			return out, protocol("invalid native tool call")
		}
		id := strings.TrimSpace(call.ID)
		// A missing, oversized or repeated id is repaired rather than
		// refused: it only pairs a call with its result inside this one
		// conversation, and both ends are written here. See stream.go.
		for n := 0; id == "" || len(id) > maxIdentityBytes || ids[id]; n++ {
			id = fmt.Sprintf("gen-%d", index)
			if n > 0 {
				id = fmt.Sprintf("%s-%d", id, n)
			}
		}
		ids[id] = true
		out.Calls = append(out.Calls, agent.ToolCall{ID: id, Name: call.Function.Name, Arguments: json.RawMessage(call.Function.Arguments)})
	}
	if message.Content != nil {
		out.Text = *message.Content
	}
	out.Complete = true
	settle()
	return out, nil
}
