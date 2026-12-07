package agent

import (
	"context"
	"fmt"
)

func generateSafely(ctx context.Context, model Model, request ModelRequest, emit func(ModelDelta) error) (response ModelResponse, err error) {
	defer func() {
		if p := recover(); p != nil {
			response.Usage.Unknown = true
			err = fault("provider_panic", fmt.Sprint(p))
		}
	}()
	return model.Generate(ctx, request, emit)
}
func decideSafely(ctx context.Context, strategy Strategy, dc DecisionContext, response ModelResponse) (decision Decision, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fault("strategy_panic", fmt.Sprint(p))
		}
	}()
	return strategy.Decide(ctx, dc, response)
}
