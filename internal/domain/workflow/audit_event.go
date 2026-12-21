package workflow

import (
	"bytes"
	"encoding/json"
	"time"
)

const (
	EventWorkflowStarted   = "workflow.started"
	EventWorkflowCompleted = "workflow.completed"
	EventWorkflowFailed    = "workflow.failed"
	EventStepStarted       = "step.started"
	EventStepCompleted     = "step.completed"
	EventStepFailed        = "step.failed"
	EventStepRetrying      = "step.retrying"
	auditSchemaVersion     = 1
)

// AuditEvent represents a single audit trail entry for a workflow execution.
// Two events are emitted per execution: workflow.started and workflow.completed.
type AuditEvent struct {
	SchemaVersion    int            `json:"schema_version"`
	Event            string         `json:"event"`
	Timestamp        time.Time      `json:"timestamp"`
	ExecutionID      string         `json:"execution_id"`
	WorkflowID       string         `json:"workflow_id"`
	AttemptID        string         `json:"attempt_id"`
	ParentAttemptID  string         `json:"parent_attempt_id,omitempty"`
	ProjectReference string         `json:"project_reference,omitempty"`
	User             string         `json:"user"`
	WorkflowName     string         `json:"workflow_name"`
	Inputs           map[string]any `json:"inputs,omitempty"`
	InputsTruncated  bool           `json:"inputs_truncated,omitempty"`
	Status           string         `json:"status,omitempty"`
	ExitCode         *int           `json:"exit_code,omitempty"`
	DurationMs       *int64         `json:"duration_ms,omitempty"`
	Error            string         `json:"error,omitempty"`
}

// NewStartedEvent creates an audit event for workflow start.
// Inputs should already be secret-masked by the caller.
// Called immediately after ExecutionContext creation, before WorkflowStart hooks.
func NewStartedEvent(execCtx *ExecutionContext, maskedInputs map[string]any, user string) AuditEvent {
	event := newAuditEvent(execCtx, EventWorkflowStarted, execCtx.StartedAt, user)
	event.Inputs = maskedInputs
	return event
}

// NewCompletedEvent creates an audit event for workflow completion.
func NewCompletedEvent(execCtx *ExecutionContext, user, errorMsg string) AuditEvent {
	status := "success"
	if execCtx.Status == StatusFailed || execCtx.Status == StatusCancelled || execCtx.ExitCode != 0 {
		status = "failure"
	}

	exitCode := execCtx.ExitCode
	if status == "failure" && exitCode == 0 {
		exitCode = 3
	}
	durationMs := execCtx.CompletedAt.Sub(execCtx.StartedAt).Milliseconds()

	event := newAuditEvent(execCtx, EventWorkflowCompleted, execCtx.CompletedAt, user)
	event.Status = status
	event.ExitCode = &exitCode
	event.DurationMs = &durationMs
	event.Error = errorMsg
	return event
}

func newAuditEvent(execCtx *ExecutionContext, name string, timestamp time.Time, user string) AuditEvent {
	attemptID, _, parentID, _ := execCtx.GetHistoryAttempt()
	executionID := attemptID
	if executionID == "" {
		executionID = execCtx.WorkflowID
	}
	return AuditEvent{
		SchemaVersion:    auditSchemaVersion,
		Event:            name,
		Timestamp:        timestamp,
		ExecutionID:      executionID,
		WorkflowID:       execCtx.WorkflowID,
		AttemptID:        attemptID,
		ParentAttemptID:  parentID,
		ProjectReference: execCtx.ProjectReference,
		User:             user,
		WorkflowName:     execCtx.WorkflowName,
	}
}

// MarshalJSON produces ordered JSON with millisecond timestamp precision.
func (e AuditEvent) MarshalJSON() ([]byte, error) { //nolint:gocritic // hugeParam: value receiver required so json.Marshal(event) invokes custom marshaler
	var buf bytes.Buffer
	buf.WriteByte('{')

	writeJSONField(&buf, "event", e.Event, false)
	writeJSONField(&buf, "execution_id", e.ExecutionID, true)
	writeJSONField(&buf, "workflow_id", e.WorkflowID, true)
	writeJSONField(&buf, "attempt_id", e.AttemptID, true)
	if e.ParentAttemptID != "" {
		writeJSONField(&buf, "parent_attempt_id", e.ParentAttemptID, true)
	}
	if e.ProjectReference != "" {
		writeJSONField(&buf, "project_reference", e.ProjectReference, true)
	}
	writeJSONField(&buf, "timestamp", e.Timestamp.Format("2006-01-02T15:04:05.000Z07:00"), true)
	writeJSONField(&buf, "user", e.User, true)
	writeJSONField(&buf, "workflow_name", e.WorkflowName, true)

	if e.Inputs != nil {
		writeJSONField(&buf, "inputs", e.Inputs, true)
	}
	if e.InputsTruncated {
		writeJSONField(&buf, "inputs_truncated", true, true)
	}
	if e.Status != "" {
		writeJSONField(&buf, "status", e.Status, true)
	}
	if e.ExitCode != nil {
		writeJSONField(&buf, "exit_code", int64(*e.ExitCode), true)
	}
	if e.DurationMs != nil {
		writeJSONField(&buf, "duration_ms", *e.DurationMs, true)
	}
	if e.Error != "" {
		writeJSONField(&buf, "error", e.Error, true)
	}

	writeJSONField(&buf, "schema_version", int64(e.SchemaVersion), true)

	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func writeJSONField(buf *bytes.Buffer, key string, value any, comma bool) {
	if comma {
		buf.WriteByte(',')
	}
	keyBytes, _ := json.Marshal(key)
	valBytes, _ := json.Marshal(value)
	buf.Write(keyBytes)
	buf.WriteByte(':')
	buf.Write(valBytes)
}
