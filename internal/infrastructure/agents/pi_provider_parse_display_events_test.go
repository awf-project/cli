package agents

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPiProvider_ParseDisplayEvents(t *testing.T) {
	tests := []struct {
		name string
		line string
		want []DisplayEvent
	}{
		{
			name: "assistant message_end yields trimmed text, thinking skipped",
			line: piAnswerLine,
			want: []DisplayEvent{{Type: "message_end", Kind: EventText, Text: "The answer is 42."}},
		},
		{
			name: "text blocks are concatenated like pi does",
			line: `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"stopReason":"stop"}}`,
			want: []DisplayEvent{{Type: "message_end", Kind: EventText, Text: "ab"}},
		},
		{
			name: "NUL bytes do not break parsing",
			line: "{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"a\x00b\"}],\"stopReason\":\"stop\"}}",
			want: []DisplayEvent{{Type: "message_end", Kind: EventText, Text: "a\x00b"}},
		},
		{
			name: "assistant message with only a tool call yields nothing",
			line: `{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"x","arguments":{}}],"stopReason":"toolUse"}}`,
			want: nil,
		},
		{
			name: "user message_end ignored",
			line: piUserEndLine,
			want: nil,
		},
		{
			name: "streamed delta ignored to avoid duplicate text",
			line: piDeltaLine,
			want: nil,
		},
		{
			name: "tool execution start with command",
			line: piToolStartLine,
			want: []DisplayEvent{{Type: "tool_execution_start", Kind: EventToolUse, Name: "bash", Arg: "ls -la", ID: "c1"}},
		},
		{
			name: "tool execution start with path argument",
			line: `{"type":"tool_execution_start","toolCallId":"c2","toolName":"read","args":{"path":"src/main.go"}}`,
			want: []DisplayEvent{{Type: "tool_execution_start", Kind: EventToolUse, Name: "read", Arg: "src/main.go", ID: "c2"}},
		},
		{
			name: "tool execution start without args",
			line: `{"type":"tool_execution_start","toolCallId":"c3","toolName":"custom"}`,
			want: []DisplayEvent{{Type: "tool_execution_start", Kind: EventToolUse, Name: "custom", ID: "c3"}},
		},
		{
			name: "session header ignored",
			line: piSessionLine,
			want: nil,
		},
		{
			name: "invalid JSON ignored",
			line: `not json`,
			want: nil,
		},
	}
	p := NewPiProvider()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, p.parsePiDisplayEvents([]byte(tt.line)))
		})
	}
}

func TestPiProvider_ExtractSessionID(t *testing.T) {
	p := NewPiProvider()

	id, err := p.extractPiSessionID(string(piOutput(piSessionLine, piAnswerLine)))
	require.NoError(t, err)
	assert.Equal(t, "01a25c8d-c12e-73b5-9e37-d547c2b07930", id)

	_, err = p.extractPiSessionID(string(piOutput(piAnswerLine)))
	require.Error(t, err)

	_, err = p.extractPiSessionID(`{"type":"session","id":""}`)
	require.Error(t, err)

	_, err = p.extractPiSessionID("")
	assert.Error(t, err)
}

