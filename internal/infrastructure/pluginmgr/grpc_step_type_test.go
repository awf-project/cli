package pluginmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc" // grpc.CallOption for mock interface
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type callerContextKey struct{}

// TestNewGRPCStepTypeAdapter_HappyPath tests successful construction with valid timeout.
func TestNewGRPCStepTypeAdapter_HappyPath(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	timeout := 3 * time.Second

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", timeout, nil)

	require.NotNil(t, adapter)
	assert.Equal(t, "test-plugin", adapter.pluginName)
	assert.Equal(t, 3*time.Second, adapter.discoveryTimeout)
	assert.Equal(t, mockClient, adapter.client)
}

// TestNewGRPCStepTypeAdapter_DefaultTimeout tests that zero/negative timeout uses default.
func TestNewGRPCStepTypeAdapter_DefaultTimeout(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)

	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{"zero timeout", 0},
		{"negative timeout", -1 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := newGRPCStepTypeAdapter(mockClient, "plugin", tt.timeout, nil)

			require.NotNil(t, adapter)
			assert.Equal(t, defaultStepTypeDiscoveryTimeout, adapter.discoveryTimeout)
		})
	}
}

// TestListAndCache_HappyPath tests successful fetching and caching of step types
// with automatic namespacing: plugin declares "git-clone", host registers "test-plugin.git-clone".
func TestListAndCache_HappyPath(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	stepTypes := []*pluginv1.StepTypeInfo{
		{Name: "git-clone", Description: "Clone a git repository"},
		{Name: "http-request", Description: "Make an HTTP request"},
	}

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: stepTypes,
		}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	err := adapter.listAndCache(context.Background(), make(map[string]bool))

	require.NoError(t, err)
	// Host-side uses qualified names
	assert.True(t, adapter.HasStepType("test-plugin.git-clone"))
	assert.True(t, adapter.HasStepType("test-plugin.http-request"))
	// Raw names are NOT registered on the host side
	assert.False(t, adapter.HasStepType("git-clone"))
	assert.False(t, adapter.HasStepType("unknown-type"))
}

// TestListAndCache_EmptyResponse tests caching with no step types returned.
func TestListAndCache_EmptyResponse(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: []*pluginv1.StepTypeInfo{},
		}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	err := adapter.listAndCache(context.Background(), make(map[string]bool))

	require.NoError(t, err)
	assert.False(t, adapter.HasStepType("any-type"))
}

// TestListAndCache_FirstRegisteredWins tests conflict resolution with duplicate names.
func TestListAndCache_FirstRegisteredWins(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	stepTypes := []*pluginv1.StepTypeInfo{
		{Name: "duplicate-step", Description: "First registration"},
		{Name: "duplicate-step", Description: "Second registration (should be ignored)"},
	}

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: stepTypes,
		}, nil)

	mockLogger.On("Warn", mock.MatchedBy(func(msg string) bool {
		return msg != ""
	}), mock.Anything).Return()

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	err := adapter.listAndCache(context.Background(), make(map[string]bool))

	require.NoError(t, err)
	assert.True(t, adapter.HasStepType("test-plugin.duplicate-step"))
	mockLogger.AssertCalled(t, "Warn", mock.Anything, mock.Anything)
}

// TestListAndCache_ExistingConflict tests conflict with already-registered qualified names.
func TestListAndCache_ExistingConflict(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	stepTypes := []*pluginv1.StepTypeInfo{
		{Name: "pre-existing-type", Description: "From plugin"},
	}

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: stepTypes,
		}, nil)

	mockLogger.On("Warn", mock.MatchedBy(func(msg string) bool {
		return msg != ""
	}), mock.Anything).Return()

	// Conflict on qualified name — another plugin already registered "test-plugin.pre-existing-type"
	existing := map[string]bool{"test-plugin.pre-existing-type": true}

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	err := adapter.listAndCache(context.Background(), existing)

	require.NoError(t, err)
	mockLogger.AssertCalled(t, "Warn", mock.Anything, mock.Anything)
}

// TestListAndCache_ClientError tests handling of gRPC client errors.
func TestListAndCache_ClientError(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(nil, context.DeadlineExceeded)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	err := adapter.listAndCache(context.Background(), make(map[string]bool))

	assert.Error(t, err)
	assert.False(t, adapter.HasStepType("any-type"))
}

