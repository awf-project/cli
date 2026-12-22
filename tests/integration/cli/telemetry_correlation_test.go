//go:build integration

package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

const correlationWorkflowSource = `name: telemetry-correlation
version: "1.0.0"
inputs:
  - name: behavior
    type: string
    required: true
    validation:
      enum: [fail, success]
states:
  initial: work
  work:
    type: step
    command: >-
      case {{inputs.behavior}} in
        fail) exit 17 ;;
        success) exit 0 ;;
      esac
    on_success: done
  done:
    type: terminal
`

const failedOutcomeCorrelationWorkflowSource = `name: telemetry-correlation
version: "1.0.0"
inputs:
  - name: sensitive
    type: string
    required: true
states:
  initial: work
  work:
    type: step
    command: exit 3
    on_success: done
  done:
    type: terminal
`

const successfulOutcomeCorrelationWorkflowSource = `name: telemetry-correlation
version: "1.0.0"
inputs:
  - name: sensitive
    type: string
    required: true
states:
  initial: work
  work:
    type: step
    command: printf %s structured-outcome-command-output-canary
    on_success: done
  done:
    type: terminal
`

type telemetryCorrelationFixture struct {
	projectDir    string
	storageDir    string
	configPath    string
	auditPath     string
	pluginLog     string
	workflowsDir  string
	pluginsDir    string
	xdgDataHome   string
	xdgConfigHome string
}

type correlationTuple struct {
	workflowID      string
	attemptID       string
	parentAttemptID string
}

type pluginEventRecord struct {
	eventType string
	metadata  map[string]string
}

type exportedSpan struct {
	name              string
	attributes        map[string]string
	integerAttributes map[string]int64
	booleanAttributes map[string]bool
	statusCode        codes.Code
	statusDescription string
	traceID           []byte
	spanID            []byte
	parentSpanID      []byte
}

type agentUsageResponse struct {
	content string
	model   string
	usage   map[string]any
}

type chatCompletionsFixture struct {
	server             *httptest.Server
	mu                 sync.Mutex
	responses          map[string]agentUsageResponse
	requests           map[string]int
	prompts            map[string]string
	authorizationValid bool
	concurrentRequests int
	release            chan struct{}
	releaseOnce        sync.Once
}

func TestWorkflowRunExportsAgentStepUsageTelemetry(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "measured_usage", run: testMeasuredAgentUsageTelemetry},
		{name: "estimated_usage", run: testEstimatedAgentUsageTelemetry},
		{name: "missing_usage", run: testMissingAgentUsageTelemetry},
		{name: "concurrent_steps", run: testConcurrentAgentUsageTelemetry},
	}

	for _, test := range tests {
		t.Run(test.name, test.run)
	}
}

func TestAgentSpanAttributeKeysIncludeEveryDecodedType(t *testing.T) {
	span := exportedSpan{
		attributes:        map[string]string{"string-key": "value"},
		integerAttributes: map[string]int64{"integer-key": 1},
		booleanAttributes: map[string]bool{"boolean-key": true},
	}

	assert.ElementsMatch(t,
		[]string{"string-key", "integer-key", "boolean-key"},
		agentSpanAttributeKeys(span),
	)
}

func testMeasuredAgentUsageTelemetry(t *testing.T) {
	const (
		stepName       = "measured"
		requestModel   = "requested-measured-model"
		responseModel  = "effective-measured-model"
		promptCanary   = "measured-prompt-canary"
		completion     = "measured-completion-canary"
		apiKeyCanary   = "measured-api-key-canary"
		providerCanary = "measured-provider-error-canary"
	)
	provider := newChatCompletionsFixture(t, map[string]agentUsageResponse{
		requestModel: {
			content: completion,
			model:   responseModel,
			usage: map[string]any{
				"prompt_tokens": 11, "completion_tokens": 6, "total_tokens": 17,
				"prompt_tokens_details": map[string]any{"cached_tokens": 3},
			},
		},
	}, apiKeyCanary, providerCanary, 0)
	fixture, spans := runAgentUsageWorkflow(t, "measured-agent-usage", singleAgentUsageWorkflow(
		"measured-agent-usage", stepName, promptCanary, requestModel, provider.server.URL, apiKeyCanary,
	))
	assertSuccessfulAgentUsageWorkflow(t, fixture, map[string]string{stepName: completion})
	provider.assertRequests(t, map[string]int{requestModel: 1}, map[string]string{requestModel: promptCanary})
	span := requireAgentCallSpan(t, spans, stepName, "openai_compatible", responseModel)
	assertAgentUsageAttributes(t, span, map[string]int64{
		"tokens_input": 11, "tokens_cached_input": 3, "tokens_output": 6,
		"tokens_total": 17, "tokens_used": 17,
	}, boolPointer(false))
	assertAgentSpanCanariesAbsent(t, spans, []string{promptCanary, completion, apiKeyCanary, providerCanary})
}

func testEstimatedAgentUsageTelemetry(t *testing.T) {
	const (
		stepName       = "estimated"
		promptCanary   = "estimated-prompt-canary"
		completion     = "estimated output"
		apiKeyCanary   = "estimated-api-key-canary"
		providerCanary = "estimated-provider-error-canary"
		responseModel  = "effective-claude-model"
	)
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	invocations := installClaudeUsageFixture(t, promptCanary, completion, responseModel, providerCanary)
	t.Setenv("ANTHROPIC_API_KEY", apiKeyCanary)
	fixture.writeWorkflow(t, "estimated-agent-usage", claudeAgentUsageWorkflow(
		"estimated-agent-usage", stepName, promptCanary,
	))

	_, err := fixture.execute(t, "--format=json", "run", "estimated-agent-usage")
	require.NoError(t, err, "estimated usage workflow execution failed")
	spans := receiveExportedSpans(t, collector)
	assertSuccessfulAgentUsageWorkflow(t, fixture, map[string]string{stepName: completion})
	assert.Equal(t, []string{"auth", "execute"}, readInvocationLines(t, invocations))
	span := requireAgentCallSpan(t, spans, stepName, "claude", responseModel)
	assertAgentUsageAttributes(t, span, map[string]int64{
		"tokens_output": 4, "tokens_total": 4, "tokens_used": 4,
	}, boolPointer(true))
	assertAgentUsageAttributesAbsent(t, span, "tokens_input", "tokens_cached_input")
	assertAgentSpanCanariesAbsent(t, spans, []string{promptCanary, completion, apiKeyCanary, providerCanary})
}

func testMissingAgentUsageTelemetry(t *testing.T) {
	const (
		stepName       = "missing"
		requestModel   = "requested-missing-model"
		responseModel  = "effective-missing-model"
		promptCanary   = "missing-prompt-canary"
		completion     = "missing-completion-canary"
		apiKeyCanary   = "missing-api-key-canary"
		providerCanary = "missing-provider-error-canary"
	)
	provider := newChatCompletionsFixture(t, map[string]agentUsageResponse{
		requestModel: {content: completion, model: responseModel},
	}, apiKeyCanary, providerCanary, 0)
	fixture, spans := runAgentUsageWorkflow(t, "missing-agent-usage", singleAgentUsageWorkflow(
		"missing-agent-usage", stepName, promptCanary, requestModel, provider.server.URL, apiKeyCanary,
	))
	assertSuccessfulAgentUsageWorkflow(t, fixture, map[string]string{stepName: completion})
	provider.assertRequests(t, map[string]int{requestModel: 1}, map[string]string{requestModel: promptCanary})
	span := requireAgentCallSpan(t, spans, stepName, "openai_compatible", responseModel)
	assertAgentUsageAttributesAbsent(t, span,
		"tokens_input", "tokens_cached_input", "tokens_output", "tokens_total", "tokens_used", "tokens_estimated")
	assertAgentSpanCanariesAbsent(t, spans, []string{promptCanary, completion, apiKeyCanary, providerCanary})
}

func testConcurrentAgentUsageTelemetry(t *testing.T) {
	const (
		firstRequestModel  = "requested-first-model"
		secondRequestModel = "requested-second-model"
		firstModel         = "effective-first-model"
		secondModel        = "effective-second-model"
		firstPrompt        = "first-concurrent-prompt-canary"
		secondPrompt       = "second-concurrent-prompt-canary"
		firstCompletion    = "first-concurrent-completion-canary"
		secondCompletion   = "second-concurrent-completion-canary"
		apiKeyCanary       = "concurrent-api-key-canary"
		providerCanary     = "concurrent-provider-error-canary"
	)
	provider := newChatCompletionsFixture(t, map[string]agentUsageResponse{
		firstRequestModel: {
			content: firstCompletion, model: firstModel,
			usage: map[string]any{
				"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7,
				"prompt_tokens_details": map[string]any{"cached_tokens": 1},
			},
		},
		secondRequestModel: {
			content: secondCompletion, model: secondModel,
			usage: map[string]any{
				"prompt_tokens": 13, "completion_tokens": 8, "total_tokens": 21,
				"prompt_tokens_details": map[string]any{"cached_tokens": 4},
			},
		},
	}, apiKeyCanary, providerCanary, 2)
	fixture, spans := runAgentUsageWorkflow(t, "concurrent-agent-usage", concurrentAgentUsageWorkflow(
		provider.server.URL, apiKeyCanary, firstPrompt, secondPrompt, firstRequestModel, secondRequestModel,
	))
	assertSuccessfulAgentUsageWorkflow(t, fixture, map[string]string{
		"first": firstCompletion, "second": secondCompletion,
	})
	provider.assertRequests(t,
		map[string]int{firstRequestModel: 1, secondRequestModel: 1},
		map[string]string{firstRequestModel: firstPrompt, secondRequestModel: secondPrompt},
	)
	firstSpan := requireAgentCallSpan(t, spans, "first", "openai_compatible", firstModel)
	assertAgentUsageAttributes(t, firstSpan, map[string]int64{
		"tokens_input": 5, "tokens_cached_input": 1, "tokens_output": 2,
		"tokens_total": 7, "tokens_used": 7,
	}, boolPointer(false))
	secondSpan := requireAgentCallSpan(t, spans, "second", "openai_compatible", secondModel)
	assertAgentUsageAttributes(t, secondSpan, map[string]int64{
		"tokens_input": 13, "tokens_cached_input": 4, "tokens_output": 8,
		"tokens_total": 21, "tokens_used": 21,
	}, boolPointer(false))
	assertAgentSpanCanariesAbsent(t, spans, []string{
		firstPrompt, secondPrompt, firstCompletion, secondCompletion, apiKeyCanary, providerCanary,
	})
}

