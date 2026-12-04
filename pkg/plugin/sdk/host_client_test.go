package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

// mockHostEventServiceClient implements pluginv1.HostEventServiceClient for testing.
type mockHostEventServiceClient struct {
	emitFunc func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error)
}

type mockHostOperationServiceClient struct {
	delegateFunc func(
		ctx context.Context,
		in *pluginv1.DelegateOperationRequest,
		opts ...grpc.CallOption,
	) (*pluginv1.DelegateOperationResponse, error)
}

func (m *mockHostOperationServiceClient) DelegateOperation(
	ctx context.Context,
	in *pluginv1.DelegateOperationRequest,
	opts ...grpc.CallOption,
) (*pluginv1.DelegateOperationResponse, error) {
	return m.delegateFunc(ctx, in, opts...)
}

func delegationTestContext(scope string) context.Context {
	return withDelegationScope(context.Background(), scope)
}

func (m *mockHostEventServiceClient) Emit(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
	if m.emitFunc != nil {
		return m.emitFunc(ctx, in, opts...)
	}
	return &pluginv1.EmitResponse{Success: true}, nil
}

func TestEventEmitterInterfaceExists(t *testing.T) {
	// Verify that EventEmitter interface is defined with correct method signature.
	var _ EventEmitter = (*HostClient)(nil)
}

func TestNewHostClient_ReturnsNilWhenBrokerIsNil(t *testing.T) {
	client := NewHostClient(nil, "test-plugin")
	assert.Nil(t, client)
}

func TestNewHostClient_UsesHostEventServiceID(t *testing.T) {
	// This test verifies that NewHostClient calls broker.Dial with HostEventServiceID = 1.
	// The actual connection is tested via integration tests.
	// For unit testing, we verify the constant is correct.
	assert.Equal(t, uint32(1), HostEventServiceID)
}

func TestHostClient_EmitSuccess(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			assert.Equal(t, "user.signup", in.EventType)
			assert.Equal(t, "test-plugin", in.SourcePlugin)
			assert.Equal(t, []byte("user_id=123"), in.Payload)
			assert.Equal(t, map[string]string{"version": "1"}, in.Metadata)
			assert.Greater(t, in.TimestampUnixNanos, int64(0))
			return &pluginv1.EmitResponse{Success: true}, nil
		},
	}

	// Create HostClient with mock client via direct struct assignment.
	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	ctx := context.Background()
	err := hostClient.Emit(ctx, "user.signup", []byte("user_id=123"), map[string]string{"version": "1"})
	assert.NoError(t, err)
}

func TestHostClient_EmitFailureWithErrorMessage(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			return &pluginv1.EmitResponse{
				Success:      false,
				ErrorMessage: "host internal error",
			}, nil
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	ctx := context.Background()
	err := hostClient.Emit(ctx, "test.event", []byte("data"), map[string]string{})
	require.Error(t, err, "Emit should return error when response.Success is false")
	assert.Contains(t, err.Error(), "host internal error")
}

func TestHostClient_EmitTransportError(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			return nil, errors.New("network error")
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	ctx := context.Background()
	err := hostClient.Emit(ctx, "test.event", []byte("data"), map[string]string{})
	require.Error(t, err, "Emit should return error on RPC failure")
	assert.Contains(t, err.Error(), "emit RPC failed")
}

func TestHostClient_EmitWithContextCancellation(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(1 * time.Second):
				return &pluginv1.EmitResponse{Success: true}, nil
			}
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := hostClient.Emit(ctx, "test.event", []byte("data"), map[string]string{})
	assert.Error(t, err)
}

func TestHostClient_EmitIncludesSourcePlugin(t *testing.T) {
	pluginName := "my-custom-plugin"
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			assert.Equal(t, pluginName, in.SourcePlugin)
			return &pluginv1.EmitResponse{Success: true}, nil
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: pluginName,
	}

	err := hostClient.Emit(context.Background(), "event", []byte{}, map[string]string{})
	assert.NoError(t, err)
}

func TestHostClient_EmitWithEmptyPayload(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			assert.Equal(t, []byte{}, in.Payload)
			return &pluginv1.EmitResponse{Success: true}, nil
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	err := hostClient.Emit(context.Background(), "test.event", []byte{}, map[string]string{})
	assert.NoError(t, err)
}

func TestHostClient_EmitWithEmptyMetadata(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			assert.Empty(t, in.Metadata)
			return &pluginv1.EmitResponse{Success: true}, nil
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	err := hostClient.Emit(context.Background(), "test.event", []byte("data"), map[string]string{})
	assert.NoError(t, err)
}

