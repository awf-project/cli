package main

import (
	"errors"

	"github.com/awf-project/cli/pkg/httpx"
)

var (
	errLinearUnknownTeam       = errors.New("unknown linear team")
	errLinearInvalidConfig     = errors.New("linear invalid configuration")
	errLinearTransport         = errors.New("linear transport request failed")
	errLinearGraphQL           = errors.New("linear graphql request failed")
	errLinearProviderRejected  = errors.New("linear provider rejected request")
	errLinearMalformedResponse = errors.New("linear malformed response")
	errLinearResponseTooLarge  = errors.New("linear response too large")
)

type linearClient struct {
	apiKey string
	http   *httpx.Client
}

type linearFailure struct {
	cause error
}

func (*linearFailure) Error() string { return "linear adapter request failed" }

func (e *linearFailure) Unwrap() error { return e.cause }

type linearGraphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type linearGraphQLResponse struct {
	Data   *linearGraphQLData   `json:"data"`
	Errors []linearGraphQLError `json:"errors"`
}

type linearGraphQLError struct {
	Message string `json:"message"`
}

type linearGraphQLData struct {
	Issue          *linearIssue                   `json:"issue"`
	IssueCreate    *linearIssueMutation           `json:"issueCreate"`
	IssueUpdate    *linearIssueMutation           `json:"issueUpdate"`
	CommentCreate  *linearCommentMutation         `json:"commentCreate"`
	ProjectCreate  *linearProjectMutation         `json:"projectCreate"`
	Issues         *linearIssueConnection         `json:"issues"`
	Teams          *linearTeamConnection          `json:"teams"`
	WorkflowStates *linearWorkflowStateConnection `json:"workflowStates"`
}

type linearIssue struct {
	ID          string             `json:"id"`
	Identifier  string             `json:"identifier"`
	Title       string             `json:"title"`
	Description string             `json:"description"`
	URL         string             `json:"url"`
	State       *linearIssueState  `json:"state"`
	Assignee    *linearIssuePerson `json:"assignee"`
	Team        *linearTeam        `json:"team"`
	Project     *linearProject     `json:"project"`
}

type linearIssueState struct {
	Name string `json:"name"`
}

type linearIssuePerson struct {
	Name string `json:"name"`
}

type linearIssueConnection struct {
	Nodes    []linearIssue  `json:"nodes"`
	PageInfo linearPageInfo `json:"pageInfo"`
}

type linearPageInfo struct {
	HasNextPage *bool  `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type linearIssueMutation struct {
	Success bool         `json:"success"`
	Issue   *linearIssue `json:"issue"`
}

type linearCommentMutation struct {
	Success bool           `json:"success"`
	Comment *linearComment `json:"comment"`
}

type linearComment struct {
	ID string `json:"id"`
}

type linearProjectMutation struct {
	Success bool           `json:"success"`
	Project *linearProject `json:"project"`
}

type linearProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type linearTeam struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type linearTeamConnection struct {
	Nodes []linearTeam `json:"nodes"`
}

type linearWorkflowState struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type linearWorkflowStateConnection struct {
	Nodes []linearWorkflowState `json:"nodes"`
}

type linearSearchResult struct {
	Issues []map[string]any
	Total  int
}
