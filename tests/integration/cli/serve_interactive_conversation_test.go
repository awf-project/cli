//go:build integration

package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	api "github.com/awf-project/cli/internal/interfaces/api"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"
)

const interactiveConversationWorkflow = `name: %s
version: "1.0.0"
states:
  initial: converse
  converse:
    type: agent
    mode: conversation
    provider: opencode
    prompt: %s
    timeout: 10
    conversation: {}
    on_success: done
  done:
    type: terminal
    status: success
`

const conversationDiagnosticBodyLimit = 1024

type sseEventData struct {
	Kind   string `json:"kind"`
	RunID  string `json:"run_id"`
	Status string `json:"status"`
}

type sseReadResult struct {
	event sseEventData
	err   error
}

type conversationSSEStream struct {
	executionID string
	response    *http.Response
	results     <-chan sseReadResult
	events      []sseEventData
}

func TestServeInteractiveConversationRunsRemainSessionScoped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures require /bin/sh")
	}

	const (
		firstWorkflow  = "interactive-session-one"
		secondWorkflow = "interactive-session-two"
		firstPrompt    = "session-one-prompt"
		secondPrompt   = "session-two-prompt"
		firstReply     = "continue-one"
		secondReply    = "continue-two"
	)
	confidentialValues := []string{firstReply, secondReply}
	boundaryPrefixLength := conversationDiagnosticBodyLimit - len(firstReply)/2
	boundaryDiagnostic := readBoundedResponse(t,
		strings.NewReader(strings.Repeat("x", boundaryPrefixLength)+firstReply), confidentialValues)
	require.Len(t, boundaryDiagnostic, conversationDiagnosticBodyLimit)
	require.NotContains(t, string(boundaryDiagnostic), firstReply[:len(firstReply)/2])

	testCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	env := newRootCommandTestEnvironment(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "xdg-state"))
	t.Chdir(t.TempDir())
	env.writeWorkflow(t, firstWorkflow, fmt.Sprintf(interactiveConversationWorkflow, firstWorkflow, firstPrompt))
	env.writeWorkflow(t, secondWorkflow, fmt.Sprintf(interactiveConversationWorkflow, secondWorkflow, secondPrompt))

	invocationDir := t.TempDir()
	installOpenCodeConversationFixture(t, invocationDir)

	output := &synchronizedBuffer{}
	previousRequestLogger := chiMiddleware.DefaultLogger
	chiMiddleware.DefaultLogger = chiMiddleware.RequestLogger(&chiMiddleware.DefaultLogFormatter{
		Logger:  log.New(output, "", 0),
		NoColor: true,
	})
	t.Cleanup(func() {
		chiMiddleware.DefaultLogger = previousRequestLogger
		captured := output.String()
		for _, confidential := range confidentialValues {
			if strings.Contains(captured, confidential) {
				t.Error("captured server diagnostics exposed a conversation reply")
			}
		}
	})

	baseURL := startServeWithOutput(t, output)
	firstExecutionID, secondExecutionID := postInteractiveRuns(t, testCtx, baseURL,
		[2]string{firstWorkflow, secondWorkflow}, confidentialValues)
	require.NotEqual(t, firstExecutionID, secondExecutionID)

	firstStream := openConversationSSE(t, testCtx, baseURL, firstExecutionID, confidentialValues)
	secondStream := openConversationSSE(t, testCtx, baseURL, secondExecutionID, confidentialValues)
	t.Cleanup(func() {
		_ = firstStream.response.Body.Close()
		_ = secondStream.response.Body.Close()
	})

	waitForConversationEvent(t, testCtx, firstStream, "input.required")
	waitForConversationEvent(t, testCtx, secondStream, "input.required")

	postConversationResponse(t, testCtx, baseURL, firstStream, firstReply, confidentialValues)
	waitForConversationEvent(t, testCtx, firstStream, "input.required")
	require.Equal(t, "running", getExecutionStatus(t, testCtx, baseURL, secondStream, confidentialValues))

	invocations := readOpenCodeInvocations(t, invocationDir)
	require.Equal(t, 1, countInvocation(invocations, []string{"run", firstReply, "--format", "json", "-s", "ses_one"}))
	require.Zero(t, countInvocation(invocations, []string{"run", firstReply, "--format", "json", "-s", "ses_two"}))
	require.Zero(t, countInvocation(invocations, []string{"run", secondReply, "--format", "json", "-s", "ses_two"}))

	postConversationResponse(t, testCtx, baseURL, secondStream, secondReply, confidentialValues)
	waitForConversationEvent(t, testCtx, secondStream, "input.required")

	postConversationResponse(t, testCtx, baseURL, firstStream, "", confidentialValues)
	postConversationResponse(t, testCtx, baseURL, secondStream, "", confidentialValues)
	waitForConversationTerminal(t, testCtx, firstStream)
	waitForConversationTerminal(t, testCtx, secondStream)

	require.Equal(t, "completed", getExecutionStatus(t, testCtx, baseURL, firstStream, confidentialValues))
	require.Equal(t, "completed", getExecutionStatus(t, testCtx, baseURL, secondStream, confidentialValues))

	invocations = readOpenCodeInvocations(t, invocationDir)
	require.Equal(t, 1, countInvocation(invocations, []string{"run", firstPrompt, "--format", "json"}))
	require.Equal(t, 1, countInvocation(invocations, []string{"run", secondPrompt, "--format", "json"}))
	require.Equal(t, 1, countInvocation(invocations, []string{"run", firstReply, "--format", "json", "-s", "ses_one"}))
	require.Equal(t, 1, countInvocation(invocations, []string{"run", secondReply, "--format", "json", "-s", "ses_two"}))
	require.Zero(t, countInvocation(invocations, []string{"run", firstReply, "--format", "json", "-s", "ses_two"}))
	require.Zero(t, countInvocation(invocations, []string{"run", secondReply, "--format", "json", "-s", "ses_one"}))
	require.NotContains(t, output.String(), "interactive_input_required")
}

