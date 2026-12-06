package application

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type delegationTestContextKey struct{}

type delegationTestLookupCall struct {
	ctx context.Context
	op  pluginmodel.QualifiedOperation
}

type delegationTestLookup struct {
	mu    sync.Mutex
	calls []delegationTestLookupCall
	fn    func(context.Context, pluginmodel.QualifiedOperation) (bool, error)
}

func (l *delegationTestLookup) HasOperation(
	ctx context.Context,
	op pluginmodel.QualifiedOperation,
) (bool, error) {
	l.mu.Lock()
	l.calls = append(l.calls, delegationTestLookupCall{ctx: ctx, op: op})
	fn := l.fn
	l.mu.Unlock()
	if fn != nil {
		return fn(ctx, op)
	}
	return true, nil
}

func (l *delegationTestLookup) Calls() []delegationTestLookupCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	calls := make([]delegationTestLookupCall, len(l.calls))
	copy(calls, l.calls)
	return calls
}

type delegationTestState struct {
	disabled map[string]bool
}

func (s delegationTestState) IsPluginEnabled(name string) bool {
	return !s.disabled[name]
}

type delegationTestProviderCall struct {
	ctx    context.Context
	name   string
	inputs map[string]any
}

type delegationTestProvider struct {
	mu           sync.Mutex
	schemas      []*pluginmodel.OperationSchema
	getCalls     []string
	listCalls    int
	executeCalls []delegationTestProviderCall
	execute      func(context.Context, string, map[string]any) (*pluginmodel.OperationResult, error)
}

func (p *delegationTestProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	p.mu.Lock()
	p.getCalls = append(p.getCalls, name)
	p.mu.Unlock()
	for i := range p.schemas {
		schema := p.schemas[i]
		if schema.Name == name || schema.PluginName+"."+schema.Name == name {
			return schema, true
		}
	}
	return nil, false
}

func (p *delegationTestProvider) ListOperations() []*pluginmodel.OperationSchema {
	p.mu.Lock()
	p.listCalls++
	p.mu.Unlock()
	return p.schemas
}

func (p *delegationTestProvider) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	p.mu.Lock()
	p.executeCalls = append(p.executeCalls, delegationTestProviderCall{
		ctx: ctx, name: name, inputs: inputs,
	})
	fn := p.execute
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, inputs)
	}
	return &pluginmodel.OperationResult{Success: true}, nil
}

func (p *delegationTestProvider) ExecuteCalls() []delegationTestProviderCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := make([]delegationTestProviderCall, len(p.executeCalls))
	copy(calls, p.executeCalls)
	return calls
}

type delegationTestFixture struct {
	delegator *PluginOperationDelegator
	provider  *testmocks.MockOperationProvider
	lookup    *delegationTestLookup
	plugins   *testmocks.MockPluginManager
	state     *delegationTestState
	logger    *testmocks.MockLogger
}

func newDelegationTestFixture(t *testing.T) *delegationTestFixture {
	t.Helper()

	provider := testmocks.NewMockOperationProvider()
	lookup := &delegationTestLookup{}
	plugins := testmocks.NewMockPluginManager()
	state := &delegationTestState{disabled: make(map[string]bool)}
	logger := testmocks.NewMockLogger()

	caller := plugins.AddPlugin("caller", pluginmodel.StatusRunning)
	caller.Type = pluginmodel.PluginTypeExternal
	caller.Manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
	caller.Manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
		Plugin: "target", Operation: "run",
	}}
	target := plugins.AddPlugin("target", pluginmodel.StatusRunning)
	target.Type = pluginmodel.PluginTypeExternal

	return &delegationTestFixture{
		delegator: NewPluginOperationDelegator(provider, lookup, plugins, state, logger),
		provider:  provider,
		lookup:    lookup,
		plugins:   plugins,
		state:     state,
		logger:    logger,
	}
}

func (f *delegationTestFixture) registerScope(
	t *testing.T,
	node pluginmodel.DelegationNode,
) pluginmodel.DelegationScopeID {
	t.Helper()
	return f.registerScopeChain(t, []pluginmodel.DelegationNode{node})
}

func (f *delegationTestFixture) registerScopeChain(
	t *testing.T,
	nodes []pluginmodel.DelegationNode,
) pluginmodel.DelegationScopeID {
	t.Helper()
	require.NotEmpty(t, nodes)
	chain := pluginmodel.NewDelegationChain(nodes[0])
	for i := 1; i < len(nodes); i++ {
		var err error
		chain, err = chain.Extend(nodes[i])
		require.NoError(t, err)
	}
	return f.delegator.registerScope(chain)
}

