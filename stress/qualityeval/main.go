// Command qualityeval runs 20 public synthetic summary regressions through the
// repository compressor and quality gate. It is not a production benchmark.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"
)

func main() { os.Exit(realMain()) }

func realMain() int {
	var o options
	flag.BoolVar(&o.Offline, "offline", false, "zero-network self-check using explicit human-authored golden summaries, not LLM output")
	flag.StringVar(&o.Model, "model", "", "exact provider model ID (required online; no implicit paid provider/model)")
	flag.StringVar(&o.CasesPath, "cases", "", "optional schema-v1 dataset JSON; default is embedded public cases.json")
	flag.StringVar(&o.Out, "out", "stress/qualityeval/results.json", "JSON report path (atomic checkpoints; overwrite explicitly chosen path)")
	flag.IntVar(&o.MaxCalls, "max-calls", 20, "total POST attempt budget, 1..20, never retried")
	flag.IntVar(&o.MaxCompletionTokens, "max-completion-tokens", 900, "per-call output cap, 512..1200")
	flag.StringVar(&o.TokenParameter, "token-parameter", "max_completion_tokens", "wire cap parameter: max_completion_tokens or max_tokens")
	flag.StringVar(&o.ReasoningEffort, "reasoning-effort", "low", "reasoning.effort value; use omit for providers without that parameter; never sends temperature")
	flag.DurationVar(&o.Timeout, "timeout", 10*time.Minute, "global evaluation timeout (including all serial requests)")
	flag.DurationVar(&o.RequestTimeout, "request-timeout", 75*time.Second, "per-POST timeout, also bounded by global timeout")
	flag.Parse()
	if flag.NArg() != 0 || o.Out == "" || o.MaxCalls < 1 || o.MaxCalls > 20 || o.MaxCompletionTokens < 512 || o.MaxCompletionTokens > 1200 || o.Timeout <= 0 || o.RequestTimeout <= 0 || (o.TokenParameter != "max_completion_tokens" && o.TokenParameter != "max_tokens") || o.ReasoningEffort == "" {
		fmt.Fprintln(os.Stderr, "invalid arguments; run with --help (maximum 20 calls, cap 512..1200)")
		return 2
	}
	if !o.Offline && o.Model == "" {
		fmt.Fprintln(os.Stderr, "online mode requires explicit --model; no calls made")
		return 2
	}
	if o.Offline && o.Model == "" {
		o.Model = "offline-no-llm"
	}
	b := embeddedCases
	if o.CasesPath != "" {
		var err error
		b, err = os.ReadFile(o.CasesPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot read --cases file")
			return 2
		}
	}
	d, err := loadDataset(b)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dataset validation:", err)
		return 2
	}
	// Catch missing SDK integration or invalid fixture sources BEFORE touching an
	// online provider. No Python quality-gate implementation is involved.
	if err := preflight(d, o); err != nil {
		fmt.Fprintln(os.Stderr, "SDK/fixture preflight:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Timeout)
	defer cancel()
	var p *genericOpenAICompatible
	if !o.Offline {
		p, err = newProvider(o)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		defer p.client.CloseIdleConnections()
	}
	r, err := run(ctx, d, b, o, p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "report write/evaluation failed")
		return 2
	}
	fmt.Printf("mode=%s accepted=%d rejected=%d skipped=%d calls=%d probes=%d probe_failures=%d success=%t\n", r.Mode, r.CasesAccepted, r.CasesRejected, r.CasesSkipped, r.CallsAttempted, r.ProbeChecks, r.ProbeFailures, r.Success)
	if !r.Success {
		return 1
	}
	return 0
}
