package agents

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Component: C025 - T008 - Unit Tests for OpenCodeProvider (WITHOUT integration build tag)
// These tests use MockCLIExecutor to avoid external CLI dependencies

func TestOpenCodeProvider_Execute_Success(t *testing.T) {
	tests := []struct {
		name       string
		prompt     string
		options    map[string]any
		mockStdout []byte
		wantOutput string
	}{
		{
			name:       "simple prompt",
			prompt:     "Create a function",
			mockStdout: []byte("function created"),
			wantOutput: "function created",
		},
		{
			name:       "large output",
			prompt:     "generate",
			mockStdout: []byte("This is a very long output " + string(make([]byte, 1000))),
			wantOutput: "This is a very long output " + string(make([]byte, 1000)),
		},
		{
			name:       "empty output",
			prompt:     "silent",
			mockStdout: []byte(""),
			wantOutput: " ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput(tt.mockStdout, nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, "opencode", result.Provider)
			assert.Equal(t, tt.wantOutput, result.Output)
			// Token estimation is ~4 chars per token
			expectedTokens := len(tt.wantOutput) / 4
			assert.Equal(t, expectedTokens, result.Tokens)
			assert.False(t, result.StartedAt.IsZero())
			assert.False(t, result.CompletedAt.IsZero())
			assert.True(t, result.CompletedAt.After(result.StartedAt) || result.CompletedAt.Equal(result.StartedAt))
		})
	}
}

func TestOpenCodeProvider_Execute_EmptyPrompt(t *testing.T) {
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
			mockExec := mocks.NewMockCLIExecutor()
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), tt.prompt, nil, nil, nil)

			assert.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenCodeProvider_Execute_ValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		prompt  string
		options map[string]any
		wantErr string
	}{
		{
			name:    "invalid agent type",
			prompt:  "test",
			options: map[string]any{"agent": 1},
			wantErr: "agent must be a string",
		},
		{
			name:    "permissions without an agent",
			prompt:  "test",
			options: map[string]any{"permissions": "deny"},
			wantErr: "permissions requires agent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)

			assert.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenCodeProvider_Execute_ContextErrors(t *testing.T) {
	tests := []struct {
		name    string
		ctxFunc func() context.Context
		wantErr string
	}{
		{
			name: "canceled context",
			ctxFunc: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantErr: "context canceled",
		},
		{
			name: "deadline exceeded context",
			ctxFunc: func() context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-1*time.Hour))
				defer cancel()
				return ctx
			},
			wantErr: "deadline exceeded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(tt.ctxFunc(), "test prompt", nil, nil, nil)

			assert.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenCodeProvider_Execute_CLIErrors(t *testing.T) {
	tests := []struct {
		name    string
		mockErr error
		wantErr string
	}{
		{
			name:    "command not found",
			mockErr: errors.New("executable file not found"),
			wantErr: "opencode execution failed",
		},
		{
			name:    "permission denied",
			mockErr: errors.New("permission denied"),
			wantErr: "opencode execution failed",
		},
		{
			name:    "generic error",
			mockErr: errors.New("something went wrong"),
			wantErr: "opencode execution failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetError(tt.mockErr)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), "test prompt", nil, nil, nil)

			assert.Error(t, err)
			require.NotNil(t, result)
			assert.Equal(t, " ", result.Output)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenCodeProvider_Execute_StdoutStderr(t *testing.T) {
	tests := []struct {
		name       string
		mockStdout []byte
		mockStderr []byte
		wantOutput string
	}{
		{
			name:       "stdout only",
			mockStdout: []byte("output"),
			mockStderr: nil,
			wantOutput: "output",
		},
		{
			name:       "stderr only",
			mockStdout: nil,
			mockStderr: []byte("error"),
			wantOutput: "error",
		},
		{
			name:       "both stdout and stderr",
			mockStdout: []byte("output"),
			mockStderr: []byte("warning"),
			wantOutput: "outputwarning",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput(tt.mockStdout, tt.mockStderr)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), "test prompt", nil, nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantOutput, result.Output)
		})
	}
}

func TestOpenCodeProvider_Execute_TokenEstimation(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		wantTokens int
	}{
		{
			name:       "empty output",
			output:     "",
			wantTokens: 0,
		},
		{
			name:       "short output",
			output:     "test",
			wantTokens: 1,
		},
		{
			name:       "medium output",
			output:     "This is a test output",
			wantTokens: 5,
		},
		{
			name:       "long output",
			output:     string(make([]byte, 400)),
			wantTokens: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte(tt.output), nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), "test prompt", nil, nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantTokens, result.Tokens)
		})
	}
}

