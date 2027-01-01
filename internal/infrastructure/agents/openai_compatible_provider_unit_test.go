package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAICompatibleProvider_Execute_Success(t *testing.T) {
	tests := []struct {
		name    string
		prompt  string
		options map[string]any
	}{
		{
			name:   "simple prompt with base URL and model",
			prompt: "What is 2+2?",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama3",
			},
		},
		{
			name:   "prompt with temperature option",
			prompt: "test",
			options: map[string]any{
				"base_url":    "http://api.openai.com/v1",
				"model":       "gpt-4",
				"temperature": 0.7,
			},
		},
		{
			name:   "prompt with max_tokens option",
			prompt: "generate text",
			options: map[string]any{
				"base_url":   "https://ollama.example.com/v1",
				"model":      "mistral",
				"max_tokens": 1024,
			},
		},
		{
			name:   "prompt with multiple options",
			prompt: "test",
			options: map[string]any{
				"base_url":    "http://localhost:8000/v1",
				"model":       "model-name",
				"temperature": 0.5,
				"max_tokens":  512,
				"top_p":       0.9,
			},
		},
		{
			name:   "base URL with trailing slash",
			prompt: "test",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1/",
				"model":    "llama",
			},
		},
		{
			name:   "base URL without trailing slash",
			prompt: "test",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)

			// Real implementation must not error and must return AgentResult
			assert.NoError(t, err, "should execute successfully")
			require.NotNil(t, result, "should return AgentResult")
			assert.Equal(t, "openai_compatible", result.Provider)
			assert.NotEmpty(t, result.Output, "should return non-empty output")
			assert.Greater(t, result.Tokens, 0, "should have token count")
			assert.False(t, result.TokensEstimated, "should report actual tokens from API")
			assert.False(t, result.StartedAt.IsZero(), "should have start time")
			assert.False(t, result.CompletedAt.IsZero(), "should have completion time")
			assert.True(t, result.CompletedAt.After(result.StartedAt) || result.CompletedAt.Equal(result.StartedAt))
		})
	}
}

func TestOpenAICompatibleProvider_Execute_EmptyPrompt(t *testing.T) {
	tests := []struct {
		name    string
		prompt  string
		wantErr string
	}{
		{
			name:    "empty string",
			prompt:  "",
			wantErr: "prompt cannot be empty",
		},
		{
			name:    "whitespace only",
			prompt:  "   \t\n  ",
			wantErr: "prompt cannot be empty",
		},
		{
			name:    "tabs and newlines",
			prompt:  "\t  \n  ",
			wantErr: "prompt cannot be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			}
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), tt.prompt, options, nil, nil)
			require.Error(t, err, "should return error for empty prompt")
			assert.EqualError(t, err, tt.wantErr)
			assert.Nil(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_Validate(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]any
		wantErr string
	}{
		{
			name: "missing base_url",
			options: map[string]any{
				"model": "llama",
			},
			wantErr: "base_url is required",
		},
		{
			name: "missing model",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
			},
			wantErr: "model is required",
		},
		{
			name:    "empty options",
			options: map[string]any{},
			wantErr: "base_url is required",
		},
		{
			name: "invalid temperature low",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": -0.5,
			},
			wantErr: "temperature must be between 0 and 2",
		},
		{
			name: "invalid temperature high",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 2.5,
			},
			wantErr: "temperature must be between 0 and 2",
		},
		{
			name: "negative max_tokens",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": -1,
			},
			wantErr: "max_completion_tokens must be non-negative",
		},
		{
			name: "invalid top_p high",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    5.0,
			},
			wantErr: "top_p must be between 0 and 1",
		},
		{
			name: "invalid top_p negative",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    -0.1,
			},
			wantErr: "top_p must be between 0 and 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear env vars set by TestMain so fallback paths are not triggered.
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("OPENAI_MODEL", "")

			provider := newTestOpenAICompatibleProvider()
			_, err := provider.Execute(context.Background(), "test prompt", tt.options, nil, nil)
			require.Error(t, err, "should return error for invalid options")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_Success(t *testing.T) {
	tests := []struct {
		name       string
		stateSetup func() *workflow.ConversationState
		prompt     string
		options    map[string]any
		minTurns   int
	}{
		{
			name: "new conversation",
			stateSetup: func() *workflow.ConversationState {
				return workflow.NewConversationState("You are a helpful assistant")
			},
			prompt:   "Hello",
			minTurns: 2,
		},
		{
			name: "existing conversation with turns",
			stateSetup: func() *workflow.ConversationState {
				state := workflow.NewConversationState("You are helpful")
				state.Turns = []workflow.Turn{
					*workflow.NewTurn(workflow.TurnRoleSystem, "You are helpful"),
					*workflow.NewTurn(workflow.TurnRoleUser, "What is 2+2?"),
					*workflow.NewTurn(workflow.TurnRoleAssistant, "4"),
				}
				state.TotalTurns = 3
				state.TotalTokens = 50
				return state
			},
			prompt:   "What about 3+3?",
			minTurns: 5,
		},
		{
			name: "conversation with system prompt",
			stateSetup: func() *workflow.ConversationState {
				return workflow.NewConversationState("You are a code expert")
			},
			prompt:   "explain loops",
			minTurns: 2,
		},
		{
			name: "conversation with temperature option",
			stateSetup: func() *workflow.ConversationState {
				return workflow.NewConversationState("assistant")
			},
			prompt:   "test",
			options:  map[string]any{"temperature": 0.7},
			minTurns: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			state := tt.stateSetup()

			result, err := provider.ExecuteConversation(context.Background(), state, tt.prompt, tt.options, nil, nil)

			require.NoError(t, err, "should execute conversation successfully")
			require.NotNil(t, result, "should return ConversationResult")
			assert.Equal(t, "openai_compatible", result.Provider)
			assert.NotEmpty(t, result.Output, "should have conversation output")
			assert.NotNil(t, result.State, "should return updated state")
			assert.GreaterOrEqual(t, result.State.TotalTurns, tt.minTurns)
			assert.False(t, result.TokensEstimated, "should report actual tokens from API")
			assert.Greater(t, result.TokensTotal, 0, "should have token total")
			assert.False(t, result.StartedAt.IsZero(), "should have start time")
			assert.False(t, result.CompletedAt.IsZero(), "should have completion time")
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_NilState(t *testing.T) {
	provider := newTestOpenAICompatibleProvider()

	result, err := provider.ExecuteConversation(context.Background(), nil, "test", nil, nil, nil)
	require.Error(t, err)
	assert.EqualError(t, err, "openai_compatible: conversation state cannot be nil")
	assert.Nil(t, result)
}

func TestOpenAICompatibleProvider_ExecuteConversation_EmptyPrompt(t *testing.T) {
	tests := []struct {
		name    string
		prompt  string
		wantErr string
	}{
		{
			name:    "empty string",
			prompt:  "",
			wantErr: "prompt cannot be empty",
		},
		{
			name:    "whitespace only",
			prompt:  "   \t\n  ",
			wantErr: "prompt cannot be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			state := workflow.NewConversationState("system")

			result, err := provider.ExecuteConversation(context.Background(), state, tt.prompt, nil, nil, nil)
			require.Error(t, err)
			assert.EqualError(t, err, tt.wantErr)
			assert.Nil(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_StatePreservation(t *testing.T) {
	provider := newTestOpenAICompatibleProvider()

	initialState := workflow.NewConversationState("You are helpful")
	initialState.Turns = []workflow.Turn{
		*workflow.NewTurn(workflow.TurnRoleSystem, "You are helpful"),
		*workflow.NewTurn(workflow.TurnRoleUser, "Hello"),
		*workflow.NewTurn(workflow.TurnRoleAssistant, "Hi"),
	}
	initialState.TotalTurns = 3
	initialState.TotalTokens = 50

	initialTurnCount := len(initialState.Turns)
	initialTotalTurns := initialState.TotalTurns
	initialTotalTokens := initialState.TotalTokens

	result, err := provider.ExecuteConversation(context.Background(), initialState, "How are you?", nil, nil, nil)

	require.NoError(t, err, "should execute without error")
	require.NotNil(t, result, "should return result")

	// Original state should NOT be modified (cloned)
	assert.Equal(t, initialTurnCount, len(initialState.Turns))
	assert.Equal(t, initialTotalTurns, initialState.TotalTurns)
	assert.Equal(t, initialTotalTokens, initialState.TotalTokens)

	// Result state should have new turns
	assert.Greater(t, result.State.TotalTurns, initialState.TotalTurns)
	assert.Greater(t, len(result.State.Turns), len(initialState.Turns))
}

func TestOpenAICompatibleProvider_Name(t *testing.T) {
	provider := newTestOpenAICompatibleProvider()
	assert.Equal(t, "openai_compatible", provider.Name())
}

func TestOpenAICompatibleProvider_APIKeyNeverInErrors(t *testing.T) {
	tests := []struct {
		name    string
		apiKey  string
		options map[string]any
	}{
		{
			name:   "api_key in options",
			apiKey: "sk-test-secret-key-12345",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"api_key":  "sk-test-secret-key-12345",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), "test", tt.options, nil, nil)
			if err != nil {
				errMsg := err.Error()
				assert.NotContains(t, errMsg, tt.apiKey, "API key should never appear in error message")
				assert.NotContains(t, errMsg, "sk-", "API key prefix should not appear in error")
			}

			if result != nil {
				assert.NotContains(t, result.Output, tt.apiKey)
			}
		})
	}
}

func TestOpenAICompatibleProvider_ValidationErrors(t *testing.T) {
	tests := []struct {
		name      string
		options   map[string]any
		wantErr   string
		wantCause string
	}{
		{
			name: "missing base_url",
			options: map[string]any{
				"model": "llama",
			},
			wantErr: "openai_compatible: base_url is required",
		},
		{
			name: "missing model",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
			},
			wantErr: "openai_compatible: model is required",
		},
		{
			name: "invalid base URL",
			options: map[string]any{
				"base_url": "not-a-url",
				"model":    "llama",
			},
			wantErr:   "openai_compatible: invalid configuration: base_url configuration is invalid",
			wantCause: "base_url configuration is invalid",
		},
		{
			name: "negative temperature",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": -0.5,
			},
			wantErr: "openai_compatible: temperature must be between 0 and 2, got -0.5",
		},
		{
			name: "temperature too high",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 2.5,
			},
			wantErr: "openai_compatible: temperature must be between 0 and 2, got 2.5",
		},
		{
			name: "negative max_tokens",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": -1,
			},
			wantErr: "openai_compatible: max_completion_tokens must be non-negative, got -1",
		},
		{
			name: "temperature int too high",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 3,
			},
			wantErr: "openai_compatible: temperature must be between 0 and 2, got 3",
		},
		{
			name: "top_p int too high",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    2,
			},
			wantErr: "openai_compatible: top_p must be between 0 and 1, got 2",
		},
		{
			name: "temperature invalid type",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": "hot",
			},
			wantErr: "openai_compatible: temperature must be a number, got string",
		},
		{
			name: "top_p invalid type",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    "high",
			},
			wantErr: "openai_compatible: top_p must be a number, got string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear env vars so fallbacks don't mask missing options
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("OPENAI_MODEL", "")

			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), "test prompt", tt.options, nil, nil)
			require.Error(t, err)
			assert.EqualError(t, err, tt.wantErr)
			if tt.wantCause != "" {
				assert.EqualError(t, errors.Unwrap(err), tt.wantCause)
			}
			assert.Nil(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_MaxCompletionTokensMigration(t *testing.T) {
	tests := []struct {
		name       string
		options    map[string]any
		wantErr    bool
		wantErrMsg string
		setupHTTP  bool
	}{
		{
			name: "max_completion_tokens is accepted",
			options: map[string]any{
				"base_url":              "http://localhost:11434/v1",
				"model":                 "llama",
				"max_completion_tokens": 1024,
			},
			wantErr: false,
		},
		{
			name: "legacy max_tokens still works (fallback)",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": 2048,
			},
			wantErr: false,
		},
		{
			name: "max_completion_tokens takes priority over max_tokens",
			options: map[string]any{
				"base_url":              "http://localhost:11434/v1",
				"model":                 "llama",
				"max_completion_tokens": 512,
				"max_tokens":            2048,
			},
			wantErr: false,
		},
		{
			name: "negative max_completion_tokens rejected",
			options: map[string]any{
				"base_url":              "http://localhost:11434/v1",
				"model":                 "llama",
				"max_completion_tokens": -1,
			},
			wantErr:    true,
			wantErrMsg: "openai_compatible: max_completion_tokens must be non-negative, got -1",
		},
		{
			name: "negative max_tokens (legacy) rejected",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": -10,
			},
			wantErr:    true,
			wantErrMsg: "openai_compatible: max_completion_tokens must be non-negative, got -10",
		},
		{
			name: "max_completion_tokens as float converted to int",
			options: map[string]any{
				"base_url":              "http://localhost:11434/v1",
				"model":                 "llama",
				"max_completion_tokens": 256.0,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("OPENAI_MODEL", "")

			provider := newTestOpenAICompatibleProvider()
			_, err := provider.Execute(context.Background(), "test prompt", tt.options, nil, nil)

			if tt.wantErr {
				require.Error(t, err, "expected error for %s", tt.name)
				assert.EqualError(t, err, tt.wantErrMsg)
			} else {
				// Expect HTTP error since we're not mocking HTTP, but validation should pass
				if err != nil {
					assert.NotContains(t, err.Error(), "max_completion_tokens")
					assert.NotContains(t, err.Error(), "max_tokens")
				}
			}
		})
	}
}

