package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type linearTestDoer struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	do       func(*http.Request, map[string]any) (*http.Response, error)
}

func (d *linearTestDoer) Do(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.requests = append(d.requests, req.Clone(req.Context()))
	d.bodies = append(d.bodies, string(body))
	d.mu.Unlock()
	return d.do(req, payload)
}

func linearResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func linearVariables(t *testing.T, payload map[string]any) map[string]any {
	t.Helper()
	variables, ok := payload["variables"].(map[string]any)
	require.True(t, ok)
	return variables
}

func assertLinearValuesAreVariables(t *testing.T, query string, value any) {
	t.Helper()
	switch typed := value.(type) {
	case string:
		assert.NotContains(t, query, typed, "GraphQL values must be sent as variables")
	case map[string]any:
		for _, nested := range typed {
			assertLinearValuesAreVariables(t, query, nested)
		}
	case []any:
		for _, nested := range typed {
			assertLinearValuesAreVariables(t, query, nested)
		}
	}
}

func assertLinearFailureRedacted(t *testing.T, err error, logs string, canaries []string) {
	t.Helper()
	for _, canary := range canaries {
		if canary == "" {
			continue
		}
		assert.NotContains(t, err.Error(), canary)
		assert.NotContains(t, logs, canary)
	}
}

func TestLinearClientRequests(t *testing.T) {
	doer := &linearTestDoer{}
	doer.do = func(req *http.Request, payload map[string]any) (*http.Response, error) {
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, linearEndpoint, req.URL.String())
		assert.Equal(t, "linear-secret-key", req.Header.Get("Authorization"))
		assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
		_, hasDeadline := req.Context().Deadline()
		assert.False(t, hasDeadline, "client must not add an execution deadline")
		query, ok := payload["query"].(string)
		require.True(t, ok)
		variables := linearVariables(t, payload)
		for _, value := range variables {
			assertLinearValuesAreVariables(t, query, value)
		}

		switch {
		case strings.Contains(query, "issueCreate"):
			return linearResponse(http.StatusOK, `{"data":{"issueCreate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.app/ENG-1","state":{"name":"Todo"}}}}}`), nil
		case strings.Contains(query, "issueUpdate"):
			return linearResponse(http.StatusOK, `{"data":{"issueUpdate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.app/ENG-1","state":{"name":"Done"}}}}}`), nil
		case strings.Contains(query, "commentCreate"):
			return linearResponse(http.StatusOK, `{"data":{"commentCreate":{"success":true,"comment":{"id":"comment-id"}}}}`), nil
		case strings.Contains(query, "projectCreate"):
			return linearResponse(http.StatusOK, `{"data":{"projectCreate":{"success":true,"project":{"id":"project-id","name":"Roadmap"}}}}`), nil
		case strings.Contains(query, "teams("):
			return linearResponse(http.StatusOK, `{"data":{"teams":{"nodes":[{"id":"team-id","key":"ENG"}]}}}`), nil
		case strings.Contains(query, "workflowStates"):
			return linearResponse(http.StatusOK, `{"data":{"workflowStates":{"nodes":[{"id":"state-id","name":"Done"}]}}}`), nil
		case strings.Contains(query, "issue("):
			return linearResponse(http.StatusOK, `{"data":{"issue":{"id":"issue-id","identifier":"ENG-1","title":"Repair","description":"body","url":"https://linear.app/ENG-1","state":{"name":"Todo"},"assignee":{"name":"Ada"},"team":{"id":"team-id","key":"ENG"}}}}`), nil
		default:
			t.Fatalf("unexpected Linear query: %s", query)
			return nil, errors.New("unreachable query")
		}
	}

	client := newLinearClient("linear-secret-key", doer)
	issue, err := client.getIssue(context.Background(), "ENG-1")
	require.NoError(t, err)
	assert.Equal(t, "ENG-1", issue["key"])

	created, err := client.createIssue(context.Background(), map[string]any{"teamId": "team-id", "title": "without priority"})
	require.NoError(t, err)
	assert.Equal(t, "ENG-1", created["key"])
	assert.NotContains(t, linearVariables(t, lastLinearPayload(t, doer))["input"], "priority")

	for priority, want := range map[string]int{"low": 4, "medium": 3, "high": 2, "urgent": 1} {
		_, err = client.createIssue(context.Background(), map[string]any{"teamId": "team-id", "title": priority, "priority": priority})
		require.NoError(t, err)
		input, ok := linearVariables(t, lastLinearPayload(t, doer))["input"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(want), input["priority"])
	}

	updated, err := client.updateIssue(context.Background(), "ENG-1", map[string]any{"title": "updated"})
	require.NoError(t, err)
	assert.Equal(t, "ENG-1", updated["key"])
	assert.NotContains(t, linearVariables(t, lastLinearPayload(t, doer))["input"], "priority")

	comment, err := client.addComment(context.Background(), "ENG-1", "comment body")
	require.NoError(t, err)
	assert.Equal(t, "comment-id", comment["comment_id"])
	project, err := client.createProject(context.Background(), "Roadmap", "ENG")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"id": "project-id", "name": "Roadmap"}, project)
	moved, err := client.moveToProject(context.Background(), "ENG-1", "project-id")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"id": "issue-id", "key": "ENG-1"}, moved)
	transitioned, err := client.transition(context.Background(), "ENG-1", "Done", map[string]any{"priority": "urgent"})
	require.NoError(t, err)
	assert.Equal(t, "Done", transitioned["status"])
	assert.Equal(t, float64(1), linearVariables(t, lastLinearPayload(t, doer))["input"].(map[string]any)["priority"])
	for _, req := range doer.requests {
		assert.Equal(t, linearEndpoint, req.URL.String())
	}
}

