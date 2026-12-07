package integration_test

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
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

var testScope = agent.Scope{Namespace: "tenant-acme", Subject: "operator-alice"}

const emptyObjectSchema = `{"type":"object","additionalProperties":false}`
const updateSchema = `{"type":"object","properties":{"status":{"type":"string","enum":["approved"]}},"required":["status"],"additionalProperties":false}`

type statusRecord struct {
	Status   string `json:"status"`
	Revision int    `json:"revision"`
}

// businessService is a real HTTP boundary, not a mock of Engine internals. It
// implements remote deduplication and a queryable operation receipt.
type businessService struct {
	mu        sync.Mutex
	current   statusRecord
	receipts  map[string]statusRecord
	posts     int
	mutations int
	lookups   int
	reads     atomic.Int64
	keys      []string
}

func newBusinessService(t *testing.T) (*businessService, *httptest.Server) {
	t.Helper()
	b := &businessService{current: statusRecord{Status: "pending", Revision: 1}, receipts: map[string]statusRecord{}}
	server := httptest.NewServer(http.HandlerFunc(b.serveHTTP))
	t.Cleanup(server.Close)
	return b, server
}

func (b *businessService) serveHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/status":
		b.reads.Add(1)
		_ = json.NewEncoder(w).Encode(b.current)
	case r.Method == http.MethodGet && r.URL.Path == "/operations":
		b.lookups++
		receipt, ok := b.receipts[r.URL.Query().Get("key")]
		if !ok {
			http.Error(w, "receipt not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(receipt)
	case r.Method == http.MethodPost && r.URL.Path == "/status":
		b.posts++
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			http.Error(w, "Idempotency-Key is required", http.StatusBadRequest)
			return
		}
		b.keys = append(b.keys, key)
		if receipt, ok := b.receipts[key]; ok {
			_ = json.NewEncoder(w).Encode(receipt)
			return
		}
		var change struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&change); err != nil || change.Status != "approved" {
			http.Error(w, "invalid change", http.StatusBadRequest)
			return
		}
		b.current.Status = change.Status
		b.current.Revision++
		b.mutations++
		b.receipts[key] = b.current
		_ = json.NewEncoder(w).Encode(b.current)
	default:
		http.NotFound(w, r)
	}
}

func (b *businessService) counts() (statusRecord, int, int, int, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current, b.posts, b.mutations, b.lookups, append([]string(nil), b.keys...)
}

type statusTool struct {
	client  *http.Client
	baseURL string
	write   bool
	loseAck atomic.Bool
}

var _ agent.QueryableTool = (*statusTool)(nil)

func (s *statusTool) Definition() agent.ToolDefinition {
	if !s.write {
		return agent.ToolDefinition{Name: "read_status", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(emptyObjectSchema)}
	}
	return agent.ToolDefinition{
		Name: "update_status", Version: "1", Effect: agent.Idempotent,
		IdempotencyWindow: time.Hour, Schema: json.RawMessage(updateSchema),
		Normalize: func(raw json.RawMessage) (json.RawMessage, error) {
			var arg struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(raw, &arg); err != nil {
				return nil, err
			}
			arg.Status = strings.ToLower(strings.TrimSpace(arg.Status))
			return json.Marshal(arg)
		},
	}
}

func (s *statusTool) Execute(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
	method := http.MethodGet
	if s.write {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+"/status", bytes.NewReader(x.Arguments))
	if err != nil {
		return agent.ToolResult{}, err
	}
	if s.write {
		req.Header.Set("Idempotency-Key", x.IdempotencyKey)
		req.Header.Set("Content-Type", "application/json")
	}
	result, _, err := s.request(req)
	if err == nil && s.write && s.loseAck.CompareAndSwap(true, false) {
		// The service committed, but the caller never obtained a reliable receipt.
		return agent.ToolResult{Unknown: true}, errors.New("simulated lost acknowledgement after remote commit")
	}
	return result, err
}

func (s *statusTool) Lookup(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/operations?key="+url.QueryEscape(x.IdempotencyKey), nil)
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	return s.request(req)
}

