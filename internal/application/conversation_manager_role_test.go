package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationManager_ExecuteConversation_ComposedSystemPrompt(t *testing.T) {
	logger := mocks.NewMockLogger()
	registry := mocks.NewMockAgentRegistry()

	capturedOptions := make(map[string]any)

	provider := mocks.NewMockAgentProvider("claude")
	provider.SetConversationFunc(func(ctx context.Context, state *workflow.ConversationState, prompt string, opts map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
		capturedOptions = opts

		return &workflow.ConversationResult{
			State:    state,
			Provider: "claude",
		}, nil
	})
	_ = registry.Register(provider)

	roleRepo := &mocks.MockAgentRoleRepository{
		LoadFunc: func(ctx context.Context, name string) (*workflow.AgentRole, error) {
			if name == "mentor" {
				return &workflow.AgentRole{
					Name:    "mentor",
					Content: "You are a mentor",
				}, nil
			}
			return nil, domainerrors.NewUserError(
				domainerrors.ErrorCodeUserInputMissingRole,
				"role not found: "+name,
				map[string]any{"role": name},
				nil,
			)
		},
	}

	resolver := &testResolverWithValues{
		values: map[string]string{},
	}

	manager := NewConversationManager(logger, resolver, registry)
	manager.SetAgentRoleRepository(roleRepo)
	manager.SetUserInputReader(&mocks.MockUserInputReader{})

	step := &workflow.Step{
		Name: "mentor_chat",
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Prompt:       "Help me learn",
			Role:         "mentor",
			SystemPrompt: "Be patient",
		},
	}

	config := &workflow.ConversationConfig{}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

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

	require.NoError(t, err)
	require.NotNil(t, result)

	systemPrompt, ok := capturedOptions["system_prompt"]
	require.True(t, ok, "system_prompt should be set in cloned options")

	composed, ok := systemPrompt.(string)
	require.True(t, ok, "system_prompt should be a string")

	assert.Contains(t, composed, "You are a mentor", "should contain role content")
	assert.Contains(t, composed, "Be patient", "should contain inline system prompt")
}

func TestConversationManager_ExecuteConversation_OriginalOptionsNotMutated(t *testing.T) {
	logger := mocks.NewMockLogger()
	registry := mocks.NewMockAgentRegistry()

	capturedOptions := make(map[string]any)

	provider := mocks.NewMockAgentProvider("claude")
	provider.SetConversationFunc(func(ctx context.Context, state *workflow.ConversationState, prompt string, opts map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
		capturedOptions = opts

		return &workflow.ConversationResult{
			State:    state,
			Provider: "claude",
		}, nil
	})
	_ = registry.Register(provider)

	roleRepo := &mocks.MockAgentRoleRepository{
		LoadFunc: func(ctx context.Context, name string) (*workflow.AgentRole, error) {
			if name == "expert" {
				return &workflow.AgentRole{
					Name:    "expert",
					Content: "Expert role",
				}, nil
			}
			return nil, domainerrors.NewUserError(
				domainerrors.ErrorCodeUserInputMissingRole,
				"role not found: "+name,
				map[string]any{"role": name},
				nil,
			)
		},
	}

	resolver := &testResolverWithValues{
		values: map[string]string{},
	}

	manager := NewConversationManager(logger, resolver, registry)
	manager.SetAgentRoleRepository(roleRepo)
	manager.SetUserInputReader(&mocks.MockUserInputReader{})

	originalOptions := map[string]any{
		"temperature": 0.7,
	}

	step := &workflow.Step{
		Name: "expert_chat",
		Agent: &workflow.AgentConfig{
			Provider:     "claude",
			Prompt:       "Analyze this",
			Role:         "expert",
			Options:      originalOptions,
			SystemPrompt: "Be analytical",
		},
	}

	config := &workflow.ConversationConfig{}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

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

	require.NoError(t, err)

	assert.NotContains(t, originalOptions, "system_prompt",
		"original options map should not be mutated with system_prompt")
	assert.Equal(t, 0.7, originalOptions["temperature"],
		"original options should retain their values")

	assert.Contains(t, capturedOptions, "system_prompt",
		"cloned options should have system_prompt")
	assert.Equal(t, 0.7, capturedOptions["temperature"],
		"cloned options should contain original values")
}

