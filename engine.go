package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"
)

var engineStoreOwners = struct {
	sync.Mutex
	stores map[Store]bool
}{stores: make(map[Store]bool)}

type Engine struct {
	mu                sync.Mutex
	cfg               EngineConfig
	gateway           *ToolGateway
	definitions       map[string]AgentDefinition
	controllers       map[RunID]*controller
	closing           bool
	closed            bool
	schedulerWake     chan struct{}
	schedulerStop     chan struct{}
	schedulerDone     chan struct{}
	schedulerStopOnce sync.Once
	schedulerErr      error
	runErrors         map[RunID]error
	rootCtxMu         sync.RWMutex // guards rootContexts; ioContext reads it without e.mu (lock order: e.mu -> rootCtxMu)
	rootContexts      map[RunID]context.Context
	observerSignals   observerSignals
	executionWatches  map[RunID]executionWatch
	schedulerNext     time.Time
}

func NewEngine(cfg EngineConfig) (*Engine, error) {
	if gatewayNil(cfg.Store) {
		return nil, fmt.Errorf("Store is required; use NewMemoryStore explicitly for non-durable execution")
	}
	for name, plugin := range map[string]any{"Verifier": cfg.Verifier, "Artifacts": cfg.Artifacts, "Authorizer": cfg.Authorizer, "TokenEstimator": cfg.TokenEstimator, "ContextManager": cfg.ContextManager, "Compressor": cfg.Compressor, "ResourcePolicy": cfg.ResourcePolicy, "SummaryValidator": cfg.SummaryValidator} {
		if plugin != nil && gatewayNil(plugin) {
			return nil, fmt.Errorf("%s must not be a typed nil plugin", name)
		}
	}
	if gatewayNil(cfg.Clock) {
		cfg.Clock = &monotonicClock{}
	}
	if gatewayNil(cfg.IDs) {
		cfg.IDs = randomIDs{}
	}
	cfg.IDs = &synchronizedIDs{source: cfg.IDs}
	if cfg.ApprovalTTL <= 0 {
		cfg.ApprovalTTL = 15 * time.Minute
	}
	if cfg.MaxInlineBytes <= 0 {
		cfg.MaxInlineBytes = 8 * 1024
	}
	if cfg.EventBuffer <= 0 {
		cfg.EventBuffer = 64
	}
	models := map[string]Model{}
	for k, v := range cfg.Models {
		if k == "" || gatewayNil(v) {
			return nil, fmt.Errorf("invalid model registration")
		}
		models[k] = v
	}
	cfg.Models = models
	if err := normalizeEngineV02(&cfg); err != nil {
		return nil, err
	}
	strategies := map[string]Strategy{"react": ReAct{}}
	for k, v := range cfg.Strategies {
		if k == "" || gatewayNil(v) {
			return nil, fmt.Errorf("invalid strategy")
		}
		strategies[k] = v
	}
	cfg.Strategies = strategies
	for _, tool := range cfg.Tools {
		if !gatewayNil(tool) && runtimeToolNames[tool.Definition().Name] {
			return nil, fault("reserved_tool", "runtime tool names cannot be overridden")
		}
	}
	allTools := append(append([]Tool(nil), cfg.Tools...), runtimeTools()...)
	g, err := newToolGateway(allTools, cfg.Authorizer, cfg.Clock, cfg.IDs, cfg.ApprovalTTL)
	if err != nil {
		return nil, err
	}
	g.resources = cfg.ResourcePolicy
	e := &Engine{cfg: cfg, gateway: g, definitions: map[string]AgentDefinition{}, controllers: map[RunID]*controller{}, schedulerWake: make(chan struct{}, 1), schedulerStop: make(chan struct{}), schedulerDone: make(chan struct{}), rootContexts: map[RunID]context.Context{}}
	e.runErrors = map[RunID]error{}
	if !reflect.TypeOf(cfg.Store).Comparable() {
		return nil, fmt.Errorf("Store must have a comparable identity (normally a pointer)")
	}
	engineStoreOwners.Lock()
	if engineStoreOwners.stores[cfg.Store] {
		engineStoreOwners.Unlock()
		return nil, ErrBusy
	}
	if owner, ok := cfg.Store.(interface {
		Acquire() error
		Release()
	}); ok {
		if err := owner.Acquire(); err != nil {
			engineStoreOwners.Unlock()
			return nil, err
		}
	}
	engineStoreOwners.stores[cfg.Store] = true
	engineStoreOwners.Unlock()
	// The store adapter owns its lifetime execution lock. Recover only after it is acquired.
	if err = e.recover(context.Background()); err != nil {
		engineStoreOwners.Lock()
		delete(engineStoreOwners.stores, cfg.Store)
		engineStoreOwners.Unlock()
		if owner, ok := cfg.Store.(interface {
			Acquire() error
			Release()
		}); ok {
			owner.Release()
		}
		return nil, err
	}
	go e.schedulerLoop()
	return e, nil
}
func defKey(id, version string) string { return id + "\x00" + version }
func (e *Engine) validateDefinition(d AgentDefinition) error {
	if d.ID == "" || d.Version == "" || d.Model == "" {
		return fmt.Errorf("agent ID, version and model are required")
	}
	if err := d.DecisionAdmission.validate(); err != nil {
		return err
	}
	if d.SupervisionHistoryRecent < 0 {
		return fmt.Errorf("negative supervision history projection")
	}
	if d.DecisionAdmission.CheckNextRequest {
		headroom := d.Context.HeadroomTokens
		if headroom == 0 {
			headroom = DefaultContextPolicy().HeadroomTokens
		}
		if _, err := contextCapacity(e.cfg.ModelCapabilities[d.Model], e.cfg.ModelCapabilities[d.Model].MaxOutputTokens, headroom); err != nil {
			return fmt.Errorf("decision admission requires trusted capacity: %w", err)
		}
	}
	if e.cfg.Models[d.Model] == nil {
		return fmt.Errorf("missing model %q", d.Model)
	}
	if e.cfg.Strategies[d.Strategy] == nil {
		return fmt.Errorf("missing strategy %q", d.Strategy)
	}
	switch d.Supervision {
	case NoSupervision:
	case StrictSupervision, FinalSupervision:
		if e.cfg.Verifier == nil && e.cfg.Models[d.SupervisorModel] == nil {
			return fmt.Errorf("supervision requires independent model or verifier")
		}
		if d.SupervisorModel == d.Model {
			return fmt.Errorf("supervisor model registration must be independent")
		}
		if d.SupervisorModel != "" && e.cfg.Models[d.SupervisorModel] != nil && reflect.ValueOf(e.cfg.Models[d.SupervisorModel]).Kind() == reflect.Pointer && reflect.ValueOf(e.cfg.Models[d.Model]).Kind() == reflect.Pointer && reflect.ValueOf(e.cfg.Models[d.SupervisorModel]).Pointer() == reflect.ValueOf(e.cfg.Models[d.Model]).Pointer() {
			return fmt.Errorf("main and supervisor must not share a model client")
		}
	default:
		return fmt.Errorf("invalid supervision mode")
	}
	if resourcePresent(d.ResourceLimits) && (!json.Valid(d.ResourceLimits) || e.cfg.ResourcePolicy == nil) {
		return fault("capability", "resource restrictions require valid JSON and a host policy")
	}
	recoverable := map[ToolRef]bool{}
	for _, ref := range d.RecoverableFailures {
		if ref.Name == "" || ref.Version == "" {
			return fmt.Errorf("recoverable failure tool reference requires name and version")
		}
		if recoverable[ref] {
			return fmt.Errorf("duplicate recoverable failure reference %q/%q", ref.Name, ref.Version)
		}
		recoverable[ref] = true
	}
	for _, ref := range d.Tools {
		if recoverable[ref] {
			delete(recoverable, ref)
		}
	}
	for ref := range recoverable {
		return fmt.Errorf("recoverable failure tool %q/%q is not declared in the agent tools", ref.Name, ref.Version)
	}
	if d.Context.Enabled {
		if _, err := normalizeContextPolicy(d.Context, e.cfg.ModelCapabilities[d.Model]); err != nil {
			return err
		}
		compact := d.Context.CompressorModel
		if compact == "" {
			compact = d.Model
		}
		if d.Context.MicrocompactOnly {
			if e.cfg.Artifacts == nil {
				return fmt.Errorf("microcompact_only context requires an ArtifactStore")
			}
		} else {
			if e.cfg.Models[compact] == nil {
				return fmt.Errorf("missing compressor model %q", compact)
			}
			caps := e.cfg.ModelCapabilities[compact]
			if caps.ContextWindowTokens <= 0 || caps.MaxOutputTokens <= 0 || caps.ProtocolFingerprint == "" {
				return fmt.Errorf("compressor requires explicit model capabilities")
			}
			// A reasoning reserve is an explicit host promise that the
			// compressor can emit summary+reasoning in one response; if the
			// declared output cannot hold both, the reserve would be silently
			// clipped and the summary starved again — refuse up front. Without
			// a reserve the legacy behavior stands: the summary is simply
			// bounded by what the model emits (compactionOutputRoom caps it).
			if d.Context.ReasoningTokens > 0 {
				if need := int64(d.Context.MaxSummaryTokens) + int64(d.Context.ReasoningTokens); need > int64(caps.MaxOutputTokens) {
					return fmt.Errorf("context policy: max_summary_tokens+reasoning_tokens (%d) exceed compressor model %q output (%d); raise its MaxOutputTokens or lower the reserves", need, compact, caps.MaxOutputTokens)
				}
			}
		}
		if d.Context.RequireProtocolEstimator {
			for _, model := range []string{d.Model, compact} {
				if err := requireProtocolEstimator(e.cfg.TokenEstimator, model, e.cfg.ModelCapabilities[model].ProtocolFingerprint); err != nil {
					return err
				}
			}
		}
	}
	_, err := e.gateway.schemas(d)
	return err
}
func (e *Engine) Register(d AgentDefinition) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return ErrClosed
	}
	if d.Strategy == "" {
		d.Strategy = "react"
	}
	if d.Supervision == "" {
		d.Supervision = NoSupervision
	}
	if d.MaxCorrections == 0 {
		d.MaxCorrections = 3
	}
	if d.MaxCorrections < 0 {
		return fmt.Errorf("negative corrections")
	}
	var err error
	d.Delegation, err = normalizeDelegation(d.Delegation)
	if err != nil {
		return err
	}
	normalizedContext, contextErr := normalizeContextPolicy(d.Context, e.cfg.ModelCapabilities[d.Model])
	err = contextErr
	if err != nil {
		return err
	}
	if d.Context.Enabled {
		d.Context = normalizedContext
	}
	addRuntimeRefs(&d, e.cfg.Artifacts != nil)
	if err := e.validateDefinition(d); err != nil {
		return err
	}
	key := defKey(d.ID, d.Version)
	if old, ok := e.definitions[key]; ok {
		if !reflect.DeepEqual(old, d) {
			return ErrConflict
		}
		return nil
	}
	e.definitions[key] = clone(d)
	return nil
}

