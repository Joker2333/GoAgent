package openai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

const nonStreamOK = `{"id":"nonstream-1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`

func nonStreamFixture(t *testing.T, handler http.HandlerFunc, config NonStreamConfig) *NonStreamModel {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	config.BaseURL = s.URL + "/v1"
	if config.Model == "" {
		config.Model = "provider-model"
	}
	m, err := NewNonStream(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestNonStreamMappingAndExplicitOptions(t *testing.T) {
	parallel := false
	var posts atomic.Int32
	m := nonStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "Bearer fixture-key" || r.Header.Get("X-Client-Request-Id") != "attempt-test" {
			t.Error("unexpected HTTP request mapping")
		}
		var wire map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		for key, want := range map[string]string{"model": `"provider-model"`, "stream": "false", "n": "1", "max_completion_tokens": "1200", "reasoning": `{"effort":"low"}`, "parallel_tool_calls": "false"} {
			if string(wire[key]) != want {
				t.Errorf("%s = %s, want %s", key, wire[key], want)
			}
		}
		for _, key := range []string{"max_tokens", "stream_options", "temperature", "top_p"} {
			if _, exists := wire[key]; exists {
				t.Error("unexpected field", key)
			}
		}
		w.Header().Set("X-Request-Id", "header-id")
		fmt.Fprint(w, nonStreamOK)
	}, NonStreamConfig{APIKey: "fixture-key", MaxCompletionTokens: 1200, ReasoningEffort: "low", ParallelToolCalls: &parallel})
	parallel = true // Config is immutable even when its caller changes this pointer.
	req := request()
	req.Model, req.MaxOutputTokens = "main-routing-alias", 9999
	out, err := m.Generate(context.Background(), req, func(agent.ModelDelta) error { t.Error("nonstream emitted a delta"); return nil })
	if err != nil || !out.Complete || out.Text != "hello" || out.ProviderRequestID != "header-id" || out.Usage.Unknown || out.Metering != agent.MeteringSettled || len(out.RawUsage) == 0 || posts.Load() != 1 {
		t.Fatalf("out %+v, err %v, posts %d", out, err, posts.Load())
	}
	body, err := EncodeNonStreamRequest(request(), NonStreamConfig{Model: "provider"})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	json.Unmarshal(body, &wire)
	for _, key := range []string{"reasoning", "parallel_tool_calls", "max_tokens", "stream_options", "max_completion_tokens"} {
		if _, exists := wire[key]; exists {
			t.Error("option was not explicitly selected", key)
		}
	}
	for _, n := range []int{0, 20, 1200, 1300} {
		req := request()
		req.MaxOutputTokens = n
		body, err := EncodeNonStreamRequest(req, NonStreamConfig{Model: "provider", MaxCompletionTokens: 1200})
		if err != nil {
			t.Fatal(err)
		}
		var wire nonStreamRequest
		json.Unmarshal(body, &wire)
		want := n
		if n == 0 || n > 1200 {
			want = 1200
		}
		if wire.MaxCompletionTokens != want {
			t.Errorf("limit %d -> %d, want %d", n, wire.MaxCompletionTokens, want)
		}
	}
}