func TestConversationManager_ExecuteConversation_RoleOnly(t *testing.T) {
	logger := mocks.NewMockLogger()
	registry := mocks.NewMockAgentRegistry()

	capturedOptions := make(map[string]any)

	provider := mocks.NewMockAgentProvider("claude")
	provider.SetConversationFunc(func(ctx context.Context, state *workflow.ConversationState, prompt string, opts map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
		capturedOptions = opts

		return &workflow.ConversationResult{
			State:    state,
			Provider: "claude",
		}, nil
	})
	_ = registry.Register(provider)

	roleRepo := &mocks.MockAgentRoleRepository{
		LoadFunc: func(ctx context.Context, name string) (*workflow.AgentRole, error) {
			if name == "assistant" {
				return &workflow.AgentRole{
					Name:    "assistant",
					Content: "You are helpful",
				}, nil
			}
			return nil, domainerrors.NewUserError(
				domainerrors.ErrorCodeUserInputMissingRole,
				"role not found: "+name,
				map[string]any{"role": name},
				nil,
			)
		},
	}

	resolver := &testResolverWithValues{
		values: map[string]string{},
	}

	manager := NewConversationManager(logger, resolver, registry)
	manager.SetAgentRoleRepository(roleRepo)
	manager.SetUserInputReader(&mocks.MockUserInputReader{})

	step := &workflow.Step{
		Name: "assistant_chat",
		Agent: &workflow.AgentConfig{
			Provider: "claude",
			Prompt:   "Hello",
			Role:     "assistant",
		},
	}

	config := &workflow.ConversationConfig{}
	execCtx := workflow.NewExecutionContext("test-id", "test-workflow")

	buildContext := func(ec *workflow.ExecutionContext) *interpolation.Context {
		return interpolation.NewContext()
	}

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

	require.NoError(t, err)
	require.NotNil(t, result)

	systemPrompt, ok := capturedOptions["system_prompt"]
	require.True(t, ok, "system_prompt should be set")

	composed, ok := systemPrompt.(string)
	require.True(t, ok)

	assert.Equal(t, "You are helpful", composed,
		"should contain only role content when no inline SystemPrompt")
}

type conversationProxyProvider struct {
	ports.AgentProvider
	router    ports.ToolRouter
	bindCount *int
	invoke    func(context.Context, *conversationProxyProvider, string, map[string]any) error
}

func (p *conversationProxyProvider) BindToolRouter(router ports.ToolRouter) ports.AgentProvider {
	(*p.bindCount)++
	bound := *p
	bound.router = router
	return &bound
}

func (p *conversationProxyProvider) Execute(ctx context.Context, prompt string, opts map[string]any, _, _ io.Writer) (*workflow.AgentResult, error) {
	err := p.invoke(ctx, p, prompt, opts)
	return &workflow.AgentResult{Output: "agent output"}, err
}

func (p *conversationProxyProvider) ExecuteConversation(ctx context.Context, state *workflow.ConversationState, prompt string, opts map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
	err := p.invoke(ctx, p, prompt, opts)
	return &workflow.ConversationResult{Output: "agent output", State: state}, err
}

type proxyInputFunc func(context.Context) (string, error)

func (f proxyInputFunc) ReadInput(ctx context.Context) (string, error) { return f(ctx) }

type proxyConversationFixture struct {
	step     *workflow.Step
	manager  *ConversationManager
	registry *mocks.MockAgentRegistry
	logger   *mocks.MockLogger
	tool     *trackedProxyTool
	original *conversationProxyProvider
	calls    []*conversationProxyProvider
	prompts  []string
	bindings int
}

