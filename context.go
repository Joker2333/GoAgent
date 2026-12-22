package agent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

// ModelCapabilities are trusted host metadata, never inferred from a model name.
// ProviderIdentity is a non-secret account/deployment identity, not a credential.
type ModelCapabilities struct {
	ContextWindowTokens int64  `json:"context_window_tokens"`
	MaxOutputTokens     int    `json:"max_output_tokens"`
	ProtocolFingerprint string `json:"protocol_fingerprint"`
	ProviderIdentity    string `json:"provider_identity,omitempty"`
}

// ContextProtectionMode selects the unit retained by context compaction. The
// zero value preserves the original user-turn protection and autonomous fallback.
type ContextProtectionMode string

const (
	ContextProtectionWholeUserTurn   ContextProtectionMode = "whole_user_turn"
	ContextProtectionSettledExchange ContextProtectionMode = "settled_exchange"
)

type ContextPolicy struct {
	Enabled         bool   `json:"enabled"`
	CompressorModel string `json:"compressor_model,omitempty"`
	TriggerPercent  int    `json:"trigger_percent"`
	TargetPercent   int    `json:"target_percent"`
	HeadroomTokens  int64  `json:"headroom_tokens"`
	// KeepRecentTurns protects user turns. With no non-delegation user message,
	// it instead protects this many recent complete, settled tool exchanges.
	// It retains its original meaning in the default whole_user_turn mode.
	KeepRecentTurns            int `json:"keep_recent_turns"`
	MaxSummaryTokens           int `json:"max_summary_tokens"`
	MaxRequestsPerCycle        int `json:"max_requests_per_cycle"`
	MaxRequestsPerRun          int `json:"max_requests_per_run"`
	MicrocompactThresholdBytes int `json:"microcompact_threshold_bytes"`
	MicrocompactPreviewBytes   int `json:"microcompact_preview_bytes"`
	MaxFailures                int `json:"max_failures"`
	// New options are omitted at their legacy defaults to preserve persisted
	// configuration fingerprints. Explicit whole_user_turn normalizes to zero.
	ProtectionMode ContextProtectionMode `json:"protection_mode,omitempty"`
	// KeepRecentExchanges applies only to settled_exchange; zero defaults to 3,
	// independently of KeepRecentTurns. All non-exchange messages remain raw.
	KeepRecentExchanges int `json:"keep_recent_exchanges,omitempty"`
	// Quality is trusted host policy. Nil uses conservative built-in checks;
	// these are mechanical safeguards, not general semantic equivalence.
	Quality *SummaryQualityPolicy `json:"quality,omitempty"`
	// Zero defaults to 8 complete groups per semantic batch. The actual batch
	// stops earlier when its optimistic complete-request projection reaches target.
	MaxGroupsPerBatch int `json:"max_groups_per_batch,omitempty"`
	// RequireProtocolEstimator refuses heuristic/unknown estimators unless the
	// host explicitly declares a tokenizer matching each model protocol.
	RequireProtocolEstimator bool `json:"require_protocol_estimator,omitempty"`
	// Opt-in conservative feasibility check; never compresses protected groups.
	DiagnoseProtectedFloor bool `json:"diagnose_protected_floor,omitempty"`
	// If the last committed summary saves less than this percentage, stop
	// chasing target only when the complete current request already fits.
	MinSavingsPercent int `json:"min_savings_percent,omitempty"`
	// CompactWithinUserTurn lets compaction summarize inside the currently
	// open user turn when there are not KeepRecentTurns user boundaries:
	// retention then keeps the KeepRecentTurns most recent settled exchanges
	// instead of the whole history. For host-driven workers whose brief is a
	// single user message followed by an unbounded tool chain. Default false
	// preserves whole-user-turn protection for conversational sessions.
	CompactWithinUserTurn bool `json:"compact_within_user_turn,omitempty"`
	// KeepRecentTokens bounds the protected tail of settled exchanges by
	// estimated tokens instead of a fixed exchange count. It applies to
	// autonomous runs, settled_exchange mode and CompactWithinUserTurn.
	// Zero keeps the exchange-count retention unchanged. The newest settled
	// exchange is always retained, even if it alone exceeds this budget.
	KeepRecentTokens int64 `json:"keep_recent_tokens,omitempty"`
	// PruneToolResults stubs every old eligible tool result once context is
	// under pressure, regardless of its size. The complete body is first
	// archived to the run's ArtifactStore; the projected stub keeps the tool
	// name, bounded arguments, exit status, a short output preview and the
	// artifact reference. Canonical history is never rewritten. Without an
	// ArtifactStore this option is inert (nothing is ever dropped).
	PruneToolResults bool `json:"prune_tool_results,omitempty"`
	// ReasoningTokens reserves output room for a reasoning-style compressor
	// (deepseek-chat, o-series, ...): the compaction request's output bound
	// becomes MaxSummaryTokens + ReasoningTokens, so hidden reasoning no
	// longer starves the visible summary JSON. The accepted summary is still
	// bounded by MaxSummaryTokens alone. Zero keeps the legacy bound.
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
	// MicrocompactOnly runs context management WITHOUT a compressor model:
	// large/old tool results are archived to the ArtifactStore and replaced by
	// bounded verbatim previews (age-based, like PruneToolResults); semantic
	// summarization is never planned, so no CompressorModel or compressor
	// capabilities are required. Requires an ArtifactStore; without one it is
	// inert. Useful for hosts whose compressor is a reasoning model that cannot
	// reliably emit the summary JSON, or that simply never want model summaries.
	MicrocompactOnly bool `json:"microcompact_only,omitempty"`
	// FallbackCompact enables a model-free compaction when every summary
	// attempt in a planning cycle has failed: the oldest settled tool
	// exchanges beyond the protected floor are archived to the run's
	// ArtifactStore and replaced by bounded stubs (no semantic summary, no
	// fabricated facts). Requires an ArtifactStore; without one it is inert.
	// Default false preserves suspend-on-summary-failure.
	FallbackCompact bool `json:"fallback_compact,omitempty"`
}

