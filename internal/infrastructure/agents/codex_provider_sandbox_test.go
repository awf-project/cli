package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/domain/workflow"
)

func TestCodexProvider_buildExecuteArgs_Sandbox(t *testing.T) {
	provider := NewCodexProvider()

	tests := []struct {
		name    string
		options map[string]any
		want    []string
	}{
		{"no sandbox", map[string]any{}, []string{"exec", "--json", "hi"}},
		{"workspace write", map[string]any{"sandbox": "workspace-write"}, []string{"exec", "--sandbox", "workspace-write", "--json", "hi"}},
		{"read only with model", map[string]any{"sandbox": "read-only", "model": "gpt-5"}, []string{"exec", "--sandbox", "read-only", "--json", "hi", "--model", "gpt-5"}},
		{"bypass", map[string]any{"dangerously_skip_permissions": true}, []string{"exec", "--json", "hi", "--dangerously-bypass-approvals-and-sandbox"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args, err := provider.buildExecuteArgs("hi", tt.options)
			require.NoError(t, err)
			assert.Equal(t, tt.want, args)
		})
	}
}

// `codex exec resume` rejects --sandbox after the subcommand: it must come before "resume".
func TestCodexProvider_buildConversationArgs_SandboxBeforeResume(t *testing.T) {
	provider := NewCodexProvider()
	options := map[string]any{"sandbox": "workspace-write"}

	first, err := provider.buildConversationArgs(&workflow.ConversationState{}, "hi", options)
	require.NoError(t, err)
	assert.Equal(t, []string{"exec", "--sandbox", "workspace-write", "--json", "hi"}, first)

	resumed, err := provider.buildConversationArgs(&workflow.ConversationState{SessionID: "abc"}, "again", options)
	require.NoError(t, err)
	assert.Equal(t, []string{"exec", "--sandbox", "workspace-write", "resume", "abc", "--json", "again"}, resumed)
}

func TestValidateCodexOptions_Sandbox(t *testing.T) {
	for _, mode := range codexSandboxModes {
		require.NoError(t, validateCodexOptions(map[string]any{"sandbox": mode}), mode)
	}

	err := validateCodexOptions(map[string]any{"sandbox": "workspace"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "workspace-write")

	require.Error(t, validateCodexOptions(map[string]any{"sandbox": true}))

	err = validateCodexOptions(map[string]any{"sandbox": "workspace-write", "dangerously_skip_permissions": true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicts")
}

// Codex rejects a repeated --sandbox flag, so the MCP proxy's read-only must not be added twice.
func TestCodexMCPInjector_InterceptBuiltins_SandboxOption(t *testing.T) {
	provider := NewCodexProviderWithOptions(func(p *CodexProvider) { p.logger = &testLogCapture{} })
	cfg := &workflow.MCPProxyConfig{Enable: true, InterceptBuiltins: true}
	args := []string{"exec", "--sandbox", "read-only", "--json"}

	newArgs, _, _, err := provider.codexMCPInjector(context.Background(), args, cfg, "/tmp/mcp.json", map[string]any{"sandbox": "read-only"})
	require.NoError(t, err)
	assert.NotContains(t, newArgs[len(args):], "-s", "read-only is already passed")

	_, _, _, err = provider.codexMCPInjector(context.Background(), args, cfg, "/tmp/mcp.json", map[string]any{"sandbox": "workspace-write"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "intercept_builtins")
}