func TestListAndCache_UsesBoundedDiscoveryContext(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	discoveryErr := assert.AnError
	var discoveryCtx context.Context

	mockClient.On("ListStepTypes", mock.MatchedBy(func(ctx context.Context) bool {
		discoveryCtx = ctx
		deadline, ok := ctx.Deadline()
		return ok && time.Until(deadline) > 0 && time.Until(deadline) <= time.Second
	}), &pluginv1.ListStepTypesRequest{}).Return(nil, discoveryErr)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Second, nil)
	err := adapter.listAndCache(context.Background(), make(map[string]bool))

	require.ErrorIs(t, err, discoveryErr)
	require.NotNil(t, discoveryCtx)
	assert.ErrorIs(t, discoveryCtx.Err(), context.Canceled)
	assert.False(t, adapter.HasStepType("test-plugin.any-type"))
	mockClient.AssertExpectations(t)
}

// TestHasStepType_CachedLookup tests O(1) cached lookup with qualified names.
func TestHasStepType_CachedLookup(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	stepTypes := []*pluginv1.StepTypeInfo{
		{Name: "cached-type", Description: "Test"},
	}

	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: stepTypes,
		}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)
	_ = adapter.listAndCache(context.Background(), make(map[string]bool))

	assert.True(t, adapter.HasStepType("test-plugin.cached-type"))
	assert.False(t, adapter.HasStepType("cached-type"))
	assert.False(t, adapter.HasStepType("uncached-type"))
}

// TestExecuteStep_HappyPath tests successful step execution with prefix stripping.
// Host sends qualified name "test-plugin.http-request", adapter strips to "http-request" for gRPC.
func TestExecuteStep_HappyPath(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	configData := map[string]any{"timeout": 30}
	inputsData := map[string]any{"url": "https://example.com"}

	configJSON, _ := json.Marshal(configData)
	inputsJSON, _ := json.Marshal(inputsData)

	responseData := map[string]any{"status": "success"}
	responseJSON, _ := json.Marshal(responseData)

	// gRPC receives the raw (stripped) step type name
	mockClient.On("ExecuteStep", mock.Anything, &pluginv1.ExecuteStepRequest{
		StepName: "test-step",
		StepType: "http-request",
		Config:   configJSON,
		Inputs:   inputsJSON,
	}).Return(&pluginv1.ExecuteStepResponse{
		Output:   "Request completed",
		Data:     responseJSON,
		ExitCode: 0,
	}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)

	// Application sends qualified name
	req := ports.StepExecuteRequest{
		StepName: "test-step",
		StepType: "test-plugin.http-request",
		Config:   configData,
		Inputs:   inputsData,
	}

	result, err := adapter.ExecuteStep(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, "Request completed", result.Output)
	assert.Equal(t, int(0), result.ExitCode)
	assert.Equal(t, "success", result.Data["status"])
}

func TestExecuteStep_UsesStreamingResultWithoutUnaryReplay(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	var stdout bytes.Buffer
	stream := &sliceClientStream[pluginv1.ExecuteStepStreamResponse]{
		ctx: context.Background(),
		messages: []*pluginv1.ExecuteStepStreamResponse{
			{Payload: &pluginv1.ExecuteStepStreamResponse_Output{Output: &pluginv1.ExecutionOutputChunk{
				Stream: pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT,
				Data:   []byte("first"),
			}}},
			{Payload: &pluginv1.ExecuteStepStreamResponse_Result{Result: &pluginv1.ExecuteStepResponse{
				Output: "complete", ExitCode: 0,
			}}},
		},
		beforeRecv: func(remaining int) {
			if remaining == 1 {
				assert.Equal(t, "first", stdout.String(), "output must reach the execution writer before the final result")
			}
		},
	}
	mockClient.streamClient = stream
	mockClient.On("ExecuteStep", mock.Anything, mock.Anything).Return(
		&pluginv1.ExecuteStepResponse{Output: "unary replay"}, nil,
	).Maybe()

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Second, nil)
	ctx := ports.WithExecutionOutputWriters(context.Background(), ports.ExecutionOutputWriters{Stdout: &stdout})
	result, err := adapter.ExecuteStep(ctx, ports.StepExecuteRequest{
		StepName: "step", StepType: "test-plugin.stream-step",
	})

	require.NoError(t, err)
	assert.Equal(t, "complete", result.Output)
	mockClient.AssertNotCalled(t, "ExecuteStep", mock.Anything, mock.Anything)
}