func newProxyConversationFixture(t *testing.T) *proxyConversationFixture {
	t.Helper()
	f := &proxyConversationFixture{step: proxyTestStep(), logger: mocks.NewMockLogger(), registry: mocks.NewMockAgentRegistry(), tool: &trackedProxyTool{}}
	f.step.Agent.Role = "mentor"
	f.step.Agent.SystemPrompt = "be patient"
	f.step.Agent.Conversation = &workflow.ConversationConfig{}
	f.original = &conversationProxyProvider{AgentProvider: mocks.NewMockAgentProvider(openAICompatibleProviderName), bindCount: &f.bindings}
	f.original.invoke = func(ctx context.Context, p *conversationProxyProvider, prompt string, opts map[string]any) error {
		require.NotSame(t, f.original, p)
		assert.Zero(t, f.tool.closes)
		f.calls = append(f.calls, p)
		f.prompts = append(f.prompts, prompt)
		assert.Same(t, f.step.MCPProxy, opts[workflow.MCPProxyConfigKey])
		assert.Contains(t, opts["system_prompt"], proxyRole)
		assert.Contains(t, opts["system_prompt"], "be patient")
		checkProxyTools(t, ctx, p.router)
		return nil
	}
	require.NoError(t, f.registry.Register(f.original))
	f.manager = NewConversationManager(f.logger, interpolation.NewTemplateResolver(), f.registry)
	f.manager.SetAgentRoleRepository(&mocks.MockAgentRoleRepository{LoadFunc: func(_ context.Context, name string) (*workflow.AgentRole, error) {
		return &workflow.AgentRole{Name: name, Content: proxyRole}, nil
	}})
	f.manager.SetToolProxyService(proxyTestService(t, f.logger, f.tool))
	return f
}

func (f *proxyConversationFixture) execute(ctx context.Context) (*workflow.ConversationResult, error) {
	return f.manager.ExecuteConversation(ctx, f.step, f.step.Agent.Conversation, workflow.NewExecutionContext("chat-run", "chat"),
		func(*workflow.ExecutionContext) *interpolation.Context { return interpolation.NewContext() }, "", io.Discard, io.Discard)
}

func TestConversationManager_ExecutionLocalToolProviderPersistsAcrossTurns(t *testing.T) {
	f := newProxyConversationFixture(t)
	var runIDs []string
	var delegated int
	f.manager.toolProxy.SetHTTPToolRouterDecorator(func(runID string, router ports.ToolRouter, cleanup func() error) (ports.ToolRouter, func() error) {
		runIDs = append(runIDs, runID)
		return &decoratedTestRouter{ToolRouter: router}, func() error {
			delegated++
			return cleanup()
		}
	})
	f.manager.SetUserInputReader(mocks.NewMockUserInputReader("follow up", ""))
	recorder := &fakeRecorder{}
	result, err := f.execute(withRecorder(t.Context(), recorder))
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "agent output", result.Output)
	assert.Equal(t, workflow.StopReasonUserExit, result.State.StoppedBy)
	assert.Equal(t, []string{proxyPrompt, "follow up"}, f.prompts)
	require.Len(t, f.calls, 2)
	assert.Same(t, f.calls[0], f.calls[1])
	assert.Equal(t, []string{"chat-run"}, runIDs)
	require.Len(t, recorder.events, 4)
	for i := range recorder.events {
		assert.Equal(t, "chat-run", recorder.events[i].RunID)
	}
	assert.Equal(t, 2, f.calls[0].router.(*decoratedTestRouter).calls)
	assert.Equal(t, 1, delegated)
	assert.Nil(t, f.original.router)
	assert.Equal(t, 1, f.bindings)
	assert.Equal(t, 1, f.tool.closes)
}