func delegationTestRequest(
	scopeID pluginmodel.DelegationScopeID,
	plugin string,
	operationName string,
	inputs map[string]any,
) ports.PluginOperationDelegationRequest {
	return ports.PluginOperationDelegationRequest{
		ScopeID: scopeID,
		Operation: pluginmodel.QualifiedOperation{
			Plugin: plugin, Operation: operationName,
		},
		Inputs: inputs,
	}
}

func delegationTestScopeCount(delegator *PluginOperationDelegator) int {
	delegator.mu.RLock()
	defer delegator.mu.RUnlock()
	return len(delegator.scopes)
}

func requireDelegationTestError(
	t *testing.T,
	err error,
	code domainerrors.ErrorCode,
) *domainerrors.StructuredError {
	t.Helper()
	require.Error(t, err)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	assert.Equal(t, 3, structured.ExitCode())
	return structured
}

func TestPluginOperationDelegatorPreflightChecksExactAuthorization(t *testing.T) {
	lookupErr := errors.New("lookup transport sentinel")
	tests := []struct {
		name      string
		configure func(*delegationTestFixture)
		wantCode  domainerrors.ErrorCode
		wantCause error
	}{
		{name: "authorized target"},
		{
			name: "denied target",
			configure: func(fixture *delegationTestFixture) {
				caller, found := fixture.plugins.Get("caller")
				require.True(t, found)
				caller.Manifest.Delegation.Allow = nil
			},
			wantCode: domainerrors.ErrorCodeExecutionPluginDelegationDenied,
		},
		{
			name: "unavailable target",
			configure: func(fixture *delegationTestFixture) {
				fixture.lookup.fn = func(
					context.Context,
					pluginmodel.QualifiedOperation,
				) (bool, error) {
					return false, lookupErr
				}
			},
			wantCode:  domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
			wantCause: lookupErr,
		},
	}

	for i := range tests {
		testCase := tests[i]
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newDelegationTestFixture(t)
			if testCase.configure != nil {
				testCase.configure(fixture)
			}

			err := fixture.delegator.PreflightDelegation(
				context.Background(),
				"caller",
				pluginmodel.QualifiedOperation{Plugin: "target", Operation: "run"},
			)

			if testCase.wantCode == "" {
				require.NoError(t, err)
			} else {
				requireDelegationTestError(t, err, testCase.wantCode)
			}
			if testCase.wantCause != nil {
				assert.ErrorIs(t, err, testCase.wantCause)
			}
			assert.Empty(t, fixture.provider.GetExecuteCalls())
		})
	}
}

func TestPluginOperationDelegatorDelegatesOperationDiscoveryUnchanged(t *testing.T) {
	first := &pluginmodel.OperationSchema{Name: "first", PluginName: "target"}
	second := &pluginmodel.OperationSchema{Name: "second", PluginName: "target"}
	ordered := []*pluginmodel.OperationSchema{first, second}
	provider := &delegationTestProvider{schemas: ordered}
	logger := testmocks.NewMockLogger()
	delegator := NewPluginOperationDelegator(
		provider,
		&delegationTestLookup{},
		testmocks.NewMockPluginManager(),
		&delegationTestState{disabled: make(map[string]bool)},
		logger,
	)

	present, found := delegator.GetOperation("target.first")
	require.True(t, found)
	assert.Same(t, first, present)

	absent, found := delegator.GetOperation("target.absent")
	assert.False(t, found)
	assert.Nil(t, absent)

	listed := delegator.ListOperations()
	require.Len(t, listed, 2)
	assert.Same(t, first, listed[0])
	assert.Same(t, second, listed[1])
	assert.Equal(t, ordered, listed)
	assert.Equal(t, []string{"target.first", "target.absent"}, provider.getCalls)
	assert.Equal(t, 1, provider.listCalls)
	assert.Empty(t, provider.ExecuteCalls())
	assert.Zero(t, delegationTestScopeCount(delegator))
	assert.Empty(t, logger.GetMessages())
}

