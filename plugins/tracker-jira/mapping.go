package main

import (
	"fmt"
	"net/url"
	"strings"
)

func jiraADF(text string) map[string]any {
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{map[string]any{
			"type":    "paragraph",
			"content": []any{map[string]any{"type": "text", "text": text}},
		}},
	}
}

//nolint:gocritic // Keeping this private mapper value-based makes callers unable to retain or mutate provider DTOs.
func jiraIssueCanonical(issue jiraIssue, baseURL string) map[string]any {
	assignee := ""
	if issue.Fields.Assignee != nil {
		assignee = issue.Fields.Assignee.DisplayName
	}
	return map[string]any{
		"id":          issue.ID,
		"key":         issue.Key,
		"title":       issue.Fields.Summary,
		"status":      issue.Fields.Status.Name,
		"description": jiraDescriptionText(issue.Fields.Description),
		"assignee":    assignee,
		"url":         strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/browse/" + url.PathEscape(issue.Key),
	}
}

func jiraSearchCanonical(issues []jiraIssue, baseURL string) []map[string]any {
	result := make([]map[string]any, 0, len(issues))
	for i := range issues {
		result = append(result, jiraIssueCanonical(issues[i], baseURL))
	}
	return result
}

func jiraPriorityName(priority string) string {
	switch priority {
	case "low":
		return "Low"
	case "medium":
		return "Medium"
	case "high":
		return "High"
	case "urgent":
		return "Highest"
	default:
		var empty string
		return empty
	}
}

func jiraDescriptionText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	var text strings.Builder
	writeJiraADFText(&text, value)
	return strings.Trim(text.String(), "\n")
}

func writeJiraADFText(out *strings.Builder, value any) {
	node, ok := value.(map[string]any)
	if !ok {
		return
	}
	kind, kindOK := node["type"].(string)
	if !kindOK {
		kind = ""
	}
	switch kind {
	case "text":
		text, textOK := node["text"].(string)
		if !textOK {
			return
		}
		out.WriteString(text)
		return
	case "mention", "inlineCard":
		attrs, attrsOK := node["attrs"].(map[string]any)
		if !attrsOK {
			return
		}
		attribute := "text"
		if kind == "inlineCard" {
			attribute = "url"
		}
		text, textOK := attrs[attribute].(string)
		if !textOK {
			return
		}
		out.WriteString(text)
		return
	case "hardBreak":
		out.WriteByte('\n')
		return
	}
	children, childrenOK := node["content"].([]any)
	if kind == "paragraph" && len(children) == 0 {
		out.WriteByte('\n')
		return
	}
	if !childrenOK {
		return
	}
	start := out.Len()
	for _, child := range children {
		writeJiraADFText(out, child)
	}
	if jiraADFBlock(kind) && out.Len() > start {
		out.WriteByte('\n')
	}
}

func jiraADFBlock(kind string) bool {
	switch kind {
	case "paragraph", "heading", "blockquote", "codeBlock", "listItem":
		return true
	default:
		return false
	}
}

func jiraPathSegment(value string) (string, error) {
	var empty string
	if strings.TrimSpace(value) == "" {
		return empty, fmt.Errorf("empty Jira path segment")
	}
	for _, part := range strings.Split(strings.ReplaceAll(value, "\\", "/"), "/") {
		if part == "." || part == ".." {
			return empty, fmt.Errorf("invalid Jira path segment")
		}
	}
	return url.PathEscape(value), nil
}
