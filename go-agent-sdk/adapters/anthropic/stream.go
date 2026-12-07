package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

const (
	maxEventBytes     = 1 << 20
	maxResponseBytes  = 16 << 20
	maxErrorBodyBytes = 64 << 10
	maxEvents         = 32768
	maxBlocks         = 256
	maxCalls          = 128
	maxIdentityBytes  = 1024
	maxArgumentBytes  = 1 << 20
)

var errResponseLimit = errors.New("response byte limit")

type boundedReader struct {
	reader io.Reader
	left   int64
}

func (r *boundedReader) Read(p []byte) (int, error) {
	if int64(len(p)) > r.left+1 {
		p = p[:r.left+1]
	}
	n, err := r.reader.Read(p)
	if int64(n) > r.left {
		allowed := int(r.left)
		r.left = 0
		return allowed, errResponseLimit
	}
	r.left -= int64(n)
	return n, err
}

func sseLines(data []byte, eof bool) (int, []byte, error) {
	for i, c := range data {
		if c == '\n' {
			return i + 1, data[:i], nil
		}
		if c == '\r' {
			if i+1 == len(data) && !eof {
				return 0, nil, nil
			}
			if i+1 < len(data) && data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
			return i + 1, data[:i], nil
		}
	}
	if eof && len(data) != 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func readStream(ctx context.Context, body io.Reader, out *agent.ModelResponse, emit func(agent.ModelDelta) error) error {
	scanner := bufio.NewScanner(&boundedReader{reader: body, left: maxResponseBytes})
	scanner.Split(sseLines)
	scanner.Buffer(make([]byte, 4096), maxEventBytes+2)
	s := streamState{active: -1, ids: map[string]bool{}}
	var data strings.Builder
	eventType, eventBytes, events := "", 0, 0
	hasData, hasEvent, first := false, false, true
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if first {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			first = false
		}
		eventBytes += len(line) + 1
		if eventBytes > maxEventBytes {
			return protocol("SSE event exceeds byte limit")
		}
		if line == "" {
			events++
			if events > maxEvents {
				return protocol("SSE event count exceeds limit")
			}
			if hasData {
				done, err := s.consume(ctx, eventType, []byte(data.String()), out, emit)
				if err != nil {
					return err
				}
				if done {
					return nil
				}
			} else if hasEvent {
				return protocol("SSE event has no data")
			}
			data.Reset()
			eventType, eventBytes, hasData, hasEvent = "", 0, false, false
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
			if hasEvent {
				return protocol("duplicate SSE event field")
			}
			eventType, hasEvent = value, true
			// id, retry and future SSE metadata fields are non-semantic and ignored.
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, errResponseLimit) || errors.Is(err, bufio.ErrTooLong) {
			return protocol("SSE response or line exceeds byte limit")
		}
		return fmt.Errorf("anthropic: %w: SSE read failure", agent.ErrStreamIncomplete)
	}
	// Do not dispatch an unframed final data line at EOF.
	return fmt.Errorf("anthropic: %w: EOF before framed message_stop", agent.ErrStreamIncomplete)
}

type envelope struct {
	Type         string          `json:"type"`
	Index        *int            `json:"index"`
	Message      json.RawMessage `json:"message"`
	ContentBlock json.RawMessage `json:"content_block"`
	Delta        json.RawMessage `json:"delta"`
	Usage        json.RawMessage `json:"usage"`
	Error        json.RawMessage `json:"error"`
	Refusal      json.RawMessage `json:"refusal"`
}
type streamBlock struct {
	kind, id, name string
	initial        json.RawMessage
	arguments      strings.Builder
	hasDelta       bool
}
type streamState struct {
	started, ending bool
	finish          string
	active, blocks  int
	block           *streamBlock
	calls           []agent.ToolCall
	ids             map[string]bool
	text            strings.Builder
	usage           usageState
}