func TestPiProvider_ExtractTokenUsage(t *testing.T) {
	log := mocks.NewMockLogger()
	p := NewPiProviderWithOptions(WithPiLogger(log))

	usage := p.extractPiTokenUsage(string(piOutput(piSessionLine, piToolCallLine, piAnswerLine)))
	require.NotNil(t, usage)
	require.NotNil(t, usage.CostUSD)
	assert.Equal(t, 350, usage.InputTokens)
	assert.Equal(t, 30, usage.OutputTokens)
	assert.Equal(t, 380, usage.TotalTokens)
	assert.InDelta(t, 0.003, *roundedUsage(*usage).CostUSD, 1e-9)

	assert.Nil(t, p.extractPiTokenUsage(string(piOutput(piSessionLine, piUserEndLine))))
	assert.Nil(t, p.extractPiTokenUsage(`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"stop"}}`))

	tests := []struct {
		name     string
		costJSON string
		wantCost *float64
	}{
		{name: "unreported"},
		{name: "null cost", costJSON: `,"cost":null`},
		{name: "ill-typed cost", costJSON: `,"cost":"bad"`},
		{name: "out-of-range total", costJSON: `,"cost":{"total":1e1000}`},
		{name: "reported zero", costJSON: `,"cost":{"total":0}`, wantCost: float64Ptr(0)},
		{name: "reported positive", costJSON: `,"cost":{"total":0.002}`, wantCost: float64Ptr(0.002)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := `{"type":"message_end","message":{"role":"assistant","content":[],"usage":{"input":2,"output":1,"totalTokens":3` + tt.costJSON + `},"stopReason":"stop"}}`
			usage := p.extractPiTokenUsage(output)
			require.NotNil(t, usage)
			assertOptionalCost(t, tt.wantCost, usage.CostUSD)
		})
	}

	malformedCostMessage := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"cost-independent answer"}],"usage":{"input":7,"output":2,"totalTokens":9,"cost":{"total":"bad"}},"stopReason":"stop"}}`
	assert.Equal(t, "cost-independent answer", p.extractPiTextContent(malformedCostMessage))
	usage = p.extractPiTokenUsage(malformedCostMessage)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.InputTokens)
	assert.Equal(t, 2, usage.OutputTokens)
	assert.Equal(t, 9, usage.TotalTokens)
	assert.Nil(t, usage.CostUSD)

	pricedMessage := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"priced answer"}],"usage":{"input":5,"output":3,"totalTokens":8,"cost":{"total":0.004}},"stopReason":"stop"}}`
	usage = p.extractPiTokenUsage(string(piOutput(malformedCostMessage, pricedMessage)))
	require.NotNil(t, usage)
	assert.Equal(t, 12, usage.InputTokens)
	assert.Equal(t, 5, usage.OutputTokens)
	assert.Equal(t, 17, usage.TotalTokens)
	require.NotNil(t, usage.CostUSD)
	assert.InDelta(t, 0.004, *usage.CostUSD, 1e-9)
	assert.Empty(t, log.GetMessages(), "invalid cost data must not expose provider output through logs")
}

// roundedUsage removes float noise from summed costs before comparison.
func roundedUsage(u tokenUsage) tokenUsage {
	if u.CostUSD != nil {
		cost := float64(int(*u.CostUSD*1e6+0.5)) / 1e6
		u.CostUSD = &cost
	}
	return u
}

