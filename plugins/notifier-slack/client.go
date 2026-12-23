package notifierslack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
)

const (
	slackAPIOrigin = "https://slack.com/api/"
	slackBodyCap   = int64(1048576)
)

type Client struct {
	http   *httpx.Client
	doer   httpx.HTTPDoer
	logger retry.Logger
	wait   slackWaitFunc
}

type slackWaitFunc func(context.Context, time.Duration) error

type slackThrottle struct {
	delay  time.Duration
	source string
	stop   bool
}

type slackRateLimitError struct{}

func (slackRateLimitError) Error() string { return "notifier-slack: rate limited" }

type slackOperationFailure struct {
	message string
	cause   error
}

func (e slackOperationFailure) Error() string {
	return "notifier-slack: operation failed: " + e.message
}

func (e slackOperationFailure) Unwrap() []error {
	if e.cause == nil {
		return []error{sdk.ErrOperationFailed}
	}
	return []error{sdk.ErrOperationFailed, e.cause}
}

// Slack responses are wrappers with an ok field. Payload fields stay raw until
// operation-specific validation so malformed successes cannot escape the adapter.
type slackAPIResponse struct {
	OK               bool            `json:"ok"`
	TS               json.RawMessage `json:"ts"`
	Channel          json.RawMessage `json:"channel"`
	Messages         json.RawMessage `json:"messages"`
	HasMore          bool            `json:"has_more"`
	ResponseMetadata json.RawMessage `json:"response_metadata"`
	UploadURL        json.RawMessage `json:"upload_url"`
	FileID           json.RawMessage `json:"file_id"`
	Files            json.RawMessage `json:"files"`
	File             json.RawMessage `json:"file"`
}

type slackMessage struct {
	TS       json.RawMessage `json:"ts"`
	ThreadTS json.RawMessage `json:"thread_ts"`
	Text     json.RawMessage `json:"text"`
	User     json.RawMessage `json:"user"`
}

type slackFile struct {
	Name      json.RawMessage `json:"name"`
	Title     json.RawMessage `json:"title"`
	ID        json.RawMessage `json:"id"`
	Permalink json.RawMessage `json:"permalink"`
}

type slackResponseMetadata struct {
	NextCursor json.RawMessage `json:"next_cursor"`
}

type slackOperationError string

func (e slackOperationError) Error() string { return "notifier-slack: operation failed: " + string(e) }
func (slackOperationError) Unwrap() error   { return sdk.ErrOperationFailed }

func NewClient(doer httpx.HTTPDoer, logger retry.Logger) *Client {
	httpClient := httpx.NewClient()
	if doer != nil {
		httpClient = httpx.NewClient(httpx.WithDoer(doer))
	}
	return &Client{http: httpClient, doer: doer, logger: logger, wait: waitForSlackRetry}
}

func waitForSlackRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("slack retry wait interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func classifySlackThrottle(response *httpx.Response) (slackThrottle, bool) {
	if response.StatusCode != http.StatusTooManyRequests {
		var envelope struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(response.Body), &envelope) != nil || envelope.OK || envelope.Error != "ratelimited" {
			return slackThrottle{}, false
		}
	}
	value := strings.TrimSpace(response.Headers["Retry-After"])
	seconds, err := strconv.ParseUint(value, 10, 64)
	if errors.Is(err, strconv.ErrRange) || seconds > math.MaxInt64/uint64(time.Second) {
		// The provider refused the request and its delay cannot be represented.
		return slackThrottle{stop: true}, true
	}
	if err == nil && seconds > 0 {
		return slackThrottle{delay: time.Duration(seconds) * time.Second, source: "provider"}, true
	}
	return slackThrottle{source: "fallback"}, true
}

