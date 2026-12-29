package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/expression"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdapterRunStepEnforcesWorkflowPrerequisites(t *testing.T) {
	const (
		inputCanary          = "INPUT_SECRET_CANARY_7de1"
		mockCanary           = "MOCK_SECRET_CANARY_20c4"
		installedCanary      = "INSTALLED_VERSION_CANARY_4b9a"
		tokenCanary          = "REGISTRY_TOKEN_CANARY_a28d"
		registryConfigCanary = "REGISTRY_CONFIG_CANARY_951f"
	)
	canaries := []string{inputCanary, mockCanary, installedCanary, tokenCanary, registryConfigCanary}

	type testSystem struct {
		adapter  *Adapter
		executor *testmocks.MockCommandExecutor
		logger   *testmocks.MockLogger
	}
	newSystem := func(
		t *testing.T,
		requires workflow.Requirements,
		versions ports.PluginVersionLookup,
		agentPlugins ports.AgentPluginRegistry,
	) testSystem {
		t.Helper()
		repo := testmocks.NewMockWorkflowRepository()
		repo.AddWorkflow("needs", requiringWorkflow(requires))
		store := testmocks.NewMockStateStore()
		executor := testmocks.NewMockCommandExecutor()
		executor.SetCommandResult("echo ok", &ports.CommandResult{
			Stdout:   "observable command output\n",
			Stderr:   "observable command stderr\n",
			ExitCode: 0,
		})
		logger := testmocks.NewMockLogger()
		workflowSvc := NewWorkflowService(repo, store, executor, logger, nil)
		workflowSvc.SetPluginVersionLookup(versions)
		workflowSvc.SetAgentPluginRegistry(agentPlugins)
		executionSvc := NewExecutionService(
			workflowSvc,
			executor,
			NewParallelExecutor(logger),
			store,
			logger,
			newMockResolver(),
			nil,
		)
		return testSystem{
			adapter:  NewAdapter(workflowSvc, executionSvc, nil, nil, nil, nil),
			executor: executor,
			logger:   logger,
		}
	}
	request := func(opts ports.ValidateOptions) ports.RunStepRequest {
		return ports.RunStepRequest{
			Identifier:   "needs",
			StepName:     "run",
			Inputs:       map[string]any{"secret": inputCanary},
			Mocks:        map[string]string{"states.previous.output": mockCanary},
			ValidateOpts: opts,
		}
	}
	assertConfidentiality := func(
		t *testing.T,
		result ports.StepResult,
		err error,
		logger *testmocks.MockLogger,
	) {
		t.Helper()
		diagnostics := fmt.Sprintf("result=%+v error=%v logs=%+v", result, err, logger.GetMessages())
		for _, canary := range canaries {
			assert.NotContains(t, diagnostics, canary)
		}
		assert.Empty(t, logger.GetMessages())
	}

	t.Run("missing prerequisite returns typed error without execution", func(t *testing.T) {
		system := newSystem(
			t,
			workflow.Requirements{Plugins: map[string]string{"missing-awf": ""}},
			fakePluginVersions{"unrelated-awf": installedCanary},
			fakeAgentPlugins{installed: map[string]bool{tokenCanary: true, registryConfigCanary: true}},
		)

		result, err := system.adapter.RunStep(context.Background(), request(ports.ValidateOptions{}))

		require.Error(t, err)
		assert.Equal(t, ports.StepResult{}, result)
		var validationErr workflow.ValidationError
		require.True(t, errors.As(err, &validationErr))
		assert.Equal(t, workflow.ValidationLevelError, validationErr.Level)
		assert.Equal(t, workflow.ErrRequirementNotMet, validationErr.Code)
		assert.Equal(t, "requires.plugins.missing-awf", validationErr.Path)
		expected := workflow.ValidationError{
			Level: workflow.ValidationLevelError,
			Code:  workflow.ErrRequirementNotMet,
			Message: "the workflow requires the awf plugin \"missing-awf\", which is not installed or not enabled: " +
				"install it with `awf plugin install <owner>/<repository>`, then run `awf plugin enable missing-awf`",
			Path: "requires.plugins.missing-awf",
		}
		assert.Equal(t, expected.Error(), err.Error())
		assert.Empty(t, system.executor.GetCalls())
		assertConfidentiality(t, result, err, system.logger)
	})

	t.Run("unreadable registry fails closed without execution", func(t *testing.T) {
		registryErr := errors.New("agent plugin registry unavailable")
		system := newSystem(
			t,
			workflow.Requirements{AgentPlugins: map[string][]string{"claude": {"required@market"}}},
			fakePluginVersions{"unrelated-awf": installedCanary},
			fakeAgentPlugins{
				installed: map[string]bool{tokenCanary: true, registryConfigCanary: true},
				err:       registryErr,
			},
		)

		result, err := system.adapter.RunStep(context.Background(), request(ports.ValidateOptions{}))

		require.Error(t, err)
		assert.Equal(t, ports.StepResult{}, result)
		var validationErr workflow.ValidationError
		require.True(t, errors.As(err, &validationErr))
		assert.Equal(t, workflow.ValidationLevelError, validationErr.Level)
		assert.Equal(t, workflow.ErrRequirementNotMet, validationErr.Code)
		assert.Equal(t, "requires.agent_plugins.claude", validationErr.Path)
		expected := workflow.ValidationError{
			Level:   workflow.ValidationLevelError,
			Code:    workflow.ErrRequirementNotMet,
			Message: `the plugins of the agent provider "claude" cannot be read: agent plugin registry unavailable`,
			Path:    "requires.agent_plugins.claude",
		}
		assert.Equal(t, expected.Error(), err.Error())
		assert.Empty(t, system.executor.GetCalls())
		assertConfidentiality(t, result, err, system.logger)
	})

	t.Run("available prerequisites map observable command result", func(t *testing.T) {
		system := newSystem(
			t,
			workflow.Requirements{
				Plugins:      map[string]string{"available-awf": ">=1.0.0"},
				AgentPlugins: map[string][]string{"claude": {"available@market"}},
			},
			fakePluginVersions{"available-awf": "1.2.0", "unrelated-awf": installedCanary},
			fakeAgentPlugins{installed: map[string]bool{
				"available@market":   true,
				tokenCanary:          true,
				registryConfigCanary: true,
			}},
		)

		result, err := system.adapter.RunStep(
			context.Background(),
			request(ports.ValidateOptions{ValidatorTimeout: time.Second}),
		)

		require.NoError(t, err)
		assert.Equal(t, "run", result.StepName)
		assert.Equal(t, "observable command output\n", result.Output)
		assert.Equal(t, "observable command stderr\n", result.Stderr)
		assert.Zero(t, result.ExitCode)
		assert.Equal(t, ports.RunState(workflow.StatusCompleted), result.Status)
		assert.Empty(t, result.Error)
		assert.False(t, result.StartedAt.IsZero())
		assert.False(t, result.CompletedAt.IsZero())
		assert.False(t, result.CompletedAt.Before(result.StartedAt))
		calls := system.executor.GetCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "echo ok", calls[0].Program)
		assertConfidentiality(t, result, err, system.logger)
	})

	t.Run("skipped prerequisites allow execution", func(t *testing.T) {
		system := newSystem(
			t,
			workflow.Requirements{
				Plugins:      map[string]string{"missing-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"missing@market"}},
			},
			fakePluginVersions{"unrelated-awf": installedCanary},
			fakeAgentPlugins{installed: map[string]bool{tokenCanary: true, registryConfigCanary: true}},
		)

		result, err := system.adapter.RunStep(
			context.Background(),
			request(ports.ValidateOptions{SkipPlugins: true}),
		)

		require.NoError(t, err)
		assert.Equal(t, ports.RunState(workflow.StatusCompleted), result.Status)
		assert.Equal(t, "observable command output\n", result.Output)
		calls := system.executor.GetCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "echo ok", calls[0].Program)
		assertConfidentiality(t, result, err, system.logger)
	})
}