func TestHostClient_EmitIncludesTimestamp(t *testing.T) {
	mockClient := &mockHostEventServiceClient{
		emitFunc: func(ctx context.Context, in *pluginv1.EmitRequest, opts ...grpc.CallOption) (*pluginv1.EmitResponse, error) {
			// Verify timestamp is recent (within 1 second).
			ts := in.TimestampUnixNanos / 1e9
			now := time.Now().Unix()
			assert.True(t, ts >= now-1 && ts <= now+1, "timestamp should be recent")
			return &pluginv1.EmitResponse{Success: true}, nil
		},
	}

	hostClient := &HostClient{
		client:     mockClient,
		pluginName: "test-plugin",
	}

	err := hostClient.Emit(context.Background(), "test.event", []byte("data"), map[string]string{})
	assert.NoError(t, err)
}

func TestBrokerAwarePluginInterfaceExists(t *testing.T) {
	// Verify that BrokerAwarePlugin interface is defined with SetHostClient method.
	var _ BrokerAwarePlugin
}

func TestHostEventServiceIDConstant(t *testing.T) {
	assert.Equal(t, uint32(1), HostEventServiceID)
}

func TestHostClient_NilClientHandling(t *testing.T) {
	// Ensure that HostClient handles nil client gracefully or panics appropriately.
	// This tests the case where NewHostClient returns a HostClient with a nil client field.
	hostClient := &HostClient{
		client:     nil,
		pluginName: "test-plugin",
	}

	// The current implementation returns nil from Emit, but a real implementation
	// should handle this case. This test validates that at least it doesn't panic unexpectedly.
	ctx := context.Background()
	_ = hostClient.Emit(ctx, "test.event", []byte("data"), map[string]string{})
}

func TestHostClientDelegateOperationPreservesStructuredInputAndResult(t *testing.T) {
	inputs := map[string]any{
		"profile": map[string]any{
			"name":  "Ada",
			"roles": []any{"operator", map[string]any{"name": "reviewer"}},
		},
		"attempts": 3,
	}
	client := &mockHostOperationServiceClient{
		delegateFunc: func(
			ctx context.Context,
			request *pluginv1.DelegateOperationRequest,
			_ ...grpc.CallOption,
		) (*pluginv1.DelegateOperationResponse, error) {
			_, hasDeadline := ctx.Deadline()
			assert.False(t, hasDeadline, "DelegateOperation must preserve a caller context without an SDK-owned deadline")
			assert.Equal(t, "reports.generate", request.GetQualifiedOperation())
			assert.Equal(t, "opaque-scope", request.GetDelegationScopeId())

			var profile map[string]any
			require.NoError(t, json.Unmarshal(request.GetInputs()["profile"], &profile))
			assert.Equal(t, map[string]any{
				"name":  "Ada",
				"roles": []any{"operator", map[string]any{"name": "reviewer"}},
			}, profile)

			var attempts int
			require.NoError(t, json.Unmarshal(request.GetInputs()["attempts"], &attempts))
			assert.Equal(t, 3, attempts)

			return &pluginv1.DelegateOperationResponse{
				Result: &pluginv1.ExecuteResponse{
					Success: true,
					Output:  "generated",
					Data: map[string][]byte{
						"summary": []byte(`{"sections":[{"title":"overview"}],"published":true}`),
						"scores":  []byte(`[1,2.5,3]`),
					},
				},
			}, nil
		},
	}
	host := &HostClient{operationClient: client, pluginName: "source-plugin"}

	result, err := host.DelegateOperation(
		delegationTestContext("opaque-scope"),
		"reports.generate",
		inputs,
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, "generated", result.Output)
	assert.Equal(t, map[string]any{
		"summary": map[string]any{
			"sections":  []any{map[string]any{"title": "overview"}},
			"published": true,
		},
		"scores": []any{float64(1), 2.5, float64(3)},
	}, result.Data)
}

func TestHostClientDelegateOperationPreservesBusinessFailure(t *testing.T) {
	host := &HostClient{operationClient: &mockHostOperationServiceClient{
		delegateFunc: func(
			_ context.Context,
			_ *pluginv1.DelegateOperationRequest,
			_ ...grpc.CallOption,
		) (*pluginv1.DelegateOperationResponse, error) {
			return &pluginv1.DelegateOperationResponse{
				Result: &pluginv1.ExecuteResponse{
					Success: false,
					Output:  "partial output",
					Data:    map[string][]byte{"field": []byte(`{"nested":true}`)},
					Error:   "target rejected the input",
				},
			}, nil
		},
	}}

	result, err := host.DelegateOperation(
		delegationTestContext("opaque-scope"),
		"target.validate",
		map[string]any{"value": "input"},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success)
	assert.Equal(t, "partial output", result.Output)
	assert.Equal(t, "target rejected the input", result.Error)
	assert.Equal(t, map[string]any{"field": map[string]any{"nested": true}}, result.Data)
}

