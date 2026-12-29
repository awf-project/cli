package eval

import (
	"context"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

var _ sdk.Validator = (*EvalPlugin)(nil)

// ValidateWorkflow reports agent evaluation issues in canonical step order.
//
//nolint:gocritic,wrapcheck // sdk.Validator takes workflow by value and callers require unchanged context errors.
func (p *EvalPlugin) ValidateWorkflow(ctx context.Context, workflow sdk.WorkflowDefinition) ([]sdk.ValidationIssue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var issues []sdk.ValidationIssue
	for _, name := range slices.Sorted(maps.Keys(workflow.Steps)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		issues = appendEvalIssues(issues, name, workflow.Steps)
	}
	return issues, nil
}

// ValidateStep checks only the requested step. Missing steps have no agent configuration.
//
//nolint:gocritic,wrapcheck // sdk.Validator takes workflow by value and callers require unchanged context errors.
func (p *EvalPlugin) ValidateStep(ctx context.Context, workflow sdk.WorkflowDefinition, stepName string) ([]sdk.ValidationIssue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return appendEvalIssues(nil, stepName, workflow.Steps), nil
}

func appendEvalIssues(issues []sdk.ValidationIssue, name string, steps map[string]sdk.StepDefinition) []sdk.ValidationIssue {
	step := steps[name]
	if step.Type != "agent" {
		return issues
	}

	const field = "config.eval"
	raw, present := step.Config["eval"]
	if !present {
		return append(issues, sdk.ValidationIssue{
			Severity: sdk.SeverityWarning, Step: name, Field: field,
			Message: "agent step has no evaluation criteria",
		})
	}

	report := func(path, message string) {
		issues = append(issues, sdk.ValidationIssue{
			Severity: sdk.SeverityError, Step: name, Field: path, Message: message,
		})
	}

	block, isObject := raw.(map[string]any)
	criteria, validCriteria := block["criteria"].(string)
	rawJudge, hasJudge := block["judge"]
	judge, validJudge := rawJudge.(bool)
	rawThreshold, hasThreshold := block["threshold"]
	threshold, validThreshold := rawThreshold.(float64)
	if !isObject || !validCriteria || (hasJudge && !validJudge) || (hasThreshold && !validThreshold) {
		report(field, "invalid evaluation criteria")
		return issues
	}

	if strings.TrimSpace(criteria) == "" {
		report(field+".criteria", "evaluation criteria must not be empty")
	}
	if hasJudge && !judge {
		report(field+".judge", "evaluation criteria require judge to be enabled")
	}
	if hasThreshold && (math.IsNaN(threshold) || threshold < 0 || threshold > 1) {
		report(field+".threshold", "evaluation threshold must be between 0 and 1")
	}
	return issues
}
