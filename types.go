// Package agent provides a trusted, embeddable agent runtime. Models and
// strategies propose decisions; only the runtime dispatches tools.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

type RunID string
type SegmentID string
type OperationID string
type RequestID string
type Cursor uint64

type RunState string

const (
	Created    RunState = "created"
	Running    RunState = "running"
	Suspended  RunState = "suspended"
	Cancelling RunState = "cancelling"
	Completed  RunState = "completed"
	Failed     RunState = "failed"
	Cancelled  RunState = "cancelled"
)

func (s RunState) Terminal() bool { return s == Completed || s == Failed || s == Cancelled }

type StopReason string

const (
	ReasonApproval     StopReason = "awaiting_approval"
	ReasonInput        StopReason = "need_input"
	ReasonReconcile    StopReason = "reconciliation_required"
	ReasonBudget       StopReason = "budget_exhausted"
	ReasonProvider     StopReason = "provider_error"
	ReasonProtocol     StopReason = "protocol_error"
	ReasonTool         StopReason = "tool_error"
	ReasonDenied       StopReason = "denied"
	ReasonSupervisor   StopReason = "supervisor_unavailable"
	ReasonNoProgress   StopReason = "no_progress"
	ReasonUnachievable StopReason = "unachievable"
	ReasonPause        StopReason = "human_pause"
	ReasonCancel       StopReason = "cancelled"
	ReasonRecovery     StopReason = "crash_recovery"
)

type RuntimeError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	// Partial carries the text already emitted when a response was cut off by
	// the output token limit (finish_reason=length). Not serialized: receipts
	// keep comparing on Code/Message; the field exists so a host can stitch a
	// continuation instead of regenerating from scratch. Empty otherwise.
	Partial string `json:"-"`
}

func (e *RuntimeError) Error() string      { return e.Code + ": " + e.Message }
func fault(code, msg string) *RuntimeError { return &RuntimeError{Code: code, Message: msg} }

var (
	ErrBusy             = errors.New("session already has an active run")
	ErrNotFound         = errors.New("not found")
	ErrConflict         = errors.New("checkpoint or identity conflict")
	ErrClosed           = errors.New("engine closed")
	ErrSignalExpired    = errors.New("signal or approval expired")
	ErrCursorExpired    = errors.New("cursor expired")
	ErrStreamIncomplete = errors.New("model stream did not complete")
)

type Scope struct {
	Namespace string `json:"namespace"`
	Subject   string `json:"subject"`
}
type SessionSpec struct {
	ID           string
	Scope        Scope
	AgentID      string
	AgentVersion string
}
type SessionRecord struct {
	ID           string    `json:"id"`
	Scope        Scope     `json:"scope"`
	AgentID      string    `json:"agent_id"`
	AgentVersion string    `json:"agent_version"`
	ActiveRun    RunID     `json:"active_run,omitempty"`
	Messages     []Message `json:"messages"`
	Usage        Usage     `json:"usage"`
}
type ToolRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}
type SupervisionMode string

const (
	NoSupervision     SupervisionMode = "none"
	StrictSupervision SupervisionMode = "strict"
	FinalSupervision  SupervisionMode = "final"
)

type AgentDefinition struct {
	AgentDefinitionV02
	ID                       string                  `json:"id"`
	Version                  string                  `json:"version"`
	Instructions             string                  `json:"instructions"`
	Model                    string                  `json:"model"`
	SupervisorModel          string                  `json:"supervisor_model,omitempty"`
	Strategy                 string                  `json:"strategy"`
	Tools                    []ToolRef               `json:"tools"`
	Supervision              SupervisionMode         `json:"supervision"`
	Acceptance               []string                `json:"acceptance"`
	MaxCorrections           int                     `json:"max_corrections"`
	DecisionAdmission        DecisionAdmissionPolicy `json:"decision_admission,omitempty"`
	SupervisionHistoryRecent int                     `json:"supervision_history_recent,omitempty"`
}
type Budget struct {
	ModelRequests  int           `json:"model_requests"`
	ToolOperations int           `json:"tool_operations"`
	Tokens         int64         `json:"tokens"`
	ActiveDuration time.Duration `json:"active_duration"`
	Deadline       time.Time     `json:"deadline"`
	RequestTimeout time.Duration `json:"request_timeout"`
	ToolTimeout    time.Duration `json:"tool_timeout"`
	// WrapUpBefore requests a soft cut before the time budget ends: once the
	// remaining active duration / deadline is within this window, the next
	// model request carries a "wrap up now" notice, and that one decision is
	// the last — any tool calls it proposes are recorded as not_executed and
	// the run completes with the model's final text (Completeness=partial).
	// Zero keeps the hard cut (suspend/cancel at exhaustion) unchanged.
	WrapUpBefore time.Duration `json:"wrap_up_before,omitempty"`
}
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Unknown      bool  `json:"unknown"`
}

