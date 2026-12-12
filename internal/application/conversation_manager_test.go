package application_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockAgentProvider for conversation testing
type mockAgentProvider struct {
	name              string
	conversationError error
	conversationFunc  func(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error)
}

func newMockAgentProvider(name string) *mockAgentProvider {
	return &mockAgentProvider{
		name: name,
		conversationFunc: func(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
			result := workflow.NewConversationResult(name)
			result.State = state
			state.AddTurn(workflow.NewTurn(workflow.TurnRoleAssistant, "Agent response to: "+prompt))
			return result, nil
		},
	}
}

func (m *mockAgentProvider) Execute(ctx context.Context, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.AgentResult, error) {
	return nil, errors.New("single execution not supported in conversation mode")
}

func (m *mockAgentProvider) ExecuteConversation(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
	if m.conversationError != nil {
		return nil, m.conversationError
	}
	if m.conversationFunc != nil {
		return m.conversationFunc(ctx, state, prompt, options, stdout, stderr)
	}
	return nil, errors.New("provider not configured")
}

func (m *mockAgentProvider) Name() string {
	return m.name
}

func (m *mockAgentProvider) Validate() error {
	return nil
}

// mockAgentRegistry for testing
type mockAgentRegistry struct {
	providers map[string]ports.AgentProvider
	err       error
}

func newMockAgentRegistry() *mockAgentRegistry {
	return &mockAgentRegistry{
		providers: make(map[string]ports.AgentProvider),
	}
}

func (m *mockAgentRegistry) Register(provider ports.AgentProvider) error {
	m.providers[provider.Name()] = provider
	return nil
}

func (m *mockAgentRegistry) Get(name string) (ports.AgentProvider, error) {
	if m.err != nil {
		return nil, m.err
	}
	if p, ok := m.providers[name]; ok {
		return p, nil
	}
	return nil, errors.New("provider not found: " + name)
}

func (m *mockAgentRegistry) List() []string {
	return nil
}

func (m *mockAgentRegistry) Has(name string) bool {
	_, ok := m.providers[name]
	return ok
}

// mockUserInputReader for testing
type mockUserInputReader struct {
	inputs []string
	index  int
	err    error
}

func newMockUserInputReader(inputs ...string) *mockUserInputReader {
	return &mockUserInputReader{
		inputs: inputs,
		index:  0,
	}
}

func (m *mockUserInputReader) ReadInput(ctx context.Context) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	if m.index >= len(m.inputs) {
		return "", nil
	}
	input := m.inputs[m.index]
	m.index++
	return input, nil
}

// ============================================================================
// TESTS
// ============================================================================

func TestNewConversationManager(t *testing.T) {
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	manager := application.NewConversationManager(logger, resolver, registry)

	assert.NotNil(t, manager)
}

func TestConversationManager_ExecuteConversation_MultiTurn(t *testing.T) {
	// Arrange: conversation with 2 user messages + 1 empty to exit
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)
	userInput := newMockUserInputReader(
		"Follow-up question", // Turn 2 user input
		"Another question",   // Turn 3 user input
		"",                   // Empty ends conversation
	)
	manager.SetUserInputReader(userInput)

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, workflow.StopReasonUserExit, result.State.StoppedBy)
	// Total turns: initial prompt, follow-up, another question = 3 or more turns
	assert.GreaterOrEqual(t, len(result.State.Turns), 3)
}

func TestConversationManagerAccumulatesNewTurnCosts(t *testing.T) {
	costs := []float64{0.0012, 0.0034}
	call := 0
	provider := newMockAgentProvider("claude")
	provider.conversationFunc = func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
		cost := costs[call]
		call++
		return &workflow.ConversationResult{Provider: "claude", State: state, CostUSD: &cost}, nil
	}

	result, err := executeConversationCostScenario(t, provider, []string{"follow up", ""}, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.CostUSD)
	assert.InDelta(t, 0.0046, *result.CostUSD, 1e-9)
	assert.Equal(t, 2, call)
}

