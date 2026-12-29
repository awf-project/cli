package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type jiraTestDoer struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	do       func(*http.Request, string) (*http.Response, error)
}

func (d *jiraTestDoer) Do(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.requests = append(d.requests, req.Clone(req.Context()))
	d.bodies = append(d.bodies, string(body))
	d.mu.Unlock()
	return d.do(req, string(body))
}

func jiraResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func jiraJSONBody(t *testing.T, body string) map[string]any {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &decoded))
	return decoded
}

func assertJiraJSONEqual(t *testing.T, want, got any) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(gotJSON))
}

func TestJiraClientRequests(t *testing.T) {
	doer := &jiraTestDoer{}
	doer.do = func(req *http.Request, body string) (*http.Response, error) {
		_, hasDeadline := req.Context().Deadline()
		assert.False(t, hasDeadline, "client must not add a request deadline")
		user, token, ok := req.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "agent@example.test", user)
		assert.Equal(t, "test-token", token)

		switch req.Method + " " + req.URL.EscapedPath() {
		case "GET /root/rest/api/2/serverInfo":
			return jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`), nil
		case "GET /root/rest/api/3/issue/OPS-1":
			assert.Equal(t, "summary,status,description,assignee", req.URL.Query().Get("fields"))
			return jiraResponse(http.StatusOK, `{"id":"1","key":"OPS-1","fields":{"summary":"one","status":{"name":"Open"},"description":"body"}}`), nil
		case "GET /root/rest/api/3/issue/OPS%20key%2F%3F%23":
			return jiraResponse(http.StatusOK, `{"id":"3","key":"OPS key/?#","fields":{"summary":"escaped","status":{"name":"Open"}}}`), nil
		case "POST /root/rest/api/3/issue":
			fields := jiraJSONBody(t, body)["fields"].(map[string]any)
			if fields["summary"] == "without priority" {
				assert.NotContains(t, fields, "priority")
			} else {
				assert.Contains(t, []string{"Low", "Medium", "High", "Highest"}, fields["priority"].(map[string]any)["name"])
			}
			return jiraResponse(http.StatusCreated, `{"id":"2","key":"OPS-2"}`), nil
		case "PUT /root/rest/api/3/issue/OPS-2":
			fields := jiraJSONBody(t, body)["fields"].(map[string]any)
			assert.NotContains(t, fields, "priority")
			return jiraResponse(http.StatusNoContent, ""), nil
		case "GET /root/rest/api/3/issue/OPS-2":
			return jiraResponse(http.StatusOK, `{"id":"2","key":"OPS-2"}`), nil
		case "GET /root/rest/api/3/issue/OPS-2/transitions":
			assert.Equal(t, "transitions.fields", req.URL.Query().Get("expand"))
			return jiraResponse(http.StatusOK, `{"transitions":[{"id":"31","name":"Finish","to":{"name":"Completed"},"fields":{"resolution":{}}}]}`), nil
		case "POST /root/rest/api/3/issue/OPS-2/transitions":
			payload := jiraJSONBody(t, body)
			assert.Equal(t, map[string]any{"id": "31"}, payload["transition"])
			assert.Equal(t, map[string]any{"resolution": map[string]any{"name": "Done"}}, payload["fields"])
			return jiraResponse(http.StatusNoContent, ""), nil
		case "POST /root/rest/api/3/issue/OPS-2/comment":
			assertJiraJSONEqual(t, jiraADF("comment body"), jiraJSONBody(t, body)["body"])
			return jiraResponse(http.StatusCreated, `{"id":"77"}`), nil
		case "POST /root/rest/api/3/issueLink":
			payload := jiraJSONBody(t, body)
			assert.Equal(t, map[string]any{"name": "Blocks"}, payload["type"])
			assert.Equal(t, map[string]any{"key": "OPS-1"}, payload["inwardIssue"])
			assert.Equal(t, map[string]any{"key": "OPS-2"}, payload["outwardIssue"])
			return jiraResponse(http.StatusCreated, ""), nil
		case "POST /root/rest/api/3/search/jql":
			payload := jiraJSONBody(t, body)
			assert.Equal(t, float64(2), payload["maxResults"])
			if strings.Contains(payload["jql"].(string), "project") {
				assert.Equal(t, `text ~ "alpha\\+beta\\\\path \\\"quoted\\\"" AND project = "OPS-A\"\\project" AND status = "QA - Ready\"\\status"`, payload["jql"])
			} else {
				assert.Equal(t, `assignee = currentUser()`, payload["jql"], "jql_search must pass raw JQL unchanged")
			}
			return jiraResponse(http.StatusOK, `{"issues":[{"id":"1","key":"OPS-1","fields":{"summary":"one","status":{"name":"Open"}}}],"nextPageToken":""}`), nil
		default:
			t.Fatalf("unexpected Jira request %s %s: %s", req.Method, req.URL.String(), body)
			return jiraResponse(http.StatusInternalServerError, ""), errors.New("unreachable test request")
		}
	}

	client := newJiraClient(jiraConfig{baseURL: " https://jira.example.test/root/// ", email: "agent@example.test", apiToken: "test-token"}, doer)
	issue, err := client.getIssue(context.Background(), "OPS-1")
	require.NoError(t, err)
	assert.Equal(t, "OPS-1", issue["key"])
	escaped, err := client.getIssue(context.Background(), "OPS key/?#")
	require.NoError(t, err)
	assert.Equal(t, "OPS key/?#", escaped["key"])
	requestsBeforeTraversal := len(doer.requests)
	traversal, err := client.getIssue(context.Background(), "../private")
	assert.Nil(t, traversal)
	assert.Error(t, err)
	assert.Equal(t, requestsBeforeTraversal, len(doer.requests), "traversal must fail before I/O")

	created, err := client.createIssue(context.Background(), map[string]any{"summary": "without priority"})
	require.NoError(t, err)
	assert.Equal(t, "OPS-2", created["key"])
	for input, want := range map[string]string{"low": "Low", "medium": "Medium", "high": "High", "urgent": "Highest"} {
		_, err = client.createIssue(context.Background(), map[string]any{"summary": input, "priority": input})
		require.NoError(t, err)
		require.NotEmpty(t, doer.bodies)
		last := jiraJSONBody(t, doer.bodies[len(doer.bodies)-1])
		assert.Equal(t, want, last["fields"].(map[string]any)["priority"].(map[string]any)["name"])
	}

	updated, err := client.updateIssue(context.Background(), "OPS-2", map[string]any{"summary": "updated"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"id": "2", "key": "OPS-2"}, updated)
	_, err = client.transition(context.Background(), "OPS-2", "Completed", preferTransitionName, map[string]any{"resolution": map[string]any{"name": "Done"}})
	require.NoError(t, err)
	comment, err := client.addComment(context.Background(), "OPS-2", "comment body")
	require.NoError(t, err)
	assert.Equal(t, "77", comment["comment_id"])
	linked, err := client.linkIssues(context.Background(), "OPS-1", "OPS-2", "Blocks")
	require.NoError(t, err)
	assert.True(t, linked)
	result, err := client.search(context.Background(), `alpha+beta\path "quoted"`, `OPS-A"\project`, `QA - Ready"\status`, 2)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Total)
	result, err = client.jqlSearch(context.Background(), `assignee = currentUser()`, 2)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Total)

	require.Len(t, doer.requests, 17)
	assert.Equal(t, "/root/rest/api/2/serverInfo", doer.requests[0].URL.EscapedPath())

	assertJiraTransitionResolution(t)
	assertJiraSearchPaginationAndBounds(t)
}

func assertJiraTransitionResolution(t *testing.T) {
	t.Helper()
	const byName = `{"id":"41","name":"Done","to":{"name":"Closed"}}`
	const byStatus = `{"id":"42","name":"Review","to":{"name":"Done"}}`
	const nameFirst = `{"transitions":[` + byName + "," + byStatus + `]}`
	const statusFirst = `{"transitions":[` + byStatus + "," + byName + `]}`
	tests := []struct {
		name             string
		requested        string
		updateState      bool
		transitions      string
		wantTransitionID string
		wantErr          error
	}{
		{name: "transition prefers name first", requested: "Done", transitions: nameFirst, wantTransitionID: "41"},
		{name: "transition prefers name last", requested: "Done", transitions: statusFirst, wantTransitionID: "41"},
		{name: "state prefers destination first", requested: "Done", transitions: statusFirst, updateState: true, wantTransitionID: "42"},
		{name: "state prefers destination last", requested: "Done", transitions: nameFirst, updateState: true, wantTransitionID: "42"},
		{
			name:             "matches transition name",
			requested:        "Finish",
			transitions:      `{"transitions":[{"id":"31","name":"Finish","to":{"name":"Completed"}}]}`,
			wantTransitionID: "31",
		},
		{
			name:             "matches target status",
			requested:        "Completed",
			transitions:      `{"transitions":[{"id":"32","name":"Finish","to":{"name":"Completed"}}]}`,
			wantTransitionID: "32",
		},
		{
			name:        "no matching transition prevents mutation",
			requested:   "Completed",
			transitions: `{"transitions":[{"id":"33","name":"Start","to":{"name":"In Progress"}}]}`,
			wantErr:     errJiraProviderRejected,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transitionPosts := 0
			doer := &jiraTestDoer{do: func(req *http.Request, body string) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /rest/api/2/serverInfo":
					return jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`), nil
				case "GET /rest/api/3/issue/OPS-2":
					return jiraResponse(http.StatusOK, `{"id":"2","key":"OPS-2"}`), nil
				case "GET /rest/api/3/issue/OPS-2/transitions":
					return jiraResponse(http.StatusOK, tt.transitions), nil
				case "POST /rest/api/3/issue/OPS-2/transitions":
					transitionPosts++
					assert.Equal(t, map[string]any{"id": tt.wantTransitionID}, jiraJSONBody(t, body)["transition"])
					return jiraResponse(http.StatusNoContent, ""), nil
				default:
					t.Fatalf("unexpected Jira request %s %s", req.Method, req.URL.Path)
					return jiraResponse(http.StatusInternalServerError, ""), errors.New("unreachable test request")
				}
			}}

			client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
			operation, field := "transition", "transition"
			if tt.updateState {
				operation, field = "update_issue", "state"
			}
			got, err := executeJiraOperation(context.Background(), client, "", operation, map[string]any{"key": "OPS-2", field: tt.requested})
			if tt.wantErr != nil {
				assert.Zero(t, got)
				require.ErrorIs(t, err, tt.wantErr)
				assert.Zero(t, transitionPosts)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, transitionPosts)
		})
	}
}

