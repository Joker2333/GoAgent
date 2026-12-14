package openai

import (
	"encoding/json"
	"testing"
)

func TestNormalizeUsageAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, raw     string
		input, output int64
		known         bool
	}{
		{"simple", `{"prompt_tokens":7,"completion_tokens":3}`, 7, 3, true},
		{"standard_cached_subset", `{"prompt_tokens":2000,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":1868},"total_tokens":2050}`, 2000, 50, true},
		{"cache_included", `{"prompt_tokens":2000,"completion_tokens":50,"prompt_tokens_details":{"cache_creation_input_tokens":114,"cache_read_input_tokens":1868,"cached_tokens":1868},"total_tokens":2050}`, 2000, 50, true},
		{"cache_excluded", `{"prompt_tokens":2,"completion_tokens":50,"prompt_tokens_details":{"cache_creation_input_tokens":114,"cache_read_input_tokens":1868,"cached_tokens":1868},"total_tokens":2034}`, 1984, 50, true},
		{"top_level_cache", `{"prompt_tokens":2,"completion_tokens":50,"cache_creation_input_tokens":114,"cache_read_input_tokens":1868,"total_tokens":2034}`, 1984, 50, true},
		{"equal_aliases_not_additive", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":7,"prompt_tokens_details":{"cache_read_input_tokens":7},"total_tokens":12}`, 9, 3, true},
		{"conflicting_aliases", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":7,"prompt_tokens_details":{"cache_read_input_tokens":8},"total_tokens":12}`, 2, 3, false},
		{"total_mismatch", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":7,"total_tokens":13}`, 2, 3, false},
		{"cached_not_additive", `{"prompt_tokens":2,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":7},"total_tokens":12}`, 2, 3, false},
		{"cache_cannot_exceed_included_input", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":7,"total_tokens":5}`, 2, 3, false},
		{"cached_cannot_exceed_input", `{"prompt_tokens":2,"completion_tokens":3,"cached_tokens":7,"total_tokens":5}`, 2, 3, false},
		{"missing_total_cache", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":7}`, 2, 3, false},
		{"missing_total_cached", `{"prompt_tokens":2,"completion_tokens":3,"cached_tokens":1}`, 2, 3, false},
		{"zero_cache", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":0}`, 2, 3, true},
		{"missing", ``, 0, 0, false},
		{"null", `null`, 0, 0, false},
		{"array", `[]`, 0, 0, false},
		{"partial_input", `{"prompt_tokens":8}`, 8, 0, false},
		{"partial_output", `{"completion_tokens":8}`, 0, 8, false},
		{"null_input", `{"prompt_tokens":null,"completion_tokens":3}`, 0, 3, false},
		{"negative", `{"prompt_tokens":-1,"completion_tokens":3}`, 0, 3, false},
		{"fraction", `{"prompt_tokens":2,"completion_tokens":3.5}`, 2, 0, false},
		{"string", `{"prompt_tokens":"2","completion_tokens":3}`, 0, 3, false},
		{"null_total", `{"prompt_tokens":2,"completion_tokens":3,"total_tokens":null}`, 2, 3, false},
		{"fraction_total", `{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5.0}`, 2, 3, false},
		{"bad_details", `{"prompt_tokens":2,"completion_tokens":3,"prompt_tokens_details":[]}`, 2, 3, false},
		{"null_details", `{"prompt_tokens":2,"completion_tokens":3,"prompt_tokens_details":null}`, 2, 3, false},
		{"null_cache", `{"prompt_tokens":2,"completion_tokens":3,"cached_tokens":null,"total_tokens":5}`, 2, 3, false},
		{"integer_overflow", `{"prompt_tokens":9223372036854775808,"completion_tokens":3}`, 0, 3, false},
		{"sum_overflow", `{"prompt_tokens":9223372036854775807,"completion_tokens":1}`, 9223372036854775807, 1, false},
		{"total_overflow", `{"prompt_tokens":2,"completion_tokens":3,"total_tokens":9223372036854775808}`, 2, 3, false},
		{"cache_overflow", `{"prompt_tokens":2,"completion_tokens":3,"cache_read_input_tokens":9223372036854775808,"total_tokens":5}`, 2, 3, false},
		{"cache_sum_overflow", `{"prompt_tokens":2,"completion_tokens":3,"cache_creation_input_tokens":9223372036854775807,"cache_read_input_tokens":1,"total_tokens":5}`, 2, 3, false},
		{"max_valid", `{"prompt_tokens":9223372036854775806,"completion_tokens":1,"total_tokens":9223372036854775807}`, 9223372036854775806, 1, true},
		{"duplicate_key", `{"prompt_tokens":2,"prompt_tokens":2,"completion_tokens":3}`, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := NormalizeUsage(json.RawMessage(tc.raw))
			if u.InputTokens != tc.input || u.OutputTokens != tc.output || u.Unknown == tc.known {
				t.Fatalf("usage %+v; want input %d output %d known %v", u, tc.input, tc.output, tc.known)
			}
		})
	}
}
