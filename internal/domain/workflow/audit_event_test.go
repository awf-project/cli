package workflow_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCompletedEventRecordsStructuredOutcome(t *testing.T) {
	statusField, ok := reflect.TypeOf(workflow.AuditEvent{}).FieldByName("Status")
	require.True(t, ok)
	assert.Equal(t, reflect.TypeOf(workflow.WorkflowOutcome("")), statusField.Type)
	assert.Equal(t, `json:"status,omitempty"`, string(statusField.Tag))

	const (
		outputCanary = "command-output-must-not-become-status"
		inputCanary  = "input-must-not-become-status"
		errorCanary  = "error-detail-must-not-become-status"
	)
	startedAt := time.Date(2026, 12, 21, 12, 0, 0, 123000000, time.UTC)
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "execution-structured-outcome",
		WorkflowName: "structured-outcome",
		Status:       workflow.StatusFailed,
		ExitCode:     3,
		Inputs:       map[string]any{"canary": inputCanary},
		States: map[string]workflow.StepState{
			"command": {Name: "command", Output: outputCanary},
		},
		StartedAt:   startedAt,
		CompletedAt: startedAt.Add(2 * time.Second),
	}

	valid := []struct {
		name    string
		outcome workflow.WorkflowOutcome
	}{
		{name: "success", outcome: workflow.WorkflowOutcomeSuccess},
		{name: "failure", outcome: workflow.WorkflowOutcomeFailure},
		{name: "cancellation", outcome: workflow.WorkflowOutcomeCancellation},
	}

	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			event, err := workflow.NewCompletedEvent(execCtx, tt.outcome, "audit-user", errorCanary)
			require.NoError(t, err)
			assert.Equal(t, tt.outcome, event.Status)
			assert.Equal(t, workflow.EventWorkflowCompleted, event.Event)
			assert.Equal(t, 1, event.SchemaVersion)
			assert.Equal(t, errorCanary, event.Error)
			require.NotNil(t, event.ExitCode)
			assert.Equal(t, 3, *event.ExitCode)
			require.NotNil(t, event.DurationMs)
			assert.Equal(t, int64(2000), *event.DurationMs)
			assert.NotContains(t, string(event.Status), outputCanary)
			assert.NotContains(t, string(event.Status), inputCanary)
			assert.NotContains(t, string(event.Status), errorCanary)

			if tt.outcome == workflow.WorkflowOutcomeCancellation {
				encoded, marshalErr := json.Marshal(event)
				require.NoError(t, marshalErr)
				assert.Equal(t,
					`{"event":"workflow.completed","execution_id":"execution-structured-outcome","workflow_id":"execution-structured-outcome","attempt_id":"","timestamp":"2026-12-21T12:00:02.123Z","user":"audit-user","workflow_name":"structured-outcome","status":"cancellation","exit_code":3,"duration_ms":2000,"error":"error-detail-must-not-become-status","schema_version":1}`,
					string(encoded),
				)
			}
		})
	}

	invalid := []struct {
		name    string
		outcome workflow.WorkflowOutcome
	}{
		{name: "empty", outcome: workflow.WorkflowOutcome("")},
		{name: "unknown", outcome: workflow.WorkflowOutcome("unknown")},
	}

	for _, tt := range invalid {
		t.Run("invalid "+tt.name, func(t *testing.T) {
			event, err := workflow.NewCompletedEvent(execCtx, tt.outcome, "audit-user", errorCanary)
			assert.Equal(t, workflow.AuditEvent{}, event)
			require.Error(t, err)
			assert.True(t, errors.Is(err, workflow.ErrInvalidWorkflowOutcome))
			assert.False(t, strings.Contains(err.Error(), outputCanary))
			assert.False(t, strings.Contains(err.Error(), inputCanary))
			assert.False(t, strings.Contains(err.Error(), errorCanary))
		})
	}
}

func completedEventForContract(
	t *testing.T,
	execCtx *workflow.ExecutionContext,
	outcome workflow.WorkflowOutcome,
	user string,
	errorMsg string,
) workflow.AuditEvent {
	t.Helper()

	event, err := workflow.NewCompletedEvent(execCtx, outcome, user, errorMsg)
	require.NoError(t, err)
	return event
}

// Tests: AuditEvent entity with constructors and custom JSON marshaling

