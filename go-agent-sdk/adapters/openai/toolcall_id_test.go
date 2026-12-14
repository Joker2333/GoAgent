package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Some OpenAI-compatible backends omit the tool-call id (or emit an oversized
// one). The id only pairs a call with its result inside one conversation, and
// both ends are written by this adapter, so it is repaired with a stable
// synthetic id. Refusing the response ended whole agent trees in production.
func TestMalformedToolCallIDsAreRepaired(t *testing.T) {
	oversized := strings.Repeat("x", maxIdentityBytes+1)
	t.Run("stream_missing_and_oversized", func(t *testing.T) {
		stream := chunk(`{"tool_calls":[{"index":0,"id":"","type":"function","function":{"name":"f","arguments":"{"}}]}`, "") +
			chunk(`{"tool_calls":[{"index":1,"id":"`+oversized+`","type":"function","function":{"name":"g","arguments":"{}"}}]}`, "") +
			chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}`, "tool_calls") + sse("[DONE]")
		result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
		if err != nil || !result.Complete || len(result.Calls) != 2 {
			t.Fatalf("result %+v err %v", result, err)
		}
		first, second := result.Calls[0], result.Calls[1]
		if first.ID == "" || second.ID == "" || first.ID == second.ID || len(second.ID) > maxIdentityBytes {
			t.Fatalf("ids were not repaired: %q %q", first.ID, second.ID)
		}
		if first.Name != "f" || string(first.Arguments) != "{}" || second.Name != "g" {
			t.Fatalf("call content changed while repairing ids: %+v", result.Calls)
		}
	})
	t.Run("stream_late_real_id_is_adopted", func(t *testing.T) {
		stream := chunk(`{"tool_calls":[{"index":0,"id":"","type":"function","function":{"name":"f","arguments":"{}"}}]}`, "") +
			chunk(`{"tool_calls":[{"index":0,"id":"call_late","function":{"arguments":""}}]}`, "tool_calls") + sse("[DONE]")
		result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
		if err != nil || len(result.Calls) != 1 || result.Calls[0].ID != "call_late" {
			t.Fatalf("a real id arriving after a missing one must be adopted: %+v err %v", result, err)
		}
	})
	t.Run("stream_duplicate_real_ids_are_still_refused", func(t *testing.T) {
		stream := chunk(`{"tool_calls":[{"index":0,"id":"same","type":"function","function":{"name":"f","arguments":"{}"}}]}`, "") +
			chunk(`{"tool_calls":[{"index":1,"id":"same","type":"function","function":{"name":"g","arguments":"{}"}}]}`, "tool_calls") + sse("[DONE]")
		if _, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil); err == nil {
			t.Fatal("two different calls sharing one real id must not pass")
		}
	})
	t.Run("nonstream", func(t *testing.T) {
		body := `{"id":"n","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` +
			`{"id":"","type":"function","function":{"name":"f","arguments":"{}"}},` +
			`{"id":"","type":"function","function":{"name":"g","arguments":"{}"}},` +
			`{"id":"` + oversized + `","type":"function","function":{"name":"h","arguments":"{}"}}]}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
		out, err := DecodeNonStreamResponse([]byte(body))
		if err != nil || len(out.Calls) != 3 {
			t.Fatalf("out %+v err %v", out, err)
		}
		seen := map[string]bool{}
		for _, call := range out.Calls {
			if call.ID == "" || len(call.ID) > maxIdentityBytes || seen[call.ID] {
				t.Fatalf("ids were not repaired: %+v", out.Calls)
			}
			seen[call.ID] = true
		}
	})
}

// A transport failure of the streaming request is reported as the classified
// "HTTP transport failed" provider error, never as the raw transport error:
// hosts retry on the class, and an unclassified `Post "…": EOF` ended runs in
// production that a second attempt would have carried.
func TestStreamTransportFailureIsClassified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drop the connection without a response.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	m, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Generate(context.Background(), request(), nil)
	var re *agent.RuntimeError
	if !errors.As(err, &re) || re.Code != "provider_error" || !strings.Contains(re.Message, "HTTP transport failed") || !re.Retryable {
		t.Fatalf("transport failure must be classified: %v", err)
	}
	if strings.Contains(err.Error(), server.URL) {
		t.Fatalf("the raw transport error leaked: %v", err)
	}
}

// The reasoning switch is sent only when the host enabled it, in the form
// DeepSeek- and GLM-style servers accept; other servers must not see it.
func TestDisableThinkingIsSentOnlyWhenConfigured(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var body map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, chunk(`{"content":"ok"}`, "stop")+sse("[DONE]"))
		}))
		t.Cleanup(server.Close)
		m, err := New(Config{BaseURL: server.URL + "/v1", Model: "fixture", Client: server.Client(), DisableThinking: enabled})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Generate(context.Background(), request(), nil); err != nil {
			t.Fatal(err)
		}
		thinking, present := body["thinking"]
		if enabled != present {
			t.Fatalf("enabled=%v but thinking present=%v body=%v", enabled, present, body)
		}
		if enabled && thinking.(map[string]any)["type"] != "disabled" {
			t.Fatalf("thinking=%v", thinking)
		}
	}
}
