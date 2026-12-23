//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type jiraFunctionalRequest struct {
	Method string
	Path   string
	Query  string
	Body   map[string]any
}

type jiraFunctionalServer struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	requests []jiraFunctionalRequest
}

func newJiraFunctionalServer(t *testing.T, deployment string) *jiraFunctionalServer {
	t.Helper()
	fixture := &jiraFunctionalServer{t: t}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body := make(map[string]any)
		if request.Body != nil {
			data, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			if len(data) != 0 {
				require.NoError(t, json.Unmarshal(data, &body))
			}
		}
		fixture.mu.Lock()
		fixture.requests = append(fixture.requests, jiraFunctionalRequest{
			Method: request.Method,
			Path:   request.URL.Path,
			Query:  request.URL.RawQuery,
			Body:   body,
		})
		fixture.mu.Unlock()

		writer.Header().Set("Content-Type", "application/json")
		prefix := "/rest/api/3"
		if deployment != "Cloud" {
			prefix = "/rest/api/2"
		}
		switch request.Method + " " + request.URL.Path {
		case "GET /rest/api/2/serverInfo":
			_, _ = fmt.Fprintf(writer, `{"deploymentType":%q}`, deployment)
		case "GET " + prefix + "/issue/OPS-1":
			_, _ = io.WriteString(writer, `{"id":"101","key":"OPS-1","fields":{"summary":"Existing issue","status":{"name":"Open"},"description":null,"assignee":null}}`)
		case "POST " + prefix + "/issue":
			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(writer, `{"id":"102","key":"OPS-2"}`)
		case "PUT " + prefix + "/issue/OPS-1":
			writer.WriteHeader(http.StatusNoContent)
		case "GET " + prefix + "/issue/OPS-1/transitions":
			_, _ = io.WriteString(writer, `{"transitions":[{"id":"31","name":"Finish","to":{"name":"Done"}}]}`)
		case "POST " + prefix + "/issue/OPS-1/transitions":
			writer.WriteHeader(http.StatusNoContent)
		case "POST " + prefix + "/issue/OPS-1/comment":
			writer.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(writer, `{"id":"comment-77"}`)
		case "POST " + prefix + "/issueLink":
			writer.WriteHeader(http.StatusCreated)
		case "POST " + prefix + "/search/jql", "POST " + prefix + "/search":
			_, _ = io.WriteString(writer, `{"issues":[{"id":"101","key":"OPS-1","fields":{"summary":"Existing issue","status":{"name":"Open"},"description":null,"assignee":null}}],"total":1}`)
		default:
			t.Errorf("unexpected Jira request %s %s", request.Method, request.URL.String())
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(writer, `{"error":"unexpected request"}`)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (s *jiraFunctionalServer) snapshot() []jiraFunctionalRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	requests := make([]jiraFunctionalRequest, len(s.requests))
	copy(requests, s.requests)
	return requests
}

func (s *jiraFunctionalServer) requireRequest(t *testing.T, method, path string) jiraFunctionalRequest {
	t.Helper()
	for _, request := range s.snapshot() {
		if request.Method == method && request.Path == path {
			return request
		}
	}
	require.FailNow(t, "Jira request not observed", "%s %s", method, path)
	return jiraFunctionalRequest{}
}

func buildTrackerFunctionalBinary(t *testing.T, plugin string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "awf-plugin-"+plugin)
	command := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/"+plugin)
	command.Dir = filepath.Join("..", "..")
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

func prepareJiraFunctionalFixture(t *testing.T, serverURL string) (*delegationFixture, string) {
	t.Helper()
	trackerBinary := buildTrackerFunctionalBinary(t, "tracker")
	jiraBinary := buildTrackerFunctionalBinary(t, "tracker-jira")
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role:         delegationFixtureRoleTracker,
			binaryPath:   trackerBinary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
		},
		{
			role:         delegationFixtureRoleTrackerFake,
			binaryPath:   jiraBinary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker-jira", "plugin.yaml"),
		},
		{role: delegationFixtureRoleCaller},
	})
	storage := fixture.newStorage("jira-functional")
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTracker: {Enabled: true, Config: map[string]any{"backend": "jira"}},
		delegationFixtureRoleTrackerFake: {Enabled: true, Config: map[string]any{
			"base_url":        serverURL,
			"email":           "jira-agent@example.test",
			"api_token":       "jira-functional-token",
			"default_project": "OPS",
		}},
		delegationFixtureRoleCaller: {Enabled: true},
	})
	return fixture, storage
}

func requireJiraCapture(t *testing.T, result delegationCommandResult) delegationFixtureRecord {
	t.Helper()
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	return requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventCapture
	})
}