func (s *statusTool) request(req *http.Request) (agent.ToolResult, bool, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return agent.ToolResult{}, false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return agent.ToolResult{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return agent.ToolResult{}, false, fmt.Errorf("business service: HTTP %d: %s", resp.StatusCode, data)
	}
	if !json.Valid(data) {
		return agent.ToolResult{}, false, errors.New("business service returned invalid JSON")
	}
	return agent.ToolResult{JSON: data}, true, nil
}

// workflowModel uses only the public conversation supplied to a model. It has no
// reference to the Store, controller, Run checkpoint, or a test-side step counter.
func workflowModel(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	var read, updated *statusRecord
	for _, message := range req.Messages {
		if message.Role != "tool" {
			continue
		}
		var record statusRecord
		if err := json.Unmarshal(message.JSON, &record); err != nil {
			return agent.ModelResponse{}, err
		}
		switch message.ToolCallID {
		case "read":
			copy := record
			read = &copy
		case "update":
			copy := record
			updated = &copy
		}
	}
	response := agent.ModelResponse{Complete: true, Usage: agent.Usage{InputTokens: 20, OutputTokens: 10}}
	switch {
	case read == nil:
		response.Calls = []agent.ToolCall{{ID: "read", Name: "read_status", Arguments: json.RawMessage(`{}`)}}
	case updated == nil && read.Status == "pending":
		response.Calls = []agent.ToolCall{{ID: "update", Name: "update_status", Arguments: json.RawMessage(`{"status":" APPROVED "}`)}}
	case updated != nil:
		response.Text = "The remote record is approved."
		response.JSON, _ = json.Marshal(updated)
	default:
		return agent.ModelResponse{}, errors.New("unexpected business state")
	}
	return response, nil
}

func businessVerifier(calls *atomic.Int64) agent.Verifier {
	return agent.VerifierFunc(func(_ context.Context, evidence agent.EvidenceBundle) (agent.Verdict, error) {
		calls.Add(1)
		data := evidence.FinalJSON
		checkID := "verify-final"
		if evidence.Operation != nil {
			op := evidence.Operation
			if op.State != agent.Succeeded || op.Result.Error != nil || op.Result.Unknown {
				return agent.Verdict{}, errors.New("verification was given an unsettled operation")
			}
			data = op.Result.JSON
			if op.Tool.Name == "read_status" {
				// The main read already supplies evidence; no extra GET is needed.
				var initial statusRecord
				if err := json.Unmarshal(data, &initial); err != nil {
					return agent.Verdict{}, err
				}
				if initial != (statusRecord{Status: "pending", Revision: 1}) {
					return agent.Verdict{Kind: agent.Unachievable, Reason: "unexpected initial remote state"}, nil
				}
				return agent.Verdict{Kind: agent.Pass, Reason: "read result contains the pending record", Evidence: []string{string(op.ID)}}, nil
			}
			checkID = "verify-write-" + string(op.ID)
		}
		var proposed statusRecord
		if err := json.Unmarshal(data, &proposed); err != nil {
			return agent.Verdict{}, err
		}
		// Request evidence, not a passing judgment. Only the gateway performs I/O.
		// A distinct final ID also detects accidental reuse of the write's check.
		if len(evidence.Checks) == 0 {
			return agent.Verdict{ReadOnlyChecks: []agent.ToolCall{{ID: checkID, Name: "read_status", Arguments: json.RawMessage(`{}`)}}, Reason: "request an independent status GET through the gateway"}, nil
		}
		if len(evidence.Checks) != 1 {
			return agent.Verdict{}, errors.New("expected one completed status check for this target")
		}
		check := evidence.Checks[0]
		if check.Purpose != "verification" || check.CallID != checkID || check.Tool != (agent.ToolRef{Name: "read_status", Version: "1"}) || check.Effect != agent.ReadOnly || check.State != agent.Succeeded || check.Result.Error != nil || check.Result.Unknown {
			return agent.Verdict{}, errors.New("verification evidence is not this target's successful read-only status check")
		}
		var actual statusRecord
		if err := json.Unmarshal(check.Result.JSON, &actual); err != nil {
			return agent.Verdict{}, err
		}
		if actual != (statusRecord{Status: "approved", Revision: 2}) {
			return agent.Verdict{Kind: agent.Unachievable, Reason: "remote state does not satisfy acceptance"}, nil
		}
		if proposed != actual {
			return agent.Verdict{Kind: agent.Unachievable, Reason: "reported result differs from remote state"}, nil
		}
		return agent.Verdict{Kind: agent.Pass, Reason: "gateway status GET matches structured evidence", Evidence: []string{string(check.ID)}}, nil
	})
}

