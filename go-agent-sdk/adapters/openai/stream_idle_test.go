package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// A gateway that accepted the request, streamed a prefix and then went
// silent used to hold the run until the request deadline; every retry paid
// the full wait. With an idle bound the attempt ends as soon as the stream
// is provably stuck and is reported as a retryable provider failure.
func TestStreamIdleTimeoutEndsASilentGatewayAsRetryable(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"role":"assistant","content":"hel"}`, ""))
		w.(http.Flusher).Flush()
		select { // silent from here on
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	model, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client(), StreamIdleTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	result, err := model.Generate(context.Background(), request(), nil)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle stream took %s; the idle bound did not end it", elapsed)
	}
	var re *agent.RuntimeError
	if !errors.As(err, &re) || re.Code != "provider_error" || !re.Retryable || !strings.Contains(re.Message, "stream idle") {
		t.Fatalf("expected a retryable idle provider error, got %v", err)
	}
	if result.Complete || len(result.Calls) != 0 {
		t.Fatalf("a cut stream must not leave a completed result: %+v", result)
	}
}

// Tokens that keep arriving re-arm the timer: a slow but live stream is
// completed, never cut, even when the whole response lasts several times
// the idle bound.
func TestStreamIdleTimeoutKeepsASlowButActiveStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, text := range []string{"a", "b", "c", "d"} {
			if _, err := io.WriteString(w, chunk(`{"content":`+`"`+text+`"}`, "")); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-time.After(60 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, chunk(`{}`, "stop")+usage(3, 4)+sse("[DONE]"))
	}))
	t.Cleanup(server.Close)
	model, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client(), StreamIdleTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	result, err := model.Generate(context.Background(), request(), nil)
	if err != nil || !result.Complete || result.Text != "abcd" {
		t.Fatalf("active stream must complete: %+v %v", result, err)
	}
}

// Without the bound (the default) the adapter behaves exactly as before:
// the silent stream runs into the caller's deadline and reports that.
func TestStreamIdleTimeoutZeroKeepsDeadlineBehaviour(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"role":"assistant","content":"hel"}`, ""))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	model, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_, err = model.Generate(ctx, request(), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("without an idle bound the caller's deadline decides: %v", err)
	}
	if _, err := New(Config{BaseURL: server.URL, Model: "fixture", StreamIdleTimeout: -time.Second}); err == nil {
		t.Fatal("a negative idle bound must be rejected")
	}
}