type jiraSearchPaginationCase struct {
	firstPage  string
	name       string
	deployment string
	maxResults int
	wantPath   string
	wantStarts []float64
	wantTokens []string
	wantTotal  int
}

func assertJiraSearchPaginationAndBounds(t *testing.T) {
	t.Helper()
	t.Run("search pagination and bounds", func(t *testing.T) {
		tests := []jiraSearchPaginationCase{
			{
				name: "cloud follows token after empty page", deployment: "Cloud", maxResults: 3,
				firstPage: `{"issues":[],"nextPageToken":"next"}`,
				wantPath:  "/rest/api/3/search/jql", wantTokens: []string{"", "next"}, wantTotal: 2,
			},
			{
				name: "server stops on empty page", deployment: "Server", maxResults: 3,
				firstPage: `{"issues":[],"total":4}`,
				wantPath:  "/rest/api/2/search", wantStarts: []float64{0}, wantTotal: 0,
			},
			{name: "cloud token pagination stops at bound", deployment: "Cloud", maxResults: 3, wantPath: "/rest/api/3/search/jql", wantTokens: []string{"", "next"}, wantTotal: 3},
			{name: "server offset pagination stops at bound", deployment: "Server", maxResults: 3, wantPath: "/rest/api/2/search", wantStarts: []float64{0, 2}, wantTotal: 3},
			{name: "default bound is fifty", deployment: "Cloud", maxResults: 0, wantPath: "/rest/api/3/search/jql", wantTokens: []string{""}, wantTotal: 2},
		}

		for i := range tests {
			t.Run(tests[i].name, func(t *testing.T) {
				assertJiraSearchPaginationCase(t, tests[i])
			})
		}

		for _, maxResults := range []int{-1, 0} {
			t.Run("jql search rejects non-positive bound", func(t *testing.T) {
				assertJiraInvalidJQLBound(t, maxResults)
			})
		}
	})
}

