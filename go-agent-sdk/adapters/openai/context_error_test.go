package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestHTTPContextWindowClassification(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		body          string
		contextWindow bool
	}{
		{"structured code", 400, `{"error":{"code":"context_length_exceeded","message":"private diagnostics"},"usage":{"prompt_tokens":16,"completion_tokens":2}}`, true},
		{"message only", 400, `{"error":{"message":"context_length_exceeded"}}`, false},
		{"type only", 400, `{"error":{"type":"context_length_exceeded"}}`, false},
		{"wrong code", 400, `{"error":{"code":"invalid_request_error","message":"maximum context length exceeded"}}`, false},
		{"case mismatch", 400, `{"error":{"code":"CONTEXT_LENGTH_EXCEEDED"}}`, false},
		{"unstructured root", 400, `{"code":"context_length_exceeded"}`, false},
		{"numeric code", 400, `{"error":{"code":400}}`, false},
		{"nested elsewhere", 400, `{"metadata":{"error":{"code":"context_length_exceeded"}}}`, false},
		{"duplicate key", 400, `{"error":{"code":"rate_limit","code":"context_length_exceeded"}}`, false},
		{"malformed", 400, `{"error":{"code":"context_length_exceeded"}`, false},
		{"rate limited", 429, `{"error":{"code":"rate_limit_exceeded","message":"context_length_exceeded"}}`, false},
		{"server failure", 503, `{"error":{"message":"context_length_exceeded"}}`, false},
		{"oversized body", 400, `{"error":{"code":"context_length_exceeded","message":"` + strings.Repeat("x", maxErrorBodyBytes) + `"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-Request-ID", "error-provider-id")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			model, _ := New(Config{BaseURL: server.URL, Model: "fixture", Client: server.Client()})
			result, err := model.Generate(context.Background(), request(), nil)
			var runtimeErr *agent.RuntimeError
			classified := errors.As(err, &runtimeErr) && runtimeErr.Code == "context_window_exceeded"
			if err == nil || classified != tc.contextWindow || result.Complete || len(result.Calls) != 0 || !result.Usage.Unknown || requests.Load() != 1 || result.ProviderRequestID != "error-provider-id" || strings.Contains(err.Error(), "private diagnostics") {
				t.Fatalf("result %+v, err %v, requests %d", result, err, requests.Load())
			}
			if tc.contextWindow {
				if runtimeErr.Retryable || result.Usage != (agent.Usage{InputTokens: 16, OutputTokens: 2, Unknown: true}) {
					t.Fatalf("context classification lost known usage or authorized retry: %+v %v", result, err)
				}
			} else {
				var httpErr *HTTPError
				if !errors.As(err, &httpErr) || httpErr.StatusCode != tc.status {
					t.Fatalf("lost HTTP classification: %v", err)
				}
			}
		})
	}
}

func TestSSEContextWindowClassificationPreservesKnownUsage(t *testing.T) {
	cases := []struct {
		name          string
		suffix        string
		contextWindow bool
	}{
		{"structured code", sse(`{"error":{"code":"context_length_exceeded","message":"private diagnostics"}}`), true},
		{"error event structured code", "event: error\n" + sse(`{"error":{"code":"context_length_exceeded"}}`), true},
		{"message only", sse(`{"error":{"message":"context_length_exceeded"}}`), false},
		{"unstructured error event", "event: error\n" + sse(`{"message":"context_length_exceeded"}`), false},
		{"wrong code", sse(`{"error":{"code":"rate_limit_exceeded"}}`), false},
		{"duplicate code", sse(`{"error":{"code":"invalid","code":"context_length_exceeded"}}`), false},
		{"length finish", chunk(`{}`, "length"), false},
		{"EOF", "", false},
		{"malformed", sse(`{"error":{"code":"context_length_exceeded"}`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := chunk(`{"content":"partial","tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"f","arguments":"{}"}}]}`, "") + usage(23, 4) + tc.suffix
			result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
			var runtimeErr *agent.RuntimeError
			classified := errors.As(err, &runtimeErr) && runtimeErr.Code == "context_window_exceeded"
			if err == nil || classified != tc.contextWindow || result.Complete || len(result.Calls) != 0 || result.Text != "partial" || result.Usage != (agent.Usage{InputTokens: 23, OutputTokens: 4, Unknown: true}) || strings.Contains(err.Error(), "private diagnostics") {
				t.Fatalf("unsafe result %+v, err %v", result, err)
			}
		})
	}
}
