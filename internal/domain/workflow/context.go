package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

// ExecutionStatus represents the status of a workflow execution.
type ExecutionStatus string

const (
	StatusPending   ExecutionStatus = "pending"
	StatusRunning   ExecutionStatus = "running"
	StatusCompleted ExecutionStatus = "completed"
	StatusFailed    ExecutionStatus = "failed"
	StatusCancelled ExecutionStatus = "cancelled"
)

var ErrInvalidHistoryAttempt = errors.New("invalid history attempt")

func (s ExecutionStatus) String() string {
	return string(s)
}

// StepState holds the execution state of a single step.
type StepState struct {
	Name        string
	Status      ExecutionStatus
	Output      string
	Stderr      string
	ExitCode    int
	Attempt     int
	Error       string
	StartedAt   time.Time
	CompletedAt time.Time
	Response    map[string]any // parsed JSON response from agent steps
	JSON        any            // parsed JSON output when output_format: json is specified (map[string]any or []any)
	// F033: Conversation mode fields
	Conversation    *ConversationState // conversation history and state (nil for non-conversation steps)
	TokensUsed      int                // total tokens used
	TokensInput     int                // input tokens (from provider JSON or estimation)
	TokensOutput    int                // output tokens (from provider JSON or estimation)
	TokensEstimated bool               // true if token counts are estimates, false if from provider
	CostUSD         *float64           `json:",omitempty"` // what the provider charged for this step, in USD (nil when unreported)
	Model           string             `json:",omitempty"` // model the provider ran the step with (empty when unreported)

	// C019: Output streaming fields for memory management
	OutputPath string // Path to temp file if output was streamed (empty if in-memory)
	StderrPath string // Path to temp file if stderr was streamed (empty if in-memory)
	Truncated  bool   // True if output was truncated (not streamed)

	// C069: Structured output from custom step types, accessible via {{states.step_name.Data.key}}
	Data map[string]any

	// F082: Filtered human-readable output for display; not persisted (derivable from Output).
	DisplayOutput string `json:"-"`
}

// UnmarshalJSON preserves precise numbers in Response without changing how
// other step fields (including JSON and Data) are decoded.
func (s *StepState) UnmarshalJSON(data []byte) error {
	type stepState StepState
	saved := struct {
		*stepState
		Response json.RawMessage
	}{stepState: (*stepState)(s)}
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("decode step state: %w", err)
	}
	if saved.Response == nil {
		return nil
	}
	value, err := DecodeResponseValue(saved.Response)
	if err != nil {
		return err
	}
	response, ok := value.(map[string]any)
	if !ok && value != nil {
		return errors.New("step response must be a JSON object or null")
	}
	s.Response = response
	return nil
}

// DecodeResponseValue uses the same numeric representation for live operation
// outputs and reloaded responses. Keep ordinary numbers as float64 for existing
// consumers, but preserve large integer tokens before rounding can occur.
func DecodeResponseValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode response value: %w", err)
	}
	return responseValue(value), nil
}

func responseValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil && (n >= 1<<53 || n <= -(1<<53)) {
			return n
		}
		if n, err := v.Float64(); err == nil && n > -(1<<53) && n < 1<<53 {
			return n
		}
	case map[string]any:
		for key, item := range v {
			v[key] = responseValue(item)
		}
	case []any:
		for i, item := range v {
			v[i] = responseValue(item)
		}
	}
	return value
}

// LoopContext holds the current loop iteration state.
type LoopContext struct {
	Item   any          // current item value (for_each)
	Index  int          // 0-based iteration index
	First  bool         // true on first iteration
	Last   bool         // true on last iteration (for_each only)
	Length int          // total items count (for_each only, -1 for while)
	Parent *LoopContext // reference to enclosing loop (F043: nested loops)
}

// ExecutionContext holds the runtime state of a workflow execution.
// Thread-safe for concurrent access during parallel execution.
type ExecutionContext struct {
	mu                      sync.RWMutex // protects concurrent map access
	WorkflowID              string
	WorkflowName            string
	ProjectReference        string `json:",omitempty"`
	PackName                string `json:",omitempty"` // pack the workflow was loaded from; empty for a local workflow
	PackDir                 string `json:",omitempty"` // installation directory of PackName, so bare child calls stay in it
	ParentRunID             string // non-empty when this run was spawned by a call_workflow step
	Status                  ExecutionStatus
	CurrentStep             string
	ExitCode                int // process exit code propagated from terminal steps (FR-004)
	Inputs                  map[string]any
	States                  map[string]StepState
	Env                     map[string]string
	StartedAt               time.Time
	UpdatedAt               time.Time
	CompletedAt             time.Time
	CurrentLoop             *LoopContext // current loop iteration context (nil when not in a loop)
	CallStack               []string     // active workflow names for circular detection (F023)
	HistoryRecordID         string
	HistoryAttempt          int
	PreviousHistoryRecordID string
	HistoryRecorded         bool
	historyFinalizing       bool
	completionAuditStarted  bool
}

