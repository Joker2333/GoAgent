package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func fixture(t *testing.T) dataset {
	t.Helper()
	d, err := loadDataset(embeddedCases)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func testOptions(t *testing.T) options {
	t.Helper()
	return options{Offline: true, Model: "local-protocol-fixture-not-llm", MaxCalls: 20, MaxCompletionTokens: 900, TokenParameter: "max_completion_tokens", ReasoningEffort: "low", Timeout: time.Minute, RequestTimeout: time.Second, Out: filepath.Join(t.TempDir(), "report.json")}
}

func TestOfflineSourceGateAndProtocolSelfcheck(t *testing.T) {
	d := fixture(t)
	o := testOptions(t)
	if err := preflight(d, o); err != nil {
		t.Fatal(err)
	}
	r, err := run(context.Background(), d, embeddedCases, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Success || r.CallsAttempted != 0 || r.CasesAccepted != 20 || len(r.Records) != 20 || r.ProbeChecks != 242 || r.ProbeFailures != 0 {
		t.Fatalf("unexpected selfcheck counts: accepted=%d calls=%d probes=%d failures=%d", r.CasesAccepted, r.CallsAttempted, r.ProbeChecks, r.ProbeFailures)
	}
	for _, r := range r.Records {
		if r.Provider != nil || r.OutputOrigin != "human_authored_offline_golden_not_llm" {
			t.Fatal("offline record must not masquerade as model output")
		}
	}
	if r.Records[19].Input.Snapshot.View.SummaryGeneration != 1 {
		t.Fatal("missing predecessor generation")
	}
	if len(r.Records[19].Input.Messages) != 2 || strings.Contains(r.Records[19].Input.Messages[0].Text, d.Cases[18].SourceMessages[0].Text) {
		t.Fatal("second generation must use summary plus new source, not original covered text")
	}
}

func TestSecondGenerationConsumesActualPredecessor(t *testing.T) {
	d := fixture(t)
	actual := d.Cases[18].Golden
	actual.Summary += " UNIQUE_ACTUAL_PREDECESSOR_MARKER"
	in, err := makeInput(d.Cases[19], "local", 900, &actual, &d.Cases[18])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in.Messages[0].Text, "UNIQUE_ACTUAL_PREDECESSOR_MARKER") {
		t.Fatal("used a baked golden instead of actual predecessor")
	}
	if len(in.Snapshot.Messages) != 3 || len(in.SourceMessageIDs) != 3 || len(in.Messages) != 2 {
		t.Fatal("canonical provenance and projected model inputs differ incorrectly")
	}
}

func TestSourceGateIsNotRecallMetric(t *testing.T) {
	d := fixture(t)
	c := d.Cases[0]
	in, err := makeInput(c, "local", 900, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate := c.Golden
	candidate.References = nil
	if recall(candidate, c.RequiredFacts).Ratio != 1 {
		t.Fatal("test requires complete text recall")
	}
	if err := validate(context.Background(), in, candidate, c); err == nil {
		t.Fatal("source gate must reject missing references even when string recall is perfect")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validate(ctx, in, c.Golden, c); err == nil {
		t.Fatal("source gate must reject canceled context")
	}
}

// These handlers are explicitly LOCAL protocol stubs, not quality evidence or
// stand-ins for the online LLM run. They do not inspect fixture keys or summarize.
func TestHTTPNonstreamUsageAndNoTemperature(t *testing.T) {
	var calls atomic.Int32
	d := fixture(t)
	o := testOptions(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/chat/completions" {
			t.Error("wrong request method/path")
		}
		if r.Header.Get("Authorization") != "Bearer local-unit-test-placeholder" {
			t.Error("missing test authorization")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["stream"]) != "false" || string(body["max_completion_tokens"]) != "900" || body["temperature"] != nil || body["top_p"] != nil || body["max_tokens"] != nil {
			t.Error("incorrect cap/stream/temperature wire parameters")
		}
		if string(body["reasoning"]) != `{"effort":"low"}` {
			t.Error("missing explicit low reasoning")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "local-protocol-1", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": string(marshal(d.Cases[0].Golden))}}}, "usage": map[string]any{"prompt_tokens": 123, "completion_tokens": 45, "total_tokens": 168, "completion_tokens_details": map[string]any{"reasoning_tokens": 8}}})
	}))
	defer server.Close()
	t.Setenv("OPENAI_API_KEY", "local-unit-test-placeholder")
	t.Setenv("OPENAI_API_BASE", server.URL)
	p, err := newProvider(o)
	if err != nil {
		t.Fatal(err)
	}
	defer p.client.CloseIdleConnections()
	in, err := makeInput(d.Cases[0], o.Model, 900, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := buildRequest(in, d.Cases[0])
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.Generate(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !out.Complete || out.Usage.Unknown || out.Usage.InputTokens != 123 || out.Usage.OutputTokens != 45 || !p.metadata.UsageAvailable || !strings.Contains(string(p.metadata.Usage), "reasoning_tokens") {
		t.Fatalf("usage/protocol metadata incorrect: %+v", p.metadata)
	}
	if _, err := parseCandidate(out); err != nil {
		t.Fatal(err)
	}
}

func TestFatalHTTP200StopsBatchAndRetainsAllCases(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"error":{"message":"Insufficient credits","code":"insufficient_credits"}}`)
	}))
	defer server.Close()
	t.Setenv("OPENAI_API_KEY", "local-unit-test-placeholder")
	t.Setenv("OPENAI_API_BASE", server.URL)
	o := testOptions(t)
	o.Offline = false
	p, err := newProvider(o)
	if err != nil {
		t.Fatal(err)
	}
	defer p.client.CloseIdleConnections()
	r, err := run(context.Background(), fixture(t), embeddedCases, o, p)
	if err != nil {
		t.Fatal(err)
	}
	if r.Success || calls.Load() != 1 || r.CallsAttempted != 1 || len(r.Records) != 20 || r.CasesSkipped != 19 || !r.Records[0].Provider.Fatal || r.Records[0].Provider.FullResponse == "" {
		t.Fatal("fatal error was retried, discarded, or failed to stop batch")
	}
	b, err := os.ReadFile(o.Out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "local-unit-test-placeholder") || strings.Contains(string(b), server.URL) {
		t.Fatal("report leaked credential or endpoint")
	}
}

func TestHTTPNoRetryAndLengthIsIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"transient_503_is_not_retried", 503, `{"error":{"message":"temporary outage"}}`, true},
		{"length_is_incomplete", 200, `{"choices":[{"finish_reason":"length","message":{"content":"{\"schema_version\":1,\"summary\":\"looks valid but truncated\"}"}}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			t.Setenv("OPENAI_API_KEY", "local-unit-test-placeholder")
			t.Setenv("OPENAI_API_BASE", server.URL)
			p, err := newProvider(testOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			defer p.client.CloseIdleConnections()
			out, err := p.Generate(context.Background(), agent.ModelRequest{Model: "local", MaxOutputTokens: 900, Instructions: "local protocol only"}, nil)
			if (err != nil) != tc.wantErr || calls.Load() != 1 {
				t.Fatal("incorrect error or hidden retry")
			}
			if !tc.wantErr {
				if out.Complete || !out.Usage.Unknown {
					t.Fatal("length or missing usage not retained")
				}
				if _, err := parseCandidate(out); err == nil {
					t.Fatal("incomplete response accepted")
				}
			}
		})
	}
}

func TestBudgetAndCanceledRunRetainSkippedRecords(t *testing.T) {
	o := testOptions(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, err := run(ctx, fixture(t), embeddedCases, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Records) != 20 || r.CallsAttempted != 0 || r.CasesSkipped != 20 || r.Success {
		t.Fatal("global cancellation discarded cases or made calls")
	}
}

func TestFatalClassification(t *testing.T) {
	for _, body := range []string{"Insufficient credits", "Unsupported model x", "model_not_found", "Unsupported value: reasoning.effort", "LLM request exceeds single-call budget"} {
		if !fatalProviderError(200, body) {
			t.Errorf("not classified fatal: %s", body)
		}
	}
	if fatalProviderError(503, "temporary outage") {
		t.Fatal("transient error incorrectly marked fatal")
	}
}
