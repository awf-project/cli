package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	infraexpr "github.com/awf-project/cli/internal/infrastructure/expression"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePluginVersions map[string]string

type countingResolver struct {
	delegate  interpolation.Resolver
	templates []string
}

func (r *countingResolver) Resolve(template string, ctx *interpolation.Context) (string, error) {
	r.templates = append(r.templates, template)
	return r.delegate.Resolve(template, ctx)
}

func (r *countingResolver) count(template string) int {
	count := 0
	for _, resolvedTemplate := range r.templates {
		if resolvedTemplate == template {
			count++
		}
	}
	return count
}

type requirementRecorder struct {
	mu     sync.Mutex
	events []transcript.ExchangeEvent
}

func (r *requirementRecorder) Record(_ context.Context, event transcript.ExchangeEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *requirementRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	ch := make(chan transcript.ExchangeEvent)
	return ch, func() { close(ch) }
}

func (r *requirementRecorder) Close() error { return nil }

func (r *requirementRecorder) Events() []transcript.ExchangeEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := make([]transcript.ExchangeEvent, len(r.events))
	copy(events, r.events)
	return events
}

func (f fakePluginVersions) EnabledPluginVersion(name string) (string, bool) {
	version, ok := f[name]
	return version, ok
}

type fakeAgentPlugins struct {
	installed map[string]bool
	err       error
}

func (f fakeAgentPlugins) Supports(provider string) bool { return provider == "claude" }

func (f fakeAgentPlugins) Installed(_ context.Context, _, plugin string) (bool, error) {
	return f.installed[plugin], f.err
}

