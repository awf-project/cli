package application

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockSpan implements ports.Span for testing
type MockSpan struct {
	mock.Mock
	ended bool
}

func (m *MockSpan) End() {
	m.Called()
	m.ended = true
}

func (m *MockSpan) SetAttribute(key string, value any) {
	m.Called(key, value)
}

func (m *MockSpan) RecordError(err error) {
	m.Called(err)
}

func (m *MockSpan) AddEvent(name string) {
	m.Called(name)
}

// MockTracer implements ports.Tracer for testing
type MockTracer struct {
	mock.Mock
	spans []*MockSpan
}

func (m *MockTracer) Start(ctx context.Context, spanName string) (context.Context, ports.Span) {
	m.Called(ctx, spanName)
	span := &MockSpan{}
	span.On("End").Return()
	span.On("SetAttribute", mock.Anything, mock.Anything).Maybe().Return()
	span.On("RecordError", mock.Anything).Maybe().Return()
	span.On("AddEvent", mock.Anything).Maybe().Return()
	m.spans = append(m.spans, span)
	return ctx, span
}

// MockCommandExecutor implements ports.CommandExecutor for testing
type MockCommandExecutor struct {
	mock.Mock
}

func (m *MockCommandExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	args := m.Called(ctx, cmd)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ports.CommandResult), args.Error(1)
}

// TestExecuteStepCommand_EmitsShellExecuteSpan verifies shell.execute span is started and ended
func TestExecuteStepCommand_EmitsShellExecuteSpan(t *testing.T) {
	mockTracer := new(MockTracer)
	mockExecutor := new(MockCommandExecutor)

	// Setup mock expectations
	expectedCtx := context.Background()
	mockTracer.On("Start", expectedCtx, "shell.execute").Return(expectedCtx, &MockSpan{})

	result := &ports.CommandResult{
		Stdout:   "command output",
		ExitCode: 0,
	}
	mockExecutor.On("Execute", expectedCtx, mock.MatchedBy(func(cmd *ports.Command) bool {
		return cmd.Program == "echo"
	})).Return(result, nil)

	// Create ExecutionService with mocked dependencies
	svc := &ExecutionService{
		executor: mockExecutor,
		tracer:   mockTracer,
	}

	step := &workflow.Step{
		Name: "test-step",
		Type: workflow.StepTypeCommand,
	}

	cmd := &ports.Command{
		Program: "echo",
	}

	// Execute
	ctx := context.Background()
	cmdResult, attempts, err := svc.executeStepCommand(ctx, step, cmd)

	// Verify span was started
	assert.NoError(t, err)
	assert.NotNil(t, cmdResult)
	assert.Equal(t, 1, attempts)
	mockTracer.AssertCalled(t, "Start", ctx, "shell.execute")
}

// TestExecuteStepCommand_EmitsSpanWithNilTracer verifies executeStepCommand handles nil tracer gracefully
func TestExecuteStepCommand_WithNilTracer(t *testing.T) {
	svc := &ExecutionService{
		executor: nil,
		tracer:   nil,
	}

	step := &workflow.Step{
		Name: "test-step",
	}

	cmd := &ports.Command{
		Program: "echo",
	}

	// Should not panic with nil tracer
	ctx := context.Background()
	cmdResult, attempts, err := svc.executeStepCommand(ctx, step, cmd)

	// With nil executor (current stub behavior), returns nil
	assert.NoError(t, err)
	assert.Nil(t, cmdResult)
	assert.Equal(t, 0, attempts)
}

// MockOperationProvider implements ports.OperationProvider for testing
type MockOperationProvider struct {
	mock.Mock
}

func (m *MockOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	args := m.Called(name)
	if args.Get(0) == nil {
		return nil, args.Bool(1)
	}
	return args.Get(0).(*pluginmodel.OperationSchema), args.Bool(1)
}

func (m *MockOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	args := m.Called()
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).([]*pluginmodel.OperationSchema)
}

func (m *MockOperationProvider) Execute(ctx context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	args := m.Called(ctx, name, inputs)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginmodel.OperationResult), args.Error(1)
}