func installOpenCodeConversationFixture(t *testing.T, invocationDir string) {
	t.Helper()

	fixtureDir := t.TempDir()
	fixturePath := filepath.Join(fixtureDir, "opencode")
	const script = `#!/bin/sh
record_file=$(mktemp "$AWF_TEST_INVOCATION_DIR/invocation.XXXXXX") || exit 70
for argument in "$@"; do
  printf '%s\n' "$argument"
done > "$record_file"

if [ "$#" -eq 4 ] && [ "$1" = auth ] && [ "$2" = list ] && [ "$3" = --format ] && [ "$4" = json ]; then
  printf '%s\n' '[{"connections":[{"id":"test"}]}]'
  exit 0
fi

session_id=
if [ "$#" -eq 4 ] && [ "$1" = run ] && [ "$2" = session-one-prompt ] && [ "$3" = --format ] && [ "$4" = json ]; then
  session_id=ses_one
elif [ "$#" -eq 4 ] && [ "$1" = run ] && [ "$2" = session-two-prompt ] && [ "$3" = --format ] && [ "$4" = json ]; then
  session_id=ses_two
elif [ "$#" -eq 6 ] && [ "$1" = run ] && [ "$2" = continue-one ] && [ "$3" = --format ] && [ "$4" = json ] && [ "$5" = -s ] && [ "$6" = ses_one ]; then
  session_id=ses_one
elif [ "$#" -eq 6 ] && [ "$1" = run ] && [ "$2" = continue-two ] && [ "$3" = --format ] && [ "$4" = json ] && [ "$5" = -s ] && [ "$6" = ses_two ]; then
  session_id=ses_two
else
  printf '%s\n' 'unexpected opencode fixture arguments' >&2
  exit 64
fi

printf '{"type":"step_start","sessionID":"%s"}\n' "$session_id"
printf '%s\n' '{"type":"text","part":{"text":"Continue?"}}'
`
	require.NoError(t, os.WriteFile(fixturePath, []byte(script), 0o700))
	t.Setenv("AWF_TEST_INVOCATION_DIR", invocationDir)
	t.Setenv("PATH", fixtureDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func postInteractiveRuns(
	t *testing.T,
	ctx context.Context,
	baseURL string,
	workflows [2]string,
	confidentialValues []string,
) (string, string) {
	t.Helper()

	input := api.RunWorkflowInput{}
	input.Body.Inputs = map[string]any{}
	payload, err := json.Marshal(input.Body)
	require.NoError(t, err)
	require.JSONEq(t, `{"inputs":{}}`, string(payload))

	type runRequest struct {
		req  *http.Request
		resp *http.Response
		err  error
	}
	var runs [len(workflows)]runRequest
	for i, name := range workflows {
		route := fmt.Sprintf("%s/api/workflows/local/%s/run", baseURL, name)
		runs[i].req = newConversationRequest(t, ctx, http.MethodPost, route, payload)
	}

	// Release both clients together and keep results in workflow order.
	var ready, done sync.WaitGroup
	ready.Add(len(runs))
	for i := range runs {
		done.Go(func() {
			ready.Done()
			ready.Wait()
			runs[i].resp, runs[i].err = http.DefaultClient.Do(runs[i].req)
		})
	}
	done.Wait()

	defer func() {
		for i := range runs {
			if runs[i].resp != nil {
				_ = runs[i].resp.Body.Close()
			}
		}
	}()
	var ids [len(workflows)]string
	for i, name := range workflows {
		run := &runs[i]
		require.NoError(t, run.err, "starting %s", name)
		body := readBoundedResponse(t, run.resp.Body, confidentialValues)
		if run.resp.StatusCode != http.StatusAccepted {
			failConversationHTTP(t, name, run.req.URL.String(), run.resp.StatusCode, body, nil, confidentialValues)
		}
		ids[i] = acceptedExecutionID(t, body)
	}
	return ids[0], ids[1]
}

func acceptedExecutionID(t *testing.T, body []byte) string {
	t.Helper()

	var output struct {
		Body struct {
			ExecutionID string `json:"execution_id"`
			Status      string `json:"status"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &output))
	require.Equal(t, "accepted", output.Body.Status)
	require.NotEmpty(t, output.Body.ExecutionID)
	return output.Body.ExecutionID
}

func openConversationSSE(
	t *testing.T,
	ctx context.Context,
	baseURL string,
	executionID string,
	confidentialValues []string,
) *conversationSSEStream {
	t.Helper()

	route := fmt.Sprintf("%s/api/executions/%s/events", baseURL, executionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, route, http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	if resp.StatusCode != http.StatusOK {
		body := readBoundedResponse(t, resp.Body, confidentialValues)
		_ = resp.Body.Close()
		failConversationHTTP(t, executionID, route, resp.StatusCode, body, nil, confidentialValues)
	}

	results := make(chan sseReadResult, 16)
	go func() {
		defer close(results)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var event sseEventData
			if unmarshalErr := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); unmarshalErr != nil {
				results <- sseReadResult{err: fmt.Errorf("decode SSE data: %w", unmarshalErr)}
				return
			}
			select {
			case results <- sseReadResult{event: event}:
			case <-ctx.Done():
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil && !errors.Is(scanErr, context.Canceled) {
			select {
			case results <- sseReadResult{err: fmt.Errorf("read SSE stream: %w", scanErr)}:
			case <-ctx.Done():
			}
		}
	}()

	return &conversationSSEStream{executionID: executionID, response: resp, results: results}
}

func waitForConversationEvent(
	t *testing.T,
	ctx context.Context,
	stream *conversationSSEStream,
	wantKind string,
) sseEventData {
	t.Helper()

	for {
		select {
		case <-ctx.Done():
			failConversationStream(t, stream, fmt.Sprintf("timed out waiting for %s", wantKind))
		case result, ok := <-stream.results:
			if !ok {
				failConversationStream(t, stream, fmt.Sprintf("stream closed before %s", wantKind))
			}
			if result.err != nil {
				failConversationStream(t, stream, result.err.Error())
			}
			stream.events = append(stream.events, result.event)
			if result.event.RunID != stream.executionID {
				failConversationStream(t, stream, "received event for another execution")
			}
			if result.event.Kind == wantKind {
				return result.event
			}
		}
	}
}

func waitForConversationTerminal(t *testing.T, ctx context.Context, stream *conversationSSEStream) {
	t.Helper()
	event := waitForConversationEvent(t, ctx, stream, "workflow.completed")
	require.Equal(t, "completed", event.Status, "terminal SSE status for execution %s", stream.executionID)
}

func postConversationResponse(
	t *testing.T,
	ctx context.Context,
	baseURL string,
	stream *conversationSSEStream,
	value string,
	confidentialValues []string,
) {
	t.Helper()

	input := api.RespondInput{}
	input.Body.Response = ports.InputResponse{PromptID: "", Value: value}
	payload, err := json.Marshal(input.Body)
	require.NoError(t, err)

	route := fmt.Sprintf("%s/api/executions/%s/respond", baseURL, stream.executionID)
	status, body := doConversationRequest(t, ctx, http.MethodPost, route, payload, confidentialValues)
	if status != http.StatusNoContent {
		failConversationHTTP(t, stream.executionID, route, status, body, stream.events, confidentialValues)
	}
}

func getExecutionStatus(
	t *testing.T,
	ctx context.Context,
	baseURL string,
	stream *conversationSSEStream,
	confidentialValues []string,
) string {
	t.Helper()

	route := fmt.Sprintf("%s/api/executions/%s", baseURL, stream.executionID)
	status, body := doConversationRequest(t, ctx, http.MethodGet, route, nil, confidentialValues)
	if status != http.StatusOK {
		failConversationHTTP(t, stream.executionID, route, status, body, stream.events, confidentialValues)
	}
	var output struct {
		Body struct {
			Status string `json:"status"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &output))
	return output.Body.Status
}

func doConversationRequest(
	t *testing.T,
	ctx context.Context,
	method string,
	route string,
	payload []byte,
	confidentialValues []string,
) (int, []byte) {
	t.Helper()
	req := newConversationRequest(t, ctx, method, route, payload)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode, readBoundedResponse(t, resp.Body, confidentialValues)
}

func newConversationRequest(t *testing.T, ctx context.Context, method, route string, payload []byte) *http.Request {
	t.Helper()
	var body io.Reader = http.NoBody
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, route, body)
	require.NoError(t, err)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func readBoundedResponse(t *testing.T, body io.Reader, confidentialValues []string) []byte {
	t.Helper()
	var maxConfidentialValueLength int64
	for _, value := range confidentialValues {
		maxConfidentialValueLength = max(maxConfidentialValueLength, int64(len(value)))
	}

	// Read enough lookahead to redact a value that starts just before the
	// diagnostic boundary, then apply the 1 KiB cap to the sanitized bytes.
	data, err := io.ReadAll(io.LimitReader(body, conversationDiagnosticBodyLimit+maxConfidentialValueLength))
	require.NoError(t, err)
	data = redactConversationValues(data, confidentialValues)
	if len(data) > conversationDiagnosticBodyLimit {
		data = data[:conversationDiagnosticBodyLimit]
	}
	return data
}

func failConversationHTTP(
	t *testing.T,
	executionID string,
	route string,
	status int,
	body []byte,
	events []sseEventData,
	confidentialValues []string,
) {
	t.Helper()
	sanitizedBody := redactConversationValues(body, confidentialValues)
	t.Fatalf("conversation HTTP failure: execution=%s route=%s status=%d body=%q events=%s",
		executionID, route, status, sanitizedBody, formatConversationEvents(events))
}

func failConversationStream(t *testing.T, stream *conversationSSEStream, reason string) {
	t.Helper()
	t.Fatalf("conversation SSE failure: execution=%s reason=%s events=%s",
		stream.executionID, reason, formatConversationEvents(stream.events))
}

func formatConversationEvents(events []sseEventData) string {
	if len(events) > 10 {
		events = events[len(events)-10:]
	}
	formatted := make([]string, 0, len(events))
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			continue
		}
		if len(data) > 256 {
			data = data[:256]
		}
		formatted = append(formatted, string(data))
	}
	return "[" + strings.Join(formatted, ",") + "]"
}

func redactConversationValues(data []byte, confidentialValues []string) []byte {
	redacted := string(data)
	for _, value := range confidentialValues {
		if value != "" {
			redacted = strings.ReplaceAll(redacted, value, "[REDACTED]")
		}
	}
	return []byte(redacted)
}

func readOpenCodeInvocations(t *testing.T, invocationDir string) [][]string {
	t.Helper()

	entries, err := os.ReadDir(invocationDir)
	require.NoError(t, err)
	invocations := make([][]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "invocation.") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(invocationDir, entry.Name())) //nolint:gosec // test-owned temporary directory.
		require.NoError(t, readErr)
		invocations = append(invocations, strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"))
	}
	return invocations
}

func countInvocation(invocations [][]string, want []string) int {
	count := 0
	for _, invocation := range invocations {
		if slices.Equal(invocation, want) {
			count++
		}
	}
	return count
}
