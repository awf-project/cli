package notifierdiscord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type discordDoerFunc func(*http.Request) (*http.Response, error)

func (f discordDoerFunc) Do(request *http.Request) (*http.Response, error) {
	return f(request)
}

type discordRecordingLogger struct {
	retry.Logger
	entries []discordLogEntry
}

type discordLogEntry struct {
	message string
	fields  []any
}

func (l *discordRecordingLogger) Debug(message string, fields ...any) {
	l.entries = append(l.entries, discordLogEntry{message: message, fields: append([]any(nil), fields...)})
}

func (l *discordRecordingLogger) Info(message string, fields ...any) {
	l.entries = append(l.entries, discordLogEntry{message: message, fields: append([]any(nil), fields...)})
}

func discordResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readDiscordJSON(t *testing.T, request *http.Request) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
	return payload
}

func assertDiscordFailure(t *testing.T, err error, operation string, secrets ...string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.Equal(t, "notifier-discord: operation failed: "+operation, err.Error())
	for _, secret := range secrets {
		if secret != "" {
			assert.NotContains(t, err.Error(), secret)
		}
	}
}

func TestDiscordClientSendsPortableRequests(t *testing.T) {
	token := "discord-bot-token-canary" //nolint:gosec // Controlled credential verifies authorization and redaction.
	config := discordConfig{botToken: token}
	callerContext := context.WithValue(context.Background(), struct{ name string }{"discord caller"}, "caller") //nolint:staticcheck // Context identity is the contract under test.

	t.Run("constructor accepts production defaults", func(t *testing.T) {
		client := NewClient(nil, nil)
		require.NotNil(t, client)
		assert.NotNil(t, client.http)
		assert.Nil(t, client.logger)
		assert.Equal(t, "https://discord.com/api/v10", client.origin)
	})

	t.Run("send update and react map Discord wire fields", func(t *testing.T) {
		var requests []*http.Request
		var payloads []map[string]any
		responses := []*http.Response{
			discordResponse(http.StatusOK, `{"id":"m-1","channel_id":"thread/child"}`),
			discordResponse(http.StatusOK, `{"id":"m-1"}`),
			discordResponse(http.StatusNoContent, ""),
		}
		client := NewClient(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			assert.Same(t, callerContext, request.Context())
			requests = append(requests, request)
			if request.Method != http.MethodPut {
				payloads = append(payloads, readDiscordJSON(t, request))
			}
			return responses[len(requests)-1], nil
		}), nil)

		sent, err := client.send(callerContext, config, map[string]any{
			"channel": "parent channel", "thread_id": "thread/child", "text": "hello",
			"rich": map[string]any{"embeds": []any{map[string]any{"title": "Alert", "color": float64(255)}}},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"message_id": "m-1", "channel": "thread/child"}, sent)

		updated, err := client.update(callerContext, config, map[string]any{
			"channel": "thread/child", "message_id": "m-1", "text": "updated",
			"rich": map[string]any{"embeds": []any{map[string]any{"description": "details"}}},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"message_id": "m-1"}, updated)

		reacted, err := client.react(callerContext, config, map[string]any{
			"channel": "thread/child", "message_id": "m-1", "emoji": "eyes / 👀",
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"ok": true}, reacted)

		require.Len(t, requests, 3)
		assert.Equal(t, http.MethodPost, requests[0].Method)
		assert.Equal(t, "/api/v10/channels/thread%2Fchild/messages", requests[0].URL.EscapedPath())
		assert.Equal(t, map[string]any{"content": "hello", "embeds": []any{map[string]any{"title": "Alert", "color": float64(255)}}}, payloads[0])
		assert.Equal(t, http.MethodPatch, requests[1].Method)
		assert.Equal(t, "/api/v10/channels/thread%2Fchild/messages/m-1", requests[1].URL.EscapedPath())
		assert.Equal(t, map[string]any{"content": "updated", "embeds": []any{map[string]any{"description": "details"}}}, payloads[1])
		assert.Equal(t, http.MethodPut, requests[2].Method)
		assert.Equal(t, "/api/v10/channels/thread%2Fchild/messages/m-1/reactions/eyes%20%2F%20%F0%9F%91%80/@me", requests[2].URL.EscapedPath())
		for _, request := range requests {
			assert.Equal(t, "Bot "+token, request.Header.Get("Authorization"))
			assert.Equal(t, "DiscordBot (https://github.com/awf-project/cli, 1.0.0)", request.Header.Get("User-Agent"))
		}
	})

	t.Run("upload sends raw content and maps attachment", func(t *testing.T) {
		var request *http.Request
		client := NewClient(discordDoerFunc(func(got *http.Request) (*http.Response, error) {
			request = got
			return discordResponse(http.StatusOK, `{"attachments":[{"id":"file-1","url":"https://cdn.discord.test/file-1"}]}`), nil
		}), nil)
		result, err := client.upload(callerContext, config, map[string]any{
			"channel": "C1", "filename": "report & notes.txt", "content": "raw-界-content", "title": "Report",
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"file_id": "file-1", "permalink": "https://cdn.discord.test/file-1"}, result)
		require.NotNil(t, request)
		assert.Equal(t, http.MethodPost, request.Method)
		assert.Equal(t, "/api/v10/channels/C1/messages", request.URL.EscapedPath())
		assert.Equal(t, "Bot "+token, request.Header.Get("Authorization"))
		mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
		require.NoError(t, err)
		assert.Equal(t, "multipart/form-data", mediaType)
		reader := multipart.NewReader(request.Body, params["boundary"])
		parts := map[string]string{}
		for {
			part, partErr := reader.NextPart()
			if errors.Is(partErr, io.EOF) {
				break
			}
			require.NoError(t, partErr)
			data, readErr := io.ReadAll(part)
			require.NoError(t, readErr)
			parts[part.FormName()] = string(data)
			if part.FormName() == "files[0]" {
				assert.Equal(t, "report & notes.txt", part.FileName())
			}
		}
		assert.Equal(t, "raw-界-content", parts["files[0]"])
		assert.JSONEq(t, `{"attachments":[{"id":"0","filename":"report & notes.txt","title":"Report"}]}`, parts["payload_json"])
	})
}