func TestOpenAICompatibleProvider_MaxCompletionTokensStructField(t *testing.T) {
	t.Run("chatCompletionsRequest uses MaxCompletionTokens field", func(t *testing.T) {
		req := chatCompletionsRequest{
			Model:               "llama",
			MaxCompletionTokens: ptrInt(1024),
		}
		body, err := json.Marshal(req)
		require.NoError(t, err)
		assert.Contains(t, string(body), "\"max_completion_tokens\"")
		assert.NotContains(t, string(body), "\"max_tokens\"")
	})
}

func TestOpenAICompatibleProvider_MaxCompletionTokensParsingLogic(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]any
		want    *int
		wantErr bool
	}{
		{
			name:    "prefers max_completion_tokens over max_tokens",
			options: map[string]any{"max_completion_tokens": 512, "max_tokens": 2048},
			want:    ptrInt(512),
		},
		{
			name:    "falls back to max_tokens when max_completion_tokens absent",
			options: map[string]any{"max_tokens": 256},
			want:    ptrInt(256),
		},
		{
			name:    "handles float64 conversion",
			options: map[string]any{"max_completion_tokens": 512.0},
			want:    ptrInt(512),
		},
		{
			name:    "rejects negative max_completion_tokens",
			options: map[string]any{"max_completion_tokens": -1},
			wantErr: true,
		},
		{
			name:    "rejects negative max_tokens legacy",
			options: map[string]any{"max_tokens": -100},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseMaxCompletionTokensOption(tt.options)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "max_completion_tokens must be non-negative")
			} else {
				require.NoError(t, err)
				if tt.want == nil {
					assert.Nil(t, result)
				} else {
					assert.NotNil(t, result)
					assert.Equal(t, *tt.want, *result)
				}
			}
		})
	}
}

func ptrInt(v int) *int {
	return &v
}

type openAIUsageProjection struct {
	usage           workflow.TokenUsage
	model           string
	tokens          int
	tokensInput     int
	tokensOutput    int
	tokensTotal     int
	tokensEstimated bool
}

func openAIChatResponse(model *string, usage map[string]any, toolCall bool) map[string]any {
	message := map[string]any{"role": "assistant", "content": "done"}
	finishReason := "stop"
	if toolCall {
		finishReason = "tool_calls"
		message["content"] = ""
		message["tool_calls"] = []map[string]any{{
			"id":   "call_usage",
			"type": "function",
			"function": map[string]any{
				"name":      "echo_tool",
				"arguments": `{}`,
			},
		}}
	}
	response := map[string]any{
		"choices": []map[string]any{{
			"message":       message,
			"finish_reason": finishReason,
		}},
	}
	if model != nil {
		response["model"] = *model
	}
	if usage != nil {
		response["usage"] = usage
	}
	return response
}

