package github

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/workflow"
)

func (p *GitHubOperationProvider) handleGetIssue(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	return p.readView(ctx, "github.get_issue", "issue", inputs)
}

func (p *GitHubOperationProvider) handleGetPR(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	return p.readView(ctx, "github.get_pr", "pr", inputs)
}

func (p *GitHubOperationProvider) handleListComments(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	return p.readView(ctx, "github.list_comments", "issue", inputs)
}

// Preparation validates inputs and keeps the first occurrence of each selected field.
func (p *GitHubOperationProvider) readView(ctx context.Context, name, view string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	fields := toStringSlice(inputs["fields"])
	if name == "github.list_comments" {
		fields = []string{"comments"}
	}

	args := []string{view, "view", formatNumber(inputs["number"]), "--json", strings.Join(fields, ",")}
	if repo, ok := inputs["repo"].(string); ok && strings.TrimSpace(repo) != "" {
		args = append(args, "--repo", strings.TrimSpace(repo))
	}
	data, err := p.runner.RunGH(ctx, args)
	if err != nil {
		return p.runnerFailure(ctx, name, args, err, nil)
	}

	outputs, ok := decodeView(data, fields)
	if !ok {
		// JSON and timestamp parser errors can contain private response data.
		message := fmt.Sprintf("%s: failed to decode gh response", name)
		return &pluginmodel.OperationResult{Error: message, Outputs: map[string]any{}},
			domerrors.NewExecutionError(domerrors.ErrorCodeExecutionCommandFailed, message, nil, nil)
	}
	if name == "github.list_comments" {
		comments := outputs["comments"].([]any) //nolint:errcheck // decodeView validated the comments array.
		outputs["total"] = len(comments)
		if limit, limited := inputs["limit"].(int); limited && limit < len(comments) {
			outputs["comments"] = comments[:limit:limit]
		}
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: outputs}, nil
}

func decodeView(data []byte, fields []string) (map[string]any, bool) {
	// Reject invalid bytes before json.Unmarshal can replace them in selected values.
	if !utf8.Valid(data) {
		return nil, false
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return nil, false
	}
	outputs := make(map[string]any, len(fields))
	for _, field := range fields {
		raw, found := object[field]
		if !found {
			return nil, false
		}
		value, err := workflow.DecodeResponseValue(raw)
		if err != nil || !validReadField(field, raw, value) {
			return nil, false
		}
		outputs[field] = value
	}
	return outputs, true
}

func validReadField(field string, raw json.RawMessage, value any) bool {
	switch field {
	case "number":
		// Check the token before float64 rounding can hide a fractional part.
		_, err := strconv.ParseInt(string(raw), 10, 64)
		return err == nil
	case "mergedAt":
		if value == nil {
			return true
		}
		stamp, ok := value.(string)
		if !ok || !mergedAtSyntax.MatchString(stamp) {
			return false
		}
		_, err := time.Parse(time.RFC3339, stamp)
		return err == nil
	case "labels", "files", "comments":
		items, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			object, valid := item.(map[string]any)
			if !valid {
				return false
			}
			if _, hasPath := object["path"].(string); field == "files" && !hasPath {
				return false
			}
		}
		return true
	default:
		_, ok := value.(string)
		return ok
	}
}

// time.Parse validates the calendar and clock but accepts extra fractional
// precision, comma separators, single-digit hours and out-of-range offsets.
var mergedAtSyntax = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-](0[0-9]|1[0-9]|2[0-3]):[0-5][0-9])$`)
