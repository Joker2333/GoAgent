package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type distribution struct {
	Count            int     `json:"count"`
	Min              float64 `json:"min"`
	Median           float64 `json:"median"`
	P95              float64 `json:"p95"`
	Max              float64 `json:"max"`
	Mean             float64 `json:"mean"`
	FirstQuarterMean float64 `json:"first_quarter_mean"`
	LastQuarterMean  float64 `json:"last_quarter_mean"`
	LastFirstRatio   float64 `json:"last_first_ratio,omitempty"`
}

func describe(values []float64) distribution {
	d := distribution{Count: len(values)}
	if len(values) == 0 {
		return d
	}
	a := append([]float64(nil), values...)
	sort.Float64s(a)
	q := func(p float64) float64 { return a[int(math.Ceil(p*float64(len(a))))-1] }
	d.Min = a[0]
	d.Max = a[len(a)-1]
	d.Median = q(.5)
	d.P95 = q(.95)
	for _, v := range values {
		d.Mean += v
	}
	d.Mean /= float64(len(values))
	n := (len(values) + 3) / 4
	for i := 0; i < n; i++ {
		d.FirstQuarterMean += values[i]
		d.LastQuarterMean += values[len(values)-n+i]
	}
	d.FirstQuarterMean /= float64(n)
	d.LastQuarterMean /= float64(n)
	if d.FirstQuarterMean != 0 {
		d.LastFirstRatio = d.LastQuarterMean / d.FirstQuarterMean
	}
	return d
}