func requiringWorkflow(requires workflow.Requirements) *workflow.Workflow {
	return &workflow.Workflow{
		Name:     "needs",
		Initial:  "run",
		Requires: requires,
		Steps: map[string]*workflow.Step{
			"run":  {Name: "run", Type: workflow.StepTypeCommand, Command: "echo ok", OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
		},
	}
}

func requirementService(versions ports.PluginVersionLookup, agentPlugins ports.AgentPluginRegistry) *WorkflowService {
	svc := NewWorkflowService(nil, nil, nil, nil, nil)
	svc.SetPluginVersionLookup(versions)
	svc.SetAgentPluginRegistry(agentPlugins)
	return svc
}

func TestValidateRequirements(t *testing.T) {
	tests := []struct {
		name       string
		requires   workflow.Requirements
		opts       ports.ValidateOptions
		agentErr   error
		wantErr    []string
		wantExact  *workflow.ValidationError
		redacted   bool
		flatErrors int
	}{
		{name: "no requirement"},
		{name: "plugin installed, any version", requires: workflow.Requirements{Plugins: map[string]string{"nexus": ""}}},
		{name: "plugin installed in a matching version", requires: workflow.Requirements{Plugins: map[string]string{"nexus": ">=0.1.0"}}},
		{
			name:     "plugin missing",
			requires: workflow.Requirements{Plugins: map[string]string{"jira": ">=1.0.0"}},
			wantErr:  []string{"requires.plugins.jira", `awf plugin "jira", which is not installed or not enabled`, "awf plugin enable jira"},
			wantExact: &workflow.ValidationError{
				Level:   workflow.ValidationLevelError,
				Code:    workflow.ErrRequirementNotMet,
				Message: `the workflow requires the awf plugin "jira", which is not installed or not enabled: install it with ` + "`awf plugin install <owner>/<repository>`" + `, then run ` + "`awf plugin enable jira`",
				Path:    "requires.plugins.jira",
			},
			redacted: true,
		},
		{
			name:     "plugin missing, any version",
			requires: workflow.Requirements{Plugins: map[string]string{"jira": ""}},
			wantErr:  []string{"requires.plugins.jira", `awf plugin "jira", which is not installed or not enabled`, "awf plugin enable jira"},
			wantExact: &workflow.ValidationError{
				Level:   workflow.ValidationLevelError,
				Code:    workflow.ErrRequirementNotMet,
				Message: `the workflow requires the awf plugin "jira", which is not installed or not enabled: install it with ` + "`awf plugin install <owner>/<repository>`" + `, then run ` + "`awf plugin enable jira`",
				Path:    "requires.plugins.jira",
			},
			redacted: true,
		},
		{
			name:     "plugin too old",
			requires: workflow.Requirements{Plugins: map[string]string{"nexus": ">=0.2.0"}},
			wantErr:  []string{`"nexus" >=0.2.0, and version 0.1.3 is installed`, "awf plugin update nexus"},
		},
		{
			name:     "invalid constraint",
			requires: workflow.Requirements{Plugins: map[string]string{"nexus": "soon"}},
			wantErr:  []string{`version constraint "soon"`},
		},
		{name: "plugin without a semantic version", requires: workflow.Requirements{Plugins: map[string]string{"github": ">=9.0.0"}}},
		{name: "plugin missing, with SkipPlugins", requires: workflow.Requirements{Plugins: map[string]string{"jira": ""}}, opts: ports.ValidateOptions{SkipPlugins: true}},
		{name: "agent plugin installed", requires: workflow.Requirements{AgentPlugins: map[string][]string{"claude": {"egm@egm"}}}},
		{
			name:     "agent plugin missing, with SkipPlugins",
			requires: workflow.Requirements{AgentPlugins: map[string][]string{"claude": {"egm@egm", "other@market"}}},
			opts:     ports.ValidateOptions{SkipPlugins: true},
		},
		{
			name:     "agent plugin missing",
			requires: workflow.Requirements{AgentPlugins: map[string][]string{"claude": {"other@market"}}},
			wantErr:  []string{"requires.agent_plugins.claude", `claude plugin "other@market", which is not installed`, "claude plugin install other@market"},
			wantExact: &workflow.ValidationError{
				Level:   workflow.ValidationLevelError,
				Code:    workflow.ErrRequirementNotMet,
				Message: `the workflow requires the claude plugin "other@market", which is not installed: install it with ` + "`claude plugin install other@market`",
				Path:    "requires.agent_plugins.claude",
			},
			redacted: true,
		},
		{
			name: "multiple agent plugins missing",
			requires: workflow.Requirements{AgentPlugins: map[string][]string{
				"claude": {"first@market", "second@market", "third@market"},
			}},
			wantErr:    []string{"first@market", "second@market", "third@market"},
			flatErrors: 3,
		},
		{
			name:     "unsupported agent provider",
			requires: workflow.Requirements{AgentPlugins: map[string][]string{"codex": {"x"}}},
			wantErr:  []string{`agent provider "codex"`},
		},
		{
			name:     "unreadable agent registry",
			requires: workflow.Requirements{AgentPlugins: map[string][]string{"claude": {"egm@egm"}}},
			agentErr: errors.New("permission denied"),
			wantErr:  []string{"cannot be read: permission denied"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := requirementService(
				fakePluginVersions{"nexus": "0.1.3", "github": "dev", "secret-token-plugin": "SUPER_SECRET_PLUGIN_TOKEN"},
				fakeAgentPlugins{installed: map[string]bool{"egm@egm": true, "secret-config@private": true}, err: tt.agentErr},
			)

			err := svc.ValidateLoadedWorkflow(context.Background(), requiringWorkflow(tt.requires), "needs", tt.opts)

			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, part := range tt.wantErr {
				assert.Contains(t, err.Error(), part)
			}
			if tt.wantExact != nil {
				var validationErr workflow.ValidationError
				require.ErrorAs(t, err, &validationErr)
				assert.Equal(t, *tt.wantExact, validationErr)
			}
			if tt.redacted {
				assert.NotContains(t, err.Error(), "secret-token-plugin")
				assert.NotContains(t, err.Error(), "SUPER_SECRET_PLUGIN_TOKEN")
				assert.NotContains(t, err.Error(), "secret-config@private")
			}
			if tt.flatErrors > 0 {
				joined, ok := err.(interface{ Unwrap() []error })
				require.True(t, ok)
				require.Len(t, joined.Unwrap(), tt.flatErrors)
				for _, child := range joined.Unwrap() {
					_, nested := child.(interface{ Unwrap() []error })
					assert.False(t, nested, "joined error must not contain nested joins")
				}
			}
		})
	}
}

func TestValidateRequirementsLocalLookupMeetsStartupBudget(t *testing.T) {
	svc := requirementService(fakePluginVersions{"local": "1.0.0"}, nil)
	wf := &workflow.Workflow{Requires: workflow.Requirements{Plugins: map[string]string{"local": ""}}}
	ctx := context.Background()

	require.NoError(t, svc.validateRequirements(ctx, wf, ports.ValidateOptions{}))

	const samples = 1000
	durations := make([]time.Duration, samples)
	for index := range durations {
		started := time.Now()
		err := svc.validateRequirements(ctx, wf, ports.ValidateOptions{})
		durations[index] = time.Since(started)
		require.NoError(t, err)
	}

	slices.Sort(durations)
	p95 := durations[(95*samples+99)/100-1]
	const budget = 100 * time.Millisecond
	t.Logf("samples=%d p95=%s budget=%s", samples, p95, budget)
	assert.Less(t, p95, budget)
}

func BenchmarkValidateRequirementsLocalLookup(b *testing.B) {
	svc := requirementService(fakePluginVersions{"local": "1.0.0"}, nil)
	wf := &workflow.Workflow{Requires: workflow.Requirements{Plugins: map[string]string{"local": ""}}}
	ctx := context.Background()

	require.NoError(b, svc.validateRequirements(ctx, wf, ports.ValidateOptions{}))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		err := svc.validateRequirements(ctx, wf, ports.ValidateOptions{})
		if err != nil {
			b.StopTimer()
			b.Fatalf("validate requirements: %v", err)
		}
	}
}

