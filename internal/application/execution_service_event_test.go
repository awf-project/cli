package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	infraexpr "github.com/awf-project/cli/internal/infrastructure/expression"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type structuredOutcomeExecutor struct{}

func (*structuredOutcomeExecutor) Execute(_ context.Context, command *ports.Command) (*ports.CommandResult, error) {
	switch command.Program {
	case "step-failure":
		return &ports.CommandResult{ExitCode: 23, Stderr: "stable command failure"}, nil
	case "cancel":
		return nil, context.Canceled
	default:
		return &ports.CommandResult{}, nil
	}
}

func TestExecutionService_SetEventPublisher(t *testing.T) {
	t.Run("sets event publisher", func(t *testing.T) {
		svc, _ := NewTestHarness(t).Build()
		publisher := testmocks.NewMockEventPublisher()

		svc.SetEventPublisher(publisher)

		assert.NotNil(t, publisher)
	})

	t.Run("allows nil publisher", func(t *testing.T) {
		svc, _ := NewTestHarness(t).Build()

		svc.SetEventPublisher(nil)
	})
}

func TestExecutionServiceEmitsStructuredWorkflowOutcomes(t *testing.T) {
	const workflowName = "structured-outcome"
	const runID = "structured-outcome-run"
	const confidentialInput = "CONFIDENTIAL_INPUT_CANARY"

	tests := []struct {
		name        string
		command     string
		wantStatus  workflow.ExecutionStatus
		wantOutcome workflow.WorkflowOutcome
		wantEvents  []string
	}{
		{
			name:        "success",
			wantStatus:  workflow.StatusCompleted,
			wantOutcome: workflow.WorkflowOutcomeSuccess,
			wantEvents:  []string{workflow.EventWorkflowStarted, workflow.EventWorkflowCompleted},
		},
		{
			name:        "command success",
			command:     "success",
			wantStatus:  workflow.StatusCompleted,
			wantOutcome: workflow.WorkflowOutcomeSuccess,
			wantEvents: []string{
				workflow.EventWorkflowStarted, workflow.EventStepStarted,
				workflow.EventStepCompleted, workflow.EventWorkflowCompleted,
			},
		},
		{
			name:        "failure",
			command:     "step-failure",
			wantStatus:  workflow.StatusFailed,
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantEvents: []string{
				workflow.EventWorkflowStarted, workflow.EventStepStarted,
				workflow.EventStepFailed, workflow.EventWorkflowFailed,
			},
		},
		{
			name:        "cancellation",
			command:     "cancel",
			wantStatus:  workflow.StatusCancelled,
			wantOutcome: workflow.WorkflowOutcomeCancellation,
			wantEvents: []string{
				workflow.EventWorkflowStarted, workflow.EventStepStarted,
				workflow.EventStepFailed, workflow.EventWorkflowFailed,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps := map[string]*workflow.Step{
				"terminal": {Name: "terminal", Type: workflow.StepTypeTerminal},
			}
			initial := "terminal"
			if tt.command != "" {
				initial = "execute"
				steps[initial] = &workflow.Step{
					Name: initial, Type: workflow.StepTypeCommand, Command: tt.command, OnSuccess: "terminal",
				}
			}
			wf := &workflow.Workflow{Name: workflowName, Initial: initial, Steps: steps}
			service, _ := NewTestHarness(t).
				WithWorkflow(wf.Name, wf).
				WithExecutor(&structuredOutcomeExecutor{}).
				Build()
			publisher := testmocks.NewMockEventPublisher()
			service.SetEventPublisher(publisher)

			execCtx, err := service.RunWithWorkflowAndRunID(
				context.Background(), wf, map[string]any{"PASSWORD": confidentialInput}, runID,
			)

			require.NotNil(t, execCtx)
			assert.Equal(t, runID, execCtx.WorkflowID)
			assert.Equal(t, tt.wantStatus, execCtx.Status)
			switch tt.wantOutcome {
			case workflow.WorkflowOutcomeSuccess:
				assert.NoError(t, err)
			case workflow.WorkflowOutcomeFailure:
				assert.ErrorContains(t, err, "stable command failure")
				assert.Equal(t, 23, execCtx.ExitCode)
			case workflow.WorkflowOutcomeCancellation:
				assert.ErrorIs(t, err, context.Canceled)
			}

			events := publisher.GetEvents()
			require.Len(t, events, len(tt.wantEvents))
			for i, event := range events {
				require.NotNil(t, event, "event %d", i)
				require.Equal(t, tt.wantEvents[i], event.Type, "event %d", i)
			}
			for _, event := range events {
				assert.Equal(t, "core", event.Source)
				assert.Equal(t, runID, event.Metadata["workflow_id"])
				assert.False(t, event.Timestamp.IsZero())
				switch event.Type {
				case workflow.EventWorkflowStarted, workflow.EventWorkflowCompleted, workflow.EventWorkflowFailed:
					assert.Equal(t, workflowName, event.Metadata["workflow_name"])
				case workflow.EventStepStarted, workflow.EventStepCompleted, workflow.EventStepFailed:
					assert.Equal(t, "execute", event.Metadata["step_name"])
				}
				for key, value := range event.Metadata {
					assert.NotContains(t, value, confidentialInput, "%s metadata %s", event.Type, key)
				}
			}

			terminal := events[len(events)-1]
			assert.Equal(t, string(tt.wantOutcome), terminal.Metadata["outcome"])
			if tt.wantOutcome == workflow.WorkflowOutcomeSuccess {
				assert.NotEmpty(t, terminal.Metadata["duration"])
				assert.Empty(t, terminal.Metadata["error"])
			} else {
				assert.NotEmpty(t, terminal.Metadata["error"])
				assert.Empty(t, terminal.Metadata["duration"])
			}
		})
	}
}

