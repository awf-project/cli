//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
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
    command: printf %s structured-outcome-command-failure-canary >&2; exit 3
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

func BenchmarkRunTelemetryExportProfile(b *testing.B) {
	collector, endpoint := newTelemetryCollector(b)
	profiles := []struct {
		name  string
		value string
	}{
		{name: "current", value: ""},
		{name: "minimal", value: "minimal"},
	}
	for _, profile := range profiles {
		b.Run(profile.name, func(b *testing.B) {
			b.StopTimer()
			root := b.TempDir()
			fixture := newTelemetryRunFixture(b, root, filepath.Join(root, "audit.jsonl"))
			fixture.writeTelemetryConfig(b, endpoint)
			fixture.writeWorkflow(b, "telemetry-correlation", correlationWorkflowSource)
			b.ResetTimer()

			for range b.N {
				run, cleanup := fixture.prepareTelemetryRun(
					b,
					"--format=json",
					"run",
					"telemetry-correlation",
					"--input=behavior=success",
					"--otel-profile="+profile.value,
					"--skip-plugins",
				)
				b.StartTimer()
				output, err := run()
				b.StopTimer()
				cleanup()
				if err != nil {
					b.Fatalf("%s telemetry workflow failed: %v", profile.name, err)
				}

				var result struct {
					WorkflowID string `json:"workflow_id"`
					Status     string `json:"status"`
				}
				require.NoError(b, json.Unmarshal([]byte(output), &result), output)
				require.NotEmpty(b, result.WorkflowID)
				require.Equal(b, "completed", result.Status)
				spans := receiveExportedSpans(b, collector)
				matchingRoot := false
				for _, span := range spans {
					if span.name == "workflow.run" && span.attributes["workflow_id"] == result.WorkflowID {
						matchingRoot = true
						break
					}
				}
				require.True(b, matchingRoot, "matching workflow export was not finalized")
			}
		})
	}
}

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
	resource          exportedResource
	scope             exportedScope
	name              string
	attributeValues   []exportedKeyValue
	attributes        map[string]string
	integerAttributes map[string]int64
	booleanAttributes map[string]bool
	statusCode        codes.Code
	statusDescription string
	duration          time.Duration
	events            []exportedSpanEvent
	traceID           []byte
	spanID            []byte
	parentSpanID      []byte
}

type exportedResource struct {
	attributes []exportedKeyValue
}

type exportedScope struct {
	name       string
	version    string
	attributes []exportedKeyValue
}

type exportedSpanEvent struct {
	name       string
	attributes []exportedKeyValue
}

type exportedKeyValue struct {
	key   string
	value exportedValue
}

type exportedValue struct {
	typeName     string
	stringValue  string
	boolValue    bool
	intValue     int64
	doubleValue  float64
	bytesValue   []byte
	arrayValue   []exportedValue
	keyValueList []exportedKeyValue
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
	assertSuccessfulMinimalAgentTelemetry(t, fixture, spans, map[string]string{
		"prompt": promptCanary, "completion": completion, "API key": apiKeyCanary, "provider error": providerCanary,
	})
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

	_, err := fixture.execute(t, "--format=json", "run", "estimated-agent-usage", "--otel-profile=minimal")
	if err != nil {
		t.Fatal("estimated usage workflow execution failed")
	}
	spans := receiveExportedSpans(t, collector)
	assertSuccessfulAgentUsageWorkflow(t, fixture, map[string]string{stepName: completion})
	assert.Equal(t, []string{"auth", "execute"}, readInvocationLines(t, invocations))
	span := requireAgentCallSpan(t, spans, stepName, "claude", responseModel)
	assertAgentUsageAttributes(t, span, map[string]int64{
		"tokens_output": 4, "tokens_total": 4, "tokens_used": 4,
	}, boolPointer(true))
	assertAgentUsageAttributesAbsent(t, span, "tokens_input", "tokens_cached_input")
	assertAgentSpanCanariesAbsent(t, spans, []string{promptCanary, completion, apiKeyCanary, providerCanary})
	assertSuccessfulMinimalAgentTelemetry(t, fixture, spans, map[string]string{
		"prompt": promptCanary, "completion": completion, "API key": apiKeyCanary, "provider error": providerCanary,
	})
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
	assertSuccessfulMinimalAgentTelemetry(t, fixture, spans, map[string]string{
		"prompt": promptCanary, "completion": completion, "API key": apiKeyCanary, "provider error": providerCanary,
	})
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
	assertSuccessfulMinimalAgentTelemetry(t, fixture, spans, map[string]string{
		"first prompt": firstPrompt, "second prompt": secondPrompt,
		"first completion": firstCompletion, "second completion": secondCompletion,
		"API key": apiKeyCanary, "provider error": providerCanary,
	})
}