func (u Usage) Tokens() int64 { return u.InputTokens + u.OutputTokens }

type Counters struct {
	ModelRequests  int           `json:"model_requests"`
	ToolOperations int           `json:"tool_operations"`
	Usage          Usage         `json:"usage"`
	ActiveDuration time.Duration `json:"active_duration"`
}
type Input struct {
	ID     string
	Goal   string
	Data   json.RawMessage
	Budget Budget
}
type Message struct {
	ID          MessageID       `json:"id,omitempty"`
	Origin      string          `json:"origin,omitempty"`
	Pinned      bool            `json:"pinned,omitempty"`
	Role        string          `json:"role"`
	Text        string          `json:"text,omitempty"`
	JSON        json.RawMessage `json:"json,omitempty"`
	ToolCalls   []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID  string          `json:"tool_call_id,omitempty"`
	OperationID OperationID     `json:"operation_id,omitempty"`
	Artifacts   []Artifact      `json:"artifacts,omitempty"`
}
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}
type ToolSchema struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// StepSnapshot binds a sampling step to its frozen goal, checklist and authority.
// It is descriptive kernel metadata, never a grant supplied by a model.
type StepSnapshot struct {
	ExecutionEpoch   uint64   `json:"execution_epoch"`
	Checkpoint       uint64   `json:"checkpoint"`
	Goal             string   `json:"goal"`
	Checklist        []string `json:"checklist"`
	ChecklistVersion int      `json:"checklist_version"`
	GrantDigest      string   `json:"grant_digest"`
}

type ModelRequest struct {
	// WrapUp marks the host-announced final decision (Budget.WrapUpBefore).
	// The strategy must treat this request as final: tool calls are recorded
	// as not_executed instead of dispatched.
	WrapUp   bool          `json:"wrap_up,omitempty"`
	Snapshot *StepSnapshot `json:"step_snapshot,omitempty"`
	RequestV02
	ID              RequestID    `json:"id"`
	AttemptID       string       `json:"attempt_id"`
	RunID           RunID        `json:"run_id"`
	SegmentID       SegmentID    `json:"segment_id"`
	Model           string       `json:"model"`
	Purpose         string       `json:"purpose"`
	Instructions    string       `json:"instructions"`
	Messages        []Message    `json:"messages"`
	Tools           []ToolSchema `json:"tools"`
	MaxOutputTokens int          `json:"max_output_tokens"`
}
type ModelDelta struct{ Text string }
type ModelResponse struct {
	Text              string          `json:"text"`
	JSON              json.RawMessage `json:"json,omitempty"`
	Calls             []ToolCall      `json:"calls,omitempty"`
	Usage             Usage           `json:"usage"`
	ProviderRequestID string          `json:"provider_request_id,omitempty"`
	Complete          bool            `json:"complete"`
	// Metering is a trusted adapter assertion, independent of content completion.
	// The zero value preserves conservative legacy error handling.
	Metering MeteringStatus  `json:"metering,omitempty"`
	RawUsage json.RawMessage `json:"raw_usage,omitempty"`
}
type Model interface {
	Generate(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error)
}
type ModelFunc func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error)

func (f ModelFunc) Generate(c context.Context, r ModelRequest, emit func(ModelDelta) error) (ModelResponse, error) {
	return f(c, r, emit)
}

type Decision struct {
	Calls     []ToolCall
	Final     string
	JSON      json.RawMessage
	NeedInput string
}
type DecisionContext struct {
	Goal             string
	Checklist        []string
	ChecklistVersion int
	LastVerdict      *Verdict
}
type Strategy interface {
	Decide(context.Context, DecisionContext, ModelResponse) (Decision, error)
}
type ReAct struct{}

func (ReAct) Decide(_ context.Context, _ DecisionContext, r ModelResponse) (Decision, error) {
	if !r.Complete {
		return Decision{}, ErrStreamIncomplete
	}
	return Decision{Calls: r.Calls, Final: r.Text, JSON: r.JSON}, nil
}

type Effect string

const (
	ReadOnly      Effect = "read_only"
	Idempotent    Effect = "idempotent"
	NonIdempotent Effect = "non_idempotent"
)

