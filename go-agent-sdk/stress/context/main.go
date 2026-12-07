// Command context is an offline end-to-end context/compaction stress harness.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/artifact"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

type options struct {
	Store         string        `json:"store"`
	Mode          string        `json:"mode"`
	Turns         int           `json:"turns"`
	Payload       int           `json:"payload_bytes"`
	Window        int64         `json:"window"`
	SummaryWindow int64         `json:"summary_window"`
	Duration      time.Duration `json:"duration_ns"`
	Timeout       time.Duration `json:"timeout_ns"`
	Delay         time.Duration `json:"step_delay_ns"`
	Out           string        `json:"out"`
	CPU           string        `json:"cpuprofile"`
	CompactLimit  int           `json:"compact_limit"`
	Keep          int           `json:"keep_recent"`
	Siblings      int           `json:"siblings"`
	Requests      int           `json:"request_budget"`
	Tools         int           `json:"tool_budget"`
	Tokens        int64         `json:"token_budget"`
	History       int           `json:"history_limit_bytes"`
	TreeHistory   int           `json:"tree_history_limit_bytes"`
	RequestBytes  int           `json:"request_limit_bytes"`
	StateBytes    int           `json:"state_limit_bytes"`
	ArtifactBytes int           `json:"artifact_read_limit_bytes"`
}

func parseOptions() options {
	var o options
	flag.StringVar(&o.Store, "store", "memory", "memory|sqlite")
	flag.StringVar(&o.Mode, "mode", "semantic", "semantic (no artifact adapter)|micro (artifact first, semantic fallback)|disabled")
	flag.IntVar(&o.Turns, "turns", 40, "minimum complete child tool exchanges")
	flag.IntVar(&o.Payload, "payload-bytes", 6144, "exact Text bytes per tool result (JSON metadata is additional)")
	flag.Int64Var(&o.Window, "window", 14000, "trusted child main context window, heuristic tokens")
	flag.Int64Var(&o.SummaryWindow, "summary-window", 262144, "trusted compact model window")
	flag.DurationVar(&o.Duration, "duration", 30*time.Second, "minimum duration inside the ONE child Run; continue tools until both minima hold")
	flag.DurationVar(&o.Timeout, "timeout", 2*time.Minute, "hard host deadline and explicit run duration budget")
	flag.DurationVar(&o.Delay, "step-delay", 20*time.Millisecond, "optional pacing before each child tool decision")
	flag.StringVar(&o.Out, "out", "stress/context/results/result.json", "exclusive-create JSON report; never overwrites a prior report or ledger")
	flag.StringVar(&o.CPU, "cpuprofile", "", "optional exclusive-create Go CPU profile")
	flag.IntVar(&o.CompactLimit, "compact-limit", 10000, "child Context.MaxRequestsPerRun; 8 reproduces the SDK default safety stop")
	flag.IntVar(&o.Keep, "keep-recent", 2, "complete settled exchanges protected in child")
	flag.IntVar(&o.Siblings, "siblings", 2, "tools per indivisible exchange (1..8)")
	flag.IntVar(&o.Requests, "request-budget", 20000, "explicit shared root AND child model request limit, includes compact")
	flag.IntVar(&o.Tools, "tool-budget", 20000, "explicit root AND child external tool budget")
	flag.Int64Var(&o.Tokens, "token-budget", 1000000000, "explicit synthetic shared root AND child token budget")
	flag.IntVar(&o.History, "history-limit-bytes", 16<<20, "per-run canonical history upper bound, <=256MiB")
	flag.IntVar(&o.TreeHistory, "tree-history-limit-bytes", 32<<20, "tree canonical history upper bound, <=256MiB")
	flag.IntVar(&o.RequestBytes, "request-limit-bytes", 8<<20, "request bytes upper bound, <=256MiB")
	flag.IntVar(&o.StateBytes, "state-limit-bytes", 128<<20, "serialized state upper bound, <=256MiB")
	flag.IntVar(&o.ArtifactBytes, "artifact-read-limit-bytes", 8<<20, "artifact read upper bound, <=256MiB")
	flag.Parse()
	return o
}
func (o options) validate() error {
	if o.Store != "memory" && o.Store != "sqlite" {
		return errors.New("-store must be memory|sqlite")
	}
	if o.Mode != "semantic" && o.Mode != "micro" && o.Mode != "disabled" {
		return errors.New("-mode must be semantic|micro|disabled")
	}
	if o.Turns < 1 || o.Payload < 128 || o.Payload > 8<<20 || o.Window < 2048 || o.Window > int64(256<<20) || o.SummaryWindow < 2048 || o.SummaryWindow > int64(256<<20) || o.Duration < 0 || o.Timeout <= 0 || o.Duration >= o.Timeout || o.Delay < 0 || o.CompactLimit < 1 || o.Keep < 1 || o.Siblings < 1 || o.Siblings > 8 || o.Requests < 8 || o.Tools < o.Siblings || o.Tokens < 1 {
		return errors.New("invalid bounds: require turns>=1, 128<=payload<=8MiB, 2048<=windows<=256Mi tokens, 0<=duration<timeout, compact-limit/keep>=1, siblings=1..8, explicit positive budgets")
	}
	for _, n := range []int{o.History, o.TreeHistory, o.RequestBytes, o.StateBytes, o.ArtifactBytes} {
		if n <= 0 || n > 256<<20 {
			return errors.New("each RuntimeLimits byte bound must be in (0,256MiB]")
		}
	}
	return nil
}
func raw(v any) json.RawMessage {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}
func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func toolCall(id, name string, args any) agent.ToolCall {
	return agent.ToolCall{ID: id, Name: name, Arguments: raw(args)}
}

