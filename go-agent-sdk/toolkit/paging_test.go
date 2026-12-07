//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

func pagingInvoke(t *testing.T, k *Toolkit, name string, args any) (agent.ToolResult, error) {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range k.PagingTools() {
		if tool.Definition().Name != "toolkit_"+name {
			continue
		}
		r, err := tool.Execute(context.Background(), agent.ToolExecution{Arguments: b})
		encoded, encodeErr := json.Marshal(r)
		if encodeErr != nil || len(encoded) > tool.Definition().MaxResultBytes || len(encoded) > k.cfg.MaxOutputBytes {
			t.Fatalf("complete ToolResult limit violated: len=%d declared=%d err=%v", len(encoded), tool.Definition().MaxResultBytes, encodeErr)
		}
		return r, err
	}
	t.Fatalf("paging tool not found: %s", name)
	return agent.ToolResult{}, nil
}

func pageOK(t *testing.T, k *Toolkit, name string, args any) PageResult {
	t.Helper()
	r, err := pagingInvoke(t, k, name, args)
	if err != nil || r.Error != nil || r.Unknown {
		t.Fatalf("%s: %+v %v", name, r, err)
	}
	return decoded[PageResult](t, r)
}

func pageBad(t *testing.T, k *Toolkit, name string, args any, code string) {
	t.Helper()
	r, err := pagingInvoke(t, k, name, args)
	bad(t, r, err, false)
	if len(r.JSON) != 0 {
		t.Fatal("failed page returned misleading content")
	}
	if code != "" && r.Error.Code != "toolkit_"+code {
		t.Fatalf("code=%s want=%s: %v", r.Error.Code, code, err)
	}
}

func TestPagingOptInAndConfiguration(t *testing.T) {
	k := newFixture(t, Config{})
	if len(k.Tools()) != 4 || len(k.PagingTools()) != 3 || k.cfg.PageBytes != 2000 || k.cfg.MaxPageResultBytes != 4096 {
		t.Fatal("legacy defaults changed or paging defaults wrong")
	}
	for i, tool := range k.PagingTools() {
		d := tool.Definition()
		if d.Effect != agent.ReadOnly || d.MaxResultBytes != 4096 || !json.Valid(d.Schema) {
			t.Fatalf("metadata=%+v", d)
		}
		d.Schema[0] = 'x'
		if !json.Valid(k.PagingTools()[i].Definition().Schema) {
			t.Fatal("schema alias")
		}
	}
	for _, c := range []Config{
		{PageBytes: -1}, {MaxPageResultBytes: -1}, {MaxPageResultBytes: 511},
		{MaxOutputBytes: 512, MaxPageResultBytes: 513}, {MaxOutputBytes: 512, PageBytes: 513},
		{MaxReadBytes: 3, PageBytes: 4},
	} {
		c.Root = t.TempDir()
		if x, err := New(c); err == nil {
			x.Close()
			t.Fatalf("invalid config accepted: %+v", c)
		}
	}
}

func TestPaging9836ByteSingleLineAndWorstCaseEncoding(t *testing.T) {
	contents := []string{
		strings.Repeat("x", 9836),
		strings.Repeat("中文🙂", 2000) + "尾",
		strings.Repeat("\x00\x01\b\t\n\r\"\\<>&\u2028\u2029", 800),
		"", "no newline", "a\n", "\n",
	}
	for _, cap := range []int{512, 3200, 4096} {
		for i, content := range contents {
			t.Run(fmt.Sprintf("cap%d/content%d", cap, i), func(t *testing.T) {
				k := newFixture(t, Config{MaxOutputBytes: cap, PageBytes: min(1800, cap)})
				put(t, k.cfg.Root, "file", content)
				offset, sha, pages := 0, "", 0
				var combined strings.Builder
				for {
					r := pageOK(t, k, "read_page", map[string]any{"path": "file", "offset": offset, "expected_sha256": sha})
					if !utf8.ValidString(r.Content) || r.Offset != offset || r.NextOffset != offset+len(r.Content) || r.TotalBytes != len(content) || r.SHA256 != digest([]byte(content)) || len(r.Content) > k.cfg.PageBytes || r.HasMore == r.EOF {
						t.Fatalf("bad page: %+v", r)
					}
					combined.WriteString(r.Content)
					pages++
					if !r.HasMore {
						if !r.EOF || r.NextOffset != len(content) {
							t.Fatal("false EOF")
						}
						break
					}
					if r.NextOffset <= offset || pages > len(content)+1 {
						t.Fatal("non-progressing continuation")
					}
					offset, sha = r.NextOffset, r.SHA256
				}
				if combined.String() != content {
					t.Fatal("lost, replaced, or repeated original bytes")
				}
			})
		}
	}
}

