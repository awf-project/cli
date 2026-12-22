package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testExecuteHooks() cliProviderHooks {
	return cliProviderHooks{
		buildExecuteArgs: func(prompt string, options map[string]any) ([]string, error) {
			return []string{"--prompt", prompt}, nil
		},
	}
}

func testConversationHooks() cliProviderHooks {
	return cliProviderHooks{
		buildConversationArgs: func(state *workflow.ConversationState, prompt string, options map[string]any) ([]string, error) {
			return []string{"--prompt", prompt}, nil
		},
		extractSessionID: func(output string) (string, error) {
			return "", nil
		},
	}
}

// mockTokenizerWithTracker records calls and returns configured values.
type mockTokenizerWithTracker struct {
	countTokensResult      int
	countTokensError       error
	countTokensResults     []int
	countTokensErrors      []error
	countTurnsTokensResult int
	countTurnsTokensError  error
	isEstimate             bool
	modelName              string

	countTokensCalls      []string
	countTurnsTokensCalls [][]string
}

func newMockTokenizerWithTracker(tokensResult int, isEst bool) *mockTokenizerWithTracker {
	return &mockTokenizerWithTracker{
		countTokensResult:      tokensResult,
		countTurnsTokensResult: tokensResult,
		isEstimate:             isEst,
		modelName:              "test-tokenizer",
	}
}

func (m *mockTokenizerWithTracker) CountTokens(text string) (int, error) {
	callIndex := len(m.countTokensCalls)
	m.countTokensCalls = append(m.countTokensCalls, text)
	if callIndex < len(m.countTokensResults) {
		var err error
		if callIndex < len(m.countTokensErrors) {
			err = m.countTokensErrors[callIndex]
		}
		return m.countTokensResults[callIndex], err
	}
	return m.countTokensResult, m.countTokensError
}

func (m *mockTokenizerWithTracker) CountTurnsTokens(turns []string) (int, error) {
	m.countTurnsTokensCalls = append(m.countTurnsTokensCalls, turns)
	return m.countTurnsTokensResult, m.countTurnsTokensError
}

func (m *mockTokenizerWithTracker) IsEstimate() bool {
	return m.isEstimate
}

func (m *mockTokenizerWithTracker) ModelName() string {
	return m.modelName
}