func (c *ExecutionContext) BeginInitialHistoryAttempt(recordID string) error {
	if recordID == "" {
		return ErrInvalidHistoryAttempt
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.historyFinalizing {
		return ErrInvalidHistoryAttempt
	}
	c.beginHistoryAttempt(recordID, "", 1)
	return nil
}

func (c *ExecutionContext) BeginResumedHistoryAttempt(recordID, resumedFromID string, attempt int) error {
	if recordID == "" || resumedFromID == "" || attempt < 2 {
		return ErrInvalidHistoryAttempt
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.historyFinalizing {
		return ErrInvalidHistoryAttempt
	}
	c.beginHistoryAttempt(recordID, resumedFromID, attempt)
	return nil
}

func (c *ExecutionContext) GetHistoryAttempt() (recordID string, attempt int, resumedFromID string, recorded bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.HistoryRecordID, c.HistoryAttempt, c.PreviousHistoryRecordID, c.HistoryRecorded
}

func (c *ExecutionContext) TryBeginHistoryFinalization() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.HistoryRecordID == "" || c.HistoryAttempt < 1 || c.HistoryRecorded || c.historyFinalizing {
		return false
	}
	c.historyFinalizing = true
	return true
}

func (c *ExecutionContext) FinishHistoryFinalization(recorded bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.historyFinalizing {
		return
	}
	c.HistoryRecorded = recorded
	c.historyFinalizing = false
}

func (c *ExecutionContext) TryBeginCompletionAudit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.HistoryRecordID == "" || c.HistoryAttempt < 1 || c.completionAuditStarted {
		return false
	}
	c.completionAuditStarted = true
	return true
}

func (c *ExecutionContext) beginHistoryAttempt(recordID, resumedFromID string, attempt int) {
	c.HistoryRecordID = recordID
	c.HistoryAttempt = attempt
	c.PreviousHistoryRecordID = resumedFromID
	c.HistoryRecorded = false
	c.historyFinalizing = false
	c.completionAuditStarted = false
}

// NewExecutionContext creates a new execution context.
func NewExecutionContext(workflowID, workflowName string) *ExecutionContext {
	now := time.Now()
	return &ExecutionContext{
		WorkflowID:   workflowID,
		WorkflowName: workflowName,
		Status:       StatusPending,
		Inputs:       make(map[string]any),
		States:       make(map[string]StepState),
		Env:          make(map[string]string),
		StartedAt:    now,
		UpdatedAt:    now,
	}
}

// SetInput sets an input value.
func (c *ExecutionContext) SetInput(key string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Inputs[key] = value
	c.UpdatedAt = time.Now()
}

// GetInputs returns a snapshot of the input map. Values are retained as-is;
// validation deep-copies nested values before processing them.
func (c *ExecutionContext) GetInputs() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make(map[string]any, len(c.Inputs))
	for key, value := range c.Inputs {
		result[key] = value
	}
	return result
}

// GetInput retrieves an input value.
func (c *ExecutionContext) GetInput(key string) (any, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	val, ok := c.Inputs[key]
	return val, ok
}

// SetStepState sets the state of a step.
func (c *ExecutionContext) SetStepState(stepName string, state StepState) { //nolint:gocritic // hugeParam: StepState passed by value to avoid pointer indirection overhead
	c.mu.Lock()
	defer c.mu.Unlock()
	c.States[stepName] = state
	c.UpdatedAt = time.Now()
}

// DeleteStepState removes the state of a step if it exists; no-op on missing key.
func (c *ExecutionContext) DeleteStepState(stepName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.States[stepName]; ok {
		delete(c.States, stepName)
		c.UpdatedAt = time.Now()
	}
}

// GetStepState retrieves the state of a step.
func (c *ExecutionContext) GetStepState(stepName string) (StepState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.States[stepName]
	return state, ok
}

