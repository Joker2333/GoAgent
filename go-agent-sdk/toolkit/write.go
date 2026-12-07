package toolkit

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func validSHA(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && strings.ToLower(s) == s
}

func (t *Toolkit) current(ctx context.Context, parent *os.File, name string) ([]byte, error) {
	f, err := openChild(parent, name, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBytes(ctx, f, t.cfg.MaxReadBytes)
}

type writeResult struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Bytes     int    `json:"bytes"`
	Committed bool   `json:"committed"`
	Durable   bool   `json:"durable"`
}

func (t *Toolkit) mutate(ctx context.Context, kind string, raw json.RawMessage) (result agent.ToolResult, err error) {
	if !t.cfg.AllowWrites {
		return failure("disabled", errors.New("writes are not enabled by host configuration"), false)
	}
	var p, content, expected, old, replacement string
	var createOnly bool
	if kind == "write" {
		var a struct {
			Path       string `json:"path"`
			Content    string `json:"content"`
			Expected   string `json:"expected_sha256"`
			CreateOnly bool   `json:"create_only"`
		}
		if e := decode(raw, &a); e != nil {
			return failure("arguments", e, false)
		}
		p, content, expected, createOnly = a.Path, a.Content, a.Expected, a.CreateOnly
		if createOnly == (expected != "") {
			return failure("cas", errors.New("exactly one of create_only=true or expected_sha256 is required"), false)
		}
	} else {
		var a struct {
			Path     string `json:"path"`
			Old      string `json:"old"`
			New      string `json:"new"`
			Expected string `json:"expected_sha256"`
		}
		if e := decode(raw, &a); e != nil {
			return failure("arguments", e, false)
		}
		p, old, replacement, expected = a.Path, a.Old, a.New, a.Expected
		if old == "" {
			return failure("match", errors.New("old must be nonempty"), false)
		}
	}
	if err := validPath(p, false); err != nil {
		return failure("path", err, false)
	}
	if !createOnly && !validSHA(expected) {
		return failure("cas", errors.New("expected_sha256 must be lowercase hexadecimal SHA-256"), false)
	}
	if !textBytes([]byte(content)) || !textBytes([]byte(old)) || !textBytes([]byte(replacement)) {
		return failure("binary", errBinary, false)
	}
	if int64(len(content)) > t.cfg.MaxWriteBytes || int64(len(replacement)) > t.cfg.MaxWriteBytes {
		return failure("write_limit", errors.New("content exceeds MaxWriteBytes"), false)
	}
	select {
	case t.writer <- struct{}{}:
		defer func() { <-t.writer }()
	case <-ctx.Done():
		return failure("cancelled", ctx.Err(), false)
	}
	if err := ctx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	parent, err := openRelative(t.root, path.Dir(p), true)
	if err != nil {
		return failure("open", err, false)
	}
	defer parent.Close()
	name := path.Base(p)
	if !createOnly {
		b, e := t.current(ctx, parent, name)
		if e != nil {
			return failure("cas_read", e, false)
		}
		if digest(b) != expected {
			return failure("conflict", errors.New("expected_sha256 does not match current file"), false)
		}
		if kind == "edit" {
			if !textBytes(b) {
				return failure("binary", errBinary, false)
			}
			first := strings.Index(string(b), old)
			if first < 0 || strings.Contains(string(b[first+1:]), old) {
				return failure("match", errors.New("old must match exactly one occurrence, including overlapping occurrences"), false)
			}
			content = strings.Replace(string(b), old, replacement, 1)
		}
	}
	if int64(len(content)) > t.cfg.MaxWriteBytes {
		return failure("write_limit", errors.New("result exceeds MaxWriteBytes"), false)
	}
	metadata := writeResult{Path: p, SHA256: digest([]byte(content)), Bytes: len(content), Committed: true, Durable: true}
	// Ensure even a very long path cannot cause a successful write whose result
	// subsequently fails to fit the output budget.
	if !t.fits(metadata) {
		return failure("output_limit", errors.New("write receipt would exceed MaxOutputBytes"), false)
	}
	if err := ctx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	f, tmp, err := temporary(parent)
	if err != nil {
		return failure("temporary", err, false)
	}
	pending := true
	defer func() {
		if pending {
			if e := t.fs.remove(parent, tmp); e != nil {
				// The target was not intentionally committed, but a temporary
				// namespace effect may remain; do not promise a clean failure.
				result, err = failure("cleanup", fmt.Errorf("temporary cleanup failed: %w", e), true)
			}
		}
	}()
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()
	data := []byte(content)
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return failure("cancelled", err, false)
		}
		n, e := f.Write(data[:min(len(data), 32*1024)])
		if e != nil {
			return failure("temporary_write", e, false)
		}
		if n == 0 {
			return failure("temporary_write", errors.New("no write progress"), false)
		}
		data = data[n:]
	}
	if err := t.fs.syncTemp(f); err != nil {
		return failure("temporary_sync", err, false)
	}
	err = t.fs.closeTemp(f)
	closed = true
	if err != nil {
		return failure("temporary_close", err, false)
	}
	if err := ctx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	if !createOnly {
		// Recheck immediately before rename. This is cooperative CAS within
		// this instance, NOT an OS atomic compare-and-swap against adversaries.
		b, e := t.current(ctx, parent, name)
		if e != nil {
			return failure("cas_read", e, false)
		}
		if digest(b) != expected {
			return failure("conflict", errors.New("file changed before commit"), false)
		}
	}
	if err := ctx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	if err := t.fs.rename(parent, tmp, name, createOnly); err != nil {
		// EEXIST on exclusive create is a definitive no-commit conflict.
		// Other rename errors are conservatively uncertain (e.g. remote FS).
		if createOnly && errors.Is(err, os.ErrExist) {
			return failure("conflict", err, false)
		}
		return failure("rename", err, true)
	}
	pending = false
	if err := t.fs.syncDir(parent); err != nil {
		metadata.Durable = false
		r, e := failure("directory_sync", err, true)
		r.JSON, _ = json.Marshal(metadata)
		return r, e
	}
	// A settled commit is definitive even if cancellation raced with fsync.
	return t.result(metadata)
}

// writeFS keeps commit-stage dependencies local to this instance. It is private:
// models and Config cannot inject filesystem behavior or authorize operations.
// Deterministic tests replace individual calls before an instance is in use.
type writeFS struct {
	syncTemp  func(*os.File) error
	closeTemp func(*os.File) error
	rename    func(*os.File, string, string, bool) error
	syncDir   func(*os.File) error
	remove    func(*os.File, string) error
}

func defaultWriteFS() writeFS {
	return writeFS{syncTemp: (*os.File).Sync, closeTemp: (*os.File).Close, rename: renameTemp, syncDir: (*os.File).Sync, remove: unlinkTemp}
}
