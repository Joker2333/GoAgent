package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
)

// UnitSnapshot is a point-in-time diagnostic of one agent unit, whether it is a
// root or child. Run.Queue and Run.VerificationQueue contain its unexecuted plan.
// Boundary, when present, belongs to Run's CURRENT segment, not an old handle.
// ActiveRequests contains this unit's in-flight model requests; UnknownOperations
// contains its unresolved tool effects. Budgets is ordered from this unit to the
// root, and each account meters that account's entire subtree. Counters and active
// duration are persisted observations, not a live clock projection.
//
// HostActions is advisory, not authorization or an instruction to auto-resume.
// Its entry-point names are approve, reject, provide_input, reconcile, resume_tree,
// inspect, and continue. In particular, budget/context failures require inspection
// and repair; Continue does not replenish budgets or resolve unknown effects.
// All returned slices, maps, pointers and JSON are detached copies. Inspection
// neither acknowledges inbox messages nor approves, resumes, or dispatches work.
type UnitSnapshot struct {
	Run               Run                 `json:"run"`
	Boundary          *Boundary           `json:"boundary,omitempty"`
	ActiveRequests    []RequestRecord     `json:"active_requests,omitempty"`
	UnknownOperations []Operation         `json:"unknown_operations,omitempty"`
	Wait              *WaitRecord         `json:"wait,omitempty"`
	Inbox             []AgentMessage      `json:"inbox,omitempty"`
	HostCommands      []HostCommandRecord `json:"host_commands,omitempty"`
	Budgets           []BudgetAccount     `json:"budgets,omitempty"`
	TreeVersion       uint64              `json:"tree_version"`
	RecoveryHold      bool                `json:"recovery_hold"`
	HostActions       []string            `json:"host_actions,omitempty"`
}

// InspectUnit reads one consistent store snapshot, with an explicit authenticated
// scope. It works identically for root and child RunIDs and does not inspect or
// wake descendants. Use InspectTree when the whole tree is needed.
func (e *Engine) InspectUnit(ctx context.Context, id RunID, scope Scope) (UnitSnapshot, error) {
	if e == nil || scope.Namespace == "" || scope.Subject == "" {
		return UnitSnapshot{}, ErrNotFound
	}
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return UnitSnapshot{}, err
	}
	r, ok := st.Runs[id]
	if !ok || r.Scope != scope {
		return UnitSnapshot{}, ErrNotFound
	}
	out := UnitSnapshot{Run: r}
	if b, ok := st.Boundaries[r.SegmentID]; ok {
		if b.Run.ID != id || b.Run.Scope != scope || b.SegmentID != r.SegmentID {
			return UnitSnapshot{}, ErrNotFound
		}
		out.Boundary = &b
	}
	for _, rid := range r.RequestIDs {
		if req, ok := st.Requests[rid]; ok && req.Status == "in_flight" {
			if req.Request.RunID != id {
				return UnitSnapshot{}, ErrConflict
			}
			out.ActiveRequests = append(out.ActiveRequests, req)
		}
	}
	for _, oid := range r.Operations {
		if op, ok := st.Operations[oid]; ok && op.State == Unknown {
			if op.RunID != id || op.Scope != scope {
				return UnitSnapshot{}, ErrNotFound
			}
			out.UnknownOperations = append(out.UnknownOperations, op)
		}
	}
	if w, ok := st.Waits[id]; ok {
		out.Wait = &w
	}
	out.Inbox = st.Inboxes[id]
	out.HostCommands = st.HostCommands[id]
	path, err := budgetPath(&st, r)
	if err != nil {
		return UnitSnapshot{}, err
	}
	for _, node := range path {
		if node.Scope != scope {
			return UnitSnapshot{}, ErrNotFound
		}
		if account, ok := st.BudgetAccounts[node.ID]; ok {
			out.Budgets = append(out.Budgets, account)
		}
	}
	tree := st.Trees[rootID(r)]
	out.TreeVersion, out.RecoveryHold = tree.Version, tree.RecoveryHold
	if tree.RecoveryHold {
		out.HostActions = append(out.HostActions, "resume_tree")
	}
	if r.State == Suspended && r.Pending != nil {
		switch r.Pending.Kind {
		case ReasonApproval:
			out.HostActions = append(out.HostActions, "approve", "reject")
		case ReasonInput:
			out.HostActions = append(out.HostActions, "provide_input")
		case ReasonReconcile:
			out.HostActions = append(out.HostActions, "reconcile")
		default:
			out.HostActions = append(out.HostActions, "inspect")
			if !tree.RecoveryHold && len(out.UnknownOperations) == 0 {
				out.HostActions = append(out.HostActions, "continue")
			}
		}
	}
	return clone(out), nil
}

