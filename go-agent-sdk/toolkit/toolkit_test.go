//go:build linux

package toolkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func newFixture(t *testing.T, c Config) *Toolkit {
	t.Helper()
	if c.Root == "" {
		c.Root = t.TempDir()
	}
	k, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := k.Close(); err != nil {
			t.Error(err)
		}
	})
	return k
}
func invoke(t *testing.T, k *Toolkit, name string, args any) (agent.ToolResult, error) {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return execute(t, context.Background(), k, name, b)
}
func execute(t *testing.T, ctx context.Context, k *Toolkit, name string, args json.RawMessage) (agent.ToolResult, error) {
	t.Helper()
	for _, tool := range k.Tools() {
		if tool.Definition().Name == "toolkit_"+name {
			return tool.Execute(ctx, agent.ToolExecution{Arguments: args})
		}
	}
	t.Fatalf("tool %s not installed", name)
	return agent.ToolResult{}, nil
}
func mustInvoke(t *testing.T, k *Toolkit, name string, args any) agent.ToolResult {
	t.Helper()
	r, e := invoke(t, k, name, args)
	if e != nil || r.Error != nil || r.Unknown {
		t.Fatalf("%s: result=%+v err=%v", name, r, e)
	}
	if len(r.JSON) > k.cfg.MaxOutputBytes {
		t.Fatal("output limit violated")
	}
	return r
}
func decoded[T any](t *testing.T, r agent.ToolResult) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(r.JSON, &v); err != nil {
		t.Fatalf("JSON %s: %v", r.JSON, err)
	}
	return v
}
func put(t *testing.T, root, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}
func bad(t *testing.T, r agent.ToolResult, e error, unknown bool) {
	t.Helper()
	if e == nil || r.Error == nil || r.Unknown != unknown {
		t.Fatalf("expected error unknown=%t, got result=%+v err=%v", unknown, r, e)
	}
}

func TestDefaultsAndExplicitConfiguration(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("implicit root accepted")
	}
	for _, c := range []Config{
		{Root: "."}, {Root: t.TempDir(), MaxReadBytes: -1}, {Root: t.TempDir(), MaxOutputBytes: 511}, {Root: t.TempDir(), MaxDepth: 257},
		{Root: t.TempDir(), ShellEnv: []string{"SECRET=a", "SECRET=b"}}, {Root: t.TempDir(), ShellEnv: []string{"INVALID"}},
	} {
		if k, err := New(c); err == nil {
			k.Close()
			t.Fatalf("bad config accepted %+v", c)
		}
	}
	k := newFixture(t, Config{})
	tools := k.Tools()
	if len(tools) != 4 {
		t.Fatalf("default tools=%d", len(tools))
	}
	for _, tool := range tools {
		d := tool.Definition()
		if d.Effect != agent.ReadOnly || d.Version != Version || d.Name == "toolkit_shell" {
			t.Fatalf("bad metadata %+v", d)
		}
		if !json.Valid(d.Schema) {
			t.Fatal("invalid schema")
		}
	}
	// Mutating a returned schema must not alter future definitions.
	tools[0].Definition().Schema[0] = 'x'
	if !json.Valid(k.Tools()[0].Definition().Schema) {
		t.Fatal("metadata alias")
	}
	writes := newFixture(t, Config{AllowWrites: true})
	if len(writes.Tools()) != 6 {
		t.Fatal("writes not independently enabled")
	}
	for _, v := range writes.Tools()[4:] {
		if v.Definition().Effect != agent.NonIdempotent {
			t.Fatal("write effect")
		}
	}
	shell := newFixture(t, Config{AllowShell: true})
	if len(shell.Tools()) != 5 || shell.Tools()[4].Definition().Name != "toolkit_shell" || shell.Tools()[4].Definition().Effect != agent.NonIdempotent {
		t.Fatal("shell opt-in")
	}
}

