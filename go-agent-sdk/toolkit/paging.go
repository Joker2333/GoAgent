package toolkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// PagingTools is an independent opt-in set. It does not change Tools(), enable
// writes, or bypass the host's Gateway/authorization. All opens use the same
// anchored Root descriptor and platform-specific no-symlink traversal as read.
// Every tool declares and enforces MaxPageResultBytes for the COMPLETE encoded
// ToolResult, including errors. PageBytes is a raw-byte upper limit, not a promise
// to fill a page; JSON escaping can require shorter pages.
func (t *Toolkit) PagingTools() []agent.Tool {
	return []agent.Tool{pagingTool{t, "read_page"}, pagingTool{t, "json"}, pagingTool{t, "find"}}
}

type pagingTool struct {
	t    *Toolkit
	kind string
}

func (p pagingTool) Definition() agent.ToolDefinition {
	properties := map[string]any{
		"path":            map[string]any{"type": "string", "minLength": 1},
		"offset":          map[string]any{"type": "integer", "minimum": 0, "maximum": 1 << 30},
		"length":          map[string]any{"type": "integer", "minimum": 1, "maximum": p.t.cfg.PageBytes},
		"expected_sha256": map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"},
	}
	required := []string{"path"}
	description := "Read a UTF-8 file page under anchored Root. offset/next_offset are ORIGINAL byte offsets; length (default host PageBytes) is an upper bound, shortened for UTF-8/encoded limits. offset defaults to 0; offset>0 REQUIRES expected_sha256 from the first page. sha256/total_bytes cover the COMPLETE file (MaxReadBytes bounded). Changed SHA=stale; invalid UTF-8 fails. Follow has_more/next_offset until eof."
	switch p.kind {
	case "json":
		properties["pointer"] = map[string]any{"type": "string", "maxLength": 4096}
		description += " JSON pointer (default empty=root) follows RFC6901 ~0/~1 and strict array indices. content preserves ORIGINAL JSON value bytes, not reserialization. Omit offset initially to start at range_start; subsequent offsets must be in [range_start,range_end]. eof means range_end, not file EOF. Continue with the SAME pointer and expected_sha256."
	case "find":
		properties["query"] = map[string]any{"type": "string", "minLength": 1, "maxLength": p.t.cfg.PageBytes}
		required = append(required, "query")
		description = "Single-file UTF-8 LITERAL search under anchored Root (not regex). query/length <= host PageBytes raw bytes; length bounds candidate-start bytes scanned, shortened for output limits. content covers [offset,next_offset); overlapping matches are {offset,end_offset} in ORIGINAL file bytes and may cross the page edge. complete=false/has_more=true/reason=continuation_required is NOT a complete search: continue at next_offset with SAME query and expected_sha256. offset>0 REQUIRES SHA; mismatch=stale, invalid UTF-8 fails. sha256/total_bytes cover the COMPLETE MaxReadBytes-bounded file."
	}
	schema, _ := json.Marshal(map[string]any{
		"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		"allOf": []any{map[string]any{
			"if":   map[string]any{"properties": map[string]any{"offset": map[string]any{"minimum": 1}}, "required": []string{"offset"}},
			"then": map[string]any{"required": []string{"expected_sha256"}},
		}},
	})
	return agent.ToolDefinition{Name: "toolkit_" + p.kind, Version: p.t.cfg.Version, Effect: agent.ReadOnly, Description: description, Schema: schema, MaxResultBytes: p.t.cfg.MaxPageResultBytes}
}

