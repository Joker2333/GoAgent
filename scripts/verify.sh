#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
RESULT_DIR="${RESULT_DIR:-test-results}"
mkdir -p "$RESULT_DIR"
unformatted="$(gofmt -l .)"
if [[ -n "$unformatted" ]]; then
  printf 'Go source formatting required:\n%s\n' "$unformatted" >&2
  exit 1
fi
{
  date -u '+UTC %Y-%m-%dT%H:%M:%SZ'
  go version
  go env GOOS GOARCH
} > "$RESULT_DIR/environment.txt"
echo '[verify] modules and uncached unit tests'
go mod verify | tee "$RESULT_DIR/modules.txt"
go test ./... -count=1 -timeout=60s -json > "$RESULT_DIR/unit.jsonl"
echo '[verify] race, two full rounds'
go test -race ./... -count=2 -timeout=300s 2>&1 | tee "$RESULT_DIR/race.txt"
echo '[verify] vet and coverage'
go vet ./... 2>&1 | tee "$RESULT_DIR/vet.txt"
go test ./... -coverpkg=./... -coverprofile="$RESULT_DIR/coverage.out" -count=1 -timeout=60s 2>&1 | tee "$RESULT_DIR/coverage.txt"
go tool cover -func="$RESULT_DIR/coverage.out" > "$RESULT_DIR/coverage-functions.txt"
echo '[verify] minimum Go version and CGO disabled'
GOTOOLCHAIN="${MIN_GO_TOOLCHAIN:-go1.23.12}" go test ./... -count=1 -timeout=60s 2>&1 | tee "$RESULT_DIR/go1.23.txt"
CGO_ENABLED=0 go test ./... -count=1 -timeout=60s 2>&1 | tee "$RESULT_DIR/no-cgo.txt"
echo '[verify] runnable examples'
go run ./examples/demo | tee "$RESULT_DIR/demo.txt"
go run ./examples/v02 | tee "$RESULT_DIR/demo-v02.txt"
go run ./examples/unit | tee "$RESULT_DIR/demo-unit.txt"
go run ./examples/quickstart | tee "$RESULT_DIR/demo-quickstart.txt"
go run ./cmd/agent -provider offline -prompt '验证 SDK 接入' -stream > "$RESULT_DIR/cli-offline.txt" 2> "$RESULT_DIR/cli-offline-diagnostics.txt"
go test ./... -list . > "$RESULT_DIR/test-list.txt"
RESULT_DIR="$RESULT_DIR" python3 scripts/summarize_validation.py
