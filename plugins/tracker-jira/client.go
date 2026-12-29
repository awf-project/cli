package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/awf-project/cli/pkg/httpx"
)

const jiraMaxBodyBytes int64 = 4 * 1024 * 1024

func newJiraClient(config jiraConfig, doer httpx.HTTPDoer) *jiraClient {
	config.baseURL = strings.TrimRight(strings.TrimSpace(config.baseURL), "/")
	var client *httpx.Client
	if doer != nil {
		client = httpx.NewClient(httpx.WithDoer(doer))
	} else {
		client = httpx.NewClient(httpx.WithDoer(&http.Client{
			Transport: http.DefaultTransport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}))
	}
	return &jiraClient{config: config, http: client, discoveryGate: make(chan struct{}, 1)}
}

func (c *jiraClient) getIssue(ctx context.Context, idOrKey string) (map[string]any, error) {
	segment, err := jiraPathSegment(idOrKey)
	if err != nil {
		return nil, jiraError(errJiraProviderRejected)
	}
	var issue jiraIssue
	err = c.requestJSON(ctx, http.MethodGet, "/issue/"+segment+"?fields=summary,status,description,assignee", nil, http.StatusOK, &issue)
	if err != nil {
		return nil, err
	}
	if issue.ID == "" || issue.Key == "" {
		return nil, jiraError(errJiraMalformedResponse)
	}
	return jiraIssueCanonical(issue, c.config.baseURL), nil
}

func (c *jiraClient) createIssue(ctx context.Context, fields map[string]any) (map[string]any, error) {
	if err := c.discover(ctx); err != nil {
		return nil, err
	}
	prepared := c.prepareFields(fields)
	var created jiraIssueResponse
	if err := c.requestJSON(ctx, http.MethodPost, "/issue", map[string]any{"fields": prepared}, http.StatusCreated, &created); err != nil {
		return nil, err
	}
	if created.ID == "" || created.Key == "" {
		return nil, jiraError(errJiraMalformedResponse)
	}
	return map[string]any{"id": created.ID, "key": created.Key, "url": c.config.baseURL + "/browse/" + url.PathEscape(created.Key)}, nil
}

func (c *jiraClient) updateIssue(ctx context.Context, idOrKey string, fields map[string]any) (map[string]any, error) {
	segment, err := jiraPathSegment(idOrKey)
	if err != nil {
		return nil, jiraError(errJiraProviderRejected)
	}
	issue, err := c.getIssue(ctx, idOrKey)
	if err != nil {
		return nil, err
	}
	if err := c.requestJSON(ctx, http.MethodPut, "/issue/"+segment, map[string]any{"fields": c.prepareFields(fields)}, http.StatusNoContent, nil); err != nil {
		return nil, err
	}
	return map[string]any{"id": issue["id"], "key": issue["key"]}, nil
}

type jiraTransitionPreference int

const (
	preferTransitionName jiraTransitionPreference = iota
	preferTargetStatus
)

func selectJiraTransition(options []jiraTransition, value string, preference jiraTransitionPreference) jiraTransition {
	var fallback *jiraTransition
	for i := range options {
		candidate := &options[i]
		primary, secondary := candidate.Name, candidate.To.Name
		if preference == preferTargetStatus {
			primary, secondary = secondary, primary
		}
		if primary == value {
			return *candidate
		}
		if fallback == nil && secondary == value {
			fallback = candidate
		}
	}
	if fallback != nil {
		return *fallback
	}
	return jiraTransition{}
}

func (c *jiraClient) transition(ctx context.Context, idOrKey, name string, preference jiraTransitionPreference, fields map[string]any) (map[string]any, error) {
	segment, err := jiraPathSegment(idOrKey)
	if err != nil {
		return nil, jiraError(errJiraProviderRejected)
	}
	path := "/issue/" + segment + "/transitions"
	lookup := path
	if len(fields) > 0 {
		lookup += "?expand=transitions.fields"
	}
	var available jiraTransitionsResponse
	if lookupErr := c.requestJSON(ctx, http.MethodGet, lookup, nil, http.StatusOK, &available); lookupErr != nil {
		return nil, lookupErr
	}
	if available.Transitions == nil {
		return nil, jiraError(errJiraMalformedResponse)
	}
	selected := selectJiraTransition(*available.Transitions, name, preference)
	if selected.ID == "" {
		return nil, jiraError(errJiraProviderRejected)
	}
	// Keep combined updates to one mutation. Never retry as a separate edit.
	for key := range fields {
		if _, allowed := selected.Fields[key]; !allowed || (selected.HasScreen != nil && !*selected.HasScreen) {
			return nil, jiraError(errJiraTransitionFields)
		}
	}
	issue, err := c.getIssue(ctx, idOrKey)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"transition": map[string]any{"id": selected.ID}}
	if len(fields) > 0 {
		payload["fields"] = c.prepareFields(fields)
	}
	if err := c.requestJSON(ctx, http.MethodPost, path, payload, http.StatusNoContent, nil); err != nil {
		return nil, err
	}
	return map[string]any{"id": issue["id"], "key": issue["key"], "status": selected.To.Name}, nil
}

