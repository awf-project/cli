package application

import (
	"context"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
)

// toolFreeEvaluator is an explicit provider opt-in. Ordinary agent execution may expose tools.
type toolFreeEvaluator interface {
	ExecuteEvaluation(context.Context, string, string) (*workflow.AgentResult, error)
}

type agentEvaluator struct {
	registry        ports.AgentRegistry
	defaultProvider string
}

func NewAgentEvaluator(registry ports.AgentRegistry, defaultProvider string) ports.AgentEvaluator {
	return &agentEvaluator{
		registry:        registry,
		defaultProvider: defaultProvider,
	}
}

func (e *agentEvaluator) Evaluate(
	ctx context.Context,
	request ports.AgentEvaluationRequest,
) (*ports.AgentEvaluationResult, error) {
	if request.Prompt == "" {
		return nil, ports.ErrAgentEvaluationInvalidRequest
	}

	providerName := request.Provider
	if providerName == "" {
		providerName = e.defaultProvider
	}
	if e.registry == nil || providerName == "" {
		return nil, ports.ErrAgentEvaluationProviderNotFound
	}

	providerName, aliasOptions := resolveAgentAlias(e.registry, providerName)
	provider, err := e.registry.Get(providerName)
	if err != nil || provider == nil {
		return nil, ports.ErrAgentEvaluationProviderNotFound
	}

	evaluator, ok := provider.(toolFreeEvaluator)
	if !ok {
		return nil, ports.ErrAgentEvaluationProviderFailed
	}
	var model string
	if configured, ok := mergeAliasOptions(aliasOptions, request.Options)["model"].(string); ok {
		model = configured
	}
	providerResult, err := evaluator.ExecuteEvaluation(ctx, request.Prompt, model)
	if err != nil {
		return nil, newAgentEvaluationProviderError(err)
	}
	if providerResult == nil {
		return nil, ports.ErrAgentEvaluationProviderFailed
	}
	if providerResult.Error != nil {
		return nil, newAgentEvaluationProviderError(providerResult.Error)
	}

	return &ports.AgentEvaluationResult{
		Output:          providerResult.Output,
		Response:        providerResult.Response,
		Provider:        providerResult.Provider,
		Model:           providerResult.Model,
		Tokens:          providerResult.Tokens,
		TokensEstimated: providerResult.TokensEstimated,
	}, nil
}

type agentEvaluationProviderError struct {
	cause error
}

func newAgentEvaluationProviderError(cause error) error {
	return &agentEvaluationProviderError{cause: cause}
}

func (*agentEvaluationProviderError) Error() string {
	return ports.ErrAgentEvaluationProviderFailed.Error()
}

func (e *agentEvaluationProviderError) Unwrap() []error {
	return []error{ports.ErrAgentEvaluationProviderFailed, e.cause}
}

var _ interface{ Unwrap() []error } = (*agentEvaluationProviderError)(nil)