func assertJiraInvalidJQLBound(t *testing.T, maxResults int) {
	t.Helper()
	doer := &jiraTestDoer{do: func(*http.Request, string) (*http.Response, error) {
		t.Fatal("invalid bound must fail before I/O")
		return jiraResponse(http.StatusInternalServerError, ""), errors.New("unreachable test request")
	}}
	client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
	got, err := client.jqlSearch(context.Background(), "project = OPS", maxResults)
	assert.Equal(t, jiraSearchResult{}, got)
	assert.Error(t, err)
}

func assertJiraSearchPaginationCase(t *testing.T, tt jiraSearchPaginationCase) {
	t.Helper()
	pages := 0
	doer := &jiraTestDoer{do: func(req *http.Request, body string) (*http.Response, error) {
		if req.URL.Path == "/rest/api/2/serverInfo" {
			return jiraResponse(http.StatusOK, `{"deploymentType":"`+tt.deployment+`"}`), nil
		}
		assert.Equal(t, tt.wantPath, req.URL.Path)
		payload := jiraJSONBody(t, body)
		wantMax := tt.maxResults
		if wantMax == 0 {
			wantMax = 50
		}
		assert.Equal(t, float64(wantMax), payload["maxResults"])
		assertJiraSearchCursor(t, tt, pages, payload)
		pages++
		return jiraSearchPage(tt, pages)
	}}

	client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
	got, err := client.search(context.Background(), "term", "", "", tt.maxResults)
	require.NoError(t, err)
	assert.Len(t, got.Issues, tt.wantTotal)
	assert.Equal(t, tt.wantTotal, got.Total, "total counts returned issues, not provider total")
	if len(tt.wantTokens) > 0 && tt.maxResults != 0 {
		assert.Equal(t, 2, pages)
	}
}

