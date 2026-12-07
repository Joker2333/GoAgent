package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type options struct {
	Offline             bool          `json:"offline"`
	Model               string        `json:"model"`
	MaxCalls            int           `json:"max_calls"`
	MaxCompletionTokens int           `json:"max_completion_tokens"`
	TokenParameter      string        `json:"token_parameter"`
	ReasoningEffort     string        `json:"reasoning_effort"`
	Timeout             time.Duration `json:"global_timeout_nanoseconds"`
	RequestTimeout      time.Duration `json:"request_timeout_nanoseconds"`
	CasesPath           string        `json:"-"`
	Out                 string        `json:"-"`
}

type validity struct {
	ExpectedGateAccept bool   `json:"expected_gate_accept"`
	ParseEvaluated     bool   `json:"parse_evaluated"`
	ParseValid         bool   `json:"parse_valid"`
	GateEvaluated      bool   `json:"gate_evaluated"`
	GateAccept         bool   `json:"gate_accept"`
	ExpectationMatched bool   `json:"expectation_matched"`
	ParseError         string `json:"parse_error,omitempty"`
	GateError          string `json:"gate_error,omitempty"`
}

type estimates struct {
	Method         string `json:"method"`
	SDKInput       int64  `json:"sdk_input_tokens_estimate"`
	SDKOutput      int64  `json:"sdk_summary_output_tokens_estimate"`
	RawOutputBytes int    `json:"raw_output_utf8_bytes"`
}

type caseRecord struct {
	CaseID           string                     `json:"case_id"`
	Title            string                     `json:"title"`
	Language         string                     `json:"language"`
	Tags             []string                   `json:"tags"`
	Predecessor      string                     `json:"predecessor,omitempty"`
	Generation       int                        `json:"summary_generation"`
	Status           string                     `json:"status"`
	OutputOrigin     string                     `json:"output_origin"`
	StartedAt        time.Time                  `json:"started_at"`
	LatencyMS        float64                    `json:"latency_ms"`
	PromptPolicyMode string                     `json:"prompt_policy_mode,omitempty"`
	Input            *agent.CompactionInput     `json:"compaction_input,omitempty"`
	SDKRequest       *agent.ModelRequest        `json:"sdk_request,omitempty"`
	QualityPolicy    agent.SummaryQualityPolicy `json:"quality_policy"`
	Provider         *providerMetadata          `json:"provider,omitempty"`
	SDKUsage         agent.Usage                `json:"sdk_usage_from_provider"`
	FullOutput       string                     `json:"full_output"`
	Candidate        *agent.ContextSummary      `json:"candidate,omitempty"`
	Validity         validity                   `json:"validity"`
	FactRecall       factRecall                 `json:"fact_recall"`
	TokenEstimates   estimates                  `json:"token_estimates"`
	OfflineProbes    []gateProbe                `json:"offline_probes,omitempty"`
	Error            string                     `json:"error,omitempty"`
}

type report struct {
	SchemaVersion   int               `json:"schema_version"`
	DatasetID       string            `json:"dataset_id"`
	DatasetSHA256   string            `json:"dataset_sha256"`
	SDKSourceSHA256 map[string]string `json:"sdk_source_sha256"`
	Provenance      string            `json:"provenance"`
	Mode            string            `json:"mode"`
	Options         options           `json:"options"`
	StartedAt       time.Time         `json:"started_at"`
	CompletedAt     time.Time         `json:"completed_at"`
	Success         bool              `json:"success"`
	State           string            `json:"state"`
	CallsAttempted  int               `json:"calls_attempted"`
	CasesExpected   int               `json:"cases_expected"`
	CasesAccepted   int               `json:"cases_accepted"`
	CasesRejected   int               `json:"cases_rejected"`
	CasesSkipped    int               `json:"cases_skipped"`
	ProbeChecks     int               `json:"probe_checks"`
	ProbeFailures   int               `json:"probe_failures"`
	FatalReason     string            `json:"fatal_reason,omitempty"`
	Notes           []string          `json:"notes"`
	Records         []caseRecord      `json:"records"`
}

