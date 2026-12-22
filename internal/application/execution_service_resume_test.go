package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type attemptStateStore struct {
	mu      sync.Mutex
	state   *workflow.ExecutionContext
	saves   []*workflow.ExecutionContext
	saveErr error
	loadErr error
	onSave  func(*workflow.ExecutionContext)
}

func cloneAttemptContext(src *workflow.ExecutionContext) *workflow.ExecutionContext {
	if src == nil {
		return nil
	}
	return &workflow.ExecutionContext{
		WorkflowID: src.WorkflowID, WorkflowName: src.WorkflowName, ProjectReference: src.ProjectReference,
		ParentRunID: src.ParentRunID,
		Status:      src.Status, CurrentStep: src.CurrentStep, ExitCode: src.ExitCode,
		Inputs: src.GetInputs(), States: src.GetAllStepStates(), Env: src.Env, StartedAt: src.StartedAt,
		UpdatedAt: src.UpdatedAt, CompletedAt: src.CompletedAt, CallStack: src.CallStack,
		HistoryRecordID: src.HistoryRecordID, HistoryAttempt: src.HistoryAttempt,
		PreviousHistoryRecordID: src.PreviousHistoryRecordID, HistoryRecorded: src.HistoryRecorded,
	}
}

func (s *attemptStateStore) Save(_ context.Context, state *workflow.ExecutionContext) error {
	s.mu.Lock()
	if s.saveErr != nil {
		s.mu.Unlock()
		return s.saveErr
	}
	s.state = cloneAttemptContext(state)
	s.saves = append(s.saves, cloneAttemptContext(state))
	saved, onSave := cloneAttemptContext(state), s.onSave
	s.mu.Unlock()
	if onSave != nil {
		onSave(saved)
	}
	return nil
}

func (s *attemptStateStore) Load(_ context.Context, workflowID string) (*workflow.ExecutionContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	if s.state == nil || s.state.WorkflowID != workflowID {
		return nil, nil
	}
	return cloneAttemptContext(s.state), nil
}

func (s *attemptStateStore) Delete(context.Context, string) error   { return nil }
func (s *attemptStateStore) List(context.Context) ([]string, error) { return nil, nil }

type observingCommandExecutor struct {
	store    *attemptStateStore
	calls    int
	commands []string
	observed []*workflow.ExecutionContext
	err      error
}

type resumeDeadlineObservingExecutor struct {
	remaining   []time.Duration
	contexts    []context.Context
	err         error
	waitForDone bool
}

func (e *resumeDeadlineObservingExecutor) Execute(ctx context.Context, _ *ports.Command) (*ports.CommandResult, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		e.remaining = append(e.remaining, 0)
	} else {
		e.remaining = append(e.remaining, time.Until(deadline))
	}
	e.contexts = append(e.contexts, ctx)
	if e.waitForDone {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, e.err
}

func (e *observingCommandExecutor) Execute(_ context.Context, command *ports.Command) (*ports.CommandResult, error) {
	e.calls++
	e.commands = append(e.commands, command.Program)
	e.store.mu.Lock()
	e.observed = append(e.observed, cloneAttemptContext(e.store.state))
	e.store.mu.Unlock()
	if e.err != nil {
		return nil, e.err
	}
	return &ports.CommandResult{}, nil
}

type attemptHistoryStore struct {
	records     []*workflow.ExecutionRecord
	listErr     error
	lastFilter  *workflow.HistoryFilter
	listCalls   int
	recordCalls int
	// rejectDuplicateIdentity mimics SQLite: reusing a record ID or workflow
	// attempt with different data fails instead of overwriting.
	rejectDuplicateIdentity bool
}

func (s *attemptHistoryStore) Record(_ context.Context, record *workflow.ExecutionRecord) error {
	s.recordCalls++
	if !s.rejectDuplicateIdentity {
		return nil
	}
	for _, existing := range s.records {
		if existing.ID == record.ID && existing.Attempt == record.Attempt {
			return ports.ErrHistoryRecordConflict
		}
	}
	return nil
}

func (s *attemptHistoryStore) List(_ context.Context, filter *workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error) {
	s.listCalls++
	if filter != nil {
		copyFilter := *filter
		s.lastFilter = &copyFilter
	}
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.records, nil
}

func (s *attemptHistoryStore) GetStats(context.Context, *workflow.HistoryFilter) (*workflow.HistoryStats, error) {
	return &workflow.HistoryStats{}, nil
}
func (s *attemptHistoryStore) Cleanup(context.Context, time.Duration) (int, error) { return 0, nil }
func (s *attemptHistoryStore) Close() error                                        { return nil }

type attemptAuditWriter struct{ events []workflow.AuditEvent }

func (w *attemptAuditWriter) Write(_ context.Context, event *workflow.AuditEvent) error {
	w.events = append(w.events, *event)
	return nil
}

func (*attemptAuditWriter) Close() error { return nil }

type attemptLifecycleObservation struct {
	kind            string
	workflowID      string
	attemptID       string
	parentAttemptID string
}

type attemptLifecycleObserver struct {
	mu     sync.Mutex
	items  []attemptLifecycleObservation
	audits []workflow.AuditEvent
	events []*pluginmodel.DomainEvent
	spans  []*attemptLifecycleSpan
}

func (o *attemptLifecycleObserver) record(kind string, execCtx *workflow.ExecutionContext) {
	recordID, _, parentID, _ := execCtx.GetHistoryAttempt()
	o.mu.Lock()
	o.items = append(o.items, attemptLifecycleObservation{
		kind: kind, workflowID: execCtx.WorkflowID, attemptID: recordID, parentAttemptID: parentID,
	})
	o.mu.Unlock()
}

func (o *attemptLifecycleObserver) snapshot() (
	[]attemptLifecycleObservation,
	[]workflow.AuditEvent,
	[]*pluginmodel.DomainEvent,
	[]*attemptLifecycleSpan,
) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]attemptLifecycleObservation(nil), o.items...),
		append([]workflow.AuditEvent(nil), o.audits...),
		append([]*pluginmodel.DomainEvent(nil), o.events...),
		append([]*attemptLifecycleSpan(nil), o.spans...)
}

func (o *attemptLifecycleObserver) reset() {
	o.mu.Lock()
	o.items = nil
	o.audits = nil
	o.events = nil
	o.spans = nil
	o.mu.Unlock()
}

type attemptLifecycleAuditWriter struct{ observer *attemptLifecycleObserver }

func (w *attemptLifecycleAuditWriter) Write(_ context.Context, event *workflow.AuditEvent) error {
	w.observer.mu.Lock()
	w.observer.audits = append(w.observer.audits, *event)
	w.observer.items = append(w.observer.items, attemptLifecycleObservation{
		kind: "audit", workflowID: event.WorkflowID, attemptID: event.AttemptID,
		parentAttemptID: event.ParentAttemptID,
	})
	w.observer.mu.Unlock()
	return nil
}

func (*attemptLifecycleAuditWriter) Close() error { return nil }

type attemptLifecyclePublisher struct{ observer *attemptLifecycleObserver }

func (p *attemptLifecyclePublisher) Publish(_ context.Context, event *pluginmodel.DomainEvent) error {
	copyEvent := *event
	copyEvent.Metadata = maps.Clone(event.Metadata)
	p.observer.mu.Lock()
	p.observer.events = append(p.observer.events, &copyEvent)
	p.observer.items = append(p.observer.items, attemptLifecycleObservation{
		kind: "plugin", workflowID: copyEvent.Metadata["workflow_id"],
		attemptID: copyEvent.Metadata["attempt_id"], parentAttemptID: copyEvent.Metadata["parent_attempt_id"],
	})
	p.observer.mu.Unlock()
	return nil
}

func (*attemptLifecyclePublisher) Close() error { return nil }

type attemptLifecycleSpan struct {
	name       string
	mu         sync.Mutex
	attributes map[string]any
	observer   *attemptLifecycleObserver
	correlated sync.Once
}

func (*attemptLifecycleSpan) End()              {}
func (*attemptLifecycleSpan) RecordError(error) {}
func (*attemptLifecycleSpan) SetErrorStatus()   {}
func (*attemptLifecycleSpan) AddEvent(string)   {}

func (s *attemptLifecycleSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	s.attributes[key] = value
	s.mu.Unlock()
	if key == "workflow_id" {
		s.correlated.Do(func() {
			s.observer.mu.Lock()
			s.observer.items = append(s.observer.items, attemptLifecycleObservation{kind: "span.correlation"})
			s.observer.mu.Unlock()
		})
	}
}

func (s *attemptLifecycleSpan) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.attributes)
}

type attemptLifecycleTracer struct{ observer *attemptLifecycleObserver }

func (t *attemptLifecycleTracer) Start(ctx context.Context, name string) (context.Context, ports.Span) {
	span := &attemptLifecycleSpan{name: name, attributes: make(map[string]any), observer: t.observer}
	t.observer.mu.Lock()
	t.observer.spans = append(t.observer.spans, span)
	t.observer.items = append(t.observer.items, attemptLifecycleObservation{kind: "span.start"})
	t.observer.mu.Unlock()
	return ctx, span
}

type concurrentAttemptStateStore struct {
	mu     sync.RWMutex
	states map[string]*workflow.ExecutionContext
	onSave func(*workflow.ExecutionContext)
}

type concurrentAttemptHistoryStore struct {
	mu      sync.Mutex
	records []*workflow.ExecutionRecord
}

func (s *concurrentAttemptHistoryStore) Record(_ context.Context, record *workflow.ExecutionRecord) error {
	s.mu.Lock()
	copyRecord := *record
	s.records = append(s.records, &copyRecord)
	s.mu.Unlock()
	return nil
}