func (s *streamState) consume(ctx context.Context, event string, data []byte, out *agent.ModelResponse, emit func(agent.ModelDelta) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !jsonObject(data) {
		return false, protocol("malformed SSE JSON object")
	}
	var e envelope
	if json.Unmarshal(data, &e) != nil || e.Type == "" {
		return false, protocol("invalid SSE payload type")
	}
	// Preserve validated usage even if a later structural check fails.
	if err := s.usage.apply(e.Usage, &out.Usage); err != nil {
		return false, err
	}
	if event != "" && event != e.Type {
		return false, protocol("SSE event and JSON type disagree")
	}
	if e.Type == "error" || present(e.Error) {
		return false, providerFailure("provider returned a streaming error")
	}
	if present(e.Refusal) {
		return false, providerFailure("response refused")
	}
	// Extra metadata is forward-compatible; known semantic structures in the
	// wrong event are not. In particular a ping/terminal frame cannot smuggle
	// a block or delta that this adapter would otherwise silently discard.
	allowMessage := e.Type == "message_start"
	allowBlock := e.Type == "content_block_start"
	allowDelta := e.Type == "content_block_delta" || e.Type == "message_delta"
	allowIndex := e.Type == "content_block_start" || e.Type == "content_block_delta" || e.Type == "content_block_stop"
	if present(e.Message) && !allowMessage || present(e.ContentBlock) && !allowBlock || present(e.Delta) && !allowDelta || e.Index != nil && !allowIndex {
		return false, protocol("event carries misplaced or unsupported message content")
	}
	switch e.Type {
	case "ping":
		return false, nil
	case "message_start":
		if s.started {
			return false, protocol("duplicate message_start")
		}
		var msg struct {
			ID           string            `json:"id"`
			Type         string            `json:"type"`
			Role         string            `json:"role"`
			Content      []json.RawMessage `json:"content"`
			StopReason   json.RawMessage   `json:"stop_reason"`
			StopSequence json.RawMessage   `json:"stop_sequence"`
			Usage        json.RawMessage   `json:"usage"`
		}
		if !jsonObject(e.Message) || json.Unmarshal(e.Message, &msg) != nil {
			return false, protocol("invalid message_start message")
		}
		if err := s.usage.apply(msg.Usage, &out.Usage); err != nil {
			return false, err
		}
		if !identity(msg.ID) || msg.Type != "message" || msg.Role != "assistant" || msg.Content == nil || len(msg.Content) != 0 || present(msg.StopReason) || present(msg.StopSequence) {
			return false, protocol("invalid initial assistant message")
		}
		if out.ProviderRequestID == "" {
			out.ProviderRequestID = msg.ID
		}
		s.started = true
	case "content_block_start":
		if !s.started || s.ending || s.active != -1 || e.Index == nil || *e.Index != s.blocks || s.blocks >= maxBlocks {
			return false, protocol("out-of-order content_block_start")
		}
		if err := s.startBlock(e.ContentBlock); err != nil {
			return false, err
		}
		s.active, s.blocks = *e.Index, s.blocks+1
		if s.block.kind == "text" {
			var initial struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(e.ContentBlock, &initial)
			if err := s.emitText(ctx, initial.Text, out, emit); err != nil {
				return false, err
			}
		}
	case "content_block_delta":
		if !s.started || s.ending || s.active == -1 || e.Index == nil || *e.Index != s.active {
			return false, protocol("out-of-order content_block_delta")
		}
		if err := s.delta(ctx, e.Delta, out, emit); err != nil {
			return false, err
		}
	case "content_block_stop":
		if !s.started || s.ending || s.active == -1 || e.Index == nil || *e.Index != s.active {
			return false, protocol("out-of-order content_block_stop")
		}
		if s.block.kind == "tool_use" {
			input := s.block.initial
			if s.block.hasDelta {
				input = json.RawMessage(s.block.arguments.String())
			}
			if !jsonObject(input) {
				return false, protocol("tool input must be a complete unambiguous JSON object")
			}
			s.calls = append(s.calls, agent.ToolCall{ID: s.block.id, Name: s.block.name, Arguments: append(json.RawMessage(nil), input...)})
		}
		s.active, s.block = -1, nil
	case "message_delta":
		if !s.started || s.active != -1 {
			return false, protocol("out-of-order message_delta")
		}
		if !jsonObject(e.Delta) {
			return false, protocol("invalid message_delta object")
		}
		var d struct {
			StopReason   *string         `json:"stop_reason"`
			StopSequence json.RawMessage `json:"stop_sequence"`
			Refusal      json.RawMessage `json:"refusal"`
		}
		if json.Unmarshal(e.Delta, &d) != nil {
			return false, protocol("malformed message_delta")
		}
		if present(d.Refusal) {
			return false, providerFailure("response refused")
		}
		if present(d.StopSequence) {
			return false, protocol("stop sequences are unsupported")
		}
		if d.StopReason != nil {
			switch *d.StopReason {
			case "end_turn", "tool_use":
				if s.finish != "" && s.finish != *d.StopReason {
					return false, protocol("stop_reason changed")
				}
				s.finish = *d.StopReason
			case "max_tokens":
				return false, providerFailure("response truncated at max_tokens")
			case "refusal":
				return false, providerFailure("response refused")
			default:
				return false, protocol("unsupported stop_reason")
			}
		}
		s.ending = true
	case "message_stop":
		if !s.started || !s.ending || s.active != -1 || s.finish == "" {
			return false, protocol("premature message_stop")
		}
		if s.finish == "tool_use" && len(s.calls) == 0 || s.finish == "end_turn" && len(s.calls) != 0 {
			return false, protocol("stop_reason does not match tool calls")
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		out.Calls, out.Complete = s.calls, true
		return true, nil
	default:
		// Anthropic explicitly permits future event types. Ignore well-formed
		// extension events, but never hide known content-bearing structures.
		// New block/delta kinds are NOT extension events: they fail below.
		if present(e.Message) || present(e.ContentBlock) || present(e.Delta) || e.Index != nil {
			return false, protocol("unknown event carries unsupported message content")
		}
	}
	return false, nil
}

func (s *streamState) startBlock(raw json.RawMessage) error {
	if !jsonObject(raw) {
		return protocol("invalid content block")
	}
	var b struct {
		Type      string          `json:"type"`
		Text      *string         `json:"text"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		Citations json.RawMessage `json:"citations"`
		Refusal   json.RawMessage `json:"refusal"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return protocol("malformed content block")
	}
	if present(b.Refusal) {
		return providerFailure("response refused")
	}
	if present(b.Citations) && !bytes.Equal(bytes.TrimSpace(b.Citations), []byte("[]")) {
		return protocol("citations are unsupported")
	}
	switch b.Type {
	case "text":
		if b.Text == nil || present(b.Input) || b.ID != "" || b.Name != "" {
			return protocol("invalid text content block")
		}
		s.block = &streamBlock{kind: "text"}
	case "tool_use":
		if !identity(b.ID) || !identity(b.Name) || s.ids[b.ID] || len(s.calls) >= maxCalls || !jsonObject(b.Input) || b.Text != nil {
			return protocol("invalid or duplicate tool_use block")
		}
		s.ids[b.ID] = true
		s.block = &streamBlock{kind: "tool_use", id: b.ID, name: b.Name, initial: b.Input}
	default:
		return protocol("unsupported content block type")
	}
	return nil
}

func (s *streamState) delta(ctx context.Context, raw json.RawMessage, out *agent.ModelResponse, emit func(agent.ModelDelta) error) error {
	if !jsonObject(raw) {
		return protocol("invalid content delta")
	}
	var d struct {
		Type        string          `json:"type"`
		Text        *string         `json:"text"`
		PartialJSON *string         `json:"partial_json"`
		Refusal     json.RawMessage `json:"refusal"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return protocol("malformed content delta")
	}
	if present(d.Refusal) {
		return providerFailure("response refused")
	}
	if s.block.kind == "text" && d.Type == "text_delta" && d.Text != nil && d.PartialJSON == nil {
		return s.emitText(ctx, *d.Text, out, emit)
	}
	if s.block.kind == "tool_use" && d.Type == "input_json_delta" && d.PartialJSON != nil && d.Text == nil {
		var initial map[string]json.RawMessage
		_ = json.Unmarshal(s.block.initial, &initial)
		if len(initial) != 0 {
			return protocol("tool input mixes initial values and partial JSON")
		}
		if s.block.arguments.Len()+len(*d.PartialJSON) > maxArgumentBytes {
			return protocol("tool input exceeds byte limit")
		}
		s.block.hasDelta = true
		s.block.arguments.WriteString(*d.PartialJSON)
		return nil
	}
	return protocol("unsupported or mismatched content delta type")
}

func (s *streamState) emitText(ctx context.Context, text string, out *agent.ModelResponse, emit func(agent.ModelDelta) error) error {
	if text == "" {
		return nil
	}
	s.text.WriteString(text)
	out.Text = s.text.String()
	if emit != nil {
		if err := emit(agent.ModelDelta{Text: text}); err != nil {
			return err
		}
	}
	return ctx.Err()
}