func workflowDefinition() agent.AgentDefinition {
	return agent.AgentDefinition{ID: "business-workflow", Version: "1", Model: "deterministic", Strategy: "react", Supervision: agent.StrictSupervision,
		Instructions: "Read the record, then propose approving it; never claim completion without the tool receipt.",
		Tools:        []agent.ToolRef{{Name: "read_status", Version: "1"}, {Name: "update_status", Version: "1"}},
		Acceptance:   []string{"The remote record is approved at revision 2."}}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustEngine(t *testing.T, cfg agent.EngineConfig, def agent.AgentDefinition) *agent.Engine {
	t.Helper()
	e, err := agent.NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Errorf("close engine: %v", err)
		}
	})
	if err := e.Register(def); err != nil {
		t.Fatal(err)
	}
	return e
}

func mustSession(t *testing.T, ctx context.Context, e *agent.Engine, def agent.AgentDefinition) *agent.Session {
	t.Helper()
	s, err := e.OpenSession(ctx, agent.SessionSpec{ID: "session-1", Scope: testScope, AgentID: def.ID, AgentVersion: def.Version})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func approvalSignal(boundary agent.Boundary, id string) agent.Signal {
	return agent.Signal{ID: id, RequestID: boundary.Run.Pending.ID, Checkpoint: boundary.Run.Checkpoint, Scope: testScope,
		Kind: agent.SignalApprove, OperationID: boundary.Run.Pending.OperationID, Text: "approved by authenticated test operator"}
}

func TestBusinessWorkflowApprovalSQLiteRestart(t *testing.T) {
	for _, lostAck := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost_ack=%t", lostAck), func(t *testing.T) {
			ctx := testContext(t)
			business, server := newBusinessService(t)
			read := &statusTool{client: server.Client(), baseURL: server.URL}
			write := &statusTool{client: server.Client(), baseURL: server.URL, write: true}
			write.loseAck.Store(lostAck)
			var verifications atomic.Int64
			path := filepath.Join(t.TempDir(), "runtime.sqlite")
			store, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			policy := agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
				decision := agent.Allow
				if req.Effect != agent.ReadOnly {
					decision = agent.RequireApproval
				}
				return agent.AuthorizationDecision{Decision: decision, Basis: "tenant workflow policy"}, nil
			})
			def := workflowDefinition()
			cfg := agent.EngineConfig{Store: store, Models: map[string]agent.Model{"deterministic": agent.ModelFunc(workflowModel)}, Tools: []agent.Tool{read, write}, Authorizer: policy, Verifier: businessVerifier(&verifications)}
			first := mustEngine(t, cfg, def)
			session := mustSession(t, ctx, first, def)
			handle, err := session.Start(ctx, agent.Input{ID: "approve-record-1", Goal: "Approve the pending remote record."})
			if err != nil {
				t.Fatal(err)
			}
			paused, err := handle.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if paused.Run.State != agent.Suspended || paused.Run.Reason != agent.ReasonApproval || paused.Run.Pending == nil {
				t.Fatalf("expected approval boundary, got %+v", paused.Run)
			}
			if verifications.Load() != 1 {
				t.Fatalf("strict supervisor must verify read before approval; calls=%d", verifications.Load())
			}
			if business.reads.Load() != 1 {
				t.Fatalf("initial read verification must not issue another GET; got %d", business.reads.Load())
			}
			_, posts, mutations, _, _ := business.counts()
			if posts != 0 || mutations != 0 {
				t.Fatalf("mutation before approval: posts=%d mutations=%d", posts, mutations)
			}
			before, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			frozen := before.Operations[paused.Run.Pending.OperationID]
			if frozen.State != agent.Prepared || frozen.Approval != nil || string(frozen.Arguments) != `{"status":"approved"}` || frozen.Digest == "" || frozen.IdempotencyKey == "" {
				t.Fatalf("operation was not normalized and frozen before approval: %+v", frozen)
			}
			// Invalid host identities and stale checkpoints must not consume the request.
			for _, wrongScope := range []agent.Scope{{Namespace: "tenant-other", Subject: testScope.Subject}, {Namespace: testScope.Namespace, Subject: "mallory"}} {
				sig := approvalSignal(paused, "wrong-scope")
				sig.Scope = wrongScope
				if _, err := first.Signal(ctx, paused.Run.ID, sig); !errors.Is(err, agent.ErrNotFound) {
					t.Fatalf("cross-scope signal should be hidden/rejected, got %v", err)
				}
			}
			stale := approvalSignal(paused, "stale")
			stale.Checkpoint--
			if _, err := first.Signal(ctx, paused.Run.ID, stale); !errors.Is(err, agent.ErrConflict) {
				t.Fatalf("stale checkpoint accepted: %v", err)
			}
			if err := first.Close(ctx); err != nil {
				t.Fatal(err)
			}
			// Open a new Store and Engine, then re-register the same host capabilities.
			reopened, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Store = reopened
			second := mustEngine(t, cfg, def)
			persisted, err := second.Inspect(ctx, paused.Run.ID, testScope)
			if err != nil || persisted.Checkpoint != paused.Run.Checkpoint || persisted.Pending == nil || persisted.Pending.ID != paused.Run.Pending.ID {
				t.Fatalf("approval checkpoint did not survive restart: run=%+v err=%v", persisted, err)
			}
			signal := approvalSignal(paused, "operator-approval-1")
			resumed, err := second.Signal(ctx, paused.Run.ID, signal)
			if err != nil {
				t.Fatal(err)
			}
			completed, err := resumed.AwaitBoundary(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if completed.Run.ID != paused.Run.ID || completed.SegmentID == paused.SegmentID || completed.Run.State != agent.Completed || completed.Run.Result.Verification != "verified" {
				t.Fatalf("expected verified same-run/new-segment completion: %+v", completed.Run)
			}
			actual, posts, mutations, lookups, keys := business.counts()
			if actual != (statusRecord{Status: "approved", Revision: 2}) || posts != 1 || mutations != 1 || len(keys) != 1 || keys[0] != frozen.IdempotencyKey {
				t.Fatalf("remote exactly-one-dispatch fixture failed: state=%+v posts=%d mutations=%d keys=%v", actual, posts, mutations, keys)
			}
			if lostAck && lookups != 1 {
				t.Fatalf("lost acknowledgement must reconcile by Lookup, got %d lookups", lookups)
			}
			if verifications.Load() != 5 {
				t.Fatalf("expected one read verification plus request/result rounds for write and final; got %d", verifications.Load())
			}
			if business.reads.Load() != 3 || completed.Run.Counters.ToolOperations != 4 || completed.Run.Counters.ModelRequests != 3 || len(completed.Run.Operations) != 4 {
				t.Fatalf("expected one main GET, two fresh verification GETs and one write through the shared gateway; reads=%d counters=%+v operations=%d", business.reads.Load(), completed.Run.Counters, len(completed.Run.Operations))
			}
			after, err := reopened.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var checkCalls []string
			for _, id := range completed.Run.Operations {
				op := after.Operations[id]
				if op.Purpose == "verification" {
					if op.Tool != (agent.ToolRef{Name: "read_status", Version: "1"}) || op.Effect != agent.ReadOnly || op.State != agent.Succeeded || op.Authorization.Decision != agent.Allow || len(op.Attempts) != 1 {
						t.Fatalf("verification check bypassed authorization or the operation journal: %+v", op)
					}
					checkCalls = append(checkCalls, op.CallID)
				}
			}
			sort.Strings(checkCalls)
			if !reflect.DeepEqual(checkCalls, []string{"verify-final", "verify-write-" + string(frozen.ID)}) {
				t.Fatalf("write and final must have distinct fresh verification operations: %v", checkCalls)
			}
			settled := after.Operations[frozen.ID]
			if settled.State != agent.Succeeded || settled.Digest != frozen.Digest || !bytes.Equal(settled.Arguments, frozen.Arguments) || settled.Approval == nil || settled.Approval.OperationID != frozen.ID || len(settled.Attempts) != 1 {
				t.Fatalf("frozen operation identity changed or repeated: %+v", settled)
			}
			// Re-delivery refers to the already-created execution segment.
			duplicate, err := second.Signal(ctx, paused.Run.ID, signal)
			if err != nil || duplicate.SegmentID() != resumed.SegmentID() {
				t.Fatalf("approval signal was not idempotent: %v", err)
			}
			if _, err := duplicate.AwaitBoundary(ctx); err != nil {
				t.Fatal(err)
			}
			_, posts, _, _, _ = business.counts()
			if posts != 1 {
				t.Fatalf("duplicate signal dispatched a second mutation: %d", posts)
			}
		})
	}
}

