package skills_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/skills"
)

func source(name, header, body string) skills.Source {
	return skills.Source{Name: name, Content: []byte("---\nname: " + strconv.Quote(name) + "\ndescription: A useful skill\n" + header + "---\n" + body)}
}
func load(t *testing.T, sources ...skills.Source) *skills.Registry {
	t.Helper()
	r, err := skills.LoadRegistry(sources)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func invalid(t *testing.T, s skills.Source) {
	t.Helper()
	if _, err := skills.LoadRegistry([]skills.Source{s}); !errors.Is(err, skills.ErrInvalid) {
		t.Fatalf("expected invalid, got %v", err)
	}
}

func TestYAMLMultilineUnicodeAndBodyPreservation(t *testing.T) {
	data := "---\r\nname: alpha\r\ndescription: |\r\n  第一行：支持 Unicode\r\n  Second line\r\nlicense: MIT\r\ncompatibility: >-\r\n  Go 1.23\r\n  日本語\r\nmetadata:\r\n  作者: '张三'\r\n  version: '1'\r\nallowed-tools: Bash(read-only:*)\r\n---\r\n正文\r\n---\r\nMore Markdown\r\n"
	r := load(t, skills.Source{Name: "alpha", Content: []byte(data)})
	s, err := r.Inspect("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if s.Description != "第一行：支持 Unicode\nSecond line\n" || s.Compatibility != "Go 1.23 日本語" || s.License != "MIT" || s.Metadata["作者"] != "张三" || s.AllowedTools != "Bash(read-only:*)" {
		t.Fatalf("YAML decoding: %#v", s)
	}
	if s.Body != "正文\r\n---\r\nMore Markdown\r\n" {
		t.Fatalf("body not exact: %q", s.Body)
	}
	// Unicode limits are character limits, not UTF-8 byte limits.
	for _, n := range []int{1, 1024} {
		x := skills.Source{Name: "alpha", Content: []byte("---\nname: alpha\ndescription: '" + strings.Repeat("界", n) + "'\ncompatibility: '" + strings.Repeat("語", 500) + "'\n---\n")}
		load(t, x)
	}
}

func TestStrictYAMLHeaders(t *testing.T) {
	cases := map[string]string{
		"duplicate name": "name: alpha\n", "duplicate description": "description: second\n",
		"unknown": "future-extension: yes\n", "unicode unknown key": "作者: test\n",
		"metadata duplicate": "metadata: {x: a, x: b}\n", "metadata numeric": "metadata: {x: 1}\n",
		"metadata bool": "metadata: {x: true}\n", "metadata null": "metadata: {x: null}\n",
		"metadata key type": "metadata: {1: 'a'}\n", "metadata nested": "metadata: {x: {y: z}}\n",
		"metadata list": "metadata: [a, b]\n", "metadata scalar": "metadata: text\n",
		"license number": "license: 123\n", "compatibility bool": "compatibility: false\n",
		"tools sequence": "allowed-tools: [read, write]\n", "tools null": "allowed-tools: null\n",
		"custom tag": "license: !something text\n", "anchor": "license: &a text\n",
		"alias": "license: &a text\ncompatibility: *a\n", "merge": "metadata: {<<: {x: a}}\n",
		"malformed": "license: [\n", "second document": "...\nlicense: extra\n",
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) { invalid(t, source("alpha", header, "body")) })
	}
	for name, data := range map[string]string{
		"no header": "hello", "empty": "", "missing close": "---\nname: alpha\ndescription: ok\n",
		"no name": "---\ndescription: ok\n---\n", "no description": "---\nname: alpha\n---\n",
		"wrong name": "---\nname: beta\ndescription: ok\n---\n", "description type": "---\nname: alpha\ndescription: 123\n---\n",
		"null description": "---\nname: alpha\ndescription: null\n---\n", "whitespace description": "---\nname: alpha\ndescription: '   '\n---\n",
		"description chars": "---\nname: alpha\ndescription: '" + strings.Repeat("界", 1025) + "'\n---\n",
		"not mapping":       "---\n[a, b]\n---\n", "invalid utf8": "---\nname: alpha\ndescription: ok\n---\n\xff",
		"BOM": "\ufeff---\nname: alpha\ndescription: ok\n---\n",
	} {
		t.Run(name, func(t *testing.T) { invalid(t, skills.Source{Name: "alpha", Content: []byte(data)}) })
	}
	invalid(t, source("alpha", "compatibility: '"+strings.Repeat("界", 501)+"'\n", ""))
	// Quoted strings must not be coerced by YAML's scalar type resolver.
	load(t, source("alpha", "metadata: {version: '1', enabled: 'true', empty: ''}\nallowed-tools: 'null'\n", ""))
}