// GetAllStepStates returns a copy of all step states.
func (c *ExecutionContext) GetAllStepStates() map[string]StepState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// Return a copy to prevent concurrent access to the map
	states := make(map[string]StepState, len(c.States))
	for k, v := range c.States { //nolint:gocritic // rangeValCopy: defensive copy required for thread-safety, consistent with value-semantic design (see SetStepState)
		states[k] = v
	}
	return states
}

// GetStatus returns the current execution status.
func (c *ExecutionContext) GetStatus() ExecutionStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Status
}

// SetStatus updates the execution status.
func (c *ExecutionContext) SetStatus(s ExecutionStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Status = s
	c.UpdatedAt = time.Now()
}

// GetCompletedAt returns the completion time.
func (c *ExecutionContext) GetCompletedAt() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.CompletedAt
}

// SetCompletedAt updates CompletedAt and UpdatedAt.
func (c *ExecutionContext) SetCompletedAt(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.CompletedAt = t
	c.UpdatedAt = time.Now()
}

// GetCurrentStep returns the name of the step currently executing.
func (c *ExecutionContext) GetCurrentStep() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.CurrentStep
}

// GetUpdatedAt returns the last update time.
func (c *ExecutionContext) GetUpdatedAt() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.UpdatedAt
}

// PushCallStack adds a workflow name to the call stack.
// Used when entering a sub-workflow to track the call chain.
func (c *ExecutionContext) PushCallStack(workflowName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.CallStack = append(c.CallStack, workflowName)
	c.UpdatedAt = time.Now()
}

// PopCallStack removes the last workflow name from the call stack.
// Used when exiting a sub-workflow. Does nothing if stack is empty.
func (c *ExecutionContext) PopCallStack() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.CallStack) > 0 {
		c.CallStack = c.CallStack[:len(c.CallStack)-1]
		c.UpdatedAt = time.Now()
	}
}

// IsInCallStack checks if a workflow name is already in the call stack.
// Used to detect circular workflow calls.
func (c *ExecutionContext) IsInCallStack(workflowName string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, name := range c.CallStack {
		if name == workflowName {
			return true
		}
	}
	return false
}

// CallStackDepth returns the current depth of the call stack.
// Used to enforce maximum nesting depth for sub-workflows.
func (c *ExecutionContext) CallStackDepth() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.CallStack)
}

// PersistenceSnapshot retains the inputs and step results needed to resume without
// replaying completed work. It is private execution state, not an audit or telemetry
// payload; stores must protect it with owner-only permissions.
// Maps and call-stack storage are copied under the lock. Nested values are retained
// as-is, matching GetInputs and GetAllStepStates; callers must not mutate them.
// Error diagnostics remain sanitized before they can reach execution history.
func (c *ExecutionContext) PersistenceSnapshot() *ExecutionContext {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snapshot := &ExecutionContext{
		WorkflowID: c.WorkflowID, WorkflowName: c.WorkflowName, ProjectReference: c.ProjectReference,
		PackName: c.PackName, PackDir: c.PackDir, ParentRunID: c.ParentRunID,
		Status: c.Status, CurrentStep: c.CurrentStep, ExitCode: c.ExitCode,
		Inputs: maps.Clone(c.Inputs), Env: maps.Clone(c.Env), States: make(map[string]StepState, len(c.States)),
		CurrentLoop: c.CurrentLoop,
		StartedAt:   c.StartedAt, UpdatedAt: c.UpdatedAt, CompletedAt: c.CompletedAt,
		CallStack:       slices.Clone(c.CallStack),
		HistoryRecordID: c.HistoryRecordID, HistoryAttempt: c.HistoryAttempt,
		PreviousHistoryRecordID: c.PreviousHistoryRecordID, HistoryRecorded: c.HistoryRecorded,
	}
	for name := range c.States {
		state := c.States[name]
		// Match complete diagnostics only. A prefix or suffix can contain private provider data.
		switch state.Error {
		case "", "context canceled", "context deadline exceeded", "execution timed out",
			"github.get_issue: failed to decode gh response",
			"github.get_pr: failed to decode gh response",
			"github.list_comments: failed to decode gh response":
		default:
			state.Error = "step execution failed"
		}
		if state.Status == StatusFailed && state.Response["write_outcome_unknown"] == true {
			state.Error = "verify the write outcome before retrying"
		}
		state.DisplayOutput = ""
		snapshot.States[name] = state
	}
	return snapshot
}
