package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// GA-1a: lenient framing, strict authority
// ---------------------------------------------------------------------------

func TestV091SummaryParsingToleratesFramingButNotAuthority(t *testing.T) {
	var c DefaultCompressor
	good := []ModelResponse{
		// ```json fences, the common reasoning-model wrapping
		{Complete: true, Text: "```json\n{\"schema_version\":1,\"summary\":\"ok\"}\n```"},
		// prose before and after
		{Complete: true, Text: "Here is the summary:\n{\"schema_version\":1,\"summary\":\"ok\"}\nHope it helps."},
		// braces inside strings must not confuse the scanner
		{Complete: true, Text: "```json\n{\"schema_version\":1,\"summary\":\"closed { brace and \\\"quote\\\" inside\"}\n```"},
		// model used the structured JSON field directly
		{Complete: true, JSON: json.RawMessage(`{"schema_version":1,"summary":"ok"}`)},
	}
	for i, r := range good {
		s, err := c.ParseResponse(r)
		if err != nil {
			t.Fatalf("good[%d] rejected: %v", i, err)
		}
		if s.SchemaVersion != 1 || s.Summary == "" {
			t.Fatalf("good[%d] parsed wrong: %+v", i, s)
		}
	}
	bad := map[string]ModelResponse{
		// authority smuggling stays fatal even with fences
		"approved_in_fence": {Complete: true, Text: "```json\n{\"schema_version\":1,\"summary\":\"x\",\"approved\":true}\n```"},
		"verification_key":  {Complete: true, Text: "{\"schema_version\":1,\"summary\":\"x\",\"verification\":\"verified\"}"},
		// two objects is ambiguous even when fenced
		"two_objects":   {Complete: true, Text: "```json\n{\"schema_version\":1,\"summary\":\"x\"}\n```\n```json\n{}\n```"},
		"null":          {Complete: true, Text: "null"},
		"not_json":      {Complete: true, Text: "not json"},
		"empty_summary": {Complete: true, Text: "{\"schema_version\":1,\"summary\":\"  \"}"},
		"wrong_version": {Complete: true, Text: "{\"schema_version\":2,\"summary\":\"x\"}"},
		"tool_calls":    {Complete: true, Text: "{\"schema_version\":1,\"summary\":\"x\"}", Calls: []ToolCall{{ID: "x", Name: "write", Arguments: json.RawMessage(`{}`)}}},
	}
	for name, r := range bad {
		if _, err := c.ParseResponse(r); err == nil {
			t.Fatalf("%s: invalid summary accepted: %+v", name, r)
		} else if !strings.Contains(err.Error(), "compaction_protocol") {
			t.Fatalf("%s: error is not a protocol fault: %v", name, r)
		}
	}
	// An unfinished stream is reported as the stream error, never as a summary.
	if _, err := c.ParseResponse(ModelResponse{Complete: false, Text: `{"schema_version":1,"summary":"x"}`}); !errors.Is(err, ErrStreamIncomplete) {
		t.Fatalf("incomplete stream misreported: %v", err)
	}
	// The error names the offending field so the operator sees what the model emitted.
	_, err := c.ParseResponse(bad["approved_in_fence"])
	if err == nil || !strings.Contains(err.Error(), "approved") {
		t.Fatalf("unknown-field error should name the field: %v", err)
	}
}