func newChatCompletionsFixture(
	t *testing.T,
	responses map[string]agentUsageResponse,
	apiKeyCanary string,
	providerCanary string,
	concurrentRequests int,
) *chatCompletionsFixture {
	t.Helper()
	fixture := &chatCompletionsFixture{
		responses: responses, requests: make(map[string]int), prompts: make(map[string]string),
		authorizationValid: true, concurrentRequests: concurrentRequests, release: make(chan struct{}),
	}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		decodeErr := json.NewDecoder(request.Body).Decode(&payload)
		prompt := ""
		if len(payload.Messages) > 0 {
			prompt = payload.Messages[len(payload.Messages)-1].Content
		}

		fixture.mu.Lock()
		if request.Method != http.MethodPost || request.URL.Path != "/chat/completions" ||
			request.Header.Get("Authorization") != "Bearer "+apiKeyCanary || decodeErr != nil {
			fixture.authorizationValid = false
		}
		fixture.requests[payload.Model]++
		fixture.prompts[payload.Model] = prompt
		response, found := fixture.responses[payload.Model]
		if fixture.concurrentRequests > 0 && totalAgentUsageRequests(fixture.requests) >= fixture.concurrentRequests {
			fixture.releaseOnce.Do(func() { close(fixture.release) })
		}
		fixture.mu.Unlock()

		if fixture.concurrentRequests > 0 {
			select {
			case <-fixture.release:
			case <-time.After(2 * time.Second):
				http.Error(writer, "concurrent request did not arrive", http.StatusGatewayTimeout)
				return
			}
		}
		if !found {
			http.Error(writer, "unknown test model", http.StatusBadRequest)
			return
		}
		body := map[string]any{
			"id": "chatcmpl-agent-usage", "object": "chat.completion", "model": response.model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": response.content},
				"finish_reason": "stop",
			}},
			"provider_error": providerCanary,
		}
		if response.usage != nil {
			body["usage"] = response.usage
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(body)
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func totalAgentUsageRequests(requests map[string]int) int {
	total := 0
	for _, count := range requests {
		total += count
	}
	return total
}

func (fixture *chatCompletionsFixture) assertRequests(
	t *testing.T,
	wantRequests map[string]int,
	wantPrompts map[string]string,
) {
	t.Helper()
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	assert.True(t, fixture.authorizationValid, "provider request contract was not satisfied")
	assert.Equal(t, wantRequests, fixture.requests)
	for model, wantPrompt := range wantPrompts {
		assert.True(t, fixture.prompts[model] == wantPrompt, "provider prompt mismatch for model %q", model)
	}
}

func runAgentUsageWorkflow(
	t *testing.T,
	name string,
	source string,
) (telemetryCorrelationFixture, []exportedSpan) {
	t.Helper()
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	fixture.writeWorkflow(t, name, source)
	_, err := fixture.execute(t, "--format=json", "run", name)
	require.NoError(t, err, "agent usage workflow %q execution failed", name)
	return fixture, receiveExportedSpans(t, collector)
}

func singleAgentUsageWorkflow(name, stepName, prompt, model, baseURL, apiKey string) string {
	return fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
  %s:
    type: agent
    provider: openai_compatible
    prompt: %q
    options:
      model: %q
      base_url: %q
      api_key: %q
    on_success: done
  done:
    type: terminal
    status: success
`, name, stepName, stepName, prompt, model, baseURL, apiKey)
}

func claudeAgentUsageWorkflow(name, stepName, prompt string) string {
	return fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
  %s:
    type: agent
    provider: claude
    prompt: %q
    on_success: done
  done:
    type: terminal
    status: success
`, name, stepName, stepName, prompt)
}

func concurrentAgentUsageWorkflow(
	baseURL, apiKey, firstPrompt, secondPrompt, firstModel, secondModel string,
) string {
	return fmt.Sprintf(`name: concurrent-agent-usage
version: "1.0.0"
states:
  initial: fanout
  fanout:
    type: parallel
    strategy: all_succeed
    max_concurrent: 2
    parallel:
      - first
      - second
    on_success: done
  first:
    type: agent
    provider: openai_compatible
    prompt: %q
    options:
      model: %q
      base_url: %q
      api_key: %q
    on_success: done
  second:
    type: agent
    provider: openai_compatible
    prompt: %q
    options:
      model: %q
      base_url: %q
      api_key: %q
    on_success: done
  done:
    type: terminal
    status: success
`, firstPrompt, firstModel, baseURL, apiKey, secondPrompt, secondModel, baseURL, apiKey)
}

func installClaudeUsageFixture(
	t *testing.T,
	prompt, completion, model, providerCanary string,
) string {
	t.Helper()
	fixtureDir := t.TempDir()
	invocations := filepath.Join(fixtureDir, "invocations")
	systemJSON, err := json.Marshal(map[string]any{
		"type": "system", "subtype": "init", "session_id": "agent-usage-session", "model": model,
	})
	require.NoError(t, err)
	resultJSON, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "result": completion,
		"session_id": "agent-usage-session", "model": model, "provider_error": providerCanary,
	})
	require.NoError(t, err)
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$#" -eq 3 ] && [ "$1" = auth ] && [ "$2" = status ] && [ "$3" = --json ]; then
  printf '%%s\n' auth >> %s
  printf '%%s\n' '{"loggedIn":true}'
  exit 0
fi
if [ "$#" -eq 5 ] && [ "$1" = -p ] && [ "$2" = %s ] && [ "$3" = --output-format ] && [ "$4" = stream-json ] && [ "$5" = --verbose ]; then
  printf '%%s\n' execute >> %s
  printf '%%s\n' %s
  printf '%%s\n' %s
  exit 0
fi
printf '%%s\n' 'unexpected claude fixture arguments' >&2
exit 64
`, interpolation.ShellEscape(invocations), interpolation.ShellEscape(prompt),
		interpolation.ShellEscape(invocations), interpolation.ShellEscape(string(systemJSON)),
		interpolation.ShellEscape(string(resultJSON)))
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "claude"), []byte(script), 0o700))
	t.Setenv("PATH", fixtureDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(fixtureDir, "claude-config"))
	return invocations
}

func readInvocationLines(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Fields(string(content))
}

func assertSuccessfulAgentUsageWorkflow(
	t *testing.T,
	fixture telemetryCorrelationFixture,
	outputs map[string]string,
) {
	t.Helper()
	execution := fixture.loadOnlyCheckpoint(t)
	assert.Equal(t, workflow.StatusCompleted, execution.Status)
	assert.Zero(t, execution.ExitCode)
	for stepName, wantOutput := range outputs {
		state, found := execution.States[stepName]
		require.True(t, found, "step state %q was not persisted", stepName)
		assert.Equal(t, workflow.StatusCompleted, state.Status, stepName)
		assert.True(t, state.Output == wantOutput, "step %q output did not match provider completion", stepName)
	}
}

func requireAgentCallSpan(
	t *testing.T,
	spans []exportedSpan,
	stepName, provider, model string,
) exportedSpan {
	t.Helper()
	matches := make([]exportedSpan, 0, 1)
	for _, span := range spans {
		if span.name == "agent.call" && span.attributes["step.name"] == stepName {
			matches = append(matches, span)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("agent.call span count for step %q = %d, want 1", stepName, len(matches))
	}
	assert.Equal(t, provider, matches[0].attributes["provider"], stepName)
	assert.Equal(t, model, matches[0].attributes["model"], stepName)
	return matches[0]
}

func assertAgentUsageAttributes(
	t *testing.T,
	span exportedSpan,
	wantIntegers map[string]int64,
	wantEstimated *bool,
) {
	t.Helper()
	for name, want := range wantIntegers {
		got, found := span.integerAttributes[name]
		require.True(t, found, "span %q attribute %q is absent", span.attributes["step.name"], name)
		assert.Equal(t, want, got, "span %q attribute %q", span.attributes["step.name"], name)
	}
	if wantEstimated != nil {
		got, found := span.booleanAttributes["tokens_estimated"]
		require.True(t, found, "span %q attribute tokens_estimated is absent", span.attributes["step.name"])
		assert.Equal(t, *wantEstimated, got, span.attributes["step.name"])
	}
}

func assertAgentUsageAttributesAbsent(t *testing.T, span exportedSpan, names ...string) {
	t.Helper()
	for _, name := range names {
		_, hasString := span.attributes[name]
		_, hasInteger := span.integerAttributes[name]
		_, hasBoolean := span.booleanAttributes[name]
		assert.False(t, hasString || hasInteger || hasBoolean,
			"span %q unexpectedly has attribute %q", span.attributes["step.name"], name)
	}
}

func assertAgentSpanCanariesAbsent(t *testing.T, spans []exportedSpan, canaries []string) {
	t.Helper()
	for canaryIndex, canary := range canaries {
		for _, span := range spans {
			for key, value := range span.attributes {
				if strings.Contains(value, canary) {
					t.Errorf("scenario canary %d leaked in span %q attribute %q", canaryIndex, span.name, key)
				}
			}
			for _, key := range agentSpanAttributeKeys(span) {
				if strings.Contains(key, canary) {
					t.Errorf("scenario canary %d leaked in span %q attribute key", canaryIndex, span.name)
				}
			}
			if strings.Contains(span.statusDescription, canary) {
				t.Errorf("scenario canary %d leaked in span %q status description", canaryIndex, span.name)
			}
		}
	}
}

func agentSpanAttributeKeys(span exportedSpan) []string {
	keys := make([]string, 0, len(span.attributes)+len(span.integerAttributes)+len(span.booleanAttributes))
	for key := range span.attributes {
		keys = append(keys, key)
	}
	for key := range span.integerAttributes {
		keys = append(keys, key)
	}
	for key := range span.booleanAttributes {
		keys = append(keys, key)
	}
	return keys
}

func boolPointer(value bool) *bool {
	return &value
}

func (span exportedSpan) integerAttribute(name string) (int64, bool) {
	value, ok := span.integerAttributes[name]
	return value, ok
}

type runResumeEvidence struct {
	rootState    *workflow.ExecutionContext
	resumeState  *workflow.ExecutionContext
	audits       []workflow.AuditEvent
	plugins      []pluginEventRecord
	history      []*workflow.ExecutionRecord
	rootSpans    []exportedSpan
	resumeSpans  []exportedSpan
	rootOutput   string
	resumeOutput string
}

func TestRunAndResumeCorrelateAttemptsAcrossTelemetryChannels(t *testing.T) {
	const projectReference = " ../projects/duplicate ../projects/duplicate "
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfigWithProjectReference(t, endpoint, projectReference)
	evidence := fixture.runFailedThenResumeWithConfigMutation(t, collector, func() {
		fixture.writeTelemetryConfigWithProjectReference(t, endpoint, "replacement-current-project")
	})

	root := correlationTuple{workflowID: evidence.rootState.WorkflowID, attemptID: evidence.rootState.HistoryRecordID}
	resumed := correlationTuple{
		workflowID:      evidence.resumeState.WorkflowID,
		attemptID:       evidence.resumeState.HistoryRecordID,
		parentAttemptID: evidence.resumeState.PreviousHistoryRecordID,
	}
	require.NotEqual(t, root.attemptID, resumed.attemptID)
	assert.Equal(t, root.workflowID, resumed.workflowID)
	assert.Equal(t, root.attemptID, resumed.parentAttemptID)
	assert.Equal(t, projectReference, evidence.rootState.ProjectReference)
	assert.Equal(t, projectReference, evidence.resumeState.ProjectReference)

	assertAuditCorrelation(t, evidence.audits, root, resumed)
	assertTerminalAuditOutcome(t, evidence.audits, root, workflow.WorkflowOutcomeFailure, 3)
	assertTerminalAuditOutcome(t, evidence.audits, resumed, workflow.WorkflowOutcomeSuccess, 0)
	assertPluginCorrelation(t, evidence.plugins, root, resumed)
	assertTerminalPluginOutcome(t, evidence.plugins, root, workflow.EventWorkflowFailed, workflow.WorkflowOutcomeFailure)
	assertTerminalPluginOutcome(t, evidence.plugins, resumed, workflow.EventWorkflowCompleted, workflow.WorkflowOutcomeSuccess)
	failedRoot := assertSpanCorrelation(t, evidence.rootSpans, root, "step.work")
	assertRootSpanOutcome(t, failedRoot, workflow.WorkflowOutcomeFailure, codes.Error)
	succeededRoot := assertSpanCorrelation(t, evidence.resumeSpans, resumed, "step.work")
	assertRootSpanOutcome(t, succeededRoot, workflow.WorkflowOutcomeSuccess, codes.Unset)
	assertHistoryCorrelation(t, evidence.history, root, resumed)
	assertProjectReferenceAcrossOutputs(t, projectReference, evidence.audits, evidence.plugins,
		append(evidence.rootSpans, evidence.resumeSpans...))

	diagnostics, err := readSignalDiagnosticArtifacts(fixture.auditPath, fixture.pluginLog)
	require.NoError(t, err)
	for _, canary := range []string{
		"structured-outcome-input-canary",
		"structured-outcome-command-output-canary",
		"structured-outcome-env-canary",
	} {
		assertConfidentialityCanaryAbsent(t, evidence.rootOutput+evidence.resumeOutput, canary, "captured process output")
		assertConfidentialityCanaryAbsent(t, diagnostics, canary, "observer diagnostics")
		assertStructuredOutcomeFieldsExclude(t, evidence, canary)
	}
}

func TestRunCancellationReportsConsistentOutcomeAcrossTelemetryChannels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support os.Interrupt delivery to child processes")
	}

	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)

	const (
		inputCanary    = "cancellation-input-canary"
		envCanary      = "cancellation-environment-canary"
		responseCanary = "cancellation-http-response-canary"
		errorCanary    = "cancellation-http-error-canary"
	)
	operation := fixture.prepareBlockingOperation(t, responseCanary, errorCanary)
	started, output := fixture.interruptBlockedRun(t, operation, inputCanary, envCanary)

	tuple := correlationTuple{workflowID: started.WorkflowID, attemptID: started.ExecutionID}
	audits := fixture.readAudits(t)
	assertSingleAttemptAuditCorrelation(t, audits, tuple, "signal")
	assertTerminalAuditOutcome(t, audits, tuple, workflow.WorkflowOutcomeCancellation, 3)
	plugins := fixture.readPluginEvents(t, 4)
	assertPluginCorrelation(t, plugins, tuple)
	assertTerminalPluginOutcome(t, plugins, tuple, workflow.EventWorkflowFailed, workflow.WorkflowOutcomeCancellation)
	spans := receiveExportedSpans(t, collector)
	root := assertRootSpanCorrelation(t, spans, tuple)
	assertRootSpanOutcome(t, root, workflow.WorkflowOutcomeCancellation, codes.Unset)

	diagnostics, err := readSignalDiagnosticArtifacts(fixture.auditPath, fixture.pluginLog, fixture.storageDir)
	require.NoError(t, err)
	for _, canary := range []string{inputCanary, envCanary, responseCanary, errorCanary} {
		assertConfidentialityCanaryAbsent(t, output, canary, "captured process output")
		assertConfidentialityCanaryAbsent(t, diagnostics, canary, "observer diagnostics")
		assertConfidentialityCanaryAbsent(t, root.statusDescription, canary, "root span status description")
	}
}

type blockingOperation struct {
	started <-chan struct{}
	stopped <-chan struct{}
	body    <-chan string
	header  <-chan string
}

func (fixture telemetryCorrelationFixture) prepareBlockingOperation(t *testing.T, responseCanary, errorCanary string) blockingOperation {
	t.Helper()
	requestStarted := make(chan struct{}, 1)
	requestBody := make(chan string, 1)
	requestHeader := make(chan string, 1)
	requestStopped := make(chan struct{})
	releaseRequest := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		requestBody <- string(body)
		requestHeader <- request.Header.Get("X-Outcome-Canary")
		requestStarted <- struct{}{}
		defer close(requestStopped)
		_, _ = response.Write([]byte(responseCanary))
		if flusher, ok := response.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-request.Context().Done():
		case <-releaseRequest:
		}
	}))
	t.Cleanup(func() {
		close(releaseRequest)
		server.CloseClientConnections()
		server.Close()
	})

	fixture.writeWorkflow(t, "signal", fmt.Sprintf(`name: signal