func assertSuccessfulMinimalAgentTelemetry(
	t *testing.T,
	fixture telemetryCorrelationFixture,
	spans []exportedSpan,
	canaries map[string]string,
) {
	t.Helper()
	audits := fixture.readAudits(t)
	tuple := tupleFromStartedAudit(t, audits)
	root := assertMinimalSpanCorrelation(t, spans, tuple, "agent.call")
	assertMinimalRootSpanOutcome(t, root, workflow.WorkflowOutcomeSuccess, codes.Unset)
	assertMinimalErrorClassificationAbsent(t, root)
	assertMinimalTelemetryProjection(t, spans, canaries)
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
	if !reflect.DeepEqual(wantRequests, fixture.requests) {
		t.Error("provider request counts mismatch")
	}
	for model, wantPrompt := range wantPrompts {
		if fixture.prompts[model] != wantPrompt {
			t.Error("provider prompt mismatch")
		}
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
	_, err := fixture.execute(t, "--format=json", "run", name, "--otel-profile=minimal")
	if err != nil {
		t.Fatal("agent usage workflow execution failed")
	}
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
	for _, canary := range canaries {
		for _, span := range spans {
			for _, value := range span.attributes {
				if strings.Contains(value, canary) {
					t.Error("agent span attribute value channel contains sensitive marker")
				}
			}
			for _, key := range agentSpanAttributeKeys(span) {
				if strings.Contains(key, canary) {
					t.Error("agent span attribute key channel contains sensitive marker")
				}
			}
			if strings.Contains(span.statusDescription, canary) {
				t.Error("agent span status description channel contains sensitive marker")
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
	failedRoot := assertMinimalSpanCorrelation(t, evidence.rootSpans, root, "shell.execute")
	assertMinimalRootSpanOutcome(t, failedRoot, workflow.WorkflowOutcomeFailure, codes.Error)
	assertMinimalErrorClassification(t, failedRoot, "EXECUTION.COMMAND.FAILED", "EXECUTION")
	succeededRoot := assertMinimalSpanCorrelation(t, evidence.resumeSpans, resumed, "shell.execute")
	assertMinimalRootSpanOutcome(t, succeededRoot, workflow.WorkflowOutcomeSuccess, codes.Unset)
	assertMinimalErrorClassificationAbsent(t, succeededRoot)
	assertHistoryCorrelation(t, evidence.history, root, resumed)
	assertProjectReferenceAcrossOutputs(t, projectReference, evidence.audits, evidence.plugins,
		append(evidence.rootSpans, evidence.resumeSpans...))

	diagnostics, err := readSignalDiagnosticArtifacts(fixture.auditPath, fixture.pluginLog)
	require.NoError(t, err)
	canaries := map[string]string{
		"argument":       "structured-outcome-input-canary",
		"command output": "structured-outcome-command-output-canary",
		"environment":    "structured-outcome-env-canary",
		"raw failure":    "structured-outcome-command-failure-canary",
	}
	assertMinimalTelemetryProjection(t, append(evidence.rootSpans, evidence.resumeSpans...), canaries)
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
	root := assertMinimalRootSpanCorrelation(t, spans, tuple)
	assertMinimalRootSpanOutcome(t, root, workflow.WorkflowOutcomeCancellation, codes.Unset)
	assertMinimalErrorClassificationAbsent(t, root)
	canaries := map[string]string{
		"argument": inputCanary, "environment": envCanary,
		"response": responseCanary, "raw error": errorCanary,
	}
	assertMinimalTelemetryProjection(t, spans, canaries)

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
	cmd := fixture.binaryCommand(ctx, binary, "run", "signal", "--input=payload="+inputCanary, "--otel-profile=minimal")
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
		t.Fatal("HTTP operation did not start before the signal deadline")
	}
	assert.True(t, inputCanary == <-operation.body, "HTTP operation body did not preserve the requested input")
	assert.True(t, envCanary == <-operation.header, "HTTP operation header did not preserve the requested environment value")
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	waitErr := cmd.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, waitErr, &exitErr, "SIGINT did not return an exit error")
	assert.Equal(t, 3, exitErr.ExitCode(), "SIGINT returned the wrong exit code")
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

func TestWorkflowRunUsesSelectedOTLPEndpointTransport(t *testing.T) {
	binary := buildTelemetryCorrelationAWF(t)
	tlsServer := newTelemetryTransportTLS(t)
	tlsCollector, tlsEndpoint := newTelemetryCollector(t, tlsServer.option)
	plaintextCollector, plaintextEndpoint := newTelemetryCollector(t)

	tests := []struct {
		name                string
		configuredEndpoint  string
		environmentEndpoint string
		certificatePath     string
		configureProject    bool
		winningCollector    *telemetryCollector
		losingCollector     *telemetryCollector
	}{
		{
			name:                "flag HTTPS overrides HTTP environment transport",
			configuredEndpoint:  "https://" + tlsEndpoint,
			environmentEndpoint: "http://" + plaintextEndpoint,
			certificatePath:     tlsServer.certificatePath,
			winningCollector:    tlsCollector,
			losingCollector:     plaintextCollector,
		},
		{
			name:                "project HTTPS overrides HTTP environment transport",
			configuredEndpoint:  "https://" + tlsEndpoint,
			environmentEndpoint: "http://" + plaintextEndpoint,
			certificatePath:     tlsServer.certificatePath,
			configureProject:    true,
			winningCollector:    tlsCollector,
			losingCollector:     plaintextCollector,
		},
		{
			name:                "flag HTTP overrides HTTPS environment transport",
			configuredEndpoint:  "http://" + plaintextEndpoint,
			environmentEndpoint: "https://" + tlsEndpoint,
			winningCollector:    plaintextCollector,
			losingCollector:     tlsCollector,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newCompiledTelemetryTransportFixture(t)
			if tt.configureProject {
				fixture.writeTelemetryConfig(t, tt.configuredEndpoint)
			} else {
				fixture.writeTelemetryConfig(t, "")
			}
			fixture.writeWorkflow(t, "telemetry-correlation", successfulCorrelationWorkflowSource())
			canary := "selected-transport-confidentiality-canary"
			environment := map[string]string{
				"AWF_TEST_CONFIDENTIALITY_CANARY":       canary,
				"OTEL_EXPORTER_OTLP_ENDPOINT":           tt.environmentEndpoint,
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    "",
				"OTEL_EXPORTER_OTLP_CERTIFICATE":        tt.certificatePath,
				"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE": "",
			}
			args := []string{"--format=json", "run", "telemetry-correlation"}
			if !tt.configureProject {
				args = append(args, "--otel-exporter="+tt.configuredEndpoint)
			}

			result := runCompiledTelemetryWorkflow(t, binary, fixture, tt.winningCollector, nil, environment, args...)
			assertNoTelemetryExport(t, tt.losingCollector)
			assertCompiledTelemetryArtifactsSafe(t, fixture, result, map[string]string{
				"confidentiality canary": canary,
				"project path":           fixture.projectDir,
				"storage path":           fixture.storageDir,
				"certificate path":       tt.certificatePath,
				"certificate material":   tlsServer.certificatePEM,
				"private key material":   tlsServer.privateKeyPEM,
			})
		})
	}
}

func TestWorkflowRunNormalizesRootOTLPEndpoints(t *testing.T) {
	binary := buildTelemetryCorrelationAWF(t)
	tests := []struct {
		name        string
		environment string
	}{
		{name: "generic endpoint root variants", environment: "OTEL_EXPORTER_OTLP_ENDPOINT"},
		{name: "traces endpoint root variants", environment: "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector, endpoint := newTelemetryCollector(t)
			for _, variant := range []struct {
				name   string
				suffix string
			}{
				{name: "without trailing slash"},
				{name: "with trailing slash", suffix: "/"},
			} {
				t.Run(variant.name, func(t *testing.T) {
					fixture := newCompiledTelemetryTransportFixture(t)
					fixture.writeTelemetryConfig(t, "")
					fixture.writeWorkflow(t, "telemetry-correlation", successfulCorrelationWorkflowSource())
					canary := "root-endpoint-confidentiality-canary"
					environment := map[string]string{
						"AWF_TEST_CONFIDENTIALITY_CANARY":       canary,
						"OTEL_EXPORTER_OTLP_ENDPOINT":           "",
						"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    "",
						"OTEL_EXPORTER_OTLP_CERTIFICATE":        "",
						"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE": "",
					}
					environment[tt.environment] = "http://" + endpoint + variant.suffix

					barrier := collector.blockWorkflowRunExportResponse(t)
					result := runCompiledTelemetryWorkflow(t, binary, fixture, collector, barrier, environment,
						"--format=json", "run", "telemetry-correlation")
					t.Logf("endpoint_source=%s slash_variant=%s command_elapsed=%s", tt.environment, variant.name, result.elapsed)
					assertCompiledTelemetryArtifactsSafe(t, fixture, result, map[string]string{
						"confidentiality canary": canary,
						"project path":           fixture.projectDir,
						"storage path":           fixture.storageDir,
					})
				})
			}
		})
	}
}

type telemetryTransportTLS struct {
	option          grpc.ServerOption
	certificatePath string
	certificatePEM  string
	privateKeyPEM   string
}

type compiledTelemetryRunResult struct {
	output     string
	spans      []exportedSpan
	elapsed    time.Duration
	workflowID string
	attemptID  string
}

type telemetryExportDrain struct {
	collector *telemetryCollector
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
	requests  []*collectorpb.ExportTraceServiceRequest
}

func startTelemetryExportDrain(collector *telemetryCollector) *telemetryExportDrain {
	drain := &telemetryExportDrain{
		collector: collector,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	go drain.run()
	return drain
}

func (d *telemetryExportDrain) run() {
	defer close(d.done)
	for {
		select {
		case request := <-d.collector.exports:
			d.requests = append(d.requests, request)
		case <-d.stop:
			for {
				select {
				case request := <-d.collector.exports:
					d.requests = append(d.requests, request)
				default:
					return
				}
			}
		}
	}
}

func (d *telemetryExportDrain) stopAndCollect() []*collectorpb.ExportTraceServiceRequest {
	d.stopOnce.Do(func() {
		close(d.stop)
	})
	<-d.done
	return d.requests
}

func newTelemetryTransportTLS(t *testing.T) telemetryTransportTLS {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	require.NoError(t, err)
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	directory := t.TempDir()
	certificatePath := filepath.Join(directory, "server-cert.pem")
	privateKeyPath := filepath.Join(directory, "server-key.pem")
	require.NoError(t, os.WriteFile(certificatePath, certificatePEM, 0o600))
	require.NoError(t, os.WriteFile(privateKeyPath, privateKeyPEM, 0o600))
	certificate, err := tls.LoadX509KeyPair(certificatePath, privateKeyPath)
	require.NoError(t, err)
	return telemetryTransportTLS{
		option: grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{certificate},
			MinVersion:   tls.VersionTLS12,
		})),
		certificatePath: certificatePath,
		certificatePEM:  string(certificatePEM),
		privateKeyPEM:   string(privateKeyPEM),
	}
}