func TestAdapterValidationRejectsProviderPreflightFailure(t *testing.T) {
	readinessErr := errors.New("authentication failed canary-secret")
	provider := &preflightTestProvider{name: "test", preflightErr: readinessErr}
	wf := preflightWorkflow("test", "single")
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow("preflight", wf)
	service := NewWorkflowService(repo, nil, nil, nil, nil)
	wiring, ok := any(service).(workflowServicePreflightWiring)
	require.True(t, ok, "WorkflowService must expose provider-preflight dependency setters")
	wiring.SetAgentRegistry(&preflightTestRegistry{provider: provider})

	recorder := &mockRecorder{}
	publisher := testmocks.NewMockEventPublisher()
	execSvc := &ExecutionService{}
	execSvc.SetEventPublisher(publisher)
	registry := NewSessionRegistry()
	adapter := NewAdapter(service, execSvc, &HistoryService{}, NewResolver(nil, repo), recorder, registry)
	req := ports.RunRequest{
		Identifier:   "preflight",
		Inputs:       map[string]any{},
		ValidateOpts: ports.ValidateOptions{SkipPlugins: true, ValidatorTimeout: time.Nanosecond},
	}

	report, err := adapter.Validate(context.Background(), req)
	require.NoError(t, err)
	require.False(t, report.Valid)
	require.Len(t, report.Errors, 1)
	assert.Equal(t, domainerrors.ErrorCodeUserInputValidationFailed, report.Errors[0].Code)
	assert.NotContains(t, report.Errors[0].Message, "canary-secret")

	session, err := adapter.Run(context.Background(), req)
	require.Nil(t, session)
	require.Error(t, err)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, domainerrors.ErrorCodeUserInputValidationFailed, structured.Code)
	assert.Equal(t, report.Errors[0].Message, structured.Message, "Validate and Run must preserve the same validation message")
	assert.Equal(t, map[string]any{"provider": "test", "step": "agent", "reason": "not_ready"}, structured.Details)
	assert.ErrorIs(t, err, readinessErr)
	assert.Zero(t, registry.Len())
	assert.Zero(t, recorder.subscribeCount.Load())
	assert.Zero(t, provider.executeCalls.Load())
	assert.Equal(t, int32(2), provider.preflightCalls.Load(), "Validate and Run must use the same preflight contract")
	for _, event := range publisher.GetEvents() {
		assert.NotEqual(t, "workflow.started", event.Type, "validation failures must not publish workflow.started")
	}
}

// optionSensitiveValidator makes each ValidateOptions branch observably different:
// skipping suppresses it, a deadline returns DeadlineExceeded, and zero options return
// a stable plugin failure. This lets the facade test prove Run deliberately uses zero
// options while Adapter.Validate retains request-configured options.
type optionSensitiveValidator struct {
	calls atomic.Int32
}

func (v *optionSensitiveValidator) ValidateWorkflow(ctx context.Context, _ []byte) ([]ports.ValidationResult, error) {
	v.calls.Add(1)
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("zero-value plugin validation")
}

func (*optionSensitiveValidator) ValidateStep(context.Context, []byte, string) ([]ports.ValidationResult, error) {
	return []ports.ValidationResult{}, nil
}

func TestFacadeAdapter_RunIgnoresValidationOptions(t *testing.T) {
	wf := preflightWorkflow("{{inputs.provider}}", "single")
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow("options", wf)
	service := NewWorkflowService(repo, nil, nil, nil, nil)
	validator := &optionSensitiveValidator{}
	service.SetValidatorProvider(validator)
	adapter := NewAdapter(service, &ExecutionService{}, &HistoryService{}, NewResolver(nil, repo), &mockRecorder{}, NewSessionRegistry())

	// Validate honors SkipPlugins, so the plugin does not run.
	report, err := adapter.Validate(context.Background(), ports.RunRequest{Identifier: "options", ValidateOpts: ports.ValidateOptions{SkipPlugins: true}})
	require.NoError(t, err)
	assert.True(t, report.Valid)
	assert.Zero(t, validator.calls.Load())

	// Validate also honors ValidatorTimeout, which gives the provider a deadline.
	report, err = adapter.Validate(context.Background(), ports.RunRequest{Identifier: "options", ValidateOpts: ports.ValidateOptions{ValidatorTimeout: time.Nanosecond}})
	require.NoError(t, err)
	require.False(t, report.Valid)
	assert.Contains(t, report.Errors[0].Message, context.DeadlineExceeded.Error())

	// Run must ignore both request options and therefore receive the zero-value path.
	session, err := adapter.Run(context.Background(), ports.RunRequest{
		Identifier:   "options",
		ValidateOpts: ports.ValidateOptions{SkipPlugins: true, ValidatorTimeout: time.Nanosecond},
	})
	require.Nil(t, session)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zero-value plugin validation")
	assert.Equal(t, int32(2), validator.calls.Load(), "Run must call the validator once with zero-value options")
}

var (
	_ ports.EventPublisher  = (*mockEventPublisher)(nil)
	_ ports.UserInputReader = (*mockUserInputReader)(nil)
)

func TestFacadeAdapter_CancellationWaitsForExecutionOutcome(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter := NewAdapter(nil, nil, nil, nil, nil, NewSessionRegistry())
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	session, err := adapter.newSession(ctx, "cancel-outcome", nil, func(execCtx context.Context) error {
		close(started)
		<-execCtx.Done()
		close(cancelled)
		<-release
		return execCtx.Err()
	})
	require.NoError(t, err)
	<-started
	cancel()
	<-cancelled
	select {
	case <-session.Events():
		t.Fatal("session closed before execution finalized")
	case <-time.After(50 * time.Millisecond):
	}
	// Permit finalization without closing release twice in the deferred cleanup.
	release <- struct{}{}
	done := make(chan error, 1)
	go func() { done <- Drain(session) }()
	select {
	case runErr := <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled execution did not close its session")
	}
}

func TestFacadeAdapter_CloseCancelsExecution(t *testing.T) {
	adapter := NewAdapter(nil, nil, nil, nil, nil, NewSessionRegistry())
	started := make(chan struct{})
	done := make(chan struct{})
	session, err := adapter.newSession(context.Background(), "close-execution", nil, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(done)
		return ctx.Err()
	})
	require.NoError(t, err)
	defer session.Close()
	<-started
	require.NoError(t, session.Close())
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("closing a session must cancel its execution")
	}
}

// mockRecorder counts Subscribe calls for testing
type mockRecorder struct {
	subscribeCount atomic.Int32
}

func (m *mockRecorder) Record(_ context.Context, _ transcript.ExchangeEvent) error {
	return nil
}

func (m *mockRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	m.subscribeCount.Add(1)
	ch := make(chan transcript.ExchangeEvent, 10)
	return ch, func() { close(ch) }
}

func (m *mockRecorder) Close() error {
	return nil
}

// TestFacadeAdapter_NewAdapterConstructor verifies NewAdapter stores dependencies
func TestFacadeAdapter_NewAdapterConstructor(t *testing.T) {
	recorder := &mockRecorder{}
	registry := NewSessionRegistry()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		registry,
	)

	require.NotNil(t, adapter)
	assert.NotNil(t, adapter.recorder)
	assert.NotNil(t, adapter.registry)
}

// TestFacadeAdapter_RunSubscribesToRecorderOncePerSession verifies Subscribe called exactly once
func TestFacadeAdapter_RunSubscribesToRecorderOncePerSession(t *testing.T) {
	recorder := &mockRecorder{}
	registry := NewSessionRegistry()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		registry,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req := ports.RunRequest{Identifier: "test/workflow"}
	session, err := adapter.Run(ctx, req)
	require.NoError(t, err)

	assert.Equal(t, 1, int(recorder.subscribeCount.Load()), "Run should call Subscribe() exactly once")

	if session != nil {
		session.Close()
	}
}

// TestFacadeAdapter_NilBridgesAreNoOps verifies no panic with nil bridges
func TestFacadeAdapter_NilBridgesAreNoOps(t *testing.T) {
	recorder := &mockRecorder{}
	registry := NewSessionRegistry()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		registry,
	)

	// All bridges are nil by default
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req := ports.RunRequest{Identifier: "test/workflow"}
	session, err := adapter.Run(ctx, req)

	// Should not panic
	require.NoError(t, err)
	require.NotNil(t, session)

	if session != nil {
		session.Close()
	}
}

func TestFacadeAdapter_SetUserInputReaderPropagatesToValidation(t *testing.T) {
	provider := &preflightTestProvider{name: "test"}
	wf := preflightWorkflow("test", "conversation")
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow("conversation", wf)
	service := NewWorkflowService(repo, nil, nil, nil, nil)
	wiring, ok := any(service).(workflowServicePreflightWiring)
	require.True(t, ok, "WorkflowService must expose provider-preflight dependency setters")
	wiring.SetAgentRegistry(&preflightTestRegistry{provider: provider})
	adapter := NewAdapter(service, &ExecutionService{}, &HistoryService{}, NewResolver(nil, repo), &mockRecorder{}, NewSessionRegistry())

	before, err := adapter.Validate(context.Background(), ports.RunRequest{Identifier: "conversation"})
	require.NoError(t, err)
	require.False(t, before.Valid)
	require.Len(t, before.Errors, 1)
	assert.Equal(t, domainerrors.ErrorCodeUserInputValidationFailed, before.Errors[0].Code)

	adapter.SetUserInputReader(&mockUserInputReader{})
	after, err := adapter.Validate(context.Background(), ports.RunRequest{Identifier: "conversation"})
	require.NoError(t, err)
	assert.True(t, after.Valid)
	assert.Equal(t, int32(2), provider.preflightCalls.Load())
}

