package agent

import (
	"context"
	"strings"
	"testing"
)

type metadataPanicEstimator struct{}

func (metadataPanicEstimator) Estimate(ModelRequest) (int64, error) { return 1, nil }
func (metadataPanicEstimator) EstimateMetadata(string) TokenEstimateMetadata {
	panic("metadata failure")
}

func TestTokenEstimatorV06MetadataAndStrictProtocol(t *testing.T) {
	if info := DescribeTokenEstimator(nil, "main"); info.Kind != "heuristic" {
		t.Fatalf("default hid uncertainty: %+v", info)
	}
	if info := DescribeTokenEstimator(TokenEstimatorFunc(func(ModelRequest) (int64, error) { return 1, nil }), "main"); info.Kind != "unknown" {
		t.Fatalf("unknown closure claimed exactness: %+v", info)
	}
	if info := DescribeTokenEstimator(metadataPanicEstimator{}, "main"); info.Kind != "unknown" {
		t.Fatalf("metadata panic did not fail closed: %+v", info)
	}
	protocols := map[string]string{"main": "wire-v1", "summary": "wire-v1"}
	estimator, err := NewProtocolTokenEstimator("encoding-v1", protocols, TokenEstimatorFunc(func(r ModelRequest) (int64, error) {
		return (ByteTokenEstimator{}).Estimate(r) // fixture, not a production tokenizer
	}))
	if err != nil {
		t.Fatal(err)
	}
	protocols["main"] = "changed"
	if err := requireProtocolEstimator(estimator, "main", "wire-v1"); err != nil {
		t.Fatal("constructor kept caller's mutable map", err)
	}
	for _, tc := range []struct{ model, protocol string }{{"main", "other"}, {"missing", "wire-v1"}, {"main", ""}} {
		if err := requireProtocolEstimator(estimator, tc.model, tc.protocol); err == nil {
			t.Fatalf("accepted incompatible protocol: %+v", tc)
		}
	}
	if _, err := estimator.Estimate(ModelRequest{Model: "missing"}); err == nil {
		t.Fatal("unregistered model fell back to heuristic")
	}
	other, _ := NewProtocolTokenEstimator("encoding-v2", map[string]string{"main": "wire-v1", "summary": "wire-v1"}, TokenEstimatorFunc(func(ModelRequest) (int64, error) { return 1, nil }))
	if estimator.Fingerprint() == other.Fingerprint() {
		t.Fatal("tokenizer version not bound to identity")
	}
	for _, args := range []struct {
		id        string
		protocols map[string]string
		count     TokenEstimatorFunc
	}{{"", protocols, func(ModelRequest) (int64, error) { return 1, nil }}, {"v", nil, nil}, {"v", map[string]string{"": "x"}, func(ModelRequest) (int64, error) { return 1, nil }}} {
		if _, err := NewProtocolTokenEstimator(args.id, args.protocols, args.count); err == nil {
			t.Fatal("invalid tokenizer registration accepted")
		}
	}
}

func TestTokenEstimatorV06StrictPolicyAtRegistrationAndPlanning(t *testing.T) {
	main := ModelFunc(func(context.Context, ModelRequest, func(ModelDelta) error) (ModelResponse, error) {
		return ModelResponse{Complete: true, Text: "done"}, nil
	})
	caps := contextTestCaps()
	for _, strict := range []bool{false, true} {
		p := contextTestPolicy()
		p.RequireProtocolEstimator = strict
		e, err := NewEngine(EngineConfig{Store: NewMemoryStore(), Models: map[string]Model{"main": main}, EngineConfigV02: EngineConfigV02{ModelCapabilities: map[string]ModelCapabilities{"main": caps}}})
		if err != nil {
			t.Fatal(err)
		}
		err = e.Register(AgentDefinition{ID: "a", Version: "1", Model: "main", AgentDefinitionV02: AgentDefinitionV02{Context: p}})
		if strict && (err == nil || !strings.Contains(err.Error(), "protocol-matching")) || !strict && err != nil {
			t.Fatalf("strict=%v registration: %v", strict, err)
		}
		if closeErr := e.Close(context.Background()); closeErr != nil {
			t.Fatal(closeErr)
		}
	}
	s := contextTestSnapshot(contextTestHistory())
	p := contextTestPolicy()
	p.RequireProtocolEstimator = true
	if _, err := (DefaultContextManager{}).Plan(s, p); err == nil {
		t.Fatal("strict pure planner accepted byte heuristic")
	}
	estimator, err := NewProtocolTokenEstimator("fixture-counter-v1", map[string]string{"main": caps.ProtocolFingerprint, "summary": caps.ProtocolFingerprint}, TokenEstimatorFunc(func(r ModelRequest) (int64, error) { return (ByteTokenEstimator{}).Estimate(r) }))
	if err != nil {
		t.Fatal(err)
	}
	s.Estimator = estimator
	if _, err := (DefaultContextManager{}).Plan(s, p); err != nil {
		t.Fatal("matching host-declared tokenizer rejected", err)
	}
}