func TestValidatePiOptions(t *testing.T) {
	tests := []struct {
		name    string
		options map[string]any
		wantErr string
	}{
		{name: "nil options", options: nil},
		{name: "valid thinking level", options: map[string]any{"thinking": "xhigh"}},
		{name: "empty thinking allowed", options: map[string]any{"thinking": ""}},
		{name: "invalid thinking", options: map[string]any{"thinking": "extreme"}, wantErr: `invalid thinking "extreme"`},
		{name: "non-string thinking", options: map[string]any{"thinking": 3}, wantErr: "thinking must be a string"},
		{name: "non-string model", options: map[string]any{"model": 3}, wantErr: "model must be a string"},
		{name: "provider with model", options: map[string]any{"provider": "anthropic", "model": "sonnet"}},
		{name: "provider without model", options: map[string]any{"provider": "anthropic"}, wantErr: "provider requires model"},
		{name: "non-string provider", options: map[string]any{"provider": true}, wantErr: "provider must be a string"},
		{name: "allowed tools list", options: map[string]any{"allowed_tools": []any{"read", "mcp__*"}}},
		{name: "allowed tools modifiers", options: map[string]any{"allowed_tools": []string{"+codemode", "-write"}}},
		{name: "allowed tools empty list", options: map[string]any{"allowed_tools": []any{}}},
		{name: "allowed tools mixed forms", options: map[string]any{"allowed_tools": []string{"read", "-write"}}, wantErr: "cannot mix plain names"},
		{name: "allowed tools non-string item", options: map[string]any{"allowed_tools": []any{"read", 1}}, wantErr: "allowed_tools must be a list of strings"},
		{name: "allowed tools wrong type", options: map[string]any{"allowed_tools": true}, wantErr: "allowed_tools must be a list of strings or a comma-separated string"},
		{name: "allowed tools empty entry", options: map[string]any{"allowed_tools": "read,,grep"}, wantErr: "allowed_tools must not contain empty entries"},
		{name: "denied tools non-string item", options: map[string]any{"denied_tools": []any{2}}, wantErr: "denied_tools must be a list of strings"},
		{name: "mcp proxy enabled", options: map[string]any{workflow.MCPProxyConfigKey: &workflow.MCPProxyConfig{Enable: true}}, wantErr: "mcp_proxy is not supported by the pi provider"},
		{name: "mcp proxy disabled", options: map[string]any{workflow.MCPProxyConfigKey: &workflow.MCPProxyConfig{Enable: false}}},
		{name: "errors aggregated", options: map[string]any{"thinking": "x", "provider": "y"}, wantErr: "; "},
		{name: "unknown keys ignored", options: map[string]any{"framework": "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePiOptions(tt.options)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// pi 1.8.0, verified on 2026-12-09 against the installed binary:
// `pi auth check --model craft --json` exits 0 with {"status":"ready","provider":"patchbay","authType":"api_key"};
// `--provider nope` exits 1 with {"status":"not_ready","provider":"nope","reason":"provider_not_found"};
// `--model nope-xyz` exits 2 with {"status":"invalid","provider":"nope-xyz","reason":"invalid_state"};
// `pi auth bogus` exits 1 with `Error: Unknown auth command "bogus". ...` on stderr.
func TestPiProvider_Preflight(t *testing.T) {
	const (
		secretCanary = "SECRET_OPTION_MUST_NOT_LEAK"
		rawCanary    = "RAW_STATUS_MUST_NOT_LEAK"
	)
	exit1 := errors.New("exit status 1")
	tests := []struct {
		name     string
		options  map[string]any
		stdout   string
		stderr   string
		err      error
		wantArgs []string
		reason   PreflightFailureReason
		ready    bool
	}{
		{
			name:     "ready for model",
			options:  map[string]any{"model": "craft"},
			stdout:   `{"status":"ready","provider":"patchbay","authType":"api_key"}`,
			wantArgs: []string{"auth", "check", "--model", "craft", "--json"},
			ready:    true,
		},
		{
			name:     "ready for provider and model",
			options:  map[string]any{"provider": "anthropic", "model": "sonnet"},
			stdout:   `{"status":"ready","provider":"anthropic"}`,
			wantArgs: []string{"auth", "check", "--provider", "anthropic", "--model", "sonnet", "--json"},
			ready:    true,
		},
		{
			name:     "missing credentials",
			options:  map[string]any{"model": "sonnet"},
			stdout:   `{"status":"not_ready","provider":"anthropic","reason":"missing_credentials","detail":"` + rawCanary + `"}`,
			err:      exit1,
			wantArgs: []string{"auth", "check", "--model", "sonnet", "--json"},
			reason:   PreflightNotAuthenticated,
		},
		{
			name:     "unknown provider",
			options:  map[string]any{"provider": "nope", "model": "m"},
			stdout:   `{"status":"not_ready","provider":"nope","reason":"provider_not_found"}`,
			err:      exit1,
			wantArgs: []string{"auth", "check", "--provider", "nope", "--model", "m", "--json"},
			reason:   PreflightConfigurationInvalid,
		},
		{
			name:     "invalid model",
			options:  map[string]any{"model": "nope-xyz"},
			stdout:   `{"status":"invalid","provider":"nope-xyz","reason":"invalid_state"}`,
			err:      errors.New("exit status 2"),
			wantArgs: []string{"auth", "check", "--model", "nope-xyz", "--json"},
			reason:   PreflightConfigurationInvalid,
		},
		{
			name:     "pi without auth check",
			options:  map[string]any{"model": "m"},
			stderr:   `Error: Unknown auth command "check". ` + rawCanary,
			err:      exit1,
			wantArgs: []string{"auth", "check", "--model", "m", "--json"},
			reason:   PreflightStatusUnsupported,
		},
		{
			name:     "malformed status",
			options:  map[string]any{"model": "m"},
			stdout:   rawCanary,
			wantArgs: []string{"auth", "check", "--model", "m", "--json"},
			reason:   PreflightStatusMalformed,
		},
		{
			name:     "unknown status value",
			options:  map[string]any{"model": "m"},
			stdout:   `{"status":"maybe"}`,
			wantArgs: []string{"auth", "check", "--model", "m", "--json"},
			reason:   PreflightStatusMalformed,
		},
		{
			name:     "ready but unsuccessful exit",
			options:  map[string]any{"model": "m"},
			stdout:   `{"status":"ready"}`,
			err:      exit1,
			wantArgs: []string{"auth", "check", "--model", "m", "--json"},
			reason:   PreflightStatusMalformed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := newPreflightExecutor(tt.stdout, tt.stderr, tt.err)
			log := &preflightLogCapture{}
			options := map[string]any{"credential_canary": secretCanary}
			for k, v := range tt.options {
				options[k] = v
			}
			before := map[string]any{}
			for k, v := range options {
				before[k] = v
			}
			provider := NewPiProviderWithOptions(WithPiExecutor(executor), WithPiLogger(log))

			err := provider.Preflight(context.Background(), options)

			assert.Equal(t, before, options, "options must not be mutated")
			calls := executor.GetCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, "pi", calls[0].Name)
			assert.Equal(t, tt.wantArgs, calls[0].Args)
			if tt.ready {
				assert.NoError(t, err)
				return
			}
			var preflightErr *ProviderPreflightError
			require.ErrorAs(t, err, &preflightErr)
			assert.Equal(t, "pi", preflightErr.Provider)
			assert.Equal(t, tt.reason, preflightErr.Reason)
			assertPreflightConfidential(t, log, err, secretCanary, rawCanary)
		})
	}
}

func TestPiProvider_Preflight_WithoutTarget(t *testing.T) {
	executor := newPreflightExecutor("", "", nil)
	provider := NewPiProviderWithOptions(WithPiExecutor(executor))

	err := provider.Preflight(context.Background(), map[string]any{"thinking": "low"})

	assert.Empty(t, executor.GetCalls(), "no probe can run without a model or provider")
	var preflightErr *ProviderPreflightError
	require.ErrorAs(t, err, &preflightErr)
	assert.Equal(t, PreflightStatusUnsupported, preflightErr.Reason)
	assert.EqualError(t, err, "pi preflight failed: status_unsupported")
}

func TestPiProvider_Preflight_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("with target", func(t *testing.T) {
		executor := newPreflightExecutor("", "", nil)
		err := NewPiProviderWithOptions(WithPiExecutor(executor)).Preflight(ctx, map[string]any{"model": "m"})

		var preflightErr *ProviderPreflightError
		require.ErrorAs(t, err, &preflightErr)
		assert.Empty(t, executor.GetCalls())
		assert.ErrorIs(t, err, context.Canceled)
	})
	t.Run("without target", func(t *testing.T) {
		err := NewPiProvider().Preflight(ctx, nil)

		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestPiProvider_Validate(t *testing.T) {
	t.Run("rejects an unavailable binary", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		assert.Error(t, NewPiProvider().Validate())
	})
	t.Run("accepts an available binary", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pi"), []byte("#!/bin/sh\nexit 0\n"), 0o755)) //nolint:gosec // controlled test fixture must be executable
		t.Setenv("PATH", dir)
		assert.NoError(t, NewPiProvider().Validate())
	})
}