// PageResult is byte-exact evidence. For JSON selection, RangeStart/RangeEnd
// identify the source span and TotalBytes still describes the whole file.
// Offset and NextOffset delimit Content; EOF is the end of the selected range.
// A find match's EndOffset may extend past NextOffset (boundary lookahead).
// All positions count original UTF-8 bytes, including newlines and controls.
type PageResult struct {
	Content    string      `json:"content"`
	Offset     int         `json:"offset"`
	NextOffset int         `json:"next_offset"`
	TotalBytes int         `json:"total_bytes"`
	SHA256     string      `json:"sha256"`
	HasMore    bool        `json:"has_more"`
	EOF        bool        `json:"eof"`
	RangeStart *int        `json:"range_start,omitempty"`
	RangeEnd   *int        `json:"range_end,omitempty"`
	Matches    []FindMatch `json:"matches,omitempty"`
	Complete   *bool       `json:"complete,omitempty"`
	Reason     string      `json:"reason,omitempty"`
}

type FindMatch struct {
	Offset    int `json:"offset"`
	EndOffset int `json:"end_offset"`
}

type pageArguments struct {
	Path     string  `json:"path"`
	Offset   *int    `json:"offset"`
	Length   *int    `json:"length"`
	Expected string  `json:"expected_sha256"`
	Pointer  *string `json:"pointer"`
	Query    *string `json:"query"`
}

type pageProblem struct {
	code string
	err  error
}

func (e *pageProblem) Error() string     { return e.err.Error() }
func (e *pageProblem) Unwrap() error     { return e.err }
func problem(code, message string) error { return &pageProblem{code, errors.New(message)} }

// Errors never echo attacker-controlled argument/path/OS error strings, whose
// JSON escape expansion could otherwise violate even a 512-byte output cap.
func pageFailure(code string, err error) (agent.ToolResult, error) {
	return agent.ToolResult{Error: &agent.RuntimeError{Code: "toolkit_" + code, Message: "paging operation failed: " + code}}, err
}

func (p pagingTool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return pageFailure("cancelled", err)
	}
	p.t.mu.RLock()
	defer p.t.mu.RUnlock()
	if p.t.closed {
		return pageFailure("closed", errors.New("toolkit is closed"))
	}
	v, err := p.t.page(ctx, p.kind, x.Arguments)
	if err != nil {
		code := "read"
		var e *pageProblem
		if errors.As(err, &e) {
			code = e.code
		}
		if ctx.Err() != nil {
			code = "cancelled"
		}
		return pageFailure(code, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return pageFailure("encoding", err)
	}
	r := agent.ToolResult{JSON: b}
	encoded, err := json.Marshal(r)
	if err != nil || len(encoded) > p.t.cfg.MaxPageResultBytes {
		return pageFailure("output_limit", errors.New("complete result exceeds MaxPageResultBytes"))
	}
	return r, nil
}

func (t *Toolkit) pageFits(v PageResult) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	b, err = json.Marshal(agent.ToolResult{JSON: b})
	reserve := 0
	if v.Complete != nil && *v.Complete {
		reserve = 32
	}
	return err == nil && len(b)+reserve <= t.cfg.MaxPageResultBytes
}

