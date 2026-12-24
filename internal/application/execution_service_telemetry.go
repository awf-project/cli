package application

import (
	"context"
	"errors"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
)

type unhandledCommandExitError struct {
	err error
}

func (e *unhandledCommandExitError) Error() string { return e.err.Error() }

func (e *unhandledCommandExitError) Unwrap() error { return e.err }

func (s *ExecutionService) initializeWorkflowTelemetry(
	ctx context.Context,
	wf *workflow.Workflow,
	executionID string,
) (context.Context, ports.Span) {
	ctx, span := s.startSpan(ctx, "workflow.run")
	span.SetAttribute("workflow.name", wf.Name)
	span.SetAttribute("workflow.version", wf.Version)
	span.SetAttribute("execution_id", executionID)
	return ctx, span
}

func applyWorkflowOutcomeToSpan(span ports.Span, outcome workflow.WorkflowOutcome, terminalErr error) {
	span.SetAttribute("workflow.outcome", string(outcome))
	if outcome != workflow.WorkflowOutcomeFailure {
		return
	}

	span.SetErrorStatus()
	if code, ok := safeWorkflowFailureCode(terminalErr); ok {
		span.SetAttribute("error.code", string(code))
		span.SetAttribute("error.category", code.Category())
	}
}

func safeWorkflowFailureCode(err error) (domainerrors.ErrorCode, bool) {
	var noCode domainerrors.ErrorCode
	var structuredErr *domainerrors.StructuredError
	if errors.As(err, &structuredErr) {
		if structuredErr == nil || structuredErr.Code == "" {
			return noCode, false
		}
		if _, found := domainerrors.GetCatalogEntry(structuredErr.Code); !found {
			return noCode, false
		}
		return structuredErr.Code, true
	}

	var commandExitErr *unhandledCommandExitError
	if errors.As(err, &commandExitErr) && commandExitErr != nil {
		code := domainerrors.ErrorCodeExecutionCommandFailed
		if _, found := domainerrors.GetCatalogEntry(code); found {
			return code, true
		}
	}
	return noCode, false
}

func setAgentCallResultAttributes(
	span ports.Span,
	stepName, provider, model string,
	usage workflow.TokenUsage,
) {
	span.SetAttribute("step.name", stepName)
	if provider != "" {
		span.SetAttribute("provider", provider)
	}
	if model != "" {
		span.SetAttribute("model", model)
	}

	if usage.Input != nil {
		span.SetAttribute("tokens_input", *usage.Input)
	}
	if usage.Output != nil {
		span.SetAttribute("tokens_output", *usage.Output)
	}
	if usage.CachedInput != nil {
		span.SetAttribute("tokens_cached_input", *usage.CachedInput)
	}
	if usage.Total != nil {
		span.SetAttribute("tokens_total", *usage.Total)
		span.SetAttribute("tokens_used", *usage.Total)
	}
	if usage.HasKnownCounts() {
		span.SetAttribute("tokens_estimated", usage.Estimated)
	}
}
