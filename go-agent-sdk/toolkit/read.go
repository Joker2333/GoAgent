package toolkit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"strings"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var (
	errReadLimit = errors.New("file exceeds MaxReadBytes; no complete content returned")
	errBinary    = errors.New("file is not UTF-8 text (NUL/binary content rejected)")
)

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// readBytes is bounded even if a file grows after fstat. Regular local files
// cannot be forcibly interrupted while inside a kernel syscall; cancellation is
// checked before each bounded read and on completion.
func readBytes(ctx context.Context, f *os.File, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if st.Size() > limit {
		return nil, errReadLimit
	}
	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := limit + 1 - int64(out.Len())
		if remaining <= 0 {
			return nil, errReadLimit
		}
		chunk := buf
		if int64(len(chunk)) > remaining {
			chunk = chunk[:remaining]
		}
		n, e := f.Read(chunk)
		if n > 0 {
			out.Write(chunk[:n])
			if int64(out.Len()) > limit {
				return nil, errReadLimit
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func textBytes(b []byte) bool { return utf8.Valid(b) && !bytes.ContainsRune(b, 0) }

func (t *Toolkit) read(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decode(raw, &a); err != nil {
		return failure("arguments", err, false)
	}
	if err := validPath(a.Path, false); err != nil {
		return failure("path", err, false)
	}
	f, err := openRelative(t.root, a.Path, false)
	if err != nil {
		return failure("open", err, false)
	}
	defer f.Close()
	b, err := readBytes(ctx, f, t.cfg.MaxReadBytes)
	if err != nil {
		return failure("read", err, false)
	}
	if !textBytes(b) {
		return failure("binary", errBinary, false)
	}
	return t.result(struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		SHA256   string `json:"sha256"`
		Bytes    int    `json:"bytes"`
		Complete bool   `json:"complete"`
	}{a.Path, string(b), digest(b), len(b), true})
}

type Entry struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}
type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// SearchResult describes exactly the bounded evidence returned. Complete is
// false if any relevant traversal/file was skipped, not just on output limits.
// Traversal order is filesystem order (not a stable pagination contract).
type SearchResult struct {
	Entries   []Entry  `json:"entries,omitempty"`
	Matches   []Match  `json:"matches,omitempty"`
	Complete  bool     `json:"complete"`
	Reasons   []string `json:"reasons,omitempty"`
	Visited   int      `json:"visited"`
	BytesRead int64    `json:"bytes_read"`
	Skipped   int      `json:"skipped"`
}

func (r *SearchResult) incomplete(reason string) {
	r.Complete = false
	for _, v := range r.Reasons {
		if v == reason {
			return
		}
	}
	r.Reasons = append(r.Reasons, reason)
}

func (t *Toolkit) search(ctx context.Context, kind string, raw json.RawMessage) (agent.ToolResult, error) {
	var a struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Query   string `json:"query"`
	}
	if err := decode(raw, &a); err != nil {
		return failure("arguments", err, false)
	}
	// Enforce per-tool fields even for direct calls, not just via Gateway.
	if (kind == "list" && (a.Pattern != "" || a.Query != "")) || (kind == "glob" && a.Query != "") || (kind == "grep" && a.Pattern != "") {
		return failure("arguments", errors.New("field belongs to another search tool"), false)
	}
	if a.Path == "" {
		a.Path = "."
	}
	if err := validPath(a.Path, true); err != nil {
		return failure("path", err, false)
	}
	if kind == "glob" {
		if a.Pattern == "" || strings.HasPrefix(a.Pattern, "/") || strings.ContainsAny(a.Pattern, "\x00\\") {
			return failure("pattern", errors.New("pattern must be a relative slash glob"), false)
		}
		for _, s := range strings.Split(a.Pattern, "/") {
			if s == ".." {
				return failure("pattern", errors.New("parent traversal in pattern"), false)
			}
		}
		if _, err := path.Match(a.Pattern, ""); err != nil {
			return failure("pattern", err, false)
		}
	}
	if kind == "grep" && (a.Query == "" || !textBytes([]byte(a.Query))) {
		return failure("query", errors.New("query must be nonempty UTF-8 text"), false)
	}
	dir, err := openRelative(t.root, a.Path, true)
	if err != nil {
		return failure("open", err, false)
	}
	defer dir.Close()
	r := SearchResult{Complete: true}
	stop := false
	// Reserve room for terminal reasons/counters before accepting each entry.
	fits := func() bool { b, e := json.Marshal(r); return e == nil && len(b) <= t.cfg.MaxOutputBytes-256 }
	var walk func(*os.File, string, int) error
	walk = func(d *os.File, prefix string, depth int) error {
		for !stop {
			if err := ctx.Err(); err != nil {
				return err
			}
			names, e := d.Readdirnames(1)
			if len(names) == 0 {
				if e == io.EOF {
					return nil
				}
				if e != nil {
					r.Skipped++
					r.incomplete("directory_error")
					return nil
				}
				return io.ErrNoProgress
			}
			if r.Visited >= t.cfg.MaxEntries {
				r.incomplete("entry_limit")
				stop = true
				return nil
			}
			r.Visited++
			name := names[0]
			p := name
			if prefix != "." {
				p = prefix + "/" + name
			}
			k, e := entryKind(d, name)
			if e != nil {
				r.Skipped++
				r.incomplete("entry_changed_or_unreadable")
				continue
			}
			if kind == "list" || kind == "glob" {
				matched := kind == "list"
				if kind == "glob" {
					matched, _ = path.Match(a.Pattern, p)
				}
				if matched {
					r.Entries = append(r.Entries, Entry{p, k})
					if !fits() {
						r.Entries = r.Entries[:len(r.Entries)-1]
						r.incomplete("output_limit")
						stop = true
						return nil
					}
				}
			}
			if kind == "grep" && k == "file" {
				if r.BytesRead >= t.cfg.MaxReadBytes {
					r.incomplete("read_limit")
					stop = true
					return nil
				}
				f, e := openChild(d, name, false)
				if e != nil {
					r.Skipped++
					r.incomplete("entry_changed_or_unreadable")
					continue
				}
				// Count actual bytes, including bytes from binary input. A stat
				// oversized file is skipped without reading and stops this search.
				b, e := readBytes(ctx, f, t.cfg.MaxReadBytes-r.BytesRead)
				f.Close()
				if e != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					r.Skipped++
					if errors.Is(e, errReadLimit) {
						r.incomplete("read_limit")
						stop = true
						return nil
					}
					r.incomplete("file_error")
					continue
				}
				r.BytesRead += int64(len(b))
				if !textBytes(b) {
					r.Skipped++
					r.incomplete("binary_skipped")
					continue
				}
				start, line := 0, 1
				for start < len(b) {
					if err := ctx.Err(); err != nil {
						return err
					}
					end := bytes.IndexByte(b[start:], '\n')
					if end < 0 {
						end = len(b)
					} else {
						end += start
					}
					text := string(b[start:end])
					if strings.Contains(text, a.Query) {
						r.Matches = append(r.Matches, Match{p, line, text})
						if !fits() {
							r.Matches = r.Matches[:len(r.Matches)-1]
							r.incomplete("output_limit")
							stop = true
							return nil
						}
					}
					start = end + 1
					line++
				}
			} else if kind == "grep" && (k == "symlink" || k == "special") {
				r.Skipped++
				r.incomplete("nonregular_skipped")
			}
			if kind != "list" && k == "directory" {
				if depth >= t.cfg.MaxDepth {
					r.Skipped++
					r.incomplete("depth_limit")
					continue
				}
				child, e := openChild(d, name, true)
				if e != nil {
					r.Skipped++
					r.incomplete("entry_changed_or_unreadable")
					continue
				}
				e = walk(child, p, depth+1)
				child.Close()
				if e != nil {
					return e
				}
			}
		}
		return nil
	}
	if err := walk(dir, a.Path, 0); err != nil {
		return failure("search", err, false)
	}
	return t.result(r)
}
