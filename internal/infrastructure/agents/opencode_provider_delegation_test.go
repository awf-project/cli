package agents

import (
	"context"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T005: Test OpenCodeProvider delegation to baseCLIProvider
// These tests verify that buildExecuteArgs and buildConversationArgs
// correctly construct CLI arguments that are passed to baseCLIProvider.

func TestOpenCodeProvider_buildExecuteArgs_HappyPath(t *testing.T) {
	provider := NewOpenCodeProvider()

	tests := []struct {
		name     string
		prompt   string
		options  map[string]any
		wantArgs []string
	}{
		{
			name:     "basic prompt with no options",
			prompt:   "Create a HTTP server",
			options:  nil,
			wantArgs: []string{"run", "--format", "json", "--", "Create a HTTP server"},
		},
		{
			name:     "prompt with output_format json",
			prompt:   "generate code",
			options:  map[string]any{"output_format": "json"},
			wantArgs: []string{"run", "--format", "json", "--", "generate code"},
		},
		{
			name:     "prompt with output_format text",
			prompt:   "test prompt",
			options:  map[string]any{"output_format": "text"},
			wantArgs: []string{"run", "--format", "json", "--", "test prompt"},
		},
		{
			name:     "special characters in prompt",
			prompt:   `What's the best way to "deploy" & scale?`,
			options:  nil,
			wantArgs: []string{"run", "--format", "json", "--", `What's the best way to "deploy" & scale?`},
		},
		{
			name:     "empty options map",
			prompt:   "test",
			options:  map[string]any{},
			wantArgs: []string{"run", "--format", "json", "--", "test"},
		},
		{
			name:     "prompt that looks like a flag stays the prompt",
			prompt:   "--help",
			options:  nil,
			wantArgs: []string{"run", "--format", "json", "--", "--help"},
		},
		{
			name:     "system_prompt is inlined into the message",
			prompt:   "review the diff",
			options:  map[string]any{"system_prompt": "You review code."},
			wantArgs: []string{"run", "--format", "json", "--", "You review code.\n\nreview the diff"},
		},
		{
			name:     "agent option",
			prompt:   "review the diff",
			options:  map[string]any{"agent": "plan"},
			wantArgs: []string{"run", "--format", "json", "--agent", "plan", "--", "review the diff"},
		},
		{
			name:    "model and agent options",
			prompt:  "review the diff",
			options: map[string]any{"model": "anthropic/claude-sonnet-4", "agent": "reviewer"},
			wantArgs: []string{
				"run", "--format", "json",
				"--model", "anthropic/claude-sonnet-4",
				"--agent", "reviewer",
				"--", "review the diff",
			},
		},
		{
			name:     "empty agent option is not passed",
			prompt:   "test",
			options:  map[string]any{"agent": ""},
			wantArgs: []string{"run", "--format", "json", "--", "test"},
		},
		{
			name:    "files are attached in order, each as a single argument",
			prompt:  "summarize",
			options: map[string]any{"files": []any{"a.md", "--help"}},
			wantArgs: []string{
				"run", "--format", "json",
				"--file=a.md", "--file=--help",
				"--", "summarize",
			},
		},
		{
			name:     "archived session",
			prompt:   "test",
			options:  map[string]any{"archived": true},
			wantArgs: []string{"run", "--format", "json", "--archived", "--", "test"},
		},
		{
			name:     "dangerously_skip_permissions",
			prompt:   "test",
			options:  map[string]any{"dangerously_skip_permissions": true},
			wantArgs: []string{"run", "--format", "json", "--dangerously-skip-permissions", "--", "test"},
		},
		{
			name:    "permissions run a private server",
			prompt:  "test",
			options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "deny"}}},
			wantArgs: []string{
				"run", "--format", "json",
				"--agent", "plan",
				"--standalone",
				"--", "test",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args, err := provider.buildExecuteArgs(tt.prompt, tt.options)
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, args, "CLI arguments should match expected format")
		})
	}
}