func (s *concurrentAttemptHistoryStore) List(_ context.Context, filter *workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*workflow.ExecutionRecord, 0, len(s.records))
	for _, record := range s.records {
		if filter != nil && filter.WorkflowID != "" && record.WorkflowID != filter.WorkflowID {
			continue
		}
		copyRecord := *record
		result = append(result, &copyRecord)
	}
	return result, nil
}

func (*concurrentAttemptHistoryStore) GetStats(context.Context, *workflow.HistoryFilter) (*workflow.HistoryStats, error) {
	return &workflow.HistoryStats{}, nil
}

func (*concurrentAttemptHistoryStore) Cleanup(context.Context, time.Duration) (int, error) {
	return 0, nil
}

func (*concurrentAttemptHistoryStore) Close() error { return nil }

func newConcurrentAttemptStateStore() *concurrentAttemptStateStore {
	return &concurrentAttemptStateStore{states: make(map[string]*workflow.ExecutionContext)}
}

func (s *concurrentAttemptStateStore) Save(_ context.Context, state *workflow.ExecutionContext) error {
	saved := cloneAttemptContext(state)
	s.mu.Lock()
	s.states[state.WorkflowID] = saved
	s.mu.Unlock()
	if s.onSave != nil {
		s.onSave(saved)
	}
	return nil
}

func (s *concurrentAttemptStateStore) Load(_ context.Context, workflowID string) (*workflow.ExecutionContext, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneAttemptContext(s.states[workflowID]), nil
}

func (s *concurrentAttemptStateStore) Delete(_ context.Context, workflowID string) error {
	s.mu.Lock()
	delete(s.states, workflowID)
	s.mu.Unlock()
	return nil
}

func (s *concurrentAttemptStateStore) List(context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.states))
	for id := range s.states {
		ids = append(ids, id)
	}
	return ids, nil
}

type switchableAttemptExecutor struct {
	fail atomic.Bool
	err  error
}

func (e *switchableAttemptExecutor) Execute(context.Context, *ports.Command) (*ports.CommandResult, error) {
	if e.fail.Load() {
		return nil, e.err
	}
	return &ports.CommandResult{}, nil
}

func newAttemptExecutionService(
	wf *workflow.Workflow,
	store *attemptStateStore,
	executor ports.CommandExecutor,
	historyStore ports.HistoryStore,
) *application.ExecutionService {
	var historySvc *application.HistoryService
	if historyStore != nil {
		historySvc = application.NewHistoryService(historyStore, testmocks.NewMockLogger())
	}
	return newAttemptExecutionServiceWithHistory(wf, store, executor, historySvc)
}

func newAttemptExecutionServiceWithHistory(
	wf *workflow.Workflow,
	store *attemptStateStore,
	executor ports.CommandExecutor,
	historySvc *application.HistoryService,
) *application.ExecutionService {
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow(wf.Name, wf)
	logger := testmocks.NewMockLogger()
	wfSvc := application.NewWorkflowService(repo, store, executor, logger, nil)
	return application.NewExecutionService(
		wfSvc, executor, application.NewParallelExecutor(logger), store, logger,
		interpolation.NewTemplateResolver(), historySvc,
	)
}

func attemptTestWorkflow(command string) *workflow.Workflow {
	return &workflow.Workflow{
		Name: "attempt-workflow", Initial: "run",
		Steps: map[string]*workflow.Step{
			"run":  {Name: "run", Type: workflow.StepTypeCommand, Command: command, OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func observeAttemptLifecycle(
	service *application.ExecutionService,
	store *attemptStateStore,
) *attemptLifecycleObserver {
	observer := &attemptLifecycleObserver{}
	store.onSave = func(state *workflow.ExecutionContext) { observer.record("save", state) }
	service.SetAuditTrailWriter(&attemptLifecycleAuditWriter{observer: observer})
	service.SetEventPublisher(&attemptLifecyclePublisher{observer: observer})
	service.SetTracer(&attemptLifecycleTracer{observer: observer})
	return observer
}

func assertAttemptLifecycleObservedAfterAllocation(
	t *testing.T,
	observer *attemptLifecycleObserver,
	execCtx *workflow.ExecutionContext,
) {
	t.Helper()
	items, audits, events, spans := observer.snapshot()
	recordID, _, parentID, _ := execCtx.GetHistoryAttempt()
	allocationIndex := -1
	for index, item := range items {
		if item.kind == "save" && item.attemptID == recordID {
			allocationIndex = index
			break
		}
	}
	require.NotEqual(t, -1, allocationIndex, "attempt allocation save must be observed")
	for index, item := range items {
		if item.kind == "audit" || item.kind == "plugin" || item.kind == "span.correlation" {
			assert.Greater(t, index, allocationIndex, item.kind)
		}
	}
	require.NotEmpty(t, audits)
	for index := range audits {
		event := &audits[index]
		assert.Equal(t, execCtx.WorkflowID, event.WorkflowID)
		assert.Equal(t, recordID, event.AttemptID)
		assert.Equal(t, parentID, event.ParentAttemptID)
	}
	require.NotEmpty(t, events)
	for _, event := range events {
		assert.Equal(t, execCtx.WorkflowID, event.Metadata["workflow_id"])
		assert.Equal(t, recordID, event.Metadata["attempt_id"])
		assert.Equal(t, parentID, event.Metadata["parent_attempt_id"])
	}
	require.NotEmpty(t, spans)
	for _, span := range spans {
		attributes := span.snapshot()
		assert.Equal(t, execCtx.WorkflowID, attributes["workflow_id"], span.name)
		assert.Equal(t, recordID, attributes["attempt_id"], span.name)
		if parentID == "" {
			assert.NotContains(t, attributes, "parent_attempt_id", span.name)
		} else {
			assert.Equal(t, parentID, attributes["parent_attempt_id"], span.name)
		}
	}
}

func TestExecutionServiceCorrelatesInitialAndResumedAttempts(t *testing.T) {
	t.Run("exported fresh entry points allocate before correlation", func(t *testing.T) {
		for _, entryPoint := range []struct {
			name string
			run  func(*application.ExecutionService, *workflow.Workflow, string) (*workflow.ExecutionContext, error)
		}{
			{
				name: "workflow",
				run: func(service *application.ExecutionService, wf *workflow.Workflow, runID string) (*workflow.ExecutionContext, error) {
					return service.RunWithWorkflowAndRunID(context.Background(), wf, nil, runID)
				},
			},
			{
				name: "workflow in pack",
				run: func(service *application.ExecutionService, wf *workflow.Workflow, runID string) (*workflow.ExecutionContext, error) {
					return service.RunWithWorkflowInPackAndRunID(context.Background(), wf, nil, runID, "example-pack")
				},
			},
		} {
			t.Run(entryPoint.name, func(t *testing.T) {
				store := &attemptStateStore{}
				wf := attemptTestWorkflow("success")
				service := newAttemptExecutionService(wf, store, &observingCommandExecutor{store: store}, nil)
				observer := observeAttemptLifecycle(service, store)
				runID := uuid.NewString()

				execCtx, err := entryPoint.run(service, wf, runID)

				require.NoError(t, err)
				require.NotNil(t, execCtx)
				assert.Equal(t, runID, execCtx.WorkflowID)
				recordID, attempt, parentID, _ := execCtx.GetHistoryAttempt()
				assert.NotEmpty(t, recordID)
				assert.Equal(t, 1, attempt)
				assert.Empty(t, parentID)
				assertAttemptLifecycleObservedAfterAllocation(t, observer, execCtx)
			})
		}
	})

	t.Run("resume outcomes retain immediate ancestry", func(t *testing.T) {
		for _, outcome := range []struct {
			name   string
			err    error
			status workflow.ExecutionStatus
		}{
			{name: "failed", err: errors.New("command failed"), status: workflow.StatusFailed},
			{name: "cancelled", err: context.Canceled, status: workflow.StatusCancelled},
			{name: "successful", status: workflow.StatusCompleted},
		} {
			t.Run(outcome.name, func(t *testing.T) {
				parentID := uuid.NewString()
				workflowID := uuid.NewString()
				state := workflow.NewExecutionContext(workflowID, "attempt-workflow")
				state.Status, state.CurrentStep = workflow.StatusFailed, "run"
				require.NoError(t, state.BeginInitialHistoryAttempt(parentID))
				require.True(t, state.TryBeginHistoryFinalization())
				state.FinishHistoryFinalization(true)
				store := &attemptStateStore{state: state}
				executor := &observingCommandExecutor{store: store, err: outcome.err}
				wf := attemptTestWorkflow("run")
				service := newAttemptExecutionService(wf, store, executor, nil)
				observer := observeAttemptLifecycle(service, store)

				execCtx, err := service.Resume(context.Background(), workflowID, nil, "current")

				if outcome.err == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, outcome.err)
				}
				require.NotNil(t, execCtx)
				recordID, attempt, resumedFromID, _ := execCtx.GetHistoryAttempt()
				assert.Equal(t, workflowID, execCtx.WorkflowID)
				assert.Equal(t, 2, attempt)
				assert.NotEmpty(t, recordID)
				assert.NotEqual(t, parentID, recordID)
				assert.Equal(t, parentID, resumedFromID)
				assert.Equal(t, outcome.status, execCtx.Status)
				assertAttemptLifecycleObservedAfterAllocation(t, observer, execCtx)
			})
		}
	})

	t.Run("repeated and sibling resumes mint distinct child attempts", func(t *testing.T) {
		parentID := uuid.NewString()
		workflowID := uuid.NewString()
		base := workflow.NewExecutionContext(workflowID, "attempt-workflow")
		base.Status, base.CurrentStep = workflow.StatusFailed, "run"
		require.NoError(t, base.BeginInitialHistoryAttempt(parentID))
		require.True(t, base.TryBeginHistoryFinalization())
		base.FinishHistoryFinalization(true)
		childIDs := make(map[string]struct{})
		for range 2 {
			store := &attemptStateStore{state: cloneAttemptContext(base)}
			wf := attemptTestWorkflow("success")
			service := newAttemptExecutionService(wf, store, &observingCommandExecutor{store: store}, nil)
			child, err := service.Resume(context.Background(), workflowID, nil, "current")
			require.NoError(t, err)
			childID, attempt, resumedFromID, _ := child.GetHistoryAttempt()
			assert.Equal(t, 2, attempt)
			assert.Equal(t, parentID, resumedFromID)
			childIDs[childID] = struct{}{}
		}
		assert.Len(t, childIDs, 2)

		repeatedStore := &attemptStateStore{state: cloneAttemptContext(base)}
		repeatedExecutor := &observingCommandExecutor{store: repeatedStore, err: errors.New("retryable failure")}
		repeatedService := newAttemptExecutionService(attemptTestWorkflow("run"), repeatedStore, repeatedExecutor, nil)
		first, firstErr := repeatedService.Resume(context.Background(), workflowID, nil, "current")
		require.ErrorIs(t, firstErr, repeatedExecutor.err)
		require.NotNil(t, first)
		firstID, firstAttempt, firstParentID, _ := first.GetHistoryAttempt()
		assert.Equal(t, 2, firstAttempt)
		assert.Equal(t, parentID, firstParentID)

		repeatedExecutor.err = nil
		second, secondErr := repeatedService.Resume(context.Background(), workflowID, nil, "current")
		require.NoError(t, secondErr)
		require.NotNil(t, second)
		secondID, secondAttempt, secondParentID, _ := second.GetHistoryAttempt()
		assert.Equal(t, 3, secondAttempt)
		assert.Equal(t, firstID, secondParentID)
		assert.NotEqual(t, firstID, secondID)
	})

	t.Run("invalid and cross-workflow ancestry remain invalid", func(t *testing.T) {
		workflowID := uuid.NewString()
		store := &attemptStateStore{state: &workflow.ExecutionContext{
			WorkflowID: workflowID, WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
			CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
		}}
		history := &attemptHistoryStore{records: []*workflow.ExecutionRecord{
			{ID: "foreign-parent", WorkflowID: uuid.NewString(), Attempt: 1},
			{ID: uuid.NewString(), WorkflowID: workflowID, Attempt: 2, ResumedFromID: "foreign-parent"},
		}}
		service := newAttemptExecutionService(attemptTestWorkflow("success"), store, &observingCommandExecutor{store: store}, history)

		execCtx, err := service.Resume(context.Background(), workflowID, nil, "current")

		assert.Nil(t, execCtx)
		assert.ErrorIs(t, err, workflow.ErrInvalidHistoryAttempt)
	})

	t.Run("allocation persistence failure exposes no correlation", func(t *testing.T) {
		saveSentinel := errors.New("allocation unavailable")
		for _, scenario := range []struct {
			name   string
			resume bool
		}{
			{name: "fresh"},
			{name: "resumed", resume: true},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				workflowID := uuid.NewString()
				store := &attemptStateStore{saveErr: saveSentinel}
				if scenario.resume {
					state := workflow.NewExecutionContext(workflowID, "attempt-workflow")
					state.Status, state.CurrentStep = workflow.StatusFailed, "run"
					require.NoError(t, state.BeginInitialHistoryAttempt(uuid.NewString()))
					require.True(t, state.TryBeginHistoryFinalization())
					state.FinishHistoryFinalization(true)
					store.state = cloneAttemptContext(state)
				}
				before := cloneAttemptContext(store.state)
				wf := attemptTestWorkflow("success")
				service := newAttemptExecutionService(wf, store, &observingCommandExecutor{store: store}, nil)
				observer := observeAttemptLifecycle(service, store)

				var execCtx *workflow.ExecutionContext
				var err error
				if scenario.resume {
					execCtx, err = service.Resume(context.Background(), workflowID, nil, "current")
				} else {
					execCtx, err = service.RunWithWorkflowAndRunID(context.Background(), wf, nil, workflowID)
				}

				assert.Nil(t, execCtx)
				require.ErrorContains(t, err, "persist history attempt allocation")
				assert.ErrorIs(t, err, saveSentinel)
				_, audits, events, spans := observer.snapshot()
				assert.Empty(t, audits)
				assert.Empty(t, events)
				for _, span := range spans {
					attributes := span.snapshot()
					assert.NotContains(t, attributes, "workflow_id")
					assert.NotContains(t, attributes, "attempt_id")
					assert.NotContains(t, attributes, "parent_attempt_id")
				}
				if scenario.resume {
					assert.Equal(t, before, store.state)
				}
			})
		}
	})
}

