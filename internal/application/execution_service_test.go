package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockSpan implements ports.Span for testing
type MockSpan struct {
	mock.Mock
	ended bool
}

func (m *MockSpan) End() {
	m.Called()
	m.ended = true
}

func (m *MockSpan) SetAttribute(key string, value any) {
	m.Called(key, value)
}

func (m *MockSpan) RecordError(err error) {
	m.Called(err)
}

func (m *MockSpan) SetErrorStatus() {}

func (m *MockSpan) AddEvent(name string) {
	m.Called(name)
}

// MockTracer implements ports.Tracer for testing
type MockTracer struct {
	mock.Mock
	spans []*MockSpan
}

func (m *MockTracer) Start(ctx context.Context, spanName string) (context.Context, ports.Span) {
	m.Called(ctx, spanName)
	span := &MockSpan{}
	span.On("End").Return()
	span.On("SetAttribute", mock.Anything, mock.Anything).Maybe().Return()
	span.On("RecordError", mock.Anything).Maybe().Return()
	span.On("AddEvent", mock.Anything).Maybe().Return()
	m.spans = append(m.spans, span)
	return ctx, span
}

// MockCommandExecutor implements ports.CommandExecutor for testing
type MockCommandExecutor struct {
	mock.Mock
}

func (m *MockCommandExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	args := m.Called(ctx, cmd)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ports.CommandResult), args.Error(1)
}

type commandAttemptSpan struct {
	mu         sync.Mutex
	name       string
	attributes map[string]any
	errors     []error
	endCount   int
}

func (s *commandAttemptSpan) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endCount++
}

func (s *commandAttemptSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attributes[key] = value
}

func (s *commandAttemptSpan) RecordError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, err)
}

func (*commandAttemptSpan) SetErrorStatus() {}
func (*commandAttemptSpan) AddEvent(string) {}

func (s *commandAttemptSpan) snapshot() (map[string]any, []error, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	attributes := make(map[string]any, len(s.attributes))
	for key, value := range s.attributes {
		attributes[key] = value
	}
	return attributes, append([]error(nil), s.errors...), s.endCount
}

type commandAttemptTracer struct {
	mu    sync.Mutex
	spans []*commandAttemptSpan
}

func (t *commandAttemptTracer) Start(ctx context.Context, name string) (context.Context, ports.Span) {
	span := &commandAttemptSpan{name: name, attributes: make(map[string]any)}
	t.mu.Lock()
	t.spans = append(t.spans, span)
	t.mu.Unlock()
	return ctx, span
}

func (t *commandAttemptTracer) shellSpans() []*commandAttemptSpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	spans := make([]*commandAttemptSpan, 0, len(t.spans))
	for _, span := range t.spans {
		if span.name == "shell.execute" {
			spans = append(spans, span)
		}
	}
	return spans
}

type commandAttemptExecutor struct {
	mu       sync.Mutex
	results  []*ports.CommandResult
	errors   []error
	calls    int
	timeline *attemptTimeline
}

func (e *commandAttemptExecutor) Execute(context.Context, *ports.Command) (*ports.CommandResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	call := e.calls
	e.calls++
	if e.timeline != nil {
		e.timeline.record(fmt.Sprintf("execute:%d", call+1))
	}
	var result *ports.CommandResult
	if call < len(e.results) {
		result = e.results[call]
	}
	var err error
	if call < len(e.errors) {
		err = e.errors[call]
	}
	return result, err
}

func (e *commandAttemptExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

type attemptTimeline struct {
	mu      sync.Mutex
	records []string
}

func (t *attemptTimeline) record(value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.records = append(t.records, value)
}

func (t *attemptTimeline) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.records...)
}

type commandAttemptLogger struct {
	onWait   context.CancelFunc
	base     *testmocks.MockLogger
	timeline *attemptTimeline
}

func newCommandAttemptLogger() *commandAttemptLogger {
	return &commandAttemptLogger{base: testmocks.NewMockLogger()}
}

func (l *commandAttemptLogger) Debug(message string, fields ...any) {
	l.base.Debug(message, fields...)
	if message == "waiting before retry" {
		if l.onWait != nil {
			l.onWait()
		}
		fieldMap := fieldsToAnyMap(fields)
		if l.timeline != nil {
			l.timeline.record(fmt.Sprintf("wait:%v", fieldMap["attempt"]))
		}
	}
}

