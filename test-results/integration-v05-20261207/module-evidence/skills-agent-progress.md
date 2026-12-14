# Skills API / dependency notification

Only adding `skills/` under `/home/ubuntu/go-agent-sdk`.

**Required parent action:** add direct dependency `gopkg.in/yaml.v3 v3.0.1` to root go.mod/go.sum. This agent will not edit either root file.

Proposed API: `LoadDir(root string, opts ...Option)`, `LoadFS(fsys fs.FS, root string, opts ...Option)`, `LoadRegistry(sources []Source, opts ...Option)` return immutable `*Registry`; `Source{Name string, Content []byte}` carries raw SKILL.md. `Catalog() []Entry` only exposes name/description. Explicit host review via `Inspect(name)` returns a defensive copy of body/metadata. `Activate(names ...string) (string,error)` uses caller order and rejects duplicates/unknowns/budget overflow. `Apply(def agent.AgentDefinition,names ...string)` returns detached definition with bounded appended Instructions; no tools/grants/authorization changes. Apply must run before registering/starting a new definition. v0.5 is body-only: no resource/script reads, secondary model I/O, background memory, tools, or running-definition mutation.

Compatibility: real YAML v3 AST parsing; strict allowed headers, duplicate/type checks, bounds; no aliases/anchors/custom tags/multi-document frontmatter. Unicode permitted in values, ASCII spec-compliant name matching directory. Documentation will state compatibility restrictions and fs.FS trust limits.