func TestApprovalDoesNotBypassCurrentDeny(t *testing.T) {
	ctx := testContext(t)
	business, server := newBusinessService(t)
	var denied atomic.Bool
	var verifications atomic.Int64
	policy := agent.AuthorizerFunc(func(_ context.Context, req agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		decision := agent.Allow
		if req.Effect != agent.ReadOnly {
			decision = agent.RequireApproval
			if denied.Load() {
				decision = agent.Deny
			}
		}
		return agent.AuthorizationDecision{Decision: decision, Basis: "current host policy"}, nil
	})
	def := workflowDefinition()
	e := mustEngine(t, agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"deterministic": agent.ModelFunc(workflowModel)},
		Tools:      []agent.Tool{&statusTool{client: server.Client(), baseURL: server.URL}, &statusTool{client: server.Client(), baseURL: server.URL, write: true}},
		Authorizer: policy, Verifier: businessVerifier(&verifications)}, def)
	paused, err := mustSession(t, ctx, e, def).Run(ctx, agent.Input{Goal: "Approve the pending remote record."})
	if err != nil || paused.Run.Pending == nil || paused.Run.Reason != agent.ReasonApproval {
		t.Fatalf("expected approval request: %+v %v", paused.Run, err)
	}
	denied.Store(true) // Permissions can change while the human is considering approval.
	h, err := e.Signal(ctx, paused.Run.ID, approvalSignal(paused, "approved-after-policy-change"))
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if boundary.Run.State != agent.Failed || boundary.Run.Reason != agent.ReasonDenied {
		t.Fatalf("approval bypassed current deny: %+v", boundary.Run)
	}
	actual, posts, mutations, _, _ := business.counts()
	if posts != 0 || mutations != 0 || actual.Status != "pending" {
		t.Fatalf("denied operation reached business service: %+v posts=%d mutations=%d", actual, posts, mutations)
	}
}