func TestDelegatedOperationRoutesAuthorizedQualifiedCallPreservesStructuredResultAndCleansScopes(t *testing.T) {
	t.Run("delegates one exact authorized call", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		inputs := map[string]any{
			"nested": map[string]any{"items": []any{"value", 7}},
		}
		expected := &pluginmodel.OperationResult{
			Success: true,
			Outputs: map[string]any{"nested": map[string]any{"ok": true}},
		}
		var orderMu sync.Mutex
		order := make([]string, 0, 2)
		fixture.lookup.fn = func(
			context.Context,
			pluginmodel.QualifiedOperation,
		) (bool, error) {
			orderMu.Lock()
			order = append(order, "lookup")
			orderMu.Unlock()
			return true, nil
		}
		fixture.provider.SetExecuteFunc(func(
			ctx context.Context,
			name string,
			gotInputs map[string]any,
		) (*pluginmodel.OperationResult, error) {
			orderMu.Lock()
			order = append(order, "execute")
			orderMu.Unlock()
			scopeID, ok := pluginmodel.DelegationScopeFromContext(ctx)
			require.True(t, ok)
			chain, ok := fixture.delegator.scope(scopeID)
			require.True(t, ok)
			tail, ok := chain.Tail()
			require.True(t, ok)
			assert.Equal(t, pluginmodel.DelegationNode{Plugin: "target", Operation: "run"}, tail)
			assert.Equal(t, "target.run", name)
			assert.Equal(t, inputs, gotInputs)
			return expected, nil
		})
		ctx := context.WithValue(context.Background(), delegationTestContextKey{}, "caller-context")

		result, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", inputs),
		)

		require.NoError(t, err)
		assert.Same(t, expected, result)
		lookupCalls := fixture.lookup.Calls()
		require.Len(t, lookupCalls, 1)
		assert.Equal(t, pluginmodel.QualifiedOperation{Plugin: "target", Operation: "run"}, lookupCalls[0].op)
		assert.Equal(t, ctx, lookupCalls[0].ctx)
		providerCalls := fixture.provider.GetExecuteCalls()
		require.Len(t, providerCalls, 1)
		assert.Equal(t, "target.run", providerCalls[0].Name)
		assert.Equal(t, inputs, providerCalls[0].Inputs)
		assert.Equal(t, []string{"lookup", "execute"}, order)
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))

		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("seeds and removes a canonical external root scope", func(t *testing.T) {
		plugins := testmocks.NewMockPluginManager()
		caller := plugins.AddPlugin("caller", pluginmodel.StatusRunning)
		caller.Type = pluginmodel.PluginTypeExternal
		provider := &delegationTestProvider{}
		logger := testmocks.NewMockLogger()
		delegator := NewPluginOperationDelegator(
			provider,
			&delegationTestLookup{},
			plugins,
			&delegationTestState{disabled: make(map[string]bool)},
			logger,
		)
		var seededID pluginmodel.DelegationScopeID
		provider.execute = func(
			ctx context.Context,
			_ string,
			_ map[string]any,
		) (*pluginmodel.OperationResult, error) {
			var ok bool
			seededID, ok = pluginmodel.DelegationScopeFromContext(ctx)
			require.True(t, ok)
			assert.Equal(t, 1, delegationTestScopeCount(delegator))
			return &pluginmodel.OperationResult{Success: true}, nil
		}

		result, err := delegator.Execute(context.Background(), "caller.start", map[string]any{"value": 1})

		require.NoError(t, err)
		require.True(t, result.Success)
		assert.NotEmpty(t, seededID)
		assert.Zero(t, delegationTestScopeCount(delegator))
		_, err = delegator.Execute(
			pluginmodel.WithDelegationScope(context.Background(), seededID),
			"caller.start",
			nil,
		)
		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid)
		assert.Len(t, provider.ExecuteCalls(), 1)
		assert.Empty(t, logger.GetMessages())
	})

	t.Run("forwards ordinary provider routes with the original context", func(t *testing.T) {
		tests := []struct {
			name      string
			operation string
			configure func(*testmocks.MockPluginManager)
		}{
			{name: "unqualified", operation: "plain"},
			{name: "malformed", operation: "Bad.operation"},
			{name: "unmatched", operation: "missing.run"},
			{
				name:      "unclassified plugin",
				operation: "unknown.run",
				configure: func(plugins *testmocks.MockPluginManager) {
					plugins.AddPlugin("unknown", pluginmodel.StatusRunning)
				},
			},
			{
				name:      "builtin",
				operation: "http.request",
				configure: func(plugins *testmocks.MockPluginManager) {
					builtin := plugins.AddPlugin("http", pluginmodel.StatusBuiltin)
					builtin.Type = pluginmodel.PluginTypeBuiltin
				},
			},
		}
		for i := range tests {
			testCase := tests[i]
			t.Run(testCase.name, func(t *testing.T) {
				plugins := testmocks.NewMockPluginManager()
				if testCase.configure != nil {
					testCase.configure(plugins)
				}
				provider := &delegationTestProvider{}
				delegator := NewPluginOperationDelegator(provider, nil, plugins, nil, nil)
				ctx := context.WithValue(context.Background(), delegationTestContextKey{}, testCase.name)
				inputs := map[string]any{"route": testCase.name}

				_, err := delegator.Execute(ctx, testCase.operation, inputs)

				require.NoError(t, err)
				calls := provider.ExecuteCalls()
				require.Len(t, calls, 1)
				assert.Equal(t, ctx, calls[0].ctx)
				assert.Equal(t, testCase.operation, calls[0].name)
				assert.Equal(t, inputs, calls[0].inputs)
				assert.Zero(t, delegationTestScopeCount(delegator))
			})
		}
	})

	t.Run("reuses only a matching live scope", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		scopeID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "target", Operation: "run",
		})
		ctx := pluginmodel.WithDelegationScope(context.Background(), scopeID)

		_, err := fixture.delegator.Execute(ctx, "target.run", map[string]any{"ok": true})

		require.NoError(t, err)
		assert.Len(t, fixture.provider.GetExecuteCalls(), 1)
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(scopeID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})
}

