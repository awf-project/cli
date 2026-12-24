package application

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"sync"
	"testing"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type correlationSpanKey struct{}

type correlationTestSpan struct {
	parent     *correlationTestSpan
	name       string
	mu         sync.Mutex
	attributes map[string]any
	timeline   *correlationTimeline
}

func (s *correlationTestSpan) End() {}

func (s *correlationTestSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attributes[key] = value
	if s.timeline != nil {
		s.timeline.record("span.attribute:" + s.name + ":" + key)
	}
}

func (*correlationTestSpan) RecordError(error) {}
func (*correlationTestSpan) SetErrorStatus()   {}
func (*correlationTestSpan) AddEvent(string)   {}

func (s *correlationTestSpan) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.attributes)
}

type correlationTestTracer struct {
	mu                 sync.Mutex
	spans              []*correlationTestSpan
	timeline           *correlationTimeline
	returnFreshContext bool
}

func (t *correlationTestTracer) Start(ctx context.Context, name string) (context.Context, ports.Span) {
	parent, _ := ctx.Value(correlationSpanKey{}).(*correlationTestSpan)
	span := &correlationTestSpan{parent: parent, name: name, attributes: make(map[string]any), timeline: t.timeline}
	if t.timeline != nil {
		correlation, ok := attemptCorrelationFromContext(ctx)
		if ok {
			t.timeline.record("span.start:" + name + ":" + correlation.attemptID)
		} else {
			t.timeline.record("span.start:" + name)
		}
	}
	t.mu.Lock()
	t.spans = append(t.spans, span)
	t.mu.Unlock()
	if t.returnFreshContext {
		return context.Background(), span
	}
	return context.WithValue(ctx, correlationSpanKey{}, span), span
}

type correlationTimeline struct {
	mu     sync.Mutex
	events []string
}

func (t *correlationTimeline) record(event string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
}

func (t *correlationTimeline) index(event string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	for index, actual := range t.events {
		if actual == event {
			return index
		}
	}
	return -1
}

type correlationOrderingStore struct {
	base       ports.StateStore
	timeline   *correlationTimeline
	allocation sync.Once
}

func (s *correlationOrderingStore) Save(ctx context.Context, state *workflow.ExecutionContext) error {
	if err := s.base.Save(ctx, state); err != nil {
		return err
	}
	if recordID, attempt, _, _ := state.GetHistoryAttempt(); recordID != "" && attempt > 0 {
		s.allocation.Do(func() { s.timeline.record("allocation.save") })
	}
	return nil
}

func (s *correlationOrderingStore) Load(ctx context.Context, workflowID string) (*workflow.ExecutionContext, error) {
	return s.base.Load(ctx, workflowID)
}

func (s *correlationOrderingStore) Delete(ctx context.Context, workflowID string) error {
	return s.base.Delete(ctx, workflowID)
}

func (s *correlationOrderingStore) List(ctx context.Context) ([]string, error) {
	return s.base.List(ctx)
}

type correlationAuditWriter struct{ events []workflow.AuditEvent }

func (w *correlationAuditWriter) Write(_ context.Context, event *workflow.AuditEvent) error {
	w.events = append(w.events, *event)
	return nil
}

func (*correlationAuditWriter) Close() error { return nil }

func (t *correlationTestTracer) snapshot() []*correlationTestSpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*correlationTestSpan(nil), t.spans...)
}

type correlationTestPublisher struct {
	mu     sync.Mutex
	events []*pluginmodel.DomainEvent
	err    error
}

func (p *correlationTestPublisher) Publish(_ context.Context, event *pluginmodel.DomainEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return p.err
}

func (*correlationTestPublisher) Close() error { return nil }

func (p *correlationTestPublisher) snapshot() []*pluginmodel.DomainEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*pluginmodel.DomainEvent(nil), p.events...)
}