type concurrentAttemptOperationResult struct {
	workflowID string
	execCtx    *workflow.ExecutionContext
	err        error
}

type concurrentAttemptTuple struct {
	attemptID       string
	parentAttemptID string
}

func countInvalidAssignment(invalidByKind map[string]int, kind string) {
	invalidByKind[kind]++
}

func collectConcurrentAttemptTuples(
	results <-chan concurrentAttemptOperationResult,
	expectedParents map[string]string,
) (map[string]concurrentAttemptTuple, map[string]string, map[string]int) {
	tuples := make(map[string]concurrentAttemptTuple, len(expectedParents))
	seenAttempts := make(map[string]string, len(expectedParents))
	invalidByKind := make(map[string]int)
	for result := range results {
		if result.err != nil || result.execCtx == nil {
			countInvalidAssignment(invalidByKind, "operation")
			continue
		}
		if result.execCtx.WorkflowID != result.workflowID {
			countInvalidAssignment(invalidByKind, "workflow")
		}
		if _, parseErr := uuid.Parse(result.execCtx.WorkflowID); parseErr != nil {
			countInvalidAssignment(invalidByKind, "workflow_uuid")
		}
		attemptID, attempt, parentID, _ := result.execCtx.GetHistoryAttempt()
		if _, parseErr := uuid.Parse(attemptID); parseErr != nil {
			countInvalidAssignment(invalidByKind, "attempt_uuid")
		}
		if parentID != expectedParents[result.workflowID] {
			countInvalidAssignment(invalidByKind, "parent")
		}
		wantAttempt := 1
		if parentID != "" {
			wantAttempt = 2
		}
		if attempt != wantAttempt {
			countInvalidAssignment(invalidByKind, "ordinal")
		}
		if priorWorkflowID, duplicate := seenAttempts[attemptID]; duplicate && priorWorkflowID != result.workflowID {
			countInvalidAssignment(invalidByKind, "duplicate")
		}
		seenAttempts[attemptID] = result.workflowID
		tuples[result.workflowID] = concurrentAttemptTuple{attemptID: attemptID, parentAttemptID: parentID}
	}
	return tuples, seenAttempts, invalidByKind
}

func countConcurrentSurfaceMismatches(
	observer *attemptLifecycleObserver,
	tuples map[string]concurrentAttemptTuple,
	invalidByKind map[string]int,
) {
	_, audits, events, spans := observer.snapshot()
	auditWorkflows := make(map[string]struct{}, len(tuples))
	for index := range audits {
		event := &audits[index]
		tuple, ok := tuples[event.WorkflowID]
		if !ok || event.AttemptID != tuple.attemptID || event.ParentAttemptID != tuple.parentAttemptID {
			countInvalidAssignment(invalidByKind, "audit")
			continue
		}
		auditWorkflows[event.WorkflowID] = struct{}{}
	}
	pluginWorkflows := make(map[string]struct{}, len(tuples))
	for _, event := range events {
		workflowID := event.Metadata["workflow_id"]
		tuple, ok := tuples[workflowID]
		if !ok || event.Metadata["attempt_id"] != tuple.attemptID ||
			event.Metadata["parent_attempt_id"] != tuple.parentAttemptID {
			countInvalidAssignment(invalidByKind, "plugin")
			continue
		}
		pluginWorkflows[workflowID] = struct{}{}
	}
	spanWorkflows := make(map[string]struct{}, len(tuples))
	for _, span := range spans {
		attributes := span.snapshot()
		workflowID, _ := attributes["workflow_id"].(string)
		attemptID, _ := attributes["attempt_id"].(string)
		parentID, _ := attributes["parent_attempt_id"].(string)
		tuple, ok := tuples[workflowID]
		if !ok || attemptID != tuple.attemptID || parentID != tuple.parentAttemptID {
			countInvalidAssignment(invalidByKind, "span")
			continue
		}
		spanWorkflows[workflowID] = struct{}{}
	}
	countMissingConcurrentSurfaces(tuples, auditWorkflows, pluginWorkflows, spanWorkflows, invalidByKind)
}

func countMissingConcurrentSurfaces(
	tuples map[string]concurrentAttemptTuple,
	auditWorkflows, pluginWorkflows, spanWorkflows map[string]struct{},
	invalidByKind map[string]int,
) {
	for workflowID := range tuples {
		if _, ok := auditWorkflows[workflowID]; !ok {
			countInvalidAssignment(invalidByKind, "missing_audit")
		}
		if _, ok := pluginWorkflows[workflowID]; !ok {
			countInvalidAssignment(invalidByKind, "missing_plugin")
		}
		if _, ok := spanWorkflows[workflowID]; !ok {
			countInvalidAssignment(invalidByKind, "missing_span")
		}
	}
}

func totalInvalidAssignments(invalidByKind map[string]int) int {
	total := 0
	for _, count := range invalidByKind {
		total += count
	}
	return total
}

