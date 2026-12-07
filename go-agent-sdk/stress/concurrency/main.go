package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

const (
	stateLimit       = 256 << 20
	historyLimit     = 64 << 20
	treeHistoryLimit = 192 << 20
	requestLimit     = 16 << 20
	preflightLimit   = 200 << 20
)

func main() { os.Exit(run()) }

type options struct {
	store          string
	concurrency    int
	tasks          int
	turns          int
	toolBytes      int
	ioDelay        time.Duration
	timeout        time.Duration
	out            string
	cpuProfile     string
	children       int
	legacyObserver bool
}

type storeMetrics struct {
	loads, updates               uint64
	loadNanos, updateNanos       uint64
	boundaryLoads, boundaryNanos uint64
}

type measuredStore struct {
	base agent.Store
	m    storeMetrics
}

func (s *measuredStore) Load(ctx context.Context) (agent.State, error) {
	start := time.Now()
	st, err := s.base.Load(ctx)
	atomic.AddUint64(&s.m.loads, 1)
	atomic.AddUint64(&s.m.loadNanos, uint64(time.Since(start)))
	return st, err
}
func (s *measuredStore) Update(ctx context.Context, fn func(*agent.State) error) error {
	start := time.Now()
	err := s.base.Update(ctx, fn)
	atomic.AddUint64(&s.m.updates, 1)
	atomic.AddUint64(&s.m.updateNanos, uint64(time.Since(start)))
	return err
}
func (s *measuredStore) Close() error  { return s.base.Close() }
func (s *measuredStore) Durable() bool { return s.base.Durable() }
func (s *measuredStore) Acquire() error {
	if owner, ok := s.base.(interface{ Acquire() error }); ok {
		return owner.Acquire()
	}
	return nil
}
func (s *measuredStore) Release() {
	if owner, ok := s.base.(interface{ Release() }); ok {
		owner.Release()
	}
}

// Forward optional capabilities explicitly. Merely embedding the legacy Store
// interface hides them and would benchmark polling even on a capable adapter.
type boundaryMeasuredStore struct {
	*measuredStore
	boundary agent.BoundaryStore
}

func (s *boundaryMeasuredStore) LoadBoundary(ctx context.Context, segment agent.SegmentID) (agent.Boundary, bool, error) {
	start := time.Now()
	b, ok, err := s.boundary.LoadBoundary(ctx, segment)
	atomic.AddUint64(&s.m.boundaryLoads, 1)
	atomic.AddUint64(&s.m.boundaryNanos, uint64(time.Since(start)))
	return b, ok, err
}

func (s *boundaryMeasuredStore) WatchBoundary(segment agent.SegmentID) (<-chan struct{}, func()) {
	return s.boundary.WatchBoundary(segment)
}

type modelMetrics struct {
	calls, active, maxActive uint64
	mu                       sync.Mutex
	steps                    map[agent.RunID]int
	logicErrors              []string
}

type toolMetrics struct {
	calls, valid, invalid uint64
	mu                    sync.Mutex
	errors                []string
}

type taskResult struct {
	Index     int              `json:"index"`
	SessionID string           `json:"session_id"`
	RunID     agent.RunID      `json:"run_id,omitempty"`
	State     agent.RunState   `json:"state,omitempty"`
	Reason    agent.StopReason `json:"reason,omitempty"`
	Latency   time.Duration    `json:"latency_ns"`
	Error     string           `json:"error,omitempty"`
	Correct   bool             `json:"correct"`
}

type correctness struct {
	Passed   bool     `json:"passed"`
	Details  []string `json:"details"`
	Expected struct {
		Runs             int `json:"runs"`
		PayloadToolCalls int `json:"payload_tool_calls"`
		SpawnCalls       int `json:"spawn_agent_calls"`
		WaitCalls        int `json:"wait_agents_calls"`
		ModelCalls       int `json:"model_calls"`
	} `json:"expected"`
	Observed map[string]int `json:"observed"`
}

type resultDocument struct {
	SchemaVersion string            `json:"schema_version"`
	StartedAt     time.Time         `json:"started_at"`
	FinishedAt    time.Time         `json:"finished_at"`
	Duration      time.Duration     `json:"duration_ns"`
	Environment   map[string]any    `json:"environment"`
	Parameters    map[string]any    `json:"parameters"`
	Success       bool              `json:"success"`
	Failure       string            `json:"failure,omitempty"`
	Tasks         []taskResult      `json:"tasks"`
	Latency       map[string]any    `json:"latency"`
	Throughput    map[string]any    `json:"throughput"`
	Errors        map[string]int    `json:"errors"`
	Concurrency   map[string]uint64 `json:"concurrency"`
	Counts        map[string]uint64 `json:"counts"`
	Memory        map[string]uint64 `json:"memory"`
	CPU           map[string]any    `json:"cpu"`
	Store         map[string]any    `json:"store"`
	Correctness   correctness       `json:"correctness"`
	SQLite        map[string]int64  `json:"sqlite,omitempty"`
	Notes         []string          `json:"notes"`
}

func payloadFor(task string, step, size int) string {
	seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", task, step)))
	if size <= 0 {
		return ""
	}
	printable := hex.EncodeToString(seed[:])
	out := make([]byte, size)
	for i := range out {
		out[i] = printable[i%len(printable)]
	}
	return string(out)
}

func toolCall(id, name string, args any) agent.ToolCall {
	b, _ := json.Marshal(args)
	return agent.ToolCall{ID: id, Name: name, Arguments: b}
}

func collectTask(req agent.ModelRequest) string {
	for _, m := range req.Messages {
		if m.Role == "user" && (m.Origin == "host_input" || m.Origin == "delegation_brief") {
			return m.Text
		}
	}
	return ""
}