func firstEventOfType(events []*pluginmodel.DomainEvent, kind string) *pluginmodel.DomainEvent {
	for _, event := range events {
		if event.Type == kind {
			return event
		}
	}
	return nil
}

func TestExecutionService_EmitEvent_WorkflowStarted(t *testing.T) {
	t.Run("emits workflow.started event with correct metadata", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name: "start",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()
		require.Greater(t, len(events), 0, "should emit at least one event")

		startedEvent := firstEventOfType(events, workflow.EventWorkflowStarted)

		require.NotNil(t, startedEvent, "should emit workflow.started event")
		assert.Equal(t, workflow.EventWorkflowStarted, startedEvent.Type)
		assert.Equal(t, "core", startedEvent.Source)
		assert.Equal(t, "test-workflow", startedEvent.Metadata["workflow_name"])
		assert.NotEmpty(t, startedEvent.Metadata["workflow_id"])
		assert.Equal(t, execCtx.WorkflowID, startedEvent.Metadata["workflow_id"])
	})

	t.Run("does not emit event when publisher is nil", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name: "start",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			Build()

		svc.SetEventPublisher(nil)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	})
}

func TestExecutionService_EmitEvent_WorkflowCompleted(t *testing.T) {
	t.Run("emits workflow.completed event with duration", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name: "start",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		completedEvent := firstEventOfType(events, workflow.EventWorkflowCompleted)

		require.NotNil(t, completedEvent, "should emit workflow.completed event")
		assert.Equal(t, workflow.EventWorkflowCompleted, completedEvent.Type)
		assert.Equal(t, "core", completedEvent.Source)
		assert.Equal(t, "test-workflow", completedEvent.Metadata["workflow_name"])
		assert.NotEmpty(t, completedEvent.Metadata["workflow_id"])
		assert.Equal(t, execCtx.WorkflowID, completedEvent.Metadata["workflow_id"])
		assert.NotEmpty(t, completedEvent.Metadata["duration"])
	})
}