func TestPagingArgumentsSHAChangesLimitsAndUTF8(t *testing.T) {
	k := newFixture(t, Config{MaxOutputBytes: 512, MaxReadBytes: 64, PageBytes: 16})
	put(t, k.cfg.Root, "file", "中文abc")
	sha := digest([]byte("中文abc"))
	pageBad(t, k, "read_page", map[string]any{"path": "file", "offset": 3}, "sha_required")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "offset": 1, "expected_sha256": sha}, "utf8_boundary")
	for _, length := range []int{0, -1, 17} {
		pageBad(t, k, "read_page", map[string]any{"path": "file", "length": length}, "length")
	}
	pageBad(t, k, "read_page", map[string]any{"path": "file", "length": 1}, "length")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "offset": 100, "expected_sha256": sha}, "offset")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "offset": -1}, "offset")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "expected_sha256": "bad"}, "arguments")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "query": "x"}, "arguments")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "extra": true}, "arguments")
	put(t, k.cfg.Root, "file", "中文xyz") // same byte length: must compare content hash
	pageBad(t, k, "read_page", map[string]any{"path": "file", "offset": 3, "expected_sha256": sha}, "stale")
	pageBad(t, k, "read_page", map[string]any{"path": "file", "expected_sha256": sha}, "stale")
	put(t, k.cfg.Root, "too-big", strings.Repeat("x", 65))
	pageBad(t, k, "read_page", map[string]any{"path": "too-big"}, "read")
	put(t, k.cfg.Root, "invalid", strings.Repeat("a", 40)+string([]byte{0xff}))
	pageBad(t, k, "read_page", map[string]any{"path": "invalid", "length": 1}, "invalid_utf8")
	for _, name := range []string{"read_page", "json", "find"} {
		args := map[string]any{"path": strings.Repeat("\x01", 10000)}
		if name == "find" {
			args["query"] = "x"
		}
		pageBad(t, k, name, args, "") // even escaped OS/argument failure obeys complete-result bound
	}
}

func TestPagingJSONPointerOriginalSourceSpans(t *testing.T) {
	k := newFixture(t, Config{PageBytes: 19, MaxOutputBytes: 512})
	target := `{"n": 900719925474099312345, "s":"中文\n\u0000"}`
	content := " \n" + `{"a/b":{"~key":[false, ` + target + `]},"":null,"m~1n":"yes"}` + " \n"
	put(t, k.cfg.Root, "doc", content)
	var combined strings.Builder
	args := map[string]any{"path": "doc", "pointer": "/a~1b/~0key/1"}
	start := strings.Index(content, target)
	for {
		r := pageOK(t, k, "json", args)
		if r.RangeStart == nil || *r.RangeStart != start || r.RangeEnd == nil || *r.RangeEnd != start+len(target) || r.TotalBytes != len(content) || r.Offset != start+combined.Len() {
			t.Fatalf("wrong source spans: %+v", r)
		}
		combined.WriteString(r.Content)
		if r.EOF {
			break
		}
		args["offset"], args["expected_sha256"] = r.NextOffset, r.SHA256
	}
	if combined.String() != target {
		t.Fatalf("reserialized JSON value: %q", combined.String())
	}
	r := pageOK(t, k, "json", map[string]any{"path": "doc", "pointer": "/"})
	if r.Content != "null" || !r.EOF {
		t.Fatalf("empty key: %+v", r)
	}
	r = pageOK(t, k, "json", map[string]any{"path": "doc", "pointer": "/m~01n"})
	if r.Content != `"yes"` {
		t.Fatalf("escape order: %+v", r)
	}
	for _, pointer := range []string{"x", "/~", "/~2", "/missing", "/a~1b/~0key/01", "/a~1b/~0key/-", "/a~1b/~0key/+1", "/a~1b/~0key/9", "//x"} {
		pageBad(t, k, "json", map[string]any{"path": "doc", "pointer": pointer}, "pointer")
	}
	put(t, k.cfg.Root, "duplicate", `{"a":1,"a":2}`)
	pageBad(t, k, "json", map[string]any{"path": "duplicate", "pointer": "/a"}, "pointer")
	put(t, k.cfg.Root, "invalid-json", "{broken}")
	pageBad(t, k, "json", map[string]any{"path": "invalid-json"}, "pointer")
	r = pageOK(t, k, "json", map[string]any{"path": "doc", "pointer": ""})
	if r.RangeStart == nil || *r.RangeStart != 2 || r.Offset != 2 {
		t.Fatal("root leading whitespace source offset lost")
	}
}

