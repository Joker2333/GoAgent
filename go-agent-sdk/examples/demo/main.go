// Command demo runs a deterministic, keyless agent against a local HTTP service.
//
// Run from the module root:
//
//	go run ./examples/demo
//
// No LLM or external API is contacted. A temporary SQLite database and durable
// artifact directory are retained so the resulting audit and receipt can be
// inspected. The automatic approval below stands in for an authenticated host UI;
// production applications must obtain the actual human decision themselves.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/artifact"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

type record struct {
	Status   string `json:"status"`
	Revision int    `json:"revision"`
}

type business struct {
	mu       sync.Mutex
	state    record
	receipts map[string]record
	writes   int
	reads    int
}

func (b *business) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/status":
		b.reads++
		_ = json.NewEncoder(w).Encode(b.state)
	case r.Method == http.MethodGet && r.URL.Path == "/operations":
		result, ok := b.receipts[r.URL.Query().Get("key")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	case r.Method == http.MethodPost && r.URL.Path == "/status":
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			http.Error(w, "idempotency key required", http.StatusBadRequest)
			return
		}
		if result, ok := b.receipts[key]; ok {
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		var update struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil || update.Status != "approved" {
			http.Error(w, "invalid update", http.StatusBadRequest)
			return
		}
		b.state = record{Status: update.Status, Revision: b.state.Revision + 1}
		b.writes++
		b.receipts[key] = b.state
		_ = json.NewEncoder(w).Encode(b.state)
	default:
		http.NotFound(w, r)
	}
}

func requestJSON(ctx context.Context, client *http.Client, method, endpoint string, args []byte, key string) (agent.ToolResult, bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(args))
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return agent.ToolResult{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return agent.ToolResult{}, false, fmt.Errorf("business API returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	if !json.Valid(data) {
		return agent.ToolResult{}, false, errors.New("business API returned invalid JSON")
	}
	return agent.ToolResult{JSON: data}, true, nil
}

type updateTool struct {
	client    *http.Client
	baseURL   string
	artifacts agent.ArtifactStore
}

var _ agent.QueryableTool = (*updateTool)(nil)

func (*updateTool) Definition() agent.ToolDefinition {
	return agent.ToolDefinition{Name: "approve_record", Version: "1", Effect: agent.Idempotent, IdempotencyWindow: time.Hour,
		Description: "Approve the pending record with a remote idempotency key.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"const":"approved"}},"required":["status"],"additionalProperties":false}`)}
}

func (t *updateTool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	result, _, err := requestJSON(ctx, t.client, http.MethodPost, t.baseURL+"/status", x.Arguments, x.IdempotencyKey)
	if err != nil {
		return result, err
	}
	receipt := fmt.Sprintf("# Approval receipt\n\nOperation: %s\n\nIdempotency key: %s\n\nRemote response: %s\n", x.OperationID, x.IdempotencyKey, result.JSON)
	ref, err := t.artifacts.Put(ctx, x.Scope, "text/markdown; charset=utf-8", []byte(receipt))
	if err != nil {
		// The remote write already happened. Return an error rather than pretending
		// it was rolled back; the runtime can recover by the receipt Lookup below.
		return agent.ToolResult{Unknown: true}, err
	}
	result.Artifacts = []agent.Artifact{ref}
	return result, nil
}

func (t *updateTool) Lookup(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, bool, error) {
	return requestJSON(ctx, t.client, http.MethodGet, t.baseURL+"/operations?key="+url.QueryEscape(x.IdempotencyKey), nil, "")
}

// The model decides from its conversation, never a hidden runtime step counter.
func deterministicModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	var read bool
	for _, message := range req.Messages {
		if message.Role != "tool" {
			continue
		}
		switch message.ToolCallID {
		case "read":
			read = true
		case "approve":
			return agent.ModelResponse{Complete: true, Text: "The remote record is approved and a receipt is available.", JSON: message.JSON}, nil
		}
	}
	if read {
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "approve", Name: "approve_record", Arguments: json.RawMessage(`{"status":"approved"}`)}}}, nil
	}
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "read", Name: "read_status", Arguments: json.RawMessage(`{}`)}}}, nil
}

