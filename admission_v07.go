package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// MeteringStatus describes accounting, NOT executable content. Only a trusted
// adapter may assert Settled after an authoritative protocol terminator and
// complete, internally consistent usage. It never clears historic exposure.
type MeteringStatus string

const (
	MeteringSettled MeteringStatus = "settled"
	MeteringPartial MeteringStatus = "partial"
	MeteringUnknown MeteringStatus = "unknown"
)

// DecisionAdmissionPolicy is opt-in. Bounds are host registration metadata,
// never model arguments. Rejected batches are neither queued nor canonical
// tool calls. MaxReplans counts additional, independently charged requests per
// consecutive rejection episode; zero pauses immediately.
type DecisionAdmissionPolicy struct {
	MaxCalls            int  `json:"max_calls,omitempty"`
	MaxBatchResultBytes int  `json:"max_batch_result_bytes,omitempty"`
	RequireResultBounds bool `json:"require_result_bounds,omitempty"`
	CheckNextRequest    bool `json:"check_next_request,omitempty"`
	MaxReplans          int  `json:"max_replans,omitempty"`
	// StrictTools keeps a call to a tool the role was not given fatal — the
	// denial it gets without admission — while a call that merely violates a
	// permitted tool's schema is still fed back. For a role whose permitted
	// tools are the contract (an independent reviewer) a forbidden call must
	// fail it; a slip in the arguments of an allowed tool must not.
	StrictTools bool `json:"strict_tools,omitempty"`
}

// errForbiddenTool marks a decision that called a tool outside the tools the
// role was given while StrictTools is set. The caller fails the run with the
// denial such a call gets without admission.
var errForbiddenTool = errors.New("tool is not allowed by the frozen agent definition")

func (p DecisionAdmissionPolicy) enabled() bool {
	return p.MaxCalls > 0 || p.MaxBatchResultBytes > 0 || p.RequireResultBounds || p.CheckNextRequest
}
func (p DecisionAdmissionPolicy) validate() error {
	if p.MaxCalls < 0 || p.MaxBatchResultBytes < 0 || p.MaxReplans < 0 || p.MaxReplans > 32 {
		return fmt.Errorf("invalid decision admission limits (MaxReplans must be <=32)")
	}
	if p.CheckNextRequest && !p.RequireResultBounds {
		return fmt.Errorf("next-request admission requires declared result bounds")
	}
	return nil
}

// Diagnostic adds machine-readable detail while preserving compatible StopReason.
// Estimates remain estimates: an arbitrary host tokenizer or provider protocol
// is not certified as an upper bound by the runtime.
type Diagnostic struct {
	Code                 string                `json:"code,omitempty"`
	Message              string                `json:"message,omitempty"`
	RequestID            RequestID             `json:"request_id,omitempty"`
	CapacityTokens       int64                 `json:"capacity_tokens,omitempty"`
	EstimatedInputTokens int64                 `json:"estimated_input_tokens,omitempty"`
	FixedTokens          int64                 `json:"fixed_tokens,omitempty"`
	ProtectedTokens      int64                 `json:"protected_tokens,omitempty"`
	ResultBytes          int64                 `json:"result_bytes,omitempty"`
	Calls                int                   `json:"calls,omitempty"`
	Estimator            TokenEstimateMetadata `json:"estimator"`
	SuggestedAction      string                `json:"suggested_action,omitempty"`
}