func mustLinearPayload(t *testing.T, body string) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &payload))
	return payload
}

func lastLinearPayload(t *testing.T, doer *linearTestDoer) map[string]any {
	t.Helper()
	require.NotEmpty(t, doer.bodies)
	return mustLinearPayload(t, doer.bodies[len(doer.bodies)-1])
}

func TestLinearClientUsesFixedEndpoint(t *testing.T) {
	doer := &linearTestDoer{do: func(req *http.Request, _ map[string]any) (*http.Response, error) {
		assert.Equal(t, linearEndpoint, req.URL.String())
		return linearResponse(http.StatusOK, `{"data":{"issue":{"id":"id","identifier":"ENG-1","title":"title","url":"https://linear.app/ENG-1","state":{"name":"Todo"}}}}`), nil
	}}

	client := newLinearClient("key", doer)
	_, err := client.getIssue(context.Background(), "ENG-1")
	require.NoError(t, err)
	require.Len(t, doer.requests, 1)
	assert.Equal(t, "https", doer.requests[0].URL.Scheme)
	assert.Equal(t, "api.linear.app", doer.requests[0].URL.Host)
	assert.Equal(t, "/graphql", doer.requests[0].URL.Path)
}

func TestLinearPagination(t *testing.T) {
	t.Run("limits each search page to the provider maximum", func(t *testing.T) {
		doer := &linearTestDoer{do: func(_ *http.Request, payload map[string]any) (*http.Response, error) {
			assert.Equal(t, float64(250), linearVariables(t, payload)["first"])
			return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`), nil
		}}
		_, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", 251)
		require.NoError(t, err)
	})
	t.Run("advances cursor and stops at bound", func(t *testing.T) {
		page := 0
		doer := &linearTestDoer{do: func(_ *http.Request, payload map[string]any) (*http.Response, error) {
			query, ok := payload["query"].(string)
			require.True(t, ok)
			compactQuery := strings.Map(func(r rune) rune {
				if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
					return -1
				}
				return r
			}, query)
			assert.Contains(t, compactQuery, "project{idname}")
			assert.Contains(t, compactQuery, "team{idkey}")
			assert.Contains(t, compactQuery, "state{name}")
			variables := linearVariables(t, payload)
			assert.Equal(t, float64(3), variables["first"])
			assert.Equal(t, "literal term", variables["term"])
			if page == 0 {
				assert.Nil(t, variables["after"])
				page++
				return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"1","identifier":"ENG-1","title":"one","url":"u1","project":{"id":"project-id","name":"Roadmap"},"team":{"id":"team-id","key":"ENG"},"state":{"name":"Todo"}},{"id":"2","identifier":"OTHER-2","title":"filtered project","url":"u2","project":{"id":"other-project","name":"Other"},"team":{"id":"team-id","key":"ENG"},"state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-2"}}}}`), nil
			}
			assert.Equal(t, "cursor-2", variables["after"])
			page++
			return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"3","identifier":"ENG-3","title":"three","url":"u3","project":{"id":"project-id","name":"Roadmap"},"team":{"id":"team-id","key":"ENG"},"state":{"name":"Todo"}},{"id":"4","identifier":"ENG-4","title":"four","url":"u4","project":{"id":"project-id","name":"Roadmap"},"team":{"id":"team-id","key":"ENG"},"state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-4"}}}}`), nil
		}}

		got, err := newLinearClient("key", doer).search(context.Background(), "literal term", "project-id", "ENG", "Todo", 3)
		require.NoError(t, err)
		assert.Equal(t, 3, got.Total)
		require.Len(t, got.Issues, 3)
		assert.Equal(t, []any{"ENG-1", "ENG-3", "ENG-4"}, []any{got.Issues[0]["key"], got.Issues[1]["key"], got.Issues[2]["key"]})
		assert.Equal(t, 2, page)
	})

	t.Run("stops when connection is exhausted", func(t *testing.T) {
		doer := &linearTestDoer{do: func(_ *http.Request, _ map[string]any) (*http.Response, error) {
			return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"1","identifier":"ENG-1","title":"one","url":"u1","state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":false,"endCursor":"cursor-1"}}}}`), nil
		}}
		got, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", 50)
		require.NoError(t, err)
		assert.Equal(t, 1, got.Total)
		require.Len(t, doer.requests, 1)
	})

	for _, cursor := range []string{"", "same"} {
		t.Run("rejects non-advancing cursor "+cursor, func(t *testing.T) {
			calls := 0
			doer := &linearTestDoer{do: func(_ *http.Request, _ map[string]any) (*http.Response, error) {
				calls++
				if cursor != "" && calls == 1 {
					return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"same"}}}}`), nil
				}
				return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"1","identifier":"ENG-1","title":"one","url":"u1","state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":true,"endCursor":"`+cursor+`"}}}}`), nil
			}}
			got, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", 2)
			assert.Equal(t, linearSearchResult{}, got)
			require.ErrorIs(t, err, errLinearMalformedResponse)
			assert.EqualError(t, err, "linear adapter request failed")
			wantCalls := 1
			if cursor != "" {
				wantCalls = 2
			}
			assert.Equal(t, wantCalls, calls)
		})
	}

	t.Run("rejects non-positive result bounds", func(t *testing.T) {
		for _, bound := range []int{0, -1} {
			doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
				t.Fatal("invalid bounds must fail before I/O")
				return nil, errors.New("unreachable request")
			}}
			got, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", bound)
			assert.Equal(t, linearSearchResult{}, got)
			require.ErrorIs(t, err, errLinearProviderRejected)
		}
	})
}

