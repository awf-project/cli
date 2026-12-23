package main

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const defaultJiraMaxResults = 50

var jiraOperations = []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search", "jql_search", "link_issues"}

type jiraPlugin struct {
	sdk.BasePlugin
	mu             sync.RWMutex
	client         *jiraClient
	defaultProject string
}

func (p *jiraPlugin) Init(_ context.Context, config map[string]any) error {
	for key := range config {
		switch key {
		case "base_url", "email", "api_token", "default_project", "auth_mode":
		default:
			return invalidJiraConfiguration()
		}
	}
	baseURL, baseOK := nonblankJiraString(config, "base_url")
	mode, configured := config["auth_mode"]
	if configured && mode != "basic" && mode != "bearer" {
		return invalidJiraConfiguration()
	}
	email, emailOK := nonblankJiraString(config, "email")
	bearer := mode == "bearer"
	if !emailOK && (!bearer || hasJiraInput(config, "email")) {
		return invalidJiraConfiguration()
	}
	apiToken, tokenOK := nonblankJiraString(config, "api_token")
	defaultProject := ""
	if value, exists := config["default_project"]; exists {
		var ok bool
		defaultProject, ok = value.(string)
		if !ok {
			return invalidJiraConfiguration()
		}
		defaultProject = strings.TrimSpace(defaultProject)
	}
	if !baseOK || !tokenOK {
		return invalidJiraConfiguration()
	}
	client := newJiraClient(jiraConfig{baseURL: baseURL, email: email, apiToken: apiToken, bearer: bearer}, nil)
	if !client.valid() {
		return invalidJiraConfiguration()
	}
	p.mu.Lock()
	p.client = client
	p.defaultProject = defaultProject
	p.mu.Unlock()
	return nil
}

func (*jiraPlugin) Shutdown(context.Context) error { return nil }

func (*jiraPlugin) Operations() []string { return append([]string(nil), jiraOperations...) }

func (p *jiraPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, jiraInterrupted(ctxErr)
	}
	schema, ok := p.GetOperationSchema(name)
	if !ok {
		return sdk.NewErrorResult("unknown jira operation"), nil
	}
	if !validateJiraInputs(name, &schema, inputs) {
		return sdk.NewErrorResult("invalid jira operation input"), nil
	}
	client, defaultProject := p.dependencies()
	if client == nil {
		return nil, jiraOperationFailure(errJiraInvalidConfig)
	}
	data, err := executeJiraOperation(ctx, client, defaultProject, name, inputs)
	if err != nil {
		return translateJiraOperationError(ctx, err)
	}
	canonical, ok := canonicalJiraOperationData(&schema, data)
	if !ok {
		return nil, jiraOperationFailure(errJiraMalformedResponse)
	}
	return sdk.NewSuccessResult("jira operation completed", canonical), nil
}

func (p *jiraPlugin) dependencies() (client *jiraClient, defaultProject string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.client, p.defaultProject
}

//nolint:cyclop // The switch is the adapter's intentionally explicit eight-operation contract.
func executeJiraOperation(ctx context.Context, client *jiraClient, defaultProject, name string, inputs map[string]any) (map[string]any, error) {
	switch name {
	case "get_issue":
		return client.getIssue(ctx, jiraIdentity(inputs))
	case "create_issue":
		project := jiraOptionalString(inputs, "project")
		if project == "" {
			project = defaultProject
		}
		if project == "" {
			return nil, errJiraOperationInput
		}
		return client.createIssue(ctx, jiraCreateFields(inputs, project))
	case "update_issue":
		identity := jiraIdentity(inputs)
		fields := jiraUpdateFields(inputs)
		if state := jiraOptionalString(inputs, "state"); state != "" {
			return client.transition(ctx, identity, state, preferTargetStatus, fields)
		}
		return client.updateIssue(ctx, identity, fields)
	case "transition":
		transition, ok := inputs["transition"].(string)
		if !ok {
			return nil, errJiraOperationInput
		}
		return client.transition(ctx, jiraIdentity(inputs), transition, preferTransitionName, nil)
	case "add_comment":
		body, ok := inputs["body"].(string)
		if !ok {
			return nil, errJiraOperationInput
		}
		return client.addComment(ctx, jiraIdentity(inputs), body)
	case "search":
		query, ok := inputs["query"].(string)
		if !ok {
			return nil, errJiraOperationInput
		}
		result, err := client.search(ctx, query, jiraOptionalString(inputs, "project"), jiraOptionalString(inputs, "state"), jiraMaxResults(inputs))
		return jiraSearchData(result), err
	case "jql_search":
		jql, ok := inputs["jql"].(string)
		if !ok {
			return nil, errJiraOperationInput
		}
		result, err := client.jqlSearch(ctx, jql, jiraMaxResults(inputs))
		return jiraSearchData(result), err
	case "link_issues":
		inwardKey, inwardOK := inputs["inward_key"].(string)
		outwardKey, outwardOK := inputs["outward_key"].(string)
		linkType, typeOK := inputs["link_type"].(string)
		if !inwardOK || !outwardOK || !typeOK {
			return nil, errJiraOperationInput
		}
		linked, err := client.linkIssues(ctx, inwardKey, outwardKey, linkType)
		return map[string]any{"linked": linked}, err
	default:
		return nil, errJiraOperationInput
	}
}