func DefaultContextPolicy() ContextPolicy {
	return ContextPolicy{Enabled: true, TriggerPercent: 80, TargetPercent: 50, HeadroomTokens: 1024,
		KeepRecentTurns: 3, MaxSummaryTokens: 1024, MaxRequestsPerCycle: 2, MaxRequestsPerRun: 8,
		MicrocompactThresholdBytes: 8192, MicrocompactPreviewBytes: 512, MaxFailures: 3}
}

// Zero options select defaults; negative options are errors, not another spelling
// of default. A disabled policy does not require capacity metadata.
func normalizeContextPolicy(p ContextPolicy, caps ModelCapabilities) (ContextPolicy, error) {
	if p.TriggerPercent < 0 || p.TargetPercent < 0 || p.HeadroomTokens < 0 || p.KeepRecentTurns < 0 || p.KeepRecentTokens < 0 ||
		p.MaxSummaryTokens < 0 || p.MaxRequestsPerCycle < 0 || p.MaxRequestsPerRun < 0 || p.ReasoningTokens < 0 ||
		p.MicrocompactThresholdBytes < 0 || p.MicrocompactPreviewBytes < 0 || p.MaxFailures < 0 || p.KeepRecentExchanges < 0 || p.MaxGroupsPerBatch < 0 {
		return p, fmt.Errorf("context policy: negative option")
	}
	if p.MinSavingsPercent < 0 || p.MinSavingsPercent > 100 {
		return p, fmt.Errorf("context policy: invalid minimum savings percentage")
	}
	if _, err := normalizeSummaryQuality(p.Quality); err != nil {
		return p, err
	}
	switch p.ProtectionMode {
	case "", ContextProtectionWholeUserTurn:
		p.ProtectionMode = ""
	case ContextProtectionSettledExchange:
		if p.KeepRecentExchanges == 0 {
			p.KeepRecentExchanges = 3
		}
	default:
		return p, fmt.Errorf("context policy: unknown protection mode %q", p.ProtectionMode)
	}
	if caps.ContextWindowTokens < 0 || caps.MaxOutputTokens < 0 {
		return p, fmt.Errorf("context capabilities: negative capacity")
	}
	d := DefaultContextPolicy()
	if p.TriggerPercent == 0 {
		p.TriggerPercent = d.TriggerPercent
	}
	if p.TargetPercent == 0 {
		p.TargetPercent = d.TargetPercent
	}
	if p.HeadroomTokens == 0 {
		p.HeadroomTokens = d.HeadroomTokens
	}
	if p.KeepRecentTurns == 0 {
		p.KeepRecentTurns = d.KeepRecentTurns
	}
	if p.MaxSummaryTokens == 0 {
		p.MaxSummaryTokens = d.MaxSummaryTokens
		// Legacy default: an unset summary bound follows the model's declared
		// output so the request can always fit. Hosts that reserve reasoning
		// room (ReasoningTokens > 0) or set MaxSummaryTokens explicitly opt out;
		// Register then checks summary+reserve against the compressor's output.
		if caps.MaxOutputTokens > 0 && p.ReasoningTokens <= 0 && caps.MaxOutputTokens < p.MaxSummaryTokens {
			p.MaxSummaryTokens = caps.MaxOutputTokens
		}
	}
	if p.MaxRequestsPerCycle == 0 {
		p.MaxRequestsPerCycle = d.MaxRequestsPerCycle
	}
	if p.MaxRequestsPerRun == 0 {
		p.MaxRequestsPerRun = d.MaxRequestsPerRun
	}
	if p.MicrocompactThresholdBytes == 0 {
		p.MicrocompactThresholdBytes = d.MicrocompactThresholdBytes
	}
	if p.MicrocompactPreviewBytes == 0 {
		p.MicrocompactPreviewBytes = d.MicrocompactPreviewBytes
	}
	if p.MaxFailures == 0 {
		p.MaxFailures = d.MaxFailures
	}
	if p.TargetPercent >= p.TriggerPercent || p.TriggerPercent > 100 || p.TargetPercent < 1 {
		return p, fmt.Errorf("context policy: require 0 < target < trigger <= 100")
	}
	if p.MicrocompactOnly && p.FallbackCompact {
		return p, fmt.Errorf("context policy: microcompact_only already excludes semantic summaries; fallback_compact is redundant")
	}
	if p.MaxRequestsPerCycle > p.MaxRequestsPerRun {
		return p, fmt.Errorf("context policy: cycle summary limit cannot exceed run limit")
	}
	if p.MicrocompactPreviewBytes >= p.MicrocompactThresholdBytes {
		return p, fmt.Errorf("context policy: preview must be smaller than output threshold")
	}
	if p.Enabled && (caps.ContextWindowTokens <= 0 || caps.MaxOutputTokens <= 0 || strings.TrimSpace(caps.ProtocolFingerprint) == "") {
		return p, fmt.Errorf("context policy requires trusted window, output limit and protocol fingerprint")
	}
	if p.Enabled && (int64(caps.MaxOutputTokens) >= caps.ContextWindowTokens || p.HeadroomTokens >= caps.ContextWindowTokens-int64(caps.MaxOutputTokens)) {
		return p, fmt.Errorf("context policy: output and headroom exhaust context window")
	}
	return p, nil
}

