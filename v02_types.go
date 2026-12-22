package agent

import (
	"context"
	"encoding/json"
	"time"
)

const Waiting RunState = "waiting"
const ReasonContext StopReason = "context_blocked"

type MessageID string

type AgentRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}
type OperationKind string

const (
	ExternalOperation OperationKind = "external"
	RuntimeControl    OperationKind = "runtime_control"
)

type Authority struct {
	RootRunID   RunID           `json:"root_run_id,omitempty"`
	ParentRunID RunID           `json:"parent_run_id,omitempty"`
	Agent       AgentRef        `json:"agent,omitempty"`
	GrantID     string          `json:"grant_id,omitempty"`
	Kind        OperationKind   `json:"kind,omitempty"`
	Purpose     string          `json:"purpose,omitempty"`
	Resources   json.RawMessage `json:"resources,omitempty"`
}

type DelegationPolicy struct {
	Enabled          bool       `json:"enabled"`
	AllowedRoles     []AgentRef `json:"allowed_roles,omitempty"`
	MaxConcurrent    int        `json:"max_concurrent,omitempty"`
	MaxTotalSpawns   int        `json:"max_total_spawns,omitempty"`
	MaxDepth         int        `json:"max_depth,omitempty"`
	MaxControlOps    int        `json:"max_control_ops,omitempty"`
	MaxInboxMessages int        `json:"max_inbox_messages,omitempty"`
	MaxMessageBytes  int        `json:"max_message_bytes,omitempty"`
	// Writes must be explicitly permitted by both the parent and child role.
	AllowWrites bool `json:"allow_writes,omitempty"`
}

type AgentDefinitionV02 struct {
	Context        ContextPolicy    `json:"context,omitempty"`
	Delegation     DelegationPolicy `json:"delegation,omitempty"`
	ResourceLimits json.RawMessage  `json:"resource_limits,omitempty"`
	// RecoverableFailures lists business tools whose FailedKnown results are
	// delivered to the model as ordinary observations instead of failing the
	// run. Empty preserves the default fail-fast behavior. Only an explicit,
	// per-tool opt-in recovers: authorization denials (Denied), protocol
	// faults, Unknown side effects, verification-check failures, runtime
	// control failures and tool panics always keep their current behavior.
	// The ledger still records FailedKnown and the budget charge stands — the
	// model merely receives the error text in the tool message and decides
	// the next step, so a host-side circuit breaker can count FailedKnown
	// operations from the ledger and stop the tree itself.
	RecoverableFailures []ToolRef `json:"recoverable_failures,omitempty"`
}

// ResourcePolicy is trusted host code. Intersect must return a restriction no
// broader than either input. Unknown constraint dialects must fail closed.
type ResourcePolicy interface {
	Intersect(parent, role, requested json.RawMessage) (json.RawMessage, error)
	Check(context.Context, AuthorizationRequest, json.RawMessage) error
}

type RuntimeLimits struct {
	MaxHistoryBytes      int `json:"max_history_bytes"`
	MaxTreeHistoryBytes  int `json:"max_tree_history_bytes"`
	MaxRequestBytes      int `json:"max_request_bytes"`
	MaxStateBytes        int `json:"max_state_bytes"`
	MaxArtifactReadBytes int `json:"max_artifact_read_bytes"`
}

type EngineConfigV02 struct {
	ModelCapabilities map[string]ModelCapabilities
	TokenEstimator    TokenEstimator
	ContextManager    ContextManager
	Compressor        Compressor
	SummaryValidator  SummaryValidator
	ResourcePolicy    ResourcePolicy
	Limits            RuntimeLimits
	// LCASchedule opts into subtree-cost ordering; false preserves depth/ID order.
	LCASchedule bool
	// ResultAdapter extracts application capability names before final output is
	// truncated or stored as an artifact. Only its Produces field is adopted;
	// verification and all other kernel-owned fields cannot be changed. The host
	// callback must be pure, thread-safe and idempotent. Nil preserves old behavior.
	ResultAdapter func(Result) Result
}

type CapabilityGrant struct {
	ID          string          `json:"id"`
	Scope       Scope           `json:"scope"`
	ParentID    string          `json:"parent_id,omitempty"`
	Tools       []ToolRef       `json:"tools,omitempty"`
	Artifacts   []Artifact      `json:"artifacts,omitempty"`
	Resources   json.RawMessage `json:"resources,omitempty"`
	AllowWrites bool            `json:"allow_writes"`
}

type ContextSeedMode string