func (l *commandAttemptLogger) Info(message string, fields ...any) {
	l.base.Info(message, fields...)
	if message == "retrying step" && l.timeline != nil {
		l.timeline.record(fmt.Sprintf("info:%v", fieldsToAnyMap(fields)["attempt"]))
	}
}

func (l *commandAttemptLogger) Warn(message string, fields ...any) {
	l.base.Warn(message, fields...)
}

func (l *commandAttemptLogger) Error(message string, fields ...any) {
	l.base.Error(message, fields...)
}

func (l *commandAttemptLogger) WithContext(map[string]any) ports.Logger { return l }

type commandAttemptPublisher struct {
	mu       sync.Mutex
	events   []*pluginmodel.DomainEvent
	err      error
	timeline *attemptTimeline
}

func (p *commandAttemptPublisher) Publish(_ context.Context, event *pluginmodel.DomainEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	if event.Type == workflow.EventStepRetrying && p.timeline != nil {
		p.timeline.record("event:" + event.Metadata["retry_ordinal"])
	}
	return p.err
}

func (*commandAttemptPublisher) Close() error { return nil }

func (p *commandAttemptPublisher) retryEvents() []*pluginmodel.DomainEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	events := make([]*pluginmodel.DomainEvent, 0, len(p.events))
	for _, event := range p.events {
		if event.Type == workflow.EventStepRetrying {
			events = append(events, event)
		}
	}
	return events
}