func run(ctx context.Context) error {
	directory, err := os.MkdirTemp("", "agent-runtime-demo-")
	if err != nil {
		return err
	}
	fmt.Printf("Local deterministic demo; no API keys and no external network.\nWorkspace retained at %s\n", directory)
	remote := &business{state: record{Status: "pending", Revision: 1}, receipts: map[string]record{}}
	server := httptest.NewServer(remote)
	defer server.Close()
	artifacts, err := artifact.Open(filepath.Join(directory, "artifacts"))
	if err != nil {
		return err
	}
	scope := agent.Scope{Namespace: "demo-company", Subject: "authenticated-demo-operator"}
	read := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "read_status", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)},
		Func: func(ctx context.Context, _ agent.ToolExecution) (agent.ToolResult, error) {
			result, _, err := requestJSON(ctx, server.Client(), http.MethodGet, server.URL+"/status", nil, "")
			return result, err
		}}
	write := &updateTool{client: server.Client(), baseURL: server.URL, artifacts: artifacts}
	policy := agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		if req.Scope != scope {
			return agent.AuthorizationDecision{Decision: agent.Deny, Basis: "wrong authenticated scope"}, nil
		}
		if req.Effect == agent.ReadOnly {
			return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "demo read permission"}, nil
		}
		return agent.AuthorizationDecision{Decision: agent.RequireApproval, Basis: "a human must approve changes"}, nil
	})
	verifier := agent.VerifierFunc(func(_ context.Context, e agent.EvidenceBundle) (agent.Verdict, error) {
		proposed := e.FinalJSON
		checkID := "verify-final"
		if e.Operation != nil {
			op := e.Operation
			if op.State != agent.Succeeded || op.Result.Error != nil || op.Result.Unknown {
				return agent.Verdict{}, errors.New("cannot verify an unsettled operation")
			}
			proposed = op.Result.JSON
			if op.Tool.Name == "read_status" {
				// The main read is already evidence; the verifier performs no I/O.
				var initial record
				if err := json.Unmarshal(proposed, &initial); err != nil {
					return agent.Verdict{}, err
				}
				if initial != (record{Status: "pending", Revision: 1}) {
					return agent.Verdict{Kind: agent.Unachievable, Reason: "unexpected initial record"}, nil
				}
				return agent.Verdict{Kind: agent.Pass, Reason: "read result contains the pending record", Evidence: []string{string(op.ID)}}, nil
			}
			checkID = "verify-write-" + string(op.ID)
		}
		var expected, observed record
		if err := json.Unmarshal(proposed, &expected); err != nil {
			return agent.Verdict{}, err
		}
		// These are provisional evidence requests, not a passing verdict. The
		// runtime applies the same authorization, budget and journal as any tool.
		if len(e.Checks) == 0 {
			return agent.Verdict{ReadOnlyChecks: []agent.ToolCall{{ID: checkID, Name: "read_status", Arguments: json.RawMessage(`{}`)}}, Reason: "request an independent status GET through the gateway"}, nil
		}
		if len(e.Checks) != 1 {
			return agent.Verdict{}, errors.New("expected one completed status check for this target")
		}
		check := e.Checks[0]
		// The final needs a fresh GET, not the previous write's verification.
		if check.Purpose != "verification" || check.CallID != checkID || check.Tool != (agent.ToolRef{Name: "read_status", Version: "1"}) || check.Effect != agent.ReadOnly || check.State != agent.Succeeded || check.Result.Error != nil || check.Result.Unknown {
			return agent.Verdict{}, errors.New("expected this target's successful read-only status check")
		}
		if err := json.Unmarshal(check.Result.JSON, &observed); err != nil {
			return agent.Verdict{}, err
		}
		if expected != observed || observed != (record{Status: "approved", Revision: 2}) {
			return agent.Verdict{Kind: agent.Unachievable, Reason: "independent HTTP query does not support claimed success"}, nil
		}
		return agent.Verdict{Kind: agent.Pass, Reason: "gateway status GET matches structured evidence", Evidence: []string{string(check.ID)}}, nil
	})
	definition := agent.AgentDefinition{ID: "approval-demo", Version: "1", Model: "deterministic", Strategy: "react", Supervision: agent.StrictSupervision,
		Instructions: "Read status, propose approval, and report only the observed result.",
		Tools:        []agent.ToolRef{{Name: "read_status", Version: "1"}, {Name: "approve_record", Version: "1"}}, Acceptance: []string{"Remote record is approved at revision 2."}}
	path := filepath.Join(directory, "runtime.sqlite")
	openEngine := func() (*agent.Engine, *sqlite.Store, error) {
		store, err := sqlite.Open(path)
		if err != nil {
			return nil, nil, err
		}
		e, err := agent.NewEngine(agent.EngineConfig{Store: store, Models: map[string]agent.Model{"deterministic": agent.ModelFunc(deterministicModel)},
			Tools: []agent.Tool{read, write}, Authorizer: policy, Artifacts: artifacts, Verifier: verifier})
		if err != nil {
			_ = store.Close()
			return nil, nil, err
		}
		if err := e.Register(definition); err != nil {
			_ = e.Close(context.Background())
			return nil, nil, err
		}
		return e, store, nil
	}
	first, _, err := openEngine()
	if err != nil {
		return err
	}
	defer first.Close(context.Background())
	session, err := first.OpenSession(ctx, agent.SessionSpec{ID: "demo-session", Scope: scope, AgentID: definition.ID, AgentVersion: definition.Version})
	if err != nil {
		return err
	}
	paused, err := session.Run(ctx, agent.Input{ID: "approve-record", Goal: "Approve the pending business record and save the receipt."})
	if err != nil {
		return err
	}
	if paused.Run.State != agent.Suspended || paused.Run.Reason != agent.ReasonApproval || paused.Run.Pending == nil {
		return fmt.Errorf("expected approval boundary, got state=%s reason=%s", paused.Run.State, paused.Run.Reason)
	}
	fmt.Printf("1. Read verified; run %s suspended for approval.\n", paused.Run.ID)
	fmt.Printf("   Frozen operation: %s; checkpoint: %d\n", paused.Run.Pending.OperationID, paused.Run.Checkpoint)
	if err := first.Close(ctx); err != nil {
		return err
	}
	fmt.Println("2. Closed SQLite and Engine; reopening with the same versioned capabilities.")
	second, store, err := openEngine()
	if err != nil {
		return err
	}
	defer second.Close(context.Background())
	// Only trusted host code constructs this signal. The model cannot approve itself.
	handle, err := second.Signal(ctx, paused.Run.ID, agent.Signal{ID: "demo-human-approval", RequestID: paused.Run.Pending.ID, Checkpoint: paused.Run.Checkpoint,
		Scope: scope, Kind: agent.SignalApprove, OperationID: paused.Run.Pending.OperationID, Text: "Approved by the demo host operator."})
	if err != nil {
		return err
	}
	completed, err := handle.AwaitBoundary(ctx)
	if err != nil {
		return err
	}
	if completed.Run.State != agent.Completed || completed.Run.Result.Verification != "verified" {
		return fmt.Errorf("workflow did not verify: state=%s reason=%s error=%v", completed.Run.State, completed.Run.Reason, completed.Run.Result.Error)
	}
	remote.mu.Lock()
	writes, reads := remote.writes, remote.reads
	remote.mu.Unlock()
	if writes != 1 {
		return fmt.Errorf("expected one business mutation; got %d", writes)
	}
	if reads != 3 || completed.Run.Counters.ToolOperations != 4 || completed.Run.Counters.ModelRequests != 3 || len(completed.Run.Operations) != 4 {
		return fmt.Errorf("expected one main read, one write and two gateway verification reads; reads=%d counters=%+v operations=%d", reads, completed.Run.Counters, len(completed.Run.Operations))
	}
	fmt.Printf("3. Same run resumed in new segment %s; remote mutation count: %d.\n", completed.SegmentID, writes)
	fmt.Printf("4. Gateway-backed verifier: %s; two fresh status checks. Result: %s\n", completed.Run.Result.Verification, completed.Run.Result.JSON)
	state, err := store.Load(ctx)
	if err != nil {
		return err
	}
	for _, id := range completed.Run.Operations {
		for _, ref := range state.Operations[id].Result.Artifacts {
			content, err := artifacts.Get(ctx, scope, ref)
			if err != nil {
				return err
			}
			fmt.Printf("5. Durable receipt artifact %s (%d bytes, sha256 %s):\n%s", ref.ID, ref.Size, ref.SHA256, content)
		}
	}
	fmt.Printf("Audit events: %d. SQLite: %s\n", len(state.Events), path)
	fmt.Println("This example proves one dispatch in this fixture, not a universal exactly-once guarantee.")
	return nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}
