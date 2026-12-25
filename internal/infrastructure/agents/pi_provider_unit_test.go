package agents

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixtures mirror real `pi --mode json` output (pi 1.8.0): a session header,
// lifecycle events, then message_end records carrying complete messages.
const (
	piSessionLine   = `{"type":"session","version":3,"id":"01a25c8d-c12e-73b5-9e37-d547c2b07930","timestamp":"2026-12-09T10:00:00.000Z","cwd":"/tmp"}`
	piUserEndLine   = `{"type":"message_end","message":{"role":"user","content":"hi","timestamp":1}}`
	piToolCallLine  = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Let me look."},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"ls"}}],"usage":{"input":100,"output":10,"cacheRead":50,"cacheWrite":0,"totalTokens":160,"cost":{"total":0.001}},"stopReason":"toolUse"}}`
	piToolStartLine = `{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"ls -la"}}`
	piAnswerLine    = `{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"\n\nThe answer is 42."}],"usage":{"input":200,"output":20,"cacheRead":0,"cacheWrite":0,"totalTokens":220,"cost":{"total":0.002}},"stopReason":"stop"}}`
	piDeltaLine     = `{"type":"message_update","usage":{},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"The"}}`
	piSettledLine   = `{"type":"agent_settled","aborted":false}`
	piAbortedLine   = `{"type":"agent_settled","aborted":true}`
)

func piOutput(lines ...string) []byte {
	var buf bytes.Buffer
	for _, l := range lines {
		buf.WriteString(l)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func newMockedPiProvider(stdout []byte) (*PiProvider, *mocks.MockCLIExecutor) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetOutput(stdout, nil)
	return NewPiProviderWithOptions(WithPiExecutor(mockExec)), mockExec
}

func TestPiProvider_Name(t *testing.T) {
	assert.Equal(t, "pi", NewPiProvider().Name())
}

func TestPiProvider_Execute_ExtractsFinalAnswerAndUsage(t *testing.T) {
	out := piOutput(piSessionLine, piUserEndLine, piToolCallLine, piToolStartLine, piDeltaLine, piAnswerLine, piSettledLine)
	provider, mockExec := newMockedPiProvider(out)

	result, err := provider.Execute(context.Background(), "question", nil, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "pi", result.Provider)
	assert.Equal(t, "The answer is 42.", result.Output)
	assert.Equal(t, 380, result.Tokens, "tokens are summed across every assistant message")
	assert.False(t, result.TokensEstimated)
	assert.Nil(t, result.Response)

	calls := mockExec.GetCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "pi", calls[0].Name)
}

func TestPiProvider_Execute_OutputFormatJSONParsesAnswer(t *testing.T) {
	answer := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`
	provider, _ := newMockedPiProvider(piOutput(piSessionLine, answer, piSettledLine))

	result, err := provider.Execute(context.Background(), "p", map[string]any{"output_format": "json"}, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, map[string]any{"ok": true}, result.Response)
}

func TestPiProvider_Execute_FinalAnswerRule(t *testing.T) {
	emptyStop := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"stop"}}`
	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		{
			name:  "tool-call preamble is not the answer when the final reply is empty",
			lines: []string{piSessionLine, piToolCallLine, emptyStop, piSettledLine},
			want:  " ",
		},
		{
			name:  "textless tool call is skipped for the last reply with text",
			lines: []string{piSessionLine, piAnswerLine, `{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"x","arguments":{}}],"stopReason":"toolUse"}}`, piSettledLine},
			want:  "The answer is 42.",
		},
		{
			name:  "pi records without any assistant message give an empty answer",
			lines: []string{piSessionLine, piUserEndLine, piSettledLine},
			want:  " ",
		},
		{
			name:  "output that is not pi JSON is kept for diagnosis",
			lines: []string{"plain text"},
			want:  "plain text\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, _ := newMockedPiProvider(piOutput(tt.lines...))

			result, err := provider.Execute(context.Background(), "p", nil, nil, nil)

			require.NoError(t, err)
			assert.Equal(t, tt.want, result.Output)
		})
	}
}

