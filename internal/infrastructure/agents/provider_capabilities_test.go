package agents

import (
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func providerBaseForTest(t *testing.T, provider ports.AgentProvider) (*baseCLIProvider, bool) {
	t.Helper()
	switch typed := provider.(type) {
	case *ClaudeProvider:
		return typed.base, true
	case *CodexProvider:
		return typed.base, true
	case *GeminiProvider:
		return typed.base, true
	case *OpenCodeProvider:
		return typed.base, true
	case *CopilotProvider:
		return typed.base, true
	case *MistralVibeProvider:
		return typed.base, true
	case *PiProvider:
		return typed.base, true
	case *OpenAICompatibleProvider:
		return nil, false
	default:
		t.Fatalf("provider %q has no capability spec mapping in the test helper", provider.Name())
		return nil, false
	}
}

func TestProviderCapabilitySpecs_EveryDefaultProviderDeclared(t *testing.T) {
	registry := NewAgentRegistry()
	require.NoError(t, registry.RegisterDefaults(nil))

	for _, name := range registry.List() {
		spec, ok := providerCapabilitySpecs[name]
		assert.True(t, ok, "default provider %q has no capability spec", name)
		assert.Equal(t, name, spec.name)
	}
	for name := range providerCapabilitySpecs {
		assert.True(t, registry.Has(name), "capability spec names provider %q missing from the default registry", name)
	}
}

func TestProviderCapabilitySpecs_MatchWiredHooks(t *testing.T) {
	registry := NewAgentRegistry()
	require.NoError(t, registry.RegisterDefaults(nil))

	allowedOptions := map[string]bool{
		"model":                        true,
		"system_prompt":                true,
		"output_format":                true,
		"dangerously_skip_permissions": true,
	}

	for _, name := range registry.List() {
		provider, err := registry.Get(name)
		require.NoError(t, err)
		spec, ok := providerCapabilitySpecs[name]
		require.True(t, ok, "default provider %q has no capability spec", name)

		t.Run(name, func(t *testing.T) {
			assert.Equal(t, provider.Name(), spec.name)
			for _, option := range spec.supportedOptions {
				assert.True(t, allowedOptions[option], "spec for %q declares unknown cross-provider option %q", name, option)
			}

			base, hasCLIHooks := providerBaseForTest(t, provider)
			if !spec.cliHooks {
				assert.False(t, hasCLIHooks, "spec says %q has no CLI hooks, but it uses baseCLIProvider", name)
				assert.Empty(t, spec.binary, "spec for %q has CLI hooks disabled but declares binary %q", name, spec.binary)
				return
			}
			require.True(t, hasCLIHooks, "spec says %q has CLI hooks, but it does not use baseCLIProvider", name)
			require.NotNil(t, base)
			assert.Equal(t, spec.name, base.name)
			assert.Equal(t, spec.binary, base.binary)

			hooks := &base.hooks
			if spec.sessionResume {
				assert.NotNil(t, hooks.extractSessionID, "declared session resume but extractSessionID hook is nil")
				assert.NotNil(t, hooks.buildConversationArgs, "declared session resume but buildConversationArgs hook is nil")
			}
			if spec.tokenUsage {
				assert.NotNil(t, hooks.extractTokenUsage, "declared token usage but extractTokenUsage hook is nil")
			}
			if spec.costReporting {
				assert.NotNil(t, hooks.extractTokenUsage, "declared cost reporting but extractTokenUsage hook is nil")
			}
			if spec.displayEvents {
				assert.NotNil(t, hooks.parseDisplayEvents, "declared display event parsing but parseDisplayEvents hook is nil")
			}
			if spec.textExtraction {
				assert.NotNil(t, hooks.extractTextContent, "declared text extraction but extractTextContent hook is nil")
			}
			if spec.mcpProxy != mcpProxyNone {
				assert.NotNil(t, hooks.mcpInjector, "declared MCP proxy style %q but mcpInjector hook is nil", spec.mcpProxy)
			}
		})
	}
}