func TestBaseCLIProviderCarriesEstimatedTokenUsage(t *testing.T) {
	t.Run("public provider execution projects fallback usage", func(t *testing.T) {
		mockExec := mocks.NewMockCLIExecutor()
		mockExec.SetOutput([]byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"fallback answer"}],"stopReason":"stop"}}`), nil)
		tokenizer := newMockTokenizerWithTracker(12, true)
		provider := NewPiProviderWithOptions(WithPiExecutor(mockExec), WithPiTokenizer(tokenizer))

		result, err := provider.Execute(context.Background(), "prompt", nil, nil, nil)

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, "fallback answer", result.Output)
		assert.Equal(t, 12, result.Tokens)
		assert.True(t, result.TokensEstimated)
		assert.Nil(t, result.Usage.Input)
		require.NotNil(t, result.Usage.Output)
		assert.Equal(t, 12, *result.Usage.Output)
		assert.Nil(t, result.Usage.CachedInput)
		require.NotNil(t, result.Usage.Total)
		assert.Equal(t, 12, *result.Usage.Total)
		assert.True(t, result.Usage.Estimated)
		assert.Len(t, mockExec.GetCalls(), 1)
		assert.Len(t, tokenizer.countTokensCalls, 2)
	})

	t.Run("ordinary fallback projects known output and total", func(t *testing.T) {
		tests := []struct {
			name      string
			tokens    int
			estimated bool
		}{
			{name: "estimated positive count", tokens: 42, estimated: true},
			{name: "exact explicit zero", tokens: 0, estimated: false},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				mockExec := mocks.NewMockCLIExecutor()
				mockExec.SetOutput([]byte("response"), nil)
				tokenizer := newMockTokenizerWithTracker(tt.tokens, tt.estimated)
				provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testExecuteHooks())
				provider.tokenizer = tokenizer

				result, _, err := provider.execute(context.Background(), "prompt", nil, nil, nil)

				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, tt.tokens, result.Tokens)
				assert.Equal(t, tt.estimated, result.TokensEstimated)
				assert.Nil(t, result.Usage.Input)
				assert.Equal(t, &tt.tokens, result.Usage.Output)
				assert.Nil(t, result.Usage.CachedInput)
				assert.Equal(t, &tt.tokens, result.Usage.Total)
				assert.Equal(t, tt.estimated, result.Usage.Estimated)
				assert.Equal(t, []string{"response"}, tokenizer.countTokensCalls)
				assert.Empty(t, tokenizer.countTurnsTokensCalls)
			})
		}
	})

	t.Run("conversation fallback projects input output and total", func(t *testing.T) {
		for _, tt := range []struct {
			name      string
			estimated bool
		}{
			{name: "estimated tokenizer", estimated: true},
			{name: "exact tokenizer", estimated: false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				mockExec := mocks.NewMockCLIExecutor()
				mockExec.SetOutput([]byte("assistant response"), nil)
				tokenizer := newMockTokenizerWithTracker(7, tt.estimated)
				tokenizer.countTurnsTokensResult = 11
				provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
				provider.tokenizer = tokenizer

				result, _, err := provider.executeConversation(
					context.Background(),
					&workflow.ConversationState{},
					"user prompt",
					nil,
					nil,
					nil,
				)

				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, 11, result.TokensInput)
				assert.Equal(t, 7, result.TokensOutput)
				assert.Equal(t, 18, result.TokensTotal)
				assert.Equal(t, tt.estimated, result.TokensEstimated)
				require.NotNil(t, result.Usage.Input)
				require.NotNil(t, result.Usage.Output)
				require.NotNil(t, result.Usage.Total)
				assert.Equal(t, 11, *result.Usage.Input)
				assert.Equal(t, 7, *result.Usage.Output)
				assert.Nil(t, result.Usage.CachedInput)
				assert.Equal(t, 18, *result.Usage.Total)
				assert.Equal(t, tt.estimated, result.Usage.Estimated)
				assert.Equal(t, []string{"assistant response"}, tokenizer.countTokensCalls)
				require.Len(t, tokenizer.countTurnsTokensCalls, 1)
			})
		}
	})

	t.Run("reported usage bypasses fallback projection", func(t *testing.T) {
		mockExec := mocks.NewMockCLIExecutor()
		mockExec.SetOutput([]byte("provider response"), nil)
		tokenizer := newMockTokenizerWithTracker(99, true)
		hooks := testExecuteHooks()
		hooks.extractTokenUsage = func(string) *tokenUsage {
			return &tokenUsage{TotalTokens: 23}
		}
		provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, hooks)
		provider.tokenizer = tokenizer

		result, _, err := provider.execute(context.Background(), "prompt", nil, nil, nil)

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, 23, result.Tokens)
		assert.False(t, result.TokensEstimated)
		assert.False(t, result.Usage.HasKnownCounts())
		assert.False(t, result.Usage.Estimated)
		assert.Empty(t, tokenizer.countTokensCalls)
		assert.Empty(t, tokenizer.countTurnsTokensCalls)
		assert.Len(t, mockExec.GetCalls(), 1)

		conversationExec := mocks.NewMockCLIExecutor()
		conversationExec.SetOutput([]byte("provider response"), nil)
		conversationTokenizer := newMockTokenizerWithTracker(99, true)
		conversationHooks := testConversationHooks()
		conversationHooks.extractTokenUsage = func(string) *tokenUsage {
			return &tokenUsage{InputTokens: 10, OutputTokens: 13, TotalTokens: 23}
		}
		conversationProvider := newBaseCLIProvider("test", "test-binary", conversationExec, nil, conversationHooks)
		conversationProvider.tokenizer = conversationTokenizer

		conversationResult, _, conversationErr := conversationProvider.executeConversation(
			context.Background(),
			&workflow.ConversationState{},
			"prompt",
			nil,
			nil,
			nil,
		)

		require.NoError(t, conversationErr)
		require.NotNil(t, conversationResult)
		assert.Equal(t, 10, conversationResult.TokensInput)
		assert.Equal(t, 13, conversationResult.TokensOutput)
		assert.Equal(t, 23, conversationResult.TokensTotal)
		assert.False(t, conversationResult.TokensEstimated)
		assert.False(t, conversationResult.Usage.HasKnownCounts())
		assert.False(t, conversationResult.Usage.Estimated)
		assert.Empty(t, conversationTokenizer.countTokensCalls)
		assert.Empty(t, conversationTokenizer.countTurnsTokensCalls)
		assert.Len(t, conversationExec.GetCalls(), 1)
	})

	t.Run("failed execution preserves error without fallback usage", func(t *testing.T) {
		executionErr := errors.New("command failed")
		mockExec := mocks.NewMockCLIExecutor()
		mockExec.SetOutput([]byte("diagnostic output"), nil)
		mockExec.SetError(executionErr)
		tokenizer := newMockTokenizerWithTracker(99, true)
		provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testExecuteHooks())
		provider.tokenizer = tokenizer

		result, _, err := provider.execute(context.Background(), "prompt", nil, nil, nil)

		require.ErrorIs(t, err, executionErr)
		require.NotNil(t, result)
		assert.Zero(t, result.Tokens)
		assert.False(t, result.TokensEstimated)
		assert.False(t, result.Usage.HasKnownCounts())
		assert.Empty(t, tokenizer.countTokensCalls)
		assert.Empty(t, tokenizer.countTurnsTokensCalls)
	})

	t.Run("tokenizer failures leave canonical usage unavailable", func(t *testing.T) {
		ordinaryExec := mocks.NewMockCLIExecutor()
		ordinaryExec.SetOutput([]byte("response"), nil)
		ordinaryTokenizer := newMockTokenizerWithTracker(17, true)
		ordinaryTokenizer.countTokensError = errors.New("output unavailable")
		ordinaryLog := mocks.NewMockLogger()
		ordinaryProvider := newBaseCLIProvider("test", "test-binary", ordinaryExec, ordinaryLog, testExecuteHooks())
		ordinaryProvider.tokenizer = ordinaryTokenizer

		ordinaryResult, _, ordinaryErr := ordinaryProvider.execute(context.Background(), "prompt", nil, nil, nil)

		require.NoError(t, ordinaryErr)
		require.NotNil(t, ordinaryResult)
		assert.Equal(t, 17, ordinaryResult.Tokens)
		assert.False(t, ordinaryResult.TokensEstimated)
		assert.False(t, ordinaryResult.Usage.HasKnownCounts())
		assert.False(t, ordinaryResult.Usage.Estimated)
		assert.Len(t, ordinaryTokenizer.countTokensCalls, 1)
		assert.Empty(t, ordinaryLog.GetMessages(), "tokenizer errors must not be logged")

		tests := []struct {
			name           string
			countTokensErr error
			countTurnsErr  error
		}{
			{name: "output count fails", countTokensErr: errors.New("output unavailable")},
			{name: "input count fails", countTurnsErr: errors.New("input unavailable")},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				mockExec := mocks.NewMockCLIExecutor()
				mockExec.SetOutput([]byte("assistant response"), nil)
				tokenizer := newMockTokenizerWithTracker(7, true)
				tokenizer.countTurnsTokensResult = 11
				tokenizer.countTokensError = tt.countTokensErr
				tokenizer.countTurnsTokensError = tt.countTurnsErr
				log := mocks.NewMockLogger()
				provider := newBaseCLIProvider("test", "test-binary", mockExec, log, testConversationHooks())
				provider.tokenizer = tokenizer

				result, _, err := provider.executeConversation(
					context.Background(),
					&workflow.ConversationState{},
					"user prompt",
					nil,
					nil,
					nil,
				)

				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, 11, result.TokensInput)
				assert.Equal(t, 7, result.TokensOutput)
				assert.Equal(t, 18, result.TokensTotal)
				assert.False(t, result.TokensEstimated)
				assert.False(t, result.Usage.HasKnownCounts())
				assert.False(t, result.Usage.Estimated)
				assert.Len(t, tokenizer.countTokensCalls, 1)
				assert.Len(t, tokenizer.countTurnsTokensCalls, 1)
				assert.Empty(t, log.GetMessages(), "tokenizer errors must not be logged")
			})
		}
	})

	t.Run("synchronization helpers update canonical and compatibility fields", func(t *testing.T) {
		tests := []struct {
			name      string
			apply     func() (workflow.TokenUsage, []int, bool)
			input     *int
			output    int
			total     int
			estimated bool
		}{
			{
				name: "agent known zero exact",
				apply: func() (workflow.TokenUsage, []int, bool) {
					result := &workflow.AgentResult{}
					syncAgentTokenUsage(result, 0, false)
					return result.Usage, []int{result.Tokens}, result.TokensEstimated
				},
				output:    0,
				total:     0,
				estimated: false,
			},
			{
				name: "conversation known zero input exact",
				apply: func() (workflow.TokenUsage, []int, bool) {
					result := &workflow.ConversationResult{}
					syncConversationTokenUsage(result, 0, 9, false)
					return result.Usage, []int{result.TokensInput, result.TokensOutput, result.TokensTotal}, result.TokensEstimated
				},
				input:     func() *int { value := 0; return &value }(),
				output:    9,
				total:     9,
				estimated: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				usage, compatibility, estimated := tt.apply()

				assert.Equal(t, tt.input, usage.Input)
				assert.Equal(t, &tt.output, usage.Output)
				assert.Nil(t, usage.CachedInput)
				assert.Equal(t, &tt.total, usage.Total)
				assert.Equal(t, tt.estimated, usage.Estimated)
				assert.Equal(t, tt.estimated, estimated)
				if tt.input == nil {
					assert.Equal(t, []int{tt.output}, compatibility)
				} else {
					assert.Equal(t, []int{*tt.input, tt.output, tt.total}, compatibility)
				}
			})
		}
	})

	t.Run("conversation final output recount preserves presence and failure semantics", func(t *testing.T) {
		t.Run("known zero input is recounted", func(t *testing.T) {
			tokenizer := newMockTokenizerWithTracker(9, true)
			provider := newBaseCLIProvider("test", "test-binary", mocks.NewMockCLIExecutor(), nil, testConversationHooks())
			provider.tokenizer = tokenizer
			result := &workflow.ConversationResult{
				State: &workflow.ConversationState{Turns: []workflow.Turn{{Role: workflow.TurnRoleAssistant, Content: "old", Tokens: 7}}},
			}
			syncConversationTokenUsage(result, 0, 7, true)

			provider.applyConversationAssistantOutput(result, "new")

			assert.Equal(t, 0, result.TokensInput)
			assert.Equal(t, 9, result.TokensOutput)
			assert.Equal(t, 9, result.TokensTotal)
			require.NotNil(t, result.Usage.Input)
			require.NotNil(t, result.Usage.Output)
			require.NotNil(t, result.Usage.Total)
			assert.Equal(t, 0, *result.Usage.Input)
			assert.Equal(t, 9, *result.Usage.Output)
			assert.Equal(t, 9, *result.Usage.Total)
			assert.Equal(t, "new", result.State.Turns[0].Content)
			assert.Equal(t, 9, result.State.Turns[0].Tokens)
			assert.Len(t, tokenizer.countTokensCalls, 1)
		})

		t.Run("missing canonical input skips recount", func(t *testing.T) {
			tokenizer := newMockTokenizerWithTracker(9, true)
			provider := newBaseCLIProvider("test", "test-binary", mocks.NewMockCLIExecutor(), nil, testConversationHooks())
			provider.tokenizer = tokenizer
			result := &workflow.ConversationResult{
				TokensInput:     5,
				TokensOutput:    7,
				TokensTotal:     12,
				TokensEstimated: true,
				State:           &workflow.ConversationState{Turns: []workflow.Turn{{Role: workflow.TurnRoleAssistant, Content: "old", Tokens: 7}}},
			}

			provider.applyConversationAssistantOutput(result, "new")

			assert.Equal(t, 5, result.TokensInput)
			assert.Equal(t, 7, result.TokensOutput)
			assert.Equal(t, 12, result.TokensTotal)
			assert.Equal(t, "new", result.State.Turns[0].Content)
			assert.Empty(t, tokenizer.countTokensCalls)
		})

		t.Run("non-estimated usage skips recount", func(t *testing.T) {
			tokenizer := newMockTokenizerWithTracker(9, true)
			provider := newBaseCLIProvider("test", "test-binary", mocks.NewMockCLIExecutor(), nil, testConversationHooks())
			provider.tokenizer = tokenizer
			input := 5
			output := 7
			total := 12
			result := &workflow.ConversationResult{
				TokensInput:  5,
				TokensOutput: 7,
				TokensTotal:  12,
				Usage: workflow.TokenUsage{
					Input:  &input,
					Output: &output,
					Total:  &total,
				},
				State: &workflow.ConversationState{Turns: []workflow.Turn{{Role: workflow.TurnRoleAssistant, Content: "old", Tokens: 7}}},
			}

			provider.applyConversationAssistantOutput(result, "new")

			assert.Equal(t, 5, result.TokensInput)
			assert.Equal(t, 7, result.TokensOutput)
			assert.Equal(t, 12, result.TokensTotal)
			assert.Equal(t, "new", result.State.Turns[0].Content)
			assert.Empty(t, tokenizer.countTokensCalls)
		})

		t.Run("failed recount retains compatibility and clears canonical usage", func(t *testing.T) {
			tokenizer := newMockTokenizerWithTracker(9, true)
			tokenizer.countTokensError = errors.New("recount unavailable")
			log := mocks.NewMockLogger()
			provider := newBaseCLIProvider("test", "test-binary", mocks.NewMockCLIExecutor(), log, testConversationHooks())
			provider.tokenizer = tokenizer
			result := &workflow.ConversationResult{
				State: &workflow.ConversationState{Turns: []workflow.Turn{{Role: workflow.TurnRoleAssistant, Content: "old", Tokens: 7}}},
			}
			syncConversationTokenUsage(result, 5, 7, true)

			provider.applyConversationAssistantOutput(result, "new")

			assert.Equal(t, 5, result.TokensInput)
			assert.Equal(t, 7, result.TokensOutput)
			assert.Equal(t, 12, result.TokensTotal)
			assert.False(t, result.TokensEstimated)
			assert.False(t, result.Usage.HasKnownCounts())
			assert.False(t, result.Usage.Estimated)
			assert.Equal(t, "new", result.State.Turns[0].Content)
			assert.Len(t, tokenizer.countTokensCalls, 1)
			assert.Empty(t, log.GetMessages(), "tokenizer recount errors must not be logged")
		})
	})

	t.Run("provider final output recounts synchronize canonical and compatibility usage", testProviderFinalOutputRecounts)
}

func testProviderFinalOutputRecounts(t *testing.T) {
	type providerCase struct {
		name         string
		output       string
		conversation bool
		newProvider  func(ports.CLIExecutor, ports.Tokenizer) ports.AgentProvider
	}

	cases := []providerCase{
		{
			name:   "claude_execute",
			output: `{"type":"result","subtype":"success","result":"final answer","session_id":"session-1"}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewClaudeProviderWithOptions(WithClaudeExecutor(executor), WithClaudeTokenizer(tokenizer))
			},
		},
		{
			name:   "codex_execute",
			output: ndjsonLine("final answer"),
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewCodexProviderWithOptions(WithCodexExecutor(executor), WithCodexTokenizer(tokenizer))
			},
		},
		{
			name:         "codex_conversation",
			output:       `{"type":"thread.started","thread_id":"session-1"}` + "\n" + ndjsonLine("final answer"),
			conversation: true,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewCodexProviderWithOptions(WithCodexExecutor(executor), WithCodexTokenizer(tokenizer))
			},
		},
		{
			name:   "copilot_execute",
			output: `{"type":"assistant.message","data":{"content":"final answer","messageId":"message-1"}}` + "\n" + `{"type":"result","sessionId":"session-1","exitCode":0}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewCopilotProviderWithOptions(WithCopilotExecutor(executor), WithCopilotTokenizer(tokenizer))
			},
		},
		{
			name:   "gemini_execute",
			output: `{"type":"message","role":"assistant","content":"final answer"}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewGeminiProviderWithOptions(WithGeminiExecutor(executor), WithGeminiTokenizer(tokenizer))
			},
		},
		{
			name:   "mistral_vibe_execute",
			output: `{"type":"message","role":"assistant","content":"final answer"}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewMistralVibeProviderWithOptions(WithMistralVibeExecutor(executor), WithMistralVibeTokenizer(tokenizer))
			},
		},
		{
			name:         "mistral_vibe_conversation",
			output:       `{"type":"message","role":"assistant","content":"final answer"}`,
			conversation: true,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewMistralVibeProviderWithOptions(WithMistralVibeExecutor(executor), WithMistralVibeTokenizer(tokenizer))
			},
		},
		{
			name:   "opencode_execute",
			output: `{"type":"text","part":{"text":"final answer"}}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(executor), WithOpenCodeTokenizer(tokenizer))
			},
		},
		{
			name:   "pi_execute",
			output: `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"final answer"}],"stopReason":"stop"}}`,
			newProvider: func(executor ports.CLIExecutor, tokenizer ports.Tokenizer) ports.AgentProvider {
				return NewPiProviderWithOptions(WithPiExecutor(executor), WithPiTokenizer(tokenizer))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := func(tokenizer *mockTokenizerWithTracker) (*workflow.AgentResult, *workflow.ConversationResult, error) {
				executor := mocks.NewMockCLIExecutor()
				executor.SetOutput([]byte(tc.output), nil)
				provider := tc.newProvider(executor, tokenizer)
				if tc.conversation {
					result, err := provider.ExecuteConversation(
						context.Background(),
						&workflow.ConversationState{},
						"prompt",
						nil,
						nil,
						nil,
					)
					return nil, result, err
				}
				result, err := provider.Execute(context.Background(), "prompt", nil, nil, nil)
				return result, nil, err
			}

			tokenizer := newMockTokenizerWithTracker(0, true)
			tokenizer.countTokensResults = []int{101, 7}
			tokenizer.countTurnsTokensResult = 0
			agentResult, conversationResult, err := run(tokenizer)

			require.NoError(t, err)
			expectedTokenInputs := []string{tc.output, "final answer"}
			if tc.conversation {
				expectedTokenInputs[0] = "final answer"
			}
			assert.Equal(t, expectedTokenInputs, tokenizer.countTokensCalls)
			if tc.conversation {
				require.NotNil(t, conversationResult)
				assert.Equal(t, "final answer", conversationResult.Output)
				assert.Equal(t, 0, conversationResult.TokensInput)
				assert.Equal(t, 7, conversationResult.TokensOutput)
				assert.Equal(t, 7, conversationResult.TokensTotal)
				assert.True(t, conversationResult.TokensEstimated)
				require.NotNil(t, conversationResult.Usage.Input)
				require.NotNil(t, conversationResult.Usage.Output)
				require.NotNil(t, conversationResult.Usage.Total)
				assert.Equal(t, 0, *conversationResult.Usage.Input)
				assert.Equal(t, 7, *conversationResult.Usage.Output)
				assert.Nil(t, conversationResult.Usage.CachedInput)
				assert.Equal(t, 7, *conversationResult.Usage.Total)
				assert.True(t, conversationResult.Usage.Estimated)
				require.NotNil(t, conversationResult.State)
				require.NotEmpty(t, conversationResult.State.Turns)
				lastTurn := conversationResult.State.Turns[len(conversationResult.State.Turns)-1]
				assert.Equal(t, "final answer", lastTurn.Content)
				assert.Equal(t, 7, lastTurn.Tokens)
				require.Len(t, tokenizer.countTurnsTokensCalls, 1)
			} else {
				require.NotNil(t, agentResult)
				assert.Equal(t, "final answer", agentResult.Output)
				assert.Equal(t, 7, agentResult.Tokens)
				assert.True(t, agentResult.TokensEstimated)
				assert.Nil(t, agentResult.Usage.Input)
				require.NotNil(t, agentResult.Usage.Output)
				require.NotNil(t, agentResult.Usage.Total)
				assert.Equal(t, 7, *agentResult.Usage.Output)
				assert.Nil(t, agentResult.Usage.CachedInput)
				assert.Equal(t, 7, *agentResult.Usage.Total)
				assert.True(t, agentResult.Usage.Estimated)
				assert.Empty(t, tokenizer.countTurnsTokensCalls)
			}

			baseErrorTokenizer := newMockTokenizerWithTracker(0, true)
			baseErrorTokenizer.countTokensResults = []int{101}
			baseErrorTokenizer.countTokensErrors = []error{errors.New("base count unavailable")}
			baseErrorTokenizer.countTurnsTokensResult = 5
			agentResult, conversationResult, err = run(baseErrorTokenizer)

			require.NoError(t, err)
			assert.Len(t, baseErrorTokenizer.countTokensCalls, 1)
			if tc.conversation {
				require.NotNil(t, conversationResult)
				assert.Equal(t, "final answer", conversationResult.Output)
				assert.Equal(t, 5, conversationResult.TokensInput)
				assert.Equal(t, 101, conversationResult.TokensOutput)
				assert.Equal(t, 106, conversationResult.TokensTotal)
				assert.False(t, conversationResult.TokensEstimated)
				assert.False(t, conversationResult.Usage.HasKnownCounts())
				require.NotNil(t, conversationResult.State)
				require.NotEmpty(t, conversationResult.State.Turns)
				lastTurn := conversationResult.State.Turns[len(conversationResult.State.Turns)-1]
				assert.Equal(t, "final answer", lastTurn.Content)
				assert.Equal(t, 101, lastTurn.Tokens)
			} else {
				require.NotNil(t, agentResult)
				assert.Equal(t, "final answer", agentResult.Output)
				assert.Equal(t, 101, agentResult.Tokens)
				assert.False(t, agentResult.TokensEstimated)
				assert.False(t, agentResult.Usage.HasKnownCounts())
			}

			finalErrorTokenizer := newMockTokenizerWithTracker(0, true)
			finalErrorTokenizer.countTokensResults = []int{101, 7}
			finalErrorTokenizer.countTokensErrors = []error{nil, errors.New("final recount unavailable")}
			finalErrorTokenizer.countTurnsTokensResult = 5
			agentResult, conversationResult, err = run(finalErrorTokenizer)

			require.NoError(t, err)
			assert.Len(t, finalErrorTokenizer.countTokensCalls, 2)
			if tc.conversation {
				require.NotNil(t, conversationResult)
				assert.Equal(t, "final answer", conversationResult.Output)
				assert.Equal(t, 5, conversationResult.TokensInput)
				assert.Equal(t, 101, conversationResult.TokensOutput)
				assert.Equal(t, 106, conversationResult.TokensTotal)
				assert.False(t, conversationResult.TokensEstimated)
				assert.False(t, conversationResult.Usage.HasKnownCounts())
				require.NotNil(t, conversationResult.State)
				require.NotEmpty(t, conversationResult.State.Turns)
				lastTurn := conversationResult.State.Turns[len(conversationResult.State.Turns)-1]
				assert.Equal(t, "final answer", lastTurn.Content)
				assert.Equal(t, 101, lastTurn.Tokens)
			} else {
				require.NotNil(t, agentResult)
				assert.Equal(t, "final answer", agentResult.Output)
				assert.Equal(t, 101, agentResult.Tokens)
				assert.False(t, agentResult.TokensEstimated)
				assert.False(t, agentResult.Usage.HasKnownCounts())
			}

			if !tc.conversation {
				return
			}

			inputErrorTokenizer := newMockTokenizerWithTracker(101, true)
			inputErrorTokenizer.countTurnsTokensResult = 5
			inputErrorTokenizer.countTurnsTokensError = errors.New("input count unavailable")
			_, conversationResult, err = run(inputErrorTokenizer)

			require.NoError(t, err)
			require.NotNil(t, conversationResult)
			assert.Equal(t, "final answer", conversationResult.Output)
			assert.Equal(t, 5, conversationResult.TokensInput)
			assert.Equal(t, 101, conversationResult.TokensOutput)
			assert.Equal(t, 106, conversationResult.TokensTotal)
			assert.False(t, conversationResult.TokensEstimated)
			assert.False(t, conversationResult.Usage.HasKnownCounts())
			assert.Len(t, inputErrorTokenizer.countTokensCalls, 1)
			require.Len(t, inputErrorTokenizer.countTurnsTokensCalls, 1)
			require.NotNil(t, conversationResult.State)
			require.NotEmpty(t, conversationResult.State.Turns)
			lastTurn := conversationResult.State.Turns[len(conversationResult.State.Turns)-1]
			assert.Equal(t, "final answer", lastTurn.Content)
			assert.Equal(t, 101, lastTurn.Tokens)
		})
	}
}