func TestPagingFindBoundedCrossPageAndOverlappingMatches(t *testing.T) {
	for _, content := range []string{strings.Repeat("a", 200), "xx中文中文中文xyz中文", "a.b axb a.b", "", "no matches"} {
		k := newFixture(t, Config{PageBytes: 7, MaxOutputBytes: 512})
		put(t, k.cfg.Root, "file", content)
		query := "aa"
		if strings.Contains(content, "中") {
			query = "中文"
		}
		if strings.Contains(content, "a.b") {
			query = "a.b"
		}
		var want []FindMatch
		for i := 0; i < len(content); i++ {
			if strings.HasPrefix(content[i:], query) {
				want = append(want, FindMatch{i, i + len(query)})
			}
		}
		var got []FindMatch
		offset, sha := 0, ""
		for {
			r := pageOK(t, k, "find", map[string]any{"path": "file", "query": query, "offset": offset, "expected_sha256": sha})
			if r.Complete == nil || *r.Complete != r.EOF || r.NextOffset-r.Offset > 7 || r.Offset != offset || r.HasMore && r.Reason != "continuation_required" {
				t.Fatalf("find state=%+v", r)
			}
			for _, m := range r.Matches {
				if m.Offset < r.Offset || m.Offset >= r.NextOffset || content[m.Offset:m.EndOffset] != query {
					t.Fatalf("match outside scanned starts: %+v %+v", m, r)
				}
			}
			got = append(got, r.Matches...)
			if r.EOF {
				break
			}
			if r.NextOffset <= offset {
				t.Fatal("find continuation made no progress")
			}
			offset, sha = r.NextOffset, r.SHA256
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("content=%q\ngot=%v\nwant=%v", content, got, want)
		}
	}
	// A dense match set must shrink the scanned range rather than omit matches.
	k := newFixture(t, Config{PageBytes: 512, MaxOutputBytes: 512})
	put(t, k.cfg.Root, "dense", strings.Repeat("x", 2000))
	r := pageOK(t, k, "find", map[string]any{"path": "dense", "query": "x"})
	if r.Complete == nil || *r.Complete || r.NextOffset >= 2000 || len(r.Matches) != r.NextOffset {
		t.Fatalf("incomplete dense scan not explicit: %+v", r)
	}
	pageBad(t, k, "find", map[string]any{"path": "dense", "query": "x", "offset": r.NextOffset}, "sha_required")
	put(t, k.cfg.Root, "dense", strings.Repeat("y", 2000))
	pageBad(t, k, "find", map[string]any{"path": "dense", "query": "x", "offset": r.NextOffset, "expected_sha256": r.SHA256}, "stale")
	pageBad(t, k, "find", map[string]any{"path": "dense", "query": ""}, "query")
	pageBad(t, k, "find", map[string]any{"path": "dense", "query": strings.Repeat("x", 2001)}, "query")
}

func TestPagingAllToolsReuseAnchoredRootAndRejectEscapes(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	k := newFixture(t, Config{Root: root, MaxOutputBytes: 512})
	put(t, root, "file", `{"x":"inside"}`)
	outside := t.TempDir()
	put(t, outside, "file", `{"x":"OUTSIDE"}`)
	if err := os.Symlink(outside, filepath.Join(root, "dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "file"), filepath.Join(root, "file-link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"read_page", "json", "find"} {
		for _, path := range []string{"../file", "/etc/passwd", "a/../file", "./file", "a//file", "a\\file", "file\x00", "dir-link/file", "file-link"} {
			args := map[string]any{"path": path}
			if name == "find" {
				args["query"] = "inside"
			}
			pageBad(t, k, name, args, "")
		}
	}
	if err := os.Rename(root, filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"read_page", "json", "find"} {
		args := map[string]any{"path": "file"}
		if name == "find" {
			args["query"] = "inside"
		}
		r := pageOK(t, k, name, args)
		if !strings.Contains(r.Content, "inside") || strings.Contains(r.Content, "OUTSIDE") {
			t.Fatalf("Root re-resolved by %s: %+v", name, r)
		}
	}
}

func TestPagingCancellationClosedAndRawArguments(t *testing.T) {
	k := newFixture(t, Config{MaxOutputBytes: 512})
	for _, tool := range k.PagingTools() {
		for _, raw := range []string{"null", `{}`, `{"path":"x"} {}`, `[]`} {
			r, err := tool.Execute(context.Background(), agent.ToolExecution{Arguments: json.RawMessage(raw)})
			bad(t, r, err, false)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r, err := tool.Execute(ctx, agent.ToolExecution{})
		bad(t, r, err, false)
		if r.Error.Code != "toolkit_cancelled" {
			t.Fatal(r.Error)
		}
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range k.PagingTools() {
		r, err := tool.Execute(context.Background(), agent.ToolExecution{})
		bad(t, r, err, false)
		if r.Error.Code != "toolkit_closed" {
			t.Fatal(r.Error)
		}
	}
}