func assertJiraSearchCursor(t *testing.T, tt jiraSearchPaginationCase, page int, payload map[string]any) {
	t.Helper()
	if len(tt.wantTokens) > 0 {
		if page == 0 {
			assert.NotContains(t, payload, "nextPageToken")
		} else {
			assert.Equal(t, tt.wantTokens[page], payload["nextPageToken"])
		}
		return
	}
	assert.Equal(t, tt.wantStarts[page], payload["startAt"])
}

func jiraSearchPage(tt jiraSearchPaginationCase, page int) (*http.Response, error) {
	if page == 1 && tt.firstPage != "" {
		return jiraResponse(http.StatusOK, tt.firstPage), nil
	}
	if page == 1 && tt.maxResults != 0 {
		if tt.deployment == "Cloud" {
			return jiraResponse(http.StatusOK, `{"issues":[{"id":"1","key":"OPS-1","fields":{"summary":"one"}},{"id":"2","key":"OPS-2","fields":{"summary":"two"}}],"nextPageToken":"next"}`), nil
		}
		return jiraResponse(http.StatusOK, `{"issues":[{"id":"1","key":"OPS-1","fields":{"summary":"one"}},{"id":"2","key":"OPS-2","fields":{"summary":"two"}}],"total":4}`), nil
	}
	return jiraResponse(http.StatusOK, `{"issues":[{"id":"3","key":"OPS-3","fields":{"summary":"three"}},{"id":"4","key":"OPS-4","fields":{"summary":"four"}}],"nextPageToken":""}`), nil
}