func TestAttemptCorrelationProjectsConsistentFields(t *testing.T) {
	correlationType := reflect.TypeOf(attemptCorrelation{})
	wantFields := []struct {
		name string
		kind reflect.Kind
	}{
		{name: "workflowID", kind: reflect.String},
		{name: "attemptID", kind: reflect.String},
		{name: "parentAttemptID", kind: reflect.String},
		{name: "projectReference", kind: reflect.String},
		{name: "workflowAttempt", kind: reflect.Int},
	}
	require.Equal(t, len(wantFields), correlationType.NumField())
	for index, want := range wantFields {
		field := correlationType.Field(index)
		assert.Equal(t, want.name, field.Name)
		assert.Equal(t, want.kind, field.Type.Kind())
		assert.False(t, field.IsExported())
	}

	tests := []struct {
		name             string
		workflowID       string
		attemptID        string
		parentAttemptID  string
		workflowAttempt  int
		initialize       func(*workflow.ExecutionContext) error
		wantParentOnSpan bool
	}{
		{
			name:            "initial attempt omits parent",
			workflowID:      "workflow-fresh",
			attemptID:       "attempt-fresh",
			workflowAttempt: 1,
			initialize: func(execCtx *workflow.ExecutionContext) error {
				return execCtx.BeginInitialHistoryAttempt("attempt-fresh")
			},
		},
		{
			name:             "resumed attempt retains parent",
			workflowID:       "workflow-resumed",
			attemptID:        "attempt-resumed",
			parentAttemptID:  "attempt-parent",
			workflowAttempt:  2,
			wantParentOnSpan: true,
			initialize: func(execCtx *workflow.ExecutionContext) error {
				if err := execCtx.BeginInitialHistoryAttempt("attempt-parent"); err != nil {
					return err
				}
				return execCtx.BeginResumedHistoryAttempt("attempt-resumed", "attempt-parent", 2)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			execCtx := workflow.NewExecutionContext(tt.workflowID, "deploy")
			require.NoError(t, tt.initialize(execCtx))

			correlation := attemptCorrelationFromExecutionContext(execCtx)
			assert.Equal(t, attemptCorrelation{
				workflowID:      tt.workflowID,
				attemptID:       tt.attemptID,
				parentAttemptID: tt.parentAttemptID,
				workflowAttempt: tt.workflowAttempt,
			}, correlation)

			metadata := mergeAttemptCorrelationMetadata(map[string]string{
				"workflow_id": "stale", "workflow_name": "deploy", "step_name": "build",
			}, correlation)
			assert.Equal(t, "deploy", metadata["workflow_name"])
			assert.Equal(t, "build", metadata["step_name"])
			assert.Equal(t, tt.workflowID, metadata["workflow_id"])
			assert.Equal(t, tt.attemptID, metadata["attempt_id"])
			assert.Equal(t, strconv.Itoa(tt.workflowAttempt), metadata["workflow_attempt"])
			_, hasParentMetadata := metadata["parent_attempt_id"]
			assert.True(t, hasParentMetadata)
			assert.Equal(t, tt.parentAttemptID, metadata["parent_attempt_id"])

			audit := workflow.AuditEvent{Event: workflow.EventWorkflowStarted, ExecutionID: "legacy-id", WorkflowName: "deploy"}
			mergeAttemptCorrelationAuditEvent(&audit, correlation)
			assert.Equal(t, workflow.EventWorkflowStarted, audit.Event)
			assert.Equal(t, "legacy-id", audit.ExecutionID)
			assert.Equal(t, "deploy", audit.WorkflowName)
			assert.Equal(t, tt.workflowID, audit.WorkflowID)
			assert.Equal(t, tt.attemptID, audit.AttemptID)
			assert.Equal(t, tt.parentAttemptID, audit.ParentAttemptID)

			span := &correlationTestSpan{name: "workflow.run", attributes: map[string]any{"span.kind": "internal"}}
			applyAttemptCorrelationToSpan(span, correlation)
			attributes := span.snapshot()
			assert.Equal(t, "internal", attributes["span.kind"])
			assert.Equal(t, tt.workflowID, attributes["workflow_id"])
			assert.Equal(t, tt.attemptID, attributes["attempt_id"])
			assert.Equal(t, tt.workflowAttempt, attributes["workflow_attempt"])
			if tt.wantParentOnSpan {
				assert.Equal(t, tt.parentAttemptID, attributes["parent_attempt_id"])
			} else {
				assert.NotContains(t, attributes, "parent_attempt_id")
			}

			attemptCtx := withAttemptCorrelation(context.Background(), correlation)
			stored, ok := attemptCorrelationFromContext(attemptCtx)
			require.True(t, ok)
			assert.Equal(t, correlation, stored)
		})
	}

	t.Run("audit methods use the attempt-scoped snapshot", func(t *testing.T) {
		execCtx := workflow.NewExecutionContext("workflow-current", "deploy")
		execCtx.SetStatus(workflow.StatusFailed)
		require.NoError(t, execCtx.BeginInitialHistoryAttempt("attempt-current"))
		writer := &correlationAuditWriter{}
		service := &ExecutionService{auditTrailWriter: writer}
		snapshot := attemptCorrelation{
			workflowID: "workflow-snapshot", attemptID: "attempt-snapshot", parentAttemptID: "attempt-parent",
		}
		ctx := withAttemptCorrelation(context.Background(), snapshot)

		service.emitAuditStarted(ctx, execCtx, map[string]any{"token": "secret"})
		service.emitAuditCompleted(ctx, execCtx, workflow.WorkflowOutcomeFailure, "owned failure")

		require.Len(t, writer.events, 2)
		for _, event := range writer.events {
			assert.Equal(t, snapshot.workflowID, event.WorkflowID)
			assert.Equal(t, snapshot.attemptID, event.AttemptID)
			assert.Equal(t, snapshot.parentAttemptID, event.ParentAttemptID)
			assert.Equal(t, "deploy", event.WorkflowName)
		}
		assert.Equal(t, workflow.EventWorkflowStarted, writer.events[0].Event)
		assert.Equal(t, workflow.EventWorkflowCompleted, writer.events[1].Event)
	})
}

func TestStepOccurrenceCorrelationProjectsStableFields(t *testing.T) {
	correlationType := reflect.TypeOf(stepOccurrenceCorrelation{})
	require.Equal(t, 1, correlationType.NumField())
	idField := correlationType.Field(0)
	assert.Equal(t, "id", idField.Name)
	assert.Equal(t, reflect.String, idField.Type.Kind())
	assert.False(t, idField.IsExported())

	correlation := newStepOccurrenceCorrelation()
	require.NotEmpty(t, correlation.id)
	require.NoError(t, uuid.Validate(correlation.id))

	attemptInput := map[string]string{
		"workflow_name":      "deploy",
		"step_occurrence_id": "caller-occurrence",
		"retry_ordinal":      "caller-retry",
		"step_name":          "build",
		"attempt":            "legacy-attempt",
	}
	attemptInputSnapshot := maps.Clone(attemptInput)
	attemptMetadata := mergeAttemptCorrelationMetadata(attemptInput, attemptCorrelation{
		workflowID:      "workflow-id",
		attemptID:       "attempt-id",
		workflowAttempt: 2,
	})
	assert.Equal(t, map[string]string{
		"workflow_name":      "deploy",
		"workflow_id":        "workflow-id",
		"attempt_id":         "attempt-id",
		"parent_attempt_id":  "",
		"workflow_attempt":   "2",
		"step_occurrence_id": "caller-occurrence",
		"retry_ordinal":      "caller-retry",
		"step_name":          "build",
		"attempt":            "legacy-attempt",
	}, attemptMetadata)
	assert.Equal(t, attemptInputSnapshot, attemptInput)

	occurrenceInput := map[string]string{
		"workflow_id":        "workflow-id",
		"step_occurrence_id": "stale-occurrence",
		"retry_ordinal":      "stale-retry",
		"step_name":          "build",
		"attempt":            "legacy-attempt",
	}
	occurrenceInputSnapshot := maps.Clone(occurrenceInput)
	wantOccurrenceMetadata := map[string]string{
		"workflow_id":        "workflow-id",
		"step_occurrence_id": correlation.id,
		"retry_ordinal":      "3",
		"step_name":          "build",
		"attempt":            "legacy-attempt",
	}
	assert.Equal(t, wantOccurrenceMetadata, mergeStepOccurrenceMetadata(occurrenceInput, correlation, 3))
	assert.Equal(t, wantOccurrenceMetadata, mergeStepOccurrenceMetadata(occurrenceInput, correlation, 3))
	assert.Equal(t, occurrenceInputSnapshot, occurrenceInput)

	span := &correlationTestSpan{attributes: map[string]any{"span.kind": "internal", "attempt": "legacy-attempt"}}
	applyStepOccurrenceToSpan(span, correlation, 4)
	assert.Equal(t, map[string]any{
		"span.kind":          "internal",
		"attempt":            "legacy-attempt",
		"step_occurrence_id": correlation.id,
		"attempt_ordinal":    4,
	}, span.snapshot())

	canaries := []string{
		"ordinary-input-canary",
		"secret-environment-credential-canary",
		"prompt-canary",
		"command-canary",
		"stdout-canary",
		"stderr-canary",
	}
	for _, canary := range canaries {
		assert.NotContains(t, correlation.id, canary)
	}
}

