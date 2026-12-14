# Optional local toolkit

`toolkit` is a Go 1.23 package of optional `agent.Tool` implementations. It does **not** create another agent loop, install an authorizer, automatically approve a call, or provide an OS sandbox. Register its tools with the existing Engine; the original ToolGateway performs schema validation, authorization, approval binding and operation journaling.

## Construction and registration

```go
local, err := toolkit.New(toolkit.Config{
    Root:        "/absolute/explicit/workspace",
    Version:     "workspace-a-policy-1", // host-owned frozen registration identity
    AllowWrites: true,                  // independent explicit opt-in
    AllowShell:  false,                 // independent explicit opt-in, off by default
})
if err != nil {
    return err
}
defer local.Close() // close Engine first; cancel active calls before closing

cfg.Tools = append(cfg.Tools, local.Tools()...)
// cfg.Store, cfg.Models, and cfg.Authorizer must be supplied by the host.
// Toolkit never sets these. A nil Authorizer does NOT authorize reads.
// A typical interactive host returns RequireApproval for NonIdempotent tools.

for _, tool := range local.Tools() {
    d := tool.Definition()
    definition.Tools = append(definition.Tools, agent.ToolRef{
        Name: d.Name, Version: d.Version,
    })
}
```

`New(Config) (*Toolkit, error)`, `Tools() []agent.Tool`, and `Close() error` are the public lifecycle API. `Close` is idempotent and waits for active operations; calls after closing return an error. A Toolkit must not be copied.

### Frozen registration identity

`Config.Version` is an explicit **host-owned** tool registration identity; empty means `toolkit.Version` (`"v1"`). Use a distinct, stable version for each frozen host policy/configuration. Reusing one version **must preserve all execution semantics**, including the actual Root directory, AllowWrites/AllowShell, ShellEnv **values**, timeouts, and limits. On reopening a durable Store after changing any of these, change the Toolkit version and the agent definition/version and ToolRefs as appropriate. Otherwise an old approved ToolRef could refer to a changed root or environment. The package does not persist configuration or claim to detect such host misconfiguration automatically. No Root path or environment secret value is put in tool definitions.

### Defaults and limits

| Config field | Default | Meaning |
|---|---|---|
| `Root string` | **required** | Clean absolute existing directory; no symlink components |
| `Version string` | `"v1"` | Host-owned frozen registration identity, at most 128 bytes |
| `AllowWrites bool` | `false` | Install write and edit |
| `AllowShell bool` | `false` | Independently install foreground process tool |
| `MaxReadBytes int64` | 1 MiB | Per-file complete reads; aggregate grep byte budget |
| `MaxWriteBytes int64` | 1 MiB | Maximum resulting file bytes |
| `MaxOutputBytes int` | 64 KiB | Maximum encoded result JSON payload; minimum 512 |
| `MaxEntries int` | 1024 | Entries examined per list/glob/grep call |
| `MaxDepth int` | 32 | Descents into child directories during recursive searches |
| `ShellTimeout time.Duration` | 30 seconds | Maximum foreground command duration |
| `ShellEnv []string` | empty | **Exact** explicit environment, not merged with `os.Environ()` |

Zero limits choose defaults; negative values are rejected. Read/write limits cannot exceed 1 GiB; depth cannot exceed 256. A read can consume one extra byte to distinguish exact EOF from overflow, but that byte is never returned as complete content. Large host-specified limits remain the host's memory responsibility.

## Tools and exact parameter contract

All tools are JSON Schema draft 2020-12 compatible object schemas with `additionalProperties: false`. Their actual `ToolDefinition.Version` is `Config.Version`. Required fields are marked below; optional directory paths default to `"."`. Paths use clean, relative **slash** notation: no absolute path, `..` component, NUL, backslash, empty component, redundant `.` or trailing slash. `"."` is accepted for directory arguments only.

