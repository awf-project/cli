//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	claudeFixtureAnswer    = "test"
	claudeFixtureSessionID = "fixture"
	claudeFixtureModel     = "claude-test-model"
)

type claudeModelCase struct {
	name      string
	model     string
	usageJSON string
	exitCode  int
}

func TestRunPersistsClaudeSessionModelWithoutUsage(t *testing.T) {
	runClaudeModelCases(t, false, []claudeModelCase{
		{name: "reported_model_success", model: claudeFixtureModel},
		{name: "reported_model_failure", model: claudeFixtureModel, exitCode: 7},
		{name: "reported_model_failure_null_usage", model: claudeFixtureModel, usageJSON: `,"usage":null`, exitCode: 7},
		{name: "reported_model_failure_malformed_usage", model: claudeFixtureModel, usageJSON: `,"usage":"unavailable"`, exitCode: 7},
		{name: "missing_model_failure", exitCode: 7},
	})
}

func TestConversationPersistsClaudeSessionModelWithoutUsage(t *testing.T) {
	runClaudeModelCases(t, true, []claudeModelCase{
		{name: "reported_model_success", model: claudeFixtureModel},
		{name: "reported_model_partial_failure", model: claudeFixtureModel, exitCode: 7},
		{name: "reported_model_partial_failure_null_usage", model: claudeFixtureModel, usageJSON: `,"usage":null`, exitCode: 7},
		{name: "reported_model_partial_failure_malformed_usage", model: claudeFixtureModel, usageJSON: `,"usage":[]`, exitCode: 7},
		{name: "missing_model_success"},
	})
}

func runClaudeModelCases(t *testing.T, conversation bool, tests []claudeModelCase) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures require /bin/sh")
	}

	prefix := "claude-model-run-"
	if conversation {
		prefix = "claude-model-conversation-"
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRootCommandTestEnvironment(t)
			workflowName := prefix + strings.ReplaceAll(tt.name, "_", "-")
			prompt := workflowName + "-prompt"
			installClaudeModelFixture(t, prompt, tt.model, tt.usageJSON, tt.exitCode)
			env.writeWorkflow(t, workflowName, claudeModelWorkflow(workflowName, prompt, conversation))

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var output string
			var err error
			if conversation {
				output, err = executeClaudeConversation(t, env, ctx, workflowName)
			} else {
				output, err = env.executeArgs(t, ctx, "run", workflowName, "--skip-plugins")
			}

			execution := env.loadExecutionByWorkflowName(t, workflowName)
			state, ok := execution.States["ask"]
			require.True(t, ok, "persisted execution must contain the Claude step")
			assert.Equal(t, tt.model, state.Model)
			assert.Equal(t, claudeFixtureAnswer, state.Output)
			assert.Nil(t, state.CostUSD)
			if conversation {
				require.NotNil(t, state.Conversation)
				assert.Equal(t, claudeFixtureSessionID, state.Conversation.SessionID)
				require.Len(t, state.Conversation.Turns, 2)
				assert.Equal(t, workflow.TurnRoleUser, state.Conversation.Turns[0].Role)
				assert.Equal(t, prompt, state.Conversation.Turns[0].Content)
				assert.Equal(t, workflow.TurnRoleAssistant, state.Conversation.Turns[1].Role)
				assert.Equal(t, claudeFixtureAnswer, state.Conversation.Turns[1].Content)
			}

			if tt.exitCode != 0 {
				assertClaudeExit7(t, err, output, execution, state)
				return
			}

			require.NoError(t, err, output)
			assert.Equal(t, workflow.StatusCompleted, execution.Status)
			assert.Equal(t, workflow.StatusCompleted, state.Status)
			assert.Empty(t, state.Error)
			assert.True(t, state.TokensEstimated)
			assert.Equal(t, state.TokensInput+state.TokensOutput, state.TokensUsed)
			if conversation {
				assert.Equal(t, workflow.StopReasonUserExit, state.Conversation.StoppedBy)
				assert.Positive(t, state.TokensInput)
				assert.Positive(t, state.TokensOutput)
			} else {
				assert.Zero(t, state.TokensInput)
				assert.Equal(t, 1, state.TokensOutput)
			}
		})
	}
}

func installClaudeModelFixture(t *testing.T, prompt, model, usageJSON string, exitCode int) {
	t.Helper()
	fixtureDir := t.TempDir()
	modelField := ""
	if model != "" {
		modelField = fmt.Sprintf(",\"model\":%q", model)
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$#" -eq 3 ] && [ "$1" = auth ] && [ "$2" = status ] && [ "$3" = --json ]; then
  printf '%%s\n' '{"loggedIn":true}'
  exit 0
fi
if [ "$#" -eq 5 ] && [ "$1" = -p ] && [ "$2" = %q ] && [ "$3" = --output-format ] && [ "$4" = stream-json ] && [ "$5" = --verbose ]; then
  printf '%%s\n' '{"type":"system","subtype":"init","session_id":"%s"%s}'
  printf '%%s\n' '{"type":"result","result":"%s","session_id":"%s"%s}'
  exit %d
fi
printf '%%s\n' 'unexpected claude fixture arguments' >&2
exit 64
`, prompt, claudeFixtureSessionID, modelField, claudeFixtureAnswer, claudeFixtureSessionID, usageJSON, exitCode)
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "claude"), []byte(script), 0o700))
	t.Setenv("PATH", fixtureDir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(fixtureDir, "claude-config"))
}

func claudeModelWorkflow(name, prompt string, conversation bool) string {
	conversationConfig := ""
	if conversation {
		conversationConfig = "    mode: conversation\n    conversation: {}\n"
	}
	return fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: ask
  ask:
    type: agent
    provider: claude
    prompt: %s
%s    on_success: done
  done:
    type: terminal
    status: success
`, name, prompt, conversationConfig)
}

func executeClaudeConversation(
	t *testing.T,
	env rootCommandTestEnvironment,
	ctx context.Context,
	workflowName string,
) (string, error) {
	t.Helper()
	cmd := cli.NewRootCommand()
	var output bytes.Buffer
	cmd.SetIn(strings.NewReader("\n"))
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{
		"--storage", env.storageDir,
		"--no-color",
		"run", workflowName,
		"--skip-plugins",
	})
	err := cmd.ExecuteContext(ctx)
	return output.String(), err
}

func assertClaudeExit7(
	t *testing.T,
	err error,
	output string,
	execution *workflow.ExecutionContext,
	state workflow.StepState,
) {
	t.Helper()
	require.Error(t, err, output)
	assert.Equal(t, workflow.StatusFailed, execution.Status)
	assert.Equal(t, workflow.StatusFailed, state.Status)
	assert.Equal(t, "step execution failed", state.Error)
	assert.Zero(t, state.TokensInput)
	assert.Zero(t, state.TokensOutput)
	assert.Zero(t, state.TokensUsed)
	assert.False(t, state.TokensEstimated)

	var commandExit interface{ ExitCode() int }
	require.True(t, errors.As(err, &commandExit))
	assert.Equal(t, cli.ExitExecution, commandExit.ExitCode())
	var processExit *exec.ExitError
	require.True(t, errors.As(err, &processExit))
	assert.Equal(t, 7, processExit.ExitCode())
}