func TestEveryExecutionSpanCarriesAttemptCorrelation(t *testing.T) {
	tracer := &correlationTestTracer{}
	service := &ExecutionService{tracer: tracer}
	correlation := attemptCorrelation{
		workflowID:      "workflow-resumed",
		attemptID:       "attempt-resumed",
		parentAttemptID: "attempt-parent",
		workflowAttempt: 2,
	}
	ctx := withAttemptCorrelation(context.Background(), correlation)
	spanNames := []string{
		"workflow.run", "step.build", "parallel", "loop.for_each", "loop.iteration.1",
		"shell.execute", "plugin.rpc", "agent.call",
	}
	for _, name := range spanNames {
		_, span := service.startSpan(ctx, name)
		span.End()
	}

	spans := tracer.snapshot()
	require.Len(t, spans, len(spanNames))
	for index, span := range spans {
		assert.Equal(t, spanNames[index], span.name)
		attributes := span.snapshot()
		assert.Equal(t, correlation.workflowID, attributes["workflow_id"], span.name)
		assert.Equal(t, correlation.attemptID, attributes["attempt_id"], span.name)
		assert.Equal(t, correlation.parentAttemptID, attributes["parent_attempt_id"], span.name)
		assert.Equal(t, correlation.workflowAttempt, attributes["workflow_attempt"], span.name)
	}

	t.Run("correlation survives a fresh tracer context", func(t *testing.T) {
		freshTracer := &correlationTestTracer{returnFreshContext: true}
		freshService := &ExecutionService{tracer: freshTracer}
		parentCtx := withAttemptCorrelation(context.Background(), correlation)

		childCtx, parentSpan := freshService.startSpan(parentCtx, "step.build")
		parentSpan.End()
		_, childSpan := freshService.startSpan(childCtx, "shell.execute")
		childSpan.End()

		freshSpans := freshTracer.snapshot()
		require.Len(t, freshSpans, 2)
		for _, span := range freshSpans {
			attributes := span.snapshot()
			assert.Equal(t, correlation.workflowID, attributes["workflow_id"], span.name)
			assert.Equal(t, correlation.attemptID, attributes["attempt_id"], span.name)
			assert.Equal(t, correlation.parentAttemptID, attributes["parent_attempt_id"], span.name)
			assert.Equal(t, correlation.workflowAttempt, attributes["workflow_attempt"], span.name)
		}
	})
}

// Capture the child root before the first save can attach its own attempt.
// Final attributes alone would miss inherited values overwritten on success.
type childAllocationStore struct {
	ports.StateStore
	saveErr           error
	child             *workflow.ExecutionContext
	beforeSave        map[string]any
	foreignAttempt    string
	onChildAllocation func()
}

func (s *childAllocationStore) Save(ctx context.Context, state *workflow.ExecutionContext) error {
	if current, ok := attemptCorrelationFromContext(ctx); ok && current.attemptID != state.HistoryRecordID {
		s.foreignAttempt = current.attemptID
	}
	if state.ParentRunID != "" && s.child == nil {
		s.child = state
		if span, ok := ctx.Value(correlationSpanKey{}).(*correlationTestSpan); ok {
			s.beforeSave = span.snapshot()
		}
		if s.saveErr != nil {
			return s.saveErr
		}
		if s.onChildAllocation != nil {
			s.onChildAllocation()
		}
	}
	return s.StateStore.Save(ctx, state)
}

func TestResumedWorkflowKeepsChildTraceAndAttemptLineageSeparate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		saveErr error
	}{
		{name: "child starts a fresh attempt"},
		{name: "child allocation fails", saveErr: errors.New("child save failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent, child := parentAndChildTestWorkflows()
			rig := newFinalizationTestRig(t, parent, true, child)
			saved := rig.store.states["b017-resume"]
			previous := uuid.NewString()
			require.NoError(t, saved.BeginInitialHistoryAttempt(previous))
			require.True(t, saved.TryBeginHistoryFinalization())
			saved.FinishHistoryFinalization(true)

			store := &childAllocationStore{StateStore: rig.store, saveErr: tt.saveErr}
			rig.service.store = store
			tracer := &correlationTestTracer{}
			rig.service.SetTracer(tracer)

			ctx := withAttemptCorrelation(context.Background(), attemptCorrelation{
				workflowID: saved.WorkflowID, attemptID: previous, workflowAttempt: 1,
			})
			resumed, err := rig.service.Resume(ctx, saved.WorkflowID, nil, "current")
			assert.Empty(t, store.foreignAttempt, "a save inherited an unrelated attempt")

			if tt.saveErr != nil {
				require.ErrorIs(t, err, tt.saveErr)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, resumed)
			require.NotNil(t, store.child)
			require.Equal(t, resumed.WorkflowID, store.child.ParentRunID)
			require.NotEqual(t, resumed.WorkflowID, store.child.WorkflowID)
			require.NotEqual(t, resumed.HistoryRecordID, store.child.HistoryRecordID)
			require.Equal(t, store.child.WorkflowID, store.beforeSave["execution_id"])
			assertUncorrelated := func(attrs map[string]any) {
				t.Helper()
				for _, key := range []string{"workflow_id", "attempt_id", "parent_attempt_id", "workflow_attempt"} {
					assert.NotContains(t, attrs, key)
				}
			}
			assertUncorrelated(store.beforeSave)

			spans := tracer.snapshot()
			require.GreaterOrEqual(t, len(spans), 2)
			parentRoot, childRoot := spans[0], spans[1]
			parentAttrs := parentRoot.snapshot()
			assert.Equal(t, parent.Name, parentAttrs["workflow.name"])
			assert.Equal(t, child.Name, childRoot.snapshot()["workflow.name"])
			assert.Same(t, parentRoot, childRoot.parent, "trace ancestry survives the attempt boundary")
			assert.Equal(t, resumed.WorkflowID, parentAttrs["workflow_id"])
			assert.Equal(t, resumed.HistoryRecordID, parentAttrs["attempt_id"])
			assert.Equal(t, previous, parentAttrs["parent_attempt_id"])
			assert.Equal(t, 2, parentAttrs["workflow_attempt"])

			parentAttempt := attemptCorrelation{
				workflowID:      resumed.WorkflowID,
				attemptID:       resumed.HistoryRecordID,
				parentAttemptID: previous,
				workflowAttempt: 2,
			}
			if tt.saveErr != nil {
				assert.Len(t, spans, 2)
				assertUncorrelated(childRoot.snapshot())
				assertNestedAttemptRecords(t, rig.trace, parentAttempt)
				return
			}

			require.NotEmpty(t, store.child.HistoryRecordID)
			childAttempt := attemptCorrelation{
				workflowID: store.child.WorkflowID, attemptID: store.child.HistoryRecordID, workflowAttempt: 1,
			}
			assertNestedAttemptRecords(t, rig.trace, parentAttempt, childAttempt)
			var childNames []string
			for _, span := range spans[1:] {
				childNames = append(childNames, span.name)
				attributes := span.snapshot()
				assert.Equal(t, childAttempt.workflowID, attributes["workflow_id"], span.name)
				assert.Equal(t, childAttempt.attemptID, attributes["attempt_id"], span.name)
				assert.Equal(t, childAttempt.workflowAttempt, attributes["workflow_attempt"], span.name)
				assert.NotContains(t, attributes, "parent_attempt_id", span.name)
			}
			assert.ElementsMatch(t, []string{"workflow.run", "step.execute", "shell.execute"}, childNames)
		})
	}
}

