package agent_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/artifact"
)

// A run's final answer larger than the inline limit is stored as an artifact
// and its place holds a notice. A host that reads the answer as data must get
// the answer: an explore in the first unattended soak delivered 8.8 KB of
// task JSON and was thrown away as "no complete JSON object found".
func TestResultTextReadsASpilledAnswer(t *testing.T) {
	store, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	big := `{"description":"` + strings.Repeat("evidence ", 60) + `","verify_cmd":"true"}`
	model := agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		return agent.ModelResponse{Text: big, Complete: true, Usage: agent.Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	e, err := agent.NewEngine(agent.EngineConfig{Store: agent.NewMemoryStore(), Models: map[string]agent.Model{"main": model}, MaxInlineBytes: 256, Artifacts: store,
		Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
			return agent.AuthorizationDecision{Decision: agent.Allow, Basis: "test"}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = e.Close(ctx)
	})
	if err := e.Register(agent.AgentDefinition{ID: "agent", Version: "1", Model: "main"}); err != nil {
		t.Fatal(err)
	}
	scope := agent.Scope{Namespace: "result", Subject: "spilled"}
	s, err := e.OpenSession(context.Background(), agent.SessionSpec{ID: "session", Scope: scope, AgentID: "agent", AgentVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := s.Start(ctx, agent.Input{Goal: "answer at length", Budget: agent.Budget{ModelRequests: 4, Tokens: 100000}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b.Run.State != agent.Completed || !strings.HasPrefix(b.Run.Result.Text, "large tool output stored as artifact ") || len(b.Run.Result.Artifacts) != 1 {
		t.Fatalf("fixture: state=%s text=%q artifacts=%d", b.Run.State, b.Run.Result.Text, len(b.Run.Result.Artifacts))
	}
	full, err := e.ResultText(ctx, scope, b.Run.Result)
	if err != nil || full.Text != big {
		t.Fatalf("the stored answer must be read back: err=%v equal=%v", err, full.Text == big)
	}
	// An ordinary answer is returned untouched.
	plain, err := e.ResultText(ctx, scope, agent.Result{Text: `{"description":"small"}`})
	if err != nil || plain.Text != `{"description":"small"}` {
		t.Fatalf("an inline answer must be returned as it is: %+v %v", plain, err)
	}
}