| Name | Effect | Parameters |
|---|---|---|
| `toolkit_read` | `ReadOnly` | **`path: string`** |
| `toolkit_list` | `ReadOnly` | `path?: string` |
| `toolkit_glob` | `ReadOnly` | **`pattern: string`**, `path?: string` |
| `toolkit_grep` | `ReadOnly` | **`query: nonempty string`**, `path?: string` |
| `toolkit_write` | `NonIdempotent` | **`path: string`, `content: string`**, exactly one of **`expected_sha256: string`** or **`create_only: true`** |
| `toolkit_edit` | `NonIdempotent` | **`path: string`, `old: nonempty string`, `new: string`, `expected_sha256: string`** |
| `toolkit_shell` | `NonIdempotent` | **`command: string`**, `args?: []string` (at most 256), `cwd?: string` |

`expected_sha256` is exactly 64 lowercase hexadecimal digits. Write/Edit are installed only with AllowWrites. Shell is installed only with AllowShell. No network-specific tool is installed.

### Read and search semantics

Read returns `{path, content, sha256, bytes, complete:true}` only for a complete regular UTF-8 text file. NUL-containing and invalid UTF-8 data are rejected, as are oversized input and oversized encoded output. It never silently returns a truncated string as a complete read. Concurrent external modification is not a snapshot guarantee; the digest describes the bytes actually read.

List enumerates immediate directory entries with their kind (`file`, `directory`, `symlink`, `special`). Glob recursively enumerates below a directory, matching the full Root-relative path with Go `path.Match`: `*` does not cross `/`, and there is **no special `**` recursive extension**. For example `src/*.go` matches immediate files under `src`; traversal is recursive but matching remains ordinary `path.Match`. Grep is a **literal substring** search, not a regex; it recursively searches regular UTF-8 files and returns one `{path,line,text}` record per matching line, with 1-based line numbers. Search `path` arguments identify directories, not individual files.

Search output is `SearchResult` JSON: `entries` or `matches`, `complete`, optional `reasons`, `visited`, `bytes_read`, `skipped`. Traversal is filesystem order, not sorted pagination. Entry/depth/read/output limits produce `complete:false` with the relevant reason. Unreadable, changing, binary or nonregular grep inputs also mark the search incomplete. List/Glob may identify a symlink entry but never follow it. Grep does not follow symlinks. No partial line or partial file content is disguised as complete evidence. Cancellation returns an explicit error rather than partial search evidence.

### Cooperative CAS and atomic replacement

Every write requires either the current SHA-256 or exclusive creation. Edit additionally requires exactly one occurrence of `old`, counting **overlapping** occurrences; zero or multiple matches are conflicts. There is no fuzzy edit, global replacement or unconditional overwrite option.

Writes are serialized within one Toolkit instance and recheck the original file hash immediately before commit. New content is staged in a random, exclusive 0600 file in the anchored parent directory, the temporary file is fsynced and closed, then atomically renamed, and the parent directory is fsynced. The resulting file is 0600; old permissions, ownership details, ACLs, xattrs, and hardlink relationships are not preserved. Exclusive creation uses Linux `renameat2(RENAME_NOREPLACE)`; there is no unsafe check-then-replace fallback if unsupported. No missing parent directories are created automatically.

A successful receipt is `{path,sha256,bytes,committed:true,durable:true}`. Known precommit validation/CAS/temp-file failures return an explicit known failure when cleanup succeeds. Generic rename failures are conservatively `Unknown`; a successful rename followed by parent-directory fsync failure is `Unknown` with `committed:true,durable:false`. Failed cleanup is also `Unknown`. An exclusive-create EEXIST conflict is a definitive known no-commit failure. A settled successful commit remains success if cancellation races after the commit, while the original Gateway may conservatively classify cancellation-associated failures as unknown. Do not blindly retry an unknown non-idempotent operation.