func TestNormalReadWriteEditListGlobGrep(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	mustInvoke(t, k, "write", map[string]any{"path": "a.txt", "content": "hello world\nnext hello\n", "create_only": true})
	read := mustInvoke(t, k, "read", map[string]any{"path": "a.txt"})
	var v struct {
		Content  string `json:"content"`
		SHA256   string `json:"sha256"`
		Complete bool   `json:"complete"`
	}
	v = decoded[struct {
		Content  string `json:"content"`
		SHA256   string `json:"sha256"`
		Complete bool   `json:"complete"`
	}](t, read)
	if v.Content != "hello world\nnext hello\n" || !v.Complete || v.SHA256 != digest([]byte(v.Content)) {
		t.Fatalf("read=%+v", v)
	}
	mustInvoke(t, k, "edit", map[string]any{"path": "a.txt", "old": "world", "new": "SDK", "expected_sha256": v.SHA256})
	content := "hello SDK\nnext hello\n"
	mustInvoke(t, k, "write", map[string]any{"path": "a.txt", "content": content, "expected_sha256": digest([]byte(content))})
	put(t, k.cfg.Root, "dir/b.txt", "a hello b\n")
	put(t, k.cfg.Root, "dir/skip.go", "package fixture\n")
	list := decoded[SearchResult](t, mustInvoke(t, k, "list", map[string]any{}))
	if !list.Complete || len(list.Entries) != 2 || list.Visited != 2 {
		t.Fatalf("list=%+v", list)
	}
	glob := decoded[SearchResult](t, mustInvoke(t, k, "glob", map[string]any{"pattern": "dir/*.txt"}))
	if !glob.Complete || len(glob.Entries) != 1 || glob.Entries[0].Path != "dir/b.txt" {
		t.Fatalf("glob=%+v", glob)
	}
	grep := decoded[SearchResult](t, mustInvoke(t, k, "grep", map[string]any{"query": "hello"}))
	if !grep.Complete || len(grep.Matches) != 3 {
		t.Fatalf("grep=%+v", grep)
	}
	for _, m := range grep.Matches {
		if !strings.Contains(m.Text, "hello") || m.Line < 1 {
			t.Fatalf("match=%+v", m)
		}
	}
	b, err := os.ReadFile(filepath.Join(k.cfg.Root, "a.txt"))
	if err != nil || string(b) != content {
		t.Fatalf("content %q %v", b, err)
	}
	if st, err := os.Stat(filepath.Join(k.cfg.Root, "a.txt")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("created files must be 0600")
	}
}

func TestPathAndSymlinkRejection(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	outside := t.TempDir()
	put(t, outside, "secret", "OUTSIDE")
	put(t, k.cfg.Root, "safe", "inside")
	if err := os.Symlink(outside, filepath.Join(k.cfg.Root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(k.cfg.Root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../secret", "safe/../safe", "/etc/passwd", "safe\x00x", "escape/secret", "link", "./safe", "a//b", "a\\b"} {
		t.Run(fmt.Sprintf("path_%q", p), func(t *testing.T) {
			r, e := invoke(t, k, "read", map[string]any{"path": p})
			bad(t, r, e, false)
			r, e = invoke(t, k, "write", map[string]any{"path": p, "content": "BAD", "expected_sha256": digest([]byte("OUTSIDE"))})
			bad(t, r, e, false)
		})
	}
	for _, p := range []string{"escape/secret", "escape/new"} {
		r, e := invoke(t, k, "write", map[string]any{"path": p, "content": "BAD", "create_only": true})
		bad(t, r, e, false)
	}
	// Exclusive create may not replace a symlink, even one pointing outside.
	r, e := invoke(t, k, "write", map[string]any{"path": "link", "content": "BAD", "create_only": true})
	bad(t, r, e, false)
	if b, _ := os.ReadFile(filepath.Join(outside, "secret")); string(b) != "OUTSIDE" {
		t.Fatal("escaped root")
	}
	if _, err := New(Config{Root: filepath.Join(k.cfg.Root, "escape")}); err == nil {
		t.Fatal("symlink Root accepted")
	}
	// A symlink in any ancestor of Root is also rejected.
	parent := t.TempDir()
	if err := os.Symlink(k.cfg.Root, filepath.Join(parent, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Root: filepath.Join(parent, "alias")}); err == nil {
		t.Fatal("symlink ancestor accepted")
	}
	if err := os.Symlink("safe", filepath.Join(k.cfg.Root, "inside_link")); err != nil {
		t.Fatal(err)
	}
	r, e = invoke(t, k, "read", map[string]any{"path": "inside_link"})
	bad(t, r, e, false)
	list := decoded[SearchResult](t, mustInvoke(t, k, "list", map[string]any{}))
	found := false
	for _, v := range list.Entries {
		if v.Path == "link" && v.Kind == "symlink" {
			found = true
		}
	}
	if !found {
		t.Fatal("list must identify rather than follow symlinks")
	}
}

func TestAnchoredRootAfterRename(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, root, "file", "original")
	k := newFixture(t, Config{Root: root, AllowWrites: true})
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	put(t, outside, "file", "outside")
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	r := decoded[map[string]any](t, mustInvoke(t, k, "read", map[string]any{"path": "file"}))
	if r["content"] != "original" {
		t.Fatal("root was re-resolved")
	}
	mustInvoke(t, k, "write", map[string]any{"path": "new", "content": "anchored", "create_only": true})
	if _, err := os.Stat(filepath.Join(outside, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("write re-resolved root")
	}
	if b, _ := os.ReadFile(filepath.Join(moved, "new")); string(b) != "anchored" {
		t.Fatal("anchored write missing")
	}
}

func TestCASAndExactEdit(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	put(t, k.cfg.Root, "a", "aaa")
	cases := []struct {
		name string
		args map[string]any
	}{
		{"write", map[string]any{"path": "a", "content": "bad", "create_only": true}},
		{"write", map[string]any{"path": "a", "content": "bad", "expected_sha256": strings.Repeat("0", 64)}},
		{"write", map[string]any{"path": "a", "content": "bad"}},
		{"write", map[string]any{"path": "a", "content": "bad", "create_only": true, "expected_sha256": digest([]byte("aaa"))}},
		{"edit", map[string]any{"path": "a", "old": "aa", "new": "bad", "expected_sha256": digest([]byte("aaa"))}}, // overlapping matches
		{"edit", map[string]any{"path": "a", "old": "a", "new": "bad", "expected_sha256": digest([]byte("aaa"))}},
		{"edit", map[string]any{"path": "a", "old": "absent", "new": "bad", "expected_sha256": digest([]byte("aaa"))}},
		{"edit", map[string]any{"path": "a", "old": "", "new": "bad", "expected_sha256": digest([]byte("aaa"))}},
	}
	for i, c := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) { r, e := invoke(t, k, c.name, c.args); bad(t, r, e, false) })
	}
	if b, _ := os.ReadFile(filepath.Join(k.cfg.Root, "a")); string(b) != "aaa" {
		t.Fatal("conflict modified target")
	}
	mustInvoke(t, k, "edit", map[string]any{"path": "a", "old": "aaa", "new": "one", "expected_sha256": digest([]byte("aaa"))})
	files, err := os.ReadDir(k.cfg.Root)
	if err != nil || len(files) != 1 {
		t.Fatalf("temporary leak: %v %v", files, err)
	}
}