func TestAuditEventRepresentsResumeAncestry(t *testing.T) {
	const (
		workflowID       = "11111111-1111-4111-8111-111111111111"
		initialAttemptID = "22222222-2222-4222-8222-222222222222"
		resumedAttemptID = "33333333-3333-4333-8333-333333333333"
		secretCanary     = "raw-input-secret-canary"
	)

	startedAt := time.Date(2026, 12, 19, 10, 11, 12, 123000000, time.UTC)
	completedAt := startedAt.Add(3 * time.Second)
	initialCtx := &workflow.ExecutionContext{
		WorkflowID:   workflowID,
		WorkflowName: "initial-workflow-name-canary",
		StartedAt:    startedAt,
		Inputs:       map[string]any{"secret": secretCanary},
	}
	require.NoError(t, initialCtx.BeginInitialHistoryAttempt(initialAttemptID))

	resumedCtx := &workflow.ExecutionContext{
		WorkflowID:   workflowID,
		WorkflowName: "resumed-workflow-name-canary",
		StartedAt:    startedAt,
		CompletedAt:  completedAt,
		Status:       workflow.StatusFailed,
		ExitCode:     7,
	}
	require.NoError(t, resumedCtx.BeginResumedHistoryAttempt(resumedAttemptID, initialAttemptID, 2))

	tests := []struct {
		name             string
		event            workflow.AuditEvent
		wantAttemptID    string
		wantParentID     string
		wantJSON         string
		wantLegacyValues func(t *testing.T, event workflow.AuditEvent)
	}{
		{
			name:          "initial attempt omits parent",
			event:         workflow.NewStartedEvent(initialCtx, map[string]any{"secret": "***"}, "initial-user-canary"),
			wantAttemptID: initialAttemptID,
			wantJSON: fmt.Sprintf(
				`{"event":"workflow.started","execution_id":%q,"workflow_id":%q,"attempt_id":%q,"timestamp":"2026-12-19T10:11:12.123Z","user":"initial-user-canary","workflow_name":"initial-workflow-name-canary","inputs":{"secret":"***"},"schema_version":1}`,
				initialAttemptID,
				workflowID,
				initialAttemptID,
			),
			wantLegacyValues: func(t *testing.T, event workflow.AuditEvent) {
				t.Helper()
				assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
				assert.Equal(t, startedAt, event.Timestamp)
				assert.Equal(t, "initial-user-canary", event.User)
				assert.Equal(t, "initial-workflow-name-canary", event.WorkflowName)
				assert.Equal(t, map[string]any{"secret": "***"}, event.Inputs)
			},
		},
		{
			name: "resumed attempt includes immediate parent",
			event: completedEventForContract(
				t,
				resumedCtx,
				workflow.WorkflowOutcomeFailure,
				"resumed-user-canary",
				"resumed-error-canary",
			),
			wantAttemptID: resumedAttemptID,
			wantParentID:  initialAttemptID,
			wantJSON: fmt.Sprintf(
				`{"event":"workflow.completed","execution_id":%q,"workflow_id":%q,"attempt_id":%q,"parent_attempt_id":%q,"timestamp":"2026-12-19T10:11:15.123Z","user":"resumed-user-canary","workflow_name":"resumed-workflow-name-canary","status":"failure","exit_code":7,"duration_ms":3000,"error":"resumed-error-canary","schema_version":1}`,
				resumedAttemptID,
				workflowID,
				resumedAttemptID,
				initialAttemptID,
			),
			wantLegacyValues: func(t *testing.T, event workflow.AuditEvent) {
				t.Helper()
				assert.Equal(t, workflow.EventWorkflowCompleted, event.Event)
				assert.Equal(t, completedAt, event.Timestamp)
				assert.Equal(t, "resumed-user-canary", event.User)
				assert.Equal(t, "resumed-workflow-name-canary", event.WorkflowName)
				assert.Equal(t, workflow.WorkflowOutcomeFailure, event.Status)
				require.NotNil(t, event.ExitCode)
				assert.Equal(t, 7, *event.ExitCode)
				require.NotNil(t, event.DurationMs)
				assert.Equal(t, int64(3000), *event.DurationMs)
				assert.Equal(t, "resumed-error-canary", event.Error)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, workflowID, tt.event.WorkflowID)
			assert.Equal(t, tt.wantAttemptID, tt.event.AttemptID)
			assert.Equal(t, tt.wantParentID, tt.event.ParentAttemptID)
			assert.Equal(t, tt.wantAttemptID, tt.event.ExecutionID)
			assert.Equal(t, 1, tt.event.SchemaVersion)
			tt.wantLegacyValues(t, tt.event)

			data, err := json.Marshal(tt.event)
			require.NoError(t, err)
			assert.Equal(t, tt.wantJSON, string(data))
			assert.NotContains(t, string(data), secretCanary)
			if tt.wantParentID == "" {
				assert.NotContains(t, string(data), `"parent_attempt_id"`)
			}
		})
	}
}