func TestExecutionServiceCorrelatesRetryEventsWithStepOccurrence(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "retry-correlation",
		Initial: "flaky",
		Steps: map[string]*workflow.Step{
			"flaky": {
				Name:    "flaky",
				Type:    workflow.StepTypeCommand,
				Command: "flaky-command",
				Retry: &workflow.RetryConfig{
					MaxAttempts:    3,
					InitialDelayMs: 1,
					MaxDelayMs:     1,
					Backoff:        "constant",
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	executor := &commandAttemptExecutor{results: []*ports.CommandResult{
		{ExitCode: 1},
		{ExitCode: 1},
		{ExitCode: 0},
	}}
	store := testmocks.NewMockStateStore()
	logger := newMockLogger()
	wfService := NewWorkflowService(
		testmocks.NewMockWorkflowRepository(), store, executor, logger, nil,
	)
	service := NewExecutionService(
		wfService, executor, nil, store, logger, newMockResolver(), nil,
	)
	tracer := &correlationTestTracer{}
	publisher := &correlationTestPublisher{}
	service.SetTracer(tracer)
	service.SetEventPublisher(publisher)

	execCtx, err := service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "retry-correlation-run")
	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, 3, executor.callCount())

	var attemptSpans []*correlationTestSpan
	for _, span := range tracer.snapshot() {
		if span.name == "shell.execute" {
			attemptSpans = append(attemptSpans, span)
		}
	}
	require.Len(t, attemptSpans, 3)

	var occurrenceID string
	var attemptID string
	for index, span := range attemptSpans {
		attributes := span.snapshot()
		assert.Equal(t, execCtx.WorkflowID, attributes["workflow_id"])
		assert.Equal(t, 1, attributes["workflow_attempt"])
		assert.Equal(t, index+1, attributes["attempt_ordinal"])
		assert.Equal(t, executor.results[index].ExitCode, attributes["exit_code"])
		if index == 0 {
			occurrenceID = attributes["step_occurrence_id"].(string)
			attemptID = attributes["attempt_id"].(string)
			require.NotEmpty(t, occurrenceID)
			require.NotEmpty(t, attemptID)
		}
		assert.Equal(t, occurrenceID, attributes["step_occurrence_id"])
		assert.Equal(t, attemptID, attributes["attempt_id"])
	}

	var retryEvents []*pluginmodel.DomainEvent
	for _, event := range publisher.snapshot() {
		if event.Type == workflow.EventStepRetrying {
			retryEvents = append(retryEvents, event)
		}
	}
	require.Len(t, retryEvents, 2)
	for index, event := range retryEvents {
		ordinal := index + 1
		assert.Equal(t, execCtx.WorkflowID, event.Metadata["workflow_id"])
		assert.Equal(t, attemptID, event.Metadata["attempt_id"])
		assert.Equal(t, "1", event.Metadata["workflow_attempt"])
		assert.Equal(t, occurrenceID, event.Metadata["step_occurrence_id"])
		assert.Equal(t, fmt.Sprint(ordinal), event.Metadata["retry_ordinal"])
		assert.Equal(t, fmt.Sprint(ordinal), event.Metadata["attempt"])
	}
}

func TestExecutionServiceTracesEachCommandAttempt(t *testing.T) {
	sentinel := errors.New("executor failed")
	executor := &commandAttemptExecutor{errors: []error{sentinel}}
	tracer := &commandAttemptTracer{}
	service := &ExecutionService{executor: executor, tracer: tracer}
	correlation := attemptCorrelation{
		workflowID:      "trace-run",
		attemptID:       "trace-attempt",
		workflowAttempt: 2,
	}
	ctx := withAttemptCorrelation(context.Background(), correlation)
	occurrence := newStepOccurrenceCorrelation()

	result, err := service.executeCommandAttempt(
		ctx, &ports.Command{Program: "fails"}, occurrence, 1,
	)

	assert.Nil(t, result)
	assert.True(t, err == sentinel)
	assert.Equal(t, 1, executor.callCount())
	spans := tracer.shellSpans()
	require.Len(t, spans, 1)
	attributes, recordedErrors, endCount := spans[0].snapshot()
	assert.Equal(t, "trace-run", attributes["workflow_id"])
	assert.Equal(t, "trace-attempt", attributes["attempt_id"])
	assert.Equal(t, 2, attributes["workflow_attempt"])
	assert.Equal(t, occurrence.id, attributes["step_occurrence_id"])
	assert.Equal(t, 1, attributes["attempt_ordinal"])
	assert.NotContains(t, attributes, "exit_code")
	require.Len(t, recordedErrors, 1)
	assert.True(t, recordedErrors[0] == sentinel)
	assert.Equal(t, 1, endCount)
}

func TestExecutionServiceEmitsRetryOnlyBeforeFollowingAttempt(t *testing.T) {
	tests := []struct {
		name               string
		maxAttempts        int
		retryableExitCodes []int
		results            []*ports.CommandResult
		wantExitCode       int
		wantAttempts       int
		wantRetryEvents    int
		wantTimeline       []string
	}{
		{
			name: "first attempt succeeds", maxAttempts: 3,
			results:      []*ports.CommandResult{{ExitCode: 0}},
			wantExitCode: 0, wantAttempts: 1,
		},
		{
			name: "single allowed attempt fails", maxAttempts: 1,
			results:      []*ports.CommandResult{{ExitCode: 1}},
			wantExitCode: 1, wantAttempts: 1,
		},
		{
			name: "non retryable exit fails", maxAttempts: 3,
			retryableExitCodes: []int{1}, results: []*ports.CommandResult{{ExitCode: 3}},
			wantExitCode: 3, wantAttempts: 1,
		},
		{
			name: "retryable exit exhausts attempts", maxAttempts: 3,
			results:      []*ports.CommandResult{{ExitCode: 1}, {ExitCode: 1}, {ExitCode: 1}},
			wantExitCode: 1, wantAttempts: 3, wantRetryEvents: 2,
			wantTimeline: []string{
				"execute:1", "wait:1", "info:1", "event:1",
				"execute:2", "wait:2", "info:2", "event:2", "execute:3",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeline := &attemptTimeline{}
			executor := &commandAttemptExecutor{results: tt.results, timeline: timeline}
			logger := newCommandAttemptLogger()
			logger.timeline = timeline
			tracer := &commandAttemptTracer{}
			publisher := &commandAttemptPublisher{timeline: timeline}
			service := newCommandRetryService(executor, logger, tracer, publisher)
			step := retryBoundaryWorkflow(tt.maxAttempts, tt.retryableExitCodes).Steps["command"]
			ctx := withAttemptCorrelation(context.Background(), attemptCorrelation{
				workflowID: "boundary-run", attemptID: "boundary-attempt", workflowAttempt: 1,
			})

			result, attempts, err := service.executeStepCommand(
				ctx, step, &ports.Command{Program: "retry-command"},
			)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Same(t, tt.results[len(tt.results)-1], result)
			assert.Equal(t, tt.wantExitCode, result.ExitCode)
			assert.Equal(t, tt.wantAttempts, attempts)
			assert.Equal(t, tt.wantAttempts, executor.callCount())
			assert.Len(t, tracer.shellSpans(), tt.wantAttempts)
			assert.Len(t, publisher.retryEvents(), tt.wantRetryEvents)
			if tt.wantTimeline != nil {
				assert.Equal(t, tt.wantTimeline, timeline.snapshot())
			}

			for _, span := range tracer.shellSpans() {
				_, recordedErrors, endCount := span.snapshot()
				assert.Empty(t, recordedErrors)
				assert.Equal(t, 1, endCount)
			}

			if tt.wantExitCode != 0 {
				workflowExecutor := &commandAttemptExecutor{results: tt.results}
				workflowTracer := &commandAttemptTracer{}
				workflowPublisher := &commandAttemptPublisher{}
				workflowService := newCommandRetryService(
					workflowExecutor, newCommandAttemptLogger(), workflowTracer, workflowPublisher,
				)
				wf := retryBoundaryWorkflow(tt.maxAttempts, tt.retryableExitCodes)
				execCtx, runErr := workflowService.RunWithWorkflowAndRunID(
					context.Background(), wf, nil, "boundary-"+tt.name,
				)
				require.NoError(t, runErr)
				assert.Equal(t, workflow.StatusCompleted, execCtx.GetStatus())
				assert.Equal(t, "error", execCtx.CurrentStep)
				state, ok := execCtx.GetStepState("command")
				require.True(t, ok)
				assert.Equal(t, workflow.StatusFailed, state.Status)
				assert.Equal(t, tt.wantExitCode, state.ExitCode)
			}
		})
	}

	t.Run("command cancelled during backoff", func(t *testing.T) { testCancelledBackoff(t, false) })
	t.Run("workflow cancelled during backoff", func(t *testing.T) { testCancelledBackoff(t, true) })
}

func testCancelledBackoff(t *testing.T, runWorkflow bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := newCommandAttemptLogger()
	// Retryer.Wait logs synchronously before starting its timer.
	logger.onWait = cancel
	lastResult := &ports.CommandResult{ExitCode: 1, Stderr: "retryable failure"}
	executor := &commandAttemptExecutor{results: []*ports.CommandResult{lastResult}}
	tracer := &commandAttemptTracer{}
	publisher := &commandAttemptPublisher{}
	service := newCommandRetryService(executor, logger, tracer, publisher)
	wf := retryBoundaryWorkflow(3, nil)
	if runWorkflow {
		execution, err := service.RunWithWorkflowAndRunID(ctx, wf, nil, "cancelled-backoff-run")
		require.NotNil(t, execution)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, workflow.StatusCancelled, execution.GetStatus())
		assert.Equal(t, 1, execution.ExitCode)
		state, ok := execution.GetStepState("command")
		require.True(t, ok)
		assert.Equal(t, workflow.StatusFailed, state.Status)
		assert.Equal(t, 1, state.ExitCode)
	} else {
		result, attempts, err := service.executeStepCommand(ctx, wf.Steps["command"], &ports.Command{Program: "retry-command"})
		assert.Same(t, lastResult, result)
		assert.Equal(t, 1, attempts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "retry wait interrupted")
	}
	assert.Equal(t, 1, executor.callCount())
	assert.Empty(t, publisher.retryEvents())
	spans := tracer.shellSpans()
	require.Len(t, spans, 1)
	_, _, endCount := spans[0].snapshot()
	assert.Equal(t, 1, endCount)
	assertNoRetryAnnouncement(t, logger.base.GetMessages())
}

