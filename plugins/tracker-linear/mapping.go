package main

func linearIssueCanonical(issue *linearIssue) map[string]any {
	status := ""
	if issue.State != nil {
		status = issue.State.Name
	}
	assignee := ""
	if issue.Assignee != nil {
		assignee = issue.Assignee.Name
	}
	return map[string]any{
		"id":          issue.ID,
		"key":         issue.Identifier,
		"title":       issue.Title,
		"status":      status,
		"description": issue.Description,
		"assignee":    assignee,
		"url":         issue.URL,
	}
}

func linearSearchCanonical(issues []linearIssue) []map[string]any {
	result := make([]map[string]any, 0, len(issues))
	for i := range issues {
		result = append(result, linearIssueCanonical(&issues[i]))
	}
	return result
}

func linearPriority(priority string) int {
	switch priority {
	case "low":
		return 4
	case "medium":
		return 3
	case "high":
		return 2
	case "urgent":
		return 1
	default:
		return 0
	}
}
