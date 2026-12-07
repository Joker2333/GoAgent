# v0.2 deterministic integration demo

Run from the module root:

```sh
go run ./examples/v02
```

No LLM credentials, external API, or external network is used by the program. The runtime and its SQLite and artifact adapters are real. The host supplies deterministic implementations of the public `Model` interface. Their accounting is explicitly synthetic JSON bytes/3, not provider billing or a real tokenizer.

## Default context policy: autonomous-child support

This example now directly installs the SDK's **`DefaultContextManager`** in both the initial and reopened engines. The former example-local `toolTurnContext` workaround has been removed. There are no preinstalled context views or summaries: the SDK selects sources, dispatches the summary request, reserves and settles its usage, validates the result, installs the view through its CAS/provenance checks, and supplies the actual projected main requests.

The default policy retains its existing user-turn protection whenever the canonical history contains any `user` message whose origin is not `delegation_brief`. It does not reinterpret a long ordinary user turn as several compressible tool turns. This includes conservatively retaining the old boundary semantics for inbox messages and inherited user-shaped summaries.

When there is **no non-delegation user message**, `KeepRecentTurns` instead protects the most recent configured number of complete, settled assistant/tool exchanges, plus the entire suffix after the oldest retained exchange. An exchange is one assistant decision and **all** of its parallel tool-result siblings. Every result must have an operation ID and an explicit terminal state (`Succeeded`, `FailedKnown`, or `Denied`); unsafe/unobserved exchanges do not establish a settled turn. Missing or unrecognized states are not inferred to mean success. Fewer settled exchanges than the retention setting protects all history.

Only older complete settled exchanges can become fallback sources. Pinned messages (including the delegation brief), unsafe messages, and `Prepared`/`InFlight`/`Unknown` operations protect the entire containing exchange. Malformed or incomplete pairing is rejected, never split or silently repaired. Standalone assistant messages and briefs are not fallback sources even if a caller omits the brief's pin. These rules govern both semantic compaction and microcompaction eligibility.

The worker definition explicitly sets `KeepRecentTurns: 1`; the startup line reports that configuration rather than assuming a fixed retention value. The SDK default remains **3**, and regression tests also cover configured retention of 2 or more. The worker context window remains **4,200** tokens, with trigger/target percentages **60/40**, output limit **256**, and headroom **128**. No window was enlarged to avoid compaction.

## What a successful run checks

- The root model proposes two real `spawn_agent` calls; it extracts durable `ChildReceipt` child IDs and proposes persistent `wait_agents` with `WaitAll` before completing from the resulting `WaitResult`.
- Two isolated instances of role `worker@1` each perform four real `fetch` operations. Each response body is exactly 1,800 bytes, below both the default inline and microcompaction thresholds.
- Each stateless worker decides its next step from current Messages and summary markers, never a process-local step counter. Before the fourth main decision, the first two fetch results have been summarized; the persisted projected request contains their `part_1`/`part_2` markers.
- The summary model only returns schema-version-1 `ContextSummary` JSON, preserves every source `part_N`/`business_receipt` marker, emits no tool calls and invents no references.
- Child grants intersect root and worker tool permissions, with explicit write permission on both definitions. Only `business_commit` requires approval, with `demo-policy-1` revision.
- Both child runs reach `Suspended/awaiting_approval` with zero business effects. The root is paused and the entire tree is checked suspended before `Engine.Close` closes SQLite.
- The same database and artifact directory are reopened. The tree's actual `RecoveryHold` is checked, then `ResumeTree` clears only that hold. The root still requires its real `SignalContinue`; each child is approved separately using its unchanged actual pending request, checkpoint and operation ID.
- After approving only worker-a, exactly one business file exists and worker-b is still awaiting approval. Each original child and original commit operation completes without identity replacement.
- Each business-target-keyed ledger file is opened with `O_CREATE|O_EXCL`, written, file-synced and directory-synced. A duplicate dispatch fails visibly instead of appending or pretending success. Final validation checks exactly two files, one successful commit and one attempt per worker, plus the operation ID recorded in each file.
- Each worker has a shrinking `committed` compaction under the SDK default manager. Every persisted request and reservation is settled once with known usage and zero remaining reserve. Local run counters sum to the root tree budget, including all summary requests.

## Actual verification

The repaired default-policy source was run successfully with **Go 1.27.3 linux/arm64** (`GOTOOLCHAIN=local`):

```sh
go test . -run 'TestContextV02(Autonomous|RealUser)' -count=1
go test ./...
go run ./examples/v02
go vet ./examples/v02
```

All commands exited successfully. The executable performs the integration assertions above; the example package has no separate unit-test files. Core regression tests in `context_v02_test.go` cover retention counts, userless histories, parallel siblings, pins, unsafe/unobserved messages, explicit terminal states, missing/unknown/prepared/in-flight states, incomplete groups, microcompaction eligibility, and preservation of ordinary user-turn protection.

The new default-policy run is retained in [`stdout.log`](stdout.log); the full-library test output is in [`go-test.log`](go-test.log). The older workaround-based calibration remains, unchanged and explicitly historical, in [`run-calibration.log`](run-calibration.log).

Final retained workspace: `/tmp/go-agent-v02-2954272570` (mode `0700`). SQLite is `runtime.sqlite`; the two effect files are in `business-ledger/`. The program deliberately does not remove these files. Each invocation creates a fresh independent private workspace and prints its location.

Final observed values:

| Check | Result |
| --- | --- |
| Context manager | SDK `DefaultContextManager` |
| Root state | `completed` |
| Workers | 2 original children, both `completed` |
| Committed compactions | 2 total; each 2,681 → 1,309 estimated input tokens |
| Root local requests / tools | 3 / 3 |
| Whole-tree requests / tools | 17 / 13 |
| Summary requests included in tree | 2 |
| Root local known usage | 6,338 input + 384 output = 6,722 |
| Whole-tree known usage | 29,278 input + 1,216 output = 30,494 |
| Token limit / reserved / unknown | 1,000,000 / 0 / false |
| Durable business effects | worker-a: 1; worker-b: 1 |
| Audit events | 120 |

## Calibration failure, not hidden

[`run-initial.log`](run-initial.log) preserves the first failed run (exit status 1). Both original child approvals and close/reopen succeeded, but the root tried to echo the entire `WaitResult` as its final JSON. That made the synthetic response usage 266, over its configured 256 output bound. The root response now validates the full `WaitResult` but returns only `{"joined_workers":2}` plus concise final text. That first run's database had no compactions: at the time, requests reached approximately 3,582 estimated tokens, but the original default policy counted only user turns and protected the entire isolated-child loop. Its failed workspace remains `/tmp/go-agent-v02-706822394`.

A subsequent calibration used an example-local policy adapter to demonstrate the compaction pipeline. That historical adapter is no longer needed: **the SDK default strategy is now fixed**, and the current `stdout.log` demonstrates it directly at the same window size.

## Remaining limits

The fallback intentionally cannot compact standalone assistant text, incomplete exchanges, unobserved results, or exchanges lacking trustworthy terminal operation metadata. Large protected content, or too few settled exchanges for `KeepRecentTurns`, can still cause a safe context suspension rather than admission. Any non-delegation user message preserves the existing user-turn rules instead of opting into the fallback.

The example proves this cooperative, settled-approval close/reopen fixture. It does not claim process-kill crash safety, a universal exactly-once guarantee, real provider token accuracy, semantic summary quality, or microcompaction in this executable. The full-library tests passed for this change; the parent's independent final audit remains separate.