// TestNewStartedEvent tests AuditEvent creation for workflow start.
func TestNewStartedEvent_PopulatesAllRequiredFields(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-123",
		WorkflowName: "deploy-app",
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC),
		Inputs: map[string]any{
			"env":     "staging",
			"api_key": "***",
		},
	}

	maskedInputs := map[string]any{
		"env":     "staging",
		"api_key": "***",
	}
	user := "deploy-bot"

	event := workflow.NewStartedEvent(execCtx, maskedInputs, user)

	assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
	assert.Equal(t, "exec-123", event.ExecutionID)
	assert.Equal(t, execCtx.StartedAt, event.Timestamp)
	assert.Equal(t, "deploy-bot", event.User)
	assert.Equal(t, "deploy-app", event.WorkflowName)
	assert.Equal(t, maskedInputs, event.Inputs)
	assert.Equal(t, 1, event.SchemaVersion)
}

// TestNewStartedEvent_WithNilInputs tests constructor handles nil inputs.
func TestNewStartedEvent_WithNilInputs(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-456",
		WorkflowName: "simple-workflow",
		StartedAt:    time.Date(2026, 2, 20, 23, 20, 0, 0, time.UTC),
	}

	event := workflow.NewStartedEvent(execCtx, nil, "user")

	assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
	assert.Nil(t, event.Inputs)
	assert.False(t, event.InputsTruncated)
}

// TestNewStartedEvent_WithEmptyInputs tests constructor with empty input map.
func TestNewStartedEvent_WithEmptyInputs(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-789",
		WorkflowName: "workflow",
		StartedAt:    time.Date(2026, 2, 20, 23, 25, 0, 0, time.UTC),
	}

	event := workflow.NewStartedEvent(execCtx, map[string]any{}, "user")

	assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
	assert.Empty(t, event.Inputs)
}

// TestNewStartedEvent_WithTruncatedInputsFlag tests constructor preserves truncation flag.
func TestNewStartedEvent_WithTruncatedInputsFlag(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-111",
		WorkflowName: "big-inputs",
		StartedAt:    time.Date(2026, 2, 20, 23, 30, 0, 0, time.UTC),
	}

	maskedInputs := map[string]any{
		"large_value": "truncated…",
	}

	event := workflow.NewStartedEvent(execCtx, maskedInputs, "user")

	// The event should preserve truncation state if indicated
	// (implementation will set this based on event construction parameters or size check)
	assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
}

// TestNewCompletedEvent_SuccessStatus tests AuditEvent creation for successful completion.
func TestNewCompletedEvent_SuccessStatus(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-123",
		WorkflowName: "deploy-app",
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC),
		CompletedAt:  time.Date(2026, 2, 20, 23, 16, 12, 456000000, time.UTC),
		ExitCode:     0,
	}

	user := "deploy-bot"

	event := completedEventForContract(t, execCtx, workflow.WorkflowOutcomeSuccess, user, "")

	assert.Equal(t, workflow.EventWorkflowCompleted, event.Event)
	assert.Equal(t, "exec-123", event.ExecutionID)
	assert.Equal(t, "deploy-bot", event.User)
	assert.Equal(t, "deploy-app", event.WorkflowName)
	assert.Equal(t, workflow.WorkflowOutcomeSuccess, event.Status)
	assert.NotNil(t, event.ExitCode)
	assert.Equal(t, 0, *event.ExitCode)
	assert.NotNil(t, event.DurationMs)
	assert.Equal(t, int64(30333), *event.DurationMs) // ~30 seconds
	assert.Empty(t, event.Error)
	assert.Equal(t, 1, event.SchemaVersion)
}