func TestHostClientDelegateOperationMapsSafeTypedHostErrors(t *testing.T) {
	const (
		safeMessage              = "delegation rejected"
		malformedResponseMessage = "invalid delegation response"
		encodedInputSecret       = "input-secret-value"
		resultDataSecret         = "result-secret-value"
		allowRuleSecret          = "allowed.target.operation"
		privatePluginConfig      = "private-plugin-configuration-value"
		rawTransportSecret       = "transport-endpoint-secret"
	)

	knownCodes := []DelegationErrorCode{
		DelegationErrorCodeInvalidRequest,
		DelegationErrorCodeScopeInvalid,
		DelegationErrorCodeTargetMissing,
		DelegationErrorCodeDisabled,
		DelegationErrorCodeOperationUnknown,
		DelegationErrorCodeDenied,
		DelegationErrorCodeCycle,
		DelegationErrorCodeCanceled,
		DelegationErrorCodeDeadlineExceeded,
		DelegationErrorCodeTargetUnavailable,
	}
	for _, code := range knownCodes {
		t.Run(string(code), func(t *testing.T) {
			host := &HostClient{operationClient: &mockHostOperationServiceClient{
				delegateFunc: func(
					_ context.Context,
					_ *pluginv1.DelegateOperationRequest,
					_ ...grpc.CallOption,
				) (*pluginv1.DelegateOperationResponse, error) {
					return &pluginv1.DelegateOperationResponse{
						ErrorCode:    string(code),
						ErrorMessage: safeMessage,
					}, nil
				},
			}}

			result, err := host.DelegateOperation(
				delegationTestContext("opaque-scope"),
				"target.operation",
				map[string]any{"secret": encodedInputSecret},
			)

			assert.Nil(t, result)
			var delegationErr *DelegationError
			require.ErrorAs(t, err, &delegationErr)
			assert.Equal(t, code, delegationErr.Code)
			assert.Equal(t, safeMessage, delegationErr.Message)
			assert.Equal(t, string(code)+": "+safeMessage, delegationErr.Error())
			assertSafeDelegationError(t, err, encodedInputSecret, resultDataSecret,
				allowRuleSecret, privatePluginConfig, rawTransportSecret)
		})
	}

	t.Run("unknown wire code", func(t *testing.T) {
		host := &HostClient{operationClient: &mockHostOperationServiceClient{
			delegateFunc: func(
				_ context.Context,
				_ *pluginv1.DelegateOperationRequest,
				_ ...grpc.CallOption,
			) (*pluginv1.DelegateOperationResponse, error) {
				return &pluginv1.DelegateOperationResponse{
					ErrorCode:    "EXECUTION.PLUGIN.FUTURE_INTERNAL_CODE",
					ErrorMessage: safeMessage,
				}, nil
			},
		}}

		result, err := host.DelegateOperation(
			delegationTestContext("opaque-scope"),
			"target.operation",
			nil,
		)

		assert.Nil(t, result)
		delegationErr := requireDelegationError(t, err, DelegationErrorCodeTargetUnavailable)
		assert.Equal(t, safeMessage, delegationErr.Message)
		assert.NotContains(t, delegationErr.Error(), "FUTURE_INTERNAL_CODE")
	})

	malformedResponses := []struct {
		name     string
		response *pluginv1.DelegateOperationResponse
	}{
		{name: "nil response"},
		{name: "neither result nor host code", response: &pluginv1.DelegateOperationResponse{}},
		{
			name: "message without host code",
			response: &pluginv1.DelegateOperationResponse{
				ErrorMessage: rawTransportSecret,
			},
		},
		{
			name: "result with host code",
			response: &pluginv1.DelegateOperationResponse{
				Result: &pluginv1.ExecuteResponse{
					Success: true,
					Data:    map[string][]byte{"secret": []byte(`"` + resultDataSecret + `"`)},
				},
				ErrorCode:    string(DelegationErrorCodeDenied),
				ErrorMessage: allowRuleSecret,
			},
		},
		{
			name: "result with host message",
			response: &pluginv1.DelegateOperationResponse{
				Result:       &pluginv1.ExecuteResponse{Success: true},
				ErrorMessage: privatePluginConfig,
			},
		},
		{
			name: "message with cancellation sentinel",
			response: &pluginv1.DelegateOperationResponse{
				ErrorMessage: context.Canceled.Error(),
			},
		},
		{
			name: "message with deadline sentinel",
			response: &pluginv1.DelegateOperationResponse{
				ErrorMessage: context.DeadlineExceeded.Error(),
			},
		},
	}
	for _, tt := range malformedResponses {
		t.Run(tt.name, func(t *testing.T) {
			host := &HostClient{operationClient: &mockHostOperationServiceClient{
				delegateFunc: func(
					_ context.Context,
					_ *pluginv1.DelegateOperationRequest,
					_ ...grpc.CallOption,
				) (*pluginv1.DelegateOperationResponse, error) {
					return tt.response, nil
				},
			}}

			result, err := host.DelegateOperation(
				delegationTestContext("opaque-scope"),
				"target.operation",
				map[string]any{"secret": encodedInputSecret},
			)

			assert.Nil(t, result)
			delegationErr := requireDelegationError(t, err, DelegationErrorCodeTargetUnavailable)
			assert.Equal(t, malformedResponseMessage, delegationErr.Message)
			assert.NotErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
			assertSafeDelegationError(t, err, encodedInputSecret, resultDataSecret,
				allowRuleSecret, privatePluginConfig, rawTransportSecret)
		})
	}

	t.Run("empty business result is present", func(t *testing.T) {
		host := &HostClient{operationClient: &mockHostOperationServiceClient{
			delegateFunc: func(
				_ context.Context,
				_ *pluginv1.DelegateOperationRequest,
				_ ...grpc.CallOption,
			) (*pluginv1.DelegateOperationResponse, error) {
				return &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{}}, nil
			},
		}}

		result, err := host.DelegateOperation(
			delegationTestContext("opaque-scope"),
			"target.operation",
			nil,
		)

		require.NoError(t, err)
		assert.Equal(t, &OperationResult{}, result)
	})

	t.Run("transport failure retains cause without exposing details", func(t *testing.T) {
		transportErr := errors.New(rawTransportSecret)
		host := &HostClient{operationClient: &mockHostOperationServiceClient{
			delegateFunc: func(
				_ context.Context,
				_ *pluginv1.DelegateOperationRequest,
				_ ...grpc.CallOption,
			) (*pluginv1.DelegateOperationResponse, error) {
				return nil, transportErr
			},
		}}

		result, err := host.DelegateOperation(
			delegationTestContext("opaque-scope"),
			"target.operation",
			nil,
		)

		assert.Nil(t, result)
		requireDelegationError(t, err, DelegationErrorCodeTargetUnavailable)
		assert.ErrorIs(t, err, transportErr)
		assertSafeDelegationError(t, err, rawTransportSecret)
	})
}