func TestBaseCLIProvider_HasTokenizerField(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testExecuteHooks())

	require.NotNil(t, provider)
	assert.NotNil(t, provider.tokenizer)
}

func TestBaseCLIProvider_Execute_UsesInjectedTokenizer(t *testing.T) {
	tests := []struct {
		name           string
		outputStr      string
		expectedTokens int
	}{
		{
			name:           "simple output",
			outputStr:      "4",
			expectedTokens: 42,
		},
		{
			name:           "longer output",
			outputStr:      "This is a longer response",
			expectedTokens: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := mocks.NewMockCLIExecutor()
			mockExec.SetOutput([]byte(tt.outputStr), nil)

			mockTokenizer := newMockTokenizerWithTracker(tt.expectedTokens, false)

			provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testExecuteHooks())
			provider.tokenizer = mockTokenizer

			result, _, err := provider.execute(context.Background(), "test prompt", nil, nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.expectedTokens, result.Tokens)
			assert.Len(t, mockTokenizer.countTokensCalls, 1)
			assert.Equal(t, tt.outputStr, mockTokenizer.countTokensCalls[0])
		})
	}
}

func TestBaseCLIProvider_ExecuteConversation_UsesInjectedTokenizerForAssistantTokens(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("assistant response"), nil)

	mockTokenizer := newMockTokenizerWithTracker(77, false)

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
	provider.tokenizer = mockTokenizer

	state := &workflow.ConversationState{
		SessionID: "",
		Turns:     []workflow.Turn{},
	}

	result, _, err := provider.executeConversation(context.Background(), state, "user prompt", nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 77, result.TokensOutput)
	assert.Len(t, mockTokenizer.countTokensCalls, 1)
	assert.Equal(t, "assistant response", mockTokenizer.countTokensCalls[0])
}