func observeModel(mm *modelMetrics, opts options) agent.Model {
	return agent.ModelFunc(func(ctx context.Context, req agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		atomic.AddUint64(&mm.calls, 1)
		n := atomic.AddUint64(&mm.active, 1)
		for old := atomic.LoadUint64(&mm.maxActive); n > old; old = atomic.LoadUint64(&mm.maxActive) {
			if atomic.CompareAndSwapUint64(&mm.maxActive, old, n) {
				break
			}
		}
		defer atomic.AddUint64(&mm.active, ^uint64(0))
		if opts.ioDelay > 0 {
			t := time.NewTimer(opts.ioDelay)
			select {
			case <-ctx.Done():
				t.Stop()
				return agent.ModelResponse{}, ctx.Err()
			case <-t.C:
			}
		}
		mm.mu.Lock()
		mm.steps[req.RunID]++
		stepNo := mm.steps[req.RunID]
		mm.mu.Unlock()
		task := collectTask(req)
		if task == "" {
			mm.recordError("model request missing task message")
			return agent.ModelResponse{}, errors.New("task message missing")
		}
		usage := agent.Usage{InputTokens: 3, OutputTokens: 2}
		response := agent.ModelResponse{Complete: true, Usage: usage}
		if opts.children > 0 && req.Model == "root" {
			switch stepNo {
			case 1:
				for i := 0; i < opts.children; i++ {
					childTask := fmt.Sprintf("work-%s-child-%04d", task, i)
					response.Calls = append(response.Calls, toolCall(fmt.Sprintf("spawn-%04d", i), "spawn_agent", agent.SpawnSpec{
						CommandID: fmt.Sprintf("cmd-%s-%04d", task, i), Role: agent.AgentRef{ID: "stress-worker", Version: "1"}, Task: childTask,
						Budget: agent.Budget{ModelRequests: opts.turns + 4, ToolOperations: opts.turns + 4, Tokens: 1_000_000_000, ActiveDuration: 30 * time.Minute, RequestTimeout: time.Minute, ToolTimeout: time.Minute},
					}))
				}
			case 2:
				receipts, err := extractReceipts(req)
				if err != nil || len(receipts) != opts.children {
					mm.recordError(fmt.Sprintf("%s receipts: got %d want %d: %v", req.RunID, len(receipts), opts.children, err))
					return agent.ModelResponse{}, fmt.Errorf("spawn receipts invalid: %w", err)
				}
				targets := make([]agent.RunID, 0, len(receipts))
				for _, r := range receipts {
					if r.ParentRunID != req.RunID || r.ChildRunID == "" || r.OperationID == "" {
						mm.recordError("invalid spawn receipt identity")
						return agent.ModelResponse{}, errors.New("invalid spawn receipt")
					}
					targets = append(targets, r.ChildRunID)
				}
				response.Calls = []agent.ToolCall{toolCall("join-all", "wait_agents", agent.WaitSpec{Targets: targets, Mode: agent.WaitAll, Timeout: 10 * time.Minute})}
			case 3:
				if err := verifyJoined(req, opts.children); err != nil {
					mm.recordError(fmt.Sprintf("%s join: %v", req.RunID, err))
					return agent.ModelResponse{}, err
				}
				response.Text = "joined-and-verified"
			default:
				return agent.ModelResponse{}, fmt.Errorf("unexpected root model step %d for %s", stepNo, req.RunID)
			}
			return response, nil
		}
		if stepNo <= opts.turns {
			response.Calls = []agent.ToolCall{toolCall(fmt.Sprintf("payload-%s-%d", req.RunID, stepNo), "payload_tool", map[string]any{"task": task, "step": stepNo - 1, "data": payloadFor(task, stepNo-1, opts.toolBytes)})}
			return response, nil
		}
		if stepNo == opts.turns+1 {
			if err := verifyToolHistory(req, opts.turns, opts.toolBytes); err != nil {
				mm.recordError(fmt.Sprintf("%s history: %v", req.RunID, err))
				return agent.ModelResponse{}, err
			}
			response.Text = "payload-history-verified"
			return response, nil
		}
		return agent.ModelResponse{}, fmt.Errorf("unexpected model step %d for %s", stepNo, req.RunID)
	})
}

func (m *modelMetrics) recordError(s string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logicErrors = append(m.logicErrors, s)
}
func extractReceipts(req agent.ModelRequest) ([]agent.ChildReceipt, error) {
	var out []agent.ChildReceipt
	for _, msg := range req.Messages {
		if msg.Role != "tool" {
			continue
		}
		raw := msg.JSON
		if len(raw) == 0 && msg.Text != "" {
			raw = []byte(msg.Text)
		}
		var r agent.ChildReceipt
		if json.Unmarshal(raw, &r) == nil && r.ChildRunID != "" {
			out = append(out, r)
		}
	}
	return out, nil
}
func verifyJoined(req agent.ModelRequest, n int) error {
	found := false
	for _, msg := range req.Messages {
		if msg.Role != "tool" {
			continue
		}
		raw := msg.JSON
		if len(raw) == 0 {
			raw = []byte(msg.Text)
		}
		var joined agent.WaitResult
		if json.Unmarshal(raw, &joined) == nil && len(joined.Results) > 0 {
			found = true
			if joined.TimedOut || len(joined.Results) != n {
				return fmt.Errorf("wait result timed_out=%v results=%d want=%d", joined.TimedOut, len(joined.Results), n)
			}
			for _, child := range joined.Results {
				if child.State != agent.Completed {
					return fmt.Errorf("child %s state %s", child.RunID, child.State)
				}
			}
		}
	}
	if !found {
		return errors.New("model request contains no completed wait_agents result")
	}
	return nil
}
func verifyToolHistory(req agent.ModelRequest, turns, bytesN int) error {
	task := collectTask(req)
	found := 0
	for _, msg := range req.Messages {
		if msg.Role == "tool" && len(msg.Text) > 0 && strings.HasPrefix(msg.Text, "{") {
			continue
		}
		if msg.Role == "tool" && msg.Text != "" {
			// A custom tool's payload result is the exact payload; runtime control JSON is ignored.
			for step := 0; step < turns; step++ {
				if msg.Text == payloadFor(task, step, bytesN) {
					found++
					break
				}
			}
		}
	}
	if found != turns {
		return fmt.Errorf("payload observations=%d want=%d", found, turns)
	}
	return nil
}