const (
	SeedIsolated       ContextSeedMode = "isolated"
	SeedForkProjection ContextSeedMode = "fork_projection"
)

type ContextSeed struct {
	Mode         ContextSeedMode `json:"mode"`
	ViewID       string          `json:"view_id,omitempty"`
	Revision     uint64          `json:"revision,omitempty"`
	SourceDigest string          `json:"source_digest,omitempty"`
}

type DeferredFinish struct {
	State  RunState   `json:"state"`
	Reason StopReason `json:"reason"`
	Result Result     `json:"result"`
}
type RunV02 struct {
	RootRunID            RunID                      `json:"root_run_id,omitempty"`
	ParentRunID          RunID                      `json:"parent_run_id,omitempty"`
	Depth                int                        `json:"depth,omitempty"`
	GrantID              string                     `json:"grant_id,omitempty"`
	Grant                CapabilityGrant            `json:"grant"`
	Roles                map[string]AgentDefinition `json:"roles,omitempty"`
	ExecutionEpoch       uint64                     `json:"execution_epoch,omitempty"`
	ContextViewID        string                     `json:"context_view_id,omitempty"`
	ContextSeed          ContextSeed                `json:"context_seed"`
	CompactionAttempts   int                        `json:"compaction_attempts,omitempty"`
	CompactionFailures   int                        `json:"compaction_failures,omitempty"`
	CompactionSkipDigest string                     `json:"compaction_skip_digest,omitempty"`
	PinnedMessageIDs     []MessageID                `json:"pinned_message_ids,omitempty"`
	InboxDelivered       uint64                     `json:"inbox_delivered,omitempty"`
	InboxProcessed       uint64                     `json:"inbox_processed,omitempty"`
	DeferredFinish       *DeferredFinish            `json:"deferred_finish,omitempty"`
	// WrapUpNotified is set when the wrap-up notice was injected, so the
	// window is announced exactly once per run segment.
	WrapUpNotified bool `json:"wrap_up_notified,omitempty"`
}

type RequestV02 struct {
	ContextViewID   string `json:"context_view_id,omitempty"`
	ContextRevision uint64 `json:"context_revision,omitempty"`
	InboxThrough    uint64 `json:"inbox_through,omitempty"`
}
type OperationV02 struct {
	RootRunID   RunID           `json:"root_run_id,omitempty"`
	ParentRunID RunID           `json:"parent_run_id,omitempty"`
	Agent       AgentRef        `json:"agent,omitempty"`
	GrantID     string          `json:"grant_id,omitempty"`
	Kind        OperationKind   `json:"kind,omitempty"`
	Resources   json.RawMessage `json:"resources,omitempty"`
	// BusinessFailure is persisted with the operation: it is true only when a
	// real tool execution self-reported an error and the kernel protocol
	// validation of that result passed. Kernel-classified failures (execution
	// or authorization errors, protocol faults, panics, reconciled lookups)
	// leave it false, so RecoverableFailures can never resume a run past an
	// infrastructure failure — including after a restart re-consumes the row.
	BusinessFailure bool `json:"business_failure,omitempty"`
}
type ApprovalV02 struct {
	GrantID        string `json:"grant_id,omitempty"`
	PolicyRevision string `json:"policy_revision,omitempty"`
	ResourceDigest string `json:"resource_digest,omitempty"`
}

type SpawnSpec struct {
	CommandID      string          `json:"command_id"`
	Role           AgentRef        `json:"role"`
	Task           string          `json:"task"`
	SeedMode       ContextSeedMode `json:"seed_mode,omitempty"`
	Evidence       []Artifact      `json:"evidence,omitempty"`
	Budget         Budget          `json:"budget"`
	ResourceLimits json.RawMessage `json:"resource_limits,omitempty"`
	Requires       []string        `json:"requires,omitempty"`
}
type ChildReceipt struct {
	ParentRunID RunID       `json:"parent_run_id"`
	ChildRunID  RunID       `json:"child_run_id"`
	OperationID OperationID `json:"operation_id"`
	State       RunState    `json:"state"`
}
type WaitMode string

const (
	WaitAny WaitMode = "any"
	WaitAll WaitMode = "all"
)

