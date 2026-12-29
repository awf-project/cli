package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/application/tools"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
)

// TestBuildToolProxyFactory_BuiltinsOnly verifies the factory returns a single provider
// containing the built-in toolset when InterceptBuiltins is true and PluginTools empty.
func TestBuildToolProxyFactory_BuiltinsOnly(t *testing.T) {
	factory := buildToolProxyFactory(mocks.NewMockCommandExecutor(), nil)

	providers, err := factory(tools.ProxyConfig{InterceptBuiltins: true})

	require.NoError(t, err)
	require.Len(t, providers, 1, "exactly one provider (the built-ins) is expected")
}

// TestBuildToolProxyFactory_PluginToolsRequireOperationProvider verifies that requesting
// plugin tools without an OperationProvider returns a structured error rather than a
// silent skip — the previous behavior that masked F099 plugin_tools entries.
func TestBuildToolProxyFactory_PluginToolsRequireOperationProvider(t *testing.T) {
	factory := buildToolProxyFactory(mocks.NewMockCommandExecutor(), nil)

	_, err := factory(tools.ProxyConfig{
		PluginTools: []tools.PluginToolSpec{{Plugin: "notify", Expose: []string{"send"}}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin_tools requested but no operation provider")
}

// TestBuildToolProxyFactory_PluginToolsBuildAdapter verifies that the factory constructs
// one PluginToolAdapter per spec, sourcing operation schemas from the shared
// OperationProvider.
func TestBuildToolProxyFactory_PluginToolsBuildAdapter(t *testing.T) {
	opProvider := mocks.NewMockOperationProvider()
	opProvider.AddOperation(&pluginmodel.OperationSchema{
		Name:       "send",
		PluginName: "notify",
		Inputs: map[string]pluginmodel.InputSchema{
			"message": {Type: pluginmodel.InputTypeString, Required: true},
		},
	})

	factory := buildToolProxyFactory(mocks.NewMockCommandExecutor(), opProvider)

	providers, err := factory(tools.ProxyConfig{
		InterceptBuiltins: true,
		PluginTools:       []tools.PluginToolSpec{{Plugin: "notify", Expose: []string{"send"}}},
	})

	require.NoError(t, err)
	require.Len(t, providers, 2, "expected one built-ins provider plus one plugin adapter")

	// The second provider is the plugin adapter; verify it lists the prefixed tool name.
	defs, listErr := providers[1].ListTools(context.Background())
	require.NoError(t, listErr)
	require.Len(t, defs, 1)
	assert.Equal(t, "notify_send", defs[0].Name)
}

// TestBuildToolProxyFactory_PluginToolsUnknownOperationFails verifies that referencing
// an operation the provider does not know returns an error (wrapped from
// PluginToolAdapter's ErrUnknownOperation).
func TestBuildToolProxyFactory_PluginToolsUnknownOperationFails(t *testing.T) {
	opProvider := mocks.NewMockOperationProvider()
	// no operations registered

	factory := buildToolProxyFactory(mocks.NewMockCommandExecutor(), opProvider)

	_, err := factory(tools.ProxyConfig{
		PluginTools: []tools.PluginToolSpec{{Plugin: "notify", Expose: []string{"send"}}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "notify")
}

// TestMcpProxyConfigToApp_PreservesPluginTools verifies the domain→application conversion
// keeps every PluginToolExpose entry intact and the toggle fields are mapped 1:1.
func TestMcpProxyConfigToApp_PreservesPluginTools(t *testing.T) {
	src := &workflow.MCPProxyConfig{
		Enable:            true,
		InterceptBuiltins: true,
		PluginTools: []workflow.PluginToolExpose{
			{Plugin: "notify", Expose: []string{"send", "dismiss"}},
			{Plugin: "db", Expose: []string{"query"}},
		},
	}

	got := mcpProxyConfigToApp(src)

	assert.True(t, got.Enable)
	assert.True(t, got.InterceptBuiltins)
	require.Len(t, got.PluginTools, 2)
	assert.Equal(t, "notify", got.PluginTools[0].Plugin)
	assert.Equal(t, []string{"send", "dismiss"}, got.PluginTools[0].Expose)
	assert.Equal(t, "db", got.PluginTools[1].Plugin)
	assert.Equal(t, []string{"query"}, got.PluginTools[1].Expose)
}

const (
	proxyPrompt       = "private-prompt"
	proxyRole         = "private-role"
	proxyArg          = "private-argument"
	proxyResult       = "private-result"
	proxyCredential   = "private-credential"
	proxyPlugin       = "test_mail"
	proxyConfigCanary = "private-config"
)

func assertProxyConfidential(t *testing.T, logger *mocks.MockLogger, err error) {
	t.Helper()
	diagnostics := fmt.Sprint(logger.GetMessages(), err)
	for _, secret := range []string{proxyPrompt, proxyRole, proxyArg, proxyResult, proxyCredential, proxyConfigCanary, fmt.Sprintf("%+v", proxyTestStep().MCPProxy)} {
		assert.NotContains(t, diagnostics, secret, "sensitive value appeared in diagnostics: %s", secret)
	}
}

func proxyTestStep() *workflow.Step {
	return &workflow.Step{
		Name: "ask", Type: workflow.StepTypeAgent, OnSuccess: "done",
		Agent: &workflow.AgentConfig{
			Provider: openAICompatibleProviderName, Prompt: proxyPrompt, SystemPrompt: proxyRole,
			Options: map[string]any{"api_key": proxyCredential},
		},
		MCPProxy: &workflow.MCPProxyConfig{Enable: true, PluginTools: []workflow.PluginToolExpose{{Plugin: proxyPlugin, Expose: []string{"send"}}}},
	}
}

type trackedProxyTool struct {
	ports.ToolProvider
	closes   int
	closeErr error
}

func (p *trackedProxyTool) Close(ctx context.Context) error {
	p.closes++
	return errors.Join(p.ToolProvider.Close(ctx), p.closeErr)
}

func proxyTestOperations(t *testing.T) *mocks.MockOperationProvider {
	t.Helper()
	ops := mocks.NewMockOperationProvider()
	for _, name := range []string{"send", "hidden"} {
		ops.AddOperation(&pluginmodel.OperationSchema{PluginName: proxyPlugin, Name: name})
	}
	ops.SetExecuteFunc(func(_ context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
		assert.Equal(t, proxyPlugin+".send", name)
		assert.Equal(t, proxyArg, inputs["message"])
		return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"reply": proxyResult}}, nil
	})
	return ops
}

func proxyTestService(t *testing.T, logger ports.Logger, tracked ...*trackedProxyTool) *tools.ProxyService {
	t.Helper()
	factory := buildToolProxyFactory(mocks.NewMockCommandExecutor(), proxyTestOperations(t))
	return tools.NewProxyService(nil, mocks.NewMockTracer(), logger, func(cfg tools.ProxyConfig) ([]ports.ToolProvider, error) {
		providers, err := factory(cfg)
		if err != nil {
			return nil, err
		}
		require.Len(t, providers, 1)
		require.NotEmpty(t, tracked)
		tool := tracked[0]
		tracked = tracked[1:]
		tool.ToolProvider = providers[0]
		return []ports.ToolProvider{tool}, nil
	})
}

func checkProxyTools(t *testing.T, ctx context.Context, router ports.ToolRouter) {
	t.Helper()
	require.NotNil(t, router)
	defs, err := router.ListTools(ctx)
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(t, proxyPlugin+"_send", defs[0].Name)
	result, err := router.CallTool(ctx, defs[0].Name, map[string]any{"message": proxyArg})
	require.NoError(t, err)
	require.Len(t, result.Content, 1)
	assert.Contains(t, result.Content[0].Text, proxyResult)
}

type decoratedTestRouter struct {
	ports.ToolRouter
	calls int
}

func (r *decoratedTestRouter) CallTool(ctx context.Context, name string, args map[string]any) (*ports.ToolResult, error) {
	r.calls++
	return r.ToolRouter.CallTool(ctx, name, args)
}

func TestStartToolProxyImpl_BindsRequestScopedHTTPRouter(t *testing.T) {
	ctx := t.Context()
	logger := mocks.NewMockLogger()
	original := &routerCapturingProvider{}
	var decorated *decoratedTestRouter
	rec := &fakeRecorder{}
	var decoratedRuns []string
	var delegated int
	decorator := func(runID string, router ports.ToolRouter, cleanup func() error) (ports.ToolRouter, func() error) {
		decoratedRuns = append(decoratedRuns, runID)
		checkProxyTools(t, ctx, router)
		require.Len(t, rec.events, 2)
		assert.Equal(t, runID, rec.events[0].RunID)
		decorated = &decoratedTestRouter{ToolRouter: router}
		return decorated, func() error {
			delegated++
			return cleanup()
		}
	}
	setup := NewExecutionSetup(mocks.NewMockWorkflowRepository(), mocks.NewMockStateStore(), mocks.NewMockCommandExecutor(), logger,
		WithToolProxy(mocks.NewMockCLIExecutor()), WithTracer(mocks.NewMockTracer()), WithPluginProviders(PluginProviders{Operations: proxyTestOperations(t)}), WithRecorder(rec), WithHTTPToolRouterDecorator(decorator))
	services, err := setup.Build(ctx)
	require.NoError(t, err)
	t.Cleanup(services.Cleanup)
	require.NotNil(t, services.ExecService.toolProxy)
	manager := services.ExecService.conversationMgr.(*ConversationManager)
	require.Same(t, services.ExecService.toolProxy, manager.toolProxy)
	step := proxyTestStep()
	first, second := &trackedProxyTool{}, &trackedProxyTool{}
	proxy := proxyTestService(t, logger, first, second)
	firstRec, secondRec := &fakeRecorder{}, &fakeRecorder{}
	firstProvider, firstCleanup, err := startToolProxyImpl(ctx, proxy, logger, step, map[string]any{}, openAICompatibleProviderName, original, firstRec, "first")
	require.NoError(t, err)
	require.NotNil(t, firstCleanup)
	secondProvider, secondCleanup, err := startToolProxyImpl(ctx, proxy, logger, step, map[string]any{}, openAICompatibleProviderName, original, secondRec, "second")
	require.NoError(t, err)
	require.NotNil(t, secondCleanup)
	firstRouter := firstProvider.(*routerCapturingProvider).captured
	secondRouter := secondProvider.(*routerCapturingProvider).captured
	require.NotSame(t, firstRouter, secondRouter)
	checkProxyTools(t, ctx, firstRouter)
	assert.NoError(t, firstCleanup())
	assert.Equal(t, 1, first.closes)
	assert.Zero(t, second.closes)
	checkProxyTools(t, ctx, secondRouter)
	assert.NoError(t, secondCleanup())
	require.Len(t, firstRec.events, 2)
	require.Len(t, secondRec.events, 2)
	assert.Equal(t, "first", firstRec.events[0].RunID)
	assert.Equal(t, "second", secondRec.events[0].RunID)
	assert.Equal(t, 1, second.closes)
	assert.Equal(t, 1, first.closes)
	opts := map[string]any{}
	provider, cleanup, err := services.ExecService.startToolProxy(ctx, step, opts, openAICompatibleProviderName, original, workflow.NewExecutionContext("decorated-run", "test"))
	require.NoError(t, err)
	require.NotNil(t, cleanup)
	bound := provider.(*routerCapturingProvider)
	assert.NotSame(t, original, bound)
	assert.Nil(t, original.captured)
	assert.Equal(t, map[string]any{workflow.MCPProxyConfigKey: step.MCPProxy}, opts)
	assert.Equal(t, []string{"decorated-run"}, decoratedRuns)
	checkProxyTools(t, ctx, bound.captured)
	if assert.NotNil(t, decorated) {
		assert.Same(t, decorated, bound.captured)
		assert.Equal(t, 1, decorated.calls)
	}
	assert.NoError(t, cleanup())
	assert.Equal(t, 1, delegated)
}

func TestStartToolProxyImpl_DisabledProxyLeavesProviderUnbound(t *testing.T) {
	logger := mocks.NewMockLogger()
	tool := &trackedProxyTool{}
	proxy := proxyTestService(t, logger, tool)
	original := &routerCapturingProvider{}
	step := proxyTestStep()
	prior, release, err := startToolProxyImpl(t.Context(), proxy, logger, step, map[string]any{}, openAICompatibleProviderName, original, nil, "prior")
	require.NoError(t, err)
	require.NotNil(t, release)
	t.Cleanup(func() { assert.NoError(t, release()) })
	require.NotSame(t, original, prior)
	for _, tc := range []struct {
		name    string
		service *tools.ProxyService
		cfg     *workflow.MCPProxyConfig
	}{
		{"nil_proxy", nil, step.MCPProxy},
		{"nil_config", proxy, nil},
		{"disabled", proxy, &workflow.MCPProxyConfig{InterceptBuiltins: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"model": "test"}
			provider, cleanup, err := startToolProxyImpl(t.Context(), tc.service, logger, &workflow.Step{MCPProxy: tc.cfg}, opts, openAICompatibleProviderName, original, nil, "next")
			require.NoError(t, err)
			require.Same(t, original, provider)
			assert.Nil(t, original.captured)
			require.NotNil(t, cleanup)
			assert.NoError(t, cleanup())
			assert.Zero(t, tool.closes)
			assert.Equal(t, map[string]any{"model": "test"}, opts)
		})
	}
	checkProxyTools(t, t.Context(), prior.(*routerCapturingProvider).captured)
}

func TestStartToolProxyImpl_StdioReturnsOriginalProvider(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("configured_tools_%t", enabled), func(t *testing.T) {
			cli := mocks.NewMockCLIExecutor()
			proc := mocks.NewMockCLIProcess()
			proc.Close()
			cli.StartFunc = func(context.Context, string, ...string) (ports.CLIProcess, error) { return proc, nil }
			logger := mocks.NewMockLogger()
			proxy := tools.NewProxyService(cli, nil, logger, nil)
			step := proxyTestStep()
			if !enabled {
				step.MCPProxy = &workflow.MCPProxyConfig{Enable: true}
			}
			original := &routerCapturingProvider{AgentProvider: mocks.NewMockAgentProvider("claude")}
			opts := map[string]any{"model": "test", "temperature": 0.4}
			provider, cleanup, err := startToolProxyImpl(t.Context(), proxy, logger, step, opts, "claude", original, nil, "run")
			require.NoError(t, err)
			require.NotNil(t, cleanup)
			require.Same(t, original, provider)
			assert.Equal(t, "claude", provider.Name())
			assert.Nil(t, original.captured)
			expected := map[string]any{"model": "test", "temperature": 0.4, workflow.MCPProxyConfigKey: step.MCPProxy}
			var path string
			if enabled {
				calls := cli.GetStartCalls()
				require.Len(t, calls, 1)
				require.Len(t, calls[0].Args, 2)
				path = strings.TrimPrefix(calls[0].Args[1], "--config=")
				require.FileExists(t, path)
				expected[workflow.MCPProxyConfigPathKey] = path
			} else {
				assert.Empty(t, cli.GetStartCalls())
			}
			assert.Equal(t, expected, opts)
			assert.Empty(t, proc.GetSignals())
			assert.NoError(t, cleanup())
			if enabled {
				assert.NoFileExists(t, path)
				assert.Equal(t, []os.Signal{os.Interrupt}, proc.GetSignals())
			} else {
				assert.Empty(t, proc.GetSignals())
			}
		})
	}
}