version: "1.0.0"
inputs:
  - name: payload
    type: string
    required: true
states:
  initial: wait
  wait:
    type: operation
    operation: http.request
    inputs:
      method: POST
      url: %q
      headers:
        X-Outcome-Canary: "{{env.STRUCTURED_OUTCOME_SECRET}}"
      body: "{{inputs.payload}}"
    on_success: done
  done:
    type: terminal
`, server.URL+"/?diagnostic="+errorCanary))

	return blockingOperation{started: requestStarted, stopped: requestStopped, body: requestBody, header: requestHeader}
}

func (fixture telemetryCorrelationFixture) interruptBlockedRun(
	t *testing.T, operation blockingOperation, inputCanary, envCanary string,
) (workflow.AuditEvent, string) {
	t.Helper()
	binary := buildTelemetryCorrelationAWF(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := fixture.binaryCommand(ctx, binary, "run", "signal", "--input=payload="+inputCanary)
	cmd.Env = append(cmd.Env, "STRUCTURED_OUTCOME_SECRET="+envCanary)
	var output synchronizedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	var started workflow.AuditEvent
	require.Eventually(t, func() bool {
		events, err := readSignalAuditEvents(fixture.auditPath)
		if err != nil {
			return false
		}
		for i := range events {
			if events[i].Event == workflow.EventWorkflowStarted && events[i].ExecutionID != "" {
				started = events[i]
				return true
			}
		}
		return false
	}, 10*time.Second, 25*time.Millisecond, "workflow start was not durably persisted")

	select {
	case <-operation.started:
	case <-time.After(10 * time.Second):
		t.Fatalf("HTTP operation did not start before the signal deadline; output: %s", output.String())
	}
	assert.Equal(t, inputCanary, <-operation.body)
	assert.Equal(t, envCanary, <-operation.header)
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	waitErr := cmd.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, waitErr, &exitErr, "output: %s", output.String())
	assert.Equal(t, 3, exitErr.ExitCode(), "output: %s", output.String())
	select {
	case <-operation.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("active HTTP operation did not stop after SIGINT")
	}

	return started, output.String()
}

func TestSharedAuditJournalDistinguishesConfiguredProjectsAcrossOutputs(t *testing.T) {
	root := t.TempDir()
	sharedAudit := filepath.Join(root, "shared-audit.jsonl")
	collector, endpoint := newTelemetryCollector(t)
	references := []string{" tenant/α ../one ", " tenant/β ../two "}
	fixtures := []telemetryCorrelationFixture{
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "first"), sharedAudit),
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "second"), sharedAudit),
	}

	type projectEvidence struct {
		reference string
		tuple     correlationTuple
		plugins   []pluginEventRecord
		spans     []exportedSpan
	}
	evidence := make([]projectEvidence, 0, len(fixtures))
	for i := range fixtures {
		fixture := fixtures[i]
		fixture.writeTelemetryConfigWithProjectReference(t, endpoint, references[i])
		fixture.writeWorkflow(t, "shared-attribution", successfulCorrelationWorkflowSource())
		output, err := fixture.execute(t, "--format=json", "run", "shared-attribution")
		require.NoError(t, err, output)
		checkpoint := fixture.loadOnlyCheckpoint(t)
		assertRunJSON(t, output, checkpoint.WorkflowID, "completed")
		tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
		plugins := fixture.readPluginEvents(t, 3)
		spans := receiveExportedSpans(t, collector)
		assertPluginCorrelation(t, plugins, tuple)
		assertSpanCorrelation(t, spans, tuple, "step.work")
		assertProjectReferenceAcrossOutputs(t, references[i], nil, plugins, spans)
		evidence = append(evidence, projectEvidence{reference: references[i], tuple: tuple, plugins: plugins, spans: spans})
	}

	audits := fixtures[0].readAudits(t)
	require.Len(t, audits, 4)
	wantByAttempt := map[string]string{
		evidence[0].tuple.attemptID: evidence[0].reference,
		evidence[1].tuple.attemptID: evidence[1].reference,
	}
	seen := make(map[string]int, len(wantByAttempt))
	for i := range audits {
		want, ok := wantByAttempt[audits[i].AttemptID]
		require.True(t, ok, "unexpected audit attempt %q", audits[i].AttemptID)
		assert.Equal(t, want, audits[i].ProjectReference)
		seen[audits[i].AttemptID]++
	}
	for attemptID := range wantByAttempt {
		assert.Equal(t, 2, seen[attemptID])
	}
}

func TestConcurrentPublicExecutionsKeepOriginatingProjectReferences(t *testing.T) {
	const executionCount = 2
	root := t.TempDir()
	sharedAudit := filepath.Join(root, "shared-audit.jsonl")
	collector, endpoint := newTelemetryCollector(t)
	references := [executionCount]string{
		" concurrent/project-one/β ",
		" ../concurrent/project-two?role=admin ",
	}
	markers := [executionCount]string{
		filepath.Join(root, "first-ready"),
		filepath.Join(root, "second-ready"),
	}
	fixtures := [executionCount]telemetryCorrelationFixture{
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "first"), sharedAudit),
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "second"), sharedAudit),
	}

	for i := range fixtures {
		fixtures[i].writeTelemetryConfigWithProjectReference(t, endpoint, references[i])
		fixtures[i].writeWorkflow(t, "concurrent-attribution", fmt.Sprintf(`name: telemetry-correlation
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: touch %s; while [ ! -f %s ]; do sleep 0.01; done
    on_success: done
  done:
    type: terminal
