package notifierdiscord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
)

const (
	discordAPIOrigin     = "https://discord.com/api/v10"
	discordPluginVersion = "1.0.0"
)

type Client struct {
	http   *httpx.Client
	logger retry.Logger
	origin string
	wait   discordWaitFunc
}

type discordWaitFunc func(context.Context, time.Duration) error

type discordThrottle struct {
	delay  time.Duration
	source string
}

type discordOperationFailure struct {
	message string
	cause   error
}

func (e discordOperationFailure) Error() string {
	return "notifier-discord: operation failed: " + e.message
}

func (e discordOperationFailure) Unwrap() []error {
	if e.cause == nil {
		return []error{sdk.ErrOperationFailed}
	}
	return []error{sdk.ErrOperationFailed, e.cause}
}

// Discord response fields remain raw until operation-specific validation so
// malformed success payloads cannot produce portable results.
type discordMessageResponse struct {
	ID          json.RawMessage             `json:"id"`
	ChannelID   json.RawMessage             `json:"channel_id"`
	Attachments []discordAttachmentResponse `json:"attachments"`
}

type discordThreadResponse struct {
	ID json.RawMessage `json:"id"`
}

type discordAttachmentResponse struct {
	ID  json.RawMessage `json:"id"`
	URL json.RawMessage `json:"url"`
}

type discordOperationError string

func (e discordOperationError) Error() string {
	return "notifier-discord: operation failed: " + string(e)
}
func (discordOperationError) Unwrap() error { return sdk.ErrOperationFailed }

func NewClient(doer httpx.HTTPDoer, logger retry.Logger) *Client {
	httpClient := httpx.NewClient()
	if doer != nil {
		httpClient = httpx.NewClient(httpx.WithDoer(doer))
	}
	return &Client{http: httpClient, logger: logger, origin: discordAPIOrigin, wait: waitForDiscordRetry}
}

func waitForDiscordRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("discord retry wait interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func classifyDiscordThrottle(response *httpx.Response) (discordThrottle, bool) {
	if response.StatusCode != http.StatusTooManyRequests {
		return discordThrottle{}, false
	}
	var envelope struct {
		RetryAfter json.RawMessage `json:"retry_after"`
	}
	if json.Unmarshal([]byte(response.Body), &envelope) != nil {
		envelope.RetryAfter = nil
	}
	for _, hint := range []struct{ source, value string }{
		{"body", string(envelope.RetryAfter)},
		{"retry_after", response.Headers[http.CanonicalHeaderKey("Retry-After")]},
		{"reset_after", response.Headers[http.CanonicalHeaderKey("X-RateLimit-Reset-After")]},
	} {
		seconds, err := strconv.ParseFloat(strings.TrimSpace(hint.value), 64)
		if errors.Is(err, strconv.ErrRange) && seconds > 0 {
			return discordThrottle{}, false
		}
		if err != nil || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			continue
		}
		nanos := math.Ceil(seconds * float64(time.Second))
		if nanos >= float64(math.MaxInt64) {
			// Leave the 429 terminal rather than retrying before the provider allows it.
			return discordThrottle{}, false
		}
		return discordThrottle{delay: time.Duration(nanos), source: hint.source}, true
	}
	return discordThrottle{source: "fallback"}, true
}

func (c *Client) waitForThrottle(ctx context.Context, operation string, attempt int, throttle discordThrottle) error {
	if throttle.source == "fallback" {
		throttle.delay = time.Duration(1<<(attempt-1)) * time.Second
	}
	if c.logger != nil {
		c.logger.Debug("notifier-discord: retrying rate-limited request",
			"operation", operation, "attempt", attempt,
			"delay_source", throttle.source, "delay", throttle.delay)
	}
	return c.wait(ctx, throttle.delay)
}

