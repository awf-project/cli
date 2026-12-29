package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/awf-project/cli/pkg/httpx"
)

const (
	linearEndpoint     = "https://api.linear.app/graphql"
	linearMaxBodyBytes = 4 * 1024 * 1024
)

func newLinearClient(apiKey string, doer httpx.HTTPDoer) *linearClient {
	if doer == nil {
		doer = &http.Client{Transport: http.DefaultTransport}
	}
	if client, ok := doer.(*http.Client); ok {
		clientCopy := *client
		clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		doer = &clientCopy
	}
	return &linearClient{apiKey: apiKey, http: httpx.NewClient(httpx.WithDoer(doer))}
}

const linearIssueFields = `id identifier title description url state{name} assignee{name} team{id key} project{id name}`

func linearError(cause error) error { return &linearFailure{cause: cause} }

func (c *linearClient) getIssue(ctx context.Context, id string) (map[string]any, error) {
	data, graphQLErrors, err := c.request(ctx,
		`query Issue($id:String!){issue(id:$id){`+linearIssueFields+`}}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	if len(graphQLErrors) > 0 {
		return nil, linearError(errLinearGraphQL)
	}
	if data.Issue == nil || !validLinearIssue(data.Issue) {
		return nil, linearError(errLinearMalformedResponse)
	}
	return linearIssueCanonical(data.Issue), nil
}

func (c *linearClient) createIssue(ctx context.Context, fields map[string]any) (map[string]any, error) {
	input := linearMutationInput(fields)
	data, graphQLErrors, err := c.request(ctx,
		`mutation IssueCreate($input:IssueCreateInput!){issueCreate(input:$input){success issue{id identifier url state{name}}}}`,
		map[string]any{"input": input})
	if err != nil {
		return nil, err
	}
	return linearIssueMutationResult(data.IssueCreate, graphQLErrors)
}

func (c *linearClient) updateIssue(ctx context.Context, id string, fields map[string]any) (map[string]any, error) {
	data, graphQLErrors, err := c.request(ctx,
		`mutation IssueUpdate($id:String!,$input:IssueUpdateInput!){issueUpdate(id:$id,input:$input){success issue{id identifier url state{name}}}}`,
		map[string]any{"id": id, "input": linearMutationInput(fields)})
	if err != nil {
		return nil, err
	}
	return linearIssueMutationResult(data.IssueUpdate, graphQLErrors)
}

func (c *linearClient) transition(ctx context.Context, id, stateName string, fields map[string]any) (map[string]any, error) {
	issueData, graphQLErrors, err := c.request(ctx,
		`query IssueTeam($id:String!){issue(id:$id){`+linearIssueFields+`}}`, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	if len(graphQLErrors) > 0 {
		return nil, linearError(errLinearGraphQL)
	}
	if issueData.Issue == nil || !validLinearIssue(issueData.Issue) || issueData.Issue.Team == nil || issueData.Issue.Team.ID == "" {
		return nil, linearError(errLinearMalformedResponse)
	}
	stateID, err := c.resolveWorkflowState(ctx, issueData.Issue.Team.ID, stateName)
	if err != nil {
		return nil, err
	}
	input := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		input[k] = v
	}
	input["stateId"] = stateID
	result, err := c.updateIssue(ctx, id, input)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (c *linearClient) addComment(ctx context.Context, id, body string) (map[string]any, error) {
	data, graphQLErrors, err := c.request(ctx,
		`mutation CommentCreate($input:CommentCreateInput!){commentCreate(input:$input){success comment{id}}}`,
		map[string]any{"input": map[string]any{"issueId": id, "body": body}})
	if err != nil {
		return nil, err
	}
	if data.CommentCreate != nil && !data.CommentCreate.Success {
		return nil, linearError(errLinearProviderRejected)
	}
	if len(graphQLErrors) > 0 {
		return nil, linearError(errLinearGraphQL)
	}
	if data.CommentCreate == nil || data.CommentCreate.Comment == nil || data.CommentCreate.Comment.ID == "" {
		return nil, linearError(errLinearMalformedResponse)
	}
	return map[string]any{"comment_id": data.CommentCreate.Comment.ID}, nil
}

func (c *linearClient) search(ctx context.Context, term, project, team, state string, maxResults int) (linearSearchResult, error) {
	if maxResults <= 0 {
		return linearSearchResult{}, linearError(errLinearProviderRejected)
	}
	var matches []linearIssue
	seenIssues := make(map[string]struct{})
	seenCursors := make(map[string]struct{})
	var after any
	for len(matches) < maxResults {
		data, graphQLErrors, err := c.request(ctx,
			`query SearchIssues($term:String!,$first:Int!,$after:String){issues:searchIssues(term:$term,first:$first,after:$after){nodes{`+linearIssueFields+`} pageInfo{hasNextPage endCursor}}}`,
			map[string]any{"term": term, "first": min(maxResults, 250), "after": after})
		if err != nil {
			return linearSearchResult{}, err
		}
		if len(graphQLErrors) > 0 {
			return linearSearchResult{}, linearError(errLinearGraphQL)
		}
		if data.Issues == nil || data.Issues.Nodes == nil || data.Issues.PageInfo.HasNextPage == nil {
			return linearSearchResult{}, linearError(errLinearMalformedResponse)
		}
		for i := range data.Issues.Nodes {
			issue := data.Issues.Nodes[i]
			if !validLinearIssue(&issue) {
				return linearSearchResult{}, linearError(errLinearMalformedResponse)
			}
			if !linearIssueMatches(&issue, project, team, state) {
				continue
			}
			if _, exists := seenIssues[issue.ID]; exists {
				continue
			}
			seenIssues[issue.ID] = struct{}{}
			matches = append(matches, issue)
			if len(matches) == maxResults {
				break
			}
		}
		if len(matches) == maxResults || !*data.Issues.PageInfo.HasNextPage {
			break
		}
		cursor := strings.TrimSpace(data.Issues.PageInfo.EndCursor)
		if cursor == "" {
			return linearSearchResult{}, linearError(errLinearMalformedResponse)
		}
		if _, exists := seenCursors[cursor]; exists {
			return linearSearchResult{}, linearError(errLinearMalformedResponse)
		}
		seenCursors[cursor] = struct{}{}
		after = cursor
	}
	issues := linearSearchCanonical(matches)
	return linearSearchResult{Issues: issues, Total: len(issues)}, nil
}

func (c *linearClient) createProject(ctx context.Context, name, teamKey string) (map[string]any, error) {
	teamID, err := c.resolveTeam(ctx, teamKey)
	if err != nil {
		return nil, err
	}
	data, graphQLErrors, err := c.request(ctx,
		`mutation ProjectCreate($input:ProjectCreateInput!){projectCreate(input:$input){success project{id name}}}`,
		map[string]any{"input": map[string]any{"name": name, "teamIds": []string{teamID}}})
	if err != nil {
		return nil, err
	}
	if data.ProjectCreate != nil && !data.ProjectCreate.Success {
		return nil, linearError(errLinearProviderRejected)
	}
	if len(graphQLErrors) > 0 {
		return nil, linearError(errLinearGraphQL)
	}
	if data.ProjectCreate == nil || data.ProjectCreate.Project == nil || data.ProjectCreate.Project.ID == "" || data.ProjectCreate.Project.Name == "" {
		return nil, linearError(errLinearMalformedResponse)
	}
	return map[string]any{"id": data.ProjectCreate.Project.ID, "name": data.ProjectCreate.Project.Name}, nil
}

func (c *linearClient) moveToProject(ctx context.Context, id, projectID string) (map[string]any, error) {
	result, err := c.updateIssue(ctx, id, map[string]any{"projectId": projectID})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": result["id"], "key": result["key"]}, nil
}

func (c *linearClient) resolveTeam(ctx context.Context, key string) (string, error) {
	var empty string
	data, graphQLErrors, err := c.request(ctx,
		`query Teams($key:String!){teams(filter:{key:{eq:$key}}){nodes{id key}}}`, map[string]any{"key": key})
	if err != nil {
		return empty, err
	}
	if len(graphQLErrors) > 0 {
		return empty, linearError(errLinearGraphQL)
	}
	if data.Teams != nil && data.Teams.Nodes != nil && len(data.Teams.Nodes) == 0 {
		return "", linearError(errLinearUnknownTeam)
	}
	if data.Teams == nil || len(data.Teams.Nodes) != 1 || data.Teams.Nodes[0].ID == "" {
		return empty, linearError(errLinearMalformedResponse)
	}
	return data.Teams.Nodes[0].ID, nil
}

func (c *linearClient) resolveWorkflowState(ctx context.Context, teamID, name string) (string, error) {
	var empty string
	data, graphQLErrors, err := c.request(ctx,
		`query WorkflowStates($teamId:ID!,$name:String!){workflowStates(filter:{team:{id:{eq:$teamId}},name:{eq:$name}}){nodes{id name}}}`,
		map[string]any{"teamId": teamID, "name": name})
	if err != nil {
		return empty, err
	}
	if len(graphQLErrors) > 0 {
		return empty, linearError(errLinearGraphQL)
	}
	if data.WorkflowStates == nil || len(data.WorkflowStates.Nodes) != 1 || data.WorkflowStates.Nodes[0].ID == "" {
		return empty, linearError(errLinearMalformedResponse)
	}
	return data.WorkflowStates.Nodes[0].ID, nil
}

func (c *linearClient) request(ctx context.Context, query string, variables map[string]any) (*linearGraphQLData, []linearGraphQLError, error) {
	if strings.TrimSpace(c.apiKey) == "" {
		return nil, []linearGraphQLError(nil), linearError(errLinearInvalidConfig)
	}
	body, err := json.Marshal(linearGraphQLRequest{Query: query, Variables: variables})
	if err != nil {
		return nil, []linearGraphQLError(nil), linearError(errLinearProviderRejected)
	}
	response, err := c.http.Post(ctx, linearEndpoint, map[string]string{
		"Authorization": c.apiKey,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
	}, string(body), linearMaxBodyBytes)
	if err != nil {
		if ctx.Err() != nil {
			return nil, []linearGraphQLError(nil), fmt.Errorf("linear request interrupted: %w", ctx.Err())
		}
		return nil, []linearGraphQLError(nil), linearError(errLinearTransport)
	}
	if response.Truncated {
		return nil, []linearGraphQLError(nil), linearError(errLinearResponseTooLarge)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, []linearGraphQLError(nil), linearError(errLinearTransport)
	}
	var envelope linearGraphQLResponse
	if json.Unmarshal([]byte(response.Body), &envelope) != nil {
		return nil, []linearGraphQLError(nil), linearError(errLinearMalformedResponse)
	}
	if envelope.Data == nil {
		if len(envelope.Errors) > 0 {
			return &linearGraphQLData{}, envelope.Errors, nil
		}
		return nil, []linearGraphQLError(nil), linearError(errLinearMalformedResponse)
	}
	return envelope.Data, envelope.Errors, nil
}

func validLinearIssue(issue *linearIssue) bool {
	return issue.ID != "" && issue.Identifier != ""
}

func linearIssueMutationResult(mutation *linearIssueMutation, graphQLErrors []linearGraphQLError) (map[string]any, error) {
	if mutation != nil && !mutation.Success {
		return nil, linearError(errLinearProviderRejected)
	}
	if len(graphQLErrors) > 0 {
		return nil, linearError(errLinearGraphQL)
	}
	if mutation == nil || mutation.Issue == nil || !validLinearIssue(mutation.Issue) {
		return nil, linearError(errLinearMalformedResponse)
	}
	issue := mutation.Issue
	status := ""
	if issue.State != nil {
		status = issue.State.Name
	}
	return map[string]any{"id": issue.ID, "key": issue.Identifier, "url": issue.URL, "status": status}, nil
}

func linearMutationInput(fields map[string]any) map[string]any {
	input := make(map[string]any, len(fields))
	for key, value := range fields {
		if key == "priority" {
			if priority, ok := value.(string); ok {
				input[key] = linearPriority(priority)
			}
			continue
		}
		input[key] = value
	}
	return input
}

func linearIssueMatches(issue *linearIssue, project, team, state string) bool {
	if project != "" && (issue.Project == nil || (issue.Project.ID != project && issue.Project.Name != project)) {
		return false
	}
	if team != "" && (issue.Team == nil || issue.Team.Key != team) {
		return false
	}
	if state != "" && (issue.State == nil || issue.State.Name != state) {
		return false
	}
	return true
}
