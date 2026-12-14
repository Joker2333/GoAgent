package agent

// cloneState copies the transaction envelope without serializing it. All
// mutable persisted data is detached, including maps/slices nested inside v0.2
// records. Nil and non-nil empty collections, and raw JSON bytes, are preserved.
// Value types (including immutable time.Time values) are copied by assignment;
// this deliberately does not reflect over locks or host plugin implementations.
// Non-persisted ContextSnapshot plugins retain their live host identity, rather
// than pretending to copy their implementation. See cloneContextSnapshot.
func cloneState(s State) State {
	out := s
	out.Sessions = stateCloneMap(s.Sessions, func(v SessionRecord) SessionRecord {
		v.Messages = stateCloneSlice(v.Messages, cloneMessage)
		return v
	})
	out.Runs = stateCloneMap(s.Runs, cloneRun)
	out.Operations = stateCloneMap(s.Operations, cloneOperation)
	out.Requests = stateCloneMap(s.Requests, func(v RequestRecord) RequestRecord {
		v.Request = cloneModelRequest(v.Request)
		v.Response = cloneModelResponse(v.Response)
		v.Error = stateClonePointer(v.Error, nil)
		return v
	})
	out.Artifacts = stateCloneMap(s.Artifacts, nil)
	out.Signals = stateCloneMap(s.Signals, func(v SignalReceipt) SignalReceipt {
		v.Signal.Resolution = stateClonePointer(v.Signal.Resolution, cloneToolResult)
		return v
	})
	out.Boundaries = stateCloneMap(s.Boundaries, func(v Boundary) Boundary {
		v.Run = cloneRun(v.Run)
		return v
	})
	out.Events = stateCloneSlice(s.Events, nil)
	out.ContextViews = stateCloneMap(s.ContextViews, cloneContextView)
	out.Compactions = stateCloneMap(s.Compactions, cloneCompactionRecord)
	out.AgentLinks = stateCloneMap(s.AgentLinks, nil)
	out.Grants = stateCloneMap(s.Grants, cloneCapabilityGrant)
	out.Waits = stateCloneMap(s.Waits, func(v WaitRecord) WaitRecord {
		v.Targets = stateCloneSlice(v.Targets, nil)
		v.Requires = stateCloneSlice(v.Requires, nil)
		return v
	})
	out.Inboxes = stateCloneMap(s.Inboxes, func(v []AgentMessage) []AgentMessage {
		return stateCloneSlice(v, nil)
	})
	out.WakeIntents = stateCloneMap(s.WakeIntents, nil)
	out.Trees = stateCloneMap(s.Trees, nil)
	out.StopIntents = stateCloneMap(s.StopIntents, nil)
	out.Commands = stateCloneMap(s.Commands, func(v CommandReceipt) CommandReceipt {
		v.Result = cloneToolResult(v.Result)
		return v
	})
	out.HostCommands = stateCloneMap(s.HostCommands, func(v []HostCommandRecord) []HostCommandRecord {
		return stateCloneSlice(v, func(v HostCommandRecord) HostCommandRecord {
			v.Call = cloneToolCall(v.Call)
			return v
		})
	})
	out.BudgetAccounts = stateCloneMap(s.BudgetAccounts, func(v BudgetAccount) BudgetAccount {
		v.Operations = stateCloneMap(v.Operations, nil)
		return v
	})
	out.Reservations = stateCloneMap(s.Reservations, func(v TokenReservation) TokenReservation {
		v.Accounts = stateCloneSlice(v.Accounts, nil)
		return v
	})
	out.Capabilities = stateCloneMap(s.Capabilities, func(v []CapabilityRecord) []CapabilityRecord {
		return stateCloneSlice(v, nil)
	})
	out.TreeContexts = stateCloneMap(s.TreeContexts, func(v map[string]string) map[string]string {
		return stateCloneMap(v, nil)
	})
	return out
}

