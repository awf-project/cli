package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Mock Logger ---

type mockLogger struct {
	messages []string
}

func (m *mockLogger) Debug(msg string, fields ...any) {
	m.messages = append(m.messages, fmt.Sprint(append([]any{msg}, fields...)...))
}

func (m *mockLogger) Info(msg string, fields ...any) {
	m.messages = append(m.messages, fmt.Sprint(append([]any{msg}, fields...)...))
}

func (m *mockLogger) Warn(msg string, fields ...any) {
	m.messages = append(m.messages, fmt.Sprint(append([]any{msg}, fields...)...))
}

func (m *mockLogger) Error(msg string, fields ...any) {
	m.messages = append(m.messages, fmt.Sprint(append([]any{msg}, fields...)...))
}

func (m *mockLogger) WithContext(ctx map[string]any) ports.Logger {
	return m
}

// --- Mock HTTPDoer ---

type mockHTTPDoer struct {
	response *http.Response
	err      error
	requests []*http.Request
}

func (m *mockHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	m.requests = append(m.requests, req)
	return m.response, m.err
}

type contextObservingHTTPDoer struct {
	requestContexts chan<- context.Context
}

type changingDeadlineContext struct {
	context.Context
	firstDeadline time.Time
	mu            sync.Mutex
	deadlineCalls int
}

func (c *changingDeadlineContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.deadlineCalls++
	if c.deadlineCalls == 1 {
		return c.firstDeadline, true
	}
	return c.Context.Deadline()
}

func (d *contextObservingHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	d.requestContexts <- req.Context()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("ok")),
	}, nil
}

// --- Interface compliance tests ---

func TestHTTPOperationProvider_ImplementsInterface(t *testing.T) {
	var _ ports.OperationProvider = (*HTTPOperationProvider)(nil)
}

// --- Constructor tests ---

func TestNewHTTPOperationProvider(t *testing.T) {
	client := httpx.NewClient()
	logger := &mockLogger{}

	provider := NewHTTPOperationProvider(client, logger)

	require.NotNil(t, provider, "NewHTTPOperationProvider() should not return nil")
	assert.Same(t, client, provider.client, "provider should retain the supplied client")
	assert.Same(t, logger, provider.logger, "provider should retain the supplied logger")
	assert.Len(t, provider.operations, len(AllOperations()), "operations map should be initialized with all operations")
}

func TestNewHTTPOperationProvider_RegistersAllOperations(t *testing.T) {
	client := httpx.NewClient()
	logger := &mockLogger{}

	provider := NewHTTPOperationProvider(client, logger)

	expectedOps := AllOperations()
	assert.Len(t, provider.operations, len(expectedOps), "should register all operations")

	for _, expectedOp := range expectedOps {
		registeredOp, found := provider.operations[expectedOp.Name]
		require.True(t, found, "operation %s should be registered", expectedOp.Name)
		assert.Equal(t, expectedOp.Name, registeredOp.Name, "operation name should match")
	}
}

// --- GetOperation tests ---

func TestHTTPOperationProvider_GetOperation_HTTPRequest(t *testing.T) {
	provider := newTestProvider()

	op, found := provider.GetOperation("http.request")

	require.True(t, found, "http.request should be found")
	require.NotNil(t, op, "operation should not be nil")
	assert.Equal(t, "http.request", op.Name)
	assert.Contains(t, op.Description, "HTTP request")
}

func TestHTTPOperationProvider_GetOperation_NonExistent(t *testing.T) {
	provider := newTestProvider()

	tests := []struct {
		name          string
		operationName string
	}{
		{"unknown_operation", "http.unknown"},
		{"empty_name", ""},
		{"wrong_namespace", "github.create_pr"},
		{"partial_match", "http"},
		{"case_mismatch", "HTTP.Request"},
		{"typo", "http.requestt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op, found := provider.GetOperation(tt.operationName)

			assert.False(t, found, "operation %s should not be found", tt.operationName)
			assert.Nil(t, op, "operation should be nil when not found")
		})
	}
}