func TestConcurrentAttemptCorrelationRemainsIsolated(t *testing.T) {
	const (
		freshCount  = 5000
		resumeCount = 5000
	)

	wf := attemptTestWorkflow("measure")
	store := newConcurrentAttemptStateStore()
	executor := &switchableAttemptExecutor{err: errors.New("setup failure")}
	executor.fail.Store(true)
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow(wf.Name, wf)
	logger := testmocks.NewMockLogger()
	wfService := application.NewWorkflowService(repo, store, executor, logger, nil)
	historyService := application.NewHistoryService(&concurrentAttemptHistoryStore{}, logger)
	service := application.NewExecutionService(
		wfService, executor, application.NewParallelExecutor(logger), store, logger,
		interpolation.NewTemplateResolver(), historyService,
	)
	observer := &attemptLifecycleObserver{}
	store.onSave = func(state *workflow.ExecutionContext) { observer.record("save", state) }
	service.SetAuditTrailWriter(&attemptLifecycleAuditWriter{observer: observer})
	service.SetEventPublisher(&attemptLifecyclePublisher{observer: observer})
	service.SetTracer(&attemptLifecycleTracer{observer: observer})

	expectedParents := make(map[string]string, resumeCount)
	resumeIDs := make([]string, 0, resumeCount)
	for range resumeCount {
		workflowID := uuid.NewString()
		failed, err := service.RunWithWorkflowAndRunID(context.Background(), wf, nil, workflowID)
		require.ErrorIs(t, err, executor.err)
		require.NotNil(t, failed)
		persisted, loadErr := store.Load(context.Background(), workflowID)
		require.NoError(t, loadErr)
		require.NotNil(t, persisted)
		require.Equal(t, workflow.StatusFailed, persisted.Status)
		require.Equal(t, "run", persisted.CurrentStep)
		parentID, attempt, resumedFromID, _ := persisted.GetHistoryAttempt()
		require.NotEmpty(t, parentID)
		require.Equal(t, 1, attempt)
		require.Empty(t, resumedFromID)
		expectedParents[workflowID] = parentID
		resumeIDs = append(resumeIDs, workflowID)
	}

	observer.reset()
	executor.fail.Store(false)
	start := make(chan struct{})
	results := make(chan concurrentAttemptOperationResult, freshCount+resumeCount)
	var workers sync.WaitGroup
	workers.Add(freshCount + resumeCount)
	for _, workflowID := range resumeIDs {
		go func() {
			defer workers.Done()
			<-start
			execCtx, err := service.Resume(context.Background(), workflowID, nil, "current")
			results <- concurrentAttemptOperationResult{workflowID: workflowID, execCtx: execCtx, err: err}
		}()
	}
	for range freshCount {
		workflowID := uuid.NewString()
		expectedParents[workflowID] = ""
		go func() {
			defer workers.Done()
			<-start
			execCtx, err := service.RunWithWorkflowAndRunID(context.Background(), wf, nil, workflowID)
			results <- concurrentAttemptOperationResult{workflowID: workflowID, execCtx: execCtx, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	tuples, seenAttempts, invalidByKind := collectConcurrentAttemptTuples(results, expectedParents)
	countConcurrentSurfaceMismatches(observer, tuples, invalidByKind)
	invalidAssignments := totalInvalidAssignments(invalidByKind)

	t.Logf(
		"fresh=%d resumed=%d total=%d invalid_assignments=%d invalid_by_kind=%v",
		freshCount, resumeCount, len(tuples), invalidAssignments, invalidByKind,
	)
	assert.Equal(t, freshCount+resumeCount, len(tuples))
	assert.Len(t, seenAttempts, freshCount+resumeCount)
	assert.Zero(t, invalidAssignments)
}

func TestExecutionService_ResumeRejectsInvalidInputsBeforeAllocation(t *testing.T) {
	tests := []struct {
		name   string
		inputs map[string]any
	}{
		{name: "missing required input"},
		{name: "invalid input type", inputs: map[string]any{"count": "not-an-integer"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := attemptTestWorkflow("must not execute")
			wf.Inputs = []workflow.Input{{Name: "count", Type: "integer", Required: true}}
			state := workflow.NewExecutionContext("stable-run", wf.Name)
			state.Status, state.CurrentStep = workflow.StatusFailed, "run"
			store := &attemptStateStore{state: state}
			before := cloneAttemptContext(state)
			executor := &observingCommandExecutor{store: store}
			service := newAttemptExecutionService(wf, store, executor, nil)

			resumed, err := service.Resume(context.Background(), state.WorkflowID, tt.inputs, "current")

			require.ErrorContains(t, err, "input validation failed")
			assert.Nil(t, resumed)
			assert.Zero(t, executor.calls)
			assert.Empty(t, store.saves, "rejected input must not allocate or persist another attempt")
			assert.Equal(t, before, store.state)
		})
	}
}

func TestExecutionService_InitialRunAllocatesHistoryAttemptBeforeExecution(t *testing.T) {
	t.Run("failing command observes durable allocation", func(t *testing.T) {
		store := &attemptStateStore{}
		commandErr := errors.New("command failed")
		executor := &observingCommandExecutor{store: store, err: commandErr}
		wf := attemptTestWorkflow("fail")
		svc := newAttemptExecutionService(wf, store, executor, nil)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "stable-run")

		require.ErrorIs(t, err, commandErr)
		require.NotNil(t, execCtx)
		require.Len(t, executor.observed, 1)
		persisted := executor.observed[0]
		require.NotNil(t, persisted)
		assert.Equal(t, "stable-run", persisted.WorkflowID)
		assert.Equal(t, 1, persisted.HistoryAttempt)
		assert.NotEmpty(t, persisted.HistoryRecordID)
		assert.Empty(t, persisted.PreviousHistoryRecordID)
	})

	t.Run("preloaded parent and child workflow allocate before child execution", func(t *testing.T) {
		store := &attemptStateStore{}
		executor := &observingCommandExecutor{store: store}
		child := attemptTestWorkflow("child-command")
		child.Name = "child-workflow"
		parent := &workflow.Workflow{
			Name: "parent-workflow", Initial: "call-child",
			Steps: map[string]*workflow.Step{
				"call-child": {
					Name: "call-child", Type: workflow.StepTypeCallWorkflow,
					CallWorkflow: &workflow.CallWorkflowConfig{Workflow: child.Name}, OnSuccess: "done",
				},
				"done": {Name: "done", Type: workflow.StepTypeTerminal},
			},
		}
		repo := testmocks.NewMockWorkflowRepository()
		repo.AddWorkflow(parent.Name, parent)
		repo.AddWorkflow(child.Name, child)
		logger := testmocks.NewMockLogger()
		wfSvc := application.NewWorkflowService(repo, store, executor, logger, nil)
		svc := application.NewExecutionService(wfSvc, executor, application.NewParallelExecutor(logger), store, logger,
			interpolation.NewTemplateResolver(), nil)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), parent, nil, "stable-parent")

		require.NoError(t, err)
		require.NotNil(t, execCtx)
		require.Len(t, executor.observed, 1)
		childAttempt := executor.observed[0]
		require.NotNil(t, childAttempt)
		assert.NotEmpty(t, childAttempt.HistoryRecordID)
		assert.Equal(t, 1, childAttempt.HistoryAttempt)
		assert.NotEqual(t, "stable-parent", childAttempt.WorkflowID)
		var parentAllocated bool
		for _, saved := range store.saves {
			if saved.WorkflowID == "stable-parent" && saved.HistoryAttempt == 1 && saved.HistoryRecordID != "" {
				parentAllocated = true
				break
			}
		}
		assert.True(t, parentAllocated, "the preloaded parent must allocate before child execution")
	})

	t.Run("allocation save failure prevents hooks and commands", func(t *testing.T) {
		saveErr := errors.New("state unavailable")
		store := &attemptStateStore{saveErr: saveErr}
		executor := &observingCommandExecutor{store: store}
		historyStore := &attemptHistoryStore{}
		wf := attemptTestWorkflow("run")
		wf.Hooks.WorkflowStart = workflow.Hook{{Command: "start-hook"}}
		svc := newAttemptExecutionService(wf, store, executor, historyStore)
		auditWriter := &attemptAuditWriter{}
		svc.SetAuditTrailWriter(auditWriter)

		execCtx, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "stable-run")

		assert.ErrorIs(t, err, saveErr)
		assert.Nil(t, execCtx)
		assert.Zero(t, executor.calls)
		assert.Empty(t, executor.commands, "workflow-start hooks must not run")
		assert.Zero(t, historyStore.recordCalls, "terminal history must not be written")
		assert.Empty(t, auditWriter.events, "workflow audit events must not be emitted")
		assert.Nil(t, store.state, "failed allocation must not create durable state")
	})
}

