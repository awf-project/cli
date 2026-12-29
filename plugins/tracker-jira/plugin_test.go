package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	_ sdk.Plugin                  = (*jiraPlugin)(nil)
	_ sdk.OperationProvider       = (*jiraPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*jiraPlugin)(nil)
)

type jiraPluginServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	bodies   []map[string]any
}

func newJiraPluginServer(t *testing.T) *jiraPluginServer {
	t.Helper()
	fixture := &jiraPluginServer{}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fixture.mu.Lock()
		fixture.requests = append(fixture.requests, request.Clone(request.Context()))
		body := map[string]any{}
		if request.Body != nil {
			data, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			if len(data) > 0 {
				require.NoError(t, json.Unmarshal(data, &body))
			}
		}
		fixture.bodies = append(fixture.bodies, body)
		fixture.mu.Unlock()

		writer.Header().Set("Content-Type", "application/json")
		switch request.Method + " " + request.URL.Path {
		case "GET /rest/api/2/serverInfo":
			_, _ = io.WriteString(writer, `{"deploymentType":"Cloud"}`)
		case "GET /rest/api/3/issue/OPS-1":
			_, _ = io.WriteString(writer, `{"id":"1","key":"OPS-1","fields":{"summary":"Issue one","status":{"name":"Open"}}}`)
		case "POST /rest/api/3/issue":
			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(writer, `{"id":"2","key":"OPS-2"}`)
		case "PUT /rest/api/3/issue/OPS-1":
			writer.WriteHeader(http.StatusNoContent)
		case "GET /rest/api/3/issue/OPS-1/transitions":
			_, _ = io.WriteString(writer, `{"transitions":[{"id":"31","name":"Finish","to":{"name":"Done"},"hasScreen":true,"fields":{"summary":{},"priority":{},"description":{}}}]}`)
		case "POST /rest/api/3/issue/OPS-1/transitions":
			writer.WriteHeader(http.StatusNoContent)
		case "POST /rest/api/3/issue/OPS-1/comment":
			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(writer, `{"id":"77"}`)
		case "POST /rest/api/3/issueLink":
			writer.WriteHeader(http.StatusCreated)
		case "POST /rest/api/3/search/jql":
			if body["nextPageToken"] == "page-two" {
				_, _ = io.WriteString(writer, `{"issues":[{"id":"2","key":"OPS-2","fields":{"summary":"Two","status":{"name":"Done"}}}],"nextPageToken":""}`)
				return
			}
			_, _ = io.WriteString(writer, `{"issues":[{"id":"1","key":"OPS-1","fields":{"summary":"One","status":{"name":"Open"}}}],"nextPageToken":"page-two"}`)
		default:
			t.Errorf("unexpected Jira request %s %s", request.Method, request.URL.String())
			writer.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (s *jiraPluginServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *jiraPluginServer) lastBody(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.bodies)
	return s.bodies[len(s.bodies)-1]
}

func newJiraPluginForTest() *jiraPlugin {
	return &jiraPlugin{BasePlugin: sdk.BasePlugin{PluginName: "tracker-jira", PluginVersion: "1.0.0"}}
}

func jiraPluginConfig(baseURL string) map[string]any {
	return map[string]any{
		"base_url":  baseURL,
		"email":     "agent@example.test",
		"api_token": "placeholder-token",
	}
}

func requireJiraSuccess(t *testing.T, result *sdk.OperationResult, err error) map[string]any {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, "jira operation completed", result.Output)
	assert.Empty(t, result.Error)
	return result.Data
}

func requireJiraInputFailure(t *testing.T, result *sdk.OperationResult, err error) {
	t.Helper()
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("invalid jira operation input"), result)
}

