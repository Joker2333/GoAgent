// Command v02 is a deterministic, keyless v0.2 integration demonstration.
// Run from the module root: go run ./examples/v02
// All model requests, including summaries and child requests, go through the SDK.
// The temporary directory is private and deliberately retained for inspection.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/artifact"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

var markerPattern = regexp.MustCompile(`part_[1-4]|business_receipt`)
var workerKeys = []string{"worker-a", "worker-b"}

func encode(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func call(id, name string, args any) agent.ToolCall {
	return agent.ToolCall{ID: id, Name: name, Arguments: encode(args)}
}

func messageData(messages []agent.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Text)
		b.WriteByte('\n')
		b.Write(m.JSON)
		b.WriteByte('\n')
	}
	return b.String()
}

// No hidden step counter: a restarted child derives progress from the current
// projected Messages, including any untrusted context_summary supplied by SDK.
func leafModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	key := ""
	for _, m := range req.Messages {
		if m.Origin == "delegation_brief" {
			key = m.Text
		}
	}
	if key != workerKeys[0] && key != workerKeys[1] {
		return agent.ModelResponse{}, fmt.Errorf("missing durable worker brief: %q", key)
	}
	data := messageData(req.Messages)
	maxPart := 0
	for _, marker := range markerPattern.FindAllString(data, -1) {
		if strings.HasPrefix(marker, "part_") && int(marker[len(marker)-1]-'0') > maxPart {
			maxPart = int(marker[len(marker)-1] - '0')
		}
	}
	if maxPart < 4 {
		next := maxPart + 1
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{call(fmt.Sprintf("fetch-%d", next), "fetch", map[string]any{"worker": key, "part": next})}}, nil
	}
	if !strings.Contains(data, "business_receipt") {
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{call("commit", "business_commit", map[string]string{"worker": key})}}, nil
	}
	return agent.ModelResponse{Complete: true, Text: key + " completed four parts and observed business_receipt", JSON: encode(map[string]string{"worker": key, "business_receipt": key})}, nil
}

func summaryModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	if req.Purpose != "compact" || len(req.Tools) != 0 {
		return agent.ModelResponse{}, errors.New("summary must be a tool-free SDK compact request")
	}
	seen := map[string]bool{}
	for _, marker := range markerPattern.FindAllString(messageData(req.Messages), -1) {
		seen[marker] = true
	}
	markers := make([]string, 0, len(seen))
	for marker := range seen {
		markers = append(markers, marker)
	}
	sort.Strings(markers)
	// Only source markers are preserved. No fabricated references or runtime state.
	summary := agent.ContextSummary{SchemaVersion: 1, Summary: "Observed historical markers: " + strings.Join(markers, " ")}
	return agent.ModelResponse{Complete: true, JSON: encode(summary)}, nil
}

func rootModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	var receipts []agent.ChildReceipt
	for _, m := range req.Messages {
		if m.Role != "tool" || len(m.JSON) == 0 {
			continue
		}
		var wait agent.WaitResult
		if err := json.Unmarshal(m.JSON, &wait); err != nil {
			return agent.ModelResponse{}, err
		}
		if len(wait.Results) != 0 {
			if wait.TimedOut || len(wait.Results) != 2 {
				return agent.ModelResponse{}, errors.New("wait_all did not join two workers")
			}
			for _, child := range wait.Results {
				if child.State != agent.Completed || !strings.Contains(string(child.Result.JSON), "business_receipt") {
					return agent.ModelResponse{}, fmt.Errorf("unsuccessful child: %+v", child)
				}
			}
			return agent.ModelResponse{Complete: true, Text: "Both workers joined with durable business receipts.", JSON: encode(map[string]int{"joined_workers": len(wait.Results)})}, nil
		}
		var receipt agent.ChildReceipt
		if err := json.Unmarshal(m.JSON, &receipt); err != nil {
			return agent.ModelResponse{}, err
		}
		if receipt.ChildRunID != "" {
			receipts = append(receipts, receipt)
		}
	}
	if len(receipts) == 0 {
		calls := make([]agent.ToolCall, 0, 2)
		for _, key := range workerKeys {
			calls = append(calls, call("spawn-"+key, "spawn_agent", agent.SpawnSpec{CommandID: "spawn-" + key, Role: agent.AgentRef{ID: "worker", Version: "1"}, Task: key, SeedMode: agent.SeedIsolated}))
		}
		return agent.ModelResponse{Complete: true, Calls: calls}, nil
	}
	if len(receipts) != 2 || receipts[0].ChildRunID == receipts[1].ChildRunID {
		return agent.ModelResponse{}, fmt.Errorf("expected two distinct child receipts: %+v", receipts)
	}
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{call("wait-all", "wait_agents", agent.WaitSpec{Targets: []agent.RunID{receipts[0].ChildRunID, receipts[1].ChildRunID}, Mode: agent.WaitAll})}}, nil
}