func TestJiraClientSelectsDetectedAPI(t *testing.T) {
	tests := []struct {
		deployment string
		prefix     string
		wantBody   any
	}{
		{deployment: "Cloud", prefix: "/rest/api/3", wantBody: jiraADF("description")},
		{deployment: "Server", prefix: "/rest/api/2", wantBody: "description"},
		{deployment: "Data Center", prefix: "/rest/api/2", wantBody: "description"},
	}

	for _, tt := range tests {
		t.Run(tt.deployment, func(t *testing.T) {
			mutations := 0
			doer := &jiraTestDoer{}
			doer.do = func(req *http.Request, body string) (*http.Response, error) {
				if req.URL.Path == "/rest/api/2/serverInfo" {
					return jiraResponse(http.StatusOK, `{"deploymentType":"`+tt.deployment+`"}`), nil
				}
				mutations++
				assert.Equal(t, tt.prefix+"/issue", req.URL.Path)
				assertJiraJSONEqual(t, tt.wantBody, jiraJSONBody(t, body)["fields"].(map[string]any)["description"])
				return jiraResponse(http.StatusCreated, `{"id":"1","key":"OPS-1"}`), nil
			}

			client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
			_, err := client.createIssue(context.Background(), map[string]any{"summary": "title", "description": "description"})
			require.NoError(t, err)
			assert.Equal(t, 1, mutations)
		})
	}
}