// TestExecutePluginOperation_EmitsPluginRpcSpan verifies plugin.rpc span is emitted
func TestExecutePluginOperation_EmitsPluginRpcSpan(t *testing.T) {
	mockTracer := new(MockTracer)
	mockTracer.On("Start", mock.Anything, "plugin.rpc").Return()
	mockOpProvider := new(MockOperationProvider)

	mockOpProvider.On("GetOperation", "test.operation").Return(nil, false)

	// Setup execution service with mocked dependencies
	svc := &ExecutionService{
		tracer:            mockTracer,
		operationProvider: mockOpProvider,
		stdoutWriter:      io.Discard,
		stderrWriter:      io.Discard,
	}

	step := &workflow.Step{
		Name:      "test-operation",
		Operation: "test.operation",
	}

	execCtx := &workflow.ExecutionContext{
		WorkflowID: "test-workflow",
	}

	// Execute — operation not found triggers early return after span start
	ctx := context.Background()
	_, err := svc.executePluginOperation(ctx, step, execCtx)

	// Verify span was started with correct name
	mockTracer.AssertCalled(t, "Start", ctx, "plugin.rpc")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestIsSecretInputKey_IdentifiesSecretPrefixes verifies isSecretInputKey detection
func TestIsSecretInputKey_IdentifiesSecretPrefixes(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		wantOK bool
	}{
		{"SECRET_ prefix", "SECRET_API_KEY", true},
		{"secret_ lowercase", "secret_key", true},
		{"Secret_ mixed case", "Secret_Key", true},
		{"API_KEY prefix", "API_KEY", true},
		{"api_key lowercase", "api_key", true},
		{"PASSWORD prefix", "PASSWORD", true},
		{"password lowercase", "password", true},
		{"TOKEN prefix", "TOKEN", true},
		{"token lowercase", "token", true},
		{"TOKEN_AUTH", "TOKEN_AUTH", true},
		{"TOKEN_REFRESH", "TOKEN_REFRESH", true},
		{"AUTH_TOKEN", "AUTH_TOKEN", false},
		{"REFRESH_TOKEN", "REFRESH_TOKEN", false},
		{"DB_PASSWORD", "DB_PASSWORD", false},
		{"not a secret", "NORMAL_VAR", false},
		{"similar but not secret", "SECRECY", false},
		{"USER_SECRET", "USER_SECRET", false},
		{"empty string", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isSecretInputKey(tt.key)
			assert.Equal(t, tt.wantOK, result)
		})
	}
}

func TestExecutionServicePersistsSimpleAgentCost(t *testing.T) {
	reportedCost := 0.0042
	wf := agentCostWorkflow(nil)
	provider := testmocks.NewMockAgentProvider("claude")
	provider.SetExecuteFunc(func(context.Context, string, map[string]any, io.Writer, io.Writer) (*workflow.AgentResult, error) {
		return &workflow.AgentResult{Provider: "claude", Output: "answer", Tokens: 12, CostUSD: &reportedCost}, nil
	})
	svc := newCostMappingExecutionService(t, provider)

	execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "simple-agent-cost-run")

	require.NoError(t, err)
	state, ok := execCtx.GetStepState("ask")
	require.True(t, ok)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	require.NotNil(t, state.CostUSD)
	assert.Same(t, &reportedCost, state.CostUSD)
	assert.InDelta(t, reportedCost, *state.CostUSD, 1e-9)
}

func TestExecutionServicePersistsTheModelOfAnAgentStep(t *testing.T) {
	tests := []struct {
		name         string
		conversation *workflow.ConversationConfig
		interactive  bool
	}{
		{name: "ordinary"},
		{name: "resumable", conversation: &workflow.ConversationConfig{}},
		{name: "interactive", conversation: &workflow.ConversationConfig{}, interactive: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := testmocks.NewMockAgentProvider("claude")
			provider.SetExecuteFunc(func(context.Context, string, map[string]any, io.Writer, io.Writer) (*workflow.AgentResult, error) {
				return &workflow.AgentResult{Provider: "claude", Model: "claude-sonnet-4-5", Output: "answer", Tokens: 12}, nil
			})
			provider.SetConversationFunc(func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
				return &workflow.ConversationResult{Provider: "claude", Model: "claude-sonnet-4-5", State: state, Output: "answer", TokensTotal: 12}, nil
			})
			wf := agentCostWorkflow(tt.conversation)
			if tt.interactive {
				wf.Steps["ask"].Agent.Mode = "conversation"
			}
			svc := newCostMappingExecutionService(t, provider)
			if tt.interactive {
				registry := testmocks.NewMockAgentRegistry()
				require.NoError(t, registry.Register(provider))
				manager := NewConversationManager(newMockLogger(), newMockResolver(), registry)
				manager.SetUserInputReader(testmocks.NewMockUserInputReader(""))
				svc.SetConversationManager(manager)
			}

			execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "agent-model-run")

			require.NoError(t, err)
			state, ok := execCtx.GetStepState("ask")
			require.True(t, ok)
			assert.Equal(t, "claude-sonnet-4-5", state.Model)
		})
	}
}