func TestOpenCodeProvider_buildConversationArgs_HappyPath(t *testing.T) {
	provider := NewOpenCodeProvider()

	tests := []struct {
		name           string
		stateSessionID string
		stateTurns     []workflow.Turn
		prompt         string
		options        map[string]any
		wantArgs       []string
	}{
		{
			name:       "new conversation with no session",
			stateTurns: []workflow.Turn{},
			prompt:     "Hello",
			wantArgs:   []string{"run", "--format", "json", "--", "Hello"},
		},
		{
			name:           "resume conversation with session ID",
			stateSessionID: "session-xyz-123",
			stateTurns:     []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "previous"}},
			prompt:         "Continue",
			wantArgs:       []string{"run", "--format", "json", "-s", "session-xyz-123", "--", "Continue"},
		},
		{
			name:       "conversation with model option",
			stateTurns: []workflow.Turn{},
			prompt:     "test",
			options:    map[string]any{"model": "gpt-4"},
			wantArgs:   []string{"run", "--format", "json", "--model", "gpt-4", "--", "test"},
		},
		{
			name:       "conversation when turns exist but no session ID",
			stateTurns: []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "first"}, {Role: workflow.TurnRoleAssistant, Content: "response"}},
			prompt:     "next",
			wantArgs:   []string{"run", "--format", "json", "-c", "--", "next"},
		},
		{
			name:           "resume with output_format json",
			stateSessionID: "sess-abc",
			stateTurns:     []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "prev"}},
			prompt:         "continue",
			options:        map[string]any{"output_format": "json"},
			wantArgs:       []string{"run", "--format", "json", "-s", "sess-abc", "--", "continue"},
		},
		{
			name:       "new conversation with agent option",
			stateTurns: []workflow.Turn{},
			prompt:     "review",
			options:    map[string]any{"agent": "plan"},
			wantArgs:   []string{"run", "--format", "json", "--agent", "plan", "--", "review"},
		},
		{
			name:           "resumed conversation keeps the agent option",
			stateSessionID: "sess-abc",
			stateTurns:     []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "prev"}},
			prompt:         "continue",
			options:        map[string]any{"agent": "plan"},
			wantArgs:       []string{"run", "--format", "json", "--agent", "plan", "-s", "sess-abc", "--", "continue"},
		},
		{
			name:       "first turn prompt that looks like a flag stays the prompt",
			stateTurns: []workflow.Turn{},
			prompt:     "-c",
			wantArgs:   []string{"run", "--format", "json", "--", "-c"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &workflow.ConversationState{
				SessionID: tt.stateSessionID,
				Turns:     tt.stateTurns,
			}
			args, err := provider.buildConversationArgs(state, tt.prompt, tt.options)
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, args, "CLI arguments should match expected format")
		})
	}
}

func TestOpenCodeProvider_extractSessionID_HappyPath(t *testing.T) {
	provider := NewOpenCodeProvider()

	tests := []struct {
		name       string
		output     string
		wantID     string
		wantErr    bool
		wantErrMsg string
	}{
		{
			name:    "extract session ID from step_start event",
			output:  `{"type":"step_start","sessionID":"sess-123-abc"}`,
			wantID:  "sess-123-abc",
			wantErr: false,
		},
		{
			name:    "extract session ID with additional NDJSON events",
			output:  "{\"type\":\"init\"}\n{\"type\":\"step_start\",\"sessionID\":\"my-session-id\"}\n{\"type\":\"complete\"}",
			wantID:  "my-session-id",
			wantErr: false,
		},
		{
			name:    "extract from mixed NDJSON with blank lines",
			output:  "\n{\"type\":\"init\"}\n\n{\"type\":\"step_start\",\"sessionID\":\"xyz789\"}\n",
			wantID:  "xyz789",
			wantErr: false,
		},
		{
			name:       "no step_start event",
			output:     `{"type":"init"}\n{"type":"complete"}`,
			wantErr:    true,
			wantErrMsg: "step_start",
		},
		{
			name:       "step_start without sessionID field",
			output:     `{"type":"step_start","name":"test"}`,
			wantErr:    true,
			wantErrMsg: "sessionID",
		},
		{
			name:       "step_start with empty sessionID",
			output:     `{"type":"step_start","sessionID":""}`,
			wantErr:    true,
			wantErrMsg: "sessionID",
		},
		{
			name:       "step_start with non-string sessionID",
			output:     `{"type":"step_start","sessionID":123}`,
			wantErr:    true,
			wantErrMsg: "sessionID",
		},
		{
			name:       "empty output",
			output:     "",
			wantErr:    true,
			wantErrMsg: "step_start",
		},
		{
			name:       "invalid JSON",
			output:     `{invalid json}`,
			wantErr:    true,
			wantErrMsg: "step_start",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := provider.extractSessionID(tt.output)

			if tt.wantErr {
				assert.Error(t, err, "should return error")
				assert.Contains(t, err.Error(), tt.wantErrMsg, "error message should contain expected text")
			} else {
				require.NoError(t, err, "should not return error")
				assert.Equal(t, tt.wantID, id, "session ID should match")
			}
		})
	}
}