func (t *Toolkit) page(ctx context.Context, kind string, raw json.RawMessage) (PageResult, error) {
	var a pageArguments
	if !utf8.Valid(raw) {
		return PageResult{}, problem("arguments", "arguments are not UTF-8")
	}
	if err := decode(raw, &a); err != nil {
		return PageResult{}, &pageProblem{"arguments", err}
	}
	if (kind != "json" && a.Pointer != nil) || (kind != "find" && a.Query != nil) {
		return PageResult{}, problem("arguments", "field belongs to another paging tool")
	}
	if err := validPath(a.Path, false); err != nil {
		return PageResult{}, &pageProblem{"path", err}
	}
	if a.Offset != nil && *a.Offset < 0 {
		return PageResult{}, problem("offset", "negative offset")
	}
	if a.Offset != nil && *a.Offset > 0 && a.Expected == "" {
		return PageResult{}, problem("sha_required", "continuation requires expected_sha256")
	}
	if a.Expected != "" && !validSHA(a.Expected) {
		return PageResult{}, problem("arguments", "expected_sha256 must be lowercase hex SHA256")
	}
	length := t.cfg.PageBytes
	if a.Length != nil {
		length = *a.Length
	}
	if length < 1 || length > t.cfg.PageBytes {
		return PageResult{}, problem("length", "length must be within host PageBytes")
	}
	if kind == "find" && (a.Query == nil || *a.Query == "" || !utf8.ValidString(*a.Query) || len(*a.Query) > t.cfg.PageBytes) {
		return PageResult{}, problem("query", "query must be nonempty bounded UTF-8")
	}
	if a.Pointer != nil && len(*a.Pointer) > 4096 {
		return PageResult{}, problem("pointer", "pointer too long")
	}
	f, err := openRelative(t.root, a.Path, false)
	if err != nil {
		return PageResult{}, &pageProblem{"open", err}
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return PageResult{}, err
	}
	b, err := readBytes(ctx, f, t.cfg.MaxReadBytes)
	if err != nil {
		return PageResult{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return PageResult{}, err
	}
	if before.Size() != after.Size() || before.ModTime() != after.ModTime() || int64(len(b)) != after.Size() {
		return PageResult{}, problem("stale", "source changed while reading")
	}
	sha := digest(b)
	if a.Expected != "" && a.Expected != sha {
		return PageResult{}, problem("stale", "source SHA256 changed")
	}
	if !utf8.Valid(b) {
		return PageResult{}, problem("invalid_utf8", "file is not valid UTF-8")
	}
	lo, hi := 0, len(b)
	if kind == "json" {
		pointer := ""
		if a.Pointer != nil {
			pointer = *a.Pointer
		}
		lo, hi, err = jsonSpan(b, pointer)
		if err != nil {
			return PageResult{}, &pageProblem{"pointer", err}
		}
	}
	offset := lo
	if a.Offset != nil {
		offset = *a.Offset
	}
	if offset < lo || offset > hi {
		return PageResult{}, problem("offset", "offset outside selected byte range")
	}
	if offset < len(b) && !utf8.RuneStart(b[offset]) {
		return PageResult{}, problem("utf8_boundary", "offset splits a UTF-8 codepoint")
	}
	r := PageResult{Offset: offset, TotalBytes: len(b), SHA256: sha}
	if kind == "json" {
		r.RangeStart, r.RangeEnd = &lo, &hi
	}
	end := hi
	if length < hi-offset {
		end = offset + length
	}
	end = utf8End(b, offset, end)
	if end == offset && offset < hi {
		return PageResult{}, problem("length", "length cannot hold the next UTF-8 codepoint")
	}
	setEnd := func(end int) {
		r.Content, r.NextOffset = string(b[offset:end]), end
		r.HasMore, r.EOF = end < hi, end == hi
		if kind == "find" {
			complete := end == hi
			r.Complete = &complete
			r.Reason = ""
			if !complete {
				r.Reason = "continuation_required"
			}
		}
	}
	setEnd(end)
	fitsPage := func() bool {
		if kind != "find" {
			return t.pageFits(r)
		}
		// Reserve a first match before consuming any candidates. Without this,
		// a content-only page could fit exactly but fail to report a match at
		// offset, producing an avoidable non-progressing output-limit error.
		probe := r
		probe.Matches = []FindMatch{{hi, hi}}
		return t.pageFits(probe)
	}
	// Measure actual encoding, including <>&, U+2028/U+2029, controls and the
	// outer ToolResult. Halving is bounded and always leaves a UTF-8 boundary.
	for !fitsPage() && end > offset {
		end = utf8End(b, offset, offset+(end-offset)/2)
		setEnd(end)
	}
	if !fitsPage() || end == offset && offset < hi {
		return PageResult{}, problem("output_limit", "encoded result cannot hold the next codepoint")
	}
	if kind != "find" {
		return r, nil
	}
	query := []byte(*a.Query)
	// Only candidate starts in [offset,end) are searched. Lookahead is at most
	// len(query)-1 bytes, preventing omissions of matches crossing page edges.
	lookEnd := min(hi, end+len(query)-1)
	cursor := offset
	for cursor < end {
		if err := ctx.Err(); err != nil {
			return PageResult{}, err
		}
		i := bytes.Index(b[cursor:lookEnd], query)
		if i < 0 {
			break
		}
		start := cursor + i
		if start >= end {
			break
		}
		r.Matches = append(r.Matches, FindMatch{start, start + len(query)})
		if !t.pageFits(r) {
			r.Matches = r.Matches[:len(r.Matches)-1]
			// The omitted candidate is explicitly NOT consumed. The next call
			// starts here, including overlapping matches and long single lines.
			if start == offset {
				return PageResult{}, problem("output_limit", "encoded result cannot hold one match")
			}
			setEnd(start)
			break
		}
		cursor = start + 1 // overlapping matches, including e.g. aa in aaa
	}
	return r, nil
}

func utf8End(b []byte, start, end int) int {
	for end > start && end < len(b) && !utf8.RuneStart(b[end]) {
		end--
	}
	return end
}

// jsonSpan resolves a strict RFC6901 pointer while retaining original byte
// spans. Decoder.RawMessage avoids lossy floating-point numbers, normalization,
// and reserialization offsets. Duplicate selected object keys are ambiguous and
// fail explicitly (RFC6901 does not define which duplicate member to select).
func jsonSpan(b []byte, pointer string) (int, int, error) {
	if !json.Valid(b) {
		return 0, 0, errors.New("invalid JSON document")
	}
	if pointer != "" && !strings.HasPrefix(pointer, "/") {
		return 0, 0, errors.New("pointer must be empty or begin with slash")
	}
	trimmed := bytes.TrimSpace(b)
	lo := bytes.Index(b, trimmed)
	hi := lo + len(trimmed)
	if pointer == "" {
		return lo, hi, nil
	}
	for _, encoded := range strings.Split(pointer[1:], "/") {
		var token strings.Builder
		for i := 0; i < len(encoded); i++ {
			if encoded[i] != '~' {
				token.WriteByte(encoded[i])
				continue
			}
			i++
			if i >= len(encoded) || encoded[i] != '0' && encoded[i] != '1' {
				return 0, 0, errors.New("invalid pointer escape")
			}
			if encoded[i] == '0' {
				token.WriteByte('~')
			} else {
				token.WriteByte('/')
			}
		}
		key := token.String()
		d := json.NewDecoder(bytes.NewReader(b[lo:hi]))
		delim, err := d.Token()
		if err != nil {
			return 0, 0, err
		}
		var found json.RawMessage
		selectedStart := 0
		switch delim {
		case json.Delim('{'):
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return 0, 0, err
				}
				var value json.RawMessage
				if err := d.Decode(&value); err != nil {
					return 0, 0, err
				}
				if k == key {
					if found != nil {
						return 0, 0, errors.New("ambiguous duplicate JSON member")
					}
					found, selectedStart = value, int(d.InputOffset())-len(value)
				}
			}
		case json.Delim('['):
			if key == "" || len(key) > 1 && key[0] == '0' {
				return 0, 0, errors.New("invalid array index")
			}
			for _, c := range key {
				if c < '0' || c > '9' {
					return 0, 0, errors.New("invalid array index")
				}
			}
			index, err := strconv.Atoi(key)
			if err != nil {
				return 0, 0, err
			}
			for i := 0; d.More(); i++ {
				var value json.RawMessage
				if err := d.Decode(&value); err != nil {
					return 0, 0, err
				}
				if i == index {
					found, selectedStart = value, int(d.InputOffset())-len(value)
				}
			}
		default:
			return 0, 0, errors.New("pointer traverses a scalar")
		}
		if found == nil {
			return 0, 0, errors.New("JSON pointer target not found")
		}
		lo += selectedStart
		hi = lo + len(found)
	}
	return lo, hi, nil
}
