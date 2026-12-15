package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	partialResultWrapperCanary = "provider-wrapper-metadata-canary"
	partialResultPromptCanary  = "private-prompt-canary"
	partialResultStateCanary   = "private-conversation-canary"
)

type partialResultCommandError struct{}

func (*partialResultCommandError) Error() string { return "command failed" }

type partialResultProviderCase struct {
	name       string
	output     string
	wantOutput string
	wantCost   *float64
	wantModel  string
	emptyReply bool
	zeroTokens bool
	new        func(ports.CLIExecutor, ports.Logger) ports.AgentProvider
}

func partialResultProviderCases() []partialResultProviderCase {
	return []partialResultProviderCase{
		{
			name: "claude",
			output: `{"type":"system","subtype":"init","model":"claude-sonnet-4-5","metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"result","subtype":"error","result":"claude answer","session_id":"claude-session","usage":{"input_tokens":6,"output_tokens":4},"total_cost_usd":0.0042}`,
			wantOutput: "claude answer",
			wantModel:  "claude-sonnet-4-5",
			zeroTokens: true,
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewClaudeProviderWithOptions(WithClaudeExecutor(executor), WithClaudeLogger(log))
			},
		},
		{
			name:       "claude_empty_reply",
			output:     `{"type":"result","result":"","session_id":"claude-session","metadata":"` + partialResultWrapperCanary + `"}`,
			wantOutput: "",
			emptyReply: true,
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewClaudeProviderWithOptions(WithClaudeExecutor(executor), WithClaudeLogger(log))
			},
		},
		{
			name: "codex",
			output: `{"type":"thread.started","thread_id":"codex-session","metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"item.completed","item":{"type":"assistant_message","text":"codex answer"}}`,
			wantOutput: "codex answer",
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewCodexProviderWithOptions(WithCodexExecutor(executor), WithCodexLogger(log))
			},
		},
		{
			name: "copilot",
			output: `{"type":"assistant.message","data":{"content":"copilot answer","messageId":"message-1"},"metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"result","sessionId":"copilot-session","exitCode":0}`,
			wantOutput: "copilot answer",
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewCopilotProviderWithOptions(WithCopilotExecutor(executor), WithCopilotLogger(log))
			},
		},
		{
			name: "copilot_empty_reply",
			output: `{"type":"assistant.message","data":{"content":"","messageId":"message-1"},"metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"result","sessionId":"copilot-session","exitCode":0}`,
			wantOutput: "",
			emptyReply: true,
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewCopilotProviderWithOptions(WithCopilotExecutor(executor), WithCopilotLogger(log))
			},
		},
		{
			name: "gemini",
			output: `{"type":"init","session_id":"gemini-session","metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"message","role":"assistant","content":"gemini answer"}`,
			wantOutput: "gemini answer",
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewGeminiProviderWithOptions(WithGeminiExecutor(executor), WithGeminiLogger(log))
			},
		},
		{
			name: "gemini_empty_reply",
			output: `{"type":"init","session_id":"gemini-session"}` + "\n" +
				`{"type":"message","role":"assistant","content":"","metadata":"` + partialResultWrapperCanary + `"}`,
			wantOutput: "",
			emptyReply: true,
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewGeminiProviderWithOptions(WithGeminiExecutor(executor), WithGeminiLogger(log))
			},
		},
		{
			name:       "mistral_vibe",
			output:     `{"type":"message","role":"assistant","content":"mistral answer","metadata":"` + partialResultWrapperCanary + `"}`,
			wantOutput: "mistral answer",
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewMistralVibeProviderWithOptions(WithMistralVibeExecutor(executor), WithMistralVibeLogger(log))
			},
		},
		{
			name: "opencode",
			output: `{"type":"step_start","sessionID":"opencode-session","metadata":"` + partialResultWrapperCanary + `","part":{}}` + "\n" +
				`{"type":"text","part":{"text":"opencode answer"}}` + "\n" +
				`{"type":"step_finish","sessionID":"opencode-session","part":{"tokens":{"input":6,"output":4,"total":10},"cost":0}}`,
			wantOutput: "opencode answer",
			wantCost:   float64Ptr(0),
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(executor), WithOpenCodeLogger(log))
			},
		},
		{
			name: "opencode_empty_reply",
			output: `{"type":"step_start","sessionID":"opencode-session","part":{}}` + "\n" +
				`{"type":"text","part":{"text":""},"metadata":"` + partialResultWrapperCanary + `"}`,
			wantOutput: "",
			emptyReply: true,
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(executor), WithOpenCodeLogger(log))
			},
		},
		{
			name: "pi",
			output: `{"type":"session","version":3,"id":"pi-session","metadata":"` + partialResultWrapperCanary + `"}` + "\n" +
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"pi answer"}],"usage":{"input":5,"output":3,"totalTokens":8,"cost":{"total":0.003}},"stopReason":"error","errorMessage":"provider-native-error-canary"}}` + "\n" +
				`{"type":"agent_settled","aborted":false}`,
			wantOutput: "pi answer",
			wantCost:   float64Ptr(0.003),
			new: func(executor ports.CLIExecutor, log ports.Logger) ports.AgentProvider {
				return NewPiProviderWithOptions(WithPiExecutor(executor), WithPiLogger(log))
			},
		},
	}
}

func TestCLIProvidersPropagatePartialAgentResultOnFailure(t *testing.T) {
	for _, tt := range partialResultProviderCases() {
		t.Run(tt.name, func(t *testing.T) {
			commandErr := &partialResultCommandError{}
			executor := &capturedCommandFailureExecutor{
				MockCLIExecutor: mocks.NewMockCLIExecutor(),
				stdout:          []byte(tt.output),
				err:             commandErr,
			}
			log := mocks.NewMockLogger()
			provider := tt.new(executor, log)

			result, err := provider.Execute(
				context.Background(), partialResultPromptCanary, nil, nil, nil,
			)

			assertAuthoritativeCommandError(t, err, commandErr)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantOutput, result.Output)
			assert.Equal(t, tt.wantModel, result.Model)
			assertOptionalCost(t, tt.wantCost, result.CostUSD)
			assert.False(t, result.TokensEstimated)
			if tt.emptyReply || tt.zeroTokens {
				assert.Zero(t, result.Tokens)
			}
			assertPartialResultConfidentiality(t, result.RawOutput, result.Output, result.DisplayOutput, result.Response, err, log)
		})
	}
}

func TestCLIProvidersPropagatePartialConversationResultOnFailure(t *testing.T) {
	for _, tt := range partialResultProviderCases() {
		t.Run(tt.name, func(t *testing.T) {
			commandErr := &partialResultCommandError{}
			executor := &capturedCommandFailureExecutor{
				MockCLIExecutor: mocks.NewMockCLIExecutor(),
				stdout:          []byte(tt.output),
				err:             commandErr,
			}
			log := mocks.NewMockLogger()
			provider := tt.new(executor, log)
			state := workflow.NewConversationState(partialResultStateCanary)
			require.NoError(t, state.AddTurn(workflow.NewTurn(workflow.TurnRoleUser, "existing "+partialResultStateCanary)))
			stateBefore := cloneState(state)

			result, err := provider.ExecuteConversation(
				context.Background(), state, partialResultPromptCanary, nil, nil, nil,
			)

			assertAuthoritativeCommandError(t, err, commandErr)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantOutput, result.Output)
			assert.Equal(t, tt.wantModel, result.Model)
			assertOptionalCost(t, tt.wantCost, result.CostUSD)
			assert.False(t, result.TokensEstimated)
			if tt.zeroTokens {
				assert.Zero(t, result.TokensInput)
				assert.Zero(t, result.TokensOutput)
				assert.Zero(t, result.TokensTotal)
			}
			if tt.emptyReply {
				require.NotNil(t, result.State)
				require.NotEmpty(t, result.State.Turns)
				lastTurn := result.State.Turns[len(result.State.Turns)-1]
				assert.Equal(t, workflow.TurnRoleAssistant, lastTurn.Role)
				assert.Equal(t, result.Output, lastTurn.Content)
				assert.Zero(t, result.TokensTotal)
				assert.Zero(t, result.TokensOutput)
				assert.Zero(t, lastTurn.Tokens)
			}
			assert.Equal(t, stateBefore, state)
			assertPartialResultConfidentiality(t, result.RawOutput, result.Output, result.DisplayOutput, result.Response, err, log)
		})
	}
}

func assertAuthoritativeCommandError(t *testing.T, err error, commandErr *partialResultCommandError) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, commandErr)
	var gotCommandErr *partialResultCommandError
	require.True(t, errors.As(err, &gotCommandErr))
	assert.Same(t, commandErr, gotCommandErr)
	assert.Same(t, commandErr, errors.Unwrap(err), "adapter must return the base command error wrapper unchanged")
	assert.NotContains(t, err.Error(), "provider-native-error-canary")
}

func assertPartialResultConfidentiality(
	t *testing.T,
	rawOutput string,
	output string,
	displayOutput string,
	response any,
	err error,
	log *mocks.MockLogger,
) {
	t.Helper()
	assert.Contains(t, rawOutput, partialResultWrapperCanary)

	exposed := strings.Join([]string{output, displayOutput, fmt.Sprint(response), err.Error(), fmt.Sprint(log.GetMessages())}, "\n")
	assert.NotContains(t, exposed, partialResultWrapperCanary)
	assert.NotContains(t, exposed, partialResultPromptCanary)
	assert.NotContains(t, exposed, partialResultStateCanary)
}
