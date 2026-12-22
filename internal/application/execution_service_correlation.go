package application

import (
	"context"
	"strconv"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/google/uuid"
)

type attemptCorrelation struct {
	workflowID       string
	attemptID        string
	parentAttemptID  string
	projectReference string
	workflowAttempt  int
}

type stepOccurrenceCorrelation struct {
	id string
}

type attemptCorrelationContextKey struct{}

var newAttemptID = uuid.NewString

func attemptCorrelationFromExecutionContext(execCtx *workflow.ExecutionContext) attemptCorrelation {
	attemptID, workflowAttempt, parentAttemptID, _ := execCtx.GetHistoryAttempt()
	return attemptCorrelation{
		workflowID:       execCtx.WorkflowID,
		attemptID:        attemptID,
		parentAttemptID:  parentAttemptID,
		projectReference: execCtx.ProjectReference,
		workflowAttempt:  workflowAttempt,
	}
}

func withAttemptCorrelation(ctx context.Context, correlation attemptCorrelation) context.Context {
	return context.WithValue(ctx, attemptCorrelationContextKey{}, correlation)
}

// A nested workflow shares its caller's trace and cancellation, but owns a
// separate attempt. Shadow only the caller's tuple until allocation succeeds.
func withoutAttemptCorrelation(ctx context.Context) context.Context {
	if _, ok := attemptCorrelationFromContext(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, attemptCorrelationContextKey{}, nil)
}

func attemptCorrelationFromContext(ctx context.Context) (attemptCorrelation, bool) {
	correlation, ok := ctx.Value(attemptCorrelationContextKey{}).(attemptCorrelation)
	return correlation, ok
}

func attemptCorrelationForExecution(ctx context.Context, execCtx *workflow.ExecutionContext) attemptCorrelation {
	if correlation, ok := attemptCorrelationFromContext(ctx); ok {
		return correlation
	}
	return attemptCorrelationFromExecutionContext(execCtx)
}

func mergeAttemptCorrelationMetadata(metadata map[string]string, correlation attemptCorrelation) map[string]string {
	merged := make(map[string]string, len(metadata)+5)
	for key, value := range metadata {
		merged[key] = value
	}
	merged["workflow_id"] = correlation.workflowID
	merged["attempt_id"] = correlation.attemptID
	merged["parent_attempt_id"] = correlation.parentAttemptID
	merged["workflow_attempt"] = strconv.Itoa(correlation.workflowAttempt)
	if correlation.projectReference != "" {
		merged["project_reference"] = correlation.projectReference
	}
	return merged
}

func newStepOccurrenceCorrelation() stepOccurrenceCorrelation {
	return stepOccurrenceCorrelation{id: uuid.NewString()}
}

func mergeStepOccurrenceMetadata(
	metadata map[string]string,
	correlation stepOccurrenceCorrelation,
	attemptOrdinal int,
) map[string]string {
	merged := make(map[string]string, len(metadata)+2)
	for key, value := range metadata {
		merged[key] = value
	}
	merged["step_occurrence_id"] = correlation.id
	merged["retry_ordinal"] = strconv.Itoa(attemptOrdinal)
	return merged
}

func mergeAttemptCorrelationAuditEvent(event *workflow.AuditEvent, correlation attemptCorrelation) {
	event.WorkflowID = correlation.workflowID
	event.AttemptID = correlation.attemptID
	event.ParentAttemptID = correlation.parentAttemptID
	event.ProjectReference = correlation.projectReference
}

func applyAttemptCorrelationToSpan(span ports.Span, correlation attemptCorrelation) {
	span.SetAttribute("workflow_id", correlation.workflowID)
	span.SetAttribute("attempt_id", correlation.attemptID)
	span.SetAttribute("workflow_attempt", correlation.workflowAttempt)
	if correlation.parentAttemptID != "" {
		span.SetAttribute("parent_attempt_id", correlation.parentAttemptID)
	}
	applyProjectReferenceToSpan(span, correlation.projectReference)
}

func applyWorkflowOutcomeToSpan(span ports.Span, outcome workflow.WorkflowOutcome) {
	span.SetAttribute("workflow.outcome", string(outcome))
	if outcome == workflow.WorkflowOutcomeFailure {
		span.SetErrorStatus()
	}
}

func applyStepOccurrenceToSpan(span ports.Span, correlation stepOccurrenceCorrelation, attemptOrdinal int) {
	span.SetAttribute("step_occurrence_id", correlation.id)
	span.SetAttribute("attempt_ordinal", attemptOrdinal)
}

func applyProjectReferenceToSpan(span ports.Span, reference string) {
	if reference != "" {
		span.SetAttribute("project_reference", reference)
	}
}