func TestBaseCLIProvider_ExecuteConversation_UsesCountTurnsTokens(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)

	mockTokenizer := newMockTokenizerWithTracker(100, false)

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
	provider.tokenizer = mockTokenizer

	state := &workflow.ConversationState{
		SessionID: "",
		Turns: []workflow.Turn{
			{Role: workflow.TurnRoleUser, Content: "first user message"},
			{Role: workflow.TurnRoleAssistant, Content: "first assistant response"},
		},
	}

	result, _, err := provider.executeConversation(context.Background(), state, "second user message", nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 100, result.TokensInput)
	assert.Len(t, mockTokenizer.countTurnsTokensCalls, 1)
	// After adding user turn (3 turns total) and assistant turn (4 turns total),
	// limit = 4 - 1 = 3, so countTurnsTokens receives turns[0:3] = original 2 + new user turn
	assert.Len(t, mockTokenizer.countTurnsTokensCalls[0], 3)
	assert.Equal(t, "first user message", mockTokenizer.countTurnsTokensCalls[0][0])
	assert.Equal(t, "first assistant response", mockTokenizer.countTurnsTokensCalls[0][1])
	assert.Equal(t, "second user message", mockTokenizer.countTurnsTokensCalls[0][2])
}

func TestBaseCLIProvider_ExecuteConversation_NoTurnMutation(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)

	mockTokenizer := newMockTokenizerWithTracker(50, false)

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
	provider.tokenizer = mockTokenizer

	initialState := &workflow.ConversationState{
		SessionID: "",
		Turns: []workflow.Turn{
			{Role: workflow.TurnRoleUser, Content: "initial turn", Tokens: 10},
		},
	}

	originalTokens := initialState.Turns[0].Tokens

	_, _, err := provider.executeConversation(context.Background(), initialState, "test prompt", nil, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, originalTokens, initialState.Turns[0].Tokens, "prior turn tokens should not be mutated")
	assert.Len(t, initialState.Turns, 1, "original state should not be modified")
}