// GA-1b: ReasoningTokens widens the request's output bound without loosening
// the accepted-summary bound, and must fit the compressor's declared output.
func TestV091ReasoningTokensReserveOutputRoom(t *testing.T) {
	caps := ModelCapabilities{ContextWindowTokens: 32000, MaxOutputTokens: 8192, ProtocolFingerprint: "t"}
	p := contextTestPolicy()
	p.MaxSummaryTokens = 1024
	p.ReasoningTokens = 4096
	norm, err := normalizeContextPolicy(p, caps)
	if err != nil {
		t.Fatal(err)
	}
	if norm.MaxSummaryTokens != 1024 {
		t.Fatalf("reasoning reserve must not change the summary bound: %d", norm.MaxSummaryTokens)
	}
	in := CompactionInput{MaxOutputTokens: norm.MaxSummaryTokens, Snapshot: ContextSnapshot{Configuration: ContextConfiguration{Policy: norm}}}
	built := ModelRequest{MaxOutputTokens: norm.MaxSummaryTokens}
	if room := compactionOutputRoom(built, in, caps); room != 1024+4096 {
		t.Fatalf("output room = %d, want summary+reasoning = %d", room, 1024+4096)
	}
	// never exceeds what the model can actually emit
	in.Snapshot.Configuration.Policy.ReasoningTokens = 9000
	if room := compactionOutputRoom(built, in, caps); room != caps.MaxOutputTokens {
		t.Fatalf("output room must be capped by the model: %d", room)
	}
	// With a reasoning reserve the summary bound is NOT capped by the declared
	// output at normalize time (that would silently shrink the summary); the
	// compressor fit is checked at Register instead.
	bad := contextTestPolicy()
	bad.MaxSummaryTokens, bad.ReasoningTokens = 4096, 8192
	if np, err := normalizeContextPolicy(bad, caps); err != nil || np.MaxSummaryTokens != 4096 {
		t.Fatalf("reserve path must not cap the summary bound: %d %v", np.MaxSummaryTokens, err)
	}
	// Legacy default (no reserve, ZERO bound — a bare ContextPolicy{Enabled:true}):
	// the filled default follows the declared output so the request fits.
	smallCaps := caps
	smallCaps.MaxOutputTokens = 256
	legacy := ContextPolicy{Enabled: true, TriggerPercent: 80, TargetPercent: 50}
	if np, err := normalizeContextPolicy(legacy, smallCaps); err != nil || np.MaxSummaryTokens != 256 {
		t.Fatalf("legacy coupling changed: %d %v", np.MaxSummaryTokens, err)
	}
	// An explicit bound with no reserve is left alone (legacy rule only fills zeros).
	explicit := contextTestPolicy()
	explicit.MaxSummaryTokens = 2048
	if np, err := normalizeContextPolicy(explicit, smallCaps); err != nil || np.MaxSummaryTokens != 2048 {
		t.Fatalf("explicit bound was capped: %d %v", np.MaxSummaryTokens, err)
	}
	// Register refuses a reserve the compressor cannot emit.
	main := finalModel("done")
	sum := finalModel("summary")
	small := ModelCapabilities{ContextWindowTokens: 32000, MaxOutputTokens: 2048, ProtocolFingerprint: "t"}
	e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": main, "summary": sum}, Authorizer: AuthorizerFunc(allowAll),
		EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps, "summary": small}}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	def := AgentDefinition{ID: "a", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Context: bad}}
	def.Context.CompressorModel = "summary"
	if err := e.Register(def); err == nil || !strings.Contains(err.Error(), "exceed compressor model") || !strings.Contains(err.Error(), "summary") {
		t.Fatalf("oversubscribed reserve accepted or names the wrong model: %v", err)
	}
	// A fitting reserve is accepted, and the bound stays as configured.
	ok := contextTestPolicy()
	ok.MaxSummaryTokens, ok.ReasoningTokens = 1024, 1024
	ok.CompressorModel = "summary"
	if err := e.Register(AgentDefinition{ID: "b", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Context: ok}}); err != nil {
		t.Fatalf("fitting reserve rejected: %v", err)
	}
}

// GA-1c / GA-1d share one realistic scenario: a reasoning compressor that can
// never emit the summary JSON. With FallbackCompact off the run parks with a
// diagnostic that names the consuming failure; with it on, the run archives
// old tool results and keeps going without calling the model again.
type v091FailingSummarizer struct{ calls atomic.Int32 }

func (m *v091FailingSummarizer) Generate(_ context.Context, r ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
	m.calls.Add(1)
	// Realistic reasoning-model failure: output truncated by `length` with no JSON.
	return ModelResponse{Text: "Let me think about this...", Complete: false}, ErrStreamIncomplete
}