func TestOpenCodeProvider_Execute_Timestamps(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("test output"), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	before := time.Now()
	result, err := provider.Execute(context.Background(), "test prompt", nil, nil, nil)
	after := time.Now()

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.StartedAt.IsZero())
	assert.False(t, result.CompletedAt.IsZero())
	assert.True(t, result.StartedAt.After(before) || result.StartedAt.Equal(before))
	assert.True(t, result.StartedAt.Before(after) || result.StartedAt.Equal(after))
	assert.True(t, result.CompletedAt.After(result.StartedAt) || result.CompletedAt.Equal(result.StartedAt))
	assert.True(t, result.CompletedAt.Before(after) || result.CompletedAt.Equal(after))
}

func TestOpenCodeProvider_Execute_ProviderName(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("test output"), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	result, err := provider.Execute(context.Background(), "test prompt", nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "opencode", result.Provider)
}

func TestOpenCodeProvider_Execute_JSONDetection(t *testing.T) {
	tests := []struct {
		name         string
		mockOutput   []byte
		wantResponse map[string]any
	}{
		{
			name:         "valid json object",
			mockOutput:   []byte(`{"status":"ok"}`),
			wantResponse: map[string]any{"status": "ok"},
		},
		{
			name:         "json with nested objects",
			mockOutput:   []byte(`{"result":{"count":42,"items":["a","b"]}}`),
			wantResponse: map[string]any{"result": map[string]any{"count": float64(42), "items": []any{"a", "b"}}},
		},
		{
			name:         "non-json response",
			mockOutput:   []byte("plain text"),
			wantResponse: nil,
		},
		{
			name:         "json with whitespace",
			mockOutput:   []byte("\n  {\"key\":\"value\"}  \n"),
			wantResponse: map[string]any{"key": "value"},
		},
		{
			name:         "malformed json",
			mockOutput:   []byte(`{"incomplete`),
			wantResponse: nil,
		},
		{
			name:         "json array (not detected)",
			mockOutput:   []byte(`["item1","item2"]`),
			wantResponse: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput(tt.mockOutput, nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			// F082: Response auto-detection only runs under explicit output_format: json.
			result, err := provider.Execute(context.Background(), "test prompt", map[string]any{"output_format": "json"}, nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			if tt.wantResponse != nil {
				assert.Equal(t, tt.wantResponse, result.Response)
			} else {
				assert.Nil(t, result.Response)
			}
		})
	}
}

func TestOpenCodeProvider_Name(t *testing.T) {
	provider := NewOpenCodeProvider()
	assert.Equal(t, "opencode", provider.Name())
}

func TestOpenCodeProvider_Validate_Success(t *testing.T) {
	provider := NewOpenCodeProvider()
	err := provider.Validate()
	// This test depends on system state (whether opencode CLI is installed)
	// We just verify it doesn't panic and returns either nil or an error
	if err != nil {
		assert.Contains(t, err.Error(), "opencode CLI not found")
	}
}

func TestOpenCodeProvider_NewOpenCodeProvider_DefaultExecutor(t *testing.T) {
	provider := NewOpenCodeProvider()
	require.NotNil(t, provider)
	assert.NotNil(t, provider.executor)
	assert.Equal(t, "opencode", provider.Name())
}

func TestOpenCodeProvider_NewOpenCodeProviderWithOptions(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	require.NotNil(t, provider)
	assert.Equal(t, mockExec, provider.executor)
	assert.Equal(t, "opencode", provider.Name())
}

func TestOpenCodeProvider_Execute_CLIArguments(t *testing.T) {
	tests := []struct {
		name        string
		prompt      string
		options     map[string]any
		wantCmdName string
		wantCmdArgs []string
	}{
		{
			name:        "basic prompt with run subcommand and format flag",
			prompt:      "test prompt",
			options:     nil,
			wantCmdName: "opencode",
			wantCmdArgs: []string{"run", "--format", "json", "--", "test prompt"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte("ok"), nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			_, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)
			require.NoError(t, err)

			// Verify the CLI arguments
			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, tt.wantCmdName, calls[0].Name)
			assert.Equal(t, tt.wantCmdArgs, calls[0].Args)
		})
	}
}