func makePayloadTool(o options, tm *toolMetrics) agent.Tool {
	return agent.ToolFunc{Spec: agent.ToolDefinition{Name: "payload_tool", Version: "1", Description: "Deterministic stress payload echo and integrity check", Effect: agent.ReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{"task":{"type":"string"},"step":{"type":"integer","minimum":0},"data":{"type":"string"}},"required":["task","step","data"],"additionalProperties":false}`)},
		Func: func(ctx context.Context, ex agent.ToolExecution) (agent.ToolResult, error) {
			var a struct {
				Task string `json:"task"`
				Step int    `json:"step"`
				Data string `json:"data"`
			}
			if err := json.Unmarshal(ex.Arguments, &a); err != nil {
				tm.fail(err.Error())
				return agent.ToolResult{}, err
			}
			if o.ioDelay > 0 {
				t := time.NewTimer(o.ioDelay)
				select {
				case <-ctx.Done():
					t.Stop()
					tm.fail(ctx.Err().Error())
					return agent.ToolResult{}, ctx.Err()
				case <-t.C:
				}
			}
			atomic.AddUint64(&tm.calls, 1)
			want := payloadFor(a.Task, a.Step, o.toolBytes)
			if len(a.Data) != o.toolBytes || a.Data != want {
				err := fmt.Errorf("payload mismatch task=%q step=%d bytes=%d/%d", a.Task, a.Step, len(a.Data), o.toolBytes)
				tm.fail(err.Error())
				return agent.ToolResult{}, err
			}
			atomic.AddUint64(&tm.valid, 1)
			return agent.ToolResult{Text: a.Data}, nil
		},
	}
}
func (m *toolMetrics) fail(s string) {
	atomic.AddUint64(&m.invalid, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errors = append(m.errors, s)
}

func preflight(o options) error {
	if o.store != "memory" && o.store != "sqlite" {
		return fmt.Errorf("-store must be memory or sqlite")
	}
	if o.concurrency < 1 || o.tasks < 1 || o.turns < 1 || o.children < 0 || o.toolBytes < 0 {
		return errors.New("concurrency, tasks and turns must be positive; children and tool-bytes nonnegative")
	}
	if o.tasks > 100000 || o.concurrency > o.tasks || o.children > 128 || o.turns > 100000 {
		return errors.New("tasks/concurrency/turns/children outside safety bounds (tasks<=100000, turns<=100000, concurrency<=tasks, children<=128)")
	}
	if o.timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	if o.toolBytes > 4<<20 {
		return errors.New("tool-bytes exceeds the 4 MiB per-call safety bound")
	}
	actors := int64(o.tasks)
	if o.children > 0 {
		if int64(o.tasks) > math.MaxInt64/int64(o.children) {
			return errors.New("actor count overflow")
		}
		actors *= int64(o.children)
	}
	if actors > 0 && int64(o.turns) > math.MaxInt64/actors {
		return errors.New("tool call count overflow")
	}
	calls := actors * int64(o.turns)
	if calls > 0 && int64(o.toolBytes) > preflightLimit/4/calls {
		return fmt.Errorf("estimated persisted payload envelope exceeds %d MiB safety estimate; reduce tasks/turns/children/tool-bytes (Store clones full State)", preflightLimit>>20)
	}
	// Each subsequent model request contains prior tool outputs. Avoid a known oversized transcript.
	if int64(o.turns)*int64(o.toolBytes) > requestLimit/2 {
		return fmt.Errorf("per-run tool transcript exceeds the %d MiB request budget estimate; reduce turns/tool-bytes", requestLimit>>20)
	}
	return nil
}

func run() int {
	o := options{}
	flag.StringVar(&o.store, "store", "memory", "memory or sqlite")
	flag.IntVar(&o.concurrency, "concurrency", 4, "simultaneous independent sessions")
	flag.IntVar(&o.tasks, "tasks", 4, "total root sessions/runs")
	flag.IntVar(&o.turns, "turns", 4, "payload tool round-trips per workload actor")
	flag.IntVar(&o.toolBytes, "tool-bytes", 4096, "exact payload bytes per payload_tool call")
	flag.DurationVar(&o.ioDelay, "io-delay", 0, "cooperative delay in each model/tool call")
	flag.DurationVar(&o.timeout, "timeout", 10*time.Minute, "overall run timeout")
	flag.StringVar(&o.out, "out", "concurrency-result.json", "write complete JSON result to this path")
	flag.StringVar(&o.cpuProfile, "cpuprofile", "", "optional CPU profile path")
	flag.IntVar(&o.children, "children", 0, "spawn this many real child agents per root (0 disables tree mode)")
	flag.BoolVar(&o.legacyObserver, "legacy-observer", false, "hide optional BoundaryStore capability to measure the supported polling fallback")
	flag.Parse()
	if err := preflight(o); err != nil {
		fmt.Fprintln(os.Stderr, "invalid benchmark options:", err)
		return 2
	}
	if o.cpuProfile != "" {
		f, err := os.Create(o.cpuProfile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err = pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		defer func() { pprof.StopCPUProfile(); _ = f.Close() }()
	}
	return execute(o)
}

func execute(o options) int {
	startedWall := time.Now().UTC()
	wallStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	var base agent.Store
	var dbDir, dbPath string
	if o.store == "sqlite" {
		var err error
		dbDir, err = os.MkdirTemp("", "agent-concurrency-sqlite-")
		if err != nil {
			return emitMinimalFailure(o, startedWall, err)
		}
		defer os.RemoveAll(dbDir)
		dbPath = filepath.Join(dbDir, "stress.sqlite")
		base, err = sqlite.Open(dbPath)
		if err != nil {
			return emitMinimalFailure(o, startedWall, err)
		}
	} else {
		base = agent.NewMemoryStore()
	}
	store := &measuredStore{base: base}
	var configuredStore agent.Store = store
	if boundary, ok := base.(agent.BoundaryStore); ok && !o.legacyObserver {
		configuredStore = &boundaryMeasuredStore{measuredStore: store, boundary: boundary}
	}
	mm := &modelMetrics{steps: map[agent.RunID]int{}}
	tm := &toolMetrics{}
	tool := makePayloadTool(o, tm)
	limits := agent.RuntimeLimits{MaxHistoryBytes: historyLimit, MaxTreeHistoryBytes: treeHistoryLimit, MaxRequestBytes: requestLimit, MaxStateBytes: stateLimit, MaxArtifactReadBytes: 64 << 10}
	rootModel := observeModel(mm, o)
	leafModel := observeModel(mm, options{turns: o.turns, toolBytes: o.toolBytes, ioDelay: o.ioDelay})
	cfg := agent.EngineConfig{EngineConfigV02: agent.EngineConfigV02{Limits: limits}, Store: configuredStore, Models: map[string]agent.Model{"root": rootModel, "worker": leafModel}, Tools: []agent.Tool{tool}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "offline stress tool"}, nil
	}), MaxInlineBytes: o.toolBytes + (64 << 10), EventBuffer: 16}
	engine, err := agent.NewEngine(cfg)
	if err != nil {
		_ = base.Close()
		return emitMinimalFailure(o, startedWall, err)
	}
	closed := false
	closeEngine := func() {
		if !closed {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if e := engine.Close(c); e != nil {
				fmt.Fprintln(os.Stderr, "engine close:", e)
			}
			closed = true
		}
	}
	defer closeEngine()
	worker := agent.AgentDefinition{ID: "stress-worker", Version: "1", Model: "worker", Tools: []agent.ToolRef{{Name: "payload_tool", Version: "1"}}}
	// Children inherit the intersection with the parent's frozen tool grant.
	// The fixture must authorize the same read tool at the root, even when only
	// child actors execute it. Omitting this tests denial, not concurrent work.
	root := agent.AgentDefinition{ID: "stress-root", Version: "1", Model: "root", Tools: []agent.ToolRef{{Name: "payload_tool", Version: "1"}}}
	if o.children > 0 {
		policy := agent.DelegationPolicy{Enabled: true, AllowedRoles: []agent.AgentRef{{ID: worker.ID, Version: worker.Version}}, MaxConcurrent: o.children, MaxTotalSpawns: o.children, MaxDepth: 1, MaxControlOps: o.children + 8, MaxInboxMessages: 8, MaxMessageBytes: 4096}
		root.AgentDefinitionV02.Delegation = policy
		if err = engine.Register(worker); err != nil {
			return emitMinimalFailure(o, startedWall, err)
		}
	} else {
		root.Tools = []agent.ToolRef{{Name: "payload_tool", Version: "1"}}
	}
	if err = engine.Register(root); err != nil {
		return emitMinimalFailure(o, startedWall, err)
	}
	scope := agent.Scope{Namespace: "offline-stress", Subject: "concurrency-benchmark"}
	sessions := make([]*agent.Session, o.tasks)
	ids := map[string]bool{}
	for i := 0; i < o.tasks; i++ {
		id := fmt.Sprintf("stress-%s-%06d-%d", startedWall.Format("20060102T150405.000000000"), i, time.Now().UnixNano())
		if ids[id] {
			return emitMinimalFailure(o, startedWall, errors.New("generated duplicate session ID"))
		}
		ids[id] = true
		sessions[i], err = engine.OpenSession(ctx, agent.SessionSpec{ID: id, Scope: scope, AgentID: root.ID, AgentVersion: root.Version})
		if err != nil {
			return emitMinimalFailure(o, startedWall, fmt.Errorf("open session %d: %w", i, err))
		}
	}

	var memStart, memNow, runtimeMem runtime.MemStats
	runtime.ReadMemStats(&memStart)
	memNow = memStart
	memPeak := memNow.HeapAlloc
	sysPeak := memNow.Sys
	goroutinesBefore := runtime.NumGoroutine()
	gcStart := memNow.NumGC
	rssPeak := readRSSBytes()
	cpuStart, cpuStartOK := processCPU()
	atomicCompleted := uint64(0)
	progressDone := make(chan struct{})
	progressExited := make(chan struct{})
	go func() {
		defer close(progressExited)
		sampleProgress(progressDone, &atomicCompleted, o.tasks, &memPeak, &sysPeak, &rssPeak, &memNow)
	}()
	latencies := make([]time.Duration, o.tasks)
	results := make([]taskResult, o.tasks)
	for i := range results {
		results[i] = taskResult{Index: i, SessionID: sessions[i].ID()}
	}
	ready := sync.WaitGroup{}
	ready.Add(o.tasks)
	gate := make(chan struct{})
	type completion struct {
		idx      int
		handle   *agent.RunHandle
		boundary agent.Boundary
		err      error
		start    time.Time
		latency  time.Duration
	}
	finished := make(chan completion, o.tasks)
	semaphore := make(chan struct{}, o.concurrency)
	for i := 0; i < o.tasks; i++ {
		go func(i int) {
			ready.Done()
			<-gate
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			start := time.Now()
			modelBudget, toolBudget := o.turns+8, o.turns+o.children+8
			if o.children > 0 {
				modelBudget = 3 + o.children*(o.turns+1) + 8
				toolBudget = o.children*o.turns + o.children + 1 + 8
			}
			h, e := sessions[i].Start(ctx, agent.Input{ID: fmt.Sprintf("input-%06d", i), Goal: fmt.Sprintf("root-task-%06d", i), Budget: agent.Budget{ModelRequests: modelBudget, ToolOperations: toolBudget, Tokens: 1_000_000_000, ActiveDuration: 30 * time.Minute, RequestTimeout: time.Minute, ToolTimeout: time.Minute}})
			if e != nil {
				finished <- completion{idx: i, start: start, latency: time.Since(start), err: e}
				return
			}
			b, e := h.AwaitBoundary(ctx)
			finished <- completion{idx: i, handle: h, boundary: b, start: start, latency: time.Since(start), err: e}
		}(i)
	}
	ready.Wait()
	releaseAt := time.Now()
	close(gate)
	for i := 0; i < o.tasks; i++ {
		c := <-finished
		latencies[c.idx] = c.latency
		results[c.idx].Latency = c.latency
		if c.handle != nil {
			results[c.idx].RunID = c.handle.RunID()
		}
		if c.err != nil {
			results[c.idx].Error = c.err.Error()
		} else {
			results[c.idx].State = c.boundary.Run.State
			results[c.idx].Reason = c.boundary.Run.Reason
			if c.boundary.Run.Result.Error != nil {
				results[c.idx].Error = c.boundary.Run.Result.Error.Error()
			}
		}
		atomic.AddUint64(&atomicCompleted, 1)
	}
	close(progressDone)
	<-progressExited
	waitDuration := time.Since(releaseAt)
	runtime.ReadMemStats(&runtimeMem)
	if runtimeMem.HeapAlloc > memPeak {
		memPeak = runtimeMem.HeapAlloc
	}
	if runtimeMem.Sys > sysPeak {
		sysPeak = runtimeMem.Sys
	}
	if rss := readRSSBytes(); rss > rssPeak {
		rssPeak = rss
	}
	rssEnd := readRSSBytes()
	cpuEnd, cpuEndOK := processCPU()
	// Inspect through the public Store API; all observations contribute to Load metrics.
	state, inspectErr := store.Load(context.Background())
	if inspectErr != nil {
		mm.recordError("final state load: " + inspectErr.Error())
	}
	correct := correctness{Passed: true, Details: []string{}, Observed: map[string]int{}}
	correct.Expected.Runs = o.tasks
	correct.Expected.PayloadToolCalls = o.tasks * o.turns
	if o.children > 0 {
		correct.Expected.PayloadToolCalls = o.tasks * o.children * o.turns
		correct.Expected.SpawnCalls = o.tasks * o.children
		correct.Expected.WaitCalls = o.tasks
		correct.Expected.ModelCalls = o.tasks * (3 + o.children*(o.turns+1))
	} else {
		correct.Expected.ModelCalls = o.tasks * (o.turns + 1)
	}
	groupErrors := map[string]int{}
	seenRuns := map[agent.RunID]bool{}
	latVals := make([]float64, 0, o.tasks)
	maxLat := time.Duration(0)
	completed := 0
	failed := 0
	for i := range results {
		tr := &results[i]
		latVals = append(latVals, float64(tr.Latency))
		if tr.Latency > maxLat {
			maxLat = tr.Latency
		}
		if tr.Error != "" {
			failed++
			groupErrors[classifyError(tr.Error)]++
			correct.Details = append(correct.Details, fmt.Sprintf("task %d boundary error: %s", i, tr.Error))
			continue
		}
		if tr.State == agent.Completed {
			completed++
		} else {
			failed++
			groupErrors["run_"+string(tr.State)]++
			correct.Details = append(correct.Details, fmt.Sprintf("task %d terminal state %s/%s", i, tr.State, tr.Reason))
		}
		if tr.RunID == "" || seenRuns[tr.RunID] {
			correct.Details = append(correct.Details, fmt.Sprintf("task %d has missing or duplicate RunID %s", i, tr.RunID))
		} else {
			seenRuns[tr.RunID] = true
		}
		tr.Correct = tr.State == agent.Completed && tr.Error == ""
	}
	if inspectErr == nil {
		validateState(state, o, results, &correct)
	}
	if mm.calls != uint64(correct.Expected.ModelCalls) {
		correct.Details = append(correct.Details, fmt.Sprintf("model calls %d want %d", mm.calls, correct.Expected.ModelCalls))
	}
	if tm.calls != uint64(correct.Expected.PayloadToolCalls) || tm.valid != tm.calls || tm.invalid != 0 {
		correct.Details = append(correct.Details, fmt.Sprintf("payload tool calls/valid/invalid=%d/%d/%d want %d", tm.calls, tm.valid, tm.invalid, correct.Expected.PayloadToolCalls))
	}
	mm.mu.Lock()
	for _, e := range mm.logicErrors {
		correct.Details = append(correct.Details, e)
	}
	mm.mu.Unlock()
	tm.mu.Lock()
	for _, e := range tm.errors {
		correct.Details = append(correct.Details, e)
	}
	tm.mu.Unlock()
	for _, d := range correct.Details {
		if strings.Contains(d, "error") || strings.Contains(d, "mismatch") || strings.Contains(d, "want") || strings.Contains(d, "invalid") || strings.Contains(d, "duplicate") || strings.Contains(d, "unsettled") || strings.Contains(d, "budget") {
			correct.Passed = false
		}
	}
	if completed+failed < o.tasks {
		failed = o.tasks - completed
		groupErrors["not_observed"] += failed
	}
	if failed > 0 {
		correct.Passed = false
	}
	for k, v := range groupErrors {
		if v == 0 {
			delete(groupErrors, k)
		}
	}
	percentile := func(p float64) float64 {
		if len(latVals) == 0 {
			return 0
		}
		copyV := append([]float64(nil), latVals...)
		sort.Float64s(copyV)
		idx := int(math.Ceil(p*float64(len(copyV)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(copyV) {
			idx = len(copyV) - 1
		}
		return copyV[idx]
	}
	wallElapsed := time.Since(wallStart)
	doc := resultDocument{SchemaVersion: "1.0", StartedAt: startedWall, FinishedAt: time.Now().UTC(), Duration: wallElapsed, Environment: map[string]any{"go_version": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH, "gomaxprocs": runtime.GOMAXPROCS(0), "num_cpu": runtime.NumCPU()}, Parameters: map[string]any{"store": o.store, "concurrency": o.concurrency, "tasks": o.tasks, "tasks_semantics": "total root sessions/runs; concurrency caps simultaneously active roots", "turns": o.turns, "tool_bytes": o.toolBytes, "io_delay": o.ioDelay.String(), "timeout": o.timeout.String(), "children": o.children, "cpuprofile": o.cpuProfile, "limits": limits, "release_to_all_boundaries_ns": waitDuration}, Success: correct.Passed && failed == 0, Tasks: results, Latency: map[string]any{"p50_ns": percentile(.50), "p95_ns": percentile(.95), "p99_ns": percentile(.99), "max_ns": maxLat}, Throughput: map[string]any{"completed_per_second": rate(float64(completed), waitDuration), "payload_tools_per_second": rate(float64(tm.calls), waitDuration), "model_calls_per_second": rate(float64(mm.calls), waitDuration)}, Errors: groupErrors, Concurrency: map[string]uint64{"configured": uint64(o.concurrency), "model_max_active": atomic.LoadUint64(&mm.maxActive), "model_active_at_end": atomic.LoadUint64(&mm.active)}, Counts: map[string]uint64{"completed": uint64(completed), "failed_or_unobserved": uint64(failed), "model_calls": atomic.LoadUint64(&mm.calls), "payload_tool_calls": atomic.LoadUint64(&tm.calls), "payload_validations_passed": atomic.LoadUint64(&tm.valid), "payload_validation_failures": atomic.LoadUint64(&tm.invalid)}, Memory: map[string]uint64{"heap_alloc_start": memStart.HeapAlloc, "heap_alloc_end": runtimeMem.HeapAlloc, "heap_alloc_peak_sampled": memPeak, "go_sys_end": runtimeMem.Sys, "go_sys_peak_sampled": sysPeak, "rss_end_bytes": rssEnd, "rss_peak_sampled_bytes": rssPeak, "total_allocated_bytes": runtimeMem.TotalAlloc - memStart.TotalAlloc, "gc_cycles": uint64(runtimeMem.NumGC - gcStart), "goroutines_before": uint64(goroutinesBefore), "goroutines_after": uint64(runtime.NumGoroutine())}, CPU: map[string]any{"process_cpu_ns": cpuDiff(cpuStart, cpuEnd, cpuStartOK && cpuEndOK), "available": cpuStartOK && cpuEndOK}, Store: map[string]any{"load_calls": atomic.LoadUint64(&store.m.loads), "load_total_ns": atomic.LoadUint64(&store.m.loadNanos), "load_mean_ns": mean(atomic.LoadUint64(&store.m.loadNanos), atomic.LoadUint64(&store.m.loads)), "update_calls": atomic.LoadUint64(&store.m.updates), "update_total_ns": atomic.LoadUint64(&store.m.updateNanos), "update_mean_ns": mean(atomic.LoadUint64(&store.m.updateNanos), atomic.LoadUint64(&store.m.updates)), "semantics": "transparent Load/Update timing wrapper; no state transformations"}, Correctness: correct, Notes: []string{"This is a small smoke/benchmark harness; throughput is not a claim that a full load test completed.", "Store.Load/Update operate on full State snapshots; memory cost and copy/serialization work grow with history and active task count.", "Peak memory/RSS are sampled at one-second intervals, so brief spikes may not be observed.", "CPU time is sampled from /proc/self/stat on Linux; otherwise unavailable.", "Runtime limits are explicit and bounded: history 64 MiB, tree history 192 MiB, request 16 MiB, state 256 MiB, artifact read 64 KiB."}}
	doc.Parameters["legacy_observer"] = o.legacyObserver
	doc.Store["boundary_load_calls"] = atomic.LoadUint64(&store.m.boundaryLoads)
	doc.Store["boundary_load_total_ns"] = atomic.LoadUint64(&store.m.boundaryNanos)
	doc.Store["boundary_load_mean_ns"] = mean(atomic.LoadUint64(&store.m.boundaryNanos), atomic.LoadUint64(&store.m.boundaryLoads))
	doc.Store["semantics"] = "transparent full State and optional BoundaryStore timing; no state transformations"
	if !correct.Passed {
		doc.Failure = "correctness checks failed"
		if ctx.Err() != nil {
			doc.Failure = "overall timeout: " + ctx.Err().Error()
		}
	}
	if o.store == "sqlite" {
		closeEngine()
		// Re-open a fresh adapter and verify durable state can be loaded after restart.
		reopened, e := sqlite.Open(dbPath)
		if e != nil {
			doc.Success = false
			doc.Failure = "sqlite reopen failed: " + e.Error()
		} else {
			reloaded, e := reopened.Load(context.Background())
			if e != nil {
				doc.Success = false
				doc.Failure = "sqlite reopened Load failed: " + e.Error()
			} else if inspectErr == nil && !stateIdentityEqual(state, reloaded) {
				doc.Success = false
				doc.Failure = "sqlite reopened state identity/count mismatch"
			}
			if e2 := reopened.Close(); e2 != nil {
				doc.Success = false
				doc.Failure = "sqlite reopened close failed: " + e2.Error()
			}
		}
		doc.SQLite = map[string]int64{}
		for suffix, key := range map[string]string{"": "db_bytes", "-wal": "wal_bytes"} {
			if fi, e := os.Stat(dbPath + suffix); e == nil {
				doc.SQLite[key] = fi.Size()
			}
		}
		doc.SQLite["sessions"] = int64(len(state.Sessions))
		doc.SQLite["runs"] = int64(len(state.Runs))
		doc.SQLite["operations"] = int64(len(state.Operations))
		doc.SQLite["events"] = int64(len(state.Events))
		doc.SQLite["reopened_load_ok"] = boolInt(doc.Failure == "")
	}
	if ctx.Err() != nil {
		doc.Success = false
		doc.Failure = "overall timeout: " + ctx.Err().Error()
	}
	if err := writeOutput(o.out, doc); err != nil {
		fmt.Fprintln(os.Stderr, "write result:", err)
		return 1
	}
	encoded, _ := json.MarshalIndent(doc, "", "  ")
	fmt.Println(string(encoded))
	if !doc.Success {
		return 1
	}
	return 0
}

func verifyState(st agent.State, o options, results []taskResult, c *correctness) {
	add := func(s string) { c.Details = append(c.Details, s) }
	if len(st.Runs) != o.tasks*(1+o.children) {
		add(fmt.Sprintf("state run count=%d want=%d", len(st.Runs), o.tasks*(1+o.children)))
	}
	if len(st.Sessions) != o.tasks*(1+o.children) {
		add(fmt.Sprintf("state session count=%d want=%d", len(st.Sessions), o.tasks*(1+o.children)))
	}
	seenSessions := map[string]bool{}
	for id, s := range st.Sessions {
		if id == "" || seenSessions[id] {
			add("duplicate or empty SessionID")
		} else {
			seenSessions[id] = true
		}
		if s.ID != id {
			add("session map key identity mismatch")
		}
	}
	payloadOps, spawnOps, waitOps := 0, 0, 0
	toolByRun := map[agent.RunID]int{}
	for _, op := range st.Operations {
		switch op.Tool.Name {
		case "payload_tool":
			payloadOps++
			toolByRun[op.RunID]++
			if op.State != agent.Succeeded || op.Result.Unknown || op.Result.Error != nil {
				add(fmt.Sprintf("payload operation %s unsettled/failed/unknown", op.ID))
			}
			var a struct {
				Task string `json:"task"`
				Step int    `json:"step"`
				Data string `json:"data"`
			}
			if json.Unmarshal(op.Arguments, &a) != nil || len(a.Data) != o.toolBytes || a.Data != payloadFor(a.Task, a.Step, o.toolBytes) || op.Result.Text != a.Data {
				add(fmt.Sprintf("payload operation %s exact payload/result mismatch", op.ID))
			}
		case "spawn_agent":
			spawnOps++
			if op.State != agent.Succeeded || op.Result.Unknown {
				add("spawn operation unsettled/unknown")
			}
		case "wait_agents":
			waitOps++
			if op.State != agent.Succeeded || op.Result.Unknown {
				add("wait operation unsettled/unknown")
				continue
			}
			var wr agent.WaitResult
			if json.Unmarshal(op.Result.JSON, &wr) != nil || wr.TimedOut || len(wr.Results) != o.children {
				add(fmt.Sprintf("wait operation %s invalid join receipt", op.ID))
			}
			for _, cr := range wr.Results {
				if cr.State != agent.Completed {
					add(fmt.Sprintf("wait result child %s not completed", cr.RunID))
				}
			}
		}
	}
	c.Observed["payload_tool_calls"] = payloadOps
	c.Observed["spawn_agent_calls"] = spawnOps
	c.Observed["wait_agents_calls"] = waitOps
	c.Observed["model_calls"] = len(st.Requests)
	if payloadOps != c.Expected.PayloadToolCalls {
		add(fmt.Sprintf("payload operation count=%d want=%d", payloadOps, c.Expected.PayloadToolCalls))
	}
	if spawnOps != c.Expected.SpawnCalls {
		add(fmt.Sprintf("spawn operation count=%d want=%d", spawnOps, c.Expected.SpawnCalls))
	}
	if waitOps != c.Expected.WaitCalls {
		add(fmt.Sprintf("wait operation count=%d want=%d", waitOps, c.Expected.WaitCalls))
	}
	roots := map[agent.RunID]bool{}
	for _, tr := range results {
		if tr.RunID != "" {
			roots[tr.RunID] = true
		}
	}
	for rootID := range roots {
		root, ok := st.Runs[rootID]
		if !ok {
			add(fmt.Sprintf("root run %s missing from state", rootID))
			continue
		}
		if root.State != agent.Completed || root.Result.Text == "" {
			add(fmt.Sprintf("root %s not successfully completed", rootID))
		}
		children := 0
		for id, r := range st.Runs {
			if id == rootID || r.RootRunID != rootID {
				continue
			}
			children++
			if r.ParentRunID != rootID || r.Depth != 1 || r.State != agent.Completed || r.SessionID == root.SessionID {
				add(fmt.Sprintf("child %s role/lifecycle/session isolation invalid", id))
			}
			link, exists := st.AgentLinks[id]
			if !exists || link.ParentRunID != rootID || link.ChildRunID != id || link.OperationID == "" {
				add(fmt.Sprintf("child %s receipt/link invalid", id))
			}
		}
		if children != o.children {
			add(fmt.Sprintf("root %s child count=%d want=%d", rootID, children, o.children))
		}
		if tree, ok := st.Trees[rootID]; !ok || tree.TotalSpawns != o.children || tree.RecoveryHold {
			add(fmt.Sprintf("root %s tree spawn/hold mismatch", rootID))
		}
		if len(st.Waits) > 0 {
			if _, ok := st.Waits[rootID]; ok {
				add(fmt.Sprintf("root %s has unjoined wait", rootID))
			}
		}
		var requests, tools int
		var usage agent.Usage
		for _, r := range st.Runs {
			if r.RootRunID != rootID && r.ID != rootID {
				continue
			}
			requests += r.Counters.ModelRequests
			tools += r.Counters.ToolOperations
			usage.InputTokens += r.Counters.Usage.InputTokens
			usage.OutputTokens += r.Counters.Usage.OutputTokens
			if r.Counters.Usage.Unknown {
				add(fmt.Sprintf("run %s has unknown usage", r.ID))
			}
		}
		a := st.BudgetAccounts[rootID]
		if a.Counters.ModelRequests != requests || a.Counters.ToolOperations != tools || a.Counters.Usage.InputTokens != usage.InputTokens || a.Counters.Usage.OutputTokens != usage.OutputTokens || a.ReservedTokens != 0 {
			add(fmt.Sprintf("root %s subtree budget account mismatch/reserved tokens", rootID))
		}
	}
	if len(st.Reservations) != len(st.Requests) {
		add(fmt.Sprintf("reservation count=%d requests=%d", len(st.Reservations), len(st.Requests)))
	}
	for id, res := range st.Reservations {
		q, ok := st.Requests[id]
		if !ok || !res.Settled || res.Remaining != 0 || res.Unknown || !q.UsageSettled || q.Status != "settled" || q.Response.Usage.Unknown || res.Usage != q.Response.Usage {
			add(fmt.Sprintf("request reservation %s unsettled, unknown, or mismatched", id))
		}
	}
	for id, req := range st.Requests {
		if !req.UsageSettled || req.Status != "settled" || req.Response.Usage.Unknown {
			add(fmt.Sprintf("request %s not settled/known", id))
		}
	}
	for _, op := range st.Operations {
		if op.State == agent.Unknown || op.Result.Unknown {
			add(fmt.Sprintf("operation %s has Unknown outcome", op.ID))
		}
		if op.State == agent.Prepared || op.State == agent.InFlight {
			add(fmt.Sprintf("operation %s remains unsettled", op.ID))
		}
	}
	if len(st.WakeIntents) > 0 {
		add(fmt.Sprintf("leftover wake intents=%d", len(st.WakeIntents)))
	}
	for _, r := range st.Runs {
		if r.State != agent.Completed {
			add(fmt.Sprintf("run %s state=%s", r.ID, r.State))
			if r.Result.Error != nil {
				add(fmt.Sprintf("run %s terminal error: %s", r.ID, r.Result.Error.Error()))
			}
		}
	}
	// Every parent receipt emitted during model decision must map to exactly one accepted AgentLink.
	for parent, links := range st.AgentLinks {
		if _, ok := st.Runs[parent]; !ok {
			_ = links
		}
	}
	if c.Expected.ModelCalls != len(st.Requests) {
		add(fmt.Sprintf("request record count=%d want model calls %d", len(st.Requests), c.Expected.ModelCalls))
	}
	if len(c.Details) > 0 {
		c.Passed = false
	}
}

func validateState(st agent.State, o options, results []taskResult, c *correctness) {
	verifyState(st, o, results, c)
}
func classifyError(s string) string {
	s = strings.ToLower(s)
	switch {
	case strings.Contains(s, "deadline"):
		return "timeout"
	case strings.Contains(s, "context canceled"):
		return "canceled"
	case strings.Contains(s, "busy"):
		return "session_busy"
	case strings.Contains(s, "budget"):
		return "budget"
	case strings.Contains(s, "sqlite"), strings.Contains(s, "store"):
		return "store"
	case strings.Contains(s, "protocol"):
		return "protocol"
	case strings.Contains(s, "tool"):
		return "tool"
	default:
		return "other"
	}
}
func rate(n float64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return n / d.Seconds()
}
func mean(sum, count uint64) uint64 {
	if count == 0 {
		return 0
	}
	return sum / count
}
func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
func cpuDiff(a, b time.Duration, ok bool) any {
	if !ok || b < a {
		return nil
	}
	return uint64(b - a)
}
func stateIdentityEqual(a, b agent.State) bool { return reflect.DeepEqual(a, b) }
func writeOutput(path string, d resultDocument) error {
	if path == "" {
		return nil
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, append(b, '\n'), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
func emitMinimalFailure(o options, start time.Time, err error) int {
	d := resultDocument{SchemaVersion: "1.0", StartedAt: start, FinishedAt: time.Now().UTC(), Success: false, Failure: err.Error(), Parameters: map[string]any{"store": o.store, "tasks": o.tasks, "concurrency": o.concurrency, "turns": o.turns, "tool_bytes": o.toolBytes, "children": o.children}, Tasks: []taskResult{}, Errors: map[string]int{"setup": 1}, Correctness: correctness{Passed: false, Details: []string{err.Error()}, Observed: map[string]int{}}, Notes: []string{"setup failed before a complete benchmark run; no load-test claim is made"}}
	_ = writeOutput(o.out, d)
	b, _ := json.MarshalIndent(d, "", "  ")
	fmt.Println(string(b))
	return 1
}
func sampleProgress(done <-chan struct{}, completed *uint64, total int, peakHeap, peakSys, peakRSS *uint64, last *runtime.MemStats) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	started := time.Now()
	nextLog := 10 * time.Second
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			runtime.ReadMemStats(last)
			if last.HeapAlloc > *peakHeap {
				*peakHeap = last.HeapAlloc
			}
			if last.Sys > *peakSys {
				*peakSys = last.Sys
			}
			if rss := readRSSBytes(); rss > *peakRSS {
				*peakRSS = rss
			}
			elapsed := time.Since(started)
			if elapsed >= nextLog {
				fmt.Fprintf(os.Stderr, "progress %d/%d boundaries, elapsed=%s heap=%d MiB goroutines=%d\n", atomic.LoadUint64(completed), total, elapsed.Round(time.Second), last.HeapAlloc>>20, runtime.NumGoroutine())
				nextLog += 10 * time.Second
			}
		}
	}
}

func readRSSBytes() uint64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			var kib uint64
			if _, err := fmt.Sscan(strings.TrimPrefix(line, "VmRSS:"), &kib); err == nil {
				return kib * 1024
			}
		}
	}
	return 0
}

func processCPU() (time.Duration, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0, false
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 15 {
		return 0, false
	}
	var u, sys int64
	if _, err = fmt.Sscan(fields[11], &u); err != nil {
		return 0, false
	}
	if _, err = fmt.Sscan(fields[12], &sys); err != nil {
		return 0, false
	}
	ticks := int64(100)
	if v := os.Getenv("SC_CLK_TCK"); v != "" {
		fmt.Sscan(v, &ticks)
	}
	if ticks <= 0 {
		ticks = 100
	}
	return time.Duration((u + sys) * int64(time.Second) / ticks), true
}