type concurrentCommandAttemptExecutor struct {
	mu            sync.Mutex
	calls         map[string]int
	firstCalls    int
	firstCallsHit chan struct{}
	release       chan struct{}
	releaseOnce   sync.Once
}

func newConcurrentCommandAttemptExecutor() *concurrentCommandAttemptExecutor {
	return &concurrentCommandAttemptExecutor{
		calls:         make(map[string]int),
		firstCallsHit: make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (e *concurrentCommandAttemptExecutor) Execute(ctx context.Context, _ *ports.Command) (*ports.CommandResult, error) {
	correlation, ok := attemptCorrelationFromContext(ctx)
	if !ok {
		return nil, errors.New("command attempt is missing workflow correlation")
	}
	e.mu.Lock()
	e.calls[correlation.workflowID]++
	call := e.calls[correlation.workflowID]
	if call == 1 {
		e.firstCalls++
		if e.firstCalls == 2 {
			close(e.firstCallsHit)
		}
	}
	e.mu.Unlock()
	if call == 1 {
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if call < 3 {
		return &ports.CommandResult{ExitCode: 1}, nil
	}
	return &ports.CommandResult{ExitCode: 0}, nil
}

func (e *concurrentCommandAttemptExecutor) releaseFirstCalls() {
	e.releaseOnce.Do(func() { close(e.release) })
}

func (e *concurrentCommandAttemptExecutor) snapshot() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	result := make(map[string]int, len(e.calls))
	for workflowID, calls := range e.calls {
		result[workflowID] = calls
	}
	return result
}

func TestExecutionServiceKeepsConcurrentRetryCorrelationIsolated(t *testing.T) {
	executor := newConcurrentCommandAttemptExecutor()
	tracer := &commandAttemptTracer{}
	publisher := &commandAttemptPublisher{}
	service := newCommandRetryService(executor, newCommandAttemptLogger(), tracer, publisher)
	wf := retryBoundaryWorkflow(3, nil)
	type runOutcome struct {
		execution *workflow.ExecutionContext
		err       error
	}
	outcomes := make(chan runOutcome, 2)
	for _, runID := range []string{"concurrent-retry-a", "concurrent-retry-b"} {
		go func() {
			execution, err := service.RunWithWorkflowAndRunID(context.Background(), wf, nil, runID)
			outcomes <- runOutcome{execution: execution, err: err}
		}()
	}

	select {
	case <-executor.firstCallsHit:
		executor.releaseFirstCalls()
	case <-time.After(5 * time.Second):
		executor.releaseFirstCalls()
		t.Fatal("concurrent command attempts did not overlap")
	}

	executions := make(map[string]*workflow.ExecutionContext, 2)
	for range 2 {
		outcome := <-outcomes
		require.NoError(t, outcome.err)
		require.NotNil(t, outcome.execution)
		assert.Equal(t, workflow.StatusCompleted, outcome.execution.GetStatus())
		executions[outcome.execution.WorkflowID] = outcome.execution
	}
	require.Len(t, executions, 2)

	spansByWorkflow := make(map[string][]*commandAttemptSpan)
	for _, span := range tracer.shellSpans() {
		attributes, _, _ := span.snapshot()
		workflowID, ok := attributes["workflow_id"].(string)
		require.True(t, ok)
		spansByWorkflow[workflowID] = append(spansByWorkflow[workflowID], span)
	}
	eventsByWorkflow := make(map[string][]*pluginmodel.DomainEvent)
	for _, event := range publisher.retryEvents() {
		eventsByWorkflow[event.Metadata["workflow_id"]] = append(eventsByWorkflow[event.Metadata["workflow_id"]], event)
	}

	occurrences := make(map[string]bool, 2)
	attemptIDs := make(map[string]bool, 2)
	for workflowID := range executions {
		spans := spansByWorkflow[workflowID]
		require.Len(t, spans, 3)
		events := eventsByWorkflow[workflowID]
		require.Len(t, events, 2)
		var occurrenceID string
		var attemptID string
		spanOrdinals := make(map[int]bool, 3)
		for _, span := range spans {
			attributes, _, endCount := span.snapshot()
			ordinal := attributes["attempt_ordinal"].(int)
			spanOrdinals[ordinal] = true
			assert.Equal(t, 1, endCount)
			if occurrenceID == "" {
				occurrenceID = attributes["step_occurrence_id"].(string)
				attemptID = attributes["attempt_id"].(string)
			}
			assert.Equal(t, occurrenceID, attributes["step_occurrence_id"])
			assert.Equal(t, attemptID, attributes["attempt_id"])
			assert.Equal(t, 1, attributes["workflow_attempt"])
		}
		assert.Equal(t, map[int]bool{1: true, 2: true, 3: true}, spanOrdinals)
		retryOrdinals := make(map[string]bool, 2)
		for _, event := range events {
			assert.Equal(t, occurrenceID, event.Metadata["step_occurrence_id"])
			assert.Equal(t, attemptID, event.Metadata["attempt_id"])
			assert.Equal(t, "1", event.Metadata["workflow_attempt"])
			retryOrdinals[event.Metadata["retry_ordinal"]] = true
		}
		assert.Equal(t, map[string]bool{"1": true, "2": true}, retryOrdinals)
		assert.False(t, occurrences[occurrenceID])
		assert.False(t, attemptIDs[attemptID])
		occurrences[occurrenceID] = true
		attemptIDs[attemptID] = true
	}
	assert.Equal(t, map[string]int{
		"concurrent-retry-a": 3,
		"concurrent-retry-b": 3,
	}, executor.snapshot())
}

func newCommandRetryService(
	executor ports.CommandExecutor,
	logger ports.Logger,
	tracer ports.Tracer,
	publisher ports.EventPublisher,
) *ExecutionService {
	store := testmocks.NewMockStateStore()
	wfService := NewWorkflowService(
		testmocks.NewMockWorkflowRepository(), store, executor, logger, nil,
	)
	service := NewExecutionService(
		wfService, executor, nil, store, logger, newMockResolver(), nil,
	)
	service.SetTracer(tracer)
	service.SetEventPublisher(publisher)
	return service
}

func retryBoundaryWorkflow(maxAttempts int, retryableExitCodes []int) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    "retry-boundary",
		Initial: "command",
		Steps: map[string]*workflow.Step{
			"command": {
				Name: "command", Type: workflow.StepTypeCommand, Command: "retry-command",
				Retry: &workflow.RetryConfig{
					MaxAttempts: maxAttempts, InitialDelayMs: 1, MaxDelayMs: 1,
					Backoff: "constant", RetryableExitCodes: retryableExitCodes,
				},
				OnSuccess: "done", OnFailure: "error",
			},
			"done":  {Name: "done", Type: workflow.StepTypeTerminal},
			"error": {Name: "error", Type: workflow.StepTypeTerminal},
		},
	}
}