func TestExecuteStep_DoesNotReplayOnStreamStartError(t *testing.T) {
	client := new(MockStepTypeServiceClient)
	client.streamErr = status.Error(codes.Unimplemented, "could not start stream")
	adapter := newGRPCStepTypeAdapter(client, "test-plugin", time.Second, nil)

	_, err := adapter.ExecuteStep(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), ports.StepExecuteRequest{
		StepName: "step", StepType: "test-plugin.stream-step",
	})

	require.Error(t, err)
	client.AssertNumberOfCalls(t, "ExecuteStep", 0)
}

func TestExecuteStep_FallsBackOnlyWhenFirstStreamMessageIsUnimplemented(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	stream := &sliceClientStream[pluginv1.ExecuteStepStreamResponse]{
		ctx:     context.Background(),
		recvErr: status.Error(codes.Unimplemented, "legacy plugin"),
	}
	mockClient.streamClient = stream
	mockClient.On("ExecuteStep", mock.Anything, mock.Anything).Return(
		&pluginv1.ExecuteStepResponse{Output: "legacy"}, nil,
	).Once()

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Second, nil)
	result, err := adapter.ExecuteStep(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), ports.StepExecuteRequest{
		StepName: "step", StepType: "test-plugin.stream-step",
	})

	require.NoError(t, err)
	assert.Equal(t, "legacy", result.Output)
	assert.Equal(t, 1, mockClient.streamCalls)
	mockClient.AssertNumberOfCalls(t, "ExecuteStep", 1)
	mockClient.AssertExpectations(t)
}

func TestExecuteStep_DoesNotFallbackAfterOutputThenUnimplemented(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockClient.streamClient = &sliceClientStream[pluginv1.ExecuteStepStreamResponse]{
		ctx: context.Background(),
		messages: []*pluginv1.ExecuteStepStreamResponse{{
			Payload: &pluginv1.ExecuteStepStreamResponse_Output{Output: &pluginv1.ExecutionOutputChunk{
				Stream: pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDERR,
				Data:   []byte("started"),
			}},
		}},
		recvErr: status.Error(codes.Unimplemented, "stream failed after dispatch"),
	}
	mockClient.On("ExecuteStep", mock.Anything, mock.Anything).Return(
		&pluginv1.ExecuteStepResponse{Output: "must not replay"}, nil,
	).Maybe()

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Second, nil)
	result, err := adapter.ExecuteStep(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), ports.StepExecuteRequest{
		StepName: "step", StepType: "test-plugin.stream-step",
	})

	require.Error(t, err)
	assert.Equal(t, ports.StepExecuteResult{}, result)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	assert.Equal(t, 1, mockClient.streamCalls)
	mockClient.AssertNotCalled(t, "ExecuteStep", mock.Anything, mock.Anything)
}

func TestExecuteStep_UsesCallerContext(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	callerCtx := context.WithValue(context.Background(), callerContextKey{}, "caller")

	mockClient.On("ExecuteStep", mock.MatchedBy(func(ctx context.Context) bool {
		_, hasDeadline := ctx.Deadline()
		return ctx == callerCtx && !hasDeadline
	}), mock.Anything).Return(&pluginv1.ExecuteStepResponse{Output: "completed"}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Nanosecond, nil)
	result, err := adapter.ExecuteStep(callerCtx, ports.StepExecuteRequest{
		StepName: "test-step",
		StepType: "test-plugin.http-request",
		Config:   map[string]any{},
		Inputs:   map[string]any{},
	})

	require.NoError(t, err)
	assert.Equal(t, "completed", result.Output)
	mockClient.AssertExpectations(t)
	assert.Zero(t, mockClient.streamCalls)
}

func TestExecuteStep_PreservesDeadlineAndCancellation(t *testing.T) {
	tests := []struct {
		name       string
		newContext func(t *testing.T) context.Context
		rpcErr     error
		wantErr    error
	}{
		{
			name: "caller cancellation",
			newContext: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			rpcErr:  status.Error(codes.Canceled, "context canceled"),
			wantErr: context.Canceled,
		},
		{
			name: "caller deadline",
			newContext: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				t.Cleanup(cancel)
				return ctx
			},
			rpcErr:  status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := new(MockStepTypeServiceClient)
			callerCtx := tt.newContext(t)
			mockClient.On("ExecuteStep", mock.MatchedBy(func(ctx context.Context) bool {
				return ctx == callerCtx
			}), mock.Anything).Return(nil, tt.rpcErr)

			adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", time.Second, nil)
			result, err := adapter.ExecuteStep(callerCtx, ports.StepExecuteRequest{
				StepName: "test-step",
				StepType: "test-plugin.http-request",
				Config:   map[string]any{},
				Inputs:   map[string]any{},
			})

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, ports.StepExecuteResult{}, result)
			mockClient.AssertExpectations(t)
		})
	}
}