`, interpolation.ShellEscape(markers[i]), interpolation.ShellEscape(markers[1-i])))
	}

	binary := buildTelemetryCorrelationAWF(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	commands := [executionCount]*exec.Cmd{}
	for i := range fixtures {
		commands[i] = fixtures[i].binaryCommand(ctx, binary, "--format=json", "run", "concurrent-attribution")
	}

	outputs := [executionCount][]byte{}
	errs := [executionCount]error{}
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(executionCount)
	for i := range commands {
		go func(index int) {
			defer workers.Done()
			<-start
			outputs[index], errs[index] = commands[index].CombinedOutput()
		}(i)
	}
	close(start)
	spans := append(receiveExportedSpans(t, collector), receiveExportedSpans(t, collector)...)
	workers.Wait()

	wantByAttempt := make(map[string]string, executionCount)
	for i := range fixtures {
		require.NoError(t, errs[i], string(outputs[i]))
		checkpoint := fixtures[i].loadOnlyCheckpoint(t)
		assertRunJSON(t, string(outputs[i]), checkpoint.WorkflowID, "completed")
		assert.Equal(t, references[i], checkpoint.ProjectReference)
		wantByAttempt[checkpoint.HistoryRecordID] = references[i]

		plugins := fixtures[i].readPluginEvents(t, 3)
		for _, event := range plugins {
			assert.Equal(t, checkpoint.HistoryRecordID, event.metadata["attempt_id"], event.eventType)
			assert.Equal(t, references[i], event.metadata["project_reference"], event.eventType)
		}
	}

	seenAudits := make(map[string]int, executionCount)
	for _, event := range fixtures[0].readAudits(t) {
		want, ok := wantByAttempt[event.AttemptID]
		require.True(t, ok, "unexpected audit attempt %q", event.AttemptID)
		assert.Equal(t, want, event.ProjectReference)
		seenAudits[event.AttemptID]++
	}
	seenSpans := make(map[string]int, executionCount)
	for _, span := range spans {
		attemptID := span.attributes["attempt_id"]
		want, ok := wantByAttempt[attemptID]
		require.True(t, ok, "unexpected span attempt %q", attemptID)
		assert.Equal(t, want, span.attributes["project_reference"], span.name)
		seenSpans[attemptID]++
	}
	for attemptID := range wantByAttempt {
		assert.Equal(t, 2, seenAudits[attemptID])
		assert.Positive(t, seenSpans[attemptID])
	}
}

func TestProjectReferenceDoesNotAffectPublicExecutionAuthorization(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	fixture.writeWorkflow(t, "metadata-only-reference", successfulCorrelationWorkflowSource())
	tests := []struct {
		name             string
		projectReference *string
	}{
		{name: "absent"},
		{name: "duplicate first", projectReference: stringPointer("duplicate-project")},
		{name: "duplicate second", projectReference: stringPointer("duplicate-project")},
		{name: "path like", projectReference: stringPointer("../../root/.config/awf")},
		{name: "privilege like", projectReference: stringPointer("role=admin;allow=*")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture.writeTelemetryConfigWithOptionalProjectReference(t, "", tt.projectReference)
			output, err := fixture.execute(t, "--format=json", "run", "metadata-only-reference")
			require.NoError(t, err, output)

			var result struct {
				WorkflowID string `json:"workflow_id"`
				Status     string `json:"status"`
			}
			require.NoError(t, json.Unmarshal([]byte(output), &result), output)
			assert.Equal(t, "completed", result.Status)
			execution := fixture.loadCheckpoint(t, result.WorkflowID)
			want := ""
			if tt.projectReference != nil {
				want = *tt.projectReference
			}
			assert.Equal(t, want, execution.ProjectReference)
			assert.NotContains(t, execution.Env, "project_reference")
		})
	}
}

func TestUnconfiguredProjectOmitsProjectReferenceAcrossOutputs(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	fixture.writeWorkflow(t, "unconfigured-attribution", successfulCorrelationWorkflowSource())

	output, err := fixture.execute(t, "--format=json", "run", "unconfigured-attribution")
	require.NoError(t, err, output)
	checkpoint := fixture.loadOnlyCheckpoint(t)
	assertRunJSON(t, output, checkpoint.WorkflowID, "completed")
	tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
	audits := fixture.readAudits(t)
	auditMaps := fixture.readAuditMaps(t)
	plugins := fixture.readPluginEvents(t, 3)
	spans := receiveExportedSpans(t, collector)
	assertAuditCorrelation(t, audits, tuple)
	assertPluginCorrelation(t, plugins, tuple)
	assertSpanCorrelation(t, spans, tuple, "step.work")

	for i := range audits {
		assert.Empty(t, audits[i].ProjectReference)
		assert.NotContains(t, auditMaps[i], "project_reference")
	}
	for _, event := range plugins {
		assert.NotContains(t, event.metadata, "project_reference", event.eventType)
		for _, value := range event.metadata {
			assert.NotEqual(t, fixture.projectDir, value)
		}
	}
	for _, span := range spans {
		assert.NotContains(t, span.attributes, "project_reference", span.name)
		for _, value := range span.attributes {
			assert.NotEqual(t, fixture.projectDir, value)
		}
	}
	assert.Empty(t, checkpoint.ProjectReference)
	assert.NotContains(t, output, fixture.projectDir)
}

func TestResumedWorkflowKeepsChildTraceAndIndependentAttempt(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	fixture.writeTelemetryConfig(t, "")
	fixture.writeWorkflow(t, "telemetry-correlation", successfulCorrelationWorkflowSource())
	fixture.writeWorkflow(t, "parent", `name: parent
inputs:
  - name: behavior
    type: string
    required: true
states:
  initial: gate
  gate:
    type: step
    command: test {{inputs.behavior}} = success
    on_success: invoke
  invoke:
    type: call_workflow
    workflow: telemetry-correlation
    on_success: done
  done:
    type: terminal
`)
	_, runErr := fixture.execute(t, "run", "parent", "--input=behavior=fail")
	require.Error(t, runErr)
	initial := fixture.loadOnlyCheckpoint(t)
	require.Equal(t, workflow.StatusFailed, initial.Status)

	// Only the resumed attempt and its fresh child share this trace.
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	output, err := fixture.execute(t, "resume", initial.WorkflowID, "--input=behavior=success")
	require.NoError(t, err, output)
	parent := fixture.loadCheckpoint(t, initial.WorkflowID)
	child := rootCommandTestEnvironment{storageDir: fixture.storageDir}.loadExecutionByWorkflowName(t, "telemetry-correlation")
	require.Equal(t, workflow.StatusCompleted, child.Status)
	require.Equal(t, 1, child.HistoryAttempt)
	require.Empty(t, child.PreviousHistoryRecordID)
	require.NotEqual(t, parent.HistoryRecordID, child.HistoryRecordID)

	byWorkflow := make(map[string][]exportedSpan)
	for _, span := range receiveExportedSpans(t, collector) {
		id := span.attributes["workflow_id"]
		require.NotEmpty(t, id, span.name)
		byWorkflow[id] = append(byWorkflow[id], span)
	}
	require.Len(t, byWorkflow, 2)
	parentSpan := assertSpanCorrelation(t, byWorkflow[parent.WorkflowID], correlationTuple{
		workflowID: parent.WorkflowID, attemptID: parent.HistoryRecordID, parentAttemptID: initial.HistoryRecordID,
	}, "step.gate")
	childSpan := assertSpanCorrelation(t, byWorkflow[child.WorkflowID], correlationTuple{
		workflowID: child.WorkflowID, attemptID: child.HistoryRecordID,
	}, "step.work")
	require.NotEmpty(t, parentSpan.traceID)
	require.NotEmpty(t, parentSpan.spanID)
	assert.Equal(t, parentSpan.traceID, childSpan.traceID)
	assert.Equal(t, parentSpan.spanID, childSpan.parentSpanID)
}

func assertRunJSON(t *testing.T, output, workflowID, status string) string {
	t.Helper()
	var result struct {
		WorkflowID string `json:"workflow_id"`
		Status     string `json:"status"`
		Error      string `json:"error"`
		DurationMs *int64 `json:"duration_ms"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result), output)
	assert.Equal(t, workflowID, result.WorkflowID)
	assert.Equal(t, status, result.Status)
	require.NotNil(t, result.DurationMs)
	assert.GreaterOrEqual(t, *result.DurationMs, int64(0))
	if status == "failed" {
		assert.NotEmpty(t, result.Error)
	} else {
		assert.Empty(t, result.Error)
	}
	return result.Error
}

func TestRepeatedResumesFormAuditAttemptAncestry(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	fixture.writeTelemetryConfig(t, "")
	fixture.writeWorkflow(t, "telemetry-correlation", correlationWorkflowSource)

	output, runErr := fixture.execute(t, "--format=json", "run", "telemetry-correlation", "--input=behavior=fail")
	require.Error(t, runErr)
	rootAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, rootAuditMaps, 2)
	root := tupleFromStartedAudit(t, fixture.readAudits(t))
	assertRunJSON(t, output, root.workflowID, "failed")
	_, rootHasParent := rootAuditMaps[0]["parent_attempt_id"]
	assert.False(t, rootHasParent)

	firstOutput, firstResumeErr := fixture.execute(t, "--format=json", "resume", root.workflowID, "--input=behavior=fail")
	require.Error(t, firstResumeErr)
	assertRunJSON(t, firstOutput, root.workflowID, "failed")
	firstResumeAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, firstResumeAuditMaps, 4)
	firstResume := tupleFromStartedAudit(t, fixture.readAudits(t)[2:])

	secondOutput, secondResumeErr := fixture.execute(t, "--format=json", "resume", root.workflowID, "--input=behavior=success")
	require.NoError(t, secondResumeErr, secondOutput)
	assertRunJSON(t, secondOutput, root.workflowID, "completed")
	secondResumeAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, secondResumeAuditMaps, 6)
	secondResume := tupleFromStartedAudit(t, fixture.readAudits(t)[4:])

	assert.Equal(t, root.workflowID, firstResume.workflowID)
	assert.Equal(t, root.workflowID, secondResume.workflowID)
	assert.Equal(t, root.attemptID, firstResume.parentAttemptID)
	assert.Equal(t, firstResume.attemptID, secondResume.parentAttemptID)
	require.Len(t, map[string]struct{}{
		root.attemptID: {}, firstResume.attemptID: {}, secondResume.attemptID: {},
	}, 3)

	checkpoint := fixture.loadCheckpoint(t, root.workflowID)
	assert.Equal(t, secondResume.workflowID, checkpoint.WorkflowID)
	assert.Equal(t, secondResume.attemptID, checkpoint.HistoryRecordID)
	assert.Equal(t, secondResume.parentAttemptID, checkpoint.PreviousHistoryRecordID)
	assert.Equal(t, 3, checkpoint.HistoryAttempt)

	history := fixture.readHistory(t, root.workflowID)
	require.Len(t, history, 3)
	assertRecordTuple(t, history[0], root, 1)
	assertRecordTuple(t, history[1], firstResume, 2)
	assertRecordTuple(t, history[2], secondResume, 3)
}

func TestReplayedTelemetryRecordsDoNotCreateAdditionalAttempts(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	evidence := fixture.runFailedThenResume(t, collector)
	originals := evidence.history
	require.Len(t, originals, 2)

	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(fixture.storageDir, "history.db"))
	require.NoError(t, err)
	historyService := application.NewHistoryService(historyStore, ports.NopLogger{})
	t.Cleanup(func() { require.NoError(t, historyStore.Close()) })

	for replay := 0; replay < 2; replay++ {
		for index := len(originals) - 1; index >= 0; index-- {
			require.NoError(t, historyService.Record(context.Background(), originals[index]))
		}
	}

	changed := *originals[0]
	changed.Status = "completed"
	changedErr := historyService.Record(context.Background(), &changed)
	require.ErrorIs(t, changedErr, ports.ErrHistoryRecordConflict)

	duplicateOrdinal := *originals[0]
	duplicateOrdinal.ID = uuid.NewString()
	ordinalErr := historyService.Record(context.Background(), &duplicateOrdinal)
	require.ErrorIs(t, ordinalErr, ports.ErrHistoryRecordConflict)

	finalRecords, err := historyService.List(context.Background(), &workflow.HistoryFilter{
		WorkflowID: evidence.rootState.WorkflowID,
		Limit:      10,
	})
	require.NoError(t, err)
	require.Len(t, finalRecords, 2)
	assert.ElementsMatch(t,
		[]string{originals[0].ID, originals[1].ID},
		[]string{finalRecords[0].ID, finalRecords[1].ID},
	)

	reconciled := reconcileTelemetryAttempts(t, evidence)
	require.Len(t, reconciled, 2)
	assert.Contains(t, reconciled, originals[0].ID)
	assert.Contains(t, reconciled, originals[1].ID)
}