func TestJiraClientRejectsUnknownAPI(t *testing.T) {
	tests := []struct {
		name    string
		result  *http.Response
		doErr   error
		wantErr error
	}{
		{name: "transport", doErr: errors.New("provider diagnostic canary"), wantErr: errJiraDiscovery},
		{name: "non-2xx", result: jiraResponse(http.StatusBadGateway, "provider diagnostic canary"), wantErr: errJiraDiscovery},
		{name: "malformed", result: jiraResponse(http.StatusOK, "{"), wantErr: errJiraMalformedResponse},
		{name: "incomplete", result: jiraResponse(http.StatusOK, `{}`), wantErr: errJiraMalformedResponse},
		{name: "truncated", result: jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`+strings.Repeat(" ", int(jiraMaxBodyBytes))), wantErr: errJiraResponseTooLarge},
		{name: "unsupported", result: jiraResponse(http.StatusOK, `{"deploymentType":"Space"}`), wantErr: errJiraUnsupportedDeployment},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mutations := 0
			doer := &jiraTestDoer{}
			doer.do = func(req *http.Request, _ string) (*http.Response, error) {
				if req.Method != http.MethodGet {
					mutations++
				}
				return tt.result, tt.doErr
			}
			client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
			got, err := client.createIssue(context.Background(), map[string]any{"summary": "secret issue text"})
			assert.Nil(t, got)
			require.Error(t, err)
			assert.ErrorIs(t, err, tt.wantErr)
			assert.EqualError(t, err, "jira adapter request failed")
			assert.Zero(t, mutations)
		})
	}
}

func TestJiraClientFailures(t *testing.T) {
	t.Run("invalid configuration", func(t *testing.T) {
		tests := []jiraConfig{
			{baseURL: "", email: "email", apiToken: "token"},
			{baseURL: "https://jira.example.test", email: " ", apiToken: "token"},
			{baseURL: "https://jira.example.test", email: "email", apiToken: "\t"},
		}
		for _, config := range tests {
			client := newJiraClient(config, &jiraTestDoer{do: func(*http.Request, string) (*http.Response, error) {
				t.Fatal("invalid configuration must fail before I/O")
				return jiraResponse(http.StatusInternalServerError, ""), errors.New("unreachable test request")
			}})
			got, err := client.getIssue(context.Background(), "OPS-1")
			assert.Nil(t, got)
			require.Error(t, err)
			assert.ErrorIs(t, err, errJiraInvalidConfig)
			assert.EqualError(t, err, "jira adapter request failed")
		}
	})

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{name: "provider rejection", status: http.StatusUnprocessableEntity, body: `{"errorMessages":["provider diagnostic canary"]}`, wantErr: errJiraProviderRejected},
		{name: "invalid JSON", status: http.StatusOK, body: "{", wantErr: errJiraMalformedResponse},
		{name: "incomplete envelope", status: http.StatusOK, body: `{}`, wantErr: errJiraMalformedResponse},
		{name: "oversized response", status: http.StatusOK, body: `{"id":"1","key":"OPS-1"}` + strings.Repeat(" ", int(jiraMaxBodyBytes)), wantErr: errJiraResponseTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doer := &jiraTestDoer{}
			doer.do = func(req *http.Request, _ string) (*http.Response, error) {
				if req.URL.Path == "/rest/api/2/serverInfo" {
					return jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`), nil
				}
				return jiraResponse(tt.status, tt.body), nil
			}
			var logs bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(oldWriter) })

			client := newJiraClient(jiraConfig{baseURL: "https://secret-jira.example.test", email: "secret-email", apiToken: "secret-token"}, doer)
			got, err := client.jqlSearch(context.Background(), "secret-jql", 10)
			assert.Equal(t, jiraSearchResult{}, got)
			require.Error(t, err)
			assert.ErrorIs(t, err, tt.wantErr)
			assert.EqualError(t, err, "jira adapter request failed")
			for _, secret := range []string{"secret-jira", "secret-email", "secret-token", "secret-jql", "provider diagnostic canary", tt.body} {
				if secret != "" {
					assert.NotContains(t, err.Error(), secret)
					assert.NotContains(t, logs.String(), secret)
				}
			}
		})
	}

	t.Run("operation failure taxonomy and confidentiality", func(t *testing.T) {
		failures := []struct {
			name    string
			status  int
			doErr   error
			wantErr error
		}{
			{name: "transport", doErr: errors.New("provider diagnostic canary"), wantErr: errJiraTransport},
			{name: "unauthorized", status: http.StatusUnauthorized, wantErr: errJiraTransport},
			{name: "forbidden", status: http.StatusForbidden, wantErr: errJiraTransport},
			{name: "rate limited", status: http.StatusTooManyRequests, wantErr: errJiraTransport},
			{name: "redirect", status: http.StatusFound, wantErr: errJiraTransport},
			{name: "server error", status: http.StatusInternalServerError, wantErr: errJiraTransport},
			{name: "unexpected status", status: http.StatusTeapot, wantErr: errJiraTransport},
			{name: "validation", status: http.StatusBadRequest, wantErr: errJiraProviderRejected},
			{name: "conflict", status: http.StatusConflict, wantErr: errJiraProviderRejected},
			{name: "unprocessable", status: http.StatusUnprocessableEntity, wantErr: errJiraProviderRejected},
		}
		operations := []struct {
			name string
			call func(*jiraClient) (any, error)
		}{
			{name: "create", call: func(c *jiraClient) (any, error) {
				return c.createIssue(context.Background(), map[string]any{"summary": "secret issue text"})
			}},
			{name: "update", call: func(c *jiraClient) (any, error) {
				return c.updateIssue(context.Background(), "OPS-1", map[string]any{"description": "secret request body"})
			}},
			{name: "comment", call: func(c *jiraClient) (any, error) {
				return c.addComment(context.Background(), "OPS-1", "secret comment text")
			}},
			{name: "link", call: func(c *jiraClient) (any, error) {
				return c.linkIssues(context.Background(), "OPS-1", "OPS-2", "secret link type")
			}},
		}

		for _, failure := range failures {
			for _, operation := range operations {
				t.Run(failure.name+"/"+operation.name, func(t *testing.T) {
					operationCalls := 0
					doer := &jiraTestDoer{do: func(req *http.Request, _ string) (*http.Response, error) {
						if req.URL.Path == "/rest/api/2/serverInfo" {
							return jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`), nil
						}
						operationCalls++
						response := jiraResponse(failure.status, "provider diagnostic canary")
						response.Header.Set("Location", "https://secret-email:secret-token@redirect.example.test")
						return response, failure.doErr
					}}
					var logs bytes.Buffer
					oldWriter := log.Writer()
					log.SetOutput(&logs)
					t.Cleanup(func() { log.SetOutput(oldWriter) })

					client := newJiraClient(jiraConfig{baseURL: "https://secret-jira.example.test", email: "secret-email", apiToken: "secret-token"}, doer)
					got, err := operation.call(client)
					assert.Zero(t, got)
					require.Error(t, err)
					assert.ErrorIs(t, err, failure.wantErr)
					assert.EqualError(t, err, "jira adapter request failed")
					assert.Equal(t, 1, operationCalls, "mutations must not be retried or redirected")
					for _, secret := range []string{"secret-jira", "secret-email", "secret-token", "secret issue text", "secret request body", "secret comment text", "secret link type", "provider diagnostic canary"} {
						assert.NotContains(t, err.Error(), secret)
						assert.NotContains(t, logs.String(), secret)
					}
				})
			}
		}
	})

	assertJiraDefaultTransportRejectsRedirect(t)

	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		doer := &jiraTestDoer{do: func(req *http.Request, _ string) (*http.Response, error) {
			return nil, req.Context().Err()
		}}
		client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
		got, err := client.getIssue(ctx, "OPS-1")
		assert.Nil(t, got)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func assertJiraDefaultTransportRejectsRedirect(t *testing.T) {
	t.Helper()
	targetRequests := make(chan *http.Request, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		targetRequests <- req
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)

	redirects := 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/rest/api/2/serverInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"deploymentType":"Cloud"}`))
		case "/rest/api/3/issue":
			redirects++
			location := strings.Replace(target.URL, "http://", "http://secret-email:secret-token@", 1)
			http.Redirect(w, req, location, http.StatusFound)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(source.Close)

	client := newJiraClient(jiraConfig{baseURL: source.URL, email: "agent@example.test", apiToken: "test-token"}, nil)
	got, err := client.createIssue(context.Background(), map[string]any{"summary": "redirect must not be followed"})
	assert.Zero(t, got)
	require.ErrorIs(t, err, errJiraTransport)
	assert.Equal(t, 1, redirects, "the default transport must reach the redirect response")
	select {
	case request := <-targetRequests:
		t.Fatalf("credential-bearing redirect reached target: %s %s", request.Method, request.URL.String())
	default:
	}
}

func TestJiraDiscoveryWaiterCanCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		doer := &jiraTestDoer{do: func(_ *http.Request, _ string) (*http.Response, error) {
			close(started)
			<-release
			return jiraResponse(http.StatusOK, `{"deploymentType":"Cloud"}`), nil
		}}
		client := newJiraClient(jiraConfig{baseURL: "https://jira.example.test", email: "e", apiToken: "t"}, doer)
		first := make(chan error, 1)
		go func() { first <- client.discover(context.Background()) }()
		<-started
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		second := make(chan error, 1)
		go func() { second <- client.discover(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-second:
			assert.ErrorIs(t, err, context.Canceled)
		default:
			t.Error("discovery waiter did not return before the first request completed")
		}
		close(release)
		require.NoError(t, <-first)
		require.NoError(t, client.discover(context.Background()))
		assert.Len(t, doer.requests, 1)
	})
}