func TestOpenCodeProvider_Execute_DelegatesCorrectly(t *testing.T) {
	tests := []struct {
		name         string
		prompt       string
		options      map[string]any
		mockStdout   []byte
		mockStderr   []byte
		wantOutput   string
		wantProvider string
		wantErr      bool
	}{
		{
			name:         "simple execution",
			prompt:       "Create a function",
			options:      nil,
			mockStdout:   []byte("function created"),
			mockStderr:   []byte(""),
			wantOutput:   "function created",
			wantProvider: "opencode",
			wantErr:      false,
		},
		{
			name:         "execution with options",
			prompt:       "Build API",
			options:      map[string]any{"model": "gpt-4o"},
			mockStdout:   []byte("API created"),
			mockStderr:   []byte(""),
			wantOutput:   "API created",
			wantProvider: "opencode",
			wantErr:      false,
		},
		{
			name:         "execution with stderr",
			prompt:       "test",
			options:      nil,
			mockStdout:   []byte("output"),
			mockStderr:   []byte("warning"),
			wantOutput:   "outputwarning",
			wantProvider: "opencode",
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput(tt.mockStdout, tt.mockStderr)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			result, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err, "should not return error")
				require.NotNil(t, result, "result should not be nil")
				assert.Equal(t, tt.wantProvider, result.Provider)
				assert.Equal(t, tt.wantOutput, result.Output)
				assert.True(t, result.TokensEstimated, "TokensEstimated should be true")
			}
		})
	}
}

func TestOpenCodeProvider_ExecuteConversation_DelegatesCorrectly(t *testing.T) {
	tests := []struct {
		name         string
		sessionID    string
		prompt       string
		options      map[string]any
		mockOutput   []byte
		wantOutput   string
		wantProvider string
		wantErr      bool
	}{
		{
			name:         "new conversation",
			sessionID:    "",
			prompt:       "Hello",
			options:      nil,
			mockOutput:   []byte(`{"type":"step_start","sessionID":"new-sess"}\nHello response`),
			wantOutput:   "Hello response",
			wantProvider: "opencode",
			wantErr:      false,
		},
		{
			name:         "resume conversation with session",
			sessionID:    "existing-sess",
			prompt:       "Continue",
			options:      nil,
			mockOutput:   []byte(`{"type":"step_start","sessionID":"existing-sess"}\nContinued response`),
			wantOutput:   "Continued response",
			wantProvider: "opencode",
			wantErr:      false,
		},
		{
			name:         "conversation with options",
			sessionID:    "",
			prompt:       "test",
			options:      map[string]any{"model": "gpt-4"},
			mockOutput:   []byte(`{"type":"step_start","sessionID":"sess-opt"}\nResponse`),
			wantOutput:   "Response",
			wantProvider: "opencode",
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput(tt.mockOutput, nil)
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			state := &workflow.ConversationState{
				SessionID: tt.sessionID,
				Turns:     []workflow.Turn{},
			}
			result, err := provider.ExecuteConversation(context.Background(), state, tt.prompt, tt.options, nil, nil)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err, "should not return error")
				require.NotNil(t, result, "result should not be nil")
				assert.Equal(t, tt.wantProvider, result.Provider)
				assert.NotEmpty(t, result.Output)
				assert.True(t, result.TokensEstimated, "TokensEstimated should be true")
			}
		})
	}
}

func TestOpenCodeProvider_Execute_EmptyPrompt_Error(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	result, err := provider.Execute(context.Background(), "", nil, nil, nil)

	assert.Error(t, err, "should error on empty prompt")
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "prompt", "error should mention prompt")
}

func TestOpenCodeProvider_ExecuteConversation_EmptyPrompt_Error(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	state := &workflow.ConversationState{
		SessionID: "",
		Turns:     []workflow.Turn{},
	}
	result, err := provider.ExecuteConversation(context.Background(), state, "", nil, nil, nil)

	assert.Error(t, err, "should error on empty prompt")
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "prompt", "error should mention prompt")
}

func TestOpenCodeProvider_ExecuteConversation_NilState_Error(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	result, err := provider.ExecuteConversation(context.Background(), nil, "test", nil, nil, nil)

	assert.Error(t, err, "should error on nil state")
	assert.Nil(t, result)
}