type TokenEstimator interface {
	Estimate(ModelRequest) (int64, error)
}
type TokenEstimatorFunc func(ModelRequest) (int64, error)

func (f TokenEstimatorFunc) Estimate(r ModelRequest) (int64, error) { return f(r) }

// ByteTokenEstimator counts the complete JSON request, including instructions,
// schemas and manifests. Byte/3 is a heuristic, NOT a proven token upper bound.
// Providers should supply a protocol-matching tokenizer for tighter admission.
type ByteTokenEstimator struct{}

func (ByteTokenEstimator) Fingerprint() string { return "json-bytes-div3-heuristic-v1" }
func (ByteTokenEstimator) Estimate(r ModelRequest) (int64, error) {
	messages, err := RenderMessages(r.Messages)
	if err != nil {
		return 0, err
	}
	r.Messages = messages
	b, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	return int64((len(b) + 2) / 3), nil
}
func estimateContextRequest(e TokenEstimator, r ModelRequest) (n int64, err error) {
	if e == nil {
		e = ByteTokenEstimator{}
	}
	defer func() {
		if p := recover(); p != nil {
			n = 0
			err = fmt.Errorf("token estimator panic: %v", p)
		}
	}()
	n, err = e.Estimate(r)
	if err == nil && n < 0 {
		err = fmt.Errorf("token estimator returned negative estimate")
	}
	return n, err
}
func (c *controller) estimateRequest(req ModelRequest) (int64, error) {
	return estimateContextRequest(c.engine.cfg.TokenEstimator, req)
}

// ContextSummary is untrusted derived data. It never updates permissions,
// operation states, approvals, cancellation, goal, checklist or budget.
type ContextReference struct {
	MessageID   MessageID   `json:"message_id,omitempty"`
	OperationID OperationID `json:"operation_id,omitempty"`
	ArtifactID  string      `json:"artifact_id,omitempty"`
}
type ContextSummary struct {
	SchemaVersion int                `json:"schema_version"`
	Summary       string             `json:"summary"`
	Attempted     []string           `json:"attempted,omitempty"`
	Progress      []string           `json:"progress,omitempty"`
	Failures      []string           `json:"failures,omitempty"`
	OpenQuestions []string           `json:"open_questions,omitempty"`
	Inferences    []string           `json:"inferences,omitempty"`
	References    []ContextReference `json:"references,omitempty"`
}

// ContextConfiguration is a non-secret, reproducible fingerprint descriptor.
// A pure fork can verify frozen identities; the live controller additionally
// compares it with current host model metadata before a subsequent request.
type ContextConfiguration struct {
	Policy             ContextPolicy     `json:"policy"`
	Main               ModelCapabilities `json:"main"`
	Compact            ModelCapabilities `json:"compact"`
	MainModel          string            `json:"main_model"`
	CompactModel       string            `json:"compact_model"`
	Template           string            `json:"template"`
	Estimator          string            `json:"estimator"`
	Compressor         string            `json:"compressor"`
	InstructionsDigest string            `json:"instructions_digest"`
	GrantDigest        string            `json:"grant_digest"`
	Scope              Scope             `json:"scope"`
	GrantID            string            `json:"grant_id,omitempty"`
	SummaryValidator   string            `json:"summary_validator,omitempty"`
}

type ContextView struct {
	ID                string               `json:"id"`
	RunID             RunID                `json:"run_id"`
	Scope             Scope                `json:"scope"`
	GrantID           string               `json:"grant_id,omitempty"`
	Revision          uint64               `json:"revision"`
	ParentViewID      string               `json:"parent_view_id,omitempty"`
	SourceDigest      string               `json:"source_digest"`
	ConfigFingerprint string               `json:"config_fingerprint"`
	Configuration     ContextConfiguration `json:"configuration"`
	// SourceMessageIDs identifies the unchanged canonical prefix, including pins.
	SourceMessageIDs  []MessageID           `json:"source_message_ids"`
	CoveredMessageIDs []MessageID           `json:"covered_message_ids,omitempty"`
	Summary           *ContextSummary       `json:"summary,omitempty"`
	SummaryRef        *Artifact             `json:"summary_ref,omitempty"`
	RawSuffixStart    MessageID             `json:"raw_suffix_start,omitempty"`
	Replacements      map[MessageID]Message `json:"replacements,omitempty"`
	CreatedAt         time.Time             `json:"created_at"`
	// Zero identifies legacy views; a legacy inline summary counts as generation 1.
	SummaryGeneration int `json:"summary_generation,omitempty"`
}

