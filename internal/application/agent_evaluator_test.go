package application

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type agentEvaluatorTestRegistry struct {
	providers map[string]ports.AgentProvider
	err       error
	lookups   []string
}

func (*agentEvaluatorTestRegistry) Register(ports.AgentProvider) error { return nil }

func (r *agentEvaluatorTestRegistry) Get(name string) (ports.AgentProvider, error) {
	r.lookups = append(r.lookups, name)
	if r.err != nil {
		return nil, r.err
	}
	provider, ok := r.providers[name]
	if !ok {
		return nil, errors.New("provider absent")
	}
	return provider, nil
}

func (r *agentEvaluatorTestRegistry) List() []string {
	names := make([]string, 0, len(r.providers))
	for name := range r.providers {
		names = append(names, name)
	}
	return names
}

func (r *agentEvaluatorTestRegistry) Has(name string) bool {
	_, ok := r.providers[name]
	return ok
}

type agentEvaluatorAliasRegistry struct {
	*agentEvaluatorTestRegistry
}

func (r agentEvaluatorAliasRegistry) ResolveAlias(name string) (string, map[string]any) {
	if name == "judge" {
		return "configured", map[string]any{"model": "alias-model", "unsupported": "ignore"}
	}
	return name, nil
}

type agentEvaluatorTestProvider struct {
	result  *workflow.AgentResult
	err     error
	ctx     context.Context
	prompt  string
	options map[string]any
	stdout  io.Writer
	stderr  io.Writer
}

type agentEvaluatorTestContextKey struct{}

func (p *agentEvaluatorTestProvider) Execute(
	ctx context.Context,
	prompt string,
	options map[string]any,
	stdout io.Writer,
	stderr io.Writer,
) (*workflow.AgentResult, error) {
	p.ctx = ctx
	p.prompt = prompt
	p.options = options
	p.stdout = stdout
	p.stderr = stderr
	return p.result, p.err
}

func (p *agentEvaluatorTestProvider) ExecuteEvaluation(ctx context.Context, prompt, model string) (*workflow.AgentResult, error) {
	options := make(map[string]any, 1)
	if model != "" {
		options["model"] = model
	}
	return p.Execute(ctx, prompt, options, nil, nil)
}

// Expose only the ordinary agent interface to verify that fallback is denied.
type ordinaryAgentProvider struct{ ports.AgentProvider }

func (*agentEvaluatorTestProvider) ExecuteConversation(
	context.Context,
	*workflow.ConversationState,
	string,
	map[string]any,
	io.Writer,
	io.Writer,
) (*workflow.ConversationResult, error) {
	return nil, errors.New("unexpected conversation execution")
}

func (*agentEvaluatorTestProvider) Name() string    { return "test" }
func (*agentEvaluatorTestProvider) Validate() error { return nil }