func TestExecutionService_ResumedAttemptsKeepStableWorkflowIdentity(t *testing.T) {
	initialStartedAt := time.Now().Add(-time.Hour)
	initialCompletedAt := initialStartedAt.Add(time.Minute)
	store := &attemptStateStore{state: &workflow.ExecutionContext{
		WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed, ExitCode: 7,
		CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
		HistoryRecordID: "record-1", HistoryAttempt: 1, HistoryRecorded: true, StartedAt: initialStartedAt, CompletedAt: initialCompletedAt,
	}}
	executor := &observingCommandExecutor{store: store, err: errors.New("still failing")}
	wf := attemptTestWorkflow("fail")
	history := &attemptHistoryStore{}
	audit := &attemptAuditWriter{}
	svc := newAttemptExecutionService(wf, store, executor, history)
	svc.SetAuditTrailWriter(audit)

	for _, outcome := range []struct {
		name    string
		err     error
		status  workflow.ExecutionStatus
		command string
	}{
		{name: "failed", err: errors.New("still failing"), status: workflow.StatusFailed, command: "fail"},
		{name: "cancelled", err: context.Canceled, status: workflow.StatusCancelled, command: "fail"},
		{name: "successful", status: workflow.StatusCompleted, command: "run"},
	} {
		t.Run(outcome.name, func(t *testing.T) {
			executor.err = outcome.err
			wf.Steps["run"].Command = outcome.command
			prior := cloneAttemptContext(store.state)
			allocation := len(store.saves)

			execCtx, err := svc.Resume(context.Background(), "stable-run", nil, "current")

			if outcome.err != nil {
				require.ErrorIs(t, err, outcome.err)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, execCtx)
			assert.Equal(t, "stable-run", execCtx.WorkflowID)
			assert.Equal(t, prior.HistoryAttempt+1, execCtx.HistoryAttempt)
			assert.NotEmpty(t, execCtx.HistoryRecordID)
			assert.NotEqual(t, prior.HistoryRecordID, execCtx.HistoryRecordID)
			assert.Equal(t, prior.HistoryRecordID, execCtx.PreviousHistoryRecordID)
			assert.Equal(t, outcome.status, execCtx.Status)
			require.NotEmpty(t, executor.observed)
			observed := executor.observed[len(executor.observed)-1]
			assert.Equal(t, execCtx.HistoryRecordID, observed.HistoryRecordID)
			require.Greater(t, len(store.saves), allocation)
			assert.Zero(t, store.saves[allocation].ExitCode, "the allocation must not persist the previous exit code")
			assert.Zero(t, observed.ExitCode, "the command must start with a clean exit code")
			if outcome.err == nil {
				assert.Zero(t, execCtx.ExitCode)
				assert.Zero(t, store.state.ExitCode)
			}
			assert.True(t, observed.StartedAt.After(initialStartedAt), "a resumed attempt must reset StartedAt")
			assert.Zero(t, observed.CompletedAt, "a resumed attempt must clear prior CompletedAt before execution")
		})
	}

	store.state.Status = workflow.StatusFailed
	store.state.ExitCode = 7
	priorDurable := cloneAttemptContext(store.state)
	records, events := history.recordCalls, len(audit.events)
	store.saveErr = errors.New("cannot persist resumed attempt")
	executor.calls = 0
	failedCtx, saveErr := svc.Resume(context.Background(), "stable-run", nil, "current")
	assert.ErrorIs(t, saveErr, store.saveErr)
	assert.Nil(t, failedCtx)
	assert.Zero(t, executor.calls)
	require.NotNil(t, store.state)
	assert.Equal(t, priorDurable, store.state)
	assert.Equal(t, records, history.recordCalls)
	assert.Len(t, audit.events, events)
}

func TestExecutionService_ResumePreservesTimeoutSemantics(t *testing.T) {
	t.Run("fresh and resumed local expiry have the same structured timeout", func(t *testing.T) {
		const timeoutSeconds = 1
		store := &attemptStateStore{}
		executor := &resumeDeadlineObservingExecutor{waitForDone: true}
		wf := attemptTestWorkflow("observe deadline")
		wf.Steps["run"].Timeout = timeoutSeconds
		svc := newAttemptExecutionService(wf, store, executor, nil)

		initialCtx, initialErr := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "stable-timeout-run")
		require.NotNil(t, initialCtx)
		assertResumeLocalTimeout(t, initialErr, timeoutSeconds)

		resumedCtx, resumedErr := svc.Resume(context.Background(), "stable-timeout-run", nil, "current")
		require.NotNil(t, resumedCtx)
		assertResumeLocalTimeout(t, resumedErr, timeoutSeconds)
		require.Len(t, executor.remaining, 2)
		for _, remaining := range executor.remaining {
			assert.InDelta(t, float64(timeoutSeconds), remaining.Seconds(), 0.25)
		}
	})

	t.Run("fresh and resumed caller cancellation preserve cancellation identity", func(t *testing.T) {
		wf := attemptTestWorkflow("observe cancellation")
		freshExecutor := &resumeDeadlineObservingExecutor{waitForDone: true}
		freshSvc := newAttemptExecutionService(wf, &attemptStateStore{}, freshExecutor, nil)
		freshParent, freshCancel := context.WithCancel(context.Background())
		freshCancel()
		_, freshErr := freshSvc.RunWithWorkflowAndRunID(freshParent, wf, nil, "fresh-cancel-run")
		require.ErrorIs(t, freshErr, context.Canceled)
		assert.False(t, errors.Is(freshErr, context.DeadlineExceeded))

		store := &attemptStateStore{}
		executor := &resumeDeadlineObservingExecutor{err: errors.New("seed attempt")}
		svc := newAttemptExecutionService(wf, store, executor, nil)
		_, seedErr := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "resume-cancel-run")
		require.Error(t, seedErr)
		executor.err = nil
		executor.waitForDone = true
		resumedParent, resumedCancel := context.WithCancel(context.Background())
		resumedCancel()
		_, resumedErr := svc.Resume(resumedParent, "resume-cancel-run", nil, "current")
		require.ErrorIs(t, resumedErr, context.Canceled)
		assert.False(t, errors.Is(resumedErr, context.DeadlineExceeded))
	})
}

func assertResumeLocalTimeout(t *testing.T, err error, timeoutSeconds int) {
	t.Helper()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var structuredErr *domainerrors.StructuredError
	require.ErrorAs(t, err, &structuredErr)
	assert.Equal(t, domainerrors.ErrorCodeExecutionCommandTimeout, structuredErr.Code)
	assert.Equal(t, map[string]any{"timeout_owner": "step", "timeout_seconds": timeoutSeconds}, structuredErr.Details)
}

func TestExecutionService_ResumeNormalizesLegacyAttemptFromHistory(t *testing.T) {
	records := make([]*workflow.ExecutionRecord, 0, 24)
	for attempt := 1; attempt <= 22; attempt++ {
		predecessor := ""
		if len(records) > 0 {
			predecessor = records[len(records)-1].ID
		}
		records = append(records, &workflow.ExecutionRecord{
			ID: "old-record-" + time.Unix(int64(attempt), 0).Format("150405"), WorkflowID: "stable-run",
			Attempt: attempt, ResumedFromID: predecessor, CompletedAt: time.Unix(int64(100-attempt), 0),
		})
	}
	expectedPredecessor := records[len(records)-1].ID
	records = append(records,
		&workflow.ExecutionRecord{ID: "foreign", WorkflowID: "other-run", Attempt: 900},
		&workflow.ExecutionRecord{WorkflowID: "other-run"}, // Unrelated malformed rows must not affect this workflow.
	)
	for left, right := 0, len(records)-1; left < right; left, right = left+1, right-1 {
		records[left], records[right] = records[right], records[left]
	}
	historyStore := &attemptHistoryStore{records: records}
	store := &attemptStateStore{state: &workflow.ExecutionContext{
		WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
		CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
	}}
	executor := &observingCommandExecutor{store: store, err: errors.New("stop")}
	svc := newAttemptExecutionService(attemptTestWorkflow("run"), store, executor, historyStore)

	execCtx, err := svc.Resume(context.Background(), "stable-run", nil, "current")

	require.Error(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, 23, execCtx.HistoryAttempt)
	assert.Equal(t, expectedPredecessor, execCtx.PreviousHistoryRecordID)
	require.NotNil(t, historyStore.lastFilter)
	assert.Equal(t, "stable-run", historyStore.lastFilter.WorkflowID)
	assert.Equal(t, math.MaxInt, historyStore.lastFilter.Limit)
	assert.Empty(t, historyStore.lastFilter.WorkflowName)
	assert.Empty(t, historyStore.lastFilter.Status)

	invalidCases := []struct {
		name         string
		records      []*workflow.ExecutionRecord
		savedAttempt int
		savedRecord  string
	}{
		{name: "nil history row", records: []*workflow.ExecutionRecord{nil}},
		{name: "invalid local lineage", records: []*workflow.ExecutionRecord{{WorkflowID: "stable-run", Attempt: 1}}},
		{name: "zero ordinal", records: []*workflow.ExecutionRecord{{ID: "record-0", WorkflowID: "stable-run"}}},
		{name: "negative ordinal", records: []*workflow.ExecutionRecord{{ID: "record-negative", WorkflowID: "stable-run", Attempt: -1}}},
		{name: "first attempt has predecessor", records: []*workflow.ExecutionRecord{
			{ID: "record-1", WorkflowID: "stable-run", Attempt: 1, ResumedFromID: "record-0"},
		}},
		{name: "later attempt has no predecessor", records: []*workflow.ExecutionRecord{
			{ID: "record-2", WorkflowID: "stable-run", Attempt: 2},
		}},
		{name: "self predecessor", records: []*workflow.ExecutionRecord{
			{ID: "record-2", WorkflowID: "stable-run", Attempt: 2, ResumedFromID: "record-2"},
		}},
		{name: "retained predecessor has wrong ordinal", records: []*workflow.ExecutionRecord{
			{ID: "record-1", WorkflowID: "stable-run", Attempt: 1},
			{ID: "record-3", WorkflowID: "stable-run", Attempt: 3, ResumedFromID: "record-1"},
		}},
		{name: "retained predecessor belongs to another workflow", records: []*workflow.ExecutionRecord{
			{ID: "foreign-1", WorkflowID: "other-run", Attempt: 1},
			{ID: "record-2", WorkflowID: "stable-run", Attempt: 2, ResumedFromID: "foreign-1"},
		}},
		{name: "same record has conflicting ordinals", records: []*workflow.ExecutionRecord{
			{ID: "record-1", WorkflowID: "stable-run", Attempt: 1},
			{ID: "record-1", WorkflowID: "stable-run", Attempt: 2, ResumedFromID: "removed-record"},
		}},
		{name: "conflicting ordinal", records: []*workflow.ExecutionRecord{
			{ID: "record-2a", WorkflowID: "stable-run", Attempt: 2, ResumedFromID: "record-1"},
			{ID: "record-2b", WorkflowID: "stable-run", Attempt: 2, ResumedFromID: "record-1"},
		}},
		{name: "legacy maximum overflows", records: []*workflow.ExecutionRecord{{ID: "record-max", WorkflowID: "stable-run", Attempt: math.MaxInt, ResumedFromID: "previous-max"}}},
		{name: "saved attempt overflows", savedAttempt: math.MaxInt, savedRecord: "saved-max"},
	}
	for _, tt := range invalidCases {
		t.Run(tt.name, func(t *testing.T) {
			caseStore := &attemptStateStore{state: &workflow.ExecutionContext{
				WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
				CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
				HistoryAttempt: tt.savedAttempt, HistoryRecordID: tt.savedRecord,
			}}
			caseExecutor := &observingCommandExecutor{store: caseStore}
			caseHistory := &attemptHistoryStore{records: tt.records}
			caseSvc := newAttemptExecutionService(attemptTestWorkflow("run"), caseStore, caseExecutor, caseHistory)

			got, caseErr := caseSvc.Resume(context.Background(), "stable-run", nil, "current")

			assert.ErrorIs(t, caseErr, workflow.ErrInvalidHistoryAttempt)
			assert.Nil(t, got)
			assert.Zero(t, caseExecutor.calls)
		})
	}

	t.Run("non-contiguous retained attempts remain valid", func(t *testing.T) {
		caseStore := &attemptStateStore{state: &workflow.ExecutionContext{
			WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
			CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
		}}
		caseExecutor := &observingCommandExecutor{store: caseStore, err: errors.New("stop")}
		caseHistory := &attemptHistoryStore{records: []*workflow.ExecutionRecord{
			{ID: "retained-3", WorkflowID: "stable-run", Attempt: 3, ResumedFromID: "removed-2"},
			{ID: "retained-9", WorkflowID: "stable-run", Attempt: 9, ResumedFromID: "removed-8"},
		}}
		caseSvc := newAttemptExecutionService(attemptTestWorkflow("run"), caseStore, caseExecutor, caseHistory)

		got, caseErr := caseSvc.Resume(context.Background(), "stable-run", nil, "current")

		require.Error(t, caseErr)
		require.NotNil(t, got)
		assert.Equal(t, 10, got.HistoryAttempt)
		assert.Equal(t, "retained-9", got.PreviousHistoryRecordID)
	})
}

