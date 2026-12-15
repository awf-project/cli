package application

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//
// Component T009: Implement executeConversationStep() in execution_service.go:1850-1873
// Purpose: Delegate conversation orchestration to ConversationManager
//
// This test suite verifies that executeConversationStep:
// 1. Validates conversation manager is configured
// 2. Extracts conversation config from step.Agent.Conversation
// 3. Delegates to ConversationManager.ExecuteConversation()
// 4. Maps ConversationResult to StepState
// 5. Persists conversation state correctly
//
// Test Structure:
// - Happy Path: Successful delegation and result mapping
// - Edge Cases: Minimal config, empty responses, single turn
// - Error Handling: Nil manager, invalid config, provider errors

func TestExecutionServicePersistsConversationMetadata(t *testing.T) {
	providerErr := errors.New("provider authentication failed after reporting usage")
	reportedCost := 0.0042
	tests := []struct {
		name             string
		result           *workflow.ConversationResult
		resultErr        error
		wantStatus       workflow.ExecutionStatus
		wantModel        string
		wantOutput       string
		wantTokensUsed   int
		wantTokensInput  int
		wantTokensOutput int
		wantEstimated    bool
		wantCost         *float64
	}{
		{
			name: "success", result: &workflow.ConversationResult{
				Provider: "claude", Model: "claude-sonnet-4-5", Output: "complete answer",
				TokensInput: 21, TokensOutput: 13, TokensTotal: 34, TokensEstimated: true,
				CostUSD: &reportedCost,
			},
			wantStatus: workflow.StatusCompleted, wantModel: "claude-sonnet-4-5", wantOutput: "complete answer",
			wantTokensUsed: 34, wantTokensInput: 21, wantTokensOutput: 13, wantEstimated: true, wantCost: &reportedCost,
		},
		{
			name: "partial result failure", result: &workflow.ConversationResult{
				Provider: "claude", Model: "claude-opus-4-5", Output: "partial answer",
				TokensInput: 8, TokensOutput: 5, TokensTotal: 13,
			}, resultErr: providerErr,
			wantStatus: workflow.StatusFailed, wantModel: "claude-opus-4-5", wantOutput: "partial answer",
			wantTokensUsed: 13, wantTokensInput: 8, wantTokensOutput: 5,
		},
		{name: "nil result failure", resultErr: providerErr, wantStatus: workflow.StatusFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			convState := &workflow.ConversationState{
				Turns: []workflow.Turn{
					{Role: workflow.TurnRoleUser, Content: "Hello"},
					{Role: workflow.TurnRoleAssistant, Content: "Hi there!"},
				},
				TotalTurns:  1,
				TotalTokens: 50,
				StoppedBy:   workflow.StopReasonUserExit,
			}
			if tt.result != nil {
				tt.result.State = convState
				tt.result.StartedAt = time.Now()
				tt.result.CompletedAt = time.Now()
			}
			wf := &workflow.Workflow{
				Name:    "conversation-cost",
				Initial: "chat",
				Steps: map[string]*workflow.Step{
					"chat": {
						Name: "chat",
						Type: workflow.StepTypeAgent,
						Agent: &workflow.AgentConfig{
							Provider:     "claude",
							Mode:         "conversation",
							Prompt:       "Hello",
							Conversation: &workflow.ConversationConfig{},
						},
						OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			}
			registry := testmocks.NewMockAgentRegistry()
			provider := testmocks.NewMockAgentProvider("claude")
			require.NoError(t, registry.Register(provider))
			store := testmocks.NewMockStateStore()
			executor := testmocks.NewMockCommandExecutor()
			wfSvc := NewWorkflowService(testmocks.NewMockWorkflowRepository(), store, executor, newMockLogger(), nil)
			svc := NewExecutionService(
				wfSvc, executor, nil, store,
				newMockLogger(), newMockResolver(), nil,
			)
			svc.SetAgentRegistry(registry)
			svc.SetConversationManager(&mockConversationManagerT009{result: tt.result, err: tt.resultErr})

			execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "conversation-cost-run")
			if tt.resultErr != nil {
				require.ErrorIs(t, err, tt.resultErr)
			} else {
				require.NoError(t, err)
			}
			state, exists := execCtx.GetStepState("chat")
			require.True(t, exists)
			assert.Equal(t, tt.wantStatus, state.Status)
			assert.Equal(t, tt.wantModel, state.Model)
			assert.Equal(t, tt.wantOutput, state.Output)
			assert.Equal(t, tt.wantTokensUsed, state.TokensUsed)
			assert.Equal(t, tt.wantTokensInput, state.TokensInput)
			assert.Equal(t, tt.wantTokensOutput, state.TokensOutput)
			assert.Equal(t, tt.wantEstimated, state.TokensEstimated)
			if tt.result == nil {
				assert.Nil(t, state.Conversation)
			} else {
				assert.Same(t, convState, state.Conversation)
			}
			if tt.wantCost == nil {
				assert.Nil(t, state.CostUSD)
			} else {
				require.NotNil(t, state.CostUSD)
				assert.Same(t, tt.wantCost, state.CostUSD)
				assert.InDelta(t, *tt.wantCost, *state.CostUSD, 1e-9)
			}
			if tt.resultErr != nil {
				assert.Equal(t, tt.resultErr.Error(), state.Error)
			} else {
				assert.Empty(t, state.Error)
			}
		})
	}
}