func TestRunCorrelatesRetriesAcrossConcurrentWorkflows(t *testing.T) {
	const executionCount = 2
	collector, endpoint := newTelemetryCollector(t)
	root := t.TempDir()
	fixtures := [executionCount]telemetryCorrelationFixture{
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "first"), filepath.Join(root, "first-audit.jsonl")),
		newTelemetryCorrelationFixtureAt(t, filepath.Join(root, "second"), filepath.Join(root, "second-audit.jsonl")),
	}
	counters := [executionCount]string{}
	markers := [executionCount]string{}
	for i := range fixtures {
		counters[i] = filepath.Join(root, fmt.Sprintf("attempt-counter-%d", i))
		markers[i] = filepath.Join(root, fmt.Sprintf("success-marker-%d", i))
		fixtures[i].writeTelemetryConfig(t, endpoint)
		fixtures[i].writeWorkflow(t, "retry-correlation", successfulAfterRetriesWorkflowSource(counters[i], markers[i]))
	}

	binary := buildTelemetryCorrelationAWF(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	commands := [executionCount]*exec.Cmd{}
	for i := range fixtures {
		commands[i] = fixtures[i].binaryCommand(ctx, binary, "--format=json", "run", "retry-correlation")
	}

	outputs := [executionCount][]byte{}
	errs := [executionCount]error{}
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(executionCount)
	for i := range commands {
		go func(index int) {
			defer workers.Done()
			<-start
			outputs[index], errs[index] = commands[index].CombinedOutput()
		}(i)
	}
	close(start)
	spans := append(receiveExportedSpans(t, collector), receiveExportedSpans(t, collector)...)
	workers.Wait()

	require.Len(t, shellExecutionSpans(spans), 6)
	seenOccurrences := make(map[string]struct{}, executionCount)
	for i := range fixtures {
		require.NoError(t, errs[i], string(outputs[i]))
		assert.Equal(t, "3", readTrimmedFile(t, counters[i]))
		assert.FileExists(t, markers[i])
		checkpoint := fixtures[i].loadOnlyCheckpoint(t)
		require.Equal(t, workflow.StatusCompleted, checkpoint.Status)
		assert.Zero(t, checkpoint.ExitCode)
		assertRunJSON(t, string(outputs[i]), checkpoint.WorkflowID, "completed")
		history := fixtures[i].readHistory(t, checkpoint.WorkflowID)
		require.Len(t, history, 1)
		assert.Equal(t, "completed", history[0].Status)
		assert.Zero(t, history[0].ExitCode)

		tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
		runSpans := spansForAttempt(spans, tuple.attemptID)
		occurrence := assertCommandAttemptSpans(t, runSpans, tuple, []int64{1, 2, 3})
		assert.NotContains(t, seenOccurrences, occurrence, "step occurrence crossed workflow runs")
		seenOccurrences[occurrence] = struct{}{}
		events := fixtures[i].readPluginEvents(t, 6)
		assertRetryEvents(t, retryEvents(events), tuple, occurrence, []string{"1", "2"})
	}
	assert.Len(t, seenOccurrences, executionCount)
}

func TestRunExposesOrderedCommandAttempts(t *testing.T) {
	tests := []struct {
		name              string
		workflowSource    func(string, string) string
		wantStatus        workflow.ExecutionStatus
		wantHistory       string
		wantExitCode      int
		wantAttempts      []int64
		wantRetryOrdinals []string
		wantError         string
		wantPluginEvents  int
	}{
		{
			name: "first attempt succeeds", workflowSource: firstAttemptSuccessWorkflowSource,
			wantStatus: workflow.StatusCompleted, wantHistory: "completed", wantAttempts: []int64{1},
			wantPluginEvents: 4,
		},
		{
			name: "retry exhaustion fails", workflowSource: exhaustedRetryWorkflowSource,
			wantStatus: workflow.StatusFailed, wantHistory: "failed", wantExitCode: 1,
			wantAttempts: []int64{1, 2, 3}, wantRetryOrdinals: []string{"1", "2"},
			wantError: "step work: exit code 1", wantPluginEvents: 6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector, endpoint := newTelemetryCollector(t)
			fixture := newTelemetryCorrelationFixture(t)
			fixture.writeTelemetryConfig(t, endpoint)
			counter := filepath.Join(t.TempDir(), "attempt-counter")
			marker := filepath.Join(t.TempDir(), "completion-marker")
			fixture.writeWorkflow(t, "ordered-attempts", tt.workflowSource(counter, marker))

			output, commandErr := fixture.execute(t, "--format=json", "run", "ordered-attempts")
			if tt.wantError == "" {
				require.NoError(t, commandErr, output)
			} else {
				require.EqualError(t, commandErr, tt.wantError)
				var exitErr interface{ ExitCode() int }
				require.ErrorAs(t, commandErr, &exitErr)
				assert.Equal(t, cli.ExitExecution, exitErr.ExitCode())
			}

			checkpoint := fixture.loadOnlyCheckpoint(t)
			assert.Equal(t, tt.wantStatus, checkpoint.Status)
			assert.Equal(t, tt.wantExitCode, checkpoint.ExitCode)
			assert.Equal(t, tt.wantError, assertRunJSON(t, output, checkpoint.WorkflowID, tt.wantHistory))
			history := fixture.readHistory(t, checkpoint.WorkflowID)
			require.Len(t, history, 1)
			assert.Equal(t, tt.wantHistory, history[0].Status)
			assert.Equal(t, tt.wantExitCode, history[0].ExitCode)
			assert.Equal(t, fmt.Sprint(len(tt.wantAttempts)), readTrimmedFile(t, counter))
			if tt.wantStatus == workflow.StatusCompleted {
				assert.FileExists(t, marker)
			} else {
				assert.NoFileExists(t, marker)
			}

			tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
			spans := receiveExportedSpans(t, collector)
			occurrence := assertCommandAttemptSpans(t, spans, tuple, tt.wantAttempts)
			events := fixture.readPluginEvents(t, tt.wantPluginEvents)
			assertRetryEvents(t, retryEvents(events), tuple, occurrence, tt.wantRetryOrdinals)
		})
	}
}

func TestUnavailableTelemetryExporterPreservesLocalCorrelationRecords(t *testing.T) {
	const inputCanary = "unavailable-exporter-input-canary"
	type localEvidence struct {
		historyStatus      string
		historyExit        int
		auditCorrelations  []string
		pluginCorrelations []string
		retryOrdinals      []string
	}
	runScenario := func(t *testing.T, endpoint string, collector *telemetryCollector) localEvidence {
		t.Helper()
		fixture := newTelemetryCorrelationFixture(t)
		fixture.writeTelemetryConfig(t, endpoint)
		counter := filepath.Join(t.TempDir(), "attempt-counter")
		marker := filepath.Join(t.TempDir(), "completion-marker")
		source := strings.Replace(successfulAfterRetriesWorkflowSource(counter, marker), "name: retry-correlation", "name: telemetry-correlation", 1)
		source = strings.Replace(source, "states:\n", `inputs:
  - name: ordinary
    type: string
    required: true
states:
`, 1)
		fixture.writeWorkflow(t, "telemetry-success", source)

		output, err := fixture.execute(t, "--format=json", "run", "telemetry-success", "--input=ordinary="+inputCanary)
		require.NoError(t, err, output)
		assert.NotContains(t, output, inputCanary)
		assert.Equal(t, "3", readTrimmedFile(t, counter))
		assert.FileExists(t, marker)

		checkpoint := fixture.loadOnlyCheckpoint(t)
		require.Equal(t, workflow.StatusCompleted, checkpoint.Status)
		assert.Zero(t, checkpoint.ExitCode)
		assertRunJSON(t, output, checkpoint.WorkflowID, "completed")

		history := fixture.readHistory(t, checkpoint.WorkflowID)
		require.Len(t, history, 1)
		assert.Equal(t, "completed", history[0].Status)
		assert.Zero(t, history[0].ExitCode)
		assert.Empty(t, history[0].ErrorMessage)
		tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
		audits := fixture.readAudits(t)
		assertAuditCorrelation(t, audits, tuple)
		plugins := fixture.readPluginEvents(t, 6)
		assertPluginCorrelation(t, plugins, tuple)
		pluginLog, readErr := os.ReadFile(fixture.pluginLog)
		require.NoError(t, readErr)
		assert.NotContains(t, string(pluginLog), inputCanary)
		assertRecordTuple(t, history[0], tuple, 1)
		if collector != nil {
			spans := receiveExportedSpans(t, collector)
			assertSpanCorrelation(t, spans, tuple, "step.work")
			assertCommandAttemptSpans(t, spans, tuple, []int64{1, 2, 3})
		}
		retries := retryEvents(plugins)
		require.Len(t, retries, 2)
		result := localEvidence{historyStatus: history[0].Status, historyExit: history[0].ExitCode}
		for i := range audits {
			result.auditCorrelations = append(result.auditCorrelations, fmt.Sprintf("%s|%t|%t|%t",
				audits[i].Event, audits[i].WorkflowID != "", audits[i].AttemptID != "", audits[i].ParentAttemptID != ""))
		}
		for _, event := range plugins {
			result.pluginCorrelations = append(result.pluginCorrelations, fmt.Sprintf("%s|%t|%t|%t|%s|%s",
				event.eventType, event.metadata["workflow_id"] != "", event.metadata["attempt_id"] != "",
				event.metadata["step_occurrence_id"] != "", event.metadata["workflow_attempt"], event.metadata["retry_ordinal"]))
		}
		for _, event := range retries {
			result.retryOrdinals = append(result.retryOrdinals, event.metadata["retry_ordinal"])
		}
		return result
	}

	collector, endpoint := newTelemetryCollector(t)
	var reachable localEvidence
	t.Run("reachable collector baseline", func(t *testing.T) {
		reachable = runScenario(t, endpoint, collector)
	})

	var unavailable localEvidence
	t.Run("known closed receiver", func(t *testing.T) {
		var config net.ListenConfig
		listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		endpoint := listener.Addr().String()
		require.NoError(t, listener.Close())
		unavailable = runScenario(t, endpoint, nil)
	})
	assert.Equal(t, reachable, unavailable)
}

func TestCorrelationIdentifiersExcludeSensitiveValues(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	counter := filepath.Join(t.TempDir(), "attempt-counter")
	canaries := runConfidentialityWorkflow(t, fixture, counter)
	checkpoint := fixture.loadOnlyCheckpoint(t)
	history := fixture.readHistory(t, checkpoint.WorkflowID)
	plugins := fixture.readPluginEvents(t, 6)
	audits := fixture.readAudits(t)
	spans := receiveExportedSpans(t, collector)

	assertOpaqueIdentifiers(t, checkpoint, history, plugins, audits, spans, canaries)
	assertCorrelationOrdinalsAndCanaries(t, plugins, spans, canaries)
}

