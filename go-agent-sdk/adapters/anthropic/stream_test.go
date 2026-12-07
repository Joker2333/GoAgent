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
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestTextAndMultipleToolsSSE(t *testing.T) {
	stream := startEvent(`{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":30,"output_tokens":1}`) +
		sse("ping", `{"type":"ping"}`) + textEvents(0, "display-only {\"tool\":\"not executable\"}") +
		toolEvents(1, "call-a", "first", `{"a":"你好","n":1}`) + toolEvents(2, "call-b", "second", `{"b":true}`) +
		deltaEvent("tool_use", `{"output_tokens":4}`) +
		sse("message_delta", `{"type":"message_delta","delta":{},"usage":{"output_tokens":6}}`) + stopEvent()
	m := modelForStream(t, stream)
	var emitted strings.Builder
	res, err := m.Generate(context.Background(), testRequest(), func(d agent.ModelDelta) error { emitted.WriteString(d.Text); return nil })
	if err != nil || !res.Complete || len(res.Calls) != 2 || res.ProviderRequestID != "request-test" {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Text != emitted.String() || !strings.Contains(res.Text, "display-only") || strings.Contains(emitted.String(), "你好") {
		t.Fatalf("display leak: %+v %q", res, emitted.String())
	}
	if res.Calls[0].ID != "call-a" || res.Calls[0].Name != "first" || string(res.Calls[0].Arguments) != `{"a":"你好","n":1}` || res.Calls[1].ID != "call-b" {
		t.Fatal(res.Calls)
	}
	if res.Usage.Unknown || res.Usage.InputTokens != 60 || res.Usage.OutputTokens != 6 || res.Usage.Tokens() != 66 {
		t.Fatal(res.Usage)
	}
}

func TestInitialToolObjectAndText(t *testing.T) {
	stream := startEvent(`{"input_tokens":1,"output_tokens":0}`) +
		sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"initial"}}`) + blockStop(0) +
		toolStart(1, "call", "test", `{"x":2}`) + blockStop(1) + deltaEvent("tool_use", `{"output_tokens":3}`) + stopEvent()
	res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
	if err != nil || !res.Complete || res.Text != "initial" || string(res.Calls[0].Arguments) != `{"x":2}` {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUsageSnapshotsAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, start, middle, finish string
		input, output               int64
		unknown                     bool
	}{
		{"missing all", "", "", "", 0, 0, true},
		{"input only", `{"input_tokens":9}`, "", "", 9, 0, true},
		{"output only", `{"output_tokens":1}`, "", `{"output_tokens":2}`, 0, 2, true},
		{"sparse cumulative", `{"input_tokens":7,"output_tokens":0}`, `{"input_tokens":8,"output_tokens":2}`, `{"output_tokens":4}`, 8, 4, false},
		{"cache snapshots", `{"input_tokens":7,"cache_creation_input_tokens":11,"cache_read_input_tokens":13,"output_tokens":0}`, `{"cache_creation_input_tokens":12,"output_tokens":2}`, `{"output_tokens":4}`, 32, 4, false},
		{"known zero", `{"input_tokens":0,"output_tokens":0}`, "", `{"output_tokens":0}`, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := startEvent(tc.start) + textEvents(0, "ok")
			if tc.middle != "" {
				stream += sse("message_delta", `{"type":"message_delta","delta":{},"usage":`+tc.middle+`}`)
			}
			stream += deltaEvent("end_turn", tc.finish) + stopEvent()
			res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
			if err != nil || !res.Complete || res.Usage.InputTokens != tc.input || res.Usage.OutputTokens != tc.output || res.Usage.Unknown != tc.unknown {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestUsageInvalidPreservesKnownCounters(t *testing.T) {
	for _, tc := range []struct {
		raw           string
		input, output int64
	}{
		{`{"input_tokens":9,"output_tokens":7}`, 10, 7},
		{`{"output_tokens":-1}`, 10, 5},
		{`{"output_tokens":4}`, 10, 5},
		{`{"output_tokens":1.5}`, 10, 5},
		{`{"output_tokens":1e2}`, 10, 5},
		{`{"input_tokens":"10","output_tokens":7}`, 10, 7},
		{`{"output_tokens":null}`, 10, 5},
		{`{"cache_read_input_tokens":-1,"output_tokens":7}`, 10, 7},
		{`{"input_tokens":9223372036854775807,"output_tokens":7}`, 10, 7},
		{`{"cache_creation_input_tokens":9223372036854775807}`, 10, 5},
		{`{"output_tokens":9223372036854775808}`, 10, 5},
		{`[]`, 10, 5},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			stream := startEvent(`{"input_tokens":10,"output_tokens":5}`) + textEvents(0, "display") + deltaEvent("end_turn", tc.raw) + stopEvent()
			res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown || res.Usage.InputTokens != tc.input || res.Usage.OutputTokens != tc.output {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
	stream := startEvent(`{"input_tokens":1,"cache_read_input_tokens":9,"output_tokens":1}`) + textEvents(0, "ok") + deltaEvent("end_turn", `{"cache_read_input_tokens":8,"output_tokens":2}`) + stopEvent()
	res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
	if err == nil || res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 2 || !res.Usage.Unknown {
		t.Fatalf("cache rollback: %+v %v", res, err)
	}
}

func TestAdversarialSSEFailClosed(t *testing.T) {
	start := startEvent(`{"input_tokens":10,"output_tokens":1}`)
	tool := toolEvents(0, "a", "test", `{"x":1}`)
	end := deltaEvent("tool_use", `{"output_tokens":4}`) + stopEvent()
	block := toolStart(0, "a", "test", `{}`)
	cases := map[string]string{
		"empty stream":                      "",
		"EOF before stop":                   start + tool + deltaEvent("tool_use", `{"output_tokens":4}`),
		"unframed stop":                     start + tool + deltaEvent("tool_use", `{"output_tokens":4}`) + strings.TrimSuffix(stopEvent(), "\n\n"),
		"premature stop":                    start + tool + stopEvent(),
		"missing start":                     tool + end,
		"duplicate start":                   start + start + tool + end,
		"unfinished tool":                   start + block + toolDelta(0, `{"x":`) + deltaEvent("tool_use", "") + stopEvent(),
		"unfinished object":                 start + block + toolDelta(0, `{"x":`) + blockStop(0) + end,
		"array arguments":                   start + toolEvents(0, "a", "test", `[]`) + end,
		"null arguments":                    start + toolEvents(0, "a", "test", `null`) + end,
		"duplicate arguments":               start + toolEvents(0, "a", "test", `{"x":1,"x":2}`) + end,
		"extra JSON":                        start + toolEvents(0, "a", "test", `{} {}`) + end,
		"duplicate IDs":                     start + tool + toolEvents(1, "a", "test", `{}`) + end,
		"blank ID":                          start + toolEvents(0, " ", "test", `{}`) + end,
		"blank name":                        start + toolEvents(0, "a", " ", `{}`) + end,
		"oversized ID":                      start + toolEvents(0, strings.Repeat("a", maxIdentityBytes+1), "test", `{}`) + end,
		"skipped block index":               start + toolEvents(1, "a", "test", `{}`) + end,
		"negative index":                    start + toolStart(-1, "a", "test", `{}`) + end,
		"delta before block":                start + toolDelta(0, `{}`) + end,
		"wrong delta index":                 start + block + toolDelta(1, `{}`) + blockStop(0) + end,
		"double block start":                start + block + toolStart(1, "b", "test", `{}`) + end,
		"duplicate stop":                    start + tool + blockStop(0) + end,
		"content after message delta":       start + tool + deltaEvent("tool_use", "") + textEvents(1, "late") + stopEvent(),
		"wrong stop reason":                 start + tool + deltaEvent("end_turn", "") + stopEvent(),
		"tool reason without tools":         start + textEvents(0, "text") + end,
		"truncated tool response":           start + tool + deltaEvent("max_tokens", `{"output_tokens":7}`) + stopEvent(),
		"refused":                           start + tool + deltaEvent("refusal", "") + stopEvent(),
		"pause turn":                        start + tool + deltaEvent("pause_turn", "") + stopEvent(),
		"stop sequence":                     start + tool + deltaEvent("stop_sequence", "") + stopEvent(),
		"changed stop reason":               start + tool + deltaEvent("tool_use", "") + deltaEvent("end_turn", "") + stopEvent(),
		"mixed initial and delta":           start + toolStart(0, "a", "test", `{"x":1}`) + toolDelta(0, `{}`) + blockStop(0) + end,
		"malformed JSON":                    start + sse("ping", `{"type":`) + tool + end,
		"duplicate JSON envelope key":       start + sse("ping", `{"type":"ping","type":"ping"}`) + tool + end,
		"JSON primitive":                    start + sse("ping", `null`) + tool + end,
		"type mismatch":                     start + sse("ping", `{"type":"message_stop"}`) + tool + end,
		"duplicate event field":             start + "event: ping\nevent: ping\ndata: {\"type\":\"ping\"}\n\n" + tool + end,
		"event without data":                start + "event: ping\n\n" + tool + end,
		"error after valid tool":            start + tool + sse("error", `{"type":"error","error":{"type":"overloaded_error","message":"secret body"},"usage":{"output_tokens":7}}`) + end,
		"error before start":                sse("error", `{"type":"error","error":{"message":"secret"}}`),
		"embedded error":                    start + sse("ping", `{"type":"ping","error":{"message":"secret"}}`) + tool + end,
		"unknown event hides block":         start + sse("future", `{"type":"future","content_block":{"type":"thinking"}}`) + tool + end,
		"terminal hides delta":              start + tool + deltaEvent("tool_use", "") + sse("message_stop", `{"type":"message_stop","delta":{"type":"thinking_delta"}}`),
		"ping hides delta":                  start + sse("ping", `{"type":"ping","delta":{"type":"thinking_delta"}}`) + tool + end,
		"text delta on tool":                start + block + sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"bad"}}`) + blockStop(0) + end,
		"input delta on text":               start + sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) + toolDelta(0, `{}`) + blockStop(0) + end,
		"missing usage but malformed delta": start + sse("message_delta", `{"type":"message_delta","delta":null}`) + stopEvent(),
	}
	for _, kind := range []string{"thinking", "redacted_thinking", "image", "server_tool_use", "web_search_tool_result", "future_block", "refusal"} {
		cases["unsupported block "+kind] = start + sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":`+quote(kind)+`}}`) + end
	}
	for _, kind := range []string{"thinking_delta", "signature_delta", "citations_delta", "future_delta", "refusal_delta"} {
		cases["unsupported delta "+kind] = start + block + sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":`+quote(kind)+`}}`) + blockStop(0) + end
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown {
				t.Fatalf("unsafe success: %+v %v", res, err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatal("provider diagnostic leaked", err)
			}
		})
	}
}