// T006: Verify --format json flag is always passed to OpenCode Execute (FR-005)
func TestOpenCodeProvider_Execute_FormatJSONFlag(t *testing.T) {
	tests := []struct {
		name    string
		prompt  string
		options map[string]any
	}{
		{
			name:    "no options",
			prompt:  "test",
			options: nil,
		},
		{
			name:    "with model option",
			prompt:  "test",
			options: map[string]any{"model": "gpt-4o"},
		},
		{
			name:    "with multiple options",
			prompt:  "test",
			options: map[string]any{"model": "gpt-4", "output_format": "json"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			_, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)
			require.NoError(t, err)

			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)

			assert.Contains(t, calls[0].Args, "--format")
			formatIdx := -1
			for i, arg := range calls[0].Args {
				if arg == "--format" {
					formatIdx = i
					break
				}
			}
			require.NotEqual(t, -1, formatIdx, "expected --format flag to be present")
			require.Less(t, formatIdx+1, len(calls[0].Args), "expected --format to have a value")
			assert.Equal(t, "json", calls[0].Args[formatIdx+1])
		})
	}
}

// T006: Verify --model flag is passed when model option is provided (FR-006)
func TestOpenCodeProvider_Execute_ModelFlag(t *testing.T) {
	tests := []struct {
		name         string
		prompt       string
		options      map[string]any
		wantHasModel bool
		wantModel    string
	}{
		{
			name:         "model provided",
			prompt:       "test",
			options:      map[string]any{"model": "gpt-4o"},
			wantHasModel: true,
			wantModel:    "gpt-4o",
		},
		{
			name:         "model provided as latest",
			prompt:       "test",
			options:      map[string]any{"model": "gpt-4o-latest"},
			wantHasModel: true,
			wantModel:    "gpt-4o-latest",
		},
		{
			name:         "no model option",
			prompt:       "test",
			options:      nil,
			wantHasModel: false,
		},
		{
			name:         "empty options",
			prompt:       "test",
			options:      map[string]any{},
			wantHasModel: false,
		},
		{
			name:         "model with other options",
			prompt:       "test",
			options:      map[string]any{"model": "gpt-3.5-turbo", "framework": "react"},
			wantHasModel: true,
			wantModel:    "gpt-3.5-turbo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte("ok"), nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			_, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)
			require.NoError(t, err)

			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)

			if tt.wantHasModel {
				require.Contains(t, calls[0].Args, "--model", "expected --model flag")
				modelIdx := -1
				for i, arg := range calls[0].Args {
					if arg == "--model" {
						modelIdx = i
						break
					}
				}
				require.NotEqual(t, -1, modelIdx)
				require.Less(t, modelIdx+1, len(calls[0].Args))
				assert.Equal(t, tt.wantModel, calls[0].Args[modelIdx+1])
			} else {
				assert.NotContains(t, calls[0].Args, "--model", "expected no --model flag")
			}
		})
	}
}

// T006: Verify --format json and --model work correctly in ExecuteConversation (FR-006)
func TestOpenCodeProvider_ExecuteConversation_FormatAndModelFlags(t *testing.T) {
	tests := []struct {
		name          string
		prompt        string
		options       map[string]any
		wantHasFormat bool
		wantHasModel  bool
		wantModel     string
		sessionID     string
	}{
		{
			name:          "first turn with model",
			prompt:        "test",
			options:       map[string]any{"model": "gpt-4o"},
			wantHasFormat: true,
			wantHasModel:  true,
			wantModel:     "gpt-4o",
			sessionID:     "",
		},
		{
			name:          "first turn without model",
			prompt:        "test",
			options:       nil,
			wantHasFormat: true,
			wantHasModel:  false,
			sessionID:     "",
		},
		{
			name:          "resume with model",
			prompt:        "test",
			options:       map[string]any{"model": "gpt-3.5-turbo"},
			wantHasFormat: true,
			wantHasModel:  true,
			wantModel:     "gpt-3.5-turbo",
			sessionID:     "opencode-12345",
		},
		{
			name:          "resume without model",
			prompt:        "test",
			options:       map[string]any{},
			wantHasFormat: true,
			wantHasModel:  false,
			sessionID:     "opencode-67890",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte(`Session: opencode-12345\n{"status":"ok"}`), nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			state := &workflow.ConversationState{
				Turns:     []workflow.Turn{},
				SessionID: tt.sessionID,
			}

			_, err := provider.ExecuteConversation(context.Background(), state, tt.prompt, tt.options, nil, nil)
			require.NoError(t, err)

			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)

			if tt.wantHasFormat {
				assert.Contains(t, calls[0].Args, "--format")
				formatIdx := -1
				for i, arg := range calls[0].Args {
					if arg == "--format" {
						formatIdx = i
						break
					}
				}
				require.NotEqual(t, -1, formatIdx)
				require.Less(t, formatIdx+1, len(calls[0].Args))
				assert.Equal(t, "json", calls[0].Args[formatIdx+1])
			}

			if tt.wantHasModel {
				require.Contains(t, calls[0].Args, "--model")
				modelIdx := -1
				for i, arg := range calls[0].Args {
					if arg == "--model" {
						modelIdx = i
						break
					}
				}
				require.NotEqual(t, -1, modelIdx)
				require.Less(t, modelIdx+1, len(calls[0].Args))
				assert.Equal(t, tt.wantModel, calls[0].Args[modelIdx+1])
			} else {
				assert.NotContains(t, calls[0].Args, "--model")
			}
		})
	}
}