func TestStartToolProxyImpl_StartupFailuresPreserveCauses(t *testing.T) {
	cause := errors.New("startup denied")
	for _, tc := range []struct {
		name, provider, wrapper string
		http                    bool
	}{
		{"http", openAICompatibleProviderName, "start tool proxy (http): proxy provider factory: startup denied", true},
		{"stdio", "claude", "start tool proxy: failed to spawn awf mcp-serve: startup denied", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := mocks.NewMockLogger()
			cli := mocks.NewMockCLIExecutor()
			proc := mocks.NewMockCLIProcess()
			proc.Close()
			cli.StartFunc = func(context.Context, string, ...string) (ports.CLIProcess, error) { return proc, cause }
			tool := &trackedProxyTool{ToolProvider: fakeToolProvider{}}
			factoryCalls := 0
			proxy := tools.NewProxyService(cli, nil, logger, func(tools.ProxyConfig) ([]ports.ToolProvider, error) {
				factoryCalls++
				return []ports.ToolProvider{tool}, cause
			})
			original := &routerCapturingProvider{}
			opts := map[string]any{"api_key": proxyCredential}
			provider, cleanup, err := startToolProxyImpl(t.Context(), proxy, logger, proxyTestStep(), opts, tc.provider, original, nil, "run")
			require.EqualError(t, err, tc.wrapper)
			assert.ErrorIs(t, err, cause)
			assert.Same(t, original, provider)
			assert.Nil(t, original.captured)
			assert.Equal(t, map[string]any{"api_key": proxyCredential}, opts)
			require.NotNil(t, cleanup)
			assert.NoError(t, cleanup())
			assert.Zero(t, tool.closes)
			assert.Empty(t, proc.GetSignals())
			if tc.http {
				assert.Equal(t, 1, factoryCalls)
				assert.Empty(t, cli.GetStartCalls())
			} else {
				assert.Zero(t, factoryCalls)
				calls := cli.GetStartCalls()
				require.Len(t, calls, 1)
				require.Len(t, calls[0].Args, 2)
				assert.NoFileExists(t, strings.TrimPrefix(calls[0].Args[1], "--config="))
			}
			assert.Empty(t, logger.GetMessagesByLevel("WARN"))
			assertProxyConfidential(t, logger, err)
		})
	}
}