// OpenRun obtains an observer handle for the unit's current segment after a
// scope check. It works for roots, children and recovered runs; it does not launch
// a controller, acknowledge messages, or clear recovery holds. Keep this handle
// for stable-ID signal retries. Subsequent helpers still require explicit scope.
func (e *Engine) OpenRun(ctx context.Context, id RunID, scope Scope) (*RunHandle, error) {
	if e == nil || scope.Namespace == "" || scope.Subject == "" {
		return nil, ErrNotFound
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, ErrClosed
	}
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	r, ok := st.Runs[id]
	if !ok || r.Scope != scope {
		return nil, ErrNotFound
	}
	return e.handleLocked(id, r.SegmentID), nil
}

// Snapshot observes the CURRENT unit, even when h is an old segment handle.
// AwaitBoundary remains the segment-bound observer. Scope is intentionally
// explicit: a RunID/handle alone must not infer host identity from stored state.
func (h *RunHandle) Snapshot(ctx context.Context, scope Scope) (UnitSnapshot, error) {
	if h == nil || h.engine == nil {
		return UnitSnapshot{}, ErrNotFound
	}
	return h.engine.InspectUnit(ctx, h.runID, scope)
}

// Approve approves only the approval Pending saved for h's segment. The host must
// supply its authenticated scope, a stable signalID for retries, and audit basis.
// Boundary must be the boundary actually presented to the host, obtained from
// AwaitBoundary or AwaitTreeBoundary. Never replace it with a fresh Snapshot to
// retry a host decision. It cannot stand in for human input or reconciliation.
func (h *RunHandle) Approve(ctx context.Context, scope Scope, boundary Boundary, signalID, basis string) (*RunHandle, error) {
	return h.signalPending(ctx, scope, boundary, signalID, SignalApprove, basis, nil)
}

// Reject rejects only the approval Pending saved for h's segment.
func (h *RunHandle) Reject(ctx context.Context, scope Scope, boundary Boundary, signalID, basis string) (*RunHandle, error) {
	return h.signalPending(ctx, scope, boundary, signalID, SignalReject, basis, nil)
}

// ProvideInput answers only the input Pending saved for h's segment. It is not an
// inbox send/ACK, approval, or reconciliation. Text must be nonempty.
func (h *RunHandle) ProvideInput(ctx context.Context, scope Scope, boundary Boundary, signalID, text string) (*RunHandle, error) {
	return h.signalPending(ctx, scope, boundary, signalID, SignalInput, text, nil)
}

// Continue resumes a non-input, non-approval suspension for h's segment. It never
// clears a recovery hold, changes a budget, or resolves an Unknown operation.
// Inspect and repair the cause first. Use Reconcile for unknown effects.
func (h *RunHandle) Continue(ctx context.Context, scope Scope, boundary Boundary, signalID string) (*RunHandle, error) {
	return h.signalPending(ctx, scope, boundary, signalID, SignalContinue, "", nil)
}

// Reconcile supplies a known host-observed result for exactly the operation named
// by the reconciliation Pending saved for h's segment. It does not retry a tool.
// A result with Unknown=true is rejected; failed-known results use Result.Error.
func (h *RunHandle) Reconcile(ctx context.Context, scope Scope, boundary Boundary, signalID string, result ToolResult) (*RunHandle, error) {
	return h.signalPending(ctx, scope, boundary, signalID, SignalReconcile, "", &result)
}

