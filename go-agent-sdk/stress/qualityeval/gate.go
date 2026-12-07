package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func policyFor(c evalCase) agent.SummaryQualityPolicy {
	p := agent.SummaryQualityPolicy{MinSummaryRunes: 24, RequireSourceCoverage: true, MaxSummaryGenerations: 3}
	for _, f := range c.RequiredFacts {
		p.RequiredFacts = append(p.RequiredFacts, agent.SummaryFact{ID: f.ID, SourceMessageIDs: append([]agent.MessageID(nil), f.SourceMessageIDs...), ExactText: f.ExactText})
	}
	return p
}

func attachPolicy(in *agent.CompactionInput, c evalCase) error {
	p := policyFor(c)
	if _, err := agent.NormalizeSummaryQuality(&p); err != nil {
		return err
	}
	in.Snapshot.Configuration.Policy.Quality = &p
	if in.Snapshot.View != nil {
		in.Snapshot.View.SummaryGeneration = 1
	}
	return nil
}

func buildRequest(in agent.CompactionInput, c evalCase) (agent.ModelRequest, string, error) {
	r, err := (agent.DefaultCompressor{}).BuildRequest(in)
	if err != nil {
		return r, "", err
	}
	// Evaluate the DEFAULT prompt verbatim, not an evaluation-specific replacement.
	// A missing native policy integration is a preflight failure before paid calls.
	var facts []agent.SummaryFact
	for _, m := range r.Messages {
		var payload struct {
			RequiredFacts []agent.SummaryFact `json:"host_required_facts"`
		}
		if json.Unmarshal([]byte(m.Text), &payload) == nil {
			facts = append(facts, payload.RequiredFacts...)
		}
	}
	if string(marshal(facts)) != string(marshal(policyFor(c).RequiredFacts)) {
		return r, "", fmt.Errorf("SDK default prompt must emit the configured host_required_facts before evaluation")
	}
	return r, "sdk_native_policy", nil
}

func validate(ctx context.Context, in agent.CompactionInput, s agent.ContextSummary, c evalCase) error {
	return agent.ValidateContextSummary(ctx, in, s, policyFor(c), nil)
}

type gateProbe struct {
	Name           string `json:"name"`
	ExpectedAccept bool   `json:"expected_accept"`
	ActualAccept   bool   `json:"actual_accept"`
	Passed         bool   `json:"passed"`
	Error          string `json:"error,omitempty"`
}

func offlineProbes(ctx context.Context, in agent.CompactionInput, c evalCase) []gateProbe {
	probes := []gateProbe{}
	check := func(name string, input agent.CompactionInput, candidate agent.ContextSummary, want bool) {
		err := validate(ctx, input, candidate, c)
		p := gateProbe{Name: name, ExpectedAccept: want, ActualAccept: err == nil, Passed: (err == nil) == want}
		if err != nil {
			p.Error = err.Error()
		}
		probes = append(probes, p)
	}
	check("human_golden_accept", in, c.Golden, true)
	missing := c.Golden
	missing.References = append([]agent.ContextReference(nil), c.Golden.References[1:]...)
	check("missing_source_coverage_reject", in, missing, false)
	fake := c.Golden
	fake.References = append(append([]agent.ContextReference(nil), c.Golden.References...), agent.ContextReference{MessageID: "synthetic-nonexistent-source"})
	check("invented_reference_reject", in, fake, false)
	short := agent.ContextSummary{SchemaVersion: 1, Summary: "ok", References: c.Golden.References}
	check("too_short_reject", in, short, false)
	// Explicit fault injection is only an offline gate test, never an LLM proxy.
	for _, f := range c.RequiredFacts {
		omit := c.Golden
		omit.Summary = strings.ReplaceAll(omit.Summary, f.ExactText, "[deliberately omitted]")
		mutate := func(xs []string) []string {
			y := append([]string(nil), xs...)
			for i := range y {
				y[i] = strings.ReplaceAll(y[i], f.ExactText, "[deliberately omitted]")
			}
			return y
		}
		omit.Attempted = mutate(omit.Attempted)
		omit.Progress = mutate(omit.Progress)
		omit.Failures = mutate(omit.Failures)
		omit.OpenQuestions = mutate(omit.OpenQuestions)
		omit.Inferences = mutate(omit.Inferences)
		check("omitted_required_fact_reject:"+f.ID, in, omit, false)
	}
	maxGen := in
	maxGen.Snapshot.View = &agent.ContextView{Summary: &c.Golden, SummaryGeneration: policyFor(c).MaxSummaryGenerations}
	check("generation_limit_reject", maxGen, c.Golden, false)
	return probes
}

func parseCandidate(out agent.ModelResponse) (agent.ContextSummary, error) {
	return (agent.DefaultCompressor{}).ParseResponse(out)
}

func protocolProbes(c evalCase) []gateProbe {
	probes := []gateProbe{}
	check := func(name string, r agent.ModelResponse, want bool) {
		_, err := parseCandidate(r)
		p := gateProbe{Name: name, ExpectedAccept: want, ActualAccept: err == nil, Passed: (err == nil) == want}
		if err != nil {
			p.Error = err.Error()
		}
		probes = append(probes, p)
	}
	check("parser_human_golden_accept", agent.ModelResponse{Text: string(marshal(c.Golden)), Complete: true}, true)
	check("parser_incomplete_reject", agent.ModelResponse{Text: string(marshal(c.Golden)), Complete: false}, false)
	check("parser_extra_json_reject", agent.ModelResponse{Text: string(marshal(c.Golden)) + " {}", Complete: true}, false)
	check("parser_tools_reject", agent.ModelResponse{Text: string(marshal(c.Golden)), Complete: true, Calls: []agent.ToolCall{{ID: "synthetic-tool", Name: "forbidden"}}}, false)
	return probes
}

func preflight(d dataset, o options) error {
	for i, c := range d.Cases {
		var previous *agent.ContextSummary
		var predecessor *evalCase
		if c.Predecessor != "" {
			for j := 0; j < i; j++ {
				if d.Cases[j].ID == c.Predecessor {
					predecessor = &d.Cases[j]
					previous = &predecessor.Golden
					break
				}
			}
		}
		in, err := makeInput(c, o.Model, o.MaxCompletionTokens, previous, predecessor)
		if err != nil {
			return err
		}
		if _, _, err := buildRequest(in, c); err != nil {
			return fmt.Errorf("%s preflight build: %w", c.ID, err)
		}
		if err := validate(context.Background(), in, c.Golden, c); err != nil {
			return fmt.Errorf("%s preflight source gate: %w", c.ID, err)
		}
	}
	return nil
}