func TestValidateRequirements_NotCheckedWithoutLookups(t *testing.T) {
	svc := NewWorkflowService(nil, nil, nil, nil, nil)
	wf := requiringWorkflow(workflow.Requirements{Plugins: map[string]string{"jira": ""}, AgentPlugins: map[string][]string{"claude": {"egm@egm"}}})

	require.NoError(t, svc.ValidateLoadedWorkflow(context.Background(), wf, "needs", ports.ValidateOptions{}))
}

const (
	childStartCommand   = "echo child-start-hook"
	childFailureCommand = "echo child-failure-hook"
	childFirstCommand   = "echo child-first-command"
	parentFallback      = "echo parent-fallback"
	childInputTemplate  = "{{.inputs.sentinel_input}}"
)

type callWorkflowServicesFixture struct {
	execution              *ExecutionService
	parent                 *workflow.Workflow
	executor               *testmocks.MockCommandExecutor
	logger                 *testmocks.MockLogger
	parentRecorder         *requirementRecorder
	childRecorderCreations int
	resolver               *countingResolver
}

func (f *callWorkflowServicesFixture) commandCount(command string) int {
	count := 0
	for _, program := range requirementCommandPrograms(f.executor.GetCalls()) {
		if program == command {
			count++
		}
	}
	return count
}

func requirementCommandPrograms(calls []*ports.Command) []string {
	programs := make([]string, 0, len(calls))
	for _, call := range calls {
		programs = append(programs, call.Program)
	}
	return programs
}

func (f *callWorkflowServicesFixture) assertNoChildActivity(t *testing.T) {
	t.Helper()
	assert.Zero(t, f.childRecorderCreations)
	assert.Zero(t, f.resolver.count(childInputTemplate))
	assert.Zero(t, f.commandCount(childStartCommand))
	assert.Zero(t, f.commandCount(childFailureCommand))
	assert.Zero(t, f.commandCount(childFirstCommand))
	events := f.parentRecorder.Events()
	for eventIndex := range events {
		event := &events[eventIndex]
		assert.NotEqual(t, transcript.EventTypeStepCallWorkflowStarted, event.Type)
		assert.NotEqual(t, transcript.EventTypeStepCallWorkflowCompleted, event.Type)
	}
	for _, message := range f.logger.GetMessages() {
		assert.NotEqual(t, "executing sub-workflow", message.Msg)
		assert.NotEqual(t, "child recorder creation failed", message.Msg)
		assert.NotEqual(t, "child recorder close failed", message.Msg)
	}
}

