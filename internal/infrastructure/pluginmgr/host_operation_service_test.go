package pluginmgr

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingHostOperationDelegator struct {
	mu           sync.Mutex
	calls        int
	caller       string
	request      ports.PluginOperationDelegationRequest
	result       *pluginmodel.OperationResult
	err          error
	publishCalls int
}

func (d *recordingHostOperationDelegator) DelegateOperation(
	_ context.Context,
	caller string,
	request ports.PluginOperationDelegationRequest,
) (*pluginmodel.OperationResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.caller = caller
	d.request = request
	return d.result, d.err
}

func (d *recordingHostOperationDelegator) Publish(context.Context, *pluginmodel.DomainEvent) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.publishCalls++
	return nil
}

func (*recordingHostOperationDelegator) Close() error { return nil }

func (d *recordingHostOperationDelegator) snapshot() (int, string, ports.PluginOperationDelegationRequest, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls, d.caller, d.request, d.publishCalls
}

type recordingDelegationLogger struct {
	mu      sync.Mutex
	records []string
}

func (l *recordingDelegationLogger) append(message string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, fmt.Sprint(append([]any{message}, fields...)...))
}

func (l *recordingDelegationLogger) Debug(message string, fields ...any) {
	l.append(message, fields...)
}

func (l *recordingDelegationLogger) Info(message string, fields ...any) {
	l.append(message, fields...)
}

func (l *recordingDelegationLogger) Warn(message string, fields ...any) {
	l.append(message, fields...)
}

func (l *recordingDelegationLogger) Error(message string, fields ...any) {
	l.append(message, fields...)
}

func (l *recordingDelegationLogger) WithContext(map[string]any) ports.Logger { return l }

func (l *recordingDelegationLogger) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.records, "\n")
}

func assertDelegationTextOmits(t *testing.T, text string, sentinels ...string) {
	t.Helper()
	for _, sentinel := range sentinels {
		assert.NotContains(t, text, sentinel)
	}
}

func TestHostOperationServiceUsesBoundCallerIdentity(t *testing.T) {
	delegator := &recordingHostOperationDelegator{result: &pluginmodel.OperationResult{
		Success: true,
		Outputs: map[string]any{"output": "delegated"},
	}}
	service := newHostOperationService("canonical-caller", delegator, &recordingDelegationLogger{})

	response, err := service.DelegateOperation(context.Background(), &pluginv1.DelegateOperationRequest{
		QualifiedOperation: "target.nested.operation",
		DelegationScopeId:  "opaque-scope",
		Inputs: map[string][]byte{
			"caller": []byte(`"spoofed-caller"`),
			"nested": []byte(`{"items":[true,null,{"count":2}]}`),
		},
	})

	require.NoError(t, err)
	require.NotNil(t, response)
	require.NotNil(t, response.Result)
	calls, caller, request, publishes := delegator.snapshot()
	assert.Equal(t, 1, calls)
	assert.Equal(t, "canonical-caller", caller)
	assert.Equal(t, pluginmodel.DelegationScopeID("opaque-scope"), request.ScopeID)
	assert.Equal(t, pluginmodel.QualifiedOperation{Plugin: "target", Operation: "nested.operation"}, request.Operation)
	assert.Equal(t, "spoofed-caller", request.Inputs["caller"])
	assert.Equal(t, map[string]any{
		"items": []any{true, nil, map[string]any{"count": float64(2)}},
	}, request.Inputs["nested"])
	assert.Zero(t, publishes)
}

func TestHostOperationServiceRejectsInvalidRequestsWithoutCallingDelegator(t *testing.T) {
	const rawInputSentinel = "raw-input-payload-sentinel"
	tests := []struct {
		name    string
		request *pluginv1.DelegateOperationRequest
	}{
		{name: "nil request"},
		{name: "empty qualified operation", request: &pluginv1.DelegateOperationRequest{}},
		{name: "dotless qualified operation", request: &pluginv1.DelegateOperationRequest{QualifiedOperation: "dotless"}},
		{name: "empty plugin segment", request: &pluginv1.DelegateOperationRequest{QualifiedOperation: ".operation"}},
		{name: "empty operation segment", request: &pluginv1.DelegateOperationRequest{QualifiedOperation: "plugin."}},
		{name: "empty nested segment", request: &pluginv1.DelegateOperationRequest{QualifiedOperation: "plugin.nested..operation"}},
		{
			name: "invalid first input",
			request: &pluginv1.DelegateOperationRequest{
				QualifiedOperation: "plugin.operation",
				Inputs:             map[string][]byte{"first": []byte(rawInputSentinel + "{")},
			},
		},
		{
			name: "invalid middle input",
			request: &pluginv1.DelegateOperationRequest{
				QualifiedOperation: "plugin.operation",
				Inputs:             map[string][]byte{"middle": []byte(rawInputSentinel + "[")},
			},
		},
		{
			name: "invalid last input",
			request: &pluginv1.DelegateOperationRequest{
				QualifiedOperation: "plugin.operation",
				Inputs:             map[string][]byte{"last": []byte(rawInputSentinel + `"`)},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delegator := &recordingHostOperationDelegator{}
			logger := &recordingDelegationLogger{}
			service := newHostOperationService("caller", delegator, logger)

			response, err := service.DelegateOperation(context.Background(), tt.request)

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Nil(t, response.Result)
			assert.Equal(t, string(domainerrors.ErrorCodeExecutionPluginDelegationInvalidRequest), response.ErrorCode)
			assert.NotEmpty(t, response.ErrorMessage)
			calls, _, _, publishes := delegator.snapshot()
			assert.Zero(t, calls)
			assert.Zero(t, publishes)
			assertDelegationTextOmits(
				t,
				response.ErrorCode+response.ErrorMessage+logger.String(),
				rawInputSentinel,
				"invalid character",
				"unexpected end of JSON input",
			)
		})
	}
}

