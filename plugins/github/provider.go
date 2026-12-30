package github

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
)

var errRunnerNotInitialized = errors.New("github provider: runner not initialized")

// GHRunner executes GitHub CLI commands.
type GHRunner interface {
	RunGH(ctx context.Context, args []string) ([]byte, error)
}

// GitHubOperationProvider dispatches validated operations to GitHub CLI handlers.
type GitHubOperationProvider struct {
	runner GHRunner
	logger ports.Logger

	operations map[string]*pluginmodel.OperationSchema
}

func NewGitHubOperationProvider(runner GHRunner, logger ports.Logger) *GitHubOperationProvider {
	ops := AllOperations()
	registry := make(map[string]*pluginmodel.OperationSchema, len(ops))
	for i := range ops {
		registry[ops[i].Name] = &ops[i]
	}

	return &GitHubOperationProvider{
		runner:     runner,
		logger:     logger,
		operations: registry,
	}
}

func (p *GitHubOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	op, found := p.operations[name]
	return op, found
}

func (p *GitHubOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	result := make([]*pluginmodel.OperationSchema, 0, len(p.operations))
	for _, op := range p.operations {
		result = append(result, op)
	}
	return result
}

func (p *GitHubOperationProvider) Execute(ctx context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	if _, found := p.GetOperation(name); !found {
		return nil, fmt.Errorf("unknown operation: choose a registered GitHub operation")
	}
	if p.logger != nil {
		p.logger.Debug("executing github operation", "operation", name)
	}

	if name == batchName {
		return p.handleBatch(ctx, inputs)
	}
	prepared, err := prepareStandalone(name, inputs)
	if err != nil {
		// Preserve the public missing-input messages alongside the wrapped validation error.
		switch name {
		case "github.get_issue", "github.get_pr", "github.list_comments", "github.add_labels", "github.add_comment":
			if inputs["number"] == nil {
				return nil, fmt.Errorf("%s: number is required: %w", name, err)
			}
		case "github.create_pr":
			if emptyText(inputs["title"]) || emptyText(inputs["head"]) || emptyText(inputs["base"]) {
				return nil, fmt.Errorf("%s: title, head, and base are required: %w", name, err)
			}
		}
		return nil, err
	}
	return p.dispatchPrepared(ctx, prepared)
}

func (p *GitHubOperationProvider) dispatchPrepared(ctx context.Context, prepared preparedOperation) (*pluginmodel.OperationResult, error) {
	if p == nil || p.runner == nil {
		return nil, errRunnerNotInitialized
	}

	inputs := prepared.Inputs
	switch prepared.Name {
	case "github.get_issue":
		return p.handleGetIssue(ctx, inputs)
	case "github.get_pr":
		return p.handleGetPR(ctx, inputs)
	case "github.create_pr":
		return p.handleCreatePR(ctx, inputs)
	case "github.create_issue":
		return p.handleCreateIssue(ctx, inputs)
	case "github.add_labels":
		return p.handleAddLabels(ctx, inputs)
	case "github.list_comments":
		return p.handleListComments(ctx, inputs)
	case "github.add_comment":
		return p.handleAddComment(ctx, inputs)
	default:
		return nil, fmt.Errorf("unknown operation: choose a registered GitHub operation")
	}
}

// handleBatch publishes the complete indexed report even on strategy errors.
func (p *GitHubOperationProvider) handleBatch(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	batch, err := prepareBatch(inputs)
	if err != nil {
		// Resolved inputs can fail after a workflow has started. Preserve the
		// validation cause without letting CLI text matching classify it as a definition error.
		return batch.Rejection, domerrors.NewExecutionError("EXECUTION.PLUGIN.INVALID_INPUTS", err.Error(), nil, err)
	}
	report, err := executePreparedBatch(ctx, batch, p.dispatchPrepared)
	return report.publicResult(batch.Config.Strategy, err), err
}

// Keep the original cause available for errors.Is while publishing only
// operation names and recognized diagnostics, never the runner's raw stderr.
func (p *GitHubOperationProvider) runnerFailure(ctx context.Context, name string, args []string, cause error, outputs map[string]any) (*pluginmodel.OperationResult, error) {
	// Only the two fixed command words identify the gh action. All inputs follow them.
	command := name + ": gh " + strings.Join(args[:2], " ")
	message := command + " failed"
	// A killed subprocess may return only a process error.
	if interrupted := ctx.Err(); interrupted != nil && !errors.Is(cause, interrupted) {
		cause = errors.Join(interrupted, cause)
	}
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		message = command + " deadline exceeded"
	case errors.Is(cause, context.Canceled):
		message = command + " cancelled"
	case strings.HasSuffix(cause.Error(), ": permission denied"):
		message += ": permission denied"
	case strings.HasSuffix(cause.Error(), ": authentication required"):
		message += ": authentication required"
	}
	if outputs != nil {
		outputs[unknownOutcome] = true
		message += "; verify the write outcome before retrying"
	} else {
		outputs = map[string]any{}
	}
	if p.logger != nil {
		p.logger.Warn(message)
	}
	return &pluginmodel.OperationResult{Error: message, Outputs: outputs}, domerrors.NewExecutionError(domerrors.ErrorCodeExecutionCommandFailed, message, nil, cause)
}

func emptyText(value any) bool {
	text, ok := value.(string)
	return ok && text == ""
}

// Preparation normalizes all accepted number representations to int.
func formatNumber(value any) string {
	number, ok := value.(int)
	if !ok || number <= 0 {
		return ""
	}
	return strconv.Itoa(number)
}

// Preparation normalizes arrays to []string before dispatch.
func toStringSlice(v any) []string {
	values, _ := v.([]string) //nolint:errcheck // Missing optional arrays default to nil.
	return values
}