func TestNonStreamHistoryPairingAndArtifactRendering(t *testing.T) {
	call := agent.ToolCall{ID: "a", Name: "lookup", Arguments: json.RawMessage(`{"q":1}`)}
	req := request()
	req.Messages = []agent.Message{
		{Role: "user", Text: "question", Artifacts: []agent.Artifact{{ID: "file", ContentType: "text/plain", Size: 9}}},
		{Role: "assistant", ToolCalls: []agent.ToolCall{call}},
		{Role: "tool", ToolCallID: "a", JSON: json.RawMessage(`{"ok":true}`)},
	}
	body, err := EncodeNonStreamRequest(req, NonStreamConfig{Model: "provider"})
	if err != nil {
		t.Fatal(err)
	}
	var wire nonStreamRequest
	if json.Unmarshal(body, &wire) != nil || len(wire.Messages) != 3 || wire.Messages[1].Content != nil || wire.Messages[2].ToolCallID != "a" || !strings.Contains(*wire.Messages[0].Content, "artifact_reference") {
		t.Fatal("bad native history or artifact rendering")
	}
	if len(req.Messages[0].Artifacts) != 1 {
		t.Fatal("mutated caller history")
	}
	for name, messages := range map[string][]agent.Message{
		"orphan":           {{Role: "tool", ToolCallID: "a"}},
		"missing_result":   {{Role: "assistant", ToolCalls: []agent.ToolCall{call}}},
		"wrong_result":     {{Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "tool", ToolCallID: "b"}},
		"duplicate_result": {{Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "tool", ToolCallID: "a"}, {Role: "tool", ToolCallID: "a"}},
		"interrupted_pair": {{Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "user", Text: "interrupt"}, {Role: "tool", ToolCallID: "a"}},
		"reused_call_id":   {{Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "tool", ToolCallID: "a"}, {Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "tool", ToolCallID: "a"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := request()
			r.Messages = messages
			if _, err := EncodeNonStreamRequest(r, NonStreamConfig{Model: "provider"}); err == nil {
				t.Fatal("accepted malformed history")
			}
		})
	}
}

func TestDecodeNonStreamTerminalAndRawUsage(t *testing.T) {
	raw := `{"prompt_tokens":2,"completion_tokens":50,"prompt_tokens_details":{"cache_creation_input_tokens":114,"cache_read_input_tokens":1868,"cached_tokens":1868},"total_tokens":2034,"extra_evidence":9223372036854775808}`
	length := `{"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{"}}]}}],"usage":` + raw + `}`
	for _, tc := range []struct {
		name, body                string
		settled, complete, failed bool
	}{
		{"success", nonStreamOK, true, true, false},
		{"length", length, true, false, true},
		{"length_mismatch", strings.Replace(length, `"total_tokens":2034`, `"total_tokens":2035`, 1), false, false, true},
		{"length_missing_usage", `{"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}`, false, false, true},
		{"missing_terminal", strings.Replace(nonStreamOK, `"finish_reason":"stop",`, "", 1), false, false, true},
		{"null_finish", strings.Replace(nonStreamOK, `"finish_reason":"stop"`, `"finish_reason":null`, 1), false, false, true},
		{"refusal", strings.Replace(nonStreamOK, `"content":"hello"`, `"content":null,"refusal":"no"`, 1), true, false, true},
		{"filter", strings.Replace(nonStreamOK, `"finish_reason":"stop"`, `"finish_reason":"content_filter"`, 1), true, false, true},
		{"2xx_error", `{"error":{"code":"failure","message":"private diagnostic"},"usage":` + raw + `}`, false, false, true},
		{"missing_usage", `{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`, false, true, false},
		{"usage_mismatch", strings.Replace(nonStreamOK, `"total_tokens":10`, `"total_tokens":99`, 1), false, true, false},
		{"missing_index", strings.Replace(nonStreamOK, `"index":0,`, "", 1), false, false, true},
		{"bad_role", strings.Replace(nonStreamOK, `"role":"assistant"`, `"role":"tool"`, 1), false, false, true},
		{"truncated", nonStreamOK[:len(nonStreamOK)-1], false, false, true},
		{"trailing_document", nonStreamOK + `{}`, false, false, true},
		{"duplicate_key", strings.Replace(nonStreamOK, `"total_tokens":10`, `"total_tokens":10,"total_tokens":10`, 1), false, false, true},
		{"invalid_utf8", strings.Replace(nonStreamOK, "hello", "\xff", 1), false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := DecodeNonStreamResponse([]byte(tc.body))
			if (err != nil) != tc.failed || out.Complete != tc.complete || (out.Metering == agent.MeteringSettled) != tc.settled || out.Usage.Unknown == tc.settled || err != nil && len(out.Calls) != 0 {
				t.Fatalf("out %+v err %v", out, err)
			}
			if err != nil && strings.Contains(err.Error(), "private diagnostic") {
				t.Fatal("provider diagnostic leaked")
			}
			if tc.name == "length" {
				if out.Usage.InputTokens != 1984 || out.Usage.OutputTokens != 50 || string(out.RawUsage) != raw {
					t.Fatalf("cache/raw evidence changed: %+v", out)
				}
			}
		})
	}
}