func assertNoRetryAnnouncement(t *testing.T, messages []testmocks.LogMessage) {
	t.Helper()
	for _, message := range messages {
		if message.Msg == "retrying step" {
			t.Errorf("unexpected post-wait retry info log: %+v", message)
		}
		if message.Msg == "event publish failed" {
			t.Errorf("unexpected retry publication warning: %+v", message)
		}
	}
}

// TestExecuteStepCommand_EmitsShellExecuteSpan verifies shell.execute span is started and ended
func TestExecuteStepCommand_EmitsShellExecuteSpan(t *testing.T) {
	mockTracer := new(MockTracer)
	mockExecutor := new(MockCommandExecutor)

	// Setup mock expectations
	expectedCtx := context.Background()
	mockTracer.On("Start", expectedCtx, "shell.execute").Return(expectedCtx, &MockSpan{})

	result := &ports.CommandResult{
		Stdout:   "command output",
		ExitCode: 0,
	}
	mockExecutor.On("Execute", expectedCtx, mock.MatchedBy(func(cmd *ports.Command) bool {
		return cmd.Program == "echo"
	})).Return(result, nil)

	// Create ExecutionService with mocked dependencies
	svc := &ExecutionService{
		executor: mockExecutor,
		tracer:   mockTracer,
	}

	step := &workflow.Step{
		Name: "test-step",
		Type: workflow.StepTypeCommand,
	}

	cmd := &ports.Command{
		Program: "echo",
	}

	// Execute
	ctx := context.Background()
	cmdResult, attempts, err := svc.executeStepCommand(ctx, step, cmd)

	// Verify span was started
	assert.NoError(t, err)
	assert.NotNil(t, cmdResult)
	assert.Equal(t, 1, attempts)
	mockTracer.AssertCalled(t, "Start", ctx, "shell.execute")
}