func TestDiscordClientPostsWebhooks(t *testing.T) {
	webhookURL := "https://discord.test/api/webhooks/id/secret-token?existing=1"
	var request *http.Request
	client := NewClient(discordDoerFunc(func(got *http.Request) (*http.Response, error) {
		request = got
		return discordResponse(http.StatusOK, `{"id":"webhook-message"}`), nil
	}), nil)

	result, err := client.webhook(context.Background(), discordConfig{webhookURL: webhookURL}, map[string]any{
		"text": "webhook text", "rich": map[string]any{"embeds": []any{map[string]any{"title": "Webhook"}}},
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]any{"message_id": "webhook-message"}, result)
	require.NotNil(t, request)
	assert.Equal(t, http.MethodPost, request.Method)
	assert.Equal(t, "https://discord.test/api/webhooks/id/secret-token?existing=1&wait=true", request.URL.String())
	assert.Empty(t, request.Header.Get("Authorization"))
	assert.Equal(t, "DiscordBot (https://github.com/awf-project/cli, 1.0.0)", request.Header.Get("User-Agent"))
	assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
	assert.Equal(t, map[string]any{"content": "webhook text", "embeds": []any{map[string]any{"title": "Webhook"}}}, readDiscordJSON(t, request))
}

func TestDiscordClientCreatesThreads(t *testing.T) {
	token := "thread-bot-secret" //nolint:gosec // Controlled credential verifies authorization and redaction.
	config := discordConfig{botToken: token}

	t.Run("maps thread creation", func(t *testing.T) {
		var request *http.Request
		client := NewClient(discordDoerFunc(func(got *http.Request) (*http.Response, error) {
			request = got
			return discordResponse(http.StatusCreated, `{"id":"thread-9","type":11}`), nil
		}), nil)
		result, err := client.threadCreate(context.Background(), config, map[string]any{
			"channel": "channel/one", "message_id": "message two", "name": "Incident thread",
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"thread_id": "thread-9"}, result)
		require.NotNil(t, request)
		assert.Equal(t, http.MethodPost, request.Method)
		assert.Equal(t, "/api/v10/channels/channel%2Fone/messages/message%20two/threads", request.URL.EscapedPath())
		assert.Equal(t, "Bot "+token, request.Header.Get("Authorization"))
		assert.Equal(t, map[string]any{"name": "Incident thread"}, readDiscordJSON(t, request))
	})

	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "malformed response", status: http.StatusCreated, body: `{`},
		{name: "missing id", status: http.StatusCreated, body: `{"type":11}`},
		{name: "blank id", status: http.StatusCreated, body: `{"id":" "}`},
		{name: "wrong id type", status: http.StatusCreated, body: `{"id":9}`},
		{name: "provider failure", status: http.StatusBadRequest, body: `{"message":"response-secret"}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
				return discordResponse(test.status, test.body), nil
			}), nil)
			_, err := client.threadCreate(context.Background(), config, map[string]any{
				"channel": "C1", "message_id": "M1", "name": "payload-secret",
			})
			assertDiscordFailure(t, err, "thread_create", token, "payload-secret", "response-secret", test.body)
		})
	}

	for _, inputs := range []map[string]any{
		{"channel": "", "message_id": "M1", "name": "thread"},
		{"channel": "C1", "message_id": 9, "name": "thread"},
		{"channel": "C1", "message_id": "M1", "name": " "},
	} {
		client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid thread inputs must fail before I/O")
			return nil, nil
		}), nil)
		_, err := client.threadCreate(context.Background(), config, inputs)
		assertDiscordFailure(t, err, "thread_create", token)
	}
}

func TestDiscordClientRejectsInvalidResponses(t *testing.T) {
	token := "discord-secret-token" //nolint:gosec // Controlled credential verifies normalized errors omit authorization.
	payload := "payload-secret"
	logger := &discordRecordingLogger{}
	cases := []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{name: "malformed JSON", status: http.StatusOK, body: `{`},
		{name: "provider business error", status: http.StatusBadRequest, body: `{"message":"provider-secret","code":50035}`},
		{name: "missing message id", status: http.StatusOK, body: `{"channel_id":"C1"}`},
		{name: "wrong message id type", status: http.StatusOK, body: `{"id":42,"channel_id":"C1"}`},
		{name: "blank channel", status: http.StatusOK, body: `{"id":"M1","channel_id":" "}`},
		{name: "oversized body", status: http.StatusOK, body: strings.Repeat("response-secret", 70000)},
		{name: "transport failure", err: errors.New("transport-secret")},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
				if test.err != nil {
					return nil, test.err
				}
				return discordResponse(test.status, test.body), nil
			}), logger)
			_, err := client.send(context.Background(), discordConfig{botToken: token}, map[string]any{
				"channel": "C1", "text": payload,
			})
			assertDiscordFailure(t, err, "send", token, payload, test.body, "provider-secret", "transport-secret", "response-secret")
		})
	}
	assert.Empty(t, logger.entries)

	t.Run("rejects malformed required success fields by operation", func(t *testing.T) {
		operations := []struct {
			name    string
			call    func(*Client) (map[string]any, error)
			cases   []string
			secrets []string
		}{
			{
				name: "update",
				call: func(c *Client) (map[string]any, error) {
					return c.update(context.Background(), discordConfig{botToken: token}, map[string]any{
						"channel": "C", "message_id": "M", "text": payload,
					})
				},
				cases: []string{
					`{`,
					`{}`,
					`{"id":" "}`,
					`{"id":9}`,
				},
				secrets: []string{token, payload},
			},
			{
				name: "upload",
				call: func(c *Client) (map[string]any, error) {
					return c.upload(context.Background(), discordConfig{botToken: token}, map[string]any{
						"channel": "C", "filename": "report.txt", "content": payload,
					})
				},
				cases: []string{
					`{`,
					`{}`,
					`{"attachments":[]}`,
					`{"attachments":[{}]}`,
					`{"attachments":[{"id":" ","url":"https://cdn.discord.test/response-secret"}]}`,
					`{"attachments":[{"id":9,"url":"https://cdn.discord.test/response-secret"}]}`,
					`{"attachments":[{"id":"file-1"}]}`,
					`{"attachments":[{"id":"file-1","url":" "}]}`,
					`{"attachments":[{"id":"file-1","url":9}]}`,
				},
				secrets: []string{token, payload, "response-secret"},
			},
			{
				name: "webhook",
				call: func(c *Client) (map[string]any, error) {
					return c.webhook(context.Background(), discordConfig{webhookURL: "https://discord.test/webhook/secret-token"}, map[string]any{
						"text": payload,
					})
				},
				cases: []string{
					`{`,
					`{}`,
					`{"id":" "}`,
					`{"id":9}`,
				},
				secrets: []string{payload, "https://discord.test/webhook/secret-token"},
			},
		}

		for _, operation := range operations {
			for _, body := range operation.cases {
				t.Run(operation.name+"/"+body, func(t *testing.T) {
					client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
						return discordResponse(http.StatusOK, body), nil
					}), nil)
					_, err := operation.call(client)
					assertDiscordFailure(t, err, operation.name, append(operation.secrets, body)...)
				})
			}
		}
	})

	t.Run("normalizes every stable operation name", func(t *testing.T) {
		operations := []struct {
			name string
			call func(*Client) (map[string]any, error)
		}{
			{name: "send", call: func(c *Client) (map[string]any, error) {
				return c.send(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C", "text": "x"})
			}},
			{name: "update", call: func(c *Client) (map[string]any, error) {
				return c.update(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C", "message_id": "M", "text": "x"})
			}},
			{name: "react", call: func(c *Client) (map[string]any, error) {
				return c.react(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C", "message_id": "M", "emoji": "x"})
			}},
			{name: "upload", call: func(c *Client) (map[string]any, error) {
				return c.upload(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C", "filename": "f", "content": "x"})
			}},
			{name: "webhook", call: func(c *Client) (map[string]any, error) {
				return c.webhook(context.Background(), discordConfig{webhookURL: "https://discord.test/webhook/secret"}, map[string]any{"text": "x"})
			}},
			{name: "thread_create", call: func(c *Client) (map[string]any, error) {
				return c.threadCreate(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C", "message_id": "M", "name": "x"})
			}},
		}
		for _, operation := range operations {
			t.Run(operation.name, func(t *testing.T) {
				client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
					return discordResponse(http.StatusBadGateway, `{"message":"provider-secret"}`), nil
				}), nil)
				_, err := operation.call(client)
				assertDiscordFailure(t, err, operation.name, token, "provider-secret", "https://discord.test/webhook/secret")
			})
		}
	})

	t.Run("preserves caller context sentinels", func(t *testing.T) {
		contexts := []struct {
			name string
			make func() (context.Context, context.CancelFunc)
			want error
		}{
			{name: "cancellation", make: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, want: context.Canceled},
			{name: "deadline", make: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			}, want: context.DeadlineExceeded},
		}
		for _, test := range contexts {
			t.Run(test.name, func(t *testing.T) {
				ctx, cancel := test.make()
				cancel()
				client := NewClient(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
					assert.Same(t, ctx, request.Context())
					return nil, request.Context().Err()
				}), nil)
				_, err := client.react(ctx, discordConfig{botToken: token}, map[string]any{"channel": "C", "message_id": "M", "emoji": "x"})
				assert.ErrorIs(t, err, test.want)
			})
		}
	})
}

func TestDiscordClientRetriesRateLimits(t *testing.T) {
	const token = "discord-retry-token" //nolint:gosec // Controlled credential verifies retry diagnostic confidentiality.
	const payload = "discord-retry-payload"

	type retryCase struct {
		name        string
		responses   []*http.Response
		wantWaits   []time.Duration
		wantSources []string
		wantErr     string
	}
	rateLimitResponse := func(body string, headers map[string]string) *http.Response {
		response := discordResponse(http.StatusTooManyRequests, body)
		for name, value := range headers {
			response.Header.Set(name, value)
		}
		return response
	}
	success := func() *http.Response {
		return discordResponse(http.StatusOK, `{"id":"M1","channel_id":"C1"}`)
	}
	tests := []retryCase{
		{
			name: "body takes precedence and accepts fractional seconds",
			responses: []*http.Response{
				rateLimitResponse(`{"retry_after":1.25,"message":"body-secret"}`, map[string]string{
					"Retry-After": "7", "X-RateLimit-Reset-After": "9",
				}),
				success(),
			},
			wantWaits: []time.Duration{1250 * time.Millisecond}, wantSources: []string{"body"},
		},
		{
			name: "malformed body falls through to Retry-After",
			responses: []*http.Response{
				rateLimitResponse(`{"retry_after":"bad"}`, map[string]string{
					"Retry-After": "62.5", "X-RateLimit-Reset-After": "8",
				}),
				success(),
			},
			wantWaits: []time.Duration{62500 * time.Millisecond}, wantSources: []string{"retry_after"},
		},
		{
			name: "non-positive signals fall through to reset header",
			responses: []*http.Response{
				rateLimitResponse(`{"retry_after":0}`, map[string]string{
					"Retry-After": "-1", "X-RateLimit-Reset-After": "60.75",
				}),
				success(),
			},
			wantWaits: []time.Duration{60750 * time.Millisecond}, wantSources: []string{"reset_after"},
		},
		{
			name: "honors provider delay above thirty seconds",
			responses: []*http.Response{
				rateLimitResponse(`{"retry_after":64.57}`, nil), success(),
			},
			wantWaits: []time.Duration{64570 * time.Millisecond}, wantSources: []string{"body"},
		},
		{
			name:      "unrepresentable delay stops without retrying",
			responses: []*http.Response{rateLimitResponse(`{"retry_after":10000000000}`, nil)},
			wantErr:   "send",
		},
		{
			name: "missing signals use deterministic fallback",
			responses: []*http.Response{
				rateLimitResponse(`{}`, nil), success(),
			},
			wantWaits: []time.Duration{time.Second}, wantSources: []string{"fallback"},
		},
		{
			name: "three throttles exhaust the attempt budget",
			responses: []*http.Response{
				rateLimitResponse(`{}`, nil),
				rateLimitResponse(`{"retry_after":-2}`, nil),
				rateLimitResponse(`{"message":"third-secret"}`, nil),
			},
			wantWaits:   []time.Duration{time.Second, 2 * time.Second},
			wantSources: []string{"fallback", "fallback"}, wantErr: "rate limit exhausted after 3 attempts",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			logger := &discordRecordingLogger{}
			client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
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

			result, err := client.send(context.Background(), discordConfig{botToken: token}, map[string]any{
				"channel": "C1", "text": payload,
			})

			if test.wantErr != "" {
				require.Error(t, err)
				assert.ErrorIs(t, err, sdk.ErrOperationFailed)
				assert.Equal(t, "notifier-discord: operation failed: "+test.wantErr, err.Error())
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				assert.Equal(t, map[string]any{"message_id": "M1", "channel": "C1"}, result)
			}
			assert.Equal(t, len(test.responses), attempts)
			assert.Equal(t, test.wantWaits, waits)
			require.Len(t, logger.entries, len(test.wantWaits))
			for index, entry := range logger.entries {
				assert.Equal(t, "notifier-discord: retrying rate-limited request", entry.message)
				assert.Equal(t, []any{
					"operation", "send",
					"attempt", index + 1,
					"delay_source", test.wantSources[index],
					"delay", test.wantWaits[index],
				}, entry.fields)
				diagnostic := entry.message + fmt.Sprint(entry.fields...)
				for _, forbidden := range []string{token, payload, "discord.com", "Authorization", "body-secret", "third-secret"} {
					assert.NotContains(t, diagnostic, forbidden)
				}
			}
		})
	}

	t.Run("webhook retry diagnostics redact webhook URL and transport text", func(t *testing.T) {
		const webhookURL = "https://discord.test/api/webhooks/webhook-id/webhook-secret"
		const transportText = "transport-diagnostic-secret"

		attempts := 0
		logger := &discordRecordingLogger{}
		client := NewClient(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				assert.Equal(t, webhookURL+"?wait=true", request.URL.String())
				response := rateLimitResponse(`{"retry_after":0.01}`, map[string]string{
					"X-Transport-Diagnostic": transportText,
				})
				response.Status = "429 " + transportText
				return response, nil
			}
			return discordResponse(http.StatusOK, `{"id":"webhook-message"}`), nil
		}), logger)
		var waits []time.Duration
		client.wait = func(_ context.Context, delay time.Duration) error {
			waits = append(waits, delay)
			return nil
		}

		result, err := client.webhook(context.Background(), discordConfig{webhookURL: webhookURL}, map[string]any{"text": payload})

		require.NoError(t, err)
		assert.Equal(t, map[string]any{"message_id": "webhook-message"}, result)
		assert.Equal(t, 2, attempts)
		assert.Equal(t, []time.Duration{10 * time.Millisecond}, waits)
		require.Len(t, logger.entries, 1)
		assert.Equal(t, "notifier-discord: retrying rate-limited request", logger.entries[0].message)
		assert.Equal(t, []any{"operation", "webhook", "attempt", 1, "delay_source", "body", "delay", 10 * time.Millisecond}, logger.entries[0].fields)
		diagnostic := logger.entries[0].message + fmt.Sprint(logger.entries[0].fields...)
		assert.NotContains(t, diagnostic, webhookURL)
		assert.NotContains(t, diagnostic, transportText)
	})

	t.Run("public plugin entry point retries a rate limit", func(t *testing.T) {
		attempts := 0
		var paths []string
		plugin := NewPlugin(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			attempts++
			paths = append(paths, request.URL.Path)
			if attempts == 1 {
				return rateLimitResponse(`{"retry_after":0.001}`, nil), nil
			}
			return success(), nil
		}), nil)
		require.NoError(t, plugin.Init(context.Background(), map[string]any{"bot_token": token}))

		result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{"channel": "C1", "text": payload})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.Success)
		assert.Equal(t, map[string]any{"message_id": "M1", "channel": "C1"}, result.Data)
		assert.Equal(t, 2, attempts)
		assert.Equal(t, []string{"/api/v10/channels/C1/messages", "/api/v10/channels/C1/messages"}, paths)
	})

	t.Run("nil logger remains valid", func(t *testing.T) {
		attempts := 0
		client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return rateLimitResponse(`{}`, nil), nil
			}
			return success(), nil
		}), nil)
		client.wait = func(context.Context, time.Duration) error { return nil }

		_, err := client.send(context.Background(), discordConfig{botToken: token}, map[string]any{"channel": "C1", "text": payload})

		require.NoError(t, err)
		assert.Equal(t, 2, attempts)
	})
}

func TestDiscordClientStopsOnCancellation(t *testing.T) {
	const token = "discord-cancel-token" //nolint:gosec // Controlled credential is required by the adapter contract.

	t.Run("production retry waiter", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := NewClient(nil, nil).wait(ctx, 30*time.Second)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("in-flight request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		client := NewClient(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			attempts++
			cancel()
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), nil)

		_, err := client.send(ctx, discordConfig{botToken: token}, map[string]any{"channel": "C1", "text": "message"})

		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "notifier-discord: operation failed: send", err.Error())
		assert.Equal(t, 1, attempts)
	})

	t.Run("retry wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		waits := 0
		client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return discordResponse(http.StatusTooManyRequests, `{}`), nil
		}), nil)
		client.wait = func(waitCtx context.Context, _ time.Duration) error {
			waits++
			cancel()
			<-waitCtx.Done()
			return waitCtx.Err()
		}

		_, err := client.send(ctx, discordConfig{botToken: token}, map[string]any{"channel": "C1", "text": "message"})

		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "notifier-discord: operation failed: send", err.Error())
		assert.Equal(t, 1, attempts)
		assert.Equal(t, 1, waits)
	})
}

func BenchmarkDiscordClientResponseProcessing(b *testing.B) {
	body := `{"id":"M","channel_id":"C"}` + strings.Repeat(" ", maxDiscordResponseBytes)
	client := NewClient(discordDoerFunc(func(*http.Request) (*http.Response, error) {
		return discordResponse(http.StatusOK, body), nil
	}), nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err := client.send(context.Background(), discordConfig{botToken: "token"}, map[string]any{"channel": "C", "text": "message"})
		if !errors.Is(err, sdk.ErrOperationFailed) {
			b.Fatalf("truncated response error = %v, want ErrOperationFailed", err)
		}
	}
}
