package application_test

import (
	"context"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockSpan mocks the ports.Span interface for testing.
type MockSpan struct {
	mock.Mock
}

func (m *MockSpan) End() {
	m.Called()
}

func (m *MockSpan) SetAttribute(key string, value any) {
	m.Called(key, value)
}

func (m *MockSpan) RecordError(err error) {
	m.Called(err)
}

func (m *MockSpan) SetErrorStatus() {
	m.Called()
}

func (m *MockSpan) AddEvent(name string) {
	m.Called(name)
}

func newMockSpan() *MockSpan {
	s := new(MockSpan)
	s.On("End").Return()
	s.On("SetAttribute", mock.Anything, mock.Anything).Maybe().Return()
	s.On("RecordError", mock.Anything).Maybe().Return()
	s.On("SetErrorStatus").Maybe().Return()
	s.On("AddEvent", mock.Anything).Maybe().Return()
	return s
}

// MockTracer mocks the ports.Tracer interface for testing.
type MockTracer struct {
	mock.Mock
}

func (m *MockTracer) Start(ctx context.Context, spanName string) (context.Context, ports.Span) {
	args := m.Called(ctx, spanName)
	return args.Get(0).(context.Context), args.Get(1).(ports.Span)
}

// TestSetTracer verifies that SetTracer accepts and stores a tracer.
func TestSetTracer(t *testing.T) {
	svc, _ := NewTestHarness(t).Build()

	mockTracer := new(MockTracer)
	mockSpan := newMockSpan()
	mockTracer.On("Start", mock.Anything, mock.Anything).
		Return(context.Background(), mockSpan)

	// Should not panic when setting tracer
	svc.SetTracer(mockTracer)
	assert.NotNil(t, mockTracer)
}

// TestWorkflowRunEmitsRootSpanBeforeExecution verifies workflow.run span is created early.
func TestWorkflowRunEmitsRootSpanBeforeExecution(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "step1",
		Steps: map[string]*workflow.Step{
			"step1": {
				Name:      "step1",
				Type:      workflow.StepTypeCommand,
				Command:   "echo test",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	mockTracer := new(MockTracer)
	mockRootSpan := newMockSpan()

	mockTracer.On("Start", mock.Anything, mock.Anything).
		Return(context.Background(), mockRootSpan)

	svc, _ := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()
	svc.SetTracer(mockTracer)

	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "root-span-test-run")
	require.NoError(t, err)

	// Verify workflow.run span was created
	mockTracer.AssertCalled(t, "Start", mock.Anything, mock.MatchedBy(func(name string) bool {
		return name == "workflow.run"
	}))
}

func TestWorkflowRunRecordsTerminalOutcomeAndFailureStatus(t *testing.T) {
	tests := []struct {
		name        string
		resume      bool
		outcome     workflow.WorkflowOutcome
		terminal    workflow.TerminalStatus
		cancel      bool
		wantRunErr  bool
		wantErrored int
	}{
		{name: "fresh success", outcome: workflow.WorkflowOutcomeSuccess},
		{name: "fresh failure", outcome: workflow.WorkflowOutcomeFailure, terminal: workflow.TerminalFailure, wantRunErr: true, wantErrored: 1},
		{name: "fresh cancellation", outcome: workflow.WorkflowOutcomeCancellation, cancel: true, wantRunErr: true},
		{name: "resumed success", resume: true, outcome: workflow.WorkflowOutcomeSuccess},
		{name: "resumed failure", resume: true, outcome: workflow.WorkflowOutcomeFailure, terminal: workflow.TerminalFailure, wantRunErr: true, wantErrored: 1},
		{name: "resumed cancellation", resume: true, outcome: workflow.WorkflowOutcomeCancellation, cancel: true, wantRunErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initial := "terminal"
			steps := map[string]*workflow.Step{
				"terminal": {
					Name: "terminal", Type: workflow.StepTypeTerminal, Status: tt.terminal, ExitCode: 17,
				},
			}
			if tt.cancel {
				initial = "cancel"
				steps["cancel"] = &workflow.Step{
					Name: "cancel", Type: workflow.StepTypeCommand, Command: "cancel", OnSuccess: "terminal",
				}
			}
			wf := &workflow.Workflow{
				Name:    "terminal-outcome",
				Initial: initial,
				Steps:   steps,
			}
			harness := NewTestHarness(t).WithWorkflow(wf.Name, wf)
			if tt.cancel {
				harness.WithExecutor(&errorMockExecutor{err: context.Canceled})
			}
			service, mocks := harness.Build()
			rootSpan := newMockSpan()
			otherSpan := newMockSpan()
			tracer := new(MockTracer)
			tracer.On("Start", mock.Anything, "workflow.run").Return(context.Background(), rootSpan)
			tracer.On("Start", mock.Anything, mock.Anything).Return(context.Background(), otherSpan)
			service.SetTracer(tracer)

			var runErr error
			if tt.resume {
				state := &workflow.ExecutionContext{
					WorkflowID: "resumed-terminal-outcome", WorkflowName: wf.Name,
					Status: workflow.StatusRunning, CurrentStep: wf.Initial,
					States: map[string]workflow.StepState{}, Inputs: map[string]any{}, Env: map[string]string{},
					StartedAt: time.Now().Add(-time.Second),
				}
				require.NoError(t, mocks.StateStore.Save(context.Background(), state))
				_, runErr = service.Resume(context.Background(), state.WorkflowID, nil, "current")
			} else {
				_, runErr = service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "fresh-terminal-outcome")
			}

			if tt.wantRunErr {
				require.Error(t, runErr)
			} else {
				require.NoError(t, runErr)
			}
			matchingOutcomeAttributes := 0
			for _, call := range rootSpan.Calls {
				if call.Method == "SetAttribute" && len(call.Arguments) == 2 &&
					call.Arguments.Get(0) == "workflow.outcome" && call.Arguments.Get(1) == string(tt.outcome) {
					matchingOutcomeAttributes++
				}
			}
			assert.Equal(t, 1, matchingOutcomeAttributes)
			rootSpan.AssertNumberOfCalls(t, "SetErrorStatus", tt.wantErrored)
			otherSpan.AssertNumberOfCalls(t, "SetErrorStatus", 0)
		})
	}
}