// TestExecuteStepCommand_EmitsSpanWithNilTracer verifies executeStepCommand handles nil tracer gracefully
func TestExecuteStepCommand_WithNilTracer(t *testing.T) {
	svc := &ExecutionService{
		executor: nil,
		tracer:   nil,
	}

	step := &workflow.Step{
		Name: "test-step",
	}

	cmd := &ports.Command{
		Program: "echo",
	}

	// Should not panic with nil tracer
	ctx := context.Background()
	cmdResult, attempts, err := svc.executeStepCommand(ctx, step, cmd)

	// With nil executor (current stub behavior), returns nil
	assert.NoError(t, err)
	assert.Nil(t, cmdResult)
	assert.Equal(t, 0, attempts)
}

// MockOperationProvider implements ports.OperationProvider for testing
type MockOperationProvider struct {
	mock.Mock
}

func (m *MockOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	args := m.Called(name)
	if args.Get(0) == nil {
		return nil, args.Bool(1)
	}
	return args.Get(0).(*pluginmodel.OperationSchema), args.Bool(1)
}

func (m *MockOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	args := m.Called()
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).([]*pluginmodel.OperationSchema)
}

func (m *MockOperationProvider) Execute(ctx context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	args := m.Called(ctx, name, inputs)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginmodel.OperationResult), args.Error(1)
}