func TestPiProvider_Execute_Args(t *testing.T) {
	tests := []struct {
		name     string
		prompt   string
		options  map[string]any
		wantArgs []string
	}{
		{
			name:     "no options",
			prompt:   "hello",
			wantArgs: []string{"--mode", "json", "--", "hello"},
		},
		{
			name:     "prompt starting with dash stays after separator",
			prompt:   "- list items",
			wantArgs: []string{"--mode", "json", "--", "- list items"},
		},
		{
			name:     "prompt starting with @ is not read as a file",
			prompt:   "@notes.txt summarize",
			wantArgs: []string{"--mode", "json", "--", " @notes.txt summarize"},
		},
		{
			name:     "system prompt is inlined, never passed as a path-or-text flag",
			prompt:   "p",
			options:  map[string]any{"system_prompt": "README.md"},
			wantArgs: []string{"--mode", "json", "--", "README.md\n\np"},
		},
		{
			name:     "provider, model and thinking",
			prompt:   "p",
			options:  map[string]any{"provider": "anthropic", "model": "sonnet", "thinking": "high"},
			wantArgs: []string{"--mode", "json", "--provider", "anthropic", "--model", "sonnet", "--thinking", "high", "--", "p"},
		},
		{
			name:     "allowlist without MCP entry disables MCP",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": []any{"read", "grep"}},
			wantArgs: []string{"--mode", "json", "--tools", "read,grep", "--no-mcp", "--", "p"},
		},
		{
			name:     "allowlist as comma-separated string",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": "read, grep"},
			wantArgs: []string{"--mode", "json", "--tools", "read,grep", "--no-mcp", "--", "p"},
		},
		{
			name:     "allowlist with MCP entry lets pi filter MCP tools",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": []string{"read", "mcp__radius__*"}},
			wantArgs: []string{"--mode", "json", "--tools", "read,mcp__radius__*", "--", "p"},
		},
		{
			name:     "modifier entries edit the defaults and keep MCP",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": []string{"+codemode", "-write"}},
			wantArgs: []string{"--mode", "json", "--tools", "+codemode,-write", "--", "p"},
		},
		{
			name:     "explicit empty allowlist disables every tool",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": []any{}},
			wantArgs: []string{"--mode", "json", "--no-tools", "--", "p"},
		},
		{
			name:     "empty string allowlist is treated as unset",
			prompt:   "p",
			options:  map[string]any{"allowed_tools": ""},
			wantArgs: []string{"--mode", "json", "--", "p"},
		},
		{
			name:     "denied tools",
			prompt:   "p",
			options:  map[string]any{"denied_tools": []string{"bash", "mcp__*"}},
			wantArgs: []string{"--mode", "json", "--exclude-tools", "bash,mcp__*", "--", "p"},
		},
		{
			name:     "dangerously_skip_permissions is ignored",
			prompt:   "p",
			options:  map[string]any{"dangerously_skip_permissions": true},
			wantArgs: []string{"--mode", "json", "--", "p"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, mockExec := newMockedPiProvider(piOutput(piSessionLine, piAnswerLine))

			_, err := provider.Execute(context.Background(), tt.prompt, tt.options, nil, nil)

			require.NoError(t, err)
			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, tt.wantArgs, calls[0].Args)
		})
	}
}