func TestStartToolProxyImpl_HTTPBindingFallbacksPreserveProviderAndCleanup(t *testing.T) {
	for _, name := range []string{"nil_router", "unsupported_binder"} {
		t.Run(name, func(t *testing.T) {
			logger := mocks.NewMockLogger()
			tool := &trackedProxyTool{}
			proxy := proxyTestService(t, logger, tool)
			var cleanupCalls int
			proxy.WrapHTTPCleanup = func(cleanup func() error) func() error {
				return func() error {
					cleanupCalls++
					return cleanup()
				}
			}
			proxy.SetHTTPToolRouterDecorator(func(_ string, router ports.ToolRouter, cleanup func() error) (ports.ToolRouter, func() error) {
				t.Fatal("fallback must bypass the router decorator")
				return router, cleanup
			})
			step := proxyTestStep()
			var original ports.AgentProvider = mocks.NewMockAgentProvider(openAICompatibleProviderName)
			if name == "nil_router" {
				step.MCPProxy = &workflow.MCPProxyConfig{Enable: true}
				original = &routerCapturingProvider{AgentProvider: original}
			}
			opts := map[string]any{"api_key": proxyCredential}
			provider, cleanup, err := startToolProxyImpl(t.Context(), proxy, logger, step, opts, openAICompatibleProviderName, original, nil, "run")
			require.NoError(t, err)
			assert.Same(t, original, provider)
			assert.Equal(t, map[string]any{"api_key": proxyCredential, workflow.MCPProxyConfigKey: step.MCPProxy}, opts)
			require.NotNil(t, cleanup)
			assert.Zero(t, tool.closes)
			assert.Zero(t, cleanupCalls)
			assert.NoError(t, cleanup())
			assert.Equal(t, 1, cleanupCalls)
			warnings := logger.GetMessagesByLevel("WARN")
			if name == "nil_router" {
				assert.Empty(t, warnings)
				assert.Nil(t, tool.ToolProvider)
				assert.Nil(t, original.(*routerCapturingProvider).captured)
				assert.Zero(t, tool.closes)
			} else {
				assert.Equal(t, 1, tool.closes)
				require.Len(t, warnings, 1)
				assert.Equal(t, "openai_compatible provider does not implement toolRouterBinder; tool routing disabled", warnings[0].Msg)
				assert.Equal(t, []any{"step", step.Name}, warnings[0].Fields)
				defs, listErr := tool.ListTools(t.Context())
				require.NoError(t, listErr)
				require.Len(t, defs, 1)
				assert.Equal(t, proxyPlugin+"_send", defs[0].Name)
			}
			assertProxyConfidential(t, logger, err)
		})
	}
}
