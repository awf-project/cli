package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const defaultLinearMaxResults = 50

var linearOperations = []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search", "create_project", "move_to_project"}

type linearPlugin struct {
	sdk.BasePlugin
	mu          sync.RWMutex
	doer        httpx.HTTPDoer
	client      *linearClient
	defaultTeam string
}

var (
	_ sdk.Plugin                  = (*linearPlugin)(nil)
	_ sdk.OperationProvider       = (*linearPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*linearPlugin)(nil)
)

func newLinearPlugin(doer httpx.HTTPDoer) *linearPlugin {
	return &linearPlugin{BasePlugin: sdk.BasePlugin{PluginName: "tracker-linear", PluginVersion: "1.0.0"}, doer: doer}
}

func (p *linearPlugin) Init(_ context.Context, config map[string]any) error {
	for key := range config {
		if key != "api_key" && key != "default_team" {
			return invalidLinearConfiguration()
		}
	}
	apiKey, ok := linearString(config, "api_key", true)
	if !ok {
		return invalidLinearConfiguration()
	}
	defaultTeam, ok := linearString(config, "default_team", false)
	if !ok {
		return invalidLinearConfiguration()
	}
	p.mu.Lock()
	p.client = newLinearClient(apiKey, p.doer)
	p.defaultTeam = defaultTeam
	p.mu.Unlock()
	return nil
}

func (*linearPlugin) Shutdown(context.Context) error { return nil }

func (*linearPlugin) Operations() []string { return append([]string(nil), linearOperations...) }

func (p *linearPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, linearInterrupted(ctxErr)
	}
	schema, ok := p.GetOperationSchema(name)
	if !ok {
		return sdk.NewErrorResult("unknown linear operation"), nil
	}
	if !validateLinearInputs(name, &schema, inputs) {
		return sdk.NewErrorResult("invalid linear operation input"), nil
	}
	p.mu.RLock()
	client, defaultTeam := p.client, p.defaultTeam
	p.mu.RUnlock()
	if client == nil {
		return nil, linearOperationFailure(errLinearInvalidConfig)
	}
	data, err := executeLinearOperation(ctx, client, defaultTeam, name, inputs)
	if err != nil {
		return translateLinearOperationError(ctx, err)
	}
	return sdk.NewSuccessResult("linear operation completed", canonicalLinearOutputs(&schema, data)), nil
}

//nolint:cyclop // The switch intentionally mirrors the adapter's eight-operation contract.
func executeLinearOperation(ctx context.Context, client *linearClient, defaultTeam, name string, inputs map[string]any) (map[string]any, error) {
	switch name {
	case "get_issue":
		return client.getIssue(ctx, linearIdentity(inputs))
	case "create_issue":
		team := selectLinearTeam(inputs, defaultTeam)
		if team == "" {
			return nil, errLinearOperationInput
		}
		teamID, err := client.resolveTeam(ctx, team)
		if err != nil {
			return nil, err
		}
		fields := linearFields(inputs)
		fields["teamId"] = teamID
		return client.createIssue(ctx, fields)
	case "update_issue":
		fields := linearFields(inputs)
		if state := linearOptionalString(inputs, "state"); state != "" {
			return client.transition(ctx, linearIdentity(inputs), state, fields)
		}
		return client.updateIssue(ctx, linearIdentity(inputs), fields)
	case "transition":
		return client.transition(ctx, linearIdentity(inputs), linearOptionalString(inputs, "transition"), nil)
	case "add_comment":
		body, ok := inputs["body"].(string)
		if !ok {
			return nil, errLinearOperationInput
		}
		return client.addComment(ctx, linearIdentity(inputs), body)
	case "search":
		result, err := client.search(ctx, linearOptionalString(inputs, "query"), linearOptionalString(inputs, "project"), linearOptionalString(inputs, "team"), linearOptionalString(inputs, "state"), linearMaxResults(inputs))
		return map[string]any{"issues": result.Issues, "total": result.Total}, err
	case "create_project":
		team := selectLinearTeam(inputs, defaultTeam)
		if team == "" {
			return nil, errLinearOperationInput
		}
		return client.createProject(ctx, linearOptionalString(inputs, "name"), team)
	case "move_to_project":
		return client.moveToProject(ctx, linearIdentity(inputs), linearOptionalString(inputs, "project_id"))
	default:
		return nil, errLinearOperationInput
	}
}

var errLinearOperationInput = errors.New("linear operation input invalid")

type linearPublicError struct {
	message string
	causes  []error
}

func (e *linearPublicError) Error() string   { return e.message }
func (e *linearPublicError) Unwrap() []error { return e.causes }
func linearInterrupted(cause error) error {
	return &linearPublicError{message: "linear operation interrupted", causes: []error{cause}}
}