func TestDelegatedOperationRejectsUnavailableUnknownOrUnauthorizedTargets(t *testing.T) {
	t.Run("rejects malformed request before scope lookup", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		_, err := fixture.delegator.DelegateOperation(
			context.Background(),
			"caller",
			delegationTestRequest("unused", "Bad", "operation", nil),
		)
		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationInvalidRequest)
		assert.Empty(t, fixture.lookup.Calls())
		assert.Empty(t, fixture.provider.GetExecuteCalls())
	})

	lookupErr := errors.New("lookup transport sentinel")
	tests := []struct {
		name        string
		operation   pluginmodel.QualifiedOperation
		configure   func(*delegationTestFixture)
		wantCode    domainerrors.ErrorCode
		wantCause   error
		wantLookups int
	}{
		{
			name:      "missing canonical target",
			operation: pluginmodel.QualifiedOperation{Plugin: "missing", Operation: "run"},
			wantCode:  domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
		},
		{
			name:      "workflow alias is not a canonical target",
			operation: pluginmodel.QualifiedOperation{Plugin: "alias", Operation: "run"},
			configure: func(fixture *delegationTestFixture) {
				alias := fixture.plugins.AddPlugin("alias", pluginmodel.StatusRunning)
				alias.Manifest.Name = "target"
			},
			wantCode: domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
		},
		{
			name:      "disabled target",
			operation: pluginmodel.QualifiedOperation{Plugin: "target", Operation: "run"},
			configure: func(fixture *delegationTestFixture) {
				fixture.state.disabled["target"] = true
			},
			wantCode: domainerrors.ErrorCodeExecutionPluginDisabled,
		},
		{
			name:      "known target without operation",
			operation: pluginmodel.QualifiedOperation{Plugin: "target", Operation: "run"},
			configure: func(fixture *delegationTestFixture) {
				fixture.lookup.fn = func(
					context.Context,
					pluginmodel.QualifiedOperation,
				) (bool, error) {
					return false, nil
				}
			},
			wantCode:    domainerrors.ErrorCodeExecutionPluginDelegationOperationUnknown,
			wantCause:   operation.ErrOperationNotFound,
			wantLookups: 1,
		},
		{
			name:      "operation lookup failure",
			operation: pluginmodel.QualifiedOperation{Plugin: "target", Operation: "run"},
			configure: func(fixture *delegationTestFixture) {
				fixture.lookup.fn = func(
					context.Context,
					pluginmodel.QualifiedOperation,
				) (bool, error) {
					return false, lookupErr
				}
			},
			wantCode:    domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
			wantCause:   lookupErr,
			wantLookups: 1,
		},
	}

	for i := range tests {
		testCase := tests[i]
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newDelegationTestFixture(t)
			if testCase.configure != nil {
				testCase.configure(fixture)
			}
			parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
				Plugin: "caller", Operation: "start",
			})

			_, err := fixture.delegator.DelegateOperation(
				context.Background(),
				"caller",
				delegationTestRequest(
					parentID,
					testCase.operation.Plugin,
					testCase.operation.Operation,
					nil,
				),
			)

			requireDelegationTestError(t, err, testCase.wantCode)
			if testCase.wantCause != nil {
				assert.ErrorIs(t, err, testCase.wantCause)
			}
			assert.Len(t, fixture.lookup.Calls(), testCase.wantLookups)
			assert.Empty(t, fixture.provider.GetExecuteCalls())
			assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
			fixture.delegator.removeScope(parentID)
			assert.Zero(t, delegationTestScopeCount(fixture.delegator))
		})
	}
}