func TestJiraPluginCommonOperations(t *testing.T) {
	fixture := newJiraPluginServer(t)
	plugin := newJiraPluginForTest()
	assert.Equal(t, "tracker-jira", plugin.Name())
	assert.Equal(t, "1.0.0", plugin.Version())

	var logs bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	invalidConfigs := []map[string]any{
		{"base_url": fixture.server.URL, "api_token": "token"},
		{"base_url": fixture.server.URL, "email": "e", "api_token": "token", "auth_mode": "auto"},
		{"base_url": "http://jira.example.test", "email": "e", "api_token": "token"},
		{"base_url": "http://jira.example.test", "auth_mode": "bearer", "api_token": "token"},
		nil,
		{"base_url": fixture.server.URL, "email": "agent@example.test"},
		{"base_url": " ", "email": "agent@example.test", "api_token": "token"},
		{"base_url": fixture.server.URL, "email": 7, "api_token": "token"},
		{"base_url": fixture.server.URL, "email": "agent@example.test", "api_token": "token", "default_project": 7},
	}
	for _, config := range invalidConfigs {
		err := plugin.Init(context.Background(), config)
		require.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.EqualError(t, err, "invalid jira configuration")
	}

	config := jiraPluginConfig(fixture.server.URL)
	config["default_project"] = "DEFAULT"
	require.NoError(t, plugin.Init(context.Background(), config))

	tests := []struct {
		name   string
		input  map[string]any
		fields []string
	}{
		{"get_issue", map[string]any{"key": "OPS-1"}, []string{"id", "key", "title", "status", "description", "assignee", "url"}},
		{"create_issue", map[string]any{"title": "Created"}, []string{"id", "key", "url"}},
		{"update_issue", map[string]any{"key": "OPS-1", "title": "Updated"}, []string{"id", "key"}},
		{"transition", map[string]any{"key": "OPS-1", "transition": "Done"}, []string{"id", "key", "status"}},
		{"add_comment", map[string]any{"key": "OPS-1", "body": "Comment"}, []string{"comment_id"}},
		{"search", map[string]any{"query": "Issue", "max_results": 1}, []string{"issues", "total"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := plugin.HandleOperation(context.Background(), tt.name, tt.input)
			data := requireJiraSuccess(t, result, err)
			if tt.name != "search" {
				assertJiraOutputFields(t, data, tt.fields)
			}
			if tt.name == "get_issue" {
				assert.Equal(t, "", data["description"])
				assert.Equal(t, "", data["assignee"])
			}
		})
	}
	// Omission is a semantic default, not merely an accepted input.
	searchRequest := fixture.lastBody(t)
	assert.Equal(t, float64(1), searchRequest["maxResults"])
	result, err := plugin.HandleOperation(context.Background(), "search", map[string]any{"query": "Issue"})
	searchData := requireJiraSuccess(t, result, err)
	assertJiraSearchData(t, searchData, 2)
	assert.Equal(t, float64(50), fixture.lastBody(t)["maxResults"])

	beforeInvalid := fixture.count()
	for _, maxResults := range []any{0, -1, float64(-2), 1.5, nil, "2", true} {
		result, err := plugin.HandleOperation(context.Background(), "search", map[string]any{"query": "Issue", "max_results": maxResults})
		requireJiraInputFailure(t, result, err)
	}
	for _, operation := range []string{"create_issue", "update_issue"} {
		for _, priority := range []any{nil, "", "HIGH", "critical", 1} {
			input := map[string]any{"title": "Created", "priority": priority}
			if operation == "update_issue" {
				input["key"] = "OPS-1"
			}
			result, err := plugin.HandleOperation(context.Background(), operation, input)
			requireJiraInputFailure(t, result, err)
		}
	}
	assert.Equal(t, beforeInvalid, fixture.count())

	for _, maxResults := range []any{1, int8(1), int64(1), uint(1), float64(1)} {
		_, err := plugin.HandleOperation(context.Background(), "search", map[string]any{"query": "Issue", "max_results": maxResults})
		require.NoError(t, err)
	}
	for _, operation := range []string{"create_issue", "update_issue"} {
		for _, priority := range []string{"low", "medium", "high", "urgent"} {
			input := map[string]any{"title": priority, "priority": priority}
			if operation == "update_issue" {
				input["key"] = "OPS-1"
			}
			result, err := plugin.HandleOperation(context.Background(), operation, input)
			requireJiraSuccess(t, result, err)
			wantPriority := map[string]string{"low": "Low", "medium": "Medium", "high": "High", "urgent": "Highest"}[priority]
			assert.Equal(t, map[string]any{"name": wantPriority}, fixture.lastBody(t)["fields"].(map[string]any)["priority"])
		}
	}

	replacement := newJiraPluginServer(t)
	replacementConfig := jiraPluginConfig(replacement.server.URL)
	require.NoError(t, plugin.Init(context.Background(), replacementConfig))
	beforeOld := fixture.count()
	result, err = plugin.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "OPS-1"})
	requireJiraSuccess(t, result, err)
	assert.Equal(t, beforeOld, fixture.count())
	assert.NotZero(t, replacement.count())
	require.NoError(t, plugin.Shutdown(context.Background()))
	require.NoError(t, plugin.Shutdown(context.Background()))
	assert.NotContains(t, logs.String(), fixture.server.URL)
	assert.NotContains(t, logs.String(), "agent@example.test")
	assert.NotContains(t, logs.String(), "placeholder-token")
}