func assertNestedAttemptRecords(t *testing.T, trace *finalizationTestTrace, attempts ...attemptCorrelation) {
	t.Helper()
	_, records, audits := trace.snapshot()
	history := make([]attemptCorrelation, 0, len(records))
	audit := make([]attemptCorrelation, 0, len(audits))
	events := make([]attemptCorrelation, 0, len(trace.domainEvents))
	for _, record := range records {
		history = append(history, attemptCorrelation{
			workflowID:      record.WorkflowID,
			attemptID:       record.ID,
			parentAttemptID: record.ResumedFromID,
			workflowAttempt: record.Attempt,
		})
	}
	for i := range audits {
		event := &audits[i]
		audit = append(audit, attemptCorrelation{
			workflowID: event.WorkflowID, attemptID: event.AttemptID, parentAttemptID: event.ParentAttemptID,
		})
	}
	for _, event := range trace.domainEvents {
		m := event.Metadata
		workflowAttempt, err := strconv.Atoi(m["workflow_attempt"])
		require.NoError(t, err)
		events = append(events, attemptCorrelation{
			workflowID:      m["workflow_id"],
			attemptID:       m["attempt_id"],
			parentAttemptID: m["parent_attempt_id"],
			workflowAttempt: workflowAttempt,
		})
	}
	// The parent and child each have one step, with paired workflow and step events.
	assert.ElementsMatch(t, attempts, history)
	paired := append(attempts, attempts...)
	auditAttempts := make([]attemptCorrelation, 0, len(paired))
	for _, attempt := range paired {
		auditAttempts = append(auditAttempts, attemptCorrelation{
			workflowID: attempt.workflowID, attemptID: attempt.attemptID, parentAttemptID: attempt.parentAttemptID,
		})
	}
	assert.ElementsMatch(t, auditAttempts, audit)
	assert.ElementsMatch(t, append(paired, paired...), events)
}

func TestAttemptIdentityGenerationMeetsCollisionRequirement(t *testing.T) {
	const sampleSize = 1_000_000
	seen := make(map[string]struct{}, sampleSize)
	for range sampleSize {
		id := newAttemptID()
		require.NotEmpty(t, id)
		require.NoError(t, uuid.Validate(id))
		if _, exists := seen[id]; exists {
			t.Fatalf("generated duplicate attempt identity %q", id)
		}
		seen[id] = struct{}{}
	}
	assert.Len(t, seen, sampleSize)
}

