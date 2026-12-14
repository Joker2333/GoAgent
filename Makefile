.PHONY: test race vet verify coverage demo demo-v02 demo-unit fuzz bench

test:
	go test ./... -count=1 -timeout=60s

race:
	go test -race ./... -count=2 -timeout=300s

vet:
	go vet ./...

verify:
	./scripts/verify.sh

coverage:
	mkdir -p test-results
	go test ./... -coverpkg=./... -coverprofile=test-results/coverage.out -count=1 -timeout=60s
	go tool cover -func=test-results/coverage.out

demo:
	go run ./examples/demo

demo-v02:
	go run ./examples/v02

demo-unit:
	go run ./examples/unit

fuzz:
	go test . -run '^$$' -fuzz '^FuzzUnitDecisionContract$$' -fuzztime=20s -parallel=2

bench:
	go test . -run '^$$' -bench '^BenchmarkUnitRoundTrip$$' -benchmem -benchtime=1s -count=3