func TestBaseCLIProvider_ExecuteConversation_ExtractsLastTurnContents(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("new response"), nil)

	mockTokenizer := newMockTokenizerWithTracker(100, false)

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
	provider.tokenizer = mockTokenizer

	state := &workflow.ConversationState{
		SessionID: "",
		Turns: []workflow.Turn{
			{Role: workflow.TurnRoleUser, Content: "turn 1"},
			{Role: workflow.TurnRoleAssistant, Content: "turn 2"},
			{Role: workflow.TurnRoleUser, Content: "turn 3"},
		},
	}

	result, _, err := provider.executeConversation(context.Background(), state, "new user message", nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, mockTokenizer.countTurnsTokensCalls, 1)

	turnContents := mockTokenizer.countTurnsTokensCalls[0]
	// Starting with 3 turns, add user (4 total), add assistant (5 total)
	// limit = 5 - 1 = 4, so turns[0:4] = original 3 + new user message
	assert.Len(t, turnContents, 4, "should include all prior turns and new user message, excluding newly added assistant turn")
	assert.Equal(t, "turn 1", turnContents[0])
	assert.Equal(t, "turn 2", turnContents[1])
	assert.Equal(t, "turn 3", turnContents[2])
	assert.Equal(t, "new user message", turnContents[3])
}