type requestMetric struct {
	ID              agent.RequestID `json:"id"`
	RunID           agent.RunID     `json:"run_id"`
	Model           string          `json:"model"`
	Purpose         string          `json:"purpose"`
	AtMS            float64         `json:"at_ms"`
	EstimatedInput  int64           `json:"estimated_input_tokens"`
	RequestBytes    int             `json:"request_bytes"`
	RenderedBytes   int             `json:"rendered_request_bytes"`
	Messages        int             `json:"messages"`
	SummaryMessages int             `json:"summary_messages"`
	MicroMessages   int             `json:"micro_messages"`
	LatencyMS       float64         `json:"fixture_latency_ms"`
	StepIntervalMS  float64         `json:"same_run_main_entry_interval_ms,omitempty"`
	OutputTokens    int64           `json:"synthetic_output_tokens"`
	Error           string          `json:"error,omitempty"`
}
type growthMetric struct {
	AtMS               float64 `json:"at_ms"`
	Runs               int     `json:"runs"`
	HistoryMessages    int     `json:"history_messages"`
	HistoryBytes       int     `json:"canonical_run_history_json_bytes"`
	PayloadBodyBytes   int     `json:"canonical_text_json_bytes"`
	Requests           int     `json:"requests"`
	Operations         int     `json:"operations"`
	Compactions        int     `json:"compactions"`
	Views              int     `json:"views"`
	Events             int     `json:"events"`
	Reservations       int     `json:"reservations"`
	StateBytes         int     `json:"state_json_bytes,omitempty"`
	StateBytesMeasured bool    `json:"state_bytes_measured"`
	ObserveMS          float64 `json:"observer_ms"`
}
type resourceMetric struct {
	AtMS         float64 `json:"at_ms"`
	HeapAlloc    uint64  `json:"heap_alloc_bytes"`
	HeapInuse    uint64  `json:"heap_inuse_bytes"`
	HeapObjects  uint64  `json:"heap_objects"`
	TotalAlloc   uint64  `json:"total_alloc_bytes"`
	Sys          uint64  `json:"go_sys_bytes"`
	RSS          int64   `json:"rss_bytes"`
	NumGC        uint32  `json:"gc_count"`
	PauseTotalNS uint64  `json:"gc_pause_total_ns"`
	Goroutines   int     `json:"goroutines"`
}
type stateMetric struct {
	Runs              int `json:"runs"`
	Sessions          int `json:"sessions"`
	Requests          int `json:"requests"`
	MainRequests      int `json:"main_requests"`
	CompactRequests   int `json:"compact_requests"`
	Operations        int `json:"operations"`
	PayloadOperations int `json:"payload_operations"`
	Artifacts         int `json:"artifacts"`
	Attempts          int `json:"compact_attempts"`
	Committed         int `json:"compact_committed"`
	Failed            int `json:"compact_failed"`
	Planned           int `json:"compact_planned"`
	UnknownOperations int `json:"unknown_operations"`
	UnsettledRequests int `json:"unsettled_requests"`
	StateBytes        int `json:"state_json_bytes"`
	HistoryMessages   int `json:"history_messages"`
	HistoryBytes      int `json:"canonical_run_history_json_bytes"`
}
type compactMetric struct {
	ID              string                   `json:"id"`
	RequestID       agent.RequestID          `json:"request_id"`
	RunID           agent.RunID              `json:"run_id"`
	Status          string                   `json:"status"`
	SourceDigest    string                   `json:"source_digest"`
	SourceMessages  int                      `json:"source_messages"`
	SourceJSONBytes int                      `json:"source_json_bytes"`
	InputTokens     int64                    `json:"estimated_compact_input_tokens"`
	OutputEstimate  int64                    `json:"estimated_summary_output_tokens"`
	Before          int64                    `json:"estimated_main_before_tokens"`
	After           int64                    `json:"estimated_main_after_tokens"`
	Usage           agent.Usage              `json:"synthetic_usage"`
	LatencyMS       float64                  `json:"planned_to_completed_ms"`
	References      []agent.ContextReference `json:"references,omitempty"`
	Error           *agent.RuntimeError      `json:"error,omitempty"`
	At              time.Time                `json:"created_at"`
}
type runOutcome struct {
	ID          agent.RunID           `json:"id"`
	Role        string                `json:"role"`
	State       agent.RunState        `json:"state"`
	Reason      agent.StopReason      `json:"reason"`
	Pending     *agent.PendingRequest `json:"pending,omitempty"`
	Result      agent.Result          `json:"result"`
	Counters    agent.Counters        `json:"local_counters"`
	QueuedTools int                   `json:"queued_tools"`
	CreatedAt   time.Time             `json:"created_at"`
	UpdatedAt   time.Time             `json:"updated_at"`
}
type result struct {
	SchemaVersion       int                                 `json:"schema_version"`
	Options             options                             `json:"options"`
	Limits              agent.RuntimeLimits                 `json:"runtime_limits"`
	Started             time.Time                           `json:"started_at"`
	Finished            time.Time                           `json:"finished_at"`
	ElapsedMS           float64                             `json:"elapsed_ms"`
	ChildElapsedMS      float64                             `json:"child_elapsed_ms"`
	Directory           string                              `json:"retained_data_directory"`
	RootID              agent.RunID                         `json:"root_id"`
	ChildID             agent.RunID                         `json:"child_id"`
	CompletedTurns      int                                 `json:"completed_turns"`
	RawPayloadTextBytes int64                               `json:"raw_payload_text_bytes"`
	RawPayloadJSONBytes int64                               `json:"raw_payload_json_bytes"`
	ArtifactReads       int                                 `json:"verified_artifact_reads"`
	ParentWaitObserved  bool                                `json:"parent_wait_observed"`
	Pass                bool                                `json:"pass"`
	ObservedStop        string                              `json:"observed_stop"`
	RunOutcomes         []runOutcome                        `json:"run_outcomes"`
	Checks              map[string]bool                     `json:"checks"`
	Errors              []string                            `json:"errors"`
	Notes               []string                            `json:"notes"`
	Final               stateMetric                         `json:"final"`
	StateSHA256         string                              `json:"state_sha256"`
	ReopenedSHA256      string                              `json:"reopened_state_sha256,omitempty"`
	SQLiteReopenEqual   bool                                `json:"sqlite_reopen_equal"`
	BudgetAccounts      map[agent.RunID]agent.BudgetAccount `json:"budget_accounts"`
	Payloads            []payloadReceipt                    `json:"payload_receipts"`
	Compactions         []compactMetric                     `json:"compactions"`
	Requests            []requestMetric                     `json:"model_calls"`
	Growth              []growthMetric                      `json:"growth"`
	Resources           []resourceMetric                    `json:"resources"`
	Distributions       map[string]distribution             `json:"distributions"`
	stats               *telemetry
}