func TestHostOperationServiceMapsStructuredResultsAndSafeErrors(t *testing.T) {
	resultTests := []struct {
		name   string
		result *pluginmodel.OperationResult
	}{
		{
			name:   "empty outputs",
			result: &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{}},
		},
		{
			name: "nested outputs",
			result: &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
				"nested": map[string]any{"items": []any{float64(1), nil, "value"}},
			}},
		},
		{
			name: "string output",
			result: &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
				"output": "target-output-value",
			}},
		},
		{
			name: "empty string output",
			result: &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
				"output": "",
			}},
		},
		{
			name: "non string output",
			result: &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
				"output": map[string]any{"nested": true},
			}},
		},
		{
			name: "business failure",
			result: &pluginmodel.OperationResult{
				Success: false,
				Outputs: map[string]any{"details": []any{"retryable", false}},
				Error:   "business rule rejected the operation",
			},
		},
	}

	for _, tt := range resultTests {
		t.Run(tt.name, func(t *testing.T) {
			delegator := &recordingHostOperationDelegator{result: tt.result}
			response, err := newHostOperationService(
				"caller",
				delegator,
				&recordingDelegationLogger{},
			).DelegateOperation(context.Background(), &pluginv1.DelegateOperationRequest{
				QualifiedOperation: "target.operation",
				DelegationScopeId:  "scope",
			})

			require.NoError(t, err)
			require.NotNil(t, response)
			require.NotNil(t, response.Result)
			assert.Empty(t, response.ErrorCode)
			assert.Empty(t, response.ErrorMessage)
			assert.Equal(t, tt.result, convertExecuteResponse("target", response.Result))
			assert.Len(t, response.Result.Data, len(tt.result.Outputs))
			if output, ok := tt.result.Outputs["output"].(string); ok {
				assert.Equal(t, output, response.Result.Output)
			} else {
				assert.Empty(t, response.Result.Output)
			}
		})
	}

	structuredCodes := []domainerrors.ErrorCode{
		domainerrors.ErrorCodeExecutionPluginDelegationInvalidRequest,
		domainerrors.ErrorCodeExecutionPluginDelegationScopeInvalid,
		domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
		domainerrors.ErrorCodeExecutionPluginDisabled,
		domainerrors.ErrorCodeExecutionPluginDelegationOperationUnknown,
		domainerrors.ErrorCodeExecutionPluginDelegationDenied,
		domainerrors.ErrorCodeExecutionPluginDelegationCycle,
		domainerrors.ErrorCodeExecutionPluginDelegationCanceled,
		domainerrors.ErrorCodeExecutionPluginDelegationDeadlineExceeded,
		domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
	}

	for _, code := range structuredCodes {
		t.Run(string(code), func(t *testing.T) {
			const safeMessage = "safe delegation category message"
			const detailsSentinel = "details-sentinel"
			const causeSentinel = "wrapped-cause-sentinel"
			logger := &recordingDelegationLogger{}
			delegator := &recordingHostOperationDelegator{err: domainerrors.NewStructuredError(
				code,
				safeMessage,
				map[string]any{"private": detailsSentinel},
				errors.New(causeSentinel),
			)}

			response, err := newHostOperationService("caller", delegator, logger).DelegateOperation(
				context.Background(),
				&pluginv1.DelegateOperationRequest{
					QualifiedOperation: "target.operation",
					DelegationScopeId:  "scope",
				},
			)

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Nil(t, response.Result)
			assert.Equal(t, string(code), response.ErrorCode)
			assert.Equal(t, safeMessage, response.ErrorMessage)
			assertDelegationTextOmits(
				t,
				response.ErrorCode+response.ErrorMessage+logger.String(),
				detailsSentinel,
				causeSentinel,
				"input-sentinel",
				"output-sentinel",
				"allow-rule-sentinel",
				"configuration-sentinel",
			)
		})
	}

	t.Run("unsupported output value", func(t *testing.T) {
		logger := &recordingDelegationLogger{}
		delegator := &recordingHostOperationDelegator{result: &pluginmodel.OperationResult{
			Success: true,
			Outputs: map[string]any{"unsupported": make(chan int)},
		}}

		response, err := newHostOperationService("caller", delegator, logger).DelegateOperation(
			context.Background(),
			&pluginv1.DelegateOperationRequest{
				QualifiedOperation: "target.operation",
				DelegationScopeId:  "scope",
			},
		)

		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Nil(t, response.Result)
		assert.Equal(t, string(domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable), response.ErrorCode)
		assert.NotEmpty(t, response.ErrorMessage)
		assert.NotContains(t, response.ErrorMessage+logger.String(), "unsupported type")
	})
}

