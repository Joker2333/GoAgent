// Command inspect reads a stopped stress database without creating an Engine.
// It never resumes tasks or replays operations. Original results remain intact.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

func raw(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func load(path string) agent.State {
	s, err := sqlite.Open(path)
	if err != nil {
		panic(err)
	}
	st, err := s.Load(context.Background())
	if err != nil {
		panic(err)
	}
	if err = s.Close(); err != nil {
		panic(err)
	}
	return st
}
func main() {
	db := flag.String("db", "", "stopped SQLite database")
	original := flag.String("original", "", "original context stress result JSON")
	out := flag.String("out", "", "exclusive-create supplemental diagnostic JSON")
	flag.Parse()
	if *db == "" || *original == "" || *out == "" {
		panic("db, original, out required")
	}
	data, err := os.ReadFile(*original)
	if err != nil {
		panic(err)
	}
	var report struct {
		StateHash string `json:"state_sha256"`
		Options   struct {
			Siblings int `json:"siblings"`
		} `json:"options"`
		Receipts []struct {
			Turn      int               `json:"turn"`
			Sibling   int               `json:"sibling"`
			Operation agent.OperationID `json:"operation_id"`
			SHA       string            `json:"sha256"`
		} `json:"payload_receipts"`
	}
	if err = json.Unmarshal(data, &report); err != nil {
		panic(err)
	}
	first := load(*db)
	second := load(*db)
	h1, h2 := hash(raw(first)), hash(raw(second))
	checks := []string{}
	seen := map[string]bool{}
	turns := map[int]int{}
	for _, receipt := range report.Receipts {
		key := fmt.Sprintf("%d/%d", receipt.Turn, receipt.Sibling)
		if seen[key] {
			checks = append(checks, "duplicate receipt "+key)
		}
		seen[key] = true
		op, exists := first.Operations[receipt.Operation]
		if !exists || op.State != agent.Succeeded || !op.Observed {
			checks = append(checks, "receipt operation not succeeded/observed "+key)
			continue
		}
		body := raw(struct {
			Text string          `json:"text"`
			JSON json.RawMessage `json:"json,omitempty"`
		}{op.Result.Text, op.Result.JSON})
		if hash(body) != receipt.SHA {
			checks = append(checks, "receipt payload hash mismatch "+key)
			continue
		}
		messageMatch := false
		for _, m := range first.Runs[op.RunID].Messages {
			if m.Role == "tool" && m.OperationID == op.ID && m.Text == op.Result.Text && string(m.JSON) == string(op.Result.JSON) {
				messageMatch = true
			}
		}
		if !messageMatch {
			checks = append(checks, "canonical payload missing "+key)
			continue
		}
		turns[receipt.Turn]++
	}
	fullTurns := 0
	for n := 1; turns[n] == report.Options.Siblings; n++ {
		fullTurns++
	}
	unknown, unsettled := 0, 0
	operationStates := map[string]int{}
	requestStates := map[string]int{}
	outcomes := []map[string]any{}
	for _, op := range first.Operations {
		operationStates[string(op.State)]++
		if op.State == agent.Unknown || op.Result.Unknown {
			unknown++
		}
	}
	for _, request := range first.Requests {
		requestStates[request.Status]++
		if !request.UsageSettled {
			unsettled++
		}
	}
	for _, r := range first.Runs {
		outcomes = append(outcomes, map[string]any{"id": r.ID, "role": r.Definition.ID, "state": r.State, "reason": r.Reason, "pending": r.Pending, "queue_length": len(r.Queue), "cancellation_requested": r.CancellationRequested})
	}
	result := map[string]any{"diagnostic": "post-close read-only stability and executed-payload check", "database": *db, "stable_across_two_store_opens": h1 == h2, "post_close_hash": h1, "post_close_equals_pre_close_active_snapshot": h1 == report.StateHash, "recorded_receipts": len(report.Receipts), "validated_payloads": len(seen) - len(checks), "contiguous_succeeded_observed_tool_turns": fullTurns, "payload_checks_passed": len(checks) == 0, "errors": checks, "unknown_operations": unknown, "unsettled_requests": unsettled, "operation_states": operationStates, "request_states": requestStates, "run_outcomes": outcomes, "note": "No Engine created. A timeout snapshot can be active; Engine.Close may settle or suspend/cancel it. Post-close state is not required to equal a pre-close active snapshot. This supplemental check does not turn the original timeout into a completed workload."}
	file, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		panic(err)
	}
	b, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		panic(err)
	}
	_, err = file.Write(append(b, '\n'))
	if err != nil {
		panic(err)
	}
	if err = file.Close(); err != nil {
		panic(err)
	}
	fmt.Println(string(b))
	if h1 != h2 || len(checks) > 0 || strings.TrimSpace(h1) == "" {
		os.Exit(1)
	}
}