func newReport(d dataset, b []byte, o options) report {
	mode := "online"
	if o.Offline {
		mode = "offline_selftest_no_llm"
	}
	r := report{SchemaVersion: 1, DatasetID: d.DatasetID, DatasetSHA256: sha(b), SDKSourceSHA256: map[string]string{}, Provenance: d.Provenance, Mode: mode, Options: o, StartedAt: time.Now().UTC(), State: "running", CasesExpected: len(d.Cases), Records: []caseRecord{}, Notes: []string{
		"20 fixed, public, human-authored synthetic scenarios; NOT production samples or a real-business benchmark.",
		"Small exact-fact regressions do not establish general semantic fidelity, entailment, contradiction freedom, or safety.",
		"Offline candidates are explicit human-authored goldens and fault injections, NOT LLM output; offline makes zero HTTP calls.",
		"Online is serial, at most 20 POST attempts, one per case; no retry, no streaming, no fallback model; fatal credit/auth/unsupported errors stop dispatch.",
		"q19 then q20 are two actual model generations online. q20 sees q19's accepted generated summary plus new source, not original covered bodies. Failure of q19 skips q20.",
		"Validity uses the repository DefaultCompressor.ParseResponse and ValidateContextSummary source gate, not a Python/copied gate or an LLM judge.",
		"Exact fact recall is a disclosed string diagnostic, not a semantic judgment. Host exact facts are explicit compaction requirements, not hidden labels.",
		"Token estimates use SDK ByteTokenEstimator on SDK request/summary envelopes, a JSON bytes/3 heuristic; provider usage is separate and may be unavailable. They are not equivalent billing measures.",
		"Full outputs, malformed completions, provider errors, incomplete finish reasons and skipped cases are retained; no success-only filtering.",
	}}
	for _, f := range []string{"compaction.go", "context.go", "context_quality.go"} {
		if b, err := os.ReadFile(f); err == nil {
			r.SDKSourceSHA256[f] = sha(b)
		}
	}
	return r
}