// T013: Verify --dangerously-skip-permissions is passed to OpenCode CLI when set (FR-009)
func TestOpenCodeProvider_Execute_DangerouslySkipPermissions_Flag(t *testing.T) {
	tests := []struct {
		name     string
		options  map[string]any
		wantFlag bool
	}{
		{
			name:     "dangerously_skip_permissions true",
			options:  map[string]any{"dangerously_skip_permissions": true},
			wantFlag: true,
		},
		{
			name:     "dangerously_skip_permissions false",
			options:  map[string]any{"dangerously_skip_permissions": false},
			wantFlag: false,
		},
		{
			name:     "no dangerously_skip_permissions",
			options:  nil,
			wantFlag: false,
		},
		{
			name:     "with other options but no dangerously_skip_permissions",
			options:  map[string]any{"model": "gpt-4o", "framework": "react"},
			wantFlag: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)

			provider := NewOpenCodeProviderWithOptions(
				WithOpenCodeExecutor(mockExec),
			)

			_, err := provider.Execute(context.Background(), "test prompt", tt.options, nil, nil)
			require.NoError(t, err)

			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)

			hasFlag := slices.Contains(calls[0].Args, "--dangerously-skip-permissions")

			if tt.wantFlag {
				assert.True(t, hasFlag, "expected --dangerously-skip-permissions to be present in CLI args")
			} else {
				assert.False(t, hasFlag, "expected --dangerously-skip-permissions to be absent when not enabled")
			}
		})
	}
}

// T013: Verify --dangerously-skip-permissions is also wired in ExecuteConversation (FR-009)
func TestOpenCodeProvider_ExecuteConversation_DangerouslySkipPermissions_Flag(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok","session_id":"opencode-123"}`), nil)

	provider := NewOpenCodeProviderWithOptions(
		WithOpenCodeExecutor(mockExec),
	)

	state := &workflow.ConversationState{
		Turns:     []workflow.Turn{},
		SessionID: "",
	}

	options := map[string]any{
		"dangerously_skip_permissions": true,
	}

	_, err := provider.ExecuteConversation(context.Background(), state, "Generate code", options, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)

	assert.Contains(t, calls[0].Args, "--dangerously-skip-permissions",
		"ExecuteConversation must pass --dangerously-skip-permissions when option is true")
}

// T013: Verify dangerously_skip_permissions with other options all land in CLI args (FR-009)
func TestOpenCodeProvider_Execute_DangerouslySkipPermissions_WithOtherOptions(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)

	provider := NewOpenCodeProviderWithOptions(
		WithOpenCodeExecutor(mockExec),
	)

	options := map[string]any{
		"dangerously_skip_permissions": true,
		"model":                        "gpt-4o",
	}

	_, err := provider.Execute(context.Background(), "test", options, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)

	assert.Contains(t, calls[0].Args, "--dangerously-skip-permissions")
	assert.Contains(t, calls[0].Args, "--model")
	assert.Contains(t, calls[0].Args, "gpt-4o")
}