func cloneRun(v Run) Run {
	v.Grant = cloneCapabilityGrant(v.Grant)
	v.Roles = stateCloneMap(v.Roles, cloneAgentDefinition)
	v.PinnedMessageIDs = stateCloneSlice(v.PinnedMessageIDs, nil)
	v.DeferredFinish = stateClonePointer(v.DeferredFinish, func(v DeferredFinish) DeferredFinish {
		v.Result = cloneResult(v.Result)
		return v
	})
	v.Definition = cloneAgentDefinition(v.Definition)
	v.Input = stateCloneSlice(v.Input, nil)
	v.Pending = stateClonePointer(v.Pending, nil)
	v.Operations = stateCloneSlice(v.Operations, nil)
	v.Messages = stateCloneSlice(v.Messages, cloneMessage)
	v.Queue = stateCloneSlice(v.Queue, cloneToolCall)
	v.VerificationQueue = stateCloneSlice(v.VerificationQueue, cloneToolCall)
	v.VerificationChecks = stateCloneSlice(v.VerificationChecks, nil)
	v.RequestIDs = stateCloneSlice(v.RequestIDs, nil)
	v.Checklist = stateCloneSlice(v.Checklist, nil)
	v.Verdicts = stateCloneSlice(v.Verdicts, func(v Verdict) Verdict {
		v.ReadOnlyChecks = stateCloneSlice(v.ReadOnlyChecks, cloneToolCall)
		v.Checklist = stateCloneSlice(v.Checklist, nil)
		v.Evidence = stateCloneSlice(v.Evidence, nil)
		return v
	})
	v.Result = cloneResult(v.Result)
	return v
}

func cloneAgentDefinition(v AgentDefinition) AgentDefinition {
	v.Delegation.AllowedRoles = stateCloneSlice(v.Delegation.AllowedRoles, nil)
	v.ResourceLimits = stateCloneSlice(v.ResourceLimits, nil)
	v.Tools = stateCloneSlice(v.Tools, nil)
	v.Acceptance = stateCloneSlice(v.Acceptance, nil)
	v.RecoverableFailures = stateCloneSlice(v.RecoverableFailures, nil)
	v.Context = cloneContextPolicy(v.Context)
	return v
}

func cloneCapabilityGrant(v CapabilityGrant) CapabilityGrant {
	v.Tools = stateCloneSlice(v.Tools, nil)
	v.Artifacts = stateCloneSlice(v.Artifacts, nil)
	v.Resources = stateCloneSlice(v.Resources, nil)
	return v
}

func cloneMessage(v Message) Message {
	v.JSON = stateCloneSlice(v.JSON, nil)
	v.ToolCalls = stateCloneSlice(v.ToolCalls, cloneToolCall)
	v.Artifacts = stateCloneSlice(v.Artifacts, nil)
	return v
}

func cloneToolCall(v ToolCall) ToolCall {
	v.Arguments = stateCloneSlice(v.Arguments, nil)
	return v
}

func cloneToolResult(v ToolResult) ToolResult {
	v.JSON = stateCloneSlice(v.JSON, nil)
	v.Artifacts = stateCloneSlice(v.Artifacts, nil)
	v.Error = stateClonePointer(v.Error, nil)
	return v
}

func cloneResult(v Result) Result {
	v.JSON = stateCloneSlice(v.JSON, nil)
	v.Artifacts = stateCloneSlice(v.Artifacts, nil)
	v.Error = stateClonePointer(v.Error, nil)
	v.Produces = stateCloneSlice(v.Produces, nil)
	return v
}

func cloneOperation(v Operation) Operation {
	v.Resources = stateCloneSlice(v.Resources, nil)
	v.Arguments = stateCloneSlice(v.Arguments, nil)
	v.Attempts = stateCloneSlice(v.Attempts, nil)
	v.Approval = stateClonePointer(v.Approval, nil)
	v.Result = cloneToolResult(v.Result)
	return v
}

func cloneModelRequest(v ModelRequest) ModelRequest {
	v.Snapshot = stateClonePointer(v.Snapshot, func(v StepSnapshot) StepSnapshot {
		v.Checklist = stateCloneSlice(v.Checklist, nil)
		return v
	})
	v.Messages = stateCloneSlice(v.Messages, cloneMessage)
	v.Tools = stateCloneSlice(v.Tools, func(v ToolSchema) ToolSchema {
		v.Schema = stateCloneSlice(v.Schema, nil)
		return v
	})
	return v
}