// requireJiraWorkflowResponses reads the state persisted by the public root
// command. Unlike caller.capture interpolation, these are the native adapter
// response maps exposed to subsequent workflow steps.
func requireJiraWorkflowResponses(t *testing.T, storagePath, message string, stepNames ...string) map[string]map[string]any {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	workflowIDs, err := stateStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, workflowIDs, 1)
	state, err := stateStore.Load(t.Context(), workflowIDs[0])
	require.NoError(t, err)
	require.NotNil(t, state)

	responses := make(map[string]map[string]any, len(stepNames))
	for _, stepName := range stepNames {
		step, found := state.GetStepState(stepName)
		require.True(t, found, "persisted workflow state is missing step %q", stepName)
		responses[stepName] = step.Response
		assert.Equal(t, message, step.Response["output"])
		delete(responses[stepName], "output")
	}
	return responses
}

func TestWorkflowJiraAdapterExecutesCommonOperations(t *testing.T) {
	provider := newJiraFunctionalServer(t, "Cloud")
	fixture, storage := prepareJiraFunctionalFixture(t, provider.server.URL)
	const workflowName = "jira-common-operations"
	fixture.writeWorkflow(workflowName, `name: jira-common-operations
version: "1.0.0"
states:
  initial: get
  get:
    type: operation
    operation: tracker.get_issue
    inputs: {key: OPS-1}
    on_success: create
  create:
    type: operation
    operation: tracker.create_issue
    inputs: {title: Created issue, description: Workflow description}
    on_success: update
  update:
    type: operation
    operation: tracker.update_issue
    inputs: {key: OPS-1, title: Updated issue}
    on_success: transition
  transition:
    type: operation
    operation: tracker.transition
    inputs: {key: OPS-1, transition: Done}
    on_success: comment
  comment:
    type: operation
    operation: tracker.add_comment
    inputs: {key: OPS-1, body: Workflow comment}
    on_success: search
  search:
    type: operation
    operation: tracker.search
    inputs: {query: Existing, project: OPS, state: Open, max_results: 1}
    on_success: capture
  capture:
    type: operation
    operation: caller.capture
    inputs:
      get_id: "{{states.get.Response.id}}"
      get_key: "{{states.get.Response.key}}"
      get_title: "{{states.get.Response.title}}"
      get_status: "{{states.get.Response.status}}"
      get_description: "{{states.get.Response.description}}"
      get_assignee: "{{states.get.Response.assignee}}"
      get_url: "{{states.get.Response.url}}"
      create_id: "{{states.create.Response.id}}"
      create_key: "{{states.create.Response.key}}"
      create_url: "{{states.create.Response.url}}"
      update_id: "{{states.update.Response.id}}"
      update_key: "{{states.update.Response.key}}"
      transition_id: "{{states.transition.Response.id}}"
      transition_key: "{{states.transition.Response.key}}"
      transition_status: "{{states.transition.Response.status}}"
      comment_id: "{{states.comment.Response.comment_id}}"
      search_total: "{{states.search.Response.total}}"
      search_issues: "{{states.search.Response.issues}}"
    on_success: done
  done: {type: terminal, status: success}
`)

	result := fixture.execute(t.Context(), storage, workflowName, nil)
	capture := requireJiraCapture(t, result)
	responses := requireJiraWorkflowResponses(t, storage, "tracker operation completed", "get", "create", "update", "transition", "comment", "search")
	assert.Equal(t, map[string]any{
		"id": "101", "key": "OPS-1", "title": "Existing issue", "status": "Open",
		"description": "", "assignee": "", "url": provider.server.URL + "/browse/OPS-1",
	}, responses["get"])
	assert.Equal(t, map[string]any{
		"id": "102", "key": "OPS-2", "url": provider.server.URL + "/browse/OPS-2",
	}, responses["create"])
	assert.Equal(t, map[string]any{"id": "101", "key": "OPS-1"}, responses["update"])
	assert.Equal(t, map[string]any{"id": "101", "key": "OPS-1", "status": "Done"}, responses["transition"])
	assert.Equal(t, map[string]any{"comment_id": "comment-77"}, responses["comment"])
	assert.Equal(t, map[string]any{
		"total": float64(1),
		"issues": []any{map[string]any{
			"id": "101", "key": "OPS-1", "title": "Existing issue", "status": "Open",
			"description": "", "assignee": "", "url": provider.server.URL + "/browse/OPS-1",
		}},
	}, responses["search"])
	assert.Equal(t, map[string]any{
		"get_id": "101", "get_key": "OPS-1", "get_title": "Existing issue", "get_status": "Open",
		"get_description": "", "get_assignee": "", "get_url": provider.server.URL + "/browse/OPS-1",
		"create_id": "102", "create_key": "OPS-2", "create_url": provider.server.URL + "/browse/OPS-2",
		"update_id": "101", "update_key": "OPS-1",
		"transition_id": "101", "transition_key": "OPS-1", "transition_status": "Done",
		"comment_id": "comment-77", "search_total": "1",
		"search_issues": "[map[assignee: description: id:101 key:OPS-1 status:Open title:Existing issue url:" + provider.server.URL + "/browse/OPS-1]]",
	}, capture.Inputs)

	prefix := "/rest/api/3"
	provider.requireRequest(t, http.MethodGet, prefix+"/issue/OPS-1")
	create := provider.requireRequest(t, http.MethodPost, prefix+"/issue")
	assert.Equal(t, "Created issue", create.Body["fields"].(map[string]any)["summary"])
	update := provider.requireRequest(t, http.MethodPut, prefix+"/issue/OPS-1")
	assert.JSONEq(t, `{"fields":{"summary":"Updated issue"}}`, jiraBodyJSON(t, update))
	transition := provider.requireRequest(t, http.MethodPost, prefix+"/issue/OPS-1/transitions")
	assert.JSONEq(t, `{"transition":{"id":"31"}}`, jiraBodyJSON(t, transition))
	comment := provider.requireRequest(t, http.MethodPost, prefix+"/issue/OPS-1/comment")
	assert.JSONEq(t, `{"body":{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":"Workflow comment"}]}]}}`, jiraBodyJSON(t, comment))
	search := provider.requireRequest(t, http.MethodPost, prefix+"/search/jql")
	assert.Equal(t, `text ~ "Existing" AND project = "OPS" AND status = "Open"`, search.Body["jql"])
	assertJiraFunctionalConfidentiality(t, fixture.paths.Root, result, "jira-functional-token", "Workflow description", search.Body["jql"].(string))
}