//nolint:gocognit // The frozen end-to-end matrix intentionally verifies execution outcomes and all telemetry projections together.
func TestExecutionTelemetryMapsCorrelationIdentityWithoutChangingExistingFields(t *testing.T) {
	publishErr := errors.New("telemetry publisher unavailable")
	executionErr := errors.New("owned execution failure")

	tests := []struct {
		name       string
		resume     bool
		command    string
		wantStatus workflow.ExecutionStatus
		wantErr    error
	}{
		{name: "fresh success", command: "success", wantStatus: workflow.StatusCompleted},
		{name: "resumed success", resume: true, command: "success", wantStatus: workflow.StatusCompleted},
		{name: "fresh failure", command: "step-failure", wantStatus: workflow.StatusFailed, wantErr: executionErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := finalizationTestWorkflow(tt.command, workflow.TerminalSuccess, 0, "", "end-hook")
			rig := newFinalizationTestRig(t, wf, tt.resume)
			if tt.wantErr != nil {
				rig.trace.stepFailureErr = tt.wantErr
			}
			if tt.resume {
				saved := rig.store.states["b017-resume"]
				require.NoError(t, saved.BeginInitialHistoryAttempt("attempt-parent"))
				require.True(t, saved.TryBeginHistoryFinalization())
				saved.FinishHistoryFinalization(true)
			}

			publisher := &correlationTestPublisher{err: publishErr}
			tracer := &correlationTestTracer{}
			rig.service.SetEventPublisher(publisher)
			rig.service.SetTracer(tracer)

			var execCtx *workflow.ExecutionContext
			var runErr error
			if tt.resume {
				execCtx, runErr = rig.service.Resume(context.Background(), "b017-resume", nil, "current")
			} else {
				execCtx, runErr = rig.service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "b017-fresh")
			}

			require.NotNil(t, execCtx)
			assert.Equal(t, tt.wantStatus, execCtx.Status)
			if tt.wantErr == nil {
				assert.NoError(t, runErr)
			} else {
				require.Error(t, runErr)
				assert.ErrorIs(t, runErr, tt.wantErr)
			}

			attemptID, _, parentAttemptID, _ := execCtx.GetHistoryAttempt()
			require.NotEmpty(t, attemptID)
			if tt.resume {
				assert.Equal(t, "attempt-parent", parentAttemptID)
			} else {
				assert.Empty(t, parentAttemptID)
			}

			rig.trace.mu.Lock()
			audits := append([]workflow.AuditEvent(nil), rig.trace.auditEvents...)
			rig.trace.mu.Unlock()
			require.NotEmpty(t, audits)
			for _, audit := range audits {
				assert.NotEmpty(t, audit.Event)
				assert.Equal(t, execCtx.WorkflowID, audit.WorkflowID)
				assert.Equal(t, attemptID, audit.AttemptID)
				assert.Equal(t, parentAttemptID, audit.ParentAttemptID)
			}

			events := publisher.snapshot()
			require.NotEmpty(t, events)
			eventTypes := make(map[string]bool)
			for _, event := range events {
				eventTypes[event.Type] = true
				assert.Equal(t, "core", event.Source)
				assert.False(t, event.Timestamp.IsZero())
				assert.Equal(t, execCtx.WorkflowID, event.Metadata["workflow_id"])
				assert.Equal(t, attemptID, event.Metadata["attempt_id"])
				_, hasParentMetadata := event.Metadata["parent_attempt_id"]
				assert.True(t, hasParentMetadata)
				assert.Equal(t, parentAttemptID, event.Metadata["parent_attempt_id"])
			}
			assert.True(t, eventTypes[workflow.EventWorkflowStarted])
			assert.True(t, eventTypes[workflow.EventStepStarted])
			if tt.wantErr == nil {
				assert.True(t, eventTypes[workflow.EventWorkflowCompleted])
			} else {
				assert.True(t, eventTypes[workflow.EventWorkflowFailed])
			}

			spans := tracer.snapshot()
			require.NotEmpty(t, spans)
			for _, span := range spans {
				attributes := span.snapshot()
				assert.Equal(t, execCtx.WorkflowID, attributes["workflow_id"], span.name)
				assert.Equal(t, attemptID, attributes["attempt_id"], span.name)
				if tt.resume {
					assert.Equal(t, parentAttemptID, attributes["parent_attempt_id"], span.name)
				} else {
					assert.NotContains(t, attributes, "parent_attempt_id", span.name)
				}
			}

			_, logs := rig.logger.snapshot()
			publishWarnings := 0
			for _, entry := range logs {
				if entry.message != "event publish failed" {
					continue
				}
				publishWarnings++
				fields := fieldsToAnyMap(entry.fields)
				assert.NotEmpty(t, fields["event"])
				fieldErr, ok := fields["error"].(error)
				require.True(t, ok)
				assert.ErrorIs(t, fieldErr, publishErr)
			}
			assert.Equal(t, len(events), publishWarnings)
		})
	}

	t.Run("non-recording tracer preserves success", func(t *testing.T) {
		wf := finalizationTestWorkflow("success", workflow.TerminalSuccess, 0, "", "end-hook")
		rig := newFinalizationTestRig(t, wf, false)
		rig.service.SetTracer(ports.NopTracer{})

		execCtx, err := rig.service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "b017-noop")

		require.NoError(t, err)
		require.NotNil(t, execCtx)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	})

	t.Run("allocation precedes fresh annotation and resumed root creation", func(t *testing.T) {
		for _, tt := range []struct {
			name   string
			resume bool
		}{
			{name: "fresh root is annotated after allocation"},
			{name: "resumed root is created after allocation", resume: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				wf := finalizationTestWorkflow("success", workflow.TerminalSuccess, 0, "", "")
				rig := newFinalizationTestRig(t, wf, tt.resume)
				if tt.resume {
					saved := rig.store.states["b017-resume"]
					require.NoError(t, saved.BeginInitialHistoryAttempt("attempt-parent"))
					require.True(t, saved.TryBeginHistoryFinalization())
					saved.FinishHistoryFinalization(true)
				}

				timeline := &correlationTimeline{}
				rig.service.store = &correlationOrderingStore{base: rig.store, timeline: timeline}
				rig.service.SetTracer(&correlationTestTracer{timeline: timeline})

				var (
					execCtx *workflow.ExecutionContext
					err     error
				)
				if tt.resume {
					execCtx, err = rig.service.Resume(context.Background(), "b017-resume", nil, "current")
				} else {
					execCtx, err = rig.service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "b017-ordering")
				}
				require.NoError(t, err)
				require.NotNil(t, execCtx)
				attemptID, _, _, _ := execCtx.GetHistoryAttempt()
				require.NotEmpty(t, attemptID)

				allocation := timeline.index("allocation.save")
				require.GreaterOrEqual(t, allocation, 0)
				rootStart := timeline.index("span.start:workflow.run")
				rootAnnotated := timeline.index("span.attribute:workflow.run:workflow_id")
				if tt.resume {
					rootStart = timeline.index("span.start:workflow.run:" + attemptID)
					require.Greater(t, rootStart, allocation)
				} else {
					require.GreaterOrEqual(t, rootStart, 0)
					assert.Less(t, rootStart, allocation)
				}
				require.Greater(t, rootAnnotated, allocation)
				childStart := timeline.index("span.start:step.execute:" + attemptID)
				require.Greater(t, childStart, rootAnnotated)
			})
		}
	})
}

func fieldsToAnyMap(fields []any) map[string]any {
	result := make(map[string]any, len(fields)/2)
	for index := 0; index+1 < len(fields); index += 2 {
		key, ok := fields[index].(string)
		if ok {
			result[key] = fields[index+1]
		}
	}
	return result
}

type executionTelemetryProjectCase struct {
	name             string
	projectReference string
	command          string
	wantStatus       workflow.ExecutionStatus
	wantErr          error
	outputFailures   bool
}