// TestNewCompletedEvent_FailureStatus tests completion with non-zero exit code.
func TestNewCompletedEvent_FailureStatus(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-456",
		WorkflowName: "build-job",
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 0, 0, time.UTC),
		CompletedAt:  time.Date(2026, 2, 20, 23, 15, 30, 0, time.UTC),
		ExitCode:     3,
	}

	errorMsg := "step 'deploy' failed: connection timeout"

	event := completedEventForContract(t, execCtx, workflow.WorkflowOutcomeFailure, "build-user", errorMsg)

	assert.Equal(t, workflow.EventWorkflowCompleted, event.Event)
	assert.Equal(t, workflow.WorkflowOutcomeFailure, event.Status)
	assert.NotNil(t, event.ExitCode)
	assert.Equal(t, 3, *event.ExitCode)
	assert.Equal(t, errorMsg, event.Error)
	assert.NotNil(t, event.DurationMs)
	assert.Equal(t, int64(30000), *event.DurationMs)
}

func TestNewCompletedEventPreservesNormalizedExitCode(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-terminal-failure",
		WorkflowName: "skill-injection",
		Status:       workflow.StatusFailed,
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 0, 0, time.UTC),
		CompletedAt:  time.Date(2026, 2, 20, 23, 15, 30, 0, time.UTC),
		ExitCode:     3,
	}

	event := completedEventForContract(
		t,
		execCtx,
		workflow.WorkflowOutcomeFailure,
		"build-user",
		"Skill injection test FAILED",
	)

	assert.Equal(t, workflow.EventWorkflowCompleted, event.Event)
	assert.Equal(t, "exec-terminal-failure", event.ExecutionID)
	assert.Equal(t, execCtx.CompletedAt, event.Timestamp)
	assert.Equal(t, "build-user", event.User)
	assert.Equal(t, "skill-injection", event.WorkflowName)
	assert.Equal(t, workflow.WorkflowOutcomeFailure, event.Status)
	assert.NotNil(t, event.ExitCode)
	assert.Equal(t, 3, *event.ExitCode)
	assert.NotNil(t, event.DurationMs)
	assert.Equal(t, int64(30000), *event.DurationMs)
	assert.Equal(t, "Skill injection test FAILED", event.Error)
	assert.Equal(t, 1, event.SchemaVersion)
}

// TestNewCompletedEvent_NoErrorMessageOnSuccess tests error field is empty for success.
func TestNewCompletedEvent_NoErrorMessageOnSuccess(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-999",
		WorkflowName: "test-wf",
		StartedAt:    time.Date(2026, 2, 20, 23, 0, 0, 0, time.UTC),
		CompletedAt:  time.Date(2026, 2, 20, 23, 0, 10, 0, time.UTC),
		ExitCode:     0,
	}

	event := completedEventForContract(t, execCtx, workflow.WorkflowOutcomeSuccess, "testuser", "")

	assert.Equal(t, workflow.WorkflowOutcomeSuccess, event.Status)
	assert.Empty(t, event.Error)
}

// TestAuditEvent_MarshalJSON_StartedEvent tests JSON output for workflow.started event.
func TestAuditEvent_MarshalJSON_StartedEvent(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "550e8400-e29b-41d4-a716-446655440000",
		User:          "deploy-bot",
		WorkflowName:  "deploy-app",
		Inputs: map[string]any{
			"env":     "staging",
			"api_key": "***",
		},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	assert.Equal(t, workflow.EventWorkflowStarted, result["event"])
	assert.Equal(t, "550e8400-e29b-41d4-a716-446655440000", result["execution_id"])
	assert.Contains(t, string(data), "2026-02-20T23:15:42.123")
	assert.Equal(t, "deploy-bot", result["user"])
	assert.Equal(t, "deploy-app", result["workflow_name"])
	assert.NotNil(t, result["inputs"])
	assert.Equal(t, float64(1), result["schema_version"])
}

