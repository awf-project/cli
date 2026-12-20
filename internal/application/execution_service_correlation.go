package application

import (
	"context"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/google/uuid"
)

type attemptCorrelation struct {
	workflowID      string
	attemptID       string
	parentAttemptID string
}

type attemptCorrelationContextKey struct{}

var newAttemptID = uuid.NewString

func attemptCorrelationFromExecutionContext(execCtx *workflow.ExecutionContext) attemptCorrelation {
	attemptID, _, parentAttemptID, _ := execCtx.GetHistoryAttempt()
	return attemptCorrelation{
		workflowID:      execCtx.WorkflowID,
		attemptID:       attemptID,
		parentAttemptID: parentAttemptID,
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
	merged := make(map[string]string, len(metadata)+3)
	for key, value := range metadata {
		merged[key] = value
	}
	merged["workflow_id"] = correlation.workflowID
	merged["attempt_id"] = correlation.attemptID
	merged["parent_attempt_id"] = correlation.parentAttemptID
	return merged
}

func mergeAttemptCorrelationAuditEvent(event *workflow.AuditEvent, correlation attemptCorrelation) {
	event.WorkflowID = correlation.workflowID
	event.AttemptID = correlation.attemptID
	event.ParentAttemptID = correlation.parentAttemptID
}

func applyAttemptCorrelationToSpan(span ports.Span, correlation attemptCorrelation) {
	span.SetAttribute("workflow_id", correlation.workflowID)
	span.SetAttribute("attempt_id", correlation.attemptID)
	if correlation.parentAttemptID != "" {
		span.SetAttribute("parent_attempt_id", correlation.parentAttemptID)
	}
}