type ToolDefinition struct {
	Name              string
	Version           string
	Description       string
	Schema            json.RawMessage
	Effect            Effect
	IdempotencyWindow time.Duration
	// MaxResultBytes is the host's upper bound on the complete JSON-encoded
	// ToolResult, including artifacts and errors. Zero means undeclared.
	MaxResultBytes int
	// Normalize is trusted host code and runs before validation and approval.
	Normalize func(json.RawMessage) (json.RawMessage, error)
}

// ToolExecution is the frozen execution context of one dispatch. RunID,
// RootRunID and ParentRunID are filled by the ToolGateway from the admitted
// Operation; a tool must take identity from these fields, never from model
// arguments. RootRunID is empty only for operations owned by a detached
// single run before tree adoption; tools that need the tree root should fall
// back to RunID.
type ToolExecution struct {
	OperationID    OperationID
	AttemptID      string
	IdempotencyKey string
	Scope          Scope
	Arguments      json.RawMessage
	RunID          RunID
	RootRunID      RunID
	ParentRunID    RunID
}
type ToolResult struct {
	Text      string          `json:"text"`
	JSON      json.RawMessage `json:"json,omitempty"`
	Artifacts []Artifact      `json:"artifacts,omitempty"`
	Error     *RuntimeError   `json:"error,omitempty"`
	Unknown   bool            `json:"unknown"`
}
type Tool interface {
	Definition() ToolDefinition
	Execute(context.Context, ToolExecution) (ToolResult, error)
}
type QueryableTool interface {
	Tool
	Lookup(context.Context, ToolExecution) (ToolResult, bool, error)
}
type ToolFunc struct {
	Spec ToolDefinition
	Func func(context.Context, ToolExecution) (ToolResult, error)
}

func (t ToolFunc) Definition() ToolDefinition { return t.Spec }
func (t ToolFunc) Execute(c context.Context, x ToolExecution) (ToolResult, error) {
	return t.Func(c, x)
}

type Authorization string

const (
	Allow           Authorization = "allow"
	Deny            Authorization = "deny"
	RequireApproval Authorization = "approval"
)

type AuthorizationRequest struct {
	Authority
	RunID       RunID
	OperationID OperationID
	Scope       Scope
	Tool        ToolRef
	Effect      Effect
	Arguments   json.RawMessage
	Digest      string
}
type AuthorizationDecision struct {
	Decision       Authorization
	Basis          string
	PolicyRevision string
}
type Authorizer interface {
	Authorize(context.Context, AuthorizationRequest) (AuthorizationDecision, error)
}
type AuthorizerFunc func(context.Context, AuthorizationRequest) (AuthorizationDecision, error)

func (f AuthorizerFunc) Authorize(c context.Context, r AuthorizationRequest) (AuthorizationDecision, error) {
	return f(c, r)
}

type OperationState string

const (
	Prepared    OperationState = "prepared"
	InFlight    OperationState = "in_flight"
	Succeeded   OperationState = "succeeded"
	FailedKnown OperationState = "failed_known"
	Unknown     OperationState = "unknown"
	Denied      OperationState = "denied"
)

