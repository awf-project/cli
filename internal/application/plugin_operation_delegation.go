package application

import (
	"context"
	stderrors "errors"
	"sync"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/google/uuid"
)

var (
	_ ports.OperationProvider                    = (*PluginOperationDelegator)(nil)
	_ ports.PluginOperationDelegator             = (*PluginOperationDelegator)(nil)
	_ ports.PluginOperationDelegationPreflighter = (*PluginOperationDelegator)(nil)
)

// PluginOperationDelegator applies host-owned scope, authorization, and cycle
// policy around an existing operation provider.
type PluginOperationDelegator struct {
	provider ports.OperationProvider
	lookup   ports.PluginOperationLookup
	plugins  ports.PluginManager
	state    PluginStateChecker

	mu     sync.RWMutex
	scopes map[pluginmodel.DelegationScopeID]pluginmodel.DelegationChain
}

// NewPluginOperationDelegator wraps the live operation provider without
// creating a second registry or plugin lifecycle.
func NewPluginOperationDelegator(
	provider ports.OperationProvider,
	lookup ports.PluginOperationLookup,
	plugins ports.PluginManager,
	state PluginStateChecker,
	_ ports.Logger,
) *PluginOperationDelegator {
	return &PluginOperationDelegator{
		provider: provider,
		lookup:   lookup,
		plugins:  plugins,
		state:    state,
		scopes:   make(map[pluginmodel.DelegationScopeID]pluginmodel.DelegationChain),
	}
}

// PreflightDelegation checks target existence, enablement, exact caller
// permission, and advertised operation membership without executing a plugin.
func (d *PluginOperationDelegator) PreflightDelegation(
	ctx context.Context,
	caller string,
	qualified pluginmodel.QualifiedOperation,
) error {
	if _, ok := d.plugin(qualified.Plugin); !ok {
		return newDelegationError(domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
			"plugin delegation target is unavailable", nil)
	}
	if d.state != nil && !d.state.IsPluginEnabled(qualified.Plugin) {
		return newDelegationError(domainerrors.ErrorCodeExecutionPluginDisabled,
			"plugin delegation target is disabled", nil)
	}
	callerInfo, ok := d.plugin(caller)
	if !ok || !callerInfo.Manifest.AllowsDelegation(qualified) {
		return newDelegationError(domainerrors.ErrorCodeExecutionPluginDelegationDenied,
			"plugin delegation is denied", nil)
	}
	return d.ensureOperationAvailable(ctx, qualified)
}

func (d *PluginOperationDelegator) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	return d.provider.GetOperation(name)
}

func (d *PluginOperationDelegator) ListOperations() []*pluginmodel.OperationSchema {
	return d.provider.ListOperations()
}

// Execute seeds a host-owned root scope for canonical external plugin calls.
// Existing unqualified, malformed, builtin, and unmatched routes retain their
// previous provider behavior.
func (d *PluginOperationDelegator) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	if scopeID, ok := pluginmodel.DelegationScopeFromContext(ctx); ok {
		return d.executeWithinScope(ctx, scopeID, name, inputs)
	}

	qualified, err := pluginmodel.ParseQualifiedOperation(name)
	if err != nil || !d.isCanonicalExternalPlugin(qualified.Plugin) {
		return d.provider.Execute(ctx, name, inputs)
	}

	chain := pluginmodel.NewDelegationChain(pluginmodel.DelegationNode(qualified))
	scopeID := d.registerScope(chain)
	defer d.removeScope(scopeID)

	return d.provider.Execute(pluginmodel.WithDelegationScope(ctx, scopeID), name, inputs)
}

// DelegateOperation validates the caller-bound parent scope before routing one
// exact qualified operation through the existing provider.
func (d *PluginOperationDelegator) DelegateOperation(
	ctx context.Context,
	caller string,
	req ports.PluginOperationDelegationRequest,
) (*pluginmodel.OperationResult, error) {
	qualified, parent, err := d.validateDelegationRequest(caller, req)
	if err != nil {
		return nil, err
	}

	child, err := d.authorizeDelegation(caller, qualified, parent)
	if err != nil {
		return nil, err
	}

	if err := d.ensureOperationAvailable(ctx, qualified); err != nil {
		return nil, err
	}

	return d.executeDelegatedOperation(ctx, child, qualified, req.Inputs)
}

func (d *PluginOperationDelegator) validateDelegationRequest(
	caller string,
	req ports.PluginOperationDelegationRequest,
) (pluginmodel.QualifiedOperation, pluginmodel.DelegationChain, error) {
	qualified, err := pluginmodel.ParseQualifiedOperation(req.Operation.String())
	if err != nil || qualified != req.Operation {
		return pluginmodel.QualifiedOperation{}, pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationInvalidRequest,
			"invalid plugin delegation request",
			nil,
		)
	}

	parent, ok := d.scope(req.ScopeID)
	if !ok || !chainTailMatchesCaller(parent, caller) {
		return pluginmodel.QualifiedOperation{}, pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid,
			"plugin delegation scope is invalid",
			nil,
		)
	}
	return qualified, parent, nil
}