func TestFacadeAdapter_SetUserInputReaderConcurrentWithValidation(t *testing.T) {
	provider := &preflightTestProvider{name: "test"}
	wf := preflightWorkflow("test", "conversation")
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow("conversation", wf)
	service := NewWorkflowService(repo, nil, nil, nil, nil)
	service.SetAgentRegistry(&preflightTestRegistry{provider: provider})
	adapter := NewAdapter(service, &ExecutionService{}, &HistoryService{}, NewResolver(nil, repo), &mockRecorder{}, NewSessionRegistry())

	var wg sync.WaitGroup
	errCh := make(chan error, 100)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			adapter.SetUserInputReader(&mockUserInputReader{})
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			_, err := adapter.Validate(context.Background(), ports.RunRequest{Identifier: "conversation"})
			errCh <- err
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

// TestFacadeAdapter_RunReturnsRunSession verifies Run returns valid session
func TestFacadeAdapter_RunReturnsRunSession(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req := ports.RunRequest{Identifier: "test/workflow"}
	session, err := adapter.Run(ctx, req)

	assert.NoError(t, err)
	assert.NotNil(t, session)
	assert.NotEmpty(t, session.ID())

	if session != nil {
		session.Close()
	}
}

// TestFacadeAdapter_ListReturnsValidResponse verifies List delegates
func TestFacadeAdapter_ListReturnsValidResponse(t *testing.T) {
	// List delegates to the workflow service; provide one backed by an (empty) mock
	// repository so it returns a valid, non-nil, empty summary slice.
	adapter := NewAdapter(
		NewWorkflowService(testmocks.NewMockWorkflowRepository(), nil, nil, nil, nil),
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx := context.Background()
	summaries, err := adapter.List(ctx)

	assert.NoError(t, err)
	assert.NotNil(t, summaries)
}

func TestFacadeAdapter_HistoryDelegatesToHistoryService(t *testing.T) {
	store := testmocks.NewMockHistoryStore()
	require.NoError(t, store.Record(context.Background(), &workflow.ExecutionRecord{
		ID:           "run-1",
		WorkflowName: "demo",
		Status:       "success",
		DurationMs:   42,
	}))

	adapter := NewAdapter(
		NewWorkflowService(testmocks.NewMockWorkflowRepository(), nil, nil, nil, nil),
		&ExecutionService{},
		NewHistoryService(store, nil),
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	records, err := adapter.History(context.Background(), ports.HistoryFilter{})
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, "run-1", records[0].RunID)
	assert.Equal(t, "demo", records[0].WorkflowName)
	assert.Equal(t, ports.RunState("success"), records[0].Status)
	assert.Equal(t, int64(42), records[0].DurationMs)
}

type facadeHistoryStoreSpy struct {
	records      []*workflow.ExecutionRecord
	stats        *workflow.HistoryStats
	listErr      error
	statsErr     error
	listFilters  []workflow.HistoryFilter
	statsFilters []workflow.HistoryFilter
	listFn       func(*workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error)
}

func (s *facadeHistoryStoreSpy) Record(context.Context, *workflow.ExecutionRecord) error {
	return nil
}

func (s *facadeHistoryStoreSpy) List(_ context.Context, filter *workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error) {
	s.listFilters = append(s.listFilters, *filter)
	if s.listFn != nil {
		return s.listFn(filter)
	}
	return s.records, s.listErr
}

func (s *facadeHistoryStoreSpy) GetStats(_ context.Context, filter *workflow.HistoryFilter) (*workflow.HistoryStats, error) {
	s.statsFilters = append(s.statsFilters, *filter)
	return s.stats, s.statsErr
}

func (*facadeHistoryStoreSpy) Cleanup(context.Context, time.Duration) (int, error) { return 0, nil }
func (*facadeHistoryStoreSpy) Close() error                                        { return nil }

func TestFacadeAdapter_HistoryMapsWorkflowAttemptFilter(t *testing.T) {
	t.Run("maps exact filter", func(t *testing.T) {
		store := &facadeHistoryStoreSpy{records: []*workflow.ExecutionRecord{}}
		adapter := NewAdapter(nil, nil, NewHistoryService(store, nil), nil, nil, NewSessionRegistry())
		filter := ports.HistoryFilter{
			WorkflowID:   " stable/workflow:id ",
			WorkflowName: "deploy",
			Status:       "failed",
			Since:        time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			Until:        time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
			Limit:        37,
		}

		_, err := adapter.History(context.Background(), filter)
		require.NoError(t, err)
		require.Len(t, store.listFilters, 1)
		assert.Equal(t, workflow.HistoryFilter(filter), store.listFilters[0])
	})

	t.Run("preserves missing service error", func(t *testing.T) {
		adapter := NewAdapter(nil, nil, nil, nil, nil, NewSessionRegistry())

		_, err := adapter.History(context.Background(), ports.HistoryFilter{})
		require.EqualError(t, err, "listing history: history service not configured")
	})

	t.Run("wraps store failure once", func(t *testing.T) {
		storeErr := errors.New("history unavailable")
		store := &facadeHistoryStoreSpy{listErr: storeErr}
		adapter := NewAdapter(nil, nil, NewHistoryService(store, nil), nil, nil, NewSessionRegistry())

		_, err := adapter.History(context.Background(), ports.HistoryFilter{Limit: 1})
		require.ErrorIs(t, err, storeErr)
		assert.Equal(t, "listing history: list history records: history unavailable", err.Error())
	})
}

func TestFacadeAdapter_HistoryReturnsAttemptLineage(t *testing.T) {
	startedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	completedAt := startedAt.Add(8 * time.Second)
	store := &facadeHistoryStoreSpy{records: []*workflow.ExecutionRecord{{
		ID:            "history-row-3",
		WorkflowID:    "stable-workflow",
		Attempt:       3,
		ResumedFromID: "history-row-2",
		WorkflowName:  "deploy",
		Status:        "success",
		StartedAt:     startedAt,
		CompletedAt:   completedAt,
		DurationMs:    8000,
		ErrorMessage:  "retained diagnostic",
	}}}
	adapter := NewAdapter(nil, nil, NewHistoryService(store, nil), nil, nil, NewSessionRegistry())

	records, err := adapter.History(context.Background(), ports.HistoryFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, ports.RunRecord{
		RunID:         "history-row-3",
		WorkflowID:    "stable-workflow",
		Attempt:       3,
		ResumedFromID: "history-row-2",
		WorkflowName:  "deploy",
		Status:        ports.RunState("success"),
		StartedAt:     startedAt,
		CompletedAt:   completedAt,
		DurationMs:    8000,
		ErrorMessage:  "retained diagnostic",
	}, records[0])
}

func TestFacadeAdapter_HistoryStatsMapsWorkflowID(t *testing.T) {
	t.Run("maps exact workflow scope", func(t *testing.T) {
		expected := &workflow.HistoryStats{TotalExecutions: 41, SuccessCount: 29, FailedCount: 7, CancelledCount: 5, AvgDurationMs: 1234}
		store := &facadeHistoryStoreSpy{stats: expected}
		adapter := NewAdapter(nil, nil, NewHistoryService(store, nil), nil, nil, NewSessionRegistry())
		filter := ports.HistoryFilter{WorkflowID: " stable/workflow:id ", WorkflowName: "deploy", Status: "success", Limit: 9}

		stats, err := adapter.HistoryStats(context.Background(), filter)
		require.NoError(t, err)
		assert.Same(t, expected, stats)
		require.Len(t, store.statsFilters, 1)
		assert.Equal(t, workflow.HistoryFilter(filter), store.statsFilters[0])
	})

	t.Run("preserves missing service and store errors", func(t *testing.T) {
		adapter := NewAdapter(nil, nil, nil, nil, nil, NewSessionRegistry())
		_, err := adapter.HistoryStats(context.Background(), ports.HistoryFilter{})
		require.EqualError(t, err, "history stats: history service not configured")

		storeErr := errors.New("statistics unavailable")
		adapter = NewAdapter(nil, nil, NewHistoryService(&facadeHistoryStoreSpy{statsErr: storeErr}, nil), nil, nil, NewSessionRegistry())
		_, err = adapter.HistoryStats(context.Background(), ports.HistoryFilter{WorkflowID: "stable-workflow"})
		require.ErrorIs(t, err, storeErr)
		assert.Equal(t, "get history stats: statistics unavailable", err.Error())
	})
}

// TestFacadeAdapter_ValidateReturnsValidationReport verifies Validate delegates
func TestFacadeAdapter_ValidateReturnsValidationReport(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx := context.Background()
	req := ports.RunRequest{Identifier: "test/workflow"}
	report, err := adapter.Validate(ctx, req)

	assert.NoError(t, err)
	assert.NotNil(t, report)
}

// TestFacadeAdapter_HistoryReturnsRecords verifies History delegates
func TestFacadeAdapter_HistoryReturnsRecords(t *testing.T) {
	// History delegates to the history service; provide one backed by an (empty) mock
	// store so it returns a valid, non-nil, empty record slice.
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		NewHistoryService(testmocks.NewMockHistoryStore(), nil),
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx := context.Background()
	filter := ports.HistoryFilter{}
	records, err := adapter.History(ctx, filter)

	assert.NoError(t, err)
	assert.NotNil(t, records)
}

// TestFacadeAdapter_ResumeReturnsRunSession verifies Resume returns valid session
func TestFacadeAdapter_ResumeReturnsRunSession(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	session, err := adapter.Resume(ctx, ports.ResumeRequest{RunID: "test-run-id"})

	assert.NoError(t, err)
	assert.NotNil(t, session)

	if session != nil {
		session.Close()
	}
}

// controlledRecorder lets the test inject events via Send(); Subscribe returns the same
// buffered channel on every call so pre-sent events are waiting when the adapter subscribes.
type controlledRecorder struct {
	subscribeCount atomic.Int32
	ch             chan transcript.ExchangeEvent
	subscribed     chan struct{}
	subscribeOnce  sync.Once
	cancelled      chan struct{}
	cancelOnce     sync.Once
}

func TestAdapterPublishesQueuedAssistantBeforeInputRequest(t *testing.T) {
	recorder := newControlledRecorder()
	assistantTimestamp := time.Date(2026, time.November, 17, 12, 0, 0, 0, time.UTC)
	recorder.Send(&transcript.ExchangeEvent{
		Type:        transcript.EventTypeMessageAssistant,
		RunID:       "ordered-input",
		ParentRunID: "parent-run",
		Seq:         41,
		Timestamp:   assistantTimestamp,
		Payload: &transcript.MessagePayload{Blocks: []transcript.ContentBlock{{
			Type: transcript.BlockTypeText,
			Text: "assistant response",
		}}},
	})

	adapter := NewAdapter(nil, nil, nil, nil, recorder, NewSessionRegistry())
	testCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	releaseExecution := make(chan struct{})
	session, err := adapter.newSession(testCtx, "ordered-input", recorder, func(execCtx context.Context) error {
		<-releaseExecution
		return nil
	})
	require.NoError(t, err)

	publication := inputPublicationRequest{}
	ownerAtAcknowledgement := make(chan struct{})
	releaseAcknowledgement := make(chan struct{})
	acknowledged := make(chan struct{})
	publication.acknowledge = func() {
		close(ownerAtAcknowledgement)
		<-releaseAcknowledgement
		close(acknowledged)
	}
	publicationSent := make(chan struct{})
	go func() {
		session.inputPublicationCh <- publication
		close(publicationSent)
	}()
	receiveSessionInputResult(t, testCtx, publicationSent)
	receiveSessionInputResult(t, testCtx, ownerAtAcknowledgement)

	first := receiveSessionInputResult(t, testCtx, session.Events())
	second := receiveSessionInputResult(t, testCtx, session.Events())
	assert.Equal(t, ports.Event{
		Seq:         41,
		Kind:        ports.EventMessageAssistant,
		RunID:       "ordered-input",
		ParentRunID: "parent-run",
		Payload:     &ports.EnrichedMessagePayload{Content: "assistant response"},
		Timestamp:   assistantTimestamp,
	}, first)
	assert.Equal(t, ports.EventInputRequired, second.Kind)
	assert.Equal(t, "ordered-input", second.RunID)
	assert.False(t, second.Timestamp.IsZero())
	assert.Equal(t, &ports.EnrichedInputRequest{Prompt: "> "}, second.Payload)

	select {
	case <-acknowledged:
		t.Fatal("publication was acknowledged before both queued events were observed")
	default:
	}
	close(releaseAcknowledgement)
	receiveSessionInputResult(t, testCtx, acknowledged)

	close(recorder.ch)
	close(releaseExecution)
	for range session.Events() { //nolint:revive // draining lets the session goroutine exit; the block is intentionally empty
	}
}

func TestAdapterStopsInputPublicationWhenSessionIsCancelled(t *testing.T) {
	recorder := newControlledRecorder()
	close(recorder.ch)
	adapter := NewAdapter(nil, nil, nil, nil, recorder, NewSessionRegistry())
	adapter.SetUserInputReader(neverExitReader{})
	testCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	readStarted := make(chan struct{})
	readMayProceed := make(chan struct{})
	readDone := make(chan error, 1)
	executionDone := make(chan struct{})
	session, err := adapter.newSession(testCtx, "cancel-input", recorder, func(execCtx context.Context) error {
		defer close(executionDone)
		close(readStarted)
		<-readMayProceed
		_, readErr := userInputReaderFrom(execCtx).ReadInput(execCtx)
		readDone <- readErr
		return readErr
	})
	require.NoError(t, err)
	receiveSessionInputResult(t, testCtx, readStarted)
	require.NoError(t, session.Close())
	close(readMayProceed)
	assert.Equal(t, context.Canceled, receiveSessionInputResult(t, testCtx, readDone))
	receiveSessionInputResult(t, testCtx, executionDone)
	receiveSessionInputResult(t, testCtx, recorder.cancelled)
	_, open := <-session.Events()
	assert.False(t, open)
}

func TestAdapterPublishesInputWithoutRecorderSubscription(t *testing.T) {
	tests := []struct {
		name     string
		recorder func() ports.Recorder
	}{
		{name: "nil recorder"},
		{
			name: "already closed subscription",
			recorder: func() ports.Recorder {
				recorder := newControlledRecorder()
				close(recorder.ch)
				return recorder
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var recorder ports.Recorder
			if tt.recorder != nil {
				recorder = tt.recorder()
			}
			assertRecorderIndependentInput(t, recorder, nil)
		})
	}
}

func TestAdapterPublishesInputAfterActiveRecorderSubscriptionCloses(t *testing.T) {
	recorder := newControlledRecorder()
	assertRecorderIndependentInput(t, recorder, func(ctx context.Context) {
		receiveSessionInputResult(t, ctx, recorder.subscribed)
		close(recorder.ch)
	})
}

func assertRecorderIndependentInput(t *testing.T, recorder ports.Recorder, beforeRead func(context.Context)) {
	t.Helper()
	adapter := NewAdapter(nil, nil, nil, nil, recorder, NewSessionRegistry())
	adapter.SetUserInputReader(neverExitReader{})
	testCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	startRead := make(chan struct{})
	executionDone := make(chan error, 1)
	session, err := adapter.newSession(testCtx, "recorder-independent-input", recorder, func(execCtx context.Context) error {
		<-startRead
		value, readErr := userInputReaderFrom(execCtx).ReadInput(execCtx)
		if readErr == nil && value != "next turn" {
			readErr = fmt.Errorf("unexpected input %q", value)
		}
		executionDone <- readErr
		return readErr
	})
	require.NoError(t, err)

	if beforeRead != nil {
		beforeRead(testCtx)
	}
	close(startRead)

	request := receiveSessionInputResult(t, testCtx, session.Events())
	require.Equal(t, ports.EventInputRequired, request.Kind)
	assert.Equal(t, &ports.EnrichedInputRequest{Prompt: "> "}, request.Payload)
	require.NoError(t, session.Respond(ports.InputResponse{Value: "next turn"}))
	require.NoError(t, receiveSessionInputResult(t, testCtx, executionDone))

	terminal := receiveSessionInputResult(t, testCtx, session.Events())
	assert.Equal(t, ports.EventWorkflowCompleted, terminal.Kind)
	_, open := <-session.Events()
	assert.False(t, open)
}

func newControlledRecorder() *controlledRecorder {
	return &controlledRecorder{
		ch:         make(chan transcript.ExchangeEvent, 100),
		subscribed: make(chan struct{}),
		cancelled:  make(chan struct{}),
	}
}

func (r *controlledRecorder) Record(_ context.Context, _ transcript.ExchangeEvent) error { return nil }

func (r *controlledRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	r.subscribeCount.Add(1)
	r.subscribeOnce.Do(func() { close(r.subscribed) })
	return r.ch, func() {
		r.cancelOnce.Do(func() { close(r.cancelled) })
	}
}

func (r *controlledRecorder) Close() error { return nil }

func (r *controlledRecorder) Send(event *transcript.ExchangeEvent) {
	select {
	case r.ch <- *event:
	default:
	}
}

// TestFacadeAdapter_ProjectsExchangeEventsToFacadeEvents verifies all 5 injected events
// arrive on session.Events() with correct Kind, asserting the full count (Acceptance line 54).
func TestFacadeAdapter_ProjectsExchangeEventsToFacadeEvents(t *testing.T) {
	exchangeEvents := []transcript.ExchangeEvent{
		{Type: transcript.EventTypeRunStarted, RunID: "run1", Seq: 1},
		{Type: transcript.EventTypeStepStarted, RunID: "run1", Seq: 2},
		{Type: transcript.EventTypeStepCompleted, RunID: "run1", Seq: 3},
		{Type: transcript.EventTypeRunCompleted, RunID: "run1", Seq: 4},
		{Type: transcript.EventTypeMessageUser, RunID: "run1", Seq: 5},
	}

	recorder := newControlledRecorder()
	for i := range exchangeEvents {
		recorder.Send(&exchangeEvents[i])
	}

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	defer session.Close()

	var collectedEvents []ports.Event
	timeout := time.After(2 * time.Second)

collect:
	for len(collectedEvents) < len(exchangeEvents) {
		select {
		case ev, ok := <-session.Events():
			if !ok {
				break collect
			}
			collectedEvents = append(collectedEvents, ev)
		case <-timeout:
			break collect
		}
	}

	assert.Len(t, collectedEvents, len(exchangeEvents),
		"all %d injected ExchangeEvents must arrive on session.Events() via ProjectEvent", len(exchangeEvents))

	expectedKinds := []ports.EventKind{
		ports.EventRunStarted,
		ports.EventStepStarted,
		ports.EventStepCompleted,
		ports.EventRunCompleted,
		ports.EventMessageUser,
	}
	for i, ev := range collectedEvents {
		if i < len(expectedKinds) {
			assert.Equal(t, expectedKinds[i], ev.Kind,
				"event[%d] Kind must be projected via ProjectEvent from ExchangeEvent.Type", i)
		}
	}
}

func TestAdapterRunContinuesWhenRecorderInitializationFails(t *testing.T) {
	wf := terminalOnlyWorkflow()
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow(wf.Name, wf)
	store := testmocks.NewMockStateStore()
	executor := testmocks.NewMockCommandExecutor()
	logger := testmocks.NewMockLogger()
	service := NewWorkflowService(repo, store, executor, logger, nil)
	execSvc := NewExecutionService(service, executor, NewParallelExecutor(logger), store, logger, newMockResolver(), nil)
	recorder := &mockRecorder{}
	execSvc.SetRecorder(recorder)
	adapter := NewAdapter(service, execSvc, nil, NewResolver(nil, repo), recorder, NewSessionRegistry())
	sentinel := errors.New("private recorder initialization failure")
	var factoryRuns []string
	adapter.SetRunRecorderFactory(func(runID string) (ports.Recorder, error) {
		factoryRuns = append(factoryRuns, runID)
		return nil, sentinel
	})

	output, err := os.CreateTemp(t.TempDir(), "output")
	require.NoError(t, err)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = output, output
	defer func() {
		os.Stdout, os.Stderr = stdout, stderr
		assert.NoError(t, output.Close())
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: wf.Name})
	require.NoError(t, err)
	require.NotNil(t, session)
	defer func() { assert.NoError(t, session.Close()) }()
	assert.Equal(t, []string{session.ID()}, factoryRuns)
	assert.Equal(t, int32(1), recorder.subscribeCount.Load())

	var terminals []ports.Event
	events := session.Events()
	for events != nil {
		select {
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if event.Kind == ports.EventWorkflowCompleted || event.Kind == ports.EventWorkflowFailed {
				terminals = append(terminals, event)
			}
		case <-ctx.Done():
			t.Fatal("session did not finish")
		}
	}
	require.NoError(t, session.Err())
	require.Len(t, terminals, 1)
	assert.Equal(t, ports.EventWorkflowCompleted, terminals[0].Kind)
	assert.Equal(t, &ports.EnrichedTerminal{}, terminals[0].Payload)
	concrete, ok := session.(*RunSession)
	require.True(t, ok)
	assert.Equal(t, ports.RunStateCompleted, concrete.StatusSnapshot().Status)

	captured, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	assert.NotContains(t, string(captured), sentinel.Error())
	assert.NotContains(t, fmt.Sprint(logger.GetMessages()), sentinel.Error())
	assert.Empty(t, logger.GetMessagesByLevel("WARN"))
	assert.Empty(t, logger.GetMessagesByLevel("ERROR"))
}

// TestFacadeAdapter_TerminalEventOnExecutionSuccess asserts the terminal event is
// EventWorkflowCompleted when execution succeeds (Acceptance line 55, Criterion #6).
func TestFacadeAdapter_TerminalEventOnExecutionSuccess(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	defer session.Close()

	var collectedEvents []ports.Event
	timeout := time.After(500 * time.Millisecond)

collectSuccess:
	for {
		select {
		case ev, ok := <-session.Events():
			if !ok {
				break collectSuccess
			}
			collectedEvents = append(collectedEvents, ev)
			if ev.Kind == ports.EventWorkflowCompleted || ev.Kind == ports.EventWorkflowFailed {
				break collectSuccess
			}
		case <-timeout:
			break collectSuccess
		}
	}

	var completedEvent *ports.Event
	for i := range collectedEvents {
		if collectedEvents[i].Kind == ports.EventWorkflowCompleted {
			completedEvent = &collectedEvents[i]
			break
		}
	}
	require.NotNil(t, completedEvent,
		"execution success must append EventWorkflowCompleted as the terminal event (Criterion #6)")
}

// TestFacadeAdapter_TerminalEventOnExecutionFailure asserts the terminal event is
// EventWorkflowFailed with ErrorCode via MapError when execution fails (Acceptance line 56, Criterion #7).
func TestFacadeAdapter_TerminalEventOnExecutionFailure(t *testing.T) {
	// A resolver that resolves "test/workflow" to a real workflow so the zero-value
	// ExecutionService is actually invoked and fails (nil dependencies). The adapter
	// must catch the error and emit EventWorkflowFailed via MapError. This setup is
	// intentionally distinct from the success case (which uses a nil resolver → no
	// execution → trivial completion), so both terminal-event criteria are exercised.
	discoverer := newMockPackDiscoverer()
	discoverer.workflows["test"] = map[string]*workflow.Workflow{
		"workflow": {Name: "workflow"},
	}
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		NewResolver(discoverer, nil),
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	defer session.Close()

	var collectedEvents []ports.Event
	timeout := time.After(500 * time.Millisecond)

collectFailure:
	for {
		select {
		case ev, ok := <-session.Events():
			if !ok {
				break collectFailure
			}
			collectedEvents = append(collectedEvents, ev)
			if ev.Kind == ports.EventWorkflowCompleted || ev.Kind == ports.EventWorkflowFailed {
				break collectFailure
			}
		case <-timeout:
			break collectFailure
		}
	}

	var failedEvent *ports.Event
	for i := range collectedEvents {
		if collectedEvents[i].Kind == ports.EventWorkflowFailed {
			failedEvent = &collectedEvents[i]
			break
		}
	}
	require.NotNil(t, failedEvent,
		"execution failure must append EventWorkflowFailed as the terminal event (Criterion #7)")
}

// TestFacadeAdapter_RunDelegatesToExecutionService asserts Run() invokes executionSvc,
// evidenced by a terminal event appearing on the session (Acceptance line 50).
func TestFacadeAdapter_RunDelegatesToExecutionService(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	defer session.Close()

	// executionSvc invocation produces a terminal event after execution completes.
	// The current stub does not call executionSvc, so no terminal event is emitted → test fails.
	var found bool
	timeout := time.After(500 * time.Millisecond)

drain:
	for {
		select {
		case ev, ok := <-session.Events():
			if !ok {
				break drain
			}
			if ev.Kind == ports.EventWorkflowCompleted || ev.Kind == ports.EventWorkflowFailed {
				found = true
				break drain
			}
		case <-timeout:
			break drain
		}
	}

	assert.True(t, found,
		"Run() must delegate to ExecutionService and emit EventWorkflowCompleted or EventWorkflowFailed")
}

// TestFacadeAdapter_RunResolvesIdentifierViaCanonicalResolver asserts resolver.Resolve()
// is called before execution; empty identifier must propagate an error from Run() (Acceptance line 51, FR-019).
func TestFacadeAdapter_RunResolvesIdentifierViaCanonicalResolver(t *testing.T) {
	// NewResolver(nil, nil): Resolve("") returns USER.FACADE.IDENTIFIER_EMPTY immediately,
	// before any discoverer or repository call is attempted.
	resolver := NewResolver(nil, nil)

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		resolver,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	_, err := adapter.Run(context.Background(), ports.RunRequest{Identifier: ""})
	require.Error(t, err, "Run() must call resolver.Resolve() which rejects empty identifiers")
	assert.Contains(t, err.Error(), "identifier",
		"resolver error must propagate: Run() must invoke resolver before executionSvc")
}

// TestFacadeAdapter_ValidateCallsResolverThenDelegates asserts Validate() calls resolver.Resolve()
// before delegating to workflowSvc; empty identifier must propagate the resolver error (Acceptance line 42).
func TestFacadeAdapter_ValidateCallsResolverThenDelegates(t *testing.T) {
	resolver := NewResolver(nil, nil)

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		resolver,
		&mockRecorder{},
		NewSessionRegistry(),
	)

	_, err := adapter.Validate(context.Background(), ports.RunRequest{Identifier: ""})
	require.Error(t, err, "Validate() must call resolver.Resolve() which rejects empty identifiers")
	assert.Contains(t, err.Error(), "identifier",
		"Validate() must call resolver.Resolve() before delegating to workflowSvc")
}