func runConfidentialityWorkflow(t *testing.T, fixture telemetryCorrelationFixture, counter string) map[string]string {
	t.Helper()
	const (
		ordinaryCanary   = "ordinary-input-correlation-canary"
		credentialCanary = "credential-correlation-canary"
		promptCanary     = "prompt-correlation-canary"
		commandCanary    = "command-text-correlation-canary"
		stdoutCanary     = "stdout-correlation-canary"
		stderrCanary     = "stderr-correlation-canary"
	)
	canaries := map[string]string{
		"ordinary input": ordinaryCanary, "credential": credentialCanary, "prompt": promptCanary,
		"command text": commandCanary, "stdout": stdoutCanary, "stderr": stderrCanary,
	}
	t.Setenv("API_KEY", credentialCanary)
	fixture.writeWorkflow(t, "telemetry-confidentiality", fmt.Sprintf(`name: telemetry-confidentiality
version: "1.0.0"
inputs:
  - name: ordinary
    type: string
    required: true
states:
  initial: work
  work:
    type: step
    command: >-
      count=0;
      [ ! -f %s ] || count=$(cat %s);
      count=$((count + 1));
      printf '%%s' "$count" > %s;
      printf '%%s' %s;
      printf '%%s' %s >&2;
      printf '%%s%%s' '{{inputs.ordinary}}' "$API_KEY" >/dev/null;
      : %s;
      [ "$count" -ge 3 ]
    prompt: %s
    retry:
      max_attempts: 3
      initial_delay: 10ms
      max_delay: 10ms
      backoff: constant
      retryable_exit_codes: [1]
    on_success: done
  done:
    type: terminal
`, interpolation.ShellEscape(counter), interpolation.ShellEscape(counter), interpolation.ShellEscape(counter),
		interpolation.ShellEscape(stdoutCanary), interpolation.ShellEscape(stderrCanary),
		interpolation.ShellEscape(commandCanary), promptCanary))

	_, runErr := fixture.execute(t,
		"run", "telemetry-confidentiality",
		"--input=ordinary="+ordinaryCanary,
	)
	if runErr != nil {
		t.Fatalf("public command failed with %T", runErr)
	}
	return canaries
}

func assertOpaqueIdentifiers(t *testing.T, checkpoint *workflow.ExecutionContext, history []*workflow.ExecutionRecord,
	plugins []pluginEventRecord, audits []workflow.AuditEvent, spans []exportedSpan, canaries map[string]string,
) {
	t.Helper()
	type identifier struct {
		channel string
		field   string
		value   string
	}
	var identifiers []identifier
	for _, event := range plugins {
		identifiers = append(identifiers,
			identifier{channel: "plugin", field: "workflow_id", value: event.metadata["workflow_id"]},
			identifier{channel: "plugin", field: "attempt_id", value: event.metadata["attempt_id"]},
		)
		if occurrence := event.metadata["step_occurrence_id"]; occurrence != "" {
			identifiers = append(identifiers, identifier{channel: "plugin", field: "step_occurrence_id", value: occurrence})
		}
		if parent := event.metadata["parent_attempt_id"]; parent != "" {
			identifiers = append(identifiers, identifier{channel: "plugin", field: "parent_attempt_id", value: parent})
		}
	}
	for i := range audits {
		identifiers = append(identifiers,
			identifier{channel: "audit", field: "workflow_id", value: audits[i].WorkflowID},
			identifier{channel: "audit", field: "attempt_id", value: audits[i].AttemptID},
		)
		if audits[i].ParentAttemptID != "" {
			identifiers = append(identifiers, identifier{channel: "audit", field: "parent_attempt_id", value: audits[i].ParentAttemptID})
		}
	}
	for _, span := range spans {
		for _, field := range []string{"workflow_id", "attempt_id", "parent_attempt_id", "step_occurrence_id"} {
			if value := span.attributes[field]; value != "" {
				identifiers = append(identifiers, identifier{channel: "otlp", field: field, value: value})
			}
		}
	}
	identifiers = append(identifiers,
		identifier{channel: "checkpoint", field: "workflow_id", value: checkpoint.WorkflowID},
		identifier{channel: "checkpoint", field: "attempt_id", value: checkpoint.HistoryRecordID},
	)
	if checkpoint.PreviousHistoryRecordID != "" {
		identifiers = append(identifiers, identifier{channel: "checkpoint", field: "parent_attempt_id", value: checkpoint.PreviousHistoryRecordID})
	}
	for _, record := range history {
		identifiers = append(identifiers,
			identifier{channel: "history", field: "workflow_id", value: record.WorkflowID},
			identifier{channel: "history", field: "attempt_id", value: record.ID},
		)
		if record.ResumedFromID != "" {
			identifiers = append(identifiers, identifier{channel: "history", field: "parent_attempt_id", value: record.ResumedFromID})
		}
	}

	require.NotEmpty(t, identifiers)
	for _, id := range identifiers {
		if _, err := uuid.Parse(id.value); err != nil {
			t.Errorf("%s %s is not a UUID", id.channel, id.field)
		}
		for category, canary := range canaries {
			if strings.Contains(id.value, canary) {
				t.Errorf("%s %s contains %s canary", id.channel, id.field, category)
			}
		}
	}
}

func assertCorrelationOrdinalsAndCanaries(t *testing.T, plugins []pluginEventRecord, spans []exportedSpan, canaries map[string]string) {
	t.Helper()
	require.Len(t, retryEvents(plugins), 2)
	for _, event := range plugins {
		assertCorrelationFieldsExcludeCanaries(t, "event metadata", event.metadata, canaries)
		if ordinal := event.metadata["retry_ordinal"]; ordinal != "" {
			assert.Contains(t, []string{"1", "2"}, ordinal)
		}
	}
	for _, span := range spans {
		assertCorrelationFieldsExcludeCanaries(t, "span attributes", span.attributes, canaries)
		workflowAttempt, ok := span.integerAttribute("workflow_attempt")
		require.True(t, ok, span.name)
		assert.Equal(t, int64(1), workflowAttempt, span.name)
		if span.name == "shell.execute" {
			attemptOrdinal, found := span.integerAttribute("attempt_ordinal")
			require.True(t, found, span.name)
			assert.Contains(t, []int64{1, 2, 3}, attemptOrdinal)
		}
	}
}

func newTelemetryCorrelationFixture(t *testing.T) telemetryCorrelationFixture {
	t.Helper()
	root := t.TempDir()
	return newTelemetryCorrelationFixtureAt(t, root, filepath.Join(root, "audit.jsonl"))
}

func buildTelemetryCorrelationAWF(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	require.NoError(t, err)
	repositoryRoot := filepath.Clean(filepath.Join(workingDirectory, "..", "..", ".."))
	binary := filepath.Join(t.TempDir(), "awf")
	command := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", binary, "./cmd/awf") //nolint:gosec // Fixed Go tool and test-owned output path.
	command.Dir = repositoryRoot
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

func newTelemetryCorrelationFixtureAt(t *testing.T, root, auditPath string) telemetryCorrelationFixture {
	t.Helper()
	projectDir := filepath.Join(root, "project")
	pluginsDir := filepath.Join(root, "plugins")
	storageDir := filepath.Join(root, "storage")
	workflowsDir := filepath.Join(projectDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o700))

	originalDir, err := os.Getwd()
	require.NoError(t, err)
	defer func() { require.NoError(t, os.Chdir(originalDir)) }()
	// buildPlugin resolves example sources relative to tests/integration.
	require.NoError(t, os.Chdir(filepath.Dir(originalDir)))
	buildPlugin(t, pluginsDir, "awf-plugin-event-logger", "awf-plugin-event-logger")
	manifest, err := os.ReadFile(filepath.Join("..", "..", "examples", "plugins", "awf-plugin-event-logger", "plugin.yaml"))
	require.NoError(t, err)
	manifestSource := string(manifest)
	explicitWorkflowSubscriptions := "    - \"workflow.started\"\n    - \"workflow.completed\"\n    - \"workflow.failed\"\n"
	manifestSource = strings.Replace(manifestSource, "    - \"workflow.*\"\n", explicitWorkflowSubscriptions, 1)
	require.NotContains(t, manifestSource, "workflow.*")
	require.Contains(t, manifestSource, "step.*")
	manifestPath := filepath.Join(pluginsDir, "awf-plugin-event-logger", "plugin.yaml")
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifestSource), 0o600)) //nolint:gosec // G703: fixed plugin path under t.TempDir().
	pluginState := pluginmgr.NewJSONPluginStateStore(pluginmgr.PluginStateDirectory(storageDir))
	require.NoError(t, pluginState.SetEnabled(context.Background(), "event-logger", true))
	require.NoError(t, pluginState.Save(context.Background()))

	fixture := telemetryCorrelationFixture{
		projectDir:    projectDir,
		storageDir:    storageDir,
		configPath:    filepath.Join(projectDir, ".awf", "config.yaml"),
		auditPath:     auditPath,
		pluginLog:     filepath.Join(projectDir, ".awf", "logs", "event-logger.log"),
		workflowsDir:  workflowsDir,
		pluginsDir:    pluginsDir,
		xdgDataHome:   filepath.Join(root, "xdg-data"),
		xdgConfigHome: filepath.Join(root, "xdg-config"),
	}
	return fixture
}

func (f telemetryCorrelationFixture) writeTelemetryConfig(t *testing.T, endpoint string) {
	t.Helper()
	f.writeTelemetryConfigWithOptionalProjectReference(t, endpoint, nil)
}

func (f telemetryCorrelationFixture) writeTelemetryConfigWithProjectReference(
	t *testing.T,
	endpoint string,
	projectReference string,
) {
	t.Helper()
	f.writeTelemetryConfigWithOptionalProjectReference(t, endpoint, &projectReference)
}

func (f telemetryCorrelationFixture) writeTelemetryConfigWithOptionalProjectReference(
	t *testing.T,
	endpoint string,
	projectReference *string,
) {
	t.Helper()
	var content strings.Builder
	if projectReference != nil {
		encoded, err := json.Marshal(projectReference)
		require.NoError(t, err)
		fmt.Fprintf(&content, "project_reference: %s\n", encoded)
	}
	if endpoint != "" {
		fmt.Fprintf(&content, "telemetry:\n  exporter: %q\n  service_name: telemetry-correlation-test\n", endpoint)
	}
	if content.Len() == 0 {
		content.WriteString("{}\n")
	}
	require.NoError(t, os.WriteFile(f.configPath, []byte(content.String()), 0o600))
}