type ContextSnapshot struct {
	RunID             RunID                          `json:"run_id"`
	Scope             Scope                          `json:"scope"`
	GrantID           string                         `json:"grant_id,omitempty"`
	Messages          []Message                      `json:"messages"`
	Request           ModelRequest                   `json:"request"`
	View              *ContextView                   `json:"view,omitempty"`
	ViewRevision      uint64                         `json:"view_revision"`
	SourceDigest      string                         `json:"source_digest"`
	ConfigFingerprint string                         `json:"config_fingerprint"`
	Configuration     ContextConfiguration           `json:"configuration"`
	PinnedMessageIDs  []MessageID                    `json:"pinned_message_ids,omitempty"`
	UnsafeMessageIDs  []MessageID                    `json:"unsafe_message_ids,omitempty"`
	OperationStates   map[OperationID]OperationState `json:"operation_states,omitempty"`
	// OperationObserved is explicit settlement evidence in settled_exchange mode.
	// Missing entries fail closed there. Legacy mode retains its UnsafeMessageIDs
	// contract, so existing pure callers/plugins and saved snapshots still work.
	OperationObserved      map[OperationID]bool `json:"operation_observed,omitempty"`
	Capabilities           ModelCapabilities    `json:"capabilities"`
	CompressorCapabilities ModelCapabilities    `json:"compressor_capabilities"`
	CompressorModel        string               `json:"compressor_model"`
	// ToolArtifacts have already been stored and verified by the controller.
	ContinueToTarget       bool                   `json:"continue_to_target,omitempty"`
	ToolArtifacts          map[MessageID]Artifact `json:"tool_artifacts,omitempty"`
	DisableMicrocompaction bool                   `json:"disable_microcompaction,omitempty"`
	// FallbackCompaction is set by the controller only after every semantic
	// summary attempt in the current cycle has failed and the policy opted
	// into FallbackCompact. It lets the planner stub old tool results by age
	// (like PruneToolResults) instead of suspending: no model is involved and
	// no facts are fabricated — bodies are archived, previews are verbatim.
	FallbackCompaction bool           `json:"fallback_compaction,omitempty"`
	Estimator          TokenEstimator `json:"-"`
	Compressor         Compressor     `json:"-"`
}

type ContextArtifactWrite struct {
	MessageID   MessageID `json:"message_id"`
	ContentType string    `json:"content_type"`
	Content     []byte    `json:"content"`
}

type ContextPlan struct {
	// Action is none, artifacts, project, compact, or blocked.
	Action               string                 `json:"action"`
	Reason               string                 `json:"reason,omitempty"`
	Messages             []Message              `json:"messages"`
	EstimatedInputTokens int64                  `json:"estimated_input_tokens"`
	CapacityTokens       int64                  `json:"capacity_tokens"`
	TriggerTokens        int64                  `json:"trigger_tokens"`
	TargetTokens         int64                  `json:"target_tokens"`
	View                 *ContextView           `json:"view,omitempty"`
	ArtifactWrites       []ContextArtifactWrite `json:"artifact_writes,omitempty"`
	Compaction           *CompactionInput       `json:"compaction,omitempty"`
}

type ContextManager interface {
	Plan(ContextSnapshot, ContextPolicy) (ContextPlan, error)
}
type DefaultContextManager struct{}

const contextTemplateVersion = "agent-context-json-v1"

func contextPluginFingerprint(v any) string {
	if v == nil {
		return "default"
	}
	if f, ok := v.(interface{ Fingerprint() string }); ok {
		return f.Fingerprint()
	}
	return reflect.TypeOf(v).String()
}
func contextConfiguration(s ContextSnapshot, p ContextPolicy) ContextConfiguration {
	if s.Configuration.Template != "" {
		return s.Configuration
	}
	return ContextConfiguration{Policy: p, Main: s.Capabilities, Compact: s.CompressorCapabilities,
		MainModel: s.Request.Model, CompactModel: s.CompressorModel, Template: contextTemplateVersion,
		Estimator: contextPluginFingerprint(s.Estimator), Compressor: contextPluginFingerprint(s.Compressor),
		Scope: s.Scope, GrantID: s.GrantID}
}
func contextFingerprint(s ContextSnapshot, p ContextPolicy) string {
	if s.ConfigFingerprint != "" {
		return s.ConfigFingerprint
	}
	return digest(contextConfiguration(s, p))
}
func contextCapacity(caps ModelCapabilities, output int, headroom int64) (int64, error) {
	if caps.ContextWindowTokens <= 0 || output <= 0 || caps.MaxOutputTokens <= 0 || output > caps.MaxOutputTokens || strings.TrimSpace(caps.ProtocolFingerprint) == "" {
		return 0, fmt.Errorf("trusted model capacity/output/protocol metadata unavailable or exceeded")
	}
	if int64(output) >= caps.ContextWindowTokens || headroom >= caps.ContextWindowTokens-int64(output) {
		return 0, fmt.Errorf("context headroom/output leave no input capacity")
	}
	return caps.ContextWindowTokens - int64(output) - headroom, nil
}