func TestConcurrentCASExactlyOneWinner(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	put(t, k.cfg.Root, "a", "initial")
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, e := invoke(t, k, "write", map[string]any{"path": "a", "content": fmt.Sprint("winner", i), "expected_sha256": digest([]byte("initial"))})
			if e == nil {
				winners.Add(1)
			} else if r.Unknown || r.Error == nil || r.Error.Code != "toolkit_conflict" {
				t.Errorf("unexpected CAS failure %+v %v", r, e)
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("winners=%d", winners.Load())
	}
}

func TestReadWriteOutputTraversalLimits(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true, MaxReadBytes: 16, MaxWriteBytes: 8, MaxOutputBytes: 512, MaxEntries: 2, MaxDepth: 1})
	put(t, k.cfg.Root, "big", strings.Repeat("x", 17))
	put(t, k.cfg.Root, "binary", "a\x00b")
	r, e := invoke(t, k, "read", map[string]any{"path": "big"})
	bad(t, r, e, false)
	r, e = invoke(t, k, "read", map[string]any{"path": "binary"})
	bad(t, r, e, false)
	if len(r.JSON) > 0 {
		t.Fatal("binary must not masquerade as complete read")
	}
	r, e = invoke(t, k, "write", map[string]any{"path": "new", "content": "123456789", "create_only": true})
	bad(t, r, e, false)
	put(t, k.cfg.Root, "third", "x")
	list := decoded[SearchResult](t, mustInvoke(t, k, "list", map[string]any{}))
	if list.Complete || list.Visited != 2 || !has(list.Reasons, "entry_limit") {
		t.Fatalf("list limit %+v", list)
	}
	deep := newFixture(t, Config{MaxDepth: 1})
	put(t, deep.cfg.Root, "one/two/deep", "hello")
	glob := decoded[SearchResult](t, mustInvoke(t, deep, "glob", map[string]any{"pattern": "*"}))
	if glob.Complete || !has(glob.Reasons, "depth_limit") {
		t.Fatalf("depth %+v", glob)
	}
	output := newFixture(t, Config{MaxOutputBytes: 512})
	put(t, output.cfg.Root, "large", strings.Repeat("\n", 500))
	r, e = invoke(t, output, "read", map[string]any{"path": "large"})
	bad(t, r, e, false)
	if r.Error.Code != "toolkit_output_limit" {
		t.Fatal(r.Error)
	}
	put(t, output.cfg.Root, strings.Repeat("a", 220), "abc")
	list = decoded[SearchResult](t, mustInvoke(t, output, "list", map[string]any{}))
	if list.Complete || !has(list.Reasons, "output_limit") {
		t.Fatalf("output list %+v", list)
	}
	grep := decoded[SearchResult](t, mustInvoke(t, output, "grep", map[string]any{"query": "abc"}))
	if len(grep.Matches) > 1 {
		t.Fatal("unexpected matches")
	}
}
func has(s []string, w string) bool {
	for _, v := range s {
		if v == w {
			return true
		}
	}
	return false
}

