package kit_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/kit"
)

var scope = agent.Scope{Namespace: "kit-test", Subject: "authenticated-user"}

func final(text string) agent.Model {
	return agent.ModelFunc(func(_ context.Context, _ agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		if emit != nil {
			if err := emit(agent.ModelDelta{Text: text}); err != nil {
				return agent.ModelResponse{}, err
			}
		}
		return agent.ModelResponse{Text: text, Complete: true, Usage: agent.Usage{InputTokens: 4, OutputTokens: 2}}, nil
	})
}

func client(t *testing.T, cfg kit.Config) *kit.Client {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = agent.NewMemoryStore()
	}
	if cfg.Model == nil {
		cfg.Model = final("done")
	}
	if cfg.ModelName == "" {
		cfg.ModelName = "actual-provider-model"
	}
	c, err := kit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := c.Close(ctx); err != nil {
			t.Error(err)
		}
		if err := cfg.Store.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func session(t *testing.T, c *kit.Client, id string) *kit.Session {
	t.Helper()
	s, err := c.OpenSession(context.Background(), id, scope)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wait(t *testing.T, h *agent.RunHandle) agent.Boundary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := h.AwaitBoundary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPromptUsesOriginalEngineIdentityAndSessionHistory(t *testing.T) {
	var calls atomic.Int32
	c := client(t, kit.Config{Instructions: "standing rule", Model: agent.ModelFunc(func(_ context.Context, r agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		n := calls.Add(1)
		if r.Model != "actual-provider-model" || !strings.HasPrefix(r.Instructions, "standing rule\n") {
			return agent.ModelResponse{}, errors.New("model alias or instructions changed")
		}
		if n == 2 && len(r.Messages) < 3 {
			return agent.ModelResponse{}, errors.New("history lost")
		}
		return agent.ModelResponse{Text: "answer", Complete: true, Usage: agent.Usage{InputTokens: 4, OutputTokens: 1}}, nil
	})})
	s := session(t, c, "conversation")
	for _, id := range []string{"one", "two"} {
		turn, err := s.Prompt(context.Background(), agent.Input{ID: id, Goal: "question"})
		if err != nil || turn.Handle == nil || turn.Boundary.Run.State != agent.Completed {
			t.Fatalf("turn %+v, %v", turn, err)
		}
		if turn.Handle.RunID() != turn.Boundary.Run.ID {
			t.Fatal("different run")
		}
	}
	turn, err := s.Prompt(context.Background(), agent.Input{ID: "two", Goal: "question"})
	if err != nil || turn.Boundary.Run.State != agent.Completed || calls.Load() != 2 {
		t.Fatal("input retry replayed", err, calls.Load())
	}
	if _, err := c.OpenSession(context.Background(), "conversation", agent.Scope{Namespace: "kit-test", Subject: "other"}); !errors.Is(err, agent.ErrConflict) {
		t.Fatal("scope changed", err)
	}
	if _, err := c.OpenSession(context.Background(), "", agent.Scope{}); err == nil {
		t.Fatal("missing authenticated scope accepted")
	}
}

func approvalTool(count *atomic.Int32) agent.Tool {
	return agent.ToolFunc{Spec: agent.ToolDefinition{Name: "test_read", Version: "1", Effect: agent.ReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, Func: func(context.Context, agent.ToolExecution) (agent.ToolResult, error) {
		count.Add(1)
		return agent.ToolResult{Text: "observed"}, nil
	}}
}

func toolModel() agent.Model {
	return agent.ModelFunc(func(_ context.Context, r agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		for _, m := range r.Messages {
			if m.Role == "tool" {
				return agent.ModelResponse{Text: "done", Complete: true}, nil
			}
		}
		return agent.ModelResponse{Complete: true, Calls: []agent.ToolCall{{ID: "call-1", Name: "test_read", Arguments: json.RawMessage(`{}`)}}}, nil
	})
}

func TestPromptPreservesDisplayedApprovalAndStableSignal(t *testing.T) {
	var count atomic.Int32
	c := client(t, kit.Config{Model: toolModel(), Tools: []agent.Tool{approvalTool(&count)}, Authorizer: agent.AuthorizerFunc(func(context.Context, agent.AuthorizationRequest) (agent.AuthorizationDecision, error) {
		return agent.AuthorizationDecision{Decision: agent.RequireApproval, Basis: "host policy", PolicyRevision: "1"}, nil
	})})
	turn, err := session(t, c, "approval").Prompt(context.Background(), agent.Input{Goal: "read"})
	if err != nil || turn.Boundary.Run.Reason != agent.ReasonApproval || count.Load() != 0 {
		t.Fatal("approval bypass", err, turn.Boundary.Run.State, count.Load())
	}
	if _, err := turn.Handle.Approve(context.Background(), agent.Scope{Namespace: "kit-test", Subject: "intruder"}, turn.Boundary, "decision-1", "reviewed"); !errors.Is(err, agent.ErrNotFound) {
		t.Fatal("scope bypass", err)
	}
	next, err := turn.Handle.Approve(context.Background(), scope, turn.Boundary, "decision-1", "reviewed")
	if err != nil {
		t.Fatal(err)
	}
	if b := wait(t, next); b.Run.State != agent.Completed || count.Load() != 1 {
		t.Fatal("not completed exactly once", b.Run.State, b.Run.Reason, count.Load())
	}
	if _, err := turn.Handle.Approve(context.Background(), scope, turn.Boundary, "decision-1", "reviewed"); err != nil {
		t.Fatal("stable retry", err)
	}
	if count.Load() != 1 {
		t.Fatal("approval retried execution")
	}
}

func TestDefaultAuthorizerStillDeniesReads(t *testing.T) {
	var count atomic.Int32
	c := client(t, kit.Config{Model: toolModel(), Tools: []agent.Tool{approvalTool(&count)}})
	turn, err := session(t, c, "denied").Prompt(context.Background(), agent.Input{Goal: "read"})
	if err != nil || count.Load() != 0 {
		t.Fatal("unexpected execution", err)
	}
	ops, err := c.Engine().Operations(context.Background(), turn.Handle.RunID(), scope)
	if err != nil || len(ops) != 1 || ops[0].State != agent.Denied {
		t.Fatal("missing denial ledger", ops, err)
	}
}

func TestObserverCancellationDoesNotCancelExecution(t *testing.T) {
	gate := make(chan struct{})
	c := client(t, kit.Config{Model: agent.ModelFunc(func(ctx context.Context, _ agent.ModelRequest, _ func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		select {
		case <-gate:
			return agent.ModelResponse{Text: "done", Complete: true}, nil
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
	})})
	h, err := session(t, c, "observe").Start(context.Background(), agent.Input{Goal: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	view, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = h.AwaitBoundary(view); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(gate)
	if b := wait(t, h); b.Run.State != agent.Completed {
		t.Fatal("observer canceled execution", b.Run.State)
	}
}

func TestIncompleteModelIsNotSuccessfulTurn(t *testing.T) {
	c := client(t, kit.Config{Model: agent.ModelFunc(func(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		return agent.ModelResponse{Text: "partial", Complete: false, Usage: agent.Usage{Unknown: true}}, agent.ErrStreamIncomplete
	})})
	turn, err := session(t, c, "incomplete").Prompt(context.Background(), agent.Input{Goal: "question"})
	if err != nil || turn.Handle == nil || turn.Boundary.Run.State == agent.Completed {
		t.Fatal("partial succeeded", turn, err)
	}
}

func TestExplicitConfigAndAttachValidation(t *testing.T) {
	var nilModel *typedNilModel
	cases := []kit.Config{
		{}, {Store: agent.NewMemoryStore(), Model: final("ok")},
		{Store: agent.NewMemoryStore(), Model: nilModel, ModelName: "m"},
		{Store: agent.NewMemoryStore(), Model: final("ok"), ModelName: "m", Context: agent.ContextPolicy{Enabled: true}},
	}
	for i, cfg := range cases {
		if _, err := kit.New(cfg); err == nil {
			t.Fatalf("invalid config %d accepted", i)
		}
	}
	if _, err := kit.Attach(nil, agent.AgentRef{ID: "a", Version: "1"}); err == nil {
		t.Fatal("nil Engine accepted")
	}
	c := client(t, kit.Config{})
	attached, err := kit.Attach(c.Engine(), agent.AgentRef{ID: "agent", Version: "1"})
	if err != nil || attached.Engine() != c.Engine() {
		t.Fatal("different engine", err)
	}
	if _, err := attached.OpenSession(context.Background(), "attached", scope); err != nil {
		t.Fatal(err)
	}
}

type typedNilModel struct{}

func (*typedNilModel) Generate(context.Context, agent.ModelRequest, func(agent.ModelDelta) error) (agent.ModelResponse, error) {
	panic("nil must be rejected")
}

func TestDisplayBoundedDropsAndCallbackContract(t *testing.T) {
	d, err := kit.NewDisplay(1)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	want := agent.ModelResponse{Text: "complete", Complete: true, Calls: []agent.ToolCall{{ID: "c", Name: "t", Arguments: json.RawMessage(`{}`)}}}
	request := agent.ModelRequest{ID: "r", RunID: "run", SegmentID: "segment", AttemptID: "attempt", Purpose: "generate", Instructions: "unchanged"}
	base := agent.ModelFunc(func(_ context.Context, got agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		if !reflect.DeepEqual(got, request) {
			t.Fatal("request mutated")
		}
		for _, text := range []string{"a", "b", strings.Repeat("x", 65537)} {
			if err := emit(agent.ModelDelta{Text: text}); err != nil {
				return agent.ModelResponse{}, err
			}
		}
		return want, nil
	})
	wrapped, err := d.Wrap(base)
	if err != nil {
		t.Fatal(err)
	}
	var emitted int
	got, err := wrapped.Generate(context.Background(), request, func(agent.ModelDelta) error { emitted++; return nil })
	if err != nil || !reflect.DeepEqual(got, want) || emitted != 3 || d.Dropped() != 2 {
		t.Fatal("wrapper changed result", got, err, emitted, d.Dropped())
	}
	frame := <-d.Frames()
	if frame.Sequence != 1 || frame.RequestID != "r" || frame.Purpose != "generate" {
		t.Fatal(frame)
	}
	boom := errors.New("original callback error")
	_, err = wrapped.Generate(context.Background(), request, func(agent.ModelDelta) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatal("callback error swallowed", err)
	}
}

func TestDisplayCloseAndConcurrentProducersDoNotOwnExecution(t *testing.T) {
	d, _ := kit.NewDisplay(8)
	wrapped, _ := d.Wrap(final("token"))
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 16; j++ {
				r, err := wrapped.Generate(context.Background(), agent.ModelRequest{}, nil)
				if err != nil || !r.Complete {
					t.Error("display stopped model", err)
				}
			}
		}()
	}
	d.Close()
	d.Close()
	wg.Wait()
	for range d.Frames() {
	}
	if d.Dropped() == 0 {
		t.Fatal("closed observer drops not counted")
	}
	if _, err := kit.NewDisplay(0); err == nil {
		t.Fatal("unbounded capacity")
	}
	if _, err := d.Wrap(nil); err == nil {
		t.Fatal("nil model")
	}
}