func TestExecutionTelemetryProjectsOpaqueProjectReference(t *testing.T) {
	const projectReference = " org/β ? ../path "
	executionErr := errors.New("owned execution failure")

	tests := []executionTelemetryProjectCase{
		{name: "fresh success", projectReference: projectReference, command: "success", wantStatus: workflow.StatusCompleted},
		{name: "fresh failure", projectReference: projectReference, command: "step-failure", wantStatus: workflow.StatusFailed, wantErr: executionErr},
		{name: "empty value is omitted", command: "success", wantStatus: workflow.StatusCompleted},
		{name: "output failures preserve success", projectReference: projectReference, command: "success", wantStatus: workflow.StatusCompleted, outputFailures: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertExecutionTelemetryProjectCase(t, tt)
		})
	}

	metadata := map[string]string{"existing": "preserved"}
	merged := mergeAttemptCorrelationMetadata(metadata, attemptCorrelation{
		workflowID: "workflow", attemptID: "attempt", projectReference: projectReference,
	})
	assert.Equal(t, "preserved", merged["existing"])
	assert.Equal(t, projectReference, merged["project_reference"])
	assert.Equal(t, map[string]string{"existing": "preserved"}, metadata)
}

type reviewedTelemetryExecutor struct {
	delegate ports.CommandExecutor
}

func (e *reviewedTelemetryExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	if cmd.Program == "step-failure-without-stderr" {
		return &ports.CommandResult{ExitCode: 23}, nil
	}
	return e.delegate.Execute(ctx, cmd)
}

//nolint:gocognit,funlen // The frozen telemetry contract requires one discoverable fresh/resume and classification matrix.
func TestWorkflowTelemetryProjectsReviewedSafeFields(t *testing.T) {
	validUserError := func(message string, cause error) error {
		return domainerrors.NewStructuredError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			message,
			map[string]any{"confidential": "DETAIL_CANARY"},
			cause,
		)
	}
	validSystemError := func(message string, cause error) error {
		return domainerrors.NewStructuredError(
			domainerrors.ErrorCodeSystemIOReadFailed,
			message,
			map[string]any{"confidential": "DETAIL_CANARY"},
			cause,
		)
	}
	var typedNil *domainerrors.StructuredError

	tests := []struct {
		name             string
		resume           bool
		command          string
		projectReference string
		stepErr          error
		handleExit       bool
		wantOutcome      workflow.WorkflowOutcome
		wantCode         domainerrors.ErrorCode
		wantCategory     string
	}{
		{name: "fresh success with opaque project reference", projectReference: " org/β ? ../path ", wantOutcome: workflow.WorkflowOutcomeSuccess},
		{name: "resumed success without project reference", resume: true, wantOutcome: workflow.WorkflowOutcomeSuccess},
		{name: "fresh cancellation", command: "cancel", wantOutcome: workflow.WorkflowOutcomeCancellation},
		{name: "resumed cancellation", resume: true, command: "cancel", wantOutcome: workflow.WorkflowOutcomeCancellation},
		{
			name: "fresh direct cataloged failure", command: "step-failure",
			stepErr:     validUserError("RAW_ERROR_CANARY", errors.New("CAUSE_CANARY")),
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeUserInputValidationFailed, wantCategory: "USER",
		},
		{
			name: "resumed wrapped cataloged failure", resume: true, command: "step-failure",
			stepErr:     fmt.Errorf("WRAPPER_CANARY: %w", validSystemError("RAW_ERROR_CANARY", nil)),
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeSystemIOReadFailed, wantCategory: "SYSTEM",
		},
		{
			name: "nested cataloged failure selects outermost", command: "step-failure",
			stepErr:     validSystemError("OUTER_ERROR_CANARY", validUserError("INNER_ERROR_CANARY", nil)),
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeSystemIOReadFailed, wantCategory: "SYSTEM",
		},
		{
			name: "joined cataloged failure follows join order", command: "step-failure",
			stepErr:     errors.Join(errors.New("PLAIN_ERROR_CANARY"), validUserError("RAW_ERROR_CANARY", nil)),
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeUserInputValidationFailed, wantCategory: "USER",
		},
		{name: "plain failure omits classification", command: "step-failure", stepErr: errors.New("RAW_ERROR_CANARY"), wantOutcome: workflow.WorkflowOutcomeFailure},
		{name: "typed nil structured failure omits classification", command: "step-failure", stepErr: typedNil, wantOutcome: workflow.WorkflowOutcomeFailure},
		{
			name: "empty structured code omits classification", command: "step-failure",
			stepErr: domainerrors.NewStructuredError("", "   ", nil, nil), wantOutcome: workflow.WorkflowOutcomeFailure,
		},
		{
			name: "unknown structured code omits classification", command: "step-failure",
			stepErr:     domainerrors.NewStructuredError("UNKNOWN.CODE.VALUE", "RAW_ERROR_CANARY", nil, nil),
			wantOutcome: workflow.WorkflowOutcomeFailure,
		},
		{
			name: "valid category prefix omits classification", command: "step-failure",
			stepErr:     domainerrors.NewStructuredError("EXECUTION.COMMAND", "RAW_ERROR_CANARY", nil, nil),
			wantOutcome: workflow.WorkflowOutcomeFailure,
		},
		{
			name: "invalid outer structured error suppresses valid inner", command: "step-failure",
			stepErr: domainerrors.NewStructuredError(
				"UNKNOWN.CODE.VALUE", "OUTER_ERROR_CANARY", nil, validUserError("INNER_ERROR_CANARY", nil),
			),
			wantOutcome: workflow.WorkflowOutcomeFailure,
		},
		{
			name: "unhandled command exit with stderr is safely classified", command: "step-failure",
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeExecutionCommandFailed, wantCategory: "EXECUTION",
		},
		{
			name: "unhandled command exit without stderr is safely classified", command: "step-failure-without-stderr",
			wantOutcome: workflow.WorkflowOutcomeFailure,
			wantCode:    domainerrors.ErrorCodeExecutionCommandFailed, wantCategory: "EXECUTION",
		},
		{
			name: "handled command exit omits failure classification", command: "step-failure", handleExit: true,
			wantOutcome: workflow.WorkflowOutcomeSuccess,
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			wf := finalizationTestWorkflow(tt.command, workflow.TerminalSuccess, 0, "", "")
			wf.Version = "version-canary"
			if tt.handleExit {
				wf.Steps["execute"].OnFailure = "terminal"
			}
			rig := newFinalizationTestRig(t, wf, tt.resume)
			rig.trace.stepFailureErr = tt.stepErr
			if tt.command == "step-failure-without-stderr" {
				rig.service.executor = &reviewedTelemetryExecutor{delegate: rig.service.executor}
			}
			rig.service.SetProjectReference(tt.projectReference)
			if tt.resume {
				saved := rig.store.states["b017-resume"]
				saved.ProjectReference = tt.projectReference
				require.NoError(t, saved.BeginInitialHistoryAttempt("reviewed-parent-attempt"))
				require.True(t, saved.TryBeginHistoryFinalization())
				saved.FinishHistoryFinalization(true)
			}
			tracer := &correlationTestTracer{}
			rig.service.SetTracer(tracer)

			var (
				execCtx *workflow.ExecutionContext
				runErr  error
			)
			if tt.resume {
				execCtx, runErr = rig.service.Resume(t.Context(), "b017-resume", nil, "current")
			} else {
				execCtx, runErr = rig.service.RunWithWorkflowAndRunID(t.Context(), wf, nil, "reviewed-telemetry-run")
			}
			require.NotNil(t, execCtx)
			if tt.wantOutcome == workflow.WorkflowOutcomeSuccess {
				require.NoError(t, runErr)
			} else {
				require.Error(t, runErr)
			}

			root := singleCorrelationSpanNamed(t, tracer.snapshot(), "workflow.run")
			attributes := root.snapshot()
			attemptID, attempt, parentAttemptID, _ := execCtx.GetHistoryAttempt()
			assert.Equal(t, execCtx.WorkflowID, attributes["workflow_id"])
			assert.Equal(t, attemptID, attributes["attempt_id"])
			assert.Equal(t, attempt, attributes["workflow_attempt"])
			assert.Equal(t, string(tt.wantOutcome), attributes["workflow.outcome"])
			if tt.resume {
				assert.Equal(t, parentAttemptID, attributes["parent_attempt_id"])
			} else {
				assert.NotContains(t, attributes, "parent_attempt_id")
			}
			assertProjectReferenceAttribute(t, tt.projectReference, attributes)
			if tt.wantCode == "" {
				assert.NotContains(t, attributes, "error.code")
				assert.NotContains(t, attributes, "error.category")
			} else {
				assert.Equal(t, string(tt.wantCode), attributes["error.code"])
				assert.Equal(t, tt.wantCategory, attributes["error.category"])
			}
			assertReviewedRootTelemetryConfidential(t, attributes)
		})
	}
}