func TestConversationManagerExcludesContinuedHistoryCost(t *testing.T) {
	priorCost := 0.75
	newCost := 0.0025
	priorConversation := &workflow.ConversationState{
		SessionID:   "prior-session",
		Turns:       []workflow.Turn{{Role: workflow.TurnRoleAssistant, Content: "original turn"}},
		TotalTurns:  1,
		TotalTokens: 20,
		StoppedBy:   workflow.StopReasonUserExit,
	}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.SetStepState("prior", workflow.StepState{
		Name:         "prior",
		Status:       workflow.StatusCompleted,
		Conversation: priorConversation,
		CostUSD:      &priorCost,
	})
	provider := newMockAgentProvider("claude")
	provider.conversationFunc = func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
		assert.Equal(t, priorConversation.SessionID, state.SessionID)
		assert.Equal(t, priorConversation.TotalTurns, state.TotalTurns)
		assert.Equal(t, priorConversation.TotalTokens, state.TotalTokens)
		assert.Equal(t, workflow.StopReason(""), state.StoppedBy)
		state.Turns[0].Content = "mutated clone"
		return &workflow.ConversationResult{Provider: "claude", State: state, CostUSD: &newCost}, nil
	}

	result, err := executeConversationCostScenario(
		t,
		provider,
		[]string{""},
		&workflow.ConversationConfig{ContinueFrom: "prior"},
		execCtx,
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.CostUSD)
	assert.InDelta(t, newCost, *result.CostUSD, 1e-9)
	assert.Equal(t, "original turn", priorConversation.Turns[0].Content)
	assert.Equal(t, workflow.StopReasonUserExit, priorConversation.StoppedBy)
}

func TestConversationManagerPreservesAccumulatedCostOnFailure(t *testing.T) {
	providerErr := errors.New("provider failed after reporting usage")
	failedTurnCost := 0.002
	tests := []struct {
		name       string
		failedCost *float64
		wantCost   float64
	}{
		{name: "cost-bearing failed turn", failedCost: &failedTurnCost, wantCost: 0.003},
		{name: "nil failed turn result", wantCost: 0.001},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			firstCost := 0.001
			call := 0
			provider := newMockAgentProvider("claude")
			provider.conversationFunc = func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
				call++
				if call == 1 {
					return &workflow.ConversationResult{Provider: "claude", State: state, CostUSD: &firstCost}, nil
				}
				if tt.failedCost == nil {
					return nil, providerErr
				}
				return &workflow.ConversationResult{Provider: "claude", State: state, CostUSD: tt.failedCost}, providerErr
			}

			result, err := executeConversationCostScenario(t, provider, []string{"follow up"}, nil, nil)

			require.Same(t, providerErr, err)
			require.NotNil(t, result)
			require.NotNil(t, result.CostUSD)
			assert.InDelta(t, tt.wantCost, *result.CostUSD, 1e-9)
			assert.Equal(t, 2, call)
		})
	}
}

func TestConversationManagerPreservesReportedZeroCost(t *testing.T) {
	zero := 0.0
	call := 0
	provider := newMockAgentProvider("claude")
	provider.conversationFunc = func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
		call++
		return &workflow.ConversationResult{Provider: "claude", State: state, CostUSD: &zero}, nil
	}

	result, err := executeConversationCostScenario(t, provider, []string{"follow up", ""}, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.CostUSD)
	assert.InDelta(t, 0.0, *result.CostUSD, 1e-9)
	assert.Equal(t, 2, call)
}

func executeConversationCostScenario(
	t *testing.T,
	provider *mockAgentProvider,
	inputs []string,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
) (*workflow.ConversationResult, error) {
	t.Helper()
	registry := newMockAgentRegistry()
	require.NoError(t, registry.Register(provider))
	manager := application.NewConversationManager(&mockLogger{}, newMockResolver(), registry)
	manager.SetUserInputReader(newMockUserInputReader(inputs...))
	if config == nil {
		config = &workflow.ConversationConfig{}
	}
	if execCtx == nil {
		execCtx = workflow.NewExecutionContext("test-id", "test-workflow")
	}
	step := &workflow.Step{
		Name:  "chat",
		Type:  workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{Provider: "claude", Prompt: "start"},
	}
	buildContext := func(*workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}
	return manager.ExecuteConversation(
		context.Background(), step, config, execCtx, buildContext, "", io.Discard, io.Discard,
	)
}