// Regression: NDJSON envelope (step_start/text/step_finish) must not leak into result.Output.
func TestOpenCodeProvider_Execute_JSONFormat_NDJSONStreamEvents(t *testing.T) {
	agentJSON := `{"colors":["red","blue"]}`
	textPart, err := json.Marshal(map[string]any{
		"type": "text",
		"part": map[string]any{"text": agentJSON},
	})
	require.NoError(t, err)

	ndjson := strings.Join([]string{
		`{"type":"step_start","sessionID":"ses_1","part":{}}`,
		string(textPart),
		`{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":6,"output":4,"total":10},"cost":0.001}}`,
	}, "\n")

	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(ndjson), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	result, err := provider.Execute(context.Background(), "list 2 colors as JSON",
		map[string]any{"output_format": "json"}, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, agentJSON, result.Output)
	// The provider reports what the turn cost; callers surface it as the step price.
	require.NotNil(t, result.CostUSD)
	assert.InDelta(t, 0.001, *result.CostUSD, 1e-9)

	var parsed any
	require.NoError(t, json.Unmarshal([]byte(result.Output), &parsed))
}

func TestExtractOpenCodeTokenUsageAggregatesStepFinishCosts(t *testing.T) {
	log := mocks.NewMockLogger()
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeLogger(log))

	t.Run("out-of-range cost preserves tokens", func(t *testing.T) {
		usage := provider.extractOpenCodeTokenUsage(
			`{"type":"step_finish","part":{"tokens":{"input":6,"output":4,"total":10},"cost":1e1000}}`,
		)

		require.NotNil(t, usage)
		assert.Equal(t, 6, usage.InputTokens)
		assert.Equal(t, 4, usage.OutputTokens)
		assert.Equal(t, 10, usage.TotalTokens)
		assert.Nil(t, usage.CostUSD)
	})

	output := strings.Join([]string{
		`{"type":"step_finish","part":{"tokens":{"input":1,"output":1,"total":2},"cost":0.001}}`,
		`{"type":"step_finish","part":{"tokens":{"input":2,"output":1,"total":3}}}`,
		`{"type":"step_finish","part":{"tokens":{"input":3,"output":1,"total":4},"cost":"invalid"}}`,
		`{"type":"step_finish","part":{"tokens":{"input":4,"output":1,"total":5},"cost":0}}`,
		`{"type":"step_finish","part":{"tokens":{"input":5,"output":1,"total":6},"cost":0.002}}`,
	}, "\n")

	usage := provider.extractOpenCodeTokenUsage(output)

	require.NotNil(t, usage)
	require.NotNil(t, usage.CostUSD)
	assert.InDelta(t, 0.003, *usage.CostUSD, 1e-9)
	assert.Empty(t, log.GetMessages(), "invalid cost data must not expose provider output through logs")
}

func TestOpenCodeProvider_ExtractTokenUsageCostPresence(t *testing.T) {
	provider := NewOpenCodeProvider()
	tests := []struct {
		name     string
		costJSON string
		wantCost *float64
	}{
		{name: "unreported"},
		{name: "non-numeric", costJSON: `,"cost":"bad"`},
		{name: "reported zero", costJSON: `,"cost":0`, wantCost: float64Ptr(0)},
		{name: "reported positive", costJSON: `,"cost":0.001`, wantCost: float64Ptr(0.001)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := provider.extractOpenCodeTokenUsage(
				`{"type":"step_finish","part":{"tokens":{"input":6,"output":4,"total":10}` + tt.costJSON + `}}`,
			)
			require.NotNil(t, usage)
			assertOptionalCost(t, tt.wantCost, usage.CostUSD)
		})
	}
}

func init() { //nolint:gochecknoinits // registers provider conformance case before tests run
	registerProviderConformance("opencode", providerConformanceCase{
		fixture: providerConformanceFixture{
			output: `{"type":"step_start","sessionID":"session-opencode"}` + "\n" +
				`{"type":"text","part":{"text":"{\"ok\":true}"}}` + "\n" +
				`{"type":"step_finish","part":{"tokens":{"input":12,"output":8,"total":20},"cost":0.25}}`,
			jsonOutput:  `{"ok":true}`,
			sessionID:   "session-opencode",
			wantText:    `{"ok":true}`,
			wantDisplay: `{"ok":true}`,
			wantTokens:  20,
			wantCost:    0.25,
			validModel:  "test-model",
		},
		build: func(_ *testing.T, _ string, h *conformanceHarness) conformanceProvider {
			return NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(h.exec))
		},
	})
}