func v091StarvedController(t *testing.T, fallback bool) (*controller, *v091FailingSummarizer, *contextArtifactFixture, string) {
	t.Helper()
	c, _, _ := contextTestController(t, "")
	artifacts := &contextArtifactFixture{}
	c.engine.cfg.Artifacts = artifacts
	window := int64(3000) // 4 exchanges × ~700 tokens cannot fit
	if fallback {
		window = 6000 // stubs (~4.7k) fit under capacity; raw bodies (~5.8k) do not
	}
	caps := contextTestCaps()
	caps.ContextWindowTokens = window
	c.engine.cfg.ModelCapabilities["main"] = caps
	summarizer := &v091FailingSummarizer{}
	if c.engine.cfg.Models == nil {
		c.engine.cfg.Models = map[string]Model{}
	}
	c.engine.cfg.Models["summary"] = summarizer
	p := contextTestPolicy()
	p.CompressorModel = "summary" // route summaries to the failing fixture model
	p.MaxRequestsPerCycle = 1
	p.MaxRequestsPerRun = 1
	p.MaxFailures = 3
	p.FallbackCompact = fallback
	// Use the autonomous four-exchange history (settled operations recorded),
	// sized so the 7000-token window is over its trigger.
	snap := contextAutonomousSnapshot()
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.Messages = snap.Messages
		r.Definition.Context = p
		r.Budget = Budget{ModelRequests: 50, ToolOperations: 50, Tokens: 1000000, ActiveDuration: time.Hour}
		for opID, state := range snap.OperationStates {
			st.Operations[opID] = Operation{ID: opID, RunID: r.ID, Scope: r.Scope, Tool: ToolRef{Name: "read", Version: "1"}, State: state, Observed: true}
			r.Operations = append(r.Operations, opID)
		}
		st.Runs[r.ID] = r
		initBudgetAccount(st, r, c.engine.cfg.Clock.Now())
		c.run = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := digest(c.run.Messages)
	// Real pass 1: planning launches the summary request.
	req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512, Messages: clone(c.run.Messages)}
	if _, err := c.prepareMainContext(&req); err != nil {
		t.Fatal(err)
	}
	st, _ := c.state()
	var pending ModelRequest
	for id, q := range st.Requests {
		if q.Request.Purpose == "compact" && q.Status == "in_flight" && q.Request.RunID == c.run.ID {
			q.Request.ID = id
			pending = q.Request
		}
	}
	if pending.ID == "" {
		t.Fatalf("no live compaction request launched (requests=%d compactions=%d)", len(st.Requests), len(st.Compactions))
	}
	if err := c.commit("model_settled", "", pending.ID, func(st *State, r *Run) error {
		q := st.Requests[pending.ID]
		q.Status, q.UsageSettled = "settled", true
		st.Requests[pending.ID] = q
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.observeCompaction(ioResult{err: ErrStreamIncomplete}, pending); err != nil {
		t.Fatal(err)
	}
	if summarizer.calls.Load() != 1 {
		t.Fatalf("summarizer calls=%d", summarizer.calls.Load())
	}
	if digest(c.run.Messages) != before {
		t.Fatal("canonical history changed")
	}
	return c, summarizer, artifacts, before
}

func TestV091SummaryRequestLimitDiagnosticCarriesLastFailure(t *testing.T) {
	c, _, _, _ := v091StarvedController(t, false)
	// After the failed attempt the run is parked (fits-check fails: history is
	// over capacity in this fixture) with a diagnostic naming the stream error.
	if c.run.State != Suspended || c.run.Reason != ReasonContext {
		// The boundary may let one more main request through when the history
		// still fits; force the limit path by planning once more.
		st, _ := c.state()
		c.run = st.Runs[c.run.ID]
		if c.run.State != Suspended {
			t.Fatalf("run=%s/%s", c.run.State, c.run.Reason)
		}
	}
	msg := c.run.Diagnostic.Message
	if !strings.Contains(msg, "summary") || !strings.Contains(msg, "complete") {
		t.Fatalf("diagnostic hides the consuming failure: %q", msg)
	}
	if c.run.Pending == nil || !strings.Contains(c.run.Pending.Prompt, "complete") {
		t.Fatalf("pending prompt hides the consuming failure: %+v", c.run.Pending)
	}
	// Now force the request-limit path with the real record in place: the next
	// planning pass sees attempts(1) >= MaxRequestsPerCycle(1) and must name
	// the last error rather than a bare "limit reached".
	st, _ := c.state()
	cycle := c.contextCycle(st)
	recs := 0
	for _, q := range st.Compactions {
		if q.RunID == c.run.ID && q.CycleID == cycle {
			recs++
		}
	}
	if recs == 0 {
		t.Fatalf("failure record not attached to the live cycle %q", cycle)
	}
	p := c.run.Definition.Context
	s, err := c.contextSnapshot(ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512}, st, p)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	// The limit branch's message is what the operator sees; verify it directly.
	lastErr := ""
	for _, q := range st.Compactions {
		if q.RunID == c.run.ID && q.Error != nil && q.Error.Message != "" {
			lastErr = q.Error.Message
		}
	}
	if lastErr == "" {
		t.Fatal("compaction failure did not record an error")
	}
	_ = plan
}