func jiraBodyJSON(t *testing.T, request jiraFunctionalRequest) string {
	t.Helper()
	data, err := json.Marshal(request.Body)
	require.NoError(t, err)
	return string(data)
}

func TestWorkflowJiraAdapterExecutesProviderOperations(t *testing.T) {
	provider := newJiraFunctionalServer(t, "Cloud")
	fixture, storage := prepareJiraFunctionalFixture(t, provider.server.URL)
	const workflowName = "jira-provider-operations"
	const jql = `project = "OPS" AND text ~ "provider-jql-canary"`
	fixture.writeWorkflow(workflowName, `name: jira-provider-operations
version: "1.0.0"
states:
  initial: search
  search:
    type: operation
    operation: tracker-jira.jql_search
    inputs: {jql: 'project = "OPS" AND text ~ "provider-jql-canary"', max_results: 1}
    on_success: link
  link:
    type: operation
    operation: tracker-jira.link_issues
    inputs: {inward_key: OPS-1, outward_key: OPS-2, link_type: Blocks}
    on_success: capture
  capture:
    type: operation
    operation: caller.capture
    inputs:
      total: "{{states.search.Response.total}}"
      issues: "{{states.search.Response.issues}}"
      linked: "{{states.link.Response.linked}}"
    on_success: done
  done: {type: terminal, status: success}
`)

	result := fixture.execute(t.Context(), storage, workflowName, nil)
	capture := requireJiraCapture(t, result)
	responses := requireJiraWorkflowResponses(t, storage, "jira operation completed", "search", "link")
	assert.Equal(t, map[string]any{"linked": true}, responses["link"])
	assert.Equal(t, map[string]any{"total": float64(1), "issues": []any{map[string]any{
		"id": "101", "key": "OPS-1", "title": "Existing issue", "status": "Open", "description": "", "assignee": "", "url": provider.server.URL + "/browse/OPS-1",
	}}}, responses["search"])
	assert.Equal(t, "1", capture.Inputs["total"])
	assert.Equal(t, "true", capture.Inputs["linked"])
	assert.Contains(t, capture.Inputs["issues"], "key:OPS-1")
	search := provider.requireRequest(t, http.MethodPost, "/rest/api/3/search/jql")
	assert.Equal(t, jql, search.Body["jql"])
	link := provider.requireRequest(t, http.MethodPost, "/rest/api/3/issueLink")
	assert.Equal(t, map[string]any{"name": "Blocks"}, link.Body["type"])
	assert.Equal(t, map[string]any{"key": "OPS-1"}, link.Body["inwardIssue"])
	assert.Equal(t, map[string]any{"key": "OPS-2"}, link.Body["outwardIssue"])
	assertJiraFunctionalConfidentiality(t, fixture.paths.Root, result, "jira-functional-token", jql)
}