func newCompiledTelemetryTransportFixture(t *testing.T) telemetryCorrelationFixture {
	t.Helper()
	root := t.TempDir()
	return newTelemetryRunFixture(t, root, filepath.Join(root, "audit.jsonl"))
}

func runCompiledTelemetryWorkflow(
	t *testing.T,
	binary string,
	fixture telemetryCorrelationFixture,
	collector *telemetryCollector,
	exportBarrier *telemetryExportBarrier,
	environment map[string]string,
	args ...string,
) compiledTelemetryRunResult {
	t.Helper()
	exportDrain := startTelemetryExportDrain(collector)
	defer exportDrain.stopAndCollect()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := fixture.binaryCommandWithEnvironment(ctx, binary, environment, args...)
	var outputBuffer bytes.Buffer
	command.Stdout = &outputBuffer
	command.Stderr = &outputBuffer
	startedAt := time.Now()
	require.NoError(t, command.Start())
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- command.Wait()
	}()
	if exportBarrier != nil {
		defer exportBarrier.releaseExport()
		exportContext, cancelExportWait := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelExportWait()
		select {
		case request := <-exportBarrier.received:
			rootSpanReceived := false
			for _, span := range decodeExportedSpans(request) {
				if span.name == "workflow.run" {
					rootSpanReceived = true
					break
				}
			}
			require.True(t, rootSpanReceived, "collector export before command return must contain workflow.run")
			select {
			case commandErr := <-commandDone:
				t.Fatalf("compiled telemetry workflow returned before collector received workflow.run: %T", commandErr)
			default:
			}
			exportBarrier.releaseExport()
		case commandErr := <-commandDone:
			t.Fatalf("compiled telemetry workflow returned before collector received workflow.run: %T", commandErr)
		case <-exportContext.Done():
			t.Fatal("timed out waiting for collector to receive workflow.run before command return")
		}
	}
	commandErr := <-commandDone
	elapsed := time.Since(startedAt)
	outputBytes := outputBuffer.Bytes()
	output := string(outputBytes)
	if commandErr != nil {
		t.Fatalf("compiled telemetry workflow failed: %T", commandErr)
	}
	require.NotNil(t, command.ProcessState)
	assert.Zero(t, command.ProcessState.ExitCode())

	checkpoint := fixture.loadOnlyCheckpoint(t)
	assert.Equal(t, workflow.StatusCompleted, checkpoint.Status)
	assert.Zero(t, checkpoint.ExitCode)
	var result struct {
		WorkflowID string `json:"workflow_id"`
		Status     string `json:"status"`
		Error      string `json:"error"`
		DurationMS *int64 `json:"duration_ms"`
	}
	require.NoError(t, json.Unmarshal(outputBytes, &result))
	assert.Equal(t, checkpoint.WorkflowID, result.WorkflowID)
	assert.Equal(t, "completed", result.Status)
	assert.Empty(t, result.Error)
	require.NotNil(t, result.DurationMS)
	assert.GreaterOrEqual(t, *result.DurationMS, int64(0))

	requests := exportDrain.stopAndCollect()
	spans := make([]exportedSpan, 0)
	for _, request := range requests {
		spans = append(spans, decodeExportedSpans(request)...)
	}
	require.NotEmpty(t, spans, "telemetry export was not flushed before command return")
	rootSpans := make([]exportedSpan, 0, 1)
	for _, span := range spans {
		if span.name == "workflow.run" {
			rootSpans = append(rootSpans, span)
		}
	}
	require.NotEmpty(t, rootSpans)
	for _, span := range rootSpans {
		assert.Equal(t, checkpoint.WorkflowID, span.attributes["workflow_id"])
		assert.Equal(t, checkpoint.HistoryRecordID, span.attributes["attempt_id"])
	}
	return compiledTelemetryRunResult{
		output: output, spans: spans, elapsed: elapsed,
		workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID,
	}
}