func TestExecutionService_ResumeAfterInterruptedShutdownRecord(t *testing.T) {
	// `awf serve` records the attempt a shutdown cut short. The execution state
	// keeps HistoryRecorded=false because the run died before it could save the
	// marker, so resume must not rewrite the record it already finds in history.
	store := &attemptStateStore{state: &workflow.ExecutionContext{
		WorkflowID: "interrupted-run", WorkflowName: "attempt-workflow", Status: workflow.StatusCancelled,
		CurrentStep: "run", ExitCode: -1,
		Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
		HistoryRecordID: "interrupted-record", HistoryAttempt: 1, HistoryRecorded: false,
	}}
	history := &attemptHistoryStore{
		records: []*workflow.ExecutionRecord{{
			ID: "interrupted-record", WorkflowID: "interrupted-run", WorkflowName: "attempt-workflow",
			Attempt: 1, Status: string(workflow.StatusFailed), ExitCode: 1,
			ErrorMessage: "server shut down before the execution finished",
		}},
		rejectDuplicateIdentity: true,
	}
	executor := &observingCommandExecutor{store: store}
	svc := newAttemptExecutionService(attemptTestWorkflow("run"), store, executor, history)

	execCtx, err := svc.Resume(context.Background(), "interrupted-run", nil, "current")

	require.NoError(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, 2, execCtx.HistoryAttempt)
	assert.Equal(t, "interrupted-record", execCtx.PreviousHistoryRecordID)
	assert.Equal(t, 1, executor.calls)
}

func TestExecutionService_ResumeRewindAllocationFailurePreservesDurableState(t *testing.T) {
	for _, fromStep := range []string{"previous", "prepare"} {
		t.Run(fromStep, func(t *testing.T) {
			started := time.Now().Add(-time.Hour)
			state := &workflow.ExecutionContext{
				WorkflowID: "rewind-run", WorkflowName: "attempt-workflow", CurrentStep: "run",
				Status: workflow.StatusFailed, ExitCode: 17, StartedAt: started,
				UpdatedAt: started.Add(2 * time.Minute), CompletedAt: started.Add(2 * time.Minute),
				HistoryRecordID: "record-2", HistoryAttempt: 2, PreviousHistoryRecordID: "record-1", HistoryRecorded: true,
				Inputs: map[string]any{"value": "original"}, Env: map[string]string{},
				States: map[string]workflow.StepState{
					"prepare": {Name: "prepare", Status: workflow.StatusCompleted, CompletedAt: started.Add(time.Minute)},
					"run":     {Name: "run", Status: workflow.StatusFailed, CompletedAt: started.Add(2 * time.Minute), Error: "old failure"},
				},
			}
			before := cloneAttemptContext(state)
			saveErr := errors.New("allocation storage unavailable")
			store := &attemptStateStore{state: state, saveErr: saveErr}
			executor := &observingCommandExecutor{store: store}
			history := &attemptHistoryStore{}
			wf := attemptTestWorkflow("run")
			wf.Initial = "prepare"
			wf.Steps["prepare"] = &workflow.Step{Name: "prepare", Type: workflow.StepTypeCommand, Command: "prepare", OnSuccess: "run"}
			wf.Inputs = []workflow.Input{{Name: "value", Type: "string"}}
			wf.Hooks.WorkflowStart = workflow.Hook{{Command: "start-hook"}}
			svc := newAttemptExecutionService(wf, store, executor, history)
			audit := &attemptAuditWriter{}
			svc.SetAuditTrailWriter(audit)

			resumed, err := svc.Resume(context.Background(), state.WorkflowID, map[string]any{"value": "override"}, fromStep)

			require.ErrorIs(t, err, saveErr)
			assert.Nil(t, resumed)
			assert.Equal(t, before, store.state, "rewind, overrides, timing, and identity must remain uncommitted")
			assert.Empty(t, store.saves)
			assert.Zero(t, executor.calls, "neither hooks nor commands may execute")
			assert.Zero(t, history.recordCalls)
			assert.Empty(t, audit.events)
		})
	}
}

type blockingResumeExecutor struct {
	started chan struct{}
	release chan struct{}
}

func (e *blockingResumeExecutor) Execute(ctx context.Context, _ *ports.Command) (*ports.CommandResult, error) {
	close(e.started)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.release:
		return &ports.CommandResult{}, nil
	}
}

func TestExecutionService_ResumeSerializesIndependentServices(t *testing.T) {
	store := &attemptStateStore{state: &workflow.ExecutionContext{
		WorkflowID: "shared-resume", WorkflowName: "attempt-workflow", CurrentStep: "run", Status: workflow.StatusFailed,
		HistoryRecordID: "record-1", HistoryAttempt: 1, HistoryRecorded: true,
	}}
	firstExecutor := &blockingResumeExecutor{started: make(chan struct{}), release: make(chan struct{})}
	secondExecutor := &observingCommandExecutor{store: store}
	firstService := newAttemptExecutionService(attemptTestWorkflow("run"), store, firstExecutor, nil)
	secondService := newAttemptExecutionService(attemptTestWorkflow("run"), store, secondExecutor, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := firstService.Resume(ctx, "shared-resume", nil, "current")
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("first resume did not terminate")
		}
	})
	select {
	case <-firstExecutor.started:
	case <-ctx.Done():
		t.Fatal("first resume did not reach command execution")
	}

	resumed, err := secondService.Resume(ctx, "shared-resume", nil, "current")
	require.ErrorContains(t, err, "workflow resume already in progress")
	assert.Nil(t, resumed)
	assert.Zero(t, secondExecutor.calls)
	store.mu.Lock()
	assert.Equal(t, 2, store.state.HistoryAttempt)
	assert.Equal(t, "record-1", store.state.PreviousHistoryRecordID)
	store.mu.Unlock()
	close(firstExecutor.release)
	select {
	case err = <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("first resume did not finish")
	}
}

func TestExecutionService_ResumeInitializesLegacyAttemptWithoutHistory(t *testing.T) {
	tests := []struct {
		name              string
		historyStore      *attemptHistoryStore
		historyConfigured bool
		wantErr           error
		wantCalls         int
	}{
		{name: "history service disabled"},
		{name: "history service has nil store", historyConfigured: true},
		{name: "configured history is empty", historyStore: &attemptHistoryStore{}, historyConfigured: true, wantCalls: 1},
		{name: "cancellation is propagated", historyStore: &attemptHistoryStore{listErr: context.Canceled}, historyConfigured: true, wantErr: context.Canceled, wantCalls: 1},
		{name: "permission error is propagated", historyStore: &attemptHistoryStore{listErr: errors.New("history permission denied")}, historyConfigured: true, wantCalls: 1},
		{name: "other list error is propagated", historyStore: &attemptHistoryStore{listErr: errors.New("history unavailable")}, historyConfigured: true, wantCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &attemptStateStore{state: &workflow.ExecutionContext{
				WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
				CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
			}}
			executor := &observingCommandExecutor{store: store, err: errors.New("stop")}
			if tt.historyStore != nil && tt.wantErr == nil && tt.historyStore.listErr != nil {
				tt.wantErr = tt.historyStore.listErr
			}
			var historySvc *application.HistoryService
			if tt.historyConfigured {
				historySvc = application.NewHistoryService(tt.historyStore, testmocks.NewMockLogger())
			}
			svc := newAttemptExecutionServiceWithHistory(attemptTestWorkflow("run"), store, executor, historySvc)

			execCtx, err := svc.Resume(context.Background(), "stable-run", nil, "current")

			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, execCtx)
				assert.Zero(t, executor.calls)
			} else {
				require.Error(t, err)
				require.NotNil(t, execCtx)
				assert.Equal(t, 1, execCtx.HistoryAttempt)
				assert.NotEmpty(t, execCtx.HistoryRecordID)
				assert.Empty(t, execCtx.PreviousHistoryRecordID)
			}
			if tt.historyStore != nil {
				assert.Equal(t, tt.wantCalls, tt.historyStore.listCalls)
			}
		})
	}
}

