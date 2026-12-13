package agents

import (
	"context"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// opencode applies the last matching rule, so the JSON must keep the order the step lists
// the rules in, here the reverse of alphabetical order at both levels.
func TestOpenCodeProvider_Execute_PermissionsKeepTheirOrder(t *testing.T) {
	t.Setenv(opencodeConfigContentEnv, "")
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	options := map[string]any{
		"agent": "plan",
		"permissions": []any{
			map[string]any{"read": "allow"},
			map[string]any{"edit": "deny"},
			map[string]any{"bash": []any{
				map[string]any{"git diff*": "allow"},
				map[string]any{"*secret*": "deny"},
			}},
		},
	}

	_, err := provider.Execute(context.Background(), "review", options, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.Contains(t, calls[0].Args, "--standalone")
	permission := `{"read":"allow","edit":"deny","bash":{"git diff*":"allow","*secret*":"deny"}}`
	assert.Equal(t,
		`{"agent":{"plan":{"permission":`+permission+`}},"permission":`+permission+`}`,
		calls[0].Env[opencodeConfigContentEnv])
	assert.NotContains(t, options, cliProviderEnvOptionKey, "the caller's options must not be mutated")
}

func TestOpenCodeProvider_Execute_SingleActionForEveryTool(t *testing.T) {
	t.Setenv(opencodeConfigContentEnv, "")
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	_, err := provider.Execute(context.Background(), "review", map[string]any{"agent": "plan", "permissions": "deny"}, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, `{"agent":{"plan":{"permission":{"*":"deny"}}},"permission":{"*":"deny"}}`, calls[0].Env[opencodeConfigContentEnv])
}

// An inline configuration the runner already sets (a custom provider, another agent) must
// survive; only the permission blocks are the step's.
func TestOpenCodeProvider_Execute_PermissionsKeepTheInheritedInlineConfig(t *testing.T) {
	t.Setenv(opencodeConfigContentEnv, `{"provider":{"corp":{"name":"Corp"}},"agent":{"plan":{"model":"corp/m","permission":{"edit":"allow"}},"build":{"model":"corp/b"}},"permission":{"webfetch":"allow"}}`)
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	_, err := provider.Execute(context.Background(), "review", map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "deny"}}}, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.JSONEq(t,
		`{"provider":{"corp":{"name":"Corp"}},"agent":{"plan":{"model":"corp/m","permission":{"edit":"deny"}},"build":{"model":"corp/b"}},"permission":{"edit":"deny"}}`,
		calls[0].Env[opencodeConfigContentEnv])
}

func TestOpenCodeProvider_Execute_PermissionsKeepProviderEnvOverrides(t *testing.T) {
	t.Setenv(opencodeConfigContentEnv, `{"theme":"from-process"}`)
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	options := map[string]any{
		"agent":       "plan",
		"permissions": "deny",
		cliProviderEnvOptionKey: map[string]string{
			"OPENCODE_EXTRA":         "1",
			opencodeConfigContentEnv: `{"theme":"from-override"}`,
		},
	}
	_, err := provider.Execute(context.Background(), "review", options, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "1", calls[0].Env["OPENCODE_EXTRA"])
	assert.JSONEq(t,
		`{"theme":"from-override","agent":{"plan":{"permission":{"*":"deny"}}},"permission":{"*":"deny"}}`,
		calls[0].Env[opencodeConfigContentEnv])
}

func TestOpenCodeProvider_Execute_PermissionsRejectUnusableEnvironment(t *testing.T) {
	tests := []struct {
		name    string
		process string
		options map[string]any
		wantMsg string
	}{
		{
			name:    "inherited inline config is not JSON",
			process: "not json",
			options: map[string]any{},
			wantMsg: "OPENCODE_CONFIG_CONTENT is not a JSON object",
		},
		{
			name:    "inherited agent block is not an object",
			process: `{"agent":[]}`,
			options: map[string]any{},
			wantMsg: "OPENCODE_CONFIG_CONTENT agent is not a JSON object",
		},
		{
			name:    "inherited inline config is null",
			process: "null",
			options: map[string]any{},
			wantMsg: "OPENCODE_CONFIG_CONTENT is not a JSON object: got null",
		},
		{
			name:    "inherited agent block is null",
			process: `{"agent":null}`,
			options: map[string]any{},
			wantMsg: "OPENCODE_CONFIG_CONTENT agent is not a JSON object: got null",
		},
		{
			name:    "inherited agent entry is null",
			process: `{"agent":{"plan":null}}`,
			options: map[string]any{},
			wantMsg: `OPENCODE_CONFIG_CONTENT agent "plan" is not a JSON object: got null`,
		},
		{
			name:    "provider env overrides have the wrong type",
			options: map[string]any{cliProviderEnvOptionKey: map[string]any{"KEY": "value"}},
			wantMsg: "invalid provider environment option type",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(opencodeConfigContentEnv, tt.process)
			mockExec := mocks.NewMockCLIExecutor()
			provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

			options := map[string]any{"agent": "plan", "permissions": "deny"}
			for key, value := range tt.options {
				options[key] = value
			}
			_, err := provider.Execute(context.Background(), "review", options, nil, nil)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.Empty(t, mockExec.GetCalls(), "opencode must not run with an environment it could not build")
		})
	}
}

func TestOpenCodeProvider_ExecuteConversation_PermissionsReachOpenCodeAsConfig(t *testing.T) {
	t.Setenv(opencodeConfigContentEnv, "")
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"type":"step_start","sessionID":"ses_1"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	state := &workflow.ConversationState{SessionID: "ses_1", Turns: []workflow.Turn{{Role: workflow.TurnRoleUser, Content: "prev"}}}
	options := map[string]any{"agent": "plan", "permissions": []any{map[string]any{"edit": "deny"}}}

	_, err := provider.ExecuteConversation(context.Background(), state, "continue", options, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.Contains(t, calls[0].Args, "--standalone")
	assert.Equal(t, `{"agent":{"plan":{"permission":{"edit":"deny"}}},"permission":{"edit":"deny"}}`, calls[0].Env[opencodeConfigContentEnv])
}

func TestOpenCodeProvider_Execute_NoPermissionsKeepsTheSharedServer(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte(`{"status":"ok"}`), nil)
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(mockExec))

	_, err := provider.Execute(context.Background(), "review", map[string]any{"agent": "plan"}, nil, nil)
	require.NoError(t, err)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.NotContains(t, calls[0].Args, "--standalone")
	assert.Empty(t, calls[0].Env)
}