type nonStreamRoundTrip func(*http.Request) (*http.Response, error)

func (f nonStreamRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNonStreamSinglePOSTAndNoRedirect(t *testing.T) {
	for _, status := range []int{200, 302, 307, 308, 401, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var posts atomic.Int32
			client := &http.Client{Transport: nonStreamRoundTrip(func(r *http.Request) (*http.Response, error) {
				posts.Add(1)
				if r.Method != "POST" || r.GetBody != nil {
					t.Error("POST is replayable")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://redirect.invalid"}}, Body: io.NopCloser(strings.NewReader(nonStreamOK)), Request: r}, nil
			})}
			m, err := NewNonStream(NonStreamConfig{BaseURL: "https://unused.invalid", Model: "provider", Client: client})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			out, err := m.Generate(context.Background(), request(), nil)
			if posts.Load() != 1 || (err == nil) != (status == 200) {
				t.Fatalf("posts %d, out %+v, err %v", posts.Load(), out, err)
			}
			if status != 200 && (out.Complete || len(out.Calls) > 0 || out.Metering != agent.MeteringUnknown || !out.Usage.Unknown || len(out.RawUsage) == 0) {
				t.Fatalf("non-2xx settled: %+v", out)
			}
			if client.CheckRedirect != nil {
				t.Fatal("caller client changed")
			}
		})
	}
	var posts atomic.Int32
	m := nonStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.Header().Set("Location", "/again")
		w.WriteHeader(307)
		fmt.Fprint(w, nonStreamOK)
	}, NonStreamConfig{})
	if _, err := m.Generate(context.Background(), request(), nil); err == nil || posts.Load() != 1 {
		t.Fatal("redirect followed")
	}
}

func TestNonStreamReadErrorsBoundsAndCancellation(t *testing.T) {
	for _, body := range []io.Reader{
		io.MultiReader(strings.NewReader(nonStreamOK), iotest.ErrReader(io.ErrUnexpectedEOF)),
		strings.NewReader(nonStreamOK[:len(nonStreamOK)-1]),
		strings.NewReader(strings.Repeat("x", NonStreamMaxBodyBytes+1)),
	} {
		m, err := NewNonStream(NonStreamConfig{Model: "provider", Client: &http.Client{Transport: nonStreamRoundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body), Request: r}, nil
		})}})
		if err != nil {
			t.Fatal(err)
		}
		out, err := m.Generate(context.Background(), request(), nil)
		m.Close()
		if err == nil || out.Complete || len(out.Calls) > 0 || !out.Usage.Unknown || out.Metering != agent.MeteringUnknown {
			t.Fatalf("read failure settled: %+v %v", out, err)
		}
	}
	var posts atomic.Int32
	m := nonStreamFixture(t, func(w http.ResponseWriter, r *http.Request) { posts.Add(1); fmt.Fprint(w, nonStreamOK) }, NonStreamConfig{})
	r := request()
	r.Messages[0].Text = strings.Repeat("x", NonStreamMaxBodyBytes)
	if _, err := m.Generate(context.Background(), r, nil); err == nil || posts.Load() != 0 {
		t.Fatal("oversized request sent")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Generate(ctx, request(), nil); !errors.Is(err, context.Canceled) || posts.Load() != 0 {
		t.Fatal("cancelled request sent")
	}
}