func (d *PluginOperationDelegator) authorizeDelegation(
	caller string,
	qualified pluginmodel.QualifiedOperation,
	parent pluginmodel.DelegationChain,
) (pluginmodel.DelegationChain, error) {
	_, ok := d.plugin(qualified.Plugin)
	if !ok {
		return pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
			"plugin delegation target is unavailable",
			nil,
		)
	}
	if d.state != nil && !d.state.IsPluginEnabled(qualified.Plugin) {
		return pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDisabled,
			"plugin delegation target is disabled",
			nil,
		)
	}

	child, err := parent.Extend(pluginmodel.DelegationNode(qualified))
	if err != nil {
		return pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationCycle,
			"plugin delegation cycle detected",
			nil,
		)
	}

	callerInfo, ok := d.plugin(caller)
	if !ok || !callerInfo.Manifest.AllowsDelegation(qualified) {
		return pluginmodel.DelegationChain{}, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationDenied,
			"plugin delegation is denied",
			nil,
		)
	}
	return child, nil
}

func (d *PluginOperationDelegator) ensureOperationAvailable(
	ctx context.Context,
	qualified pluginmodel.QualifiedOperation,
) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return delegationContextError(ctxErr)
	}
	if d.lookup == nil {
		return newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
			"plugin delegation target is unavailable",
			nil,
		)
	}

	found, err := d.lookup.HasOperation(ctx, qualified)
	if err != nil {
		if ctxErr := contextCause(ctx, err); ctxErr != nil {
			return delegationContextError(ctxErr)
		}
		return newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
			"plugin delegation target is unavailable",
			err,
		)
	}
	if !found {
		return newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationOperationUnknown,
			"plugin delegation operation is unknown",
			operation.ErrOperationNotFound,
		)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return delegationContextError(ctxErr)
	}
	return nil
}

func (d *PluginOperationDelegator) executeDelegatedOperation(
	ctx context.Context,
	child pluginmodel.DelegationChain,
	qualified pluginmodel.QualifiedOperation,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	childScopeID := d.registerScope(child)
	defer d.removeScope(childScopeID)

	result, err := d.provider.Execute(
		pluginmodel.WithDelegationScope(ctx, childScopeID),
		qualified.String(),
		inputs,
	)
	if err == nil {
		return result, nil
	}
	if ctxErr := contextCause(ctx, err); ctxErr != nil {
		return nil, delegationContextError(ctxErr)
	}
	return nil, newDelegationError(
		domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
		"delegation target is unavailable",
		err,
	)
}

func (d *PluginOperationDelegator) executeWithinScope(
	ctx context.Context,
	scopeID pluginmodel.DelegationScopeID,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	qualified, err := pluginmodel.ParseQualifiedOperation(name)
	chain, ok := d.scope(scopeID)
	if err != nil || !ok || !chainTailMatchesOperation(chain, qualified) {
		return nil, newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid,
			"plugin delegation scope is invalid",
			nil,
		)
	}

	return d.provider.Execute(ctx, name, inputs)
}

func (d *PluginOperationDelegator) isCanonicalExternalPlugin(name string) bool {
	info, ok := d.plugin(name)
	return ok && info.Type == pluginmodel.PluginTypeExternal
}

func (d *PluginOperationDelegator) plugin(name string) (*pluginmodel.PluginInfo, bool) {
	if d.plugins == nil {
		return nil, false
	}

	info, ok := d.plugins.Get(name)
	if !ok || info == nil || info.Manifest == nil || info.Manifest.Name != name {
		return nil, false
	}
	return info, true
}

func (d *PluginOperationDelegator) registerScope(
	chain pluginmodel.DelegationChain,
) pluginmodel.DelegationScopeID {
	id := pluginmodel.DelegationScopeID(uuid.NewString())
	d.mu.Lock()
	d.scopes[id] = chain
	d.mu.Unlock()
	return id
}

func (d *PluginOperationDelegator) removeScope(id pluginmodel.DelegationScopeID) {
	d.mu.Lock()
	delete(d.scopes, id)
	d.mu.Unlock()
}

func (d *PluginOperationDelegator) scope(
	id pluginmodel.DelegationScopeID,
) (pluginmodel.DelegationChain, bool) {
	d.mu.RLock()
	chain, ok := d.scopes[id]
	d.mu.RUnlock()
	return chain, ok
}

func chainTailMatchesCaller(chain pluginmodel.DelegationChain, caller string) bool {
	tail, ok := chain.Tail()
	return ok && tail.Plugin == caller
}

func chainTailMatchesOperation(
	chain pluginmodel.DelegationChain,
	op pluginmodel.QualifiedOperation,
) bool {
	tail, ok := chain.Tail()
	return ok && tail.Plugin == op.Plugin && tail.Operation == op.Operation
}

func contextCause(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if stderrors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if stderrors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

func delegationContextError(err error) error {
	if stderrors.Is(err, context.DeadlineExceeded) {
		return newDelegationError(
			domainerrors.ErrorCodeExecutionPluginDelegationDeadlineExceeded,
			"plugin delegation deadline exceeded",
			context.DeadlineExceeded,
		)
	}
	return newDelegationError(
		domainerrors.ErrorCodeExecutionPluginDelegationCanceled,
		"plugin delegation canceled",
		context.Canceled,
	)
}

func newDelegationError(
	code domainerrors.ErrorCode,
	message string,
	cause error,
) *domainerrors.StructuredError {
	return domainerrors.NewExecutionError(code, message, nil, cause)
}