type WaitSpec struct {
	Targets []RunID       `json:"targets"`
	Mode    WaitMode      `json:"mode"`
	Timeout time.Duration `json:"timeout,omitempty"`
}
type ChildResult struct {
	RunID      RunID         `json:"run_id"`
	State      RunState      `json:"state"`
	Reason     StopReason    `json:"reason,omitempty"`
	Result     Result        `json:"result"`
	Artifacts  []Artifact    `json:"artifacts,omitempty"`
	Operations []OperationID `json:"operations,omitempty"`
}
type WaitResult struct {
	Results  []ChildResult `json:"results"`
	TimedOut bool          `json:"timed_out"`
}
type AgentLink struct {
	ParentRunID RunID       `json:"parent_run_id"`
	ChildRunID  RunID       `json:"child_run_id"`
	OperationID OperationID `json:"operation_id"`
	Closed      bool        `json:"closed"`
}
type WaitRecord struct {
	RunID       RunID       `json:"run_id"`
	OperationID OperationID `json:"operation_id,omitempty"`
	Targets     []RunID     `json:"targets"`
	Mode        WaitMode    `json:"mode"`
	Deadline    time.Time   `json:"deadline,omitempty"`
	Automatic   bool        `json:"automatic"`
	Drain       string      `json:"drain,omitempty"`
	Kind        WaitKind    `json:"kind,omitempty"`
	Requires    []string    `json:"requires,omitempty"`
}
type AgentMessage struct {
	ID          MessageID   `json:"id"`
	OperationID OperationID `json:"operation_id"`
	Sender      RunID       `json:"sender"`
	Receiver    RunID       `json:"receiver"`
	Sequence    uint64      `json:"sequence"`
	Text        string      `json:"text"`
	Delivered   bool        `json:"delivered"`
	Processed   bool        `json:"processed"`
}
type TreeControl struct {
	RootRunID         RunID  `json:"root_run_id"`
	Version           uint64 `json:"version"`
	TotalSpawns       int    `json:"total_spawns"`
	ControlOperations int    `json:"control_operations"`
	RecoveryHold      bool   `json:"recovery_hold"`
}
type WakeIntent struct {
	RunID RunID  `json:"run_id"`
	Epoch uint64 `json:"epoch"`
}
type CommandReceipt struct {
	Digest      string      `json:"digest"`
	OperationID OperationID `json:"operation_id"`
	Result      ToolResult  `json:"result"`
}
type HostCommandRecord struct {
	ID          string      `json:"id"`
	Digest      string      `json:"digest"`
	Call        ToolCall    `json:"call"`
	OperationID OperationID `json:"operation_id,omitempty"`
}
type TreeSnapshot struct {
	Root    Run           `json:"root"`
	Runs    []Run         `json:"runs"`
	Links   []AgentLink   `json:"links"`
	Version uint64        `json:"version"`
	Budget  BudgetAccount `json:"budget"`
}
type TreeBoundary struct {
	Tree TreeSnapshot `json:"tree"`
	Node Boundary     `json:"node"`
}

type StateV02 struct {
	ContextViews   map[string]ContextView         `json:"context_views"`
	Compactions    map[string]CompactionRecord    `json:"compactions"`
	AgentLinks     map[RunID]AgentLink            `json:"agent_links"`
	Grants         map[string]CapabilityGrant     `json:"grants"`
	Waits          map[RunID]WaitRecord           `json:"waits"`
	Inboxes        map[RunID][]AgentMessage       `json:"inboxes"`
	WakeIntents    map[RunID]WakeIntent           `json:"wake_intents"`
	Trees          map[RunID]TreeControl          `json:"trees"`
	StopIntents    map[RunID]string               `json:"stop_intents"`
	Commands       map[string]CommandReceipt      `json:"commands"`
	HostCommands   map[RunID][]HostCommandRecord  `json:"host_commands"`
	BudgetAccounts map[RunID]BudgetAccount        `json:"budget_accounts"`
	Reservations   map[RequestID]TokenReservation `json:"reservations"`
}

func newStateV02() StateV02 {
	return StateV02{
		ContextViews: map[string]ContextView{}, Compactions: map[string]CompactionRecord{},
		AgentLinks: map[RunID]AgentLink{}, Grants: map[string]CapabilityGrant{}, Waits: map[RunID]WaitRecord{},
		Inboxes: map[RunID][]AgentMessage{}, WakeIntents: map[RunID]WakeIntent{}, Trees: map[RunID]TreeControl{},
		StopIntents: map[RunID]string{}, Commands: map[string]CommandReceipt{}, BudgetAccounts: map[RunID]BudgetAccount{}, Reservations: map[RequestID]TokenReservation{},
		HostCommands: map[RunID][]HostCommandRecord{},
	}
}