func (c *jiraClient) addComment(ctx context.Context, idOrKey, body string) (map[string]any, error) {
	segment, err := jiraPathSegment(idOrKey)
	if err != nil {
		return nil, jiraError(errJiraProviderRejected)
	}
	if err := c.discover(ctx); err != nil {
		return nil, err
	}
	commentBody := any(body)
	if c.deployment == jiraDeploymentCloud {
		commentBody = jiraADF(body)
	}
	var comment jiraCommentResponse
	if err := c.requestJSON(ctx, http.MethodPost, "/issue/"+segment+"/comment", map[string]any{"body": commentBody}, http.StatusCreated, &comment); err != nil {
		return nil, err
	}
	if comment.ID == "" {
		return nil, jiraError(errJiraMalformedResponse)
	}
	return map[string]any{"comment_id": comment.ID}, nil
}

func (c *jiraClient) search(ctx context.Context, query, project, status string, maxResults int) (jiraSearchResult, error) {
	if maxResults == 0 {
		maxResults = 50
	}
	if maxResults < 0 {
		return jiraSearchResult{}, jiraError(errJiraProviderRejected)
	}
	literal := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	escapeText := func(value string) string {
		const special = `+-&|!(){}[]^~*?:/\\"`
		var b strings.Builder
		for _, r := range value {
			if strings.ContainsRune(special, r) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		return literal.Replace(b.String())
	}
	jql := `text ~ "` + escapeText(query) + `"`
	if project != "" {
		jql += ` AND project = "` + literal.Replace(project) + `"`
	}
	if status != "" {
		jql += ` AND status = "` + literal.Replace(status) + `"`
	}
	return c.searchJQL(ctx, jql, maxResults)
}

func (c *jiraClient) jqlSearch(ctx context.Context, jql string, maxResults int) (jiraSearchResult, error) {
	if strings.TrimSpace(jql) == "" || maxResults <= 0 {
		return jiraSearchResult{}, jiraError(errJiraProviderRejected)
	}
	return c.searchJQL(ctx, jql, maxResults)
}

func (c *jiraClient) linkIssues(ctx context.Context, inwardKey, outwardKey, linkType string) (bool, error) {
	for _, value := range []string{inwardKey, outwardKey} {
		if _, err := jiraPathSegment(value); err != nil {
			return false, jiraError(errJiraProviderRejected)
		}
	}
	payload := map[string]any{
		"type":         map[string]any{"name": linkType},
		"inwardIssue":  map[string]any{"key": inwardKey},
		"outwardIssue": map[string]any{"key": outwardKey},
	}
	if err := c.requestJSON(ctx, http.MethodPost, "/issueLink", payload, http.StatusCreated, nil); err != nil {
		return false, err
	}
	return true, nil
}

func jiraError(cause error) error { return &jiraFailure{cause: cause} }

func (c *jiraClient) valid() bool {
	if strings.TrimSpace(c.config.baseURL) == "" || (!c.config.bearer && strings.TrimSpace(c.config.email) == "") || strings.TrimSpace(c.config.apiToken) == "" {
		return false
	}
	parsed, err := url.Parse(c.config.baseURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	addr, err := netip.ParseAddr(parsed.Hostname())
	return parsed.Scheme == "http" && err == nil && addr.IsLoopback()
}

func (c *jiraClient) headers() map[string]string {
	authorization := "Bearer " + c.config.apiToken
	if !c.config.bearer {
		authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.config.email+":"+c.config.apiToken))
	}
	return map[string]string{"Authorization": authorization, "Content-Type": "application/json", "Accept": "application/json"}
}

func (c *jiraClient) discover(ctx context.Context) error {
	if !c.valid() {
		return jiraError(errJiraInvalidConfig)
	}
	// Serialize discovery without making other callers outlive their contexts.
	select {
	case c.discoveryGate <- struct{}{}:
		defer func() { <-c.discoveryGate }()
	case <-ctx.Done():
		return fmt.Errorf("jira discovery interrupted: %w", ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("jira discovery interrupted: %w", err)
	}
	if c.deployment != "" {
		return nil
	}
	response, err := c.http.Get(ctx, c.config.baseURL+"/rest/api/2/serverInfo", c.headers(), jiraMaxBodyBytes)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("jira discovery interrupted: %w", ctx.Err())
		}
		return jiraError(errJiraDiscovery)
	}
	if response.Truncated {
		return jiraError(errJiraResponseTooLarge)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return jiraError(errJiraDiscovery)
	}
	var info jiraServerInfo
	if json.Unmarshal([]byte(response.Body), &info) != nil || info.DeploymentType == "" {
		return jiraError(errJiraMalformedResponse)
	}
	switch jiraDeployment(info.DeploymentType) {
	case jiraDeploymentCloud, jiraDeploymentServer, jiraDeploymentDataCenter:
		c.deployment = jiraDeployment(info.DeploymentType)
		return nil
	default:
		return jiraError(errJiraUnsupportedDeployment)
	}
}

