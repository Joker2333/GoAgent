package anthropic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// The same bound the openai adapter offers: a stream that delivered a prefix
// and then went silent ends as a retryable provider failure instead of
// holding the run until the request deadline.
func TestStreamIdleTimeoutEndsASilentGatewayAsRetryable(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, startEvent(`{"input_tokens":2,"output_tokens":0}`)+textEvents(0, "hel"))
		w.(http.Flusher).Flush()
		select { // silent from here on
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	model, err := New(Config{BaseURL: srv.URL, Model: "test", Client: srv.Client(), StreamIdleTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	result, err := model.Generate(context.Background(), testRequest(), nil)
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

func TestStreamIdleTimeoutKeepsASlowButActiveStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, startEvent(`{"input_tokens":2,"output_tokens":0}`))
		_, _ = io.WriteString(w, sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
		for _, text := range []string{"a", "b", "c", "d"} {
			_, _ = io.WriteString(w, sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, quote(text))))
			flusher.Flush()
			select {
			case <-time.After(60 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, blockStop(0)+deltaEvent("end_turn", `{"output_tokens":4}`)+stopEvent())
	}))
	t.Cleanup(srv.Close)
	model, err := New(Config{BaseURL: srv.URL, Model: "test", Client: srv.Client(), StreamIdleTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	result, err := model.Generate(context.Background(), testRequest(), nil)
	if err != nil || !result.Complete || result.Text != "abcd" {
		t.Fatalf("active stream must complete: %+v %v", result, err)
	}
	if _, err := New(Config{BaseURL: srv.URL, Model: "test", StreamIdleTimeout: -time.Second}); err == nil {
		t.Fatal("a negative idle bound must be rejected")
	}
}

// A failed HTTP attempt is matchable by identity, so a host that classifies
// by error (not by message text) can retry it like the openai adapter's
// retryable transport failure.
func TestTransportFailureIsMatchableByID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // EOF before any response: a transport failure
		}
	}))
	t.Cleanup(srv.Close)
	model, err := New(Config{BaseURL: srv.URL, Model: "test", Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = model.Generate(context.Background(), testRequest(), nil)
	if !errors.Is(err, ErrTransportFailed) || err.Error() != "anthropic: HTTP transport failed" {
		t.Fatalf("transport failure must match ErrTransportFailed: %v", err)
	}
}