var errJiraOperationInput = errors.New("jira operation input invalid")

func translateJiraOperationError(ctx context.Context, err error) (*sdk.OperationResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, jiraInterrupted(ctxErr)
	}
	if errors.Is(err, context.Canceled) {
		return nil, jiraInterrupted(context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, jiraInterrupted(context.DeadlineExceeded)
	}
	if errors.Is(err, errJiraOperationInput) {
		return sdk.NewErrorResult("invalid jira operation input"), nil
	}
	if errors.Is(err, errJiraTransitionFields) {
		return sdk.NewErrorResult(errJiraTransitionFields.Error()), nil
	}
	if errors.Is(err, errJiraProviderRejected) {
		return sdk.NewErrorResult("jira operation rejected"), nil
	}
	return nil, jiraOperationFailure(err)
}

type jiraPublicError struct {
	message string
	causes  []error
}

func (e *jiraPublicError) Error() string   { return e.message }
func (e *jiraPublicError) Unwrap() []error { return e.causes }

func jiraInterrupted(cause error) error {
	return &jiraPublicError{message: "jira operation interrupted", causes: []error{cause}}
}

func jiraOperationFailure(cause error) error {
	return &jiraPublicError{message: "jira operation failed", causes: []error{sdk.ErrOperationFailed, cause}}
}

func invalidJiraConfiguration() error {
	return &jiraPublicError{message: "invalid jira configuration", causes: []error{sdk.ErrInvalidInput}}
}

func nonblankJiraString(values map[string]any, name string) (string, bool) {
	value, ok := values[name].(string)
	value = strings.TrimSpace(value)
	return value, ok && value != ""
}

func jiraIdentity(inputs map[string]any) string {
	if id := jiraOptionalString(inputs, "id"); id != "" {
		return id
	}
	return jiraOptionalString(inputs, "key")
}

func jiraOptionalString(inputs map[string]any, name string) string {
	value, ok := inputs[name].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func jiraMaxResults(inputs map[string]any) int {
	value, exists := inputs["max_results"]
	if !exists {
		return defaultJiraMaxResults
	}
	result, _ := jiraPositiveInteger(value)
	return result
}

func jiraPositiveInteger(value any) (int, bool) {
	if value == nil {
		return 0, false
	}
	reflected := reflect.ValueOf(value)
	maxInt := uint64(^uint(0) >> 1)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		number := reflected.Int()
		if number <= 0 || uint64(number) > maxInt {
			return 0, false
		}
		return int(number), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		number := reflected.Uint()
		if number == 0 || number > maxInt {
			return 0, false
		}
		return int(number), true
	case reflect.Float64:
		number := reflected.Float()
		if number <= 0 || math.IsInf(number, 0) || math.IsNaN(number) || math.Trunc(number) != number || number > float64(maxInt) {
			return 0, false
		}
		converted := int(number)
		if converted <= 0 || float64(converted) != number {
			return 0, false
		}
		return converted, true
	default:
		return 0, false
	}
}

func validateJiraInputs(name string, schema *sdk.OperationMeta, inputs map[string]any) bool {
	if inputs == nil {
		return false
	}
	known := make(map[string]sdk.InputMeta, len(schema.Inputs))
	for i := range schema.Inputs {
		field := schema.Inputs[i]
		known[field.Name] = field
		value, exists := inputs[field.Name]
		if !validateJiraField(&field, value, exists) {
			return false
		}
	}
	for inputName := range inputs {
		if _, ok := known[inputName]; !ok {
			return false
		}
	}
	if jiraIdentityOperation(name) && jiraIdentity(inputs) == "" {
		return false
	}
	if jiraIdentityOperation(name) {
		if _, err := jiraPathSegment(jiraIdentity(inputs)); err != nil {
			return false
		}
	}
	if name == "link_issues" {
		for _, key := range []string{jiraOptionalString(inputs, "inward_key"), jiraOptionalString(inputs, "outward_key")} {
			if _, err := jiraPathSegment(key); err != nil {
				return false
			}
		}
	}
	if (name == "search" || name == "create_issue") && hasJiraInput(inputs, "team") {
		return false
	}
	return validateJiraPriority(inputs)
}

