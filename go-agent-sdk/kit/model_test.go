package kit_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/kit"
)

func TestBindModelPreservesLogicalRequestAndOneAttempt(t *testing.T) {
	request := agent.ModelRequest{Model: "main", ID: "request", AttemptID: "attempt", RunID: "run", Purpose: "main", Instructions: "same"}
	want := agent.ModelResponse{Text: "partial", Usage: agent.Usage{InputTokens: 3, Unknown: true}}
	boom := errors.New("provider failed")
	calls, emissions := 0, 0
	base := agent.ModelFunc(func(_ context.Context, got agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		calls++
		logical := got
		logical.Model = "main"
		if got.Model != "actual-provider-model" || !reflect.DeepEqual(logical, request) {
			t.Fatal("other request fields changed", got)
		}
		if err := emit(agent.ModelDelta{Text: "partial"}); err != nil {
			return agent.ModelResponse{}, err
		}
		return want, boom
	})
	bound, err := kit.BindModel(base, "actual-provider-model")
	if err != nil {
		t.Fatal(err)
	}
	got, err := bound.Generate(context.Background(), request, func(agent.ModelDelta) error { emissions++; return nil })
	if !errors.Is(err, boom) || !reflect.DeepEqual(got, want) || calls != 1 || emissions != 1 || request.Model != "main" {
		t.Fatal(got, err, calls, emissions, request)
	}
	if _, err := kit.BindModel(nil, "model"); err == nil {
		t.Fatal("nil accepted")
	}
	if _, err := kit.BindModel(base, " "); err == nil {
		t.Fatal("blank accepted")
	}
}