func TestHostOperationServiceDoesNotInvokeDeniedTarget(t *testing.T) {
	provider := testmocks.NewMockOperationProvider()
	plugins := testmocks.NewMockPluginManager()
	caller := plugins.AddPlugin("caller", pluginmodel.StatusRunning)
	caller.Type = pluginmodel.PluginTypeExternal
	caller.Manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
	// The caller deliberately has no allow rule for target.operation.
	target := plugins.AddPlugin("target", pluginmodel.StatusRunning)
	target.Type = pluginmodel.PluginTypeExternal
	delegator := application.NewPluginOperationDelegator(provider, nil, plugins, nil, &recordingDelegationLogger{})
	service := newHostOperationService("caller", delegator, &recordingDelegationLogger{})

	var reverseResponse *pluginv1.DelegateOperationResponse
	provider.SetExecuteFunc(func(ctx context.Context, name string, _ map[string]any) (*pluginmodel.OperationResult, error) {
		if name != "caller.start" {
			return &pluginmodel.OperationResult{Success: true}, nil
		}
		scopeID, ok := pluginmodel.DelegationScopeFromContext(ctx)
		require.True(t, ok, "root caller execution must seed a delegation scope")
		var err error
		reverseResponse, err = service.DelegateOperation(ctx, &pluginv1.DelegateOperationRequest{
			QualifiedOperation: "target.operation",
			DelegationScopeId:  string(scopeID),
		})
		return &pluginmodel.OperationResult{Success: true}, err
	})

	_, err := delegator.Execute(context.Background(), "caller.start", nil)
	require.NoError(t, err)
	require.NotNil(t, reverseResponse)
	assert.Nil(t, reverseResponse.Result)
	assert.Equal(t, string(domainerrors.ErrorCodeExecutionPluginDelegationDenied), reverseResponse.ErrorCode)

	calls := provider.GetExecuteCalls()
	require.Len(t, calls, 1, "a denied reverse call must not execute a target operation")
	assert.Equal(t, "caller.start", calls[0].Name)
	assert.NotEqual(t, "target.operation", calls[0].Name)
}

func TestHostOperationServiceDoesNotPublishDelegationAsEvent(t *testing.T) {
	delegator := &recordingHostOperationDelegator{result: &pluginmodel.OperationResult{
		Success: true,
		Outputs: map[string]any{"output": "done"},
	}}
	var _ ports.EventPublisher = delegator
	service := newHostOperationService("caller", delegator, &recordingDelegationLogger{})

	response, err := service.DelegateOperation(context.Background(), &pluginv1.DelegateOperationRequest{
		QualifiedOperation: "target.operation",
		DelegationScopeId:  "scope",
	})

	require.NoError(t, err)
	require.NotNil(t, response)
	require.NotNil(t, response.Result)
	calls, _, _, publishes := delegator.snapshot()
	assert.Equal(t, 1, calls)
	assert.Zero(t, publishes)
}

func TestHostOperationServiceRedactsSensitiveDelegationErrorsAndLogs(t *testing.T) {
	const (
		inputSentinel         = "private-input-sentinel"
		outputSentinel        = "private-output-sentinel"
		allowRuleSentinel     = "private-allow-rule-sentinel"
		configurationSentinel = "private-configuration-sentinel"
		causeSentinel         = "private-wrapped-cause-sentinel"
	)
	logger := &recordingDelegationLogger{}
	delegator := &recordingHostOperationDelegator{err: domainerrors.NewStructuredError(
		domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
		"delegation target is unavailable",
		map[string]any{
			"input":         inputSentinel,
			"output":        outputSentinel,
			"allow_rule":    allowRuleSentinel,
			"configuration": configurationSentinel,
		},
		errors.New(causeSentinel),
	)}
	service := newHostOperationService("canonical-caller", delegator, logger)

	response, err := service.DelegateOperation(context.Background(), &pluginv1.DelegateOperationRequest{
		QualifiedOperation: "target.operation",
		DelegationScopeId:  "scope",
		Inputs: map[string][]byte{
			"private": []byte(`"` + inputSentinel + `"`),
		},
	})

	require.NoError(t, err)
	require.NotNil(t, response)
	assert.Nil(t, response.Result)
	assert.Equal(t, string(domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable), response.ErrorCode)
	assert.Equal(t, "delegation target is unavailable", response.ErrorMessage)
	assertDelegationTextOmits(
		t,
		response.ErrorCode+response.ErrorMessage+logger.String(),
		inputSentinel,
		outputSentinel,
		allowRuleSentinel,
		configurationSentinel,
		causeSentinel,
	)
}