type searchDocument struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt"`
}

type searchAnswer struct {
	Claim   string   `json:"claim"`
	Sources []string `json:"sources"`
}

func TestSearchEvidenceTaskUsesSharedKernel(t *testing.T) {
	documents := []searchDocument{{ID: "rfc-approval", Title: "Approval contract", Excerpt: "Approval binds the final argument digest and operation identity."}, {ID: "rfc-recovery", Title: "Recovery contract", Excerpt: "Unknown writes require status lookup or explicit reconciliation; no exactly-once promise."}}
	var searches atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/search" || r.URL.Query().Get("q") != "approval recovery" {
			http.Error(w, "unexpected search", http.StatusBadRequest)
			return
		}
		searches.Add(1)
		_ = json.NewEncoder(w).Encode(documents)
	}))
	defer server.Close()
	for _, fabricated := range []bool{false, true} {
		t.Run(fmt.Sprintf("fabricated_source=%t", fabricated), func(t *testing.T) {
			ctx := testContext(t)
			tool := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "search", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1}},"required":["query"],"additionalProperties":false}`)},
				Func: func(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
					var args struct {
						Query string `json:"query"`
					}
					if err := json.Unmarshal(x.Arguments, &args); err != nil {
						return agent.ToolResult{}, err
					}
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/search?q="+url.QueryEscape(args.Query), nil)
					if err != nil {
						return agent.ToolResult{}, err
					}
					resp, err := server.Client().Do(req)
					if err != nil {
						return agent.ToolResult{}, err
					}
					defer resp.Body.Close()
					data, err := io.ReadAll(resp.Body)
					if resp.StatusCode != http.StatusOK {
						return agent.ToolResult{}, fmt.Errorf("search HTTP %d", resp.StatusCode)
					}
					return agent.ToolResult{JSON: data}, err
				}}
			model := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
				for _, message := range req.Messages {
					if message.Role != "tool" {
						continue
					}
					var found []searchDocument
					if err := json.Unmarshal(message.JSON, &found); err != nil {
						return agent.ModelResponse{}, err
					}
					answer := searchAnswer{Claim: found[0].Excerpt + " " + found[1].Excerpt, Sources: []string{found[0].ID, found[1].ID}}
					if fabricated {
						answer.Sources = append(answer.Sources, "invented-source")
					}
					data, _ := json.Marshal(answer)
					return agent.ModelResponse{Complete: true, Text: answer.Claim, JSON: data}, nil
				}
				return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "evidence", Name: "search", Arguments: json.RawMessage(`{"query":"approval recovery"}`)}}}, nil
			})
			verifier := agent.VerifierFunc(func(_ context.Context, e agent.EvidenceBundle) (agent.Verdict, error) {
				var answer searchAnswer
				if err := json.Unmarshal(e.FinalJSON, &answer); err != nil {
					return agent.Verdict{}, err
				}
				expected := searchAnswer{Claim: documents[0].Excerpt + " " + documents[1].Excerpt, Sources: []string{documents[0].ID, documents[1].ID}}
				if !reflect.DeepEqual(answer, expected) {
					return agent.Verdict{Kind: agent.Unachievable, Reason: "a claim or source is not supported by fixture evidence"}, nil
				}
				return agent.Verdict{Kind: agent.Pass, Reason: "every claim and citation matches retrieved evidence", Evidence: answer.Sources}, nil
			})
			def := agent.AgentDefinition{ID: "evidence-task", Version: "1", Model: "fixture", Supervision: agent.FinalSupervision, Tools: []agent.ToolRef{{Name: "search", Version: "1"}}, Acceptance: []string{"Use both retrieved sources and no fabricated citations."}}
			e := mustEngine(t, agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"fixture": model}, Tools: []agent.Tool{tool}, Authorizer: allowReadOnly(), Verifier: verifier}, def)
			boundary, err := mustSession(t, ctx, e, def).Run(ctx, agent.Input{Goal: "Explain the approval and recovery contracts using search evidence."})
			if err != nil {
				t.Fatal(err)
			}
			if fabricated {
				if boundary.Run.State != agent.Suspended || boundary.Run.Reason != agent.ReasonUnachievable || boundary.Run.Result.Verification == "verified" {
					t.Fatalf("fabrication passed verification: %+v", boundary.Run)
				}
			} else if boundary.Run.State != agent.Completed || boundary.Run.Result.Verification != "verified" {
				t.Fatalf("evidence task failed: %+v", boundary.Run)
			}
			if boundary.Run.Counters.ToolOperations != 1 || boundary.Run.Counters.ModelRequests != 2 {
				t.Fatalf("task bypassed shared tool/model loop: %+v", boundary.Run.Counters)
			}
		})
	}
	if searches.Load() != 2 {
		t.Fatalf("expected one actual HTTP search per run, got %d", searches.Load())
	}
}

func allowReadOnly() agent.Authorizer {
	return agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		if r.Effect != agent.ReadOnly {
			return agent.AuthorizationDecision{Decision: agent.Deny}, nil
		}
		return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "read-only fixture capability"}, nil
	})
}

type dataRow struct {
	Category string `json:"category"`
	Cents    int64  `json:"cents"`
}

type categoryTotal struct {
	Category string `json:"category"`
	Cents    int64  `json:"cents"`
}

type dataSummary struct {
	Rows   int             `json:"rows"`
	Total  int64           `json:"total_cents"`
	Groups []categoryTotal `json:"groups"`
}

func summarize(rows []dataRow) dataSummary {
	result := dataSummary{Rows: len(rows)}
	groups := map[string]int64{}
	for _, row := range rows {
		result.Total += row.Cents
		groups[row.Category] += row.Cents
	}
	for category, cents := range groups {
		result.Groups = append(result.Groups, categoryTotal{Category: category, Cents: cents})
	}
	sort.Slice(result.Groups, func(i, j int) bool { return result.Groups[i].Category < result.Groups[j].Category })
	return result
}

func TestStructuredDataTaskUsesSharedKernel(t *testing.T) {
	ctx := testContext(t)
	rows := []dataRow{{"books", 1299}, {"tools", 4999}, {"books", -299}, {"tools", 1}}
	input, _ := json.Marshal(struct {
		Rows []dataRow `json:"rows"`
	}{Rows: rows})
	var executions atomic.Int64
	tool := agent.ToolFunc{Spec: agent.ToolDefinition{Name: "aggregate", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","properties":{"rows":{"type":"array","items":{"type":"object","properties":{"category":{"type":"string","minLength":1},"cents":{"type":"integer"}},"required":["category","cents"],"additionalProperties":false}}},"required":["rows"],"additionalProperties":false}`)},
		Func: func(_ context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
			executions.Add(1)
			var args struct {
				Rows []dataRow `json:"rows"`
			}
			if err := json.Unmarshal(x.Arguments, &args); err != nil {
				return agent.ToolResult{}, err
			}
			data, err := json.Marshal(summarize(args.Rows))
			return agent.ToolResult{JSON: data}, err
		}}
	model := agent.ModelFunc(func(_ context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		var data json.RawMessage
		for _, message := range req.Messages {
			if message.Role == "tool" {
				return agent.ModelResponse{Complete: true, Text: "Aggregated signed integer cents by category.", JSON: message.JSON}, nil
			}
			if message.Role == "user" && len(message.JSON) > 0 {
				data = message.JSON
			}
		}
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "aggregate-input", Name: "aggregate", Arguments: data}}}, nil
	})
	// Independent checks deliberately do not call summarize, the implementation
	// under test: validate cardinality, signed totals and every category directly.
	verifier := agent.VerifierFunc(func(_ context.Context, evidence agent.EvidenceBundle) (agent.Verdict, error) {
		data := evidence.FinalJSON
		if evidence.Operation != nil {
			data = evidence.Operation.Result.JSON
		}
		var result dataSummary
		if err := json.Unmarshal(data, &result); err != nil {
			return agent.Verdict{}, err
		}
		if result.Rows != 4 || result.Total != 6000 || !reflect.DeepEqual(result.Groups, []categoryTotal{{"books", 1000}, {"tools", 5000}}) {
			return agent.Verdict{Kind: agent.Unachievable, Reason: "integer totals, categories or row cardinality are wrong"}, nil
		}
		return agent.Verdict{Kind: agent.Pass, Reason: "independently checked row count, refund and category totals"}, nil
	})
	def := agent.AgentDefinition{ID: "structured-data-task", Version: "1", Model: "fixture", Supervision: agent.StrictSupervision, Tools: []agent.ToolRef{{Name: "aggregate", Version: "1"}}, Acceptance: []string{"Preserve signed integer cents, include every row and sort categories."}}
	e := mustEngine(t, agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"fixture": model}, Tools: []agent.Tool{tool}, Authorizer: allowReadOnly(), Verifier: verifier}, def)
	boundary, err := mustSession(t, ctx, e, def).Run(ctx, agent.Input{Goal: "Group the supplied transaction rows by category and calculate exact totals.", Data: input})
	if err != nil {
		t.Fatal(err)
	}
	if boundary.Run.State != agent.Completed || boundary.Run.Result.Verification != "verified" || len(boundary.Run.Verdicts) != 2 || executions.Load() != 1 {
		t.Fatalf("structured task did not traverse the shared kernel: %+v executions=%d", boundary.Run, executions.Load())
	}
}
