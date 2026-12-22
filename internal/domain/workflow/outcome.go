package workflow

import "errors"

type WorkflowOutcome string

const (
	WorkflowOutcomeSuccess      WorkflowOutcome = "success"
	WorkflowOutcomeFailure      WorkflowOutcome = "failure"
	WorkflowOutcomeCancellation WorkflowOutcome = "cancellation"
)

var (
	ErrInvalidExecutionStatus = errors.New("invalid execution status for workflow outcome")
	ErrInvalidWorkflowOutcome = errors.New("invalid workflow outcome")
)

func WorkflowOutcomeFromExecutionStatus(status ExecutionStatus) (WorkflowOutcome, error) {
	switch status {
	case StatusCompleted:
		return WorkflowOutcomeSuccess, nil
	case StatusFailed:
		return WorkflowOutcomeFailure, nil
	case StatusCancelled:
		return WorkflowOutcomeCancellation, nil
	default:
		return "", ErrInvalidExecutionStatus
	}
}

func (outcome WorkflowOutcome) ExecutionStatus() (ExecutionStatus, error) {
	switch outcome {
	case WorkflowOutcomeSuccess:
		return StatusCompleted, nil
	case WorkflowOutcomeFailure:
		return StatusFailed, nil
	case WorkflowOutcomeCancellation:
		return StatusCancelled, nil
	default:
		return "", ErrInvalidWorkflowOutcome
	}
}
