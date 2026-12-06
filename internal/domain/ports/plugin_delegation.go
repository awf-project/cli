package ports

import (
	"context"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

// PluginOperationDelegationRequest is the plugin-controlled portion of a
// delegation request. Caller identity is bound by the host adapter instead of
// being accepted from this request.
type PluginOperationDelegationRequest struct {
	ScopeID   pluginmodel.DelegationScopeID
	Operation pluginmodel.QualifiedOperation
	Inputs    map[string]any
}

// PluginOperationDelegator executes a caller-bound delegated operation.
type PluginOperationDelegator interface {
	DelegateOperation(
		ctx context.Context,
		caller string,
		req PluginOperationDelegationRequest,
	) (*pluginmodel.OperationResult, error)
}

// PluginOperationDelegationPreflighter validates one exact delegated target
// without invoking it.
type PluginOperationDelegationPreflighter interface {
	PreflightDelegation(ctx context.Context, caller string, operation pluginmodel.QualifiedOperation) error
}

// PluginOperationLookup checks exact operation membership on one live target.
// A false result is authoritative only when the target returned a valid
// advertised-operation list; context and target availability failures are
// returned as errors.
type PluginOperationLookup interface {
	HasOperation(ctx context.Context, op pluginmodel.QualifiedOperation) (bool, error)
}