func TestOpenCodeProvider_validateOpenCodeOptions_InvalidTypes(t *testing.T) {
	manyFiles := make([]any, opencodeMaxFiles+1)
	for i := range manyFiles {
		manyFiles[i] = "f.md"
	}
	editDeny := []any{map[string]any{"edit": "deny"}}

	tests := []struct {
		name    string
		options map[string]any
		wantMsg string
	}{
		{name: "nil options", options: nil},
		{name: "empty options", options: map[string]any{}},
		{name: "options opencode does not use are ignored", options: map[string]any{"framework": "django", "verbose": "yes", "output_dir": 123}},
		{name: "model is a string", options: map[string]any{"model": "anthropic/claude-sonnet-4"}},
		{name: "model is not a string", options: map[string]any{"model": 42}, wantMsg: "model must be a string"},
		{name: "agent is not a string", options: map[string]any{"agent": 42}, wantMsg: "agent must be a string"},
		{name: "dangerously_skip_permissions is not a boolean", options: map[string]any{"dangerously_skip_permissions": "true"}, wantMsg: "dangerously_skip_permissions must be a boolean"},
		{name: "archived is not a boolean", options: map[string]any{"archived": "yes"}, wantMsg: "archived must be a boolean"},
		{name: "files is a list of strings", options: map[string]any{"files": []any{"a.md"}}},
		{name: "files is not a list", options: map[string]any{"files": "a.md"}, wantMsg: "files must be a list of strings"},
		{name: "files holds a non-string", options: map[string]any{"files": []any{"a.md", 3}}, wantMsg: "files must be a list of strings"},
		{name: "files over the opencode limit", options: map[string]any{"files": manyFiles}, wantMsg: "files accepts at most 100 entries"},
		{
			name: "ordered permissions with pattern rules",
			options: map[string]any{"agent": "plan", "permissions": []any{
				map[string]any{"*": "ask"},
				map[string]any{"edit": "deny"},
				map[string]any{"bash": []any{
					map[string]any{"*": "deny"},
					map[string]any{"git diff*": "allow"},
				}},
			}},
		},
		{name: "a single action for every tool", options: map[string]any{"agent": "plan", "permissions": "deny"}},
		{name: "permissions need an agent", options: map[string]any{"permissions": editDeny}, wantMsg: "permissions requires agent"},
		{name: "permissions as an unordered mapping", options: map[string]any{"agent": "plan", "permissions": map[string]any{"edit": "deny"}}, wantMsg: "permissions must be a non-empty list"},
		{name: "unknown action", options: map[string]any{"agent": "plan", "permissions": "never"}, wantMsg: "permissions must be allow, ask, deny or a list of rules"},
		{name: "empty permission list", options: map[string]any{"agent": "plan", "permissions": []any{}}, wantMsg: "permissions must be a non-empty list"},
		{name: "rule with two keys", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "deny", "bash": "deny"}}}, wantMsg: "permissions[0] must be a mapping with exactly one key"},
		{name: "tool listed twice", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "deny"}, map[string]any{"edit": "allow"}}}, wantMsg: `permissions lists "edit" twice`},
		{name: "unknown rule action", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "never"}}}, wantMsg: "permissions[0].edit must be allow, ask or deny"},
		{name: "pattern rule with an unknown action", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"bash": []any{map[string]any{"rm *": "nope"}}}}}, wantMsg: "permissions[0].bash[0].rm * must be allow, ask or deny"},
		{name: "pattern rules nested twice", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"bash": []any{map[string]any{"git *": []any{map[string]any{"x": "deny"}}}}}}}, wantMsg: "permissions.bash.git * must be allow, ask or deny"},
		{name: "action-only tool with patterns", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"websearch": []any{map[string]any{"*": "deny"}}}}}, wantMsg: "permissions.websearch must be allow, ask or deny"},
		{name: "rule with the wrong type", options: map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": true}}}, wantMsg: "permissions[0].edit must be allow, ask, deny or a list of pattern rules"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOpenCodeOptions(tt.options)
			if tt.wantMsg == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
		})
	}
}

// Regression: `opencode run` (v2.2.5) rejects the Claude-Code flags --framework,
// --verbose and --output, so these options must never reach argv.
func TestOpenCodeProvider_buildExecuteArgs_IgnoresUnsupportedOptions(t *testing.T) {
	provider := NewOpenCodeProvider()
	unsupported := map[string]any{"framework": "gin", "verbose": true, "output_dir": "/tmp/p"}

	withOptions, err := provider.buildExecuteArgs("Create a HTTP server", unsupported)
	require.NoError(t, err)
	withoutOptions, err := provider.buildExecuteArgs("Create a HTTP server", nil)
	require.NoError(t, err)

	assert.Equal(t, withoutOptions, withOptions)
}

// Regression: same as above for the multi-turn builder.
func TestOpenCodeProvider_buildConversationArgs_IgnoresUnsupportedOptions(t *testing.T) {
	provider := NewOpenCodeProvider()
	state := &workflow.ConversationState{
		SessionID: "session-xyz-123",
		Turns:     []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "previous"}},
	}
	unsupported := map[string]any{"framework": "gin", "verbose": true, "output_dir": "/tmp/p"}

	withOptions, err := provider.buildConversationArgs(state, "Continue", unsupported)
	require.NoError(t, err)
	withoutOptions, err := provider.buildConversationArgs(state, "Continue", nil)
	require.NoError(t, err)

	assert.Equal(t, withoutOptions, withOptions)
}
