package application_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createParentChildWorkflows returns parent and child workflows for testing call_workflow.
// Returns (parentWorkflow, childWorkflow) as separate workflow instances.
func createParentChildWorkflows(parentName, childName string) (parentWf, childWf *workflow.Workflow) {
	// Child workflow: simple echo command
	childWf = &workflow.Workflow{
		Name:    childName,
		Initial: "do_work",
		Inputs: []workflow.Input{
			{Name: "input_value", Type: "string", Required: false},
		},
		Steps: map[string]*workflow.Step{
			"do_work": {
				Name:      "do_work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo {{.inputs.input_value}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent workflow: calls child workflow
	parentWf = &workflow.Workflow{
		Name:    parentName,
		Initial: "call_child",
		Inputs: []workflow.Input{
			{Name: "parent_input", Type: "string", Required: false},
		},
		Steps: map[string]*workflow.Step{
			"call_child": {
				Name: "call_child",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: childName,
					Inputs: map[string]string{
						"input_value": "{{.inputs.parent_input}}",
					},
					Outputs: map[string]string{
						"do_work": "child_result",
					},
				},
				OnSuccess: "done",
				OnFailure: "error",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
			"error": {
				Name: "error",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	return parentWf, childWf
}

func TestSubWorkflowErrors_Defined(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		contains string
	}{
		{
			name:     "ErrCircularWorkflowCall",
			err:      application.ErrCircularWorkflowCall,
			contains: "circular",
		},
		{
			name:     "ErrMaxNestingExceeded",
			err:      application.ErrMaxNestingExceeded,
			contains: "nesting",
		},
		{
			name:     "ErrSubWorkflowNotFound",
			err:      application.ErrSubWorkflowNotFound,
			contains: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotNil(t, tt.err)
			assert.Contains(t, tt.err.Error(), tt.contains)
		})
	}
}

func TestExecuteCallWorkflowStep_BasicSuccess(t *testing.T) {
	parentWf, childWf := createParentChildWorkflows("parent", "child")

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		WithWorkflow("child", childWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"parent_input": "hello",
	}, "parent-run")

	require.NoError(t, err, "sub-workflow execution should succeed")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	assert.Equal(t, "done", ctx.CurrentStep)
}

func TestExecuteCallWorkflowStep_NoInputs(t *testing.T) {
	// Child with no inputs
	childWf := &workflow.Workflow{
		Name:    "simple-child",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo done",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent calling child without inputs
	parentWf := &workflow.Workflow{
		Name:    "simple-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "simple-child",
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("simple-child", childWf).
		WithWorkflow("simple-parent", parentWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "simple-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_InputMapping(t *testing.T) {
	// Child expecting specific inputs
	childWf := &workflow.Workflow{
		Name:    "input-child",
		Initial: "process",
		Inputs: []workflow.Input{
			{Name: "file", Type: "string", Required: true},
			{Name: "mode", Type: "string", Default: "default"},
		},
		Steps: map[string]*workflow.Step{
			"process": {
				Name:      "process",
				Type:      workflow.StepTypeCommand,
				Command:   "process {{.inputs.file}} --mode={{.inputs.mode}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent with input mapping
	parentWf := &workflow.Workflow{
		Name:    "input-parent",
		Initial: "call",
		Inputs: []workflow.Input{
			{Name: "target_file", Type: "string"},
			{Name: "operation_mode", Type: "string"},
		},
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "input-child",
					Inputs: map[string]string{
						"file": "{{.inputs.target_file}}",
						"mode": "{{.inputs.operation_mode}}",
					},
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("input-child", childWf).
		WithWorkflow("input-parent", parentWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"target_file":    "test.txt",
		"operation_mode": "strict",
	}, "input-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_InputMappingFromStepOutput(t *testing.T) {
	// Child workflow
	childWf := &workflow.Workflow{
		Name:    "step-output-child",
		Initial: "work",
		Inputs: []workflow.Input{
			{Name: "data", Type: "string"},
		},
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "process {{.inputs.data}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent with step that produces output, then calls child
	parentWf := &workflow.Workflow{
		Name:    "step-output-parent",
		Initial: "prepare",
		Steps: map[string]*workflow.Step{
			"prepare": {
				Name:      "prepare",
				Type:      workflow.StepTypeCommand,
				Command:   "echo prepared_data",
				OnSuccess: "call",
			},
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "step-output-child",
					Inputs: map[string]string{
						"data": "{{.states.prepare.Output}}",
					},
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("step-output-child", childWf).
		WithWorkflow("step-output-parent", parentWf).
		WithCommandResult("echo prepared_data", &ports.CommandResult{
			Stdout:   "prepared_data\n",
			ExitCode: 0,
		}).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "step-output-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_OutputMapping(t *testing.T) {
	parentWf, childWf := createParentChildWorkflows("output-parent", "output-child")

	// Modify parent to capture outputs
	parentWf.Steps["call_child"].CallWorkflow.Outputs = map[string]string{
		"do_work": "result",
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("output-parent", parentWf).
		WithWorkflow("output-child", childWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"parent_input": "test_value",
	}, "output-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)

	// Verify call_child step state was recorded
	stepState, ok := ctx.GetStepState("call_child")
	require.True(t, ok, "call_child step state should be recorded")
	assert.Equal(t, workflow.StatusCompleted, stepState.Status)
}

func TestExecuteCallWorkflowStep_MultipleOutputs(t *testing.T) {
	// Child with multiple steps producing output
	childWf := &workflow.Workflow{
		Name:    "multi-output-child",
		Initial: "step1",
		Steps: map[string]*workflow.Step{
			"step1": {
				Name:      "step1",
				Type:      workflow.StepTypeCommand,
				Command:   "echo output1",
				OnSuccess: "step2",
			},
			"step2": {
				Name:      "step2",
				Type:      workflow.StepTypeCommand,
				Command:   "echo output2",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent capturing multiple outputs
	parentWf := &workflow.Workflow{
		Name:    "multi-output-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "multi-output-child",
					Outputs: map[string]string{
						"step1": "first_result",
						"step2": "second_result",
					},
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("multi-output-child", childWf).
		WithWorkflow("multi-output-parent", parentWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "multi-output-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_CircularDetection_Direct(t *testing.T) {
	// Workflow A calls itself
	wf := &workflow.Workflow{
		Name:    "self-caller",
		Initial: "call_self",
		Steps: map[string]*workflow.Step{
			"call_self": {
				Name: "call_self",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "self-caller", // circular!
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("self-caller", wf).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "self-caller-run")

	require.Error(t, err)
	assert.ErrorIs(t, err, application.ErrCircularWorkflowCall)
}

func TestExecuteCallWorkflowStep_CircularDetection_Indirect(t *testing.T) {
	// A -> B -> A (indirect circular)
	wfA := &workflow.Workflow{
		Name:    "workflow-a",
		Initial: "call_b",
		Steps: map[string]*workflow.Step{
			"call_b": {
				Name: "call_b",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "workflow-b",
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	wfB := &workflow.Workflow{
		Name:    "workflow-b",
		Initial: "call_a",
		Steps: map[string]*workflow.Step{
			"call_a": {
				Name: "call_a",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "workflow-a", // back to A - circular!
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("workflow-a", wfA).
		WithWorkflow("workflow-b", wfB).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wfA, nil, "workflow-a-run")

	require.Error(t, err)
	assert.ErrorIs(t, err, application.ErrCircularWorkflowCall)
}

func TestExecuteCallWorkflowStep_CircularDetection_ThreeLevel(t *testing.T) {
	// A -> B -> C -> A (three-level circular)
	wfA := &workflow.Workflow{
		Name:    "wf-a",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "wf-b",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	wfB := &workflow.Workflow{
		Name:    "wf-b",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "wf-c",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	wfC := &workflow.Workflow{
		Name:    "wf-c",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "wf-a", // back to A - circular!
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("wf-a", wfA).
		WithWorkflow("wf-b", wfB).
		WithWorkflow("wf-c", wfC).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wfA, nil, "wf-a-run")

	require.Error(t, err)
	assert.ErrorIs(t, err, application.ErrCircularWorkflowCall)
}

func TestExecuteCallWorkflowStep_NestedThreeLevels_Success(t *testing.T) {
	// Create a valid 3-level nesting: A -> B -> C (no circular)
	levelA := &workflow.Workflow{
		Name:    "level-a",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "level-b",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	levelB := &workflow.Workflow{
		Name:    "level-b",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "level-c",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	levelC := &workflow.Workflow{
		Name:    "level-c",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo level-c",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("level-a", levelA).
		WithWorkflow("level-b", levelB).
		WithWorkflow("level-c", levelC).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), levelA, nil, "level-a-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_MaxNestingExceeded(t *testing.T) {
	// Create 12 levels of nesting (exceeds MaxCallStackDepth of 10)
	// We need 12 workflows because:
	// - The depth check happens when a workflow tries to CALL another
	// - At depth=10, the 11th call_workflow should fail
	// - So we need: deep-a(calls b) -> deep-b(calls c) through deep-k(calls l) -> deep-l(terminal)
	// That's 11 call_workflow steps, with the 11th triggering the depth check at depth=10
	harness := NewTestHarness(t)

	var deepAWf *workflow.Workflow
	for i := 1; i <= 12; i++ {
		name := "deep-" + string(rune('a'+i-1))
		var nextWorkflow string
		if i < 12 {
			nextWorkflow = "deep-" + string(rune('a'+i))
		}

		if nextWorkflow != "" {
			wf := &workflow.Workflow{
				Name:    name,
				Initial: "call",
				Steps: map[string]*workflow.Step{
					"call": {
						Name: "call",
						Type: workflow.StepTypeCallWorkflow,
						CallWorkflow: &workflow.CallWorkflowConfig{
							Workflow: nextWorkflow,
						},
						OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			}
			harness = harness.WithWorkflow(name, wf)
			if i == 1 {
				deepAWf = wf
			}
		} else {
			// Last one is a terminal
			wf := &workflow.Workflow{
				Name:    name,
				Initial: "work",
				Steps: map[string]*workflow.Step{
					"work": {
						Name:      "work",
						Type:      workflow.StepTypeCommand,
						Command:   "echo done",
						OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			}
			harness = harness.WithWorkflow(name, wf)
		}
	}

	execSvc, _ := harness.Build()
	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), deepAWf, nil, "deep-a-run")

	require.Error(t, err)
	assert.ErrorIs(t, err, application.ErrMaxNestingExceeded)
}

func TestExecuteCallWorkflowStep_ChildFailure_PropagatesError(t *testing.T) {
	// Child that fails
	childWf := &workflow.Workflow{
		Name:    "failing-child",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1", // will fail
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent without OnFailure
	parentWf := &workflow.Workflow{
		Name:    "error-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "failing-child",
				},
				OnSuccess: "done",
				// No OnFailure - error propagates
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Create executor that fails on "exit 1"
	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1, Stderr: "command failed"}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("failing-child", childWf).
		WithWorkflow("error-parent", parentWf).
		WithExecutor(executor).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "error-parent-run")

	require.Error(t, err)
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
}

func TestExecuteCallWorkflowStep_ChildFailure_OnFailureTransition(t *testing.T) {
	// Child that fails
	childWf := &workflow.Workflow{
		Name:    "failing-child",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent with OnFailure transition
	parentWf := &workflow.Workflow{
		Name:    "handled-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "failing-child",
				},
				OnSuccess: "done",
				OnFailure: "error_handler",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
			"error_handler": {
				Name:      "error_handler",
				Type:      workflow.StepTypeCommand,
				Command:   "echo handling error",
				OnSuccess: "done",
			},
		},
	}

	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("failing-child", childWf).
		WithWorkflow("handled-parent", parentWf).
		WithExecutor(executor).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "handled-parent-run")

	require.NoError(t, err, "workflow should complete via error handler")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_ContinueOnError(t *testing.T) {
	// Child that fails
	childWf := &workflow.Workflow{
		Name:    "failing-child",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent with ContinueOnError
	parentWf := &workflow.Workflow{
		Name:    "continue-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "failing-child",
				},
				OnSuccess:       "done",
				ContinueOnError: true, // Continue even if child fails
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("failing-child", childWf).
		WithWorkflow("continue-parent", parentWf).
		WithExecutor(executor).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "continue-parent-run")

	require.NoError(t, err, "workflow should continue despite child failure")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	assert.Equal(t, "done", ctx.CurrentStep)
}

func TestExecuteCallWorkflowStep_SubWorkflowNotFound(t *testing.T) {
	// Parent calls non-existent child
	parentWf := &workflow.Workflow{
		Name:    "missing-child-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "nonexistent-workflow",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("missing-child-parent", parentWf).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "missing-child-parent-run")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "workflow file not found")
}

func TestExecuteCallWorkflowStep_Timeout(t *testing.T) {
	// Slow child workflow
	childWf := &workflow.Workflow{
		Name:    "slow-child",
		Initial: "slow",
		Steps: map[string]*workflow.Step{
			"slow": {
				Name:      "slow",
				Type:      workflow.StepTypeCommand,
				Command:   "sleep 10",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent with short timeout
	parentWf := &workflow.Workflow{
		Name:    "timeout-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "slow-child",
					Timeout:  1, // 1 second timeout
				},
				OnSuccess: "done",
				OnFailure: "timeout_handled",
			},
			"done":            {Name: "done", Type: workflow.StepTypeTerminal},
			"timeout_handled": {Name: "timeout_handled", Type: workflow.StepTypeTerminal},
		},
	}

	// Create a mock executor that simulates slow execution
	slowExecutor := &slowMockExecutor{delay: 5 * time.Second}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("slow-child", childWf).
		WithWorkflow("timeout-parent", parentWf).
		WithExecutor(slowExecutor).
		Build()

	result, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "timeout-parent-run")

	// The child deadline is a local failure: the parent's configured failure
	// transition must run rather than treating it as cancellation of the parent.
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Equal(t, "timeout_handled", result.CurrentStep)
	require.ErrorIs(t, slowExecutor.lastError, context.DeadlineExceeded)
	callState, exists := result.GetStepState("call")
	require.True(t, exists)
	assert.Equal(t, workflow.StatusFailed, callState.Status)
	assert.Contains(t, callState.Error, context.DeadlineExceeded.Error())
}

// slowMockExecutor simulates slow command execution
type slowMockExecutor struct {
	delay     time.Duration
	lastError error
}

func (m *slowMockExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	select {
	case <-time.After(m.delay):
		return &ports.CommandResult{ExitCode: 0, Stdout: "done"}, nil
	case <-ctx.Done():
		m.lastError = ctx.Err()
		return nil, m.lastError
	}
}

type deadlineObservingCommandExecutor struct {
	hasDeadline bool
	deadline    time.Time
}

func (e *deadlineObservingCommandExecutor) Execute(ctx context.Context, _ *ports.Command) (*ports.CommandResult, error) {
	e.deadline, e.hasDeadline = ctx.Deadline()
	return &ports.CommandResult{ExitCode: 0, Stdout: "done"}, nil
}

func TestExecuteCallWorkflowStep_CompletesWithoutConfiguredTimeout(t *testing.T) {
	parentWf, childWf := createParentChildWorkflows("unlimited-parent", "unlimited-child")
	observer := &deadlineObservingCommandExecutor{}
	execSvc, _ := NewTestHarness(t).
		WithWorkflow(parentWf.Name, parentWf).
		WithWorkflow(childWf.Name, childWf).
		WithExecutor(observer).
		Build()

	result, err := execSvc.RunWithWorkflowAndRunID(
		context.Background(), parentWf, map[string]any{"parent_input": "value"}, "unlimited-parent-run",
	)

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.False(t, observer.hasDeadline)
}

func TestExecuteCallWorkflowStep_ExplicitZeroDisablesInheritedTimeout(t *testing.T) {
	parentWf, childWf := createParentChildWorkflows("explicit-zero-parent", "explicit-zero-child")
	parentWf.Steps["call_child"].TimeoutSet = true
	parentWf.Steps["call_child"].Timeout = 0
	parentWf.Steps["call_child"].TemplateRef = &workflow.WorkflowTemplateRef{TemplateName: "limited-call"}
	templateRepo := testmocks.NewMockTemplateRepository()
	templateRepo.AddTemplate("limited-call", &workflow.Template{
		Name: "limited-call",
		States: map[string]*workflow.Step{
			"call_child": {
				Name: "call_child", Type: workflow.StepTypeCallWorkflow, Timeout: 30, TimeoutSet: true,
			},
		},
	})
	observer := &deadlineObservingCommandExecutor{}
	execSvc, _ := NewTestHarness(t).
		WithWorkflow(parentWf.Name, parentWf).
		WithWorkflow(childWf.Name, childWf).
		WithExecutor(observer).
		Build()
	execSvc.SetTemplateService(application.NewTemplateService(templateRepo, testmocks.NewMockLogger()))

	result, err := execSvc.RunWithWorkflowAndRunID(
		context.Background(), parentWf, map[string]any{"parent_input": "value"}, "explicit-zero-parent-run",
	)

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.False(t, observer.hasDeadline)

	// Explicit zero removes the template timeout but must retain, rather than
	// detach from, a deadline already imposed by the calling workflow.
	observer.hasDeadline = false
	observer.deadline = time.Time{}
	parentCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	parentDeadline, _ := parentCtx.Deadline()

	result, err = execSvc.RunWithWorkflowAndRunID(
		parentCtx, parentWf, map[string]any{"parent_input": "value"}, "explicit-zero-parent-deadline-run",
	)

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	require.True(t, observer.hasDeadline)
	assert.WithinDuration(t, parentDeadline, observer.deadline, 50*time.Millisecond)
}

func TestExecuteCallWorkflowStep_MissingCallWorkflowConfig(t *testing.T) {
	// Step with call_workflow type but nil CallWorkflow config
	wf := &workflow.Workflow{
		Name:    "bad-config",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name:         "call",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: nil, // missing config
				OnSuccess:    "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("bad-config", wf).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "bad-config-run")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "call_workflow configuration is required")
}

func TestExecuteCallWorkflowStep_MixedWithCommandSteps(t *testing.T) {
	// Child workflow
	helperWf := &workflow.Workflow{
		Name:    "helper",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo helper",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent with command -> call_workflow -> command
	mixedWf := &workflow.Workflow{
		Name:    "mixed",
		Initial: "prepare",
		Steps: map[string]*workflow.Step{
			"prepare": {
				Name:      "prepare",
				Type:      workflow.StepTypeCommand,
				Command:   "echo prepare",
				OnSuccess: "call",
			},
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "helper",
				},
				OnSuccess: "finalize",
			},
			"finalize": {
				Name:      "finalize",
				Type:      workflow.StepTypeCommand,
				Command:   "echo finalize",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("helper", helperWf).
		WithWorkflow("mixed", mixedWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), mixedWf, nil, "mixed-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	assert.Equal(t, "done", ctx.CurrentStep)

	// Verify all steps were executed
	_, hasPrep := ctx.GetStepState("prepare")
	_, hasCall := ctx.GetStepState("call")
	_, hasFinal := ctx.GetStepState("finalize")

	assert.True(t, hasPrep, "prepare step should be recorded")
	assert.True(t, hasCall, "call step should be recorded")
	assert.True(t, hasFinal, "finalize step should be recorded")
}

func TestExecuteCallWorkflowStep_ErrorMessages_IncludeContext(t *testing.T) {
	tests := []struct {
		name          string
		setupHarness  func(*testing.T) (*application.ExecutionService, *workflow.Workflow)
		runID         string
		expectedParts []string
	}{
		{
			name: "missing workflow includes step and workflow name",
			setupHarness: func(t *testing.T) (*application.ExecutionService, *workflow.Workflow) {
				wf := &workflow.Workflow{
					Name:    "parent",
					Initial: "call",
					Steps: map[string]*workflow.Step{
						"call": {
							Name: "call",
							Type: workflow.StepTypeCallWorkflow,
							CallWorkflow: &workflow.CallWorkflowConfig{
								Workflow: "missing-workflow",
							},
							OnSuccess: "done",
						},
						"done": {Name: "done", Type: workflow.StepTypeTerminal},
					},
				}
				execSvc, _ := NewTestHarness(t).WithWorkflow("parent", wf).Build()
				return execSvc, wf
			},
			runID:         "parent-run",
			expectedParts: []string{"call", "missing-workflow"},
		},
		{
			name: "circular error includes call stack",
			setupHarness: func(t *testing.T) (*application.ExecutionService, *workflow.Workflow) {
				loopA := &workflow.Workflow{
					Name:    "loop-a",
					Initial: "call",
					Steps: map[string]*workflow.Step{
						"call": {
							Name: "call",
							Type: workflow.StepTypeCallWorkflow,
							CallWorkflow: &workflow.CallWorkflowConfig{
								Workflow: "loop-b",
							},
							OnSuccess: "done",
						},
						"done": {Name: "done", Type: workflow.StepTypeTerminal},
					},
				}
				loopB := &workflow.Workflow{
					Name:    "loop-b",
					Initial: "call",
					Steps: map[string]*workflow.Step{
						"call": {
							Name: "call",
							Type: workflow.StepTypeCallWorkflow,
							CallWorkflow: &workflow.CallWorkflowConfig{
								Workflow: "loop-a",
							},
							OnSuccess: "done",
						},
						"done": {Name: "done", Type: workflow.StepTypeTerminal},
					},
				}
				execSvc, _ := NewTestHarness(t).
					WithWorkflow("loop-a", loopA).
					WithWorkflow("loop-b", loopB).
					Build()
				return execSvc, loopA
			},
			runID:         "loop-a-run",
			expectedParts: []string{"circular", "loop-a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			execSvc, startWf := tt.setupHarness(t)
			_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), startWf, nil, tt.runID)

			require.Error(t, err)
			errMsg := err.Error()
			for _, part := range tt.expectedParts {
				assert.Contains(t, errMsg, part,
					"error message should contain: %s", part)
			}
		})
	}
}

func TestExecuteCallWorkflowStep_RecordsStepState(t *testing.T) {
	parentWf, childWf := createParentChildWorkflows("state-parent", "state-child")

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("state-parent", parentWf).
		WithWorkflow("state-child", childWf).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"parent_input": "test_value",
	}, "state-parent-run")

	require.NoError(t, err)

	// Verify call_child step state was recorded
	stepState, ok := ctx.GetStepState("call_child")
	require.True(t, ok, "call_child step state should be recorded")
	assert.Equal(t, workflow.StatusCompleted, stepState.Status)
	assert.NotZero(t, stepState.StartedAt)
	assert.NotZero(t, stepState.CompletedAt)
	assert.True(t, stepState.CompletedAt.After(stepState.StartedAt) ||
		stepState.CompletedAt.Equal(stepState.StartedAt))
}

func TestExecuteCallWorkflowStep_FailedChildRecordsError(t *testing.T) {
	childWf := &workflow.Workflow{
		Name:    "error-child",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	parentWf := &workflow.Workflow{
		Name:    "error-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "error-child",
				},
				OnSuccess: "done",
				OnFailure: "error",
			},
			"done":  {Name: "done", Type: workflow.StepTypeTerminal},
			"error": {Name: "error", Type: workflow.StepTypeTerminal},
		},
	}

	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1, Stderr: "command failed"}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("error-child", childWf).
		WithWorkflow("error-parent", parentWf).
		WithExecutor(executor).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "error-parent-run")

	require.NoError(t, err) // Workflow completes via error path

	// Verify call step state shows failure
	stepState, ok := ctx.GetStepState("call")
	require.True(t, ok)
	assert.Equal(t, workflow.StatusFailed, stepState.Status)
	assert.NotEmpty(t, stepState.Error)
}

func TestExecuteCallWorkflowStep_ContextCancellation(t *testing.T) {
	// Child with slow step
	childWf := &workflow.Workflow{
		Name:    "slow-child",
		Initial: "slow",
		Steps: map[string]*workflow.Step{
			"slow": {
				Name:      "slow",
				Type:      workflow.StepTypeCommand,
				Command:   "sleep 30",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	parentWf := &workflow.Workflow{
		Name:    "cancel-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "slow-child",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	slowExecutor := &slowMockExecutor{delay: 30 * time.Second}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("slow-child", childWf).
		WithWorkflow("cancel-parent", parentWf).
		WithExecutor(slowExecutor).
		Build()

	ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel is called in goroutine below, not deferred

	// Cancel after a short delay
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	result, err := execSvc.RunWithWorkflowAndRunID(ctx, parentWf, nil, "cancel-parent-run")

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled),
		"expected context.Canceled, got: %v", err)
	// When context is cancelled, status should be cancelled (not failed)
	assert.Equal(t, workflow.StatusCancelled, result.Status)
}

func TestExecuteCallWorkflowStep_CircularDetection_DiamondPattern(t *testing.T) {
	// Diamond pattern: A calls B and C, both B and C call D, D calls A
	// This tests that circular detection works across multiple paths
	//
	//       A
	//      / \
	//     B   C
	//      \ /
	//       D -> A (circular!)

	diamondA := &workflow.Workflow{
		Name:    "diamond-a",
		Initial: "call_b",
		Steps: map[string]*workflow.Step{
			"call_b": {
				Name: "call_b",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "diamond-b",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	diamondB := &workflow.Workflow{
		Name:    "diamond-b",
		Initial: "call_d",
		Steps: map[string]*workflow.Step{
			"call_d": {
				Name: "call_d",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "diamond-d",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	diamondD := &workflow.Workflow{
		Name:    "diamond-d",
		Initial: "call_a",
		Steps: map[string]*workflow.Step{
			"call_a": {
				Name: "call_a",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "diamond-a", // Back to A - circular!
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("diamond-a", diamondA).
		WithWorkflow("diamond-b", diamondB).
		WithWorkflow("diamond-d", diamondD).
		Build()

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), diamondA, nil, "diamond-a-run")

	require.Error(t, err)
	assert.ErrorIs(t, err, application.ErrCircularWorkflowCall)
}

func TestExecuteCallWorkflowStep_SameWorkflowCalledFromDifferentParents_NotCircular(t *testing.T) {
	// Non-circular: A calls B, A also calls C, both B and C call D
	// D is called twice from different parents - this is NOT circular
	//
	//       A
	//      / \
	//     B   C
	//      \ /
	//       D (terminal)

	sharedD := &workflow.Workflow{
		Name:    "shared-d",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo shared-d",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	sharedB := &workflow.Workflow{
		Name:    "shared-b",
		Initial: "call_d",
		Steps: map[string]*workflow.Step{
			"call_d": {
				Name: "call_d",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "shared-d",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	sharedA := &workflow.Workflow{
		Name:    "shared-a",
		Initial: "call_b",
		Steps: map[string]*workflow.Step{
			"call_b": {
				Name: "call_b",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "shared-b",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("shared-d", sharedD).
		WithWorkflow("shared-b", sharedB).
		WithWorkflow("shared-a", sharedA).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), sharedA, nil, "shared-a-run")

	require.NoError(t, err, "calling same workflow from different parents should not be circular")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_TimeoutZero_InheritsParentContext(t *testing.T) {
	// Child with slow operation
	childWf := &workflow.Workflow{
		Name:    "inherit-child",
		Initial: "slow",
		Steps: map[string]*workflow.Step{
			"slow": {
				Name:      "slow",
				Type:      workflow.StepTypeCommand,
				Command:   "sleep 10",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent with Timeout: 0 (should inherit from parent context)
	parentWf := &workflow.Workflow{
		Name:    "inherit-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "inherit-child",
					Timeout:  0, // Zero means inherit from parent context
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	slowExecutor := &slowMockExecutor{delay: 10 * time.Second}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("inherit-child", childWf).
		WithWorkflow("inherit-parent", parentWf).
		WithExecutor(slowExecutor).
		Build()

	// Parent context with short timeout - should apply to child
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := execSvc.RunWithWorkflowAndRunID(ctx, parentWf, nil, "inherit-parent-run")

	// Should timeout from parent context since child Timeout is 0
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled),
		"expected timeout error from parent context, got: %v", err)
}

func TestExecuteCallWorkflowStep_NestedTimeouts_MostRestrictiveWins(t *testing.T) {
	innerChild := &workflow.Workflow{
		Name:    "inner-child",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {Name: "work", Type: workflow.StepTypeCommand, Command: "observe deadline", OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	middleChild := &workflow.Workflow{
		Name:    "middle-child",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call", Type: workflow.StepTypeCallWorkflow, Timeout: 10, TimeoutSet: true,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: innerChild.Name, Timeout: 20}, OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	outerParent := &workflow.Workflow{
		Name:    "outer-parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call", Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: middleChild.Name, Timeout: 30}, OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	observer := &deadlineObservingCommandExecutor{}
	execSvc, _ := NewTestHarness(t).
		WithWorkflow(innerChild.Name, innerChild).
		WithWorkflow(middleChild.Name, middleChild).
		WithWorkflow(outerParent.Name, outerParent).
		WithExecutor(observer).
		Build()
	startedAt := time.Now()
	result, err := execSvc.RunWithWorkflowAndRunID(context.Background(), outerParent, nil, "outer-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	require.True(t, observer.hasDeadline)
	assert.WithinDuration(t, startedAt.Add(10*time.Second), observer.deadline, 250*time.Millisecond)
}

func TestExecuteCallWorkflowStep_MaxNestingExactlyAtLimit(t *testing.T) {
	// Create exactly MaxCallStackDepth levels (10)
	// This should succeed, not fail
	harness := NewTestHarness(t)

	var exact1Wf *workflow.Workflow
	for i := 1; i <= workflow.MaxCallStackDepth; i++ {
		name := fmt.Sprintf("exact-%d", i)
		var nextWorkflow string
		if i < workflow.MaxCallStackDepth {
			nextWorkflow = fmt.Sprintf("exact-%d", i+1)
		}

		if nextWorkflow != "" {
			wf := &workflow.Workflow{
				Name:    name,
				Initial: "call",
				Steps: map[string]*workflow.Step{
					"call": {
						Name: "call",
						Type: workflow.StepTypeCallWorkflow,
						CallWorkflow: &workflow.CallWorkflowConfig{
							Workflow: nextWorkflow,
						},
						OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			}
			harness = harness.WithWorkflow(name, wf)
			if i == 1 {
				exact1Wf = wf
			}
		} else {
			// Last one is a terminal with command
			wf := &workflow.Workflow{
				Name:    name,
				Initial: "work",
				Steps: map[string]*workflow.Step{
					"work": {
						Name:      "work",
						Type:      workflow.StepTypeCommand,
						Command:   "echo done",
						OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			}
			harness = harness.WithWorkflow(name, wf)
		}
	}

	execSvc, _ := harness.Build()
	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), exact1Wf, nil, "exact-1-run")

	require.NoError(t, err, "exactly MaxCallStackDepth levels should succeed")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_CallStackCleanedOnError(t *testing.T) {
	// Child that fails
	cleanupChild := &workflow.Workflow{
		Name:    "cleanup-child",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	// Parent that can recover and call another workflow
	recoveryChild := &workflow.Workflow{
		Name:    "recovery-child",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo recovered",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	cleanupParent := &workflow.Workflow{
		Name:    "cleanup-parent",
		Initial: "call_failing",
		Steps: map[string]*workflow.Step{
			"call_failing": {
				Name: "call_failing",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "cleanup-child",
				},
				OnSuccess: "done",
				OnFailure: "recover",
			},
			"recover": {
				Name: "recover",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "recovery-child",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("cleanup-child", cleanupChild).
		WithWorkflow("recovery-child", recoveryChild).
		WithWorkflow("cleanup-parent", cleanupParent).
		WithExecutor(executor).
		Build()

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), cleanupParent, nil, "cleanup-parent-run")

	// Should succeed via recovery path
	require.NoError(t, err, "workflow should complete via recovery path")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)

	// Verify both steps were recorded
	_, hasFailingCall := ctx.GetStepState("call_failing")
	_, hasRecoveryCall := ctx.GetStepState("recover")
	assert.True(t, hasFailingCall, "call_failing step should be recorded")
	assert.True(t, hasRecoveryCall, "recover step should be recorded")
}

// ===== T008: Workflow Pack Namespace Parsing and Resolution =====

func TestSplitCallWorkflowName_Unnamespaced(t *testing.T) {
	packName, workflowName := application.SplitCallWorkflowName("my-workflow")

	assert.Equal(t, "", packName)
	assert.Equal(t, "my-workflow", workflowName)
}

func TestSplitCallWorkflowName_Namespaced(t *testing.T) {
	packName, workflowName := application.SplitCallWorkflowName("speckit/specify")

	assert.Equal(t, "speckit", packName)
	assert.Equal(t, "specify", workflowName)
}

func TestSplitCallWorkflowName_MultipleSlashes(t *testing.T) {
	packName, workflowName := application.SplitCallWorkflowName("pack/workflow/extra")

	assert.Equal(t, "pack", packName)
	assert.Equal(t, "workflow/extra", workflowName)
}

func TestSplitCallWorkflowName_EmptyString(t *testing.T) {
	packName, workflowName := application.SplitCallWorkflowName("")

	assert.Equal(t, "", packName)
	assert.Equal(t, "", workflowName)
}

func TestSplitCallWorkflowName_TrailingSlash(t *testing.T) {
	packName, workflowName := application.SplitCallWorkflowName("pack/")

	assert.Equal(t, "pack", packName)
	assert.Equal(t, "", workflowName)
}

func TestSetPackWorkflowLoader(t *testing.T) {
	execSvc, _ := NewTestHarness(t).Build()

	called := false
	loader := func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		called = true
		return &workflow.Workflow{Name: workflowName}, "/pack/root", nil
	}

	execSvc.SetPackWorkflowLoader(loader)

	testCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _, err := loader(testCtx, "test", "workflow")
	assert.NoError(t, err)
	assert.True(t, called)
}

func TestExecuteCallWorkflowStep_NamespacedWorkflow_WithLoader(t *testing.T) {
	// Child workflow in "utils" pack
	childWf := &workflow.Workflow{
		Name:    "helper",
		Initial: "work",
		Inputs: []workflow.Input{
			{Name: "value", Type: "string"},
		},
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo {{.inputs.value}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Parent workflow calling namespaced child
	parentWf := &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Inputs: []workflow.Input{
			{Name: "msg", Type: "string"},
		},
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "utils/helper",
					Inputs: map[string]string{
						"value": "{{.inputs.msg}}",
					},
					Outputs: map[string]string{
						"work": "result",
					},
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		WithWorkflow("utils/helper", childWf).
		Build()

	loaderCalled := false
	execSvc.SetPackWorkflowLoader(func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		loaderCalled = true
		assert.Equal(t, "utils", packName)
		assert.Equal(t, "helper", workflowName)
		return childWf, "/pack/utils", nil
	})

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"msg": "test",
	}, "parent-run")

	require.NoError(t, err)
	assert.True(t, loaderCalled, "pack workflow loader should be called")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteCallWorkflowStep_NamespacedWorkflow_NoLoader(t *testing.T) {
	parentWf := &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "utils/helper",
				},
				OnFailure: "error",
			},
			"error": {
				Name: "error",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		Build()

	// Don't set pack workflow loader

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pack workflow loader not configured")
}

func TestExecuteCallWorkflowStep_NamespacedWorkflow_LoaderError(t *testing.T) {
	parentWf := &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "missing-pack/workflow",
				},
				OnFailure: "error",
			},
			"error": {
				Name: "error",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		Build()

	loaderErr := errors.New("pack not found")
	execSvc.SetPackWorkflowLoader(func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		return nil, "", loaderErr
	})

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

	require.Error(t, err)
	require.ErrorIs(t, err, loaderErr)
	assert.Contains(t, err.Error(), "load sub-workflow")
	assert.Contains(t, err.Error(), "pack not found")
}

func TestExecuteCallWorkflowStep_RepositoryErrorPreservesCause(t *testing.T) {
	parentWf := callWorkflowFixture("parent", "local-child", "done")
	repositoryErr := errors.New("repository unavailable")

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		Build()
	mocks.Repository.SetLoadError(repositoryErr)

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

	require.Error(t, err)
	require.ErrorIs(t, err, repositoryErr)
	assert.Contains(t, err.Error(), "load sub-workflow")
	assert.Contains(t, err.Error(), "local-child")
}

func TestExecuteCallWorkflowStep_UnnamespacedWorkflow_WithLoader(t *testing.T) {
	// When loader is set but workflow is unnamespaced, standard resolution applies
	childWf := &workflow.Workflow{
		Name:    "local-child",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo ok",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	parentWf := &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "local-child",
				},
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		WithWorkflow("local-child", childWf).
		Build()

	loaderCalled := false
	execSvc.SetPackWorkflowLoader(func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		loaderCalled = true
		return nil, "", fmt.Errorf("should not be called for unnamespaced workflows")
	})

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

	require.NoError(t, err)
	assert.False(t, loaderCalled, "loader should not be called for unnamespaced workflows")
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

// packOnlyCallWorkflowFixture returns a parent calling target and a child that exists only
// behind the pack loader: the harness repository does not know it.
func packOnlyCallWorkflowFixture(target string) (parentWf, childWf *workflow.Workflow) {
	childWf = &workflow.Workflow{
		Name:    "helper",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {Name: "work", Type: workflow.StepTypeCommand, Command: "echo ok", OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	parentWf = &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name:         "call",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: target},
				OnSuccess:    "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	return parentWf, childWf
}

func callWorkflowFixture(name, target, next string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    name,
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name:         "call",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: target},
				OnSuccess:    next,
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func commandWorkflowFixture(name, command string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    name,
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {Name: "work", Type: workflow.StepTypeCommand, Command: command, OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func commandPrograms(calls []*ports.Command) []string {
	programs := make([]string, 0, len(calls))
	for _, call := range calls {
		programs = append(programs, call.Program)
	}
	return programs
}

func assertSubWorkflowLogs(t *testing.T, messages []testmocks.LogMessage, steps, workflows, sensitiveValues []string) {
	t.Helper()

	subWorkflowLogs := make([]testmocks.LogMessage, 0, len(workflows))
	for _, message := range messages {
		if message.Msg == "executing sub-workflow" {
			subWorkflowLogs = append(subWorkflowLogs, message)
		}
		for _, sensitiveValue := range sensitiveValues {
			assert.NotContains(t, fmt.Sprint(message), sensitiveValue)
		}
	}

	require.Len(t, steps, len(workflows))
	require.Len(t, subWorkflowLogs, len(workflows))
	for index, workflowName := range workflows {
		assert.Equal(t, "INFO", subWorkflowLogs[index].Level)
		assert.Equal(t, []any{"step", steps[index], "workflow", workflowName}, subWorkflowLogs[index].Fields)
	}
}

func TestExecuteCallWorkflowStep_NestedCrossPackCallsUseChildPack(t *testing.T) {
	parentWf := callWorkflowFixture("parent", "utils/helper", "done")
	parentWf.Steps["call"].CallWorkflow.Inputs = map[string]string{
		"child_input":       "{{.inputs.secret}}",
		"environment_value": "{{.env.T002_ENV_VALUE}}",
		"mapped_value":      "t002-mapped-value",
		"resource_contents": "t002-resource-contents",
	}
	helperWf := callWorkflowFixture("helper", "leaf", "done")
	utilsLeaf := commandWorkflowFixture("leaf", "echo utility-leaf")
	sourceLeaf := commandWorkflowFixture("leaf", "echo source-leaf")

	execSvc, mocks := NewTestHarness(t).WithWorkflow("parent", parentWf).Build()
	execSvc.SetAWFPaths(map[string]string{application.AWFPackNameKey: "source"})
	loaderCalls := make([]string, 0, 2)
	execSvc.SetPackWorkflowLoader(func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		loaderCalls = append(loaderCalls, packName+"/"+workflowName)
		switch packName + "/" + workflowName {
		case "utils/helper":
			return helperWf, "/packs/utils", nil
		case "utils/leaf":
			return utilsLeaf, "/packs/utils", nil
		case "source/leaf":
			return sourceLeaf, "/packs/source", nil
		default:
			return nil, "", fmt.Errorf("unexpected pack workflow %s/%s", packName, workflowName)
		}
	})

	t.Setenv("T002_ENV_VALUE", "t002-environment-secret")
	execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, map[string]any{
		"secret": "t002-child-input-secret",
	}, "parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, []string{"utils/helper", "utils/leaf"}, loaderCalls)
	assert.Equal(t, []string{"echo utility-leaf"}, commandPrograms(mocks.Executor.GetCalls()))
	assertSubWorkflowLogs(t, mocks.Logger.GetMessages(), []string{"call", "call"}, []string{"utils/helper", "leaf"}, []string{
		"t002-child-input-secret",
		"t002-environment-secret",
		"t002-mapped-value",
		"t002-resource-contents",
	})
}

func TestExecuteCallWorkflowStep_ParentPackContextIsRestored(t *testing.T) {
	parentWf := callWorkflowFixture("parent", "utils/helper", "call_source")
	parentWf.Steps["call_source"] = &workflow.Step{
		Name:         "call_source",
		Type:         workflow.StepTypeCallWorkflow,
		CallWorkflow: &workflow.CallWorkflowConfig{Workflow: "source-child"},
		OnSuccess:    "done",
	}
	helperWf := commandWorkflowFixture("helper", "echo utility-helper")
	sourceChild := commandWorkflowFixture("source-child", "echo source-child")

	execSvc, mocks := NewTestHarness(t).WithWorkflow("parent", parentWf).Build()
	execSvc.SetAWFPaths(map[string]string{application.AWFPackNameKey: "source"})
	loaderCalls := make([]string, 0, 2)
	execSvc.SetPackWorkflowLoader(func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		loaderCalls = append(loaderCalls, packName+"/"+workflowName)
		switch packName + "/" + workflowName {
		case "utils/helper":
			return helperWf, "/packs/utils", nil
		case "source/source-child":
			return sourceChild, "/packs/source", nil
		default:
			return nil, "", fmt.Errorf("unexpected pack workflow %s/%s", packName, workflowName)
		}
	})

	execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

	require.NoError(t, err)
	assert.Equal(t, "source", execCtx.PackName)
	assert.Equal(t, []string{"utils/helper", "source/source-child"}, loaderCalls)
	assert.Equal(t, []string{"echo utility-helper", "echo source-child"}, commandPrograms(mocks.Executor.GetCalls()))
	assertSubWorkflowLogs(t, mocks.Logger.GetMessages(), []string{"call", "call_source"}, []string{"utils/helper", "source-child"}, nil)
}

func TestExecuteCallWorkflowStep_LocalFallbackUsesLocalContext(t *testing.T) {
	parentWf := callWorkflowFixture("parent", "local-helper", "done")
	localHelper := callWorkflowFixture("local-helper", "leaf", "done")
	localLeaf := commandWorkflowFixture("leaf", "echo local-leaf")

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("parent", parentWf).
		WithWorkflow("local-helper", localHelper).
		WithWorkflow("leaf", localLeaf).
		Build()
	execSvc.SetAWFPaths(map[string]string{application.AWFPackNameKey: "source"})
	loaderCalls := make([]string, 0, 1)
	execSvc.SetPackWorkflowLoader(func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		loaderCalls = append(loaderCalls, packName+"/"+workflowName)
		return nil, "", fmt.Errorf("pack workflow unavailable")
	})

	ctx := application.WithPackDir(t.Context(), "/packs/source")
	execCtx, err := execSvc.RunWithWorkflowAndRunID(ctx, parentWf, nil, "parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, []string{"source/local-helper"}, loaderCalls)
	assert.Equal(t, []string{"echo local-leaf"}, commandPrograms(mocks.Executor.GetCalls()))
	ids, err := mocks.StateStore.List(ctx)
	require.NoError(t, err)
	require.Len(t, ids, 3)
	for _, id := range ids {
		if id == execCtx.WorkflowID {
			continue
		}
		child, loadErr := mocks.StateStore.Load(ctx, id)
		require.NoError(t, loadErr)
		assert.Empty(t, child.PackName)
		assert.Empty(t, child.PackDir)
	}
	assertSubWorkflowLogs(t, mocks.Logger.GetMessages(), []string{"call", "call"}, []string{"local-helper", "leaf"}, nil)
}

func TestExecuteCallWorkflowStep_RunsWorkflowReturnedByPackLoader(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		packName string
	}{
		{name: "namespaced reference", target: "utils/helper"},
		{name: "unnamespaced reference inside a pack", target: "helper", packName: "utils"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parentWf, childWf := packOnlyCallWorkflowFixture(tt.target)
			execSvc, _ := NewTestHarness(t).
				WithWorkflow("parent", parentWf).
				Build()
			if tt.packName != "" {
				execSvc.SetAWFPaths(map[string]string{application.AWFPackNameKey: tt.packName})
			}
			execSvc.SetPackWorkflowLoader(func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
				if packName == "utils" && workflowName == "helper" {
					return childWf, "/pack/utils", nil
				}
				return nil, "", fmt.Errorf("unexpected pack workflow %s/%s", packName, workflowName)
			})

			execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parent-run")

			require.NoError(t, err)
			assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
		})
	}
}

func TestExecuteCallWorkflowStep_ParallelPackContextsAreIsolated(t *testing.T) {
	parentWf := &workflow.Workflow{
		Name:    "parallel-parent",
		Initial: "parallel",
		Steps: map[string]*workflow.Step{
			"parallel": {
				Name:      "parallel",
				Type:      workflow.StepTypeParallel,
				Branches:  []string{"call_alpha", "call_beta"},
				Strategy:  string(workflow.StrategyAllSucceed),
				OnSuccess: "done",
			},
			"call_alpha": {
				Name:         "call_alpha",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: "alpha/helper"},
			},
			"call_beta": {
				Name:         "call_beta",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: "beta/helper"},
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	helperWf := callWorkflowFixture("helper", "leaf", "done")
	alphaLeaf := commandWorkflowFixture("leaf", "echo alpha-leaf")
	betaLeaf := commandWorkflowFixture("leaf", "echo beta-leaf")

	execSvc, mocks := NewTestHarness(t).WithWorkflow("parallel-parent", parentWf).Build()
	var mu sync.Mutex
	loaderCalls := make([]string, 0, 4)
	initialLoads := 0
	bothInitialLoads := make(chan struct{})
	execSvc.SetPackWorkflowLoader(func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		call := packName + "/" + workflowName
		mu.Lock()
		loaderCalls = append(loaderCalls, call)
		if workflowName == "helper" {
			initialLoads++
			if initialLoads == 2 {
				close(bothInitialLoads)
			}
		}
		mu.Unlock()

		if workflowName == "helper" {
			select {
			case <-bothInitialLoads:
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
			return helperWf, filepath.Join("/packs", packName), nil
		}
		switch call {
		case "alpha/leaf":
			return alphaLeaf, "/packs/alpha", nil
		case "beta/leaf":
			return betaLeaf, "/packs/beta", nil
		default:
			return nil, "", fmt.Errorf("unexpected pack workflow %s", call)
		}
	})

	execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, "parallel-parent-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	mu.Lock()
	calls := make([]string, len(loaderCalls))
	copy(calls, loaderCalls)
	mu.Unlock()
	assert.ElementsMatch(t, []string{"alpha/helper", "beta/helper", "alpha/leaf", "beta/leaf"}, calls)
	assert.ElementsMatch(t, []string{"echo alpha-leaf", "echo beta-leaf"}, commandPrograms(mocks.Executor.GetCalls()))
}

type subworkflowTranscriptRecorder struct {
	mu         sync.Mutex
	events     []transcript.ExchangeEvent
	closeCount int
}

func (r *subworkflowTranscriptRecorder) Record(_ context.Context, event transcript.ExchangeEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *subworkflowTranscriptRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	ch := make(chan transcript.ExchangeEvent)
	return ch, func() { close(ch) }
}

func (r *subworkflowTranscriptRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeCount++
	return nil
}

func (r *subworkflowTranscriptRecorder) CloseCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeCount
}

func (r *subworkflowTranscriptRecorder) Events() []transcript.ExchangeEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := make([]transcript.ExchangeEvent, len(r.events))
	copy(events, r.events)
	return events
}

func assertSubworkflowCallPair(t *testing.T, events []transcript.ExchangeEvent, runID, parentRunID string) (string, *transcript.StepPayload) {
	t.Helper()
	var started, completed []*transcript.ExchangeEvent
	for i := range events {
		event := &events[i]
		assert.Equal(t, runID, event.RunID)
		assert.Equal(t, parentRunID, event.ParentRunID)
		if event.Type == transcript.EventTypeStepCallWorkflowStarted {
			started = append(started, event)
		}
		if event.Type == transcript.EventTypeStepCallWorkflowCompleted {
			completed = append(completed, event)
		}
	}
	require.Len(t, started, 1)
	require.Len(t, completed, 1)
	assert.Equal(t, "call", started[0].Path)
	assert.Equal(t, "call", completed[0].Path)
	childRunID := started[0].ChildRunID
	require.NotEmpty(t, childRunID)
	assert.NotEqual(t, runID, childRunID)
	assert.Equal(t, childRunID, completed[0].ChildRunID)
	payload, ok := completed[0].Payload.(*transcript.StepPayload)
	require.True(t, ok)
	require.NotNil(t, payload)
	return childRunID, payload
}

func assertChildTranscriptLineage(t *testing.T, parentRunID string, parent, child *subworkflowTranscriptRecorder) *transcript.StepPayload {
	t.Helper()
	childRunID, payload := assertSubworkflowCallPair(t, parent.Events(), parentRunID, "")
	childEvents := child.Events()
	var sawStarted, sawCompleted bool
	for i := range childEvents {
		event := &childEvents[i]
		assert.Equal(t, childRunID, event.RunID)
		assert.Equal(t, parentRunID, event.ParentRunID)
		sawStarted = sawStarted || event.Type == transcript.EventTypeStepStarted
		sawCompleted = sawCompleted || event.Type == transcript.EventTypeStepCompleted
	}
	assert.True(t, sawStarted)
	assert.True(t, sawCompleted)
	return payload
}

func assertSubworkflowStepCompletion(t *testing.T, events []transcript.ExchangeEvent, path string, status workflow.ExecutionStatus, wantError string) {
	t.Helper()
	var matches []*transcript.ExchangeEvent
	for i := range events {
		event := &events[i]
		if event.Type == transcript.EventTypeStepCompleted && event.Path == path {
			matches = append(matches, event)
		}
	}
	require.Len(t, matches, 1, "step.completed at %s", path)
	payload, ok := matches[0].Payload.(*transcript.StepPayload)
	require.True(t, ok)
	require.NotNil(t, payload)
	assert.Equal(t, path, payload.Name)
	assert.Equal(t, string(status), payload.Status)
	assert.Equal(t, wantError, payload.Error)
}

func TestExecuteCallWorkflowStep_ClosesChildRecorderAcrossTerminalOutcomes(t *testing.T) {
	const parentRunID = "parent-run"
	for _, tc := range []struct {
		name      string
		child     *workflow.Workflow
		result    *ports.CommandResult
		status    workflow.ExecutionStatus
		callError string
		runError  string
	}{
		{
			name:   "success",
			child:  commandWorkflowFixture("child", "echo child"),
			result: &ports.CommandResult{Stdout: "child output"},
			status: workflow.StatusCompleted,
		},
		{
			name: "failure",
			child: &workflow.Workflow{
				Name:    "failing-child",
				Initial: "fail",
				Steps: map[string]*workflow.Step{
					"fail": {Name: "fail", Type: workflow.StepTypeCommand, Command: "exit 1", OnSuccess: "done"},
					"done": {Name: "done", Type: workflow.StepTypeTerminal},
				},
			},
			result:    &ports.CommandResult{ExitCode: 1, Stderr: "child execution sentinel"},
			status:    workflow.StatusFailed,
			callError: "step fail: child execution sentinel",
			runError:  "step call: sub-workflow failing-child failed: step fail: child execution sentinel",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := callWorkflowFixture("parent", tc.child.Name, "done")
			step := tc.child.Steps[tc.child.Initial]
			execSvc, _ := NewTestHarness(t).
				WithWorkflow(parent.Name, parent).
				WithWorkflow(tc.child.Name, tc.child).
				WithCommandResult(step.Command, tc.result).
				Build()
			parentRecorder := &subworkflowTranscriptRecorder{}
			var childRecorders []*subworkflowTranscriptRecorder
			execSvc.SetRecorder(parentRecorder)
			execSvc.SetRecorderFactory(func(path string) (ports.Recorder, error) {
				recorder := &subworkflowTranscriptRecorder{}
				childRecorders = append(childRecorders, recorder)
				return recorder, nil
			})

			execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parent, nil, parentRunID)
			require.NotNil(t, execCtx)
			assert.Equal(t, tc.status, execCtx.Status)
			if tc.runError == "" {
				require.NoError(t, err)
				assert.Equal(t, "done", execCtx.CurrentStep)
			} else {
				require.EqualError(t, err, tc.runError)
			}
			call, ok := execCtx.GetStepState("call")
			require.True(t, ok)
			assert.Equal(t, tc.status, call.Status)
			assert.Equal(t, tc.callError, call.Error)

			require.Len(t, childRecorders, 1)
			childRecorder := childRecorders[0]
			assert.NotSame(t, parentRecorder, childRecorder)
			assert.Equal(t, 1, childRecorder.CloseCount())
			assert.Zero(t, parentRecorder.CloseCount())
			completed := assertChildTranscriptLineage(t, parentRunID, parentRecorder, childRecorder)
			assert.Equal(t, "call", completed.Name)
			assert.Equal(t, tc.callError, completed.Error)

			if tc.status == workflow.StatusFailed {
				assertSubworkflowStepCompletion(t, parentRecorder.Events(), "call", tc.status, tc.callError)
			}
			assertSubworkflowStepCompletion(t, childRecorder.Events(), step.Name, tc.status, tc.result.Stderr)
		})
	}
}

func assertFatalSubworkflowChain(t *testing.T, execSvc *application.ExecutionService, root *workflow.Workflow, depth int, wantErr error) {
	t.Helper()
	const rootID = "parent-run"
	rootRecorder := &subworkflowTranscriptRecorder{}
	children := make(map[string]*subworkflowTranscriptRecorder)
	execSvc.SetRecorder(rootRecorder)
	execSvc.SetRecorderFactory(func(path string) (ports.Recorder, error) {
		name := filepath.Base(path)
		require.NotContains(t, children, name)
		recorder := &subworkflowTranscriptRecorder{}
		children[name] = recorder
		return recorder, nil
	})

	execCtx, err := execSvc.RunWithWorkflowAndRunID(t.Context(), root, nil, rootID)
	require.ErrorIs(t, err, wantErr)
	require.NotNil(t, execCtx)
	assert.Equal(t, workflow.StatusFailed, execCtx.Status)
	assert.Zero(t, rootRecorder.CloseCount())
	require.Len(t, children, depth, "a rejected call must not create another child recorder")

	parentID, runID := "", rootID
	recorder := rootRecorder
	for range depth {
		events := recorder.Events()
		childID, completed := assertSubworkflowCallPair(t, events, runID, parentID)
		assert.Equal(t, err.Error(), completed.Error)
		assertSubworkflowStepCompletion(t, events, "call", workflow.StatusFailed, err.Error())
		name := childID + ".jsonl"
		recorder = children[name]
		require.NotNil(t, recorder)
		delete(children, name)
		assert.Equal(t, 1, recorder.CloseCount())
		parentID, runID = runID, childID
	}
	events := recorder.Events()
	for i := range events {
		assert.NotEqual(t, transcript.EventTypeStepCallWorkflowStarted, events[i].Type)
		assert.NotEqual(t, transcript.EventTypeStepCallWorkflowCompleted, events[i].Type)
	}
}

func TestExecuteCallWorkflowStep_NestedCallsPreserveLineageGuards(t *testing.T) {
	t.Run("circular call preserves sentinel", func(t *testing.T) {
		wf := callWorkflowFixture("circular", "circular", "done")
		wf.Steps["call"].OnFailure = "done"
		execSvc, _ := NewTestHarness(t).WithWorkflow("circular", wf).Build()

		assertFatalSubworkflowChain(t, execSvc, wf, 1, application.ErrCircularWorkflowCall)
	})

	t.Run("maximum nesting preserves sentinel", func(t *testing.T) {
		harness := NewTestHarness(t)
		var root *workflow.Workflow
		for depth := 0; depth <= workflow.MaxCallStackDepth; depth++ {
			name := fmt.Sprintf("depth-%d", depth)
			next := fmt.Sprintf("depth-%d", depth+1)
			wf := callWorkflowFixture(name, next, "done")
			wf.Steps["call"].OnFailure = "done"
			if depth == 0 {
				root = wf
			}
			harness.WithWorkflow(name, wf)
		}
		harness.WithWorkflow(fmt.Sprintf("depth-%d", workflow.MaxCallStackDepth+1), commandWorkflowFixture("leaf", "echo unreachable"))
		execSvc, _ := harness.Build()

		assertFatalSubworkflowChain(t, execSvc, root, workflow.MaxCallStackDepth, application.ErrMaxNestingExceeded)
	})

	t.Run("child transcript preserves parent lineage", func(t *testing.T) {
		const parentRunID = "lineage-parent-run"
		parentWf := callWorkflowFixture("parent", "child", "done")
		childWf := commandWorkflowFixture("child", "echo child")
		execSvc, _ := NewTestHarness(t).
			WithWorkflow("parent", parentWf).
			WithWorkflow("child", childWf).
			Build()
		parentRecorder := &subworkflowTranscriptRecorder{}
		childRecorder := &subworkflowTranscriptRecorder{}
		execSvc.SetRecorder(parentRecorder)
		execSvc.SetRecorderFactory(func(string) (ports.Recorder, error) { return childRecorder, nil })

		execCtx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), parentWf, nil, parentRunID)

		require.NoError(t, err)
		assert.Equal(t, parentRunID, execCtx.WorkflowID)
		assertChildTranscriptLineage(t, parentRunID, parentRecorder, childRecorder)
	})
}

// TestExecuteCallWorkflowStep_BareChildLoadsFromPinnedInstall covers two
// installations that share a pack name: the parent workflow path carries the
// installation directory, and a bare child call must resolve in that same
// directory instead of the first copy the loader would otherwise pick.
func TestExecuteCallWorkflowStep_BareChildLoadsFromPinnedInstall(t *testing.T) {
	childWf := &workflow.Workflow{
		Name:    "helper",
		Initial: "work",
		Steps: map[string]*workflow.Step{
			"work": {
				Name:      "work",
				Type:      workflow.StepTypeCommand,
				Command:   "echo helper",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	parentWf := &workflow.Workflow{
		Name:    "main",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name:         "call",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: "helper"},
				OnSuccess:    "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("main", parentWf).
		WithWorkflow("helper", childWf).
		Build()

	const pinnedDir = "/data/split"
	var pinnedSeen string
	execSvc.SetPackWorkflowLoader(func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		pinnedSeen = application.PackDirFromContext(ctx)
		assert.Equal(t, "split", packName)
		assert.Equal(t, "helper", workflowName)
		return childWf, pinnedSeen, nil
	})

	ctx := application.WithPackDir(context.Background(), pinnedDir)
	execCtx, err := execSvc.RunWithWorkflowInPackAndRunID(ctx, parentWf, nil, "run", "split")
	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, pinnedDir, pinnedSeen, "bare child load must see the parent installation directory")
}
