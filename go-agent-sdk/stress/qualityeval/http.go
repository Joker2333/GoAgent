package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type providerMetadata struct {
	HTTPStatus     int             `json:"http_status"`
	LatencyMS      float64         `json:"latency_ms"`
	FinishReason   string          `json:"finish_reason"`
	Usage          json.RawMessage `json:"usage"`
	UsageAvailable bool            `json:"usage_available"`
	FullResponse   string          `json:"full_response"`
	Output         string          `json:"output"`
	Fatal          bool            `json:"fatal"`
	Error          string          `json:"error,omitempty"`
}

// genericOpenAICompatible deliberately uses raw non-stream HTTP. There is exactly
// one POST per Generate call: no SDK/default retry loop, no streaming, no fallback
// model, and no redirects (which could otherwise disclose the Authorization header).
// Credentials and endpoint live only in memory, never in the report or CLI args.
type genericOpenAICompatible struct {
	client     *http.Client
	endpoint   string
	base       string
	key        string
	effort     string
	tokenParam string
	timeout    time.Duration
	metadata   providerMetadata
}

func newProvider(o options) (*genericOpenAICompatible, error) {
	key, base := os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_API_BASE")
	if key == "" || base == "" {
		return nil, fmt.Errorf("online mode requires OPENAI_API_KEY and OPENAI_API_BASE (values not logged)")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("OPENAI_API_BASE must be an http(s) URL without userinfo, query, or fragment (value not logged)")
	}
	endpoint := strings.TrimRight(base, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Do not pick up environment-provided proxy credentials; this benchmark never
	// stores or inspects proxy/environment configuration.
	transport.Proxy = nil
	// Disable HTTP/2's transparent REFUSED_STREAM replay. Combined with a nil
	// GetBody below, a POST body cannot be automatically replayed by Transport.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	// Some Go versions retain h2 in a cloned transport's ALPN configuration.
	// Disabling its handler alone can negotiate h2 and parse its frames as HTTP/1.
	// Explicitly advertise HTTP/1.1, without weakening certificate verification.
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return &genericOpenAICompatible{client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("redirect disabled") }}, endpoint: endpoint, base: strings.TrimRight(base, "/"), key: key, effort: o.ReasoningEffort, tokenParam: o.TokenParameter, timeout: o.RequestTimeout}, nil
}

func (p *genericOpenAICompatible) redact(s string) string {
	if p.key != "" {
		s = strings.ReplaceAll(s, p.key, "[REDACTED_API_KEY]")
	}
	if p.endpoint != "" {
		s = strings.ReplaceAll(s, p.endpoint, "[REDACTED_ENDPOINT]")
	}
	if p.base != "" {
		s = strings.ReplaceAll(s, p.base, "[REDACTED_BASE]")
	}
	return s
}

func (p *genericOpenAICompatible) Generate(ctx context.Context, r agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	// emit is intentionally unused: the evaluation exercises the non-stream path.
	p.metadata = providerMetadata{}
	start := time.Now()
	defer func() { p.metadata.LatencyMS = float64(time.Since(start).Microseconds()) / 1000 }()
	var out agent.ModelResponse
	out.Usage.Unknown = true
	messages, err := agent.RenderMessages(r.Messages)
	if err != nil {
		return out, err
	}
	wireMessages := []map[string]any{{"role": "system", "content": r.Instructions}}
	for _, m := range messages {
		if m.Role != "user" && m.Role != "assistant" && m.Role != "system" {
			return out, fmt.Errorf("unsupported compaction wire role %q", m.Role)
		}
		text := m.Text
		if len(m.JSON) > 0 {
			text += "\n" + string(m.JSON)
		}
		wireMessages = append(wireMessages, map[string]any{"role": m.Role, "content": text})
	}
	body := map[string]any{"model": r.Model, "messages": wireMessages, "stream": false, p.tokenParam: r.MaxOutputTokens}
	if p.effort != "omit" {
		body["reasoning"] = map[string]any{"effort": p.effort}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, p.endpoint, bytes.NewReader(b))
	if err != nil {
		return out, fmt.Errorf("cannot construct HTTP request")
	}
	req.GetBody = nil // no transport-level body replay, even before a response
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		// Avoid serializing net/http's URL-bearing errors or environment values.
		message := "HTTP request failed (network/TLS/redirect; endpoint not logged)"
		if requestCtx.Err() != nil {
			message = "HTTP request canceled or timed out: " + requestCtx.Err().Error()
		}
		p.metadata.Error = message
		return out, fmt.Errorf("%s", message)
	}
	defer resp.Body.Close()
	p.metadata.HTTPStatus = resp.StatusCode
	// These are small, capped completions. Read the full response so even failed
	// or malformed output remains inspectable, not silently discarded.
	raw, err := io.ReadAll(resp.Body)
	p.metadata.FullResponse = p.redact(string(raw))
	if err != nil {
		p.metadata.Error = "failed reading complete HTTP response"
		return out, fmt.Errorf("%s", p.metadata.Error)
	}
	var envelope struct {
		ID      string          `json:"id"`
		Error   json.RawMessage `json:"error"`
		Usage   json.RawMessage `json:"usage"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	decodeErr := json.Unmarshal(raw, &envelope)
	if len(envelope.Usage) > 0 && string(envelope.Usage) != "null" {
		p.metadata.Usage = json.RawMessage(p.redact(string(envelope.Usage)))
		var u struct {
			Prompt     *int64 `json:"prompt_tokens"`
			Completion *int64 `json:"completion_tokens"`
		}
		if json.Unmarshal(envelope.Usage, &u) == nil && u.Prompt != nil && u.Completion != nil && *u.Prompt >= 0 && *u.Completion >= 0 {
			out.Usage = agent.Usage{InputTokens: *u.Prompt, OutputTokens: *u.Completion}
			p.metadata.UsageAvailable = true
		}
	}
	out.ProviderRequestID = envelope.ID
	if len(envelope.Choices) > 0 {
		choice := envelope.Choices[0]
		p.metadata.FinishReason = choice.FinishReason
		out.Complete = choice.FinishReason == "stop"
		_ = json.Unmarshal(choice.Message.Content, &out.Text)
		out.Text = p.redact(out.Text)
		p.metadata.Output = out.Text
		for _, c := range choice.Message.ToolCalls {
			out.Calls = append(out.Calls, agent.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: json.RawMessage(c.Function.Arguments)})
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (len(envelope.Error) > 0 && string(envelope.Error) != "null") {
		p.metadata.Fatal = fatalProviderError(resp.StatusCode, string(raw))
		p.metadata.Error = fmt.Sprintf("provider error (HTTP %d); see full_response", resp.StatusCode)
		return out, fmt.Errorf("%s", p.metadata.Error)
	}
	if decodeErr != nil {
		p.metadata.Error = "response is not a JSON completion envelope"
		return out, fmt.Errorf("%s", p.metadata.Error)
	}
	if len(envelope.Choices) != 1 {
		p.metadata.Error = "expected exactly one completion choice"
		return out, fmt.Errorf("%s", p.metadata.Error)
	}
	return out, nil
}

func fatalProviderError(status int, body string) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusPaymentRequired {
		return true
	}
	s := strings.ToLower(body)
	for _, term := range []string{"credit", "quota", "insufficient balance", "unsupported", "model_not_found", "does not exist", "not supported", "invalid_api_key", "invalid session", "runtime is not ready", "blocked user", "exceeds single-call budget"} {
		if strings.Contains(s, term) {
			return true
		}
	}
	return false
}
