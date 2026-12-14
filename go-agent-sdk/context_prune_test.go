package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func pruneFixture(exchanges int) (ContextSnapshot, ContextPolicy) {
	p := contextTestPolicy()
	p.TriggerPercent, p.TargetPercent = 60, 35
	p.MaxSummaryTokens, p.HeadroomTokens = 512, 512
	p.KeepRecentTokens = 1500
	p.PruneToolResults = true
	p.CompactWithinUserTurn = true
	p.MicrocompactThresholdBytes = 8192 // all fixture results stay well below this
	p.MicrocompactPreviewBytes = 160
	s := ContextSnapshot{
		RunID: "prune-run", Scope: Scope{Namespace: "prune", Subject: "alice"},
		Request:                ModelRequest{Model: "main", Purpose: "main", MaxOutputTokens: 512},
		Capabilities:           ModelCapabilities{ContextWindowTokens: 12000, MaxOutputTokens: 512, ProtocolFingerprint: "prune"},
		CompressorCapabilities: ModelCapabilities{ContextWindowTokens: 100000, MaxOutputTokens: 4096, ProtocolFingerprint: "prune-compact"},
		CompressorModel:        "summary",
		OperationStates:        map[OperationID]OperationState{}, OperationObserved: map[OperationID]bool{},
	}
	s.Messages = []Message{{ID: "brief", Role: "user", Origin: "host_input", Pinned: true, Text: "audit these files"}}
	for i := 1; i <= exchanges; i++ {
		callID := "c" + string(rune('a'+i-1))
		opID := OperationID("o" + string(rune('a'+i-1)))
		payload := strings.Repeat("package source ", 70) + string(rune('0'+i%10))
		b, _ := json.Marshal(map[string]any{"content": payload, "offset": i * 100, "bytes": len(payload)})
		s.Messages = append(s.Messages,
			Message{ID: MessageID("a" + string(rune('a'+i-1))), Role: "assistant", ToolCalls: []ToolCall{{ID: callID, Name: "read", Arguments: json.RawMessage(`{"path":"loop.go"}`)}}},
			Message{ID: MessageID("t" + string(rune('a'+i-1))), Role: "tool", ToolCallID: callID, OperationID: opID, JSON: b})
		s.OperationStates[opID], s.OperationObserved[opID] = Succeeded, true
	}
	contextV06Freeze(&s, p)
	return s, p
}

// KeepRecentTokens bounds the protected tail by tokens, not exchange count:
// smaller results keep more exchanges, larger results keep fewer, and at least
// the newest exchange is always protected.
func TestKeepRecentTokensBoundsTheProtectedTail(t *testing.T) {
	s, p := pruneFixture(24)
	s.DisableMicrocompaction = true
	p.MaxGroupsPerBatch = 24
	p.TargetPercent = 1 // do not stop the batch at an optimistic target before the tail boundary
	contextV06Freeze(&s, p)
	plan, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != "compact" || len(plan.Compaction.SourceMessageIDs) == 0 {
		t.Fatalf("expected a semantic batch with the micro size gate disabled: %+v", plan)
	}
	// Each exchange is ~430 estimated tokens; 1500 retains ~3 of them, so the
	// eligible prefix must start at a1 and end strictly before a10.
	if plan.Compaction.SourceMessageIDs[0] != "aa" || plan.Compaction.SourceMessageIDs[len(plan.Compaction.SourceMessageIDs)-1] == "tx" {
		t.Fatalf("unexpected eligible range for 1500-token tail: %v", plan.Compaction.SourceMessageIDs)
	}
	all := len(plan.Compaction.SourceMessageIDs)

	// Raising the tail budget keeps more exchanges raw, shrinking the batch.
	p.KeepRecentTokens = 4000
	contextV06Freeze(&s, p)
	big, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(big.Compaction.SourceMessageIDs) >= all {
		t.Fatalf("a larger token tail must protect more exchanges: 1500 kept %d eligible, 4000 kept %d", all, len(big.Compaction.SourceMessageIDs))
	}

	// A tiny budget still protects the newest exchange (ax/tx), never zero.
	p.KeepRecentTokens = 10
	contextV06Freeze(&s, p)
	tiny, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	if tiny.Compaction.SourceMessageIDs[len(tiny.Compaction.SourceMessageIDs)-1] != "tw" {
		t.Fatalf("the newest exchange must stay protected: %v", tiny.Compaction.SourceMessageIDs)
	}
}

// Without PruneToolResults, small old results are untouched; with it, they are
// stubbed even though every one is far below MicrocompactThresholdBytes.
func TestPruneToolResultsStubsSmallOldResults(t *testing.T) {
	s, p := pruneFixture(16)
	s.DisableMicrocompaction = false
	p.TriggerPercent, p.TargetPercent = 60, 20
	p.KeepRecentTokens = 700 // protects only the last ~1 exchange
	s.ContinueToTarget = true
	contextV06Freeze(&s, p)

	legacy, err := (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	p.PruneToolResults = false
	contextV06Freeze(&s, p)
	legacy, err = (DefaultContextManager{}).Plan(s, p)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Action == "artifacts" || legacy.Action == "project" {
		t.Fatalf("legacy size gate must not touch small tool results: %s", legacy.Action)
	}

	p.PruneToolResults = true
	contextV06Freeze(&s, p)
	before := digest(s.Messages)
	// Simulate the controller's loop: accumulate archived bodies until the
	// batched projection amortizes the one-time recovery notice and commits.
	micro := map[MessageID]Artifact{}
	var plan ContextPlan
	for pass := 0; pass < 20; pass++ {
		plan = contextV06Plan(t, s, p)
		if plan.Action != "artifacts" {
			break
		}
		for _, w := range plan.ArtifactWrites {
			micro[w.MessageID] = Artifact{ID: "art-" + string(w.MessageID), Scope: s.Scope, ContentType: w.ContentType, Size: int64(len(w.Content)), SHA256: "abc"}
		}
		s.ToolArtifacts = micro
	}
	if plan.Action != "project" || plan.View == nil || len(plan.View.Replacements) < 2 {
		t.Fatalf("expected a batched projection of small old tool results: action=%s replacements=%d", plan.Action, len(plan.View.Replacements))
	}
	var msgID MessageID
	var stub Message
	for id, st := range plan.View.Replacements {
		if id != "tp" {
			msgID, stub = id, st
			break
		}
	}
	if msgID == "" || stub.Origin != "microcompact_projection" || !strings.Contains(stub.Text, "tool=read") || !strings.Contains(stub.Text, `"path":"loop.go"`) || !strings.Contains(stub.Text, "package source") {
		t.Fatalf("stub must keep tool name, arguments and output preview: %q", stub.Text)
	}
	if _, exists := plan.View.Replacements["tp"]; exists {
		t.Fatal("the protected recent tail must not be pruned")
	}
	if digest(s.Messages) != before {
		t.Fatal("planning must not rewrite canonical messages")
	}
}

func TestNormalizeContextPolicyRejectsNegativeKeepRecentTokens(t *testing.T) {
	p := contextTestPolicy()
	p.KeepRecentTokens = -1
	if _, err := normalizeContextPolicy(p, contextTestCaps()); err == nil {
		t.Fatal("negative KeepRecentTokens must be rejected")
	}
}