func (c *Client) do(
	ctx context.Context,
	config discordConfig,
	operation, method, endpoint string,
	body []byte,
	contentType string,
	exactStatus int,
) ([]byte, error) {
	headers := map[string]string{"User-Agent": "DiscordBot (https://github.com/awf-project/cli, " + discordPluginVersion + ")"}
	if strings.TrimSpace(config.botToken) != "" {
		headers["Authorization"] = "Bot " + config.botToken
	}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if ctx.Err() != nil {
			return nil, discordOperationFailure{message: operation, cause: ctx.Err()}
		}
		response, err := c.http.Do(ctx, method, endpoint, headers, string(body), maxDiscordResponseBytes)
		if ctx.Err() != nil {
			return nil, discordOperationFailure{message: operation, cause: ctx.Err()}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, discordOperationFailure{message: operation, cause: err}
			}
			return nil, discordOperationError(operation)
		}
		throttle, throttled := classifyDiscordThrottle(response)
		if throttled {
			if attempt == 3 {
				return nil, discordOperationFailure{message: "rate limit exhausted after 3 attempts"}
			}
			if err := c.waitForThrottle(ctx, operation, attempt, throttle); err != nil {
				return nil, discordOperationFailure{message: operation, cause: err}
			}
			continue
		}
		invalidStatus := response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices
		if exactStatus != 0 {
			invalidStatus = response.StatusCode != exactStatus
		}
		if response.Truncated || invalidStatus {
			return nil, discordOperationError(operation)
		}
		return []byte(response.Body), nil
	}
	return nil, discordOperationFailure{message: "rate limit exhausted after 3 attempts"}
}

func (c *Client) send(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "send"
	channel, channelOK := discordRequiredString(inputs, "channel")
	text, textOK := discordRequiredString(inputs, "text")
	if !channelOK || !textOK || strings.TrimSpace(config.botToken) == "" {
		return nil, discordOperationError(operation)
	}
	if threadID, ok := discordOptionalString(inputs, "thread_id"); ok {
		channel = threadID
	}
	payload := map[string]any{"content": text}
	if !discordAddEmbeds(payload, inputs) {
		return nil, discordOperationError(operation)
	}
	response, err := c.discordJSON(ctx, config, operation, http.MethodPost, c.messagePath(channel), payload)
	if err != nil {
		return nil, err
	}
	id, idOK := discordRawRequiredString(response.ID)
	responseChannel, channelOK := discordRawRequiredString(response.ChannelID)
	if !idOK || !channelOK {
		return nil, discordOperationError(operation)
	}
	return map[string]any{"message_id": id, "channel": responseChannel}, nil
}

func (c *Client) update(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "update"
	channel, channelOK := discordRequiredString(inputs, "channel")
	messageID, messageOK := discordRequiredString(inputs, "message_id")
	text, textOK := discordRequiredString(inputs, "text")
	if !channelOK || !messageOK || !textOK || strings.TrimSpace(config.botToken) == "" {
		return nil, discordOperationError(operation)
	}
	payload := map[string]any{"content": text}
	if !discordAddEmbeds(payload, inputs) {
		return nil, discordOperationError(operation)
	}
	response, err := c.discordJSON(ctx, config, operation, http.MethodPatch, c.messagePath(channel)+"/"+url.PathEscape(messageID), payload)
	if err != nil {
		return nil, err
	}
	id, ok := discordRawRequiredString(response.ID)
	if !ok {
		return nil, discordOperationError(operation)
	}
	return map[string]any{"message_id": id}, nil
}