func assertNoTelemetryExport(t *testing.T, collector *telemetryCollector) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	for {
		select {
		case request := <-collector.exports:
			if len(decodeExportedSpans(request)) > 0 {
				t.Fatal("losing telemetry receiver received spans")
			}
		case <-ctx.Done():
			return
		}
	}
}

func assertCompiledTelemetryArtifactsSafe(
	t *testing.T,
	fixture telemetryCorrelationFixture,
	result compiledTelemetryRunResult,
	forbidden map[string]string,
) {
	t.Helper()
	channels := map[string]string{"command output": result.output, "exported spans": fmt.Sprint(result.spans)}
	if audit, err := os.ReadFile(fixture.auditPath); err == nil {
		channels["audit log"] = string(audit)
	} else {
		t.Error("failed to read telemetry audit log")
	}
	for label, value := range forbidden {
		if value == "" {
			continue
		}
		for channel, content := range channels {
			if strings.Contains(content, value) {
				t.Errorf("%s contains %s", channel, label)
			}
		}
	}
}

func TestCorrelationIdentifiersExcludeSensitiveValues(t *testing.T) {
	assertDecoderCoversEveryOTLPValueType(t)
	for index := range 5 {
		t.Run(fmt.Sprintf("isolated_root_%d", index+1), func(t *testing.T) {
			root := t.TempDir()
			fixture := newTelemetryCorrelationFixtureAt(t, root, filepath.Join(root, "audit.jsonl"))
			collector, endpoint := newTelemetryCollector(t)
			fixture.writeTelemetryConfig(t, endpoint)
			counter := filepath.Join(root, "attempt-counter")
			canaries := runConfidentialityWorkflow(t, fixture, counter, index)
			checkpoint := fixture.loadOnlyCheckpoint(t)
			history := fixture.readHistory(t, checkpoint.WorkflowID)
			plugins := fixture.readPluginEvents(t, 6)
			audits := fixture.readAudits(t)
			spans := receiveExportedSpans(t, collector)

			assertOpaqueIdentifiers(t, checkpoint, history, plugins, audits, spans, canaries)
			assertCorrelationOrdinalsAndCanaries(t, plugins, spans, canaries)
			assertMinimalTelemetryProjection(t, spans, canaries)
			tuple := tupleFromStartedAudit(t, audits)
			rootSpan := assertMinimalRootSpanCorrelation(t, spans, tuple)
			assertMinimalRootSpanOutcome(t, rootSpan, workflow.WorkflowOutcomeSuccess, codes.Unset)
			assertMinimalErrorClassificationAbsent(t, rootSpan)
		})
	}
}

func runConfidentialityWorkflow(
	t *testing.T,
	fixture telemetryCorrelationFixture,
	counter string,
	markerIndex int,
) map[string]string {
	t.Helper()
	suffix := fmt.Sprintf("-%d", markerIndex)
	ordinaryCanary := "argument-correlation-canary" + suffix
	credentialCanary := "api-key-correlation-canary" + suffix
	promptCanary := "prompt-correlation-canary" + suffix
	commandCanary := "command-text-correlation-canary" + suffix
	stdoutCanary := "completion-output-correlation-canary" + suffix
	stderrCanary := "raw-error-correlation-canary" + suffix
	accountCanary := "account-correlation-canary" + suffix
	canaries := map[string]string{
		"argument": ordinaryCanary, "API key": credentialCanary, "prompt": promptCanary,
		"command text": commandCanary, "completion/output": stdoutCanary,
		"raw error": stderrCanary, "account": accountCanary,
	}
	t.Setenv("API_KEY", credentialCanary)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "account.id="+accountCanary)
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
		"--otel-profile=minimal",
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