func TestJiraPluginProviderOperations(t *testing.T) {
	fixture := newJiraPluginServer(t)
	plugin := newJiraPluginForTest()
	var logs bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	config := jiraPluginConfig(fixture.server.URL)
	config["default_project"] = "DEFAULT"
	require.NoError(t, plugin.Init(context.Background(), config))
	assert.Equal(t, []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search", "jql_search", "link_issues"}, plugin.Operations())

	result, err := plugin.HandleOperation(context.Background(), "jql_search", map[string]any{
		"jql":         "project = JQL-log-canary",
		"max_results": float64(2),
	})
	data := requireJiraSuccess(t, result, err)
	assertJiraSearchData(t, data, 2)

	result, err = plugin.HandleOperation(context.Background(), "jql_search", map[string]any{"jql": "project = JQL-log-canary"})
	data = requireJiraSuccess(t, result, err)
	assertJiraSearchData(t, data, 2)
	assert.Equal(t, float64(50), fixture.lastBody(t)["maxResults"])

	result, err = plugin.HandleOperation(context.Background(), "link_issues", map[string]any{
		"inward_key": "OPS-1", "outward_key": "OPS-2", "link_type": "Blocks",
	})
	data = requireJiraSuccess(t, result, err)
	assert.Equal(t, true, data["linked"])
	assert.Equal(t, map[string]any{
		"type":         map[string]any{"name": "Blocks"},
		"inwardIssue":  map[string]any{"key": "OPS-1"},
		"outwardIssue": map[string]any{"key": "OPS-2"},
	}, fixture.lastBody(t))

	result, err = plugin.HandleOperation(context.Background(), "create_issue", map[string]any{"title": "Default project"})
	requireJiraSuccess(t, result, err)
	assert.Equal(t, "DEFAULT", fixture.lastBody(t)["fields"].(map[string]any)["project"].(map[string]any)["key"])
	result, err = plugin.HandleOperation(context.Background(), "create_issue", map[string]any{"title": "Explicit project", "project": "EXPLICIT"})
	requireJiraSuccess(t, result, err)
	assert.Equal(t, "EXPLICIT", fixture.lastBody(t)["fields"].(map[string]any)["project"].(map[string]any)["key"])

	beforeCombined := fixture.count()
	result, err = plugin.HandleOperation(context.Background(), "update_issue", map[string]any{"key": "OPS-1", "title": "Combined update", "state": "Done", "priority": "urgent", "description": "Fix"})
	requireJiraSuccess(t, result, err)
	assert.Equal(t, beforeCombined+3, fixture.count(), "transition lookup, issue lookup and a single write")
	combined := fixture.lastBody(t)
	assert.Equal(t, map[string]any{"id": "31"}, combined["transition"])
	assert.Equal(t, "Combined update", combined["fields"].(map[string]any)["summary"])
	fields := combined["fields"].(map[string]any)
	assert.Equal(t, map[string]any{"name": "Highest"}, fields["priority"])
	encoded, marshalErr := json.Marshal(fields["description"])
	require.NoError(t, marshalErr)
	assert.JSONEq(t, `{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Fix"}]}]}`, string(encoded))

	beforeInvalid := fixture.count()
	invalid := []struct {
		operation string
		input     map[string]any
	}{
		{"get_issue", map[string]any{}},
		{"update_issue", map[string]any{"key": "OPS-1", "description": ""}},
		{"link_issues", map[string]any{"inward_key": "OPS-1", "outward_key": "../secret", "link_type": "Blocks"}},
		{"jql_search", map[string]any{"jql": " ", "max_results": 1}},
		{"search", map[string]any{"query": "Issue", "team": "CORE"}},
		{"create_issue", map[string]any{"title": "No project", "project": " "}},
	}
	for _, tt := range invalid {
		result, err := plugin.HandleOperation(context.Background(), tt.operation, tt.input)
		requireJiraInputFailure(t, result, err)
	}
	assert.Equal(t, beforeInvalid, fixture.count())

	for _, maxResults := range []any{0, -1, math.Inf(1), math.NaN(), 1.1, nil, "1", []int{1}} {
		result, err := plugin.HandleOperation(context.Background(), "jql_search", map[string]any{"jql": "project = OPS", "max_results": maxResults})
		requireJiraInputFailure(t, result, err)
	}
	assert.Equal(t, beforeInvalid, fixture.count())

	unknown, err := plugin.HandleOperation(context.Background(), "missing", map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("unknown jira operation"), unknown)

	rejectedServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/serverInfo") {
			_, _ = io.WriteString(writer, `{"deploymentType":"Cloud"}`)
			return
		}
		writer.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(rejectedServer.Close)
	require.NoError(t, plugin.Init(context.Background(), jiraPluginConfig(rejectedServer.URL)))
	rejected, err := plugin.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "OPS-1"})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("jira operation rejected"), rejected)

	transportServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	transportURL := transportServer.URL
	transportServer.Close()
	require.NoError(t, plugin.Init(context.Background(), jiraPluginConfig(transportURL)))
	result, err = plugin.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "OPS-1"})
	assert.Nil(t, result)
	require.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.EqualError(t, err, "jira operation failed")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	result, err = plugin.HandleOperation(canceled, "get_issue", map[string]any{"key": "OPS-1"})
	assert.Nil(t, result)
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualError(t, err, "jira operation interrupted")

	deadline, deadlineCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	deadlineCancel()
	result, err = plugin.HandleOperation(deadline, "get_issue", map[string]any{"key": "OPS-1"})
	assert.Nil(t, result)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualError(t, err, "jira operation interrupted")

	assertJiraPluginFailureTranslation(t)
	for _, secret := range []string{fixture.server.URL, "agent@example.test", "placeholder-token", "JQL-log-canary", "Combined update", "provider-diagnostic-canary"} {
		assert.NotContains(t, logs.String(), secret)
	}
}

