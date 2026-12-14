package agent

import (
	"fmt"
	"strings"
)

// TokenEstimateMetadata describes host-declared counting capabilities, not a
// certification of a provider's actual limits or an automatic tokenizer lookup.
// Kind is heuristic, protocol, or unknown. Protocol counts still depend on the
// host matching the provider's complete wire encoding and updating its version.
type TokenEstimateMetadata struct {
	Kind                string `json:"kind"`
	ProtocolFingerprint string `json:"protocol_fingerprint,omitempty"`
	Fingerprint         string `json:"fingerprint"`
}

type TokenEstimatorMetadata interface {
	EstimateMetadata(model string) TokenEstimateMetadata
}

func (ByteTokenEstimator) EstimateMetadata(string) TokenEstimateMetadata {
	return TokenEstimateMetadata{Kind: "heuristic", Fingerprint: (ByteTokenEstimator{}).Fingerprint()}
}

// DescribeTokenEstimator exposes uncertainty instead of presenting byte counts
// as exact provider tokens. A metadata panic fails closed to unknown.
func DescribeTokenEstimator(estimator TokenEstimator, model string) (info TokenEstimateMetadata) {
	defer func() {
		if recover() != nil {
			info = TokenEstimateMetadata{Kind: "unknown", Fingerprint: "metadata-panic"}
		}
	}()
	info = TokenEstimateMetadata{Kind: "unknown", Fingerprint: contextPluginFingerprint(estimator)}
	if estimator == nil {
		return (ByteTokenEstimator{}).EstimateMetadata(model)
	}
	if metadata, ok := estimator.(TokenEstimatorMetadata); ok {
		info = metadata.EstimateMetadata(model)
		if info.Kind != "heuristic" && info.Kind != "protocol" {
			info.Kind = "unknown"
		}
	}
	return info
}

func requireProtocolEstimator(estimator TokenEstimator, model, protocol string) error {
	info := DescribeTokenEstimator(estimator, model)
	if info.Kind != "protocol" || protocol == "" || info.ProtocolFingerprint != protocol || strings.TrimSpace(info.Fingerprint) == "" {
		return fault("token_estimator", "context policy requires a host-declared protocol-matching tokenizer for model "+model)
	}
	return nil
}

// ProtocolTokenEstimator wraps a trusted host's complete-request tokenizer. It
// does not download encodings, infer them from model names or claim an upper
// bound. Change fingerprint whenever counting logic/protocol behavior changes.
type ProtocolTokenEstimator struct {
	fingerprint string
	protocols   map[string]string
	count       TokenEstimatorFunc
}

func NewProtocolTokenEstimator(fingerprint string, protocolByModel map[string]string, count TokenEstimatorFunc) (*ProtocolTokenEstimator, error) {
	if strings.TrimSpace(fingerprint) == "" || len(protocolByModel) == 0 || count == nil {
		return nil, fmt.Errorf("protocol tokenizer requires a version, model protocols and counting function")
	}
	protocols := map[string]string{}
	for model, protocol := range protocolByModel {
		if strings.TrimSpace(model) == "" || strings.TrimSpace(protocol) == "" {
			return nil, fmt.Errorf("protocol tokenizer requires nonempty model/protocol identities")
		}
		protocols[model] = protocol
	}
	identity := digest(struct {
		Version   string
		Protocols map[string]string
	}{fingerprint, protocols})
	return &ProtocolTokenEstimator{fingerprint: "host-protocol-" + identity, protocols: protocols, count: count}, nil
}

func (e *ProtocolTokenEstimator) Fingerprint() string { return e.fingerprint }
func (e *ProtocolTokenEstimator) EstimateMetadata(model string) TokenEstimateMetadata {
	protocol, exists := e.protocols[model]
	kind := "unknown"
	if exists {
		kind = "protocol"
	}
	return TokenEstimateMetadata{Kind: kind, ProtocolFingerprint: protocol, Fingerprint: e.fingerprint}
}
func (e *ProtocolTokenEstimator) Estimate(request ModelRequest) (int64, error) {
	if _, exists := e.protocols[request.Model]; !exists {
		return 0, fault("token_estimator", "model has no declared tokenizer protocol")
	}
	return e.count(request)
}