func (c *controller) decisionAdmission(req ModelRequest, response ModelResponse, calls []ToolCall) (Diagnostic, error) {
	p := c.run.Definition.DecisionAdmission
	if !p.enabled() {
		return Diagnostic{}, nil
	}
	// With admission opted in, a call that violates its tool schema is a model
	// mistake to be fed back and re-planned (bounded by MaxReplans), never a
	// kernel fault that ends the run at prepare time. Runs without the policy
	// keep the upstream prepare-time schema fault semantics.
	for _, call := range calls {
		if err := c.engine.gateway.validateArguments(c.run.Definition, call); err != nil {
			return Diagnostic{RequestID: req.ID, Calls: len(calls), Code: "decision_arguments_invalid",
				Message:         fmt.Sprintf("whole batch rejected: %s arguments violate the tool schema: %v; no calls executed; resend arguments that match the tool's JSON schema", call.Name, err),
				SuggestedAction: "Correct the arguments to the tool's JSON schema; omit unknown fields."}, nil
		}
	}
	d := Diagnostic{RequestID: req.ID, Calls: len(calls), Estimator: DescribeTokenEstimator(c.engine.cfg.TokenEstimator, req.Model), SuggestedAction: "Use fewer calls and bounded smaller pages; host may explicitly change limits."}
	if p.MaxCalls > 0 && len(calls) > p.MaxCalls {
		d.Code = "decision_call_limit"
		d.Message = fmt.Sprintf("whole batch rejected: %d calls exceed host limit %d; no calls executed", len(calls), p.MaxCalls)
		return d, nil
	}
	sizes := make([]int, len(calls))
	for i, call := range calls {
		var ref ToolRef
		for _, s := range req.Tools {
			if s.Name == call.Name {
				ref = ToolRef{s.Name, s.Version}
				break
			}
		}
		entry, ok := c.engine.gateway.tools[ref]
		if !ok {
			if p.StrictTools {
				// errForbiddenTool fails the run at the caller; it is never a
				// diagnostic to re-plan on.
				return Diagnostic{}, fmt.Errorf("%w: %s", errForbiddenTool, call.Name)
			}
			d.Code = "decision_tool_unavailable"
			d.Message = "whole batch rejected: unavailable tool"
			return d, nil
		}
		n := entry.definition.MaxResultBytes
		// Built-in read_context bounds come from kernel limits and its frozen
		// validated range, not a model-supplied claim about returned volume.
		if n == 0 && call.Name == "read_context" {
			var a contextReadArgs
			if json.Unmarshal(call.Arguments, &a) == nil {
				if a.Action == "index" {
					n = c.engine.cfg.Limits.MaxArtifactReadBytes + 128
				} else if a.Action == "read" {
					length := a.Length
					if length == 0 {
						length = 4096
					}
					if length > 0 && length <= 65536 {
						n = 6*length + 6*len(call.Arguments) + 2048
					}
				}
			}
		}
		if n <= 0 && p.RequireResultBounds {
			d.Code = "decision_result_bound_missing"
			d.Message = "whole batch rejected: host result bound missing for " + call.Name
			return d, nil
		}
		if n > 0 {
			total, e := budgetAdd(d.ResultBytes, int64(n))
			if e != nil {
				return d, e
			}
			d.ResultBytes = total
			sizes[i] = n
		}
	}
	if p.MaxBatchResultBytes > 0 && d.ResultBytes > int64(p.MaxBatchResultBytes) {
		d.Code = "decision_result_limit"
		d.Message = "whole batch rejected: declared aggregate result bytes exceed host limit"
		return d, nil
	}
	if !p.CheckNextRequest {
		return Diagnostic{}, nil
	}
	caps := c.engine.cfg.ModelCapabilities[req.Model]
	headroom := c.run.Definition.Context.HeadroomTokens
	if headroom == 0 {
		headroom = DefaultContextPolicy().HeadroomTokens
	}
	capacity, err := contextCapacity(caps, req.MaxOutputTokens, headroom)
	if err != nil {
		return d, err
	}
	d.CapacityTokens = capacity
	// Measure the COMPLETE frozen projection, including instructions, tool schemas,
	// assistant call arguments, role/ID framing, and pessimistic encoded bodies.
	// A serialized ToolResult bound already counts inner escaping. Backslashes
	// reserve another JSON-encoding layer plus per-result framing/manifest slack.
	predicted := clone(req)
	predicted.Messages = append(predicted.Messages, Message{Role: "assistant", Text: response.Text, ToolCalls: clone(calls)})
	for i, call := range calls {
		if sizes[i] > c.engine.cfg.Limits.MaxRequestBytes {
			d.Code = "decision_next_context"
			d.Message = "whole batch rejected: result bound exceeds request byte limit"
			return d, nil
		}
		predicted.Messages = append(predicted.Messages, Message{ID: MessageID(strings.Repeat("m", 64)), Role: "tool", ToolCallID: call.ID, OperationID: OperationID(strings.Repeat("o", 64)), Text: strings.Repeat("\\", sizes[i]) + strings.Repeat("x", 256)})
	}
	raw, err := json.Marshal(predicted)
	if err != nil {
		return d, err
	}
	if len(raw) > c.engine.cfg.Limits.MaxRequestBytes {
		d.Code = "decision_next_request_bytes"
		d.Message = "whole batch rejected: predicted complete request exceeds byte limit"
		return d, nil
	}
	d.EstimatedInputTokens, err = c.estimateRequest(predicted)
	if err != nil {
		return d, err
	}
	fixed := clone(predicted)
	fixed.Messages = nil
	d.FixedTokens, _ = c.estimateRequest(fixed)
	if d.EstimatedInputTokens > capacity {
		d.Code = "decision_next_context"
		d.Message = fmt.Sprintf("whole batch rejected: estimated next request %d exceeds capacity %d", d.EstimatedInputTokens, capacity)
		return d, nil
	}
	return Diagnostic{}, nil
}

func (c *controller) rejectDecision(req ModelRequest, d Diagnostic) error {
	if err := c.commit("decision_rejected", "", req.ID, func(st *State, r *Run) error {
		q, ok := st.Requests[req.ID]
		if !ok || !q.UsageSettled {
			return ErrConflict
		}
		q.DecisionRejection = d
		st.Requests[req.ID] = q
		r.AdmissionRejections++
		r.AdmissionRetryCount++
		r.AdmissionFeedback = d.Message
		r.Diagnostic = d
		return nil
	}); err != nil {
		return err
	}
	if c.run.AdmissionRetryCount > c.run.Definition.DecisionAdmission.MaxReplans {
		return c.suspend(ReasonContext, "decision admission replan limit reached: "+d.Message, "")
	}
	return nil
}

func settleResponseMetering(r *ModelResponse, failed bool) {
	if failed && !(r.Metering == MeteringSettled && !r.Usage.Unknown) {
		r.Usage.Unknown = true
	}
	if r.Metering == MeteringUnknown || r.Metering == MeteringPartial {
		r.Usage.Unknown = true
	}
}