func assertJiraPluginFailureTranslation(t *testing.T) {
	t.Helper()
	for _, tt := range []struct {
		name     string
		status   int
		body     string
		business bool
	}{
		{name: "validation", status: http.StatusBadRequest, business: true},
		{name: "missing issue", status: http.StatusNotFound, business: true},
		{name: "conflict", status: http.StatusConflict, business: true},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, business: true},
		{name: "authentication", status: http.StatusUnauthorized},
		{name: "rate_limit", status: http.StatusTooManyRequests},
		{name: "redirect", status: http.StatusFound},
		{name: "server_error", status: http.StatusInternalServerError},
		{name: "unexpected", status: http.StatusTeapot},
		{name: "malformed", status: http.StatusOK, body: "{"},
		{name: "oversized", status: http.StatusOK, body: `{"id":"1","key":"OPS-1","fields":{}}` + strings.Repeat(" ", int(jiraMaxBodyBytes))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			var logs bytes.Buffer
			previousWriter := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previousWriter) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/serverInfo") {
					_, _ = io.WriteString(w, `{"deploymentType":"Cloud"}`)
					return
				}
				requests++
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body+" provider-diagnostic-canary")
			}))
			t.Cleanup(server.Close)
			plugin := newJiraPluginForTest()
			config := jiraPluginConfig(server.URL)
			config["email"] = "log-email-canary"
			config["api_token"] = "log-token-canary"
			require.NoError(t, plugin.Init(context.Background(), config))
			result, err := plugin.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "log-key-canary"})
			assert.Equal(t, 1, requests, "a provider request must not retry")
			if tt.business {
				require.NoError(t, err)
				assert.Equal(t, sdk.NewErrorResult("jira operation rejected"), result)
			} else {
				assert.Nil(t, result)
				require.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.EqualError(t, err, "jira operation failed")
			}
			for _, secret := range []string{server.URL, "log-email-canary", "log-token-canary", "log-key-canary", "provider-diagnostic-canary"} {
				if err != nil {
					assert.NotContains(t, err.Error(), secret)
				}
				assert.NotContains(t, logs.String(), secret)
			}
		})
	}

	// Discovery is infrastructure, not a provider rejection, and fails before an operation request.
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(discovery.Close)
	plugin := newJiraPluginForTest()
	require.NoError(t, plugin.Init(context.Background(), jiraPluginConfig(discovery.URL)))
	result, err := plugin.HandleOperation(context.Background(), "get_issue", map[string]any{"key": "OPS-1"})
	assert.Nil(t, result)
	require.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.EqualError(t, err, "jira operation failed")
}