func persist(path string, r report) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	// Atomic checkpoints preserve every completed failure if a later call times out.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func run(ctx context.Context, d dataset, b []byte, o options, provider *genericOpenAICompatible) (report, error) {
	r := newReport(d, b, o)
	accepted := map[string]agent.ContextSummary{}
	cases := map[string]evalCase{}
	for _, c := range d.Cases {
		cases[c.ID] = c
	}
	if err := persist(o.Out, r); err != nil {
		return r, err
	}
	for _, c := range d.Cases {
		start := time.Now()
		origin := "provider_model_output"
		if o.Offline {
			origin = "human_authored_offline_golden_not_llm"
		}
		generation := 1
		if c.Predecessor != "" {
			generation = 2
		}
		rec := caseRecord{CaseID: c.ID, Title: c.Title, Language: c.Language, Tags: c.Tags, Predecessor: c.Predecessor, Generation: generation, StartedAt: start.UTC(), Status: "pending", OutputOrigin: origin, QualityPolicy: policyFor(c), SDKUsage: agent.Usage{Unknown: true}, Validity: validity{ExpectedGateAccept: true}, FactRecall: recall(agent.ContextSummary{}, c.RequiredFacts), TokenEstimates: estimates{Method: "SDK ByteTokenEstimator: serialized SDK JSON bytes/3 heuristic, not provider tokenizer/billing"}}
		process := func() {
			if r.FatalReason != "" {
				rec.Status = "skipped_fatal"
				rec.Error = r.FatalReason
				return
			}
			if ctx.Err() != nil {
				rec.Status = "skipped_global_timeout"
				rec.Error = ctx.Err().Error()
				return
			}
			if !o.Offline && r.CallsAttempted >= o.MaxCalls {
				rec.Status = "skipped_call_budget"
				rec.Error = "maximum call budget reached"
				return
			}
			var previous *agent.ContextSummary
			var predecessor *evalCase
			if c.Predecessor != "" {
				p := cases[c.Predecessor]
				predecessor = &p
				if s, ok := accepted[c.Predecessor]; ok {
					previous = &s
				} else {
					rec.Status = "skipped_dependency"
					rec.Error = "predecessor has no accepted summary"
					return
				}
			}
			in, err := makeInput(c, o.Model, o.MaxCompletionTokens, previous, predecessor)
			if err != nil {
				rec.Status = "input_error"
				rec.Error = err.Error()
				return
			}
			rec.Input = &in
			req, policyMode, err := buildRequest(in, c)
			if err != nil {
				rec.Status = "build_error"
				rec.Error = err.Error()
				return
			}
			rec.SDKRequest = &req
			rec.PromptPolicyMode = policyMode
			rec.TokenEstimates.SDKInput, err = (agent.ByteTokenEstimator{}).Estimate(req)
			if err != nil {
				rec.Status = "estimate_error"
				rec.Error = err.Error()
				return
			}
			var out agent.ModelResponse
			if o.Offline {
				out = agent.ModelResponse{Text: string(marshal(c.Golden)), Complete: true, Usage: agent.Usage{Unknown: true}}
			} else {
				r.CallsAttempted++
				out, err = provider.Generate(ctx, req, nil)
				metadata := provider.metadata
				rec.Provider = &metadata
				if metadata.Fatal {
					r.FatalReason = "fatal provider credit/auth/unsupported/budget error; see failed case full_response"
				}
			}
			rec.SDKUsage = out.Usage
			rec.FullOutput = out.Text
			rec.TokenEstimates.RawOutputBytes = len(out.Text)
			rec.TokenEstimates.SDKOutput, _ = (agent.ByteTokenEstimator{}).Estimate(agent.ModelRequest{Model: o.Model, Purpose: "qualityeval_summary_size", Messages: []agent.Message{{Role: "user", Text: out.Text}}})
			if err != nil {
				rec.Status = "provider_error"
				rec.Error = err.Error()
				return
			}
			rec.Validity.ParseEvaluated = true
			s, err := parseCandidate(out)
			if err != nil {
				rec.Status = "parse_rejected"
				rec.Validity.ParseError = err.Error()
				return
			}
			rec.Validity.ParseValid = true
			rec.Candidate = &s
			rec.FactRecall = recall(s, c.RequiredFacts)
			rec.Validity.GateEvaluated = true
			err = validate(ctx, in, s, c)
			if err != nil {
				rec.Status = "gate_rejected"
				rec.Validity.GateError = err.Error()
			} else {
				rec.Status = "accepted"
				rec.Validity.GateAccept = true
				rec.Validity.ExpectationMatched = true
				accepted[c.ID] = s
			}
			if o.Offline {
				rec.OfflineProbes = append(offlineProbes(ctx, in, c), protocolProbes(c)...)
				for _, p := range rec.OfflineProbes {
					r.ProbeChecks++
					if !p.Passed {
						r.ProbeFailures++
					}
				}
			}
		}
		process()
		rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000
		r.Records = append(r.Records, rec)
		if rec.Status == "accepted" {
			r.CasesAccepted++
		} else if len(rec.Status) >= 7 && rec.Status[:7] == "skipped" {
			r.CasesSkipped++
		} else {
			r.CasesRejected++
		}
		if err := persist(o.Out, r); err != nil {
			return r, err
		}
		fmt.Printf("%s %-24s fact_exact=%d/%d calls=%d\n", c.ID, rec.Status, rec.FactRecall.Matched, rec.FactRecall.Expected, r.CallsAttempted)
	}
	r.CompletedAt = time.Now().UTC()
	r.State = "completed"
	r.Success = r.CasesAccepted == len(d.Cases) && r.ProbeFailures == 0
	if !r.Success {
		r.State = "completed_with_failures"
	}
	return r, persist(o.Out, r)
}