func TestExecutionServicePreservesReportedZeroCost(t *testing.T) {
	providerErr := errors.New("provider failed after reporting usage")
	tests := []struct {
		name         string
		conversation *workflow.ConversationConfig
		interactive  bool
		failure      bool
	}{
		{name: "ordinary success"},
		{name: "ordinary partial failure", failure: true},
		{name: "resumable success", conversation: &workflow.ConversationConfig{}},
		{name: "resumable partial failure", conversation: &workflow.ConversationConfig{}, failure: true},
		{name: "interactive success", conversation: &workflow.ConversationConfig{}, interactive: true},
		{name: "interactive partial failure", conversation: &workflow.ConversationConfig{}, interactive: true, failure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zero := 0.0
			provider := testmocks.NewMockAgentProvider("claude")
			resultErr := error(nil)
			if tt.failure {
				resultErr = providerErr
			}
			provider.SetExecuteFunc(func(context.Context, string, map[string]any, io.Writer, io.Writer) (*workflow.AgentResult, error) {
				return &workflow.AgentResult{Provider: "claude", Output: "answer", Tokens: 12, CostUSD: &zero}, resultErr
			})
			provider.SetConversationFunc(func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
				return &workflow.ConversationResult{Provider: "claude", State: state, Output: "answer", TokensTotal: 12, CostUSD: &zero}, resultErr
			})
			wf := agentCostWorkflow(tt.conversation)
			if tt.interactive {
				wf.Steps["ask"].Agent.Mode = "conversation"
			}
			svc := newCostMappingExecutionService(t, provider)
			if tt.interactive {
				registry := testmocks.NewMockAgentRegistry()
				require.NoError(t, registry.Register(provider))
				manager := NewConversationManager(newMockLogger(), newMockResolver(), registry)
				manager.SetUserInputReader(testmocks.NewMockUserInputReader(""))
				svc.SetConversationManager(manager)
			}

			execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "reported-zero-cost-run")
			if tt.failure {
				require.ErrorIs(t, err, providerErr)
			} else {
				require.NoError(t, err)
			}
			state, ok := execCtx.GetStepState("ask")
			require.True(t, ok)
			require.NotNil(t, state.CostUSD)
			assert.InDelta(t, 0.0, *state.CostUSD, 1e-9)
			if tt.failure {
				assert.Equal(t, workflow.StatusFailed, state.Status)
				assert.Contains(t, state.Error, providerErr.Error())
			} else {
				assert.Equal(t, workflow.StatusCompleted, state.Status)
				assert.Empty(t, state.Error)
			}
		})
	}
}

func agentCostWorkflow(conversation *workflow.ConversationConfig) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    "agent-cost",
		Initial: "ask",
		Steps: map[string]*workflow.Step{
			"ask": {
				Name: "ask",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider:     "claude",
					Prompt:       "answer this",
					Conversation: conversation,
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func newCostMappingExecutionService(t *testing.T, provider ports.AgentProvider) *ExecutionService {
	t.Helper()
	registry := testmocks.NewMockAgentRegistry()
	require.NoError(t, registry.Register(provider))
	store := testmocks.NewMockStateStore()
	executor := testmocks.NewMockCommandExecutor()
	wfSvc := NewWorkflowService(testmocks.NewMockWorkflowRepository(), store, executor, newMockLogger(), nil)
	svc := NewExecutionService(
		wfSvc, executor, nil, store,
		newMockLogger(), newMockResolver(), nil,
	)
	svc.SetAgentRegistry(registry)
	return svc
}