func assertJiraOutputFields(t *testing.T, data map[string]any, fields []string) {
	t.Helper()
	want := append([]string(nil), fields...)
	sort.Strings(want)
	assert.Equal(t, want, sortedJiraKeys(data))
	for _, field := range fields {
		assert.IsType(t, "", data[field], "output %s must be a string", field)
	}
}

func assertJiraSearchData(t *testing.T, data map[string]any, total int) {
	t.Helper()
	assert.Equal(t, []string{"issues", "total"}, sortedJiraKeys(data))
	assert.Equal(t, total, data["total"])
	issues, ok := data["issues"].([]any)
	require.True(t, ok)
	require.Len(t, issues, total)
	for _, value := range issues {
		issue, ok := value.(map[string]any)
		require.True(t, ok)
		assertJiraOutputFields(t, issue, []string{"assignee", "description", "id", "key", "status", "title", "url"})
		assert.Equal(t, "", issue["description"])
		assert.Equal(t, "", issue["assignee"])
	}
}

func sortedJiraKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestJiraOperationSchemas(t *testing.T) {
	plugin := newJiraPluginForTest()
	backendless := func(inputs ...sdk.InputMeta) []sdk.InputMeta { return inputs }
	identity := func(extra ...sdk.InputMeta) []sdk.InputMeta {
		return append([]sdk.InputMeta{
			{Name: "id", Type: sdk.InputTypeString, Description: "Provider issue identifier."},
			{Name: "key", Type: sdk.InputTypeString, Description: "Human-readable issue key."},
		}, extra...)
	}
	expectedDescriptions := map[string]string{
		"get_issue": "Get a tracker issue by ID or key.", "create_issue": "Create an issue in the configured tracker backend.",
		"update_issue": "Update an issue in the configured tracker backend.", "transition": "Apply a transition to a tracker issue.",
		"add_comment": "Add a comment to a tracker issue.", "search": "Search issues in the configured tracker backend.",
		"jql_search": "Search Jira issues using native JQL.", "link_issues": "Link two Jira issues.",
	}
	expectedInputs := map[string][]sdk.InputMeta{
		"get_issue": identity(),
		"create_issue": backendless(
			sdk.InputMeta{Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."}, sdk.InputMeta{Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."},
			sdk.InputMeta{Name: "type", Type: sdk.InputTypeString, Description: "Issue type."}, sdk.InputMeta{Name: "title", Type: sdk.InputTypeString, Required: true, Description: "Issue title."},
			sdk.InputMeta{Name: "description", Type: sdk.InputTypeString, Description: "Issue description."}, sdk.InputMeta{Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."},
			sdk.InputMeta{Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."}, sdk.InputMeta{Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}),
		"update_issue": identity(
			sdk.InputMeta{Name: "title", Type: sdk.InputTypeString, Description: "Issue title."}, sdk.InputMeta{Name: "description", Type: sdk.InputTypeString, Description: "Issue description."},
			sdk.InputMeta{Name: "priority", Type: sdk.InputTypeString, Description: "Issue priority."}, sdk.InputMeta{Name: "assignee", Type: sdk.InputTypeString, Description: "Issue assignee."},
			sdk.InputMeta{Name: "state", Type: sdk.InputTypeString, Description: "Issue state."}, sdk.InputMeta{Name: "labels", Type: sdk.InputTypeArray, Description: "Issue labels."}),
		"transition":  identity(sdk.InputMeta{Name: "transition", Type: sdk.InputTypeString, Required: true, Description: "Transition to apply."}),
		"add_comment": identity(sdk.InputMeta{Name: "body", Type: sdk.InputTypeString, Required: true, Description: "Comment body."}),
		"search": backendless(
			sdk.InputMeta{Name: "query", Type: sdk.InputTypeString, Required: true, Description: "Search query."}, sdk.InputMeta{Name: "project", Type: sdk.InputTypeString, Description: "Project identifier."},
			sdk.InputMeta{Name: "team", Type: sdk.InputTypeString, Description: "Team identifier."}, sdk.InputMeta{Name: "state", Type: sdk.InputTypeString, Description: "Issue state."},
			sdk.InputMeta{Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}),
		"jql_search":  {{Name: "jql", Type: sdk.InputTypeString, Required: true, Description: "Native Jira JQL query."}, {Name: "max_results", Type: sdk.InputTypeInteger, Description: "Maximum number of results."}},
		"link_issues": {{Name: "inward_key", Type: sdk.InputTypeString, Required: true, Description: "Inward Jira issue key."}, {Name: "outward_key", Type: sdk.InputTypeString, Required: true, Description: "Outward Jira issue key."}, {Name: "link_type", Type: sdk.InputTypeString, Required: true, Description: "Jira issue link type."}},
	}
	expectedOutputs := map[string]map[string]string{
		"get_issue":    {"id": "string", "key": "string", "title": "string", "status": "string", "description": "string", "assignee": "string", "url": "string"},
		"create_issue": {"id": "string", "key": "string", "url": "string"},
		"update_issue": {"id": "string", "key": "string"},
		"transition":   {"id": "string", "key": "string", "status": "string"},
		"add_comment":  {"comment_id": "string"},
		"search":       {"issues": "array", "total": "integer"},
		"jql_search":   {"issues": "array", "total": "integer"},
		"link_issues":  {"linked": "boolean"},
	}
	requiredInputs := map[string][]string{
		"create_issue": {"title"},
		"transition":   {"transition"},
		"add_comment":  {"body"},
		"search":       {"query"},
		"jql_search":   {"jql"},
		"link_issues":  {"inward_key", "outward_key", "link_type"},
	}

	names := []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search", "jql_search", "link_issues"}
	assert.Equal(t, names, plugin.Operations())
	for _, name := range names {
		meta, ok := plugin.GetOperationSchema(name)
		require.True(t, ok, "schema missing for %s", name)
		assert.Equal(t, expectedDescriptions[name], meta.Description)
		assert.Equal(t, expectedInputs[name], meta.Inputs)
		inputs := make(map[string]sdk.InputMeta, len(meta.Inputs))
		for _, input := range meta.Inputs {
			assert.Contains(t, sdk.ValidInputTypes, input.Type)
			inputs[input.Name] = input
		}
		for _, required := range requiredInputs[name] {
			assert.True(t, inputs[required].Required, "%s.%s must be required", name, required)
		}
		if name == "get_issue" || name == "update_issue" || name == "transition" || name == "add_comment" {
			assert.Contains(t, inputs, "id")
			assert.Contains(t, inputs, "key")
		}
		outputs := make(map[string]string, len(meta.Outputs))
		for _, output := range meta.Outputs {
			outputs[output.Name] = output.Type
		}
		assert.Equal(t, expectedOutputs[name], outputs)
		require.NotEmpty(t, meta.Examples, "%s must publish a non-secret example", name)
		for _, example := range meta.Examples {
			for _, required := range requiredInputs[name] {
				assert.Contains(t, example, required, "%s example omits required input %s", name, required)
			}
			for key, value := range example {
				input, exists := inputs[key]
				require.True(t, exists, "%s example contains unknown input %s", name, key)
				assertJiraExampleType(t, input.Type, value)
				text := strings.ToLower(strings.TrimSpace(toJiraText(value)))
				assert.NotContains(t, text, "secret")
				assert.NotContains(t, text, "token")
				assert.NotContains(t, text, "password")
			}
			if name == "get_issue" || name == "update_issue" || name == "transition" || name == "add_comment" {
				id, hasID := example["id"].(string)
				key, hasKey := example["key"].(string)
				assert.True(t, hasID && strings.TrimSpace(id) != "" || hasKey && strings.TrimSpace(key) != "", "%s example needs id or key", name)
			}
		}
	}

	unknown, ok := plugin.GetOperationSchema("unknown")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, unknown)
}

func assertJiraExampleType(t *testing.T, inputType string, value any) {
	t.Helper()
	switch inputType {
	case sdk.InputTypeString:
		assert.IsType(t, "", value)
	case sdk.InputTypeInteger:
		assert.True(t, isJiraExampleInteger(value))
	case sdk.InputTypeBoolean:
		assert.IsType(t, true, value)
	case sdk.InputTypeArray:
		assert.NotNil(t, value)
	case sdk.InputTypeObject:
		assert.IsType(t, map[string]any{}, value)
	}
}

func isJiraExampleInteger(value any) bool {
	switch number := value.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number
	default:
		return false
	}
}

func toJiraText(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestJiraBearerDiscoveryAndRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pat-canary" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/rest/api/2/serverInfo":
			_, _ = io.WriteString(w, `{"deploymentType":"Data Center"}`)
		case "/rest/api/2/issue/OPS-2":
			_, _ = io.WriteString(w, `{"id":"2","key":"OPS-2"}`)
		default:
			http.Error(w, "pat-canary", http.StatusForbidden)
		}
	}))
	defer server.Close()
	plugin := newJiraPluginForTest()
	require.NoError(t, plugin.Init(t.Context(), map[string]any{
		"base_url": server.URL, "auth_mode": "bearer", "api_token": "pat-canary",
	}))
	result, err := plugin.HandleOperation(t.Context(), "get_issue", map[string]any{"key": "OPS-2"})
	assert.Equal(t, "OPS-2", requireJiraSuccess(t, result, err)["key"])
	result, err = plugin.HandleOperation(t.Context(), "get_issue", map[string]any{"key": "OPS-3"})
	require.Nil(t, result)
	require.EqualError(t, err, "jira operation failed")
}

