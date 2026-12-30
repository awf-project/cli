package webhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hookTarget = "https://hooks.example/edge/api/workflows/my%20pack/build%20%231/run"
	hookToken  = "token-marker"
	hookSecret = "secret-marker"
	hookLimit  = 64 * 1024
	hookConfig = `"config":{"url":"` + hookTarget + `","secret":"secret-marker"}`
	hookReply  = `{"id":1,"url":"https://api.github.com/response-marker","token":"token-marker",` + hookConfig + `}`
)

type hookDoer func(*http.Request) (*http.Response, error)

func (f hookDoer) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (f hookDoer) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type hookBody struct {
	io.Reader
	closed bool
}

func (body *hookBody) Close() error {
	body.closed = true
	return nil
}

func checkHookPrivacy(t *testing.T, data string) {
	t.Helper()
	for _, marker := range []string{hookToken, hookSecret, "header-marker", "response-marker", "transport-marker", hookTarget, "Bearer "} {
		assert.NotContains(t, data, marker)
	}
}

func captureHookDiagnostics(t *testing.T) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "diagnostics")
	require.NoError(t, err)
	stdout, stderr, writer := os.Stdout, os.Stderr, log.Writer()
	os.Stdout, os.Stderr = out, out
	log.SetOutput(out)
	t.Cleanup(func() {
		log.SetOutput(writer)
		os.Stdout, os.Stderr = stdout, stderr
		require.NoError(t, out.Close())
		data, readErr := os.ReadFile(out.Name())
		require.NoError(t, readErr)
		checkHookPrivacy(t, string(data))
		assert.Empty(t, string(data))
	})
}

