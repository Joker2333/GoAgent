package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func sse(payload string) string { return "data: " + payload + "\n\n" }

func chunk(delta, finish string) string {
	if finish == "" {
		finish = "null"
	} else {
		finish = fmt.Sprintf("%q", finish)
	}
	return sse(`{"id":"chatcmpl-test","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`)
}

func usage(input, output int64) string {
	return sse(fmt.Sprintf(`{"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`, input, output, input+output))
}

func fixtureModel(t *testing.T, stream string) *Model {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(server.Close)
	model, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

func request() agent.ModelRequest {
	return agent.ModelRequest{ID: "req-test", AttemptID: "attempt-test", Messages: []agent.Message{{Role: "user", Text: "hello"}}}
}

func TestGenerateTextUsageAndHeaders(t *testing.T) {
	var seen wireRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected endpoint: %s %s", r.Method, r.URL.Path)
		}
		for key, expected := range map[string]string{"Authorization": "Bearer fixture-key", "Accept": "text/event-stream", "Content-Type": "application/json", "X-Client-Request-Id": "attempt-test"} {
			if got := r.Header.Get(key); got != expected {
				t.Errorf("%s = %q, want %q", key, got, expected)
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&seen); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-Id", "provider-test")
		_, _ = io.WriteString(w, chunk(`{"role":"assistant","content":"hel"}`, "")+chunk(`{"content":"lo"}`, "stop")+usage(12, 2)+sse("[DONE]"))
	}))
	defer server.Close()
	model, err := New(Config{BaseURL: server.URL + "/v1/", APIKey: "fixture-key", Model: "default", Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	req := request()
	req.Model, req.Instructions, req.MaxOutputTokens = "override", "be useful", 50
	var deltas []string
	result, err := model.Generate(context.Background(), req, func(delta agent.ModelDelta) error {
		deltas = append(deltas, delta.Text)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Complete || result.Text != "hello" || result.ProviderRequestID != "provider-test" || len(result.Calls) != 0 || result.Usage != (agent.Usage{InputTokens: 12, OutputTokens: 2}) {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !reflect.DeepEqual(deltas, []string{"hel", "lo"}) {
		t.Fatalf("deltas: %v", deltas)
	}
	if seen.Model != "override" || !seen.Stream || !seen.StreamOptions.IncludeUsage || seen.N != 1 || seen.MaxTokens != 50 || len(seen.Messages) != 2 || seen.Messages[0].Role != "system" || *seen.Messages[0].Content != "be useful" {
		t.Fatalf("unexpected wire request: %+v", seen)
	}
}

func TestInterleavedCalls(t *testing.T) {
	stream := chunk(`{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"wea","arguments":"{\"city\":\""}},{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"id\":"}}]}`, "") +
		chunk(`{"content":"checking","tool_calls":[{"index":0,"id":"call_a","function":{"arguments":"42}"}},{"index":1,"function":{"name":"ther","arguments":"Paris\"}"}}]}`, "") +
		chunk(`{}`, "tool_calls") + usage(25, 8) + sse("[DONE]")
	model := fixtureModel(t, stream)
	result, err := model.Generate(context.Background(), request(), nil)
	if err != nil {
		t.Fatal(err)
	}
	expected := []agent.ToolCall{{ID: "call_a", Name: "lookup", Arguments: json.RawMessage(`{"id":42}`)}, {ID: "call_b", Name: "weather", Arguments: json.RawMessage(`{"city":"Paris"}`)}}
	if !result.Complete || result.Text != "checking" || !reflect.DeepEqual(result.Calls, expected) || result.Usage.Unknown || result.ProviderRequestID != "chatcmpl-test" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestRequestHistoryAndSchemas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var seen wireRequest
		if err := json.NewDecoder(r.Body).Decode(&seen); err != nil {
			t.Error(err)
			return
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("empty API key sent Authorization: %q", got)
		}
		if got := r.Header.Get("X-Client-Request-Id"); got != "req-test" {
			t.Errorf("request ID fallback = %q", got)
		}
		if len(seen.Messages) != 5 || seen.Messages[0].Role != "system" || seen.Messages[1].Role != "user" || *seen.Messages[1].Content != "question\n{\"x\":1}" {
			t.Errorf("bad history: %+v", seen.Messages)
			return
		}
		assistant := seen.Messages[2]
		if assistant.Role != "assistant" || assistant.Content != nil || len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call-1" || assistant.ToolCalls[0].Function.Arguments != `{"x":1}` || assistant.ToolCalls[0].Function.Name != "lookup" {
			t.Errorf("bad assistant: %+v", assistant)
		}
		tool := seen.Messages[3]
		if tool.Role != "tool" || tool.ToolCallID != "call-1" || *tool.Content != "found\n{\"ok\":true}" {
			t.Errorf("bad result: %+v", tool)
		}
		if len(seen.Tools) != 1 || seen.Tools[0].Type != "function" || seen.Tools[0].Function.Name != "lookup" || seen.Tools[0].Function.Description != "Look up an item" || string(seen.Tools[0].Function.Parameters) != `{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}` {
			t.Errorf("bad schema: %+v", seen.Tools)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"content":"ok"}`, "stop")+sse("[DONE]"))
	}))
	defer server.Close()
	model, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	req := request()
	req.AttemptID = ""
	req.Instructions = "instructions"
	req.Messages = []agent.Message{
		{Role: "user", Text: "question", JSON: json.RawMessage(`{"x":1}`)},
		{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "call-1", Name: "lookup", Arguments: json.RawMessage(`{"x":1}`)}}},
		{Role: "tool", ToolCallID: "call-1", Text: "found", JSON: json.RawMessage(`{"ok":true}`)},
		{Role: "developer", Text: "keep going"},
	}
	req.Tools = []agent.ToolSchema{{Name: "lookup", Version: "1", Description: "Look up an item", Schema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`)}}
	result, err := model.Generate(context.Background(), req, nil)
	if err != nil || !result.Complete || !result.Usage.Unknown {
		t.Fatalf("result %+v, err %v", result, err)
	}
}

