package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestMemoryLimits(t *testing.T) {
	t.Run("line", func(t *testing.T) {
		result := agent.ModelResponse{Usage: agent.Usage{Unknown: true}}
		err := readStream(context.Background(), strings.NewReader("data: "+strings.Repeat("x", maxEventBytes+1)+"\n\n"), &result, nil)
		if err == nil || result.Complete {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("event made of bounded lines", func(t *testing.T) {
		line := "data: " + strings.Repeat("x", 1024) + "\n"
		result := agent.ModelResponse{Usage: agent.Usage{Unknown: true}}
		err := readStream(context.Background(), strings.NewReader(strings.Repeat(line, maxEventBytes/len(line)+2)+"\n"), &result, nil)
		if err == nil || result.Complete {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("response made of bounded events", func(t *testing.T) {
		comment := ": " + strings.Repeat("x", 65530) + "\n\n"
		stream := strings.Repeat(comment, maxResponseBytes/len(comment)+2) + chunk(`{}`, "stop") + sse("[DONE]")
		result := agent.ModelResponse{Usage: agent.Usage{Unknown: true}}
		err := readStream(context.Background(), strings.NewReader(stream), &result, nil)
		if err == nil || result.Complete {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("tool name", func(t *testing.T) {
		call := `{"tool_calls":[{"index":0,"id":"a","function":{"name":"` + strings.Repeat("x", maxIdentityBytes+1) + `","arguments":"{}"}}]}`
		result, err := fixtureModel(t, chunk(call, "tool_calls")+sse("[DONE]")).Generate(context.Background(), request(), nil)
		if err == nil || result.Complete || len(result.Calls) != 0 {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
	t.Run("tool ID", func(t *testing.T) {
		// An oversized id is never retained. It is repaired with a short
		// synthetic one (see TestMalformedToolCallIDsAreRepaired) rather than
		// refused, so the invariant is that nothing over the limit survives.
		call := `{"tool_calls":[{"index":0,"id":"` + strings.Repeat("x", maxIdentityBytes+1) + `","function":{"name":"f","arguments":"{}"}}]}`
		result, err := fixtureModel(t, chunk(call, "tool_calls")+sse("[DONE]")).Generate(context.Background(), request(), nil)
		if err != nil || len(result.Calls) != 1 || result.Calls[0].ID == "" || len(result.Calls[0].ID) > maxIdentityBytes || strings.Contains(result.Calls[0].ID, "xxxx") {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})
}

func TestRejectAmbiguousArgumentJSON(t *testing.T) {
	for _, arguments := range []string{`{"x":1,"x":2}`, `{"x":{"a":1,"a":2}}`, `{} {}`, strings.Repeat("[", maxJSONDepth+2) + "0" + strings.Repeat("]", maxJSONDepth+2)} {
		encoded, _ := json.Marshal(arguments)
		call := `{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":` + string(encoded) + `}}]}`
		result, err := fixtureModel(t, chunk(call, "tool_calls")+sse("[DONE]")).Generate(context.Background(), request(), nil)
		if err == nil || result.Complete || len(result.Calls) != 0 {
			t.Fatalf("accepted arguments %q: result %+v, err %v", arguments, result, err)
		}
	}
}

func TestValidJSON(t *testing.T) {
	for _, value := range []string{`{}`, `[]`, `null`, `true`, `1`, `"text"`, `{"a":1,"b":{"a":2},"c":[1,2]}`} {
		if !validJSON([]byte(value)) {
			t.Errorf("rejected %q", value)
		}
	}
	for _, value := range []string{"", `{`, `{"a":1,"\u0061":2}`, `true false`, "\"\xff\""} {
		if validJSON([]byte(value)) {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestReadStreamByteAtATime(t *testing.T) {
	stream := chunk(`{"content":"世"}`, "") + chunk(`{"content":"界"}`, "stop") + usage(10, 2) + sse("[DONE]")
	stream = strings.ReplaceAll(stream, "\n", "\r\n")
	result := agent.ModelResponse{Usage: agent.Usage{Unknown: true}}
	err := readStream(context.Background(), iotest.OneByteReader(strings.NewReader(stream)), &result, nil)
	if err != nil || !result.Complete || result.Text != "世界" || result.Usage != (agent.Usage{InputTokens: 10, OutputTokens: 2}) {
		t.Fatalf("result %+v, err %v", result, err)
	}
}

func TestReadStreamInterrupted(t *testing.T) {
	stream := chunk(`{"content":"partial"}`, "") + usage(8, 2)
	reader := io.MultiReader(strings.NewReader(stream), iotest.ErrReader(io.ErrUnexpectedEOF))
	result := agent.ModelResponse{Usage: agent.Usage{Unknown: true}}
	err := readStream(context.Background(), reader, &result, nil)
	if !errors.Is(err, agent.ErrStreamIncomplete) || result.Complete || result.Text != "partial" || result.Usage.InputTokens != 8 || result.Usage.OutputTokens != 2 {
		t.Fatalf("result %+v, err %v", result, err)
	}
}

func TestDelayedToolIdentity(t *testing.T) {
	stream := chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}`, "") +
		chunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":"}"}}]}`, "tool_calls") + sse("[DONE]")
	result, err := fixtureModel(t, stream).Generate(context.Background(), request(), nil)
	if err != nil || !result.Complete || len(result.Calls) != 1 || result.Calls[0].ID != "a" || string(result.Calls[0].Arguments) != "{}" {
		t.Fatalf("result %+v, err %v", result, err)
	}
}