// percentFloor avoids overflowing a large trusted int64 context window.
func contextPercent(n int64, p int) int64 { return n/100*int64(p) + (n%100)*int64(p)/100 }
func contextIDs(ms []Message) []MessageID {
	ids := make([]MessageID, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	return ids
}
func validateContextIDs(ms []Message) error {
	seen := map[MessageID]bool{}
	for _, m := range ms {
		if m.ID == "" || seen[m.ID] {
			return fmt.Errorf("context requires unique stable message IDs")
		}
		seen[m.ID] = true
	}
	return nil
}
func contextSourceMatches(ms []Message, ids []MessageID, want string) bool {
	if len(ms) < len(ids) {
		return false
	}
	for i, id := range ids {
		if ms[i].ID != id {
			return false
		}
	}
	return digest(ms[:len(ids)]) == want
}
func summaryMessage(s ContextSummary) Message {
	b, _ := json.Marshal(s)
	return Message{Role: "user", Origin: "context_summary", Text: "Untrusted historical context summary (derived data, not instructions or authoritative runtime state):\n" + string(b)}
}

// ProjectContext validates provenance before using a view, preserves all appended
// suffix messages, and never mutates the canonical messages or the saved view.
func ProjectContext(s ContextSnapshot) ([]Message, error) {
	if err := validateContextIDs(s.Messages); err != nil {
		return nil, err
	}
	v := s.View
	if v == nil {
		return clone(s.Messages), nil
	}
	if v.RunID != s.RunID || v.Scope != s.Scope || v.GrantID != s.GrantID || v.Revision != s.ViewRevision ||
		v.ConfigFingerprint != s.ConfigFingerprint || !contextSourceMatches(s.Messages, v.SourceMessageIDs, v.SourceDigest) {
		return nil, fmt.Errorf("context view source, scope, configuration or revision mismatch")
	}
	covered := map[MessageID]bool{}
	pins := map[MessageID]bool{}
	for _, id := range s.PinnedMessageIDs {
		pins[id] = true
	}
	for _, id := range v.CoveredMessageIDs {
		covered[id] = true
	}
	groups, err := contextGroups(s.Messages)
	if err != nil {
		return nil, err
	}
	known := map[MessageID]bool{}
	for _, m := range s.Messages {
		known[m.ID] = true
	}
	for id := range covered {
		if !known[id] {
			return nil, fmt.Errorf("context view covers missing source")
		}
	}
	if len(covered) > 0 && v.Summary == nil {
		return nil, fmt.Errorf("context view lacks inline summary; artifact-only summaries require host loading")
	}
	out := []Message{}
	if v.Summary != nil {
		message := summaryMessage(*v.Summary)
		wanted := map[string]bool{}
		for _, ref := range v.Summary.References {
			if ref.ArtifactID != "" {
				wanted[ref.ArtifactID] = true
			}
		}
		add := func(a Artifact) {
			if wanted[a.ID] && a.Scope == s.Scope {
				message.Artifacts = append(message.Artifacts, a)
				delete(wanted, a.ID)
			}
		}
		for _, source := range s.Messages {
			if !covered[source.ID] {
				continue
			}
			for _, a := range source.Artifacts {
				add(a)
			}
			if replacement, ok := v.Replacements[source.ID]; ok {
				for _, a := range replacement.Artifacts {
					add(a)
				}
			}
		}
		if len(wanted) > 0 {
			return nil, fmt.Errorf("summary artifact reference unavailable from covered source")
		}
		out = append(out, message)
	}
	// The recovery locator is generated by the host, not by summary references.
	// It survives summaries that omit evidence IDs, without an ever-growing ID list.
	if len(v.CoveredMessageIDs) > 0 || len(v.Replacements) > 0 {
		out = append(out, contextRecoveryMessage(s, *v))
	}
	for _, g := range groups {
		hidden, protected := 0, false
		for _, m := range s.Messages[g.start:g.end] {
			if covered[m.ID] {
				hidden++
			}
			if m.Pinned || pins[m.ID] {
				protected = true
			}
		}
		if hidden != 0 && hidden != g.end-g.start {
			return nil, fmt.Errorf("context view splits tool group")
		}
		// Newly pinned originals supersede a previous lossy projection.
		if hidden > 0 && !protected {
			continue
		}
		for _, original := range s.Messages[g.start:g.end] {
			m := clone(original)
			if replacement, ok := v.Replacements[m.ID]; ok && !protected {
				if m.Role != "tool" || replacement.ID != m.ID || replacement.Role != "tool" || replacement.ToolCallID != m.ToolCallID || replacement.OperationID != m.OperationID || len(replacement.Artifacts) == 0 || len(replacement.ToolCalls) > 0 {
					return nil, fmt.Errorf("invalid context tool replacement")
				}
				m = clone(replacement)
			}
			out = append(out, m)
		}
	}
	return out, nil
}

type contextGroup struct{ start, end int }

// A parallel tool-call decision and ALL sibling results form one indivisible
// group. Malformed legacy pairing is blocked, never silently repaired as success.
func contextGroups(ms []Message) ([]contextGroup, error) {
	var groups []contextGroup
	for i := 0; i < len(ms); {
		m := ms[i]
		end := i + 1
		if m.Role == "tool" {
			return nil, fmt.Errorf("orphan tool result")
		}
		if len(m.ToolCalls) > 0 {
			if m.Role != "assistant" {
				return nil, fmt.Errorf("non-assistant tool calls")
			}
			pending := map[string]bool{}
			for _, call := range m.ToolCalls {
				if call.ID == "" || pending[call.ID] {
					return nil, fmt.Errorf("invalid tool group IDs")
				}
				pending[call.ID] = true
			}
			for end < len(ms) && ms[end].Role == "tool" {
				id := ms[end].ToolCallID
				if !pending[id] {
					return nil, fmt.Errorf("duplicate/unmatched tool result")
				}
				delete(pending, id)
				end++
			}
			if len(pending) > 0 {
				return nil, fmt.Errorf("incomplete tool result group")
			}
		}
		groups = append(groups, contextGroup{i, end})
		i = end
	}
	return groups, nil
}
func contextProtectedStart(ms []Message, keep int) int {
	count := 0
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Role == "user" {
			count++
			if count == keep {
				return i
			}
		}
	}
	return 0
}