func TestDelegatedOperationDoesNotInvokeUnauthorizedTarget(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*pluginmodel.PluginInfo)
	}{
		{
			name: "missing delegation capability",
			configure: func(caller *pluginmodel.PluginInfo) {
				caller.Manifest.Capabilities = nil
			},
		},
		{
			name: "nonmatching exact allow rule",
			configure: func(caller *pluginmodel.PluginInfo) {
				caller.Manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
					Plugin: "target", Operation: "other",
				}}
			},
		},
		{
			name: "missing caller manifest",
			configure: func(caller *pluginmodel.PluginInfo) {
				caller.Manifest = nil
			},
		},
	}

	for i := range tests {
		testCase := tests[i]
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newDelegationTestFixture(t)
			caller, found := fixture.plugins.Get("caller")
			require.True(t, found)
			testCase.configure(caller)
			parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
				Plugin: "caller", Operation: "start",
			})

			_, err := fixture.delegator.DelegateOperation(
				context.Background(),
				"caller",
				delegationTestRequest(parentID, "target", "run", map[string]any{"secret": true}),
			)

			requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationDenied)
			assert.Empty(t, fixture.lookup.Calls())
			assert.Empty(t, fixture.provider.GetExecuteCalls())
			fixture.delegator.removeScope(parentID)
			assert.Zero(t, delegationTestScopeCount(fixture.delegator))
		})
	}
}

func TestDelegatedOperationPreservesTargetBusinessError(t *testing.T) {
	fixture := newDelegationTestFixture(t)
	parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
		Plugin: "caller", Operation: "start",
	})
	expected := &pluginmodel.OperationResult{
		Success: false,
		Outputs: map[string]any{"retryable": false, "nested": map[string]any{"attempt": 2}},
		Error:   "target rejected request",
	}
	fixture.provider.SetExecuteFunc(func(
		context.Context,
		string,
		map[string]any,
	) (*pluginmodel.OperationResult, error) {
		return expected, nil
	})

	result, err := fixture.delegator.DelegateOperation(
		context.Background(),
		"caller",
		delegationTestRequest(parentID, "target", "run", map[string]any{"value": 1}),
	)

	require.NoError(t, err)
	assert.Same(t, expected, result)
	assert.False(t, result.Success)
	assert.Len(t, fixture.lookup.Calls(), 1)
	assert.Len(t, fixture.provider.GetExecuteCalls(), 1)
	assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
	fixture.delegator.removeScope(parentID)
	assert.Zero(t, delegationTestScopeCount(fixture.delegator))
}

func TestDelegatedOperationPropagatesCancellationAndDeadline(t *testing.T) {
	t.Run("cancellation interrupts the exact lookup context", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		entered := make(chan context.Context, 1)
		fixture.lookup.fn = func(
			ctx context.Context,
			_ pluginmodel.QualifiedOperation,
		) (bool, error) {
			entered <- ctx
			<-ctx.Done()
			return false, ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := fixture.delegator.DelegateOperation(
				ctx,
				"caller",
				delegationTestRequest(parentID, "target", "run", nil),
			)
			result <- err
		}()

		select {
		case lookupCtx := <-entered:
			assert.Equal(t, ctx, lookupCtx)
		case <-time.After(time.Second):
			t.Fatal("lookup was not entered")
		}
		cancel()
		select {
		case err := <-result:
			requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationCanceled)
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("canceled delegation did not return promptly")
		}
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("deadline interrupts lookup without a delegator timeout", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		entered := make(chan time.Time, 1)
		fixture.lookup.fn = func(
			ctx context.Context,
			_ pluginmodel.QualifiedOperation,
		) (bool, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			entered <- deadline
			<-ctx.Done()
			return false, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		expectedDeadline, ok := ctx.Deadline()
		require.True(t, ok)
		started := time.Now()

		_, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationDeadlineExceeded)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, expectedDeadline, <-entered)
		assert.Less(t, time.Since(started), time.Second)
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("cancellation between lookup and dispatch prevents execute", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		ctx, cancel := context.WithCancel(context.Background())
		fixture.lookup.fn = func(
			context.Context,
			pluginmodel.QualifiedOperation,
		) (bool, error) {
			cancel()
			return true, nil
		}

		_, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationCanceled)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Len(t, fixture.lookup.Calls(), 1)
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("pre-canceled context prevents lookup", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationCanceled)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, fixture.lookup.Calls())
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})
}

