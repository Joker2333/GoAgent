# Optional Agent Skills (v0.5)

`skills` is a host-side, opt-in, **body-only** loader for [Agent Skills](https://agentskills.io/specification). It does not implement another agent, inference loop, automatic discovery, model I/O, memory, script runner, tool gateway, MCP discovery/unlock, or authorization policy. No real user skills are installed by this package or its tests.

## Lifecycle and trust boundary

1. A host loads a selected collection with `LoadDir`, `LoadFS`, or `LoadRegistry`.
2. `Catalog()` reveals only `name` and `description`, sorted by name. These values remain lower-trust data, not standing instructions. The package never automatically injects the catalog into a prompt.
3. The host can explicitly `Inspect(name)` to obtain an **untrusted**, detached review snapshot: exact Markdown body, description, license, compatibility, string-map metadata and the `allowed-tools` string. Do not expose `Inspect` as an authority-changing model tool.
4. **Only after review**, the host explicitly selects names and calls `Apply` or `Activate`. This call is the host's decision to promote selected bodies to instructions. It is not a content sanitizer or an automatic security review.
5. Register the returned **new definition** and start a new run. A changed, already-registered ID/version is rejected by the engine; use a new version when changing active skills. The package has no access to an engine/run and cannot mutate a running definition.

A normal tool result is not standing instructions. In particular, returning a body from a tool does not activate it. There is no run-time reload, file watcher or background memory. Loaded strings are immutable Go values; the registry retains no file handles, `fs.FS`, or source byte slices. All maps and slices returned to the host are detached.

```go
import (
    agent "github.com/Joker2333/GoAgent/go-agent-sdk"
    "github.com/Joker2333/GoAgent/go-agent-sdk/skills"
)

func reviewedDefinition(root string, selected []string, base agent.AgentDefinition) (agent.AgentDefinition, error) {
    registry, err := skills.LoadDir(root)
    if err != nil {
        return agent.AgentDefinition{}, err
    }
    // Host may display registry.Catalog(), then review registry.Inspect(name).
    // selected must be an explicit HOST choice, not automatic model selection.
    // Empty selected means no bodies are activated.
    return registry.Apply(base, selected...)
}
```

`root` is a collection directory containing immediate skill directories, e.g. `root/pdf-reader/SKILL.md`. Each immediate directory must be a valid skill with `SKILL.md`; root-level regular files are ignored. No recursive skill discovery is performed.

Other entry points:

```go
registry, err := skills.LoadFS(vettedStableFS, "collection")
registry, err := skills.LoadRegistry([]skills.Source{
    {Name: "reviewed-example", Content: rawSkillMarkdown},
})
text, err := registry.Activate("reviewed-example", "another-reviewed-skill")
```

`Activate` returns a string rendered as `## Activated skill: NAME\nBODY`, separated by blank lines, in the caller's chosen order. It includes only selected bodies and name markers, not descriptions, license, compatibility, arbitrary metadata or tool hints. Unknown names, repeated selections and output overflow are errors; partial output is never returned. A later Markdown `---` line is ordinary body content, not additional frontmatter.

`Apply` appends this text to existing `Instructions` with a blank-line separator, bounds the **complete resulting Instructions**, and returns a detached `agent.AgentDefinition`. `Tools`, delegation roles, resource restrictions and acceptance criteria are copied without modification. `Activate` is also available for manual composition, but hosts manually appending its result must independently bound their complete instruction text; prefer `Apply`.

### Existing engine behavior remains authoritative

Activation completes before `Engine.Register`/new definition creation. The resulting text is ordinary `AgentDefinition.Instructions`, covered by the existing frozen definition and context configuration's `InstructionsDigest`/fingerprint. Context compression projects message history, not these instructions. The full request, including active instructions, still counts against the engine token estimator, context window, output reservation, headroom and shared token budget. Byte budgets here are not token estimates.

`allowed-tools` is experimental metadata only. `Inspect` retains its original string but the package neither parses it into permissions nor appends it to instructions. It cannot modify `Tools`, a capability grant, authorization, approval, resource restrictions or MCP availability. Even a separately registered tool remains unavailable unless the host independently grants it through the ordinary SDK controls. Skill Markdown can itself mention tools; text still grants no authority.

## YAML compatibility profile

The package uses **`gopkg.in/yaml.v3 v3.0.1`**, decoding into a real YAML AST; it does not implement an ad hoc key/value parser. The frontmatter must start on the first line with exactly `---` and end on a later line with exactly `---`. LF and CRLF are accepted; UTF-8 is required, BOM and indented/spaced delimiters are rejected. The body is retained byte-for-byte as a UTF-8 string. Empty bodies are allowed.

The following deliberately strict interoperability profile is applied, rather than silently accepting and discarding ambiguous input:

| Header | Accepted type / validation |
| --- | --- |
| `name` | Required YAML **string**, 1–64 ASCII characters: lowercase letters, digits and hyphens; no leading/trailing/consecutive hyphens; must exactly match the directory or `Source.Name`. |
| `description` | Required YAML **string**, 1–1024 Unicode code points, with at least one non-whitespace character. Literal/folded block scalars and Unicode values work. |
| `license` | Optional YAML string, bounded by the header/file budgets. |
| `compatibility` | Optional YAML string, at most 500 Unicode code points. |
| `metadata` | Optional mapping with only YAML string keys and string values, with a separate decoded key+value byte budget. |
| `allowed-tools` | Optional YAML **string**, informational only; a YAML sequence is deliberately rejected. |

All duplicate header keys, duplicate metadata keys and unknown headers fail. Header names are case-sensitive. **No implicit type coercion**: quote numeric-looking skill names and metadata such as `version: "1"`; bare numbers, booleans, dates, nulls, lists and nested metadata are rejected where a string is required. Standard explicit `!!str` is allowed; application-specific tags are rejected.

Only one YAML document is accepted. Aliases, anchors (even unused anchors), merge keys, custom tags, excessive AST depth/nodes and malformed documents fail closed. No alias expansion is performed. The frontmatter byte cap bounds the real parser's input before parsing; AST depth and node limits are checked before fields are consumed. These restrictions intentionally exclude some otherwise-valid YAML forms and may require rewriting a third-party skill before loading. Extensions belong in a string-map `metadata` entry, not an unknown top-level header.

## Bounded loading and activation

Use `skills.WithLimits(skills.Limits{...})` as the sole optional configuration argument. Each zero field selects its default; negative values and values above hard ceilings are invalid. Every over-budget input/output fails; nothing is silently truncated.

| Limit | Default | Hard ceiling |
| --- | ---: | ---: |
| Skills in collection | 128 | 1024 |
| Entries per enumerated directory | 512 | 4096 |
| Individual `SKILL.md` raw bytes | 256 KiB | 1 MiB |
| YAML frontmatter bytes | 16 KiB | 64 KiB |
| Individual Markdown body bytes | 128 KiB | 1 MiB |
| Decoded metadata key + value bytes | 8 KiB | 64 KiB |
| Total loaded `SKILL.md` raw bytes | 1 MiB | 16 MiB |
| Activated text / complete Apply Instructions | 256 KiB | 4 MiB |
| YAML AST depth (document root is 0) | 16 | 32 |
| YAML AST node count (keys included) | 2048 | 8192 |

Raw total bounds include both headers and bodies, so cumulative body bytes cannot exceed the total budget. Directory enumeration uses positive-size `fs.ReadDirFile.ReadDir(n)` batches rather than unbounded `fs.ReadDir`. File reads check the advertised size and also use a budget+1 limited reader, covering stale/misleading size reports. `LoadRegistry` checks supplied sizes before parsing; the host owns any cost of acquiring those bytes beforehand. `errors.Is` works with `ErrInvalid`, `ErrLimit`, and `ErrNotFound` for package validation errors; ordinary FS errors may also be returned.

## Filesystem boundaries and portability

All skill names are single safe ASCII components; traversal, absolute names, separators and backslashes are rejected. `LoadFS` root must be `fs.ValidPath` (`.` allowed), with no backslashes. Inspected root path components, immediate skill directories, and the selected `SKILL.md` must not be symlinks; documents must be regular files. Unreferenced resource paths are **not visited** or validated, because this version never reads them.

On **Linux**, `LoadDir` pins the collection through directory descriptors and opens every path component with `openat`/`O_NOFOLLOW`, including root ancestors. This rejects symlink roots/ancestors and prevents symlink-swap traversal races. Files are opened nonblocking then checked for regular type so a swapped FIFO cannot block document loading. It holds no descriptors after returning. Ordinary concurrent file writes are not an atomic snapshot; use a stable host-owned collection for reproducible review.

On non-Linux systems, `LoadDir` deliberately returns an error rather than silently weakening no-follow safety. Use `LoadRegistry` or an appropriate vetted `fs.FS` with `LoadFS`. This is a documented v0.5 portability limitation, not a silent best-effort link policy.

A caller-supplied `fs.FS` is itself a trusted host capability: it must correctly report entry modes, implement `fs.ReadDirFile` for bounded enumeration, not hide symlinks behind `Open`, and remain stable during loading. Go 1.23's generic `fs.FS` interface cannot enforce no-follow semantics or constrain malicious filesystem implementations. Prefer `LoadDir` for untrusted local Linux directory layouts. A malicious custom `fs.FS` can execute arbitrary host Go code, which is outside a data loader's sandbox.

## Resources and execution: deliberately absent

v0.5 supports **only `SKILL.md` metadata and body**. Links to `references/`, `scripts/`, `assets/`, absolute paths or URLs remain inert text. There is no `ReadResource` API in this version, no automatic file read, executable process, network fetch, tool registration, approval or MCP unlock. Hosts must independently implement and authorize any resource tool they choose to expose; the loader does not pretend that text provides such permissions.

## Validation

All fixtures are temporary `SKILL.md` bytes/directories; no user skills are created. The package includes strict YAML/multiline/Unicode/type/duplicate/name tests, all byte and AST limit tests, traversal/symlink cases, deterministic activation and disclosure/metadata isolation tests, concurrent-read race tests and a bounded parser fuzz target.

`TestEngineContextCompactionPreservesActivatedInstructionsAndFingerprint` runs the real engine and context manager: semantic compaction occurs, the main request still contains active standing instructions and no inactive body, the existing context fingerprint covers those instructions, canonical history stays unchanged, and the complete request estimate fits the trusted window. Additional engine tests reject oversized active instructions and insufficient token budgets before dispatch, and actively attempt an ungranted hinted tool with a permissive host authorizer: neither authorization nor execution is reached.