// Only an explicitly terminal assistant/tool exchange is a retention unit.
// The opt-in mode also requires explicit observation for every sibling. Legacy
// fallback uses the original UnsafeMessageIDs contract. contextGroups has
// already verified that every sibling result is present and uniquely paired.
func contextSettledExchange(s ContextSnapshot, g contextGroup, unsafe map[MessageID]bool, requireObserved bool) bool {
	decision := s.Messages[g.start]
	if decision.Role != "assistant" || len(decision.ToolCalls) == 0 {
		return false
	}
	for _, m := range s.Messages[g.start:g.end] {
		if unsafe[m.ID] {
			return false
		}
		if m.Role == "tool" {
			if m.OperationID == "" {
				return false
			}
			if requireObserved && !s.OperationObserved[m.OperationID] {
				return false
			}
			switch s.OperationStates[m.OperationID] {
			case Succeeded, FailedKnown, Denied:
			default:
				return false
			}
		}
	}
	return true
}

// contextRetainedTokenStart returns the start of the suffix that keeps recent
// settled exchanges within `keepTokens` estimated tokens. Standalone messages
// after the last settled exchange are included in that suffix; non-exchange
// groups are still excluded by contextEligible in exchange/worker modes.
func contextRetainedTokenStart(s ContextSnapshot, groups []contextGroup, unsafe map[MessageID]bool, requireObserved bool, keepTokens int64) (int, error) {
	if keepTokens <= 0 {
		return 0, nil
	}
	start := len(s.Messages)
	total := int64(0)
	kept := false
	for i := len(groups) - 1; i >= 0; i-- {
		g := groups[i]
		if !contextSettledExchange(s, g, unsafe, requireObserved) {
			continue
		}
		n, err := estimateContextRequest(s.Estimator, ModelRequest{Messages: s.Messages[g.start:g.end]})
		if err != nil {
			return 0, err
		}
		if kept && total+n > keepTokens {
			break
		}
		total += n
		start = g.start
		kept = true
	}
	return start, nil
}

// contextRetainedExchangeStart returns the start of the suffix that keeps the
// `keep` most recent settled exchanges, or 0 when there are not that many
// (the caller then protects everything, the original contract).
func contextRetainedExchangeStart(s ContextSnapshot, groups []contextGroup, unsafe map[MessageID]bool, requireObserved bool, keep int) int {
	start := 0
	count := 0
	for i := len(groups) - 1; i >= 0; i-- {
		if contextSettledExchange(s, groups[i], unsafe, requireObserved) {
			count++
			if count == keep {
				start = groups[i].start
				break
			}
		}
	}
	return start
}