func TestDelegatedOperationRejectsDirectAndIndirectCycles(t *testing.T) {
	tests := []struct {
		name      string
		caller    string
		nodes     []pluginmodel.DelegationNode
		operation pluginmodel.QualifiedOperation
		configure func(*delegationTestFixture)
	}{
		{
			name:   "direct caller repeat",
			caller: "caller",
			nodes: []pluginmodel.DelegationNode{{
				Plugin: "caller", Operation: "start",
			}},
			operation: pluginmodel.QualifiedOperation{Plugin: "caller", Operation: "again"},
		},
		{
			name:   "indirect ancestor repeat",
			caller: "middle",
			nodes: []pluginmodel.DelegationNode{
				{Plugin: "caller", Operation: "start"},
				{Plugin: "middle", Operation: "continue"},
			},
			operation: pluginmodel.QualifiedOperation{Plugin: "caller", Operation: "again"},
			configure: func(fixture *delegationTestFixture) {
				middle := fixture.plugins.AddPlugin("middle", pluginmodel.StatusRunning)
				middle.Type = pluginmodel.PluginTypeExternal
			},
		},
	}

	for i := range tests {
		testCase := tests[i]
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newDelegationTestFixture(t)
			if testCase.configure != nil {
				testCase.configure(fixture)
			}
			parentID := fixture.registerScopeChain(t, testCase.nodes)

			_, err := fixture.delegator.DelegateOperation(
				context.Background(),
				testCase.caller,
				delegationTestRequest(
					parentID,
					testCase.operation.Plugin,
					testCase.operation.Operation,
					nil,
				),
			)

			requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationCycle)
			assert.Empty(t, fixture.lookup.Calls())
			assert.Empty(t, fixture.provider.GetExecuteCalls())
			assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
			fixture.delegator.removeScope(parentID)
			assert.Zero(t, delegationTestScopeCount(fixture.delegator))
		})
	}
}

func TestDelegatedOperationIsolatesConcurrentCallChains(t *testing.T) {
	plugins := testmocks.NewMockPluginManager()
	for _, name := range []string{"caller-a", "caller-b"} {
		caller := plugins.AddPlugin(name, pluginmodel.StatusRunning)
		caller.Type = pluginmodel.PluginTypeExternal
		caller.Manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
		caller.Manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
			Plugin: "target-" + name[len("caller-"):], Operation: "run",
		}}
	}
	for _, name := range []string{"target-a", "target-b"} {
		target := plugins.AddPlugin(name, pluginmodel.StatusRunning)
		target.Type = pluginmodel.PluginTypeExternal
	}
	lookup := &delegationTestLookup{}
	provider := &delegationTestProvider{}
	delegator := NewPluginOperationDelegator(
		provider,
		lookup,
		plugins,
		&delegationTestState{disabled: make(map[string]bool)},
		testmocks.NewMockLogger(),
	)
	parentA := delegator.registerScope(pluginmodel.NewDelegationChain(pluginmodel.DelegationNode{
		Plugin: "caller-a", Operation: "start",
	}))
	parentB := delegator.registerScope(pluginmodel.NewDelegationChain(pluginmodel.DelegationNode{
		Plugin: "caller-b", Operation: "start",
	}))
	type enteredCall struct {
		name    string
		scopeID pluginmodel.DelegationScopeID
	}
	entered := make(chan enteredCall, 2)
	release := make(chan struct{})
	provider.execute = func(
		ctx context.Context,
		name string,
		_ map[string]any,
	) (*pluginmodel.OperationResult, error) {
		scopeID, ok := pluginmodel.DelegationScopeFromContext(ctx)
		if !ok {
			return nil, errors.New("missing child scope")
		}
		entered <- enteredCall{name: name, scopeID: scopeID}
		<-release
		return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"name": name}}, nil
	}
	type delegationResult struct {
		result *pluginmodel.OperationResult
		err    error
	}
	results := make(chan delegationResult, 2)
	call := func(caller string, parentID pluginmodel.DelegationScopeID, target string) {
		result, err := delegator.DelegateOperation(
			context.Background(),
			caller,
			delegationTestRequest(parentID, target, "run", map[string]any{"caller": caller}),
		)
		results <- delegationResult{result: result, err: err}
	}
	go call("caller-a", parentA, "target-a")
	go call("caller-b", parentB, "target-b")

	seen := make(map[string]pluginmodel.DelegationScopeID, 2)
	for range 2 {
		select {
		case current := <-entered:
			seen[current.name] = current.scopeID
			chain, ok := delegator.scope(current.scopeID)
			require.True(t, ok)
			tail, ok := chain.Tail()
			require.True(t, ok)
			assert.Equal(t, current.name, tail.Plugin+"."+tail.Operation)
		case <-time.After(time.Second):
			t.Fatal("concurrent delegated calls did not both reach the provider")
		}
	}
	require.Len(t, seen, 2)
	assert.NotEqual(t, seen["target-a.run"], seen["target-b.run"])
	assert.Equal(t, 4, delegationTestScopeCount(delegator))
	close(release)
	for range 2 {
		current := <-results
		require.NoError(t, current.err)
		require.NotNil(t, current.result)
		assert.True(t, current.result.Success)
	}
	assert.Len(t, lookup.Calls(), 2)
	assert.Len(t, provider.ExecuteCalls(), 2)
	assert.Equal(t, 2, delegationTestScopeCount(delegator))
	delegator.removeScope(parentA)
	delegator.removeScope(parentB)
	assert.Zero(t, delegationTestScopeCount(delegator))
}