func (h *RunHandle) signalPending(ctx context.Context, scope Scope, b Boundary, signalID string, kind SignalKind, text string, result *ToolResult) (*RunHandle, error) {
	if h == nil || h.engine == nil || scope.Namespace == "" || scope.Subject == "" {
		return nil, ErrNotFound
	}
	if signalID == "" {
		return nil, fmt.Errorf("stable signal ID is required")
	}
	st, err := h.engine.cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	r, ok := st.Runs[h.runID]
	if !ok || r.Scope != scope {
		return nil, ErrNotFound
	}
	if b.Run.ID != h.runID || b.Run.Scope != scope || b.SegmentID != h.segment || b.Run.SegmentID != h.segment {
		return nil, ErrNotFound
	}
	// Bind the host's explicit displayed boundary to the original saved Pending,
	// never to the latest Run. Keeping that boundary and ID makes retries stable.
	saved, ok := st.Boundaries[h.segment]
	if !ok || saved.Run.ID != h.runID || saved.Run.Scope != scope {
		return nil, ErrConflict
	}
	if saved.Run.Checkpoint != b.Run.Checkpoint || saved.Run.State != b.Run.State || !reflect.DeepEqual(saved.Run.Pending, b.Run.Pending) {
		return nil, ErrConflict
	}
	p := b.Run.Pending
	if b.Run.State != Suspended || p == nil || b.Run.Reason != p.Kind || saved.Run.Reason != b.Run.Reason {
		return nil, ErrConflict
	}
	sig := Signal{ID: signalID, RequestID: p.ID, Checkpoint: b.Run.Checkpoint, Scope: scope, Kind: kind, Text: text, ExpiresAt: p.ExpiresAt}
	switch kind {
	case SignalApprove, SignalReject:
		if p.Kind != ReasonApproval {
			return nil, ErrConflict
		}
	case SignalInput:
		if p.Kind != ReasonInput {
			return nil, ErrConflict
		}
		if text == "" {
			return nil, fmt.Errorf("input signal requires text")
		}
	case SignalContinue:
		if p.Kind == ReasonApproval || p.Kind == ReasonInput || p.Kind == ReasonReconcile {
			return nil, ErrConflict
		}
		if _, duplicate := st.Signals[string(h.runID)+"/"+signalID]; !duplicate {
			for _, oid := range saved.Run.Operations {
				if st.Operations[oid].State == Unknown {
					return nil, ErrConflict
				}
			}
		}
	case SignalReconcile:
		if p.Kind != ReasonReconcile || p.OperationID == "" || result == nil || result.Unknown {
			return nil, ErrConflict
		}
		sig.OperationID = p.OperationID
		sig.Resolution = result // Signal validates JSON before making its own copy.
	default:
		return nil, ErrConflict
	}
	// The original runtime remains responsible for atomic scope/checkpoint,
	// expiry, receipt identity, recovery-hold, authorization and effect checks.
	// TreeVersion is deliberately omitted, so retry identity does not change
	// when other units advance the tree; a recovery hold is still enforced.
	return h.engine.Signal(ctx, h.runID, sig)
}

// ValidateAgent preflights a prospective definition with Register's defaults,
// current model/tool/strategy registrations, and all registered reachable roles.
// It does not register it, create a session/run, call a model, invoke authorization,
// or reserve budget. Register all referenced roles before calling this method.
// Capacity checks validate configuration, not whether future evidence will fit.
func (e *Engine) ValidateAgent(d AgentDefinition) error {
	if e == nil {
		return ErrClosed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return ErrClosed
	}
	return e.validateAgentUsability(d)
}