func linearOperationFailure(cause error) error {
	return &linearPublicError{message: "linear operation failed", causes: []error{sdk.ErrOperationFailed, cause}}
}

func invalidLinearConfiguration() error {
	return &linearPublicError{message: "invalid linear configuration", causes: []error{sdk.ErrInvalidInput}}
}

func translateLinearOperationError(ctx context.Context, err error) (*sdk.OperationResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, linearInterrupted(ctxErr)
	}
	if errors.Is(err, context.Canceled) {
		return nil, linearInterrupted(context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, linearInterrupted(context.DeadlineExceeded)
	}
	if errors.Is(err, errLinearOperationInput) || errors.Is(err, errLinearUnknownTeam) {
		return sdk.NewErrorResult("invalid linear operation input"), nil
	}
	if errors.Is(err, errLinearProviderRejected) {
		return sdk.NewErrorResult("linear operation rejected"), nil
	}
	return nil, linearOperationFailure(err)
}

func linearString(values map[string]any, name string, required bool) (string, bool) {
	value, exists := values[name]
	if !exists {
		return "", !required
	}
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	text = strings.TrimSpace(text)
	return text, !required || text != ""
}

func linearOptionalString(inputs map[string]any, name string) string {
	value, isString := inputs[name].(string)
	if !isString {
		return ""
	}
	return strings.TrimSpace(value)
}

func selectLinearTeam(inputs map[string]any, defaultTeam string) string {
	if _, exists := inputs["team"]; exists {
		return linearOptionalString(inputs, "team")
	}
	return defaultTeam
}

func canonicalLinearOutputs(schema *sdk.OperationMeta, data map[string]any) map[string]any {
	outputs := make(map[string]any, len(schema.Outputs))
	for index := range schema.Outputs {
		name := schema.Outputs[index].Name
		outputs[name] = data[name]
	}
	return outputs
}

func linearIdentity(inputs map[string]any) string {
	if id := linearOptionalString(inputs, "id"); id != "" {
		return id
	}
	return linearOptionalString(inputs, "key")
}

func linearFields(inputs map[string]any) map[string]any {
	fields := make(map[string]any, len(inputs))
	for key, value := range inputs {
		switch key {
		case "assignee":
			fields["assigneeId"] = value
		case "labels":
			fields["labelIds"] = value
		case "project":
			fields["projectId"] = value
		case "title", "description", "priority":
			fields[key] = value
		}
	}
	return fields
}

func linearMaxResults(inputs map[string]any) int {
	if value, ok := inputs["max_results"]; ok {
		result, _ := linearPositiveInteger(value)
		return result
	}
	return defaultLinearMaxResults
}

func linearPositiveInteger(value any) (int, bool) {
	var n int64
	switch number := value.(type) {
	case int:
		n = int64(number)
	case int8:
		n = int64(number)
	case int16:
		n = int64(number)
	case int32:
		n = int64(number)
	case int64:
		n = number
	case uint:
		if uint64(number) > math.MaxInt64 {
			return 0, false
		}
		n = int64(number)
	case uint8:
		n = int64(number)
	case uint16:
		n = int64(number)
	case uint32:
		n = int64(number)
	case uint64:
		if number > math.MaxInt64 {
			return 0, false
		}
		n = int64(number)
	case float64:
		if math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number || number > math.MaxInt64 {
			return 0, false
		}
		n = int64(number)
	default:
		return 0, false
	}
	if n <= 0 || int64(int(n)) != n {
		return 0, false
	}
	return int(n), true
}

func validateLinearInputs(name string, schema *sdk.OperationMeta, inputs map[string]any) bool {
	known := make(map[string]*sdk.InputMeta, len(schema.Inputs))
	for index := range schema.Inputs {
		field := &schema.Inputs[index]
		known[field.Name] = field
	}
	for key, value := range inputs {
		field, ok := known[key]
		if !ok || !validLinearInputValue(field, value) {
			return false
		}
	}
	for index := range schema.Inputs {
		field := &schema.Inputs[index]
		if field.Required {
			if text, ok := inputs[field.Name].(string); !ok || strings.TrimSpace(text) == "" {
				return false
			}
		}
	}
	switch name {
	case "create_issue", "create_project":
		if _, exists := inputs["type"]; exists {
			return false
		}
		if _, exists := inputs["team"]; exists && linearOptionalString(inputs, "team") == "" {
			return false
		}
	case "get_issue", "update_issue", "transition", "add_comment", "move_to_project":
		if linearIdentity(inputs) == "" {
			return false
		}
	}
	if _, exists := inputs["state"]; name == "update_issue" && exists && linearOptionalString(inputs, "state") == "" {
		return false
	}
	if priority, exists := inputs["priority"]; exists {
		text, ok := priority.(string)
		if !ok || linearPriority(text) == 0 {
			return false
		}
	}
	return true
}