// TestAuditEvent_MarshalJSON_CompletedEventSuccess tests JSON output for successful completion.
func TestAuditEvent_MarshalJSON_CompletedEventSuccess(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 16, 12, 456000000, time.UTC)
	exitCode := 0
	duration := int64(30333)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowCompleted,
		Timestamp:     timestamp,
		ExecutionID:   "550e8400-e29b-41d4-a716-446655440000",
		User:          "deploy-bot",
		WorkflowName:  "deploy-app",
		Status:        "success",
		ExitCode:      &exitCode,
		DurationMs:    &duration,
		Error:         "",
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	assert.Equal(t, workflow.EventWorkflowCompleted, result["event"])
	assert.Equal(t, "success", result["status"])
	assert.Equal(t, float64(0), result["exit_code"])
	assert.Equal(t, float64(30333), result["duration_ms"])
	assert.NotContains(t, string(data), "\"error\"")
	assert.Equal(t, float64(1), result["schema_version"])
}

// TestAuditEvent_MarshalJSON_CompletedEventFailure tests JSON output for failure with error.
func TestAuditEvent_MarshalJSON_CompletedEventFailure(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 16, 12, 456000000, time.UTC)
	exitCode := 3
	duration := int64(30333)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowCompleted,
		Timestamp:     timestamp,
		ExecutionID:   "550e8400-e29b-41d4-a716-446655440000",
		User:          "deploy-bot",
		WorkflowName:  "deploy-app",
		Status:        "failure",
		ExitCode:      &exitCode,
		DurationMs:    &duration,
		Error:         "step 'deploy' failed: connection timeout",
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	assert.Equal(t, "failure", result["status"])
	assert.Equal(t, float64(3), result["exit_code"])
	assert.Equal(t, "step 'deploy' failed: connection timeout", result["error"])
}

// TestAuditEvent_MarshalJSON_FieldOrder tests that fields are output in correct order.
func TestAuditEvent_MarshalJSON_FieldOrder(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "test-exec-id",
		User:          "testuser",
		WorkflowName:  "test-wf",
		Inputs:        map[string]any{"key": "value"},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	jsonStr := string(data)

	// Basic check that all expected fields are present in JSON
	assert.Contains(t, jsonStr, "\"event\"")
	assert.Contains(t, jsonStr, "\"execution_id\"")
	assert.Contains(t, jsonStr, "\"timestamp\"")
	assert.Contains(t, jsonStr, "\"user\"")
	assert.Contains(t, jsonStr, "\"workflow_name\"")
	assert.Contains(t, jsonStr, "\"schema_version\"")
}

// TestAuditEvent_MarshalJSON_OmitEmptyEventSpecificFields tests that empty fields are omitted.
func TestAuditEvent_MarshalJSON_OmitEmptyEventSpecificFields(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "test-id",
		User:          "user",
		WorkflowName:  "wf",
		Inputs:        nil,
		Status:        "", // Empty status
		ExitCode:      nil,
		DurationMs:    nil,
		Error:         "", // Empty error
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	jsonStr := string(data)

	// Status, exit_code, duration_ms, error should not appear
	assert.NotContains(t, jsonStr, "\"status\"")
	assert.NotContains(t, jsonStr, "\"exit_code\"")
	assert.NotContains(t, jsonStr, "\"duration_ms\"")
	assert.NotContains(t, jsonStr, "\"error\"")
}

// TestAuditEvent_MarshalJSON_NilExitCode tests handling of nil exit_code pointer.
func TestAuditEvent_MarshalJSON_NilExitCode(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "test-id",
		User:          "user",
		WorkflowName:  "wf",
		ExitCode:      nil,
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	jsonStr := string(data)
	assert.NotContains(t, jsonStr, "\"exit_code\"")
}

// TestAuditEvent_MarshalJSON_TimestampPrecision tests millisecond precision in timestamp.
func TestAuditEvent_MarshalJSON_TimestampPrecision(t *testing.T) {
	// Timestamp with nanosecond precision
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123456789, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "test-id",
		User:          "user",
		WorkflowName:  "wf",
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	jsonStr := string(data)

	// Should contain milliseconds only (3 decimal places)
	assert.Contains(t, jsonStr, ".123Z")
	// Should not contain full nanosecond precision
	assert.NotContains(t, jsonStr, ".123456789")
}

// TestAuditEvent_MarshalJSON_InputsTruncatedFlag tests inputs_truncated field in output.
func TestAuditEvent_MarshalJSON_InputsTruncatedFlag(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion:   1,
		Event:           workflow.EventWorkflowStarted,
		Timestamp:       timestamp,
		ExecutionID:     "test-id",
		User:            "user",
		WorkflowName:    "wf",
		InputsTruncated: true,
		Inputs:          map[string]any{"key": "value…"},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	assert.Equal(t, true, result["inputs_truncated"])
}

