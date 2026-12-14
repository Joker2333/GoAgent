package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// Limits apply to decompressed wire bytes, including ignored SSE metadata.
// No single line/event may exceed 1 MiB; a response is limited to 16 MiB.
// Calls are limited to 128, identifiers/names to 1 KiB, JSON nesting to 128.
// These limits are fixed deliberately, so compatible servers cannot turn a
// malformed or never-ending stream into unbounded retained response memory.
const (
	maxEventBytes     = 1 << 20
	maxResponseBytes  = 16 << 20
	maxErrorBodyBytes = 64 << 10
	maxCalls          = 128
	maxIdentityBytes  = 1024
	maxJSONDepth      = 128
)

var errResponseTooLarge = errors.New("response exceeds byte limit")

type boundedReader struct {
	r         io.Reader
	remaining int64
}

func (r *boundedReader) Read(p []byte) (int, error) {
	if int64(len(p)) > r.remaining+1 {
		p = p[:r.remaining+1]
	}
	n, err := r.r.Read(p)
	if int64(n) > r.remaining {
		allowed := int(r.remaining)
		r.remaining = 0
		return allowed, errResponseTooLarge
	}
	r.remaining -= int64(n)
	return n, err
}

// scanSSELines supports LF, CRLF and bare CR, including split CRLF reads.
func scanSSELines(data []byte, atEOF bool) (int, []byte, error) {
	for i, c := range data {
		if c == '\n' {
			return i + 1, data[:i], nil
		}
		if c == '\r' {
			if i+1 == len(data) && !atEOF {
				return 0, nil, nil
			}
			if i+1 < len(data) && data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) != 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func readStream(ctx context.Context, body io.Reader, result *agent.ModelResponse, emit func(agent.ModelDelta) error) error {
	scanner := bufio.NewScanner(&boundedReader{r: body, remaining: maxResponseBytes})
	scanner.Split(scanSSELines)
	scanner.Buffer(make([]byte, 4096), maxEventBytes+2)
	state := streamState{calls: make(map[int]*partialCall), ids: make(map[string]int)}
	var data strings.Builder
	eventType, eventBytes, hasData, firstLine := "", 0, false, true
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			firstLine = false
		}
		eventBytes += len(line) + 1
		if eventBytes > maxEventBytes {
			return protocol("SSE event exceeds byte limit")
		}
		if line == "" {
			if hasData {
				if eventType != "" && eventType != "message" && eventType != "error" {
					return protocol("unsupported SSE event type")
				}
				done, err := state.consume(ctx, data.String(), eventType, result, emit)
				if err != nil {
					return err
				}
				if done {
					return nil
				}
			}
			data.Reset()
			eventType, eventBytes, hasData = "", 0, false
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		case "event":
			eventType = value
			// SSE id, retry and unknown metadata fields do not affect completion.
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, errResponseTooLarge) || errors.Is(err, bufio.ErrTooLong) {
			return protocol("SSE response or line exceeds byte limit")
		}
		return fmt.Errorf("openai: %w: %v", agent.ErrStreamIncomplete, err)
	}
	// An unframed last data line is never dispatched at EOF. A finish_reason
	// alone is insufficient; the provider must explicitly frame [DONE].
	return fmt.Errorf("openai: %w: EOF before a framed [DONE] event", agent.ErrStreamIncomplete)
}

type streamState struct {
	text        strings.Builder
	calls       map[int]*partialCall
	ids         map[string]int
	finish      string
	chunkID     string
	usage       usageState
	terminalErr error
}

type partialCall struct {
	id string
	// synthetic marks an id this adapter issued because the gateway's was
	// missing or unusable; a real id arriving later replaces it.
	synthetic bool
	name      strings.Builder
	arguments strings.Builder
}

// freeID returns an id nobody in this response uses yet, derived from the
// call's index.
func (s *streamState) freeID(index int) string {
	for n := 0; ; n++ {
		id := fmt.Sprintf("gen-%d", index)
		if n > 0 {
			id = fmt.Sprintf("%s-%d", id, n)
		}
		if _, taken := s.ids[id]; !taken {
			return id
		}
	}
}