// TestExecuteConversationStep_T009_HappyPath_MultiTurnSuccess tests that
// executeConversationStep handles multi-turn conversations correctly.
func TestExecuteConversationStep_T009_HappyPath_MultiTurnSuccess(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			SystemPrompt: "You are a coder",
			Prompt:       "Write a function",
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	// Mock 3-turn conversation
	convState := &workflow.ConversationState{
		Turns: []workflow.Turn{
			{Role: workflow.TurnRoleUser, Content: "Write a function"},
			{Role: workflow.TurnRoleAssistant, Content: "Sure, what function?"},
			{Role: workflow.TurnRoleUser, Content: "Write a function"},
			{Role: workflow.TurnRoleAssistant, Content: "func hello() { print(\"hi\") }"},
			{Role: workflow.TurnRoleUser, Content: "Write a function"},
			{Role: workflow.TurnRoleAssistant, Content: "DONE"},
		},
		TotalTurns:  3,
		TotalTokens: 250,
		StoppedBy:   workflow.StopReasonUserExit,
	}
	mockConvMgr := &mockConversationManagerT009{
		result: &workflow.ConversationResult{
			Provider:    "claude",
			State:       convState,
			Output:      "DONE",
			TokensTotal: 250,
			StartedAt:   time.Now(),
			CompletedAt: time.Now(),
		},
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	nextStep, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.NoError(t, err)
	assert.Equal(t, "", nextStep)

	state, exists := execCtx.GetStepState("chat")
	require.True(t, exists)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, "DONE", state.Output)
	assert.Equal(t, 250, state.TokensUsed)

	// Verify multi-turn conversation state
	assert.NotNil(t, state.Conversation)
	assert.Len(t, state.Conversation.Turns, 6) // 3 user + 3 assistant turns
	assert.Equal(t, workflow.StopReasonUserExit, state.Conversation.StoppedBy)
}

// TestExecuteConversationStep_T009_HappyPath_WithInputInterpolation tests that
// executeConversationStep passes buildContext function to ConversationManager
// for interpolating the prompt with workflow inputs and step states.
func TestExecuteConversationStep_T009_HappyPath_WithInputInterpolation(t *testing.T) {
	step := &workflow.Step{
		Name: "analyze",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Analyze code: {{inputs.code}}",
			Conversation: &workflow.ConversationConfig{},
		},
	}

	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	execCtx.Inputs = map[string]any{
		"code": "func main() {}",
	}
	// Track that buildContext was called
	var buildContextCalled bool

	mockConvMgr := &mockConversationManagerWithBuildContextT009{
		result: &workflow.ConversationResult{
			Provider:    "claude",
			State:       &workflow.ConversationState{},
			Output:      "Analysis complete",
			TokensTotal: 100,
			StartedAt:   time.Now(),
			CompletedAt: time.Now(),
		},
		onExecute: func(buildCtx ContextBuilderFunc, execCtx *workflow.ExecutionContext) {
			buildContextCalled = true
			// Verify buildContext can be called and produces valid context
			intCtx := buildCtx(execCtx)
			assert.NotNil(t, intCtx)
			assert.Equal(t, "func main() {}", intCtx.Inputs["code"])
		},
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	_, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.NoError(t, err)
	assert.True(t, buildContextCalled, "buildContext function should have been passed and called")
}

