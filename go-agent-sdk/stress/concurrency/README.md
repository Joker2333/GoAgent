# Agent Runtime concurrency stress harness

This standalone `main` program benchmarks the public `github.com/Joker2333/GoAgent/go-agent-sdk` API with a deterministic, offline `ModelFunc`, a real `ToolGateway` payload tool, and either `NewMemoryStore` or the SQLite adapter. It is self-contained under `stress/concurrency/`; it does not edit runtime code or existing tests. One Engine and one Store are shared by all root sessions. `-tasks` is the **total** number of root sessions/runs; `-concurrency` caps how many roots are active simultaneously. All sessions are created before a shared start gate releases the workers.

## Build

From the module root:

```sh
go build -o stress/concurrency/concurrency ./stress/concurrency
```

## Example runs

Small memory-backed run:

```sh
./stress/concurrency/concurrency \
  -store memory -concurrency 2 -tasks 2 -turns 4 -tool-bytes 4096 \
  -io-delay 0s -timeout 2m -out /tmp/concurrency-memory.json
```

SQLite-backed run (uses a unique temporary DB directory and reopens the DB for an exact persisted-state check before cleanup):

```sh
./stress/concurrency/concurrency \
  -store sqlite -concurrency 2 -tasks 2 -turns 4 -tool-bytes 4096 \
  -io-delay 0s -timeout 2m -out /tmp/concurrency-sqlite.json
```

Real scheduler/tree run, with two children spawned by each root and joined through `wait_agents`:

```sh
./stress/concurrency/concurrency \
  -store memory -concurrency 2 -tasks 2 -turns 2 -children 2 -tool-bytes 256 \
  -io-delay 0s -timeout 2m -out /tmp/concurrency-children.json
```

Use `-cpuprofile /tmp/concurrency.cpu` to collect a Go CPU profile. `-children 0` (the default) disables delegation; when enabled, each root calls the actual `spawn_agent` tool for its children, then `wait_agents` and validates the joined results.

## Output and capacity

The JSON output includes timestamps and runtime environment, parameters, per-run correctness details, per-task wall latency, p50/p95/p99/max, throughput, completion/failure counts and error groups, observed maximum concurrent model calls, model/tool counts, Go `MemStats` allocation/GC/goroutine data, one-second sampled RSS/heap/system-memory peaks, best-effort Linux process CPU time, and timed Store `Load`/`Update` call counts and durations. Store timing wraps the complete underlying API call with no state transformations; optional SQLite Store `Acquire`/`Release` hooks are forwarded. A short progress line is emitted every ten seconds. Timeout/error runs write a failure result and exit nonzero.

Every tool call checks exact payload length and deterministic contents, returns the same payload, and is checked again against the persisted operation ledger. For tree mode, child role, receipt/link identity, completed joins, exact operation counts, request reservations, settled usage, subtree budget-account totals, and absence of `Unknown` outcomes are checked.

All runtime limits are explicitly set: 64 MiB per-run history, 192 MiB tree history, 16 MiB model request, 256 MiB serialized State, and 64 KiB artifact reads. Payloads are limited to 4 MiB each and a conservative preflight estimates persisted payload volume because Store operations clone or serialize the full State. In particular, MemoryStore serializes access and clones State on updates, runtime byte checks serialize the complete State, and SQLite serializes its full snapshot and projections; higher task counts/history therefore increase both memory and store contention. Reduce tasks, turns, children, or payload size if preflight rejects a run or runtime limits are reached.

This tool is intended for controlled smoke/benchmark runs. Its output must not be interpreted as evidence that an unrun full-load test completed.