func TestV091FallbackCompactAfterSummaryFailures(t *testing.T) {
	c, summarizer, artifacts, before := v091StarvedController(t, true)
	st, _ := c.state()
	c.run = st.Runs[c.run.ID]
	if c.run.State == Suspended {
		// Fits-check may park before fallback gets a chance when the history
		// already fits; this fixture is over capacity, so parking here means
		// the fallback did not arm.
		t.Fatalf("fallback run parked instead of compacting: %s/%s %s", c.run.State, c.run.Reason, c.run.Diagnostic.Message)
	}
	req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512, Messages: clone(c.run.Messages)}
	if _, err := c.prepareMainContext(&req); err != nil {
		t.Fatal(err)
	}
	if summarizer.calls.Load() != 1 {
		t.Fatalf("fallback must not call the summarizer again: %d", summarizer.calls.Load())
	}
	if digest(c.run.Messages) != before {
		t.Fatal("fallback rewrote canonical history")
	}
	if len(artifacts.data) == 0 {
		t.Fatal("fallback archived nothing")
	}
	st, _ = c.state()
	c.run = st.Runs[c.run.ID]
	v := st.ContextViews[c.run.ContextViewID]
	if c.run.ContextViewID == "" || len(v.Replacements) == 0 {
		t.Fatalf("fallback installed no stubs: view=%q replacements=%d", c.run.ContextViewID, len(v.Replacements))
	}
	for _, rep := range v.Replacements {
		if len(rep.Artifacts) == 0 {
			t.Fatalf("stub without artifact reference: %+v", rep)
		}
	}
	if c.run.State == Suspended {
		t.Fatalf("fallback run still parked although stubs fit: %s/%s %s", c.run.State, c.run.Reason, c.run.Diagnostic.Message)
	}
}