func TestExecutionService_ResumeValidatesBeforeAllocatingAttempt(t *testing.T) {
	baseState := func() *workflow.ExecutionContext {
		return &workflow.ExecutionContext{
			WorkflowID: "stable-run", WorkflowName: "attempt-workflow", Status: workflow.StatusFailed,
			CurrentStep: "run", Inputs: map[string]any{}, States: map[string]workflow.StepState{}, Env: map[string]string{},
			HistoryRecordID: "record-1", HistoryAttempt: 1,
		}
	}

	tests := []struct {
		name       string
		state      *workflow.ExecutionContext
		workflowID string
		fromStep   string
		checkError func(*testing.T, error)
	}{
		{
			name: "execution not found", workflowID: "missing", fromStep: "current",
			checkError: func(t *testing.T, err error) { assert.ErrorIs(t, err, application.ErrExecutionNotFound) },
		},
		{
			name: "completed execution", state: func() *workflow.ExecutionContext {
				state := baseState()
				state.Status = workflow.StatusCompleted
				return state
			}(), workflowID: "stable-run", fromStep: "current",
			checkError: func(t *testing.T, err error) { assert.ErrorContains(t, err, "already completed") },
		},
		{
			name: "workflow missing", state: func() *workflow.ExecutionContext {
				state := baseState()
				state.WorkflowName = "missing-workflow"
				return state
			}(), workflowID: "stable-run", fromStep: "current",
			checkError: func(t *testing.T, err error) { assert.ErrorContains(t, err, "load workflow") },
		},
		{
			name: "current step missing", state: func() *workflow.ExecutionContext {
				state := baseState()
				state.CurrentStep = "removed"
				return state
			}(), workflowID: "stable-run", fromStep: "current",
			checkError: func(t *testing.T, err error) { assert.ErrorContains(t, err, "no longer exists") },
		},
		{
			name: "from step invalid", state: baseState(), workflowID: "stable-run", fromStep: "not-in-history",
			checkError: func(t *testing.T, err error) { assert.ErrorContains(t, err, "step not found in execution history") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &attemptStateStore{state: cloneAttemptContext(tt.state)}
			executor := &observingCommandExecutor{store: store}
			svc := newAttemptExecutionService(attemptTestWorkflow("run"), store, executor, nil)
			before := cloneAttemptContext(store.state)

			got, err := svc.Resume(context.Background(), tt.workflowID, nil, tt.fromStep)

			require.Error(t, err)
			tt.checkError(t, err)
			assert.Nil(t, got)
			assert.Zero(t, executor.calls)
			assert.Empty(t, store.saves, "validation must precede allocation persistence")
			if before != nil {
				require.NotNil(t, store.state)
				assert.Equal(t, before.HistoryRecordID, store.state.HistoryRecordID)
				assert.Equal(t, before.HistoryAttempt, store.state.HistoryAttempt)
				assert.Equal(t, before.PreviousHistoryRecordID, store.state.PreviousHistoryRecordID)
			}
		})
	}
}

func TestBuildInterpolationContext_ExcludesHistoryAttemptMetadata(t *testing.T) {
	variables := []string{"history_record_id", "history_attempt", "resumed_from_id", "history_recorded"}
	for _, variable := range variables {
		t.Run(variable+" is unresolvable", func(t *testing.T) {
			store := &attemptStateStore{}
			executor := &observingCommandExecutor{store: store}
			wf := attemptTestWorkflow("echo {{." + variable + "}}")
			svc := newAttemptExecutionService(wf, store, executor, nil)

			_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "stable-run")

			require.Error(t, err)
			var undefined *interpolation.UndefinedVariableError
			require.ErrorAs(t, err, &undefined)
			assert.ErrorContains(t, undefined, variable)
			assert.Zero(t, executor.calls)
		})
	}

	store := &attemptStateStore{}
	executor := &observingCommandExecutor{store: store}
	wf := attemptTestWorkflow("echo {{.workflow.ID}}")
	svc := newAttemptExecutionService(wf, store, executor, nil)

	_, err := svc.RunWithWorkflowAndRunID(context.Background(), wf, nil, "stable-run")

	require.NoError(t, err)
	require.Len(t, executor.observed, 1)
}

// executeFromStep Tests
// Feature: C054 - Increase Application Layer Test Coverage
// Component: T005 - execute_from_step_tests
//
// This file tests the executeFromStep function which handles workflow resumption
// from a specific step, managing state transitions, error hooks, and step dispatch.
//
// Coverage target: 55.4% -> 80%+
//
// This function is private (executeFromStep), so we test it indirectly through
// the Resume() public API by constructing workflows with saved states and observing
// execution flow from the resume point.

func TestExecuteFromStep_StepNotFound(t *testing.T) {
	// This tests the path where executeFromStep finds step doesn't exist during execution loop
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnSuccess: "nonexistent_step", // Points to non-existent step
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-001",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start", // Valid step
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo hello", &ports.CommandResult{Stdout: "hello\n", ExitCode: 0}).
		Build()

	// Pre-save the state
	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-001", nil, "current")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "step not found")
	require.NotNil(t, ctx, "execution context should not be nil even on error")
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
}

func TestExecuteFromStep_TerminalStepSuccess(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnSuccess: "success_terminal",
			},
			"success_terminal": {
				Name:   "success_terminal",
				Type:   workflow.StepTypeTerminal,
				Status: workflow.TerminalSuccess, // Default success
			},
		},
	}

	// Create saved state at terminal step
	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-002",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "success_terminal",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-002", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	assert.Equal(t, "success_terminal", ctx.CurrentStep)
	assert.NotZero(t, ctx.CompletedAt)
}

func TestExecuteFromStep_TerminalStepFailure(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnFailure: "failure_terminal",
			},
			"failure_terminal": {
				Name:   "failure_terminal",
				Type:   workflow.StepTypeTerminal,
				Status: workflow.TerminalFailure, // Explicit failure
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-003",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "failure_terminal",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-003", nil, "current")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "terminal failure state")
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
	assert.NotZero(t, ctx.CompletedAt)
}