func newTelemetryRunFixture(t testing.TB, root, auditPath string) telemetryCorrelationFixture {
	t.Helper()
	projectDir := filepath.Join(root, "project")
	storageDir := filepath.Join(root, "storage")
	workflowsDir := filepath.Join(projectDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o700))
	return telemetryCorrelationFixture{
		projectDir:    projectDir,
		storageDir:    storageDir,
		configPath:    filepath.Join(projectDir, ".awf", "config.yaml"),
		auditPath:     auditPath,
		pluginLog:     filepath.Join(projectDir, ".awf", "logs", "event-logger.log"),
		workflowsDir:  workflowsDir,
		pluginsDir:    filepath.Join(root, "plugins"),
		xdgDataHome:   filepath.Join(root, "xdg-data"),
		xdgConfigHome: filepath.Join(root, "xdg-config"),
	}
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
	fixture := newTelemetryRunFixture(t, root, auditPath)

	originalDir, err := os.Getwd()
	require.NoError(t, err)
	defer func() { require.NoError(t, os.Chdir(originalDir)) }()
	// buildPlugin resolves example sources relative to tests/integration.
	require.NoError(t, os.Chdir(filepath.Dir(originalDir)))
	buildPlugin(t, fixture.pluginsDir, "awf-plugin-event-logger", "awf-plugin-event-logger")
	manifest, err := os.ReadFile(filepath.Join("..", "..", "examples", "plugins", "awf-plugin-event-logger", "plugin.yaml"))
	require.NoError(t, err)
	manifestSource := string(manifest)
	explicitWorkflowSubscriptions := "    - \"workflow.started\"\n    - \"workflow.completed\"\n    - \"workflow.failed\"\n"
	manifestSource = strings.Replace(manifestSource, "    - \"workflow.*\"\n", explicitWorkflowSubscriptions, 1)
	require.NotContains(t, manifestSource, "workflow.*")
	require.Contains(t, manifestSource, "step.*")
	manifestPath := filepath.Join(fixture.pluginsDir, "awf-plugin-event-logger", "plugin.yaml")
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifestSource), 0o600)) //nolint:gosec // G703: fixed plugin path under t.TempDir().
	pluginState := pluginmgr.NewJSONPluginStateStore(pluginmgr.PluginStateDirectory(fixture.storageDir))
	require.NoError(t, pluginState.SetEnabled(context.Background(), "event-logger", true))
	require.NoError(t, pluginState.Save(context.Background()))
	return fixture
}

func (f telemetryCorrelationFixture) writeTelemetryConfig(t testing.TB, endpoint string) {
	t.Helper()
	f.writeTelemetryConfigWithOptionalProjectReference(t, endpoint, nil)
}

func (f telemetryCorrelationFixture) writeTelemetryConfigWithProjectReference(
	t testing.TB,
	endpoint string,
	projectReference string,
) {
	t.Helper()
	f.writeTelemetryConfigWithOptionalProjectReference(t, endpoint, &projectReference)
}

func (f telemetryCorrelationFixture) writeTelemetryConfigWithOptionalProjectReference(
	t testing.TB,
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

func (f telemetryCorrelationFixture) writeWorkflow(t testing.TB, name, source string) {
	t.Helper()
	path := filepath.Join(f.projectDir, ".awf", "workflows", name+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
}

func (f telemetryCorrelationFixture) execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	run, cleanup := f.prepareTelemetryRun(t, args...)
	defer cleanup()
	return run()
}

func (f telemetryCorrelationFixture) prepareTelemetryRun(
	t testing.TB,
	args ...string,
) (run func() (string, error), cleanup func()) {
	t.Helper()
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(f.projectDir))

	environment := map[string]string{
		"XDG_DATA_HOME":                      f.xdgDataHome,
		"XDG_CONFIG_HOME":                    f.xdgConfigHome,
		"AWF_CONFIG_PATH":                    f.configPath,
		"AWF_WORKFLOWS_PATH":                 f.workflowsDir,
		"AWF_PLUGINS_PATH":                   f.pluginsDir,
		"AWF_AUDIT_LOG":                      f.auditPath,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "",
		"OTEL_EXPORTER_OTLP_ENDPOINT":        "",
		"OTEL_SERVICE_NAME":                  "",
	}
	type priorEnvironment struct {
		value string
		set   bool
	}
	previous := make(map[string]priorEnvironment, len(environment))
	for key, value := range environment {
		prior, set := os.LookupEnv(key)
		previous[key] = priorEnvironment{value: prior, set: set}
		require.NoError(t, os.Setenv(key, value))
	}

	cmd := cli.NewRootCommand()
	var output strings.Builder
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(append([]string{"--storage", f.storageDir, "--no-color"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	var once sync.Once
	var executeErr error
	run = func() (string, error) {
		once.Do(func() { executeErr = cmd.ExecuteContext(ctx) })
		return output.String(), executeErr
	}
	cleanup = func() {
		cancel()
		for key, prior := range previous {
			if prior.set {
				require.NoError(t, os.Setenv(key, prior.value))
			} else {
				require.NoError(t, os.Unsetenv(key))
			}
		}
		require.NoError(t, os.Chdir(originalDir))
	}
	return run, cleanup
}

func (f telemetryCorrelationFixture) binaryCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	return f.binaryCommandWithEnvironment(ctx, binary, nil, args...)
}

func (f telemetryCorrelationFixture) binaryCommandWithEnvironment(
	ctx context.Context,
	binary string,
	environmentOverrides map[string]string,
	args ...string,
) *exec.Cmd {
	commandArgs := append([]string{"--storage", f.storageDir, "--no-color"}, args...)
	command := exec.CommandContext(ctx, binary, commandArgs...) //nolint:gosec // Binary and arguments are test-owned values.
	command.Dir = f.projectDir
	replacements := map[string]string{
		"XDG_DATA_HOME":                         f.xdgDataHome,
		"XDG_CONFIG_HOME":                       f.xdgConfigHome,
		"AWF_CONFIG_PATH":                       f.configPath,
		"AWF_WORKFLOWS_PATH":                    f.workflowsDir,
		"AWF_PLUGINS_PATH":                      f.pluginsDir,
		"AWF_AUDIT_LOG":                         f.auditPath,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":    "",
		"OTEL_EXPORTER_OTLP_ENDPOINT":           "",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE": "",
		"OTEL_EXPORTER_OTLP_CERTIFICATE":        "",
		"OTEL_SERVICE_NAME":                     "",
	}
	for key, value := range environmentOverrides {
		replacements[key] = value
	}
	command.Env = replaceEnvironment(os.Environ(), replacements)
	return command
}

func replaceEnvironment(environment []string, replacements map[string]string) []string {
	result := make([]string, 0, len(environment)+len(replacements))
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		if _, replace := replacements[key]; !replace {
			result = append(result, entry)
		}
	}
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		result = append(result, key+"="+replacements[key])
	}
	return result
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
		"--input=sensitive=structured-outcome-input-canary", "--otel-profile=minimal")
	runCommand.Env = append(runCommand.Env, "STRUCTURED_OUTCOME_SECRET=structured-outcome-env-canary")
	runOutput, runErr := runCommand.CombinedOutput()
	var runExitErr *exec.ExitError
	require.ErrorAs(t, runErr, &runExitErr, "intentional command failure did not return an exit error")
	require.Equal(t, 3, runExitErr.ExitCode(), "intentional command failure returned the wrong exit code")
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
		"--input=sensitive=structured-outcome-input-canary", "--otel-profile=minimal")
	resumeCommand.Env = append(resumeCommand.Env, "STRUCTURED_OUTCOME_SECRET=structured-outcome-env-canary")
	resumeOutput, resumeErr := resumeCommand.CombinedOutput()
	if resumeErr != nil {
		t.Fatal("resumed command failed")
	}
	require.Equal(t, 0, resumeCommand.ProcessState.ExitCode(), "resumed command returned the wrong exit code")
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