func (f telemetryCorrelationFixture) writeWorkflow(t *testing.T, name, source string) {
	t.Helper()
	path := filepath.Join(f.projectDir, ".awf", "workflows", name+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
}

func (f telemetryCorrelationFixture) execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(f.projectDir))
	defer func() { require.NoError(t, os.Chdir(originalDir)) }()
	t.Setenv("XDG_DATA_HOME", f.xdgDataHome)
	t.Setenv("XDG_CONFIG_HOME", f.xdgConfigHome)
	t.Setenv("AWF_CONFIG_PATH", f.configPath)
	t.Setenv("AWF_WORKFLOWS_PATH", f.workflowsDir)
	t.Setenv("AWF_PLUGINS_PATH", f.pluginsDir)
	t.Setenv("AWF_AUDIT_LOG", f.auditPath)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	cmd := cli.NewRootCommand()
	var output strings.Builder
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(append([]string{"--storage", f.storageDir, "--no-color"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	executeErr := cmd.ExecuteContext(ctx)
	return output.String(), executeErr
}

func (f telemetryCorrelationFixture) binaryCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	commandArgs := append([]string{"--storage", f.storageDir, "--no-color"}, args...)
	command := exec.CommandContext(ctx, binary, commandArgs...) //nolint:gosec // Binary and arguments are test-owned values.
	command.Dir = f.projectDir
	command.Env = append(os.Environ(),
		"XDG_DATA_HOME="+f.xdgDataHome,
		"XDG_CONFIG_HOME="+f.xdgConfigHome,
		"AWF_CONFIG_PATH="+f.configPath,
		"AWF_WORKFLOWS_PATH="+f.workflowsDir,
		"AWF_PLUGINS_PATH="+f.pluginsDir,
		"AWF_AUDIT_LOG="+f.auditPath,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_ENDPOINT=",
		"OTEL_SERVICE_NAME=",
	)
	return command
}

func (f telemetryCorrelationFixture) runFailedThenResume(t *testing.T, collector *telemetryCollector) runResumeEvidence {
	t.Helper()
	return f.runFailedThenResumeWithConfigMutation(t, collector, nil)
}

func (f telemetryCorrelationFixture) runFailedThenResumeWithConfigMutation(
	t *testing.T,
	collector *telemetryCollector,
	mutateConfig func(),
) runResumeEvidence {
	t.Helper()
	f.writeWorkflow(t, "telemetry-correlation", failedOutcomeCorrelationWorkflowSource)
	binary := buildTelemetryCorrelationAWF(t)
	runCtx, cancelRun := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelRun()
	runCommand := f.binaryCommand(runCtx, binary, "run", "telemetry-correlation",
		"--input=sensitive=structured-outcome-input-canary")
	runCommand.Env = append(runCommand.Env, "STRUCTURED_OUTCOME_SECRET=structured-outcome-env-canary")
	runOutput, runErr := runCommand.CombinedOutput()
	var runExitErr *exec.ExitError
	require.ErrorAs(t, runErr, &runExitErr, string(runOutput))
	require.Equal(t, 3, runExitErr.ExitCode(), string(runOutput))
	rootState := f.loadOnlyCheckpoint(t)
	rootSpans := receiveExportedSpans(t, collector)
	require.Len(t, f.readAudits(t), 2)
	if mutateConfig != nil {
		mutateConfig()
	}
	f.writeWorkflow(t, "telemetry-correlation", successfulOutcomeCorrelationWorkflowSource)

	resumeCtx, cancelResume := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelResume()
	resumeCommand := f.binaryCommand(resumeCtx, binary, "--format=json", "resume", rootState.WorkflowID,
		"--input=sensitive=structured-outcome-input-canary")
	resumeCommand.Env = append(resumeCommand.Env, "STRUCTURED_OUTCOME_SECRET=structured-outcome-env-canary")
	resumeOutput, resumeErr := resumeCommand.CombinedOutput()
	require.NoError(t, resumeErr, string(resumeOutput))
	require.Equal(t, 0, resumeCommand.ProcessState.ExitCode(), string(resumeOutput))
	resumeState := f.loadCheckpoint(t, rootState.WorkflowID)
	resumeSpans := receiveExportedSpans(t, collector)
	return runResumeEvidence{
		rootState: rootState, resumeState: resumeState,
		audits: f.readAudits(t), plugins: f.readPluginEvents(t, 6),
		history:   f.readHistory(t, rootState.WorkflowID),
		rootSpans: rootSpans, resumeSpans: resumeSpans,
		rootOutput: string(runOutput), resumeOutput: string(resumeOutput),
	}
}

func (f telemetryCorrelationFixture) loadOnlyCheckpoint(t *testing.T) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(f.storageDir, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	return f.loadCheckpoint(t, ids[0])
}

func (f telemetryCorrelationFixture) loadCheckpoint(t *testing.T, workflowID string) *workflow.ExecutionContext {
	t.Helper()
	execution, err := store.NewJSONStore(filepath.Join(f.storageDir, "states")).Load(context.Background(), workflowID)
	require.NoError(t, err)
	return execution
}

func (f telemetryCorrelationFixture) readHistory(t *testing.T, workflowID string) []*workflow.ExecutionRecord {
	t.Helper()
	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(f.storageDir, "history.db"))
	require.NoError(t, err)
	records, err := historyStore.List(context.Background(), &workflow.HistoryFilter{WorkflowID: workflowID, Limit: 10})
	require.NoError(t, err)
	require.NoError(t, historyStore.Close())
	sort.Slice(records, func(i, j int) bool { return records[i].Attempt < records[j].Attempt })
	return records
}

func (f telemetryCorrelationFixture) readAudits(t *testing.T) []workflow.AuditEvent {
	t.Helper()
	events, err := readSignalAuditEvents(f.auditPath)
	require.NoError(t, err)
	return events
}

func (f telemetryCorrelationFixture) readAuditMaps(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(f.auditPath)
	require.NoError(t, err)
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		records = append(records, record)
	}
	return records
}

func (f telemetryCorrelationFixture) readPluginEvents(t *testing.T, minimum int) []pluginEventRecord {
	t.Helper()
	var records []pluginEventRecord
	var parseErr error
	require.Eventually(t, func() bool {
		records, parseErr = parsePluginEventLog(f.pluginLog)
		return parseErr == nil && len(records) >= minimum
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, parseErr)
	return records
}

func parsePluginEventLog(path string) ([]pluginEventRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var records []pluginEventRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " | ", 4)
		if len(parts) != 4 {
			return nil, fmt.Errorf("malformed event plugin record")
		}
		var metadata map[string]string
		if err := json.Unmarshal([]byte(parts[3]), &metadata); err != nil {
			return nil, err
		}
		records = append(records, pluginEventRecord{eventType: strings.TrimSpace(parts[1]), metadata: metadata})
	}
	return records, nil
}

func receiveExportedSpans(t *testing.T, collector *telemetryCollector) []exportedSpan {
	t.Helper()
	var request *collectorpb.ExportTraceServiceRequest
	select {
	case request = <-collector.exports:
	case <-time.After(2 * time.Second):
		t.Fatal("telemetry export was not flushed before command return")
	}
	var spans []exportedSpan
	for _, resource := range request.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, span := range scope.Spans {
				attributes := make(map[string]string, len(span.Attributes))
				integerAttributes := make(map[string]int64, len(span.Attributes))
				booleanAttributes := make(map[string]bool, len(span.Attributes))
				for _, attribute := range span.Attributes {
					switch value := attribute.Value.Value.(type) {
					case *commonpb.AnyValue_StringValue:
						attributes[attribute.Key] = value.StringValue
					case *commonpb.AnyValue_IntValue:
						integerAttributes[attribute.Key] = value.IntValue
					case *commonpb.AnyValue_BoolValue:
						booleanAttributes[attribute.Key] = value.BoolValue
					}
				}
				spans = append(spans, exportedSpan{
					name: span.Name, attributes: attributes, integerAttributes: integerAttributes,
					booleanAttributes: booleanAttributes,
					statusCode:        otelStatusCode(span.Status), statusDescription: span.GetStatus().GetMessage(),
					traceID: span.TraceId, spanID: span.SpanId, parentSpanID: span.ParentSpanId,
				})
			}
		}
	}
	require.NotEmpty(t, spans)
	return spans
}

func otelStatusCode(status *tracepb.Status) codes.Code {
	switch status.GetCode() {
	case tracepb.Status_STATUS_CODE_ERROR:
		return codes.Error
	case tracepb.Status_STATUS_CODE_OK:
		return codes.Ok
	default:
		return codes.Unset
	}
}

func assertTerminalAuditOutcome(
	t *testing.T,
	events []workflow.AuditEvent,
	tuple correlationTuple,
	wantOutcome workflow.WorkflowOutcome,
	wantExit int,
) {
	t.Helper()
	var completions []workflow.AuditEvent
	for i := range events {
		if events[i].AttemptID == tuple.attemptID && events[i].Event == workflow.EventWorkflowCompleted {
			completions = append(completions, events[i])
		}
	}
	require.Len(t, completions, 1)
	assert.Equal(t, 1, completions[0].SchemaVersion)
	assert.Equal(t, wantOutcome, completions[0].Status)
	require.NotNil(t, completions[0].ExitCode)
	assert.Equal(t, wantExit, *completions[0].ExitCode)
}

func assertSingleAttemptAuditCorrelation(
	t *testing.T,
	events []workflow.AuditEvent,
	tuple correlationTuple,
	wantWorkflowName string,
) {
	t.Helper()
	require.Len(t, events, 2)
	for i := range events {
		assert.Equal(t, tuple.workflowID, events[i].WorkflowID)
		assert.Equal(t, tuple.attemptID, events[i].AttemptID)
		assert.Equal(t, tuple.attemptID, events[i].ExecutionID)
		assert.Equal(t, wantWorkflowName, events[i].WorkflowName)
		assert.Equal(t, 1, events[i].SchemaVersion)
	}
}

func assertTerminalPluginOutcome(
	t *testing.T,
	events []pluginEventRecord,
	tuple correlationTuple,
	wantEvent string,
	wantOutcome workflow.WorkflowOutcome,
) {
	t.Helper()
	var terminal []pluginEventRecord
	for _, event := range events {
		if event.metadata["attempt_id"] == tuple.attemptID &&
			(event.eventType == workflow.EventWorkflowCompleted || event.eventType == workflow.EventWorkflowFailed) {
			terminal = append(terminal, event)
		}
	}
	require.Len(t, terminal, 1)
	assert.Equal(t, wantEvent, terminal[0].eventType)
	assert.Equal(t, string(wantOutcome), terminal[0].metadata["outcome"])
	assert.Contains(t, []string{"success", "failure", "cancellation"}, terminal[0].metadata["outcome"])
}

func assertRootSpanOutcome(t *testing.T, root exportedSpan, wantOutcome workflow.WorkflowOutcome, wantCode codes.Code) {
	t.Helper()
	assert.Equal(t, string(wantOutcome), root.attributes["workflow.outcome"])
	assert.Contains(t, []string{"success", "failure", "cancellation"}, root.attributes["workflow.outcome"])
	assert.Equal(t, wantCode, root.statusCode)
	assert.Empty(t, root.statusDescription)
}

func assertRootSpanCorrelation(t *testing.T, spans []exportedSpan, tuple correlationTuple) exportedSpan {
	t.Helper()
	var roots []exportedSpan
	for _, span := range spans {
		if span.name == "workflow.run" {
			roots = append(roots, span)
		}
	}
	require.Len(t, roots, 1)
	assert.Equal(t, tuple.workflowID, roots[0].attributes["workflow_id"])
	assert.Equal(t, tuple.workflowID, roots[0].attributes["execution_id"])
	assert.Equal(t, tuple.attemptID, roots[0].attributes["attempt_id"])
	return roots[0]
}

func assertStructuredOutcomeFieldsExclude(t *testing.T, evidence runResumeEvidence, canary string) {
	t.Helper()
	for i := range evidence.audits {
		assertConfidentialityCanaryAbsent(t, string(evidence.audits[i].Status), canary, "audit outcome")
		assertConfidentialityCanaryAbsent(t, evidence.audits[i].Error, canary, "audit error")
	}
	for _, event := range evidence.plugins {
		assertConfidentialityCanaryAbsent(t, event.metadata["outcome"], canary, "plugin outcome")
	}
	for _, spans := range [][]exportedSpan{evidence.rootSpans, evidence.resumeSpans} {
		for _, span := range spans {
			assertConfidentialityCanaryAbsent(t, span.attributes["workflow.outcome"], canary, "root span outcome")
			assertConfidentialityCanaryAbsent(t, span.statusDescription, canary, "root span status description")
		}
	}
}

func assertConfidentialityCanaryAbsent(t *testing.T, content, canary, channel string) {
	t.Helper()
	assert.NotContains(t, content, canary, "%s contains a confidentiality canary", channel)
}

func tupleFromStartedAudit(t *testing.T, events []workflow.AuditEvent) correlationTuple {
	t.Helper()
	for i := range events {
		if events[i].Event == workflow.EventWorkflowStarted {
			return correlationTuple{
				workflowID: events[i].WorkflowID, attemptID: events[i].AttemptID,
				parentAttemptID: events[i].ParentAttemptID,
			}
		}
	}
	t.Fatal("workflow.started audit record not found")
	return correlationTuple{}
}