type Approval struct {
	ApprovalV02
	RequestID   string      `json:"request_id"`
	Subject     string      `json:"subject"`
	Scope       Scope       `json:"scope"`
	Tool        ToolRef     `json:"tool"`
	Digest      string      `json:"digest"`
	OperationID OperationID `json:"operation_id"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Basis       string      `json:"basis"`
}
type Operation struct {
	OperationV02
	Purpose          string                `json:"purpose,omitempty"`
	ID               OperationID           `json:"id"`
	RunID            RunID                 `json:"run_id"`
	SegmentID        SegmentID             `json:"segment_id"`
	CallID           string                `json:"call_id"`
	Tool             ToolRef               `json:"tool"`
	SchemaDigest     string                `json:"schema_digest"`
	Scope            Scope                 `json:"scope"`
	Effect           Effect                `json:"effect"`
	Arguments        json.RawMessage       `json:"arguments"`
	Digest           string                `json:"digest"`
	IdempotencyKey   string                `json:"idempotency_key"`
	State            OperationState        `json:"state"`
	Attempts         []string              `json:"attempts"`
	Authorization    AuthorizationDecision `json:"authorization"`
	Approval         *Approval             `json:"approval,omitempty"`
	Result           ToolResult            `json:"result"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
	Observed         bool                  `json:"observed"`
	ResultBoundBytes int                   `json:"result_bound_bytes,omitempty"`
	ResultBytes      int                   `json:"result_bytes,omitempty"`
}
type Artifact struct {
	ID          string `json:"id"`
	Scope       Scope  `json:"scope"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	Retention   string `json:"retention"`
	Durable     bool   `json:"durable"`
}
type ArtifactStore interface {
	Put(context.Context, Scope, string, []byte) (Artifact, error)
	Get(context.Context, Scope, Artifact) ([]byte, error)
}

type VerdictKind string

const (
	Pass         VerdictKind = "pass"
	Retry        VerdictKind = "retry"
	Replan       VerdictKind = "replan"
	NeedInput    VerdictKind = "need_input"
	Unachievable VerdictKind = "unachievable"
)

type Verdict struct {
	// ReadOnlyChecks are provisional evidence requests, not a passing verdict.
	// They use the same gateway, authorization, operation budget and journal.
	ReadOnlyChecks []ToolCall  `json:"read_only_checks,omitempty"`
	Kind           VerdictKind `json:"kind"`
	Reason         string      `json:"reason"`
	Checklist      []string    `json:"checklist,omitempty"`
	Evidence       []string    `json:"evidence,omitempty"`
}
type EvidenceBundle struct {
	Goal       string                 `json:"goal"`
	Acceptance []string               `json:"acceptance"`
	Checklist  []string               `json:"checklist"`
	Operation  *Operation             `json:"operation,omitempty"`
	Final      string                 `json:"final,omitempty"`
	FinalJSON  json.RawMessage        `json:"final_json,omitempty"`
	Previous   []Verdict              `json:"previous"`
	Checks     []Operation            `json:"checks,omitempty"`
	History    *VerdictHistoryLocator `json:"history,omitempty"`
}

// Verifier is trusted, deterministic host validation. Additional model work
// belongs in SupervisorModel, and external evidence requests in ReadOnlyChecks.
type Verifier interface {
	Verify(context.Context, EvidenceBundle) (Verdict, error)
}
type VerifierFunc func(context.Context, EvidenceBundle) (Verdict, error)

func (f VerifierFunc) Verify(c context.Context, e EvidenceBundle) (Verdict, error) { return f(c, e) }

type PendingRequest struct {
	ID          string      `json:"id"`
	Kind        StopReason  `json:"kind"`
	OperationID OperationID `json:"operation_id,omitempty"`
	Prompt      string      `json:"prompt"`
	ExpiresAt   time.Time   `json:"expires_at"`
}
type SignalKind string

const (
	SignalApprove   SignalKind = "approve"
	SignalReject    SignalKind = "reject"
	SignalInput     SignalKind = "input"
	SignalContinue  SignalKind = "continue"
	SignalReconcile SignalKind = "reconcile"
)

// Signal identity is supplied by an authenticated host, never by the model.
type Signal struct {
	TreeVersion uint64      `json:"tree_version,omitempty"`
	ID          string      `json:"id"`
	RequestID   string      `json:"request_id"`
	Checkpoint  uint64      `json:"checkpoint"`
	Scope       Scope       `json:"scope"`
	Kind        SignalKind  `json:"kind"`
	Text        string      `json:"text,omitempty"`
	ExpiresAt   time.Time   `json:"expires_at"`
	OperationID OperationID `json:"operation_id,omitempty"`
	Resolution  *ToolResult `json:"resolution,omitempty"`
}
type SignalReceipt struct {
	RunID     RunID     `json:"run_id"`
	Signal    Signal    `json:"signal"`
	SegmentID SegmentID `json:"segment_id"`
}
type Result struct {
	Text         string          `json:"text"`
	JSON         json.RawMessage `json:"json,omitempty"`
	Artifacts    []Artifact      `json:"artifacts,omitempty"`
	Completeness string          `json:"completeness"`
	Verification string          `json:"verification"`
	Error        *RuntimeError   `json:"error,omitempty"`
	Produces     []string        `json:"produces,omitempty"`
}
type Run struct {
	RunV02
	CancellationRequested bool            `json:"cancellation_requested"`
	ID                    RunID           `json:"id"`
	SessionID             string          `json:"session_id"`
	InputID               string          `json:"input_id"`
	InputDigest           string          `json:"input_digest"`
	Scope                 Scope           `json:"scope"`
	Definition            AgentDefinition `json:"definition"`
	Goal                  string          `json:"goal"`
	Input                 json.RawMessage `json:"input"`
	State                 RunState        `json:"state"`
	Reason                StopReason      `json:"reason"`
	SegmentID             SegmentID       `json:"segment_id"`
	Checkpoint            uint64          `json:"checkpoint"`
	Pending               *PendingRequest `json:"pending,omitempty"`
	Budget                Budget          `json:"budget"`
	Counters              Counters        `json:"counters"`
	Operations            []OperationID   `json:"operations"`
	Messages              []Message       `json:"messages"`
	Queue                 []ToolCall      `json:"queue"`
	VerificationQueue     []ToolCall      `json:"verification_queue,omitempty"`
	VerificationChecks    []OperationID   `json:"verification_checks,omitempty"`
	RequestIDs            []RequestID     `json:"request_ids"`
	Checklist             []string        `json:"checklist"`
	ChecklistVersion      int             `json:"checklist_version"`
	Verdicts              []Verdict       `json:"verdicts"`
	Corrections           int             `json:"corrections"`
	NeedsVerification     OperationID     `json:"needs_verification,omitempty"`
	FinalPending          bool            `json:"final_pending"`
	Result                Result          `json:"result"`
	CreatedAt             time.Time       `json:"created_at"`
	UpdatedAt             time.Time       `json:"updated_at"`
	AdmissionRejections   int             `json:"admission_rejections,omitempty"`
	AdmissionRetryCount   int             `json:"admission_retry_count,omitempty"`
	AdmissionFeedback     string          `json:"admission_feedback,omitempty"`
	Diagnostic            Diagnostic      `json:"diagnostic,omitempty"`
}
type RequestRecord struct {
	Request              ModelRequest  `json:"request"`
	SnapshotDigest       string        `json:"snapshot_digest"`
	Status               string        `json:"status"`
	Response             ModelResponse `json:"response"`
	Error                *RuntimeError `json:"error,omitempty"`
	EstimatedInputTokens int64         `json:"estimated_input_tokens"`
	UsageSettled         bool          `json:"usage_settled"`
	DecisionRejection    Diagnostic    `json:"decision_rejection,omitempty"`
}
type Boundary struct {
	Run       Run       `json:"run"`
	SegmentID SegmentID `json:"segment_id"`
}
type Event struct {
	Cursor      Cursor      `json:"cursor"`
	RunID       RunID       `json:"run_id"`
	SegmentID   SegmentID   `json:"segment_id"`
	RequestID   RequestID   `json:"request_id,omitempty"`
	OperationID OperationID `json:"operation_id,omitempty"`
	Kind        string      `json:"kind"`
	Detail      string      `json:"detail,omitempty"`
	Time        time.Time   `json:"time"`
}

// State is the transaction envelope. Store implementations must provide atomic
// update + audit persistence and defensive copies, not leak mutable references.
type State struct {
	StateV02
	Sessions     map[string]SessionRecord      `json:"sessions"`
	Runs         map[RunID]Run                 `json:"runs"`
	Operations   map[OperationID]Operation     `json:"operations"`
	Requests     map[RequestID]RequestRecord   `json:"requests"`
	Artifacts    map[string]Artifact           `json:"artifacts"`
	Signals      map[string]SignalReceipt      `json:"signals"`
	Boundaries   map[SegmentID]Boundary        `json:"boundaries"`
	Events       []Event                       `json:"events"`
	NextCursor   Cursor                        `json:"next_cursor"`
	Capabilities map[string][]CapabilityRecord `json:"capabilities,omitempty"`
	TreeContexts map[RunID]map[string]string   `json:"tree_contexts,omitempty"`
}

func NewState() State {
	return State{StateV02: newStateV02(), Sessions: map[string]SessionRecord{}, Runs: map[RunID]Run{}, Operations: map[OperationID]Operation{}, Requests: map[RequestID]RequestRecord{}, Artifacts: map[string]Artifact{}, Signals: map[string]SignalReceipt{}, Boundaries: map[SegmentID]Boundary{}}
}

type Store interface {
	Load(context.Context) (State, error)
	Update(context.Context, func(*State) error) error
	Close() error
	Durable() bool
}

type FaultPoint string

const (
	BeforePrepared     FaultPoint = "before_prepared"
	AfterPrepared      FaultPoint = "after_prepared"
	AfterInFlight      FaultPoint = "after_in_flight"
	AfterToolReturn    FaultPoint = "after_tool_return"
	BeforeResultCommit FaultPoint = "before_result_commit"
	AfterRuntimeCommit FaultPoint = "after_runtime_commit"
	BeforeChildLaunch  FaultPoint = "before_child_launch"
)

type FaultInjector func(FaultPoint, Operation) error

type Clock interface{ Now() time.Time }
type IDSource interface{ NewID() string }
type EngineConfig struct {
	EngineConfigV02
	Store          Store
	Models         map[string]Model
	Tools          []Tool
	Strategies     map[string]Strategy
	Authorizer     Authorizer
	Artifacts      ArtifactStore
	Verifier       Verifier
	Clock          Clock
	IDs            IDSource
	Faults         FaultInjector
	ApprovalTTL    time.Duration
	MaxInlineBytes int
	EventBuffer    int
}