func TestDelegatedOperationRejectsMissingExpiredOrMismatchedScopes(t *testing.T) {
	t.Run("missing delegation scope", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		_, err := fixture.delegator.DelegateOperation(
			context.Background(),
			"caller",
			delegationTestRequest("missing", "target", "run", nil),
		)
		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid)
		assert.Empty(t, fixture.provider.GetExecuteCalls())
	})

	t.Run("expired delegation scope", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		scopeID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		fixture.delegator.removeScope(scopeID)
		_, err := fixture.delegator.DelegateOperation(
			context.Background(),
			"caller",
			delegationTestRequest(scopeID, "target", "run", nil),
		)
		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid)
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("caller does not match scope tail", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		scopeID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		_, err := fixture.delegator.DelegateOperation(
			context.Background(),
			"other",
			delegationTestRequest(scopeID, "target", "run", nil),
		)
		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid)
		assert.Empty(t, fixture.provider.GetExecuteCalls())
		fixture.delegator.removeScope(scopeID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("execute rejects stale or operation-mismatched scope", func(t *testing.T) {
		tests := []struct {
			name      string
			operation string
			expire    bool
		}{
			{name: "stale", operation: "target.run", expire: true},
			{name: "operation mismatch", operation: "target.other"},
			{name: "plugin mismatch", operation: "caller.run"},
		}
		for i := range tests {
			testCase := tests[i]
			t.Run(testCase.name, func(t *testing.T) {
				fixture := newDelegationTestFixture(t)
				scopeID := fixture.registerScope(t, pluginmodel.DelegationNode{
					Plugin: "target", Operation: "run",
				})
				if testCase.expire {
					fixture.delegator.removeScope(scopeID)
				}
				_, err := fixture.delegator.Execute(
					pluginmodel.WithDelegationScope(context.Background(), scopeID),
					testCase.operation,
					nil,
				)
				requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid)
				assert.Empty(t, fixture.provider.GetExecuteCalls())
				if !testCase.expire {
					fixture.delegator.removeScope(scopeID)
				}
				assert.Zero(t, delegationTestScopeCount(fixture.delegator))
			})
		}
	})
}

func TestDelegatedOperationCleansScopesAfterErrorCancellationDeadlineAndPanic(t *testing.T) {
	t.Run("root execution terminal paths", func(t *testing.T) {
		tests := []struct {
			name      string
			ctx       func() (context.Context, context.CancelFunc)
			provider  func(context.Context) (*pluginmodel.OperationResult, error)
			wantError error
			wantPanic bool
		}{
			{
				name: "error",
				provider: func(context.Context) (*pluginmodel.OperationResult, error) {
					return nil, operation.ErrOperationNotFound
				},
				wantError: operation.ErrOperationNotFound,
			},
			{
				name: "cancellation",
				ctx: func() (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, func() {}
				},
				provider: func(ctx context.Context) (*pluginmodel.OperationResult, error) {
					return nil, ctx.Err()
				},
				wantError: context.Canceled,
			},
			{
				name: "deadline",
				ctx: func() (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				},
				provider: func(ctx context.Context) (*pluginmodel.OperationResult, error) {
					return nil, ctx.Err()
				},
				wantError: context.DeadlineExceeded,
			},
			{
				name: "panic",
				provider: func(context.Context) (*pluginmodel.OperationResult, error) {
					delegationTestTriggerPanic()
					return &pluginmodel.OperationResult{}, nil
				},
				wantPanic: true,
			},
		}
		for i := range tests {
			testCase := tests[i]
			t.Run(testCase.name, func(t *testing.T) {
				plugins := testmocks.NewMockPluginManager()
				caller := plugins.AddPlugin("caller", pluginmodel.StatusRunning)
				caller.Type = pluginmodel.PluginTypeExternal
				provider := &delegationTestProvider{}
				delegator := NewPluginOperationDelegator(provider, nil, plugins, nil, nil)
				provider.execute = func(
					ctx context.Context,
					_ string,
					_ map[string]any,
				) (*pluginmodel.OperationResult, error) {
					_, ok := pluginmodel.DelegationScopeFromContext(ctx)
					require.True(t, ok)
					assert.Equal(t, 1, delegationTestScopeCount(delegator))
					return testCase.provider(ctx)
				}
				ctx := context.Background()
				cancel := func() {}
				if testCase.ctx != nil {
					ctx, cancel = testCase.ctx()
				}
				defer cancel()

				invoke := func() {
					_, err := delegator.Execute(ctx, "caller.start", nil)
					if testCase.wantError != nil {
						assert.ErrorIs(t, err, testCase.wantError)
					} else {
						require.NoError(t, err)
					}
				}
				if testCase.wantPanic {
					assert.Panics(t, invoke)
				} else {
					invoke()
				}
				assert.Zero(t, delegationTestScopeCount(delegator))
			})
		}
	})

	t.Run("provider error", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		providerErr := errors.New("provider transport failed")
		fixture.provider.SetExecuteError(providerErr)

		_, err := fixture.delegator.DelegateOperation(
			context.Background(),
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable)
		assert.Equal(t, "delegation target is unavailable", err.Error())
		assert.ErrorIs(t, err, providerErr)
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("provider cancellation", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		ctx, cancel := context.WithCancel(context.Background())
		fixture.provider.SetExecuteFunc(func(
			context.Context,
			string,
			map[string]any,
		) (*pluginmodel.OperationResult, error) {
			cancel()
			return nil, context.Canceled
		})

		_, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationCanceled)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("provider deadline", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		fixture.provider.SetExecuteFunc(func(
			ctx context.Context,
			_ string,
			_ map[string]any,
		) (*pluginmodel.OperationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := fixture.delegator.DelegateOperation(
			ctx,
			"caller",
			delegationTestRequest(parentID, "target", "run", nil),
		)

		requireDelegationTestError(t, err, domainerrors.ErrorCodeExecutionPluginDelegationDeadlineExceeded)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})

	t.Run("provider panic", func(t *testing.T) {
		fixture := newDelegationTestFixture(t)
		parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
			Plugin: "caller", Operation: "start",
		})
		fixture.provider.SetExecuteFunc(func(
			context.Context,
			string,
			map[string]any,
		) (*pluginmodel.OperationResult, error) {
			delegationTestTriggerPanic()
			return &pluginmodel.OperationResult{}, nil
		})

		assert.Panics(t, func() {
			_, _ = fixture.delegator.DelegateOperation(
				context.Background(),
				"caller",
				delegationTestRequest(parentID, "target", "run", nil),
			)
		})
		assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
		fixture.delegator.removeScope(parentID)
		assert.Zero(t, delegationTestScopeCount(fixture.delegator))
	})
}