func assertAuditCorrelation(t *testing.T, events []workflow.AuditEvent, tuples ...correlationTuple) {
	t.Helper()
	require.Len(t, events, len(tuples)*2)
	byAttempt := make(map[string]correlationTuple, len(tuples))
	for _, tuple := range tuples {
		byAttempt[tuple.attemptID] = tuple
	}
	for i := range events {
		tuple, ok := byAttempt[events[i].AttemptID]
		require.True(t, ok)
		assert.Equal(t, tuple.workflowID, events[i].WorkflowID)
		assert.Equal(t, tuple.parentAttemptID, events[i].ParentAttemptID)
		assert.Equal(t, tuple.attemptID, events[i].ExecutionID)
		assert.Equal(t, "telemetry-correlation", events[i].WorkflowName)
		assert.Equal(t, 1, events[i].SchemaVersion)
	}
}

func assertPluginCorrelation(t *testing.T, events []pluginEventRecord, tuples ...correlationTuple) {
	t.Helper()
	require.NotEmpty(t, events)
	byAttempt := make(map[string]correlationTuple, len(tuples))
	seen := make(map[string]bool, len(tuples))
	for _, tuple := range tuples {
		byAttempt[tuple.attemptID] = tuple
	}
	for _, event := range events {
		tuple, ok := byAttempt[event.metadata["attempt_id"]]
		require.True(t, ok, event.eventType)
		seen[tuple.attemptID] = true
		assert.Equal(t, tuple.workflowID, event.metadata["workflow_id"], event.eventType)
		assert.Equal(t, tuple.parentAttemptID, event.metadata["parent_attempt_id"], event.eventType)
		if strings.HasPrefix(event.eventType, "workflow.") {
			assert.NotEmpty(t, event.metadata["workflow_name"], event.eventType)
		}
		if strings.HasPrefix(event.eventType, "step.") {
			assert.NotEmpty(t, event.metadata["step_name"], event.eventType)
		}
	}
	for _, tuple := range tuples {
		assert.True(t, seen[tuple.attemptID])
	}
}

func assertSpanCorrelation(t *testing.T, spans []exportedSpan, tuple correlationTuple, step string) exportedSpan {
	t.Helper()
	var root exportedSpan
	seen := map[string]bool{}
	for _, span := range spans {
		seen[span.name] = true
		assert.Equal(t, tuple.workflowID, span.attributes["workflow_id"], span.name)
		assert.Equal(t, tuple.attemptID, span.attributes["attempt_id"], span.name)
		if tuple.parentAttemptID == "" {
			assert.NotContains(t, span.attributes, "parent_attempt_id", span.name)
		} else {
			assert.Equal(t, tuple.parentAttemptID, span.attributes["parent_attempt_id"], span.name)
		}
		if span.name == "workflow.run" {
			require.Empty(t, root.name, "duplicate workflow root")
			root = span
			assert.Equal(t, tuple.workflowID, span.attributes["execution_id"])
		}
	}
	require.True(t, seen["workflow.run"])
	assert.True(t, seen[step], step)
	assert.True(t, seen["shell.execute"])
	return root
}

func assertProjectReferenceAcrossOutputs(
	t *testing.T,
	want string,
	audits []workflow.AuditEvent,
	plugins []pluginEventRecord,
	spans []exportedSpan,
) {
	t.Helper()
	for i := range audits {
		assert.Equal(t, want, audits[i].ProjectReference, audits[i].Event)
	}
	for _, event := range plugins {
		assert.Equal(t, want, event.metadata["project_reference"], event.eventType)
	}
	for _, span := range spans {
		assert.Equal(t, want, span.attributes["project_reference"], span.name)
	}
}

func reconcileTelemetryAttempts(t *testing.T, evidence runResumeEvidence) map[string]correlationTuple {
	t.Helper()
	type observedTuple struct {
		channel string
		tuple   correlationTuple
	}

	records := make([]observedTuple, 0, len(evidence.audits)+len(evidence.plugins)+len(evidence.rootSpans)+len(evidence.resumeSpans))
	for i := range evidence.audits {
		records = append(records, observedTuple{channel: "audit", tuple: correlationTuple{
			workflowID: evidence.audits[i].WorkflowID, attemptID: evidence.audits[i].AttemptID,
			parentAttemptID: evidence.audits[i].ParentAttemptID,
		}})
	}
	for _, event := range evidence.plugins {
		records = append(records, observedTuple{channel: "plugin", tuple: correlationTuple{
			workflowID: event.metadata["workflow_id"], attemptID: event.metadata["attempt_id"],
			parentAttemptID: event.metadata["parent_attempt_id"],
		}})
	}
	for _, span := range append(evidence.rootSpans, evidence.resumeSpans...) {
		if span.attributes["attempt_id"] == "" {
			continue
		}
		records = append(records, observedTuple{channel: "otlp", tuple: correlationTuple{
			workflowID: span.attributes["workflow_id"], attemptID: span.attributes["attempt_id"],
			parentAttemptID: span.attributes["parent_attempt_id"],
		}})
	}

	reconciled := make(map[string]correlationTuple)
	channels := make(map[string]map[string]struct{})
	for replay := 0; replay < 2; replay++ {
		for index := len(records) - 1; index >= 0; index-- {
			record := records[index]
			require.NotEmpty(t, record.tuple.workflowID, record.channel)
			require.NotEmpty(t, record.tuple.attemptID, record.channel)
			if previous, exists := reconciled[record.tuple.attemptID]; exists {
				assert.Equal(t, previous, record.tuple, record.channel)
			} else {
				reconciled[record.tuple.attemptID] = record.tuple
			}
			if channels[record.tuple.attemptID] == nil {
				channels[record.tuple.attemptID] = make(map[string]struct{})
			}
			channels[record.tuple.attemptID][record.channel] = struct{}{}
		}
	}
	for attemptID := range reconciled {
		assert.ElementsMatch(t, []string{"audit", "plugin", "otlp"}, mapKeys(channels[attemptID]))
	}
	return reconciled
}

func mapKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func assertHistoryCorrelation(t *testing.T, records []*workflow.ExecutionRecord, tuples ...correlationTuple) {
	t.Helper()
	require.Len(t, records, len(tuples))
	for index, tuple := range tuples {
		assertRecordTuple(t, records[index], tuple, index+1)
	}
}

func assertRecordTuple(t *testing.T, record *workflow.ExecutionRecord, tuple correlationTuple, attempt int) {
	t.Helper()
	assert.Equal(t, tuple.workflowID, record.WorkflowID)
	assert.Equal(t, tuple.attemptID, record.ID)
	assert.Equal(t, tuple.parentAttemptID, record.ResumedFromID)
	assert.Equal(t, attempt, record.Attempt)
}

func successfulCorrelationWorkflowSource() string {
	return `name: telemetry-correlation
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: exit 0
    on_success: done
  done:
    type: terminal
`
}

func successfulAfterRetriesWorkflowSource(counterPath, markerPath string) string {
	return retryWorkflowSource(counterPath, markerPath, `if [ "$count" -lt 3 ]; then exit 1; fi; touch %s; exit 0`)
}

func firstAttemptSuccessWorkflowSource(counterPath, markerPath string) string {
	return retryWorkflowSource(counterPath, markerPath, `touch %s; exit 0`)
}

func exhaustedRetryWorkflowSource(counterPath, markerPath string) string {
	return retryWorkflowSource(counterPath, markerPath, `if [ "$count" -gt 3 ]; then touch %s; fi; exit 1`)
}

func retryWorkflowSource(counterPath, markerPath, outcome string) string {
	return fmt.Sprintf(`name: retry-correlation
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: >-
      count=0;
      [ ! -f %s ] || count=$(cat %s);
      count=$((count + 1));
      printf '%%s' "$count" > %s;
      %s
    retry:
      max_attempts: 3
      initial_delay: 10ms
      max_delay: 10ms
      backoff: constant
      retryable_exit_codes: [1]
    on_success: done
  done:
    type: terminal
`, interpolation.ShellEscape(counterPath), interpolation.ShellEscape(counterPath), interpolation.ShellEscape(counterPath),
		fmt.Sprintf(outcome, interpolation.ShellEscape(markerPath)))
}

func readTrimmedFile(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.TrimSpace(string(contents))
}

func shellExecutionSpans(spans []exportedSpan) []exportedSpan {
	result := make([]exportedSpan, 0, len(spans))
	for _, span := range spans {
		if span.name == "shell.execute" {
			result = append(result, span)
		}
	}
	return result
}

func spansForAttempt(spans []exportedSpan, attemptID string) []exportedSpan {
	result := make([]exportedSpan, 0, len(spans))
	for _, span := range spans {
		if span.attributes["attempt_id"] == attemptID {
			result = append(result, span)
		}
	}
	return result
}

func assertCommandAttemptSpans(
	t *testing.T,
	spans []exportedSpan,
	tuple correlationTuple,
	wantOrdinals []int64,
) string {
	t.Helper()
	attempts := shellExecutionSpans(spans)
	require.Len(t, attempts, len(wantOrdinals))
	var occurrence string
	for index, span := range attempts {
		assert.Equal(t, tuple.workflowID, span.attributes["workflow_id"])
		assert.Equal(t, tuple.attemptID, span.attributes["attempt_id"])
		workflowAttempt, ok := span.integerAttribute("workflow_attempt")
		require.True(t, ok, span.name)
		assert.Equal(t, int64(1), workflowAttempt)
		attemptOrdinal, ok := span.integerAttribute("attempt_ordinal")
		require.True(t, ok, span.name)
		assert.Equal(t, wantOrdinals[index], attemptOrdinal)
		if occurrence == "" {
			occurrence = span.attributes["step_occurrence_id"]
			require.NoError(t, uuid.Validate(occurrence))
		} else {
			assert.Equal(t, occurrence, span.attributes["step_occurrence_id"])
		}
	}
	return occurrence
}

func retryEvents(events []pluginEventRecord) []pluginEventRecord {
	result := make([]pluginEventRecord, 0, len(events))
	for _, event := range events {
		if event.eventType == workflow.EventStepRetrying {
			result = append(result, event)
		}
	}
	return result
}

func assertRetryEvents(
	t *testing.T,
	events []pluginEventRecord,
	tuple correlationTuple,
	occurrence string,
	wantOrdinals []string,
) {
	t.Helper()
	require.Len(t, events, len(wantOrdinals))
	for index, event := range events {
		assert.Equal(t, tuple.workflowID, event.metadata["workflow_id"])
		assert.Equal(t, tuple.attemptID, event.metadata["attempt_id"])
		assert.Equal(t, "1", event.metadata["workflow_attempt"])
		assert.Equal(t, "work", event.metadata["step_name"])
		assert.Equal(t, occurrence, event.metadata["step_occurrence_id"])
		assert.Equal(t, wantOrdinals[index], event.metadata["retry_ordinal"])
	}
}

func assertCorrelationFieldsExcludeCanaries(
	t *testing.T,
	channel string,
	fields map[string]string,
	canaries map[string]string,
) {
	t.Helper()
	for field, value := range fields {
		for category, canary := range canaries {
			if strings.Contains(value, canary) {
				t.Errorf("%s %s contains %s canary", channel, field, category)
			}
		}
	}
}

func stringPointer(value string) *string {
	return &value
}