func TestGrepIncompleteAndLiteral(t *testing.T) {
	k := newFixture(t, Config{})
	put(t, k.cfg.Root, "a", "a.b\naxb\na.b\n")
	put(t, k.cfg.Root, "binary", "a.b\x00")
	if err := os.Symlink("a", filepath.Join(k.cfg.Root, "link")); err != nil {
		t.Fatal(err)
	}
	r := decoded[SearchResult](t, mustInvoke(t, k, "grep", map[string]any{"query": "a.b"}))
	if r.Complete || len(r.Matches) != 2 || !has(r.Reasons, "binary_skipped") || !has(r.Reasons, "nonregular_skipped") {
		t.Fatalf("grep %+v", r)
	}
	if r.Matches[0].Line != 1 || r.Matches[1].Line != 3 {
		t.Fatal("line numbers")
	}
	budget := newFixture(t, Config{MaxReadBytes: 4})
	put(t, budget.cfg.Root, "a", "12345")
	r = decoded[SearchResult](t, mustInvoke(t, budget, "grep", map[string]any{"query": "1"}))
	if r.Complete || !has(r.Reasons, "read_limit") {
		t.Fatalf("read budget %+v", r)
	}
}

func TestCancellationAndClose(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	put(t, k.cfg.Root, "a", "original")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, name := range []string{"read", "list", "glob", "grep", "write", "edit"} {
		r, e := execute(t, ctx, k, name, json.RawMessage(`{}`))
		bad(t, r, e, false)
		if !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	}
	// Cancellation also interrupts waiting for this instance's mutation gate.
	k.writer <- struct{}{}
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
	r, e := execute(t, ctx, k, "write", json.RawMessage(`{"path":"x","content":"new","create_only":true}`))
	cancel()
	<-k.writer
	bad(t, r, e, false)
	if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(k.cfg.Root, "x")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("cancelled operation committed")
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	r, e = invoke(t, k, "read", map[string]any{"path": "a"})
	bad(t, r, e, false)
}

func TestArgumentsAndSpecialFiles(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	for _, raw := range []string{`null`, `{}`, `{"path":"a","extra":true}`, `{"path":"a"} {}`, `["a"]`} {
		r, e := execute(t, context.Background(), k, "read", json.RawMessage(raw))
		bad(t, r, e, false)
	}
	for _, pattern := range []string{"[", "../*", "/*", "bad\x00"} {
		r, e := invoke(t, k, "glob", map[string]any{"pattern": pattern})
		bad(t, r, e, false)
	}
	for _, b := range [][]byte{{0xff, 0xfe}, {'a', 0, 'b'}} {
		if err := os.WriteFile(filepath.Join(k.cfg.Root, "bytes"), b, 0600); err != nil {
			t.Fatal(err)
		}
		r, e := invoke(t, k, "read", map[string]any{"path": "bytes"})
		bad(t, r, e, false)
	}
	if err := mkfifo(filepath.Join(k.cfg.Root, "fifo")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, e := execute(t, ctx, k, "read", json.RawMessage(`{"path":"fifo"}`))
	bad(t, r, e, false)
	if errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("FIFO open blocked")
	}
}

func TestAtomicWriteNeverExposesPartialContent(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	a := bytes.Repeat([]byte("A"), 32768)
	b := bytes.Repeat([]byte("B"), 32768)
	put(t, k.cfg.Root, "file", string(a))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			v, e := os.ReadFile(filepath.Join(k.cfg.Root, "file"))
			if e != nil || (!bytes.Equal(v, a) && !bytes.Equal(v, b)) {
				t.Errorf("partial atomic content len=%d err=%v", len(v), e)
				return
			}
		}
	}()
	for i := 0; i < 20; i++ {
		from, to := a, b
		if i%2 != 0 {
			from, to = b, a
		}
		mustInvoke(t, k, "write", map[string]any{"path": "file", "content": string(to), "expected_sha256": digest(from)})
	}
	close(stop)
	<-done
}
