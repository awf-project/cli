package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

type hostAgentService struct {
	pluginv1.UnimplementedHostAgentServiceServer

	caller    string
	verifier  ports.PluginEvaluationScopeVerifier
	evaluator ports.AgentEvaluator
	allowed   func(string) bool
}

// dynamicHostAgentService keeps the broker registration stable while execution
// setup installs the evaluator dependencies onto the already-live RPC manager.
type dynamicHostAgentService struct {
	pluginv1.UnimplementedHostAgentServiceServer

	caller  string
	manager *RPCPluginManager
}

func (s *dynamicHostAgentService) EvaluateAgent(
	ctx context.Context,
	request *pluginv1.EvaluateAgentRequest,
) (*pluginv1.EvaluateAgentResponse, error) {
	s.manager.mu.RLock()
	evaluator := s.manager.agentEvaluator
	verifier := s.manager.evaluationVerifier
	allowed := s.manager.evaluationAllowed
	s.manager.mu.RUnlock()
	if evaluator == nil || verifier == nil || allowed == nil {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeUnavailable), nil
	}
	return newHostAgentService(s.caller, verifier, evaluator, allowed).EvaluateAgent(ctx, request)
}

func newHostAgentService(
	caller string,
	verifier ports.PluginEvaluationScopeVerifier,
	evaluator ports.AgentEvaluator,
	allowed func(string) bool,
) *hostAgentService {
	return &hostAgentService{
		caller:    caller,
		verifier:  verifier,
		evaluator: evaluator,
		allowed:   allowed,
	}
}

func (s *hostAgentService) EvaluateAgent(
	ctx context.Context,
	request *pluginv1.EvaluateAgentRequest,
) (*pluginv1.EvaluateAgentResponse, error) {
	if request == nil || request.GetDelegationScopeId() == "" || s.allowed == nil || !s.allowed(s.caller) ||
		s.verifier == nil || !s.verifier.VerifyPluginEvaluationScope(
		s.caller,
		pluginmodel.DelegationScopeID(request.GetDelegationScopeId()),
	) {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeScopeInvalid), nil
	}

	evaluationRequest, err := decodeAgentEvaluationRequest(request)
	if err != nil {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeInvalidRequest), nil
	}
	if s.evaluator == nil {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeUnavailable), nil
	}

	result, err := s.evaluator.Evaluate(ctx, evaluationRequest)
	if err != nil {
		return agentEvaluationFailure(agentEvaluationErrorCode(err)), nil
	}
	if result == nil {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeUnavailable), nil
	}
	responseJSON, err := json.Marshal(result.Response)
	if err != nil {
		return agentEvaluationFailure(sdk.AgentEvaluationErrorCodeUnavailable), nil
	}
	return &pluginv1.EvaluateAgentResponse{
		Output:          result.Output,
		ResponseJson:    responseJSON,
		Provider:        result.Provider,
		Model:           result.Model,
		Tokens:          int64(result.Tokens),
		TokensEstimated: result.TokensEstimated,
	}, nil
}

func decodeAgentEvaluationRequest(request *pluginv1.EvaluateAgentRequest) (ports.AgentEvaluationRequest, error) {
	options := make(map[string]any)
	if len(request.GetOptionsJson()) > 0 {
		if err := json.Unmarshal(request.GetOptionsJson(), &options); err != nil {
			return ports.AgentEvaluationRequest{}, ports.ErrAgentEvaluationInvalidRequest
		}
	}

	result := ports.AgentEvaluationRequest{Prompt: request.GetPrompt(), Options: make(map[string]any)}
	for key, value := range options {
		if key != "provider" && key != "model" {
			return ports.AgentEvaluationRequest{}, ports.ErrAgentEvaluationInvalidRequest
		}
		text, ok := value.(string)
		if !ok || text == "" || text != strings.TrimSpace(text) {
			return ports.AgentEvaluationRequest{}, ports.ErrAgentEvaluationInvalidRequest
		}
		if key == "provider" {
			result.Provider = text
		} else {
			result.Options[key] = text
		}
	}
	return result, nil
}

func agentEvaluationErrorCode(err error) sdk.AgentEvaluationErrorCode {
	switch {
	case errors.Is(err, context.Canceled):
		return sdk.AgentEvaluationErrorCodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return sdk.AgentEvaluationErrorCodeDeadlineExceeded
	case errors.Is(err, ports.ErrAgentEvaluationInvalidRequest):
		return sdk.AgentEvaluationErrorCodeInvalidRequest
	case errors.Is(err, ports.ErrAgentEvaluationProviderNotFound):
		return sdk.AgentEvaluationErrorCodeProviderNotFound
	case errors.Is(err, ports.ErrAgentEvaluationProviderFailed):
		return sdk.AgentEvaluationErrorCodeProviderFailed
	default:
		return sdk.AgentEvaluationErrorCodeUnavailable
	}
}

func agentEvaluationFailure(code sdk.AgentEvaluationErrorCode) *pluginv1.EvaluateAgentResponse {
	messages := map[sdk.AgentEvaluationErrorCode]string{
		sdk.AgentEvaluationErrorCodeScopeInvalid:     "agent evaluation scope is unavailable",
		sdk.AgentEvaluationErrorCodeInvalidRequest:   "agent evaluation request is invalid",
		sdk.AgentEvaluationErrorCodeProviderNotFound: "agent evaluation provider was not found",
		sdk.AgentEvaluationErrorCodeProviderFailed:   "agent evaluation provider failed",
		sdk.AgentEvaluationErrorCodeCanceled:         "agent evaluation was canceled",
		sdk.AgentEvaluationErrorCodeDeadlineExceeded: "agent evaluation deadline was exceeded",
		sdk.AgentEvaluationErrorCodeUnavailable:      "agent evaluation is unavailable",
	}
	message, ok := messages[code]
	if !ok {
		code = sdk.AgentEvaluationErrorCodeUnavailable
		message = messages[code]
	}
	return &pluginv1.EvaluateAgentResponse{ErrorCode: string(code), ErrorMessage: message}
}

var (
	_ pluginv1.HostAgentServiceServer = (*hostAgentService)(nil)
	_ pluginv1.HostAgentServiceServer = (*dynamicHostAgentService)(nil)
)