func TestHTTPOperationProvider_GetOperation_ValidatesSchema(t *testing.T) {
	provider := newTestProvider()

	op, found := provider.GetOperation("http.request")
	require.True(t, found)

	// Verify required inputs
	urlInput := op.Inputs["url"]
	assert.True(t, urlInput.Required, "url should be required")
	assert.Equal(t, pluginmodel.InputTypeString, urlInput.Type)

	methodInput := op.Inputs["method"]
	assert.True(t, methodInput.Required, "method should be required")
	assert.Equal(t, pluginmodel.InputTypeString, methodInput.Type)

	// Verify optional inputs
	headersInput := op.Inputs["headers"]
	assert.False(t, headersInput.Required, "headers should be optional")
	assert.Equal(t, pluginmodel.InputTypeObject, headersInput.Type)

	bodyInput := op.Inputs["body"]
	assert.False(t, bodyInput.Required, "body should be optional")
	assert.Equal(t, pluginmodel.InputTypeString, bodyInput.Type)

	timeoutInput := op.Inputs["timeout"]
	assert.False(t, timeoutInput.Required, "timeout should be optional")
	assert.Equal(t, pluginmodel.InputTypeInteger, timeoutInput.Type)
	assert.Nil(t, timeoutInput.Default, "timeout should not have a default")

	retryableInput := op.Inputs["retryable_status_codes"]
	assert.False(t, retryableInput.Required, "retryable_status_codes should be optional")
	assert.Equal(t, pluginmodel.InputTypeArray, retryableInput.Type)

	// Verify outputs
	expectedOutputs := []string{"status_code", "body", "headers", "body_truncated"}
	assert.Equal(t, expectedOutputs, op.Outputs, "outputs should match schema")
}

// --- ListOperations tests ---

func TestHTTPOperationProvider_ListOperations(t *testing.T) {
	provider := newTestProvider()

	ops := provider.ListOperations()

	require.Len(t, ops, 1, "should return 1 operation")
	assert.Equal(t, "http.request", ops[0].Name)
}

// --- Execute tests - Happy path ---

func TestHTTPOperationProvider_Execute_GET_Success(t *testing.T) {
	// Setup httptest server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "test-123")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message":"success"}`))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL + "/test",
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	// Assert the successful response contract.
	require.NoError(t, err, "Execute should not return error")
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success, "result should be successful")
	assert.Empty(t, result.Error, "error should be empty on success")

	// Verify outputs
	assert.Equal(t, 200, result.Outputs["status_code"], "status_code should be 200")
	assert.Equal(t, `{"message":"success"}`, result.Outputs["body"], "body should match response")

	headers, ok := result.Outputs["headers"].(map[string]string)
	require.True(t, ok, "headers should be map[string]string")
	assert.Equal(t, "application/json", headers["Content-Type"], "Content-Type header should be captured")
	assert.Equal(t, "test-123", headers["X-Request-Id"], "custom header should be captured")

	assert.False(t, result.Outputs["body_truncated"].(bool), "body should not be truncated")
}

func TestHTTPOperationProvider_Execute_POST_WithBodyAndHeaders(t *testing.T) {
	// Setup httptest server
	var receivedBody string
	var receivedHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		receivedHeaders = r.Header
		bodyBytes, _ := io.ReadAll(r.Body)
		receivedBody = string(bodyBytes)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":42}`))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL + "/users",
		"method": "POST",
		"headers": map[string]any{
			"Content-Type":  "application/json",
			"Authorization": "Bearer secret-token",
		},
		"body": `{"name":"John Doe"}`,
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)

	// Verify server received correct request
	assert.Equal(t, `{"name":"John Doe"}`, receivedBody, "server should receive request body")
	assert.Equal(t, "application/json", receivedHeaders.Get("Content-Type"))
	assert.Equal(t, "Bearer secret-token", receivedHeaders.Get("Authorization"))

	// Verify response
	assert.Equal(t, 201, result.Outputs["status_code"])
	assert.Equal(t, `{"id":42}`, result.Outputs["body"])
}

func TestHTTPOperationProvider_Execute_PUT_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PUT", r.Method)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL + "/resource/1",
		"method": "PUT",
		"body":   `{"status":"updated"}`,
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)
	assert.Equal(t, 204, result.Outputs["status_code"])
	assert.Equal(t, "", result.Outputs["body"], "204 response should have empty body")
}