func singleCorrelationSpanNamed(t *testing.T, spans []*correlationTestSpan, name string) *correlationTestSpan {
	t.Helper()
	var matches []*correlationTestSpan
	for _, span := range spans {
		if span.name == name {
			matches = append(matches, span)
		}
	}
	require.Len(t, matches, 1)
	return matches[0]
}

func assertReviewedRootTelemetryConfidential(t *testing.T, attributes map[string]any) {
	t.Helper()
	allowed := map[string]struct{}{
		"workflow.name": {}, "workflow.version": {}, "execution_id": {},
		"workflow_id": {}, "attempt_id": {}, "workflow_attempt": {}, "parent_attempt_id": {},
		"project_reference": {}, "workflow.outcome": {}, "error.code": {}, "error.category": {},
	}
	for key, value := range attributes {
		assert.Contains(t, allowed, key)
		serialized := fmt.Sprint(value)
		for _, canary := range []string{
			"RAW_ERROR_CANARY", "OUTER_ERROR_CANARY", "INNER_ERROR_CANARY", "PLAIN_ERROR_CANARY",
			"WRAPPER_CANARY", "DETAIL_CANARY", "CAUSE_CANARY", "synthetic step failure",
			"step-failure", "prompt", "completion", "provider response",
		} {
			assert.NotContains(t, key, canary)
			assert.NotContains(t, serialized, canary)
		}
	}
	for _, key := range []string{
		"user", "command", "inputs", "input", "outputs", "output", "prompt", "completion",
		"provider.response", "provider.raw_response", "error", "error.message", "error.details", "error.cause",
	} {
		assert.NotContains(t, attributes, key)
	}
}

func assertExecutionTelemetryProjectCase(t *testing.T, tt executionTelemetryProjectCase) {
	t.Helper()
	publishErr := errors.New("telemetry publisher unavailable")
	auditErr := errors.New("audit writer unavailable")
	wf := finalizationTestWorkflow(tt.command, workflow.TerminalSuccess, 0, "", "end-hook")
	rig := newFinalizationTestRig(t, wf, false)
	if tt.wantErr != nil {
		rig.trace.stepFailureErr = tt.wantErr
	}
	publisher := &correlationTestPublisher{}
	if tt.outputFailures {
		publisher.err = publishErr
		rig.trace.auditErr = auditErr
	}
	tracer := &correlationTestTracer{}
	rig.service.SetProjectReference(tt.projectReference)
	rig.service.SetEventPublisher(publisher)
	rig.service.SetTracer(tracer)

	execCtx, runErr := rig.service.RunWithWorkflowAndRunID(context.Background(), wf, nil, "project-reference-fresh")

	require.NotNil(t, execCtx)
	assert.Equal(t, tt.wantStatus, execCtx.Status)
	assert.Equal(t, tt.projectReference, execCtx.ProjectReference)
	if tt.wantErr == nil {
		assert.NoError(t, runErr)
	} else {
		assert.ErrorIs(t, runErr, tt.wantErr)
	}
	if runErr != nil {
		assert.NotContains(t, runErr.Error(), tt.projectReference)
	}

	rig.trace.mu.Lock()
	audits := append([]workflow.AuditEvent(nil), rig.trace.auditEvents...)
	rig.trace.mu.Unlock()
	require.NotEmpty(t, audits)
	for index := range audits {
		event := &audits[index]
		assert.Equal(t, tt.projectReference, event.ProjectReference)
		if tt.projectReference != "" {
			assert.NotContains(t, event.Error, tt.projectReference)
		}
	}

	events := publisher.snapshot()
	require.NotEmpty(t, events)
	for _, event := range events {
		assertProjectReferenceMetadata(t, tt.projectReference, event.Metadata)
		assert.NotEmpty(t, event.Metadata["workflow_id"])
		assert.NotEmpty(t, event.Metadata["attempt_id"])
	}

	spans := tracer.snapshot()
	require.NotEmpty(t, spans)
	for _, span := range spans {
		assertProjectReferenceAttribute(t, tt.projectReference, span.snapshot())
	}

	_, logs := rig.logger.snapshot()
	for _, entry := range logs {
		if tt.projectReference != "" {
			assert.NotContains(t, entry.message, tt.projectReference)
			assert.NotContains(t, fmt.Sprintf("%#v", entry.fields), tt.projectReference)
		}
		if entry.message == "audit trail write failed" {
			assert.Equal(t, "warn", entry.level)
			assert.Equal(t, []any{"error", auditErr, "event", workflow.EventWorkflowCompleted}, entry.fields)
		}
		if entry.message == "event publish failed" {
			assert.Equal(t, "warn", entry.level)
			fields := fieldsToAnyMap(entry.fields)
			assert.NotEmpty(t, fields["event"])
			assert.ErrorIs(t, fields["error"].(error), publishErr)
		}
	}
}

