package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	_ sdk.Plugin                  = (*linearPlugin)(nil)
	_ sdk.OperationProvider       = (*linearPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*linearPlugin)(nil)
)

func linearPluginDoer(t *testing.T) *linearTestDoer {
	t.Helper()
	doer := &linearTestDoer{}
	doer.do = func(_ *http.Request, payload map[string]any) (*http.Response, error) {
		query, ok := payload["query"].(string)
		require.True(t, ok)
		switch {
		case strings.Contains(query, "searchIssues"):
			return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"issue-id","identifier":"ENG-1","title":"Repair","description":"body","url":"https://linear.example/ENG-1","state":{"name":"Todo"},"assignee":{"name":"Ada"},"team":{"id":"team-id","key":"ENG"},"project":{"id":"project-id","name":"Roadmap"}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}`), nil
		case strings.Contains(query, "teams("):
			return linearResponse(http.StatusOK, `{"data":{"teams":{"nodes":[{"id":"team-id","key":"ENG"}]}}}`), nil
		case strings.Contains(query, "workflowStates"):
			return linearResponse(http.StatusOK, `{"data":{"workflowStates":{"nodes":[{"id":"state-id","name":"Done"}]}}}`), nil
		case strings.Contains(query, "projectCreate"):
			return linearResponse(http.StatusOK, `{"data":{"projectCreate":{"success":true,"project":{"id":"project-id","name":"Roadmap"}}}}`), nil
		case strings.Contains(query, "commentCreate"):
			return linearResponse(http.StatusOK, `{"data":{"commentCreate":{"success":true,"comment":{"id":"comment-id"}}}}`), nil
		case strings.Contains(query, "issueCreate"):
			return linearResponse(http.StatusOK, `{"data":{"issueCreate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.example/ENG-1","state":{"name":"Todo"}}}}}`), nil
		case strings.Contains(query, "issueUpdate"):
			return linearResponse(http.StatusOK, `{"data":{"issueUpdate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.example/ENG-1","state":{"name":"Done"}}}}}`), nil
		case strings.Contains(query, "issue("):
			return linearResponse(http.StatusOK, `{"data":{"issue":{"id":"issue-id","identifier":"ENG-1","title":"Repair","description":"body","url":"https://linear.example/ENG-1","state":{"name":"Todo"},"assignee":{"name":"Ada"},"team":{"id":"team-id","key":"ENG"}}}}`), nil
		default:
			t.Fatalf("unexpected Linear query: %s", query)
			return nil, errors.New("unexpected Linear query")
		}
	}
	return doer
}

func initializedLinearPlugin(t *testing.T, doer *linearTestDoer, defaultTeam string) *linearPlugin {
	t.Helper()
	plugin := newLinearPlugin(doer)
	config := map[string]any{"api_key": "linear-api-key-canary"}
	if defaultTeam != "" {
		config["default_team"] = defaultTeam
	}
	require.NoError(t, plugin.Init(context.Background(), config))
	return plugin
}

func requireLinearSuccess(t *testing.T, result *sdk.OperationResult, err error) map[string]any {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, sdk.NewSuccessResult("linear operation completed", result.Data), result)
	return result.Data
}

func requireLinearInputFailure(t *testing.T, result *sdk.OperationResult, err error) {
	t.Helper()
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("invalid linear operation input"), result)
}

func TestLinearPluginCommonOperations(t *testing.T) {
	doer := linearPluginDoer(t)
	plugin := newLinearPlugin(doer)
	assert.Equal(t, "tracker-linear", plugin.Name())
	assert.Equal(t, "1.0.0", plugin.Version())

	var logs bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	for _, config := range []map[string]any{nil, {}, {"api_key": ""}, {"api_key": 7}, {"api_key": "key", "default_team": 7}, {"api_key": "key", "endpoint": "https://secret.example"}} {
		err := plugin.Init(context.Background(), config)
		require.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.EqualError(t, err, "invalid linear configuration")
	}
	require.NoError(t, plugin.Init(context.Background(), map[string]any{"api_key": "first-key", "default_team": "OLD"}))
	require.NoError(t, plugin.Init(context.Background(), map[string]any{"api_key": "linear-api-key-canary", "default_team": "ENG"}))

	operations := []struct {
		name   string
		input  map[string]any
		fields []string
	}{
		{"get_issue", map[string]any{"key": "ENG-1"}, []string{"id", "key", "title", "status", "description", "assignee", "url"}},
		{"create_issue", map[string]any{"title": "Created"}, []string{"id", "key", "url"}},
		{"update_issue", map[string]any{"key": "ENG-1", "title": "Updated"}, []string{"id", "key"}},
		{"transition", map[string]any{"key": "ENG-1", "transition": "Done"}, []string{"id", "key", "status"}},
		{"add_comment", map[string]any{"key": "ENG-1", "body": "    code\n  "}, []string{"comment_id"}},
		{"search", map[string]any{"query": "Repair"}, []string{"issues", "total"}},
	}
	for _, tt := range operations {
		t.Run(tt.name, func(t *testing.T) {
			result, err := plugin.HandleOperation(context.Background(), tt.name, tt.input)
			data := requireLinearSuccess(t, result, err)
			assert.ElementsMatch(t, tt.fields, sortedLinearKeys(data))
			if tt.name == "add_comment" {
				variables := linearVariables(t, linearPayload(t, doer, len(doer.bodies)-1))
				input, ok := variables["input"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, tt.input["body"], input["body"])
			}
		})
	}
	last := linearVariables(t, linearPayload(t, doer, len(doer.bodies)-1))
	assert.Equal(t, float64(defaultLinearMaxResults), last["first"])

	for _, operation := range []struct {
		name  string
		input map[string]any
	}{
		{"create_issue", map[string]any{"title": "Without priority"}},
		{"update_issue", map[string]any{"key": "ENG-1", "title": "Without priority"}},
	} {
		t.Run(operation.name+" omits priority", func(t *testing.T) {
			result, err := plugin.HandleOperation(context.Background(), operation.name, operation.input)
			requireLinearSuccess(t, result, err)
			variables := linearVariables(t, linearPayload(t, doer, len(doer.bodies)-1))
			input, ok := variables["input"].(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, input, "priority")
		})
	}

	beforeInvalid := len(doer.bodies)
	for _, state := range []string{"", "  \t"} {
		result, err := plugin.HandleOperation(context.Background(), "update_issue", map[string]any{"key": "ENG-1", "title": "Updated", "state": state})
		requireLinearInputFailure(t, result, err)
	}
	for _, value := range []any{0, -1, int64(-2), float64(-3), 1.5, math.NaN(), math.Inf(1), nil, "2", true, []int{1}} {
		result, err := plugin.HandleOperation(context.Background(), "search", map[string]any{"query": "Repair", "max_results": value})
		requireLinearInputFailure(t, result, err)
	}
	for _, operation := range []string{"create_issue", "update_issue"} {
		for _, priority := range []any{nil, "", "HIGH", "critical", 1} {
			input := map[string]any{"title": "Issue", "priority": priority}
			if operation == "update_issue" {
				input["key"] = "ENG-1"
			}
			result, err := plugin.HandleOperation(context.Background(), operation, input)
			requireLinearInputFailure(t, result, err)
		}
	}
	assert.Len(t, doer.bodies, beforeInvalid)
	for _, value := range []any{1, int8(1), int64(1), uint(1), float64(1)} {
		result, err := plugin.HandleOperation(context.Background(), "search", map[string]any{"query": "Repair", "max_results": value})
		requireLinearSuccess(t, result, err)
	}
	for _, operation := range []string{"create_issue", "update_issue"} {
		for _, priority := range []string{"low", "medium", "high", "urgent"} {
			input := map[string]any{"title": "Issue", "priority": priority}
			if operation == "update_issue" {
				input["key"] = "ENG-1"
			}
			result, err := plugin.HandleOperation(context.Background(), operation, input)
			requireLinearSuccess(t, result, err)
			variables := linearVariables(t, linearPayload(t, doer, len(doer.bodies)-1))
			assert.Equal(t, float64(linearPriority(priority)), variables["input"].(map[string]any)["priority"])
		}
	}

	require.NoError(t, plugin.Shutdown(context.Background()))
	require.NoError(t, plugin.Shutdown(context.Background()))
	require.NotEmpty(t, doer.requests)
	assert.Equal(t, "linear-api-key-canary", doer.requests[len(doer.requests)-1].Header.Get("Authorization"))
	assert.Empty(t, logs.String())
	assertLinearPluginFailureContracts(t)
	for _, secret := range []string{"linear-api-key-canary", "input-canary", "diagnostic-canary", linearEndpoint, "query", "variables"} {
		assert.NotContains(t, logs.String(), secret)
	}
}

func TestLinearPluginProviderOperations(t *testing.T) {
	doer := linearPluginDoer(t)
	plugin := initializedLinearPlugin(t, doer, "DEFAULT")
	assert.Equal(t, []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search", "create_project", "move_to_project"}, plugin.Operations())

	result, err := plugin.HandleOperation(context.Background(), "create_project", map[string]any{"name": "Roadmap", "team": "EXPLICIT"})
	data := requireLinearSuccess(t, result, err)
	assert.Equal(t, map[string]any{"id": "project-id", "name": "Roadmap"}, data)
	assertLinearTeamLookup(t, doer, "EXPLICIT")
	result, err = plugin.HandleOperation(context.Background(), "create_project", map[string]any{"name": "Roadmap"})
	data = requireLinearSuccess(t, result, err)
	assert.Equal(t, map[string]any{"id": "project-id", "name": "Roadmap"}, data)
	assertLinearTeamLookup(t, doer, "DEFAULT")
	result, err = plugin.HandleOperation(context.Background(), "create_issue", map[string]any{"title": "Explicit team issue", "team": "EXPLICIT"})
	requireLinearSuccess(t, result, err)
	assertLinearTeamLookup(t, doer, "EXPLICIT")
	result, err = plugin.HandleOperation(context.Background(), "create_issue", map[string]any{"title": "Default team issue"})
	requireLinearSuccess(t, result, err)
	assertLinearTeamLookup(t, doer, "DEFAULT")
	result, err = plugin.HandleOperation(context.Background(), "move_to_project", map[string]any{"key": "ENG-1", "project_id": "project-id"})
	data = requireLinearSuccess(t, result, err)
	assert.Equal(t, map[string]any{"id": "issue-id", "key": "ENG-1"}, data)

	beforeInvalid := len(doer.bodies)
	for _, tc := range []struct {
		name  string
		input map[string]any
	}{
		{"get_issue", map[string]any{}},
		{"move_to_project", map[string]any{"key": "ENG-1"}},
		{"create_project", map[string]any{"name": "Roadmap", "team": " "}},
	} {
		result, err := plugin.HandleOperation(context.Background(), tc.name, tc.input)
		requireLinearInputFailure(t, result, err)
	}
	assert.Len(t, doer.bodies, beforeInvalid)

	withoutTeam := initializedLinearPlugin(t, linearPluginDoer(t), "")
	result, err = withoutTeam.HandleOperation(context.Background(), "create_project", map[string]any{"name": "Roadmap"})
	requireLinearInputFailure(t, result, err)

	unresolvedTeamDoer := &linearTestDoer{do: func(_ *http.Request, payload map[string]any) (*http.Response, error) {
		query, ok := payload["query"].(string)
		require.True(t, ok)
		if strings.Contains(query, "teams(") {
			return linearResponse(http.StatusOK, `{"data":{"teams":{"nodes":[]}}}`), nil
		}
		t.Fatal("unresolved team must not issue a mutation")
		return nil, errors.New("unreachable request")
	}}
	unresolvedTeam := initializedLinearPlugin(t, unresolvedTeamDoer, "DEFAULT")
	result, err = unresolvedTeam.HandleOperation(context.Background(), "create_issue", map[string]any{"title": "No team", "team": "UNKNOWN"})
	requireLinearInputFailure(t, result, err)
	assert.Len(t, unresolvedTeamDoer.bodies, 1, "only the team lookup may run")

	malformedProjectDoer := &linearTestDoer{do: func(_ *http.Request, payload map[string]any) (*http.Response, error) {
		query, ok := payload["query"].(string)
		require.True(t, ok)
		if strings.Contains(query, "teams(") {
			return linearResponse(http.StatusOK, `{"data":{"teams":{"nodes":[{"id":"team-id","key":"ENG"}]}}}`), nil
		}
		if strings.Contains(query, "projectCreate") {
			return linearResponse(http.StatusOK, `{"data":{"projectCreate":{"success":true,"project":null}}}`), nil
		}
		t.Fatalf("unexpected Linear operation: %s", query)
		return nil, errors.New("unreachable request")
	}}
	malformedProject := initializedLinearPlugin(t, malformedProjectDoer, "DEFAULT")
	result, err = malformedProject.HandleOperation(context.Background(), "create_project", map[string]any{"name": "Roadmap"})
	require.Nil(t, result)
	require.Error(t, err)
	assert.EqualError(t, err, "linear operation failed")
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.Len(t, malformedProjectDoer.bodies, 2, "team lookup and project mutation must both execute")

	unknown, err := plugin.HandleOperation(context.Background(), "missing", map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("unknown linear operation"), unknown)
}

func TestLinearOperationSchemas(t *testing.T) {
	plugin := newLinearPlugin(nil)
	for _, expected := range expectedLinearOperationSchemas() {
		name := expected.name
		meta, ok := plugin.GetOperationSchema(name)
		require.True(t, ok)
		assert.Equal(t, expected.meta.Description, meta.Description)
		assert.Equal(t, expected.meta.Inputs, meta.Inputs)
		assert.Equal(t, expected.meta.Outputs, meta.Outputs)
		assert.True(t, meta.MetadataAvailable)
		assert.True(t, meta.ExamplesAvailable)
		require.NotEmpty(t, meta.Examples)
		for _, example := range meta.Examples {
			assertLinearSchemaExample(t, name, meta.Inputs, example)
		}
	}
	unknown, ok := plugin.GetOperationSchema("unknown")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, unknown)
}

type linearExpectedOperationSchema struct {
	name string
	meta sdk.OperationMeta
}

func expectedLinearOperationSchemas() []linearExpectedOperationSchema {
	input := func(name, description string, required bool) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: sdk.InputTypeString, Required: required, Description: description}
	}
	array := func(name, description string) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: sdk.InputTypeArray, Description: description}
	}
	output := func(names ...string) []sdk.OutputMeta {
		outputs := make([]sdk.OutputMeta, len(names))
		for index, name := range names {
			outputs[index] = sdk.OutputMeta{Name: name, Type: sdk.InputTypeString}
		}
		return outputs
	}
	identity := []sdk.InputMeta{input("id", "Provider issue identifier.", false), input("key", "Human-readable issue key.", false)}
	return []linearExpectedOperationSchema{
		{"get_issue", sdk.OperationMeta{Description: "Get a tracker issue by ID or key.", Inputs: identity, Outputs: output("id", "key", "title", "status", "description", "assignee", "url")}},
		{"create_issue", sdk.OperationMeta{Description: "Create an issue in the configured tracker backend.", Inputs: []sdk.InputMeta{input("project", "Project identifier.", false), input("team", "Team identifier.", false), input("type", "Issue type.", false), input("title", "Issue title.", true), input("description", "Issue description.", false), input("priority", "Issue priority.", false), input("assignee", "Issue assignee.", false), array("labels", "Issue labels.")}, Outputs: output("id", "key", "url")}},
		{"update_issue", sdk.OperationMeta{Description: "Update an issue in the configured tracker backend.", Inputs: append(identity, input("title", "Issue title.", false), input("description", "Issue description.", false), input("priority", "Issue priority.", false), input("assignee", "Issue assignee.", false), input("state", "Issue state.", false), array("labels", "Issue labels.")), Outputs: output("id", "key")}},
		{"transition", sdk.OperationMeta{Description: "Apply a transition to a tracker issue.", Inputs: append(identity, input("transition", "Transition to apply.", true)), Outputs: output("id", "key", "status")}},
		{"add_comment", sdk.OperationMeta{Description: "Add a comment to a tracker issue.", Inputs: append(identity, input("body", "Comment body.", true)), Outputs: output("comment_id")}},
		{"search", sdk.OperationMeta{Description: "Search issues in the configured tracker backend.", Inputs: []sdk.InputMeta{input("query", "Search query.", true), input("project", "Project identifier.", false), input("team", "Team identifier.", false), input("state", "Issue state.", false), {Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}}, Outputs: []sdk.OutputMeta{{Name: "issues", Type: sdk.InputTypeArray, Description: "Matching tracker issues."}, {Name: "total", Type: sdk.InputTypeInteger, Description: "Total matching issues."}}}},
		{"create_project", sdk.OperationMeta{Description: "Create a Linear project.", Inputs: []sdk.InputMeta{input("name", "Project name.", true), input("team", "Team identifier.", false)}, Outputs: output("id", "name")}},
		{"move_to_project", sdk.OperationMeta{Description: "Move a Linear issue to a project.", Inputs: append(identity, input("project_id", "Project identifier.", true)), Outputs: output("id", "key")}},
	}
}

func assertLinearPluginFailureContracts(t *testing.T) {
	t.Helper()
	tests := []struct {
		name string
		body string
		err  error
		want *sdk.OperationResult
	}{
		{"provider_rejected", `{"data":{"commentCreate":{"success":false}}}`, nil, sdk.NewErrorResult("linear operation rejected")},
		{"graphql", `{"data":{},"errors":[{"message":"diagnostic-canary"}]}`, nil, nil},
		{"malformed", `{`, nil, nil},
		{"oversized", `{"data":{}}` + strings.Repeat(" ", linearMaxBodyBytes), nil, nil},
		{"transport", "", errors.New("transport diagnostic-canary"), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return linearResponse(http.StatusOK, tc.body), nil
			}}
			plugin := initializedLinearPlugin(t, doer, "ENG")
			result, err := plugin.HandleOperation(context.Background(), "add_comment", map[string]any{"key": "ENG-1", "body": "input-canary"})
			if tc.want != nil {
				require.NoError(t, err)
				assert.Equal(t, tc.want, result)
			} else {
				assert.Nil(t, result)
				require.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.EqualError(t, err, "linear operation failed")
				assert.NotContains(t, err.Error(), "canary")
			}
			assert.Len(t, doer.bodies, 1, "mutations must not retry")
		})
	}

	uninitialized := newLinearPlugin(linearPluginDoer(t))
	result, err := uninitialized.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "ENG-1"})
	assert.Nil(t, result)
	require.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.EqualError(t, err, "linear operation failed")
	for _, tc := range []struct {
		ctx    context.Context
		target error
	}{
		{canceledContext(), context.Canceled}, {expiredContext(), context.DeadlineExceeded},
	} {
		result, err = uninitialized.HandleOperation(tc.ctx, "get_issue", map[string]any{"key": "ENG-1"})
		assert.Nil(t, result)
		require.ErrorIs(t, err, tc.target)
		assert.EqualError(t, err, "linear operation interrupted")
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func expiredContext() context.Context {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	return ctx
}

func linearPayload(t *testing.T, doer *linearTestDoer, index int) map[string]any {
	t.Helper()
	doer.mu.Lock()
	defer doer.mu.Unlock()
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(doer.bodies[index]), &payload))
	return payload
}

func assertLinearTeamLookup(t *testing.T, doer *linearTestDoer, want string) {
	t.Helper()
	for index := len(doer.bodies) - 1; index >= 0; index-- {
		payload := linearPayload(t, doer, index)
		if strings.Contains(payload["query"].(string), "teams(") {
			assert.Equal(t, want, linearVariables(t, payload)["key"])
			return
		}
	}
	t.Fatal("team lookup request not found")
}

func sortedLinearKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func assertLinearSchemaExample(t *testing.T, name string, inputs []sdk.InputMeta, example map[string]any) {
	t.Helper()
	byName := make(map[string]*sdk.InputMeta, len(inputs))
	for index := range inputs {
		input := &inputs[index]
		byName[input.Name] = input
		if input.Required {
			assert.Contains(t, example, input.Name)
		}
	}
	for key, value := range example {
		input, ok := byName[key]
		require.True(t, ok)
		switch input.Type {
		case sdk.InputTypeString:
			assert.IsType(t, "", value)
		case sdk.InputTypeInteger:
			_, ok := linearPositiveInteger(value)
			assert.True(t, ok)
		case sdk.InputTypeArray:
			assert.IsType(t, []any{}, value)
		}
		encoded := strings.ToLower(fmt.Sprint(value))
		assert.NotContains(t, encoded, "secret")
		assert.NotContains(t, encoded, "token")
		assert.NotContains(t, encoded, "password")
	}
	for _, identifier := range []string{"id", "key", "project", "project_id", "assignee"} {
		if value := linearOptionalString(example, identifier); value != "" {
			assert.Contains(t, strings.ToLower(value), "example", "%s example must use a placeholder identifier", identifier)
		}
	}
	if name == "get_issue" || name == "update_issue" || name == "transition" || name == "add_comment" || name == "move_to_project" {
		assert.True(t, linearOptionalString(example, "id") != "" || linearOptionalString(example, "key") != "", name)
	}
}

func TestLinearCreateMapsTrackerReferencesToGraphQLIDs(t *testing.T) {
	doer := linearPluginDoer(t)
	plugin := initializedLinearPlugin(t, doer, "ENG")
	result, err := plugin.HandleOperation(t.Context(), "create_issue", map[string]any{"title": "Map", "labels": []any{"label-id"}, "assignee": "user-id", "project": "project-id"})
	requireLinearSuccess(t, result, err)
	assert.Equal(t, map[string]any{"teamId": "team-id", "title": "Map", "labelIds": []any{"label-id"}, "assigneeId": "user-id", "projectId": "project-id"}, linearVariables(t, lastLinearPayload(t, doer))["input"])
}

func TestLinearMalformedTeamResponseFailsBeforeMutation(t *testing.T) {
	doer := &linearTestDoer{do: func(_ *http.Request, _ map[string]any) (*http.Response, error) {
		return linearResponse(http.StatusOK, `{"data":{"teams":{"nodes":[{}]}}}`), nil
	}}
	plugin := initializedLinearPlugin(t, doer, "ENG")
	result, err := plugin.HandleOperation(t.Context(), "create_project", map[string]any{"name": "Roadmap"})
	require.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.Nil(t, result)
	assert.Len(t, doer.requests, 1)
}

func TestLinearCreateIssueExampleWithoutDefaultTeam(t *testing.T) {
	plugin := initializedLinearPlugin(t, linearPluginDoer(t), "")
	meta, ok := plugin.GetOperationSchema("create_issue")
	require.True(t, ok)
	require.NotEmpty(t, meta.Examples)
	for _, example := range meta.Examples {
		result, err := plugin.HandleOperation(t.Context(), "create_issue", example)
		requireLinearSuccess(t, result, err)
	}
}