// TestExecuteStep_ClientError tests handling of step execution errors.
func TestExecuteStep_ClientError(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	mockClient.On("ExecuteStep", mock.Anything, mock.Anything).
		Return(nil, context.Canceled)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)

	req := ports.StepExecuteRequest{
		StepName: "test-step",
		StepType: "http-request",
		Config:   make(map[string]any),
		Inputs:   make(map[string]any),
	}

	result, err := adapter.ExecuteStep(context.Background(), req)

	assert.Error(t, err)
	assert.Equal(t, ports.StepExecuteResult{}, result)
}

// TestExecuteStep_NonZeroExitCode tests execution with non-zero exit code.
func TestExecuteStep_NonZeroExitCode(t *testing.T) {
	mockClient := new(MockStepTypeServiceClient)
	mockLogger := new(MockLogger)

	mockClient.On("ExecuteStep", mock.Anything, mock.Anything).
		Return(&pluginv1.ExecuteStepResponse{
			Output:   "Command failed",
			Data:     []byte("{}"),
			ExitCode: 1,
		}, nil)

	adapter := newGRPCStepTypeAdapter(mockClient, "test-plugin", 5*time.Second, mockLogger)

	req := ports.StepExecuteRequest{
		StepName: "test-step",
		StepType: "shell-command",
		Config:   make(map[string]any),
		Inputs:   make(map[string]any),
	}

	result, err := adapter.ExecuteStep(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, 1, result.ExitCode)
	assert.Equal(t, "Command failed", result.Output)
}

// MockStepTypeServiceClient is a testify mock for StepTypeServiceClient.
type MockStepTypeServiceClient struct {
	mock.Mock
	streamClient grpc.ServerStreamingClient[pluginv1.ExecuteStepStreamResponse]
	streamErr    error
	streamCalls  int
}

type sliceClientStream[T any] struct {
	ctx        context.Context
	messages   []*T
	recvErr    error
	beforeRecv func(remaining int)
}

func (s *sliceClientStream[T]) Header() (metadata.MD, error) { return nil, nil }
func (s *sliceClientStream[T]) Trailer() metadata.MD         { return nil }
func (s *sliceClientStream[T]) CloseSend() error             { return nil }
func (s *sliceClientStream[T]) Context() context.Context     { return s.ctx }
func (s *sliceClientStream[T]) SendMsg(any) error            { return nil }
func (s *sliceClientStream[T]) RecvMsg(any) error            { return io.EOF }
func (s *sliceClientStream[T]) Recv() (*T, error) {
	if s.beforeRecv != nil {
		s.beforeRecv(len(s.messages))
	}
	if len(s.messages) == 0 {
		if s.recvErr != nil {
			err := s.recvErr
			s.recvErr = nil
			return nil, err
		}
		return nil, io.EOF
	}
	message := s.messages[0]
	s.messages = s.messages[1:]
	return message, nil
}

func (m *MockStepTypeServiceClient) ListStepTypes(ctx context.Context, in *pluginv1.ListStepTypesRequest, opts ...grpc.CallOption) (*pluginv1.ListStepTypesResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ListStepTypesResponse), args.Error(1)
}

func (m *MockStepTypeServiceClient) ExecuteStep(ctx context.Context, in *pluginv1.ExecuteStepRequest, opts ...grpc.CallOption) (*pluginv1.ExecuteStepResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ExecuteStepResponse), args.Error(1)
}

func (m *MockStepTypeServiceClient) ExecuteStepStream(ctx context.Context, in *pluginv1.ExecuteStepRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStepStreamResponse], error) {
	m.streamCalls++
	if m.streamClient == nil && m.streamErr == nil {
		return &sliceClientStream[pluginv1.ExecuteStepStreamResponse]{
			ctx:     ctx,
			recvErr: status.Error(codes.Unimplemented, "legacy plugin"),
		}, nil
	}
	return m.streamClient, m.streamErr
}

// MockLogger is a testify mock for ports.Logger.
type MockLogger struct {
	mock.Mock
}

func (m *MockLogger) Debug(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *MockLogger) Info(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *MockLogger) Warn(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *MockLogger) Error(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *MockLogger) WithContext(ctx map[string]any) ports.Logger {
	args := m.Called(ctx)
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).(ports.Logger)
}