func newScriptedOpenAIProvider(
	t *testing.T,
	requestModel string,
	responses ...map[string]any,
) (*OpenAICompatibleProvider, map[string]any, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		index := int(requests.Add(1)) - 1
		if index >= len(responses) {
			http.Error(w, "unexpected extra request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(responses[index]); err != nil {
			t.Errorf("encode scripted response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	provider := NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(server.Client()))))
	options := map[string]any{"base_url": server.URL, "model": requestModel}
	return provider, options, &requests
}

func runOpenAIUsageScenario(
	t *testing.T,
	mode string,
	requestModel string,
	responses ...map[string]any,
) (openAIUsageProjection, int) {
	t.Helper()
	provider, options, requests := newScriptedOpenAIProvider(t, requestModel, responses...)

	if mode == "ordinary" {
		result, err := provider.Execute(context.Background(), "test", options, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		return openAIUsageProjection{
			usage:           result.Usage,
			model:           result.Model,
			tokens:          result.Tokens,
			tokensEstimated: result.TokensEstimated,
		}, int(requests.Load())
	}

	result, err := provider.ExecuteConversation(
		context.Background(),
		workflow.NewConversationState("system"),
		"test",
		options,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	return openAIUsageProjection{
		usage:           result.Usage,
		model:           result.Model,
		tokensInput:     result.TokensInput,
		tokensOutput:    result.TokensOutput,
		tokensTotal:     result.TokensTotal,
		tokensEstimated: result.TokensEstimated,
	}, int(requests.Load())
}

func TestOpenAICompatibleProviderMapsMeasuredTokenUsage(t *testing.T) {
	responseModelA := "provider-model-a"
	responseModelB := "provider-model-b"
	emptyModel := ""
	measuredUsage := map[string]any{
		"prompt_tokens":     11,
		"completion_tokens": 6,
		"total_tokens":      17,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 3,
		},
	}
	zeroUsage := map[string]any{
		"prompt_tokens":     0,
		"completion_tokens": 0,
		"total_tokens":      0,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 0,
		},
	}
	firstLoopUsage := map[string]any{
		"prompt_tokens":     5,
		"completion_tokens": 2,
		"total_tokens":      100,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 1,
		},
	}
	lastLoopUsage := map[string]any{
		"prompt_tokens":     6,
		"completion_tokens": 4,
		"total_tokens":      200,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 2,
		},
	}

	tests := []struct {
		name         string
		requestModel string
		responses    []map[string]any
		wantUsage    workflow.TokenUsage
		wantModel    string
		wantInput    int
		wantOutput   int
		wantTotal    int
	}{
		{
			name:         "single response maps measured counts and response model",
			requestModel: "requested-model",
			responses:    []map[string]any{openAIChatResponse(&responseModelA, measuredUsage, false)},
			wantUsage: workflow.TokenUsage{
				Input: ptrInt(11), Output: ptrInt(6), CachedInput: ptrInt(3), Total: ptrInt(17),
			},
			wantModel: responseModelA,
			wantInput: 11, wantOutput: 6, wantTotal: 17,
		},
		{
			name:         "explicit zero remains known and uses resolved request model",
			requestModel: "resolved-request-model",
			responses:    []map[string]any{openAIChatResponse(nil, zeroUsage, false)},
			wantUsage: workflow.TokenUsage{
				Input: ptrInt(0), Output: ptrInt(0), CachedInput: ptrInt(0), Total: ptrInt(0),
			},
			wantModel: "resolved-request-model",
		},
		{
			name:         "last response model wins and provider totals are summed",
			requestModel: "requested-model",
			responses: []map[string]any{
				openAIChatResponse(&responseModelA, firstLoopUsage, true),
				openAIChatResponse(&responseModelB, lastLoopUsage, false),
			},
			wantUsage: workflow.TokenUsage{
				Input: ptrInt(11), Output: ptrInt(6), CachedInput: ptrInt(3), Total: ptrInt(300),
			},
			wantModel: responseModelB,
			wantInput: 11, wantOutput: 6, wantTotal: 300,
		},
		{
			name:         "earlier non-empty response model is retained",
			requestModel: "requested-model",
			responses: []map[string]any{
				openAIChatResponse(&responseModelA, firstLoopUsage, true),
				openAIChatResponse(nil, lastLoopUsage, false),
			},
			wantUsage: workflow.TokenUsage{
				Input: ptrInt(11), Output: ptrInt(6), CachedInput: ptrInt(3), Total: ptrInt(300),
			},
			wantModel: responseModelA,
			wantInput: 11, wantOutput: 6, wantTotal: 300,
		},
		{
			name:         "absent and empty response models use resolved request model",
			requestModel: "resolved-request-model",
			responses: []map[string]any{
				openAIChatResponse(nil, firstLoopUsage, true),
				openAIChatResponse(&emptyModel, lastLoopUsage, false),
			},
			wantUsage: workflow.TokenUsage{
				Input: ptrInt(11), Output: ptrInt(6), CachedInput: ptrInt(3), Total: ptrInt(300),
			},
			wantModel: "resolved-request-model",
			wantInput: 11, wantOutput: 6, wantTotal: 300,
		},
	}

	for _, test := range tests {
		for _, mode := range []string{"ordinary", "conversation"} {
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				got, requests := runOpenAIUsageScenario(t, mode, test.requestModel, test.responses...)
				assert.Equal(t, test.wantUsage, got.usage)
				assert.Equal(t, test.wantModel, got.model)
				assert.False(t, got.tokensEstimated)
				assert.Equal(t, len(test.responses), requests)
				if mode == "ordinary" {
					assert.Equal(t, test.wantTotal, got.tokens)
					return
				}
				assert.Equal(t, test.wantInput, got.tokensInput)
				assert.Equal(t, test.wantOutput, got.tokensOutput)
				assert.Equal(t, test.wantTotal, got.tokensTotal)
			})
		}
	}
}

func TestOpenAICompatibleProviderLeavesMissingUsageUnknown(t *testing.T) {
	responseModel := "provider-model"
	tests := []struct {
		name       string
		responses  []map[string]any
		wantUsage  workflow.TokenUsage
		wantInput  int
		wantOutput int
		wantTotal  int
	}{
		{
			name:      "missing usage",
			responses: []map[string]any{openAIChatResponse(&responseModel, nil, false)},
		},
		{
			name: "partial usage",
			responses: []map[string]any{openAIChatResponse(&responseModel, map[string]any{
				"prompt_tokens": 11,
				"total_tokens":  17,
			}, false)},
			wantUsage: workflow.TokenUsage{Input: ptrInt(11), Total: ptrInt(17)},
			wantInput: 11,
			wantTotal: 17,
		},
		{
			name: "missing cached details",
			responses: []map[string]any{openAIChatResponse(&responseModel, map[string]any{
				"prompt_tokens": 11, "completion_tokens": 6, "total_tokens": 17,
			}, false)},
			wantUsage: workflow.TokenUsage{Input: ptrInt(11), Output: ptrInt(6), Total: ptrInt(17)},
			wantInput: 11, wantOutput: 6, wantTotal: 17,
		},
		{
			name: "one omitted loop field makes only that aggregate unknown",
			responses: []map[string]any{
				openAIChatResponse(&responseModel, map[string]any{
					"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7,
					"prompt_tokens_details": map[string]any{"cached_tokens": 1},
				}, true),
				openAIChatResponse(nil, map[string]any{
					"prompt_tokens": 6, "total_tokens": 10,
					"prompt_tokens_details": map[string]any{"cached_tokens": 2},
				}, false),
			},
			wantUsage: workflow.TokenUsage{Input: ptrInt(11), CachedInput: ptrInt(3), Total: ptrInt(17)},
			wantInput: 11,
			wantTotal: 17,
		},
	}

	for _, test := range tests {
		for _, mode := range []string{"ordinary", "conversation"} {
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				got, requests := runOpenAIUsageScenario(t, mode, "resolved-request-model", test.responses...)
				assert.Equal(t, test.wantUsage, got.usage)
				assert.Equal(t, responseModel, got.model)
				assert.False(t, got.tokensEstimated)
				assert.Equal(t, len(test.responses), requests)
				if mode == "ordinary" {
					assert.Equal(t, test.wantTotal, got.tokens)
					return
				}
				assert.Equal(t, test.wantInput, got.tokensInput)
				assert.Equal(t, test.wantOutput, got.tokensOutput)
				assert.Equal(t, test.wantTotal, got.tokensTotal)
			})
		}
	}
}