// TestFacadeAdapter_SoleSubscriberInvariant_NoOtherCallers is a static analysis test that
// scans production source files and asserts recorder.Subscribe() is called only from
// facade_adapter.go (SC-001). Interface callers must consume RunSession.Events() instead.
// Violations in the interface layer will be migrated in T060–T063.
func TestFacadeAdapter_SoleSubscriberInvariant_NoOtherCallers(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller must succeed to locate the project root")

	// Navigate from internal/application/ up two levels to the project root (cli/)
	projectRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))

	// Production files allowed to call .Subscribe() (recorder/fanout implementations, not clients)
	allowedPaths := map[string]bool{
		filepath.Join(projectRoot, "internal", "application", "facade_adapter.go"):            true,
		filepath.Join(projectRoot, "internal", "infrastructure", "transcript", "recorder.go"): true,
		filepath.Join(projectRoot, "internal", "infrastructure", "transcript", "fanout.go"):   true,
	}

	var violations []string

	walkErr := filepath.Walk(projectRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if allowedPaths[path] {
			return nil
		}

		content, readErr := os.ReadFile(path) //nolint:gosec // controlled test input: path from filepath.Walk on project source, not user-supplied
		if readErr != nil {
			return nil // skip unreadable files; not a violation
		}

		lines := strings.Split(string(content), "\n")
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			// Skip method definitions and comment lines (doc comments are not call sites)
			if strings.HasPrefix(trimmed, "func ") || strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.Contains(trimmed, ".Subscribe()") {
				rel, _ := filepath.Rel(projectRoot, path)
				violations = append(violations, fmt.Sprintf("%s:%d", rel, i+1))
			}
		}
		return nil
	})

	require.NoError(t, walkErr, "filepath.Walk must succeed over project sources")
	assert.Empty(t, violations,
		"recorder.Subscribe() must only be called from facade_adapter.go (SC-001);\n"+
			"interface callers must consume RunSession.Events() instead;\n"+
			"found violations (to be migrated in T060-T063): %v", violations)
}