func TestSingleOperationPreservesProjectReference(t *testing.T) {
	for _, tt := range []struct{ name, reference string }{
		{"configured", " org/β ? ../path "},
		{"unset", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wf := &workflow.Workflow{
				Name: "isolated", Initial: "op",
				Steps: map[string]*workflow.Step{
					"op": {Name: "op", Type: workflow.StepTypeOperation, Operation: "sample.run"},
				},
			}
			rig := newFinalizationTestRig(t, wf, false)
			provider := testmocks.NewMockOperationProvider()
			provider.AddOperation(&pluginmodel.OperationSchema{Name: "run", PluginName: "sample"})
			rig.service.SetOperationProvider(provider)
			rig.service.SetProjectReference(tt.reference)
			tracer := &correlationTestTracer{}
			rig.service.SetTracer(tracer)

			ctx := withAttemptCorrelation(t.Context(), attemptCorrelation{attemptID: "caller", projectReference: "other"})
			_, err := rig.service.ExecuteSingleStep(ctx, wf.Name, wf.Initial, nil, nil)
			require.NoError(t, err)
			require.Len(t, rig.store.states, 1)
			for _, state := range rig.store.states {
				assert.Equal(t, tt.reference, state.ProjectReference)
			}
			spans := tracer.snapshot()
			require.Len(t, spans, 1)
			assert.Equal(t, "plugin.rpc", spans[0].name)
			attributes := spans[0].snapshot()
			assertProjectReferenceAttribute(t, tt.reference, attributes)
			assert.NotContains(t, attributes, "attempt_id")
		})
	}
}

func TestNestedExecutionProjectsOriginatingProjectReference(t *testing.T) {
	const projectReference = " nested/β ? ../origin "
	parent, child := parentAndChildTestWorkflows()
	rig := newFinalizationTestRig(t, parent, false, child)
	store := &childAllocationStore{StateStore: rig.store}
	tracer := &correlationTestTracer{}
	rig.service.store = store
	rig.service.SetProjectReference(projectReference)
	store.onChildAllocation = func() {
		rig.service.SetProjectReference("mutated after child snapshot")
	}
	rig.service.SetTracer(tracer)

	parentCtx, err := rig.service.RunWithWorkflowAndRunID(context.Background(), parent, nil, "parent-project-reference")

	require.NoError(t, err)
	require.NotNil(t, parentCtx)
	require.NotNil(t, store.child)
	childCtx := store.child
	assert.Equal(t, projectReference, parentCtx.ProjectReference)
	assert.Equal(t, projectReference, childCtx.ProjectReference)
	assert.Equal(t, parentCtx.WorkflowID, childCtx.ParentRunID)
	assert.NotEqual(t, parentCtx.WorkflowID, childCtx.WorkflowID)
	assert.NotEqual(t, parentCtx.HistoryRecordID, childCtx.HistoryRecordID)

	rig.trace.mu.Lock()
	audits := append([]workflow.AuditEvent(nil), rig.trace.auditEvents...)
	events := append([]*pluginmodel.DomainEvent(nil), rig.trace.domainEvents...)
	rig.trace.mu.Unlock()
	childAuditTypes := make(map[string]bool)
	for _, event := range audits {
		if event.WorkflowID != childCtx.WorkflowID {
			continue
		}
		childAuditTypes[event.Event] = true
		assert.Equal(t, childCtx.HistoryRecordID, event.AttemptID)
		assert.Empty(t, event.ParentAttemptID)
		assert.Equal(t, projectReference, event.ProjectReference)
	}
	assert.True(t, childAuditTypes[workflow.EventWorkflowStarted])
	assert.True(t, childAuditTypes[workflow.EventWorkflowCompleted])

	childEventTypes := make(map[string]bool)
	for _, event := range events {
		if event.Metadata["workflow_id"] != childCtx.WorkflowID {
			continue
		}
		childEventTypes[event.Type] = true
		assert.Equal(t, childCtx.HistoryRecordID, event.Metadata["attempt_id"])
		assert.Empty(t, event.Metadata["parent_attempt_id"])
		assert.Equal(t, projectReference, event.Metadata["project_reference"])
	}
	assert.True(t, childEventTypes[workflow.EventWorkflowStarted])
	assert.True(t, childEventTypes[workflow.EventWorkflowCompleted])

	childSpanCount := 0
	for _, span := range tracer.snapshot() {
		attributes := span.snapshot()
		if attributes["workflow_id"] != childCtx.WorkflowID {
			continue
		}
		childSpanCount++
		assert.Equal(t, childCtx.HistoryRecordID, attributes["attempt_id"], span.name)
		assert.NotContains(t, attributes, "parent_attempt_id", span.name)
		assert.Equal(t, projectReference, attributes["project_reference"], span.name)
	}
	assert.Equal(t, 3, childSpanCount)
}

func assertProjectReferenceMetadata(t *testing.T, want string, metadata map[string]string) {
	t.Helper()
	if want == "" {
		assert.NotContains(t, metadata, "project_reference")
		return
	}
	assert.Equal(t, want, metadata["project_reference"])
}

func assertProjectReferenceAttribute(t *testing.T, want string, attributes map[string]any) {
	t.Helper()
	if want == "" {
		assert.NotContains(t, attributes, "project_reference")
		return
	}
	assert.Equal(t, want, attributes["project_reference"])
}