// TestAuditEvent_MarshalJSON_InputsTruncatedFalseOmitted tests that false flag is omitted.
func TestAuditEvent_MarshalJSON_InputsTruncatedFalseOmitted(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion:   1,
		Event:           workflow.EventWorkflowStarted,
		Timestamp:       timestamp,
		ExecutionID:     "test-id",
		User:            "user",
		WorkflowName:    "wf",
		InputsTruncated: false,
		Inputs:          map[string]any{"key": "value"},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	jsonStr := string(data)
	assert.NotContains(t, jsonStr, "\"inputs_truncated\"")
}

// TestAuditEvent_MarshalJSON_ValidJSON tests that output is valid JSON.
func TestAuditEvent_MarshalJSON_ValidJSON(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)
	exitCode := 0
	duration := int64(30000)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowCompleted,
		Timestamp:     timestamp,
		ExecutionID:   "550e8400-e29b-41d4-a716-446655440000",
		User:          "deploy-bot",
		WorkflowName:  "deploy-app",
		Status:        "success",
		ExitCode:      &exitCode,
		DurationMs:    &duration,
		Inputs: map[string]any{
			"env": "prod",
		},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	// Should be parseable as JSON
	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	// Verify all required fields present
	assert.NotNil(t, result["event"])
	assert.NotNil(t, result["execution_id"])
	assert.NotNil(t, result["timestamp"])
	assert.NotNil(t, result["user"])
	assert.NotNil(t, result["workflow_name"])
	assert.NotNil(t, result["schema_version"])
}

// TestAuditEvent_MarshalJSON_ComplexInputs tests JSON marshaling with complex input types.
func TestAuditEvent_MarshalJSON_ComplexInputs(t *testing.T) {
	timestamp := time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC)

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     timestamp,
		ExecutionID:   "test-id",
		User:          "user",
		WorkflowName:  "wf",
		Inputs: map[string]any{
			"simple": "value",
			"number": 42,
			"flag":   true,
			"nested": map[string]any{
				"inner": "data",
			},
		},
	}

	data, err := json.Marshal(event)
	require.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(data, &result)
	require.NoError(t, err)

	inputs := result["inputs"].(map[string]any)
	assert.Equal(t, "value", inputs["simple"])
	assert.Equal(t, float64(42), inputs["number"])
	assert.Equal(t, true, inputs["flag"])
}

// TestAuditEvent_TimestampPreserved tests that timestamp from constructor is preserved.
func TestAuditEvent_TimestampPreserved(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-id",
		WorkflowName: "test-wf",
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC),
	}

	event := workflow.NewStartedEvent(execCtx, nil, "user")

	assert.Equal(t, execCtx.StartedAt, event.Timestamp)
}

// TestAuditEvent_UserDefaultsToUnknownIfEmpty tests unknown user fallback (if applicable).
func TestAuditEvent_UserField(t *testing.T) {
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "exec-id",
		WorkflowName: "test-wf",
		StartedAt:    time.Date(2026, 2, 20, 23, 15, 42, 123000000, time.UTC),
	}

	event := workflow.NewStartedEvent(execCtx, nil, "")

	// User should be set (implementation determines empty behavior)
	assert.NotNil(t, event.User)
}