func TestConversationManager_ExecuteConversation_Error_NoUserInputReader(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)
	// Do NOT set UserInputReader

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "UserInputReader")
}

func TestConversationManager_ExecuteConversation_Error_NilStep(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		nil,
		&workflow.ConversationConfig{},
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestConversationManager_ExecuteConversation_Error_NilConfig(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		nil,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestConversationManager_ExecuteConversation_Error_ProviderNotFound(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "nonexistent",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "not found")
}

func TestConversationManager_ExecuteConversation_Error_UserInputReaderFails(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)

	failingReader := newMockUserInputReader()
	failingReader.err = errors.New("stdin read failed")
	manager.SetUserInputReader(failingReader)

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	_, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "stdin read failed")
}

func TestConversationManager_ExecuteConversation_Error_ProviderExecutionFails(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	failingProvider := newMockAgentProvider("claude")
	failingProvider.conversationError = errors.New("provider error")
	_ = registry.Register(failingProvider)

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	_, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "provider error")
}

func TestConversationManager_ExecuteConversation_Error_ContextCancellation(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	config := &workflow.ConversationConfig{}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Create and immediately cancel context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Act
	_, err := manager.ExecuteConversation(
		ctx,
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	// Either error should be context.Canceled or wrapped context.Canceled
}

func TestConversationManager_ExecuteConversation_Error_ContinueFromStepNotFound(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	step := &workflow.Step{
		Name: "follow_up",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Continue",
		},
	}
	config := &workflow.ConversationConfig{
		ContinueFrom: "nonexistent_step",
	}

	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "not found")
}

func TestConversationManager_ExecuteConversation_Error_ContinueFromNoConversationState(t *testing.T) {
	// Arrange
	logger := &mockLogger{}
	resolver := newMockResolver()
	registry := newMockAgentRegistry()

	provider := newMockAgentProvider("claude")
	_ = registry.Register(provider)

	manager := application.NewConversationManager(logger, resolver, registry)
	manager.SetUserInputReader(newMockUserInputReader())

	// Create prior step state WITHOUT conversation state
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = map[string]workflow.StepState{
		"prior_step": {
			Name:   "prior_step",
			Status: workflow.StatusCompleted,
			// Conversation is nil
		},
	}

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	step := &workflow.Step{
		Name: "follow_up",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Continue",
		},
	}
	config := &workflow.ConversationConfig{
		ContinueFrom: "prior_step",
	}

	// Act
	result, err := manager.ExecuteConversation(
		context.Background(),
		step,
		config,
		execCtx,
		buildContext,
		"",
		io.Discard,
		io.Discard,
	)

	// Assert
	assert.Error(t, err)
	assert.Nil(t, result)
}

// Conversation mode follows the same rule as a single-turn step: `dir` is where
// the agent works.
func TestConversationManager_ExecuteConversation_DirIsTheWorkingDir(t *testing.T) {
	checkout := t.TempDir()

	var captured map[string]any
	provider := newMockAgentProvider("claude")
	provider.conversationFunc = func(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
		captured = options
		result := workflow.NewConversationResult("claude")
		result.State = state
		state.AddTurn(workflow.NewTurn(workflow.TurnRoleAssistant, "done"))
		return result, nil
	}
	registry := newMockAgentRegistry()
	_ = registry.Register(provider)

	manager := application.NewConversationManager(&mockLogger{}, newMockResolver(), registry)
	manager.SetUserInputReader(newMockUserInputReader("")) // end the conversation at once

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Dir:  checkout,
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
		},
	}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)
	buildContext := func(*workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

	_, err := manager.ExecuteConversation(
		context.Background(), step, &workflow.ConversationConfig{}, execCtx,
		buildContext, "", io.Discard, io.Discard,
	)
	require.NoError(t, err)
	require.NotNil(t, captured)
	assert.Equal(t, checkout, captured[workflow.WorkingDirKey])
}