// ValidateRegistry preflights every registered definition and its role closure.
// Errors are joined in stable agent-key order. Like ValidateAgent, it is read-only
// and optional; it neither changes default permissions nor replaces Start checks.
func (e *Engine) ValidateRegistry() error {
	if e == nil {
		return ErrClosed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return ErrClosed
	}
	keys := make([]string, 0, len(e.definitions))
	for key := range e.definitions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var errs []error
	for _, key := range keys {
		if err := e.validateAgentUsability(e.definitions[key]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) validateAgentUsability(d AgentDefinition) error {
	normalized, err := e.normalizeAgentUsability(d)
	if err != nil {
		return fmt.Errorf("agent %s@%s: %w", d.ID, d.Version, err)
	}
	if err := e.validateCapacityUsability(normalized); err != nil {
		return fmt.Errorf("agent %s@%s: %w", d.ID, d.Version, err)
	}
	roles, err := e.freezeRoles(normalized)
	if err != nil {
		return fmt.Errorf("agent %s@%s: %w", d.ID, d.Version, err)
	}
	keys := make([]string, 0, len(roles))
	for key := range roles {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		role := roles[key]
		role, err = e.normalizeAgentUsability(role)
		if err == nil {
			err = e.validateCapacityUsability(role)
		}
		if err != nil {
			return fmt.Errorf("agent %s@%s role %s@%s: %w", d.ID, d.Version, role.ID, role.Version, err)
		}
	}
	return nil
}

func (e *Engine) normalizeAgentUsability(d AgentDefinition) (AgentDefinition, error) {
	// Copy the slices normalization may append to. Do not JSON-clone before
	// validation: malformed ResourceLimits must return an error, not panic.
	d.Tools = append([]ToolRef(nil), d.Tools...)
	d.Delegation.AllowedRoles = append([]AgentRef(nil), d.Delegation.AllowedRoles...)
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
		return d, fmt.Errorf("negative corrections")
	}
	var err error
	d.Delegation, err = normalizeDelegation(d.Delegation)
	if err != nil {
		return d, err
	}
	p, err := normalizeContextPolicy(d.Context, e.cfg.ModelCapabilities[d.Model])
	if err != nil {
		return d, err
	}
	if d.Context.Enabled {
		d.Context = p
	}
	addRuntimeRefs(&d, e.cfg.Artifacts != nil)
	if gatewayNil(e.cfg.Models[d.Model]) {
		return d, fmt.Errorf("missing or nil model %q", d.Model)
	}
	if gatewayNil(e.cfg.Strategies[d.Strategy]) {
		return d, fmt.Errorf("missing or nil strategy %q", d.Strategy)
	}
	if err := e.validateDefinition(d); err != nil {
		return d, err
	}
	return d, nil
}

func (e *Engine) validateCapacityUsability(d AgentDefinition) error {
	if d.Context.Enabled && !d.Context.MicrocompactOnly {
		// microcompact_only never talks to a compressor model, so its capacity
		// and registration are not required (validateDefinition checks the
		// ArtifactStore instead).
		model := d.Context.CompressorModel
		if model == "" {
			model = d.Model
		}
		if gatewayNil(e.cfg.Models[model]) {
			return fmt.Errorf("missing or nil compressor model %q", model)
		}
		if _, err := contextCapacity(e.cfg.ModelCapabilities[model], d.Context.MaxSummaryTokens, d.Context.HeadroomTokens); err != nil {
			return fmt.Errorf("compressor %q capacity: %w", model, err)
		}
	}
	if d.Supervision != StrictSupervision && d.Supervision != FinalSupervision {
		return nil
	}
	if e.cfg.Verifier != nil {
		if gatewayNil(e.cfg.Verifier) {
			return fmt.Errorf("nil verifier registration")
		}
		return nil // The runtime uses a host verifier instead of a model here.
	}
	if gatewayNil(e.cfg.Models[d.SupervisorModel]) {
		return fmt.Errorf("missing or nil supervisor model %q", d.SupervisorModel)
	}
	caps := e.cfg.ModelCapabilities[d.SupervisorModel]
	// Preserve v1's opt-out: absent metadata is allowed only without context
	// management. The runtime requires capacity for an explicit supervisor window.
	if d.Context.Enabled || caps.ContextWindowTokens > 0 {
		headroom := d.Context.HeadroomTokens
		if headroom == 0 {
			headroom = DefaultContextPolicy().HeadroomTokens
		}
		output := caps.MaxOutputTokens
		if output == 0 {
			output = 512
		}
		if _, err := contextCapacity(caps, output, headroom); err != nil {
			return fmt.Errorf("supervisor %q capacity: %w", d.SupervisorModel, err)
		}
	}
	return nil
}
