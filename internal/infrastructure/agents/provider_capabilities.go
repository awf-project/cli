package agents

// mcpProxyIntegrationStyle describes how a provider attaches the AWF MCP proxy.
type mcpProxyIntegrationStyle string

const (
	mcpProxyNone            mcpProxyIntegrationStyle = "none"
	mcpProxyWrapperConfig   mcpProxyIntegrationStyle = "wrapper-config"
	mcpProxyConfigOverride  mcpProxyIntegrationStyle = "config-override"
	mcpProxyMCPSubcommand   mcpProxyIntegrationStyle = "mcp-subcommand"
	mcpProxyWorkspaceConfig mcpProxyIntegrationStyle = "workspace-config"
	mcpProxyEnvironmentHome mcpProxyIntegrationStyle = "environment-home"
	mcpProxyHTTPNative      mcpProxyIntegrationStyle = "http-native"
)

// providerCapabilitySpec declares what each default provider supports.
// False values mark intentional gaps; true capabilities must match wired hooks.
type providerCapabilitySpec struct {
	name             string
	binary           string
	cliHooks         bool
	sessionResume    bool
	tokenUsage       bool
	costReporting    bool
	displayEvents    bool
	textExtraction   bool
	mcpProxy         mcpProxyIntegrationStyle
	supportedOptions []string
}

var providerCapabilitySpecs = map[string]providerCapabilitySpec{
	"claude": {
		name:             "claude",
		binary:           "claude",
		cliHooks:         true,
		sessionResume:    true,
		tokenUsage:       true,
		costReporting:    true,
		displayEvents:    true,
		textExtraction:   true,
		mcpProxy:         mcpProxyWrapperConfig,
		supportedOptions: []string{"model", "system_prompt", "output_format", "dangerously_skip_permissions"},
	},
	"codex": {
		name:             "codex",
		binary:           "codex",
		cliHooks:         true,
		sessionResume:    true,
		tokenUsage:       true,
		costReporting:    false,
		displayEvents:    true,
		textExtraction:   true,
		mcpProxy:         mcpProxyConfigOverride,
		supportedOptions: []string{"model", "system_prompt", "output_format", "dangerously_skip_permissions"},
	},
	"gemini": {
		name:           "gemini",
		binary:         "gemini",
		cliHooks:       true,
		sessionResume:  true,
		tokenUsage:     true,
		costReporting:  false,
		displayEvents:  true,
		textExtraction: false, // intentional: assistant text is extracted in the provider's Execute/Conversation override
		mcpProxy:       mcpProxyMCPSubcommand,
		supportedOptions: []string{
			"model", "system_prompt", "output_format", "dangerously_skip_permissions",
		},
	},
	"openai_compatible": {
		name:             "openai_compatible",
		binary:           "",
		cliHooks:         false, // intentional: HTTP-native provider has no baseCLIProvider hooks
		sessionResume:    false, // intentional: conversation turns are replayed over HTTP, not resumed by session ID
		tokenUsage:       true,
		costReporting:    false,
		displayEvents:    true,
		textExtraction:   false,
		mcpProxy:         mcpProxyHTTPNative,
		supportedOptions: []string{"model", "system_prompt", "output_format"},
	},
	"opencode": {
		name:           "opencode",
		binary:         "opencode",
		cliHooks:       true,
		sessionResume:  true,
		tokenUsage:     true,
		costReporting:  true,
		displayEvents:  true,
		textExtraction: false, // intentional: assistant text is extracted in the provider's Execute/Conversation override
		mcpProxy:       mcpProxyWorkspaceConfig,
		supportedOptions: []string{
			"model", "system_prompt", "output_format", "dangerously_skip_permissions",
		},
	},
	"github_copilot": {
		name:             "github_copilot",
		binary:           "copilot",
		cliHooks:         true,
		sessionResume:    true,
		tokenUsage:       true,
		costReporting:    false,
		displayEvents:    true,
		textExtraction:   true,
		mcpProxy:         mcpProxyWrapperConfig,
		supportedOptions: []string{"model", "system_prompt", "output_format", "dangerously_skip_permissions"},
	},
	"mistral_vibe": {
		name:           "mistral_vibe",
		binary:         "vibe",
		cliHooks:       true,
		sessionResume:  false, // intentional: vibe has no session ID extraction or resume; conversations replay the transcript
		tokenUsage:     false, // intentional: no token usage extraction hook; tokens are estimated
		costReporting:  false,
		displayEvents:  false, // intentional: no display event parser hook; raw output is displayed
		textExtraction: true,
		mcpProxy:       mcpProxyEnvironmentHome,
		supportedOptions: []string{
			"output_format", "dangerously_skip_permissions",
		},
	},
	"pi": {
		name:             "pi",
		binary:           "pi",
		cliHooks:         true,
		sessionResume:    true,
		tokenUsage:       true,
		costReporting:    true,
		displayEvents:    true,
		textExtraction:   true,
		mcpProxy:         mcpProxyNone, // intentional: pi has no per-run MCP flag and rejects mcp_proxy
		supportedOptions: []string{"model", "system_prompt", "output_format"},
	},
}