func receiveExportedSpans(t testing.TB, collector *telemetryCollector) []exportedSpan {
	t.Helper()
	var request *collectorpb.ExportTraceServiceRequest
	select {
	case request = <-collector.exports:
	case <-time.After(2 * time.Second):
		t.Fatal("telemetry export was not flushed before command return")
	}
	spans := decodeExportedSpans(request)
	require.NotEmpty(t, spans)
	return spans
}

func decodeExportedSpans(request *collectorpb.ExportTraceServiceRequest) []exportedSpan {
	var spans []exportedSpan
	for _, resource := range request.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, span := range scope.Spans {
				attributes := make(map[string]string, len(span.Attributes))
				integerAttributes := make(map[string]int64, len(span.Attributes))
				booleanAttributes := make(map[string]bool, len(span.Attributes))
				for _, attribute := range span.Attributes {
					value := decodeExportedValue(attribute.Value)
					switch value.typeName {
					case "string":
						attributes[attribute.Key] = value.stringValue
					case "int":
						integerAttributes[attribute.Key] = value.intValue
					case "bool":
						booleanAttributes[attribute.Key] = value.boolValue
					}
				}
				events := make([]exportedSpanEvent, 0, len(span.Events))
				for _, event := range span.Events {
					events = append(events, exportedSpanEvent{
						name: event.Name, attributes: decodeExportedKeyValues(event.Attributes),
					})
				}
				spans = append(spans, exportedSpan{
					resource: exportedResource{attributes: decodeExportedKeyValues(resource.GetResource().GetAttributes())},
					scope: exportedScope{
						name: scope.GetScope().GetName(), version: scope.GetScope().GetVersion(),
						attributes: decodeExportedKeyValues(scope.GetScope().GetAttributes()),
					},
					name: span.Name, attributeValues: decodeExportedKeyValues(span.Attributes),
					attributes: attributes, integerAttributes: integerAttributes,
					booleanAttributes: booleanAttributes,
					statusCode:        otelStatusCode(span.Status), statusDescription: span.GetStatus().GetMessage(),
					duration: time.Duration(span.EndTimeUnixNano - span.StartTimeUnixNano), events: events,
					traceID: span.TraceId, spanID: span.SpanId, parentSpanID: span.ParentSpanId,
				})
			}
		}
	}
	return spans
}

func decodeExportedValue(value *commonpb.AnyValue) exportedValue {
	if value == nil {
		return exportedValue{typeName: "unset"}
	}
	switch typed := value.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return exportedValue{typeName: "string", stringValue: typed.StringValue}
	case *commonpb.AnyValue_BoolValue:
		return exportedValue{typeName: "bool", boolValue: typed.BoolValue}
	case *commonpb.AnyValue_IntValue:
		return exportedValue{typeName: "int", intValue: typed.IntValue}
	case *commonpb.AnyValue_DoubleValue:
		return exportedValue{typeName: "double", doubleValue: typed.DoubleValue}
	case *commonpb.AnyValue_BytesValue:
		return exportedValue{typeName: "bytes", bytesValue: append([]byte(nil), typed.BytesValue...)}
	case *commonpb.AnyValue_ArrayValue:
		values := make([]exportedValue, 0, len(typed.ArrayValue.GetValues()))
		for _, item := range typed.ArrayValue.GetValues() {
			values = append(values, decodeExportedValue(item))
		}
		return exportedValue{typeName: "array", arrayValue: values}
	case *commonpb.AnyValue_KvlistValue:
		return exportedValue{
			typeName: "key_value_list", keyValueList: decodeExportedKeyValues(typed.KvlistValue.GetValues()),
		}
	default:
		return exportedValue{typeName: "unset"}
	}
}