func TestJiraCombinedUpdateRejectsUnsupportedFieldsBeforeWriting(t *testing.T) {
	for name, metadata := range map[string]string{
		"no screen":       `"hasScreen":false`,
		"missing summary": `"hasScreen":true,"fields":{"priority":{}}`,
		"no metadata":     `"hasScreen":true`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /rest/api/2/serverInfo":
					_, _ = io.WriteString(w, `{"deploymentType":"Server"}`)
				case "GET /rest/api/2/issue/OPS-2/transitions":
					assert.Equal(t, "transitions.fields", r.URL.Query().Get("expand"))
					_, _ = io.WriteString(w, `{"transitions":[{"id":"31","name":"Finish","to":{"name":"Done"},`+metadata+`}]}`)
				case "GET /rest/api/2/issue/OPS-2":
					_, _ = io.WriteString(w, `{"id":"2","key":"OPS-2"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			plugin := newJiraPluginForTest()
			require.NoError(t, plugin.Init(t.Context(), jiraPluginConfig(server.URL)))
			result, err := plugin.HandleOperation(t.Context(), "update_issue", map[string]any{"key": "OPS-2", "state": "Done", "title": "new title"})
			require.NoError(t, err)
			assert.Equal(t, sdk.NewErrorResult("jira transition does not allow the requested fields"), result)
		})
	}
}