func TestBaseCLIProvider_ExecuteConversation_EmptyTurnsCountTurnsTokens(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("response"), nil)

	mockTokenizer := newMockTokenizerWithTracker(42, false)

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testConversationHooks())
	provider.tokenizer = mockTokenizer

	state := &workflow.ConversationState{
		SessionID: "",
		Turns:     []workflow.Turn{},
	}

	result, _, err := provider.executeConversation(context.Background(), state, "first message", nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, mockTokenizer.countTurnsTokensCalls, 1)
	// Starting with 0 turns, add user (1 turn total), add assistant (2 turns total)
	// limit = 2 - 1 = 1, so turns[0:1] = the first user message
	assert.Len(t, mockTokenizer.countTurnsTokensCalls[0], 1, "should include the first user message added by executeConversation")
	assert.Equal(t, "first message", mockTokenizer.countTurnsTokensCalls[0][0])
}

func TestBaseCLIProvider_TokenizerNotCalledOnError(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockTokenizer := newMockTokenizerWithTracker(42, false)

	hooks := cliProviderHooks{
		buildExecuteArgs: func(prompt string, options map[string]any) ([]string, error) {
			return nil, errors.New("build args failed")
		},
	}

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, hooks)
	provider.tokenizer = mockTokenizer

	_, _, err := provider.execute(context.Background(), "test", nil, nil, nil)

	require.Error(t, err)
	assert.Empty(t, mockTokenizer.countTokensCalls, "tokenizer should not be called on buildExecuteArgs error")
}