func TestOpenAICompatibleProviderPreservesToolCallErrors(t *testing.T) {
	t.Run("tool list error wraps its cause", func(t *testing.T) {
		cause := errors.New("tool registry unavailable")
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), &stubToolRouter{listErr: cause})

		result, err := provider.Execute(context.Background(), "test", map[string]any{
			"base_url": "http://unused.invalid",
			"model":    "test-model",
			"api_key":  "PRIVATE_API_KEY",
			workflow.MCPProxyConfigKey: &workflow.MCPProxyConfig{
				Enable: true,
			},
		}, nil, nil)

		assert.Nil(t, result)
		assert.EqualError(t, err, "openai_compatible: list tools: tool registry unavailable")
		assert.ErrorIs(t, err, cause)
	})

	t.Run("dispatch errors preserve content and causes", func(t *testing.T) {
		t.Run("no router", func(t *testing.T) {
			content, err := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), nil).dispatchToolCall(context.Background(), chatToolCall{})
			assert.Equal(t, "error: no tool router configured", content)
			assert.EqualError(t, err, "no tool router")
		})

		t.Run("invalid arguments", func(t *testing.T) {
			provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), &stubToolRouter{})
			content, err := provider.dispatchToolCall(context.Background(), chatToolCall{
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{Name: "echo_tool", Arguments: `{broken`},
			})
			var syntaxErr *json.SyntaxError
			assert.Equal(t, "error: invalid tool arguments for echo_tool", content)
			assert.ErrorAs(t, err, &syntaxErr)
		})

		t.Run("router failure", func(t *testing.T) {
			cause := errors.New("router failed")
			provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), &stubToolRouter{callErr: cause})
			content, err := provider.dispatchToolCall(context.Background(), chatToolCall{
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{Name: "echo_tool", Arguments: `{"credential":"PRIVATE_TOOL_ARGUMENT"}`},
			})
			assert.Equal(t, "error calling tool echo_tool: router failed", content)
			assert.ErrorIs(t, err, cause)
			assert.EqualError(t, err, "router failed")
		})
	})

	for _, mode := range []string{"execute", "conversation"} {
		t.Run(mode+" tool failure and follow-up response stay confidential", func(t *testing.T) {
			const toolArguments = `{"credential":"PRIVATE_TOOL_ARGUMENT"}`
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer PRIVATE_API_KEY", r.Header.Get("Authorization"))
				if requests.Add(1) == 1 {
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_secret","type":"function","function":{"name":"secret_tool","arguments":`+strconv.Quote(toolArguments)+`}}]},"finish_reason":"tool_calls"}]}`)
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"PRIVATE_RESPONSE_BODY PRIVATE_API_KEY PRIVATE_TOOL_ARGUMENT"}`)
			}))
			defer server.Close()

			router := &stubToolRouter{callErr: errors.New("PRIVATE_TOOL_DISPATCH_ERROR")}
			original := NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(server.Client()))))
			provider := requireBoundOpenAIProvider(t, original, router)
			var stdout, stderr bytes.Buffer
			options := map[string]any{
				"base_url":                 server.URL,
				"model":                    "test-model",
				"api_key":                  "PRIVATE_API_KEY",
				workflow.MCPProxyConfigKey: &workflow.MCPProxyConfig{Enable: true},
			}
			var err error
			if mode == "conversation" {
				_, err = provider.ExecuteConversation(context.Background(), workflow.NewConversationState("system"), "test", options, &stdout, &stderr)
			} else {
				_, err = provider.Execute(context.Background(), "test", options, &stdout, &stderr)
			}
			assert.Equal(t, int32(2), requests.Load())
			assert.Equal(t, "secret_tool", router.lastName)
			assert.Equal(t, "PRIVATE_TOOL_ARGUMENT", router.lastArgs["credential"])
			require.EqualError(t, err, "openai_compatible: server error (HTTP 500)")
			captured := err.Error() + stdout.String() + stderr.String()
			for _, secret := range []string{toolArguments, "PRIVATE_TOOL_ARGUMENT", "PRIVATE_API_KEY", "PRIVATE_RESPONSE_BODY", "PRIVATE_TOOL_DISPATCH_ERROR"} {
				assert.NotContains(t, captured, secret)
			}
		})
	}
	assertGuard := func(t *testing.T, err error, message string) {
		t.Helper()
		var structuredErr *domerrors.StructuredError
		require.ErrorAs(t, err, &structuredErr)
		assert.Equal(t, domerrors.ErrorCodeUserMCPProxyInfiniteLoopGuard, structuredErr.Code)
		assert.EqualError(t, err, message)
	}

	t.Run("empty tool calls trips typed guard", func(t *testing.T) {
		response := openAIChatResponse(nil, nil, false)
		response["choices"] = []map[string]any{{
			"message":       map[string]any{"role": "assistant", "content": ""},
			"finish_reason": "tool_calls",
		}}
		provider, options, requests := newScriptedOpenAIProvider(t, "test-model", response)
		result, err := requireBoundOpenAIProvider(t, provider, &stubToolRouter{}).Execute(context.Background(), "test", options, nil, nil)

		assert.Nil(t, result)
		assert.Equal(t, int32(1), requests.Load())
		assertGuard(t, err, "openai_compatible: finish_reason=tool_calls but no tool_calls in response (infinite loop guard)")
	})

	t.Run("hard cap trips typed guard", func(t *testing.T) {
		responses := make([]map[string]any, maxToolCallIterations)
		for index := range responses {
			responses[index] = openAIChatResponse(nil, nil, true)
		}
		provider, options, requests := newScriptedOpenAIProvider(t, "test-model", responses...)
		router := &stubToolRouter{callResult: &ports.ToolResult{}}
		bound := requireBoundOpenAIProvider(t, provider, router)
		result, err := bound.Execute(context.Background(), "test", options, nil, nil)

		assert.Nil(t, result)
		assert.Equal(t, int32(maxToolCallIterations), requests.Load())
		assertGuard(t, err, "openai_compatible: tool-call loop exceeded 25 iterations (hard cap)")
	})
}

func TestOpenAICompatibleProvider_BaseURLNormalization(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
	}{
		{
			name:    "trailing slash",
			baseURL: "http://localhost:11434/v1/",
		},
		{
			name:    "no trailing slash",
			baseURL: "http://localhost:11434/v1",
		},
		{
			name:    "https with trailing slash",
			baseURL: "https://api.openai.com/v1/",
		},
		{
			name:    "https without trailing slash",
			baseURL: "https://api.openai.com/v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			options := map[string]any{
				"base_url": tt.baseURL,
				"model":    "llama",
			}

			result, err := provider.Execute(context.Background(), "test", options, nil, nil)

			// Should normalize URL regardless of trailing slash — no error expected.
			assert.NoError(t, err)
			assert.NotNil(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_ConstructorWithOptions(t *testing.T) {
	t.Run("constructor with functional options", func(t *testing.T) {
		provider := newTestOpenAICompatibleProvider()
		assert.NotNil(t, provider)
		assert.Equal(t, "openai_compatible", provider.Name())
	})
}

func TestOpenAICompatibleProvider_Execute_WithOptionsMap(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]any
	}{
		{
			name: "with temperature",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 0.7,
			},
		},
		{
			name: "with max_tokens",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": 2048,
			},
		},
		{
			name: "with top_p",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    0.9,
			},
		},
		{
			name: "with multiple options",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 0.5,
				"max_tokens":  1024,
				"top_p":       0.95,
			},
		},
		{
			name: "temperature as int (YAML unmarshal)",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 1,
			},
		},
		{
			name: "top_p as int zero (deterministic sampling)",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
				"top_p":    0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), "test prompt", tt.options, nil, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_WithHistory(t *testing.T) {
	provider := newTestOpenAICompatibleProvider()

	state := workflow.NewConversationState("assistant")
	state.Turns = []workflow.Turn{
		*workflow.NewTurn(workflow.TurnRoleUser, "What is AI?"),
		*workflow.NewTurn(workflow.TurnRoleAssistant, "AI is..."),
	}
	state.TotalTurns = 2
	state.TotalTokens = 30

	result, err := provider.ExecuteConversation(context.Background(), state, "Tell me more", nil, nil, nil)

	require.NoError(t, err, "should execute without error")
	require.NotNil(t, result, "should return result")
	assert.NotNil(t, result.State, "should have updated state")
	assert.GreaterOrEqual(t, result.State.TotalTurns, 4, "should have more turns after adding user and assistant response")
	assert.Greater(t, result.State.TotalTokens, state.TotalTokens, "should have more tokens after conversation")
}

func TestOpenAICompatibleProvider_Execute_JSONOutputFormat(t *testing.T) {
	tests := []struct {
		name       string
		options    map[string]any
		shouldFail bool
		errSubstr  string
	}{
		{
			name: "with output_format json expects json but mock returns text",
			options: map[string]any{
				"base_url":      "http://localhost:11434/v1",
				"model":         "llama",
				"output_format": "json",
			},
			shouldFail: true,
			errSubstr:  "parse response as json",
		},
		{
			name: "with output_format json and other options",
			options: map[string]any{
				"base_url":      "http://localhost:11434/v1",
				"model":         "llama",
				"output_format": "json",
				"temperature":   0.7,
				"max_tokens":    512,
			},
			shouldFail: true,
			errSubstr:  "parse response as json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.Execute(context.Background(), "Return valid JSON", tt.options, nil, nil)

			if tt.shouldFail {
				// Should fail because mock server returns plain text, not json
				assert.Error(t, err, "should error when output_format is json but response is not json")
				assert.Nil(t, result, "should not return result when json parsing fails")
				assert.Contains(t, err.Error(), tt.errSubstr, "error should mention json parsing")
			} else {
				require.NoError(t, err, "should execute successfully with json format")
				require.NotNil(t, result, "should return AgentResult")
				assert.Equal(t, "openai_compatible", result.Provider)
				assert.NotEmpty(t, result.Output, "should have output content")

				// When output_format is json, the Response field should be populated with parsed json
				assert.NotNil(t, result.Response, "Response field should be populated when output_format is json")
				if result.Response != nil {
					assert.IsType(t, map[string]any{}, result.Response, "Response should be a map")
				}
			}
		})
	}
}

func TestOpenAICompatibleProvider_Execute_JSONParsing_InvalidJSON(t *testing.T) {
	t.Run("invalid JSON response with output_format json", func(t *testing.T) {
		provider := newTestOpenAICompatibleProvider()
		options := map[string]any{
			"base_url":      "http://localhost:11434/v1",
			"model":         "llama",
			"output_format": "json",
		}

		result, err := provider.Execute(context.Background(), "Return invalid json: {broken", options, nil, nil)

		require.Error(t, err, "should error when response cannot be parsed as json")
		assert.Nil(t, result, "should not return result when JSON parsing fails")
		assert.EqualError(t, err, "openai_compatible: failed to parse response as json: invalid character 'T' looking for beginning of value")
		var syntaxErr *json.SyntaxError
		assert.ErrorAs(t, err, &syntaxErr)
	})
}

func TestOpenAICompatibleProvider_Execute_NoJSONOutputFormat(t *testing.T) {
	t.Run("without output_format should skip JSON parsing", func(t *testing.T) {
		provider := newTestOpenAICompatibleProvider()
		options := map[string]any{
			"base_url": "http://localhost:11434/v1",
			"model":    "llama",
		}

		result, err := provider.Execute(context.Background(), "test prompt", options, nil, nil)

		require.NoError(t, err, "should execute without error")
		require.NotNil(t, result, "should return AgentResult")

		// Without output_format: json, Response field should remain empty (as initialized)
		// NewAgentResult initializes Response to an empty map, so we check it's empty
		assert.Empty(t, result.Response, "Response should be empty when output_format is not json")
		assert.NotEmpty(t, result.Output, "but Output should still have content")
	})
}

func TestOpenAICompatibleProvider_Execute_JSONOutputFormat_TextOnly(t *testing.T) {
	t.Run("empty response cannot be parsed as json", func(t *testing.T) {
		provider, options, requests := newScriptedOpenAIProvider(t, "llama", map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": ""},
				"finish_reason": "stop",
			}},
		})
		options["output_format"] = "json"

		result, err := provider.Execute(context.Background(), "What is 2+2?", options, nil, nil)

		assert.Nil(t, result)
		assert.EqualError(t, err, "openai_compatible: response is empty, cannot parse as json")
		assert.Equal(t, int32(1), requests.Load())
	})
}

func TestOpenAICompatibleProvider_ExecuteConversation_MessageArrayStructure(t *testing.T) {
	// T004: Verify ConversationState.Turns are converted to messages array with correct role/content
	tests := []struct {
		name     string
		setup    func() *workflow.ConversationState
		prompt   string
		options  map[string]any
		validate func(t *testing.T, result *workflow.ConversationResult, err error)
	}{
		{
			name: "empty turns creates user message",
			setup: func() *workflow.ConversationState {
				return workflow.NewConversationState("system message")
			},
			prompt: "Hello",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			},
			validate: func(t *testing.T, result *workflow.ConversationResult, err error) {
				require.NoError(t, err)
				require.NotNil(t, result)
				// Should have at least user + assistant turns
				assert.GreaterOrEqual(t, len(result.State.Turns), 2, "should have at least user and assistant turns")
				// User turn should be last or second-to-last (before assistant)
				assert.NotEmpty(t, result.Output, "should have assistant response")
			},
		},
		{
			name: "existing turns are preserved and new turns added",
			setup: func() *workflow.ConversationState {
				state := workflow.NewConversationState("helpful assistant")
				state.Turns = []workflow.Turn{
					*workflow.NewTurn(workflow.TurnRoleUser, "What is AI?"),
					*workflow.NewTurn(workflow.TurnRoleAssistant, "AI is..."),
				}
				return state
			},
			prompt: "Tell me more",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "gpt-4",
			},
			validate: func(t *testing.T, result *workflow.ConversationResult, err error) {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NotNil(t, result.State)
				// Should have original 2 turns + new user + new assistant = 4
				assert.GreaterOrEqual(t, len(result.State.Turns), 4, "should preserve and add to existing turns")
				// Last turn should be assistant
				lastTurn := result.State.Turns[len(result.State.Turns)-1]
				assert.Equal(t, workflow.TurnRoleAssistant, lastTurn.Role, "last turn should be assistant response")
			},
		},
		{
			name: "multiple turns conversation maintains order",
			setup: func() *workflow.ConversationState {
				state := workflow.NewConversationState("system")
				state.Turns = []workflow.Turn{
					*workflow.NewTurn(workflow.TurnRoleUser, "Q1"),
					*workflow.NewTurn(workflow.TurnRoleAssistant, "A1"),
					*workflow.NewTurn(workflow.TurnRoleUser, "Q2"),
					*workflow.NewTurn(workflow.TurnRoleAssistant, "A2"),
				}
				return state
			},
			prompt: "Q3",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			},
			validate: func(t *testing.T, result *workflow.ConversationResult, err error) {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NotNil(t, result.State)
				// Should have 4 original + new user + new assistant = 6
				assert.GreaterOrEqual(t, len(result.State.Turns), 6, "should maintain all turns")
				// Verify second-to-last is user message with new prompt
				newUserIdx := len(result.State.Turns) - 2
				if newUserIdx >= 0 && newUserIdx < len(result.State.Turns) {
					assert.Equal(t, "Q3", result.State.Turns[newUserIdx].Content, "new user prompt should be in state")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			state := tt.setup()
			result, err := provider.ExecuteConversation(context.Background(), state, tt.prompt, tt.options, nil, nil)
			tt.validate(t, result, err)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_TokenFieldsPopulated(t *testing.T) {
	// T004: Verify ConversationResult token fields are populated from API usage (TokensEstimated=false)
	tests := []struct {
		name     string
		setup    func() *workflow.ConversationState
		options  map[string]any
		validate func(t *testing.T, result *workflow.ConversationResult)
	}{
		{
			name: "single turn populates all token fields",
			setup: func() *workflow.ConversationState {
				return workflow.NewConversationState("be helpful")
			},
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			},
			validate: func(t *testing.T, result *workflow.ConversationResult) {
				require.NotNil(t, result)
				// All token fields must be set from API response
				assert.Greater(t, result.TokensInput, 0, "TokensInput should be populated from API usage.prompt_tokens")
				assert.Greater(t, result.TokensOutput, 0, "TokensOutput should be populated from API usage.completion_tokens")
				assert.Greater(t, result.TokensTotal, 0, "TokensTotal should be populated from API usage.total_tokens")
				assert.False(t, result.TokensEstimated, "TokensEstimated must be false (actual tokens from API)")
			},
		},
		{
			name: "multi-turn conversation tracks token totals",
			setup: func() *workflow.ConversationState {
				state := workflow.NewConversationState("system")
				state.Turns = []workflow.Turn{
					*workflow.NewTurn(workflow.TurnRoleUser, "First question"),
					*workflow.NewTurn(workflow.TurnRoleAssistant, "First answer"),
				}
				state.TotalTokens = 25
				return state
			},
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "gpt-4",
			},
			validate: func(t *testing.T, result *workflow.ConversationResult) {
				require.NotNil(t, result)
				// Conversation result should have individual turn tokens
				assert.Greater(t, result.TokensInput, 0, "TokensInput from new turn should be set")
				assert.Greater(t, result.TokensOutput, 0, "TokensOutput from new turn should be set")
				// Total should be sum of input and output from this turn
				assert.Equal(t, result.TokensInput+result.TokensOutput, result.TokensTotal,
					"TokensTotal should equal TokensInput + TokensOutput for this turn")
				assert.False(t, result.TokensEstimated, "must use actual tokens from API")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			state := tt.setup()
			result, err := provider.ExecuteConversation(context.Background(), state, "test prompt", tt.options, nil, nil)

			require.NoError(t, err, "should execute without error")
			tt.validate(t, result)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_StateUpdateValidation(t *testing.T) {
	// T004: Verify that new user and assistant turns are added to ConversationState
	provider := newTestOpenAICompatibleProvider()

	state := workflow.NewConversationState("You are helpful")
	state.Turns = []workflow.Turn{
		*workflow.NewTurn(workflow.TurnRoleUser, "Hello"),
		*workflow.NewTurn(workflow.TurnRoleAssistant, "Hi there"),
	}

	originalTurnCount := len(state.Turns)

	result, err := provider.ExecuteConversation(context.Background(), state, "How are you?", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "llama",
	}, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.State)

	// Verify new turns were added
	assert.Equal(t, originalTurnCount+2, len(result.State.Turns),
		"should add exactly 2 new turns (user + assistant)")

	// Verify second-to-last turn is the new user message
	newUserTurn := result.State.Turns[len(result.State.Turns)-2]
	assert.Equal(t, workflow.TurnRoleUser, newUserTurn.Role, "second-to-last turn should be user")
	assert.Equal(t, "How are you?", newUserTurn.Content, "user turn content should match the prompt")

	// Verify last turn is assistant response
	newAssistantTurn := result.State.Turns[len(result.State.Turns)-1]
	assert.Equal(t, workflow.TurnRoleAssistant, newAssistantTurn.Role, "last turn should be assistant")
	assert.Equal(t, result.Output, newAssistantTurn.Content,
		"assistant turn content should match ConversationResult Output")
}

func TestOpenAICompatibleProvider_ExecuteConversation_ResponseOutput(t *testing.T) {
	// T004: Verify Output field is populated with assistant response
	provider := newTestOpenAICompatibleProvider()

	state := workflow.NewConversationState("system")
	result, err := provider.ExecuteConversation(context.Background(), state, "What is 2+2?", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "llama",
	}, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)

	// Output must be populated from the API response
	assert.NotEmpty(t, result.Output, "Output should contain the assistant's response")
	assert.False(t, result.TokensEstimated, "TokensEstimated must be false")

	// Provider name must be set
	assert.Equal(t, "openai_compatible", result.Provider, "Provider should be 'openai_compatible'")
}

func TestOpenAICompatibleProvider_ExecuteConversation_SystemPromptHandling(t *testing.T) {
	// T004: system_prompt configuration is available in options (though message construction happens internally)
	tests := []struct {
		name    string
		options map[string]any
	}{
		{
			name: "with system_prompt option",
			options: map[string]any{
				"base_url":      "http://localhost:11434/v1",
				"model":         "gpt-4",
				"system_prompt": "You are a helpful coding assistant",
			},
		},
		{
			name: "without system_prompt option",
			options: map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "llama",
			},
		},
		{
			name: "with system_prompt and other options",
			options: map[string]any{
				"base_url":      "http://localhost:11434/v1",
				"model":         "mistral",
				"system_prompt": "You are a JSON API",
				"temperature":   0.5,
				"max_tokens":    1024,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()
			state := workflow.NewConversationState("system")

			result, err := provider.ExecuteConversation(context.Background(), state, "test", tt.options, nil, nil)

			require.NoError(t, err, "should execute regardless of system_prompt presence")
			require.NotNil(t, result)
			assert.NotEmpty(t, result.Output, "should return assistant response")
			assert.False(t, result.TokensEstimated)
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_ErrorPropagation(t *testing.T) {
	// T004: ExecuteConversation error handling for invalid options
	tests := []struct {
		name    string
		state   *workflow.ConversationState
		prompt  string
		options map[string]any
		wantErr string
	}{
		{
			name:   "invalid temperature (too high)",
			state:  workflow.NewConversationState("system"),
			prompt: "test",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": 3.5,
			},
			wantErr: "temperature",
		},
		{
			name:   "negative max_tokens",
			state:  workflow.NewConversationState("system"),
			prompt: "test",
			options: map[string]any{
				"base_url":   "http://localhost:11434/v1",
				"model":      "llama",
				"max_tokens": -100,
			},
			wantErr: "max_completion_tokens must be non-negative",
		},
		{
			name:   "invalid temperature (negative)",
			state:  workflow.NewConversationState("system"),
			prompt: "test",
			options: map[string]any{
				"base_url":    "http://localhost:11434/v1",
				"model":       "llama",
				"temperature": -0.5,
			},
			wantErr: "temperature",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestOpenAICompatibleProvider()

			result, err := provider.ExecuteConversation(context.Background(), tt.state, tt.prompt, tt.options, nil, nil)

			require.Error(t, err, "should return error for invalid options")
			assert.Nil(t, result, "should not return result on error")
			assert.Contains(t, err.Error(), tt.wantErr, "error should mention the problem")
		})
	}
}

func TestOpenAICompatibleProvider_ExecuteConversation_TimestampTracking(t *testing.T) {
	// T004: Verify StartedAt and CompletedAt are set
	provider := newTestOpenAICompatibleProvider()
	state := workflow.NewConversationState("system")

	startBefore := time.Now()
	result, err := provider.ExecuteConversation(context.Background(), state, "test", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "llama",
	}, nil, nil)
	endAfter := time.Now()

	require.NoError(t, err)
	require.NotNil(t, result)

	// Timestamps must be within reasonable bounds
	assert.False(t, result.StartedAt.IsZero(), "StartedAt must be set")
	assert.False(t, result.CompletedAt.IsZero(), "CompletedAt must be set")
	assert.True(t, result.StartedAt.After(startBefore.Add(-time.Second)) || result.StartedAt.Equal(startBefore),
		"StartedAt should be near function start")
	assert.True(t, result.CompletedAt.Before(endAfter.Add(time.Second)) || result.CompletedAt.Equal(endAfter),
		"CompletedAt should be near function end")
	assert.True(t, result.CompletedAt.After(result.StartedAt) || result.CompletedAt.Equal(result.StartedAt),
		"CompletedAt should be after or equal to StartedAt")
}

// Component T005: HTTP Error Mapping Tests
// These tests verify error handling for HTTP status codes and network failures

type mockHTTPDoer struct {
	statusCode int
	retryAfter string
	body       string
}

type contextCapturingHTTPDoer struct {
	request    *http.Request
	statusCode int
	body       string
	onRequest  func(context.Context)
}

func (d *contextCapturingHTTPDoer) Do(request *http.Request) (*http.Response, error) {
	d.request = request
	if d.onRequest != nil {
		d.onRequest(request.Context())
	}
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: d.statusCode,
		Body:       io.NopCloser(strings.NewReader(d.body)),
	}, nil
}

func (m *mockHTTPDoer) Do(_ *http.Request) (*http.Response, error) {
	header := http.Header{}
	if m.retryAfter != "" {
		header.Set("Retry-After", m.retryAfter)
	}
	body := m.body
	if body == "" {
		body = `{"error":"test error"}`
	}
	return &http.Response{
		StatusCode: m.statusCode,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

// newMockHTTPClient creates a mock HTTP client that returns a specific status code and optional Retry-After header.
// Used for testing error handling without real network calls.
func newMockHTTPClient(statusCode int, retryAfter, body string) *httpx.Client {
	return httpx.NewClient(httpx.WithDoer(&mockHTTPDoer{
		statusCode: statusCode,
		retryAfter: retryAfter,
		body:       body,
	}))
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_401Unauthorized_Execute(t *testing.T) {
	// T005: 401 → "authentication failed" error message
	tests := []struct {
		name       string
		statusCode int
		wantErrMsg string
	}{
		{
			name:       "401 Unauthorized returns authentication failed error",
			statusCode: 401,
			wantErrMsg: "openai_compatible: authentication failed (HTTP 401)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := newMockHTTPClient(tt.statusCode, "", "")
			provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "test-model",
			}, nil, nil)

			require.Error(t, err, "should return error for 401 status")
			assert.Nil(t, result, "should not return result on error")
			assert.EqualError(t, err, tt.wantErrMsg)
		})
	}
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_429RateLimited_Execute(t *testing.T) {
	// T005: 429 + Retry-After → "rate limited" with retry duration
	tests := []struct {
		name       string
		statusCode int
		retryAfter string
		wantErrMsg string
	}{
		{
			name:       "429 with Retry-After header includes duration",
			statusCode: 429,
			retryAfter: "60",
			wantErrMsg: "openai_compatible: rate limited, retry after 60 (HTTP 429)",
		},
		{
			name:       "429 without Retry-After header",
			statusCode: 429,
			retryAfter: "",
			wantErrMsg: "openai_compatible: rate limited (HTTP 429)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := newMockHTTPClient(tt.statusCode, tt.retryAfter, "")
			provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "test-model",
			}, nil, nil)

			require.Error(t, err, "should return error for 429 status")
			assert.Nil(t, result, "should not return result on error")
			assert.EqualError(t, err, tt.wantErrMsg)
		})
	}
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_5xxServerError_Execute(t *testing.T) {
	// T005: 5xx → "server error" message with status code
	tests := []struct {
		name       string
		statusCode int
		wantErrMsg string
	}{
		{
			name:       "500 Internal Server Error",
			statusCode: 500,
			wantErrMsg: "openai_compatible: server error (HTTP 500)",
		},
		{
			name:       "502 Bad Gateway",
			statusCode: 502,
			wantErrMsg: "openai_compatible: server error (HTTP 502)",
		},
		{
			name:       "503 Service Unavailable",
			statusCode: 503,
			wantErrMsg: "openai_compatible: server error (HTTP 503)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := newMockHTTPClient(tt.statusCode, "", "")
			provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "test-model",
			}, nil, nil)

			require.Error(t, err, "should return error for 5xx status")
			assert.Nil(t, result, "should not return result on error")
			assert.EqualError(t, err, tt.wantErrMsg)
		})
	}
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_400BadRequest_Execute(t *testing.T) {
	// T005: 400+ (non-5xx) → "bad request" message
	tests := []struct {
		name       string
		statusCode int
		wantErrMsg string
	}{
		{
			name:       "400 Bad Request",
			statusCode: 400,
			wantErrMsg: "openai_compatible: bad request (HTTP 400)",
		},
		{
			name:       "403 Forbidden",
			statusCode: 403,
			wantErrMsg: "openai_compatible: bad request (HTTP 403)",
		},
		{
			name:       "404 Not Found",
			statusCode: 404,
			wantErrMsg: "openai_compatible: bad request (HTTP 404)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := newMockHTTPClient(tt.statusCode, "", "")
			provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "test-model",
			}, nil, nil)

			require.Error(t, err, "should return error for 4xx status")
			assert.Nil(t, result, "should not return result on error")
			assert.EqualError(t, err, tt.wantErrMsg)
		})
	}
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_401Unauthorized_ExecuteConversation(t *testing.T) {
	// T005: 401 in ExecuteConversation → "authentication failed"
	mockClient := newMockHTTPClient(401, "", "")
	provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))
	state := workflow.NewConversationState("system")

	result, err := provider.ExecuteConversation(context.Background(), state, "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for 401 status")
	assert.Nil(t, result, "should not return result on error")
	assert.EqualError(t, err, "openai_compatible: authentication failed (HTTP 401)")
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_429RateLimited_ExecuteConversation(t *testing.T) {
	// T005: 429 in ExecuteConversation → "rate limited"
	mockClient := newMockHTTPClient(429, "120", "")
	provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))
	state := workflow.NewConversationState("system")

	result, err := provider.ExecuteConversation(context.Background(), state, "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for 429 status")
	assert.Nil(t, result, "should not return result on error")
	assert.EqualError(t, err, "openai_compatible: rate limited, retry after 120 (HTTP 429)")
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_5xxServerError_ExecuteConversation(t *testing.T) {
	// T005: 5xx in ExecuteConversation → "server error"
	mockClient := newMockHTTPClient(503, "", "")
	provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))
	state := workflow.NewConversationState("system")

	result, err := provider.ExecuteConversation(context.Background(), state, "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for 5xx status")
	assert.Nil(t, result, "should not return result on error")
	assert.EqualError(t, err, "openai_compatible: server error (HTTP 503)")
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_APIKeyNeverInError(t *testing.T) {
	// T005: NFR-002 - API key must never appear in error messages
	tests := []struct {
		name       string
		statusCode int
		apiKey     string
	}{
		{
			name:       "401 with API key should not leak key",
			statusCode: 401,
			apiKey:     "sk-test-secret-key-12345", //nolint:gosec // test fixture value for API key leak detection test
		},
		{ //nolint:gosec // G101: test fixture value for API key leak detection test
			name:       "429 with API key should not leak key",
			statusCode: 429,
			apiKey:     "sk-another-secret-key",
		},
		{ //nolint:gosec // G101: test fixture value for API key leak detection test
			name:       "500 with API key should not leak key",
			statusCode: 500,
			apiKey:     "sk-secret-api-key-xyz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := newMockHTTPClient(tt.statusCode, "", "")
			provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
				"base_url": "http://localhost:11434/v1",
				"model":    "test-model",
				"api_key":  tt.apiKey,
			}, nil, nil)

			require.Error(t, err, "should return error for error status")
			assert.Nil(t, result, "should not return result on error")

			// Critical: API key must never appear in error message
			assert.NotContains(t, err.Error(), tt.apiKey, "error message must not contain API key")
			assert.NotContains(t, err.Error(), "Bearer", "error message must not contain Bearer token prefix")
		})
	}
}

func TestOpenAICompatibleProvider_ContextDeadlineExceeded_Execute(t *testing.T) {
	// T005: Context deadline exceeded → "deadline exceeded" error
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Immediately cancel context

	provider := newTestOpenAICompatibleProvider()

	result, err := provider.Execute(ctx, "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for canceled context")
	assert.Nil(t, result, "should not return result on error")
	assert.Contains(t, err.Error(), "context canceled", "error should indicate context was canceled")
}

func TestOpenAICompatibleProvider_ContextDeadlineExceeded_ExecuteConversation(t *testing.T) {
	// T005: Context deadline exceeded in ExecuteConversation
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Immediately cancel context

	provider := newTestOpenAICompatibleProvider()
	state := workflow.NewConversationState("system")

	result, err := provider.ExecuteConversation(ctx, state, "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for canceled context")
	assert.Nil(t, result, "should not return result on error")
	assert.Contains(t, err.Error(), "context canceled", "error should indicate context was canceled")
}

type openAIContextRun func(context.Context, *OpenAICompatibleProvider, map[string]any, io.Writer, io.Writer) error

func TestOpenAICompatibleProvider_UsesCallerTimeoutContext(t *testing.T) {
	const (
		prompt              = "PRIVATE_PROMPT"
		systemPrompt        = "PRIVATE_SYSTEM_PROMPT"
		conversationMessage = "PRIVATE_CONVERSATION_MESSAGE"
	)

	tests := []struct {
		name string
		run  openAIContextRun
	}{
		{
			name: "execute",
			run: func(ctx context.Context, provider *OpenAICompatibleProvider, runOptions map[string]any, stdout, stderr io.Writer) error {
				_, err := provider.Execute(ctx, prompt, runOptions, stdout, stderr)
				return err
			},
		},
		{
			name: "conversation",
			run: func(ctx context.Context, provider *OpenAICompatibleProvider, runOptions map[string]any, stdout, stderr io.Writer) error {
				state := workflow.NewConversationState(systemPrompt)
				state.Turns = []workflow.Turn{*workflow.NewTurn(workflow.TurnRoleUser, conversationMessage)}
				_, err := provider.ExecuteConversation(ctx, state, prompt, runOptions, stdout, stderr)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testOpenAICallerContext(t, tt.run)
			testOpenAIContextConfidentiality(t, tt.run)
			testOpenAIDefaultTransportContext(t, tt.run)
		})
	}
}

func testOpenAICallerContext(t *testing.T, run openAIContextRun) {
	t.Helper()
	const (
		systemPrompt = "PRIVATE_SYSTEM_PROMPT"
		apiKey       = "PRIVATE_AUTHORIZATION_HEADER"
	)

	successBody := `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	options := map[string]any{
		"base_url":      "http://ollama.local/v1",
		"model":         "test-model",
		"system_prompt": systemPrompt,
		"api_key":       apiKey,
	}

	t.Run("deadline free", func(t *testing.T) {
		doer := &contextCapturingHTTPDoer{statusCode: http.StatusOK, body: successBody}
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(doer)))), &stubToolRouter{})

		require.NoError(t, run(context.Background(), provider, options, nil, nil))
		require.NotNil(t, doer.request)
		_, hasDeadline := doer.request.Context().Deadline()
		assert.False(t, hasDeadline)
	})

	t.Run("parent deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		wantDeadline, ok := ctx.Deadline()
		require.True(t, ok)

		doer := &contextCapturingHTTPDoer{statusCode: http.StatusOK, body: successBody}
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(doer)))), &stubToolRouter{})

		require.NoError(t, run(ctx, provider, options, nil, nil))
		require.NotNil(t, doer.request)
		gotDeadline, gotDeadlineOK := doer.request.Context().Deadline()
		assert.True(t, gotDeadlineOK)
		assert.Equal(t, wantDeadline, gotDeadline)
	})

	t.Run("cancellation preserves identity", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		doer := &contextCapturingHTTPDoer{
			statusCode: http.StatusOK,
			body:       successBody,
			onRequest: func(context.Context) {
				cancel()
			},
		}
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(doer)))), &stubToolRouter{})

		err := run(ctx, provider, options, nil, nil)
		require.NotNil(t, doer.request)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("deadline expiry preserves identity", func(t *testing.T) {
		// Virtual time advances when the transport blocks on the request context.
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			defer cancel()

			doer := &contextCapturingHTTPDoer{
				statusCode: http.StatusOK,
				body:       successBody,
				onRequest: func(requestCtx context.Context) {
					<-requestCtx.Done()
				},
			}
			provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(doer)))), &stubToolRouter{})

			err := run(ctx, provider, options, nil, nil)
			require.NotNil(t, doer.request)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})
}