func decodeExportedKeyValues(values []*commonpb.KeyValue) []exportedKeyValue {
	decoded := make([]exportedKeyValue, 0, len(values))
	for _, value := range values {
		decoded = append(decoded, exportedKeyValue{key: value.GetKey(), value: decodeExportedValue(value.GetValue())})
	}
	return decoded
}

func assertDecoderCoversEveryOTLPValueType(t *testing.T) {
	t.Helper()
	resourceValues := syntheticOTLPValues("resource")
	scopeValues := syntheticOTLPValues("scope")
	spanValues := syntheticOTLPValues("span")
	eventValues := syntheticOTLPValues("event")
	request := &collectorpb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: resourceValues},
		ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: "decoder-scope", Attributes: scopeValues},
			Spans: []*tracepb.Span{{
				Name: "decoder-span", Attributes: spanValues,
				StartTimeUnixNano: 1, EndTimeUnixNano: 2,
				Events: []*tracepb.Span_Event{{Name: "decoder-event", Attributes: eventValues}},
			}},
		}},
	}}}
	spans := decodeExportedSpans(request)
	if len(spans) != 1 {
		t.Fatal("OTLP decoder span count mismatch")
	}
	assertDecodedValueTypes(t, "resource", spans[0].resource.attributes)
	assertDecodedValueTypes(t, "scope", spans[0].scope.attributes)
	assertDecodedValueTypes(t, "span", spans[0].attributeValues)
	if len(spans[0].events) != 1 {
		t.Fatal("OTLP decoder event count mismatch")
	}
	assertDecodedValueTypes(t, "event", spans[0].events[0].attributes)
}

func syntheticOTLPValues(prefix string) []*commonpb.KeyValue {
	stringValue := func(value string) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}
	}
	return []*commonpb.KeyValue{
		{Key: prefix + ".string", Value: stringValue(prefix + "-string")},
		{Key: prefix + ".bool", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}},
		{Key: prefix + ".int", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 7}}},
		{Key: prefix + ".double", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 1.5}}},
		{Key: prefix + ".bytes", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte(prefix + "-bytes")}}},
		{Key: prefix + ".array", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{
			Values: []*commonpb.AnyValue{stringValue(prefix + "-array")},
		}}}},
		{Key: prefix + ".key_value_list", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{
			Values: []*commonpb.KeyValue{{Key: "nested", Value: stringValue(prefix + "-nested")}},
		}}}},
	}
}

func assertDecodedValueTypes(t *testing.T, channel string, values []exportedKeyValue) {
	t.Helper()
	if len(values) != 7 {
		t.Fatalf("OTLP decoder %s value count mismatch", channel)
	}
	want := map[string]bool{
		"string": true, "bool": true, "int": true, "double": true,
		"bytes": true, "array": true, "key_value_list": true,
	}
	for _, value := range values {
		if !want[value.value.typeName] {
			t.Fatalf("OTLP decoder %s value type mismatch", channel)
		}
		delete(want, value.value.typeName)
	}
	if len(want) != 0 {
		t.Fatalf("OTLP decoder %s value type coverage incomplete", channel)
	}
}

func assertMinimalTelemetryProjection(t *testing.T, spans []exportedSpan, canaries map[string]string) {
	t.Helper()
	allowedNames := map[string]bool{
		"workflow.run": true, "parallel": true, "loop.for_each": true, "loop.while": true,
		"shell.execute": true, "plugin.rpc": true, "agent.call": true,
	}
	allowedStrings := map[string]bool{
		"workflow_id": true, "attempt_id": true, "parent_attempt_id": true,
		"project_reference": true, "workflow.outcome": true, "step_occurrence_id": true,
		"error.code": true, "error.category": true, "step.name": true, "provider": true, "model": true,
	}
	allowedInts := map[string]bool{
		"workflow_attempt": true, "attempt_ordinal": true, "exit_code": true,
		"tokens_input": true, "tokens_output": true, "tokens_cached_input": true,
		"tokens_total": true, "tokens_used": true,
	}
	for _, span := range spans {
		if !allowedNames[span.name] {
			t.Error("minimal telemetry retained an unsupported span name")
		}
		if span.attributes["workflow_id"] == "" || span.attributes["attempt_id"] == "" {
			t.Error("minimal telemetry omitted span correlation")
		}
		if span.duration < 0 {
			t.Error("minimal telemetry retained a negative span duration")
		}
		if len(span.resource.attributes) != 1 || span.resource.attributes[0].key != "service.name" ||
			span.resource.attributes[0].value.typeName != "string" ||
			span.resource.attributes[0].value.stringValue != "awf" {
			t.Error("minimal telemetry resource projection mismatch")
		}
		if span.scope.name != "awf" || span.scope.version != "" || len(span.scope.attributes) != 0 {
			t.Error("minimal telemetry scope projection mismatch")
		}
		if len(span.events) != 0 {
			t.Error("minimal telemetry retained span events")
		}
		if span.statusDescription != "" {
			t.Error("minimal telemetry retained a status description")
		}
		wantStatus := codes.Unset
		failureRoot := span.name == "workflow.run" &&
			span.attributes["workflow.outcome"] == string(workflow.WorkflowOutcomeFailure)
		if failureRoot {
			wantStatus = codes.Error
		}
		if span.statusCode != wantStatus {
			t.Error("minimal telemetry span status projection mismatch")
		}
		if failureRoot {
			if span.attributes["error.code"] != "EXECUTION.COMMAND.FAILED" ||
				span.attributes["error.category"] != "EXECUTION" {
				t.Error("minimal telemetry failure classification mismatch")
			}
		} else {
			if _, found := span.attributes["error.code"]; found {
				t.Error("minimal telemetry retained an unexpected error code")
			}
			if _, found := span.attributes["error.category"]; found {
				t.Error("minimal telemetry retained an unexpected error category")
			}
		}
		for _, attribute := range span.attributeValues {
			allowed := allowedStrings[attribute.key] && attribute.value.typeName == "string" ||
				allowedInts[attribute.key] && attribute.value.typeName == "int" ||
				attribute.key == "tokens_estimated" && attribute.value.typeName == "bool"
			if !allowed {
				t.Error("minimal telemetry retained an unsupported span attribute")
			}
		}
		assertExportedChannelExcludesCanaries(t, "resource", span.resource.attributes, canaries)
		assertExportedChannelExcludesCanaries(t, "scope", span.scope.attributes, canaries)
		assertExportedChannelExcludesCanaries(t, "span", span.attributeValues, canaries)
		assertTextExcludesCanaries(t, "span name", span.name, canaries)
		assertTextExcludesCanaries(t, "scope name", span.scope.name, canaries)
		assertTextExcludesCanaries(t, "scope version", span.scope.version, canaries)
		assertTextExcludesCanaries(t, "status description", span.statusDescription, canaries)
		for _, event := range span.events {
			assertTextExcludesCanaries(t, "event name", event.name, canaries)
			assertExportedChannelExcludesCanaries(t, "event", event.attributes, canaries)
		}
	}
}