func TestAgentEvaluatorUsesConfiguredProvider(t *testing.T) {
	const (
		promptCanary = "sensitive prompt"
		outputCanary = "sensitive output"
		causeCanary  = "sensitive provider diagnostics"
	)

	logCore, observedLogs := observer.New(zap.DebugLevel)
	previousLogger := zap.L()
	zap.ReplaceGlobals(zap.New(logCore))
	t.Cleanup(func() { zap.ReplaceGlobals(previousLogger) })

	t.Run("rejects providers without a tool-free mode", func(t *testing.T) {
		provider := &agentEvaluatorTestProvider{}
		registry := &agentEvaluatorTestRegistry{providers: map[string]ports.AgentProvider{
			"ordinary": ordinaryAgentProvider{provider},
		}}
		result, err := NewAgentEvaluator(registry, "ordinary").Evaluate(t.Context(), ports.AgentEvaluationRequest{Prompt: "synthetic"})
		require.ErrorIs(t, err, ports.ErrAgentEvaluationProviderFailed)
		require.Nil(t, result)
		assert.Empty(t, provider.prompt)
	})

	t.Run("uses the configured alias model unless explicitly overridden", func(t *testing.T) {
		provider := &agentEvaluatorTestProvider{result: &workflow.AgentResult{}}
		registry := agentEvaluatorAliasRegistry{&agentEvaluatorTestRegistry{
			providers: map[string]ports.AgentProvider{"configured": provider},
		}}
		evaluator := NewAgentEvaluator(registry, "judge")
		_, err := evaluator.Evaluate(t.Context(), ports.AgentEvaluationRequest{Prompt: "synthetic"})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "alias-model"}, provider.options)
		_, err = evaluator.Evaluate(t.Context(), ports.AgentEvaluationRequest{
			Prompt: "synthetic", Options: map[string]any{"model": "override"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "override"}, provider.options)
	})

	t.Run("requested and default providers map declared result fields", func(t *testing.T) {
		response := map[string]any{"score": 0.75}
		provider := &agentEvaluatorTestProvider{result: &workflow.AgentResult{
			Output: outputCanary, Response: response, Provider: "configured",
			Model: "model-result", Tokens: 17, TokensEstimated: true,
			RawOutput: "raw provider material", DisplayOutput: "display material",
		}}
		registry := &agentEvaluatorTestRegistry{providers: map[string]ports.AgentProvider{
			"requested": provider,
			"default":   provider,
		}}
		evaluator := NewAgentEvaluator(registry, "default")
		ctx := context.WithValue(context.Background(), agentEvaluatorTestContextKey{}, "caller context")

		for _, testCase := range []struct {
			request         ports.AgentEvaluationRequest
			expectedOptions map[string]any
		}{
			{
				request: ports.AgentEvaluationRequest{Prompt: promptCanary, Provider: "requested", Options: map[string]any{
					"model": "model-request", "command": "forbidden", "credential": "forbidden", "tools": "forbidden",
				}},
				expectedOptions: map[string]any{"model": "model-request"},
			},
			{
				request:         ports.AgentEvaluationRequest{Prompt: promptCanary, Options: map[string]any{"model": "model-default"}},
				expectedOptions: map[string]any{"model": "model-default"},
			},
			{
				request:         ports.AgentEvaluationRequest{Prompt: promptCanary},
				expectedOptions: map[string]any{},
			},
		} {
			result, err := evaluator.Evaluate(ctx, testCase.request)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, outputCanary, result.Output)
			assert.Equal(t, response, result.Response)
			assert.Equal(t, "configured", result.Provider)
			assert.Equal(t, "model-result", result.Model)
			assert.Equal(t, 17, result.Tokens)
			assert.True(t, result.TokensEstimated)
			assert.Same(t, ctx, provider.ctx)
			assert.Equal(t, promptCanary, provider.prompt)
			assert.Equal(t, testCase.expectedOptions, provider.options)
			assert.Nil(t, provider.stdout)
			assert.Nil(t, provider.stderr)
		}

		assert.Equal(t, []string{"requested", "default", "default"}, registry.lookups)
	})

	t.Run("empty prompt is invalid", func(t *testing.T) {
		result, err := NewAgentEvaluator(nil, "default").Evaluate(
			context.Background(), ports.AgentEvaluationRequest{},
		)
		assert.Nil(t, result)
		assert.ErrorIs(t, err, ports.ErrAgentEvaluationInvalidRequest)
	})

	t.Run("missing registry or provider returns provider not found", func(t *testing.T) {
		for _, evaluator := range []ports.AgentEvaluator{
			NewAgentEvaluator(nil, "default"),
			NewAgentEvaluator(&agentEvaluatorTestRegistry{err: errors.New(causeCanary)}, "default"),
			NewAgentEvaluator(&agentEvaluatorTestRegistry{}, ""),
		} {
			result, err := evaluator.Evaluate(context.Background(), ports.AgentEvaluationRequest{Prompt: promptCanary})
			assert.Nil(t, result)
			assert.ErrorIs(t, err, ports.ErrAgentEvaluationProviderNotFound)
			if assert.Error(t, err) {
				assert.NotContains(t, err.Error(), causeCanary)
			}
		}
	})

	t.Run("provider execution failure is stable and redacted", func(t *testing.T) {
		provider := &agentEvaluatorTestProvider{err: errors.New(causeCanary)}
		registry := &agentEvaluatorTestRegistry{providers: map[string]ports.AgentProvider{"default": provider}}
		result, err := NewAgentEvaluator(registry, "default").Evaluate(
			context.Background(), ports.AgentEvaluationRequest{Prompt: promptCanary},
		)
		assert.Nil(t, result)
		assert.ErrorIs(t, err, ports.ErrAgentEvaluationProviderFailed)
		if assert.Error(t, err) {
			assert.NotContains(t, err.Error(), causeCanary)
		}
	})

	t.Run("result failure is stable and redacted", func(t *testing.T) {
		provider := &agentEvaluatorTestProvider{result: &workflow.AgentResult{Error: errors.New(causeCanary)}}
		registry := &agentEvaluatorTestRegistry{providers: map[string]ports.AgentProvider{"default": provider}}
		result, err := NewAgentEvaluator(registry, "default").Evaluate(
			context.Background(), ports.AgentEvaluationRequest{Prompt: promptCanary},
		)
		assert.Nil(t, result)
		assert.ErrorIs(t, err, ports.ErrAgentEvaluationProviderFailed)
		if assert.Error(t, err) {
			assert.NotContains(t, err.Error(), causeCanary)
		}
	})

	t.Run("cancellation and deadlines remain discoverable", func(t *testing.T) {
		for _, expectedCause := range []error{context.Canceled, context.DeadlineExceeded} {
			provider := &agentEvaluatorTestProvider{err: expectedCause}
			registry := &agentEvaluatorTestRegistry{providers: map[string]ports.AgentProvider{"default": provider}}
			result, err := NewAgentEvaluator(registry, "default").Evaluate(
				context.Background(), ports.AgentEvaluationRequest{Prompt: promptCanary},
			)
			assert.Nil(t, result)
			assert.ErrorIs(t, err, ports.ErrAgentEvaluationProviderFailed)
			assert.ErrorIs(t, err, expectedCause)
		}
	})

	assert.Empty(t, observedLogs.All(), "agent evaluation must not emit sensitive material to logs")
}