func (c *Client) executeSlackAttempt(ctx context.Context, method, endpoint string, headers map[string]string, body []byte) (*httpx.Response, error) {
	if c.doer == nil {
		response, err := c.http.Do(ctx, method, endpoint, headers, string(body), slackBodyCap)
		if err != nil {
			return nil, fmt.Errorf("slack HTTP attempt failed: %w", err)
		}
		return response, nil
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create Slack request: %w", err)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := c.doer.Do(request)
	if err != nil {
		return nil, fmt.Errorf("execute Slack request: %w", httpx.RedactError(err))
	}
	if response == nil || response.Body == nil {
		return nil, errors.New("invalid empty HTTP response")
	}
	defer response.Body.Close()
	responseBody, truncated, err := httpx.ReadBody(response.Body, slackBodyCap)
	if err != nil {
		return nil, fmt.Errorf("read Slack response: %w", httpx.RedactError(err))
	}
	responseHeaders := make(map[string]string, len(response.Header))
	for key, values := range response.Header {
		responseHeaders[key] = strings.Join(values, ", ")
	}
	return &httpx.Response{
		StatusCode: response.StatusCode,
		Body:       responseBody,
		Headers:    responseHeaders,
		Truncated:  truncated,
	}, nil
}

func (c *Client) waitForThrottle(ctx context.Context, operation string, attempt int, throttle slackThrottle) error {
	if throttle.source == "fallback" {
		throttle.delay = time.Duration(1<<(attempt-1)) * time.Second
	}
	if c.logger != nil {
		c.logger.Debug("notifier-slack: retrying rate-limited request",
			"operation", operation, "attempt", attempt,
			"delay_source", throttle.source, "delay", throttle.delay)
	}
	return c.wait(ctx, throttle.delay)
}

func validSlackHTTPStatus(response *httpx.Response, exactStatus int) bool {
	if response.Truncated {
		return false
	}
	if exactStatus != 0 {
		return response.StatusCode == exactStatus
	}
	return response.StatusCode >= 200 && response.StatusCode < 300
}

func (c *Client) do(ctx context.Context, config SlackConfig, operation, method, endpoint string, body []byte, contentType string, exactStatus int) ([]byte, error) {
	headers := make(map[string]string, 2)
	if config.Token != "" {
		headers["Authorization"] = "Bearer " + config.Token
	}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if ctx.Err() != nil {
			return nil, slackOperationFailure{message: operation, cause: ctx.Err()}
		}
		response, err := c.executeSlackAttempt(ctx, method, endpoint, headers, body)
		if ctx.Err() != nil {
			return nil, slackOperationFailure{message: operation, cause: ctx.Err()}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, slackOperationFailure{message: operation, cause: err}
			}
			return nil, slackOperationError(operation)
		}
		if response == nil {
			return nil, slackOperationError(operation)
		}
		throttle, throttled := classifySlackThrottle(response)
		if throttled {
			if throttle.stop {
				return nil, slackOperationError(operation)
			}
			if attempt == 3 {
				return nil, slackOperationFailure{message: "rate limit exhausted after 3 attempts", cause: slackRateLimitError{}}
			}
			if err := c.waitForThrottle(ctx, operation, attempt, throttle); err != nil {
				return nil, slackOperationFailure{message: operation, cause: err}
			}
			continue
		}
		if !validSlackHTTPStatus(response, exactStatus) {
			return nil, slackOperationError(operation)
		}
		return []byte(response.Body), nil
	}
	return nil, slackOperationFailure{message: "rate limit exhausted after 3 attempts", cause: slackRateLimitError{}}
}

func (c *Client) slackRequest(ctx context.Context, config SlackConfig, operation, method, path string, body []byte, contentType string) (slackAPIResponse, error) {
	data, err := c.do(ctx, config, operation, method, slackAPIOrigin+path, body, contentType, 0)
	if err != nil {
		return slackAPIResponse{}, err
	}
	var response slackAPIResponse
	if json.Unmarshal(data, &response) != nil || !response.OK {
		return slackAPIResponse{}, slackOperationError(operation)
	}
	return response, nil
}

func (c *Client) postJSON(ctx context.Context, config SlackConfig, operation, path string, payload map[string]any) (slackAPIResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return slackAPIResponse{}, slackOperationError(operation)
	}
	return c.slackRequest(ctx, config, operation, http.MethodPost, path, body, "application/json")
}

func (c *Client) send(ctx context.Context, config SlackConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "send"
	channel, channelOK := requiredInput(inputs, "channel")
	text, textOK := requiredInput(inputs, "text")
	if !channelOK || !textOK {
		return nil, slackOperationError(operation)
	}
	payload := map[string]any{"channel": channel, "text": truncateSlackText(text)}
	addOptional(payload, "thread_ts", inputs, "thread_id")
	if blocks, ok := blocksInput(inputs); ok {
		payload["blocks"] = blocks
	}
	response, err := c.postJSON(ctx, config, operation, "chat.postMessage", payload)
	if err != nil {
		return nil, err
	}
	ts, tsOK := requiredString(response.TS)
	responseChannel, responseChannelOK := requiredString(response.Channel)
	if !tsOK || !responseChannelOK {
		return nil, slackOperationError(operation)
	}
	return map[string]any{"message_id": ts, "channel": responseChannel}, nil
}