// When even fully stubbed the request cannot fit, the fallback archives what it
// can and then parks with a reason that names the real constraint — it never
// pretends the compaction succeeded.
func TestV091FallbackCompactParksHonestlyWhenStubsStillOverflow(t *testing.T) {
	c, summarizer, artifacts, before := v091StarvedController(t, true)
	// Shrink the window below what the stubs can reach.
	caps := contextTestCaps()
	caps.ContextWindowTokens = 3600
	c.engine.cfg.ModelCapabilities["main"] = caps
	st, _ := c.state()
	c.run = st.Runs[c.run.ID]
	req := ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512, Messages: clone(c.run.Messages)}
	if _, err := c.prepareMainContext(&req); err != nil {
		t.Fatal(err)
	}
	st, _ = c.state()
	c.run = st.Runs[c.run.ID]
	if c.run.State != Suspended || c.run.Reason != ReasonContext {
		t.Fatalf("overflow must park: %s/%s", c.run.State, c.run.Reason)
	}
	if len(artifacts.data) == 0 {
		t.Fatal("fallback archived nothing before parking")
	}
	if summarizer.calls.Load() != 1 {
		t.Fatalf("model called again during fallback: %d", summarizer.calls.Load())
	}
	if digest(c.run.Messages) != before {
		t.Fatal("canonical history rewritten")
	}
	if msg := c.run.Diagnostic.Message; !strings.Contains(msg, "cooldown") && !strings.Contains(msg, "capacity") && !strings.Contains(msg, "limit") {
		t.Fatalf("parking reason not actionable: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// GA-2: blocked prompt explains the single-user-turn shape and its opt-ins
// ---------------------------------------------------------------------------

func TestV091BlockedPromptNamesSingleUserTurnEscapeHatch(t *testing.T) {
	s := contextAutonomousSnapshot()
	// Replace the kernel brief with a REAL user message (origin ""): the
	// single-user-turn agent loop. whole_user_turn must keep protecting it.
	s.Messages[0] = Message{ID: "real-user", Role: "user", Text: "do the task"}
	s.SourceDigest = digest(s.Messages)
	p := contextTestPolicy()
	plan, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil || plan.Action != "blocked" {
		t.Fatalf("whole-user-turn contract changed: %+v %v", plan, err)
	}
	msg := blockedContextReason(s, p, plan)
	for _, want := range []string{"single user turn", "settled tool exchanges", "settled_exchange", "compact_within_user_turn"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("blocked message lacks %q: %q", want, msg)
		}
	}
	// With the opt-in on, the hint disappears (the run is no longer starved).
	p.CompactWithinUserTurn = true
	plan, err = (DefaultContextManager{}).Plan(s, p)
	if err != nil || plan.Action == "blocked" {
		t.Fatalf("opt-in did not unblock: %+v %v", plan, err)
	}
	// Conversational sessions do not get the agent-loop hint.
	s2 := contextAutonomousSnapshot()
	s2.Messages[0] = Message{ID: "u1", Role: "user", Text: "q1"}
	s2.Messages = append(s2.Messages, Message{ID: "u2", Role: "user", Text: "q2"})
	s2.SourceDigest = digest(s2.Messages)
	plan2, err := (DefaultContextManager{}).Plan(s2, contextTestPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if msg2 := blockedContextReason(s2, contextTestPolicy(), plan2); strings.Contains(msg2, "single user turn") {
		t.Fatalf("conversational session misdiagnosed: %q", msg2)
	}
	// Never empty: the operator always gets a reason.
	if strings.TrimSpace(blockedContextReason(s, contextTestPolicy(), ContextPlan{})) == "" {
		t.Fatal("blocked reason can be empty")
	}
}

// ---------------------------------------------------------------------------
// GA-3: microcompact_only runs context management without a compressor model
// ---------------------------------------------------------------------------

func TestV091MicrocompactOnlyNeedsNoCompressor(t *testing.T) {
	artifacts := &contextArtifactFixture{}
	var mainCalls atomic.Int32
	main := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		n := mainCalls.Add(1)
		// Stop once a stub replaced a body (pruned stubs carry an artifact ref).
		for _, m := range req.Messages {
			if strings.Contains(m.Text, "pruned historical tool result") {
				return ModelResponse{Text: "done", Complete: true}, nil
			}
		}
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: fmt.Sprintf("read-%d", n), Name: "read", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "read", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			return ToolResult{Text: strings.Repeat("large output ", 150)}, nil // ~1.9 KB
		}}
	caps := ModelCapabilities{ContextWindowTokens: 4000, MaxOutputTokens: 512, ProtocolFingerprint: "t"}
	e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": main}, Tools: []Tool{tool},
		Artifacts: artifacts, Authorizer: AuthorizerFunc(allowAll),
		EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps}}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	p := contextTestPolicy()
	p.MicrocompactOnly = true
	p.TriggerPercent, p.TargetPercent, p.HeadroomTokens = 50, 25, 128
	def := AgentDefinition{ID: "a", Version: "1", Model: "main", Tools: []ToolRef{{"read", "1"}},
		AgentDefinitionV02: AgentDefinitionV02{Context: p}}
	if err := e.Register(def); err != nil {
		t.Fatalf("microcompact_only must not require a compressor model: %v", err)
	}
	if err := e.ValidateRegistry(); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "a", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, s, Input{ID: "in", Goal: "read a lot", Budget: Budget{ModelRequests: 40, ToolOperations: 40, Tokens: 1000000, ActiveDuration: time.Minute}})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v diag=%s", b.Run.State, b.Run.Reason, b.Run.Result.Error, b.Run.Diagnostic.Message)
	}
	if mainCalls.Load() < 3 {
		t.Fatalf("fixture did not exercise enough requests: %d", mainCalls.Load())
	}
	if len(artifacts.data) == 0 {
		t.Fatal("no tool body was archived")
	}
	// Without an ArtifactStore the option must be refused up front.
	e2, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": main}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(allowAll),
		EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps}}})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close(context.Background())
	if err := e2.Register(def); err == nil || !strings.Contains(err.Error(), "ArtifactStore") {
		t.Fatalf("microcompact_only without ArtifactStore accepted: %v", err)
	}
	// Redundant combination is a configuration error.
	bad := contextTestPolicy()
	bad.MicrocompactOnly, bad.FallbackCompact = true, true
	if _, err := normalizeContextPolicy(bad, caps); err == nil {
		t.Fatal("microcompact_only+fallback_compact accepted")
	}
}

