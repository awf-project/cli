package application_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecutionService_AgentSessionIDReachesLaterCommand verifies that a later
// step reads the provider session id of an earlier agent step through
// {{states.<step>.SessionID}}.
func TestExecutionService_AgentSessionIDReachesLaterCommand(t *testing.T) {
	repo := newMockRepository()
	wf := &workflow.Workflow{
		Name:    "session-id",
		Initial: "ask",
		Steps: map[string]*workflow.Step{
			"ask": {
				Name: "ask",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider:     "claude",
					Prompt:       "Summarize this",
					Conversation: &workflow.ConversationConfig{},
				},
				OnSuccess: "capture",
			},
			"capture": {
				Name:      "capture",
				Type:      workflow.StepTypeCommand,
				Command:   "echo {{states.ask.SessionID}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}
	repo.workflows["session-id"] = wf

	executor := mocks.NewMockCommandExecutor()
	executor.SetCommandResult("", &ports.CommandResult{ExitCode: 0})

	registry := mocks.NewMockAgentRegistry()
	claude := mocks.NewMockAgentProvider("claude")
	claude.SetConversationFunc(func(
		_ context.Context,
		state *workflow.ConversationState,
		_ string,
		_ map[string]any,
		_, _ io.Writer,
	) (*workflow.ConversationResult, error) {
		state.SessionID = "ses_abc"
		return &workflow.ConversationResult{
			Provider:    "claude",
			State:       state,
			Output:      "summary",
			StartedAt:   time.Now(),
			CompletedAt: time.Now(),
		}, nil
	})
	require.NoError(t, registry.Register(claude))

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(
		wfSvc,
		executor,
		newMockParallelExecutor(),
		newMockStateStore(),
		&mockLogger{},
		interpolation.NewTemplateResolver(),
		nil,
	)
	execSvc.SetAgentRegistry(registry)

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "session-id-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	calls := executor.GetCalls()
	require.NotEmpty(t, calls)
	assert.Equal(t, "echo ses_abc", calls[len(calls)-1].Program)
}