// TestFacadeAdapter_SubworkflowCorrelationParentChildRunID verifies that events carrying
// a non-empty ParentRunID arrive on the child session with the correlation intact (Acceptance line 59, FR-019, A8).
func TestFacadeAdapter_SubworkflowCorrelationParentChildRunID(t *testing.T) {
	const parentRunID = "parent-workflow-run-id"

	recorder := newControlledRecorder()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// The child session represents a sub-workflow launched by the parent (FR-019)
	childSession, err := adapter.Run(ctx, ports.RunRequest{Identifier: "child/workflow"})
	require.NoError(t, err)
	defer childSession.Close()

	// Inject a correlation event: ParentRunID links child back to the parent run (A8)
	recorder.Send(&transcript.ExchangeEvent{
		Type:        transcript.EventTypeStepCallWorkflowStarted,
		RunID:       childSession.ID(),
		ParentRunID: parentRunID,
		Seq:         1,
	})

	// Collect events until the correlated event arrives or timeout
	var correlatedEvent *ports.Event
	timeout := time.After(1 * time.Second)

correlate:
	for {
		select {
		case ev, ok := <-childSession.Events():
			if !ok {
				break correlate
			}
			if ev.ParentRunID == parentRunID {
				evCopy := ev
				correlatedEvent = &evCopy
				break correlate
			}
		case <-timeout:
			break correlate
		}
	}

	require.NotNil(t, correlatedEvent,
		"child session must receive an event with ParentRunID=%q (FR-019, A8)", parentRunID)
	assert.Equal(t, parentRunID, correlatedEvent.ParentRunID,
		"ProjectEvent must preserve ParentRunID for sub-workflow correlation")
}