func delegationTestTriggerPanic() {
	_ = reflect.Value{}.Interface()
}

func TestDelegatedOperationErrorsAndLogsDoNotExposeSensitiveDataOrAuthorizationDetails(t *testing.T) {
	const (
		inputSentinel  = "sensitive-input-sentinel"
		outputSentinel = "sensitive-output-sentinel"
		ruleSentinel   = "sensitive-rule-sentinel"
		configSentinel = "sensitive-config-sentinel"
		causeSentinel  = "sensitive-transport-cause"
	)
	fixture := newDelegationTestFixture(t)
	caller, found := fixture.plugins.Get("caller")
	require.True(t, found)
	caller.Manifest.Delegation.Allow = append(
		caller.Manifest.Delegation.Allow,
		pluginmodel.QualifiedOperation{Plugin: "unrelated", Operation: ruleSentinel},
	)
	target, found := fixture.plugins.Get("target")
	require.True(t, found)
	target.Manifest.Config = map[string]pluginmodel.ConfigField{
		"credential": {Type: pluginmodel.ConfigTypeString, Description: configSentinel},
	}
	parentID := fixture.registerScope(t, pluginmodel.DelegationNode{
		Plugin: "caller", Operation: "start",
	})
	transportErr := errors.New(causeSentinel)
	fixture.provider.SetExecuteFunc(func(
		context.Context,
		string,
		map[string]any,
	) (*pluginmodel.OperationResult, error) {
		return &pluginmodel.OperationResult{
			Success: false,
			Outputs: map[string]any{"secret": outputSentinel},
		}, transportErr
	})

	result, err := fixture.delegator.DelegateOperation(
		context.Background(),
		"caller",
		delegationTestRequest(parentID, "target", "run", map[string]any{
			"nested": map[string]any{"secret": inputSentinel},
		}),
	)

	assert.Nil(t, result)
	structured := requireDelegationTestError(
		t,
		err,
		domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
	)
	assert.ErrorIs(t, err, transportErr)
	safeSurfaces := fmt.Sprint(
		err.Error(),
		structured.Message,
		structured.Details,
		fixture.logger.GetMessages(),
	)
	for _, secret := range []string{
		inputSentinel,
		outputSentinel,
		ruleSentinel,
		configSentinel,
		causeSentinel,
	} {
		assert.NotContains(t, safeSurfaces, secret)
	}
	assert.Equal(t, 1, delegationTestScopeCount(fixture.delegator))
	fixture.delegator.removeScope(parentID)
	assert.Zero(t, delegationTestScopeCount(fixture.delegator))
}