func validateJiraField(field *sdk.InputMeta, value any, exists bool) bool {
	if !exists {
		return !field.Required
	}
	switch field.Type {
	case sdk.InputTypeString:
		text, ok := value.(string)
		return ok && strings.TrimSpace(text) != ""
	case sdk.InputTypeInteger:
		_, ok := jiraPositiveInteger(value)
		return ok
	case sdk.InputTypeArray:
		values, ok := value.([]any)
		if !ok {
			stringsValue, stringsOK := value.([]string)
			return stringsOK && allJiraLabels(stringsValue)
		}
		for _, item := range values {
			text, textOK := item.(string)
			if !textOK || strings.TrimSpace(text) == "" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func allJiraLabels(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

func validateJiraPriority(inputs map[string]any) bool {
	value, exists := inputs["priority"]
	if !exists {
		return true
	}
	priority, ok := value.(string)
	return ok && jiraPriorityName(priority) != ""
}

func hasJiraInput(inputs map[string]any, name string) bool { _, exists := inputs[name]; return exists }

func jiraIdentityOperation(name string) bool {
	switch name {
	case "get_issue", "update_issue", "transition", "add_comment":
		return true
	default:
		return false
	}
}

func jiraCreateFields(inputs map[string]any, project string) map[string]any {
	fields := map[string]any{"project": map[string]any{"key": project}, "summary": inputs["title"]}
	copyJiraFields(fields, inputs, true)
	return fields
}

func jiraUpdateFields(inputs map[string]any) map[string]any {
	fields := make(map[string]any)
	copyJiraFields(fields, inputs, false)
	return fields
}

func copyJiraFields(fields, inputs map[string]any, includeType bool) {
	if value, exists := inputs["title"]; exists {
		fields["summary"] = value
	}
	for _, name := range []string{"description", "priority", "labels"} {
		if value, exists := inputs[name]; exists {
			fields[name] = value
		}
	}
	if value, exists := inputs["assignee"]; exists {
		fields["assignee"] = map[string]any{"accountId": value}
	}
	if includeType {
		issueType := "Task"
		if value := jiraOptionalString(inputs, "type"); value != "" {
			issueType = value
		}
		fields["issuetype"] = map[string]any{"name": issueType}
	}
}

func jiraSearchData(result jiraSearchResult) map[string]any {
	issues := make([]any, len(result.Issues))
	for i := range result.Issues {
		issues[i] = result.Issues[i]
	}
	return map[string]any{"issues": issues, "total": result.Total}
}

func canonicalJiraOperationData(schema *sdk.OperationMeta, data map[string]any) (map[string]any, bool) {
	canonical := make(map[string]any, len(schema.Outputs))
	for i := range schema.Outputs {
		output := schema.Outputs[i]
		value, exists := data[output.Name]
		if !exists {
			return nil, false
		}
		switch output.Type {
		case sdk.InputTypeString:
			if _, ok := value.(string); !ok {
				return nil, false
			}
		case sdk.InputTypeInteger:
			if _, ok := jiraNonnegativeInteger(value); !ok {
				return nil, false
			}
		case sdk.InputTypeBoolean:
			if _, ok := value.(bool); !ok {
				return nil, false
			}
		case sdk.InputTypeArray:
			issues, ok := value.([]any)
			if !ok || !canonicalJiraIssues(issues) {
				return nil, false
			}
		default:
			return nil, false
		}
		canonical[output.Name] = value
	}
	return canonical, true
}

func jiraNonnegativeInteger(value any) (int, bool) {
	if value == 0 {
		return 0, true
	}
	return jiraPositiveInteger(value)
}

func canonicalJiraIssues(issues []any) bool {
	fields := []string{"id", "key", "title", "status", "description", "assignee", "url"}
	for _, value := range issues {
		issue, ok := value.(map[string]any)
		if !ok || len(issue) != len(fields) {
			return false
		}
		for _, field := range fields {
			if _, ok := issue[field].(string); !ok {
				return false
			}
		}
	}
	return true
}

func (*jiraPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	identity := func(extra ...sdk.InputMeta) []sdk.InputMeta {
		return append([]sdk.InputMeta{{Name: "id", Type: sdk.InputTypeString, Description: "Provider issue identifier."}, {Name: "key", Type: sdk.InputTypeString, Description: "Human-readable issue key."}}, extra...)
	}
	stringOutputs := func(names ...string) []sdk.OutputMeta {
		outputs := make([]sdk.OutputMeta, 0, len(names))
		for _, outputName := range names {
			outputs = append(outputs, sdk.OutputMeta{Name: outputName, Type: sdk.InputTypeString})
		}
		return outputs
	}
	var meta sdk.OperationMeta
	switch name {
	case "get_issue":
		meta = sdk.OperationMeta{Description: "Get a tracker issue by ID or key.", Inputs: identity(), Outputs: stringOutputs("id", "key", "title", "status", "description", "assignee", "url"), Examples: []map[string]any{{"key": "PROJ-123"}}}
	case "create_issue":
		meta = sdk.OperationMeta{Description: "Create an issue in the configured tracker backend.", Inputs: []sdk.InputMeta{{Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."}, {Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."}, {Name: "type", Type: sdk.InputTypeString, Description: "Issue type."}, {Name: "title", Type: sdk.InputTypeString, Required: true, Description: "Issue title."}, {Name: "description", Type: sdk.InputTypeString, Description: "Issue description."}, {Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."}, {Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."}, {Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}}, Outputs: stringOutputs("id", "key", "url"), Examples: []map[string]any{{"project": "PROJ", "title": "Example issue"}}}
	case "update_issue":
		meta = sdk.OperationMeta{Description: "Update an issue in the configured tracker backend.", Inputs: identity(sdk.InputMeta{Name: "title", Type: sdk.InputTypeString, Description: "Issue title."}, sdk.InputMeta{Name: "description", Type: sdk.InputTypeString, Description: "Issue description."}, sdk.InputMeta{Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."}, sdk.InputMeta{Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."}, sdk.InputMeta{Name: "state", Type: sdk.InputTypeString, Description: "Issue state."}, sdk.InputMeta{Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}), Outputs: stringOutputs("id", "key"), Examples: []map[string]any{{"key": "PROJ-123", "title": "Updated issue"}}}
	case "transition":
		meta = sdk.OperationMeta{Description: "Apply a transition to a tracker issue.", Inputs: identity(sdk.InputMeta{Name: "transition", Type: sdk.InputTypeString, Required: true, Description: "Transition to apply."}), Outputs: stringOutputs("id", "key", "status"), Examples: []map[string]any{{"key": "PROJ-123", "transition": "Done"}}}
	case "add_comment":
		meta = sdk.OperationMeta{Description: "Add a comment to a tracker issue.", Inputs: identity(sdk.InputMeta{Name: "body", Type: sdk.InputTypeString, Required: true, Description: "Comment body."}), Outputs: stringOutputs("comment_id"), Examples: []map[string]any{{"key": "PROJ-123", "body": "Example comment"}}}
	case "search":
		meta = sdk.OperationMeta{Description: "Search issues in the configured tracker backend.", Inputs: []sdk.InputMeta{{Name: "query", Type: sdk.InputTypeString, Required: true, Description: "Search query."}, {Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."}, {Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."}, {Name: "state", Type: sdk.InputTypeString, Description: "Issue state."}, {Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}}, Outputs: jiraSearchOutputs(), Examples: []map[string]any{{"query": "example", "project": "PROJ", "max_results": 20}}}
	case "jql_search":
		meta = sdk.OperationMeta{Description: "Search Jira issues using native JQL.", Inputs: []sdk.InputMeta{{Name: "jql", Type: sdk.InputTypeString, Required: true, Description: "Native Jira JQL query."}, {Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}}, Outputs: jiraSearchOutputs(), Examples: []map[string]any{{"jql": `project = "PROJ"`, "max_results": 20}}}
	case "link_issues":
		meta = sdk.OperationMeta{Description: "Link two Jira issues.", Inputs: []sdk.InputMeta{{Name: "inward_key", Type: sdk.InputTypeString, Required: true, Description: "Inward Jira issue key."}, {Name: "outward_key", Type: sdk.InputTypeString, Required: true, Description: "Outward Jira issue key."}, {Name: "link_type", Type: sdk.InputTypeString, Required: true, Description: "Jira issue link type."}}, Outputs: []sdk.OutputMeta{{Name: "linked", Type: sdk.InputTypeBoolean}}, Examples: []map[string]any{{"inward_key": "PROJ-123", "outward_key": "PROJ-124", "link_type": "Blocks"}}}
	default:
		return sdk.OperationMeta{}, false
	}
	meta.MetadataAvailable = true
	meta.ExamplesAvailable = true
	return meta, true
}

func jiraSearchOutputs() []sdk.OutputMeta {
	return []sdk.OutputMeta{{Name: "issues", Type: sdk.InputTypeArray}, {Name: "total", Type: sdk.InputTypeInteger}}
}

var (
	_ sdk.Plugin                  = (*jiraPlugin)(nil)
	_ sdk.OperationProvider       = (*jiraPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*jiraPlugin)(nil)
)