type telemetry struct {
	mu         sync.Mutex
	start      time.Time
	lastGrowth time.Time
	lastFull   time.Time
	calls      []requestMetric
	indices    map[agent.RequestID]int
	lastMain   map[agent.RunID]time.Time
	times      map[string][]float64
	resources  []resourceMetric
	grows      []growthMetric
	waited     bool
}

func newTelemetry() *telemetry {
	return &telemetry{start: time.Now(), indices: map[agent.RequestID]int{}, lastMain: map[agent.RunID]time.Time{}, times: map[string][]float64{}}
}
func (t *telemetry) timing(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.times[name] = append(t.times[name], d.Seconds()*1000)
}
func (t *telemetry) enter(req agent.ModelRequest, n int64) {
	now := time.Now()
	rendered := req
	rendered.Messages, _ = agent.RenderMessages(req.Messages)
	m := requestMetric{ID: req.ID, RunID: req.RunID, Model: req.Model, Purpose: req.Purpose, AtMS: now.Sub(t.start).Seconds() * 1000, EstimatedInput: n, RequestBytes: len(raw(req)), RenderedBytes: len(raw(rendered)), Messages: len(req.Messages)}
	for _, x := range req.Messages {
		if x.Origin == "context_summary" {
			m.SummaryMessages++
		}
		if x.Origin == "microcompact_projection" {
			m.MicroMessages++
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if req.Purpose == "main" {
		if last, ok := t.lastMain[req.RunID]; ok {
			m.StepIntervalMS = now.Sub(last).Seconds() * 1000
		}
		t.lastMain[req.RunID] = now
	}
	t.indices[req.ID] = len(t.calls)
	t.calls = append(t.calls, m)
}
func (t *telemetry) exit(req agent.ModelRequest, d time.Duration, response agent.ModelResponse, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	i, ok := t.indices[req.ID]
	if !ok {
		return
	}
	m := &t.calls[i]
	m.LatencyMS = d.Seconds() * 1000
	m.OutputTokens = response.Usage.OutputTokens
	if err != nil {
		m.Error = err.Error()
	}
}
func (t *telemetry) resource() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	rss := int64(-1)
	if b, e := os.ReadFile("/proc/self/statm"); e == nil {
		f := strings.Fields(string(b))
		if len(f) > 1 {
			if pages, e := strconv.ParseInt(f[1], 10, 64); e == nil {
				rss = pages * int64(os.Getpagesize())
			}
		}
	}
	r := resourceMetric{AtMS: time.Since(t.start).Seconds() * 1000, HeapAlloc: m.HeapAlloc, HeapInuse: m.HeapInuse, HeapObjects: m.HeapObjects, TotalAlloc: m.TotalAlloc, Sys: m.Sys, RSS: rss, NumGC: m.NumGC, PauseTotalNS: m.PauseTotalNs, Goroutines: runtime.NumGoroutine()}
	t.mu.Lock()
	t.resources = append(t.resources, r)
	t.mu.Unlock()
}
func captureGrowth(st agent.State, start time.Time, full bool) growthMetric {
	now := time.Now()
	g := growthMetric{AtMS: now.Sub(start).Seconds() * 1000, Runs: len(st.Runs), Requests: len(st.Requests), Operations: len(st.Operations), Compactions: len(st.Compactions), Views: len(st.ContextViews), Events: len(st.Events), Reservations: len(st.Reservations), StateBytesMeasured: full}
	for _, r := range st.Runs {
		g.HistoryMessages += len(r.Messages)
		g.HistoryBytes += len(raw(r.Messages))
		for _, m := range r.Messages {
			g.PayloadBodyBytes += len(m.Text) + len(m.JSON)
		}
	}
	if full {
		g.StateBytes = len(raw(st))
	}
	g.ObserveMS = time.Since(now).Seconds() * 1000
	return g
}
func (t *telemetry) growth(st agent.State, full bool) {
	g := captureGrowth(st, t.start, full)
	t.mu.Lock()
	t.grows = append(t.grows, g)
	t.mu.Unlock()
}
func (t *telemetry) printProgress() {
	t.mu.Lock()
	defer t.mu.Unlock()
	var g growthMetric
	if len(t.grows) > 0 {
		g = t.grows[len(t.grows)-1]
	}
	var r resourceMetric
	if len(t.resources) > 0 {
		r = t.resources[len(t.resources)-1]
	}
	fmt.Printf("progress elapsed=%.1fs dispatched=%d requests=%d operations=%d compactions=%d history=%dB state_sample=%dB heap=%dB rss=%dB gc=%d goroutines=%d\n", time.Since(t.start).Seconds(), len(t.calls), g.Requests, g.Operations, g.Compactions, g.HistoryBytes, g.StateBytes, r.HeapAlloc, r.RSS, r.NumGC, r.Goroutines)
}
func (t *telemetry) finish(r *result) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r.Requests = t.calls
	r.Growth = t.grows
	r.Resources = t.resources
	r.ParentWaitObserved = t.waited
	add := func(k string, v float64) { t.times[k] = append(t.times[k], v) }
	for _, m := range t.calls {
		prefix := m.Model + "." + m.Purpose
		add(prefix+".input_tokens", float64(m.EstimatedInput))
		add(prefix+".request_bytes", float64(m.RequestBytes))
		add(prefix+".fixture_latency_ms", m.LatencyMS)
		add(prefix+".output_tokens", float64(m.OutputTokens))
		if m.StepIntervalMS > 0 {
			add(prefix+".step_interval_ms", m.StepIntervalMS)
		}
	}
	for _, m := range r.Compactions {
		add("compact.input_tokens", float64(m.InputTokens))
		add("compact.output_estimate_tokens", float64(m.OutputEstimate))
		add("compact.end_to_end_latency_ms", m.LatencyMS)
		if m.Status == "committed" {
			add("compact.main_before_tokens", float64(m.Before))
			add("compact.main_after_tokens", float64(m.After))
		}
	}
	for _, s := range r.Resources {
		add("resource.heap_alloc_bytes", float64(s.HeapAlloc))
		add("resource.heap_inuse_bytes", float64(s.HeapInuse))
		add("resource.rss_bytes", float64(s.RSS))
		add("resource.goroutines", float64(s.Goroutines))
		add("resource.gc_count", float64(s.NumGC))
		add("resource.gc_pause_total_ms", float64(s.PauseTotalNS)/1e6)
	}
	for _, s := range r.Growth {
		add("growth.history_bytes", float64(s.HistoryBytes))
		add("growth.history_messages", float64(s.HistoryMessages))
		add("growth.requests", float64(s.Requests))
		add("growth.observer_ms", s.ObserveMS)
		if s.StateBytesMeasured {
			add("growth.state_bytes", float64(s.StateBytes))
		}
	}
	r.Distributions = map[string]distribution{}
	for k, v := range t.times {
		r.Distributions[k] = describe(v)
	}
}

