package agent

import (
	"context"
	"testing"
)

type panickingStrategy struct{}

func (panickingStrategy) Decide(context.Context, DecisionContext, ModelResponse) (Decision, error) {
	panic("strategy failed")
}
func TestModelAndStrategyPanicsSettleOriginalRequest(t *testing.T) {
	for _, provider := range []bool{true, false} {
		name := "strategy"
		if provider {
			name = "model"
		}
		t.Run(name, func(t *testing.T) {
			cfg := EngineConfig{}
			d := AgentDefinition{}
			if provider {
				cfg.Models = map[string]Model{"main": ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
					panic("provider failed")
				})}
			} else {
				cfg.Models = map[string]Model{"main": finalModel("answer")}
				cfg.Strategies = map[string]Strategy{"panic": panickingStrategy{}}
				d.Strategy = "panic"
			}
			e, s := newTestEngine(t, cfg, d)
			h := start(t, s, Input{Goal: "goal"})
			b := await(t, h)
			if b.Run.State != Failed {
				t.Fatal(b.Run)
			}
			st, err := e.cfg.Store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Requests) != 1 || len(b.Run.RequestIDs) != 1 {
				t.Fatal("request identity lost", st.Requests)
			}
			record := st.Requests[b.Run.RequestIDs[0]]
			if record.Request.ID == "" || record.Status != "settled" || !record.UsageSettled || record.Error == nil {
				t.Fatal(record)
			}
			if provider && !record.Response.Usage.Unknown {
				t.Fatal("provider panic counted as zero usage")
			}
			if !provider && record.Response.Usage.Tokens() != 15 {
				t.Fatal("strategy panic lost known model usage")
			}
		})
	}
}