func validLinearInputValue(field *sdk.InputMeta, value any) bool {
	switch field.Type {
	case sdk.InputTypeInteger:
		_, valid := linearPositiveInteger(value)
		return valid
	case sdk.InputTypeArray:
		items, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if id, valid := item.(string); !valid || strings.TrimSpace(id) == "" {
				return false
			}
		}
		return true
	default:
		text, valid := value.(string)
		return valid && (!field.Required || strings.TrimSpace(text) != "")
	}
}

func (*linearPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	input := func(name, description string, required bool) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: sdk.InputTypeString, Required: required, Description: description}
	}
	identity := []sdk.InputMeta{
		input("id", "Provider issue identifier.", false),
		input("key", "Human-readable issue key.", false),
	}
	issueOutputs := func(fields ...string) []sdk.OutputMeta {
		out := make([]sdk.OutputMeta, len(fields))
		for i, field := range fields {
			out[i] = sdk.OutputMeta{Name: field, Type: sdk.InputTypeString}
		}
		return out
	}
	var meta sdk.OperationMeta
	switch name {
	case "get_issue":
		meta = sdk.OperationMeta{Description: "Get a tracker issue by ID or key.", Inputs: identity, Outputs: issueOutputs("id", "key", "title", "status", "description", "assignee", "url"), Examples: []map[string]any{{"key": "EXAMPLE-123"}}}
	case "create_issue":
		meta = sdk.OperationMeta{Description: "Create an issue in the configured tracker backend.", Inputs: []sdk.InputMeta{input("project", "Project identifier.", false), input("team", "Team identifier.", false), input("type", "Issue type.", false), input("title", "Issue title.", true), input("description", "Issue description.", false), input("priority", "Issue priority.", false), input("assignee", "Issue assignee.", false), {Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}}, Outputs: issueOutputs("id", "key", "url"), Examples: []map[string]any{{"team": "ENG", "title": "Example issue"}}}
	case "update_issue":
		meta = sdk.OperationMeta{Description: "Update an issue in the configured tracker backend.", Inputs: append(identity, input("title", "Issue title.", false), input("description", "Issue description.", false), input("priority", "Issue priority.", false), input("assignee", "Issue assignee.", false), input("state", "Issue state.", false), sdk.InputMeta{Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}), Outputs: issueOutputs("id", "key"), Examples: []map[string]any{{"key": "EXAMPLE-123", "title": "Updated issue"}}}
	case "transition":
		meta = sdk.OperationMeta{Description: "Apply a transition to a tracker issue.", Inputs: append(identity, input("transition", "Transition to apply.", true)), Outputs: issueOutputs("id", "key", "status"), Examples: []map[string]any{{"key": "EXAMPLE-123", "transition": "Done"}}}
	case "add_comment":
		meta = sdk.OperationMeta{Description: "Add a comment to a tracker issue.", Inputs: append(identity, input("body", "Comment body.", true)), Outputs: issueOutputs("comment_id"), Examples: []map[string]any{{"key": "EXAMPLE-123", "body": "Example comment"}}}
	case "search":
		meta = sdk.OperationMeta{Description: "Search issues in the configured tracker backend.", Inputs: []sdk.InputMeta{input("query", "Search query.", true), input("project", "Project identifier.", false), input("team", "Team identifier.", false), input("state", "Issue state.", false), {Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}}, Outputs: []sdk.OutputMeta{{Name: "issues", Type: sdk.InputTypeArray, Description: "Matching tracker issues."}, {Name: "total", Type: sdk.InputTypeInteger, Description: "Total matching issues."}}, Examples: []map[string]any{{"query": "example", "project": "example-project", "max_results": 20}}}
	case "create_project":
		meta = sdk.OperationMeta{Description: "Create a Linear project.", Inputs: []sdk.InputMeta{input("name", "Project name.", true), input("team", "Team identifier.", false)}, Outputs: issueOutputs("id", "name"), Examples: []map[string]any{{"name": "Example project", "team": "ENG"}}}
	case "move_to_project":
		meta = sdk.OperationMeta{Description: "Move a Linear issue to a project.", Inputs: append(identity, input("project_id", "Project identifier.", true)), Outputs: issueOutputs("id", "key"), Examples: []map[string]any{{"key": "EXAMPLE-123", "project_id": "example-project-id"}}}
	default:
		return sdk.OperationMeta{}, false
	}
	meta.MetadataAvailable = true
	meta.ExamplesAvailable = true
	return meta, true
}