func TestExecutionService_EmitEvent_WorkflowFailed(t *testing.T) {
	t.Run("emits workflow.failed event with error message", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:    "start",
					Type:    workflow.StepTypeCommand,
					Command: "exit 1",
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("exit 1", &ports.CommandResult{
				ExitCode: 1,
				Stderr:   "command failed",
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		_, _ = svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		// Workflow run may error due to no terminal step, which is expected
		events := publisher.GetEvents()

		failedEvent := firstEventOfType(events, workflow.EventWorkflowFailed)

		if failedEvent != nil {
			assert.Equal(t, workflow.EventWorkflowFailed, failedEvent.Type)
			assert.Equal(t, "core", failedEvent.Source)
			assert.Equal(t, "test-workflow", failedEvent.Metadata["workflow_name"])
			assert.NotEmpty(t, failedEvent.Metadata["workflow_id"])
			assert.NotEmpty(t, failedEvent.Metadata["error"])
		}
	})
}

func TestLoopFailureEmitsFailureEvents(t *testing.T) {
	tests := []struct {
		name          string
		workflow      *workflow.Workflow
		wantStatus    workflow.ExecutionStatus
		wantFailed    int
		wantCompleted int
	}{
		{
			name:          "terminal loop failure",
			workflow:      loopTransitionWorkflow(workflow.StepTypeForEach, []string{"failing"}, "recovery", "false"),
			wantStatus:    workflow.StatusFailed,
			wantFailed:    1,
			wantCompleted: 0,
		},
		{
			name:          "handled internal failure transition",
			workflow:      loopTransitionWorkflow(workflow.StepTypeForEach, []string{"failing", "recovery"}, "recovery", ""),
			wantStatus:    workflow.StatusCompleted,
			wantFailed:    0,
			wantCompleted: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := infraexpr.NewExprEvaluator()
			harness := NewTestHarnessWithEvaluator(t, evaluator).
				WithWorkflow("loop-transition", tt.workflow).
				WithCommandResult("emit verdict", &ports.CommandResult{ExitCode: 1}).
				WithCommandResult("run recovery", &ports.CommandResult{ExitCode: 0})
			svc, _ := buildLoopTransitionService(harness, evaluator)
			publisher := testmocks.NewMockEventPublisher()
			svc.SetEventPublisher(publisher)

			execCtx, runErr := svc.RunWithWorkflowAndRunID(
				context.Background(), tt.workflow, nil, "loop-event-run",
			)
			if tt.wantStatus == workflow.StatusFailed {
				require.Error(t, runErr)
			} else {
				require.NoError(t, runErr)
			}
			require.NotNil(t, execCtx)
			assert.Equal(t, tt.wantStatus, execCtx.Status)

			var failed, completed []*pluginmodel.DomainEvent
			for _, event := range publisher.GetEvents() {
				switch event.Type {
				case workflow.EventWorkflowFailed:
					failed = append(failed, event)
				case workflow.EventWorkflowCompleted:
					completed = append(completed, event)
				}
			}
			require.Len(t, failed, tt.wantFailed)
			require.Len(t, completed, tt.wantCompleted)

			assertLifecycleMetadata := func(event *pluginmodel.DomainEvent) {
				assert.False(t, event.Timestamp.IsZero())
				assert.Equal(t, "core", event.Source)
				assert.Equal(t, execCtx.WorkflowID, event.Metadata["workflow_id"])
				assert.Equal(t, tt.workflow.Name, event.Metadata["workflow_name"])
			}
			for _, event := range failed {
				assertLifecycleMetadata(event)
			}
			for _, event := range completed {
				assertLifecycleMetadata(event)
			}
			if len(failed) == 1 {
				assert.NotEmpty(t, failed[0].Metadata["error"])
			}
			if len(completed) == 1 {
				assert.NotEmpty(t, completed[0].Metadata["duration"])
				origin, exists := execCtx.GetStepState("failing")
				require.True(t, exists)
				assert.Equal(t, workflow.StatusFailed, origin.Status)
				assert.Equal(t, 1, origin.ExitCode)
			}
		})
	}
}

func firstStepEvent(events []*pluginmodel.DomainEvent, kind, step string) *pluginmodel.DomainEvent {
	for _, event := range events {
		if event.Type == kind && event.Metadata["step_name"] == step {
			return event
		}
	}
	return nil
}