// TestExecuteConversationStep_T009_EdgeCase_MinimalConfig tests that
// executeConversationStep works with minimal conversation config (defaults).
func TestExecuteConversationStep_T009_EdgeCase_MinimalConfig(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Hello",
			Conversation: &workflow.ConversationConfig{}, // Empty config - use defaults
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	mockConvMgr := &mockConversationManagerT009{
		result: &workflow.ConversationResult{
			Provider:    "claude",
			State:       &workflow.ConversationState{},
			Output:      "Hi",
			TokensTotal: 10,
			StartedAt:   time.Now(),
			CompletedAt: time.Now(),
		},
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	nextStep, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.NoError(t, err)
	assert.Equal(t, "", nextStep)

	state, exists := execCtx.GetStepState("chat")
	require.True(t, exists)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
}

// TestExecuteConversationStep_T009_EdgeCase_EmptyOutput tests handling of
// conversations where final turn produces empty assistant response.
func TestExecuteConversationStep_T009_EdgeCase_EmptyOutput(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Say nothing",
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	convState := &workflow.ConversationState{
		Turns: []workflow.Turn{
			{Role: workflow.TurnRoleUser, Content: "Say nothing"},
			{Role: workflow.TurnRoleAssistant, Content: ""}, // Empty response
		},
		TotalTurns:  1,
		TotalTokens: 5,
		StoppedBy:   workflow.StopReasonUserExit,
	}
	mockConvMgr := &mockConversationManagerT009{
		result: &workflow.ConversationResult{
			Provider:    "claude",
			State:       convState,
			Output:      "", // Empty output
			TokensTotal: 5,
			StartedAt:   time.Now(),
			CompletedAt: time.Now(),
		},
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	nextStep, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.NoError(t, err)
	assert.Equal(t, "", nextStep)

	state, exists := execCtx.GetStepState("chat")
	require.True(t, exists)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, "", state.Output) // Empty output is valid
}

// TestExecuteConversationStep_T009_EdgeCase_ContextCancellation tests that
// executeConversationStep respects context cancellation.
func TestExecuteConversationStep_T009_EdgeCase_ContextCancellation(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Long task",
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	// Mock manager that checks context
	mockConvMgr := &mockConversationManagerWithContextT009{
		executeFunc: func(ctx context.Context, step *workflow.Step, config *workflow.ConversationConfig, execCtx *workflow.ExecutionContext, buildContext ContextBuilderFunc, workflowDir string, stdoutW, stderrW io.Writer) (*workflow.ConversationResult, error) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("should not reach here")
		},
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	// Create cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := svc.executeConversationStep(ctx, &workflow.Workflow{}, step, execCtx)

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
}

// TestExecuteConversationStep_T009_Error_NoConversationManager tests that
// executeConversationStep returns error when ConversationManager is nil.
func TestExecuteConversationStep_T009_Error_NoConversationManager(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Hello",
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	svc := &ExecutionService{
		conversationMgr: nil, // Manager not configured
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	_, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "conversation manager not configured")
}

// TestExecuteConversationStep_T009_Error_NilAgentConfig tests that
// executeConversationStep returns error when step.Agent is nil.
func TestExecuteConversationStep_T009_Error_NilAgentConfig(t *testing.T) {
	step := &workflow.Step{
		Name:  "chat",
		Type:  workflow.StepTypeAgent,
		Agent: nil, // Missing agent config
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	mockConvMgr := &mockConversationManagerT009{}

	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	_, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent config is nil")
}

// TestExecuteConversationStep_T009_Error_ProviderNotFound tests error handling
// when agent provider is not registered in the registry.
func TestExecuteConversationStep_T009_Error_ProviderNotFound(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "unknown-provider", // Not registered
			Mode:         "conversation",
			Prompt:       "Hello",
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	// Mock manager that propagates "provider not found" error
	mockConvMgr := &mockConversationManagerT009{
		err: errors.New("provider not found: unknown-provider"),
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	_, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider not found")
}

// TestExecuteConversationStep_T009_Error_InterpolationFailure tests error handling
// when initial prompt interpolation fails.
func TestExecuteConversationStep_T009_Error_InterpolationFailure(t *testing.T) {
	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Mode:         "conversation",
			Prompt:       "Use {{invalid.reference}}", // Invalid interpolation
			Conversation: &workflow.ConversationConfig{},
		},
	}
	execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
	execCtx.Status = workflow.StatusRunning
	// Mock manager that propagates interpolation error
	mockConvMgr := &mockConversationManagerT009{
		err: errors.New("interpolation failed: undefined variable 'invalid'"),
	}
	svc := &ExecutionService{
		conversationMgr: mockConvMgr,
		logger:          newMockLogger(),
		resolver:        newMockResolver(),
	}
	_, err := svc.executeConversationStep(context.Background(), &workflow.Workflow{}, step, execCtx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "interpolation failed")
}

// mockConversationManagerT009 is a simple mock that returns predefined result/error.
type mockConversationManagerT009 struct {
	result *workflow.ConversationResult
	err    error
}

func (m *mockConversationManagerT009) ExecuteConversation(
	ctx context.Context,
	step *workflow.Step,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
	buildContext ContextBuilderFunc,
	workflowDir string,
	stdoutW, stderrW io.Writer,
) (*workflow.ConversationResult, error) {
	return m.result, m.err
}

// mockConversationManagerWithContextT009 allows testing context cancellation.
type mockConversationManagerWithContextT009 struct {
	executeFunc func(ctx context.Context, step *workflow.Step, config *workflow.ConversationConfig, execCtx *workflow.ExecutionContext, buildContext ContextBuilderFunc, workflowDir string, stdoutW, stderrW io.Writer) (*workflow.ConversationResult, error)
}

func (m *mockConversationManagerWithContextT009) ExecuteConversation(
	ctx context.Context,
	step *workflow.Step,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
	buildContext ContextBuilderFunc,
	workflowDir string,
	stdoutW, stderrW io.Writer,
) (*workflow.ConversationResult, error) {
	return m.executeFunc(ctx, step, config, execCtx, buildContext, workflowDir, stdoutW, stderrW)
}

// mockConversationManagerWithBuildContextT009 captures buildContext calls for verification.
type mockConversationManagerWithBuildContextT009 struct {
	result    *workflow.ConversationResult
	onExecute func(ContextBuilderFunc, *workflow.ExecutionContext)
}

func (m *mockConversationManagerWithBuildContextT009) ExecuteConversation(
	ctx context.Context,
	step *workflow.Step,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
	buildContext ContextBuilderFunc,
	workflowDir string,
	stdoutW, stderrW io.Writer,
) (*workflow.ConversationResult, error) {
	if m.onExecute != nil {
		m.onExecute(buildContext, execCtx)
	}
	return m.result, nil
}

// Note: mockLogger and mockResolver are defined in execution_service_helpers_test.go

func TestBuildResumableState_SeedSession(t *testing.T) {
	tests := []struct {
		name          string
		session       string
		inputs        map[string]any
		wantSessionID string
	}{
		{
			name:          "literal session id",
			session:       "ses_seeded",
			wantSessionID: "ses_seeded",
		},
		{
			name:          "session id resolved from an input",
			session:       "{{.inputs.review_session}}",
			inputs:        map[string]any{"review_session": "ses_from_input"},
			wantSessionID: "ses_from_input",
		},
		{
			name:          "empty session starts a new conversation",
			session:       "",
			wantSessionID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &ExecutionService{resolver: interpolation.NewTemplateResolver()}
			step := &workflow.Step{
				Name: "review",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider:     "claude",
					Prompt:       "Hello",
					Conversation: &workflow.ConversationConfig{Session: tt.session},
				},
			}
			execCtx := workflow.NewExecutionContext("test-wf", "test-workflow")
			intCtx := interpolation.NewContext()
			intCtx.Inputs = tt.inputs

			state, err := svc.buildResumableState(step, "claude", execCtx, intCtx, "")

			require.NoError(t, err)
			assert.Equal(t, tt.wantSessionID, state.SessionID)
			assert.Empty(t, state.Turns)
		})
	}
}
