package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/builders"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// executePluginOperation Tests
// Feature: C054 - Increase Application Layer Test Coverage
// Component: T006 - plugin_operation_coverage
//
// This file tests the executePluginOperation function which handles plugin
// operation lifecycle including timeouts, context cancellation, error handling,
// hook execution, input resolution, and output serialization.
//
// Coverage target: 59.0% -> 80%+
//
// This function is private (executePluginOperation), so we test it indirectly
// through the public API by constructing workflows with operation steps and
// observing execution behavior through step states and error propagation.

// TestExecutePluginOperation_Timeout verifies that operation steps respect timeout configuration
// and handle timeout errors appropriately.
func TestExecutePluginOperation_Timeout(t *testing.T) {
	tests := []struct {
		name           string
		timeout        int
		providerDelay  time.Duration
		expectTimeout  bool
		continueOnErr  bool
		onFailure      string
		expectedStatus workflow.ExecutionStatus
		expectedStep   string
	}{
		{
			name:           "operation completes within timeout",
			timeout:        5,
			providerDelay:  10 * time.Millisecond,
			expectTimeout:  false,
			expectedStatus: workflow.StatusCompleted,
			expectedStep:   "done",
		},
		{
			name:           "operation exceeds timeout with deadline exceeded",
			timeout:        1,
			providerDelay:  2 * time.Second,
			expectTimeout:  true,
			expectedStatus: workflow.StatusCancelled,
			expectedStep:   "operation",
		},
		{
			name:           "timeout with OnFailure transition",
			timeout:        1,
			providerDelay:  2 * time.Second,
			expectTimeout:  true,
			onFailure:      "failure_step",
			expectedStatus: workflow.StatusCompleted,
			expectedStep:   "failure_step",
		},
		{
			name:           "timeout with ContinueOnError=true",
			timeout:        1,
			providerDelay:  2 * time.Second,
			expectTimeout:  true,
			continueOnErr:  true,
			expectedStatus: workflow.StatusCompleted,
			expectedStep:   "done",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newMockOperationProviderWithDelay(tt.providerDelay)
			provider.addOperation("slow.operation", "Slow operation", "test-plugin")

			step := builders.NewStepBuilder("operation").
				WithType(workflow.StepTypeOperation).
				WithOperation("slow.operation", nil).
				WithTimeout(tt.timeout).
				WithOnSuccess("done").
				Build()

			if tt.continueOnErr {
				step.ContinueOnError = true
			}
			if tt.onFailure != "" {
				step.OnFailure = tt.onFailure
			}

			wf := &workflow.Workflow{
				Name:    "timeout-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": step,
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
					"failure_step": {
						Name: "failure_step",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("timeout-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "timeout-test-run")

			if tt.expectTimeout && !tt.continueOnErr && tt.onFailure == "" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.False(t, errors.Is(err, context.Canceled))
				var structuredErr *domainerrors.StructuredError
				require.ErrorAs(t, err, &structuredErr)
				assert.Equal(t, domainerrors.ErrorCodeExecutionCommandTimeout, structuredErr.Code)
				assert.Equal(t, map[string]any{"timeout_owner": "step", "timeout_seconds": tt.timeout}, structuredErr.Details)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectedStatus, ctx.Status)
			assert.Equal(t, tt.expectedStep, ctx.CurrentStep)

			// Verify step state records timeout error
			if tt.expectTimeout {
				state, exists := ctx.States["operation"]
				require.True(t, exists)
				assert.Equal(t, workflow.StatusFailed, state.Status)
				require.NotNil(t, provider.lastContext)
				require.ErrorIs(t, provider.lastContext.Err(), context.DeadlineExceeded)
			} else {
				require.NotNil(t, provider.lastContext)
				require.ErrorIs(t, provider.lastContext.Err(), context.Canceled)
			}
		})
	}
}

// TestExecutePluginOperation_ContextCancellation verifies that operation steps
// handle parent context cancellation (workflow-level cancellation) correctly.
func TestExecutePluginOperation_ContextCancellation(t *testing.T) {
	tests := []struct {
		name               string
		cancelBeforeExec   bool
		providerDelay      time.Duration
		expectedStatus     workflow.ExecutionStatus
		expectedErrMessage string
	}{
		{
			name:               "parent context canceled during operation execution",
			cancelBeforeExec:   false,
			providerDelay:      200 * time.Millisecond,
			expectedStatus:     workflow.StatusCancelled,
			expectedErrMessage: "context canceled",
		},
		{
			name:               "parent context already cancelled before execution",
			cancelBeforeExec:   true,
			providerDelay:      10 * time.Millisecond,
			expectedStatus:     workflow.StatusCancelled,
			expectedErrMessage: "context canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newMockOperationProviderWithDelay(tt.providerDelay)
			provider.addOperation("test.operation", "Test operation", "test-plugin")

			wf := &workflow.Workflow{
				Name:    "cancel-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": builders.NewStepBuilder("operation").
						WithType(workflow.StepTypeOperation).
						WithOperation("test.operation", nil).
						WithOnSuccess("done").
						Build(),
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("cancel-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			// Create cancellable context
			ctx, cancel := context.WithCancel(context.Background())
			if tt.cancelBeforeExec {
				cancel()
			} else {
				// Cancel after a short delay during execution
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
			}

			execCtx, err := execSvc.RunWithWorkflowAndRunID(ctx, wf, nil, "cancel-test-run")

			require.ErrorIs(t, err, context.Canceled)
			assert.False(t, errors.Is(err, context.DeadlineExceeded))
			var structuredErr *domainerrors.StructuredError
			if errors.As(err, &structuredErr) {
				assert.NotContains(t, structuredErr.Details, "timeout_owner")
				assert.NotContains(t, structuredErr.Details, "timeout_seconds")
			}
			assert.Equal(t, tt.expectedStatus, execCtx.Status)
			require.NotNil(t, provider.lastContext)
			require.ErrorIs(t, provider.lastContext.Err(), context.Canceled)

			// Verify step state set to StatusFailed on cancellation
			state, exists := execCtx.States["operation"]
			require.True(t, exists)
			assert.Equal(t, workflow.StatusFailed, state.Status)
			assert.Contains(t, state.Error, "context canceled")
		})
	}
}

// TestExecutePluginOperation_ContinueOnError verifies that operation steps
// with ContinueOnError=true transition to OnSuccess even on execution errors.
func TestExecutePluginOperation_ContinueOnError(t *testing.T) {
	tests := []struct {
		name           string
		continueOnErr  bool
		providerError  error
		operationFail  bool
		expectedStatus workflow.ExecutionStatus
		expectedStep   string
		expectError    bool
	}{
		{
			name:           "execution error + ContinueOnError=true -> OnSuccess transition",
			continueOnErr:  true,
			providerError:  errors.New("provider failed"),
			expectedStatus: workflow.StatusCompleted,
			expectedStep:   "done",
			expectError:    false,
		},
		{
			name:           "execution error + ContinueOnError=false -> error propagation",
			continueOnErr:  false,
			providerError:  errors.New("provider failed"),
			expectedStatus: workflow.StatusFailed,
			expectedStep:   "operation",
			expectError:    true,
		},
		{
			name:           "operation failure (Success=false) + ContinueOnError=true -> OnSuccess",
			continueOnErr:  true,
			operationFail:  true,
			expectedStatus: workflow.StatusCompleted,
			expectedStep:   "done",
			expectError:    false,
		},
		{
			name:           "operation failure + ContinueOnError=false -> error propagation",
			continueOnErr:  false,
			operationFail:  true,
			expectedStatus: workflow.StatusFailed,
			expectedStep:   "operation",
			expectError:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newMockOperationProvider()
			provider.addOperation("test.operation", "Test operation", "test-plugin")

			if tt.providerError != nil {
				provider.execError = tt.providerError
			} else if tt.operationFail {
				provider.results["test.operation"] = &pluginmodel.OperationResult{
					Success: false,
					Error:   "operation execution failed",
				}
			}

			step := builders.NewStepBuilder("operation").
				WithType(workflow.StepTypeOperation).
				WithOperation("test.operation", nil).
				WithOnSuccess("done").
				Build()
			step.ContinueOnError = tt.continueOnErr

			wf := &workflow.Workflow{
				Name:    "continue-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": step,
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("continue-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "continue-test-run")

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectedStatus, ctx.Status)
			assert.Equal(t, tt.expectedStep, ctx.CurrentStep)

			// Step state records error even when continuing
			state, exists := ctx.States["operation"]
			require.True(t, exists)
			if tt.providerError != nil || tt.operationFail {
				assert.Equal(t, workflow.StatusFailed, state.Status)
				assert.NotEmpty(t, state.Error)
			}
		})
	}
}

// TestExecutePluginOperation_ExecutionErrorPropagation verifies that execution errors
// without fallback paths (no OnFailure, no ContinueOnError) propagate correctly.
func TestExecutePluginOperation_ExecutionErrorPropagation(t *testing.T) {
	tests := []struct {
		name          string
		providerError error
		expectedMsg   string
	}{
		{
			name:          "provider Execute() returns error, no OnFailure -> error propagates",
			providerError: errors.New("provider internal error"),
			expectedMsg:   "provider internal error",
		},
		{
			name:          "provider Execute() returns custom error -> error propagates",
			providerError: errors.New("custom error: network timeout"),
			expectedMsg:   "custom error: network timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &pluginmodel.OperationResult{Outputs: map[string]any{"partial": "saved"}}
			provider := newPairedOperationProvider(result, tt.providerError)

			wf := &workflow.Workflow{
				Name:    "error-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": builders.NewStepBuilder("operation").
						WithType(workflow.StepTypeOperation).
						WithOperation("test.operation", nil).
						Build(),
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("error-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "error-test-run")

			assert.Equal(t, 1, provider.calls)
			require.ErrorIs(t, err, tt.providerError)
			assert.Contains(t, err.Error(), "operation")
			assert.Contains(t, err.Error(), tt.expectedMsg)

			state, exists := ctx.States["operation"]
			require.True(t, exists)
			assert.Equal(t, workflow.StatusFailed, state.Status)
			assert.Contains(t, state.Error, tt.expectedMsg)
			assert.Equal(t, result.Outputs, state.Response)
			assert.Equal(t, "partial=saved", state.Output)
		})
	}
}

// TestExecutePluginOperation_OperationFailureWithoutMessage verifies that operation
// failures (Success=false) without an Error field use default error message.
func TestExecutePluginOperation_OperationFailureWithoutMessage(t *testing.T) {
	tests := []struct {
		name         string
		resultError  string
		expectedMsg  string
		hasOnFailure bool
	}{
		{
			name:        "OperationResult{Success: false, Error: \"\"} -> default \"operation failed\"",
			resultError: "",
			expectedMsg: "operation failed",
		},
		{
			name:        "OperationResult{Success: false, Error: \"custom\"} -> use custom message",
			resultError: "custom failure message",
			expectedMsg: "custom failure message",
		},
		{
			name:         "failure with OnFailure path -> no error propagation",
			resultError:  "failure with fallback",
			hasOnFailure: true,
			expectedMsg:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newMockOperationProvider()
			provider.addOperation("test.operation", "Test operation", "test-plugin")
			provider.results["test.operation"] = &pluginmodel.OperationResult{
				Success: false,
				Error:   tt.resultError,
			}

			step := builders.NewStepBuilder("operation").
				WithType(workflow.StepTypeOperation).
				WithOperation("test.operation", nil).
				Build()

			steps := map[string]*workflow.Step{
				"operation": step,
			}

			if tt.hasOnFailure {
				step.OnFailure = "failure_step"
				steps["failure_step"] = &workflow.Step{
					Name: "failure_step",
					Type: workflow.StepTypeTerminal,
				}
			}

			wf := &workflow.Workflow{
				Name:    "failure-test",
				Initial: "operation",
				Steps:   steps,
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("failure-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "failure-test-run")

			if tt.hasOnFailure {
				require.NoError(t, err)
				assert.Equal(t, "failure_step", ctx.CurrentStep)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedMsg)
			}

			// Step state records appropriate error message
			state, exists := ctx.States["operation"]
			require.True(t, exists)
			assert.Equal(t, workflow.StatusFailed, state.Status)
			if tt.resultError != "" {
				assert.Equal(t, tt.resultError, state.Error)
			}
		})
	}
}

// TestExecutePluginOperation_PrePostHooks verifies that pre and post hooks
// execute correctly around plugin operations.
func TestExecutePluginOperation_PrePostHooks(t *testing.T) {
	tests := []struct {
		name            string
		operationFails  bool
		preHookCommand  string
		postHookCommand string
		expectPreLog    string
		expectPostLog   string
	}{
		{
			name:           "pre-hook executes before operation",
			preHookCommand: "echo pre-hook",
			expectPreLog:   "pre-hook",
			operationFails: false,
		},
		{
			name:            "post-hook executes after successful operation",
			postHookCommand: "echo post-hook",
			expectPostLog:   "post-hook",
			operationFails:  false,
		},
		{
			name:            "post-hook executes after failed operation",
			postHookCommand: "echo post-failure",
			expectPostLog:   "post-failure",
			operationFails:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := setupHookTestProvider(tt.operationFails)
			wf := buildHookTestWorkflow(tt.preHookCommand, tt.postHookCommand, tt.operationFails)

			execSvc, mocks := NewTestHarness(t).
				WithWorkflow("hook-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			configureHookMocks(mocks, tt.preHookCommand, tt.expectPreLog, tt.postHookCommand, tt.expectPostLog)

			_, _ = execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "hook-test-run")

			assertHookExecution(t, mocks.Executor.GetCalls(), tt.preHookCommand, tt.postHookCommand)
		})
	}
}

// setupHookTestProvider creates a mock provider for hook testing.
func setupHookTestProvider(operationFails bool) *mockOperationProvider {
	provider := newMockOperationProvider()
	provider.addOperation("test.operation", "Test operation", "test-plugin")

	if operationFails {
		provider.results["test.operation"] = &pluginmodel.OperationResult{
			Success: false,
			Error:   "operation failed",
		}
	}
	return provider
}

// buildHookTestWorkflow constructs a workflow with pre/post hooks for testing.
func buildHookTestWorkflow(preHookCommand, postHookCommand string, operationFails bool) *workflow.Workflow {
	hooks := workflow.StepHooks{}
	if preHookCommand != "" {
		hooks.Pre = workflow.Hook{
			{Command: preHookCommand},
		}
	}
	if postHookCommand != "" {
		hooks.Post = workflow.Hook{
			{Command: postHookCommand},
		}
	}

	step := builders.NewStepBuilder("operation").
		WithType(workflow.StepTypeOperation).
		WithOperation("test.operation", nil).
		WithOnSuccess("done").
		Build()
	step.Hooks = hooks

	if operationFails {
		step.OnFailure = "failure_step"
	}

	return &workflow.Workflow{
		Name:    "hook-test",
		Initial: "operation",
		Steps: map[string]*workflow.Step{
			"operation": step,
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
			"failure_step": {
				Name: "failure_step",
				Type: workflow.StepTypeTerminal,
			},
		},
	}
}

// configureHookMocks sets up mock executor with expected hook command results.
func configureHookMocks(mocks *TestMocks, preHookCommand, expectPreLog, postHookCommand, expectPostLog string) {
	if preHookCommand != "" {
		mocks.Executor.SetCommandResult(preHookCommand, &ports.CommandResult{Stdout: expectPreLog, ExitCode: 0})
	}
	if postHookCommand != "" {
		mocks.Executor.SetCommandResult(postHookCommand, &ports.CommandResult{Stdout: expectPostLog, ExitCode: 0})
	}
}

// assertHookExecution verifies that expected hooks were executed.
func assertHookExecution(t *testing.T, calls []*ports.Command, preHookCommand, postHookCommand string) {
	if preHookCommand != "" {
		found := false
		for _, call := range calls {
			if call.Program == preHookCommand {
				found = true
				break
			}
		}
		assert.True(t, found, "pre-hook should execute")
	}
	if postHookCommand != "" {
		found := false
		for _, call := range calls {
			if call.Program == postHookCommand {
				found = true
				break
			}
		}
		assert.True(t, found, "post-hook should execute")
	}
}

// TestExecutePluginOperation_InputResolution verifies that OperationInputs
// are correctly resolved via interpolation before passing to provider.
func TestExecutePluginOperation_InputResolution(t *testing.T) {
	tests := []struct {
		name          string
		inputs        map[string]any
		workflowInput map[string]any
		expectedValue any
		expectError   bool
	}{
		{
			name:          "string input with template -> interpolated",
			inputs:        map[string]any{"message": "Hello {{inputs.name}}"},
			workflowInput: map[string]any{"name": "World"},
			expectedValue: "Hello World",
		},
		{
			name: "map input with nested templates -> recursively interpolated",
			inputs: map[string]any{
				"config": map[string]any{
					"key1": "value-{{inputs.id}}",
					"key2": "static",
				},
			},
			workflowInput: map[string]any{"id": "123"},
			expectedValue: map[string]any{"key1": "value-123", "key2": "static"},
		},
		{
			name: "array input -> each element interpolated",
			inputs: map[string]any{
				"items": []any{"{{inputs.first}}", "static", "{{inputs.second}}"},
			},
			workflowInput: map[string]any{"first": "A", "second": "B"},
			expectedValue: []any{"A", "static", "B"},
		},
		{
			name:          "primitive input -> passed through unchanged",
			inputs:        map[string]any{"count": 42, "enabled": true},
			workflowInput: map[string]any{},
			expectedValue: 42,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newMockOperationProviderWithCapture()
			provider.addOperation("test.operation", "Test operation", "test-plugin")

			step := builders.NewStepBuilder("operation").
				WithType(workflow.StepTypeOperation).
				WithOperation("test.operation", tt.inputs).
				WithOnSuccess("done").
				Build()

			wf := &workflow.Workflow{
				Name:    "input-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": step,
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("input-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, tt.workflowInput, "input-test-run")

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, workflow.StatusCompleted, ctx.Status)

				// Check captured inputs match expected
				capturedInputs := provider.capturedInputs["test.operation"]
				require.NotNil(t, capturedInputs, "provider should have captured inputs")

				// Verify specific input value based on test case
				for key := range tt.inputs {
					switch key {
					case "message", "config", "items", "count":
						assert.Equal(t, tt.expectedValue, capturedInputs[key])
					}
				}
			}
		})
	}
}

// TestExecutePluginOperation_OutputSerialization verifies that operation outputs
// are correctly serialized and stored in step state.
func TestExecutePluginOperation_OutputSerialization(t *testing.T) {
	issue := map[string]any{"title": "fixture issue", "number": 42}
	reordered := map[string]any{"number": 42, "title": "fixture issue"}
	child := pluginmodel.OperationResult{Success: true, Outputs: issue}
	const batchText = "results=[map[Error: Outputs:map[number:42 title:fixture issue] Success:true index:0 name:github.get_issue status:succeeded]]"
	const issueText = "number=42\ntitle=fixture issue"
	const childText = "child=map[Error: Outputs:map[number:42 title:fixture issue] Success:true]"
	tests := []struct {
		name           string
		outputs        map[string]any
		expectedOutput string
	}{
		{"nil outputs", nil, ""},
		{"empty outputs", map[string]any{}, ""},
		{"scalar", map[string]any{"result": "success"}, "result=success"},
		{"literal scalar", map[string]any{"text": "a\\b\r\n\t c"}, "text=a\\b\r\n\t c"},
		{"nested output", map[string]any{"data": map[string]any{"nested": "value", "array": []any{1, 2, 3}}}, "data=map[array:[1 2 3] nested:value]"},
		{
			"distinct keys with identical text",
			map[string]any{"data": map[any]any{1: "int", "1": "string"}},
			"data=map[1:int 1:string]",
		},
		{"title first", issue, issueText},
		{"number first", reordered, issueText},
		{"batch status first", map[string]any{"results": []map[string]any{{
			"status": "succeeded", "name": "github.get_issue", "index": 0, "Success": true, "Outputs": issue, "Error": "",
		}}}, batchText},
		{"batch error first", map[string]any{"results": []map[string]any{{
			"Error": "", "Outputs": reordered, "Success": true, "index": 0, "name": "github.get_issue", "status": "succeeded",
		}}}, batchText},
		{"struct value", map[string]any{"child": child}, childText},
		{"struct pointer", map[string]any{"child": &child}, childText},
		{
			"composite escapes",
			map[string]any{"data": map[string]any{"a\\\r\n\t": [2]string{"a b", "\\\r\n\t"}}},
			"data=map[a\\\\\\r\\n\\t:[a b \\\\\\r\\n\\t]]",
		},
		{
			"nil and empty composites",
			map[string]any{"data": []any{nil, (*string)(nil), map[string]any(nil), map[string]any{}, []int(nil), []int{}}},
			"data=[<nil> <nil> map[] map[] [] []]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newPairedOperationProvider(&pluginmodel.OperationResult{Success: true, Outputs: tt.outputs}, nil)

			wf := &workflow.Workflow{
				Name:    "output-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": builders.NewStepBuilder("operation").
						WithType(workflow.StepTypeOperation).
						WithOperation("test.operation", nil).
						WithOnSuccess("done").
						Build(),
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("output-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "output-test-run")

			require.NoError(t, err)
			assert.Equal(t, workflow.StatusCompleted, ctx.Status)

			state, exists := ctx.States["operation"]
			require.True(t, exists)

			assert.Equal(t, 1, provider.calls)
			assert.Equal(t, tt.expectedOutput, state.Output)
			assert.Equal(t, tt.outputs, state.Response)
		})
	}
}

type pairedOperationProvider struct {
	*mockOperationProvider
	result *pluginmodel.OperationResult
	err    error
	calls  int
}

func newPairedOperationProvider(result *pluginmodel.OperationResult, err error) *pairedOperationProvider {
	provider := newMockOperationProvider()
	provider.addOperation("test.operation", "Test operation", "test-plugin")
	return &pairedOperationProvider{mockOperationProvider: provider, result: result, err: err}
}

func (p *pairedOperationProvider) Execute(context.Context, string, map[string]any) (*pluginmodel.OperationResult, error) {
	p.calls++
	return p.result, p.err
}

func TestExecutePluginOperation_StepStateRecording(t *testing.T) {
	tests := []struct {
		name           string
		result         *pluginmodel.OperationResult
		providerError  error
		expectedStatus workflow.ExecutionStatus
		expectedOutput string
		expectedStep   string
	}{
		{
			"success", &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"result": "ok"}},
			nil, workflow.StatusCompleted, "result=ok", "done",
		},
		{
			"provider error with partial output", &pluginmodel.OperationResult{Outputs: map[string]any{"partial": "saved"}},
			errors.New("provider error"), workflow.StatusFailed, "partial=saved", "failure_step",
		},
		{
			"explicit failure with output", &pluginmodel.OperationResult{Error: "operation failed", Outputs: map[string]any{"reason": "rejected"}},
			nil, workflow.StatusFailed, "reason=rejected", "failure_step",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newPairedOperationProvider(tt.result, tt.providerError)

			step := builders.NewStepBuilder("operation").
				WithType(workflow.StepTypeOperation).
				WithOperation("test.operation", nil).
				WithOnSuccess("done").
				Build()

			if tt.expectedStatus == workflow.StatusFailed {
				step.OnFailure = "failure_step"
			}

			wf := &workflow.Workflow{
				Name:    "state-test",
				Initial: "operation",
				Steps: map[string]*workflow.Step{
					"operation": step,
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
					"failure_step": {
						Name: "failure_step",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			execSvc, _ := NewTestHarness(t).
				WithWorkflow("state-test", wf).
				Build()
			execSvc.SetOperationProvider(provider)

			ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "state-test-run")

			require.NoError(t, err)
			assert.Equal(t, tt.expectedStep, ctx.CurrentStep)
			assert.Equal(t, 1, provider.calls)

			state, exists := ctx.States["operation"]
			require.True(t, exists)
			assert.Equal(t, tt.expectedStatus, state.Status)
			assert.Equal(t, "operation", state.Name)
			assert.False(t, state.StartedAt.IsZero(), "StartedAt should be recorded")
			assert.False(t, state.CompletedAt.IsZero(), "CompletedAt should be recorded")
			assert.Equal(t, 1, state.Attempt)

			assert.Equal(t, tt.result.Outputs, state.Response)
			assert.Equal(t, tt.expectedOutput, state.Output)
			if tt.providerError != nil {
				assert.Contains(t, state.Error, tt.providerError.Error())
			} else {
				assert.Equal(t, tt.result.Error, state.Error)
			}
		})
	}
}

// mockOperationProviderWithDelay simulates slow operations for timeout testing.
type mockOperationProviderWithDelay struct {
	*mockOperationProvider
	delay       time.Duration
	lastContext context.Context
}

func newMockOperationProviderWithDelay(delay time.Duration) *mockOperationProviderWithDelay {
	return &mockOperationProviderWithDelay{
		mockOperationProvider: newMockOperationProvider(),
		delay:                 delay,
	}
}

func (m *mockOperationProviderWithDelay) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	m.lastContext = ctx
	// Simulate delay
	select {
	case <-time.After(m.delay):
		return m.mockOperationProvider.Execute(ctx, name, inputs)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// mockOperationProviderWithCapture captures inputs for verification.
type mockOperationProviderWithCapture struct {
	*mockOperationProvider
	capturedInputs map[string]map[string]any
}

func newMockOperationProviderWithCapture() *mockOperationProviderWithCapture {
	return &mockOperationProviderWithCapture{
		mockOperationProvider: newMockOperationProvider(),
		capturedInputs:        make(map[string]map[string]any),
	}
}

func (m *mockOperationProviderWithCapture) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	// Capture inputs
	m.capturedInputs[name] = inputs
	return m.mockOperationProvider.Execute(ctx, name, inputs)
}

// createPluginServiceWithDisabled creates a PluginService where the named plugin is disabled.
// It reuses the mockPluginStateStore defined in plugin_service_test.go (same package).
func createPluginServiceWithDisabled(t *testing.T, pluginName string) *application.PluginService {
	t.Helper()
	store := newMockPluginStateStore()
	store.setPluginEnabled(pluginName, false)
	logger := newMockPluginLogger()
	return application.NewPluginService(nil, store, logger)
}

// TestExecutePluginOperation_DisabledPlugin_ReturnsStructuredError verifies that when a plugin
// is disabled, executePluginOperation returns a StructuredError with code EXECUTION.PLUGIN.DISABLED
// before attempting any operation lookup.
func TestExecutePluginOperation_DisabledPlugin_ReturnsStructuredError(t *testing.T) {
	provider := newMockOperationProvider()
	provider.addOperation("notify.send", "Send notification", "notify")

	step := builders.NewStepBuilder("notify-step").
		WithType(workflow.StepTypeOperation).
		WithOperation("notify.send", nil).
		WithOnSuccess("done").
		Build()

	wf := &workflow.Workflow{
		Name:    "disabled-plugin-test",
		Initial: "notify-step",
		Steps: map[string]*workflow.Step{
			"notify-step": step,
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("disabled-plugin-test", wf).
		Build()
	execSvc.SetOperationProvider(provider)
	execSvc.SetPluginService(createPluginServiceWithDisabled(t, "notify"))

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "disabled-plugin-test-run")

	require.Error(t, err)
	var structErr *domainerrors.StructuredError
	require.True(t, errors.As(err, &structErr), "expected StructuredError, got: %T %v", err, err)
	assert.Equal(t, domainerrors.ErrorCodeExecutionPluginDisabled, structErr.Code)
	assert.Equal(t, "notify", structErr.Details["plugin"])
}

// TestExecutePluginOperation_NilPluginService_SkipsCheck verifies backward compatibility:
// when no PluginService is configured, the disabled-plugin check is skipped entirely
// and execution falls through to the normal "not found" error path.
func TestExecutePluginOperation_NilPluginService_SkipsCheck(t *testing.T) {
	// Provider has no operations registered — will return "not found"
	provider := newMockOperationProvider()

	step := builders.NewStepBuilder("op-step").
		WithType(workflow.StepTypeOperation).
		WithOperation("notify.send", nil).
		WithOnSuccess("done").
		Build()

	wf := &workflow.Workflow{
		Name:    "nil-plugin-svc-test",
		Initial: "op-step",
		Steps: map[string]*workflow.Step{
			"op-step": step,
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("nil-plugin-svc-test", wf).
		Build()
	execSvc.SetOperationProvider(provider)
	// Intentionally: no SetPluginService call

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "nil-plugin-svc-test-run")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.NotContains(t, err.Error(), "disabled")
}

// TestExecutePluginOperation_NoDotInOperation_SkipsCheck verifies that when the operation
// name has no dot separator (no plugin prefix), the disabled-plugin check is skipped.
func TestExecutePluginOperation_NoDotInOperation_SkipsCheck(t *testing.T) {
	provider := newMockOperationProvider()
	// No operations — will return "not found" regardless

	step := builders.NewStepBuilder("op-step").
		WithType(workflow.StepTypeOperation).
		WithOperation("send", nil). // no dot — no plugin prefix
		WithOnSuccess("done").
		Build()

	wf := &workflow.Workflow{
		Name:    "no-dot-test",
		Initial: "op-step",
		Steps: map[string]*workflow.Step{
			"op-step": step,
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	// Plugin service reports "send" as disabled — but the check should be skipped
	// because there is no dot in the operation name.
	pluginSvc := createPluginServiceWithDisabled(t, "send")

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("no-dot-test", wf).
		Build()
	execSvc.SetOperationProvider(provider)
	execSvc.SetPluginService(pluginSvc)

	_, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "no-dot-test-run")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.NotContains(t, err.Error(), "disabled")
}

// TestExecutePluginOperation_InForEachBody verifies that an operation step in a loop body runs
// through the plugin provider, once per item, with the loop item interpolated in its inputs.
func TestExecutePluginOperation_InForEachBody(t *testing.T) {
	provider := newMockOperationProviderWithCapture()
	provider.addOperation("test.operation", "Test operation", "test-plugin")

	operation := builders.NewStepBuilder("operation").
		WithType(workflow.StepTypeOperation).
		WithOperation("test.operation", map[string]any{"message": "item {{.loop.Item}}"}).
		Build()

	wf := &workflow.Workflow{
		Name:    "loop-operation-test",
		Initial: "each",
		Steps: map[string]*workflow.Step{
			"each": {
				Name: "each",
				Type: workflow.StepTypeForEach,
				Loop: &workflow.LoopConfig{
					Type:          workflow.LoopTypeForEach,
					Items:         `["a", "b"]`,
					Body:          []string{"operation"},
					MaxIterations: 10,
					OnComplete:    "done",
				},
			},
			"operation": operation,
			"done":      {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}

	execSvc, _ := NewTestHarness(t).
		WithWorkflow("loop-operation-test", wf).
		Build()
	execSvc.SetOperationProvider(provider)

	ctx, err := execSvc.RunWithWorkflowAndRunID(context.Background(), wf, map[string]any{}, "loop-operation-run")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	state, ok := ctx.GetStepState("operation")
	require.True(t, ok, "the operation step should have run")
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, "item b", provider.capturedInputs["test.operation"]["message"])
}
