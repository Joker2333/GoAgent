package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOfflineCLI(t *testing.T) {
	var out, diag bytes.Buffer
	err := run(context.Background(), []string{"-prompt", "hello", "-stream"}, strings.NewReader(""), &out, &diag)
	if err != nil || !strings.Contains(out.String(), "离线接入检查通过") || !strings.Contains(diag.String(), "state=completed") || !strings.Contains(diag.String(), "显示流丢弃片段") {
		t.Fatal(err, out.String(), diag.String())
	}
}

func TestOfflineFileAndSkillComposition(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "evidence.txt"), []byte("fixture-evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	skillRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(skillRoot, "test-skill"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillRoot, "test-skill", "SKILL.md"), []byte("---\nname: test-skill\ndescription: fixture skill\nallowed-tools: toolkit_shell\n---\nReview evidence, do not execute scripts.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	err := run(context.Background(), []string{"-root", root, "-read", "evidence.txt", "-skills-root", skillRoot, "-skill", "test-skill"}, strings.NewReader(""), &out, &diag)
	if err != nil || !strings.Contains(out.String(), "fixture-evidence") {
		t.Fatal(err, out.String(), diag.String())
	}
	if !strings.Contains(diag.String(), "已发现 1 项技能") || strings.Contains(diag.String(), "待批准操作") {
		t.Fatal(diag.String())
	}
}

func TestCLIRequiresExplicitNetworkModelAndToolOptIn(t *testing.T) {
	for _, args := range [][]string{{"-provider", "openai"}, {"-provider", "anthropic"}, {"-writes"}, {"-shell"}, {"-skill", "x"}, {"-mcp-command", "relative-command"}, {"-max-output-tokens", "0"}, {"-provider", "other"}, {"-base-url", "https://unused.invalid"}} {
		var out, diag bytes.Buffer
		if err := run(context.Background(), args, strings.NewReader(""), &out, &diag); err == nil {
			t.Fatalf("unsafe args accepted: %v", args)
		}
	}
}

// One request proposes a write; only a tool-result request gets a final answer.
// A real local SSE HTTP server exercises the existing OpenAI adapter and the
// original controller/Gateway. No provider credentials or real LLM are used.
func writeServer(t *testing.T, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Error(r.URL.Path)
		}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if body.Model != "actual-model" || r.Header.Get("Authorization") != "Bearer fake-local-test" {
			t.Error("wrong model/credential forwarding")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		toolResult := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				toolResult = true
			}
		}
		if !toolResult {
			chunk := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call-write", "type": "function", "function": map[string]any{"name": "toolkit_write", "arguments": `{"path":"receipt.txt","content":"approved-effect","create_only":true}`}}}}, "finish_reason": "tool_calls"}}}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"write observed\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
	}))
}

func TestCLIWriteRequiresDisplayedApproval(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fake-local-test")
	for _, approve := range []bool{false, true} {
		t.Run(fmt.Sprint(approve), func(t *testing.T) {
			root := t.TempDir()
			var requests atomic.Int32
			server := writeServer(t, &requests)
			defer server.Close()
			var out, diag bytes.Buffer
			answer := "reject\n"
			if approve {
				answer = "approve\n"
			}
			err := run(context.Background(), []string{"-provider", "openai", "-model", "actual-model", "-base-url", server.URL + "/v1", "-root", root, "-writes", "-prompt", "write one receipt"}, strings.NewReader(answer), &out, &diag)
			data, readErr := os.ReadFile(filepath.Join(root, "receipt.txt"))
			if !strings.Contains(diag.String(), "待批准操作") || !strings.Contains(diag.String(), `"arguments"`) || !strings.Contains(diag.String(), `"digest"`) {
				t.Fatal("not displayed", diag.String())
			}
			if approve {
				if err != nil || readErr != nil || string(data) != "approved-effect" || requests.Load() != 2 || !strings.Contains(out.String(), "write observed") {
					t.Fatal(err, readErr, string(data), requests.Load(), diag.String())
				}
			} else {
				if err == nil || !os.IsNotExist(readErr) || requests.Load() != 1 {
					t.Fatal("rejection executed/replayed", err, readErr, requests.Load(), diag.String())
				}
			}
		})
	}
}

func TestCLIApprovalTimeoutUnblocksStdinAndDoesNotWrite(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fake-local-test")
	root := t.TempDir()
	var requests atomic.Int32
	server := writeServer(t, &requests)
	defer server.Close()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	var out, diag bytes.Buffer
	started := time.Now()
	err = run(context.Background(), []string{"-provider", "openai", "-model", "actual-model", "-base-url", server.URL + "/v1", "-root", root, "-writes", "-timeout", "150ms"}, reader, &out, &diag)
	if err == nil || time.Since(started) > 3*time.Second {
		t.Fatal("stdin cancellation failed", err)
	}
	if _, err := os.Stat(filepath.Join(root, "receipt.txt")); !os.IsNotExist(err) {
		t.Fatal("timeout executed write", err)
	}
}

func TestCLISQLiteReopenRetainsSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	for _, id := range []string{"one", "two"} {
		var out, diag bytes.Buffer
		err := run(context.Background(), []string{"-db", path, "-session", "persistent-session", "-input-id", id}, strings.NewReader(""), &out, &diag)
		if err != nil || !strings.Contains(diag.String(), "persistent-session") {
			t.Fatal("reopen failed", err, diag.String())
		}
	}
}