// Fixture usage is explicitly synthetic but fully known: JSON bytes/3, not real
// provider billing or a proven tokenizer. Admission uses the SDK's same heuristic.
func metered(model agent.ModelFunc) agent.Model {
	return agent.ModelFunc(func(ctx context.Context, req agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		response, err := model(ctx, req, emit)
		if err != nil {
			return response, err
		}
		input, err := (agent.ByteTokenEstimator{}).Estimate(req)
		if err != nil {
			return agent.ModelResponse{}, err
		}
		output := int64((len(encode(response)) + 2) / 3)
		if output > int64(req.MaxOutputTokens) {
			return agent.ModelResponse{}, fmt.Errorf("fixture output %d exceeds bound %d", output, req.MaxOutputTokens)
		}
		response.Usage = agent.Usage{InputTokens: input, OutputTokens: output}
		return response, nil
	})
}

type businessReceipt struct {
	Worker          string            `json:"worker"`
	OperationID     agent.OperationID `json:"operation_id"`
	BusinessReceipt string            `json:"business_receipt"`
}

func tools(ledger string) []agent.Tool {
	workerProperty := `"worker":{"type":"string","enum":["worker-a","worker-b"]}`
	fetch := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "fetch", Version: "1", Effect: agent.ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{` + workerProperty + `,"part":{"type":"integer","minimum":1,"maximum":4}},"required":["worker","part"],"additionalProperties":false}`)},
		Func: func(_ context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
			var args struct {
				Worker string `json:"worker"`
				Part   int    `json:"part"`
			}
			if err := json.Unmarshal(x.Arguments, &args); err != nil {
				return agent.ToolResult{}, err
			}
			prefix := fmt.Sprintf("%s part_%d ", args.Worker, args.Part)
			return agent.ToolResult{Text: prefix + strings.Repeat("x", 1800-len(prefix))}, nil
		}}
	commit := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "business_commit", Version: "1", Effect: agent.NonIdempotent,
		Schema: json.RawMessage(`{"type":"object","properties":{` + workerProperty + `},"required":["worker"],"additionalProperties":false}`)},
		Func: func(_ context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
			var args struct {
				Worker string `json:"worker"`
			}
			if err := json.Unmarshal(x.Arguments, &args); err != nil {
				return agent.ToolResult{}, err
			}
			receipt := businessReceipt{Worker: args.Worker, OperationID: x.OperationID, BusinessReceipt: args.Worker}
			// Business-target key, not a per-attempt key. A duplicate dispatch fails
			// visibly; it cannot append a second effect or silently report success.
			f, err := os.OpenFile(filepath.Join(ledger, args.Worker+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return agent.ToolResult{}, fmt.Errorf("exclusive business effect %s: %w", args.Worker, err)
			}
			content := append(encode(receipt), '\n')
			_, writeErr := f.Write(content)
			if writeErr == nil {
				writeErr = f.Sync()
			}
			closeErr := f.Close()
			if err := errors.Join(writeErr, closeErr); err != nil {
				return agent.ToolResult{Unknown: true}, err
			}
			d, err := os.Open(ledger)
			if err != nil {
				return agent.ToolResult{Unknown: true}, err
			}
			err = errors.Join(d.Sync(), d.Close())
			if err != nil {
				return agent.ToolResult{Unknown: true}, err
			}
			return agent.ToolResult{JSON: encode(receipt)}, nil
		}}
	return []agent.Tool{fetch, commit}
}

func definitions() (agent.AgentDefinition, agent.AgentDefinition) {
	refs := []agent.ToolRef{{Name: "fetch", Version: "1"}, {Name: "business_commit", Version: "1"}}
	leaf := agent.AgentDefinition{ID: "worker", Version: "1", Model: "leaf", Tools: refs, Instructions: "Fetch four parts, propose one business commit, and report only observed results.",
		AgentDefinitionV02: agent.AgentDefinitionV02{Delegation: agent.DelegationPolicy{AllowWrites: true},
			Context: agent.ContextPolicy{Enabled: true, CompressorModel: "summary", KeepRecentTurns: 1, TriggerPercent: 60, TargetPercent: 40, HeadroomTokens: 128, MaxSummaryTokens: 256}}}
	root := agent.AgentDefinition{ID: "root", Version: "1", Model: "root", Tools: refs, Instructions: "Spawn two isolated workers and wait for both results.",
		AgentDefinitionV02: agent.AgentDefinitionV02{Delegation: agent.DelegationPolicy{Enabled: true, AllowWrites: true, AllowedRoles: []agent.AgentRef{{ID: leaf.ID, Version: leaf.Version}}, MaxConcurrent: 2, MaxTotalSpawns: 2, MaxDepth: 1, MaxControlOps: 8}}}
	return root, leaf
}

func eventually(ctx context.Context, e *agent.Engine, rootID agent.RunID, scope agent.Scope, what string, ready func(agent.TreeSnapshot) bool) (agent.TreeSnapshot, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var last agent.TreeSnapshot
	for {
		tree, err := e.InspectTree(ctx, rootID, scope)
		if err != nil {
			return tree, err
		}
		last = tree
		if ready(tree) {
			return tree, nil
		}
		for _, r := range tree.Runs {
			if r.State == agent.Failed || r.State == agent.Cancelled || r.State == agent.Suspended && r.Reason != agent.ReasonApproval && r.Reason != agent.ReasonPause {
				return tree, fmt.Errorf("waiting for %s: run=%s %s/%s pending=%+v error=%v", what, r.ID, r.State, r.Reason, r.Pending, r.Result.Error)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-ticker.C:
		}
	}
}

func signal(ctx context.Context, e *agent.Engine, run agent.Run, scope agent.Scope, kind agent.SignalKind) (*agent.RunHandle, error) {
	if run.Pending == nil {
		return nil, fmt.Errorf("run %s has no actual pending request", run.ID)
	}
	return e.Signal(ctx, run.ID, agent.Signal{ID: "demo-" + string(kind) + "-" + string(run.ID), RequestID: run.Pending.ID, Checkpoint: run.Checkpoint, Scope: scope, Kind: kind, OperationID: run.Pending.OperationID, Text: "Authenticated demo host decision, not a model approval."})
}

func run(ctx context.Context) error {
	directory, err := os.MkdirTemp("", "go-agent-v02-*")
	if err != nil {
		return err
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return err
	}
	ledger := filepath.Join(directory, "business-ledger")
	if err := os.Mkdir(ledger, 0700); err != nil {
		return err
	}
	rootDef, leafDef := definitions()
	fmt.Printf("Deterministic v0.2 demo: no API keys or external network.\nWorkspace retained (0700): %s\n", directory)
	fmt.Printf("Context policy: SDK DefaultContextManager; KeepRecentTurns=%d complete settled tool exchanges when no non-delegation user turn exists.\n", leafDef.Context.KeepRecentTurns)
	path := filepath.Join(directory, "runtime.sqlite")
	scope := agent.Scope{Namespace: "v02-demo", Subject: "authenticated-host-operator"}
	openEngine := func() (*agent.Engine, *sqlite.Store, error) {
		store, err := sqlite.Open(path)
		if err != nil {
			return nil, nil, err
		}
		artifacts, err := artifact.Open(filepath.Join(directory, "artifacts"))
		if err != nil {
			_ = store.Close()
			return nil, nil, err
		}
		caps := func(window int64) agent.ModelCapabilities {
			return agent.ModelCapabilities{ContextWindowTokens: window, MaxOutputTokens: 256, ProtocolFingerprint: "deterministic-json-v1", ProviderIdentity: "offline-demo"}
		}
		engine, err := agent.NewEngine(agent.EngineConfig{Store: store, Artifacts: artifacts, Tools: tools(ledger),
			Models:          map[string]agent.Model{"root": metered(rootModel), "leaf": metered(leafModel), "summary": metered(summaryModel)},
			EngineConfigV02: agent.EngineConfigV02{ContextManager: agent.DefaultContextManager{}, ModelCapabilities: map[string]agent.ModelCapabilities{"root": caps(32768), "leaf": caps(4200), "summary": caps(32768)}},
			Authorizer: agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
				decision := agent.Allow
				if req.Scope != scope {
					decision = agent.Deny
				} else if req.Tool.Name == "business_commit" {
					decision = agent.RequireApproval
				}
				return agent.AuthorizationDecision{Decision: decision, PolicyRevision: "demo-policy-1", Basis: "demo host policy; commits require independent approval"}, nil
			})})
		if err != nil {
			_ = store.Close()
			return nil, nil, err
		}
		for _, definition := range []agent.AgentDefinition{leafDef, rootDef} {
			if err := engine.Register(definition); err != nil {
				_ = engine.Close(context.Background())
				return nil, nil, err
			}
		}
		return engine, store, nil
	}
	first, firstStore, err := openEngine()
	if err != nil {
		return err
	}
	defer first.Close(context.Background())
	session, err := first.OpenSession(ctx, agent.SessionSpec{ID: "v02-session", Scope: scope, AgentID: rootDef.ID, AgentVersion: rootDef.Version})
	if err != nil {
		return err
	}
	handle, err := session.Start(ctx, agent.Input{ID: "two-workers", Goal: "Collect four parts per worker and commit each business target once.", Budget: agent.Budget{ModelRequests: 64, ToolOperations: 32, Tokens: 1000000}})
	if err != nil {
		return err
	}
	rootID := handle.RunID()
	before, err := eventually(ctx, first, rootID, scope, "two suspended approvals and root wait_all", func(tree agent.TreeSnapshot) bool {
		if len(tree.Runs) != 3 || tree.Root.State != agent.Waiting {
			return false
		}
		for _, r := range tree.Runs {
			if r.ParentRunID != "" && (r.State != agent.Suspended || r.Reason != agent.ReasonApproval || r.Pending == nil) {
				return false
			}
		}
		return true
	})
	if err != nil {
		return err
	}
	original := map[string]agent.Run{}
	for _, r := range before.Runs {
		if r.ParentRunID != "" {
			original[r.Goal] = r
			fmt.Printf("1. %s child=%s suspended=%s operation=%s grant=%s\n", r.Goal, r.ID, r.Reason, r.Pending.OperationID, r.GrantID)
		}
	}
	entries, err := os.ReadDir(ledger)
	if err != nil || len(entries) != 0 {
		return fmt.Errorf("business effects before approval: entries=%d error=%v", len(entries), err)
	}
	// Close while root is Waiting would cancel the active tree. Pause first;
	// stopInactive preserves children's existing awaiting_approval boundaries.
	if err := first.RequestPause(ctx, rootID); err != nil {
		return err
	}
	paused, err := eventually(ctx, first, rootID, scope, "entire tree suspended before close", func(tree agent.TreeSnapshot) bool {
		for _, r := range tree.Runs {
			if r.State != agent.Suspended {
				return false
			}
		}
		return len(tree.Runs) == 3 && tree.Root.Reason == agent.ReasonPause
	})
	if err != nil {
		return err
	}
	for _, r := range paused.Runs {
		if old, ok := original[r.Goal]; ok && (r.Pending == nil || r.Pending.OperationID != old.Pending.OperationID || r.Pending.ID != old.Pending.ID || r.Reason != agent.ReasonApproval) {
			return errors.New("tree pause replaced a child's pending approval identity")
		}
	}
	st, err := firstStore.Load(ctx)
	if err != nil {
		return err
	}
	if !st.Waits[rootID].Automatic && st.Waits[rootID].Mode != agent.WaitAll {
		return errors.New("root did not retain the persistent wait_all")
	}
	if err := first.Close(ctx); err != nil {
		return err
	}
	fmt.Println("2. Paused entire tree, preserving both approvals; Engine and SQLite closed.")
	second, store, err := openEngine()
	if err != nil {
		return err
	}
	defer second.Close(context.Background())
	reopened, err := second.InspectTree(ctx, rootID, scope)
	if err != nil {
		return err
	}
	st, err = store.Load(ctx)
	if err != nil {
		return err
	}
	if !st.Trees[rootID].RecoveryHold || reopened.Root.Reason != agent.ReasonPause {
		return errors.New("reopened tree must be held and still human-paused")
	}
	if _, err := second.ResumeTree(ctx, rootID, scope, reopened.Version); err != nil {
		return err
	}
	root, err := second.Inspect(ctx, rootID, scope)
	if err != nil {
		return err
	}
	if root.State != agent.Suspended || root.Reason != agent.ReasonPause {
		return errors.New("ResumeTree incorrectly resumed a human pause")
	}
	rootHandle, err := signal(ctx, second, root, scope, agent.SignalContinue)
	if err != nil {
		return err
	}
	fmt.Printf("3. Reopened same SQLite; RecoveryHold removed at version %d; root explicitly continued.\n", reopened.Version)
	for index, key := range workerKeys {
		old := original[key]
		child, err := second.Inspect(ctx, old.ID, scope)
		if err != nil {
			return err
		}
		if child.State != agent.Suspended || child.Reason != agent.ReasonApproval || child.Pending == nil || child.Pending.OperationID != old.Pending.OperationID || child.Pending.ID != old.Pending.ID {
			return fmt.Errorf("%s child or operation approval identity changed", key)
		}
		childHandle, err := signal(ctx, second, child, scope, agent.SignalApprove)
		if err != nil {
			return err
		}
		end, err := childHandle.AwaitBoundary(ctx)
		if err != nil {
			return err
		}
		if end.Run.State != agent.Completed {
			return fmt.Errorf("%s did not complete: %s/%s %v", key, end.Run.State, end.Run.Reason, end.Run.Result.Error)
		}
		if index == 0 {
			other, err := second.Inspect(ctx, original[workerKeys[1]].ID, scope)
			if err != nil {
				return err
			}
			entries, err := os.ReadDir(ledger)
			if err != nil || len(entries) != 1 || other.State != agent.Suspended || other.Reason != agent.ReasonApproval {
				return errors.New("approving first worker also approved/executed second worker")
			}
			fmt.Println("4. Approved worker-a only: one effect; worker-b remains awaiting_approval (independent boundary).")
		}
	}
	completed, err := rootHandle.AwaitBoundary(ctx)
	if err != nil {
		return err
	}
	if completed.Run.State != agent.Completed {
		return fmt.Errorf("root did not complete: %s/%s %v", completed.Run.State, completed.Run.Reason, completed.Run.Result.Error)
	}
	st, err = store.Load(ctx)
	if err != nil {
		return err
	}
	if err := verify(st, rootID, original, ledger); err != nil {
		return err
	}
	fmt.Printf("5. Root completed: %s\n", completed.Run.Result.Text)
	local, shared := completed.Run.Counters, st.BudgetAccounts[rootID]
	fmt.Printf("Root LOCAL counters: model_requests=%d tool_operations=%d known_usage=%d+%d=%d\n", local.ModelRequests, local.ToolOperations, local.Usage.InputTokens, local.Usage.OutputTokens, local.Usage.Tokens())
	fmt.Printf("TREE shared budget: model_requests=%d/%d tool_operations=%d/%d known_usage=%d+%d=%d/%d reserved=%d unknown=%v\n", shared.Counters.ModelRequests, shared.Limit.ModelRequests, shared.Counters.ToolOperations, shared.Limit.ToolOperations, shared.Counters.Usage.InputTokens, shared.Counters.Usage.OutputTokens, shared.Counters.Usage.Tokens(), shared.Limit.Tokens, shared.ReservedTokens, shared.Counters.Usage.Unknown)
	fmt.Printf("Audit events=%d; SQLite=%s; business ledger=%s\n", len(st.Events), path, ledger)
	fmt.Println("PASS: same children/commit operations; one durable effect each; committed automatic compactions; all requests and summaries charged once to root.")
	fmt.Println("Limits: offline synthetic usage; cooperative close/reopen at settled approvals, not process-kill/crash testing or a universal exactly-once guarantee. No microcompaction claimed.")
	return nil
}

func verify(st agent.State, rootID agent.RunID, original map[string]agent.Run, ledger string) error {
	var requests, operations, summaries int
	var usage agent.Usage
	for _, run := range st.Runs {
		if run.RootRunID != rootID || run.State != agent.Completed {
			return fmt.Errorf("unexpected tree member/state: %s %s", run.ID, run.State)
		}
		requests += run.Counters.ModelRequests
		operations += run.Counters.ToolOperations
		usage.InputTokens += run.Counters.Usage.InputTokens
		usage.OutputTokens += run.Counters.Usage.OutputTokens
		usage.Unknown = usage.Unknown || run.Counters.Usage.Unknown
	}
	if len(st.Runs) != 3 || len(st.AgentLinks) != 2 || st.Trees[rootID].TotalSpawns != 2 {
		return errors.New("duplicated or missing children across reopen")
	}
	entries, err := os.ReadDir(ledger)
	if err != nil || len(entries) != 2 {
		return fmt.Errorf("want exactly two business ledger files: %d %v", len(entries), err)
	}
	for _, key := range workerKeys {
		old := original[key]
		run := st.Runs[old.ID]
		if !run.Grant.AllowWrites || run.Grant.ParentID != st.Runs[rootID].GrantID || run.ParentRunID != rootID || run.GrantID != old.GrantID {
			return fmt.Errorf("%s narrowed grant/parent identity changed", key)
		}
		commits, fetches, committed := 0, 0, 0
		for _, id := range run.Operations {
			op := st.Operations[id]
			if op.State != agent.Succeeded || len(op.Attempts) != 1 || !op.Observed {
				return fmt.Errorf("unsettled/repeated operation %s: %s attempts=%d", id, op.State, len(op.Attempts))
			}
			if op.Tool.Name == "fetch" {
				fetches++
			}
			if op.Tool.Name == "business_commit" {
				commits++
				if op.ID != old.Pending.OperationID || op.Approval == nil || op.Approval.GrantID != run.GrantID || op.Approval.PolicyRevision != "demo-policy-1" || op.Approval.OperationID != op.ID {
					return fmt.Errorf("approval binding/operation identity mismatch: %s", id)
				}
			}
		}
		for _, record := range st.Compactions {
			if record.RunID != run.ID {
				continue
			}
			if record.Status != "committed" || record.Summary == nil || record.EstimatedAfterTokens >= record.EstimatedBeforeTokens {
				return fmt.Errorf("failed/non-shrinking compaction: %+v", record)
			}
			for _, marker := range markerPattern.FindAllString(messageData(record.Input.Messages), -1) {
				if !strings.Contains(record.Summary.Summary, marker) {
					return fmt.Errorf("%s summary omitted source marker %s", key, marker)
				}
			}
			committed++
			fmt.Printf("   %s compaction committed: %d -> %d estimated tokens; markers=%s\n", key, record.EstimatedBeforeTokens, record.EstimatedAfterTokens, record.Summary.Summary)
		}
		if fetches != 4 || commits != 1 || committed == 0 {
			return fmt.Errorf("%s: fetches=%d commits=%d committed_compactions=%d", key, fetches, commits, committed)
		}
		projectedFourthFetch := false
		for _, request := range st.Requests {
			if request.Request.RunID != run.ID || request.Request.Purpose != "main" || request.Request.ContextViewID == "" || request.Request.ContextRevision == 0 {
				continue
			}
			for _, proposed := range request.Response.Calls {
				if proposed.Name == "fetch" && proposed.ID == "fetch-4" {
					for _, m := range request.Request.Messages {
						if m.Origin == "context_summary" && strings.Contains(m.Text, "part_1") && strings.Contains(m.Text, "part_2") {
							projectedFourthFetch = true
						}
					}
				}
			}
		}
		if !projectedFourthFetch {
			return fmt.Errorf("%s fourth fetch was not decided from real SDK-projected summary", key)
		}
		data, err := os.ReadFile(filepath.Join(ledger, key+".json"))
		if err != nil {
			return err
		}
		var receipt businessReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return err
		}
		if receipt.Worker != key || receipt.BusinessReceipt != key || receipt.OperationID != old.Pending.OperationID {
			return fmt.Errorf("%s business ledger identity mismatch", key)
		}
		fmt.Printf("   %s same child=%s same operation=%s effects=1 attempts=1\n", key, run.ID, receipt.OperationID)
	}
	for id, record := range st.Requests {
		reservation, ok := st.Reservations[id]
		if !ok || !reservation.Settled || reservation.Unknown || reservation.Remaining != 0 || record.Status != "settled" || !record.UsageSettled || record.Response.Usage.Unknown || reservation.Usage != record.Response.Usage {
			return fmt.Errorf("request not settled exactly once with known usage: %s", id)
		}
		if record.Request.Purpose == "compact" {
			summaries++
			if record.Request.Model != "summary" || len(record.Request.Tools) != 0 {
				return errors.New("summary bypassed tool-free model dispatch")
			}
		}
	}
	account := st.BudgetAccounts[rootID]
	if requests != len(st.Requests) || requests != len(st.Reservations) || account.Counters.ModelRequests != requests || account.Counters.ToolOperations != operations || account.Counters.Usage != usage || usage.Unknown || account.ReservedTokens != 0 || account.UnknownExposure || account.Overrun || summaries == 0 {
		return fmt.Errorf("shared budget mismatch: requests=%d summaries=%d operations=%d usage=%+v account=%+v", requests, summaries, operations, usage, account)
	}
	fmt.Printf("   Budget verified: %d persisted requests include %d summary requests; local sum == root tree account.\n", requests, summaries)
	return nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "v02:", err)
		os.Exit(1)
	}
}
