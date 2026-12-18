package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"unicode"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type operationDelegator interface {
	DelegateOperation(context.Context, string, map[string]any) (*sdk.OperationResult, error)
}

type trackerPlugin struct {
	sdk.BasePlugin
	host           operationDelegator
	defaultBackend string
}

func (p *trackerPlugin) SetHostClient(host *sdk.HostClient) {
	p.host = host
}

func (p *trackerPlugin) Init(_ context.Context, config map[string]any) error {
	p.defaultBackend = ""
	if backend, ok := config["backend"].(string); ok {
		p.defaultBackend = backend
	}
	return nil
}

func (*trackerPlugin) Operations() []string {
	return []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search"}
}

var issueFields = []string{"id", "key", "title", "status", "description", "assignee", "url"}

func (*trackerPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	backend := sdk.InputMeta{Name: "backend", Type: sdk.InputTypeString, Description: "Override the configured tracker backend."}
	identity := []sdk.InputMeta{
		backend,
		{Name: "id", Type: sdk.InputTypeString, Description: "Provider issue identifier."},
		{Name: "key", Type: sdk.InputTypeString, Description: "Human-readable issue key."},
	}
	var schema sdk.OperationMeta
	var fields []string

	switch name {
	case "get_issue":
		schema.Description = "Get a tracker issue by ID or key."
		schema.Inputs = identity
		fields = issueFields
	case "create_issue":
		schema.Description = "Create an issue in the configured tracker backend."
		schema.Inputs = []sdk.InputMeta{
			backend,
			{Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."},
			{Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."},
			{Name: "type", Type: sdk.InputTypeString, Description: "Issue type."},
			{Name: "title", Type: sdk.InputTypeString, Required: true, Description: "Issue title."},
			{Name: "description", Type: sdk.InputTypeString, Description: "Issue description."},
			{Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."},
			{Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."},
			{Name: "labels", Type: "array", Description: "Issue labels."},
		}
		fields = []string{"id", "key", "url"}
	case "update_issue":
		schema.Description = "Update an issue in the configured tracker backend."
		identity = append(identity,
			sdk.InputMeta{Name: "title", Type: sdk.InputTypeString, Description: "Issue title."},
			sdk.InputMeta{Name: "description", Type: sdk.InputTypeString, Description: "Issue description."},
			sdk.InputMeta{Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."},
			sdk.InputMeta{Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."},
			sdk.InputMeta{Name: "state", Type: sdk.InputTypeString, Description: "Issue state."},
			sdk.InputMeta{Name: "labels", Type: "array", Description: "Issue labels."},
		)
		schema.Inputs = identity
		fields = []string{"id", "key"}
	case "transition":
		schema.Description = "Apply a transition to a tracker issue."
		identity = append(identity, sdk.InputMeta{
			Name: "transition", Type: sdk.InputTypeString, Required: true, Description: "Transition to apply.",
		})
		schema.Inputs = identity
		fields = []string{"id", "key", "status"}
	case "add_comment":
		schema.Description = "Add a comment to a tracker issue."
		identity = append(identity, sdk.InputMeta{
			Name: "body", Type: sdk.InputTypeString, Required: true, Description: "Comment body.",
		})
		schema.Inputs = identity
		fields = []string{"comment_id"}
	case "search":
		return sdk.OperationMeta{
			Description: "Search issues in the configured tracker backend.",
			Inputs: []sdk.InputMeta{
				backend,
				{Name: "query", Type: sdk.InputTypeString, Required: true, Description: "Search query."},
				{Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."},
				{Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."},
				{Name: "state", Type: sdk.InputTypeString, Description: "Issue state."},
				{Name: "max_results", Type: "integer", Description: "Maximum number of results."},
			},
			Outputs: []sdk.OutputMeta{
				{Name: "issues", Type: "array", Description: "Matching tracker issues."},
				{Name: "total", Type: "integer", Description: "Total matching issues."},
			},
		}, true
	default:
		return sdk.OperationMeta{}, false
	}

	schema.Outputs = make([]sdk.OutputMeta, 0, len(fields))
	for _, field := range fields {
		schema.Outputs = append(schema.Outputs, sdk.OutputMeta{Name: field, Type: sdk.InputTypeString})
	}
	return schema, true
}

func validateTrackerInputs(name string, schema *sdk.OperationMeta, inputs map[string]any) string {
	known := make(map[string]bool, len(schema.Inputs))
	for i := range schema.Inputs {
		field := &schema.Inputs[i]
		known[field.Name] = true
		value, exists := inputs[field.Name]
		if message := validateTrackerField(field, value, exists); message != "" {
			return message
		}
	}
	for key := range inputs {
		if !known[key] {
			return "unknown tracker input"
		}
	}
	switch name {
	case "get_issue", "update_issue", "transition", "add_comment":
		if isBlankTrackerInput(inputs["id"]) && isBlankTrackerInput(inputs["key"]) {
			return "tracker id or key is required"
		}
	}
	return ""
}

func validateTrackerField(field *sdk.InputMeta, value any, exists bool) string {
	if !exists {
		if field.Required {
			return "tracker " + field.Name + " is required"
		}
		return ""
	}
	switch field.Type {
	case "integer":
		if !isTrackerInteger(value) {
			return "tracker " + field.Name + " must be an integer"
		}
	case "array":
		if value == nil || reflect.TypeOf(value).Kind() != reflect.Slice {
			return "tracker " + field.Name + " must be an array"
		}
	default:
		text, ok := value.(string)
		if !ok {
			return "tracker " + field.Name + " must be a string"
		}
		if field.Required && strings.TrimSpace(text) == "" {
			return "tracker " + field.Name + " is required"
		}
	}
	return ""
}

func isBlankTrackerInput(value any) bool {
	text, ok := value.(string)
	return !ok || strings.TrimSpace(text) == ""
}

func (p *trackerPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	schema, ok := p.GetOperationSchema(name)
	if !ok {
		return sdk.NewErrorResult("unknown tracker operation"), nil
	}
	if message := validateTrackerInputs(name, &schema, inputs); message != "" {
		return sdk.NewErrorResult(message), nil
	}
	if p.host == nil {
		return sdk.NewErrorResult("tracker host client unavailable"), nil
	}
	backend := p.defaultBackend
	if override, ok := inputs["backend"].(string); ok && override != "" {
		backend = override
	}
	if backend == "" {
		return sdk.NewErrorResult("tracker backend is required"), nil
	}
	if strings.ContainsRune(backend, '.') || strings.IndexFunc(backend, unicode.IsSpace) >= 0 {
		return sdk.NewErrorResult("invalid tracker backend"), nil
	}

	payload := make(map[string]any, len(inputs))
	for key, value := range inputs {
		if key != "backend" {
			payload[key] = value
		}
	}
	target := "tracker-" + backend + "." + name
	result, err := p.host.DelegateOperation(ctx, target, payload)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("tracker delegation interrupted: %w", err)
		}
		var delegationErr *sdk.DelegationError
		if errors.As(err, &delegationErr) {
			switch delegationErr.Code {
			case sdk.DelegationErrorCodeTargetMissing, sdk.DelegationErrorCodeTargetUnavailable, sdk.DelegationErrorCodeDisabled:
				return sdk.NewErrorResult("tracker adapter unavailable for " + target), nil
			case sdk.DelegationErrorCodeOperationUnknown:
				return sdk.NewErrorResult("tracker adapter does not expose " + target), nil
			case sdk.DelegationErrorCodeInvalidRequest,
				sdk.DelegationErrorCodeScopeInvalid,
				sdk.DelegationErrorCodeDenied,
				sdk.DelegationErrorCodeCycle,
				sdk.DelegationErrorCodeCanceled,
				sdk.DelegationErrorCodeDeadlineExceeded:
				return sdk.NewErrorResult("tracker adapter execution failed"), nil
			}
		}
		return sdk.NewErrorResult("tracker adapter execution failed"), nil
	}
	if result == nil {
		return sdk.NewErrorResult("malformed tracker adapter result"), nil
	}
	if !result.Success {
		return sdk.NewErrorResult("tracker adapter reported failure"), nil
	}

	outputs, badField := canonicalTrackerOutputs(&schema, result.Data)
	if badField != "" {
		return sdk.NewErrorResult("malformed tracker adapter result: " + badField), nil
	}
	return sdk.NewSuccessResult("tracker operation completed", outputs), nil
}

func isTrackerInteger(value any) bool {
	switch number := value.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number
	default:
		return false
	}
}

func canonicalTrackerOutputs(schema *sdk.OperationMeta, data map[string]any) (outputs map[string]any, badField string) {
	outputs = make(map[string]any, len(schema.Outputs))
	for index := range schema.Outputs {
		field := &schema.Outputs[index]
		value := data[field.Name]
		switch field.Name {
		case "total":
			if !isTrackerInteger(value) {
				return nil, field.Name
			}
		case "issues":
			issues, ok := canonicalTrackerIssues(value)
			if !ok {
				return nil, field.Name
			}
			value = issues
		default:
			if _, ok := value.(string); !ok {
				return nil, field.Name
			}
		}
		outputs[field.Name] = value
	}
	return outputs, ""
}

func canonicalTrackerIssues(value any) ([]any, bool) {
	issues, ok := value.([]any)
	if !ok {
		return nil, false
	}
	outputs := make([]any, 0, len(issues))
	for _, item := range issues {
		issue, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		output := make(map[string]any, len(issueFields))
		for _, field := range issueFields {
			text, ok := issue[field].(string)
			if !ok {
				return nil, false
			}
			output[field] = text
		}
		outputs = append(outputs, output)
	}
	return outputs, true
}

func main() {
	sdk.Serve(&trackerPlugin{BasePlugin: sdk.BasePlugin{
		PluginName:    "tracker",
		PluginVersion: "0.1.0",
	}})
}