func (c *Client) update(ctx context.Context, config SlackConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "update"
	channel, channelOK := requiredInput(inputs, "channel")
	messageID, messageOK := requiredInput(inputs, "message_id")
	text, textOK := requiredInput(inputs, "text")
	if !channelOK || !messageOK || !textOK {
		return nil, slackOperationError(operation)
	}
	payload := map[string]any{"channel": channel, "ts": messageID, "text": truncateSlackText(text)}
	if blocks, ok := blocksInput(inputs); ok {
		payload["blocks"] = blocks
	}
	response, err := c.postJSON(ctx, config, operation, "chat.update", payload)
	if err != nil {
		return nil, err
	}
	ts, ok := requiredString(response.TS)
	if !ok {
		return nil, slackOperationError(operation)
	}
	return map[string]any{"message_id": ts}, nil
}

func (c *Client) react(ctx context.Context, config SlackConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "react"
	channel, channelOK := requiredInput(inputs, "channel")
	messageID, messageOK := requiredInput(inputs, "message_id")
	emoji, emojiOK := requiredInput(inputs, "emoji")
	if !channelOK || !messageOK || !emojiOK {
		return nil, slackOperationError(operation)
	}
	_, err := c.postJSON(ctx, config, operation, "reactions.add", map[string]any{
		"channel": channel, "timestamp": messageID, "name": emoji,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (c *Client) threadReplies(ctx context.Context, config SlackConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "thread_replies"
	channel, channelOK := requiredInput(inputs, "channel")
	threadID, threadOK := requiredInput(inputs, "thread_id")
	if !channelOK || !threadOK {
		return nil, slackOperationError(operation)
	}
	replies := make([]any, 0)
	cursor := ""
	seen := make(map[string]struct{})
	const maxThreadPages = 100
	remaining := 4 << 20
	for {
		query := url.Values{"channel": {channel}, "ts": {threadID}, "limit": {"200"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		response, err := c.slackRequest(ctx, config, operation, http.MethodGet, "conversations.replies?"+query.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		remaining -= len(response.Messages) + len(response.ResponseMetadata)
		if remaining < 0 {
			return nil, slackOperationFailure{message: "thread_replies exceeded 4 MiB"}
		}
		var valid bool
		replies, valid = appendSlackReplies(replies, response.Messages, threadID)
		if !valid {
			return nil, slackOperationError(operation)
		}
		cursor, valid = nextSlackCursor(response.ResponseMetadata)
		if !valid || (response.HasMore && cursor == "") {
			return nil, slackOperationError(operation)
		}
		if cursor == "" {
			return map[string]any{"replies": replies}, nil
		}
		if len(seen) >= maxThreadPages-1 {
			return nil, slackOperationFailure{message: "thread_replies exceeded 100 pages"}
		}
		if _, repeated := seen[cursor]; repeated {
			return nil, slackOperationError(operation)
		}
		seen[cursor] = struct{}{}
	}
}

func appendSlackReplies(replies []any, raw json.RawMessage, parentID string) ([]any, bool) {
	var messages []slackMessage
	if len(raw) == 0 || json.Unmarshal(raw, &messages) != nil || messages == nil {
		return nil, false
	}
	for _, message := range messages {
		ts, tsOK := requiredString(message.TS)
		text, textOK := rawString(message.Text, true)
		user, userOK := rawString(message.User, false)
		if !tsOK || !textOK || !userOK {
			return nil, false
		}
		if ts == parentID {
			continue
		}
		threadID := parentID
		if len(message.ThreadTS) != 0 {
			var valid bool
			threadID, valid = requiredString(message.ThreadTS)
			if !valid {
				return nil, false
			}
		}
		replies = append(replies, map[string]any{"message_id": ts, "thread_id": threadID, "text": text, "user": user})
	}
	return replies, true
}

func nextSlackCursor(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	var metadata slackResponseMetadata
	if json.Unmarshal(raw, &metadata) != nil {
		return "", false
	}
	if len(metadata.NextCursor) == 0 {
		return "", true
	}
	return rawString(metadata.NextCursor, true)
}

func (c *Client) upload(ctx context.Context, config SlackConfig, inputs map[string]any) (map[string]any, error) {
	const operation = "upload"
	channel, channelOK := requiredInput(inputs, "channel")
	filename, filenameOK := requiredInput(inputs, "filename")
	content, contentOK := inputs["content"].(string)
	if !channelOK || !filenameOK || !contentOK {
		return nil, slackOperationError(operation)
	}
	uploadURL, fileID, err := c.acquireUpload(ctx, config, filename, len(content))
	if err != nil {
		return nil, err
	}
	if _, err = c.do(ctx, SlackConfig{}, operation, http.MethodPost, uploadURL, []byte(content), "application/octet-stream", http.StatusOK); err != nil {
		return nil, err
	}
	fileEntry := map[string]any{"id": fileID}
	addOptional(fileEntry, "title", inputs, "title")
	completion := map[string]any{"files": []any{fileEntry}, "channel_id": channel}
	addOptional(completion, "initial_comment", inputs, "initial_comment")
	addOptional(completion, "thread_ts", inputs, "thread_id")
	completed, err := c.postJSON(ctx, config, operation, "files.completeUploadExternal", completion)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"file_id": fileID, "name": filename}
	if title, ok := inputs["title"].(string); ok && title != "" {
		result["title"] = title
	}
	if err := c.populateUploadResult(ctx, config, fileID, completed.Files, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (f *slackFile) applyMetadata(result map[string]any) {
	if name, ok := requiredString(f.Name); ok {
		result["name"] = name
	}
	if title, ok := requiredString(f.Title); ok {
		result["title"] = title
	}
}

func (c *Client) acquireUpload(ctx context.Context, config SlackConfig, filename string, size int) (uploadURL, fileID string, err error) {
	const operation = "upload"
	form := url.Values{"filename": {filename}, "length": {strconv.Itoa(size)}}
	acquired, err := c.slackRequest(ctx, config, operation, http.MethodPost, "files.getUploadURLExternal", []byte(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return "", "", err
	}
	uploadURL, uploadURLOK := requiredString(acquired.UploadURL)
	fileID, fileIDOK := requiredString(acquired.FileID)
	if !uploadURLOK || !fileIDOK {
		return "", "", slackOperationError(operation)
	}
	return uploadURL, fileID, nil
}

func (c *Client) populateUploadResult(ctx context.Context, config SlackConfig, fileID string, raw json.RawMessage, result map[string]any) error {
	const operation = "upload"
	files, ok := parseFiles(raw)
	if !ok {
		return slackOperationError(operation)
	}
	permalink := ""
	matched := false
	for _, file := range files {
		id, valid := requiredString(file.ID)
		if valid && id == fileID {
			matched = true
			file.applyMetadata(result)
			permalink, _ = requiredString(file.Permalink)
			break
		}
	}
	if !matched {
		return slackOperationError(operation)
	}
	if permalink == "" {
		info, requestErr := c.slackRequest(ctx, config, operation, http.MethodGet, "files.info?file="+url.QueryEscape(fileID), nil, "")
		if requestErr != nil {
			return requestErr
		}
		var file slackFile
		if len(info.File) == 0 || json.Unmarshal(info.File, &file) != nil {
			return slackOperationError(operation)
		}
		infoID, idOK := requiredString(file.ID)
		permalink, ok = requiredString(file.Permalink)
		if !idOK || infoID != fileID || !ok {
			return slackOperationError(operation)
		}
		file.applyMetadata(result)
	}
	result["permalink"] = permalink
	return nil
}

func requiredInput(inputs map[string]any, key string) (string, bool) {
	value, ok := inputs[key].(string)
	return value, ok && strings.TrimSpace(value) != ""
}

func addOptional(target map[string]any, targetKey string, inputs map[string]any, inputKey string) {
	if value, ok := inputs[inputKey].(string); ok && value != "" {
		target[targetKey] = value
	}
}

func blocksInput(inputs map[string]any) (any, bool) {
	rich, ok := inputs["rich"].(map[string]any)
	if !ok {
		return nil, false
	}
	blocks, ok := rich["blocks"]
	return blocks, ok
}

func truncateSlackText(value string) string {
	if utf8.RuneCountInString(value) <= 4000 {
		return value
	}
	return string([]rune(value)[:4000])
}

func requiredString(raw json.RawMessage) (string, bool) {
	value, ok := rawString(raw, true)
	return value, ok && strings.TrimSpace(value) != ""
}

func rawString(raw json.RawMessage, required bool) (string, bool) {
	if len(raw) == 0 {
		return "", !required
	}
	var value *string
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return "", false
	}
	return *value, true
}

func parseFiles(raw json.RawMessage) ([]slackFile, bool) {
	var files []slackFile
	if len(raw) == 0 || json.Unmarshal(raw, &files) != nil || len(files) == 0 {
		return nil, false
	}
	return files, true
}
