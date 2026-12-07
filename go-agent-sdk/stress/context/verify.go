package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// groups independently checks whole parallel tool exchanges, not SDK Plan output.
func groups(ms []agent.Message) ([][]agent.Message, error) {
	out := [][]agent.Message{}
	for i := 0; i < len(ms); {
		m := ms[i]
		end := i + 1
		if m.Role == "tool" {
			return nil, fmt.Errorf("orphan tool message %s", m.ID)
		}
		if len(m.ToolCalls) > 0 {
			if m.Role != "assistant" {
				return nil, fmt.Errorf("non-assistant calls %s", m.ID)
			}
			pending := map[string]bool{}
			for _, c := range m.ToolCalls {
				if c.ID == "" || pending[c.ID] {
					return nil, fmt.Errorf("duplicate/empty call %s", c.ID)
				}
				pending[c.ID] = true
			}
			for end < len(ms) && ms[end].Role == "tool" {
				if !pending[ms[end].ToolCallID] {
					return nil, fmt.Errorf("unmatched sibling %s", ms[end].ToolCallID)
				}
				delete(pending, ms[end].ToolCallID)
				end++
			}
			if len(pending) > 0 {
				return nil, fmt.Errorf("incomplete exchange decision=%s missing=%v", m.ID, pending)
			}
		}
		out = append(out, ms[i:end])
		i = end
	}
	return out, nil
}
func recentIDs(ms []agent.Message, keep int) map[agent.MessageID]bool {
	gs, _ := groups(ms)
	ids := map[agent.MessageID]bool{}
	n := 0
	for i := len(gs) - 1; i >= 0; i-- {
		g := gs[i]
		if len(g[0].ToolCalls) == 0 {
			continue
		}
		n++
		if n > keep {
			break
		}
		for _, m := range g {
			ids[m.ID] = true
		}
	}
	return ids
}
func verify(st agent.State, rootID agent.RunID, f *fixture, artifacts agent.ArtifactStore, caps map[string]agent.ModelCapabilities, report *result) []string {
	errors := []string{}
	fail := func(category, format string, args ...any) {
		report.Checks[category] = false
		errors = append(errors, fmt.Sprintf(category+": "+format, args...))
	}
	for _, name := range []string{"one_continuous_tree", "child_completed_parent_joined", "duration_and_turn_minima", "payload_exact_once_and_immutable", "summary_not_canonical", "complete_tool_groups", "recent_suffix_raw", "window_admission", "request_dispatch_and_usage_settlement", "local_and_ancestor_budget_consistency", "compaction_sources_references_and_reduction", "artifact_read_sha_and_body", "context_mode_exercised"} {
		report.Checks[name] = true
	}
	report.BudgetAccounts = st.BudgetAccounts
	root, ok := st.Runs[rootID]
	if !ok {
		fail("one_continuous_tree", "missing root %s", rootID)
		return errors
	}
	var child agent.Run
	children := 0
	for _, r := range st.Runs {
		if r.ParentRunID == rootID {
			child = r
			children++
		}
	}
	report.ChildID = child.ID
	if len(st.Runs) != 2 || len(st.Sessions) != 2 || children != 1 || len(st.AgentLinks) != 1 || st.Trees[rootID].TotalSpawns != 1 || child.RootRunID != rootID || child.Depth != 1 || child.ContextSeed.Mode != agent.SeedIsolated {
		fail("one_continuous_tree", "runs=%d sessions=%d children=%d links=%d spawns=%d", len(st.Runs), len(st.Sessions), children, len(st.AgentLinks), st.Trees[rootID].TotalSpawns)
	}
	// Closed is set by the explicit close_agent cancellation command, NOT by
	// successful wait_agents. Completion + the joined receipt are the contract.
	if root.State != agent.Completed || child.State != agent.Completed {
		fail("child_completed_parent_joined", "root=%s/%s child=%s/%s", root.State, root.Reason, child.State, child.Reason)
	}
	joined := false
	for _, m := range root.Messages {
		if m.Role == "tool" {
			var w agent.WaitResult
			_ = json.Unmarshal(m.JSON, &w)
			if len(w.Results) == 1 && w.Results[0].RunID == child.ID && w.Results[0].State == agent.Completed && !w.TimedOut {
				joined = true
			}
		}
	}
	var rootResult struct {
		Joined agent.RunID `json:"joined"`
	}
	_ = json.Unmarshal(root.Result.JSON, &rootResult)
	f.stats.mu.Lock()
	waited := f.stats.waited
	f.stats.mu.Unlock()
	if !joined || rootResult.Joined != child.ID || !waited {
		fail("child_completed_parent_joined", "real wait_all/join missing (wait observed=%v receipt=%v result=%s)", waited, joined, rootResult.Joined)
	}
	var childResult struct {
		Turns   int   `json:"turns"`
		Elapsed int64 `json:"elapsed_ns"`
	}
	_ = json.Unmarshal(child.Result.JSON, &childResult)
	// A safety boundary may have no final Result.JSON. Count actual complete
	// canonical exchanges independently instead of reporting zero completed work.
	childGroups, groupErr := groups(child.Messages)
	if groupErr == nil {
		for _, g := range childGroups {
			if len(g[0].ToolCalls) > 0 {
				report.CompletedTurns++
			}
		}
	}
	if child.State == agent.Completed && childResult.Turns != report.CompletedTurns {
		fail("duration_and_turn_minima", "declared turns=%d actual complete exchanges=%d", childResult.Turns, report.CompletedTurns)
	}
	if childResult.Turns < f.o.Turns || time.Duration(childResult.Elapsed) < f.o.Duration {
		fail("duration_and_turn_minima", "completed_turns=%d minimum=%d child_elapsed=%s minimum=%s", childResult.Turns, f.o.Turns, time.Duration(childResult.Elapsed), f.o.Duration)
	}
	// Independent ledger receipts, operation results and canonical messages must all
	// match regenerated exact payloads; repeated dispatch cannot hide as idempotency.
	receipts := map[payloadKey]payloadReceipt{}
	byOp := map[agent.OperationID]payloadReceipt{}
	for _, p := range report.Payloads {
		if _, exists := receipts[p.payloadKey]; exists {
			fail("payload_exact_once_and_immutable", "duplicate host execution receipt %+v", p.payloadKey)
		}
		receipts[p.payloadKey] = p
		byOp[p.Operation] = p
		report.RawPayloadTextBytes += int64(p.TextBytes)
		report.RawPayloadJSONBytes += int64(p.JSONBytes)
		b, e := os.ReadFile(filepath.Join(f.directory, "ledger", p.Ledger))
		if e != nil || !bytes.Equal(bytes.TrimSpace(b), raw(p)) {
			fail("payload_exact_once_and_immutable", "ledger changed/missing %s error=%v", p.Ledger, e)
		}
	}
	entries, e := os.ReadDir(filepath.Join(f.directory, "ledger"))
	if e != nil || len(entries) != len(report.Payloads) {
		fail("payload_exact_once_and_immutable", "ledger count=%d executed=%d error=%v", len(entries), len(report.Payloads), e)
	}
	expected := report.CompletedTurns * f.o.Siblings
	if len(receipts) != expected || len(receipts) == 0 {
		fail("payload_exact_once_and_immutable", "receipt count=%d expected completed turns*siblings=%d", len(receipts), expected)
	}
	for t := 1; t <= report.CompletedTurns; t++ {
		for s := 1; s <= f.o.Siblings; s++ {
			if _, ok := receipts[payloadKey{t, s}]; !ok {
				fail("payload_exact_once_and_immutable", "lost payload turn=%d sibling=%d", t, s)
			}
		}
	}
	seenMessages := map[agent.OperationID]int{}
	payloadOps := 0
	canonical := map[agent.RunID]map[agent.MessageID]agent.Message{}
	for _, r := range st.Runs {
		canonical[r.ID] = map[agent.MessageID]agent.Message{}
		if _, e := groups(r.Messages); e != nil {
			fail("complete_tool_groups", "canonical run=%s: %v", r.ID, e)
		}
		for _, m := range r.Messages {
			if m.ID == "" {
				fail("summary_not_canonical", "canonical message missing ID")
			}
			if _, ok := canonical[r.ID][m.ID]; ok {
				fail("complete_tool_groups", "duplicate message %s", m.ID)
			}
			canonical[r.ID][m.ID] = m
			if m.Origin == "context_summary" || m.Origin == "microcompact_projection" || m.Origin == "context_recovery" {
				fail("summary_not_canonical", "derived origin %q in run %s", m.Origin, r.ID)
			}
			if m.Role == "tool" && r.ID == child.ID {
				seenMessages[m.OperationID]++
				p, exists := byOp[m.OperationID]
				want := payload(p.payloadKey, f.o.Payload)
				if !exists || len(m.Text) != f.o.Payload || !bytes.Equal(bodyBytes(agent.ToolResult{Text: m.Text, JSON: m.JSON}), bodyBytes(want)) || hash(bodyBytes(want)) != p.SHA256 || len(m.Artifacts) != 0 {
					fail("payload_exact_once_and_immutable", "canonical payload mutation/missing receipt op=%s", m.OperationID)
				}
			}
		}
	}
	for _, session := range st.Sessions {
		for _, m := range session.Messages {
			if m.Origin == "context_summary" || m.Origin == "microcompact_projection" || m.Origin == "context_recovery" {
				fail("summary_not_canonical", "derived origin persisted in session %s", session.ID)
			}
		}
	}
	for id, o := range st.Operations {
		if o.State != agent.Succeeded || !o.Observed || len(o.Attempts) != 1 || o.Result.Unknown || o.Result.Error != nil {
			fail("request_dispatch_and_usage_settlement", "operation=%s state=%s observed=%v attempts=%d unknown=%v result_error=%v", id, o.State, o.Observed, len(o.Attempts), o.Result.Unknown, o.Result.Error)
		}
		if o.Tool.Name != "payload" {
			continue
		}
		payloadOps++
		p, exists := byOp[id]
		var key payloadKey
		_ = json.Unmarshal(o.Arguments, &key)
		if !exists || key != p.payloadKey || seenMessages[id] != 1 || !bytes.Equal(bodyBytes(o.Result), bodyBytes(payload(key, f.o.Payload))) || hash(bodyBytes(o.Result)) != p.SHA256 {
			fail("payload_exact_once_and_immutable", "op=%s replay/loss/mutation: canonical_count=%d receipt=%v", id, seenMessages[id], exists)
		}
	}
	if payloadOps != len(receipts) {
		fail("payload_exact_once_and_immutable", "payload_ops=%d host_receipts=%d", payloadOps, len(receipts))
	}
	// Every persisted request must have one dispatch, one known settlement and the
	// exact reservation path leaf->root, including summaries rejected by the runtime.
	f.stats.mu.Lock()
	dispatched := map[agent.RequestID]requestMetric{}
	for _, m := range f.stats.calls {
		dispatched[m.ID] = m
	}
	f.stats.mu.Unlock()
	if len(dispatched) != len(st.Requests) || len(st.Reservations) != len(st.Requests) {
		fail("request_dispatch_and_usage_settlement", "dispatched=%d requests=%d reservations=%d", len(dispatched), len(st.Requests), len(st.Reservations))
	}
	for id, q := range st.Requests {
		reservation, exists := st.Reservations[id]
		m, called := dispatched[id]
		estimate, err := (agent.ByteTokenEstimator{}).Estimate(q.Request)
		if !exists || !called || err != nil || estimate != m.EstimatedInput || q.EstimatedInputTokens != estimate || !q.UsageSettled || q.Status != "settled" || !reservation.Settled || reservation.Unknown || reservation.Remaining != 0 || q.Response.Usage.Unknown || reservation.Usage != q.Response.Usage || q.Response.Usage.InputTokens != estimate || reservation.Amount != estimate+int64(q.Request.MaxOutputTokens) {
			fail("request_dispatch_and_usage_settlement", "request=%s purpose=%s status=%s known_settled=%v reservation=%+v", id, q.Request.Purpose, q.Status, q.UsageSettled, reservation)
		}
		path := []agent.RunID{}
		for r := st.Runs[q.Request.RunID]; r.ID != ""; r = st.Runs[r.ParentRunID] {
			path = append(path, r.ID)
		}
		if !bytes.Equal(raw(path), raw(reservation.Accounts)) {
			fail("local_and_ancestor_budget_consistency", "request=%s reservation ancestor path got=%v want=%v", id, reservation.Accounts, path)
		}
		if q.Request.Purpose == "compact" && (q.Request.Model != "summary" || len(q.Request.Tools) != 0) {
			fail("request_dispatch_and_usage_settlement", "compact bypassed summary/tool-free dispatcher")
		}
		if q.Request.Model != "child" || f.o.Mode != "disabled" {
			headroom := int64(128)
			if q.Request.Model == "root" {
				headroom = 1024
			}
			capacity := caps[q.Request.Model].ContextWindowTokens - int64(q.Request.MaxOutputTokens) - headroom
			if estimate > capacity {
				fail("window_admission", "request=%s model=%s estimate=%d capacity=%d", id, q.Request.Model, estimate, capacity)
			}
		}
		if q.Request.Purpose == "main" {
			if err := verifyMainProjection(st, q.Request, canonical[q.Request.RunID], f.o.Keep); err != nil {
				fail("recent_suffix_raw", "request=%s: %v", id, err)
			}
			if _, err := groups(q.Request.Messages); err != nil {
				fail("complete_tool_groups", "projected request=%s: %v", id, err)
			}
		}
	}
	for _, r := range st.Runs {
		localRequests, localOps := 0, 0
		localUsage := agent.Usage{}
		sharedRequests, sharedOps, controls := 0, 0, 0
		sharedUsage := agent.Usage{}
		desc := func(id agent.RunID) bool {
			for cur := st.Runs[id]; cur.ID != ""; cur = st.Runs[cur.ParentRunID] {
				if cur.ID == r.ID {
					return true
				}
			}
			return false
		}
		for _, q := range st.Requests {
			u := q.Response.Usage
			if q.Request.RunID == r.ID {
				localRequests++
				localUsage.InputTokens += u.InputTokens
				localUsage.OutputTokens += u.OutputTokens
				localUsage.Unknown = localUsage.Unknown || u.Unknown
			}
			if desc(q.Request.RunID) {
				sharedRequests++
				sharedUsage.InputTokens += u.InputTokens
				sharedUsage.OutputTokens += u.OutputTokens
				sharedUsage.Unknown = sharedUsage.Unknown || u.Unknown
			}
		}
		a := st.BudgetAccounts[r.ID]
		for id, o := range st.Operations {
			if o.RunID == r.ID {
				localOps++
			}
			if desc(o.RunID) {
				sharedOps++
				if o.Kind == agent.RuntimeControl {
					controls++
				}
				if control, ok := a.Operations[id]; !ok || control != (o.Kind == agent.RuntimeControl) {
					fail("local_and_ancestor_budget_consistency", "missing/wrong ancestor operation receipt run=%s op=%s", r.ID, id)
				}
			}
		}
		if r.Counters.ModelRequests != localRequests || r.Counters.ToolOperations != localOps || r.Counters.Usage != localUsage || len(r.RequestIDs) != localRequests || len(r.Operations) != localOps || a.Counters.ModelRequests != sharedRequests || a.Counters.ToolOperations != sharedOps || a.Counters.Usage != sharedUsage || a.ControlOperations != controls || len(a.Operations) != sharedOps || a.ReservedTokens != 0 || a.UnknownExposure || a.Overrun || a.Active {
			fail("local_and_ancestor_budget_consistency", "run=%s local requests=%d/%d ops=%d/%d usage=%+v/%+v account_requests=%d/%d ops=%d/%d reserved=%d unknown=%v overrun=%v active=%v", r.ID, r.Counters.ModelRequests, localRequests, r.Counters.ToolOperations, localOps, r.Counters.Usage, localUsage, a.Counters.ModelRequests, sharedRequests, a.Counters.ToolOperations, sharedOps, a.ReservedTokens, a.UnknownExposure, a.Overrun, a.Active)
		}
	}
	attempts := 0
	for _, c := range st.Compactions {
		attempts++
		snapshot := c.Input.Snapshot
		run := st.Runs[c.RunID]
		if c.RunID != child.ID || c.Status != "committed" || c.Summary == nil || len(c.Summary.References) == 0 || c.EstimatedAfterTokens >= c.EstimatedBeforeTokens {
			fail("compaction_sources_references_and_reduction", "record=%s status=%s before=%d after=%d error=%v", c.ID, c.Status, c.EstimatedBeforeTokens, c.EstimatedAfterTokens, c.Error)
			continue
		}
		if snapshot.SourceDigest != hash(raw(snapshot.Messages)) || c.SourceDigest != snapshot.SourceDigest || len(snapshot.Messages) > len(run.Messages) || !bytes.Equal(raw(snapshot.Messages), raw(run.Messages[:len(snapshot.Messages)])) {
			fail("compaction_sources_references_and_reduction", "record=%s immutable source changed", c.ID)
		}
		selected := map[agent.MessageID]bool{}
		for _, id := range c.Input.SourceMessageIDs {
			selected[id] = true
		}
		recent := recentIDs(snapshot.Messages, f.o.Keep)
		for id := range recent {
			if selected[id] {
				fail("recent_suffix_raw", "record=%s selected protected exchange member %s", c.ID, id)
			}
		}
		gs, err := groups(snapshot.Messages)
		if err != nil {
			fail("complete_tool_groups", "compact=%s source: %v", c.ID, err)
		}
		for _, g := range gs {
			n := 0
			for _, m := range g {
				if selected[m.ID] {
					n++
					if m.Pinned || m.Origin == "delegation_brief" {
						fail("recent_suffix_raw", "compact selected pin/brief %s", m.ID)
					}
				}
			}
			if n != 0 && n != len(g) {
				fail("complete_tool_groups", "compact=%s selected partial group", c.ID)
			}
		}
		for _, ref := range c.Summary.References {
			valid := false
			for _, m := range snapshot.Messages {
				if !selected[m.ID] || ref.MessageID != "" && ref.MessageID != m.ID || ref.OperationID != "" && ref.OperationID != m.OperationID {
					continue
				}
				if ref.ArtifactID != "" {
					found := false
					as := append([]agent.Artifact(nil), m.Artifacts...)
					if snapshot.View != nil {
						as = append(as, snapshot.View.Replacements[m.ID].Artifacts...)
					}
					for _, a := range as {
						if a.ID == ref.ArtifactID {
							found = true
						}
					}
					if !found {
						continue
					}
				}
				valid = true
			}
			if !valid {
				fail("compaction_sources_references_and_reduction", "record=%s fabricated/unbound reference %+v", c.ID, ref)
			}
		}
		sourceMax, _ := progress(c.Input.Messages)
		summaryMax, _ := progress([]agent.Message{{Origin: "context_summary", Text: "fixture\n" + string(raw(c.Summary))}})
		if sourceMax != summaryMax {
			fail("compaction_sources_references_and_reduction", "source max_turn=%d summary=%d", sourceMax, summaryMax)
		}
	}
	if child.CompactionAttempts != attempts || child.CompactionFailures != report.Final.Failed {
		fail("compaction_sources_references_and_reduction", "run attempt/failure counters disagree")
	}
	// Validate all old views against immutable canonical prefixes as well as the
	// current view. An old view is never silently dropped to keep the test running.
	replacements := 0
	for _, v := range st.ContextViews {
		r := st.Runs[v.RunID]
		n := len(v.SourceMessageIDs)
		if n > len(r.Messages) {
			fail("compaction_sources_references_and_reduction", "view=%s source longer than canonical", v.ID)
			continue
		}
		prefix := r.Messages[:n]
		if hash(raw(prefix)) != v.SourceDigest {
			fail("compaction_sources_references_and_reduction", "view=%s source digest differs", v.ID)
		}
		for i, m := range prefix {
			if m.ID != v.SourceMessageIDs[i] {
				fail("compaction_sources_references_and_reduction", "view=%s source ID mismatch", v.ID)
			}
		}
		projected, err := agent.ProjectContext(agent.ContextSnapshot{RunID: r.ID, Scope: r.Scope, GrantID: r.GrantID, Messages: r.Messages, View: &v, ViewRevision: v.Revision, ConfigFingerprint: v.ConfigFingerprint, PinnedMessageIDs: r.PinnedMessageIDs})
		if err != nil {
			fail("compaction_sources_references_and_reduction", "view=%s ProjectContext: %v", v.ID, err)
		} else if _, err = groups(projected); err != nil {
			fail("complete_tool_groups", "view=%s: %v", v.ID, err)
		}
		recent := recentIDs(prefix, f.o.Keep)
		for id, m := range v.Replacements {
			replacements++
			if recent[id] {
				fail("recent_suffix_raw", "view=%s replaced protected tool %s", v.ID, id)
			}
			original := canonical[r.ID][id]
			if len(m.Artifacts) != 1 || m.OperationID != original.OperationID || m.ToolCallID != original.ToolCallID {
				fail("artifact_read_sha_and_body", "replacement identity/manifest mismatch %s", id)
				continue
			}
			a := m.Artifacts[0]
			if artifacts == nil {
				fail("artifact_read_sha_and_body", "manifest without adapter")
				continue
			}
			b, e := artifacts.Get(context.Background(), r.Scope, a)
			report.ArtifactReads++
			if e != nil || hash(b) != a.SHA256 || int64(len(b)) != a.Size || !bytes.Equal(b, bodyBytes(agent.ToolResult{Text: original.Text, JSON: original.JSON})) {
				fail("artifact_read_sha_and_body", "artifact=%s op=%s unreadable/changed error=%v", a.ID, m.OperationID, e)
			}
			if stored, ok := st.Artifacts[a.ID]; !ok || stored != a {
				fail("artifact_read_sha_and_body", "artifact not registered %s", a.ID)
			}
		}
	}
	if f.o.Mode == "semantic" && (report.Final.Committed == 0 || len(st.Artifacts) != 0 || replacements != 0) {
		fail("context_mode_exercised", "semantic requires real committed compact requests and no artifact path")
	}
	if f.o.Mode == "micro" && (len(st.Artifacts) == 0 || replacements == 0 || report.ArtifactReads == 0) {
		fail("context_mode_exercised", "micro requires real archived projections and readable artifacts; increase turns/payload or reduce window")
	}
	if f.o.Mode == "disabled" && (attempts != 0 || len(st.ContextViews) != 0 || len(st.Artifacts) != 0) {
		fail("context_mode_exercised", "disabled unexpectedly compressed")
	}
	// Stable presentation order for receipts helps compare independent runs.
	sort.Slice(report.Payloads, func(i, j int) bool {
		a, b := report.Payloads[i], report.Payloads[j]
		if a.Turn == b.Turn {
			return a.Sibling < b.Sibling
		}
		return a.Turn < b.Turn
	})
	return errors
}
func verifyMainProjection(st agent.State, req agent.ModelRequest, known map[agent.MessageID]agent.Message, keep int) error {
	r := st.Runs[req.RunID]
	last := -1
	indices := map[agent.MessageID]int{}
	for i, m := range r.Messages {
		indices[m.ID] = i
	}
	for _, m := range req.Messages {
		if m.Origin == "context_summary" || m.Origin == "context_recovery" {
			if req.ContextViewID == "" {
				return fmt.Errorf("derived projection message without a dispatched context view")
			}
			continue
		}
		i, ok := indices[m.ID]
		if !ok {
			return fmt.Errorf("projected unknown message %s", m.ID)
		}
		if i > last {
			last = i
		}
	}
	if last < 0 {
		return fmt.Errorf("no canonical suffix/brief")
	}
	prefix := r.Messages[:last+1]
	snap := agent.ContextSnapshot{RunID: r.ID, Scope: r.Scope, GrantID: r.GrantID, Messages: prefix, PinnedMessageIDs: r.PinnedMessageIDs}
	if req.ContextViewID != "" {
		v, ok := st.ContextViews[req.ContextViewID]
		if !ok {
			return fmt.Errorf("missing dispatched view")
		}
		snap.View = &v
		snap.ViewRevision = req.ContextRevision
		snap.ConfigFingerprint = v.ConfigFingerprint
	}
	projected, e := agent.ProjectContext(snap)
	if e != nil {
		return e
	}
	if !bytes.Equal(raw(projected), raw(req.Messages)) {
		return fmt.Errorf("request != validated canonical prefix projection (suffix loss/mutation)")
	}
	actual := map[agent.MessageID]agent.Message{}
	for _, m := range req.Messages {
		actual[m.ID] = m
	}
	for id := range recentIDs(prefix, keep) {
		if !bytes.Equal(raw(actual[id]), raw(known[id])) {
			return fmt.Errorf("protected recent exchange not raw: %s", id)
		}
	}
	return nil
}
