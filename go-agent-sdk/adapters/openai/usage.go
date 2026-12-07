package openai

import (
	"encoding/json"
	"math"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// NormalizeUsage preserves individually valid counters and marks Unknown unless
// all accounting is consistent. Standard cached_tokens is a subset, never an
// additive counter. Compatible cache_creation/read counters may be included in
// prompt_tokens or excluded, but a nonzero cache counter requires total_tokens
// to disambiguate. Repeated equal top-level/detail aliases are not added twice.
// This function does not assert protocol completion; only an adapter can settle
// metering. Keep the original RawMessage separately for audit evidence.
func NormalizeUsage(raw json.RawMessage) agent.Usage {
	u := agent.Usage{Unknown: true}
	var fields map[string]json.RawMessage
	if !validJSON(raw) || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return u
	}
	count := func(v json.RawMessage) (int64, bool) {
		var n int64
		ok := present(v) && json.Unmarshal(v, &n) == nil && n >= 0
		return n, ok
	}
	prompt, promptOK := count(fields["prompt_tokens"])
	output, outputOK := count(fields["completion_tokens"])
	if promptOK {
		u.InputTokens = prompt
	}
	if outputOK {
		u.OutputTokens = output
	}
	if !promptOK || !outputOK || prompt > math.MaxInt64-output {
		return u
	}
	sum := prompt + output
	var details map[string]json.RawMessage
	if v, exists := fields["prompt_tokens_details"]; exists {
		if json.Unmarshal(v, &details) != nil || details == nil {
			return u
		}
	}
	var extra, cached int64
	nonzeroCache := false
	for _, name := range []string{"cache_creation_input_tokens", "cache_read_input_tokens", "cached_tokens"} {
		var value int64
		seen := false
		for _, source := range []map[string]json.RawMessage{fields, details} {
			if v, exists := source[name]; exists {
				n, ok := count(v)
				if !ok || (seen && n != value) {
					return u
				}
				value, seen = n, true
			}
		}
		nonzeroCache = nonzeroCache || value != 0
		if name == "cached_tokens" {
			cached = value
		} else {
			if extra > math.MaxInt64-value {
				return u
			}
			extra += value
		}
	}
	v, hasTotal := fields["total_tokens"]
	if !hasTotal {
		u.Unknown = nonzeroCache
		return u
	}
	total, totalOK := count(v)
	if !totalOK || total < sum {
		return u
	}
	input := prompt
	if total != sum {
		if total-sum != extra {
			return u
		}
		input = total - output
	}
	// Cache counters cannot describe more input than the normalized input.
	if extra > input || cached > input {
		return u
	}
	u.InputTokens, u.Unknown = input, false
	return u
}

// applyCacheUsage bridges complete cache-bearing snapshots to the legacy SSE
// snapshot merger. Plain partial input/output snapshots retain their old rules.
func (s *usageState) applyCacheUsage(raw json.RawMessage, result *agent.Usage) (bool, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false, nil
	}
	extended := false
	for _, key := range []string{"prompt_tokens_details", "cached_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		if _, ok := fields[key]; ok {
			extended = true
		}
	}
	if !extended {
		return false, nil
	}
	u := NormalizeUsage(raw)
	if !u.Unknown {
		if s.inputKnown && u.InputTokens < result.InputTokens || s.outputKnown && u.OutputTokens < result.OutputTokens {
			result.Unknown = true
			return true, protocol("decreasing usage snapshot")
		}
		*result = u
		s.inputKnown, s.outputKnown, s.cacheUnknown = true, true, false
		return true, nil
	}
	// Incomplete/ambiguous cache evidence is never promoted to known by a later
	// plain partial snapshot. A complete consistent cache snapshot can resolve it.
	s.cacheUnknown, result.Unknown = true, true
	for _, field := range []struct {
		key     string
		counter *int64
		known   *bool
	}{{"prompt_tokens", &result.InputTokens, &s.inputKnown}, {"completion_tokens", &result.OutputTokens, &s.outputKnown}} {
		var n int64
		if present(fields[field.key]) && json.Unmarshal(fields[field.key], &n) == nil && n >= 0 {
			if *field.known && n < *field.counter {
				return true, protocol("decreasing usage snapshot")
			}
			*field.counter, *field.known = n, true
		}
	}
	if result.InputTokens > math.MaxInt64-result.OutputTokens {
		result.OutputTokens, s.outputKnown = 0, false
	}
	return true, nil
}