func (c *Client) react(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "react"
	channel, channelOK := discordRequiredString(inputs, "channel")
	messageID, messageOK := discordRequiredString(inputs, "message_id")
	emoji, emojiOK := discordRequiredString(inputs, "emoji")
	if !channelOK || !messageOK || !emojiOK || strings.TrimSpace(config.botToken) == "" {
		return nil, discordOperationError(operation)
	}
	endpoint := c.messagePath(channel) + "/" + url.PathEscape(messageID) + "/reactions/" + url.PathEscape(emoji) + "/@me"
	if _, err := c.do(ctx, config, operation, http.MethodPut, endpoint, nil, "", http.StatusNoContent); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (c *Client) upload(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "upload"
	channel, channelOK := discordRequiredString(inputs, "channel")
	filename, filenameOK := discordRequiredString(inputs, "filename")
	content, contentOK := inputs["content"].(string)
	if !channelOK || !filenameOK || !contentOK || strings.TrimSpace(config.botToken) == "" {
		return nil, discordOperationError(operation)
	}
	attachment := map[string]any{"id": "0", "filename": filename}
	if title, ok := discordOptionalString(inputs, "title"); ok {
		attachment["title"] = title
	}
	payload, err := json.Marshal(map[string]any{"attachments": []any{attachment}})
	if err != nil {
		return nil, discordOperationError(operation)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	file, err := writer.CreateFormFile("files[0]", filename)
	if err != nil {
		return nil, discordOperationError(operation)
	}
	if _, err = file.Write([]byte(content)); err != nil {
		return nil, discordOperationError(operation)
	}
	if err = writer.WriteField("payload_json", string(payload)); err != nil {
		return nil, discordOperationError(operation)
	}
	if err = writer.Close(); err != nil {
		return nil, discordOperationError(operation)
	}
	data, err := c.do(ctx, config, operation, http.MethodPost, c.messagePath(channel), body.Bytes(), writer.FormDataContentType(), 0)
	if err != nil {
		return nil, err
	}
	var response discordMessageResponse
	if json.Unmarshal(data, &response) != nil || len(response.Attachments) == 0 {
		return nil, discordOperationError(operation)
	}
	id, idOK := discordRawRequiredString(response.Attachments[0].ID)
	permalink, permalinkOK := discordRawRequiredString(response.Attachments[0].URL)
	if !idOK || !permalinkOK {
		return nil, discordOperationError(operation)
	}
	return map[string]any{"file_id": id, "permalink": permalink}, nil
}

func (c *Client) webhook(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "webhook"
	text, textOK := discordRequiredString(inputs, "text")
	if !textOK || strings.TrimSpace(config.webhookURL) == "" {
		return nil, discordOperationError(operation)
	}
	payload := map[string]any{"content": text}
	if !discordAddEmbeds(payload, inputs) {
		return nil, discordOperationError(operation)
	}
	webhookURL, err := url.Parse(config.webhookURL)
	if err != nil || webhookURL.Scheme == "" || webhookURL.Host == "" {
		return nil, discordOperationError(operation)
	}
	query := webhookURL.Query()
	query.Set("wait", "true")
	webhookURL.RawQuery = query.Encode()
	response, err := c.discordJSON(ctx, discordConfig{}, operation, http.MethodPost, webhookURL.String(), payload)
	if err != nil {
		return nil, err
	}
	id, ok := discordRawRequiredString(response.ID)
	if !ok {
		return nil, discordOperationError(operation)
	}
	return map[string]any{"message_id": id}, nil
}

func (c *Client) threadCreate(ctx context.Context, config discordConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "thread_create"
	channel, channelOK := discordRequiredString(inputs, "channel")
	messageID, messageOK := discordRequiredString(inputs, "message_id")
	name, nameOK := discordRequiredString(inputs, "name")
	if !channelOK || !messageOK || !nameOK || strings.TrimSpace(config.botToken) == "" {
		return nil, discordOperationError(operation)
	}
	endpoint := c.messagePath(channel) + "/" + url.PathEscape(messageID) + "/threads"
	body, err := json.Marshal(map[string]any{"name": name})
	if err != nil {
		return nil, discordOperationError(operation)
	}
	data, err := c.do(ctx, config, operation, http.MethodPost, endpoint, body, "application/json", 0)
	if err != nil {
		return nil, err
	}
	var response discordThreadResponse
	if json.Unmarshal(data, &response) != nil {
		return nil, discordOperationError(operation)
	}
	id, ok := discordRawRequiredString(response.ID)
	if !ok {
		return nil, discordOperationError(operation)
	}
	return map[string]any{"thread_id": id}, nil
}

func (c *Client) discordJSON(ctx context.Context, config discordConfig, operation, method, endpoint string, payload map[string]any) (discordMessageResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return discordMessageResponse{}, discordOperationError(operation)
	}
	data, err := c.do(ctx, config, operation, method, endpoint, body, "application/json", 0)
	if err != nil {
		return discordMessageResponse{}, err
	}
	var response discordMessageResponse
	if json.Unmarshal(data, &response) != nil {
		return discordMessageResponse{}, discordOperationError(operation)
	}
	return response, nil
}

func (c *Client) messagePath(channel string) string {
	return c.origin + "/channels/" + url.PathEscape(channel) + "/messages"
}

func discordRequiredString(inputs map[string]any, key string) (string, bool) {
	value, ok := inputs[key].(string)
	return value, ok && strings.TrimSpace(value) != ""
}

func discordOptionalString(inputs map[string]any, key string) (string, bool) {
	value, exists := inputs[key]
	if !exists {
		return "", false
	}
	text, ok := value.(string)
	return text, ok && strings.TrimSpace(text) != ""
}

func discordAddEmbeds(payload, inputs map[string]any) bool {
	rich, exists := inputs["rich"]
	if !exists {
		return true
	}
	embeds, err := discordWebhookEmbeds(rich)
	if err != nil {
		return false
	}
	payload["embeds"] = embeds
	return true
}

func discordRawRequiredString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil || strings.TrimSpace(value) == "" {
		return "", false
	}
	return value, true
}