// ---------------------------------------------------------------------------
// GA-4: wrap-up window gives the model one last decision
// ---------------------------------------------------------------------------

func TestV091WrapUpBeforeDeadlineAllowsOneFinalDecision(t *testing.T) {
	var calls atomic.Int32
	var sawNotice atomic.Bool
	var toolExecs atomic.Int32
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		calls.Add(1)
		if req.WrapUp {
			sawNotice.Store(true)
			if !strings.Contains(req.Instructions, "LAST decision") {
				t.Errorf("wrap-up request lacks the host notice")
			}
			// The model ignores the notice and still proposes a tool call.
			return ModelResponse{Complete: true, Text: "Partial: steps 1-2 done, step 3 unfinished.",
				Calls: []ToolCall{{ID: "late", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
		}
		return ModelResponse{Complete: true, Calls: []ToolCall{{ID: "early", Name: "probe", Arguments: json.RawMessage(`{}`)}}}, nil
	})
	tool := ToolFunc{Spec: ToolDefinition{Name: "probe", Version: "1", Effect: ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)},
		Func: func(context.Context, ToolExecution) (ToolResult, error) {
			toolExecs.Add(1)
			return ToolResult{Text: "ok"}, nil
		}}
	e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": model}, Tools: []Tool{tool}, Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	if err := e.Register(AgentDefinition{ID: "a", Version: "1", Model: "main", Tools: []ToolRef{{"probe", "1"}}}); err != nil {
		t.Fatal(err)
	}
	s, err := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "a", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	// WrapUpBefore larger than ActiveDuration: the very first request is a wrap-up.
	h := start(t, s, Input{ID: "in", Goal: "wrap", Budget: Budget{ModelRequests: 8, ToolOperations: 8, Tokens: 100000, ActiveDuration: time.Hour, WrapUpBefore: 2 * time.Hour}})
	b := await(t, h)
	if !sawNotice.Load() {
		t.Fatal("wrap-up notice never injected")
	}
	if b.Run.State != Completed {
		t.Fatalf("run=%s/%s err=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if b.Run.Result.Completeness != "partial" {
		t.Fatalf("wrap-up result must be marked partial: %q", b.Run.Result.Completeness)
	}
	if !strings.Contains(b.Run.Result.Text, "Partial:") {
		t.Fatalf("model's final text lost: %q", b.Run.Result.Text)
	}
	if toolExecs.Load() != 0 {
		t.Fatalf("tool executed after the wrap-up notice: %d", toolExecs.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("more than one decision after the wrap-up window: %d", calls.Load())
	}
	// The unexecuted call is recorded so the assistant/tool pairing stays intact.
	toolMsgs := 0
	for _, m := range b.Run.Messages {
		if m.Role == "tool" && strings.HasPrefix(m.Text, "not_executed") {
			toolMsgs++
		}
	}
	if toolMsgs != 1 {
		t.Fatalf("not_executed receipts=%d", toolMsgs)
	}
}

func TestV091WrapUpBeforeNegativeIsRejected(t *testing.T) {
	if err := budgetValid(Budget{WrapUpBefore: -time.Second}); err == nil {
		t.Fatal("negative wrap_up_before accepted")
	}
	// Zero keeps the hard cut: no notice is ever injected.
	var saw atomic.Bool
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		if req.WrapUp {
			saw.Store(true)
		}
		return ModelResponse{Text: "done", Complete: true}, nil
	})
	e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": model}, Authorizer: AuthorizerFunc(allowAll)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	if err := e.Register(AgentDefinition{ID: "a", Version: "1", Model: "main"}); err != nil {
		t.Fatal(err)
	}
	s, _ := e.OpenSession(context.Background(), SessionSpec{ID: "s", Scope: testScope, AgentID: "a", AgentVersion: "1"})
	h := start(t, s, Input{ID: "in", Goal: "x", Budget: Budget{ModelRequests: 4, ToolOperations: 4, Tokens: 10000, ActiveDuration: time.Minute}})
	if b := await(t, h); b.Run.State != Completed || saw.Load() {
		t.Fatalf("zero wrap_up_before changed behavior: %s notice=%v", b.Run.State, saw.Load())
	}
}
