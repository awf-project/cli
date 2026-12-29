package pluginmgr

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingAgentEvaluator struct {
	mu      sync.Mutex
	calls   int
	request ports.AgentEvaluationRequest
	result  *ports.AgentEvaluationResult
	err     error
}

func (e *recordingAgentEvaluator) Evaluate(
	_ context.Context,
	request ports.AgentEvaluationRequest,
) (*ports.AgentEvaluationResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.request = request
	return e.result, e.err
}

func (e *recordingAgentEvaluator) snapshot() (int, ports.AgentEvaluationRequest) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.request
}

type fixedEvaluationScopeVerifier struct {
	caller string
	scope  pluginmodel.DelegationScopeID
	valid  bool
}

func (v *fixedEvaluationScopeVerifier) VerifyPluginEvaluationScope(
	caller string,
	scope pluginmodel.DelegationScopeID,
) bool {
	v.caller = caller
	v.scope = scope
	return v.valid
}

func TestHostAgentServiceBindsCallerAndScope(t *testing.T) {
	const (
		caller         = "canonical.plugin"
		scope          = "host-issued-scope"
		promptSentinel = "private-prompt-sentinel"
		causeSentinel  = "provider-stderr-credential-sentinel"
	)

	t.Run("authorized request sanitizes options and maps the result", func(t *testing.T) {
		verifier := &fixedEvaluationScopeVerifier{valid: true}
		evaluator := &recordingAgentEvaluator{result: &ports.AgentEvaluationResult{
			Output:          "accepted",
			Response:        map[string]any{"score": 9, "passed": true},
			Provider:        "claude",
			Model:           "sonnet",
			Tokens:          42,
			TokensEstimated: true,
		}}
		service := newHostAgentService(caller, verifier, evaluator, func(plugin string) bool {
			return plugin == caller
		})

		response, err := service.EvaluateAgent(context.Background(), &pluginv1.EvaluateAgentRequest{
			Prompt:            promptSentinel,
			DelegationScopeId: scope,
			OptionsJson:       []byte(`{"provider":"gemini","model":"flash"}`),
		})

		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Equal(t, caller, verifier.caller)
		assert.Equal(t, pluginmodel.DelegationScopeID(scope), verifier.scope)
		calls, request := evaluator.snapshot()
		assert.Equal(t, 1, calls)
		assert.Equal(t, promptSentinel, request.Prompt)
		assert.Equal(t, "gemini", request.Provider)
		assert.Equal(t, map[string]any{"model": "flash"}, request.Options)
		assert.Equal(t, "accepted", response.GetOutput())
		assert.JSONEq(t, `{"score":9,"passed":true}`, string(response.GetResponseJson()))
		assert.Equal(t, "claude", response.GetProvider())
		assert.Equal(t, "sonnet", response.GetModel())
		assert.EqualValues(t, 42, response.GetTokens())
		assert.True(t, response.GetTokensEstimated())
		assert.Empty(t, response.GetErrorCode())
	})

	t.Run("scope and permission failures deny before evaluation", func(t *testing.T) {
		tests := []struct {
			name    string
			request *pluginv1.EvaluateAgentRequest
			allowed bool
			scopeOK bool
		}{
			{name: "nil request", allowed: true, scopeOK: true},
			{name: "missing scope", request: &pluginv1.EvaluateAgentRequest{Prompt: promptSentinel}, allowed: true, scopeOK: true},
			{name: "invalid scope", request: &pluginv1.EvaluateAgentRequest{Prompt: promptSentinel, DelegationScopeId: scope}, allowed: true},
			{name: "plugin not allowed", request: &pluginv1.EvaluateAgentRequest{Prompt: promptSentinel, DelegationScopeId: scope}, scopeOK: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				evaluator := &recordingAgentEvaluator{}
				service := newHostAgentService(caller, &fixedEvaluationScopeVerifier{valid: tt.scopeOK}, evaluator, func(string) bool {
					return tt.allowed
				})

				response, err := service.EvaluateAgent(context.Background(), tt.request)

				require.NoError(t, err)
				require.NotNil(t, response)
				assert.Equal(t, string(sdk.AgentEvaluationErrorCodeScopeInvalid), response.GetErrorCode())
				assert.Equal(t, "agent evaluation scope is unavailable", response.GetErrorMessage())
				calls, _ := evaluator.snapshot()
				assert.Zero(t, calls)
				assert.NotContains(t, response.String(), promptSentinel)
			})
		}
	})

	t.Run("invalid SDK options are rejected before evaluation", func(t *testing.T) {
		options := [][]byte{
			[]byte(`{`),
			[]byte(`{"provider":""}`),
			[]byte(`{"provider":7}`),
			[]byte(`{"model":" "}`),
			[]byte(`{"temperature":0.2}`),
		}
		for _, raw := range options {
			evaluator := &recordingAgentEvaluator{}
			service := newHostAgentService(caller, &fixedEvaluationScopeVerifier{valid: true}, evaluator, func(string) bool { return true })
			response, err := service.EvaluateAgent(context.Background(), &pluginv1.EvaluateAgentRequest{
				Prompt: promptSentinel, DelegationScopeId: scope, OptionsJson: raw,
			})

			require.NoError(t, err)
			require.NotNil(t, response)
			assert.Equal(t, string(sdk.AgentEvaluationErrorCodeInvalidRequest), response.GetErrorCode())
			assert.Equal(t, "agent evaluation request is invalid", response.GetErrorMessage())
			calls, _ := evaluator.snapshot()
			assert.Zero(t, calls)
		}
	})

	t.Run("provider and context failures use fixed redacted mappings", func(t *testing.T) {
		tests := []struct {
			name    string
			err     error
			code    sdk.AgentEvaluationErrorCode
			message string
		}{
			{name: "invalid request", err: ports.ErrAgentEvaluationInvalidRequest, code: sdk.AgentEvaluationErrorCodeInvalidRequest, message: "agent evaluation request is invalid"},
			{name: "provider missing", err: ports.ErrAgentEvaluationProviderNotFound, code: sdk.AgentEvaluationErrorCodeProviderNotFound, message: "agent evaluation provider was not found"},
			{name: "provider failed", err: errors.Join(ports.ErrAgentEvaluationProviderFailed, errors.New(causeSentinel)), code: sdk.AgentEvaluationErrorCodeProviderFailed, message: "agent evaluation provider failed"},
			{name: "canceled", err: context.Canceled, code: sdk.AgentEvaluationErrorCodeCanceled, message: "agent evaluation was canceled"},
			{name: "deadline", err: context.DeadlineExceeded, code: sdk.AgentEvaluationErrorCodeDeadlineExceeded, message: "agent evaluation deadline was exceeded"},
			{name: "unavailable", err: errors.New(causeSentinel), code: sdk.AgentEvaluationErrorCodeUnavailable, message: "agent evaluation is unavailable"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				service := newHostAgentService(caller, &fixedEvaluationScopeVerifier{valid: true}, &recordingAgentEvaluator{err: tt.err}, func(string) bool { return true })
				response, err := service.EvaluateAgent(context.Background(), &pluginv1.EvaluateAgentRequest{
					Prompt: promptSentinel, DelegationScopeId: scope,
				})

				require.NoError(t, err)
				require.NotNil(t, response)
				assert.Equal(t, string(tt.code), response.GetErrorCode())
				assert.Equal(t, tt.message, response.GetErrorMessage())
				assert.NotContains(t, response.String(), promptSentinel)
				assert.NotContains(t, response.String(), causeSentinel)
			})
		}
	})
}