func TestRegisterGitHubWebhook(t *testing.T) {
	captureHookDiagnostics(t)
	t.Setenv(hookAuthEnv, hookToken)
	t.Setenv("GH_TOKEN", "ambient-marker")
	t.Setenv("GITHUB_TOKEN", "ambient-marker")
	secret, empty := hookSecret, ""
	events := []any{"push", "pull_request"}
	const repo = "my org/repo#1"

	for _, tc := range []struct {
		name, provider, target, repository string
		events                             []any
		secret                             *string
	}{
		{"unsupported provider", "gitlab", hookTarget, repo, events, nil},
		{"missing repository", "github", hookTarget, "owner", events, nil},
		{"empty owner", "github", hookTarget, "/repo", events, nil},
		{"empty repo", "github", hookTarget, "owner/", events, nil},
		{"extra segment", "github", hookTarget, "owner/repo/more", events, nil},
		{"unsafe owner", "github", hookTarget, "../repo", events, nil},
		{"unsafe repo", "github", hookTarget, "owner/a%2Fb", events, nil},
		{"http target", "github", "http://hooks.example", repo, events, nil},
		{"out of range port", "github", "https://hooks.example:99999/run", repo, events, nil},
		{"raw space in target", "github", "https://hooks.example/a b", repo, events, nil},
		{"relative target", "github", "/relative", repo, events, nil},
		{"target credentials", "github", "https://user:secret-marker@hooks.example", repo, events, nil},
		{"unsafe target", "github", "https://hooks.example/%2e%2e/run", repo, events, nil},
		{"target query", "github", hookTarget + "?x=y", repo, events, nil},
		{"target fragment", "github", hookTarget + "#part", repo, events, nil},
		{"no events", "github", hookTarget, repo, []any{}, nil},
		{"empty event", "github", hookTarget, repo, []any{"push", ""}, nil},
		{"non-string event", "github", hookTarget, repo, []any{"push", 3}, nil},
		{"empty explicit secret", "github", hookTarget, repo, events, &empty},
		{"missing authorization", "github", hookTarget, repo, events, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "missing authorization" {
				t.Setenv(hookAuthEnv, "")
			}
			doer := hookDoer(func(*http.Request) (*http.Response, error) {
				t.Error("invalid input reached transport")
				return nil, errors.New("transport-marker")
			})
			id, url, err := registerGitHubWebhook(t.Context(), doer, tc.provider, tc.target, tc.repository, tc.events, tc.secret)
			assert.Empty(t, id)
			assert.Empty(t, url)
			require.Error(t, err)
			checkHookPrivacy(t, err.Error())
			assert.NotErrorIs(t, err, errProviderFailure)
			assert.NotErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
		})
	}

	for _, tc := range []struct {
		name, wantID string
		secret       *string
	}{
		{"without secret", "1", nil},
		{"explicit secret and exact large ID", "9007199254740993", &secret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			reply := strings.Replace(hookReply, `"id":1`, `"id":`+tc.wantID, 1)
			resp := &hookBody{Reader: strings.NewReader(reply)}
			calls := 0
			doer := hookDoer(func(req *http.Request) (*http.Response, error) {
				calls++
				assert.Same(t, ctx, req.Context())
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, "https://api.github.com/repos/my%20org/repo%231/hooks", req.URL.String())
				assert.Equal(t, []string{"Bearer " + hookToken}, req.Header.Values("Authorization"))
				assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
				assert.NotContains(t, fmt.Sprint(req.Header), hookSecret)
				payload, readErr := io.ReadAll(req.Body)
				require.NoError(t, readErr)
				require.NoError(t, req.Body.Close())
				extra := ""
				if tc.secret != nil {
					extra = `,"secret":"secret-marker"`
				}
				assert.JSONEq(t, `{"name":"web","active":true,"events":["push","pull_request"],
					"config":{"url":"`+hookTarget+`","content_type":"json","insecure_ssl":"0"`+extra+`}}`, string(payload))
				return &http.Response{StatusCode: http.StatusCreated, Body: resp, ContentLength: int64(len(reply))}, nil
			})
			id, url, err := registerGitHubWebhook(ctx, doer, "github", hookTarget, repo, events, tc.secret)
			require.NoError(t, err)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, hookTarget, url)
			assert.Equal(t, 1, calls)
			assert.True(t, resp.closed)
		})
	}

	full := hookReply + strings.Repeat(" ", hookLimit-len(hookReply))
	for _, tc := range []struct {
		name, reply string
		status      int
		length      int64
		readErr     error
		wantID      string
	}{
		{"at limit", full, 201, hookLimit, nil, "1"},
		{"unknown length", hookReply, 201, -1, nil, "1"},
		{"over limit", full + " ", 201, -1, nil, ""},
		{"late read failure", hookReply, 201, -1, io.ErrUnexpectedEOF, ""},
		{"premature clean EOF", hookReply, 201, int64(len(hookReply) + 1), nil, ""},
		{"declared zero length", hookReply, 201, 0, nil, ""},
		{"wrong success status", hookReply, 200, -1, nil, ""},
		{"provider rejection", "response-marker", 403, -1, nil, ""},
		{"malformed", "response-marker", 201, -1, nil, ""},
		{"truncated", strings.TrimSuffix(hookReply, "}"), 201, -1, nil, ""},
		{"trailing object", hookReply + " {}", 201, -1, nil, ""},
		{"missing callback", `{"id":1,"url":"` + hookTarget + `"}`, 201, -1, nil, ""},
		{"mismatched callback", strings.Replace(hookReply, hookTarget, hookTarget+"/other", 1), 201, -1, nil, ""},
		{"missing ID", `{` + hookConfig + `}`, 201, -1, nil, ""},
		{"null ID", `{"id":null,` + hookConfig + `}`, 201, -1, nil, ""},
		{"quoted ID", `{"id":"1",` + hookConfig + `}`, 201, -1, nil, ""},
		{"zero ID", `{"id":0,` + hookConfig + `}`, 201, -1, nil, ""},
		{"zero ID followed by ID alias", `{"id":0,"ID":1,` + hookConfig + `}`, 201, -1, nil, ""},
		{"mismatch followed by URL alias", `{"id":1,"config":{"url":"` + hookTarget + `/other","URL":"` + hookTarget + `"}}`, 201, -1, nil, ""},
		{"negative ID", `{"id":-1,` + hookConfig + `}`, 201, -1, nil, ""},
		{"fractional ID", `{"id":1.5,` + hookConfig + `}`, 201, -1, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &hookBody{Reader: strings.NewReader(tc.reply)}
			if tc.readErr != nil {
				body.Reader = io.MultiReader(body.Reader, iotest.ErrReader(tc.readErr))
			}
			calls := 0
			doer := hookDoer(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: tc.status, ContentLength: tc.length, Body: body,
					Header: http.Header{"X-Request-Id": {"header-marker"}},
				}, nil
			})
			id, url, err := registerGitHubWebhook(t.Context(), doer, "github", hookTarget, repo, events, &secret)
			assert.Equal(t, 1, calls)
			assert.True(t, body.closed)
			if tc.wantID != "" {
				require.NoError(t, err)
				assert.Equal(t, tc.wantID, id)
				assert.Equal(t, hookTarget, url)
				return
			}
			assertHookFailure(t, id, url, err, errProviderFailure)
		})
	}

	for _, tc := range []struct {
		name        string
		cause, want error
	}{
		{"transport failure", errors.New("connection failed"), errProviderFailure},
		{"wrapped cancellation", context.Canceled, context.Canceled},
		{"wrapped deadline", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			doer := hookDoer(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, fmt.Errorf("transport-marker token-marker secret-marker header-marker: %w", tc.cause)
			})
			id, url, err := registerGitHubWebhook(t.Context(), doer, "github", hookTarget, repo, events, &secret)
			assert.Equal(t, 1, calls)
			assertHookFailure(t, id, url, err, tc.want)
		})
	}

	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			body := &hookBody{Reader: strings.NewReader(hookReply)}
			transport := hookDoer(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Body != nil {
					require.NoError(t, req.Body.Close())
				}
				if calls > 1 {
					return nil, errors.New("redirect followed")
				}
				return &http.Response{
					StatusCode: status, Body: body, Request: req, ContentLength: -1,
					Header: http.Header{"Location": {"https://other.example/header-marker"}},
				}, nil
			})
			client := &http.Client{Transport: transport}
			id, url, err := registerGitHubWebhook(t.Context(), client, "github", hookTarget, repo, events, &secret)
			assert.Equal(t, 1, calls)
			assert.True(t, body.closed)
			assertHookFailure(t, id, url, err, errProviderFailure)
		})
	}
}

func assertHookFailure(t *testing.T, id, url string, err, want error) {
	t.Helper()
	assert.Empty(t, id)
	assert.Empty(t, url)
	require.ErrorIs(t, err, want)
	checkHookPrivacy(t, err.Error())
	if !errors.Is(want, errProviderFailure) {
		assert.NotErrorIs(t, err, errProviderFailure)
	}
}

func BenchmarkRegisterGitHubWebhook(b *testing.B) {
	b.Setenv(hookAuthEnv, hookToken)
	reply := hookReply + strings.Repeat(" ", hookLimit-len(hookReply))
	doer := hookDoer(func(*http.Request) (*http.Response, error) {
		return hookResponse(http.StatusCreated, reply), nil
	})
	b.SetBytes(int64(len(reply)))
	b.ReportAllocs()
	for b.Loop() {
		id, url, err := registerGitHubWebhook(b.Context(), doer, "github", hookTarget, "org/repo", []any{"push"}, nil)
		if err != nil || id != "1" || url != hookTarget {
			b.Fatalf("registration returned id=%q url=%q err=%v", id, url, err)
		}
	}
}
