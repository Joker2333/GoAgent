package agent

import (
	"context"
	"strings"
	"testing"
)

// The immutable goal is already the first user message. Instructions keep the
// checklist and kernel state, but must not send the same long brief twice.
func TestBuildRequestDoesNotRepeatTheGoalInInstructions(t *testing.T) {
	long := "Context snapshot: " + strings.Repeat("evidence ", 1000)
	root := orchestrationV02Root()
	var captured ModelRequest
	model := ModelFunc(func(_ context.Context, req ModelRequest, _ func(ModelDelta) error) (ModelResponse, error) {
		captured = req
		return ModelResponse{Text: "done", Complete: true, Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
	})
	_, sess := orchestrationV02Engine(t, EngineConfig{Models: map[string]Model{"root": model}}, root)
	h := start(t, sess, Input{Goal: long, Budget: orchestrationV02Budget()})
	b := await(t, h)
	if b.Run.State != Completed {
		t.Fatalf("state=%s reason=%s error=%v", b.Run.State, b.Run.Reason, b.Run.Result.Error)
	}
	if captured.Instructions == "" || strings.Contains(captured.Instructions, long) {
		t.Fatalf("the goal was sent twice: instructions=%d goal=%d", len(captured.Instructions), len(long))
	}
	if !strings.Contains(captured.Instructions, "Current immutable goal and checklist:") {
		t.Fatalf("checklist state must remain in instructions: %q", captured.Instructions)
	}
	if len(captured.Messages) == 0 || captured.Messages[0].Text != long {
		t.Fatalf("the first message must still carry the full brief: %+v", captured.Messages)
	}
}
