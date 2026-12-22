package application_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentCallTelemetryAttributesStepModelAndMeasuredTokenUsage(t *testing.T) {
	zero := 0
	ordinaryInput, ordinaryOutput, ordinaryCached, ordinaryTotal := 10, 5, 2, 15
	fullOutput, fullTotal := 8, 8
	tests := []struct {
		name         string
		path         agentCallPath
		result       *workflow.AgentResult
		convResult   *workflow.ConversationResult
		outputFormat workflow.OutputFormat
		wantErr      string
		want         map[string]any
	}{
		{
			name: "ordinary measured usage prefers effective result model",
			path: agentCallOrdinary,
			result: &workflow.AgentResult{
				Provider: "resolved-provider", Model: "effective-ordinary-model", Output: "completion-canary",
				Tokens: 999,
				Usage: workflow.TokenUsage{
					Input: &ordinaryInput, Output: &ordinaryOutput, CachedInput: &ordinaryCached, Total: &ordinaryTotal,
				},
			},
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "effective-ordinary-model",
				"tokens_input": 10, "tokens_output": 5, "tokens_cached_input": 2,
				"tokens_total": 15, "tokens_used": 15, "tokens_estimated": false,
			},
		},
		{
			name: "resumable estimated usage preserves explicit zero",
			path: agentCallResumable,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "effective-resumable-model", Output: "completion-canary",
				TokensTotal: 777,
				Usage:       workflow.TokenUsage{Input: &zero, Total: &zero, Estimated: true},
			},
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "effective-resumable-model",
				"tokens_input": 0, "tokens_total": 0, "tokens_used": 0, "tokens_estimated": true,
			},
		},
		{
			name: "full conversation projects the returned turn usage",
			path: agentCallFullConversation,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "effective-conversation-model", Output: "completion-canary",
				TokensTotal: 888,
				Usage:       workflow.TokenUsage{Output: &fullOutput, Total: &fullTotal},
			},
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "effective-conversation-model",
				"tokens_output": 8, "tokens_total": 8, "tokens_used": 8, "tokens_estimated": false,
			},
		},
		{
			name:         "ordinary projects result before malformed output format fails",
			path:         agentCallOrdinary,
			outputFormat: workflow.OutputFormatJSON,
			result: &workflow.AgentResult{
				Provider: "resolved-provider", Model: "format-ordinary-model", Output: "not-json",
				Usage: workflow.TokenUsage{Total: &ordinaryTotal},
			},
			wantErr: "output format processing",
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "format-ordinary-model",
				"tokens_total": 15, "tokens_used": 15, "tokens_estimated": false,
			},
		},
		{
			name:         "resumable projects result before malformed output format fails",
			path:         agentCallResumable,
			outputFormat: workflow.OutputFormatJSON,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "format-resumable-model", Output: "not-json",
				Usage: workflow.TokenUsage{Total: &ordinaryTotal},
			},
			wantErr: "output format processing",
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "format-resumable-model",
				"tokens_total": 15, "tokens_used": 15, "tokens_estimated": false,
			},
		},
		{
			name:         "full conversation projects result before malformed output format fails",
			path:         agentCallFullConversation,
			outputFormat: workflow.OutputFormatJSON,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "format-conversation-model", Output: "not-json",
				Usage: workflow.TokenUsage{Total: &fullTotal},
			},
			wantErr: "output format processing",
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "format-conversation-model",
				"tokens_total": 8, "tokens_used": 8, "tokens_estimated": false,
			},
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			span, logs, err := runAgentCallTelemetryScenario(t, agentCallTelemetryScenario{
				path: tt.path, result: tt.result, conversationResult: tt.convResult, outputFormat: tt.outputFormat,
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			attrs, recordedErrors, errorStatusCalls, endCount := span.snapshot()
			assert.Equal(t, tt.want, telemetryAttributes(attrs))
			assert.Equal(t, 1, endCount)
			assert.Empty(t, recordedErrors, "result projection must not take over error recording")
			assert.Zero(t, errorStatusCalls, "result projection must not take over span status")
			assertAgentTelemetryAllowedAndConfidential(t, attrs)
			assertNoUsageProjectionLog(t, logs)
		})
	}
}