func TestNonStreamTLSHTTP11AndClientIsolation(t *testing.T) {
	var postCount atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			postCount.Add(1)
			if r.ProtoMajor != 1 || r.TLS != nil && r.TLS.NegotiatedProtocol != "" && r.TLS.NegotiatedProtocol != "http/1.1" {
				t.Errorf("unexpected protocol %s", r.Proto)
			}
		}
		fmt.Fprint(w, nonStreamOK)
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	m, err := NewNonStream(NonStreamConfig{BaseURL: s.URL, Model: "provider"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	tr := m.client.Transport.(*http.Transport)
	if tr.Proxy != nil || tr.TLSClientConfig.InsecureSkipVerify || tr.ForceAttemptHTTP2 || len(tr.TLSClientConfig.NextProtos) != 1 || tr.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatal("unsafe default transport")
	}
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	tr.TLSClientConfig.RootCAs = roots
	if _, err := m.Generate(context.Background(), request(), nil); err != nil {
		t.Fatal(err)
	}
	untrusted, err := NewNonStream(NonStreamConfig{BaseURL: s.URL, Model: "provider"})
	if err != nil {
		t.Fatal(err)
	}
	defer untrusted.Close()
	if _, err := untrusted.Generate(context.Background(), request(), nil); err == nil || strings.Contains(err.Error(), s.URL) {
		t.Fatal("certificate verification disabled or unsafe transport error")
	}
	// Exercise the Go 1.27 initialized-h2 cloning trap: the supplied transport is
	// actively initialized for h2 before constructing a separate HTTP/1 adapter.
	source := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots}}
	client := &http.Client{Transport: source}
	resp, err := client.Get(s.URL + "/warmup")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	defer source.CloseIdleConnections()
	copied, err := NewNonStream(NonStreamConfig{BaseURL: s.URL, Model: "provider", Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if copied.client.Transport == source || !source.ForceAttemptHTTP2 || client.CheckRedirect != nil {
		t.Fatal("caller transport mutated or retained")
	}
	if _, err := copied.Generate(context.Background(), request(), nil); err != nil || postCount.Load() != 2 {
		t.Fatalf("HTTP/1 attempt failed: %v posts %d", err, postCount.Load())
	}
	if _, err := NewNonStream(NonStreamConfig{Model: "provider", Client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}); err == nil {
		t.Fatal("accepted insecure TLS configuration")
	}
}

func TestNonStreamConfigAndConcurrentUse(t *testing.T) {
	for _, config := range []NonStreamConfig{
		{}, {Model: " "}, {Model: "p", MaxRetries: 1}, {Model: "p", MaxRetries: -1},
		{Model: "p", MaxCompletionTokens: -1}, {Model: "p", Timeout: -time.Second},
		{Model: "p", BaseURL: "https://user:pass@invalid"}, {Model: "p", APIKey: "x\r\ny"},
	} {
		if _, err := NewNonStream(config); err == nil {
			t.Fatal("accepted invalid nonstream config")
		}
	}
	m := nonStreamFixture(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, nonStreamOK) }, NonStreamConfig{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := m.Generate(context.Background(), request(), nil)
			if err != nil || !out.Complete || out.Metering != agent.MeteringSettled {
				t.Errorf("concurrent request: %+v %v", out, err)
			}
		}()
	}
	wg.Wait()
}

func TestSSETerminalMeteringAndCacheNormalization(t *testing.T) {
	raw := `{"prompt_tokens":2,"completion_tokens":50,"prompt_tokens_details":{"cache_creation_input_tokens":114,"cache_read_input_tokens":1868,"cached_tokens":1868},"total_tokens":2034}`
	base := chunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":"{"}}]}`, "length") + sse(`{"choices":[],"usage":`+raw+`}`)
	for _, done := range []bool{false, true} {
		stream := base
		if done {
			stream += sse("[DONE]")
		}
		out, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
		if err == nil || out.Complete || len(out.Calls) > 0 || (out.Metering == agent.MeteringSettled) != done || out.Usage.Unknown == done || out.Usage.InputTokens != 1984 || out.Usage.OutputTokens != 50 || string(out.RawUsage) != raw {
			t.Fatalf("done %v out %+v err %v", done, out, err)
		}
	}
}