func TestLinearClientFailures(t *testing.T) {
	t.Run("invalid API key", func(t *testing.T) {
		for _, key := range []string{"", " \t"} {
			doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
				t.Fatal("invalid configuration must fail before I/O")
				return nil, errors.New("unreachable request")
			}}
			got, err := newLinearClient(key, doer).getIssue(context.Background(), "ENG-1")
			assert.Nil(t, got)
			require.ErrorIs(t, err, errLinearInvalidConfig)
			assert.EqualError(t, err, "linear adapter request failed")
		}
	})

	tests := []struct {
		name         string
		body         string
		status       int
		transportErr error
		wantErr      error
	}{
		{name: "top-level GraphQL errors", body: `{"data":null,"errors":[{"message":"provider diagnostic canary"}]}`, wantErr: errLinearGraphQL},
		{name: "field-level GraphQL errors", body: `{"data":{"issue":null},"errors":[{"message":"provider diagnostic canary","path":["issue"]}]}`, wantErr: errLinearGraphQL},
		{name: "invalid JSON", body: `{`, wantErr: errLinearMalformedResponse},
		{name: "missing data", body: `{}`, wantErr: errLinearMalformedResponse},
		{name: "invalid required node fields", body: `{"data":{"issue":{"id":"","identifier":"","title":"title"}}}`, wantErr: errLinearMalformedResponse},
		{name: "oversized response", body: `{"data":{"issue":{"id":"id","identifier":"ENG-1"}}}` + strings.Repeat(" ", linearMaxBodyBytes), wantErr: errLinearResponseTooLarge},
		{name: "transport error", transportErr: errors.New("transport diagnostic canary"), wantErr: errLinearTransport},
		{name: "server error", status: http.StatusInternalServerError, body: `server response canary`, wantErr: errLinearTransport},
		{name: "rate limited", status: http.StatusTooManyRequests, body: `rate response canary`, wantErr: errLinearTransport},
		{name: "authentication error", status: http.StatusUnauthorized, body: `auth response canary`, wantErr: errLinearTransport},
		{name: "redirect", status: http.StatusFound, body: `redirect response canary`, wantErr: errLinearTransport},
		{name: "unexpected status", status: http.StatusTeapot, body: `unexpected response canary`, wantErr: errLinearTransport},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			oldWriter := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(oldWriter) })
			doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
				if tt.transportErr != nil {
					return nil, tt.transportErr
				}
				status := tt.status
				if status == 0 {
					status = http.StatusOK
				}
				return linearResponse(status, tt.body), nil
			}}
			got, err := newLinearClient("secret-api-key", doer).getIssue(context.Background(), "secret-query-canary")
			assert.Nil(t, got)
			require.ErrorIs(t, err, tt.wantErr)
			assert.EqualError(t, err, "linear adapter request failed")
			assertLinearFailureRedacted(t, err, logs.String(), []string{"secret-api-key", "secret-query-canary", "provider diagnostic canary", "transport diagnostic canary", tt.body, "query Issue", linearEndpoint})
		})
	}

	t.Run("provider rejects mutation without partial data", func(t *testing.T) {
		const secretMarkdown = "# secret markdown canary"
		const responseBody = `{"data":{"issueCreate":{"success":false,"issue":{"id":"partial","identifier":"ENG-9"}}},"errors":[{"message":"provider rejection canary"}]}`
		var logs bytes.Buffer
		oldWriter := log.Writer()
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(oldWriter) })
		doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
			return linearResponse(http.StatusOK, responseBody), nil
		}}
		got, err := newLinearClient("secret-api-key", doer).createIssue(context.Background(), map[string]any{"title": secretMarkdown})
		assert.Nil(t, got)
		require.ErrorIs(t, err, errLinearProviderRejected)
		assert.EqualError(t, err, "linear adapter request failed")
		assertLinearFailureRedacted(t, err, logs.String(), []string{"secret-api-key", secretMarkdown, responseBody, "provider rejection canary", "query IssueCreate", linearEndpoint})
	})

	t.Run("cancellation preserves caller error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		doer := &linearTestDoer{do: func(req *http.Request, _ map[string]any) (*http.Response, error) {
			return nil, req.Context().Err()
		}}
		got, err := newLinearClient("key", doer).getIssue(ctx, "ENG-1")
		assert.Nil(t, got)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("malformed pagination returns no partial results", func(t *testing.T) {
		for _, cursor := range []string{"", "repeat"} {
			calls := 0
			doer := &linearTestDoer{do: func(*http.Request, map[string]any) (*http.Response, error) {
				calls++
				if cursor != "" && calls == 1 {
					return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"repeat"}}}}`), nil
				}
				return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"1","identifier":"ENG-1","title":"one","url":"u1","state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":true,"endCursor":"`+cursor+`"}}}}`), nil
			}}
			got, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", 2)
			assert.Equal(t, linearSearchResult{}, got)
			require.ErrorIs(t, err, errLinearMalformedResponse)
			wantCalls := 1
			if cursor != "" {
				wantCalls = 2
			}
			assert.Equal(t, wantCalls, calls)
		}
	})
}

func TestLinearSearchRejectsIncompleteSecondPage(t *testing.T) {
	for name, page := range map[string]string{
		"missing nodes":     `{"pageInfo":{"hasNextPage":false}}`,
		"missing page info": `{"nodes":[]}`,
		"missing next flag": `{"nodes":[],"pageInfo":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			doer := &linearTestDoer{do: func(_ *http.Request, _ map[string]any) (*http.Response, error) {
				calls++
				if calls == 1 {
					return linearResponse(http.StatusOK, `{"data":{"issues":{"nodes":[{"id":"1","identifier":"ENG-1","title":"one","url":"u1","state":{"name":"Todo"}}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}`), nil
				}
				return linearResponse(http.StatusOK, `{"data":{"issues":`+page+`}}`), nil
			}}
			got, err := newLinearClient("key", doer).search(context.Background(), "term", "", "", "", 2)
			require.ErrorIs(t, err, errLinearMalformedResponse)
			assert.Equal(t, linearSearchResult{}, got)
			assert.Equal(t, 2, calls)
		})
	}
}