// A parent that calls a child through call_workflow; only the pack loader knows the child, which requires plugins.
func callWorkflowServices(t *testing.T, childRequires workflow.Requirements, versions ports.PluginVersionLookup) *callWorkflowServicesFixture {
	t.Helper()
	logger := testmocks.NewMockLogger()
	executor := testmocks.NewMockCommandExecutor()
	executor.SetCommandResult("", &ports.CommandResult{ExitCode: 0})
	store := testmocks.NewMockStateStore()
	wfSvc := NewWorkflowService(testmocks.NewMockWorkflowRepository(), store, executor, logger, nil)
	wfSvc.SetPluginVersionLookup(versions)
	resolver := &countingResolver{delegate: interpolation.NewTemplateResolver()}
	execSvc := NewExecutionService(wfSvc, executor, NewParallelExecutor(logger), store, logger,
		resolver, NewHistoryService(testmocks.NewMockHistoryStore(), logger))
	execSvc.SetAgentRegistry(testmocks.NewMockAgentRegistry())
	execSvc.SetEvaluator(infraexpr.NewExprEvaluator())

	child := &workflow.Workflow{
		Name:     "helper",
		Initial:  "work",
		Requires: childRequires,
		Hooks: workflow.WorkflowHooks{
			WorkflowStart: workflow.Hook{{Command: childStartCommand}},
			WorkflowError: workflow.Hook{{Command: childFailureCommand}},
		},
		Steps: map[string]*workflow.Step{
			"work": {Name: "work", Type: workflow.StepTypeCommand, Command: childFirstCommand, OnSuccess: "done"},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	execSvc.SetPackWorkflowLoader(func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		if packName == "utils" && workflowName == "helper" {
			return child, "/pack/utils", nil
		}
		return nil, "", errors.New("unexpected pack workflow")
	})
	parent := &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name: "call", Type: workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{
					Workflow: "utils/helper",
					Inputs:   map[string]string{"probe": childInputTemplate},
				},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	parentRecorder := &requirementRecorder{}
	execSvc.SetRecorder(parentRecorder)
	fixture := &callWorkflowServicesFixture{
		execution:      execSvc,
		parent:         parent,
		executor:       executor,
		logger:         logger,
		parentRecorder: parentRecorder,
		resolver:       resolver,
	}
	execSvc.SetRecorderFactory(func(string) (ports.Recorder, error) {
		fixture.childRecorderCreations++
		return &requirementRecorder{}, nil
	})
	return fixture
}

func TestExecuteCallWorkflowStep_ChecksTheRequirementsOfTheChild(t *testing.T) {
	requires := workflow.Requirements{Plugins: map[string]string{"nexus": ">=0.1.0"}}

	t.Run("a missing plugin preserves the validation error without child activity", func(t *testing.T) {
		fixture := callWorkflowServices(t, requires, fakePluginVersions{})
		//nolint:gosec // Deliberate non-secret test canaries verify redaction from diagnostics.
		inputs := map[string]any{
			"sentinel_configuration": "CONFIGURATION_CANARY",
			"sentinel_input":         "INPUT_CANARY",
			"sentinel_token":         "TOKEN_CANARY",
			"sentinel_secret":        "SECRET_CANARY",
			"sentinel_credential":    "CREDENTIAL_CANARY",
		}

		execCtx, err := fixture.execution.RunWithWorkflowAndRunID(context.Background(), fixture.parent, inputs, "parent-run")

		require.Error(t, err)
		assert.Contains(t, err.Error(), `sub-workflow "utils/helper"`)
		var validationErr workflow.ValidationError
		require.ErrorAs(t, err, &validationErr)
		assert.Equal(t, workflow.ValidationLevelError, validationErr.Level)
		assert.Equal(t, workflow.ErrRequirementNotMet, validationErr.Code)
		assert.Equal(t, "requires.plugins.nexus", validationErr.Path)
		assert.Contains(t, validationErr.Message, "nexus")
		assert.Contains(t, validationErr.Message, "awf plugin enable nexus")

		callState, ok := execCtx.GetStepState("call")
		require.True(t, ok)
		assert.Equal(t, workflow.StatusFailed, callState.Status)
		assert.Equal(t, 1, callState.Attempt)
		for _, canary := range []string{"CONFIGURATION_CANARY", "INPUT_CANARY", "TOKEN_CANARY", "SECRET_CANARY", "CREDENTIAL_CANARY"} {
			assert.NotContains(t, err.Error(), canary)
			assert.NotContains(t, callState.Error, canary)
			for _, message := range fixture.logger.GetMessages() {
				assert.NotContains(t, fmt.Sprint(message.Msg, message.Fields), canary)
			}
		}
		fixture.assertNoChildActivity(t)
	})

	t.Run("a missing plugin follows the parent failure transition", func(t *testing.T) {
		fixture := callWorkflowServices(t, requires, fakePluginVersions{})
		fixture.parent.Steps["call"].OnFailure = "fallback"
		fixture.parent.Steps["fallback"] = &workflow.Step{Name: "fallback", Type: workflow.StepTypeCommand, Command: parentFallback, OnSuccess: "done"}

		execCtx, err := fixture.execution.RunWithWorkflowAndRunID(context.Background(), fixture.parent, nil, "parent-run")

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
		assert.Equal(t, "done", execCtx.CurrentStep)
		callState, ok := execCtx.GetStepState("call")
		require.True(t, ok)
		assert.Equal(t, workflow.StatusFailed, callState.Status)
		assert.Equal(t, 1, callState.Attempt)
		assert.Equal(t, 1, fixture.commandCount(parentFallback))
		fixture.assertNoChildActivity(t)
	})

	t.Run("an installed plugin lets the child run", func(t *testing.T) {
		fixture := callWorkflowServices(t, requires, fakePluginVersions{"nexus": "0.2.0"})
		inputs := map[string]any{"sentinel_input": "resolved"}

		execCtx, err := fixture.execution.RunWithWorkflowAndRunID(context.Background(), fixture.parent, inputs, "parent-run")

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
		assert.Equal(t, 1, fixture.commandCount(childStartCommand))
		assert.Equal(t, 1, fixture.commandCount(childFirstCommand))
		assert.Zero(t, fixture.commandCount(childFailureCommand))
		assert.Equal(t, 1, fixture.resolver.count(childInputTemplate))
	})

	t.Run("independent calls take their own failure transitions", func(t *testing.T) {
		fixture := callWorkflowServices(t, requires, fakePluginVersions{})
		fixture.parent.Steps["call"].OnFailure = "first-fallback"
		fixture.parent.Steps["first-fallback"] = &workflow.Step{Name: "first-fallback", Type: workflow.StepTypeCommand, Command: "echo first-fallback", OnSuccess: "second-call"}
		fixture.parent.Steps["second-call"] = &workflow.Step{
			Name: "second-call", Type: workflow.StepTypeCallWorkflow,
			CallWorkflow: &workflow.CallWorkflowConfig{
				Workflow: "utils/helper",
				Inputs:   map[string]string{"probe": childInputTemplate},
			},
			OnSuccess: "done", OnFailure: "second-fallback",
		}
		fixture.parent.Steps["second-fallback"] = &workflow.Step{Name: "second-fallback", Type: workflow.StepTypeCommand, Command: "echo second-fallback", OnSuccess: "done"}

		execCtx, err := fixture.execution.RunWithWorkflowAndRunID(context.Background(), fixture.parent, nil, "parent-run")

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
		for _, stepName := range []string{"call", "second-call"} {
			state, ok := execCtx.GetStepState(stepName)
			require.True(t, ok)
			assert.Equal(t, workflow.StatusFailed, state.Status)
			assert.Equal(t, 1, state.Attempt)
		}
		assert.Equal(t, 1, fixture.commandCount("echo first-fallback"))
		assert.Equal(t, 1, fixture.commandCount("echo second-fallback"))
		assert.Equal(t, []string{"echo first-fallback", "echo second-fallback"}, requirementCommandPrograms(fixture.executor.GetCalls()))
		fixture.assertNoChildActivity(t)
		for _, message := range fixture.logger.GetMessages() {
			rendered := fmt.Sprint(message.Fields)
			assert.False(t, strings.Contains(rendered, childFirstCommand))
		}
	})
}

func TestAssessPluginRequirements(t *testing.T) {
	enabled := NewPluginService(nil, nil, nil)
	enabled.RegisterBuiltin("enabled", "", "1.2.3", nil)
	enabled.RegisterBuiltin("development", "", "dev", nil)

	disabledState := testmocks.NewMockPluginStateStore()
	require.NoError(t, disabledState.SetEnabled(context.Background(), "disabled", false))
	disabled := NewPluginService(nil, disabledState, nil)
	disabled.RegisterBuiltin("disabled", "", "1.2.3", nil)

	registryFailure := errors.New("registry secret: /private/provider/config")
	tests := []struct {
		name         string
		requirement  PluginRequirement
		pluginSvc    *PluginService
		agentPlugins ports.AgentPluginRegistry
		wantState    PluginRequirementState
		wantAction   PluginRequirementAction
		wantVersion  string
	}{
		{
			name:        "enabled compatible builtin with any version",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "enabled"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateSatisfied,
			wantAction:  PluginRequirementActionNone,
			wantVersion: "1.2.3",
		},
		{
			name:        "absent awf plugin",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "absent", RequestedConstraint: ">=1.0.0"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateAbsent,
			wantAction:  PluginRequirementActionInstall,
		},
		{
			name:        "disabled awf plugin",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "disabled"},
			pluginSvc:   disabled,
			wantState:   PluginRequirementStateDisabled,
			wantAction:  PluginRequirementActionEnable,
			wantVersion: "1.2.3",
		},
		{
			name:        "incompatible builtin requires a compatible CLI",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "enabled", RequestedConstraint: ">=2.0.0"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateIncompatible,
			wantAction:  PluginRequirementActionChangeAWFVersion,
			wantVersion: "1.2.3",
		},
		{
			name:        "malformed requested constraint",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "enabled", RequestedConstraint: "eventually"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
			wantVersion: "1.2.3",
		},
		{
			name:        "awf plugin with provider",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "enabled", Provider: "claude"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
		},
		{
			name:        "non semantic installed version",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "development", RequestedConstraint: ">=1.0.0"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
		},
		{
			name:         "installed agent plugin",
			requirement:  PluginRequirement{Kind: PluginRequirementKindAgent, Name: "installed@market", Provider: "claude"},
			agentPlugins: fakeAgentPlugins{installed: map[string]bool{"installed@market": true}},
			wantState:    PluginRequirementStateSatisfied,
			wantAction:   PluginRequirementActionNone,
		},
		{
			name:         "absent agent plugin",
			requirement:  PluginRequirement{Kind: PluginRequirementKindAgent, Name: "absent@market", Provider: "claude"},
			agentPlugins: fakeAgentPlugins{installed: map[string]bool{}},
			wantState:    PluginRequirementStateAbsent,
			wantAction:   PluginRequirementActionInstall,
		},
		{
			name:         "unsupported agent provider",
			requirement:  PluginRequirement{Kind: PluginRequirementKindAgent, Name: "tool", Provider: "gemini"},
			agentPlugins: fakeAgentPlugins{installed: map[string]bool{}},
			wantState:    PluginRequirementStateUnverifiable,
			wantAction:   PluginRequirementActionNone,
		},
		{
			name:         "agent registry read failure",
			requirement:  PluginRequirement{Kind: PluginRequirementKindAgent, Name: "tool", Provider: "claude"},
			agentPlugins: fakeAgentPlugins{installed: map[string]bool{}, err: registryFailure},
			wantState:    PluginRequirementStateUnverifiable,
			wantAction:   PluginRequirementActionNone,
		},
		{
			name:        "nil awf service",
			requirement: PluginRequirement{Kind: PluginRequirementKindAWF, Name: "tool"},
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
		},
		{
			name:        "nil agent registry",
			requirement: PluginRequirement{Kind: PluginRequirementKindAgent, Name: "tool", Provider: "claude"},
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
		},
		{
			name:        "unknown kind",
			requirement: PluginRequirement{Kind: "mystery", Name: "tool"},
			pluginSvc:   enabled,
			wantState:   PluginRequirementStateUnverifiable,
			wantAction:  PluginRequirementActionNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := AssessPluginRequirements(context.Background(), []PluginRequirement{tt.requirement}, tt.pluginSvc, tt.agentPlugins)

			require.Len(t, got, 1)
			assert.Equal(t, tt.requirement, got[0].PluginRequirement)
			assert.Equal(t, tt.wantState, got[0].State)
			assert.Equal(t, tt.wantAction, got[0].Action)
			assert.Equal(t, tt.wantVersion, got[0].ResolvedVersion)
			assert.NotContains(t, got[0].Detail, "registry secret")
			assert.NotContains(t, got[0].Detail, "/private/provider/config")
			assert.NotContains(t, got[0].Detail, " install ")
			if got[0].Action == PluginRequirementActionInstall {
				assert.Equal(t, PluginRequirementStateAbsent, got[0].State)
			}
		})
	}

	ordered := []PluginRequirement{
		{Kind: PluginRequirementKindAWF, Name: "first"},
		{Kind: PluginRequirementKindAgent, Name: "second", Provider: "claude", Workflow: "build"},
		{Kind: "unknown", Name: "third"},
	}
	assessments := AssessPluginRequirements(context.Background(), ordered, enabled, fakeAgentPlugins{installed: map[string]bool{}})
	require.Len(t, assessments, len(ordered))
	for index := range ordered {
		assert.Equal(t, ordered[index], assessments[index].PluginRequirement)
	}
}
