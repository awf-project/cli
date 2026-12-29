package main

import (
	"errors"

	"github.com/awf-project/cli/pkg/httpx"
)

var (
	errJiraInvalidConfig         = errors.New("jira invalid configuration")
	errJiraTransitionFields      = errors.New("jira transition does not allow the requested fields")
	errJiraDiscovery             = errors.New("jira discovery failed")
	errJiraUnsupportedDeployment = errors.New("jira unsupported deployment")
	errJiraTransport             = errors.New("jira transport failed")
	errJiraProviderRejected      = errors.New("jira provider rejected request")
	errJiraMalformedResponse     = errors.New("jira malformed response")
	errJiraResponseTooLarge      = errors.New("jira response too large")
)

type jiraConfig struct {
	baseURL  string
	email    string
	apiToken string
	bearer   bool
}

type jiraDeployment string

const (
	jiraDeploymentCloud      jiraDeployment = "Cloud"
	jiraDeploymentServer     jiraDeployment = "Server"
	jiraDeploymentDataCenter jiraDeployment = "Data Center"
)

type jiraClient struct {
	config        jiraConfig
	http          *httpx.Client
	discoveryGate chan struct{}
	deployment    jiraDeployment
}

type jiraServerInfo struct {
	DeploymentType string `json:"deploymentType"`
}

type jiraIssue struct {
	ID     string          `json:"id"`
	Key    string          `json:"key"`
	Fields jiraIssueFields `json:"fields"`
}

type jiraIssueFields struct {
	Summary     string         `json:"summary"`
	Status      jiraStatus     `json:"status"`
	Description any            `json:"description"`
	Assignee    *jiraUser      `json:"assignee"`
	Priority    *jiraPriority  `json:"priority"`
	Project     *jiraProject   `json:"project"`
	IssueType   *jiraIssueType `json:"issuetype"`
	Labels      []string       `json:"labels"`
}

type jiraStatus struct {
	Name string `json:"name"`
}

type jiraUser struct {
	DisplayName string `json:"displayName"`
}

type jiraPriority struct {
	Name string `json:"name"`
}

type jiraProject struct {
	Key string `json:"key"`
}

type jiraIssueType struct {
	Name string `json:"name"`
}

type jiraIssueResponse struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type jiraTransition struct {
	HasScreen *bool          `json:"hasScreen"`
	Fields    map[string]any `json:"fields"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	To        jiraStatus     `json:"to"`
}

type jiraTransitionsResponse struct {
	Transitions *[]jiraTransition `json:"transitions"`
}

type jiraCommentResponse struct {
	ID string `json:"id"`
}

type jiraSearchResponse struct {
	Issues        *[]jiraIssue `json:"issues"`
	NextPageToken string       `json:"nextPageToken"`
	Total         *int         `json:"total"`
}

type jiraSearchResult struct {
	Issues []map[string]any
	Total  int
}

type jiraFailure struct {
	cause error
}

func (*jiraFailure) Error() string { return "jira adapter request failed" }

func (e *jiraFailure) Unwrap() error { return e.cause }
