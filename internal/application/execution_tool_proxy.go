package application

import (
	"context"
	"fmt"

	"github.com/awf-project/cli/internal/application/tools"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/httpx"
)

const openAICompatibleProviderName = "openai_compatible"

// toolRouterBinder returns an execution-local provider with the supplied HTTP router.
type toolRouterBinder interface {
	BindToolRouter(r ports.ToolRouter) ports.AgentProvider
}

// startToolProxy returns the provider to invoke and the cleanup to run after execution.
func (s *ExecutionService) startToolProxy(
	ctx context.Context,
	step *workflow.Step,
	opts map[string]any,
	resolvedProvider string,
	provider ports.AgentProvider,
	execCtx *workflow.ExecutionContext,
) (ports.AgentProvider, func() error, error) {
	// F106 FR-008: capture in-process (HTTP router) tool calls with fidelity:"router",
	// correlated to this run. recorderFor(ctx) routes sub-workflow tool calls to the
	// child transcript; execCtx.WorkflowID is the unified run id.
	return startToolProxyImpl(ctx, s.toolProxy, s.logger, step, opts, resolvedProvider, provider, s.recorderFor(ctx), execCtx.WorkflowID)
}

func startConversationToolProxy(
	ctx context.Context,
	proxy *tools.ProxyService,
	logger ports.Logger,
	step *workflow.Step,
	opts map[string]any,
	resolvedProvider string,
	provider ports.AgentProvider,
	recorder ports.Recorder,
	runID string,
) (ports.AgentProvider, func() error, error) {
	return startToolProxyImpl(ctx, proxy, logger, step, opts, resolvedProvider, provider, recorder, runID)
}

func startToolProxyImpl(
	ctx context.Context,
	proxy *tools.ProxyService,
	logger ports.Logger,
	step *workflow.Step,
	opts map[string]any,
	resolvedProvider string,
	provider ports.AgentProvider,
	recorder ports.Recorder,
	runID string,
) (ports.AgentProvider, func() error, error) {
	noop := func() error { return nil }
	if proxy == nil || step.MCPProxy == nil || !step.MCPProxy.Enable {
		return provider, noop, nil
	}

	cfg := mcpProxyConfigToApp(step.MCPProxy)

	// OpenAI Compatible uses an in-process ToolRouter (HTTP path) instead of the stdio subprocess.
	if resolvedProvider == openAICompatibleProviderName {
		router, routerCleanup, startErr := proxy.StartForHTTP(ctx, cfg)
		if startErr != nil {
			return provider, noop, fmt.Errorf("start tool proxy (http): %w", startErr)
		}
		if router != nil {
			// Record tool calls against this run before decorating the router.
			router.SetRecorder(recorder)
			router.SetRunID(runID)
			binder, ok := provider.(toolRouterBinder)
			if ok {
				var decorated ports.ToolRouter
				decorated, routerCleanup = proxy.DecorateHTTPToolRouter(runID, router, routerCleanup)
				provider = binder.BindToolRouter(decorated)
			} else {
				logger.Warn("openai_compatible provider does not implement toolRouterBinder; tool routing disabled",
					"step", step.Name)
			}
		}
		opts[workflow.MCPProxyConfigKey] = step.MCPProxy
		return provider, routerCleanup, nil
	}

	// Stdio path for all other providers (Claude, Gemini, Codex, OpenCode).
	mcpConfigPath, proxyCleanup, startErr := proxy.StartForStdio(ctx, cfg)
	if startErr != nil {
		return provider, noop, fmt.Errorf("start tool proxy: %w", startErr)
	}

	opts[workflow.MCPProxyConfigKey] = step.MCPProxy
	if mcpConfigPath != "" {
		opts[workflow.MCPProxyConfigPathKey] = mcpConfigPath
	}

	return provider, proxyCleanup, nil
}

// Cleanup diagnostics can contain provider payloads. Keep them out of the warning
// and preserve the execution's original result and error.
func cleanupToolProxy(logger ports.Logger, step string, cleanup func() error) {
	if err := cleanup(); err != nil {
		logger.Warn("tool proxy cleanup failed", "step", step, "error", httpx.RedactError(err))
	}
}

func mcpProxyConfigToApp(cfg *workflow.MCPProxyConfig) tools.ProxyConfig {
	pluginTools := make([]tools.PluginToolSpec, len(cfg.PluginTools))
	for i, pt := range cfg.PluginTools {
		pluginTools[i] = tools.PluginToolSpec{
			Plugin: pt.Plugin,
			Expose: pt.Expose,
		}
	}
	return tools.ProxyConfig{
		Enable:            cfg.Enable,
		InterceptBuiltins: cfg.InterceptBuiltins,
		PluginTools:       pluginTools,
	}
}
