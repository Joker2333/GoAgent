package kit

import (
	"context"
	"fmt"
	"strings"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// BindModel binds a host's logical registration to an actual wire model name.
// For example, independently instantiated "main" and "supervisor" clients can
// both use the same provider model without sending those aliases to the API.
// It forwards exactly one Generate call, preserving IDs, context, callbacks and
// response/error contracts. It never retries or performs I/O itself.
//
// The ledger still records the logical ModelRequest.Model. The host must retain
// this immutable binding in its deployment configuration and supply the correct
// ModelCapabilities/ProviderIdentity for the actual model. Changing bindings or
// account/deployment identities during recovery requires host review; this helper
// is trusted configuration, not model-supplied routing or authorization.
func BindModel(model agent.Model, providerModel string) (agent.Model, error) {
	if nilPlugin(model) || strings.TrimSpace(providerModel) == "" || strings.TrimSpace(providerModel) != providerModel {
		return nil, fmt.Errorf("kit: nonnil model and explicit provider model name are required")
	}
	return agent.ModelFunc(func(ctx context.Context, req agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		req.Model = providerModel // value copy; original logical request is unchanged
		return model.Generate(ctx, req, emit)
	}), nil
}