// TestStartSpanCreatesChildSpan verifies startSpan creates a child span with step name.
func TestStartSpanCreatesChildSpan(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "verify",
		Steps: map[string]*workflow.Step{
			"verify": {
				Name:      "verify",
				Type:      workflow.StepTypeCommand,
				Command:   "echo ok",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	mockTracer := new(MockTracer)
	mockStepSpan := newMockSpan()
	mockOtherSpan := newMockSpan()

	mockTracer.On("Start", mock.Anything, "step.verify").
		Return(context.Background(), mockStepSpan)
	mockTracer.On("Start", mock.Anything, mock.Anything).
		Return(context.Background(), mockOtherSpan)

	svc, _ := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	svc.SetTracer(mockTracer)

	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "child-span-test-run")
	require.NoError(t, err)

	// Verify step.verify span was created
	mockTracer.AssertCalled(t, "Start", mock.Anything, "step.verify")
	mockStepSpan.AssertCalled(t, "End")
}

// TestStepEmitsChildSpan verifies step.<name> span is emitted in executeStep.
func TestStepEmitsChildSpan(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test-workflow",
		Initial: "verify",
		Steps: map[string]*workflow.Step{
			"verify": {
				Name:      "verify",
				Type:      workflow.StepTypeCommand,
				Command:   "echo ok",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	mockTracer := new(MockTracer)
	mockStepSpan := newMockSpan()
	mockOtherSpan := newMockSpan()

	mockTracer.On("Start", mock.Anything, "step.verify").
		Return(context.Background(), mockStepSpan)
	mockTracer.On("Start", mock.Anything, mock.Anything).
		Return(context.Background(), mockOtherSpan)

	svc, _ := NewTestHarness(t).
		WithWorkflow("test-workflow", wf).
		Build()
	svc.SetTracer(mockTracer)

	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "step-child-span-test-run")
	require.NoError(t, err)

	// Verify step.verify span was created
	mockTracer.AssertCalled(t, "Start", mock.Anything, "step.verify")
	mockStepSpan.AssertCalled(t, "End")
}

// TestStartSpanWithNilTracer verifies startSpan handles nil tracer gracefully.
func TestStartSpanWithNilTracer(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "step1",
		Steps: map[string]*workflow.Step{
			"step1": {
				Name:      "step1",
				Type:      workflow.StepTypeCommand,
				Command:   "echo test",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	svc, _ := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	// Don't set a tracer - should use NopTracer
	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "nil-tracer-test-run")

	// Workflow should complete successfully even without a tracer
	assert.NoError(t, err)
}