func testOpenAIContextConfidentiality(t *testing.T, run openAIContextRun) {
	t.Helper()
	const (
		prompt              = "PRIVATE_PROMPT"
		systemPrompt        = "PRIVATE_SYSTEM_PROMPT"
		conversationMessage = "PRIVATE_CONVERSATION_MESSAGE"
		toolArguments       = `{"credential":"PRIVATE_TOOL_ARGUMENT"}`
		authorizationHeader = "Bearer PRIVATE_AUTHORIZATION_HEADER"
		apiKey              = "PRIVATE_AUTHORIZATION_HEADER"
		token               = "PRIVATE_TOKEN"
		otherSecret         = "PRIVATE_OTHER_SECRET"
		rawResponse         = "PRIVATE_RAW_RESPONSE"
	)

	options := map[string]any{
		"base_url":      "http://ollama.local/v1",
		"model":         "test-model",
		"system_prompt": systemPrompt,
		"api_key":       apiKey,
	}

	t.Run("errors remain confidential", func(t *testing.T) {
		// The server deliberately echoes every sensitive request category.
		// Neither public execution mode may reproduce those values in errors
		// or output streams that callers commonly capture as logs.
		doer := &contextCapturingHTTPDoer{
			statusCode: http.StatusInternalServerError,
			body: `{"error":"` + strings.Join([]string{
				rawResponse, systemPrompt, conversationMessage, toolArguments,
				authorizationHeader, apiKey, token, otherSecret,
			}, "|") + `"}`,
		}
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(WithHTTPClient(httpx.NewClient(httpx.WithDoer(doer)))), &stubToolRouter{})
		var stdout, stderr bytes.Buffer

		err := run(context.Background(), provider, options, &stdout, &stderr)
		require.Error(t, err)
		require.NotNil(t, doer.request)
		assert.Equal(t, authorizationHeader, doer.request.Header.Get("Authorization"))
		captured := err.Error() + "\n" + stdout.String() + "\n" + stderr.String()
		for _, secret := range []string{
			prompt, systemPrompt, conversationMessage, toolArguments,
			authorizationHeader, apiKey, token, otherSecret, rawResponse,
		} {
			assert.NotContains(t, captured, secret)
		}
		assert.False(t, errors.Is(err, context.Canceled))
	})
}