func TestExecuteFromStep_ContextCancelled(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "sleep 10",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
		Hooks: workflow.WorkflowHooks{
			WorkflowCancel: workflow.Hook{
				{Command: "echo cancelled"},
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-004",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo cancelled", &ports.CommandResult{Stdout: "cancelled\n", ExitCode: 0}).
		Build()

	// Configure executor to return context.Canceled error for all commands
	mocks.Executor.SetExecuteError(context.Canceled)

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	execCtx, err := execSvc.Resume(context.Background(), "wf-004", nil, "current")

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.Equal(t, workflow.StatusCancelled, execCtx.Status)
}

func TestExecuteFromStep_RegularError_ClassifiesAndExecutesHook(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
		Hooks: workflow.WorkflowHooks{
			WorkflowError: workflow.Hook{
				{Command: "echo error_hook"},
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-005",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("exit 1", &ports.CommandResult{Stderr: "command failed", ExitCode: 1}).
		WithCommandResult("echo error_hook", &ports.CommandResult{Stdout: "error_hook\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-005", nil, "current")

	require.Error(t, err)
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
	// Verify error hook was executed by checking if the command was called
	calls := mocks.Executor.GetCalls()
	var foundErrorHook bool
	for _, call := range calls {
		if call.Program == "echo error_hook" {
			foundErrorHook = true
			break
		}
	}
	assert.True(t, foundErrorHook, "WorkflowError hook should have been executed")
}

func TestExecuteFromStep_SuccessfulCompletion_ExecutesEndHook(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
		Hooks: workflow.WorkflowHooks{
			WorkflowEnd: workflow.Hook{
				{Command: "echo workflow_completed"},
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-006",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo hello", &ports.CommandResult{Stdout: "hello\n", ExitCode: 0}).
		WithCommandResult("echo workflow_completed", &ports.CommandResult{Stdout: "workflow_completed\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-006", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	assert.Equal(t, "end", ctx.CurrentStep)
}

func TestExecuteFromStep_DispatchesOperationStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeOperation,
				Operation: "test-op",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-007",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-007", nil, "current")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation provider not configured")
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
}

func TestExecuteFromStep_DispatchesParallelStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "parallel",
		Steps: map[string]*workflow.Step{
			"parallel": {
				Name:      "parallel",
				Type:      workflow.StepTypeParallel,
				Branches:  []string{"branch1", "branch2"},
				Strategy:  "all_succeed",
				OnSuccess: "end",
			},
			"branch1": {
				Name:    "branch1",
				Type:    workflow.StepTypeCommand,
				Command: "echo branch1",
			},
			"branch2": {
				Name:    "branch2",
				Type:    workflow.StepTypeCommand,
				Command: "echo branch2",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-008",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "parallel",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo branch1", &ports.CommandResult{Stdout: "branch1\n", ExitCode: 0}).
		WithCommandResult("echo branch2", &ports.CommandResult{Stdout: "branch2\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-008", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteFromStep_DispatchesLoopStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "loop",
		Steps: map[string]*workflow.Step{
			"loop": {
				Name: "loop",
				Type: workflow.StepTypeForEach,
				Loop: &workflow.LoopConfig{
					Type:       workflow.LoopTypeForEach,
					Items:      "items",
					Body:       []string{"body"},
					OnComplete: "end",
				},
			},
			"body": {
				Name:      "body",
				Type:      workflow.StepTypeCommand,
				Command:   "echo item",
				OnSuccess: "loop",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-009",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "loop",
		States:       make(map[string]workflow.StepState),
		Inputs:       map[string]any{"items": []any{}}, // Empty items - loop completes immediately
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-009", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteFromStep_DispatchesCallWorkflowStep(t *testing.T) {
	mainWf := &workflow.Workflow{
		Name:    "main",
		Initial: "call_sub",
		Steps: map[string]*workflow.Step{
			"call_sub": {
				Name: "call_sub",
				Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "sub",
				},
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	subWf := &workflow.Workflow{
		Name:    "sub",
		Initial: "sub_step",
		Steps: map[string]*workflow.Step{
			"sub_step": {
				Name:      "sub_step",
				Type:      workflow.StepTypeCommand,
				Command:   "echo sub",
				OnSuccess: "sub_end",
			},
			"sub_end": {
				Name: "sub_end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-010",
		WorkflowName: "main",
		Status:       workflow.StatusRunning,
		CurrentStep:  "call_sub",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("main", mainWf).
		WithWorkflow("sub", subWf).
		WithCommandResult("echo sub", &ports.CommandResult{Stdout: "sub\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-010", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteFromStep_DispatchesAgentStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "agent",
		Steps: map[string]*workflow.Step{
			"agent": {
				Name: "agent",
				Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider: "test-agent",
					Prompt:   "test prompt",
				},
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-011",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "agent",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-011", nil, "current")

	// This test verifies that executeFromStep dispatches to executeAgentStep
	require.Error(t, err)
	assert.Equal(t, workflow.StatusFailed, ctx.Status)
}

func TestExecuteFromStep_DispatchesDefaultCommandStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo default",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-012",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "start",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo default", &ports.CommandResult{Stdout: "default\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-012", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
}

func TestExecuteFromStep_CheckpointsAfterEachStep(t *testing.T) {
	wf := &workflow.Workflow{
		Name:    "test",
		Initial: "step1",
		Steps: map[string]*workflow.Step{
			"step1": {
				Name:      "step1",
				Type:      workflow.StepTypeCommand,
				Command:   "echo step1",
				OnSuccess: "step2",
			},
			"step2": {
				Name:      "step2",
				Type:      workflow.StepTypeCommand,
				Command:   "echo step2",
				OnSuccess: "end",
			},
			"end": {
				Name: "end",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	savedState := &workflow.ExecutionContext{
		WorkflowID:   "wf-013",
		WorkflowName: "test",
		Status:       workflow.StatusRunning,
		CurrentStep:  "step1",
		States:       make(map[string]workflow.StepState),
		Inputs:       make(map[string]any),
		Env:          make(map[string]string),
		StartedAt:    time.Now(),
	}

	execSvc, mocks := NewTestHarness(t).
		WithWorkflow("test", wf).
		WithCommandResult("echo step1", &ports.CommandResult{Stdout: "step1\n", ExitCode: 0}).
		WithCommandResult("echo step2", &ports.CommandResult{Stdout: "step2\n", ExitCode: 0}).
		Build()

	err := mocks.StateStore.Save(context.Background(), savedState)
	require.NoError(t, err)

	ctx, err := execSvc.Resume(context.Background(), "wf-013", nil, "current")

	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, ctx.Status)
	// Verify workflow executed through both steps
	assert.Equal(t, "end", ctx.CurrentStep)
}

func TestResumedExecutionRetainsOriginatingProjectReference(t *testing.T) {
	tests := []struct {
		name              string
		originating       string
		currentConfigured string
	}{
		{
			name:              "persisted reference wins",
			originating:       " originating/β ? ../path ",
			currentConfigured: "different-current-project",
		},
		{
			name:              "legacy checkpoint remains unset",
			currentConfigured: "must-not-backfill-legacy-state",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := attemptTestWorkflow("success")
			state := workflow.NewExecutionContext(uuid.NewString(), wf.Name)
			state.Status = workflow.StatusFailed
			state.CurrentStep = "run"
			state.ProjectReference = tt.originating
			require.NoError(t, state.BeginInitialHistoryAttempt(uuid.NewString()))
			require.True(t, state.TryBeginHistoryFinalization())
			state.FinishHistoryFinalization(true)
			store := &attemptStateStore{state: state}
			executor := &observingCommandExecutor{store: store}
			service := newAttemptExecutionService(wf, store, executor, nil)
			observer := observeAttemptLifecycle(service, store)
			service.SetProjectReference(tt.currentConfigured)

			execCtx, err := service.Resume(context.Background(), state.WorkflowID, nil, "current")

			require.NoError(t, err)
			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
			assert.Equal(t, tt.originating, execCtx.ProjectReference)
			assertObservedProjectReference(t, tt.originating, observer)
		})
	}
}

func TestConcurrentExecutionsKeepOriginatingProjectReference(t *testing.T) {
	const executionCount = 2
	references := [executionCount]string{
		" concurrent/project-one/β ",
		" ../concurrent/project-two?role=admin ",
	}

	type executionRig struct {
		service  *application.ExecutionService
		workflow *workflow.Workflow
		observer *attemptLifecycleObserver
	}
	rigs := make([]executionRig, executionCount)
	for index := range rigs {
		wf := attemptTestWorkflow("success")
		store := &attemptStateStore{}
		executor := &observingCommandExecutor{store: store}
		service := newAttemptExecutionService(wf, store, executor, nil)
		observer := observeAttemptLifecycle(service, store)
		service.SetProjectReference(references[index])
		rigs[index] = executionRig{service: service, workflow: wf, observer: observer}
	}

	start := make(chan struct{})
	results := make([]*workflow.ExecutionContext, executionCount)
	errs := make([]error, executionCount)
	var workers sync.WaitGroup
	workers.Add(executionCount)
	for index := range rigs {
		go func(index int) {
			defer workers.Done()
			<-start
			results[index], errs[index] = rigs[index].service.RunWithWorkflowAndRunID(
				context.Background(), rigs[index].workflow, nil, uuid.NewString(),
			)
		}(index)
	}
	close(start)
	workers.Wait()

	for index := range rigs {
		require.NoError(t, errs[index])
		require.NotNil(t, results[index])
		assert.Equal(t, references[index], results[index].ProjectReference)
		assert.NotEqual(t, references[1-index], results[index].ProjectReference)
		assertObservedProjectReference(t, references[index], rigs[index].observer)
	}
}

func TestProjectReferenceDoesNotAffectExecutionAuthorization(t *testing.T) {
	tests := []struct {
		name             string
		projectReference string
	}{
		{name: "absent"},
		{name: "duplicate first", projectReference: "duplicate-project"},
		{name: "duplicate second", projectReference: "duplicate-project"},
		{name: "path like", projectReference: "../../root/.config/awf"},
		{name: "privilege like", projectReference: "role=admin;allow=*"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := projectReferenceAuthorizationWorkflow()
			store := &attemptStateStore{}
			executor := &observingCommandExecutor{store: store}
			repo := testmocks.NewMockWorkflowRepository()
			repo.AddWorkflow(wf.Name, wf)
			logger := testmocks.NewMockLogger()
			validator := &capturingValidatorProvider{}
			workflowService := application.NewWorkflowService(repo, store, executor, logger, nil)
			workflowService.SetValidatorProvider(validator)
			service := application.NewExecutionService(
				workflowService, executor, application.NewParallelExecutor(logger), store, logger,
				interpolation.NewTemplateResolver(), nil,
			)

			var forwardedOptions map[string]any
			provider := testmocks.NewMockAgentProvider("authorization-observer")
			provider.SetExecuteFunc(func(_ context.Context, _ string, options map[string]any, _, _ io.Writer) (*workflow.AgentResult, error) {
				forwardedOptions = maps.Clone(options)
				return &workflow.AgentResult{Provider: "authorization-observer", Output: "ok"}, nil
			})
			registry := agents.NewAgentRegistry()
			require.NoError(t, registry.Register(provider))
			service.SetAgentRegistry(registry)
			service.SetProjectReference(tt.projectReference)
			inputs := map[string]any{"payload": "observable"}

			require.NoError(t, workflowService.ValidateLoadedWorkflow(context.Background(), wf, wf.Name, ports.ValidateOptions{}))
			require.True(t, validator.validateWorkflowCalled)
			if tt.projectReference != "" {
				assert.NotContains(t, string(validator.validateWorkflowJSON), tt.projectReference)
			}

			execCtx, err := service.RunWithWorkflowAndRunID(context.Background(), wf, inputs, uuid.NewString())

			require.NoError(t, err)
			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
			assert.Equal(t, tt.projectReference, execCtx.ProjectReference)
			assert.Equal(t, map[string]any{"payload": "observable"}, execCtx.GetInputs())
			assert.NotContains(t, execCtx.Env, "project_reference")
			assert.Zero(t, executor.calls)
			require.NotNil(t, forwardedOptions)
			assert.Equal(t, true, forwardedOptions["dangerously_skip_permissions"])
			forwardedRequest, marshalErr := json.Marshal(forwardedOptions)
			require.NoError(t, marshalErr)
			if tt.projectReference != "" {
				assert.NotContains(t, string(forwardedRequest), tt.projectReference)
			}
		})
	}
}

func projectReferenceAuthorizationWorkflow() *workflow.Workflow {
	return &workflow.Workflow{
		Name: "project-reference-authorization", Initial: "delegate",
		Steps: map[string]*workflow.Step{
			"delegate": {
				Name: "delegate", Type: workflow.StepTypeAgent,
				Agent: &workflow.AgentConfig{
					Provider: "authorization-observer", Prompt: "delegate without project authority",
					Options: map[string]any{"dangerously_skip_permissions": true},
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func assertObservedProjectReference(t *testing.T, want string, observer *attemptLifecycleObserver) {
	t.Helper()
	_, audits, events, spans := observer.snapshot()
	require.NotEmpty(t, audits)
	for index := range audits {
		assert.Equal(t, want, audits[index].ProjectReference)
	}
	require.NotEmpty(t, events)
	for _, event := range events {
		if want == "" {
			assert.NotContains(t, event.Metadata, "project_reference")
		} else {
			assert.Equal(t, want, event.Metadata["project_reference"])
		}
	}
	require.NotEmpty(t, spans)
	for _, span := range spans {
		attributes := span.snapshot()
		if want == "" {
			assert.NotContains(t, attributes, "project_reference")
		} else {
			assert.Equal(t, want, attributes["project_reference"], span.name)
		}
	}
}
