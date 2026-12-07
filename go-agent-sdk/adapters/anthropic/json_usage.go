package anthropic

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

const maxJSONDepth = 128

func identity(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= maxIdentityBytes && utf8.ValidString(s)
}
func present(raw json.RawMessage) bool {
	return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
func jsonObject(raw []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) && validJSON(raw)
}

// encoding/json accepts duplicate keys and invalid UTF-8 by default; neither is
// acceptable for tool arguments or protocol envelopes. Limit nesting as well.
func validJSON(data []byte) bool {
	if !utf8.Valid(data) || !json.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > maxJSONDepth {
			return false
		}
		token, err := d.Token()
		if err != nil {
			return false
		}
		opening, container := token.(json.Delim)
		if !container {
			return true
		}
		switch opening {
		case '{':
			keys := map[string]bool{}
			for d.More() {
				keyToken, err := d.Token()
				key, ok := keyToken.(string)
				if err != nil || !ok || keys[key] {
					return false
				}
				keys[key] = true
				if !walk(depth + 1) {
					return false
				}
			}
		case '[':
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
		default:
			return false
		}
		_, err = d.Token()
		return err == nil
	}
	return walk(0)
}

type tokenCounter struct {
	n     int64
	known bool
}
type usageState struct {
	input, output, creation, read tokenCounter
}

func (u *usageState) apply(raw json.RawMessage, result *agent.Usage) error {
	if !present(raw) {
		return nil
	}
	if !jsonObject(raw) {
		return protocol("malformed usage object")
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		return protocol("malformed usage")
	}
	var first error
	merge := func(name string, counter *tokenCounter) {
		raw, exists := values[name]
		if !exists {
			return
		}
		var n int64
		if !present(raw) || json.Unmarshal(raw, &n) != nil || n < 0 || counter.known && n < counter.n {
			if first == nil {
				first = protocol("invalid or decreasing usage counter")
			}
			return
		}
		counter.n, counter.known = n, true
	}
	merge("input_tokens", &u.input)
	merge("cache_creation_input_tokens", &u.creation)
	merge("cache_read_input_tokens", &u.read)
	merge("output_tokens", &u.output)
	// Optional cache counters absent from a version-2023 text usage snapshot mean
	// zero, not unknown. Once supplied, each counter must remain monotonic.
	input := u.input.n
	validSum := input <= math.MaxInt64-u.creation.n
	if validSum {
		input += u.creation.n
		validSum = input <= math.MaxInt64-u.read.n
	}
	if validSum {
		input += u.read.n
		validSum = input <= math.MaxInt64-u.output.n
	}
	if !validSum {
		if first == nil {
			first = protocol("usage token sum overflows int64")
		}
		// Preserve the last safe aggregate, rather than an overflowed Tokens().
		// Independently known output is retained only when its sum stays safe.
		if result.InputTokens <= math.MaxInt64-u.output.n {
			result.OutputTokens = u.output.n
		}
	} else {
		result.InputTokens, result.OutputTokens = input, u.output.n
	}
	result.Unknown = !u.input.known || !u.output.known || first != nil
	return first
}
