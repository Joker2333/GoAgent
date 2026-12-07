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
	"sync/atomic"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func TestArtifactManifestOnWire(t *testing.T) {
	artifacts := []agent.Artifact{
		{ID: "/does/not/exist/原文\"\n", Scope: agent.Scope{Namespace: "tenant-a", Subject: "alice"}, ContentType: "application/json", Size: 9876543210, SHA256: strings.Repeat("a1", 32), Retention: "private-storage-policy", Durable: true},
		{ID: "empty-result"},
	}
	for _, complete := range []bool{true, false} {
		t.Run(fmt.Sprintf("complete=%t", complete), func(t *testing.T) {
			var requests atomic.Int32
			seen := make(chan wireRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body wireRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				seen <- body
				w.Header().Set("Content-Type", "text/event-stream")
				stream := chunk(`{"content":"reading metadata","tool_calls":[{"index":0,"id":"read-1","type":"function","function":{"name":"read_artifact","arguments":"{\"id\":\"empty-result\"}"}}]}`, "") + usage(39, 7) + chunk(`{}`, "tool_calls")
				if complete {
					stream += sse("[DONE]")
				}
				_, _ = io.WriteString(w, stream)
			}))
			defer server.Close()
			model, err := New(Config{BaseURL: server.URL, Model: "fixture", Client: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			req := request()
			req.Messages = []agent.Message{
				{Role: "user", Text: "question"},
				{Role: "assistant", ToolCalls: []agent.ToolCall{{ID: "call-history", Name: "lookup", Arguments: json.RawMessage(`{}`)}}},
				{Role: "tool", ToolCallID: "call-history", Text: "found", JSON: json.RawMessage(`{"ok":true}`), Artifacts: artifacts},
			}
			req.Tools = []agent.ToolSchema{{Name: "read_artifact", Schema: json.RawMessage(`{"type":"object"}`)}}
			result, err := model.Generate(context.Background(), req, nil)
			if complete && err != nil || !complete && !errors.Is(err, agent.ErrStreamIncomplete) {
				t.Fatalf("result %+v, err %v", result, err)
			}
			if result.Complete != complete || result.Text != "reading metadata" || result.Usage != (agent.Usage{InputTokens: 39, OutputTokens: 7, Unknown: !complete}) || requests.Load() != 1 {
				t.Fatalf("unsafe result %+v, requests %d", result, requests.Load())
			}
			if complete {
				if len(result.Calls) != 1 || result.Calls[0].Name != "read_artifact" || result.Calls[0].ID != "read-1" {
					t.Fatalf("calls %+v", result.Calls)
				}
			} else if len(result.Calls) != 0 {
				t.Fatalf("incomplete calls escaped: %+v", result.Calls)
			}
			wire := <-seen
			if len(wire.Messages) != 3 || wire.Messages[1].ToolCalls[0].ID != "call-history" || wire.Messages[1].Content != nil || wire.Messages[2].ToolCallID != "call-history" || wire.Messages[2].Role != "tool" || wire.Messages[2].Content == nil {
				t.Fatalf("history pairing changed: %+v", wire.Messages)
			}
			text := *wire.Messages[2].Content
			prefix := "found\n{\"ok\":true}\n" + artifactManifestPrefix
			if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, artifactManifestSuffix) || strings.Contains(text, "private-storage-policy") || strings.Contains(text, "durable") {
				t.Fatalf("manifest lost text/JSON or leaked unsupported metadata: %s", text)
			}
			payload := strings.TrimSuffix(strings.TrimPrefix(text, prefix), artifactManifestSuffix)
			var manifest struct {
				Version   int                          `json:"version"`
				Artifacts []map[string]json.RawMessage `json:"artifacts"`
			}
			if err := json.Unmarshal([]byte(payload), &manifest); err != nil || manifest.Version != 1 || len(manifest.Artifacts) != len(artifacts) {
				t.Fatalf("manifest %s, err %v", payload, err)
			}
			for i, reference := range manifest.Artifacts {
				if len(reference) != 5 {
					t.Fatalf("unsupported or missing fields: %+v", reference)
				}
				encoded, _ := json.Marshal(reference)
				var got agent.Artifact
				if err := json.Unmarshal(encoded, &got); err != nil {
					t.Fatal(err)
				}
				want := artifacts[i]
				want.Retention, want.Durable = "", false
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("reference was altered/dropped: %+v != %+v", got, want)
				}
			}
		})
	}
}

func TestArtifactManifestLimitsNeverTruncateOrSend(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	model, _ := New(Config{BaseURL: server.URL, Model: "fixture", Client: server.Client()})
	many := func(count int, contentType string) []agent.Artifact {
		artifacts := make([]agent.Artifact, count)
		for i := range artifacts {
			artifacts[i] = agent.Artifact{ID: fmt.Sprint(i), ContentType: contentType}
		}
		return artifacts
	}
	cases := map[string][]agent.Artifact{
		"count":         many(maxArtifactsPerMessage+1, ""),
		"field":         {{ID: strings.Repeat("x", maxArtifactFieldBytes+1)}},
		"UTF8":          {{ID: "bad\xff"}},
		"negative size": {{ID: "x", Size: -1}},
		"encoded bytes": many(maxArtifactsPerMessage, strings.Repeat("x", maxArtifactFieldBytes)),
		"escaped bytes": many(maxArtifactsPerMessage, strings.Repeat("\x00", 100)),
	}
	for name, artifacts := range cases {
		t.Run(name, func(t *testing.T) {
			req := request()
			req.Messages[0].Artifacts = artifacts
			result, err := model.Generate(context.Background(), req, nil)
			var runtimeErr *agent.RuntimeError
			if !errors.As(err, &runtimeErr) || runtimeErr.Code != "model_request_invalid" || result.Complete || !result.Usage.Unknown {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
	t.Run("aggregate bytes", func(t *testing.T) {
		req := request()
		req.Messages = nil
		for i := 0; i < 24; i++ {
			req.Messages = append(req.Messages, agent.Message{Role: "user", Artifacts: many(100, strings.Repeat("x", 500))})
		}
		if _, err := model.Generate(context.Background(), req, nil); err == nil {
			t.Fatal("accepted oversized aggregate manifest")
		}
	})
	if requests.Load() != 0 {
		t.Fatalf("sent %d requests with invalid references", requests.Load())
	}
	manifest, err := artifactManifest(many(maxArtifactsPerMessage, ""))
	if err != nil || strings.Count(manifest, `"content_type"`) != maxArtifactsPerMessage {
		t.Fatalf("boundary lost references: %s, %v", manifest, err)
	}
}
