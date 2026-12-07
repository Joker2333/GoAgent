package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestHTTPStatusNoRetryAndRedaction(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Request-Id", "provider-trace")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"secret-body test-key"},"usage":{"input_tokens":7,"cache_read_input_tokens":3,"output_tokens":2}}`)
			}))
			defer srv.Close()
			m, _ := New(Config{BaseURL: srv.URL, APIKey: "test-key", Model: "model"})
			res, err := m.Generate(context.Background(), testRequest(), nil)
			var he *HTTPError
			if !errors.As(err, &he) || he.StatusCode != status || he.ProviderRequestID != "provider-trace" || he.Retryable != (status == 429 || status >= 500) || calls.Load() != 1 {
				t.Fatalf("%+v %v %d", res, err, calls.Load())
			}
			if strings.Contains(err.Error(), "secret-body") || strings.Contains(err.Error(), "test-key") || res.Complete || res.Calls != nil || !res.Usage.Unknown || res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 2 {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestRedirectDisabledAndClientNotMutated(t *testing.T) {
	var originCalls, targetCalls, policyCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		t.Error("API key could be leaked by redirect")
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := origin.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { policyCalls.Add(1); return nil }
	m, _ := New(Config{BaseURL: origin.URL, APIKey: "secret", Model: "model", Client: client})
	res, err := m.Generate(context.Background(), testRequest(), nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != 307 || originCalls.Load() != 1 || targetCalls.Load() != 0 || policyCalls.Load() != 0 || res.Complete {
		t.Fatalf("%+v %v", res, err)
	}
	if err := client.CheckRedirect(nil, nil); err != nil || policyCalls.Load() != 1 {
		t.Fatal("caller client policy was mutated")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestTransportErrorSanitizedAndContext(t *testing.T) {
	sentinel := errors.New("test-key secret transport diagnostic")
	var attempts atomic.Int32
	m, _ := New(Config{BaseURL: "https://example.invalid/v1", Model: "model", Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { attempts.Add(1); return nil, sentinel })}})
	res, err := m.Generate(context.Background(), testRequest(), nil)
	if !errors.Is(err, sentinel) || strings.Contains(err.Error(), "test-key") || attempts.Load() != 1 || res.Complete || !res.Usage.Unknown {
		t.Fatalf("%+v %v", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err = m.Generate(ctx, testRequest(), nil)
	if !errors.Is(err, context.Canceled) || attempts.Load() != 1 || res.Complete {
		t.Fatalf("%+v %v", res, err)
	}
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	_, err = m.Generate(deadlineCtx, testRequest(), nil)
	if !errors.Is(err, context.DeadlineExceeded) || attempts.Load() != 1 {
		t.Fatal(err)
	}
}

func TestContentTypeRequired(t *testing.T) {
	for _, contentType := range []string{"", "application/json", "text/plain", "invalid;="} {
		t.Run(contentType, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = []string{contentType}
				_, _ = io.WriteString(w, finalStream("ok"))
			}))
			defer srv.Close()
			m, _ := New(Config{BaseURL: srv.URL, Model: "model"})
			res, err := m.Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || !res.Usage.Unknown {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestEnginePublicAPIFullParallelToolLoop(t *testing.T) {
	var requests, executions, authorizations atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		var req wireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			if len(req.Tools) != 1 || req.Tools[0].Name != "echo" {
				t.Errorf("tools missing from engine request: %+v", req.Tools)
			}
			_, _ = io.WriteString(w, startEvent(`{"input_tokens":10,"output_tokens":0}`)+textEvents(0, `display only: {"name":"echo","arguments":{"value":99}}`)+
				toolEvents(1, "call-one", "echo", `{"value":1}`)+toolEvents(2, "call-two", "echo", `{"value":2}`)+deltaEvent("tool_use", `{"output_tokens":8}`)+stopEvent())
		case 2:
			var assistant, results *wireMessage
			for i := range req.Messages {
				msg := &req.Messages[i]
				if msg.Role == "assistant" {
					assistant = msg
				}
				for _, b := range msg.Content {
					if b.Type == "tool_result" {
						results = msg
					}
				}
			}
			if assistant == nil || results == nil || len(assistant.Content) != 3 || len(results.Content) != 2 || results.Role != "user" {
				t.Errorf("incomplete tool loop history: %+v", req.Messages)
			} else {
				ids := map[string]bool{}
				for _, b := range results.Content {
					ids[b.ToolUseID] = true
					if b.Content == nil || !strings.Contains(*b.Content, "[artifact_manifest]") || !strings.Contains(*b.Content, "echoed") {
						t.Errorf("missing result metadata/JSON: %+v", b)
					}
				}
				if !ids["call-one"] || !ids["call-two"] {
					t.Error(ids)
				}
			}
			_, _ = io.WriteString(w, finalStream("all done"))
		default:
			t.Errorf("unexpected model attempt %d", n)
			_, _ = io.WriteString(w, finalStream("unexpected"))
		}
	}))
	defer srv.Close()
	model, _ := New(Config{BaseURL: srv.URL, Model: "claude-provider"})
	store := agent.NewMemoryStore()
	tool := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "echo", Version: "1", Description: "echo a number", Effect: agent.ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`)},
		Func: func(_ context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
			executions.Add(1)
			var v struct {
				Value int `json:"value"`
			}
			if err := json.Unmarshal(x.Arguments, &v); err != nil || v.Value < 1 || v.Value > 2 {
				return agent.ToolResult{}, fmt.Errorf("bad trusted tool input")
			}
			return agent.ToolResult{Text: "echoed", JSON: json.RawMessage(fmt.Sprintf(`{"echoed":%d}`, v.Value)), Artifacts: []agent.Artifact{{ID: fmt.Sprintf("opaque-%d", v.Value), Scope: agent.Scope{Namespace: "test", Subject: "alice"}, Size: 0, ContentType: "text/plain"}}}, nil
		}}
	engine, err := agent.NewEngine(agent.EngineConfig{Store: store, Models: map[string]agent.Model{"claude": model}, Tools: []agent.Tool{tool}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		authorizations.Add(1)
		return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "test"}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := engine.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := engine.Register(agent.AgentDefinition{ID: "anthropic-test", Version: "1", Model: "claude", Tools: []agent.ToolRef{{Name: "echo", Version: "1"}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := engine.OpenSession(ctx, agent.SessionSpec{Scope: agent.Scope{Namespace: "test", Subject: "alice"}, AgentID: "anthropic-test", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := session.Run(ctx, agent.Input{ID: "input", Goal: "use two native tool calls then answer", Budget: agent.Budget{ModelRequests: 3, ToolOperations: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if boundary.Run.State != agent.Completed || boundary.Run.Result.Text != "all done" || requests.Load() != 2 || executions.Load() != 2 || authorizations.Load() < 2 || len(boundary.Run.Operations) != 2 {
		t.Fatalf("state=%s reason=%s result=%+v req=%d execute=%d auth=%d ops=%v", boundary.Run.State, boundary.Run.Reason, boundary.Run.Result, requests.Load(), executions.Load(), authorizations.Load(), boundary.Run.Operations)
	}
	if boundary.Run.Counters.Usage.Unknown || boundary.Run.Counters.Usage.InputTokens != 20 || boundary.Run.Counters.Usage.OutputTokens != 12 {
		t.Fatalf("usage: %+v", boundary.Run.Counters.Usage)
	}
}

func TestConcurrentGenerate(t *testing.T) {
	m := modelForStream(t, finalStream("independent"))
	const concurrency = 16
	done := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			res, err := m.Generate(context.Background(), testRequest(), nil)
			if err == nil && (!res.Complete || res.Text != "independent" || res.Usage.InputTokens != 10) {
				err = fmt.Errorf("bad independent result: %+v", res)
			}
			done <- err
		}()
	}
	for i := 0; i < concurrency; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