func assertExportedChannelExcludesCanaries(
	t *testing.T,
	channel string,
	values []exportedKeyValue,
	canaries map[string]string,
) {
	t.Helper()
	for _, value := range values {
		assertTextExcludesCanaries(t, channel+" attribute key", value.key, canaries)
		assertExportedValueExcludesCanaries(t, channel, value.value, canaries)
	}
}

func assertExportedValueExcludesCanaries(
	t *testing.T,
	channel string,
	value exportedValue,
	canaries map[string]string,
) {
	t.Helper()
	assertTextExcludesCanaries(t, channel+" "+value.typeName+" value", value.stringValue, canaries)
	assertTextExcludesCanaries(t, channel+" "+value.typeName+" value", string(value.bytesValue), canaries)
	for _, item := range value.arrayValue {
		assertExportedValueExcludesCanaries(t, channel, item, canaries)
	}
	assertExportedChannelExcludesCanaries(t, channel, value.keyValueList, canaries)
}

func assertTextExcludesCanaries(t *testing.T, label, value string, canaries map[string]string) {
	t.Helper()
	for _, canary := range canaries {
		if strings.Contains(value, canary) {
			t.Errorf("%s contains a sensitive marker", label)
		}
	}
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

func assertMinimalRootSpanOutcome(
	t *testing.T,
	root exportedSpan,
	wantOutcome workflow.WorkflowOutcome,
	wantCode codes.Code,
) {
	t.Helper()
	if root.attributes["workflow.outcome"] != string(wantOutcome) {
		t.Error("minimal telemetry workflow outcome mismatch")
	}
	if root.statusCode != wantCode {
		t.Error("minimal telemetry root status code mismatch")
	}
	if root.statusDescription != "" {
		t.Error("minimal telemetry retained a root status description")
	}
}

func assertMinimalErrorClassification(
	t *testing.T,
	root exportedSpan,
	wantCode string,
	wantCategory string,
) {
	t.Helper()
	if root.attributes["error.code"] != wantCode {
		t.Error("minimal telemetry error code mismatch")
	}
	if root.attributes["error.category"] != wantCategory {
		t.Error("minimal telemetry error category mismatch")
	}
}

func assertMinimalErrorClassificationAbsent(t *testing.T, root exportedSpan) {
	t.Helper()
	if _, found := root.attributes["error.code"]; found {
		t.Error("minimal telemetry retained an unexpected error code")
	}
	if _, found := root.attributes["error.category"]; found {
		t.Error("minimal telemetry retained an unexpected error category")
	}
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

func assertMinimalRootSpanCorrelation(t *testing.T, spans []exportedSpan, tuple correlationTuple) exportedSpan {
	t.Helper()
	var roots []exportedSpan
	for _, span := range spans {
		if span.name == "workflow.run" {
			roots = append(roots, span)
		}
	}
	if len(roots) != 1 {
		t.Fatal("minimal telemetry workflow root count mismatch")
	}
	if roots[0].attributes["workflow_id"] != tuple.workflowID {
		t.Error("minimal telemetry workflow correlation mismatch")
	}
	if roots[0].attributes["attempt_id"] != tuple.attemptID {
		t.Error("minimal telemetry attempt correlation mismatch")
	}
	if _, found := roots[0].attributes["execution_id"]; found {
		t.Error("minimal telemetry retained an unsupported execution identifier")
	}
	return roots[0]
}

func assertMinimalSpanCorrelation(
	t *testing.T,
	spans []exportedSpan,
	tuple correlationTuple,
	requiredSpan string,
) exportedSpan {
	t.Helper()
	seenRequired := false
	for _, span := range spans {
		if span.attributes["workflow_id"] != tuple.workflowID {
			t.Error("minimal telemetry span workflow correlation mismatch")
		}
		if span.attributes["attempt_id"] != tuple.attemptID {
			t.Error("minimal telemetry span attempt correlation mismatch")
		}
		if tuple.parentAttemptID == "" {
			if _, found := span.attributes["parent_attempt_id"]; found {
				t.Error("minimal telemetry retained an unexpected parent attempt")
			}
		} else if span.attributes["parent_attempt_id"] != tuple.parentAttemptID {
			t.Error("minimal telemetry parent attempt correlation mismatch")
		}
		if span.name == requiredSpan {
			seenRequired = true
		}
	}
	if !seenRequired {
		t.Fatal("minimal telemetry required child span is absent")
	}
	return assertMinimalRootSpanCorrelation(t, spans, tuple)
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
	if strings.Contains(content, canary) {
		t.Errorf("%s contains a confidentiality canary", channel)
	}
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