type streamEnvelope struct {
	ID      json.RawMessage `json:"id"`
	Object  json.RawMessage `json:"object"`
	Choices json.RawMessage `json:"choices"`
	Usage   json.RawMessage `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

type streamChoice struct {
	Index        *int         `json:"index"`
	Delta        *streamDelta `json:"delta"`
	FinishReason *string      `json:"finish_reason"`
}

type streamDelta struct {
	Role         *string         `json:"role"`
	Content      *string         `json:"content"`
	Refusal      *string         `json:"refusal"`
	ToolCalls    []streamCall    `json:"tool_calls"`
	FunctionCall json.RawMessage `json:"function_call"`
}

type streamCall struct {
	Index    *int    `json:"index"`
	ID       *string `json:"id"`
	Type     *string `json:"type"`
	Function *struct {
		Name      *string `json:"name"`
		Arguments *string `json:"arguments"`
	} `json:"function"`
}

func (s *streamState) consume(ctx context.Context, payload, eventType string, result *agent.ModelResponse, emit func(agent.ModelDelta) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if payload == "[DONE]" {
		if eventType == "error" || s.finish == "" {
			return false, fmt.Errorf("openai: %w: premature [DONE]", agent.ErrStreamIncomplete)
		}
		if s.terminalErr != nil {
			if !result.Usage.Unknown {
				result.Metering = agent.MeteringSettled
			}
			return true, s.terminalErr
		}
		calls, err := s.completeCalls()
		if err != nil {
			return false, err
		}
		if s.finish == "tool_calls" && len(calls) == 0 || s.finish == "stop" && len(calls) != 0 {
			return false, protocol("finish_reason does not match assembled tool calls")
		}
		result.Calls, result.Complete = calls, true
		if !result.Usage.Unknown {
			result.Metering = agent.MeteringSettled
		}
		return true, nil
	}
	if !validJSON([]byte(payload)) || !strings.HasPrefix(strings.TrimSpace(payload), "{") {
		return false, protocol("malformed SSE JSON payload")
	}
	var envelope streamEnvelope
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return false, protocol("malformed SSE payload")
	}
	// Preserve valid usage even if another field in this event fails validation.
	if len(envelope.Usage) != 0 {
		result.RawUsage = append(json.RawMessage(nil), envelope.Usage...)
	}
	if err := s.usage.apply(envelope.Usage, &result.Usage); err != nil {
		return false, err
	}
	if eventType == "error" || present(envelope.Error) {
		if contextWindowExceeded(envelope.Error) {
			return false, contextWindowError()
		}
		return false, &agent.RuntimeError{Code: "provider_error", Message: "openai: provider returned a streaming error"}
	}
	if present(envelope.ID) {
		var id string
		if json.Unmarshal(envelope.ID, &id) != nil || strings.TrimSpace(id) == "" || len(id) > maxIdentityBytes {
			return false, protocol("invalid response ID")
		}
		if s.chunkID != "" && id != s.chunkID {
			return false, protocol("response ID changed within stream")
		}
		s.chunkID = id
		if result.ProviderRequestID == "" {
			result.ProviderRequestID = id
		}
	}
	if present(envelope.Object) {
		var object string
		if json.Unmarshal(envelope.Object, &object) != nil || object != "chat.completion.chunk" {
			return false, protocol("expected a chat-completion chunk")
		}
	}
	var choices []streamChoice
	if !present(envelope.Choices) || json.Unmarshal(envelope.Choices, &choices) != nil || choices == nil {
		return false, protocol("invalid or missing choices")
	}
	if len(choices) == 0 {
		if !present(envelope.Usage) {
			return false, protocol("empty choices without usage")
		}
		return false, nil
	}
	if len(choices) != 1 || choices[0].Index == nil || *choices[0].Index != 0 {
		return false, protocol("expected exactly one choice at index zero")
	}
	if s.finish != "" {
		return false, protocol("choice received after finish_reason")
	}
	choice := choices[0]
	if choice.Delta == nil {
		return false, protocol("missing choice delta")
	}
	delta := choice.Delta
	if delta.Role != nil && *delta.Role != "assistant" {
		return false, protocol("invalid assistant delta role")
	}
	if delta.Refusal != nil && *delta.Refusal != "" {
		s.terminalErr = &agent.RuntimeError{Code: "provider_error", Message: "openai: response refused"}
	}
	if present(delta.FunctionCall) {
		return false, protocol("legacy function_call deltas are unsupported")
	}
	if delta.Content != nil && *delta.Content != "" {
		s.text.WriteString(*delta.Content)
		result.Text = s.text.String()
		if emit != nil {
			if err := emit(agent.ModelDelta{Text: *delta.Content}); err != nil {
				return false, err
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	for _, call := range delta.ToolCalls {
		if err := s.addCall(call); err != nil {
			return false, err
		}
	}
	if choice.FinishReason != nil {
		switch *choice.FinishReason {
		case "stop", "tool_calls":
			s.finish = *choice.FinishReason
		case "length", "content_filter":
			s.finish = *choice.FinishReason
			re := &agent.RuntimeError{Code: "provider_error", Message: "openai: response terminated with " + *choice.FinishReason}
			if *choice.FinishReason == "length" {
				re.Partial = s.text.String() // hosts may stitch a continuation
			}
			s.terminalErr = re
		default:
			return false, protocol("unsupported finish_reason " + strconv.Quote(*choice.FinishReason))
		}
	}
	return false, nil
}

func (s *streamState) addCall(delta streamCall) error {
	if delta.Index == nil || *delta.Index < 0 || *delta.Index >= maxCalls {
		return protocol("tool-call index missing or outside limit")
	}
	index := *delta.Index
	call := s.calls[index]
	if call == nil {
		call = &partialCall{}
		s.calls[index] = call
	}
	if delta.Type != nil && *delta.Type != "function" {
		return protocol("unsupported tool-call type")
	}
	if delta.ID != nil {
		id := strings.TrimSpace(*delta.ID)
		switch {
		case id == "" || len(id) > maxIdentityBytes:
			// Some OpenAI-compatible backends omit the id or emit an oversized
			// one. The id only pairs a call with its result inside this one
			// conversation, and both ends are written here, so a stable
			// synthetic id is a faithful repair. Failing the response ended
			// whole agent trees in production over a field nobody else reads.
			if call.id == "" {
				call.id, call.synthetic = s.freeID(index), true
				s.ids[call.id] = index
			}
		case call.id != "" && call.id != id:
			if !call.synthetic {
				return protocol("tool-call ID changed for an index")
			}
			// The real id arrived after the malformed one: adopt it if free.
			if previous, exists := s.ids[id]; !exists || previous == index {
				delete(s.ids, call.id)
				call.id, call.synthetic = id, false
				s.ids[id] = index
			}
		case call.id == "":
			if previous, exists := s.ids[id]; exists && previous != index {
				return protocol("duplicate tool-call ID")
			}
			call.id, s.ids[id] = id, index
		}
	}
	if delta.Function != nil {
		if delta.Function.Name != nil {
			if call.name.Len()+len(*delta.Function.Name) > maxIdentityBytes {
				return protocol("tool-call name exceeds limit")
			}
			call.name.WriteString(*delta.Function.Name)
		}
		if delta.Function.Arguments != nil {
			call.arguments.WriteString(*delta.Function.Arguments)
		}
	}
	return nil
}

func (s *streamState) completeCalls() ([]agent.ToolCall, error) {
	indices := make([]int, 0, len(s.calls))
	for index := range s.calls {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var calls []agent.ToolCall
	for expected, index := range indices {
		call := s.calls[index]
		if index != expected || strings.TrimSpace(call.id) == "" || strings.TrimSpace(call.name.String()) == "" {
			return nil, protocol("incomplete tool-call index, ID or function name")
		}
		arguments := []byte(call.arguments.String())
		if !validJSON(arguments) {
			return nil, protocol("invalid final tool-call arguments JSON")
		}
		calls = append(calls, agent.ToolCall{ID: call.id, Name: call.name.String(), Arguments: json.RawMessage(arguments)})
	}
	return calls, nil
}

func present(raw json.RawMessage) bool {
	return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

type usageState struct{ inputKnown, outputKnown, cacheUnknown bool }

func (s *usageState) apply(raw json.RawMessage, result *agent.Usage) error {
	if !present(raw) {
		return nil
	}
	if handled, err := s.applyCacheUsage(raw, result); handled {
		return err
	}
	var usage struct {
		Input  json.RawMessage `json:"prompt_tokens"`
		Output json.RawMessage `json:"completion_tokens"`
		Total  json.RawMessage `json:"total_tokens"`
	}
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") || json.Unmarshal(raw, &usage) != nil {
		return protocol("malformed usage")
	}
	var firstErr error
	merge := func(raw json.RawMessage, counter *int64, known *bool) {
		if !present(raw) {
			return
		}
		var count int64
		if json.Unmarshal(raw, &count) != nil || count < 0 || *known && count < *counter {
			if firstErr == nil {
				firstErr = protocol("invalid or decreasing usage counter")
			}
			return
		}
		*counter, *known = count, true
	}
	merge(usage.Input, &result.InputTokens, &s.inputKnown)
	merge(usage.Output, &result.OutputTokens, &s.outputKnown)
	if result.InputTokens > math.MaxInt64-result.OutputTokens {
		// Preserve independently valid counters without exposing an overflowed
		// Usage.Tokens sum to the runtime.
		result.OutputTokens = 0
		s.outputKnown = false
		if firstErr == nil {
			firstErr = protocol("usage token sum overflows int64")
		}
	}
	if present(usage.Total) {
		var total int64
		if json.Unmarshal(usage.Total, &total) != nil || total < 0 || s.inputKnown && s.outputKnown && total != result.InputTokens+result.OutputTokens {
			if firstErr == nil {
				firstErr = protocol("invalid usage total")
			}
		}
	}
	result.Unknown = !s.inputKnown || !s.outputKnown || s.cacheUnknown || firstErr != nil
	return firstErr
}

// validJSON rejects malformed UTF-8, duplicate object keys and excessive
// nesting as well as ordinary JSON syntax errors. Duplicate keys are ambiguous
// for security-sensitive arguments, even though encoding/json accepts them.
func validJSON(data []byte) bool {
	if !utf8.Valid(data) || !json.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > maxJSONDepth {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delim, container := token.(json.Delim)
		if !container {
			return true
		}
		switch delim {
		case '{':
			keys := make(map[string]bool)
			for decoder.More() {
				token, err = decoder.Token()
				key, ok := token.(string)
				if err != nil || !ok || keys[key] || !value(depth+1) {
					return false
				}
				keys[key] = true
			}
		case '[':
			for decoder.More() {
				if !value(depth + 1) {
					return false
				}
			}
		default:
			return false
		}
		_, err = decoder.Token()
		return err == nil
	}
	return value(0)
}
