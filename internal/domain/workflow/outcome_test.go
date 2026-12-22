package workflow_test

import (
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowOutcomeFromExecutionStatus(t *testing.T) {
	valid := []struct {
		name    string
		status  workflow.ExecutionStatus
		outcome workflow.WorkflowOutcome
	}{
		{name: "completed", status: workflow.StatusCompleted, outcome: workflow.WorkflowOutcomeSuccess},
		{name: "failed", status: workflow.StatusFailed, outcome: workflow.WorkflowOutcomeFailure},
		{name: "cancelled", status: workflow.StatusCancelled, outcome: workflow.WorkflowOutcomeCancellation},
	}

	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			outcome, err := workflow.WorkflowOutcomeFromExecutionStatus(tt.status)
			require.NoError(t, err)
			assert.Equal(t, tt.outcome, outcome)

			status, err := outcome.ExecutionStatus()
			require.NoError(t, err)
			assert.Equal(t, tt.status, status)
		})
	}

	invalidStatuses := []struct {
		name   string
		status workflow.ExecutionStatus
	}{
		{name: "zero", status: workflow.ExecutionStatus("")},
		{name: "pending", status: workflow.StatusPending},
		{name: "running", status: workflow.StatusRunning},
		{name: "unknown", status: workflow.ExecutionStatus("unknown")},
	}

	for _, tt := range invalidStatuses {
		t.Run("invalid status "+tt.name, func(t *testing.T) {
			outcome, err := workflow.WorkflowOutcomeFromExecutionStatus(tt.status)
			assert.Equal(t, workflow.WorkflowOutcome(""), outcome)
			assert.ErrorIs(t, err, workflow.ErrInvalidExecutionStatus)
		})
	}

	invalidOutcomes := []struct {
		name    string
		outcome workflow.WorkflowOutcome
	}{
		{name: "zero", outcome: workflow.WorkflowOutcome("")},
		{name: "unknown", outcome: workflow.WorkflowOutcome("unknown")},
	}

	for _, tt := range invalidOutcomes {
		t.Run("invalid outcome "+tt.name, func(t *testing.T) {
			status, err := tt.outcome.ExecutionStatus()
			assert.Equal(t, workflow.ExecutionStatus(""), status)
			assert.ErrorIs(t, err, workflow.ErrInvalidWorkflowOutcome)
		})
	}

	assert.EqualError(t, workflow.ErrInvalidExecutionStatus, "invalid execution status for workflow outcome")
	assert.EqualError(t, workflow.ErrInvalidWorkflowOutcome, "invalid workflow outcome")
}

func BenchmarkWorkflowOutcomeClassification(b *testing.B) {
	got, err := workflow.WorkflowOutcomeFromExecutionStatus(workflow.StatusCompleted)
	require.NoError(b, err)
	require.Equal(b, workflow.WorkflowOutcomeSuccess, got)

	b.ResetTimer()
	var outcome workflow.WorkflowOutcome
	for range b.N {
		outcome, _ = workflow.WorkflowOutcomeFromExecutionStatus(workflow.StatusCompleted)
	}
	b.StopTimer()
	require.Equal(b, workflow.WorkflowOutcomeSuccess, outcome)
}