type Session struct {
	engine *Engine
	id     string
	scope  Scope
}

func (s *Session) ID() string { return s.id }
func (e *Engine) OpenSession(ctx context.Context, spec SessionSpec) (*Session, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	if spec.Scope.Namespace == "" || spec.Scope.Subject == "" {
		return nil, fmt.Errorf("authenticated scope is required")
	}
	if spec.ID == "" {
		spec.ID = e.cfg.IDs.NewID()
	}
	if _, ok := e.definitions[defKey(spec.AgentID, spec.AgentVersion)]; !ok {
		return nil, fmt.Errorf("agent definition not registered")
	}
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		if existing, ok := st.Sessions[spec.ID]; ok {
			if existing.Scope != spec.Scope || existing.AgentID != spec.AgentID || existing.AgentVersion != spec.AgentVersion {
				return ErrConflict
			}
			return nil
		}
		st.Sessions[spec.ID] = SessionRecord{ID: spec.ID, Scope: spec.Scope, AgentID: spec.AgentID, AgentVersion: spec.AgentVersion}
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return nil, err
	}
	return &Session{engine: e, id: spec.ID, scope: spec.Scope}, nil
}
func (s *Session) Snapshot(ctx context.Context) (SessionRecord, error) {
	st, err := s.engine.cfg.Store.Load(ctx)
	if err != nil {
		return SessionRecord{}, err
	}
	r, ok := st.Sessions[s.id]
	if !ok || r.Scope != s.scope {
		return SessionRecord{}, ErrNotFound
	}
	return r, nil
}
func normalizeBudget(b Budget) (Budget, error) {
	if b.ModelRequests < 0 || b.ToolOperations < 0 || b.Tokens < 0 || b.ActiveDuration < 0 || b.RequestTimeout < 0 || b.ToolTimeout < 0 {
		return b, fmt.Errorf("budget values must be nonnegative")
	}
	if b.ModelRequests == 0 {
		b.ModelRequests = 64
	}
	if b.ToolOperations == 0 {
		b.ToolOperations = 64
	}
	if b.ActiveDuration == 0 {
		b.ActiveDuration = 10 * time.Minute
	}
	if b.RequestTimeout == 0 {
		b.RequestTimeout = 30 * time.Second
	}
	if b.ToolTimeout == 0 {
		b.ToolTimeout = 30 * time.Second
	}
	return b, nil
}
func digest(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func (s *Session) Start(ctx context.Context, in Input) (*RunHandle, error) {
	e := s.engine
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if in.Goal == "" {
		return nil, fmt.Errorf("goal is required")
	}
	if len(in.Data) > 0 && !json.Valid(in.Data) {
		return nil, fmt.Errorf("invalid input JSON")
	}
	var err error
	in.Budget, err = normalizeBudget(in.Budget)
	if err != nil {
		return nil, err
	}
	if in.ID == "" {
		in.ID = e.cfg.IDs.NewID()
	}
	inputDigest := digest(in)
	var run Run
	duplicate := false
	err = e.cfg.Store.Update(ctx, func(st *State) error {
		session, ok := st.Sessions[s.id]
		if !ok || session.Scope != s.scope {
			return ErrNotFound
		}
		for _, r := range st.Runs {
			if r.SessionID == s.id && r.InputID == in.ID {
				if r.InputDigest != inputDigest {
					return ErrConflict
				}
				run = r
				duplicate = true
				return nil
			}
		}
		if session.ActiveRun != "" {
			return ErrBusy
		}
		def, ok := e.definitions[defKey(session.AgentID, session.AgentVersion)]
		if !ok {
			return ErrNotFound
		}
		run = Run{ID: RunID(e.cfg.IDs.NewID()), SessionID: s.id, InputID: in.ID, InputDigest: inputDigest, Scope: s.scope, Definition: clone(def), Goal: in.Goal, Input: clone(in.Data), State: Created, SegmentID: SegmentID(e.cfg.IDs.NewID()), Budget: in.Budget, Checklist: append([]string(nil), def.Acceptance...), ChecklistVersion: 1, CreatedAt: e.cfg.Clock.Now(), UpdatedAt: e.cfg.Clock.Now(), Result: Result{Completeness: "partial", Verification: "unverified"}}
		run.Messages = append(clone(session.Messages), Message{Role: "user", Text: in.Goal, JSON: clone(in.Data), Pinned: true, Origin: "host_input"})
		if err := transition(&run, Running); err != nil {
			return err
		}
		run.RootRunID = run.ID
		run.ExecutionEpoch = 1
		run.Grant = e.rootGrant(run)
		run.GrantID = run.Grant.ID
		roles, err := e.freezeRoles(run.Definition)
		if err != nil {
			return err
		}
		run.Roles = roles
		ensureMessageIDs(&run)
		if err := checkHistoryLimits(*st, run, e.cfg.Limits); err != nil {
			return err
		}
		run.Checkpoint = 1
		st.Runs[run.ID] = run
		st.Grants[run.GrantID] = clone(run.Grant)
		st.Trees[run.ID] = TreeControl{RootRunID: run.ID, Version: 1}
		initBudgetAccount(st, run, e.cfg.Clock.Now())
		session.ActiveRun = run.ID
		st.Sessions[s.id] = session
		appendEvent(st, run, "run_started", "", e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return nil, err
	}
	if duplicate {
		return e.handleLocked(run.ID, run.SegmentID), nil
	}
	e.rootCtxMu.Lock()
	e.rootContexts[run.ID] = ctx
	e.rootCtxMu.Unlock()
	return e.launchLocked(ctx, run), nil
}
func (s *Session) Run(ctx context.Context, in Input) (Boundary, error) {
	h, err := s.Start(ctx, in)
	if err != nil {
		return Boundary{}, err
	}
	return h.AwaitBoundary(ctx)
}
func (e *Engine) launchLocked(ctx context.Context, r Run) *RunHandle {
	c := newController(e, ctx, r)
	delete(e.runErrors, r.ID)
	e.controllers[r.ID] = c
	h := &RunHandle{engine: e, runID: r.ID, segment: r.SegmentID, controller: c}
	go c.loop()
	e.notifyScheduler()
	return h
}
func (e *Engine) handleLocked(id RunID, segment SegmentID) *RunHandle {
	h := &RunHandle{engine: e, runID: id, segment: segment}
	if c := e.controllers[id]; c != nil && c.segment == segment {
		h.controller = c
	}
	return h
}
func (e *Engine) Inspect(ctx context.Context, id RunID, scope Scope) (Run, error) {
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return Run{}, err
	}
	r, ok := st.Runs[id]
	if !ok || r.Scope != scope {
		return Run{}, ErrNotFound
	}
	return r, nil
}
func (e *Engine) Signal(ctx context.Context, id RunID, sig Signal) (*RunHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	if sig.ID == "" || sig.RequestID == "" || sig.Scope.Subject == "" || sig.Scope.Namespace == "" {
		return nil, fmt.Errorf("signal ID, request ID and authenticated scope required")
	}
	if sig.Resolution != nil && len(sig.Resolution.JSON) > 0 && !json.Valid(sig.Resolution.JSON) {
		return nil, fault("protocol", "reconciliation result must contain valid JSON")
	}
	var run Run
	var receipt SignalReceipt
	resumedChildren := []RunID{}
	duplicate := false
	err := e.cfg.Store.Update(ctx, func(st *State) error {
		r, ok := st.Runs[id]
		if !ok || r.Scope != sig.Scope {
			return ErrNotFound
		}
		key := string(id) + "/" + sig.ID
		if old, ok := st.Signals[key]; ok {
			if !reflect.DeepEqual(old.Signal, sig) {
				return ErrConflict
			}
			receipt = old
			duplicate = true
			return nil
		}
		if st.Trees[rootID(r)].RecoveryHold {
			return fault("recovery_hold", "call ResumeTree before resuming a recovered tree")
		}
		if sig.TreeVersion != 0 && sig.TreeVersion != st.Trees[rootID(r)].Version {
			return ErrConflict
		}
		if r.State != Suspended || r.Pending == nil || r.Pending.ID != sig.RequestID || r.Checkpoint != sig.Checkpoint {
			return ErrConflict
		}

		if err := e.validateDefinition(r.Definition); err != nil {
			return err
		}
		now := e.cfg.Clock.Now()
		if !sig.ExpiresAt.IsZero() && !now.Before(sig.ExpiresAt) {
			return ErrSignalExpired
		}
		if !r.Pending.ExpiresAt.IsZero() && !now.Before(r.Pending.ExpiresAt) {
			return ErrSignalExpired
		}
		switch sig.Kind {
		case SignalApprove, SignalReject:
			if r.Pending.Kind != ReasonApproval {
				return ErrConflict
			}
			op, ok := st.Operations[r.Pending.OperationID]
			if !ok {
				return ErrNotFound
			}
			if sig.Kind == SignalApprove {
				op.Approval = &Approval{ApprovalV02: ApprovalV02{GrantID: op.GrantID, PolicyRevision: op.Authorization.PolicyRevision, ResourceDigest: digest(op.Resources)}, RequestID: sig.RequestID, Subject: sig.Scope.Subject, Scope: sig.Scope, Tool: op.Tool, Digest: op.Digest, OperationID: op.ID, ExpiresAt: r.Pending.ExpiresAt, Basis: sig.Text}
			} else {
				op.State = Denied
				op.Result = ToolResult{Error: fault("denied", "approval rejected by host")}
			}
			st.Operations[op.ID] = op
		case SignalInput:
			if r.Pending.Kind != ReasonInput {
				return ErrConflict
			}
			if sig.Text == "" {
				return fmt.Errorf("input signal requires text")
			}
			discardQueuedCalls(&r, "human input superseded the unexecuted plan")
			r.Messages = append(r.Messages, Message{Role: "user", Text: sig.Text, Pinned: true, Origin: "host_input"})
		case SignalContinue:
			if r.Pending.Kind == ReasonApproval || r.Pending.Kind == ReasonInput {
				return ErrConflict
			}
		case SignalReconcile:
			if r.Pending.Kind != ReasonReconcile || sig.OperationID != r.Pending.OperationID || sig.Resolution == nil || sig.Resolution.Unknown {
				return ErrConflict
			}
			op, ok := st.Operations[sig.OperationID]
			if !ok || op.State != Unknown || op.RunID != r.ID || op.Scope != r.Scope {
				return ErrConflict
			}
			resolution := clone(*sig.Resolution)
			if err := validateToolResult(&resolution, r.Scope); err != nil {
				return err
			}
			op.Result = resolution
			for _, a := range resolution.Artifacts {
				st.Artifacts[a.ID] = a
			}
			if op.Result.Error != nil {
				op.State = FailedKnown
			} else {
				op.State = Succeeded
			}
			op.UpdatedAt = now
			st.Operations[op.ID] = op
			appendEvent(st, r, "operation_reconciled", "authenticated host resolution", e.cfg.Clock, op.ID, "")
		default:
			return fmt.Errorf("invalid signal kind")
		}
		previousReason := r.Reason
		delete(st.StopIntents, r.ID)
		if sig.Kind == SignalContinue && previousReason == ReasonContext {
			// An authenticated host that inspected a context suspension and
			// explicitly continues asserts the cause was repaired. Lift the
			// failure cooldown so this resume really retries context repair:
			// the unchanged history would otherwise reproduce the same source
			// digest and re-suspend on the same request without one attempt.
			// The per-run summary request budget is not replenished here.
			r.CompactionFailures = 0
			r.CompactionSkipDigest = ""
			// The same for a decision the admission kept rejecting: the limit
			// counts consecutive rejections, and a host that continues the run
			// after the limit was reached asks for one more bounded round.
			// Without this the next attempt re-suspended on the very first
			// decision and the tree only ever waited for the wall clock.
			r.AdmissionRetryCount = 0
			r.AdmissionFeedback = ""
		}
		if sig.Kind == SignalContinue && previousReason == ReasonPause {
			for cid, child := range st.Runs {
				if cid != r.ID && descendant(*st, cid, r.ID) && child.State == Suspended && child.Reason == ReasonPause {
					child.SegmentID = SegmentID(e.cfg.IDs.NewID())
					child.ExecutionEpoch++
					child.Pending = nil
					child.Reason = ""
					child.Checkpoint++
					if _, waiting := st.Waits[cid]; waiting {
						child.State = Waiting
					} else {
						child.State = Created
					}
					st.Runs[cid] = child
					delete(st.StopIntents, cid)
					resumedChildren = append(resumedChildren, cid)
				}
			}
		}
		r.ExecutionEpoch++
		r.SegmentID = SegmentID(e.cfg.IDs.NewID())
		if err := transition(&r, Running); err != nil {
			return err
		}
		r.Pending = nil
		r.Reason = ""
		r.Checkpoint++
		r.UpdatedAt = now
		ensureMessageIDs(&r)
		st.Runs[id] = r
		budgetRefreshActivity(st, now)
		run = r
		receipt = SignalReceipt{RunID: id, Signal: clone(sig), SegmentID: r.SegmentID}
		st.Signals[key] = receipt
		appendEvent(st, r, "run_resumed", string(sig.Kind), e.cfg.Clock, "", "")
		return checkStateBytes(*st, e.cfg.Limits)
	})
	if err != nil {
		return nil, err
	}
	if duplicate {
		return e.handleLocked(id, receipt.SegmentID), nil
	}
	e.rootCtxMu.Lock()
	e.rootContexts[run.ID] = ctx
	e.rootCtxMu.Unlock()
	for _, cid := range resumedChildren {
		e.rootContexts[cid] = ctx
	}
	e.notifyScheduler()
	return e.launchLocked(ctx, run), nil
}

// RequestPause stops new dispatches, cooperatively cancels in-flight I/O and
// suspends only after local execution is settled. Cancellation is not rollback.
func (e *Engine) RequestPause(ctx context.Context, id RunID) error {
	return e.control(ctx, id, "pause")
}
func (e *Engine) RequestCancel(ctx context.Context, id RunID) error {
	return e.control(ctx, id, "cancel")
}
func (e *Engine) control(ctx context.Context, id RunID, kind string) error {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if err := e.persistTreeStop(ctx, id, kind); err != nil {
		return err
	}
	e.mu.Lock()
	c := e.controllers[id]
	e.mu.Unlock()
	if c != nil {
		if err := c.control(ctx, kind); err != nil && err != ErrClosed {
			return err
		}
	}
	return e.schedule()
}
func (e *Engine) Close(ctx context.Context) error {
	err := e.closeTrees(ctx)
	e.notifyObserverErrors()
	return err
}
func (e *Engine) recover(ctx context.Context) error {
	return e.cfg.Store.Update(ctx, func(st *State) error {
		if err := UpgradeState(st); err != nil {
			return err
		}
		for id, r := range st.Runs {
			if r.GrantID == "" {
				r.Grant = e.rootGrant(r)
				r.GrantID = r.Grant.ID
				st.Grants[r.GrantID] = r.Grant
				st.Runs[id] = r
				for _, oid := range r.Operations {
					op := st.Operations[oid]
					op.OperationV02 = OperationV02{RootRunID: rootID(r), ParentRunID: r.ParentRunID, Agent: AgentRef{r.Definition.ID, r.Definition.Version}, GrantID: r.GrantID, Kind: ExternalOperation, Resources: clone(r.Grant.Resources)}
					if op.Approval != nil {
						op.Approval.ApprovalV02 = ApprovalV02{GrantID: op.GrantID, PolicyRevision: op.Authorization.PolicyRevision, ResourceDigest: digest(op.Resources)}
					}
					st.Operations[oid] = op
				}
			}
			if !r.State.Terminal() && (r.Definition.Delegation.Enabled || r.ParentRunID != "") {
				tree := st.Trees[rootID(r)]
				tree.RecoveryHold = true
				tree.Version++
				st.Trees[rootID(r)] = tree
			}
		}
		// Runs already parked by the scheduler watchdog (actor lost) carry no
		// boundary from the failed settlement; rebuild their durable
		// observation boundary here so a reopened engine can observe the
		// parked state through the same handle instead of timing out.
		for _, r := range st.Runs {
			if r.State != Suspended || (r.Reason != ReasonRecovery && r.Reason != ReasonReconcile) || r.Pending == nil {
				continue
			}
			if _, ok := st.Boundaries[r.SegmentID]; !ok {
				st.Boundaries[r.SegmentID] = Boundary{Run: clone(r), SegmentID: r.SegmentID}
			}
		}
		for id, r := range st.Runs {
			if r.State != Running && r.State != Created && r.State != Waiting && r.State != Cancelling {
				continue
			}
			reason := ReasonRecovery
			opID, err := e.classifyInterruptedIO(st, &r)
			if err != nil {
				return err
			}
			if opID != "" {
				reason = ReasonReconcile
			}
			r.State = Suspended
			r.Reason = reason
			r.Checkpoint++
			r.UpdatedAt = e.cfg.Clock.Now()
			r.Pending = &PendingRequest{ID: e.cfg.IDs.NewID(), Kind: reason, OperationID: opID, Prompt: "execution interrupted; inspect ledger before continuing"}
			st.Runs[id] = r
			st.Boundaries[r.SegmentID] = Boundary{Run: clone(r), SegmentID: r.SegmentID}
			appendEvent(st, r, "run_recovered", string(reason), e.cfg.Clock, opID, "")
		}
		budgetRefreshActivity(st, e.cfg.Clock.Now())
		return checkStateBytes(*st, e.cfg.Limits)
	})
}

type RunHandle struct {
	engine     *Engine
	runID      RunID
	segment    SegmentID
	controller *controller
}

func (h *RunHandle) RunID() RunID         { return h.runID }
func (h *RunHandle) SegmentID() SegmentID { return h.segment }
func (h *RunHandle) AwaitBoundary(ctx context.Context) (Boundary, error) {
	return h.awaitBoundary(ctx)
}