func TestNamesAndDuplicateSkillFail(t *testing.T) {
	for _, name := range []string{"", "UPPER", "a_b", "a.b", "-a", "a-", "a--b", "a/b", "../a", "a\\b", ".", "..", "技能", strings.Repeat("a", 65)} {
		t.Run(name, func(t *testing.T) { invalid(t, source(name, "", "")) })
	}
	for _, name := range []string{"a", "1", "abc-123", strings.Repeat("a", 64)} {
		load(t, source(name, "", ""))
	}
	s := source("alpha", "", "")
	if _, err := skills.LoadRegistry([]skills.Source{s, s}); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestCatalogActivationIsolationAndOrder(t *testing.T) {
	s := source("alpha", "metadata: {secret: metadata-secret}\nallowed-tools: TOOL-HINT-SECRET\n", "ALPHA-PRIVATE-BODY")
	r := load(t, source("zeta", "", "ZETA-INACTIVE-BODY"), s, source("beta", "", "BETA-PRIVATE-BODY"))
	catalog := r.Catalog()
	if got := []string{catalog[0].Name, catalog[1].Name, catalog[2].Name}; !reflect.DeepEqual(got, []string{"alpha", "beta", "zeta"}) {
		t.Fatal(got)
	}
	b, _ := json.Marshal(catalog)
	for _, forbidden := range []string{"PRIVATE-BODY", "INACTIVE-BODY", "secret", "TOOL-HINT"} {
		if strings.Contains(string(b), forbidden) {
			t.Fatalf("catalog disclosed %s: %s", forbidden, b)
		}
	}
	catalog[0].Name = "mutated"
	if r.Catalog()[0].Name != "alpha" {
		t.Fatal("catalog aliases registry")
	}
	snap, _ := r.Inspect("alpha")
	snap.Metadata["secret"] = "changed"
	snap2, _ := r.Inspect("alpha")
	if snap2.Metadata["secret"] != "metadata-secret" {
		t.Fatal("metadata aliases registry")
	}
	for i := range s.Content {
		s.Content[i] = 'x'
	}
	text, err := r.Activate("beta", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(text, "BETA-PRIVATE-BODY") > strings.Index(text, "ALPHA-PRIVATE-BODY") || strings.Contains(text, "ZETA-INACTIVE") || strings.Contains(text, "TOOL-HINT") || strings.Contains(text, "metadata-secret") {
		t.Fatal(text)
	}
	again, _ := r.Activate("beta", "alpha")
	if text != again {
		t.Fatal("nondeterministic activation")
	}
	if empty, err := r.Activate(); err != nil || empty != "" {
		t.Fatal(empty, err)
	}
	if got, err := r.Activate("alpha", "alpha"); !errors.Is(err, skills.ErrInvalid) || got != "" {
		t.Fatal(got, err)
	}
	if got, err := r.Activate("alpha", "missing"); !errors.Is(err, skills.ErrNotFound) || got != "" {
		t.Fatal(got, err)
	}
	if _, err := r.Inspect("missing"); !errors.Is(err, skills.ErrNotFound) {
		t.Fatal(err)
	}
	var nilRegistry *skills.Registry
	if nilRegistry.Catalog() != nil {
		t.Fatal("nil catalog")
	}
	if _, err := nilRegistry.Activate("alpha"); err == nil {
		t.Fatal("nil activation")
	}
	if _, err := nilRegistry.Inspect("alpha"); err == nil {
		t.Fatal("nil inspect")
	}
	if _, err := (&skills.Registry{}).Activate(); err == nil {
		t.Fatal("zero activation")
	}
}

func TestApplyDetachedDefinitionWithoutAuthority(t *testing.T) {
	r := load(t, source("alpha", "allowed-tools: Bash(*) write mcp.unlock\n", "REVIEWED"))
	original := agent.AgentDefinition{Instructions: "HOST", Tools: []agent.ToolRef{{Name: "read", Version: "1"}}, Acceptance: []string{"exact"}, AgentDefinitionV02: agent.AgentDefinitionV02{Delegation: agent.DelegationPolicy{AllowedRoles: []agent.AgentRef{{ID: "child", Version: "1"}}}, ResourceLimits: json.RawMessage(`{"scope":"safe"}`)}}
	out, err := r.Apply(original, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Instructions, "HOST\n\n") || !strings.Contains(out.Instructions, "REVIEWED") || strings.Contains(out.Instructions, "Bash") || !reflect.DeepEqual(original.Tools, out.Tools) {
		t.Fatal(out)
	}
	out.Tools[0].Name = "write"
	out.Acceptance[0] = "changed"
	out.Delegation.AllowedRoles[0].ID = "other"
	out.ResourceLimits[0] = '!'
	if original.Instructions != "HOST" || original.Tools[0].Name != "read" || original.Acceptance[0] != "exact" || original.Delegation.AllowedRoles[0].ID != "child" || original.ResourceLimits[0] != '{' {
		t.Fatal("Apply leaked mutable definition aliases")
	}
}

func TestAllByteAndYAMLBudgetsFailWithoutTruncation(t *testing.T) {
	base := source("alpha", "", strings.Repeat("b", 40))
	cases := []struct {
		name   string
		source skills.Source
		l      skills.Limits
	}{
		{"file", base, skills.Limits{FileBytes: 10}}, {"body", base, skills.Limits{BodyBytes: 39}},
		{"header", base, skills.Limits{HeaderBytes: 20}}, {"total", base, skills.Limits{TotalBytes: 10}},
		{"metadata", source("alpha", "metadata: {a: '123456789'}\n", ""), skills.Limits{MetadataBytes: 9}},
		{"nodes", base, skills.Limits{YAMLNodes: 3}},
		{"depth", source("alpha", "metadata: {a: [[[[[[value]]]]]]}\n", ""), skills.Limits{YAMLDepth: 5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r, err := skills.LoadRegistry([]skills.Source{tc.source}, skills.WithLimits(tc.l)); !errors.Is(err, skills.ErrLimit) || r != nil {
				t.Fatalf("%v %v", r, err)
			}
		})
	}
	if _, err := skills.LoadRegistry([]skills.Source{base, source("beta", "", "")}, skills.WithLimits(skills.Limits{Skills: 1})); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
	for _, l := range []skills.Limits{{FileBytes: -1}, {TextBytes: 5 << 20}, {YAMLDepth: 33}, {YAMLNodes: 8193}, {Skills: 1025}} {
		if _, err := skills.LoadRegistry(nil, skills.WithLimits(l)); !errors.Is(err, skills.ErrInvalid) {
			t.Fatal(err)
		}
	}
	if _, err := skills.LoadRegistry(nil, nil); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := skills.LoadRegistry(nil, skills.WithLimits(skills.Limits{}), skills.WithLimits(skills.Limits{})); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	r, err := skills.LoadRegistry([]skills.Source{base}, skills.WithLimits(skills.Limits{TextBytes: 30}))
	if err != nil {
		t.Fatal(err)
	}
	if text, err := r.Activate("alpha"); !errors.Is(err, skills.ErrLimit) || text != "" {
		t.Fatal(text, err)
	}
	r, err = skills.LoadRegistry([]skills.Source{source("alpha", "", "ok")}, skills.WithLimits(skills.Limits{TextBytes: 64}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Apply(agent.AgentDefinition{Instructions: strings.Repeat("h", 40)}, "alpha"); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
	if _, err = r.Apply(agent.AgentDefinition{Instructions: strings.Repeat("h", 65)}); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
	// Exact boundary succeeds, one byte less fails. No partial body is returned.
	full, _ := load(t, base).Activate("alpha")
	r, err = skills.LoadRegistry([]skills.Source{base}, skills.WithLimits(skills.Limits{TextBytes: len(full)}))
	if err != nil {
		t.Fatal(err)
	}
	if text, err := r.Activate("alpha"); err != nil || text != full {
		t.Fatal(text, err)
	}
}

func TestLoadFSPathsBoundsAndLinkModes(t *testing.T) {
	s := source("alpha", "", "body")
	f := fstest.MapFS{"collection/alpha/SKILL.md": {Data: s.Content}, "collection/README.md": {Data: []byte("ignored")}}
	r, err := skills.LoadFS(f, "collection")
	if err != nil || len(r.Catalog()) != 1 {
		t.Fatal(r, err)
	}
	for _, root := range []string{"", "..", "../collection", "/collection", "collection/../collection", "collection\\alpha"} {
		if _, err := skills.LoadFS(f, root); !errors.Is(err, skills.ErrInvalid) {
			t.Fatal(root, err)
		}
	}
	if _, err := skills.LoadFS(nil, "."); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	for name, fixture := range map[string]fstest.MapFS{
		"invalid dir": {"Bad/SKILL.md": {Data: s.Content}}, "missing skill": {"alpha/other.md": {Data: s.Content}},
		"link directory":      {"alpha": {Mode: fs.ModeSymlink, Data: []byte("outside")}},
		"link file":           {"alpha/SKILL.md": {Mode: fs.ModeSymlink, Data: []byte("outside")}},
		"root component link": {"collection": {Mode: fs.ModeSymlink, Data: []byte("outside")}},
	} {
		t.Run(name, func(t *testing.T) {
			root := "."
			if name == "root component link" {
				root = "collection"
			}
			if _, err := skills.LoadFS(fixture, root); err == nil {
				t.Fatal("accepted unsafe FS")
			}
		})
	}
	if _, err := skills.LoadFS(f, "collection", skills.WithLimits(skills.Limits{Entries: 1})); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
	if _, err := skills.LoadFS(f, "collection", skills.WithLimits(skills.Limits{FileBytes: 10})); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
	if _, err := skills.LoadFS(f, "collection", skills.WithLimits(skills.Limits{TotalBytes: 10})); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
}

func TestLoadDirSymlinksTraversalAndTemporaryFixtures(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("LoadDir deliberately fails closed off Linux")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "alpha")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := source("alpha", "", "LOCAL-BODY").Content
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), data, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := skills.LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := r.Activate("alpha"); !strings.Contains(body, "LOCAL-BODY") {
		t.Fatal(body)
	}
	if _, err := skills.LoadDir(root + "/../" + filepath.Base(root)); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := skills.LoadDir(""); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, "alpha")} {
		if _, err := skills.LoadDir(path); !errors.Is(err, skills.ErrInvalid) {
			t.Fatal(path, err)
		}
	}
	// Swap the document to a symlink. Both LoadDir and honest os.DirFS reject it.
	if err := os.Remove(filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := skills.LoadDir(root); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := skills.LoadFS(os.DirFS(root), "."); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := skills.LoadDir(root); !errors.Is(err, skills.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestRegistryConcurrentReadIsolation(t *testing.T) {
	r := load(t, source("alpha", "metadata: {author: original}\n", "body"))
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				s, err := r.Inspect("alpha")
				if err != nil {
					t.Error(err)
					return
				}
				s.Metadata["author"] = "private mutation"
				c := r.Catalog()
				c[0].Name = "private"
				if _, err := r.Activate("alpha"); err != nil {
					t.Error(err)
				}
				if _, err := r.Apply(agent.AgentDefinition{}, "alpha"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	s, _ := r.Inspect("alpha")
	if s.Metadata["author"] != "original" || r.Catalog()[0].Name != "alpha" {
		t.Fatal("shared registry mutated")
	}
}

func FuzzLoadRegistryBounded(f *testing.F) {
	f.Add(source("alpha", "", "body").Content)
	f.Add([]byte("---\nname: &a alpha\ndescription: *a\n---\n"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1024 {
			t.Skip()
		}
		r, err := skills.LoadRegistry([]skills.Source{{Name: "alpha", Content: data}}, skills.WithLimits(skills.Limits{FileBytes: 1024, HeaderBytes: 512, BodyBytes: 512, TextBytes: 1024, YAMLNodes: 128, YAMLDepth: 8}))
		if err == nil {
			if _, err := r.Activate("alpha"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestActivationSelectionAndCombinedTextBudgets(t *testing.T) {
	r, err := skills.LoadRegistry([]skills.Source{source("alpha", "", "one")}, skills.WithLimits(skills.Limits{Skills: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if text, err := r.Activate("alpha", "alpha"); !errors.Is(err, skills.ErrLimit) || text != "" {
		t.Fatal(text, err)
	}
	a, b := source("alpha", "", strings.Repeat("A", 30)), source("beta", "", strings.Repeat("B", 30))
	r, err = skills.LoadRegistry([]skills.Source{a, b}, skills.WithLimits(skills.Limits{TextBytes: 80}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Activate("alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Activate("beta"); err != nil {
		t.Fatal(err)
	}
	if text, err := r.Activate("alpha", "beta"); !errors.Is(err, skills.ErrLimit) || text != "" {
		t.Fatal(text, err)
	}
	if _, err := skills.LoadRegistry([]skills.Source{a, b}, skills.WithLimits(skills.Limits{TotalBytes: len(a.Content) + len(b.Content) - 1})); !errors.Is(err, skills.ErrLimit) {
		t.Fatal(err)
	}
}