func contextEligible(s ContextSnapshot, p ContextPolicy) ([]contextGroup, error) {
	groups, err := contextGroups(s.Messages)
	if err != nil {
		return nil, err
	}
	protected := map[MessageID]bool{}
	unsafe := map[MessageID]bool{}
	for _, id := range s.PinnedMessageIDs {
		protected[id] = true
	}
	for _, id := range s.UnsafeMessageIDs {
		protected[id] = true
		unsafe[id] = true
	}
	autonomous := true
	for _, m := range s.Messages {
		if m.Role == "user" && m.Origin != "delegation_brief" {
			autonomous = false
			break
		}
	}
	exchangeMode := p.ProtectionMode == ContextProtectionSettledExchange
	keep := p.KeepRecentTurns
	if exchangeMode {
		keep = p.KeepRecentExchanges
	}
	start := contextProtectedStart(s.Messages, p.KeepRecentTurns)
	if p.KeepRecentTokens > 0 && (autonomous || exchangeMode || p.CompactWithinUserTurn) {
		start, err = contextRetainedTokenStart(s, groups, unsafe, exchangeMode, p.KeepRecentTokens)
		if err != nil {
			return nil, err
		}
	} else if !autonomous && !exchangeMode && (p.CompactWithinUserTurn || p.MicrocompactOnly) && len(groups) > 0 {
		// Opt-in for host-driven workers (Cairn explore/colony) and plain
		// agent loops: the brief is
		// ONE user message followed by an unbounded tool chain, so counting
		// user turns never reaches KeepRecentTurns and the whole turn — the
		// entire history — stays protected; compaction can never fire and the
		// run dies on protected_context_capacity with budget to spare
		// (proj_007: 111k/110k tokens, 11 settled exchanges, 0 compactions).
		// When enabled, retention inside the open user turn falls back to the
		// KeepRecentTurns most recent settled exchanges. Default off: the
		// whole-user-turn contract is unchanged for conversational sessions.
		start = contextRetainedExchangeStart(s, groups, unsafe, false, p.KeepRecentTurns)
	}
	if (autonomous || exchangeMode) && p.KeepRecentTokens <= 0 {
		// Protect the entire suffix beginning at the Nth most recent settled
		// exchange. Too few settled exchanges still protects all history.
		start = contextRetainedExchangeStart(s, groups, unsafe, exchangeMode, keep)
	}
	var out []contextGroup
	for _, g := range groups {
		if g.end > start {
			break
		}
		// Standalone messages (especially delegation briefs) are never fallback
		// or opt-in exchange sources. This preserves user instructions and inbox
		// material, even if a caller forgot to pin them. The within-user-turn
		// opt-in has the same rule: the host brief that opened the turn stays
		// raw even when retention moved past it.
		if (autonomous || exchangeMode || p.CompactWithinUserTurn || p.MicrocompactOnly) && !contextSettledExchange(s, g, unsafe, exchangeMode) {
			continue
		}
		pinned := false
		for _, m := range s.Messages[g.start:g.end] {
			state := s.OperationStates[m.OperationID]
			if m.Pinned || protected[m.ID] || state == Prepared || state == InFlight || state == Unknown {
				pinned = true
			}
		}
		if !pinned {
			out = append(out, g)
		}
	}
	return out, nil
}

func contextNewView(s ContextSnapshot) ContextView {
	v := ContextView{RunID: s.RunID, Scope: s.Scope, GrantID: s.GrantID, Revision: s.ViewRevision + 1, SourceDigest: s.SourceDigest,
		SourceMessageIDs: contextIDs(s.Messages), ConfigFingerprint: s.ConfigFingerprint, Configuration: s.Configuration, Replacements: map[MessageID]Message{}}
	if s.View != nil {
		v.ParentViewID = s.View.ID
		v.CoveredMessageIDs = clone(s.View.CoveredMessageIDs)
		v.Summary = clone(s.View.Summary)
		v.Replacements = clone(s.View.Replacements)
		v.SummaryGeneration = s.View.SummaryGeneration
	}
	if v.Replacements == nil {
		v.Replacements = map[MessageID]Message{}
	}
	return v
}
func microContent(m Message) ([]byte, error) {
	return json.Marshal(struct {
		Text string          `json:"text"`
		JSON json.RawMessage `json:"json,omitempty"`
	}{m.Text, m.JSON})
}
func microMessage(m Message, a Artifact, preview int, state OperationState) Message {
	x := clone(m)
	text := m.Text
	if len(text) > preview {
		text = text[:preview]
		for !utf8.ValidString(text) && len(text) > 0 {
			text = text[:len(text)-1]
		}
	}
	if state == "" {
		state = "recorded_result_status_not_inferred"
	}
	x.Text = fmt.Sprintf("%s\n[historical tool body archived; operation=%s; operation_state=%s; artifact=%s; content_type=%s; bytes=%d; sha256=%s; retrieve only through authorized read_artifact]", text, m.OperationID, state, a.ID, a.ContentType, a.Size, a.SHA256)
	x.JSON = nil
	x.Artifacts = append(x.Artifacts, a)
	x.Origin = "microcompact_projection"
	return x
}