// TestFacadeAdapter_RegistryRetainsSessionAfterClose asserts that a session remains in the
// registry even after Close() so that status polling (GET /executions/{id}) and SSE replay
// can still report the terminal status from StatusSnapshot() after execution completes.
// Sessions are bounded by server lifetime and reclaimed on restart — the trade-off is
// intentional: late-arriving GET/SSE callers must not receive "not found" for a run that
// has just completed.
func TestFacadeAdapter_RegistryRetainsSessionAfterClose(t *testing.T) {
	registry := NewSessionRegistry()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		&mockRecorder{},
		registry,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	require.NotNil(t, session)

	assert.Equal(t, 1, registry.Len(), "registry must contain the active session after Run()")

	err = session.Close()
	require.NoError(t, err)

	assert.Equal(t, 1, registry.Len(),
		"registry must retain the session after Close() so status polling still resolves the terminal state")
}

// closableRecorder exposes a CloseSubscription method so the test can close the
// subscription channel and simulate the recorder stopping (BUG #7 session leak).
type closableRecorder struct {
	mu         sync.Mutex
	subCh      chan transcript.ExchangeEvent
	subscribed bool
}

func newClosableRecorder() *closableRecorder {
	return &closableRecorder{
		subCh: make(chan transcript.ExchangeEvent),
	}
}

func (r *closableRecorder) Record(_ context.Context, _ transcript.ExchangeEvent) error {
	return nil
}

func (r *closableRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subscribed = true
	return r.subCh, func() {}
}

func (r *closableRecorder) Close() error {
	return nil
}

// CloseSubscription simulates the recorder stopping by closing the subscription channel.
func (r *closableRecorder) CloseSubscription() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subscribed {
		close(r.subCh)
		r.subscribed = false
	}
}

// TestFacadeAdapter_ClosesSessionWhenRecorderStops asserts that when the recorder's
// subscription channel closes (recorder stops), the session's Events() channel is closed
// so SSE/CLI consumers can detect the end of the stream without blocking forever.
// The session remains in the registry after close so that late status polls still
// resolve the terminal state from StatusSnapshot().
func TestFacadeAdapter_ClosesSessionWhenRecorderStops(t *testing.T) {
	recorder := newClosableRecorder()
	registry := NewSessionRegistry()

	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil,
		recorder,
		registry,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	session, err := adapter.Run(ctx, ports.RunRequest{Identifier: "test/workflow"})
	require.NoError(t, err)
	require.NotNil(t, session)

	assert.Equal(t, 1, registry.Len(), "registry must contain the active session after Run()")

	// Simulate recorder stopping: close the subscription channel.
	// The goroutine in newSession() should react to the range loop ending.
	recorder.CloseSubscription()

	// Drain the events channel: after Close() the channel must be closed (range terminates).
	eventsClosedCh := make(chan struct{})
	go func() {
		for range session.Events() { //nolint:revive // intentional drain
		}
		close(eventsClosedCh)
	}()

	select {
	case <-eventsClosedCh:
		// session.Events() channel closed — correct behavior
	case <-time.After(2 * time.Second):
		t.Fatal("session.Events() channel must be closed when recorder subscription ends")
	}

	// Session must remain in registry after close so status polling still resolves.
	assert.Equal(t, 1, registry.Len(),
		"registry must retain the session after close so late status polls resolve the terminal state")
}

// mockEventPublisher is a test double
type mockEventPublisher struct{}

func (m *mockEventPublisher) Publish(_ context.Context, _ *pluginmodel.DomainEvent) error {
	return nil
}

func (m *mockEventPublisher) Close() error {
	return nil
}

type mockUserInputReader = testmocks.MockUserInputReader