// observedStore delegates ownership hooks and never writes or retains callback State.
// Sampling uses the State already supplied by Update; only detached scalar metrics
// cross the callback boundary. A failed transaction does not publish a sample.
type observedStore struct {
	agent.Store
	t    *telemetry
	done chan string
}

func (s *observedStore) Acquire() error {
	if v, ok := s.Store.(interface{ Acquire() error }); ok {
		return v.Acquire()
	}
	return nil
}
func (s *observedStore) Release() {
	if v, ok := s.Store.(interface{ Release() }); ok {
		v.Release()
	}
}
func (s *observedStore) Load(ctx context.Context) (agent.State, error) {
	start := time.Now()
	st, e := s.Store.Load(ctx)
	s.t.timing("store_load_ms", time.Since(start))
	return st, e
}
func (s *observedStore) Update(ctx context.Context, fn func(*agent.State) error) error {
	start := time.Now()
	var g *growthMetric
	var stop string
	waited := false
	e := s.Store.Update(ctx, func(st *agent.State) error {
		if err := fn(st); err != nil {
			return err
		}
		now := time.Now()
		s.t.mu.Lock()
		sample := now.Sub(s.t.lastGrowth) >= time.Second
		full := now.Sub(s.t.lastFull) >= 10*time.Second
		s.t.mu.Unlock()
		if sample {
			v := captureGrowth(*st, s.t.start, full)
			g = &v
		}
		for _, r := range st.Runs {
			if r.ParentRunID == "" && r.State == agent.Waiting {
				waited = true
			}
			if r.ParentRunID == "" && r.State.Terminal() {
				if r.State == agent.Completed {
					stop = "completed"
				} else {
					stop = fmt.Sprintf("root %s/%s error=%v", r.State, r.Reason, r.Result.Error)
				}
			}
			if r.State == agent.Suspended || r.State == agent.Failed {
				prompt := ""
				if r.Pending != nil {
					prompt = r.Pending.Prompt
				}
				stop = fmt.Sprintf("run=%s role=%s state=%s reason=%s pending=%q error=%v", r.ID, r.Definition.ID, r.State, r.Reason, prompt, r.Result.Error)
			}
		}
		return nil
	})
	s.t.timing("store_update_ms", time.Since(start))
	if e == nil {
		s.t.mu.Lock()
		s.t.waited = s.t.waited || waited
		if g != nil {
			s.t.grows = append(s.t.grows, *g)
			s.t.lastGrowth = time.Now()
			if g.StateBytesMeasured {
				s.t.lastFull = time.Now()
			}
		}
		s.t.mu.Unlock()
		if stop != "" {
			select {
			case s.done <- stop:
			default:
			}
		}
	} else if !strings.Contains(e.Error(), "budget:") {
		select {
		case s.done <- "Store.Update: " + e.Error():
		default:
		}
	}
	return e
}
func summarizeState(st agent.State) stateMetric {
	g := captureGrowth(st, time.Now(), true)
	s := stateMetric{Runs: len(st.Runs), Sessions: len(st.Sessions), Requests: len(st.Requests), Operations: len(st.Operations), Artifacts: len(st.Artifacts), Attempts: len(st.Compactions), StateBytes: g.StateBytes, HistoryBytes: g.HistoryBytes, HistoryMessages: g.HistoryMessages}
	for _, r := range st.Requests {
		if r.Request.Purpose == "main" {
			s.MainRequests++
		}
		if r.Request.Purpose == "compact" {
			s.CompactRequests++
		}
		if !r.UsageSettled {
			s.UnsettledRequests++
		}
	}
	for _, o := range st.Operations {
		if o.Tool.Name == "payload" {
			s.PayloadOperations++
		}
		if o.State == agent.Unknown {
			s.UnknownOperations++
		}
	}
	for _, c := range st.Compactions {
		switch c.Status {
		case "committed":
			s.Committed++
		case "planned":
			s.Planned++
		default:
			s.Failed++
		}
	}
	return s
}
func compactionMetrics(st agent.State) []compactMetric {
	out := make([]compactMetric, 0, len(st.Compactions))
	for _, c := range st.Compactions {
		m := compactMetric{ID: c.ID, RequestID: c.RequestID, RunID: c.RunID, Status: c.Status, SourceDigest: c.SourceDigest, SourceMessages: len(c.Input.SourceMessageIDs), SourceJSONBytes: len(raw(c.Input.Messages)), InputTokens: c.EstimatedInputTokens, Before: c.EstimatedBeforeTokens, After: c.EstimatedAfterTokens, Error: c.Error, At: c.CreatedAt, Usage: st.Requests[c.RequestID].Response.Usage}
		if !c.CompletedAt.IsZero() {
			m.LatencyMS = c.CompletedAt.Sub(c.CreatedAt).Seconds() * 1000
		}
		if c.Summary != nil {
			m.References = c.Summary.References
			m.OutputEstimate, _ = (agent.ByteTokenEstimator{}).Estimate(agent.ModelRequest{Model: c.Input.Model, Purpose: "compact_summary_size", Messages: []agent.Message{{Role: "user", Text: string(raw(c.Summary))}}})
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}