// TestExecutePluginOperation_EmitsPluginRpcSpan verifies plugin.rpc span is emitted
func TestExecutePluginOperation_EmitsPluginRpcSpan(t *testing.T) {
	mockTracer := new(MockTracer)
	mockTracer.On("Start", mock.Anything, "plugin.rpc").Return()
	mockOpProvider := new(MockOperationProvider)

	mockOpProvider.On("GetOperation", "test.operation").Return(nil, false)

	// Setup execution service with mocked dependencies
	svc := &ExecutionService{
		tracer:            mockTracer,
		operationProvider: mockOpProvider,
		stdoutWriter:      io.Discard,
		stderrWriter:      io.Discard,
	}

	step := &workflow.Step{
		Name:      "test-operation",
		Operation: "test.operation",
	}

	execCtx := &workflow.ExecutionContext{
		WorkflowID: "test-workflow",
	}

	// Execute — operation not found triggers early return after span start
	ctx := context.Background()
	_, err := svc.executePluginOperation(ctx, step, execCtx)

	// Verify span was started with correct name
	mockTracer.AssertCalled(t, "Start", ctx, "plugin.rpc")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestIsSecretInputKey_IdentifiesSecretPrefixes verifies isSecretInputKey detection
func TestIsSecretInputKey_IdentifiesSecretPrefixes(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		wantOK bool
	}{
		{"SECRET_ prefix", "SECRET_API_KEY", true},
		{"secret_ lowercase", "secret_key", true},
		{"Secret_ mixed case", "Secret_Key", true},
		{"API_KEY prefix", "API_KEY", true},
		{"api_key lowercase", "api_key", true},
		{"PASSWORD prefix", "PASSWORD", true},
		{"password lowercase", "password", true},
		{"TOKEN prefix", "TOKEN", true},
		{"token lowercase", "token", true},
		{"TOKEN_AUTH", "TOKEN_AUTH", true},
		{"TOKEN_REFRESH", "TOKEN_REFRESH", true},
		{"AUTH_TOKEN", "AUTH_TOKEN", false},
		{"REFRESH_TOKEN", "REFRESH_TOKEN", false},
		{"DB_PASSWORD", "DB_PASSWORD", false},
		{"not a secret", "NORMAL_VAR", false},
		{"similar but not secret", "SECRECY", false},
		{"USER_SECRET", "USER_SECRET", false},
		{"empty string", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isSecretInputKey(tt.key)
			assert.Equal(t, tt.wantOK, result)
		})
	}
}

