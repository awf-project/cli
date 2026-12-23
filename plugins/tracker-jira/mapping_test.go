package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJiraDescriptionADF(t *testing.T) {
	text := "first <tag> & \"quoted\"\nsecond"

	assert.Equal(t, map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{"type": "text", "text": text},
				},
			},
		},
	}, jiraADF(text))
}

func TestJiraIssueMapping(t *testing.T) {
	tests := []struct {
		name  string
		issue jiraIssue
		want  map[string]any
	}{
		{
			name:  "escaped browser URL",
			issue: jiraIssue{ID: "10000", Key: "OPS key/?#"},
			want: map[string]any{
				"id":          "10000",
				"key":         "OPS key/?#",
				"title":       "",
				"status":      "",
				"description": "",
				"assignee":    "",
				"url":         "https://jira.example.test/root/browse/OPS%20key%2F%3F%23",
			},
		},
		{
			name: "populated issue",
			issue: jiraIssue{
				ID:  "10001",
				Key: "OPS-7",
				Fields: jiraIssueFields{
					Summary:     "repair deployment",
					Status:      jiraStatus{Name: "In Progress"},
					Description: "plain description",
					Assignee:    &jiraUser{DisplayName: "Ada Lovelace"},
					Priority:    &jiraPriority{Name: "Highest"},
				},
			},
			want: map[string]any{
				"id":          "10001",
				"key":         "OPS-7",
				"title":       "repair deployment",
				"status":      "In Progress",
				"description": "plain description",
				"assignee":    "Ada Lovelace",
				"url":         "https://jira.example.test/browse/OPS-7",
			},
		},
		{
			name:  "absent optional fields",
			issue: jiraIssue{ID: "10002", Key: "OPS-8"},
			want: map[string]any{
				"id":          "10002",
				"key":         "OPS-8",
				"title":       "",
				"status":      "",
				"description": "",
				"assignee":    "",
				"url":         "https://jira.example.test/browse/OPS-8",
			},
		},
		{
			name: "cloud ADF description",
			issue: jiraIssue{
				ID:  "10003",
				Key: "OPS-9",
				Fields: jiraIssueFields{Description: map[string]any{
					"type": "doc",
					"content": []any{
						map[string]any{"type": "paragraph", "content": []any{
							map[string]any{"type": "text", "text": "hello "},
							map[string]any{"type": "mention", "attrs": map[string]any{"text": "@Ada", "id": "secret-provider-id"}},
							map[string]any{"type": "hardBreak"},
							map[string]any{"type": "unknown", "content": []any{map[string]any{"type": "text", "text": "world"}}},
						}},
						map[string]any{"type": "bulletList", "content": []any{
							map[string]any{"type": "listItem", "content": []any{
								map[string]any{"type": "paragraph", "content": []any{
									map[string]any{"type": "text", "text": "See "},
									map[string]any{"type": "inlineCard", "attrs": map[string]any{"url": "https://example.test/guide"}},
									map[string]any{"type": "text", "text": " for details."},
								}},
							}},
						}},
					},
				}},
			},
			want: map[string]any{
				"id":          "10003",
				"key":         "OPS-9",
				"title":       "",
				"status":      "",
				"description": "hello @Ada\nworld\nSee https://example.test/guide for details.",
				"assignee":    "",
				"url":         "https://jira.example.test/browse/OPS-9",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseURL := "https://jira.example.test/"
			if tt.name == "escaped browser URL" {
				baseURL = " https://jira.example.test/root/// "
			}
			got := jiraIssueCanonical(tt.issue, baseURL)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "priority")
		})
	}
}

func BenchmarkJiraDescriptionManyFragments(b *testing.B) {
	children := make([]any, 10000)
	for i := range children {
		children[i] = map[string]any{"type": "text", "text": "x"}
	}
	doc := map[string]any{"type": "paragraph", "content": children}
	b.ReportAllocs()
	for b.Loop() {
		if len(jiraDescriptionText(doc)) != len(children) {
			b.Fatal("unexpected description length")
		}
	}
}

func TestJiraDescriptionPreservesEmptyParagraphs(t *testing.T) {
	paragraph := func(text string) map[string]any {
		return map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": text}}}
	}
	for _, empty := range []map[string]any{
		{"type": "paragraph"},
		{"type": "paragraph", "content": []any{}},
	} {
		doc := map[string]any{"type": "doc", "content": []any{paragraph("A"), empty, paragraph("B")}}
		assert.Equal(t, "A\n\nB", jiraDescriptionText(doc))
	}
}