func cloneModelResponse(v ModelResponse) ModelResponse {
	v.JSON = stateCloneSlice(v.JSON, nil)
	v.RawUsage = stateCloneSlice(v.RawUsage, nil)
	v.Calls = stateCloneSlice(v.Calls, cloneToolCall)
	return v
}

func cloneContextSummary(v ContextSummary) ContextSummary {
	v.Attempted = stateCloneSlice(v.Attempted, nil)
	v.Progress = stateCloneSlice(v.Progress, nil)
	v.Failures = stateCloneSlice(v.Failures, nil)
	v.OpenQuestions = stateCloneSlice(v.OpenQuestions, nil)
	v.Inferences = stateCloneSlice(v.Inferences, nil)
	v.References = stateCloneSlice(v.References, nil)
	return v
}

func cloneContextView(v ContextView) ContextView {
	v.SourceMessageIDs = stateCloneSlice(v.SourceMessageIDs, nil)
	v.CoveredMessageIDs = stateCloneSlice(v.CoveredMessageIDs, nil)
	v.Configuration.Policy = cloneContextPolicy(v.Configuration.Policy)
	v.Summary = stateClonePointer(v.Summary, cloneContextSummary)
	v.SummaryRef = stateClonePointer(v.SummaryRef, nil)
	v.Replacements = stateCloneMap(v.Replacements, cloneMessage)
	return v
}

func cloneContextSnapshot(v ContextSnapshot) ContextSnapshot {
	// Estimator and Compressor are json:"-" live host dependencies. Preserve
	// their identity, including typed nils, without invoking or copying plugins,
	// mutexes or closures. Only the snapshot's data receives isolation. Normal
	// compaction planning clears both interfaces before durable persistence;
	// custom in-memory snapshots may retain them and must synchronize host state.
	v.Messages = stateCloneSlice(v.Messages, cloneMessage)
	v.Request = cloneModelRequest(v.Request)
	v.View = stateClonePointer(v.View, cloneContextView)
	v.PinnedMessageIDs = stateCloneSlice(v.PinnedMessageIDs, nil)
	v.UnsafeMessageIDs = stateCloneSlice(v.UnsafeMessageIDs, nil)
	v.OperationStates = stateCloneMap(v.OperationStates, nil)
	v.OperationObserved = stateCloneMap(v.OperationObserved, nil)
	v.ToolArtifacts = stateCloneMap(v.ToolArtifacts, nil)
	v.Configuration.Policy = cloneContextPolicy(v.Configuration.Policy)
	return v
}

func cloneContextPolicy(v ContextPolicy) ContextPolicy {
	// The quality descriptor is small, data-only host configuration. Keep nil
	// distinct from an explicit policy and isolate nested fact source ID slices.
	v.Quality = cloneSummaryQuality(v.Quality)
	return v
}

func cloneCompactionInput(v CompactionInput) CompactionInput {
	v.Snapshot = cloneContextSnapshot(v.Snapshot)
	v.Messages = stateCloneSlice(v.Messages, cloneMessage)
	v.SourceMessageIDs = stateCloneSlice(v.SourceMessageIDs, nil)
	return v
}

func cloneCompactionRecord(v CompactionRecord) CompactionRecord {
	v.Input = cloneCompactionInput(v.Input)
	v.Summary = stateClonePointer(v.Summary, cloneContextSummary)
	v.Error = stateClonePointer(v.Error, nil)
	return v
}

// stateCloneSlice always uses fresh, length-sized storage, including for a
// non-nil empty slice. A nil transform means the elements are immutable values.
func stateCloneSlice[S ~[]E, E any](in S, transform func(E) E) S {
	if in == nil {
		return nil
	}
	out := make(S, len(in))
	if transform == nil {
		copy(out, in)
	} else {
		for i, v := range in {
			out[i] = transform(v)
		}
	}
	return out
}

func stateCloneMap[K comparable, V any](in map[K]V, transform func(V) V) map[K]V {
	if in == nil {
		return nil
	}
	out := make(map[K]V, len(in))
	for k, v := range in {
		if transform != nil {
			v = transform(v)
		}
		out[k] = v
	}
	return out
}

func stateClonePointer[V any](in *V, transform func(V) V) *V {
	if in == nil {
		return nil
	}
	v := *in
	if transform != nil {
		v = transform(v)
	}
	return &v
}