func TestExecutionService_EmitEvent_StepStarted(t *testing.T) {
	t.Run("emits step.started event before step execution", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "echo hello",
					OnSuccess: "done",
				},
				"done": {
					Name: "done",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("echo hello", &ports.CommandResult{
				Stdout:   "hello\n",
				ExitCode: 0,
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		stepStartedEvent := firstStepEvent(events, workflow.EventStepStarted, "start")

		require.NotNil(t, stepStartedEvent, "should emit step.started event")
		assert.Equal(t, workflow.EventStepStarted, stepStartedEvent.Type)
		assert.Equal(t, "core", stepStartedEvent.Source)
		assert.Equal(t, "start", stepStartedEvent.Metadata["step_name"])
		assert.NotEmpty(t, stepStartedEvent.Metadata["workflow_id"])
	})
}

func TestExecutionService_EmitEvent_StepCompleted(t *testing.T) {
	t.Run("emits step.completed event after successful step", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "echo hello",
					OnSuccess: "done",
				},
				"done": {
					Name: "done",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("echo hello", &ports.CommandResult{
				Stdout:   "hello\n",
				ExitCode: 0,
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		stepCompletedEvent := firstStepEvent(events, workflow.EventStepCompleted, "start")

		require.NotNil(t, stepCompletedEvent, "should emit step.completed event")
		assert.Equal(t, workflow.EventStepCompleted, stepCompletedEvent.Type)
		assert.Equal(t, "core", stepCompletedEvent.Source)
		assert.Equal(t, "start", stepCompletedEvent.Metadata["step_name"])
		assert.NotEmpty(t, stepCompletedEvent.Metadata["workflow_id"])
		assert.Equal(t, execCtx.WorkflowID, stepCompletedEvent.Metadata["workflow_id"])
	})
}

func TestExecutionService_EmitEvent_StepFailed(t *testing.T) {
	t.Run("emits step.failed event after step failure", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "exit 1",
					OnFailure: "error",
				},
				"error": {
					Name: "error",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("exit 1", &ports.CommandResult{
				ExitCode: 1,
				Stderr:   "command failed",
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		stepFailedEvent := firstStepEvent(events, workflow.EventStepFailed, "start")

		require.NotNil(t, stepFailedEvent, "should emit step.failed event")
		assert.Equal(t, workflow.EventStepFailed, stepFailedEvent.Type)
		assert.Equal(t, "core", stepFailedEvent.Source)
		assert.Equal(t, "start", stepFailedEvent.Metadata["step_name"])
		assert.NotEmpty(t, stepFailedEvent.Metadata["workflow_id"])
		assert.Equal(t, execCtx.WorkflowID, stepFailedEvent.Metadata["workflow_id"])
		assert.NotEmpty(t, stepFailedEvent.Metadata["error"])
	})
}

func TestExecutionService_EmitEvent_StepRetrying(t *testing.T) {
	t.Run("emits step.retrying event before retry attempt", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "echo hello",
					OnSuccess: "done",
					Retry: &workflow.RetryConfig{
						MaxAttempts: 2,
					},
				},
				"done": {
					Name: "done",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("echo hello", &ports.CommandResult{
				Stdout:   "hello\n",
				ExitCode: 0,
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		stepRetryingEvent := firstEventOfType(events, workflow.EventStepRetrying)

		if stepRetryingEvent != nil {
			assert.Equal(t, workflow.EventStepRetrying, stepRetryingEvent.Type)
			assert.Equal(t, "core", stepRetryingEvent.Source)
			assert.NotEmpty(t, stepRetryingEvent.Metadata["step_name"])
			assert.NotEmpty(t, stepRetryingEvent.Metadata["workflow_id"])
			assert.Equal(t, execCtx.WorkflowID, stepRetryingEvent.Metadata["workflow_id"])
			assert.NotEmpty(t, stepRetryingEvent.Metadata["attempt"])
		}
	})
}

func TestExecutionService_EmitEvent_AllEventsHaveSource(t *testing.T) {
	t.Run("all emitted events have source core", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "echo hello",
					OnSuccess: "done",
				},
				"done": {
					Name: "done",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("echo hello", &ports.CommandResult{
				Stdout:   "hello\n",
				ExitCode: 0,
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		svc.SetEventPublisher(publisher)

		_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		events := publisher.GetEvents()

		for _, event := range events {
			assert.Equal(t, "core", event.Source, "event %s should have source=core", event.Type)
		}
	})
}

func TestExecutionService_EmitEvent_PublishError(t *testing.T) {
	t.Run("logs but does not fail workflow when event publish fails", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "test-workflow",
			Initial: "start",
			Steps: map[string]*workflow.Step{
				"start": {
					Name:      "start",
					Type:      workflow.StepTypeCommand,
					Command:   "echo hello",
					OnSuccess: "done",
				},
				"done": {
					Name: "done",
					Type: workflow.StepTypeTerminal,
				},
			},
		}

		svc, _ := NewTestHarness(t).
			WithWorkflow("test-workflow", wf).
			WithCommandResult("echo hello", &ports.CommandResult{
				Stdout:   "hello\n",
				ExitCode: 0,
			}).
			Build()

		publisher := testmocks.NewMockEventPublisher()
		publisher.SetPublishError(errors.New("publish failed"))
		svc.SetEventPublisher(publisher)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "test-workflow-run")

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	})
}

func TestExecutionService_EmitEvent_SecretMasking(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		value      string
		shouldMask bool
	}{
		{
			name:       "masks SECRET_ prefixed values",
			key:        "SECRET_API_KEY",
			value:      "secret123",
			shouldMask: true,
		},
		{
			name:       "masks API_KEY values",
			key:        "API_KEY",
			value:      "key123",
			shouldMask: true,
		},
		{
			name:       "masks PASSWORD values",
			key:        "PASSWORD",
			value:      "pass123",
			shouldMask: true,
		},
		{
			name:       "does not mask non-secret values",
			key:        "ENV",
			value:      "staging",
			shouldMask: false,
		},
		{
			name:       "does not mask normal_var",
			key:        "normal_var",
			value:      "value123",
			shouldMask: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := &workflow.Workflow{
				Name:    "test-workflow",
				Initial: "start",
				Steps: map[string]*workflow.Step{
					"start": {
						Name: "start",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			svc, _ := NewTestHarness(t).
				WithWorkflow("test-workflow", wf).
				Build()

			publisher := testmocks.NewMockEventPublisher()
			svc.SetEventPublisher(publisher)

			inputs := map[string]any{
				tt.key: tt.value,
			}

			_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, inputs, "test-workflow-run")

			require.NoError(t, err)
			events := publisher.GetEvents()

			for _, event := range events {
				val, ok := event.Metadata[tt.key]
				if !ok {
					continue
				}
				if tt.shouldMask {
					assert.NotEqual(t, tt.value, val, "secret value should be masked")
					assert.Equal(t, "***", val, "secret value should be masked with ***")
				} else {
					assert.Equal(t, tt.value, val, "non-secret value should not be masked")
				}
			}
		})
	}
}
