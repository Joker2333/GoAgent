#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export RESULT_DIR="${RESULT_DIR:-test-results/optimization-v04-local/validation}"
mkdir -p "$RESULT_DIR"
if [[ -e "$RESULT_DIR/unit.jsonl" ]]; then
  echo "refusing to overwrite validation evidence: $RESULT_DIR" >&2
  exit 1
fi
./scripts/verify.sh
printf '[v04] repeated notification, copy isolation, context, scheduler, wait race\n'
go test -race . ./internal/notify -run 'Test(StateCloneMemoryStore|V04|Hub|ContextV04|SchedulerV04|WaitCancelV04)' -count=10 -timeout=180s 2>&1 | tee "$RESULT_DIR/v04-repeated-race.txt"
printf '[v04] identical-fixture actual MemoryStore read microbenchmark\n'
go test . -run '^$' -bench '^BenchmarkMemoryStoreBoundaryRead$' -benchmem -benchtime=300ms -count=3 2>&1 | tee "$RESULT_DIR/boundary-benchmark.txt"
printf '[v04] build reproducible stress binaries\n'
go build -o stress/concurrency/concurrency ./stress/concurrency
go build -o stress/context/context-stress ./stress/context
go build -o stress/rootcontext/rootcontext-stress ./stress/rootcontext
printf '[v04] validation complete\n'
