package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func sse(kind, payload string) string { return "event: " + kind + "\ndata: " + payload + "\n\n" }
func startEvent(usage string) string {
	if usage == "" {
		usage = "null"
	}
	return sse("message_start", `{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":`+usage+`}}`)
}
func deltaEvent(reason, usage string) string {
	if usage == "" {
		usage = "null"
	}
	return sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":`+quote(reason)+`,"stop_sequence":null},"usage":`+usage+`}`)
}
func stopEvent() string     { return sse("message_stop", `{"type":"message_stop"}`) }
func quote(s string) string { b, _ := json.Marshal(s); return string(b) }
func textEvents(index int, text string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, index)) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, index, quote(text))) +
		blockStop(index)
}
func blockStop(index int) string {
	return sse("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
}
func toolStart(index int, id, name, input string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%s,"name":%s,"input":%s}}`, index, quote(id), quote(name), input))
}
func toolDelta(index int, partial string) string {
	return sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, index, quote(partial)))
}
func toolEvents(index int, id, name, input string) string {
	runes := []rune(input)
	middle := len(runes) / 2
	return toolStart(index, id, name, `{}`) + toolDelta(index, string(runes[:middle])) + toolDelta(index, string(runes[middle:])) + blockStop(index)
}
func finalStream(text string) string {
	return startEvent(`{"input_tokens":10,"output_tokens":1}`) + textEvents(0, text) + deltaEvent("end_turn", `{"output_tokens":4}`) + stopEvent()
}
func testRequest() agent.ModelRequest {
	return agent.ModelRequest{Messages: []agent.Message{{Role: "user", Text: "hello"}}}
}
func modelForStream(t *testing.T, stream string) *Model {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Request-Id", "request-test")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(srv.Close)
	m, err := New(Config{BaseURL: srv.URL + "/v1", Model: "claude-test", Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPublicConfiguration(t *testing.T) {
	m, err := New(Config{})
	if err != nil || m.endpoint != "https://api.anthropic.com/v1/messages" || m.version != "2023-06-01" {
		t.Fatalf("defaults: %+v %v", m, err)
	}
	for _, cfg := range []Config{
		{MaxRetries: 1}, {MaxRetries: -1}, {BaseURL: "relative"}, {BaseURL: "ftp://example.com"},
		{BaseURL: "https://user:secret@example.com"}, {BaseURL: "https://example.com?x=y"}, {BaseURL: "https://example.com?"},
		{BaseURL: "https://example.com/#x"}, {APIKey: "secret\r\nX: leak"}, {APIVersion: "2023\nX: leak"}, {APIKey: "bad\x00"}, {APIVersion: " "},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted invalid configuration: %+v", cfg)
		}
	}
}

func TestRequestEncodingAndHeaders(t *testing.T) {
	var requests atomic.Int32
	var got wireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/custom/messages" || r.Method != "POST" {
			t.Errorf("route: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("X-Client-Request-Id") != "attempt-one" || r.Header.Get("Authorization") != "" || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("headers: %v", r.Header)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, finalStream("done"))
	}))
	defer srv.Close()
	m, err := New(Config{BaseURL: srv.URL + "/custom/", APIKey: "test-key", Model: "default", Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	req := agent.ModelRequest{AttemptID: "attempt-one", Model: "override", Instructions: "host instructions", MaxOutputTokens: 123,
		Messages: []agent.Message{
			{Role: "system", Text: "system two"}, {Role: "user", Text: "question", JSON: json.RawMessage(`{"x":1}`), Artifacts: []agent.Artifact{{ID: "file:///never-read", Scope: agent.Scope{Namespace: "tenant", Subject: "alice"}, Size: 3, ContentType: "text/plain", SHA256: "digest", Retention: "must-not-leak", Durable: true}}},
			{Role: "assistant", Text: "using tools", ToolCalls: []agent.ToolCall{{ID: "t1", Name: "lookup", Arguments: json.RawMessage(`{"a":1}`)}, {ID: "t2", Name: "lookup", Arguments: json.RawMessage(`{}`)}}},
			{Role: "tool", ToolCallID: "t2", Text: "second"}, {Role: "tool", ToolCallID: "t1", JSON: json.RawMessage(`{"first":true}`)},
		}, Tools: []agent.ToolSchema{{Name: "lookup", Description: "look up", Schema: json.RawMessage(`{"type":"object"}`)}}}
	res, err := m.Generate(context.Background(), req, nil)
	if err != nil || !res.Complete || requests.Load() != 1 {
		t.Fatalf("generate: %+v %v", res, err)
	}
	if got.Model != "override" || got.MaxTokens != 123 || !got.Stream || len(got.System) != 2 || len(got.Messages) != 3 || len(got.Tools) != 1 {
		t.Fatalf("request: %+v", got)
	}
	if got.System[0].Text != "host instructions" || got.System[1].Text != "system two" {
		t.Fatal(got.System)
	}
	text := got.Messages[0].Content[0].Text
	for _, s := range []string{"question\n{\"x\":1}", "[artifact_manifest]", "file:///never-read", "namespace", "digest", "text/plain"} {
		if !strings.Contains(text, s) {
			t.Errorf("missing %q in %s", s, text)
		}
	}
	if strings.Contains(text, "must-not-leak") || strings.Contains(text, "durable") {
		t.Fatal("private artifact metadata leaked")
	}
	assistant := got.Messages[1]
	if assistant.Role != "assistant" || len(assistant.Content) != 3 || assistant.Content[1].Type != "tool_use" || string(assistant.Content[1].Input) != `{"a":1}` {
		t.Fatal(assistant)
	}
	results := got.Messages[2]
	if results.Role != "user" || len(results.Content) != 2 || results.Content[0].ToolUseID != "t2" || *results.Content[1].Content != `{"first":true}` {
		t.Fatal(results)
	}
}

func TestRequestDefaultsAndVersionOverride(t *testing.T) {
	var seen atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Anthropic-Version") != "2024-01-01" || r.Header.Get("X-Client-Request-Id") != "request-id" {
			t.Error(r.Header)
		}
		var body wireRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "configured" || body.MaxTokens != 4096 {
			t.Error(body)
		}
		seen.Store(true)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, finalStream("ok"))
	}))
	defer srv.Close()
	m, err := New(Config{BaseURL: srv.URL, Model: "configured", APIVersion: "2024-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	req := testRequest()
	req.ID = "request-id"
	if _, err = m.Generate(context.Background(), req, nil); err != nil || !seen.Load() {
		t.Fatalf("%v", err)
	}
}

func TestInvalidRequestsNeverReachHTTP(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	m, _ := New(Config{BaseURL: srv.URL, Model: "model"})
	call := agent.ToolCall{ID: "one", Name: "test", Arguments: json.RawMessage(`{}`)}
	cases := map[string]agent.ModelRequest{
		"no messages": {}, "only system": {Instructions: "system"}, "negative max": {MaxOutputTokens: -1},
		"unknown role":        {Messages: []agent.Message{{Role: "developer", Text: "no"}}},
		"late system":         {Messages: []agent.Message{{Role: "user", Text: "hi"}, {Role: "system", Text: "late"}}},
		"orphan result":       {Messages: []agent.Message{{Role: "user", Text: "hi"}, {Role: "tool", ToolCallID: "one", Text: "orphan"}}},
		"unresolved":          {Messages: []agent.Message{{Role: "user", Text: "hi"}, {Role: "assistant", ToolCalls: []agent.ToolCall{call}}}},
		"interrupted results": {Messages: []agent.Message{{Role: "user", Text: "hi"}, {Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "user", Text: "not a result"}}},
		"duplicate result":    {Messages: []agent.Message{{Role: "user", Text: "hi"}, {Role: "assistant", ToolCalls: []agent.ToolCall{call}}, {Role: "tool", ToolCallID: "one", Text: "ok"}, {Role: "tool", ToolCallID: "one", Text: "duplicate"}}},
		"wrong call role":     {Messages: []agent.Message{{Role: "user", Text: "hi", ToolCalls: []agent.ToolCall{call}}}},
		"wrong result role":   {Messages: []agent.Message{{Role: "user", Text: "hi", ToolCallID: "one"}}},
		"bad JSON":            {Messages: []agent.Message{{Role: "user", JSON: json.RawMessage(`{"x":1,"x":2}`)}}},
		"bad utf8":            {Messages: []agent.Message{{Role: "user", Text: "\xff"}}},
		"bad schema":          {Messages: []agent.Message{{Role: "user", Text: "hi"}}, Tools: []agent.ToolSchema{{Name: "test", Schema: json.RawMessage(`[]`)}}},
		"duplicate tools":     {Messages: []agent.Message{{Role: "user", Text: "hi"}}, Tools: []agent.ToolSchema{{Name: "test", Schema: json.RawMessage(`{}`)}, {Name: "test", Schema: json.RawMessage(`{}`)}}},
		"bad trace":           {AttemptID: "x\r\ny", Messages: testRequest().Messages},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := m.Generate(context.Background(), req, nil)
			if err == nil || res.Complete || res.Calls != nil || !res.Usage.Unknown {
				t.Fatalf("invalid accepted: %+v %v", res, err)
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid requests made %d HTTP attempts", requests.Load())
	}
	for _, input := range []string{`[]`, `null`, `1`, `{"x":1,"x":2}`, `{"x":`} {
		req := testRequest()
		bad := call
		bad.Arguments = json.RawMessage(input)
		req.Messages = append(req.Messages, agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{bad}}, agent.Message{Role: "tool", ToolCallID: "one", Text: "done"})
		if _, err := m.requestBody(req); err == nil {
			t.Errorf("accepted input %s", input)
		}
	}
}

func TestArtifactLimitsAndWhitelist(t *testing.T) {
	base := agent.Artifact{ID: "opaque", Scope: agent.Scope{Namespace: "ns", Subject: "subject"}, Size: 0}
	encoded, err := artifactManifest([]agent.Artifact{base})
	if err != nil || !strings.Contains(encoded, `"size":0`) || !strings.Contains(encoded, `"sha256":""`) {
		t.Fatalf("%s %v", encoded, err)
	}
	for _, bad := range []agent.Artifact{{ID: ""}, {ID: "x", Size: -1}, {ID: strings.Repeat("x", maxArtifactFieldBytes+1)}, {ID: "\xff"}} {
		if _, err := artifactManifest([]agent.Artifact{bad}); err == nil {
			t.Errorf("accepted bad artifact %+v", bad)
		}
	}
	if _, err := artifactManifest(make([]agent.Artifact, maxArtifactsPerMessage+1)); err == nil {
		t.Fatal("reference limit bypassed")
	}
	large := base
	large.ID = strings.Repeat("x", 1024)
	large.SHA256 = strings.Repeat("s", 1024)
	many := make([]agent.Artifact, 128)
	for i := range many {
		many[i] = large
	}
	if _, err := artifactManifest(many); err == nil {
		t.Fatal("manifest byte limit bypassed")
	}
	m, _ := New(Config{Model: "model"})
	req := testRequest()
	for i := 0; i < 40; i++ {
		many := make([]agent.Artifact, 100)
		for j := range many {
			many[j] = base
			many[j].ID = strings.Repeat("x", 300)
		}
		req.Messages = append(req.Messages, agent.Message{Role: "user", Text: "metadata", Artifacts: many})
	}
	if _, err := m.requestBody(req); err == nil {
		t.Fatal("request manifest limit bypassed")
	}
}

func TestAdjacentUserMessagesCoalesce(t *testing.T) {
	m, _ := New(Config{Model: "test"})
	body, err := m.requestBody(agent.ModelRequest{Messages: []agent.Message{{Role: "user", Text: "one"}, {Role: "user", Text: "two"}}})
	if err != nil {
		t.Fatal(err)
	}
	var got wireRequest
	_ = json.Unmarshal(body, &got)
	if !reflect.DeepEqual(got.Messages, []wireMessage{{Role: "user", Content: []wireBlock{{Type: "text", Text: "one"}, {Type: "text", Text: "two"}}}}) {
		t.Fatal(string(body))
	}
}
