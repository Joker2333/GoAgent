package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type v02EventFailureStore struct {
	Store
	kind    string
	failure error
}

func (s *v02EventFailureStore) Update(ctx context.Context, fn func(*State) error) error {
	return s.Store.Update(ctx, func(st *State) error {
		before := len(st.Events)
		if err := fn(st); err != nil {
			return err
		}
		for _, event := range st.Events[before:] {
			if event.Kind == s.kind {
				return s.failure
			}
		}
		return nil
	})
}

func TestV02TreeObserverReportsActorCommitFailure(t *testing.T) {
	failure := errors.New("injected model settlement persistence failure")
	store := &v02EventFailureStore{Store: NewMemoryStore(), kind: "model_settled", failure: failure}
	e, session := newTestEngine(t, EngineConfig{Store: store}, AgentDefinition{})
	h := start(t, session, Input{Goal: "surface persistence failure to observer"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := e.AwaitTreeBoundary(ctx, h.RunID(), testScope); !errors.Is(err, failure) {
		t.Fatalf("tree observer hid actor failure: %v", err)
	}
	if _, err := h.AwaitBoundary(ctx); !errors.Is(err, failure) {
		t.Fatalf("run observer hid actor failure: %v", err)
	}
	st, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := st.Boundaries[h.SegmentID()]; exists {
		t.Fatal("failed settlement must not publish a successful boundary")
	}
	if st.Sessions[session.id].ActiveRun != h.RunID() {
		t.Fatal("persistence failure released the still-unresolved session")
	}
}

func TestV02LargeFinalAnswerRetainsArtifactReference(t *testing.T) {
	artifacts := &contextArtifactFixture{}
	text := strings.Repeat("final evidence ", 100)
	e, session := newTestEngine(t, EngineConfig{Artifacts: artifacts, MaxInlineBytes: 128,
		Models: map[string]Model{"main": finalModel(text)}}, AgentDefinition{})
	end := await(t, start(t, session, Input{Goal: "return a large final answer"}))
	if end.Run.State != Completed || len(end.Run.Result.Artifacts) != 1 {
		t.Fatal("large final answer lost its artifact", end.Run.State, end.Run.Result)
	}
	a := end.Run.Result.Artifacts[0]
	st, err := e.cfg.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.visibleArtifact(st, end.Run, a.ID); !ok {
		t.Fatal("final artifact not visible to its own run")
	}
	messages := st.Sessions[session.id].Messages
	if len(messages) == 0 || len(messages[len(messages)-1].Artifacts) != 1 {
		t.Fatal("session final history lost artifact reference")
	}
	body, err := artifacts.Get(context.Background(), testScope, a)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Text string `json:"text"`
	}
	if err = json.Unmarshal(body, &saved); err != nil || saved.Text != text {
		t.Fatal("final artifact body differs", err)
	}
}

func TestV02NeedInputAtomicallyAcknowledgesDeliveredInbox(t *testing.T) {
	c, _, _ := contextTestController(t, "")
	if err := c.engine.cfg.Store.Update(context.Background(), func(st *State) error {
		r := st.Runs[c.run.ID]
		r.InboxDelivered = 1
		st.Runs[r.ID] = r
		st.Inboxes[r.ID] = []AgentMessage{{ID: "inbox-guidance", Receiver: r.ID, Sequence: 1, Delivered: true}}
		c.run = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.suspendInbox(ReasonInput, "need human clarification", "", 1); err != nil {
		t.Fatal(err)
	}
	st, err := c.state()
	if err != nil {
		t.Fatal(err)
	}
	r := st.Runs[c.run.ID]
	boundary := st.Boundaries[r.SegmentID]
	if r.State != Suspended || r.InboxProcessed != 1 || !st.Inboxes[r.ID][0].Processed || boundary.Run.InboxProcessed != 1 {
		t.Fatal("accepted need-input decision and inbox acknowledgement were not atomic", r, boundary)
	}
}

func TestV02ArtifactManifestUsesPublicWhitelist(t *testing.T) {
	manifest, err := ArtifactManifest(Artifact{ID: "public", Scope: testScope, ContentType: "text/plain", Size: 1, SHA256: "digest", Retention: "private-policy", Durable: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"retention", "durable", "private-policy"} {
		if strings.Contains(manifest, forbidden) {
			t.Fatal("private storage metadata leaked", manifest)
		}
	}
	for _, wanted := range []string{"public", "text/plain", "digest", "namespace", "subject"} {
		if !strings.Contains(manifest, wanted) {
			t.Fatal("public manifest incomplete", wanted)
		}
	}
}

func TestV02SupervisorWindowAdmissionPreservesCompleteEvidence(t *testing.T) {
	for _, kind := range []string{"oversized", "missing-capacity", "fits", "explicit-capacity-without-main-context"} {
		t.Run(kind, func(t *testing.T) {
			var supervisorCalls atomic.Int32
			mainText := "short verified answer"
			if kind == "oversized" || kind == "explicit-capacity-without-main-context" {
				mainText = strings.Repeat("necessary verification evidence ", 170)
			}
			cfg := EngineConfig{Models: map[string]Model{
				"main": finalModel(mainText),
				"supervisor": ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
					supervisorCalls.Add(1)
					if !strings.Contains(req.Messages[0].Text, mainText) {
						t.Error("supervisor lost necessary evidence")
					}
					return ModelResponse{Complete: true, Text: `{"kind":"pass","reason":"complete evidence checked"}`, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
				}),
			}}
			cfg.ModelCapabilities = map[string]ModelCapabilities{
				"main":       {ContextWindowTokens: 32768, MaxOutputTokens: 512, ProtocolFingerprint: "fixture-main-v1"},
				"supervisor": {ContextWindowTokens: 1024, MaxOutputTokens: 128, ProtocolFingerprint: "fixture-supervisor-v1"},
			}
			if kind == "missing-capacity" {
				delete(cfg.ModelCapabilities, "supervisor")
			}
			if kind == "fits" {
				caps := cfg.ModelCapabilities["supervisor"]
				caps.ContextWindowTokens = 32768
				cfg.ModelCapabilities["supervisor"] = caps
			}
			def := AgentDefinition{Supervision: StrictSupervision, SupervisorModel: "supervisor"}
			def.Context = ContextPolicy{Enabled: kind != "explicit-capacity-without-main-context", HeadroomTokens: 128}
			_, session := newTestEngine(t, cfg, def)
			boundary := await(t, start(t, session, Input{Goal: "verify complete evidence before success"}))
			if kind == "fits" {
				if boundary.Run.State != Completed || boundary.Run.Result.Verification != "verified" || supervisorCalls.Load() != 1 {
					t.Fatal("fitting complete evidence did not reach independent verification", boundary.Run.State, boundary.Run.Reason, supervisorCalls.Load())
				}
			} else if boundary.Run.State != Suspended || boundary.Run.Reason != ReasonContext || supervisorCalls.Load() != 0 || boundary.Run.Counters.ModelRequests != 1 {
				t.Fatal("unsafe evidence request was dispatched or automatically passed", boundary.Run.State, boundary.Run.Reason, supervisorCalls.Load())
			}
		})
	}
}