func TestHTTPOperationProvider_Execute_DELETE_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "DELETE", r.Method)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"deleted":true}`))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL + "/resource/1",
		"method": "DELETE",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)
	assert.Equal(t, 200, result.Outputs["status_code"])
	assert.Equal(t, `{"deleted":true}`, result.Outputs["body"])
}

// --- Execute tests - Method variations ---

func TestHTTPOperationProvider_Execute_MethodCaseInsensitive(t *testing.T) {
	tests := []struct {
		name   string
		method string
	}{
		{"lowercase_get", "get"},
		{"uppercase_GET", "GET"},
		{"mixedcase_GeT", "GeT"},
		{"lowercase_post", "post"},
		{"uppercase_POST", "POST"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Method should be normalized to uppercase
				assert.Contains(t, []string{"GET", "POST"}, r.Method)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			provider := newTestProvider()
			inputs := map[string]any{
				"url":    server.URL,
				"method": tt.method,
			}

			result, err := provider.Execute(context.Background(), "http.request", inputs)

			require.NoError(t, err)
			require.NotNil(t, result, "successful execution should return a result")
			assert.True(t, result.Success)
		})
	}
}

// --- Execute tests - Edge cases ---

func TestHTTPOperationProvider_Execute_EmptyBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		assert.Empty(t, bodyBytes, "body should be empty")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "POST",
		"body":   "",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)
}

func TestHTTPOperationProvider_Execute_NoHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
		// No headers specified
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)
	assert.NotNil(t, result.Outputs["headers"], "headers output should exist even if empty")
}

func TestHTTPOperationProvider_Execute_MultiValueHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Send multi-value header
		w.Header().Add("Set-Cookie", "session=abc123")
		w.Header().Add("Set-Cookie", "tracking=xyz789")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)

	headers := result.Outputs["headers"].(map[string]string)
	// Multi-value headers should be joined with ", " per HTTP spec
	assert.Contains(t, headers["Set-Cookie"], "session=abc123")
	assert.Contains(t, headers["Set-Cookie"], "tracking=xyz789")
	assert.Contains(t, headers["Set-Cookie"], ", ", "multi-value headers should be joined with comma-space")
}

func TestHTTPOperationProvider_Execute_HeaderCanonicalization(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		w.Header().Set("x-custom-header", "value")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	headers := result.Outputs["headers"].(map[string]string)

	// Headers should be canonicalized (Content-Type not content-type)
	_, hasContentType := headers["Content-Type"]
	assert.True(t, hasContentType, "headers should be canonicalized to Content-Type")
}

func TestHTTPOperationProvider_Execute_LargeResponseBody(t *testing.T) {
	// Create response larger than 1MB
	largeBody := strings.Repeat("x", 1024*1024+1000) // 1MB + 1000 bytes

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(largeBody))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)

	// Body should be truncated to 1MB
	bodyStr := result.Outputs["body"].(string)
	assert.Equal(t, 1024*1024, len(bodyStr), "body should be truncated to 1MB")
	assert.True(t, result.Outputs["body_truncated"].(bool), "body_truncated should be true")
}

// --- Execute tests - Error handling ---

func TestHTTPOperationProvider_Execute_UnknownOperation(t *testing.T) {
	provider := newTestProvider()
	inputs := map[string]any{
		"url":    "http://example.com",
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.unknown", inputs)

	assert.Nil(t, result)
	require.EqualError(t, err, "unknown operation: http.unknown")
}

func TestHTTPOperationProvider_Execute_MissingURL(t *testing.T) {
	provider := newTestProvider()
	inputs := map[string]any{
		"method": "GET",
		// url missing
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success, "should fail when url is missing")
	assert.Empty(t, result.Outputs)
	assert.Equal(t, "http.request: url is required and must be a non-empty string", result.Error)
}

func TestHTTPOperationProvider_Execute_InvalidMethod(t *testing.T) {
	tests := []struct {
		name   string
		method string
	}{
		{"unsupported_PATCH", "PATCH"},
		{"unsupported_HEAD", "HEAD"},
		{"invalid_INVALID", "INVALID"},
		{"empty_method", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestProvider()
			inputs := map[string]any{
				"url":    "http://example.com",
				"method": tt.method,
			}

			result, err := provider.Execute(context.Background(), "http.request", inputs)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Success, "should fail for invalid method %s", tt.method)
			assert.Empty(t, result.Outputs)
			if tt.method == "" {
				assert.Equal(t, "http.request: method is required and must be a non-empty string", result.Error)
			} else {
				assert.Equal(t, "http.request: method must be one of: GET, POST, PUT, DELETE", result.Error)
			}
		})
	}
}

func TestHTTPOperationProvider_Execute_InvalidURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{"no_scheme", "example.com"},
		{"ftp_scheme", "ftp://example.com"},
		{"empty_url", ""},
		{"malformed", "ht!tp://example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newTestProvider()
			inputs := map[string]any{
				"url":    tt.url,
				"method": "GET",
			}

			result, err := provider.Execute(context.Background(), "http.request", inputs)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Success, "should fail for invalid URL %s", tt.url)
			assert.Empty(t, result.Outputs)
			if tt.url == "" {
				assert.Equal(t, "http.request: url is required and must be a non-empty string", result.Error)
			} else {
				assert.Equal(t, "http.request: url must start with http:// or https://", result.Error)
			}
		})
	}
}

func TestHTTPOperationProvider_Execute_ConnectionError(t *testing.T) {
	// Use a mock HTTPDoer that returns connection error
	const (
		secretToken = "transport-secret-token"
		secretBody  = "transport-secret-body"
		secretQuery = "transport-secret-query"
		secretError = "raw transport failure transport-secret-error"
	)
	mockDoer := &mockHTTPDoer{err: errors.New(secretError)}

	client := httpx.NewClient(httpx.WithDoer(mockDoer))
	logger := &mockLogger{}
	provider := NewHTTPOperationProvider(client, logger)

	inputs := map[string]any{
		"url":     "http://unreachable.invalid:12345/?api_key=" + secretQuery,
		"method":  "GET",
		"headers": map[string]any{"Authorization": "Bearer " + secretToken},
		"body":    secretBody,
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success, "should fail on connection error")
	assert.Empty(t, result.Outputs)
	assert.Equal(t, "http.request: request failed", result.Error)
	captured := result.Error + "\n" + strings.Join(logger.messages, "\n")
	for _, secret := range []string{secretToken, secretBody, secretQuery, secretError} {
		assert.NotContains(t, captured, secret)
	}
}

func TestHTTPOperationProvider_Execute_ContextCancellation(t *testing.T) {
	const (
		secretToken = "secret-token-value"
		secretBody  = "secret-request-body"
		secretQuery = "secret-api-key"
		secretReply = "secret-response-body"
	)
	started := make(chan struct{})
	releaseHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-releaseHandler:
		}
		_, _ = w.Write([]byte(secretReply))
	}))
	defer server.Close()

	logger := &mockLogger{}
	client := httpx.NewClient(httpx.WithTimeout(0))
	provider := NewHTTPOperationProvider(client, logger)
	inputs := map[string]any{
		"url":    server.URL + "/private?api_key=" + secretQuery,
		"method": "POST",
		"headers": map[string]any{
			"Authorization": "Bearer " + secretToken,
		},
		"body": secretBody,
	}

	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		result *pluginmodel.OperationResult
		err    error
	}
	completed := make(chan outcome, 1)
	go func() {
		result, err := provider.Execute(ctx, "http.request", inputs)
		completed <- outcome{result: result, err: err}
	}()

	requireProviderSignal(t, started, "HTTP handler did not start")
	cancel()
	got := receiveProviderOutcome(t, completed)
	close(releaseHandler)

	assert.Nil(t, got.result)
	require.Error(t, got.err)
	assert.ErrorIs(t, got.err, context.Canceled)
	assert.True(t, strings.HasPrefix(got.err.Error(), "http.request: request cancelled:"))
	captured := got.err.Error() + strings.Join(logger.messages, "\n")
	for _, secret := range []string{secretToken, secretBody, secretQuery, secretReply} {
		assert.NotContains(t, captured, secret)
	}
}

// --- Execute tests - Retryable status codes ---

func TestHTTPOperationProvider_Execute_RetryableStatusCode_503(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable) // 503
		_, _ = w.Write([]byte("Service temporarily unavailable"))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":                    server.URL,
		"method":                 "GET",
		"retryable_status_codes": []any{429, 502, 503},
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	// Should return Success=false with error indicating retryable failure
	require.NoError(t, err, "should not return Go error, but operation result with Success=false")
	require.NotNil(t, result)
	assert.False(t, result.Success, "should be marked as failure for retryable status")
	assert.Equal(t, "http.request: retryable status code 503", result.Error)

	// Outputs should still capture the response
	assert.Equal(t, 503, result.Outputs["status_code"])
	assert.NotEmpty(t, result.Outputs["body"])
}

func TestHTTPOperationProvider_Execute_RetryableStatusCode_429(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests) // 429
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":                    server.URL,
		"method":                 "POST",
		"retryable_status_codes": []any{429},
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success, "429 should be treated as retryable failure")
	assert.Equal(t, "http.request: retryable status code 429", result.Error)
	assert.Equal(t, 429, result.Outputs["status_code"])
}

func TestHTTPOperationProvider_Execute_NonRetryableStatusCode_404(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // 404
		_, _ = w.Write([]byte("Not found"))
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":                    server.URL,
		"method":                 "GET",
		"retryable_status_codes": []any{429, 503}, // 404 not in list
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	// 404 is not retryable, but it's a successful HTTP transaction
	// Depending on implementation, this might be Success=true with status_code=404
	// or Success=false for 4xx errors
	require.NoError(t, err)
	require.NotNil(t, result, "HTTP response should return a result")
	assert.Equal(t, 404, result.Outputs["status_code"])
	assert.Equal(t, "Not found", result.Outputs["body"])

	// If Success=false, error should NOT mention "retryable"
	if !result.Success {
		assert.NotContains(t, result.Error, "retryable", "404 should not be marked as retryable")
	}
}

func TestHTTPOperationProvider_Execute_NoRetryableCodesSpecified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable) // 503
	}))
	defer server.Close()

	provider := newTestProvider()
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
		// No retryable_status_codes specified
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	// Without retryable_status_codes, 503 should be treated normally (not as retryable)
	require.NoError(t, err)
	require.NotNil(t, result, "HTTP response should return a result")
	assert.Equal(t, 503, result.Outputs["status_code"])

	// If marked as failure, should NOT mention "retryable"
	if !result.Success {
		assert.NotContains(t, result.Error, "retryable")
	}
}

// --- Execute tests - Timeout configuration ---

func TestHTTPOperationProvider_Execute_CustomTimeout(t *testing.T) {
	tests := []struct {
		name                 string
		parentTimeout        time.Duration
		inputTimeout         int
		maxElapsed           time.Duration
		wantOperationTimeout bool
	}{
		{name: "explicit timeout", inputTimeout: 1, maxElapsed: 2 * time.Second, wantOperationTimeout: true},
		{name: "shorter parent deadline wins", parentTimeout: 50 * time.Millisecond, inputTimeout: 5, maxElapsed: time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}))
			defer server.Close()

			provider := NewHTTPOperationProvider(httpx.NewClient(httpx.WithTimeout(0)), &mockLogger{})
			ctx := context.Background()
			if tt.parentTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.parentTimeout)
				defer cancel()
			}
			started := time.Now()
			result, err := provider.Execute(ctx, "http.request", map[string]any{
				"url": server.URL, "method": "GET", "timeout": tt.inputTimeout,
			})

			assert.Nil(t, result)
			require.Error(t, err)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			if tt.wantOperationTimeout {
				assert.True(t, strings.HasPrefix(err.Error(), "http.request: request timeout after "+(time.Duration(tt.inputTimeout)*time.Second).String()))
			} else {
				assert.True(t, strings.HasPrefix(err.Error(), "http.request: request timeout:"))
				assert.NotContains(t, err.Error(), "request timeout after")
			}
			assert.Less(t, time.Since(started), tt.maxElapsed)
		})
	}

	t.Run("effective parent deadline wins when deadline changes during child creation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer server.Close()

		parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		ctx := &changingDeadlineContext{
			Context:       parent,
			firstDeadline: time.Now().Add(2 * time.Second),
		}
		provider := NewHTTPOperationProvider(httpx.NewClient(httpx.WithTimeout(0)), &mockLogger{})

		result, err := provider.Execute(ctx, "http.request", map[string]any{
			"url": server.URL, "method": "GET", "timeout": 1,
		})

		assert.Nil(t, result)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.True(t, strings.HasPrefix(err.Error(), "http.request: request timeout:"))
		assert.NotContains(t, err.Error(), "request timeout after")
	})

	t.Run("successful request cancels child context", func(t *testing.T) {
		requestContexts := make(chan context.Context, 1)
		provider := NewHTTPOperationProvider(
			httpx.NewClient(httpx.WithTimeout(0), httpx.WithDoer(&contextObservingHTTPDoer{requestContexts: requestContexts})),
			&mockLogger{},
		)

		result, err := provider.Execute(context.Background(), "http.request", map[string]any{
			"url":     "http://example.invalid/success",
			"method":  "GET",
			"timeout": 5,
		})

		require.NoError(t, err)
		require.NotNil(t, result, "successful execution should return a result")
		require.True(t, result.Success)
		requestCtx := receiveProviderRequestContext(t, requestContexts)
		requireProviderSignal(t, requestCtx.Done(), "explicit-timeout child context was not cancelled after success")
		assert.ErrorIs(t, requestCtx.Err(), context.Canceled)
	})
}

func TestHTTPOperationProvider_Execute_TimeoutRange(t *testing.T) {
	const maxTimeoutSeconds = int64(^uint64(0)>>1) / int64(time.Second)

	for _, timeout := range []any{int(maxTimeoutSeconds), float64(maxTimeoutSeconds)} {
		t.Run(fmt.Sprintf("largest representable second count %T", timeout), func(t *testing.T) {
			requestContexts := make(chan context.Context, 1)
			provider := NewHTTPOperationProvider(
				httpx.NewClient(httpx.WithTimeout(0), httpx.WithDoer(&contextObservingHTTPDoer{requestContexts: requestContexts})),
				&mockLogger{},
			)

			result, err := provider.Execute(context.Background(), "http.request", map[string]any{
				"url": "http://example.invalid/success", "method": "GET", "timeout": timeout,
			})

			require.NoError(t, err)
			require.NotNil(t, result, "successful execution should return a result")
			require.True(t, result.Success)
			requestCtx := receiveProviderRequestContext(t, requestContexts)
			deadline, ok := requestCtx.Deadline()
			require.True(t, ok)
			assert.Greater(t, time.Until(deadline), 0*time.Second)
		})
	}

	for _, timeout := range []any{int(maxTimeoutSeconds + 1), float64(maxTimeoutSeconds + 1), 1.5} {
		t.Run(fmt.Sprintf("unsupported value %T %v", timeout, timeout), func(t *testing.T) {
			provider := newTestProvider()

			result, err := provider.Execute(context.Background(), "http.request", map[string]any{
				"url": "http://example.invalid/secret", "method": "GET", "timeout": timeout,
			})

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Success)
			assert.Equal(t, "http.request: timeout must be a positive integer within the supported range", result.Error)
			assert.NotContains(t, result.Error, "secret")
		})
	}
}

func TestHTTPOperationProvider_Execute_WithoutConfiguredTimeout(t *testing.T) {
	deadlineObserved := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasDeadline := r.Context().Deadline()
		deadlineObserved <- hasDeadline
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := NewHTTPOperationProvider(httpx.NewClient(httpx.WithTimeout(0)), &mockLogger{})
	inputs := map[string]any{
		"url":    server.URL,
		"method": "GET",
	}

	result, err := provider.Execute(context.Background(), "http.request", inputs)

	require.NoError(t, err)
	require.NotNil(t, result, "successful execution should return a result")
	assert.True(t, result.Success)
	select {
	case hasDeadline := <-deadlineObserved:
		assert.False(t, hasDeadline)
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP handler did not report request deadline")
	}
}

func requireProviderSignal(t *testing.T, signal <-chan struct{}, failureMessage string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatal(failureMessage)
	}
}

func receiveProviderOutcome[T any](t *testing.T, outcomes <-chan T) T {
	t.Helper()
	select {
	case outcome := <-outcomes:
		return outcome
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP operation did not return after cancellation")
		var zero T
		return zero
	}
}

func receiveProviderRequestContext(t *testing.T, contexts <-chan context.Context) context.Context {
	t.Helper()
	select {
	case requestCtx := <-contexts:
		return requestCtx
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP transport did not receive a request context")
		return nil
	}
}

// --- Helper functions ---

func newTestProvider() *HTTPOperationProvider {
	client := httpx.NewClient()
	logger := &mockLogger{}
	return NewHTTPOperationProvider(client, logger)
}