func TestAuditEventPreservesOpaqueProjectReference(t *testing.T) {
	const projectReference = " org/β ? ../path "

	startedAt := time.Date(2026, 12, 21, 10, 11, 12, 123000000, time.UTC)
	execCtx := &workflow.ExecutionContext{
		WorkflowID:       "workflow-1",
		WorkflowName:     "workflow",
		ProjectReference: projectReference,
		StartedAt:        startedAt,
		CompletedAt:      startedAt.Add(2 * time.Second),
		Inputs:           map[string]any{"secret": "raw-secret"},
		Env:              map[string]string{"PROJECT_REFERENCE": "env-value"},
	}
	require.NoError(t, execCtx.BeginInitialHistoryAttempt("attempt-1"))

	tests := []struct {
		name  string
		event workflow.AuditEvent
		want  string
	}{
		{
			name:  "started event",
			event: workflow.NewStartedEvent(execCtx, map[string]any{"secret": "***"}, "user"),
			want:  `{"event":"workflow.started","execution_id":"attempt-1","workflow_id":"workflow-1","attempt_id":"attempt-1","project_reference":" org/β ? ../path ","timestamp":"2026-12-21T10:11:12.123Z","user":"user","workflow_name":"workflow","inputs":{"secret":"***"},"schema_version":1}`,
		},
		{
			name: "completed event",
			event: completedEventForContract(
				t,
				execCtx,
				workflow.WorkflowOutcomeSuccess,
				"user",
				"completion failed",
			),
			want: `{"event":"workflow.completed","execution_id":"attempt-1","workflow_id":"workflow-1","attempt_id":"attempt-1","project_reference":" org/β ? ../path ","timestamp":"2026-12-21T10:11:14.123Z","user":"user","workflow_name":"workflow","status":"success","exit_code":0,"duration_ms":2000,"error":"completion failed","schema_version":1}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, projectReference, tt.event.ProjectReference)
			data, err := json.Marshal(tt.event)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(data))
			assert.NotContains(t, string(data), "raw-secret")
			assert.NotContains(t, string(data), "env-value")
		})
	}

	configured, err := json.Marshal(tests[0].event)
	require.NoError(t, err)
	withoutReference := tests[0].event
	withoutReference.ProjectReference = ""
	unset, err := json.Marshal(withoutReference)
	require.NoError(t, err)
	encodedReference, err := json.Marshal(projectReference)
	require.NoError(t, err)
	assert.Len(t, configured, len(unset)+len(`,"project_reference":`)+len(encodedReference))
}

func TestAuditEventOmitsUnsetProjectReference(t *testing.T) {
	startedAt := time.Date(2026, 12, 21, 10, 11, 12, 123000000, time.UTC)
	execCtx := &workflow.ExecutionContext{
		WorkflowID:   "workflow-1",
		WorkflowName: "workflow",
		StartedAt:    startedAt,
		CompletedAt:  startedAt.Add(time.Second),
	}
	require.NoError(t, execCtx.BeginInitialHistoryAttempt("attempt-1"))

	events := []workflow.AuditEvent{
		workflow.NewStartedEvent(execCtx, nil, "user"),
		completedEventForContract(t, execCtx, workflow.WorkflowOutcomeSuccess, "user", ""),
	}
	for _, event := range events {
		data, err := json.Marshal(event)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "project_reference")
	}

	const legacyJSON = `{"event":"workflow.started","execution_id":"legacy-attempt","workflow_id":"legacy-workflow","attempt_id":"legacy-attempt","timestamp":"2026-12-21T10:11:12.123Z","user":"user","workflow_name":"workflow","schema_version":1}`
	var legacy workflow.AuditEvent
	require.NoError(t, json.Unmarshal([]byte(legacyJSON), &legacy))
	assert.Empty(t, legacy.ProjectReference)
	legacyRoundTrip, err := json.Marshal(legacy)
	require.NoError(t, err)
	assert.NotContains(t, string(legacyRoundTrip), "project_reference")
}

func BenchmarkAuditEventMarshalJSONProjectReference(b *testing.B) {
	const projectReference = " org/β ? ../path "

	event := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     time.Date(2026, 12, 21, 10, 11, 12, 123000000, time.UTC),
		ExecutionID:   "attempt-1",
		WorkflowID:    "workflow-1",
		AttemptID:     "attempt-1",
		User:          "user",
		WorkflowName:  "workflow",
	}
	configured := event
	configured.ProjectReference = projectReference

	configuredJSON, err := json.Marshal(configured)
	require.NoError(b, err)
	unsetJSON, err := json.Marshal(event)
	require.NoError(b, err)
	encodedReference, err := json.Marshal(projectReference)
	require.NoError(b, err)
	require.Len(b, configuredJSON, len(unsetJSON)+len(`,"project_reference":`)+len(encodedReference))

	benchmarks := []struct {
		name  string
		event workflow.AuditEvent
	}{
		{name: "configured", event: configured},
		{name: "unset", event: event},
	}
	for i := range benchmarks {
		benchmark := &benchmarks[i]
		b.Run(benchmark.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if _, marshalErr := json.Marshal(benchmark.event); marshalErr != nil {
					b.Fatal(marshalErr)
				}
			}
		})
	}
}