func TestBaseCLIProvider_TokenizerWithBothExecutePaths(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput([]byte("output"), nil)

	mockTokenizer := newMockTokenizerWithTracker(88, false)

	conversationHooks := testConversationHooks()
	conversationHooks.extractSessionID = func(output string) (string, error) {
		return "session-1", nil
	}

	provider := newBaseCLIProvider("test", "test-binary", mockExec, nil, testExecuteHooks())
	provider.tokenizer = mockTokenizer

	result1, _, err1 := provider.execute(context.Background(), "test1", nil, nil, nil)
	require.NoError(t, err1)
	require.NotNil(t, result1)
	assert.Equal(t, 88, result1.Tokens)

	mockExec.SetOutput([]byte("output2"), nil)
	provider.hooks = conversationHooks

	state := &workflow.ConversationState{
		SessionID: "",
		Turns:     []workflow.Turn{},
	}

	result2, _, err2 := provider.executeConversation(context.Background(), state, "test2", nil, nil, nil)
	require.NoError(t, err2)
	require.NotNil(t, result2)
	assert.Equal(t, 88, result2.TokensOutput)

	assert.Len(t, mockTokenizer.countTokensCalls, 2, "tokenizer should be used by both execute paths")
	assert.Len(t, mockTokenizer.countTurnsTokensCalls, 1, "only conversation path uses CountTurnsTokens")
}