func TestPiProvider_Execute_FailedRun(t *testing.T) {
	tests := []struct {
		name    string
		lines   []string
		wantErr string
	}{
		{
			name:    "error with message",
			lines:   []string{piSessionLine, `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"429 rate limited"}}`, piSettledLine},
			wantErr: "pi execution failed: response error: 429 rate limited",
		},
		{
			name:    "aborted response without message",
			lines:   []string{piSessionLine, `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"aborted"}}`, piAbortedLine},
			wantErr: "pi execution failed: response aborted",
		},
		{
			name:    "output token limit",
			lines:   []string{piSessionLine, `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"partial"}],"stopReason":"length"}}`, piSettledLine},
			wantErr: "pi execution failed: response reached the output token limit",
		},
		{
			name:    "run aborted after a tool call",
			lines:   []string{piSessionLine, piToolCallLine, piToolStartLine, piAbortedLine},
			wantErr: "pi execution failed: run aborted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, _ := newMockedPiProvider(piOutput(tt.lines...))

			_, err := provider.Execute(context.Background(), "p", nil, nil, nil)

			require.Error(t, err)
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestPiProvider_Execute_ErrorSupersededByRetryIsNotFatal(t *testing.T) {
	failed := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"529 overloaded"}}`
	provider, _ := newMockedPiProvider(piOutput(piSessionLine, failed, piAnswerLine, piSettledLine))

	result, err := provider.Execute(context.Background(), "p", nil, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "The answer is 42.", result.Output)
}

func TestPiProvider_Execute_ExecutorError(t *testing.T) {
	mockExec := mocks.NewMockCLIExecutor()
	mockExec.SetError(errors.New("boom"))
	provider := NewPiProviderWithOptions(WithPiExecutor(mockExec))

	_, err := provider.Execute(context.Background(), "p", nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pi execution failed")
}

func TestPiProvider_Execute_InvalidOptionsDoNotRunCLI(t *testing.T) {
	provider, mockExec := newMockedPiProvider(nil)

	_, err := provider.Execute(context.Background(), "p", map[string]any{"thinking": "ultra"}, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid thinking "ultra"`)
	assert.Empty(t, mockExec.GetCalls())
}

func TestPiProvider_ExecuteConversation_Args(t *testing.T) {
	priorTurns := []workflow.Turn{*workflow.NewTurn(workflow.TurnRoleUser, "a"), *workflow.NewTurn(workflow.TurnRoleAssistant, "b")}
	tests := []struct {
		name     string
		state    *workflow.ConversationState
		prompt   string
		options  map[string]any
		wantArgs []string
	}{
		{
			name:     "first turn inlines system prompt",
			state:    &workflow.ConversationState{},
			prompt:   "hello",
			options:  map[string]any{"system_prompt": "SYS", "model": "m"},
			wantArgs: []string{"--mode", "json", "--model", "m", "--", "SYS\n\nhello"},
		},
		{
			name:     "resume with known session keeps system prompt in the session",
			state:    &workflow.ConversationState{SessionID: "sess-1", Turns: priorTurns},
			prompt:   "hello",
			options:  map[string]any{"system_prompt": "SYS"},
			wantArgs: []string{"--mode", "json", "--session", "sess-1", "--", "hello"},
		},
		{
			name:     "lost session ID starts a new session instead of --continue",
			state:    &workflow.ConversationState{Turns: priorTurns},
			prompt:   "hello",
			options:  map[string]any{"system_prompt": "SYS"},
			wantArgs: []string{"--mode", "json", "--", "SYS\n\nhello"},
		},
		{
			name:     "resumed prompt starting with @ is not read as a file",
			state:    &workflow.ConversationState{SessionID: "sess-1", Turns: priorTurns},
			prompt:   "@file",
			wantArgs: []string{"--mode", "json", "--session", "sess-1", "--", " @file"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, mockExec := newMockedPiProvider(piOutput(piSessionLine, piAnswerLine))

			_, err := provider.ExecuteConversation(context.Background(), tt.state, tt.prompt, tt.options, nil, nil)

			require.NoError(t, err)
			calls := mockExec.GetCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, tt.wantArgs, calls[0].Args)
		})
	}
}

