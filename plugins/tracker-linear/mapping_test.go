package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLinearMarkdownPreserved(t *testing.T) {
	markdown := "# Heading\n\n- <tag> & \\\"quoted\\\"\n- [link](https://example.test/?a=1&b=2)"
	requests := 0
	doer := &linearTestDoer{do: func(_ *http.Request, payload map[string]any) (*http.Response, error) {
		requests++
		input := linearVariables(t, payload)["input"].(map[string]any)
		assert.Equal(t, markdown, input["description"])
		if requests == 1 {
			return linearResponse(http.StatusOK, `{"data":{"issueCreate":{"success":true,"issue":{"id":"id","identifier":"ENG-1","url":"url","state":{"name":"Todo"}}}}}`), nil
		}
		return linearResponse(http.StatusOK, `{"data":{"issueUpdate":{"success":true,"issue":{"id":"id","identifier":"ENG-1","url":"url","state":{"name":"Todo"}}}}}`), nil
	}}

	client := newLinearClient("key", doer)
	_, err := client.createIssue(context.Background(), map[string]any{"teamId": "team-id", "title": "title", "description": markdown})
	require.NoError(t, err)
	_, err = client.updateIssue(context.Background(), "ENG-1", map[string]any{"description": markdown})
	require.NoError(t, err)
	assert.Equal(t, 2, requests)
}

func TestLinearIssueMapping(t *testing.T) {
	tests := []struct {
		name  string
		issue linearIssue
		want  map[string]any
	}{
		{
			name: "populated issue",
			issue: linearIssue{
				ID:          "issue-id",
				Identifier:  "ENG-7",
				Title:       "Repair deployment",
				Description: "plain **Markdown**",
				URL:         "https://linear.app/acme/issue/ENG-7",
				State:       &linearIssueState{Name: "In Progress"},
				Assignee:    &linearIssuePerson{Name: "Ada Lovelace"},
				Team:        &linearTeam{ID: "team-id", Key: "ENG"},
			},
			want: map[string]any{
				"id":          "issue-id",
				"key":         "ENG-7",
				"title":       "Repair deployment",
				"status":      "In Progress",
				"description": "plain **Markdown**",
				"assignee":    "Ada Lovelace",
				"url":         "https://linear.app/acme/issue/ENG-7",
			},
		},
		{
			name:  "absent optional fields",
			issue: linearIssue{ID: "issue-id", Identifier: "ENG-8"},
			want: map[string]any{
				"id":          "issue-id",
				"key":         "ENG-8",
				"title":       "",
				"status":      "",
				"description": "",
				"assignee":    "",
				"url":         "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := linearIssueCanonical(&tt.issue)
			assert.Equal(t, tt.want, got)
			assert.Len(t, got, 7)
			assert.NotContains(t, got, "priority")
			assert.NotContains(t, got, "team")
		})
	}

	issues := linearSearchCanonical([]linearIssue{{ID: "1", Identifier: "ENG-1"}, {ID: "2", Identifier: "ENG-2"}})
	require.Len(t, issues, 2)
	assert.Equal(t, "ENG-1", issues[0]["key"])
	assert.Equal(t, "ENG-2", issues[1]["key"])
}