func TestAgentCallTelemetryOmitsUnavailableTokenUsage(t *testing.T) {
	providerErr := errors.New("provider-error-canary")
	partialInput, partialCached := 4, 3
	tests := []struct {
		name       string
		path       agentCallPath
		result     *workflow.AgentResult
		convResult *workflow.ConversationResult
		resultErr  error
		wantErr    string
		unresolved bool
		want       map[string]any
	}{
		{
			name: "ordinary result without usage omits all token attributes",
			path: agentCallOrdinary,
			result: &workflow.AgentResult{
				Provider: "resolved-provider", Model: "effective-model", Output: "completion-canary",
			},
			want: map[string]any{"step.name": "ask", "provider": "resolved-provider", "model": "effective-model"},
		},
		{
			name: "resumable partial result failure emits only known input",
			path: agentCallResumable,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "partial-resumable-model", Output: "completion-canary",
				Usage: workflow.TokenUsage{Input: &partialInput, Estimated: true},
			},
			resultErr: providerErr,
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "partial-resumable-model",
				"tokens_input": 4, "tokens_estimated": true,
			},
		},
		{
			name: "full conversation partial result failure emits only known cached input",
			path: agentCallFullConversation,
			convResult: &workflow.ConversationResult{
				Provider: "resolved-provider", Model: "partial-conversation-model", Output: "completion-canary",
				Usage: workflow.TokenUsage{CachedInput: &partialCached},
			},
			resultErr: providerErr,
			want: map[string]any{
				"step.name": "ask", "provider": "resolved-provider", "model": "partial-conversation-model",
				"tokens_cached_input": 3, "tokens_estimated": false,
			},
		},
		{
			name:      "ordinary no-result failure fabricates no result attributes",
			path:      agentCallOrdinary,
			resultErr: providerErr,
			want:      map[string]any{"step.name": "ask", "provider": "resolved-provider"},
		},
		{
			name:      "full conversation no-result failure still identifies the invoked provider",
			path:      agentCallFullConversation,
			resultErr: providerErr,
			want:      map[string]any{"step.name": "ask", "provider": "resolved-provider"},
		},
		{
			name:       "unresolved provider failure retains step identity without fabricating provider",
			path:       agentCallOrdinary,
			unresolved: true,
			wantErr:    "provider not found: unresolved-provider",
			want:       map[string]any{"step.name": "ask"},
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			span, logs, err := runAgentCallTelemetryScenario(t, agentCallTelemetryScenario{
				path: tt.path, result: tt.result, conversationResult: tt.convResult, resultErr: tt.resultErr,
				unresolvedProvider: tt.unresolved,
			})
			switch {
			case tt.resultErr != nil:
				require.ErrorIs(t, err, tt.resultErr)
			case tt.wantErr != "":
				require.ErrorContains(t, err, tt.wantErr)
			default:
				require.NoError(t, err)
			}
			attrs, recordedErrors, errorStatusCalls, endCount := span.snapshot()
			assert.Equal(t, tt.want, telemetryAttributes(attrs))
			assert.Equal(t, 1, endCount)
			assert.Empty(t, recordedErrors, "result projection must not take over error recording")
			assert.Zero(t, errorStatusCalls, "result projection must not take over span status")
			assertAgentTelemetryAllowedAndConfidential(t, attrs)
			assertNoUsageProjectionLog(t, logs)
		})
	}
}

type agentCallPath int

const (
	agentCallOrdinary agentCallPath = iota
	agentCallResumable
	agentCallFullConversation
)

type agentCallTelemetryScenario struct {
	path               agentCallPath
	result             *workflow.AgentResult
	conversationResult *workflow.ConversationResult
	resultErr          error
	outputFormat       workflow.OutputFormat
	unresolvedProvider bool
}

func runAgentCallTelemetryScenario(
	t *testing.T,
	scenario agentCallTelemetryScenario,
) (*agentCallRecordingSpan, []testmocks.LogMessage, error) {
	t.Helper()

	provider := testmocks.NewMockAgentProvider("resolved-provider")
	provider.SetExecuteFunc(func(context.Context, string, map[string]any, io.Writer, io.Writer) (*workflow.AgentResult, error) {
		return scenario.result, scenario.resultErr
	})
	provider.SetConversationFunc(func(context.Context, *workflow.ConversationState, string, map[string]any, io.Writer, io.Writer) (*workflow.ConversationResult, error) {
		return scenario.conversationResult, scenario.resultErr
	})
	registry := &aliasAgentRegistry{provider: provider, unresolved: scenario.unresolvedProvider}

	conversation := (*workflow.ConversationConfig)(nil)
	mode := ""
	if scenario.path == agentCallResumable {
		conversation = &workflow.ConversationConfig{}
	}
	if scenario.path == agentCallFullConversation {
		conversation = &workflow.ConversationConfig{}
		mode = "conversation"
	}
	wf := &workflow.Workflow{
		Name: "agent-telemetry", Initial: "ask",
		Steps: map[string]*workflow.Step{
			"ask": {
				Name: "ask", Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider: "provider-alias", Mode: mode, Conversation: conversation, OutputFormat: scenario.outputFormat,
					Prompt: "prompt-canary", Options: map[string]any{
						"model": "requested-model-must-not-win", "api_key": "api-key-canary",
					},
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	svc, mocks := NewTestHarness(t).WithWorkflow("agent-telemetry", wf).Build()
	tracer := newAgentCallRecordingTracer()
	svc.SetTracer(tracer)
	svc.SetAgentRegistry(registry)
	if scenario.path == agentCallFullConversation {
		svc.SetConversationManager(&agentCallConversationExecutor{result: scenario.conversationResult, err: scenario.resultErr})
	}

	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "agent-telemetry-run")
	span := tracer.singleAgentCallSpan(t)
	return span, mocks.Logger.GetMessages(), err
}

type aliasAgentRegistry struct {
	provider   ports.AgentProvider
	unresolved bool
}

func (r *aliasAgentRegistry) Register(provider ports.AgentProvider) error {
	r.provider = provider
	return nil
}

func (r *aliasAgentRegistry) Get(name string) (ports.AgentProvider, error) {
	if name != "resolved-provider" || r.provider == nil {
		return nil, fmt.Errorf("provider not found: %s", name)
	}
	return r.provider, nil
}

func (r *aliasAgentRegistry) List() []string { return []string{"resolved-provider"} }
func (r *aliasAgentRegistry) Has(name string) bool {
	return name == "resolved-provider" && r.provider != nil
}

func (r *aliasAgentRegistry) ResolveAlias(name string) (string, map[string]any) {
	if name == "provider-alias" {
		if r.unresolved {
			return "unresolved-provider", nil
		}
		return "resolved-provider", nil
	}
	return name, nil
}

type agentCallConversationExecutor struct {
	result *workflow.ConversationResult
	err    error
}

func (e *agentCallConversationExecutor) ExecuteConversation(
	context.Context,
	*workflow.Step,
	*workflow.ConversationConfig,
	*workflow.ExecutionContext,
	application.ContextBuilderFunc,
	string,
	io.Writer,
	io.Writer,
) (*workflow.ConversationResult, error) {
	return e.result, e.err
}

type agentCallRecordingSpan struct {
	mu          sync.Mutex
	attributes  map[string]any
	errors      []error
	errorStatus int
	endCount    int
}

func newAgentCallRecordingSpan() *agentCallRecordingSpan {
	return &agentCallRecordingSpan{attributes: make(map[string]any)}
}

func (s *agentCallRecordingSpan) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endCount++
}

func (s *agentCallRecordingSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attributes[key] = value
}

func (s *agentCallRecordingSpan) RecordError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, err)
}