func TestConversationManager_ExecutionLocalToolProviderCleansUpOnTerminalPaths(t *testing.T) {
	providerErr := errors.New("provider failed")
	inputErr := errors.New("input failed")
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"success", nil}, {"provider_failure", providerErr}, {"input_failure", inputErr}, {"context_cancellation", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := newProxyConversationFixture(t)
			invoke := f.original.invoke
			f.original.invoke = func(c context.Context, p *conversationProxyProvider, prompt string, opts map[string]any) error {
				require.NoError(t, invoke(c, p, prompt, opts))
				assert.Zero(t, f.tool.closes)
				if tc.wantErr == providerErr {
					return providerErr
				}
				return nil
			}
			reads := 0
			f.manager.SetUserInputReader(proxyInputFunc(func(c context.Context) (string, error) {
				reads++
				if tc.wantErr == context.Canceled {
					cancel()
					require.ErrorIs(t, c.Err(), context.Canceled)
				}
				assert.Zero(t, f.tool.closes)
				return "", tc.wantErr
			}))
			result, err := f.execute(ctx)
			assert.Equal(t, 1, f.bindings)
			assert.Len(t, f.calls, 1)
			assert.Equal(t, 1, f.tool.closes)
			assert.Nil(t, f.original.router)
			require.NotNil(t, result)
			assert.Equal(t, "agent output", result.Output)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.wantErr == providerErr {
				assert.Zero(t, reads)
				assert.Same(t, providerErr, result.Error)
			} else {
				assert.Equal(t, 1, reads)
			}
		})
	}
}

func TestToolProxyCleanupWarningsRemainConfidential(t *testing.T) {
	primary := errors.New("primary failure")
	for _, mode := range []string{"ordinary", "resumable", "conversation"} {
		t.Run(mode, func(t *testing.T) {
			f := newProxyConversationFixture(t)
			f.tool.closeErr = fmt.Errorf("close failed: %s %s %s %s %s %s", proxyPrompt, proxyRole, proxyArg, proxyResult, proxyCredential, proxyConfigCanary)
			f.tool.closeErr = fmt.Errorf("%w: %+v", f.tool.closeErr, f.step.MCPProxy)
			invoke := f.original.invoke
			f.original.invoke = func(ctx context.Context, p *conversationProxyProvider, prompt string, opts map[string]any) error {
				require.NoError(t, invoke(ctx, p, prompt, opts))
				if mode == "conversation" {
					return nil
				}
				return primary
			}
			var err error
			if mode == "conversation" {
				f.manager.SetUserInputReader(proxyInputFunc(func(context.Context) (string, error) { return "", primary }))
				result, readErr := f.execute(t.Context())
				err = readErr
				require.NotNil(t, result)
				assert.Equal(t, "agent output", result.Output)
			} else {
				if mode == "ordinary" {
					f.step.Agent.Conversation = nil
				}
				setup := NewExecutionSetup(mocks.NewMockWorkflowRepository(), mocks.NewMockStateStore(), mocks.NewMockCommandExecutor(), f.logger)
				services, buildErr := setup.Build(t.Context())
				require.NoError(t, buildErr)
				t.Cleanup(services.Cleanup)
				svc := services.ExecService
				svc.SetAgentRegistry(f.registry)
				svc.SetAgentRoleRepository(f.manager.agentRoleRepo)
				svc.SetToolProxyService(f.manager.toolProxy)
				ec := workflow.NewExecutionContext("run", "workflow")
				_, err = svc.executeAgentStep(t.Context(), &workflow.Workflow{Name: "workflow"}, f.step, ec)
				state, ok := ec.GetStepState(f.step.Name)
				require.True(t, ok)
				assert.Equal(t, "agent output", state.Output)
			}
			require.ErrorIs(t, err, primary)
			assert.Equal(t, 1, f.tool.closes)
			assert.Len(t, f.calls, 1)
			warnings := f.logger.GetMessagesByLevel("WARN")
			require.Len(t, warnings, 1)
			assert.Equal(t, "tool proxy cleanup failed", warnings[0].Msg)
			require.Len(t, warnings[0].Fields, 4)
			assert.Equal(t, []any{"step", f.step.Name, "error"}, warnings[0].Fields[:3])
			assert.NotEmpty(t, warnings[0].Fields[3])
			assertProxyConfidential(t, f.logger, err)
		})
	}
}