func TestIncompleteAndMalformedStreams(t *testing.T) {
	call := `{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]}`
	cases := map[string]string{
		"empty":                        "",
		"EOF after text":               chunk(`{"content":"partial"}`, ""),
		"EOF after finish":             chunk(`{}`, "stop"),
		"premature DONE":               sse("[DONE]"),
		"DONE without finish":          chunk(`{"content":"partial"}`, "") + sse("[DONE]"),
		"unframed DONE":                chunk(`{}`, "stop") + "data: [DONE]\n",
		"unframed finish":              `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"invalid JSON":                 sse(`{"choices":`),
		"invalid UTF8":                 sse("{\"x\":\"\xff\"}"),
		"duplicate JSON key":           sse(`{"choices":[],"choices":[]}`),
		"array payload":                sse(`[]`),
		"null payload":                 sse(`null`),
		"missing choices":              sse(`{}`),
		"null choices":                 sse(`{"choices":null}`),
		"invalid choices":              sse(`{"choices":{}}`),
		"empty choices":                sse(`{"choices":[]}`),
		"missing choice index":         sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		"second choice":                sse(`{"choices":[{"index":1,"delta":{},"finish_reason":"stop"}]}`),
		"multiple choices":             sse(`{"choices":[{"index":0,"delta":{}},{"index":1,"delta":{}}]}`),
		"missing delta":                sse(`{"choices":[{"index":0,"finish_reason":"stop"}]}`),
		"null delta":                   sse(`{"choices":[{"index":0,"delta":null,"finish_reason":"stop"}]}`),
		"nonstring content":            chunk(`{"content":[{}]}`, "stop"),
		"wrong role":                   chunk(`{"role":"user"}`, "stop"),
		"refusal":                      chunk(`{"refusal":"no"}`, "stop"),
		"legacy function call":         chunk(`{"function_call":{"name":"f"}}`, "stop"),
		"length":                       chunk(`{"content":"partial"}`, "length"),
		"content filter":               chunk(`{}`, "content_filter"),
		"unknown finish":               chunk(`{}`, "future"),
		"empty finish":                 sse(`{"choices":[{"index":0,"delta":{},"finish_reason":""}]}`),
		"content after finish":         chunk(`{}`, "stop") + chunk(`{"content":"late"}`, ""),
		"second finish":                chunk(`{}`, "stop") + chunk(`{}`, "stop"),
		"call with stop":               chunk(call, "stop") + sse("[DONE]"),
		"tool finish without calls":    chunk(`{}`, "tool_calls") + sse("[DONE]"),
		"missing call ID":              chunk(`{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{}"}}]}`, "tool_calls") + sse("[DONE]"),
		"blank call ID":                chunk(`{"tool_calls":[{"index":0,"id":" ","function":{"name":"f","arguments":"{}"}}]}`, "tool_calls"),
		"missing call name":            chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"arguments":"{}"}}]}`, "tool_calls") + sse("[DONE]"),
		"missing call arguments":       chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"f"}}]}`, "tool_calls") + sse("[DONE]"),
		"invalid final call arguments": chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{"}}]}`, "tool_calls") + sse("[DONE]"),
		"missing call index":           chunk(`{"tool_calls":[{"id":"a","function":{"name":"f","arguments":"{}"}}]}`, "tool_calls"),
		"negative call index":          chunk(`{"tool_calls":[{"index":-1,"id":"a"}]}`, "tool_calls"),
		"oversized call index":         chunk(`{"tool_calls":[{"index":128,"id":"a"}]}`, "tool_calls"),
		"noncontiguous calls":          chunk(`{"tool_calls":[{"index":1,"id":"a","function":{"name":"f","arguments":"{}"}}]}`, "tool_calls") + sse("[DONE]"),
		"unsupported call type":        chunk(`{"tool_calls":[{"index":0,"id":"a","type":"other"}]}`, "tool_calls"),
		"changing ID":                  chunk(call, "") + chunk(`{"tool_calls":[{"index":0,"id":"b"}]}`, "tool_calls"),
		"duplicate ID":                 chunk(call, "") + chunk(`{"tool_calls":[{"index":1,"id":"a","function":{"name":"g","arguments":"{}"}}]}`, "tool_calls"),
		"changed completion ID":        chunk(`{}`, "") + sse(`{"id":"other","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		"nonstream object":             sse(`{"object":"chat.completion","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		"unknown event":                "event: custom\n" + chunk(`{}`, "stop"),
		"error event":                  "event: error\n" + sse(`{"message":"failed"}`),
		"provider error":               sse(`{"error":{"message":"failed"}}`),
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			model := fixtureModel(t, stream)
			result, err := model.Generate(context.Background(), request(), nil)
			if err == nil || result.Complete || len(result.Calls) != 0 || !result.Usage.Unknown {
				t.Fatalf("unsafe result %+v, err %v", result, err)
			}
		})
	}
}