func TestPiProvider_ExecuteConversation_CapturesSessionAndTokens(t *testing.T) {
	provider, _ := newMockedPiProvider(piOutput(piSessionLine, piToolCallLine, piAnswerLine, piSettledLine))

	result, err := provider.ExecuteConversation(context.Background(), &workflow.ConversationState{}, "hello", nil, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "01a25c8d-c12e-73b5-9e37-d547c2b07930", result.State.SessionID)
	assert.Equal(t, "The answer is 42.", result.Output)
	assert.Equal(t, 350, result.TokensInput, "input includes cache reads and writes")
	assert.Equal(t, 30, result.TokensOutput)
	assert.False(t, result.TokensEstimated)
	require.Len(t, result.State.Turns, 2)
	assert.Equal(t, "The answer is 42.", result.State.Turns[1].Content)
}

func TestPiProvider_ExecuteConversation_StatelessFallback(t *testing.T) {
	provider, _ := newMockedPiProvider(piOutput(piAnswerLine))

	result, err := provider.ExecuteConversation(context.Background(), &workflow.ConversationState{}, "hello", nil, nil, nil)

	require.NoError(t, err)
	assert.Empty(t, result.State.SessionID)
	assert.Equal(t, "The answer is 42.", result.Output)
}

func TestPiProvider_ExecuteConversation_FailedRun(t *testing.T) {
	tests := []struct {
		name    string
		lines   []string
		wantErr string
	}{
		{
			name:    "error response",
			lines:   []string{piSessionLine, `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"bad key"}}`},
			wantErr: "pi execution failed: response error: bad key",
		},
		{
			name:    "run aborted",
			lines:   []string{piSessionLine, piToolCallLine, piAbortedLine},
			wantErr: "pi execution failed: run aborted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, _ := newMockedPiProvider(piOutput(tt.lines...))

			_, err := provider.ExecuteConversation(context.Background(), &workflow.ConversationState{}, "hello", nil, nil, nil)

			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestPiProvider_Execute_StreamsFilteredText(t *testing.T) {
	mockExec := &writingCLIExecutor{MockCLIExecutor: mocks.NewMockCLIExecutor(), out: piOutput(piSessionLine, piToolStartLine, piDeltaLine, piAnswerLine, piSettledLine)}
	provider := NewPiProviderWithOptions(WithPiExecutor(mockExec))
	var stdout bytes.Buffer

	result, err := provider.Execute(context.Background(), "p", nil, &stdout, nil)

	require.NoError(t, err)
	assert.Equal(t, "The answer is 42.\n", stdout.String())
	assert.Equal(t, "The answer is 42.", result.DisplayOutput)
}

// writingCLIExecutor forwards its canned output to the stdout writer, like a real process
// would; mocks.MockCLIExecutor never writes to it. The embedded mock provides Start.
type writingCLIExecutor struct {
	*mocks.MockCLIExecutor
	out []byte
}

func (w *writingCLIExecutor) Run(_ context.Context, _ string, stdout, _ io.Writer, _ ...string) (outBytes, errBytes []byte, err error) {
	if stdout != nil {
		if _, err = stdout.Write(w.out); err != nil {
			return nil, nil, err
		}
	}
	return w.out, nil, nil
}

func init() { //nolint:gochecknoinits // registers provider conformance case before tests run
	registerProviderConformance("pi", providerConformanceCase{
		fixture: providerConformanceFixture{
			output: `{"type":"session","id":"session-pi"}` + "\n" +
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":12,"output":8,"cacheRead":0,"cacheWrite":0,"totalTokens":20,"cost":{"total":0.25}},"stopReason":"stop"}}` + "\n" +
				`{"type":"agent_settled","aborted":false}`,
			sessionID:   "session-pi",
			wantText:    `{"ok":true}`,
			wantDisplay: `{"ok":true}`,
			wantTokens:  20,
			wantCost:    0.25,
			validModel:  "test-model",
		},
		build: func(_ *testing.T, _ string, h *conformanceHarness) conformanceProvider {
			return NewPiProviderWithOptions(WithPiExecutor(h.exec))
		},
	})
}