func (c *jiraClient) apiPrefix(ctx context.Context) (string, error) {
	if err := c.discover(ctx); err != nil {
		return "", err
	}
	if c.deployment == jiraDeploymentCloud {
		return "/rest/api/3", nil
	}
	return "/rest/api/2", nil
}

func (c *jiraClient) requestJSON(ctx context.Context, method, path string, payload any, wantStatus int, output any) error {
	prefix, err := c.apiPrefix(ctx)
	if err != nil {
		return err
	}
	body := ""
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return jiraError(errJiraProviderRejected)
		}
		body = string(encoded)
	}
	response, err := c.http.Do(ctx, method, c.config.baseURL+prefix+path, c.headers(), body, jiraMaxBodyBytes)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				return fmt.Errorf("jira request interrupted: %w", ctx.Err())
			}
			return fmt.Errorf("jira request interrupted: %w", err)
		}
		return jiraError(errJiraTransport)
	}
	if response.Truncated {
		return jiraError(errJiraResponseTooLarge)
	}
	if response.StatusCode != wantStatus {
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
			return jiraError(errJiraProviderRejected)
		default:
			return jiraError(errJiraTransport)
		}
	}
	if output == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(response.Body), output); err != nil {
		return jiraError(errJiraMalformedResponse)
	}
	return nil
}

func (c *jiraClient) prepareFields(fields map[string]any) map[string]any {
	prepared := make(map[string]any, len(fields))
	for key, value := range fields {
		prepared[key] = value
	}
	if description, ok := prepared["description"].(string); ok && c.deployment == jiraDeploymentCloud {
		prepared["description"] = jiraADF(description)
	}
	if account, ok := prepared["assignee"].(map[string]any); ok && c.deployment != jiraDeploymentCloud {
		prepared["assignee"] = map[string]any{"name": account["accountId"]}
	}
	if priority, ok := prepared["priority"].(string); ok {
		if name := jiraPriorityName(priority); name != "" {
			prepared["priority"] = map[string]any{"name": name}
		}
	}
	return prepared
}

//nolint:gocognit // Token and offset pagination intentionally share one bounded loop to keep their stop rules aligned.
func (c *jiraClient) searchJQL(ctx context.Context, jql string, maxResults int) (jiraSearchResult, error) {
	if err := c.discover(ctx); err != nil {
		return jiraSearchResult{}, err
	}
	result := jiraSearchResult{Issues: make([]map[string]any, 0, min(maxResults, 100))}
	seen := make(map[string]bool)
	nextToken := ""
	startAt := 0
	for len(result.Issues) < maxResults {
		remaining := maxResults - len(result.Issues)
		payload := map[string]any{"jql": jql, "fields": []string{"summary", "status", "description", "assignee"}, "maxResults": maxResults}
		path := "/search"
		if c.deployment == jiraDeploymentCloud {
			path = "/search/jql"
			if nextToken != "" {
				payload["nextPageToken"] = nextToken
			}
		} else {
			payload["startAt"] = startAt
		}
		var page jiraSearchResponse
		if err := c.requestJSON(ctx, http.MethodPost, path, payload, http.StatusOK, &page); err != nil {
			return jiraSearchResult{}, err
		}
		if page.Issues == nil {
			return jiraSearchResult{}, jiraError(errJiraMalformedResponse)
		}
		issues := *page.Issues
		if len(issues) > remaining {
			issues = issues[:remaining]
		}
		for i := range issues {
			if issues[i].ID == "" || issues[i].Key == "" {
				return jiraSearchResult{}, jiraError(errJiraMalformedResponse)
			}
		}
		canonical := jiraSearchCanonical(issues, c.config.baseURL)
		result.Issues = append(result.Issues, canonical...)
		if len(result.Issues) >= maxResults {
			break
		}
		if c.deployment == jiraDeploymentCloud {
			if page.NextPageToken == "" {
				break
			}
			if seen[page.NextPageToken] {
				return jiraSearchResult{}, jiraError(errJiraMalformedResponse)
			}
			seen[page.NextPageToken] = true
			nextToken = page.NextPageToken
		} else {
			if len(issues) == 0 {
				break
			}
			if page.Total == nil {
				return jiraSearchResult{}, jiraError(errJiraMalformedResponse)
			}
			startAt += len(*page.Issues)
			if startAt >= *page.Total {
				break
			}
		}
	}
	result.Total = len(result.Issues)
	return result, nil
}