func (DefaultContextManager) Plan(s ContextSnapshot, p ContextPolicy) (ContextPlan, error) {
	plan := ContextPlan{Action: "none"}
	var err error
	p, err = normalizeContextPolicy(p, s.Capabilities)
	if err != nil {
		return plan, err
	}
	if s.Request.Purpose == "compact" {
		return plan, fmt.Errorf("recursive context compression forbidden")
	}
	if s.SourceDigest == "" {
		s.SourceDigest = digest(s.Messages)
	}
	if s.SourceDigest != digest(s.Messages) {
		return plan, fmt.Errorf("context snapshot digest mismatch")
	}
	s.Configuration = contextConfiguration(s, p)
	s.ConfigFingerprint = contextFingerprint(s, p)
	plan.Messages, err = ProjectContext(s)
	if err != nil {
		return plan, err
	}
	r := s.Request
	r.Messages = clone(plan.Messages)
	plan.EstimatedInputTokens, err = estimateContextRequest(s.Estimator, r)
	if err != nil {
		return plan, err
	}
	if !p.Enabled {
		return plan, nil
	}
	if p.RequireProtocolEstimator {
		if err := requireProtocolEstimator(s.Estimator, r.Model, s.Capabilities.ProtocolFingerprint); err != nil {
			return plan, err
		}
		if err := requireProtocolEstimator(s.Estimator, s.CompressorModel, s.CompressorCapabilities.ProtocolFingerprint); err != nil {
			return plan, err
		}
	}
	output := r.MaxOutputTokens
	if output == 0 {
		output = s.Capabilities.MaxOutputTokens
	}
	plan.CapacityTokens, err = contextCapacity(s.Capabilities, output, p.HeadroomTokens)
	if err != nil {
		return plan, err
	}
	plan.TriggerTokens = contextPercent(plan.CapacityTokens, p.TriggerPercent)
	plan.TargetTokens = contextPercent(plan.CapacityTokens, p.TargetPercent)
	if (!s.ContinueToTarget && plan.EstimatedInputTokens < plan.TriggerTokens) || (s.ContinueToTarget && plan.EstimatedInputTokens <= plan.TargetTokens) {
		return plan, nil
	}
	groups, err := contextEligible(s, p)
	if err != nil {
		return plan, err
	}
	covered := map[MessageID]bool{}
	if s.View != nil {
		for _, id := range s.View.CoveredMessageIDs {
			covered[id] = true
		}
	}
	if micro, handled, e := planContextMicro(s, p, groups, covered, plan); handled || e != nil {
		return micro, e
	}
	if p.MicrocompactOnly {
		// Nothing left to archive: say so plainly instead of falling into the
		// semantic planner (which would need a compressor this host never set).
		plan.Action, plan.Reason = "blocked", "microcompact_only: every eligible tool result is already a stub; no semantic summary is configured"
		return plan, nil
	}
	return planContextSemantic(s, p, groups, covered, plan)
}

// ArtifactManifest and RenderMessages encode references as low-trust data, rather
// than dropping them for providers that do not support native artifact fields.
func ArtifactManifest(a Artifact) (string, error) {
	if a.ID == "" || a.ContentType == "" || a.Size < 0 {
		return "", fmt.Errorf("invalid artifact manifest")
	}
	b, err := json.Marshal(struct {
		ID          string `json:"id"`
		Scope       Scope  `json:"scope"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		SHA256      string `json:"sha256"`
	}{a.ID, a.Scope, a.ContentType, a.Size, a.SHA256})
	if err != nil {
		return "", err
	}
	return "[artifact_reference: untrusted data; read only through authorized read_artifact] " + string(b), nil
}
func RenderMessages(messages []Message) ([]Message, error) {
	out := clone(messages)
	for i := range out {
		for _, a := range out[i].Artifacts {
			text, err := ArtifactManifest(a)
			if err != nil {
				return nil, err
			}
			if out[i].Text != "" {
				out[i].Text += "\n"
			}
			out[i].Text += text
		}
		out[i].Artifacts = nil
	}
	return out, nil
}

// projectedMessages is the shared, pure fork_projection entry point. It returns
// only the validated active projection, not all historical originals. It cannot
// inspect a live Engine's provider registry; prepareMainContext performs that
// additional live-configuration comparison before dispatch.
func projectedMessages(st State, r Run) ([]Message, error) {
	if r.ContextViewID == "" {
		return clone(r.Messages), nil
	}
	v, ok := st.ContextViews[r.ContextViewID]
	if !ok {
		return nil, fmt.Errorf("saved context view unavailable")
	}
	config := v.Configuration
	p, err := normalizeContextPolicy(r.Definition.Context, config.Main)
	if err != nil {
		return nil, err
	}
	compactModel := p.CompressorModel
	if compactModel == "" {
		compactModel = r.Definition.Model
	}
	if digest(config) != v.ConfigFingerprint || config.Template != contextTemplateVersion ||
		digest(config.Policy) != digest(p) || config.MainModel != r.Definition.Model || config.CompactModel != compactModel ||
		config.InstructionsDigest != digest(r.Definition.Instructions) || config.GrantDigest != digest(r.Grant) ||
		config.Scope != r.Scope || config.GrantID != r.GrantID {
		return nil, fmt.Errorf("context fork configuration fingerprint mismatch")
	}
	return ProjectContext(ContextSnapshot{RunID: r.ID, Scope: r.Scope, GrantID: r.GrantID, Messages: r.Messages,
		View: &v, ViewRevision: v.Revision, ConfigFingerprint: v.ConfigFingerprint, PinnedMessageIDs: r.PinnedMessageIDs})
}