func TestPartialErrorPreservesUsageAndText(t *testing.T) {
	stream := chunk(`{"content":"partial"}`, "") + usage(30, 7) + sse(`{"error":{"message":"failed"}}`)
	result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
	if err == nil || result.Complete || result.Text != "partial" || result.Usage != (agent.Usage{InputTokens: 30, OutputTokens: 7, Unknown: true}) || result.ProviderRequestID != "chatcmpl-test" {
		t.Fatalf("result %+v, err %v", result, err)
	}
	result, err = fixtureModel(t, chunk(`{"content":"partial"}`, "")+usage(30, 7)).Generate(context.Background(), request(), nil)
	if !errors.Is(err, agent.ErrStreamIncomplete) || result.Text != "partial" || result.Usage.InputTokens != 30 || result.Usage.OutputTokens != 7 || !result.Usage.Unknown {
		t.Fatalf("EOF result %+v, err %v", result, err)
	}
}

func TestUsageSnapshots(t *testing.T) {
	cases := []struct {
		name   string
		stream string
		want   agent.Usage
		bad    bool
	}{
		{"missing", "", agent.Usage{Unknown: true}, false},
		{"zero known", usage(0, 0), agent.Usage{}, false},
		{"snapshot not additive", usage(10, 2) + usage(10, 4), agent.Usage{InputTokens: 10, OutputTokens: 4}, false},
		{"repeated snapshot", usage(10, 2) + usage(10, 2), agent.Usage{InputTokens: 10, OutputTokens: 2}, false},
		{"input only", sse(`{"choices":[],"usage":{"prompt_tokens":10}}`), agent.Usage{InputTokens: 10, Unknown: true}, false},
		{"partial snapshots", sse(`{"choices":[],"usage":{"prompt_tokens":10}}`) + sse(`{"choices":[],"usage":{"completion_tokens":3}}`), agent.Usage{InputTokens: 10, OutputTokens: 3}, false},
		{"decrease", usage(10, 4) + usage(10, 2), agent.Usage{InputTokens: 10, OutputTokens: 4, Unknown: true}, true},
		{"negative with known input", sse(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":-1}}`), agent.Usage{InputTokens: 10, Unknown: true}, true},
		{"fractional", sse(`{"choices":[],"usage":{"prompt_tokens":1.5}}`), agent.Usage{Unknown: true}, true},
		{"overflow", sse(`{"choices":[],"usage":{"prompt_tokens":9223372036854775808}}`), agent.Usage{Unknown: true}, true},
		{"sum overflow", sse(`{"choices":[],"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`), agent.Usage{InputTokens: 9223372036854775807, Unknown: true}, true},
		{"total mismatch", sse(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":99}}`), agent.Usage{InputTokens: 10, OutputTokens: 2, Unknown: true}, true},
		{"malformed usage", sse(`{"choices":[],"usage":[]}`), agent.Usage{Unknown: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := chunk(`{"content":"ok"}`, "stop") + tc.stream + sse("[DONE]")
			result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
			if (err != nil) != tc.bad || result.Complete == tc.bad || result.Usage != tc.want {
				t.Fatalf("result %+v, err %v; want usage %+v bad %v", result, err, tc.want, tc.bad)
			}
		})
	}
}

func TestHTTPFailuresNotRetried(t *testing.T) {
	for _, status := range []int{301, 400, 401, 403, 408, 429, 500, 503, 599} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-Request-ID", "error-id")
				w.Header().Set("Retry-After", "0")
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"private failure"},"usage":{"prompt_tokens":6,"completion_tokens":1}}`)
			}))
			defer server.Close()
			client := server.Client()
			model, err := New(Config{BaseURL: server.URL, Model: "fixture", Client: client})
			if err != nil {
				t.Fatal(err)
			}
			result, err := model.Generate(context.Background(), request(), nil)
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != status || httpErr.Retryable != (status == 429 || status >= 500) || strings.Contains(err.Error(), "private") || result.ProviderRequestID != "error-id" || result.Complete || result.Usage != (agent.Usage{InputTokens: 6, OutputTokens: 1, Unknown: true}) || requests.Load() != 1 {
				t.Fatalf("result %+v, err %v, requests %d", result, err, requests.Load())
			}
			if client.CheckRedirect != nil {
				t.Fatal("caller client was modified")
			}
		})
	}
}

func TestRejectNonSSE(t *testing.T) {
	for _, contentType := range []string{"", "application/json", "text/plain", "text/event-stream; broken"} {
		t.Run(contentType, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = []string{contentType}
				_, _ = io.WriteString(w, chunk(`{}`, "stop")+sse("[DONE]"))
			}))
			defer server.Close()
			model, _ := New(Config{BaseURL: server.URL, Model: "fixture"})
			result, err := model.Generate(context.Background(), request(), nil)
			if err == nil || result.Complete || !result.Usage.Unknown {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
}

func TestContextAndCallback(t *testing.T) {
	t.Run("before request", func(t *testing.T) {
		var called atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called.Store(true) }))
		defer server.Close()
		model, _ := New(Config{BaseURL: server.URL, Model: "fixture"})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := model.Generate(ctx, request(), nil)
		if !errors.Is(err, context.Canceled) || called.Load() || result.Complete || !result.Usage.Unknown {
			t.Fatalf("result %+v, err %v, called %v", result, err, called.Load())
		}
	})
	t.Run("midstream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Request-Id", "cancel-id")
			_, _ = io.WriteString(w, usage(5, 1)+chunk(`{"content":"partial"}`, ""))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		model, _ := New(Config{BaseURL: server.URL, Model: "fixture"})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		result, err := model.Generate(ctx, request(), func(agent.ModelDelta) error { cancel(); return nil })
		if !errors.Is(err, context.Canceled) || result.Complete || result.Text != "partial" || result.ProviderRequestID != "cancel-id" || result.Usage != (agent.Usage{InputTokens: 5, OutputTokens: 1, Unknown: true}) {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("callback failure", func(t *testing.T) {
		model := fixtureModel(t, usage(5, 1)+chunk(`{"content":"partial"}`, "stop")+sse("[DONE]"))
		callbackErr := errors.New("stop display")
		result, err := model.Generate(context.Background(), request(), func(agent.ModelDelta) error { return callbackErr })
		if !errors.Is(err, callbackErr) || result.Complete || result.Text != "partial" || result.Usage != (agent.Usage{InputTokens: 5, OutputTokens: 1, Unknown: true}) {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("deadline while waiting", func(t *testing.T) {
		stop := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		}))
		defer server.Close()
		defer close(stop)
		model, _ := New(Config{BaseURL: server.URL, Model: "fixture"})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		result, err := model.Generate(ctx, request(), nil)
		if !errors.Is(err, context.DeadlineExceeded) || result.Complete || !result.Usage.Unknown {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
}

func TestSSEFraming(t *testing.T) {
	payload := `{"choices":[` + "\n" + `{"index":0,"delta":{"content":"你好"},"finish_reason":"stop"}]}`
	stream := "\xef\xbb\xbf: heartbeat\n\nid: 5\nretry: 10\nunknown: ignored\nevent: message\ndata: " + strings.ReplaceAll(payload, "\n", "\ndata: ") + "\n\n: ping\n\ndata: [DONE]\n\n"
	for _, separator := range []string{"\n", "\r\n", "\r"} {
		t.Run(fmt.Sprintf("%q", separator), func(t *testing.T) {
			result, err := fixtureModel(t, strings.ReplaceAll(stream, "\n", separator)).Generate(context.Background(), request(), nil)
			if err != nil || !result.Complete || result.Text != "你好" {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
}

func TestConfigValidation(t *testing.T) {
	for _, base := range []string{"localhost:8080/v1", "/v1", "ftp://host/v1", "https:///v1", "https://user:secret@host/v1", "https://host/v1?x=1", "https://host/v1?", "https://host/v1#x", "http://%"} {
		if _, err := New(Config{BaseURL: base}); err == nil {
			t.Errorf("accepted base URL %q", base)
		}
	}
	for _, retries := range []int{-1, 1, 100} {
		if _, err := New(Config{MaxRetries: retries}); err == nil {
			t.Errorf("accepted MaxRetries %d", retries)
		}
	}
	if _, err := New(Config{APIKey: "secret\r\nX: bad"}); err == nil {
		t.Error("accepted invalid API key")
	}
	model, err := New(Config{})
	if err != nil || model.endpoint != "https://api.openai.com/v1/chat/completions" {
		t.Fatalf("default model %+v, err %v", model, err)
	}
}

func TestInvalidRequestsNeverSent(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	model, _ := New(Config{BaseURL: server.URL, Model: "fixture"})
	cases := map[string]func(*agent.ModelRequest){
		"no messages":         func(r *agent.ModelRequest) { r.Messages = nil },
		"blank model":         func(r *agent.ModelRequest) { r.Model = " " },
		"negative max tokens": func(r *agent.ModelRequest) { r.MaxOutputTokens = -1 },
		"invalid schema":      func(r *agent.ModelRequest) { r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`{`)}} },
		"array schema":        func(r *agent.ModelRequest) { r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`[]`)}} },
		"null schema": func(r *agent.ModelRequest) {
			r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`null`)}}
		},
		"boolean schema": func(r *agent.ModelRequest) {
			r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`true`)}}
		},
		"duplicate schema key": func(r *agent.ModelRequest) {
			r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`{"type":"object","type":"array"}`)}}
		},
		"missing schema name": func(r *agent.ModelRequest) { r.Tools = []agent.ToolSchema{{Schema: json.RawMessage(`{}`)}} },
		"duplicate schema names": func(r *agent.ModelRequest) {
			r.Tools = []agent.ToolSchema{{Name: "f", Schema: json.RawMessage(`{}`)}, {Name: "f", Schema: json.RawMessage(`{}`)}}
		},
		"unknown role":         func(r *agent.ModelRequest) { r.Messages[0].Role = "other" },
		"invalid artifact":     func(r *agent.ModelRequest) { r.Messages[0].Artifacts = []agent.Artifact{{ID: ""}} },
		"invalid message JSON": func(r *agent.ModelRequest) { r.Messages[0].JSON = json.RawMessage(`{`) },
		"missing result ID":    func(r *agent.ModelRequest) { r.Messages = []agent.Message{{Role: "tool", Text: "ok"}} },
		"unexpected result ID": func(r *agent.ModelRequest) { r.Messages[0].ToolCallID = "a" },
		"user calls": func(r *agent.ModelRequest) {
			r.Messages[0].ToolCalls = []agent.ToolCall{{ID: "a", Name: "f", Arguments: json.RawMessage(`{}`)}}
		},
		"bad history args": func(r *agent.ModelRequest) {
			r.Messages = []agent.Message{{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "a", Name: "f", Arguments: json.RawMessage(`{`)}}}}
		},
		"duplicate history IDs": func(r *agent.ModelRequest) {
			r.Messages = []agent.Message{{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "a", Name: "f", Arguments: json.RawMessage(`{}`)}, {ID: "a", Name: "g", Arguments: json.RawMessage(`{}`)}}}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := request()
			mutate(&req)
			result, err := model.Generate(context.Background(), req, nil)
			if err == nil || result.Complete || !result.Usage.Unknown {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("sent %d invalid requests", requests.Load())
	}
}

func TestConcurrentUse(t *testing.T) {
	model := fixtureModel(t, chunk(`{"content":"ok"}`, "stop")+usage(2, 1)+sse("[DONE]"))
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := model.Generate(context.Background(), request(), nil)
			if err != nil || !result.Complete || result.Text != "ok" || result.Usage.Unknown {
				t.Errorf("result %+v, err %v", result, err)
			}
		}()
	}
	wg.Wait()
}