This is **cooperative, per-instance CAS**, not an OS atomic hash compare-and-swap against malicious other writers. Another process may change a file in the final hash-check-to-rename interval. Other processes and Toolkit instances are not locked.

### Explicit Shell opt-in

Shell accepts an **absolute executable path** and literal argv. It does not implicitly run `/bin/sh -c`, expand strings, resolve executables through a host PATH, or call commands found in another tool's returned text. A host can explicitly approve `/bin/sh` with arguments, which is arbitrary code execution and must be treated accordingly. The configured ShellEnv is the exact environment; default empty does not expose the whole host secret environment.

`cwd` is opened through the same anchored no-follow directory traversal. On Linux the child changes directory through the already-open fd under `/proc/self/fd` before exec; `/proc` is required and failure does not trigger a path-based fallback. `command` itself is deliberately an absolute **host executable**, not a Root-confined path.

**Root is only a working directory, NOT a sandbox.** An enabled process can read/write outside Root, use network, read data accessible to the host user, spawn descendants, or attempt to escape its process group. Use a real OS sandbox/container and an appropriate approval policy when needed. Environment variables the host explicitly chooses to pass can affect executable behavior.

Output combines stdout/stderr into one bounded, synchronized buffer. JSON escaping is budgeted, so the raw capture can be smaller than MaxOutputBytes; output reports `truncated` and `complete`. Invalid output UTF-8 bytes are explicitly described as replaced. A nonzero exit returns its exit code/output with `Unknown:true`, since exit status cannot establish whether arbitrary side effects happened. Timeout/cancellation kills the process group and returns `Unknown:true`. Remaining members of the original process group are killed even after the leader exits. Pipe wait has a short bounded delay; no background-service mode is provided. Descendants deliberately creating a new session/process group cannot be reliably contained without an OS sandbox, so there is no claim that all arbitrary grandchildren are contained.

## Filesystem security boundary and portability

Linux operations are anchored to a directory fd opened at construction. Root is opened component by component from `/`; child paths use `openat` with `O_NOFOLLOW`, `O_DIRECTORY` on intermediate directories and `O_NONBLOCK` plus a regular-file check for reads. Final entries are also no-follow. There is no `EvalSymlinks`-then-open security check. The anchored root continues to refer to the same directory if the host later replaces its path. Tests exercise both directory/symlink and leaf/symlink `RENAME_EXCHANGE` races.

**Only Linux is supported.** Non-Linux builds compile, but `New` returns an explicit unsupported error. They never silently downgrade to path-only checks. Kernel/filesystem support for exclusive rename and directory fsync is required for successful durable writes.

No defense is claimed against privileged mount manipulation, maliciously moved open directories, hostile other processes, existing hardlinks to files outside Root, or arbitrary Shell code. In particular, an fd can continue referring to a directory another process moved, and hardlinked file contents are readable. Ordinary local filesystem calls check cancellation between bounded operations; a blocked kernel/filesystem syscall cannot be forcibly interrupted by Go context alone. This package is a bounded local tool collection, **not a filesystem/OS security sandbox**.

## Tests

```sh
GOTOOLCHAIN=go1.23.12 go test -count=1 -v ./toolkit
GOTOOLCHAIN=go1.23.12 go test -race -count=1 -v ./toolkit
GOTOOLCHAIN=go1.23.12 go vet ./toolkit
```

Tests use temporary directories and safe local process fixtures only. They include ordinary operations; input, traversal and output bounds; cancellation during reads/traversal and before/after commit; exact/overlapping edit matches; CAS conflicts and concurrent single-winner writes; symlink exchange races; FIFO rejection; atomic-content readers; deterministic temp-sync/rename/parent-sync/cleanup faults; exact Shell environment and cwd, echo/nonzero exit/output limit/process-group cancellation; and real Engine tests proving reads still need authorization, writes run exactly once after host approval, default registration has no Shell, and all schemas compile through the original Gateway.