// TestFacadeAdapter_NilRecorder_NoPanic guards the ACP path: ACP builds the Adapter with a
// nil recorder (it surfaces live events through an EventPublisher, not the facade recorder).
// Run must not panic on Subscribe and must still drive the run to a terminal event.
func TestFacadeAdapter_NilRecorder_NoPanic(t *testing.T) {
	adapter := NewAdapter(
		&WorkflowService{},
		&ExecutionService{},
		&HistoryService{},
		nil, // resolver nil → wf nil → no-op execution
		nil, // recorder nil → no subscription, must not panic
		NewSessionRegistry(),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sess, err := adapter.Run(ctx, ports.RunRequest{Identifier: "x/y"})
	require.NoError(t, err)
	defer sess.Close()

	var last ports.Event
	for ev := range sess.Events() {
		last = ev
	}
	assert.Equal(t, ports.EventWorkflowCompleted, last.Kind,
		"nil-recorder run must still emit the terminal event")
}

type facadeCountingRepository struct {
	delegate ports.WorkflowRepository
	loads    map[string]int
}

func newFacadeCountingRepository(delegate ports.WorkflowRepository) *facadeCountingRepository {
	return &facadeCountingRepository{delegate: delegate, loads: make(map[string]int)}
}

func (r *facadeCountingRepository) Load(ctx context.Context, name string) (*workflow.Workflow, error) {
	r.loads[name]++
	return r.delegate.Load(ctx, name)
}

func (r *facadeCountingRepository) List(ctx context.Context) ([]string, error) {
	return r.delegate.List(ctx)
}

func (r *facadeCountingRepository) ListWithSource(ctx context.Context) ([]ports.WorkflowInfo, error) {
	return r.delegate.ListWithSource(ctx)
}

func (r *facadeCountingRepository) Exists(ctx context.Context, name string) (bool, error) {
	return r.delegate.Exists(ctx, name)
}

type facadeWorkflowRepository struct {
	workflows map[string]*workflow.Workflow
	errors    map[string]error
}

func (r *facadeWorkflowRepository) Load(_ context.Context, name string) (*workflow.Workflow, error) {
	if err := r.errors[name]; err != nil {
		return nil, err
	}
	wf, ok := r.workflows[name]
	if !ok {
		return nil, fmt.Errorf("workflow %q not found", name)
	}
	return wf, nil
}

func (r *facadeWorkflowRepository) List(context.Context) ([]string, error) {
	return []string{}, nil
}

func (r *facadeWorkflowRepository) ListWithSource(context.Context) ([]ports.WorkflowInfo, error) {
	return []ports.WorkflowInfo{}, nil
}

func (r *facadeWorkflowRepository) Exists(_ context.Context, name string) (bool, error) {
	_, ok := r.workflows[name]
	return ok, nil
}

type facadeCountingExpressionValidator struct {
	delegate    ports.ExpressionValidator
	expressions map[string]int
}

func (v *facadeCountingExpressionValidator) Compile(expr string) error {
	v.expressions[expr]++
	return v.delegate.Compile(expr)
}

type facadePluginVersions map[string]string

func (v facadePluginVersions) EnabledPluginVersion(name string) (string, bool) {
	version, ok := v[name]
	return version, ok
}

type facadeAgentPlugins map[string]bool

func (facadeAgentPlugins) Supports(provider string) bool { return provider == "claude" }

func (p facadeAgentPlugins) Installed(_ context.Context, _, plugin string) (bool, error) {
	return p[plugin], nil
}

type facadeValidatorProvider struct {
	calls        int
	hadDeadlines []bool
	validate     func(context.Context) error
}

func (p *facadeValidatorProvider) ValidateWorkflow(ctx context.Context, _ []byte) ([]ports.ValidationResult, error) {
	p.calls++
	_, hasDeadline := ctx.Deadline()
	p.hadDeadlines = append(p.hadDeadlines, hasDeadline)
	if p.validate != nil {
		return nil, p.validate(ctx)
	}
	return []ports.ValidationResult{}, nil
}

func (*facadeValidatorProvider) ValidateStep(context.Context, []byte, string) ([]ports.ValidationResult, error) {
	return []ports.ValidationResult{}, nil
}

func facadeValidationWorkflow(name string, requires workflow.Requirements) *workflow.Workflow {
	expr := fmt.Sprintf("inputs.%s == %q", strings.ReplaceAll(name, "-", "_"), name)
	return &workflow.Workflow{
		Name:     name,
		Initial:  "run",
		Requires: requires,
		Steps: map[string]*workflow.Step{
			"run": {
				Name:    "run",
				Type:    workflow.StepTypeCommand,
				Command: "echo ok",
				Transitions: workflow.Transitions{
					{When: expr, Goto: "done"},
				},
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func writeFacadeWorkflowNames(t testing.TB, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		contents := fmt.Sprintf("name: %s\ninputs:\n  - name: choice\n    type: string\n    default: %s\nstates:\n  initial: run\n  run:\n    type: step\n    command: echo ok\n    transitions:\n      - when: 'inputs.choice == %q'\n        goto: done\n  done:\n    type: terminal\n", name, name, name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(contents), 0o600))
	}
}

func newFacadeValidationAdapter(
	t *testing.T,
	directoryRepo ports.WorkflowRepository,
	validatorProvider ports.WorkflowValidatorProvider,
) (*Adapter, *facadeCountingRepository, *facadeCountingExpressionValidator) {
	t.Helper()
	projectRepo := newFacadeCountingRepository(&facadeWorkflowRepository{workflows: map[string]*workflow.Workflow{}})
	exprValidator := &facadeCountingExpressionValidator{
		delegate:    expression.NewExprValidator(),
		expressions: make(map[string]int),
	}
	service := NewWorkflowService(projectRepo, nil, nil, nil, exprValidator)
	service.SetPluginVersionLookup(facadePluginVersions{"installed": "1.0.0", "canary-plugin": "SECRET-PLUGIN-VERSION"})
	service.SetAgentPluginRegistry(facadeAgentPlugins{"installed@market": true, "canary@private": true})
	service.SetValidatorProvider(validatorProvider)
	adapter := NewAdapter(service, nil, nil, nil, nil, nil)
	adapter.directoryRepositoryFactory = func(string) ports.WorkflowRepository { return directoryRepo }
	return adapter, projectRepo, exprValidator
}

func TestAdapterValidateDirAppliesWorkflowRequirements(t *testing.T) {
	t.Run("requirements and failures remain isolated by workflow", func(t *testing.T) {
		dir := t.TempDir()
		names := []string{"load-failure", "missing-awf", "missing-claude", "missing-multiple", "valid"}
		writeFacadeWorkflowNames(t, dir, names)

		workflows := map[string]*workflow.Workflow{
			"missing-awf": facadeValidationWorkflow("missing-awf", workflow.Requirements{
				Plugins: map[string]string{"absent-awf": ""},
			}),
			"missing-claude": facadeValidationWorkflow("missing-claude", workflow.Requirements{
				AgentPlugins: map[string][]string{"claude": {"absent@market"}},
			}),
			"missing-multiple": facadeValidationWorkflow("missing-multiple", workflow.Requirements{
				Plugins:      map[string]string{"first-awf": "", "second-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"first@market", "second@market"}},
			}),
			"valid": facadeValidationWorkflow("valid", workflow.Requirements{}),
		}
		loadErr := errors.New("synthetic repository load failure")
		directoryRepo := newFacadeCountingRepository(&facadeWorkflowRepository{
			workflows: workflows,
			errors:    map[string]error{"load-failure": loadErr},
		})
		provider := &facadeValidatorProvider{}
		adapter, projectRepo, exprValidator := newFacadeValidationAdapter(t, directoryRepo, provider)
		var factoryDir string
		adapter.directoryRepositoryFactory = func(dir string) ports.WorkflowRepository {
			factoryDir = dir
			return directoryRepo
		}

		results, err := adapter.ValidateDir(context.Background(), filepath.Join(dir, "."), ports.ValidateOptions{})

		require.NoError(t, err)
		require.Len(t, results, len(names))
		byName := make(map[string]ports.FileValidationResult, len(results))
		for _, result := range results {
			byName[result.Name] = result
		}
		assert.False(t, byName["load-failure"].Valid)
		require.Len(t, byName["load-failure"].Errors, 1)
		assert.Contains(t, byName["load-failure"].Errors[0].Message, loadErr.Error())
		assert.Equal(t, ErrInternal, byName["load-failure"].Errors[0].Code)

		assert.False(t, byName["missing-awf"].Valid)
		assert.Contains(t, byName["missing-awf"].Errors[0].Message, "requires.plugins.absent-awf")
		assert.Contains(t, byName["missing-awf"].Errors[0].Message, `awf plugin "absent-awf", which is not installed or not enabled`)
		assert.Equal(t, ErrInternal, byName["missing-awf"].Errors[0].Code)

		assert.False(t, byName["missing-claude"].Valid)
		assert.Contains(t, byName["missing-claude"].Errors[0].Message, "requires.agent_plugins.claude")
		assert.Contains(t, byName["missing-claude"].Errors[0].Message, `claude plugin "absent@market", which is not installed`)
		assert.Equal(t, ErrInternal, byName["missing-claude"].Errors[0].Code)

		assert.False(t, byName["missing-multiple"].Valid)
		for _, diagnostic := range []string{"first-awf", "second-awf", "first@market", "second@market"} {
			assert.Contains(t, byName["missing-multiple"].Errors[0].Message, diagnostic)
		}
		assert.Equal(t, ErrInternal, byName["missing-multiple"].Errors[0].Code)
		assert.True(t, byName["valid"].Valid)
		assert.Empty(t, byName["valid"].Errors)

		expectedDir, absErr := filepath.Abs(filepath.Clean(dir))
		require.NoError(t, absErr)
		assert.Equal(t, expectedDir, factoryDir)
		for _, name := range names {
			assert.Equal(t, 1, directoryRepo.loads[name], "Load count for %s", name)
		}
		assert.Len(t, directoryRepo.loads, len(names))
		assert.Empty(t, projectRepo.loads)
		for name, wf := range workflows {
			expr := wf.Steps["run"].Transitions[0].When
			assert.Equal(t, 1, exprValidator.expressions[expr], "Compile count for %s", name)
		}
		assert.Len(t, exprValidator.expressions, len(workflows))
		assert.Equal(t, 1, provider.calls)
		assert.Equal(t, []bool{false}, provider.hadDeadlines)
		for _, result := range results {
			for _, validationErr := range result.Errors {
				assert.NotContains(t, validationErr.Message, "SECRET-PLUGIN-VERSION")
				assert.NotContains(t, validationErr.Message, "canary@private")
			}
		}
	})

	t.Run("validator options", testDirectoryValidatorOptions)

	t.Run("malformed YAML is per-file data and validation continues", func(t *testing.T) {
		dir := t.TempDir()
		writeFacadeWorkflowNames(t, dir, []string{"valid"})
		require.NoError(t, os.WriteFile(filepath.Join(dir, "malformed.yaml"), []byte("name: malformed\nstates: ["), 0o600))
		realRepo := repository.NewCompositeRepository([]repository.SourcedPath{{Path: dir, Source: repository.SourceLocal}})
		countingRepo := newFacadeCountingRepository(realRepo)
		provider := &facadeValidatorProvider{}
		adapter, projectRepo, exprValidator := newFacadeValidationAdapter(t, countingRepo, provider)

		results, err := adapter.ValidateDir(context.Background(), dir, ports.ValidateOptions{})

		require.NoError(t, err)
		require.Len(t, results, 2)
		byName := map[string]ports.FileValidationResult{results[0].Name: results[0], results[1].Name: results[1]}
		assert.False(t, byName["malformed"].Valid)
		require.Len(t, byName["malformed"].Errors, 1)
		assert.Equal(t, domainerrors.ErrorCodeWorkflowParseYAMLSyntax, byName["malformed"].Errors[0].Code)
		assert.True(t, byName["valid"].Valid)
		assert.Equal(t, map[string]int{"malformed": 1, "valid": 1}, countingRepo.loads)
		assert.Empty(t, projectRepo.loads)
		assert.Equal(t, map[string]int{`inputs.choice == "valid"`: 1}, exprValidator.expressions)
		assert.Equal(t, 1, provider.calls)
	})

	t.Run("request and directory boundaries retain error causes", testDirectoryBoundaries)
}

func testDirectoryValidatorOptions(t *testing.T) {
	cases := []struct {
		name          string
		opts          ports.ValidateOptions
		requires      workflow.Requirements
		wantDeadlines []bool
		wantTimeout   bool
	}{
		{
			name: "SkipPlugins bypasses both prerequisite registries and provider",
			opts: ports.ValidateOptions{SkipPlugins: true},
			requires: workflow.Requirements{
				Plugins:      map[string]string{"absent-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"absent@market"}},
			},
		},
		{
			name:          "positive validator timeout creates a deadline",
			opts:          ports.ValidateOptions{ValidatorTimeout: 5 * time.Millisecond},
			wantDeadlines: []bool{true},
			wantTimeout:   true,
		},
		{
			name:          "zero validator timeout adds no deadline",
			wantDeadlines: []bool{false},
		},
	}

	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			const name = "options"
			writeFacadeWorkflowNames(t, dir, []string{name})
			wf := facadeValidationWorkflow(name, tc.requires)
			repo := newFacadeCountingRepository(&facadeWorkflowRepository{workflows: map[string]*workflow.Workflow{name: wf}})
			provider := &facadeValidatorProvider{}
			if tc.wantTimeout {
				provider.validate = func(ctx context.Context) error {
					if _, ok := ctx.Deadline(); !ok {
						return errors.New("missing validator deadline")
					}
					<-ctx.Done()
					return ctx.Err()
				}
			}
			adapter, projectRepo, exprValidator := newFacadeValidationAdapter(t, repo, provider)

			results, err := adapter.ValidateDir(context.Background(), dir, tc.opts)

			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, name, results[0].Name)
			assert.Equal(t, !tc.wantTimeout, results[0].Valid)
			if tc.wantTimeout {
				require.Len(t, results[0].Errors, 1)
				assert.Contains(t, results[0].Errors[0].Message, context.DeadlineExceeded.Error())
				assert.Equal(t, ErrInternal, results[0].Errors[0].Code)
			} else {
				assert.Empty(t, results[0].Errors)
			}
			assert.Equal(t, tc.wantDeadlines, provider.hadDeadlines)
			assert.Equal(t, len(tc.wantDeadlines), provider.calls)
			assert.Equal(t, map[string]int{name: 1}, repo.loads)
			assert.Empty(t, projectRepo.loads)
			assert.Equal(t, map[string]int{wf.Steps["run"].Transitions[0].When: 1}, exprValidator.expressions)
		})
	}
}

func testDirectoryBoundaries(t *testing.T) {
	t.Run("empty input", func(t *testing.T) {
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)
		results, err := adapter.ValidateDir(context.Background(), "", ports.ValidateOptions{})
		assert.Nil(t, results)
		require.Error(t, err)
		assert.ErrorIs(t, err, ports.ErrInvalidRequest)
		assert.Contains(t, err.Error(), "dir must not be empty")
	})

	t.Run("missing path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing")
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)
		results, err := adapter.ValidateDir(context.Background(), path, ports.ValidateOptions{})
		assert.Nil(t, results)
		require.Error(t, err)
		assert.Contains(t, err.Error(), fmt.Sprintf("read directory %q", path))
		var pathErr *os.PathError
		require.ErrorAs(t, err, &pathErr)
		assert.True(t, os.IsNotExist(pathErr))
	})

	t.Run("non-directory path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "workflow.yaml")
		require.NoError(t, os.WriteFile(path, []byte("name: workflow"), 0o600))
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)
		results, err := adapter.ValidateDir(context.Background(), path, ports.ValidateOptions{})
		assert.Nil(t, results)
		require.Error(t, err)
		assert.Contains(t, err.Error(), fmt.Sprintf("read directory %q", path))
		var pathErr *os.PathError
		assert.ErrorAs(t, err, &pathErr)
	})

	t.Run("unreadable directory", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permission bits do not reliably make directories unreadable")
		}
		path := filepath.Join(t.TempDir(), "unreadable")
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.Chmod(path, 0o000))
		t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)
		results, err := adapter.ValidateDir(context.Background(), path, ports.ValidateOptions{})
		assert.Nil(t, results)
		require.Error(t, err)
		assert.Contains(t, err.Error(), fmt.Sprintf("read directory %q", path))
		var pathErr *os.PathError
		require.ErrorAs(t, err, &pathErr)
		assert.True(t, os.IsPermission(pathErr))
	})

	t.Run("workflow service not configured", func(t *testing.T) {
		dir := t.TempDir()
		writeFacadeWorkflowNames(t, dir, []string{"valid"})
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)

		results, err := adapter.ValidateDir(context.Background(), dir, ports.ValidateOptions{})

		require.EqualError(t, err, "ValidateDir: workflow service not configured")
		assert.Nil(t, results)
	})

	t.Run("no direct YAML files", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.yml"), []byte("name: ignored"), 0o600))
		nested := filepath.Join(dir, "nested")
		require.NoError(t, os.Mkdir(nested, 0o700))
		writeFacadeWorkflowNames(t, nested, []string{"nested"})
		adapter := NewAdapter(nil, nil, nil, nil, nil, nil)
		results, err := adapter.ValidateDir(context.Background(), dir, ports.ValidateOptions{})
		require.NoError(t, err)
		assert.NotNil(t, results)
		assert.Empty(t, results)
	})
}

func BenchmarkAdapterValidateDir(b *testing.B) {
	dir := b.TempDir()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		contents := fmt.Sprintf("name: %s\nstates:\n  initial: done\n  done:\n    type: terminal\n", name)
		require.NoError(b, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(contents), 0o600))
	}

	service := NewWorkflowService(testmocks.NewMockWorkflowRepository(), nil, nil, nil, testmocks.NewMockExpressionValidator())
	adapter := NewAdapter(service, nil, nil, nil, nil, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		results, err := adapter.ValidateDir(context.Background(), dir, ports.ValidateOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if len(results) != 3 {
			b.Fatalf("ValidateDir returned %d results, want 3", len(results))
		}
	}
}