// A conversation step's options are templates like a single-turn step's: an option
// naming an input reaches the provider with the input's value, nested lists included.
func TestConversationManager_ExecuteConversation_InterpolatesOptions(t *testing.T) {
	var captured map[string]any
	provider := newMockAgentProvider("opencode")
	provider.conversationFunc = func(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
		captured = options
		result := workflow.NewConversationResult("opencode")
		result.State = state
		state.AddTurn(workflow.NewTurn(workflow.TurnRoleAssistant, "done"))
		return result, nil
	}
	registry := newMockAgentRegistry()
	_ = registry.Register(provider)

	manager := application.NewConversationManager(&mockLogger{}, interpolation.NewTemplateResolver(), registry)
	manager.SetUserInputReader(newMockUserInputReader(""))

	step := &workflow.Step{
		Name: "chat",
		Type: workflow.StepTypeAgent,
		Agent: &workflow.AgentConfig{
			Provider: "opencode",
			Prompt:   "Hello",
			Options: map[string]any{
				"agent": "{{.inputs.agent}}",
				"files": []any{"{{.inputs.report}}"},
			},
		},
	}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
	execCtx.States = make(map[string]workflow.StepState)
	buildContext := func(*workflow.ExecutionContext) *interpolation.Context {
		intCtx := interpolation.NewContext()
		intCtx.Inputs = map[string]any{"agent": "plan", "report": "report.md"}
		return intCtx
	}

	_, err := manager.ExecuteConversation(
		context.Background(), step, &workflow.ConversationConfig{}, execCtx,
		buildContext, "", io.Discard, io.Discard,
	)
	require.NoError(t, err)
	require.NotNil(t, captured)
	assert.Equal(t, "plan", captured["agent"])
	assert.Equal(t, []any{"report.md"}, captured["files"])
	assert.Equal(t, "{{.inputs.agent}}", step.Agent.Options["agent"], "the step definition must not be rewritten")
}

func TestConversationManager_ExecuteConversation_SeededSession(t *testing.T) {
	tests := []struct {
		name          string
		session       string
		inputs        map[string]any
		provider      string
		wantSessionID string
		wantErr       string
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
			session:       "{{.inputs.review_session}}",
			inputs:        map[string]any{"review_session": ""},
			wantSessionID: "",
		},
		{
			name:     "http provider cannot start on a session id",
			session:  "ses_seeded",
			provider: "openai_compatible",
			wantErr:  "openai_compatible",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			providerName := tt.provider
			if providerName == "" {
				providerName = "claude"
			}
			var gotSessionID string
			var gotTurns int
			provider := newMockAgentProvider(providerName)
			provider.conversationFunc = func(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
				gotSessionID = state.SessionID
				gotTurns = len(state.Turns)
				result := workflow.NewConversationResult("claude")
				result.State = state
				state.AddTurn(workflow.NewTurn(workflow.TurnRoleAssistant, "done"))
				return result, nil
			}
			registry := newMockAgentRegistry()
			_ = registry.Register(provider)

			manager := application.NewConversationManager(&mockLogger{}, interpolation.NewTemplateResolver(), registry)
			manager.SetUserInputReader(newMockUserInputReader("")) // end the conversation at once

			step := &workflow.Step{
				Name: "review",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider: providerName,
					Prompt:   "Hello",
				},
			}
			execCtx := workflow.NewExecutionContext("test-id", "test-workflow")
			execCtx.States = make(map[string]workflow.StepState)
			execCtx.Inputs = tt.inputs
			buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
				intCtx := interpolation.NewContext()
				intCtx.Inputs = ec.Inputs
				return intCtx
			}

			_, err := manager.ExecuteConversation(
				context.Background(), step, &workflow.ConversationConfig{Session: tt.session}, execCtx,
				buildContext, "", io.Discard, io.Discard,
			)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "review", "the error names the step")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantSessionID, gotSessionID)
			assert.Zero(t, gotTurns, "a seeded state carries no turns")
		})
	}
}