type openAITransportStop struct {
	name    string
	newCtx  func() (context.Context, context.CancelFunc)
	wantErr error
}

func testOpenAIDefaultTransportContext(t *testing.T, run openAIContextRun) {
	t.Helper()
	for _, waitPoint := range []string{"response headers", "response body"} {
		testOpenAIUnlimitedTransport(t, run, waitPoint)

		for _, stop := range []openAITransportStop{
			{
				name: "caller deadline stops " + waitPoint,
				newCtx: func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), 100*time.Millisecond)
				},
				wantErr: context.DeadlineExceeded,
			},
			{
				name: "caller cancellation stops " + waitPoint,
				newCtx: func() (context.Context, context.CancelFunc) {
					return context.WithCancel(context.Background())
				},
				wantErr: context.Canceled,
			},
		} {
			testOpenAICanceledTransport(t, run, waitPoint, stop)
		}
	}
}

func testOpenAIUnlimitedTransport(t *testing.T, run openAIContextRun, waitPoint string) {
	t.Helper()
	successBody := "{\"choices\":[{\"message\":{\"content\":\"ok\"}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}"
	t.Run("default transport waits without a configured timeout for "+waitPoint, func(t *testing.T) {
		requestArrived := make(chan struct{})
		releaseResponse := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if waitPoint == "response body" {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
			}
			close(requestArrived)
			select {
			case <-releaseResponse:
				if waitPoint == "response headers" {
					w.WriteHeader(http.StatusOK)
				}
				_, _ = io.WriteString(w, successBody)
			case <-request.Context().Done():
			}
		}))
		defer server.Close()

		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), &stubToolRouter{})
		localOptions := map[string]any{"base_url": server.URL, "model": "test-model"}
		finished := make(chan error, 1)
		go func() {
			finished <- run(context.Background(), provider, localOptions, nil, nil)
		}()

		select {
		case <-requestArrived:
		case <-time.After(2 * time.Second):
			t.Fatal("provider request did not reach the local endpoint")
		}
		select {
		case err := <-finished:
			t.Fatalf("deadline-free request stopped while waiting for %s: %v", waitPoint, err)
		case <-time.After(100 * time.Millisecond):
		}
		close(releaseResponse)
		require.NoError(t, <-finished)
	})
}