func TestHostClientDelegateOperationPreservesCancellationAndDeadline(t *testing.T) {
	tests := []struct {
		name     string
		rpcError error
		code     DelegationErrorCode
		sentinel error
	}{
		{
			name:     "cancellation",
			rpcError: status.Error(codes.Canceled, "private cancellation details"),
			code:     DelegationErrorCodeCanceled,
			sentinel: context.Canceled,
		},
		{
			name:     "deadline",
			rpcError: status.Error(codes.DeadlineExceeded, "private deadline details"),
			code:     DelegationErrorCodeDeadlineExceeded,
			sentinel: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &HostClient{operationClient: &mockHostOperationServiceClient{
				delegateFunc: func(
					_ context.Context,
					_ *pluginv1.DelegateOperationRequest,
					_ ...grpc.CallOption,
				) (*pluginv1.DelegateOperationResponse, error) {
					return nil, tt.rpcError
				},
			}}

			result, err := host.DelegateOperation(
				delegationTestContext("opaque-scope"),
				"target.operation",
				nil,
			)

			assert.Nil(t, result)
			requireDelegationError(t, err, tt.code)
			assert.ErrorIs(t, err, tt.sentinel)
			assertSafeDelegationError(t, err, status.Convert(tt.rpcError).Message())
		})
	}
}

func TestHostClientDelegateOperationRejectsMissingScope(t *testing.T) {
	var rpcCalls atomic.Int32
	host := &HostClient{operationClient: &mockHostOperationServiceClient{
		delegateFunc: func(
			_ context.Context,
			_ *pluginv1.DelegateOperationRequest,
			_ ...grpc.CallOption,
		) (*pluginv1.DelegateOperationResponse, error) {
			rpcCalls.Add(1)
			return &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{Success: true}}, nil
		},
	}}

	tests := []struct {
		name string
		ctx  context.Context
	}{
		{name: "scope absent", ctx: context.Background()},
		{name: "scope empty", ctx: delegationTestContext("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := host.DelegateOperation(tt.ctx, "target.operation", nil)

			assert.Nil(t, result)
			requireDelegationError(t, err, DelegationErrorCodeScopeInvalid)
		})
	}
	assert.Zero(t, rpcCalls.Load())
}

func requireDelegationError(t *testing.T, err error, code DelegationErrorCode) *DelegationError {
	t.Helper()
	var delegationErr *DelegationError
	require.ErrorAs(t, err, &delegationErr)
	assert.Equal(t, code, delegationErr.Code)
	return delegationErr
}

func assertSafeDelegationError(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	require.Error(t, err)
	for _, value := range forbidden {
		if strings.TrimSpace(value) != "" {
			assert.NotContains(t, err.Error(), value)
		}
	}
}