func TestWorkflowJiraAdapterSelectsDetectedAPI(t *testing.T) {
	for _, test := range []struct {
		name       string
		deployment string
		prefix     string
	}{
		{name: "cloud", deployment: "Cloud", prefix: "/rest/api/3"},
		{name: "server", deployment: "Server", prefix: "/rest/api/2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := newJiraFunctionalServer(t, test.deployment)
			fixture, storage := prepareJiraFunctionalFixture(t, provider.server.URL)
			const workflowName = "jira-detected-api"
			fixture.writeWorkflow(workflowName, `name: jira-detected-api
version: "1.0.0"
states:
  initial: create
  create:
    type: operation
    operation: tracker.create_issue
    inputs: {title: API detection}
    on_success: done
  done: {type: terminal, status: success}
`)
			result := fixture.execute(t.Context(), storage, workflowName, nil)
			require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
			requests := provider.snapshot()
			require.GreaterOrEqual(t, len(requests), 2)
			assert.Equal(t, "/rest/api/2/serverInfo", requests[0].Path)
			provider.requireRequest(t, http.MethodPost, test.prefix+"/issue")
		})
	}
}

func TestWorkflowJiraAdapterRedactsProviderFailure(t *testing.T) {
	const responseCanary = "jira-provider-response-secret"
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/serverInfo") {
			_, _ = io.WriteString(writer, `{"deploymentType":"Cloud"}`)
			return
		}
		assert.Equal(t, "/url-canary/rest/api/3/search/jql", request.URL.Path)
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, responseCanary)
	}))
	t.Cleanup(provider.Close)
	fixture, storage := prepareJiraFunctionalFixture(t, provider.URL+"/url-canary")
	const workflowName = "jira-redacted-failure"
	const inputCanary = "jira-request-input-secret"
	fixture.writeWorkflow(workflowName, `name: jira-redacted-failure
version: "1.0.0"
states:
  initial: search
  search:
    type: operation
    operation: tracker-jira.jql_search
    inputs: {jql: 'text ~ "jira-request-input-secret"'}
    on_success: done
  done: {type: terminal, status: success}
`)

	result := fixture.execute(t.Context(), storage, workflowName, nil)
	require.Error(t, result.Err)
	diagnostic := result.Err.Error() + "\n" + result.Stdout + "\n" + result.Stderr
	assert.Contains(t, diagnostic, "jira operation failed")
	for _, secret := range []string{"jira-functional-token", inputCanary, responseCanary, "url-canary", provider.URL} {
		assert.NotContains(t, diagnostic, secret)
	}
	assertJiraFunctionalConfidentiality(t, fixture.paths.Root, result,
		"jira-functional-token", inputCanary, responseCanary, "url-canary", provider.URL)
}

func TestWorkflowJiraAdapterPropagatesCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	var startedOnce sync.Once
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/rest/api/2/serverInfo" {
			_, _ = io.WriteString(writer, `{"deploymentType":"Cloud"}`)
			return
		}
		assert.Equal(t, "/rest/api/3/issue/OPS-1", request.URL.Path)
		startedOnce.Do(func() { close(requestStarted) })
		<-request.Context().Done()
		close(requestCanceled)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(provider.Close)
	fixture, storage := prepareJiraFunctionalFixture(t, provider.URL)
	const workflowName = "jira-cancellation"
	fixture.writeWorkflow(workflowName, `name: jira-cancellation
version: "1.0.0"
states:
  initial: get
  get:
    type: operation
    operation: tracker-jira.get_issue
    inputs: {key: OPS-1}
    on_success: done
  done: {type: terminal, status: success}
`)

	wait, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(wait)
	defer provider.CloseClientConnections()
	defer cancel()
	command := fixture.executeAsync(ctx, storage, workflowName, nil)
	select {
	case <-command.done:
		require.FailNow(t, "workflow ended before the Jira request")
	case <-requestStarted:
	case <-wait.Done():
		require.FailNow(t, "Jira request did not start before the test deadline")
	}
	cancel()
	result := command.wait()
	select {
	case <-requestCanceled:
	case <-wait.Done():
		require.FailNow(t, "Jira server did not observe request cancellation")
	}
	require.Error(t, result.Err)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Contains(t, result.Err.Error()+result.Stdout+result.Stderr, "context canceled")
	fixture.assertPluginShutdowns()
}

func assertJiraFunctionalConfidentiality(
	t *testing.T,
	root string,
	result delegationCommandResult,
	canaries ...string,
) {
	t.Helper()
	diagnostic := result.Stdout + "\n" + result.Stderr
	for _, canary := range canaries {
		assert.NotContains(t, diagnostic, canary)
	}
	require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		if !info.Mode().IsRegular() || (!strings.Contains(path, string(filepath.Separator)+"logs"+string(filepath.Separator)) && filepath.Ext(path) != ".log") {
			return nil
		}
		data, readErr := os.ReadFile(filepath.Clean(path)) //nolint:gosec // paths are rooted in the test-owned temporary directory
		if readErr != nil {
			return readErr
		}
		for _, canary := range canaries {
			assert.NotContains(t, string(data), canary, path)
		}
		return nil
	}))
}