func testOpenAICanceledTransport(t *testing.T, run openAIContextRun, waitPoint string, stop openAITransportStop) {
	t.Helper()

	t.Run(stop.name, func(t *testing.T) {
		requestArrived := make(chan struct{})
		releaseResponse := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if waitPoint == "response body" {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
			}
			close(requestArrived)
			<-releaseResponse
		}))
		defer server.Close()
		defer close(releaseResponse)

		ctx, cancel := stop.newCtx()
		defer cancel()
		provider := requireBoundOpenAIProvider(t, NewOpenAICompatibleProvider(), &stubToolRouter{})
		localOptions := map[string]any{"base_url": server.URL, "model": "test-model"}
		finished := make(chan error, 1)
		go func() {
			finished <- run(ctx, provider, localOptions, nil, nil)
		}()

		select {
		case <-requestArrived:
		case <-time.After(2 * time.Second):
			t.Fatal("provider request did not reach the local endpoint")
		}
		if errors.Is(stop.wantErr, context.Canceled) {
			cancel()
		}
		select {
		case err := <-finished:
			assert.ErrorIs(t, err, stop.wantErr)
		case <-time.After(2 * time.Second):
			t.Fatalf("provider did not stop while waiting for %s", waitPoint)
		}
	})
}

func TestOpenAICompatibleProvider_HTTPErrorMapping_UnexpectedStatus_Execute(t *testing.T) {
	// T005: Edge case - non-standard status codes still report with status number
	mockClient := newMockHTTPClient(418, "", "") // 418 I'm a teapot
	provider := NewOpenAICompatibleProvider(WithHTTPClient(mockClient))

	result, err := provider.Execute(context.Background(), "test prompt", map[string]any{
		"base_url": "http://localhost:11434/v1",
		"model":    "test-model",
	}, nil, nil)

	require.Error(t, err, "should return error for unexpected status")
	assert.Nil(t, result, "should not return result on error")
	assert.EqualError(t, err, "openai_compatible: unexpected status (HTTP 418)")
}

func init() { //nolint:gochecknoinits // registers provider conformance case before tests run
	registerProviderConformance("openai_compatible", providerConformanceCase{
		fixture: providerConformanceFixture{
			output:        `{"ok":true}`,
			displayOutput: `{"object":"chat.completion.chunk","choices":[{"message":{"content":"display text"}}]}`,
			wantText:      `{"ok":true}`,
			wantDisplay:   "display text",
			wantTokens:    20,
			validModel:    "test-model",
		},
		build: func(t *testing.T, output string, h *conformanceHarness) conformanceProvider {
			h.openAI = newConformanceOpenAIServer(t, output)
			return NewOpenAICompatibleProvider(
				WithHTTPClient(httpx.NewClient(httpx.WithDoer(h.openAI.server.Client()))),
			)
		},
		defaultOptions: func(server *conformanceOpenAIServer, fixture providerConformanceFixture) map[string]any {
			return map[string]any{"base_url": server.server.URL, "model": fixture.validModel}
		},
	})
}
