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

func TestLiveSSEEmitPrecedesTerminalFrame(t *testing.T) {
	emitted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, startEvent(`{"input_tokens":2,"output_tokens":0}`)+toolEvents(0, "tool", "test", `{}`)+textEvents(1, "live text"))
		w.(http.Flusher).Flush()
		select {
		case <-emitted:
			_, _ = io.WriteString(w, deltaEvent("tool_use", `{"output_tokens":5}`)+stopEvent())
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	model, _ := New(Config{BaseURL: srv.URL, Model: "test"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := model.Generate(ctx, testRequest(), func(delta agent.ModelDelta) error {
		if delta.Text != "live text" {
			t.Errorf("unexpected callback %q", delta.Text)
		}
		close(emitted)
		return nil
	})
	if err != nil || !res.Complete || len(res.Calls) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestTerminalFailuresRetainUsageAndDiscardCompletedCalls(t *testing.T) {
	for _, termination := range []string{
		deltaEvent("max_tokens", `{"output_tokens":7}`),
		sse("error", `{"type":"error","error":{"message":"private provider diagnostic"},"usage":{"output_tokens":7}}`),
	} {
		stream := startEvent(`{"input_tokens":10,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":1}`) + toolEvents(0, "tool", "test", `{}`) + termination + stopEvent()
		res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
		if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown || res.Usage.InputTokens != 15 || res.Usage.OutputTokens != 7 {
			t.Fatalf("%+v %v", res, err)
		}
	}
}

func TestMalformedContentFields(t *testing.T) {
	start := startEvent(`{"input_tokens":1,"output_tokens":0}`)
	end := deltaEvent("end_turn", `{"output_tokens":1}`) + stopEvent()
	for name, fragment := range map[string]string{
		"invalid UTF8":           "event: ping\ndata: {\"type\":\"ping\",\"value\":\"\xff\"}\n\n",
		"text without text":      sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text"}}`),
		"text carrying input":    sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","input":{}}}`),
		"citations":              sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","citations":[{"type":"document"}]}}`),
		"refusal on text":        sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","refusal":"no"}}`),
		"refusal on envelope":    sse("ping", `{"type":"ping","refusal":"no"}`),
		"refusal delta":          toolStart(0, "call", "test", `{}`) + sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}","refusal":"no"}}`),
		"refusal message delta":  sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","refusal":"no"}}`),
		"non-null stop_sequence": sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":"stop"}}`),
		"wrong input type":       toolStart(0, "call", "test", `[]`),
		"noninteger index":       sse("content_block_start", `{"type":"content_block_start","index":0.5,"content_block":{"type":"text","text":""}}`),
		"delta wrong field type": toolStart(0, "call", "test", `{}`) + sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":7}}`),
		"delta primitive":        toolStart(0, "call", "test", `{}`) + sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":[]}`),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := modelForStream(t, start+fragment+end).Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
	for name, message := range map[string]string{
		"wrong role":       `{"id":"id","type":"message","role":"user","content":[],"usage":{"input_tokens":3,"output_tokens":1}}`,
		"initial content":  `{"id":"id","type":"message","role":"assistant","content":[{"type":"thinking"}]}`,
		"missing content":  `{"id":"id","type":"message","role":"assistant"}`,
		"missing identity": `{"id":"","type":"message","role":"assistant","content":[]}`,
		"wrong type":       `{"id":"id","type":"other","role":"assistant","content":[]}`,
		"malformed object": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := modelForStream(t, sse("message_start", `{"type":"message_start","message":`+message+`}`)+end).Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || res.Calls != nil {
				t.Fatalf("%+v %v", res, err)
			}
			if name == "wrong role" && (res.Usage.InputTokens != 3 || !res.Usage.Unknown) {
				t.Fatal(res.Usage)
			}
		})
	}
}

func TestMaxTextBlocks(t *testing.T) {
	var stream strings.Builder
	stream.WriteString(startEvent(`{"input_tokens":1,"output_tokens":0}`))
	for i := 0; i <= maxBlocks; i++ {
		stream.WriteString(textEvents(i, "x"))
	}
	stream.WriteString(deltaEvent("end_turn", `{"output_tokens":4}`) + stopEvent())
	res, err := modelForStream(t, stream.String()).Generate(context.Background(), testRequest(), nil)
	if err == nil || res.Complete || res.Calls != nil {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRequestBodyCannotBeReplayedByTransport(t *testing.T) {
	var n int
	sentinel := errors.New("stale connection")
	model, _ := New(Config{BaseURL: "https://example.invalid", Model: "test", Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if r.GetBody != nil || r.ContentLength <= 0 || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
			return nil, fmt.Errorf("request is replayable")
		}
		return nil, sentinel
	})}})
	_, err := model.Generate(context.Background(), testRequest(), nil)
	if !errors.Is(err, sentinel) || n != 1 {
		t.Fatalf("attempts=%d error=%v", n, err)
	}
}