func TestSSEForwardCompatibilityAndFraming(t *testing.T) {
	base := startEvent(`{"input_tokens":1,"output_tokens":0}`) +
		sse("future_notification", `{"type":"future_notification","future_metadata":{"enabled":true}}`) +
		textEvents(0, "ok") + deltaEvent("end_turn", `{"output_tokens":1}`) + stopEvent()
	for name, stream := range map[string]string{
		"LF": base, "CRLF": strings.ReplaceAll(base, "\n", "\r\n"), "CR": strings.ReplaceAll(base, "\n", "\r"),
		"BOM comments metadata": "\xef\xbb\xbf:comment\nid: non-semantic\nretry: 500\nfuture-field: extension\n\n" + base,
		"no event field": strings.Join(func() []string {
			lines := strings.Split(base, "\n")
			out := []string{}
			for _, line := range lines {
				if !strings.HasPrefix(line, "event:") {
					out = append(out, line)
				}
			}
			return out
		}(), "\n"),
		"multi-line data": strings.Replace(base, `data: {"type":"message_start","message":`, "data: {\"type\":\"message_start\",\ndata: \"message\":", 1),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), nil)
			if err != nil || !res.Complete || res.Text != "ok" {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	start := startEvent(`{"input_tokens":1,"output_tokens":0}`)
	for name, body := range map[string]string{
		"line":           start + "data: " + strings.Repeat("x", maxEventBytes+1) + "\n\n",
		"event":          start + strings.Repeat(":"+strings.Repeat("x", 1024)+"\n", 1024) + "\n",
		"event count":    start + strings.Repeat(sse("ping", `{"type":"ping"}`), maxEvents),
		"argument":       start + toolStart(0, "a", "test", `{}`) + strings.Repeat(toolDelta(0, strings.Repeat("x", 1<<16)), 17),
		"response bytes": start + strings.Repeat(":"+strings.Repeat("x", 1020)+"\n\n", 17000),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := modelForStream(t, body).Generate(context.Background(), testRequest(), nil)
			if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
	var blocks strings.Builder
	blocks.WriteString(start)
	for i := 0; i <= maxCalls; i++ {
		blocks.WriteString(toolEvents(i, fmt.Sprint(i), "test", `{}`))
	}
	res, err := modelForStream(t, blocks.String()).Generate(context.Background(), testRequest(), nil)
	if err == nil || res.Calls != nil {
		t.Fatalf("call count: %+v %v", res, err)
	}
	var out agent.ModelResponse
	if err := readStream(context.Background(), strings.NewReader(start+toolEvents(0, "a", "test", strings.Repeat("[", maxJSONDepth+1)+"0"+strings.Repeat("]", maxJSONDepth+1))), &out, nil); err == nil {
		t.Fatal("depth accepted")
	}
}

func TestEmitErrorAndCancellationDiscardCalls(t *testing.T) {
	sentinel := errors.New("callback stopped")
	stream := startEvent(`{"input_tokens":2,"output_tokens":1}`) + toolEvents(0, "a", "test", `{}`) + textEvents(1, "display") + deltaEvent("tool_use", `{"output_tokens":9}`) + stopEvent()
	res, err := modelForStream(t, stream).Generate(context.Background(), testRequest(), func(agent.ModelDelta) error { return sentinel })
	if !errors.Is(err, sentinel) || res.Complete || res.Calls != nil || !res.Usage.Unknown || res.Usage.InputTokens != 2 || res.Text != "display" {
		t.Fatalf("%+v %v", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err = modelForStream(t, stream).Generate(ctx, testRequest(), func(agent.ModelDelta) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || res.Complete || res.Calls != nil || !res.Usage.Unknown {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCancellationWhileAwaitingSSE(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, startEvent(`{"input_tokens":3,"output_tokens":0}`))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	m, _ := New(Config{BaseURL: srv.URL, Model: "model"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var res agent.ModelResponse
	var err error
	go func() { res, err = m.Generate(ctx, testRequest(), nil); close(done) }()
	<-started
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt HTTP stream")
	}
	if !errors.Is(err, context.Canceled) || res.Complete || res.Calls != nil || !res.Usage.Unknown || res.Usage.InputTokens != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestEOFIdentity(t *testing.T) {
	res, err := modelForStream(t, startEvent(`{"input_tokens":5,"output_tokens":1}`)).Generate(context.Background(), testRequest(), nil)
	if !errors.Is(err, agent.ErrStreamIncomplete) || res.Usage.InputTokens != 5 || !res.Usage.Unknown {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestValidJSONSecurityBoundaries(t *testing.T) {
	for _, s := range []string{`{"x":1,"x":2}`, `{"x":{"a":1,"a":2}}`, "{\"x\":\"\xff\"}", strings.Repeat("[", 130) + "0" + strings.Repeat("]", 130), `{} true`} {
		if validJSON([]byte(s)) {
			t.Errorf("accepted %q", s)
		}
	}
	if !validJSON([]byte(`{"x":{"a":1},"y":{"a":2}}`)) || !jsonObject([]byte(` {"n":1} `)) {
		t.Fatal("valid JSON rejected")
	}
	// All output arguments remain bytes of a complete, valid object.
	var args json.RawMessage = []byte(`{"unicode":"你好"}`)
	if !jsonObject(args) {
		t.Fatal("Unicode object rejected")
	}
}