func (s *agentCallRecordingSpan) SetErrorStatus() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errorStatus++
}

func (*agentCallRecordingSpan) AddEvent(string) {}

func (s *agentCallRecordingSpan) snapshot() (map[string]any, []error, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	attrs := make(map[string]any, len(s.attributes))
	for key, value := range s.attributes {
		attrs[key] = value
	}
	return attrs, append([]error(nil), s.errors...), s.errorStatus, s.endCount
}

type agentCallRecordingTracer struct {
	mu    sync.Mutex
	spans []*agentCallRecordingSpan
}

func newAgentCallRecordingTracer() *agentCallRecordingTracer { return &agentCallRecordingTracer{} }

func (t *agentCallRecordingTracer) Start(ctx context.Context, name string) (context.Context, ports.Span) {
	span := newAgentCallRecordingSpan()
	if name == "agent.call" {
		t.mu.Lock()
		t.spans = append(t.spans, span)
		t.mu.Unlock()
	}
	return ctx, span
}

func (t *agentCallRecordingTracer) singleAgentCallSpan(testingT *testing.T) *agentCallRecordingSpan {
	testingT.Helper()
	t.mu.Lock()
	defer t.mu.Unlock()
	require.Len(testingT, t.spans, 1)
	return t.spans[0]
}

func telemetryAttributes(attrs map[string]any) map[string]any {
	telemetry := make(map[string]any)
	for key, value := range attrs {
		switch key {
		case "step.name", "provider", "model", "tokens_input", "tokens_output", "tokens_cached_input", "tokens_total", "tokens_estimated", "tokens_used":
			telemetry[key] = value
		}
	}
	return telemetry
}

var agentCallAllowedKeys = map[string]struct{}{
	"workflow_id": {}, "attempt_id": {}, "workflow_attempt": {}, "project_reference": {},
	"step.name": {}, "provider": {}, "model": {},
	"tokens_input": {}, "tokens_output": {}, "tokens_cached_input": {}, "tokens_total": {},
	"tokens_estimated": {}, "tokens_used": {},
}

func assertAgentTelemetryAllowedAndConfidential(t *testing.T, attrs map[string]any) {
	t.Helper()
	canaries := []string{"prompt-canary", "completion-canary", "api-key-canary", "provider-error-canary"}
	for key, value := range attrs {
		assert.Contains(t, agentCallAllowedKeys, key)
		serialized := fmt.Sprint(value)
		for _, canary := range canaries {
			assert.NotContains(t, key, canary)
			assert.NotContains(t, serialized, canary)
		}
	}
}

func assertNoUsageProjectionLog(t *testing.T, messages []testmocks.LogMessage) {
	t.Helper()
	for _, message := range messages {
		assertNoUsageProjectionLogValue(t, "message", message.Msg)
		for _, field := range message.Fields {
			assertNoUsageProjectionLogValue(t, "field", fmt.Sprint(field))
		}
	}
}

func assertNoUsageProjectionLogValue(t *testing.T, kind, value string) {
	t.Helper()
	for _, forbidden := range []string{"usage", "token", "model"} {
		assert.NotContains(t, strings.ToLower(value), forbidden,
			"usage/model projection must not add %s %q", kind, value)
	}
}
