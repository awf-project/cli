package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/awf-project/cli/pkg/httpx"
)

var (
	errProviderFailure = errors.New("webhook provider failure")
	positiveHookID     = regexp.MustCompile(`^[1-9]\d*$`)
)

func registerGitHubWebhook(ctx context.Context, doer httpx.HTTPDoer, provider, targetURL, repository string, events []any, secret *string) (webhookID, callbackURL string, err error) {
	if provider != "github" {
		return webhookID, callbackURL, errors.New("unsupported webhook provider")
	}
	if !validWebhookURL(targetURL, true) {
		return webhookID, callbackURL, errors.New("invalid webhook target URL")
	}
	owner, repo, ok := strings.Cut(repository, "/")
	if !ok || !safeSegment(owner) || !safeSegment(repo) {
		return webhookID, callbackURL, errors.New("invalid webhook repository")
	}
	payload, err := githubHookPayload(targetURL, events, secret)
	if err != nil {
		return webhookID, callbackURL, err
	}
	token := os.Getenv("AWF_WEBHOOK_GITHUB_TOKEN")
	if token == "" || strings.ContainsFunc(token, unicode.IsSpace) || strings.ContainsFunc(token, unicode.IsControl) {
		return webhookID, callbackURL, errors.New("invalid GitHub authorization")
	}
	endpoint := "https://api.github.com/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/hooks"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return webhookID, callbackURL, errors.New("invalid webhook request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return sendGitHubHook(doer, req, targetURL)
}

func githubHookPayload(targetURL string, events []any, secret *string) ([]byte, error) {
	if len(events) == 0 {
		return nil, errors.New("webhook events are required")
	}
	for _, value := range events {
		event, ok := value.(string)
		if !ok || strings.TrimSpace(event) == "" || !utf8.ValidString(event) {
			return nil, errors.New("invalid webhook event")
		}
	}
	config := map[string]string{"url": targetURL, "content_type": "json", "insecure_ssl": "0"}
	if secret != nil {
		if *secret == "" || !utf8.ValidString(*secret) {
			return nil, errors.New("invalid webhook secret")
		}
		config["secret"] = *secret
	}
	payload, err := json.Marshal(map[string]any{"name": "web", "active": true, "events": events, "config": config})
	if err != nil {
		return nil, errors.New("invalid webhook payload")
	}
	return payload, nil
}

func rejectHookRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func sendGitHubHook(doer httpx.HTTPDoer, req *http.Request, targetURL string) (id, callback string, err error) {
	if client, ok := doer.(*http.Client); ok {
		// Restrict redirects for this request without changing a shared client.
		local := *client
		local.CheckRedirect = rejectHookRedirect
		doer = &local
	}
	resp, err := doer.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return id, callback, hookRequestError(err)
	}
	if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusCreated {
		return id, callback, errProviderFailure
	}

	// Read past the limit and verify framing before accepting even a valid JSON prefix.
	const limit = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return id, callback, hookRequestError(err)
	}
	if len(data) > limit || (resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength) {
		return id, callback, errProviderFailure
	}

	// Map lookups keep differently cased fields from overriding GitHub's exact keys.
	var reply, config map[string]json.RawMessage
	if json.Unmarshal(data, &reply) != nil || !positiveHookID.Match(reply["id"]) {
		return id, callback, errProviderFailure
	}
	if json.Unmarshal(reply["config"], &config) != nil || json.Unmarshal(config["url"], &callback) != nil || callback != targetURL {
		return "", "", errProviderFailure
	}
	return string(reply["id"]), targetURL, nil
}

func hookRequestError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errProviderFailure
	}
}