type payloadKey struct {
	Turn    int `json:"turn"`
	Sibling int `json:"sibling"`
}
type payloadReceipt struct {
	payloadKey
	Operation agent.OperationID `json:"operation_id"`
	TextBytes int               `json:"text_bytes"`
	JSONBytes int               `json:"json_bytes"`
	SHA256    string            `json:"sha256"`
	Ledger    string            `json:"ledger"`
}

func payload(k payloadKey, n int) agent.ToolResult {
	prefix := fmt.Sprintf("offline_payload turn=%010d sibling=%02d\n", k.Turn, k.Sibling)
	return agent.ToolResult{Text: prefix + strings.Repeat("x", n-len(prefix)), JSON: raw(k)}
}
func bodyBytes(r agent.ToolResult) []byte {
	return raw(struct {
		Text string          `json:"text"`
		JSON json.RawMessage `json:"json,omitempty"`
	}{r.Text, r.JSON})
}

type fixture struct {
	o          options
	directory  string
	stats      *telemetry
	mu         sync.Mutex
	childStart time.Time
	receipts   []payloadReceipt
	ids        map[agent.RequestID]bool
}

func (f *fixture) budget() agent.Budget {
	return agent.Budget{ModelRequests: f.o.Requests, ToolOperations: f.o.Tools, Tokens: f.o.Tokens, ActiveDuration: f.o.Timeout, RequestTimeout: 30 * time.Second, ToolTimeout: 30 * time.Second}
}
func (f *fixture) tool() agent.Tool {
	return agent.ToolFunc{Spec: agent.ToolDefinition{Name: "payload", Version: "1", Effect: agent.ReadOnly, Description: "Offline deterministic evidence fixture with an append-only host execution ledger.", Schema: json.RawMessage(`{"type":"object","properties":{"turn":{"type":"integer","minimum":1},"sibling":{"type":"integer","minimum":1,"maximum":8}},"required":["turn","sibling"],"additionalProperties":false}`)}, Func: func(ctx context.Context, x agent.ToolExecution) (agent.ToolResult, error) {
		start := time.Now()
		defer func() { f.stats.timing("tool_fixture_ms", time.Since(start)) }()
		var k payloadKey
		if e := json.Unmarshal(x.Arguments, &k); e != nil {
			return agent.ToolResult{}, e
		}
		if k.Turn < 1 || k.Sibling < 1 || k.Sibling > f.o.Siblings {
			return agent.ToolResult{}, errors.New("payload key outside configured bounds")
		}
		result := payload(k, f.o.Payload)
		receipt := payloadReceipt{payloadKey: k, Operation: x.OperationID, TextBytes: len(result.Text), JSONBytes: len(result.JSON), SHA256: hash(bodyBytes(result)), Ledger: fmt.Sprintf("turn-%010d-sibling-%02d.json", k.Turn, k.Sibling)}
		path := filepath.Join(f.directory, "ledger", receipt.Ledger)
		file, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return agent.ToolResult{}, fmt.Errorf("REPLAY/exclusive ledger %s: %w", path, e)
		}
		_, e = file.Write(append(raw(receipt), '\n'))
		e = errors.Join(e, file.Sync(), file.Close())
		if e != nil {
			return agent.ToolResult{Unknown: true}, e
		}
		d, e := os.Open(filepath.Dir(path))
		if e != nil {
			return agent.ToolResult{Unknown: true}, e
		}
		e = errors.Join(d.Sync(), d.Close())
		if e != nil {
			return agent.ToolResult{Unknown: true}, e
		}
		f.mu.Lock()
		f.receipts = append(f.receipts, receipt)
		f.mu.Unlock()
		return result, ctx.Err()
	}}
}
func progress(messages []agent.Message) (int, error) {
	max := 0
	for _, m := range messages {
		if m.Role == "tool" && len(m.JSON) > 0 {
			var k payloadKey
			if e := json.Unmarshal(m.JSON, &k); e != nil {
				return 0, e
			}
			if k.Turn > max {
				max = k.Turn
			}
		}
		if m.Origin == "context_summary" {
			_, b, ok := strings.Cut(m.Text, "\n")
			if !ok {
				return 0, errors.New("summary envelope missing JSON")
			}
			var s agent.ContextSummary
			if e := json.Unmarshal([]byte(b), &s); e != nil {
				return 0, e
			}
			for _, p := range s.Progress {
				if strings.HasPrefix(p, "max_turn:") {
					v, e := strconv.Atoi(strings.TrimPrefix(p, "max_turn:"))
					if e != nil {
						return 0, e
					}
					if v > max {
						max = v
					}
				}
			}
		}
	}
	return max, nil
}
func (f *fixture) child(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	f.mu.Lock()
	if f.childStart.IsZero() {
		f.childStart = time.Now()
	}
	started := f.childStart
	f.mu.Unlock()
	brief := false
	for _, m := range req.Messages {
		if m.Origin == "delegation_brief" && m.Pinned {
			brief = true
		}
		if m.Role == "user" && m.Origin != "delegation_brief" && m.Origin != "context_summary" && m.Origin != "context_recovery" {
			return agent.ModelResponse{}, errors.New("child acquired a real user turn; autonomous fallback disabled")
		}
	}
	if !brief {
		return agent.ModelResponse{}, errors.New("pinned default delegation_brief missing")
	}
	n, e := progress(req.Messages)
	if e != nil {
		return agent.ModelResponse{}, e
	}
	if n >= f.o.Turns && time.Since(started) >= f.o.Duration {
		return agent.ModelResponse{Complete: true, Text: "offline child finished", JSON: raw(map[string]any{"turns": n, "elapsed_ns": time.Since(started).Nanoseconds()})}, nil
	}
	if f.o.Delay > 0 {
		timer := time.NewTimer(f.o.Delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		case <-timer.C:
		}
	}
	calls := make([]agent.ToolCall, 0, f.o.Siblings)
	for s := 1; s <= f.o.Siblings; s++ {
		k := payloadKey{n + 1, s}
		calls = append(calls, toolCall(fmt.Sprintf("payload-%010d-%02d", k.Turn, k.Sibling), "payload", k))
	}
	return agent.ModelResponse{Complete: true, Calls: calls}, nil
}
func (f *fixture) root(_ context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	var child agent.RunID
	for _, m := range req.Messages {
		if m.Role != "tool" || len(m.JSON) == 0 {
			continue
		}
		var w agent.WaitResult
		if e := json.Unmarshal(m.JSON, &w); e != nil {
			return agent.ModelResponse{}, e
		}
		if len(w.Results) > 0 {
			if w.TimedOut || len(w.Results) != 1 || w.Results[0].State != agent.Completed {
				return agent.ModelResponse{}, fmt.Errorf("child wait failed: %s", m.JSON)
			}
			return agent.ModelResponse{Complete: true, Text: "parent joined the completed child", JSON: raw(map[string]any{"joined": w.Results[0].RunID})}, nil
		}
		var r agent.ChildReceipt
		if e := json.Unmarshal(m.JSON, &r); e != nil {
			return agent.ModelResponse{}, e
		}
		if r.ChildRunID != "" {
			child = r.ChildRunID
		}
	}
	if child == "" {
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{toolCall("spawn-child", "spawn_agent", agent.SpawnSpec{CommandID: "one-child", Role: agent.AgentRef{ID: "child", Version: "1"}, Task: "Continuously collect deterministic payload tool exchanges; finish only after the host fixture's turn and duration minima.", SeedMode: agent.SeedIsolated, Budget: f.budget()})}}, nil
	}
	return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{toolCall("join-child", "wait_agents", agent.WaitSpec{Targets: []agent.RunID{child}, Mode: agent.WaitAll})}}, nil
}
func (f *fixture) summary(_ context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	if req.Purpose != "compact" || len(req.Tools) != 0 || len(req.Messages) != 1 || req.Messages[0].Origin != "compaction_input" {
		return agent.ModelResponse{}, errors.New("not a default tool-free compact dispatcher request")
	}
	var source struct {
		Kind     string            `json:"kind"`
		Digest   string            `json:"source_digest"`
		Revision uint64            `json:"view_revision"`
		IDs      []agent.MessageID `json:"source_message_ids"`
		Messages []agent.Message   `json:"messages"`
	}
	if e := json.Unmarshal([]byte(req.Messages[0].Text), &source); e != nil {
		return agent.ModelResponse{}, e
	}
	if source.Kind != "untrusted_compaction_source" || source.Digest == "" {
		return agent.ModelResponse{}, errors.New("missing structured immutable source")
	}
	n, e := progress(source.Messages)
	if e != nil {
		return agent.ModelResponse{}, e
	}
	allowed := map[agent.MessageID]bool{}
	for _, id := range source.IDs {
		allowed[id] = true
	}
	var refs []agent.ContextReference
	for i := len(source.Messages) - 1; i >= 0; i-- {
		m := source.Messages[i]
		if m.Role != "tool" || m.ID == "" || !allowed[m.ID] || m.OperationID == "" {
			continue
		}
		r := agent.ContextReference{MessageID: m.ID, OperationID: m.OperationID}
		if len(m.Artifacts) > 0 {
			r.ArtifactID = m.Artifacts[0].ID
		}
		refs = append(refs, r)
		break
	}
	if len(refs) == 0 {
		return agent.ModelResponse{}, errors.New("cannot extract a real selected source tool message/operation reference")
	}
	s := agent.ContextSummary{SchemaVersion: 1, Summary: "Deterministic fixture only; source digest " + source.Digest, Progress: []string{fmt.Sprintf("max_turn:%d", n)}, References: refs}
	return agent.ModelResponse{Complete: true, JSON: raw(s)}, nil
}
func (f *fixture) model(name string, fn func(context.Context, agent.ModelRequest) (agent.ModelResponse, error)) agent.Model {
	return agent.ModelFunc(func(ctx context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (response agent.ModelResponse, err error) {
		start := time.Now()
		n, e := (agent.ByteTokenEstimator{}).Estimate(req)
		if e != nil {
			return response, e
		}
		f.mu.Lock()
		duplicate := f.ids[req.ID]
		f.ids[req.ID] = true
		f.mu.Unlock()
		if duplicate {
			return response, fmt.Errorf("duplicate model dispatch %s", req.ID)
		}
		f.stats.enter(req, n)
		defer func() { f.stats.exit(req, time.Since(start), response, err) }()
		response, err = fn(ctx, req)
		if err != nil {
			return response, err
		}
		output := int64((len(raw(response)) + 2) / 3)
		if output > int64(req.MaxOutputTokens) {
			return agent.ModelResponse{}, fmt.Errorf("%s fixture output estimate %d > bound %d", name, output, req.MaxOutputTokens)
		}
		response.Usage = agent.Usage{InputTokens: n, OutputTokens: output}
		return response, nil
	})
}
func definitions(o options) (agent.AgentDefinition, agent.AgentDefinition) {
	p := agent.DefaultContextPolicy()
	p.Enabled = o.Mode != "disabled"
	p.CompressorModel = "summary"
	p.KeepRecentTurns = o.Keep
	p.TriggerPercent = 70
	p.TargetPercent = 45
	p.HeadroomTokens = 128
	p.MaxSummaryTokens = 512
	p.MaxRequestsPerRun = o.CompactLimit
	if p.MaxRequestsPerCycle > o.CompactLimit {
		p.MaxRequestsPerCycle = o.CompactLimit
	}
	p.MicrocompactThresholdBytes = 1024
	p.MicrocompactPreviewBytes = 64
	tools := []agent.ToolRef{{Name: "payload", Version: "1"}}
	child := agent.AgentDefinition{ID: "child", Version: "1", Model: "child", Instructions: "Execute the offline evidence loop.", Tools: tools, AgentDefinitionV02: agent.AgentDefinitionV02{Context: p}}
	root := agent.AgentDefinition{ID: "root", Version: "1", Model: "root", Instructions: "Spawn exactly one isolated child, wait_all and join its observed completion.", Tools: tools, AgentDefinitionV02: agent.AgentDefinitionV02{Delegation: agent.DelegationPolicy{Enabled: true, AllowedRoles: []agent.AgentRef{{ID: "child", Version: "1"}}, MaxConcurrent: 1, MaxTotalSpawns: 1, MaxDepth: 1, MaxControlOps: 8}}}
	return root, child
}
func execute(o options, report *result) error {
	if e := o.validate(); e != nil {
		return e
	}
	if e := os.MkdirAll(filepath.Dir(o.Out), 0700); e != nil {
		return e
	}
	dir, e := os.MkdirTemp(filepath.Dir(o.Out), "context-data-")
	if e != nil {
		return e
	}
	report.Directory = dir
	if e = os.Mkdir(filepath.Join(dir, "ledger"), 0700); e != nil {
		return e
	}
	var store agent.Store
	dbpath := filepath.Join(dir, "runtime.sqlite")
	if o.Store == "sqlite" {
		store, e = sqlite.Open(dbpath)
	} else {
		store = agent.NewMemoryStore()
	}
	if e != nil {
		return e
	}
	defer store.Close()
	stats := newTelemetry()
	report.stats = stats
	watched := &observedStore{Store: store, t: stats, done: make(chan string, 1)}
	f := &fixture{o: o, directory: dir, stats: stats, ids: map[agent.RequestID]bool{}}
	var artifacts agent.ArtifactStore
	if o.Mode == "micro" {
		artifacts, e = artifact.Open(filepath.Join(dir, "artifacts"))
		if e != nil {
			return e
		}
	}
	cap := func(w int64, out int) agent.ModelCapabilities {
		return agent.ModelCapabilities{ContextWindowTokens: w, MaxOutputTokens: out, ProtocolFingerprint: "offline-json-v1", ProviderIdentity: "offline-fixture-no-llm"}
	}
	caps := map[string]agent.ModelCapabilities{"root": cap(32768, 2048), "child": cap(o.Window, 512), "summary": cap(o.SummaryWindow, 512)}
	limits := agent.RuntimeLimits{MaxHistoryBytes: o.History, MaxTreeHistoryBytes: o.TreeHistory, MaxRequestBytes: o.RequestBytes, MaxStateBytes: o.StateBytes, MaxArtifactReadBytes: o.ArtifactBytes}
	report.Limits = limits
	// Keep the complete canonical tool body. Only DefaultContextManager may
	// create lossy model-input projections; limitResult must not archive it first.
	engine, e := agent.NewEngine(agent.EngineConfig{Store: watched, Artifacts: artifacts, MaxInlineBytes: o.Payload + 2048, Models: map[string]agent.Model{"root": f.model("root", f.root), "child": f.model("child", f.child), "summary": f.model("summary", f.summary)}, Tools: []agent.Tool{f.tool()}, Authorizer: agent.AuthorizerFunc(func(_ context.Context, r agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		d := agent.Allow
		if r.Scope != (agent.Scope{Namespace: "context-stress", Subject: "offline-host"}) {
			d = agent.Deny
		}
		return agent.AuthorizationDecision{Decision: d, PolicyRevision: "offline-1"}, nil
	}), EngineConfigV02: agent.EngineConfigV02{ContextManager: agent.DefaultContextManager{}, Compressor: agent.DefaultCompressor{}, TokenEstimator: agent.ByteTokenEstimator{}, ModelCapabilities: caps, Limits: limits}})
	if e != nil {
		return e
	}
	closed := false
	defer func() {
		if !closed {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = engine.Close(c)
		}
	}()
	root, child := definitions(o)
	for _, d := range []agent.AgentDefinition{root, child} {
		if e = engine.Register(d); e != nil {
			return e
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Timeout)
	defer cancel()
	stopSamples := make(chan struct{})
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		stats.resource()
		for {
			select {
			case <-stopSamples:
				stats.resource()
				return
			case <-ticker.C:
				stats.resource()
			}
		}
	}()
	defer func() { close(stopSamples); <-sampleDone }()
	scope := agent.Scope{Namespace: "context-stress", Subject: "offline-host"}
	session, e := engine.OpenSession(ctx, agent.SessionSpec{ID: "one-session", Scope: scope, AgentID: root.ID, AgentVersion: root.Version})
	if e != nil {
		return e
	}
	handle, e := session.Start(ctx, agent.Input{ID: "one-continuous-root", Goal: "Run one autonomous child continuously and join it.", Budget: f.budget()})
	if e != nil {
		return e
	}
	report.RootID = handle.RunID()
	progressTicker := time.NewTicker(10 * time.Second)
	defer progressTicker.Stop()
	var runErr error
loop:
	for {
		select {
		case reason := <-watched.done:
			report.ObservedStop = reason
			if reason != "completed" {
				runErr = errors.New(reason)
			}
			break loop
		case <-ctx.Done():
			report.ObservedStop = "host_timeout"
			runErr = fmt.Errorf("host timeout: %w", ctx.Err())
			break loop
		case <-progressTicker.C:
			stats.printProgress()
		}
	}
	// One final detached state read for exhaustive verification; no AwaitBoundary polling.
	loadStart := time.Now()
	st, loadErr := store.Load(context.Background())
	stats.timing("final_state_load_ms", time.Since(loadStart))
	if loadErr != nil {
		return errors.Join(runErr, loadErr)
	}
	stats.growth(st, true)
	f.mu.Lock()
	report.Payloads = append([]payloadReceipt(nil), f.receipts...)
	started := f.childStart
	f.mu.Unlock()
	if !started.IsZero() {
		report.ChildElapsedMS = time.Since(started).Seconds() * 1000
	}
	report.StateSHA256 = hash(raw(st))
	report.Final = summarizeState(st)
	report.Compactions = compactionMetrics(st)
	for _, r := range st.Runs {
		report.RunOutcomes = append(report.RunOutcomes, runOutcome{ID: r.ID, Role: r.Definition.ID, State: r.State, Reason: r.Reason, Pending: r.Pending, Result: r.Result, Counters: r.Counters, QueuedTools: len(r.Queue), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt})
	}
	verifyStart := time.Now()
	verificationErrors := verify(st, report.RootID, f, artifacts, caps, report)
	stats.timing("verification_ms", time.Since(verifyStart))
	for _, err := range verificationErrors {
		report.Errors = append(report.Errors, err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer closeCancel()
	if e = engine.Close(closeCtx); e != nil {
		return errors.Join(runErr, fmt.Errorf("Engine.Close: %w", e))
	}
	closed = true
	if o.Store == "sqlite" {
		reopened, err := sqlite.Open(dbpath)
		if err != nil {
			return errors.Join(runErr, err)
		}
		after, err := reopened.Load(context.Background())
		err = errors.Join(err, reopened.Close())
		if err != nil {
			return errors.Join(runErr, err)
		}
		report.ReopenedSHA256 = hash(raw(after))
		report.SQLiteReopenEqual = report.ReopenedSHA256 == report.StateSHA256
		if !report.SQLiteReopenEqual {
			report.Errors = append(report.Errors, "SQLite state differs after Engine.Close + store close/reopen")
		}
	}
	return runErr
}
func main() {
	o := parseOptions()
	report := result{SchemaVersion: 1, Options: o, Started: time.Now().UTC(), Errors: []string{}, Checks: map[string]bool{}, Notes: []string{"Offline deterministic summary fixture: no real LLM and no claim of semantic summary quality.", "Token usage and admission use SDK ByteTokenEstimator JSON bytes/3, not a provider tokenizer or billing.", "Canonical history, requests, compaction source snapshots and budget ledgers are retained; their expected growth is NOT evidence of a memory leak.", "RuntimeLimits bound serialized objects, not Go heap/RSS; profiles and state growth must be interpreted together.", "Exactly one root Run and one child Run; no restart, state injection, history reset, or ledger deletion.", "Safety stops are failures with diagnostics, not automatic resume/restart; compact-limit=8 exercises the SDK default run limit."}}
	var profile *os.File
	if o.CPU != "" {
		var e error
		if e = os.MkdirAll(filepath.Dir(o.CPU), 0700); e == nil {
			profile, e = os.OpenFile(o.CPU, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		}
		if e == nil {
			e = pprof.StartCPUProfile(profile)
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(2)
		}
	}
	// Reserve the report path before any work, so repeated invocations cannot replace evidence.
	if e := os.MkdirAll(filepath.Dir(o.Out), 0700); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(2)
	}
	output, e := os.OpenFile(o.Out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(2)
	}
	err := execute(o, &report)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	if profile != nil {
		pprof.StopCPUProfile()
		if e = profile.Close(); e != nil {
			report.Errors = append(report.Errors, e.Error())
		}
	}
	report.Finished = time.Now().UTC()
	report.ElapsedMS = report.Finished.Sub(report.Started).Seconds() * 1000
	if report.stats != nil {
		report.stats.finish(&report)
	}
	report.Pass = len(report.Errors) == 0
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	e = encoder.Encode(report)
	e = errors.Join(e, output.Sync(), output.Close())
	fmt.Printf("context-stress pass=%v elapsed=%.1fms turns=%d compact=%d/%d failed=%d report=%s data=%s\n", report.Pass, report.ElapsedMS, report.CompletedTurns, report.Final.Committed, report.Final.Attempts, report.Final.Failed, o.Out, report.Directory)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(2)
	}
	if !report.Pass {
		for _, s := range report.Errors {
			fmt.Fprintln(os.Stderr, s)
		}
		os.Exit(1)
	}
}