func TestExecutionServicePersistsReportedAgentMetadata(t *testing.T) {
	providerErr := errors.New("provider failed after returning a partial result")
	positiveCost := 0.0042
	zeroCost := 0.0
	usageInput := 5
	usageTotal := 12
	tests := []struct {
		name           string
		resumable      bool
		nilResult      bool
		resultErr      error
		model          string
		output         string
		tokensUsed     int
		tokensInput    int
		tokensOutput   int
		tokensEstimate bool
		cost           *float64
		wantStatus     workflow.ExecutionStatus
	}{
		{
			name: "ordinary success with positive cost", model: "claude-sonnet-4-5",
			output: "ordinary answer", tokensUsed: 12, tokensOutput: 12, tokensEstimate: true,
			cost: &positiveCost, wantStatus: workflow.StatusCompleted,
		},
		{
			name: "resumable success with reported zero cost", resumable: true, model: "claude-opus-4-5",
			output: "resumable answer", tokensUsed: 12, tokensInput: 5, tokensOutput: 7,
			cost: &zeroCost, wantStatus: workflow.StatusCompleted,
		},
		{
			name: "ordinary partial failure", resultErr: providerErr, model: "claude-haiku-4-5",
			output: "ordinary partial", wantStatus: workflow.StatusFailed,
		},
		{
			name: "resumable partial failure", resumable: true, resultErr: providerErr, model: "claude-sonnet-4-5",
			output: "resumable partial", wantStatus: workflow.StatusFailed,
		},
		{name: "ordinary nil result failure", nilResult: true, resultErr: providerErr, wantStatus: workflow.StatusFailed},
		{name: "resumable nil result failure", resumable: true, nilResult: true, resultErr: providerErr, wantStatus: workflow.StatusFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := testmocks.NewMockAgentProvider("claude")
			provider.SetExecuteFunc(func(context.Context, string, map[string]any, io.Writer, io.Writer) (*workflow.AgentResult, error) {
				if tt.nilResult {
					return nil, tt.resultErr
				}
				return &workflow.AgentResult{
					Provider: "claude", Model: tt.model, Output: tt.output, Tokens: tt.tokensUsed,
					TokensEstimated: tt.tokensEstimate, CostUSD: tt.cost,
					Usage: workflow.TokenUsage{Input: &usageInput, Total: &usageTotal},
				}, tt.resultErr
			})
			provider.SetConversationFunc(func(_ context.Context, state *workflow.ConversationState, _ string, _ map[string]any, _, _ io.Writer) (*workflow.ConversationResult, error) {
				if tt.nilResult {
					return nil, tt.resultErr
				}
				return &workflow.ConversationResult{
					Provider: "claude", Model: tt.model, State: state, Output: tt.output,
					TokensInput: tt.tokensInput, TokensOutput: tt.tokensOutput, TokensTotal: tt.tokensUsed,
					TokensEstimated: tt.tokensEstimate, CostUSD: tt.cost,
					Usage: workflow.TokenUsage{Input: &usageInput, Total: &usageTotal},
				}, tt.resultErr
			})
			var conversation *workflow.ConversationConfig
			if tt.resumable {
				conversation = &workflow.ConversationConfig{}
			}
			wf := agentCostWorkflow(conversation)
			svc := newCostMappingExecutionService(t, provider)

			execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "reported-agent-metadata-run")
			if tt.resultErr != nil {
				require.ErrorIs(t, err, tt.resultErr)
			} else {
				require.NoError(t, err)
			}
			state, ok := execCtx.GetStepState("ask")
			require.True(t, ok)
			assert.Equal(t, tt.wantStatus, state.Status)
			assert.Equal(t, tt.model, state.Model)
			assert.Equal(t, tt.output, state.Output)
			assert.Equal(t, tt.tokensUsed, state.TokensUsed)
			assert.Equal(t, tt.tokensInput, state.TokensInput)
			assert.Equal(t, tt.tokensOutput, state.TokensOutput)
			assert.Equal(t, tt.tokensEstimate, state.TokensEstimated)
			if tt.cost == nil {
				assert.Nil(t, state.CostUSD)
			} else {
				require.NotNil(t, state.CostUSD)
				assert.Same(t, tt.cost, state.CostUSD)
				assert.InDelta(t, *tt.cost, *state.CostUSD, 1e-9)
			}
			if tt.resultErr != nil {
				assert.Equal(t, tt.resultErr.Error(), state.Error)
			} else {
				assert.Empty(t, state.Error)
			}
			if tt.name == "ordinary success with positive cost" {
				resolver := interpolation.NewTemplateResolver()
				intCtx := svc.buildInterpolationContext(execCtx)
				legacyTokens, resolveErr := resolver.Resolve("{{.states.ask.TokensUsed}}", intCtx)
				require.NoError(t, resolveErr)
				assert.Equal(t, "12", legacyTokens)

				_, resolveErr = resolver.Resolve("{{.states.ask.Usage}}", intCtx)
				require.Error(t, resolveErr)
				assert.Contains(t, resolveErr.Error(), "Usage")
			}
		})
	}
}

func agentCostWorkflow(conversation *workflow.ConversationConfig) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    "agent-cost",
		Initial: "ask",
		Steps: map[string]*workflow.Step{
			"ask": {
				Name: "ask",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider:     "claude",
					Prompt:       "answer this",
					Conversation: conversation,
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func newCostMappingExecutionService(t *testing.T, provider ports.AgentProvider) *ExecutionService {
	t.Helper()
	registry := testmocks.NewMockAgentRegistry()
	require.NoError(t, registry.Register(provider))
	store := testmocks.NewMockStateStore()
	executor := testmocks.NewMockCommandExecutor()
	wfSvc := NewWorkflowService(testmocks.NewMockWorkflowRepository(), store, executor, newMockLogger(), nil)
	svc := NewExecutionService(
		wfSvc, executor, nil, store,
		newMockLogger(), newMockResolver(), nil,
	)
	svc.SetAgentRegistry(registry)
	return svc
}
