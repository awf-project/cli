package notifierslack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type slackDoerFunc func(*http.Request) (*http.Response, error)

func (f slackDoerFunc) Do(request *http.Request) (*http.Response, error) {
	return f(request)
}

type slackRecordingLogger struct {
	retry.Logger
	entries []slackLogEntry
}

type slackLogEntry struct {
	message string
	fields  []any
}

func (l *slackRecordingLogger) Debug(message string, fields ...any) {
	l.entries = append(l.entries, slackLogEntry{message: message, fields: append([]any(nil), fields...)})
}

func (l *slackRecordingLogger) Info(message string, fields ...any) {
	l.entries = append(l.entries, slackLogEntry{message: message, fields: append([]any(nil), fields...)})
}

func slackResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readSlackRequestBody(t *testing.T, request *http.Request) string {
	t.Helper()
	body, err := io.ReadAll(request.Body)
	require.NoError(t, err)
	return string(body)
}

func TestSlackClientSendsPortableRequests(t *testing.T) {
	token := "xoxb-token-canary" //nolint:gosec // Controlled fake credential verifies confidential request handling.
	config := SlackConfig{Token: token}

	t.Run("send maps blocks and truncates text by Unicode code point", func(t *testing.T) {
		texts := []struct {
			name string
			text string
			want string
		}{
			{name: "exact boundary", text: strings.Repeat("界", 4000), want: strings.Repeat("界", 4000)},
			{name: "over boundary", text: strings.Repeat("界", 4000) + "suffix-canary", want: strings.Repeat("界", 4000)},
		}
		for _, test := range texts {
			t.Run(test.name, func(t *testing.T) {
				var request *http.Request
				client := NewClient(slackDoerFunc(func(got *http.Request) (*http.Response, error) {
					request = got
					return slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`), nil
				}), nil)

				result, err := client.send(context.Background(), config, map[string]any{
					"channel": "C123", "text": test.text, "thread_id": "170.1",
					"rich": map[string]any{"blocks": []any{map[string]any{"type": "divider"}}},
				})

				require.NoError(t, err)
				require.NotNil(t, request)
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "https://slack.com/api/chat.postMessage", request.URL.String())
				assert.Equal(t, "Bearer "+token, request.Header.Get("Authorization"))
				assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
				body := readSlackRequestBody(t, request)
				assert.Contains(t, body, `"channel":"C123"`)
				assert.Contains(t, body, `"thread_ts":"170.1"`)
				assert.Contains(t, body, `"blocks":[{"type":"divider"}]`)
				assert.Contains(t, body, `"text":"`+test.want+`"`)
				assert.NotContains(t, body, "suffix-canary")
				assert.Equal(t, map[string]any{"message_id": "171.2", "channel": "C123"}, result)
			})
		}
	})

	t.Run("update and react use portable identifiers", func(t *testing.T) {
		requests := make([]*http.Request, 0, 2)
		bodies := make([]string, 0, 2)
		client := NewClient(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
			requests = append(requests, request)
			bodies = append(bodies, readSlackRequestBody(t, request))
			if strings.HasSuffix(request.URL.Path, "chat.update") {
				return slackResponse(http.StatusOK, `{"ok":true,"ts":"172.3"}`), nil
			}
			return slackResponse(http.StatusOK, `{"ok":true}`), nil
		}), nil)

		updated, err := client.update(context.Background(), config, map[string]any{
			"channel": "C123", "message_id": "172.3", "text": "updated",
			"rich": map[string]any{"blocks": []any{map[string]any{"type": "section"}}},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"message_id": "172.3"}, updated)
		reacted, err := client.react(context.Background(), config, map[string]any{
			"channel": "C123", "message_id": "172.3", "emoji": "eyes",
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"ok": true}, reacted)

		require.Len(t, requests, 2)
		assert.Equal(t, http.MethodPost, requests[0].Method)
		assert.Equal(t, "https://slack.com/api/chat.update", requests[0].URL.String())
		assert.JSONEq(t, `{"channel":"C123","ts":"172.3","text":"updated","blocks":[{"type":"section"}]}`, bodies[0])
		assert.Equal(t, http.MethodPost, requests[1].Method)
		assert.Equal(t, "https://slack.com/api/reactions.add", requests[1].URL.String())
		assert.JSONEq(t, `{"channel":"C123","timestamp":"172.3","name":"eyes"}`, bodies[1])
		for _, request := range requests {
			assert.Equal(t, "Bearer "+token, request.Header.Get("Authorization"))
			assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
		}
	})
}

func TestSlackClientConstructorUsesProductionDefaults(t *testing.T) {
	client := NewClient(nil, nil)

	require.NotNil(t, client)
	assert.NotNil(t, client.http, "nil doer selects httpx.NewClient without issuing a request")
	assert.Nil(t, client.logger, "nil logging is a valid production default")
}

func TestSlackClientConstructorWaiterHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := NewClient(nil, nil).wait(ctx, time.Second)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestSlackClientReadsThreadReplies(t *testing.T) {
	token := "xoxb-thread-token" //nolint:gosec // Controlled fake credential verifies bearer request mapping.
	config := SlackConfig{Token: token}

	t.Run("paginates in order and filters only the parent", func(t *testing.T) {
		var requests []*http.Request
		callerContext := context.WithValue(context.Background(), struct{ name string }{"thread replies"}, "caller") //nolint:staticcheck // controlled context identity test
		client := NewClient(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
			assert.Same(t, callerContext, request.Context())
			requests = append(requests, request)
			if len(requests) == 1 {
				return slackResponse(http.StatusOK, `{"ok":true,"messages":[{"ts":"100","text":"parent","user":"U0"},{"ts":"101","thread_ts":"100","text":"first","user":"U1"}],"has_more":true,"response_metadata":{"next_cursor":"cursor +/="}}`), nil
			}
			return slackResponse(http.StatusOK, `{"ok":true,"messages":[{"ts":"102","text":"second"},{"ts":"103","thread_ts":"100","text":"third","user":"U3"}],"response_metadata":{"next_cursor":""}}`), nil
		}), nil)

		result, err := client.threadReplies(callerContext, config, map[string]any{
			"channel": "C123", "thread_id": "100",
		})

		require.NoError(t, err)
		require.Len(t, requests, 2)
		for _, request := range requests {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Equal(t, "/api/conversations.replies", request.URL.Path)
			assert.Equal(t, "C123", request.URL.Query().Get("channel"))
			assert.Equal(t, "200", request.URL.Query().Get("limit"))
			assert.Equal(t, "100", request.URL.Query().Get("ts"))
			assert.Equal(t, "Bearer "+token, request.Header.Get("Authorization"))
		}
		assert.Empty(t, requests[0].URL.Query().Get("cursor"))
		assert.Equal(t, "cursor +/=", requests[1].URL.Query().Get("cursor"))
		assert.Equal(t, []any{
			map[string]any{"message_id": "101", "thread_id": "100", "text": "first", "user": "U1"},
			map[string]any{"message_id": "102", "thread_id": "100", "text": "second", "user": ""},
			map[string]any{"message_id": "103", "thread_id": "100", "text": "third", "user": "U3"},
		}, result["replies"])
	})

	t.Run("rejects pagination cycles before requesting the same page twice", func(t *testing.T) {
		cursors := []string{"page-a", "page-b", "page-a", ""}
		calls := 0
		client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
			require.Less(t, calls, len(cursors))
			cursor := cursors[calls]
			calls++
			return slackResponse(http.StatusOK, fmt.Sprintf(`{"ok":true,"messages":[],"response_metadata":{"next_cursor":%q}}`, cursor)), nil
		}), nil)
		result, err := client.threadReplies(t.Context(), config, map[string]any{"channel": "C123", "thread_id": "100"})
		require.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.Nil(t, result)
		assert.Equal(t, 3, calls)
	})

	for _, tc := range []struct {
		name           string
		size, maxCalls int
	}{
		{"stops at 100 distinct pages", 0, 100},
		{"rejects over four MiB across pages", 512 * 1024, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			text := strings.Repeat("x", tc.size)
			client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				calls++
				require.LessOrEqual(t, calls, tc.maxCalls)
				return slackResponse(http.StatusOK, fmt.Sprintf(`{"ok":true,"messages":[{"ts":"%d","text":%q}],"response_metadata":{"next_cursor":"page%d"}}`, 100+calls, text, calls)), nil
			}), nil)
			result, err := client.threadReplies(t.Context(), config, map[string]any{"channel": "C123", "thread_id": "100"})
			require.ErrorIs(t, err, sdk.ErrOperationFailed)
			assert.Nil(t, result)
			assert.Equal(t, tc.maxCalls, calls)
		})
	}

	t.Run("rejects malformed required reply fields confidentially", func(t *testing.T) {
		cases := []string{
			`{"ok":true,"messages":[{"text":"missing ts"}]}`,
			`{"ok":true,"messages":null}`,
			`{"ok":true,"messages":[{"ts":"101","text":null}]}`,
			`{"ok":true,"messages":[{"ts":"101","text":"first"}],"has_more":true}`,
			`{"ok":true,"messages":[],"has_more":true,"response_metadata":{"next_cursor":""}}`,
			`{"ok":true,"messages":[],"response_metadata":{"next_cursor":null}}`,
			`{"ok":true,"messages":[{"ts":12,"text":"wrong ts"}]}`,
			`{"ok":true,"messages":[{"ts":"101"}]}`,
			`{"ok":true,"messages":[{"ts":"101","text":false}]}`,
			`{"ok":true,"messages":[{"ts":"101","text":"reply","user":42}]}`,
			`{"ok":true,"messages":{},"response_metadata":{"next_cursor":"payload-canary"}}`,
			`{"ok":true,"messages":[],"response_metadata":{"next_cursor":42}}`,
		}
		for _, body := range cases {
			client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				return slackResponse(http.StatusOK, body), nil
			}), nil)
			_, err := client.threadReplies(context.Background(), config, map[string]any{"channel": "C123", "thread_id": "100"})
			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrOperationFailed)
			assert.Equal(t, "notifier-slack: operation failed: thread_replies", err.Error())
			assert.NotContains(t, err.Error(), token)
			assert.NotContains(t, err.Error(), "payload-canary")
		}
	})
}

func TestSlackClientUploadsExternalFiles(t *testing.T) {
	var requests []*http.Request
	var bodies []string
	callerContext := context.WithValue(context.Background(), struct{ name string }{"upload"}, "caller") //nolint:staticcheck // controlled context identity test
	responses := []string{
		`{"ok":true,"upload_url":"https://uploads.slack.test/v1/file","file_id":"F123"}`,
		`uploaded`,
		`{"ok":true,"files":[{"id":"F123","name":"report.txt","title":"Quarterly report"}]}`,
		`{"ok":true,"file":{"id":"F123","title":"Published report","permalink":"https://workspace.slack.com/files/F123"}}`,
	}
	client := NewClient(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
		assert.Same(t, callerContext, request.Context())
		requests = append(requests, request)
		bodies = append(bodies, readSlackRequestBody(t, request))
		return slackResponse(http.StatusOK, responses[len(requests)-1]), nil
	}), nil)
	t.Run("rejects invalid required stages without repeating successful work", testSlackClientUploadsExternalFilesRejectsInvalidStages)

	result, err := client.upload(callerContext, SlackConfig{Token: "xoxb-upload"}, map[string]any{ //nolint:gosec // Controlled fake credential verifies upload authorization.
		"channel": "C123", "filename": "report & notes.txt", "content": "raw-界-content",
		"title": "Quarterly report", "initial_comment": "see attached", "thread_id": "100",
	})

	require.NoError(t, err)
	require.Len(t, requests, 4)
	assert.Equal(t, []string{http.MethodPost, http.MethodPost, http.MethodPost, http.MethodGet}, []string{
		requests[0].Method, requests[1].Method, requests[2].Method, requests[3].Method,
	})
	assert.Equal(t, "https://slack.com/api/files.getUploadURLExternal", requests[0].URL.String())
	assert.Equal(t, "Bearer xoxb-upload", requests[0].Header.Get("Authorization"))
	assert.Equal(t, "application/x-www-form-urlencoded", requests[0].Header.Get("Content-Type"))
	acquire, err := url.ParseQuery(bodies[0])
	require.NoError(t, err)
	assert.Equal(t, "report & notes.txt", acquire.Get("filename"))
	assert.Equal(t, "15", acquire.Get("length"))
	assert.Equal(t, "https://uploads.slack.test/v1/file", requests[1].URL.String())
	assert.Empty(t, requests[1].Header.Get("Authorization"))
	assert.Equal(t, "application/octet-stream", requests[1].Header.Get("Content-Type"))
	assert.Equal(t, "raw-界-content", bodies[1])
	assert.Equal(t, "https://slack.com/api/files.completeUploadExternal", requests[2].URL.String())
	assert.Equal(t, "Bearer xoxb-upload", requests[2].Header.Get("Authorization"))
	assert.Equal(t, "application/json", requests[2].Header.Get("Content-Type"))
	assert.JSONEq(t, `{"files":[{"id":"F123","title":"Quarterly report"}],"channel_id":"C123","initial_comment":"see attached","thread_ts":"100"}`, bodies[2])
	assert.Equal(t, "https://slack.com/api/files.info?file=F123", requests[3].URL.String())
	assert.Equal(t, "Bearer xoxb-upload", requests[3].Header.Get("Authorization"))
	assert.Equal(t, map[string]any{
		"file_id": "F123", "permalink": "https://workspace.slack.com/files/F123",
		"name": "report.txt", "title": "Published report",
	}, result)
}

func testSlackClientUploadsExternalFilesRejectsInvalidStages(t *testing.T) {
	t.Helper()
	token := "xoxb-upload-secret" //nolint:gosec // Controlled fake credential verifies upload error confidentiality.
	config := SlackConfig{Token: token}
	successfulAcquire := `{"ok":true,"upload_url":"https://uploads.slack.test/v1/file","file_id":"F123"}`
	successfulComplete := `{"ok":true,"files":[{"id":"F123"}]}`

	cases := []struct {
		name       string
		statuses   []int
		responses  []string
		wantCalls  int
		retryAfter string
	}{
		{name: "blank upload URL", statuses: []int{http.StatusOK}, responses: []string{`{"ok":true,"upload_url":"","file_id":"F123"}`}, wantCalls: 1},
		{name: "wrong upload URL type", statuses: []int{http.StatusOK}, responses: []string{`{"ok":true,"upload_url":42,"file_id":"F123"}`}, wantCalls: 1},
		{name: "blank file ID", statuses: []int{http.StatusOK}, responses: []string{`{"ok":true,"upload_url":"https://uploads.slack.test/v1/file","file_id":""}`}, wantCalls: 1},
		{name: "wrong file ID type", statuses: []int{http.StatusOK}, responses: []string{`{"ok":true,"upload_url":"https://uploads.slack.test/v1/file","file_id":42}`}, wantCalls: 1},
		{name: "raw upload failure does not reacquire URL", statuses: []int{http.StatusOK, http.StatusBadGateway}, responses: []string{successfulAcquire, `upload-secret`}, wantCalls: 2},
		{
			name:       "throttled raw upload with an unrepresentable delay is not finalized",
			statuses:   []int{http.StatusOK, http.StatusOK},
			responses:  []string{successfulAcquire, `{"ok":false,"error":"ratelimited"}`},
			wantCalls:  2,
			retryAfter: "9223372036854775808",
		},
		{name: "raw upload requires status 200 at API origin", statuses: []int{http.StatusOK, http.StatusCreated}, responses: []string{`{"ok":true,"upload_url":"https://slack.com/api/upload","file_id":"F123"}`, `upload-secret`}, wantCalls: 2},
		{name: "completed file ID must match acquired ID", statuses: []int{http.StatusOK, http.StatusOK, http.StatusOK}, responses: []string{successfulAcquire, `uploaded`, `{"ok":true,"files":[{"id":"F999"}]}`}, wantCalls: 3},
		{name: "missing files read scope after publication does not repeat upload", statuses: []int{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusOK}, responses: []string{successfulAcquire, `uploaded`, successfulComplete, `{"ok":false,"error":"missing_scope","needed":"files:read"}`}, wantCalls: 4},
		{name: "file info ID must match acquired ID", statuses: []int{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusOK}, responses: []string{successfulAcquire, `uploaded`, successfulComplete, `{"ok":true,"file":{"id":"F999","permalink":"https://workspace.slack.com/files/F999"}}`}, wantCalls: 4},
		{name: "permalink must be nonblank", statuses: []int{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusOK}, responses: []string{successfulAcquire, `uploaded`, successfulComplete, `{"ok":true,"file":{"id":"F123","permalink":""}}`}, wantCalls: 4},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				require.Less(t, calls, len(test.responses), "unexpected repeated upload stage")
				response := slackResponse(test.statuses[calls], test.responses[calls])
				if calls == 1 && test.retryAfter != "" {
					response.Header.Set("Retry-After", test.retryAfter)
				}
				calls++
				return response, nil
			}), nil)

			_, err := client.upload(context.Background(), config, map[string]any{
				"channel": "C123", "filename": "report.txt", "content": "report body",
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrOperationFailed)
			assert.Equal(t, "notifier-slack: operation failed: upload", err.Error())
			assert.NotContains(t, err.Error(), token)
			assert.NotContains(t, err.Error(), "upload-secret")
			assert.Equal(t, test.wantCalls, calls)
		})
	}
}

func TestSlackClientRejectsInvalidResponses(t *testing.T) {
	token := "xoxb-secret-token" //nolint:gosec // Controlled fake credential verifies normalized errors omit authorization.
	payload := "payload-secret"
	cases := []struct {
		name string
		body string
		err  error
	}{
		{name: "malformed JSON", body: `{`},
		{name: "provider failure", body: `{"ok":false,"error":"provider-secret"}`},
		{name: "missing timestamp", body: `{"ok":true,"channel":"C123"}`},
		{name: "wrong timestamp type", body: `{"ok":true,"ts":42,"channel":"C123"}`},
		{name: "blank channel", body: `{"ok":true,"ts":"123","channel":""}`},
		{name: "oversized response", body: strings.Repeat("response-secret", 70000)},
		{name: "transport failure", err: errors.New("transport-secret")},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			logger := &slackRecordingLogger{}
			client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if test.err != nil {
					return nil, test.err
				}
				return slackResponse(http.StatusOK, test.body), nil
			}), logger)
			waits := 0
			client.wait = func(context.Context, time.Duration) error {
				waits++
				return nil
			}
			_, err := client.send(context.Background(), SlackConfig{Token: token}, map[string]any{
				"channel": "C123", "text": payload,
			})
			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrOperationFailed)
			assert.Equal(t, "notifier-slack: operation failed: send", err.Error())
			for _, secret := range []string{token, payload, test.body, "provider-secret", "transport-secret", "response-secret"} {
				if secret != "" {
					assert.NotContains(t, err.Error(), secret)
				}
			}
			assert.Equal(t, 1, calls, "non-throttle failures must not retry")
			assert.Zero(t, waits, "non-throttle failures must not wait")
			assert.Empty(t, logger.entries, "non-throttle failures must not emit retry diagnostics")
		})
	}

	t.Run("normalizes failures for every stable operation name", func(t *testing.T) {
		operations := []struct {
			name string
			call func(*Client) (map[string]any, error)
		}{
			{name: "send", call: func(client *Client) (map[string]any, error) {
				return client.send(context.Background(), SlackConfig{Token: token}, map[string]any{"channel": "C", "text": "x"})
			}},
			{name: "update", call: func(client *Client) (map[string]any, error) {
				return client.update(context.Background(), SlackConfig{Token: token}, map[string]any{"channel": "C", "message_id": "1", "text": "x"})
			}},
			{name: "react", call: func(client *Client) (map[string]any, error) {
				return client.react(context.Background(), SlackConfig{Token: token}, map[string]any{"channel": "C", "message_id": "1", "emoji": "eyes"})
			}},
			{name: "thread_replies", call: func(client *Client) (map[string]any, error) {
				return client.threadReplies(context.Background(), SlackConfig{Token: token}, map[string]any{"channel": "C", "thread_id": "1"})
			}},
			{name: "upload", call: func(client *Client) (map[string]any, error) {
				return client.upload(context.Background(), SlackConfig{Token: token}, map[string]any{"channel": "C", "filename": "x", "content": "x"})
			}},
		}
		for _, operation := range operations {
			t.Run(operation.name, func(t *testing.T) {
				client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
					return slackResponse(http.StatusOK, `{"ok":false,"error":"provider-secret"}`), nil
				}), nil)
				_, err := operation.call(client)
				require.Error(t, err)
				assert.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.Equal(t, "notifier-slack: operation failed: "+operation.name, err.Error())
				assert.NotContains(t, err.Error(), "provider-secret")
			})
		}
	})

	t.Run("preserves caller context sentinels and request context", func(t *testing.T) {
		contexts := []struct {
			name string
			make func() (context.Context, context.CancelFunc)
			want error
		}{
			{name: "cancellation", make: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			}, want: context.Canceled},
			{name: "deadline", make: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			}, want: context.DeadlineExceeded},
		}
		for _, test := range contexts {
			t.Run(test.name, func(t *testing.T) {
				ctx, cancel := test.make()
				cancel()
				client := NewClient(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
					assert.Same(t, ctx, request.Context())
					return nil, request.Context().Err()
				}), nil)
				_, err := client.react(ctx, SlackConfig{Token: token}, map[string]any{
					"channel": "C123", "message_id": "123", "emoji": "eyes",
				})
				require.Error(t, err)
				assert.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.ErrorIs(t, err, test.want)
				assert.Equal(t, "notifier-slack: operation failed: react", err.Error())
			})
		}
	})
}

func TestSlackClientRetriesRateLimits(t *testing.T) {
	const token = "xoxb-retry-secret" //nolint:gosec // Controlled fake credential verifies retry diagnostic confidentiality.
	const payload = "retry-payload-secret"

	type throttleTest struct {
		name        string
		responses   []*http.Response
		wantWaits   []time.Duration
		wantSources []string
		wantErr     string
	}
	limited := slackResponse(http.StatusOK, `{"ok":false,"error":"ratelimited"}`)
	limited.Header.Set("Retry-After", "65")
	tests := make([]throttleTest, 0, 9)
	tests = append(tests,
		throttleTest{
			name: "HTTP throttle uses provider seconds then succeeds",
			responses: []*http.Response{
				func() *http.Response {
					response := slackResponse(http.StatusTooManyRequests, `provider-body-secret`)
					response.Header.Set("Retry-After", "7")
					return response
				}(),
				slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`),
			},
			wantWaits: []time.Duration{7 * time.Second}, wantSources: []string{"provider"},
		},
		throttleTest{
			name: "honors provider delay above thirty seconds",
			responses: []*http.Response{
				func() *http.Response {
					response := slackResponse(http.StatusTooManyRequests, `{}`)
					response.Header.Set("Retry-After", "31")
					return response
				}(),
				slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`),
			},
			wantWaits: []time.Duration{31 * time.Second}, wantSources: []string{"provider"},
		},
		throttleTest{
			name: "unrepresentable delay stops without retrying",
			responses: []*http.Response{
				func() *http.Response {
					response := slackResponse(http.StatusTooManyRequests, `{}`)
					response.Header.Set("Retry-After", "9223372036854775808")
					return response
				}(),
			},
			wantErr: "send",
		},
		throttleTest{
			name:      "Slack throttle honors Retry-After on HTTP success",
			responses: []*http.Response{limited, slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`)},
			wantWaits: []time.Duration{65 * time.Second}, wantSources: []string{"provider"},
		},
		throttleTest{
			name: "Slack throttle uses fallback then succeeds",
			responses: []*http.Response{
				slackResponse(http.StatusOK, `{"ok":false,"error":"ratelimited"}`),
				slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`),
			},
			wantWaits: []time.Duration{time.Second}, wantSources: []string{"fallback"},
		},
		throttleTest{
			name: "three throttles exhaust the attempt budget",
			responses: []*http.Response{
				slackResponse(http.StatusTooManyRequests, `first-secret`),
				slackResponse(http.StatusOK, `{"ok":false,"error":"ratelimited"}`),
				slackResponse(http.StatusTooManyRequests, `third-secret`),
			},
			wantWaits: []time.Duration{time.Second, 2 * time.Second}, wantSources: []string{"fallback", "fallback"}, wantErr: "rate limit exhausted after 3 attempts",
		},
	)

	for _, retryAfter := range []string{"", "malformed", "0", "-1"} {
		response := slackResponse(http.StatusTooManyRequests, `{}`)
		if retryAfter != "" {
			response.Header.Set("Retry-After", retryAfter)
		}
		tests = append(tests, throttleTest{
			name: "unusable Retry-After " + retryAfter + " uses fallback",
			responses: []*http.Response{
				response,
				slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`),
			},
			wantWaits: []time.Duration{time.Second}, wantSources: []string{"fallback"},
		})
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			logger := &slackRecordingLogger{}
			client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				require.Less(t, attempts, len(test.responses), "unexpected request after scripted responses")
				response := test.responses[attempts]
				attempts++
				return response, nil
			}), logger)
			var waits []time.Duration
			client.wait = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			}

			result, err := client.send(context.Background(), SlackConfig{Token: token}, map[string]any{
				"channel": "C123", "text": payload,
			})

			if test.wantErr != "" {
				require.Error(t, err)
				assert.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.Equal(t, "notifier-slack: operation failed: "+test.wantErr, err.Error())
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"message_id": "171.2", "channel": "C123"}, result)
			}
			assert.Equal(t, len(test.responses), attempts)
			assert.Equal(t, test.wantWaits, waits)
			require.Len(t, logger.entries, len(test.wantWaits))
			for index, entry := range logger.entries {
				assert.Equal(t, "notifier-slack: retrying rate-limited request", entry.message)
				assert.Equal(t, []any{
					"operation", "send",
					"attempt", index + 1,
					"delay_source", test.wantSources[index],
					"delay", test.wantWaits[index],
				}, entry.fields)
				diagnostic := entry.message + fmt.Sprint(entry.fields...)
				for _, forbidden := range []string{token, payload, "slack.com", "Authorization", "provider-body-secret", "first-secret", "third-secret"} {
					assert.NotContains(t, diagnostic, forbidden)
				}
			}
		})
	}

	t.Run("nil logger remains valid", func(t *testing.T) {
		attempts := 0
		client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return slackResponse(http.StatusTooManyRequests, `{}`), nil
			}
			return slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`), nil
		}), nil)
		client.wait = func(context.Context, time.Duration) error { return nil }

		_, err := client.send(context.Background(), SlackConfig{}, map[string]any{"channel": "C123", "text": "message"})

		require.NoError(t, err)
		assert.Equal(t, 2, attempts)
	})
}

func TestSlackClientStopsOnCancellation(t *testing.T) {
	t.Run("in-flight request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		client := NewClient(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
			attempts++
			cancel()
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), nil)

		_, err := client.send(ctx, SlackConfig{}, map[string]any{"channel": "C123", "text": "message"})

		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "notifier-slack: operation failed: send", err.Error())
		assert.Equal(t, 1, attempts)
	})

	t.Run("retry wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		waits := 0
		client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return slackResponse(http.StatusTooManyRequests, `{}`), nil
		}), nil)
		client.wait = func(waitCtx context.Context, _ time.Duration) error {
			waits++
			cancel()
			<-waitCtx.Done()
			return waitCtx.Err()
		}

		_, err := client.send(ctx, SlackConfig{}, map[string]any{"channel": "C123", "text": "message"})

		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "notifier-slack: operation failed: send", err.Error())
		assert.Equal(t, 1, attempts)
		assert.Equal(t, 1, waits)
	})

	t.Run("retry wait returns after concurrent cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		waits := 0
		client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return slackResponse(http.StatusTooManyRequests, `{}`), nil
		}), nil)
		client.wait = func(context.Context, time.Duration) error {
			waits++
			cancel()
			return nil
		}

		_, err := client.send(ctx, SlackConfig{}, map[string]any{"channel": "C123", "text": "message"})

		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "notifier-slack: operation failed: send", err.Error())
		assert.Equal(t, 1, attempts)
		assert.Equal(t, 1, waits)
	})
}

func BenchmarkSlackClientResponseProcessing(b *testing.B) {
	body := strings.Repeat("x", 1048577)
	client := NewClient(slackDoerFunc(func(*http.Request) (*http.Response, error) {
		return slackResponse(http.StatusOK, body), nil
	}), nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err := client.send(context.Background(), SlackConfig{Token: "token"}, map[string]any{
			"channel": "C123", "text": "message",
		})
		if !errors.Is(err, sdk.ErrOperationFailed) {
			b.Fatalf("oversized response error = %v, want ErrOperationFailed", err)
		}
	}
}
