package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

var (
	positiveID           = regexp.MustCompile(`^[1-9]\d*$`)
	errUnconfirmedWrite  = errors.New("unconfirmed GitHub write target")
	errUnconfirmedLookup = errors.New("inconsistent pull request lookup")
)

func writeText(inputs map[string]any, field string) string {
	value, _ := inputs[field].(string) //nolint:errcheck // Preparation validates supplied values. Omitted text defaults to empty.
	return value
}

func withRepository(args []string, repo string) []string {
	if repo != "" {
		return append(args, "--repo", repo)
	}
	return args
}

func (p *GitHubOperationProvider) handleCreatePR(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	head := strings.TrimSpace(writeText(inputs, "head"))
	repo := strings.TrimSpace(writeText(inputs, "repo"))
	args := []string{
		"pr", "create", "--title", strings.TrimSpace(writeText(inputs, "title")),
		"--head", head, "--base", strings.TrimSpace(writeText(inputs, "base")), "--body", writeText(inputs, "body"),
	}
	args = withRepository(args, repo)
	if draft, ok := inputs["draft"].(bool); ok && draft {
		args = append(args, "--draft")
	}

	out, err := p.runner.RunGH(ctx, args)
	if err != nil {
		if errors.Is(err, errPRAlreadyExists) && ctx.Err() == nil {
			return p.fetchExistingPR(ctx, head, repo)
		}
		return p.runnerFailure(ctx, "github.create_pr", args, err, map[string]any{})
	}
	target := strings.TrimSpace(string(out))
	number, err := confirmedNumber(target, repo, "pull")
	if err != nil {
		return p.runnerFailure(ctx, "github.create_pr", args, err, map[string]any{})
	}
	if p.logger != nil {
		p.logger.Info("PR created")
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
		"number": number, "url": target, "already_exists": "false",
	}}, nil
}

func (p *GitHubOperationProvider) fetchExistingPR(ctx context.Context, head, repo string) (*pluginmodel.OperationResult, error) {
	const operation = "github.create_pr lookup"
	args := withRepository([]string{"pr", "view", head, "--json", "number,url"}, repo)
	out, err := p.runner.RunGH(ctx, args)
	if err != nil {
		return p.runnerFailure(ctx, operation, args, err, nil)
	}
	var response struct {
		Number json.RawMessage `json:"number"`
		URL    string          `json:"url"`
	}
	if !utf8.Valid(out) || json.Unmarshal(out, &response) != nil {
		return p.runnerFailure(ctx, operation, args, errUnconfirmedLookup, nil)
	}
	number, err := confirmedNumber(response.URL, repo, "pull")
	// Compare the raw JSON integer token to avoid rounding large identifiers or accepting quoted numbers.
	if err != nil || string(response.Number) != number {
		return p.runnerFailure(ctx, operation, args, errUnconfirmedLookup, nil)
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{
		"number": number, "url": response.URL, "already_exists": "true",
	}}, nil
}

func (p *GitHubOperationProvider) handleCreateIssue(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	repo := strings.TrimSpace(writeText(inputs, "repo"))
	args := []string{"issue", "create", "--title", strings.TrimSpace(writeText(inputs, "title")), "--body", writeText(inputs, "body")}
	args = withRepository(args, repo)
	for _, label := range toStringSlice(inputs["labels"]) {
		args = append(args, "--label", label)
	}
	for _, assignee := range toStringSlice(inputs["assignees"]) {
		args = append(args, "--assignee", assignee)
	}
	out, err := p.runner.RunGH(ctx, args)
	if err != nil {
		return p.runnerFailure(ctx, "github.create_issue", args, err, map[string]any{})
	}
	target := strings.TrimSpace(string(out))
	number, err := confirmedNumber(target, repo, "issues")
	if err != nil {
		return p.runnerFailure(ctx, "github.create_issue", args, err, map[string]any{})
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"number": number, "url": target}}, nil
}

func (p *GitHubOperationProvider) handleAddLabels(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	number := formatNumber(inputs["number"])
	if number == "" {
		return nil, invalidInput("number", "provide a positive integer")
	}
	labels := toStringSlice(inputs["labels"])
	args := []string{"issue", "edit", number}
	for _, label := range labels {
		args = append(args, "--add-label", label)
	}
	args = withRepository(args, strings.TrimSpace(writeText(inputs, "repo")))
	if _, err := p.runner.RunGH(ctx, args); err != nil {
		return p.runnerFailure(ctx, "github.add_labels", args, err, map[string]any{})
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"labels": strings.Join(labels, ",")}}, nil
}

func (p *GitHubOperationProvider) handleAddComment(ctx context.Context, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	number := formatNumber(inputs["number"])
	if number == "" {
		return nil, invalidInput("number", "provide a positive integer")
	}
	repo := strings.TrimSpace(writeText(inputs, "repo"))
	args := withRepository([]string{"issue", "comment", number, "--body", writeText(inputs, "body")}, repo)
	out, err := p.runner.RunGH(ctx, args)
	if err != nil {
		return p.runnerFailure(ctx, "github.add_comment", args, err, map[string]any{})
	}
	target := strings.TrimSpace(string(out))
	id, err := confirmedNumber(target, repo, "")
	if err != nil || id != number {
		return p.runnerFailure(ctx, "github.add_comment", args, errUnconfirmedWrite, map[string]any{})
	}
	_, fragment, _ := strings.Cut(target, "#")
	commentID, found := strings.CutPrefix(fragment, "issuecomment-")
	if !found || !positiveID.MatchString(commentID) {
		commentID = ""
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"comment_id": commentID, "url": target}}, nil
}

// An empty kind permits comments on either issues or pull requests.
func confirmedNumber(target, repo, kind string) (number string, err error) {
	// url.Parse handles fragments separately, so check the entire URL for raw controls first.
	if strings.IndexFunc(target, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return number, errUnconfirmedWrite
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || !utf8.ValidString(target) ||
		(kind != "" && strings.Contains(target, "#")) {
		return number, errUnconfirmedWrite
	}
	// Split before unescaping so an encoded separator cannot change the path structure.
	parts := strings.Split(strings.TrimPrefix(parsed.EscapedPath(), "/"), "/")
	if len(parts) != 4 || !positiveID.MatchString(parts[3]) {
		return number, errUnconfirmedWrite
	}
	if (parts[2] != "issues" && parts[2] != "pull") || (kind != "" && parts[2] != kind) {
		return number, errUnconfirmedWrite
	}
	for i := range 2 {
		segment, decodeErr := url.PathUnescape(parts[i])
		if decodeErr != nil || segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "/\\") {
			return number, errUnconfirmedWrite
		}
		parts[i] = segment
	}
	if !matchesRepository(parsed.Host, parts[0], parts[1], repo) {
		return number, errUnconfirmedWrite
	}
	return parts[3], nil
}

func matchesRepository(host, owner, name, repo string) bool {
	// Checkout detection may select an Enterprise host without an explicit repository.
	expectedHost := os.Getenv("GH_HOST")
	if repo == "" {
		return expectedHost == "" || strings.EqualFold(expectedHost, host)
	}
	parts := strings.Split(repo, "/")
	if len(parts) == 3 {
		expectedHost, parts = parts[0], parts[1:]
	} else if expectedHost == "" {
		expectedHost = "github.com"
	}
	return len(parts) == 2 && strings.EqualFold(expectedHost, host) &&
		strings.EqualFold(parts[0], owner) && strings.EqualFold(parts[1], name)
}
