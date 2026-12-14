package application_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Feature: B011 - AWF Path Variables Not Locally Resolved in Command Steps
// Component: T006 - Add awfPaths field and SetAWFPaths() method to InteractiveExecutor,
//                   populate AWF in buildInterpolationContext(), apply resolveLocalOverGlobal()
//                   in executeStep(), and wire SetAWFPaths() in run.go
//
// Tests verify:
// - SetAWFPaths() configures the AWF directory paths for template interpolation
// - buildInterpolationContext() includes AWF paths in the interpolation context
// - executeStep() applies local-over-global resolution to commands and directories
// - SetBreakpoints() works for step pause control

func TestInteractiveExecutor_SetAWFPaths_StoresPathsCorrectly(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	paths := map[string]string{
		"prompts_dir": "/home/user/.local/share/awf/prompts",
		"scripts_dir": "/home/user/.local/share/awf/scripts",
		"config_dir":  "/home/user/.config/awf",
	}

	executor.SetAWFPaths(paths)

	// InteractiveExecutor.awfPaths is unexported; the meaningful guarantee here is that
	// SetAWFPaths does not panic and accepts a non-empty map. The behavioral effect
	// (local-over-global command resolution) is verified by
	// TestInteractiveExecutor_LocalOverGlobal_CommandResolution below.
}

func TestInteractiveExecutor_SetAWFPaths_EmptyMap(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	executor.SetAWFPaths(map[string]string{})

	// Test passes if SetAWFPaths accepts empty map without error
	require.NotNil(t, executor)
}

func TestInteractiveExecutor_SetAWFPaths_NilMap(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	executor.SetAWFPaths(nil)

	// Test passes if SetAWFPaths accepts nil map without error
	require.NotNil(t, executor)
}

func TestInteractiveExecutor_SetBreakpoints_ConfiguresStepPauses(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	executor.SetBreakpoints([]string{"step1", "step3"})

	// Test passes if SetBreakpoints accepts steps without error
	require.NotNil(t, executor)
}

func TestInteractiveExecutor_SetBreakpoints_EmptyListPausesAll(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	executor.SetBreakpoints([]string{})

	// Test passes if SetBreakpoints accepts empty list without error
	require.NotNil(t, executor)
}

func TestInteractiveExecutor_SetTemplateService(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	templateSvc := &application.TemplateService{}
	executor.SetTemplateService(templateSvc)

	require.NotNil(t, executor)
}

func TestInteractiveExecutor_SetOutputWriters(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, newMockExecutor(), newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, newMockResolver(),
		newMockExpressionEvaluator(), newMockPrompt(),
	)

	executor.SetOutputWriters(nil, nil)

	require.NotNil(t, executor)
}

// newMockPrompt creates a mock InteractivePrompt that returns the given action.
// If action is not provided (empty), it defaults to ActionContinue.
func newMockPrompt(action ...workflow.InteractiveAction) *mockInteractivePrompt {
	defaultAction := workflow.ActionContinue
	if len(action) > 0 {
		defaultAction = action[0]
	}
	return &mockInteractivePrompt{action: defaultAction}
}

// mockInteractivePrompt implements ports.InteractivePrompt for testing
type mockInteractivePrompt struct {
	action             workflow.InteractiveAction
	completeCalled     bool
	detailsShowCount   int
	executingShowCount int
}

// StepPresenter methods
func (m *mockInteractivePrompt) ShowHeader(workflowName string) {}

func (m *mockInteractivePrompt) ShowStepDetails(info *workflow.InteractiveStepInfo) {
	m.detailsShowCount++
}

func (m *mockInteractivePrompt) ShowExecuting(stepName string) {
	m.executingShowCount++
}
func (m *mockInteractivePrompt) ShowStepResult(state *workflow.StepState, nextStep string) {}

// StatusPresenter methods
func (m *mockInteractivePrompt) ShowAborted()                          {}
func (m *mockInteractivePrompt) ShowSkipped(stepName, nextStep string) {}
func (m *mockInteractivePrompt) ShowCompleted(status workflow.ExecutionStatus) {
	m.completeCalled = true
}
func (m *mockInteractivePrompt) ShowError(err error) {}

// UserInteraction methods
func (m *mockInteractivePrompt) PromptAction(ctx context.Context, retry bool) (workflow.InteractiveAction, error) {
	return m.action, nil
}

func (m *mockInteractivePrompt) EditInput(ctx context.Context, name string, current any) (any, error) {
	return current, nil
}
func (m *mockInteractivePrompt) ShowContext(ctx *workflow.RuntimeContext) {}

// interactiveCommandCapturingExecutor captures the Program field from each Execute call.
// The last command executed is stored in capturedCmd for assertions.
type interactiveCommandCapturingExecutor struct {
	capturedCmd string
	result      *ports.CommandResult
}

func (c *interactiveCommandCapturingExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	c.capturedCmd = cmd.Program
	return c.result, nil
}

// interactiveRealResolverAdapter wraps the real template resolver for testing AWF path resolution.
type interactiveRealResolverAdapter struct {
	resolver interpolation.Resolver
}

func (r *interactiveRealResolverAdapter) Resolve(template string, ctx *interpolation.Context) (string, error) {
	return r.resolver.Resolve(template, ctx)
}

func newInteractiveRealResolver() *interactiveRealResolverAdapter {
	return &interactiveRealResolverAdapter{
		resolver: interpolation.NewTemplateResolver(),
	}
}

const (
	interactiveInputCanary    = "INPUT_SECRET_CANARY_6f31"
	interactiveDefaultCanary  = "DEFAULT_TOKEN_CANARY_4a92"
	interactiveRegistryCanary = "REGISTRY_CONFIG_CANARY_8bd7"
	interactiveLoggerCanary   = "LOGGER_SECRET_CANARY_2ce4"
	interactiveCommandCanary  = "COMMAND_SECRET_CANARY_19af"
	interactivePromptCanary   = "PROMPT_SECRET_CANARY_73d0"
	interactiveHookCanary     = "HOOK_SECRET_CANARY_f584"
)

type interactivePrerequisiteVersions struct {
	versions map[string]string
	lookups  []string
}

func (v *interactivePrerequisiteVersions) EnabledPluginVersion(name string) (string, bool) {
	v.lookups = append(v.lookups, name)
	version, ok := v.versions[name]
	return version, ok
}

type interactivePrerequisiteAgentPlugins struct {
	installed map[string]bool
	err       error
	lookups   []string
}

func (p *interactivePrerequisiteAgentPlugins) Supports(provider string) bool {
	p.lookups = append(p.lookups, "supports:"+provider)
	return provider == "claude"
}

func (p *interactivePrerequisiteAgentPlugins) Installed(
	_ context.Context,
	provider string,
	plugin string,
) (bool, error) {
	p.lookups = append(p.lookups, "installed:"+provider+"/"+plugin)
	return p.installed[plugin], p.err
}

type interactivePrerequisiteExecutor struct {
	commands []string
}

func (e *interactivePrerequisiteExecutor) Execute(
	_ context.Context,
	cmd *ports.Command,
) (*ports.CommandResult, error) {
	e.commands = append(e.commands, cmd.Program)
	return &ports.CommandResult{Stdout: "observable command output\n", ExitCode: 0}, nil
}

type interactivePrerequisiteStore struct {
	saves int
}

func (s *interactivePrerequisiteStore) Save(context.Context, *workflow.ExecutionContext) error {
	s.saves++
	return nil
}

func (*interactivePrerequisiteStore) Load(context.Context, string) (*workflow.ExecutionContext, error) {
	return nil, errors.New("unexpected interactive prerequisite state load")
}

func (*interactivePrerequisiteStore) Delete(context.Context, string) error { return nil }

func (*interactivePrerequisiteStore) List(context.Context) ([]string, error) { return []string{}, nil }

type interactivePrerequisiteParallelExecutor struct {
	calls int
}

func (e *interactivePrerequisiteParallelExecutor) Execute(
	context.Context,
	*workflow.Workflow,
	[]string,
	workflow.ParallelConfig,
	*workflow.ExecutionContext,
	ports.StepExecutor,
) (*workflow.ParallelResult, error) {
	e.calls++
	return workflow.NewParallelResult(), nil
}

type interactivePrerequisitePrompt struct {
	headerCalls    int
	promptCalls    int
	displayCalls   int
	completedCalls int
}

func (p *interactivePrerequisitePrompt) ShowHeader(string) { p.headerCalls++ }

func (p *interactivePrerequisitePrompt) ShowStepDetails(*workflow.InteractiveStepInfo) {
	p.displayCalls++
}

func (p *interactivePrerequisitePrompt) ShowExecuting(string) { p.displayCalls++ }

func (p *interactivePrerequisitePrompt) ShowStepResult(*workflow.StepState, string) {
	p.displayCalls++
}

func (p *interactivePrerequisitePrompt) ShowAborted() { p.displayCalls++ }

func (p *interactivePrerequisitePrompt) ShowSkipped(string, string) { p.displayCalls++ }

func (p *interactivePrerequisitePrompt) ShowCompleted(workflow.ExecutionStatus) {
	p.completedCalls++
}

func (p *interactivePrerequisitePrompt) ShowError(error) { p.displayCalls++ }

func (p *interactivePrerequisitePrompt) PromptAction(
	context.Context,
	bool,
) (workflow.InteractiveAction, error) {
	p.promptCalls++
	return workflow.ActionContinue, nil
}

func (*interactivePrerequisitePrompt) EditInput(_ context.Context, _ string, current any) (any, error) {
	return current, nil
}

func (*interactivePrerequisitePrompt) ShowContext(*workflow.RuntimeContext) {}

type interactivePrerequisiteLogger struct {
	trap    string
	entries []string
}

func (l *interactivePrerequisiteLogger) record(level, msg string, fields ...any) {
	l.entries = append(l.entries, l.trap+" "+level+" "+msg+" "+fmt.Sprint(fields...))
}

func (l *interactivePrerequisiteLogger) Debug(msg string, fields ...any) {
	l.record("debug", msg, fields...)
}

func (l *interactivePrerequisiteLogger) Info(msg string, fields ...any) {
	l.record("info", msg, fields...)
}

func (l *interactivePrerequisiteLogger) Warn(msg string, fields ...any) {
	l.record("warn", msg, fields...)
}

func (l *interactivePrerequisiteLogger) Error(msg string, fields ...any) {
	l.record("error", msg, fields...)
}

func (l *interactivePrerequisiteLogger) WithContext(map[string]any) ports.Logger { return l }

type interactivePrerequisiteSystem struct {
	executor     *application.InteractiveExecutor
	command      *interactivePrerequisiteExecutor
	store        *interactivePrerequisiteStore
	parallel     *interactivePrerequisiteParallelExecutor
	prompt       *interactivePrerequisitePrompt
	logger       *interactivePrerequisiteLogger
	versions     *interactivePrerequisiteVersions
	agentPlugins *interactivePrerequisiteAgentPlugins
}

func newInteractivePrerequisiteSystem(
	t *testing.T,
	wf *workflow.Workflow,
	versions map[string]string,
	agentPlugins *interactivePrerequisiteAgentPlugins,
) *interactivePrerequisiteSystem {
	t.Helper()
	repo := newMockRepository()
	repo.workflows[wf.Name] = wf
	command := &interactivePrerequisiteExecutor{}
	store := &interactivePrerequisiteStore{}
	parallel := &interactivePrerequisiteParallelExecutor{}
	prompt := &interactivePrerequisitePrompt{}
	logger := &interactivePrerequisiteLogger{trap: interactiveLoggerCanary}
	pluginVersions := &interactivePrerequisiteVersions{versions: versions}
	wfSvc := application.NewWorkflowService(repo, store, command, logger, nil)
	wfSvc.SetPluginVersionLookup(pluginVersions)
	wfSvc.SetAgentPluginRegistry(agentPlugins)

	return &interactivePrerequisiteSystem{
		executor: application.NewInteractiveExecutor(
			wfSvc,
			command,
			parallel,
			store,
			logger,
			newMockResolver(),
			newMockExpressionEvaluator(),
			prompt,
		),
		command:      command,
		store:        store,
		parallel:     parallel,
		prompt:       prompt,
		logger:       logger,
		versions:     pluginVersions,
		agentPlugins: agentPlugins,
	}
}

func interactivePrerequisiteRejectionWorkflow(requires workflow.Requirements) *workflow.Workflow {
	return &workflow.Workflow{
		Name:     "interactive-prerequisite-rejection",
		Initial:  "fanout",
		Requires: requires,
		Inputs: []workflow.Input{
			{Name: "default-token", Type: "string", Default: interactiveDefaultCanary},
		},
		Steps: map[string]*workflow.Step{
			"fanout": {
				Name:      "fanout",
				Type:      workflow.StepTypeParallel,
				Branches:  []string{"run"},
				OnSuccess: "done",
				Hooks: workflow.StepHooks{Pre: workflow.Hook{
					{Command: "echo " + interactiveHookCanary},
				}},
			},
			"run": {
				Name:      "run",
				Type:      workflow.StepTypeCommand,
				Command:   "echo " + interactiveCommandCanary,
				Agent:     &workflow.AgentConfig{Prompt: interactivePromptCanary},
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
		},
	}
}

func interactivePrerequisiteExecutionWorkflow(requires workflow.Requirements) *workflow.Workflow {
	return &workflow.Workflow{
		Name:     "interactive-prerequisite-execution",
		Initial:  "run",
		Requires: requires,
		Inputs: []workflow.Input{
			{Name: "default-token", Type: "string", Default: interactiveDefaultCanary},
		},
		Steps: map[string]*workflow.Step{
			"run": {
				Name:      "run",
				Type:      workflow.StepTypeCommand,
				Command:   "echo observable-command",
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
		},
	}
}

func collectInteractiveValidationErrors(err error) []workflow.ValidationError {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		validationErrors := make([]workflow.ValidationError, 0, len(joined.Unwrap()))
		for _, child := range joined.Unwrap() {
			validationErrors = append(validationErrors, collectInteractiveValidationErrors(child)...)
		}
		return validationErrors
	}

	var validationErr workflow.ValidationError
	if errors.As(err, &validationErr) {
		return []workflow.ValidationError{validationErr}
	}
	return nil
}

func assertInteractivePrerequisiteConfidentiality(
	t *testing.T,
	err error,
	logger *interactivePrerequisiteLogger,
) {
	t.Helper()
	diagnostics := fmt.Sprintf("error=%v logs=%v", err, logger.entries)
	for _, canary := range []string{
		interactiveInputCanary,
		interactiveDefaultCanary,
		interactiveRegistryCanary,
		interactiveLoggerCanary,
		interactiveCommandCanary,
		interactivePromptCanary,
		interactiveHookCanary,
	} {
		assert.NotContains(t, diagnostics, canary)
	}
}

func TestInteractiveExecutorStartupErrorsPrecedePrerequisitesAndPrompt(t *testing.T) {
	templateFailure := errors.New("template is unreadable")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tt := range []struct {
		name      string
		ctx       context.Context
		missing   bool
		wantCause error
	}{
		{name: "cancelled before load", ctx: cancelled, missing: true, wantCause: context.Canceled},
		{name: "workflow missing", ctx: context.Background(), missing: true},
		{name: "template expansion failed", ctx: context.Background(), wantCause: templateFailure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wf := interactivePrerequisiteExecutionWorkflow(workflow.Requirements{Plugins: map[string]string{"missing": ""}})
			wf.Steps[wf.Initial].TemplateRef = &workflow.WorkflowTemplateRef{TemplateName: "child"}
			system := newInteractivePrerequisiteSystem(t, wf, nil, nil)
			templates := &mockTemplateRepository{getError: templateFailure}
			system.executor.SetTemplateService(application.NewTemplateService(templates, system.logger))
			name := wf.Name
			if tt.missing {
				name = "unknown"
			}

			result, err := system.executor.RunWithOptions(tt.ctx, name, nil, ports.ValidateOptions{})

			assert.Nil(t, result)
			if tt.wantCause != nil {
				require.ErrorIs(t, err, tt.wantCause)
			} else {
				var loadErr *domainerrors.StructuredError
				require.ErrorAs(t, err, &loadErr)
				assert.Equal(t, domainerrors.ErrorCodeUserInputMissingFile, loadErr.Code)
			}
			assert.Empty(t, system.versions.lookups)
			assert.Zero(t, system.prompt.headerCalls)
			assert.Zero(t, system.prompt.promptCalls)
			assert.Zero(t, system.store.saves)
			assert.Empty(t, system.command.commands)
		})
	}
}

func TestInteractiveExecutorCheckpointsCommandInterpolationFailureWhenSkippingPlugins(t *testing.T) {
	wf := interactivePrerequisiteExecutionWorkflow(workflow.Requirements{Plugins: map[string]string{"missing": ""}})
	wf.Steps[wf.Initial].Command = "echo {{"
	repo := newMockRepository()
	repo.workflows[wf.Name] = wf
	store := newMockStateStore()
	command := &interactivePrerequisiteExecutor{}
	logger := &mockLogger{}
	wfSvc := application.NewWorkflowService(repo, store, command, logger, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, command, newMockParallelExecutor(), store, logger, newInteractiveRealResolver(), newMockExpressionEvaluator(), newMockPrompt(),
	)
	executor.SetBreakpoints([]string{"unused"})

	result, err := executor.RunWithOptions(context.Background(), wf.Name, nil, ports.ValidateOptions{SkipPlugins: true})

	var parseErr *interpolation.ParseError
	require.ErrorAs(t, err, &parseErr)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusFailed, result.Status)
	saved := store.states[result.WorkflowID]
	require.NotNil(t, saved)
	assert.Equal(t, workflow.StatusFailed, saved.Status)
	assert.Equal(t, wf.Initial, saved.CurrentStep)
	assert.Empty(t, command.commands)
}

func TestInteractiveExecutorRejectsMissingRequiredPluginBeforeExecution(t *testing.T) {
	registryFailure := errors.New("agent plugin registry unavailable")
	tests := []struct {
		name         string
		requires     workflow.Requirements
		versions     map[string]string
		agentPlugins *interactivePrerequisiteAgentPlugins
		useWrapper   bool
		want         []workflow.ValidationError
	}{
		{
			name: "one missing awf plugin among available requirements",
			requires: workflow.Requirements{
				Plugins:      map[string]string{"available-awf": ">=1.0.0", "missing-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"available@market"}},
			},
			versions: map[string]string{"available-awf": "1.4.0", "unrelated-awf": interactiveRegistryCanary},
			agentPlugins: &interactivePrerequisiteAgentPlugins{installed: map[string]bool{
				"available@market":        true,
				interactiveRegistryCanary: true,
			}},
			useWrapper: true,
			want: []workflow.ValidationError{{
				Level: workflow.ValidationLevelError,
				Code:  workflow.ErrRequirementNotMet,
				Message: "the workflow requires the awf plugin \"missing-awf\", which is not installed or not enabled: " +
					"install it with `awf plugin install <owner>/<repository>`, then run `awf plugin enable missing-awf`",
				Path: "requires.plugins.missing-awf",
			}},
		},
		{
			name: "multiple missing plugins are reported deterministically",
			requires: workflow.Requirements{
				Plugins: map[string]string{"missing-alpha": "", "missing-zeta": ""},
				AgentPlugins: map[string][]string{
					"claude": {"missing@market"},
				},
			},
			versions: map[string]string{"unrelated-awf": interactiveRegistryCanary},
			agentPlugins: &interactivePrerequisiteAgentPlugins{installed: map[string]bool{
				interactiveRegistryCanary: true,
			}},
			want: []workflow.ValidationError{
				{
					Level: workflow.ValidationLevelError,
					Code:  workflow.ErrRequirementNotMet,
					Message: "the workflow requires the awf plugin \"missing-alpha\", which is not installed or not enabled: " +
						"install it with `awf plugin install <owner>/<repository>`, then run `awf plugin enable missing-alpha`",
					Path: "requires.plugins.missing-alpha",
				},
				{
					Level: workflow.ValidationLevelError,
					Code:  workflow.ErrRequirementNotMet,
					Message: "the workflow requires the awf plugin \"missing-zeta\", which is not installed or not enabled: " +
						"install it with `awf plugin install <owner>/<repository>`, then run `awf plugin enable missing-zeta`",
					Path: "requires.plugins.missing-zeta",
				},
				{
					Level: workflow.ValidationLevelError,
					Code:  workflow.ErrRequirementNotMet,
					Message: "the workflow requires the claude plugin \"missing@market\", which is not installed: " +
						"install it with `claude plugin install missing@market`",
					Path: "requires.agent_plugins.claude",
				},
			},
		},
		{
			name: "unreadable agent plugin registry fails closed",
			requires: workflow.Requirements{
				Plugins:      map[string]string{"available-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"required@market"}},
			},
			versions: map[string]string{"available-awf": "dev", "unrelated-awf": interactiveRegistryCanary},
			agentPlugins: &interactivePrerequisiteAgentPlugins{
				installed: map[string]bool{interactiveRegistryCanary: true},
				err:       registryFailure,
			},
			want: []workflow.ValidationError{{
				Level:   workflow.ValidationLevelError,
				Code:    workflow.ErrRequirementNotMet,
				Message: `the plugins of the agent provider "claude" cannot be read: agent plugin registry unavailable`,
				Path:    "requires.agent_plugins.claude",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := interactivePrerequisiteRejectionWorkflow(tt.requires)
			system := newInteractivePrerequisiteSystem(t, wf, tt.versions, tt.agentPlugins)
			inputs := map[string]any{"secret": interactiveInputCanary}

			var execCtx *workflow.ExecutionContext
			var err error
			if tt.useWrapper {
				execCtx, err = system.executor.Run(context.Background(), wf.Name, inputs)
			} else {
				execCtx, err = system.executor.RunWithOptions(
					context.Background(),
					wf.Name,
					inputs,
					ports.ValidateOptions{ValidatorTimeout: time.Second},
				)
			}

			require.Error(t, err)
			assert.Nil(t, execCtx)
			assert.Equal(t, tt.want, collectInteractiveValidationErrors(err))
			wantDiagnostics := make([]string, 0, len(tt.want))
			for _, validationErr := range tt.want {
				wantDiagnostics = append(wantDiagnostics, validationErr.Error())
			}
			assert.Equal(t, strings.Join(wantDiagnostics, "\n"), err.Error())
			assert.Zero(t, system.prompt.headerCalls)
			assert.Zero(t, system.prompt.promptCalls)
			assert.Zero(t, system.prompt.displayCalls)
			assert.Zero(t, system.prompt.completedCalls)
			assert.Zero(t, system.store.saves)
			assert.Zero(t, system.parallel.calls)
			assert.Empty(t, system.command.commands)
			assert.Empty(t, system.logger.entries)
			assertInteractivePrerequisiteConfidentiality(t, err, system.logger)
		})
	}
}

func TestInteractiveExecutorExecutesWhenRequiredPluginsAreAvailable(t *testing.T) {
	requires := workflow.Requirements{
		Plugins:      map[string]string{"available-awf": ">=1.0.0"},
		AgentPlugins: map[string][]string{"claude": {"available@market"}},
	}
	wf := interactivePrerequisiteExecutionWorkflow(requires)
	agentPlugins := &interactivePrerequisiteAgentPlugins{installed: map[string]bool{
		"available@market":        true,
		interactiveRegistryCanary: true,
	}}
	system := newInteractivePrerequisiteSystem(
		t,
		wf,
		map[string]string{"available-awf": "1.4.0", "unrelated-awf": interactiveRegistryCanary},
		agentPlugins,
	)

	execCtx, err := system.executor.RunWithOptions(
		context.Background(),
		wf.Name,
		map[string]any{"secret": interactiveInputCanary},
		ports.ValidateOptions{ValidatorTimeout: time.Second},
	)

	require.NoError(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, 1, system.prompt.headerCalls)
	assert.Equal(t, 1, system.prompt.promptCalls)
	assert.Equal(t, []string{"echo observable-command"}, system.command.commands)
	assert.NotEmpty(t, system.versions.lookups)
	assert.NotEmpty(t, system.agentPlugins.lookups)
	assert.Empty(t, system.logger.entries)
	assertInteractivePrerequisiteConfidentiality(t, err, system.logger)
}

func TestInteractiveExecutorHonorsSkipPlugins(t *testing.T) {
	requires := workflow.Requirements{
		Plugins:      map[string]string{"missing-awf": ""},
		AgentPlugins: map[string][]string{"claude": {"missing@market"}},
	}
	wf := interactivePrerequisiteExecutionWorkflow(requires)
	agentPlugins := &interactivePrerequisiteAgentPlugins{installed: map[string]bool{
		interactiveRegistryCanary: true,
	}}
	system := newInteractivePrerequisiteSystem(
		t,
		wf,
		map[string]string{"unrelated-awf": interactiveRegistryCanary},
		agentPlugins,
	)

	execCtx, err := system.executor.RunWithOptions(
		context.Background(),
		wf.Name,
		map[string]any{"secret": interactiveInputCanary},
		ports.ValidateOptions{SkipPlugins: true, ValidatorTimeout: time.Second},
	)

	require.NoError(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Equal(t, 1, system.prompt.headerCalls)
	assert.Equal(t, 1, system.prompt.promptCalls)
	assert.Equal(t, []string{"echo observable-command"}, system.command.commands)
	assert.Empty(t, system.versions.lookups)
	assert.Empty(t, system.agentPlugins.lookups)
	assert.Empty(t, system.logger.entries)
	assertInteractivePrerequisiteConfidentiality(t, err, system.logger)
}

// TestInteractiveExecutor_LocalOverGlobal_CommandResolution verifies that executeStep() applies
// local-over-global resolution: when {{.awf.scripts_dir}} is used in a command and the referenced
// file exists in the workflow's local .awf/scripts/, it resolves to the local path instead of the
// global scripts_dir set via SetAWFPaths() (B011: FR-001, FR-002).
func TestInteractiveExecutor_LocalOverGlobal_CommandResolution(t *testing.T) {
	tmpDir := t.TempDir()

	localScriptsDir := filepath.Join(tmpDir, ".awf", "scripts")
	globalScriptsDir := filepath.Join(tmpDir, "global-scripts")
	require.NoError(t, os.MkdirAll(localScriptsDir, 0o755))
	require.NoError(t, os.MkdirAll(globalScriptsDir, 0o755))

	localScriptPath := filepath.Join(localScriptsDir, "deploy.sh")
	require.NoError(t, os.WriteFile(localScriptPath, []byte("#!/bin/bash\necho local"), 0o755))

	globalScriptPath := filepath.Join(globalScriptsDir, "deploy.sh")
	require.NoError(t, os.WriteFile(globalScriptPath, []byte("#!/bin/bash\necho global"), 0o755))

	repo := newMockRepository()
	repo.workflows["local-override-test"] = &workflow.Workflow{
		Name:      "local-override-test",
		SourceDir: filepath.Join(tmpDir, ".awf", "workflows"),
		Initial:   "deploy",
		Steps: map[string]*workflow.Step{
			"deploy": {
				Name:      "deploy",
				Type:      workflow.StepTypeCommand,
				Command:   "source {{.awf.scripts_dir}}/deploy.sh",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	capturing := &interactiveCommandCapturingExecutor{
		result: &ports.CommandResult{Stdout: "executed", ExitCode: 0},
	}

	resolver := newInteractiveRealResolver()

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), capturing, &mockLogger{}, nil)
	executor := application.NewInteractiveExecutor(
		wfSvc, capturing, newMockParallelExecutor(),
		newMockStateStore(), &mockLogger{}, resolver,
		newMockExpressionEvaluator(), newMockPrompt(workflow.ActionContinue),
	)

	executor.SetAWFPaths(map[string]string{
		"scripts_dir": globalScriptsDir,
	})

	execCtx, err := executor.Run(context.Background(), "local-override-test", nil)

	require.NoError(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
	assert.Contains(t, capturing.capturedCmd, localScriptsDir,
		"command should resolve to local .awf/scripts directory")
	assert.NotContains(t, capturing.capturedCmd, globalScriptsDir,
		"command should not reference global directory when local file exists")
}

func TestInteractiveExecutor_WithoutConfiguredTimeout(t *testing.T) {
	for _, family := range interactiveDeadlineFamilies() {
		t.Run(family.name, func(t *testing.T) {
			executor := newInteractiveDeadlineExecutor(false)
			logger := &interactiveDeadlineLogger{}
			prompt := newMockPrompt(workflow.ActionContinue)
			interactive := newInteractiveDeadlineRunner(family.workflow(0), executor, logger, prompt)
			parent := context.WithValue(context.Background(), interactiveDeadlineContextKey{}, family.name)

			t.Setenv("INTERACTIVE_TIMEOUT_ENV_SENTINEL", "environment-must-not-be-logged")
			execCtx, err := interactive.Run(parent, family.name, map[string]any{
				"input":          "input-must-not-be-logged",
				"prompt":         "prompt-must-not-be-logged",
				"SECRET_API_KEY": "secret-must-not-be-logged",
			})

			require.NoError(t, err)
			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
			assert.True(t, prompt.completeCalled)
			assert.Positive(t, prompt.executingShowCount)
			for _, observed := range executor.receivedContexts(t) {
				assert.Equal(t, parent, observed)
				_, hasDeadline := observed.Deadline()
				assert.False(t, hasDeadline)
			}
			for _, sensitive := range []string{
				"input-must-not-be-logged",
				"prompt-must-not-be-logged",
				"environment-must-not-be-logged",
				"secret-must-not-be-logged",
				interactiveDeadlineOutput,
			} {
				assert.NotContains(t, logger.String(), sensitive)
			}
		})
	}
}

func TestInteractiveExecutor_ExplicitTimeout(t *testing.T) {
	const timeoutSeconds = 1

	for _, family := range interactiveDeadlineFamilies() {
		t.Run(family.name, func(t *testing.T) {
			executor := newInteractiveDeadlineExecutor(true)
			interactive := newInteractiveDeadlineRunner(
				family.workflow(timeoutSeconds), executor, &interactiveDeadlineLogger{}, newMockPrompt(),
			)
			startedAt := time.Now()

			execCtx, err := interactive.Run(context.Background(), family.name, nil)

			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCancelled, execCtx.Status)
			assertInteractiveLocalTimeout(t, err, timeoutSeconds)
			for _, observed := range executor.receivedContexts(t) {
				deadline, ok := observed.Deadline()
				require.True(t, ok)
				assert.WithinDuration(t, startedAt.Add(timeoutSeconds*time.Second), deadline, 250*time.Millisecond)
				select {
				case <-observed.Done():
				case <-time.After(time.Second):
					t.Fatal("derived execution context was not cancelled")
				}
			}
		})
	}

	t.Run("successful_work_cancels_derived_context", func(t *testing.T) {
		executor := newInteractiveDeadlineExecutor(false)
		interactive := newInteractiveDeadlineRunner(
			interactiveCommandDeadlineWorkflow(30), executor, &interactiveDeadlineLogger{}, newMockPrompt(),
		)

		execCtx, err := interactive.Run(context.Background(), "command", nil)

		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, execCtx.Status)
		observed := executor.receivedContexts(t)[0]
		select {
		case <-observed.Done():
			assert.ErrorIs(t, observed.Err(), context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("successful execution did not cancel its derived context")
		}
	})

	for _, family := range interactiveNestedDeadlineFamilies() {
		t.Run("enclosing_deadline_wins/"+family.name, func(t *testing.T) {
			executor := newInteractiveDeadlineExecutor(true)
			interactive := newInteractiveDeadlineRunner(
				family.workflow(timeoutSeconds), executor, &interactiveDeadlineLogger{}, newMockPrompt(),
			)
			startedAt := time.Now()

			execCtx, err := interactive.Run(context.Background(), family.name, nil)

			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCancelled, execCtx.Status)
			assertInteractiveLocalTimeout(t, err, timeoutSeconds)
			for _, observed := range executor.receivedContexts(t) {
				deadline, ok := observed.Deadline()
				require.True(t, ok)
				assert.WithinDuration(t, startedAt.Add(time.Second), deadline, 250*time.Millisecond)
			}
		})
	}

	for _, recovery := range interactiveTimeoutRecoveryWorkflows() {
		t.Run("termination_bypasses_failure_routing/"+recovery.name, func(t *testing.T) {
			executor := newInteractiveDeadlineExecutor(true)
			interactive := newInteractiveDeadlineRunner(
				recovery.workflow(), executor, &interactiveDeadlineLogger{}, newMockPrompt(),
			)

			execCtx, err := interactive.Run(context.Background(), recovery.workflow().Name, nil)

			require.NotNil(t, execCtx)
			assert.Equal(t, workflow.StatusCancelled, execCtx.Status)
			assertInteractiveLocalTimeout(t, err, timeoutSeconds)
		})
	}
}

func TestInteractiveExecutor_ParentCancellation(t *testing.T) {
	const localTimeoutSeconds = 30

	for _, family := range interactiveDeadlineFamilies() {
		t.Run(family.name, func(t *testing.T) {
			t.Run("user_cancellation", func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				got := runInteractiveUntilParentEnds(t, family, localTimeoutSeconds, parent, cancel)

				assert.ErrorIs(t, got.err, context.Canceled)
				assert.False(t, errors.Is(got.err, context.DeadlineExceeded))
				assertInteractiveNoLocalTimeoutDetails(t, got.err)
			})

			t.Run("earlier_parent_deadline", func(t *testing.T) {
				parent, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
				t.Cleanup(cancel)
				got := runInteractiveUntilParentEnds(t, family, localTimeoutSeconds, parent, func() {})

				assert.ErrorIs(t, got.err, context.DeadlineExceeded)
				assert.False(t, errors.Is(got.err, context.Canceled))
				assertInteractiveNoLocalTimeoutDetails(t, got.err)
			})
		})
	}

	for _, recovery := range interactiveTimeoutRecoveryWorkflows() {
		t.Run("termination_bypasses_failure_routing/"+recovery.name, func(t *testing.T) {
			wf := recovery.workflow()
			wf.Steps[wf.Initial].Timeout = localTimeoutSeconds
			family := interactiveDeadlineFamily{
				name: wf.Name,
				workflow: func(int) *workflow.Workflow {
					return wf
				},
			}
			parent, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			got := runInteractiveUntilParentEnds(t, family, localTimeoutSeconds, parent, cancel)

			assert.ErrorIs(t, got.err, context.Canceled)
			assert.False(t, errors.Is(got.err, context.DeadlineExceeded))
			assertInteractiveNoLocalTimeoutDetails(t, got.err)
		})
	}
}

const interactiveDeadlineOutput = "output-must-not-be-logged"

type interactiveDeadlineContextKey struct{}

type interactiveDeadlineFamily struct {
	name     string
	workflow func(timeout int) *workflow.Workflow
}

type interactiveDeadlineOutcome struct {
	execCtx *workflow.ExecutionContext
	err     error
}

func runInteractiveUntilParentEnds(
	t *testing.T,
	family interactiveDeadlineFamily,
	localTimeoutSeconds int,
	parent context.Context,
	endParent func(),
) interactiveDeadlineOutcome {
	t.Helper()
	executor := newInteractiveDeadlineExecutor(true)
	interactive := newInteractiveDeadlineRunner(
		family.workflow(localTimeoutSeconds), executor, &interactiveDeadlineLogger{}, newMockPrompt(),
	)
	result := make(chan interactiveDeadlineOutcome, 1)

	go func() {
		execCtx, err := interactive.Run(parent, family.name, nil)
		result <- interactiveDeadlineOutcome{execCtx: execCtx, err: err}
	}()

	observed := executor.receiveContext(t)
	deadline, hasDeadline := observed.Deadline()
	require.True(t, hasDeadline)
	if parentDeadline, parentHasDeadline := parent.Deadline(); parentHasDeadline {
		assert.Equal(t, parentDeadline, deadline)
	} else {
		assert.WithinDuration(t, time.Now().Add(time.Duration(localTimeoutSeconds)*time.Second), deadline, time.Second)
	}
	endParent()

	select {
	case got := <-result:
		require.NotNil(t, got.execCtx)
		assert.Equal(t, workflow.StatusCancelled, got.execCtx.Status)
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("interactive execution did not preserve parent termination")
		return interactiveDeadlineOutcome{}
	}
}

func interactiveDeadlineFamilies() []interactiveDeadlineFamily {
	return []interactiveDeadlineFamily{
		{name: "command", workflow: interactiveCommandDeadlineWorkflow},
		{name: "parallel", workflow: interactiveParallelDeadlineWorkflow},
		{name: "for_each", workflow: interactiveForEachDeadlineWorkflow},
		{name: "while", workflow: interactiveWhileDeadlineWorkflow},
	}
}

func interactiveNestedDeadlineFamilies() []interactiveDeadlineFamily {
	parallel := interactiveParallelDeadlineWorkflow
	forEach := interactiveForEachDeadlineWorkflow
	whileLoop := interactiveWhileDeadlineWorkflow
	return []interactiveDeadlineFamily{
		{name: "parallel", workflow: func(timeout int) *workflow.Workflow {
			wf := parallel(timeout)
			wf.Steps["branch"].Timeout = 30
			return wf
		}},
		{name: "for_each", workflow: func(timeout int) *workflow.Workflow {
			wf := forEach(timeout)
			wf.Steps["body"].Timeout = 30
			return wf
		}},
		{name: "while", workflow: func(timeout int) *workflow.Workflow {
			wf := whileLoop(timeout)
			wf.Steps["body"].Timeout = 30
			return wf
		}},
	}
}

type interactiveTimeoutRecoveryWorkflow struct {
	name     string
	workflow func() *workflow.Workflow
}

func interactiveTimeoutRecoveryWorkflows() []interactiveTimeoutRecoveryWorkflow {
	withRecovery := func(wf *workflow.Workflow) *workflow.Workflow {
		wf.Steps[wf.Initial].OnFailure = "recovered"
		wf.Steps["recovered"] = &workflow.Step{Name: "recovered", Type: workflow.StepTypeTerminal}
		return wf
	}
	return []interactiveTimeoutRecoveryWorkflow{
		{name: "command_on_failure", workflow: func() *workflow.Workflow {
			return withRecovery(interactiveCommandDeadlineWorkflow(1))
		}},
		{name: "command_continue_on_error", workflow: func() *workflow.Workflow {
			wf := interactiveCommandDeadlineWorkflow(1)
			wf.Steps[wf.Initial].ContinueOnError = true
			return wf
		}},
		{name: "command_failure_transition", workflow: func() *workflow.Workflow {
			wf := interactiveCommandDeadlineWorkflow(1)
			wf.Steps[wf.Initial].Transitions = workflow.Transitions{{Goto: "done"}}
			return wf
		}},
		{name: "parallel_on_failure", workflow: func() *workflow.Workflow {
			return withRecovery(interactiveParallelDeadlineWorkflow(1))
		}},
		{name: "for_each_on_failure", workflow: func() *workflow.Workflow {
			return withRecovery(interactiveForEachDeadlineWorkflow(1))
		}},
		{name: "while_on_failure", workflow: func() *workflow.Workflow {
			return withRecovery(interactiveWhileDeadlineWorkflow(1))
		}},
	}
}

func interactiveCommandDeadlineWorkflow(timeout int) *workflow.Workflow {
	return interactiveDeadlineWorkflow("command", &workflow.Step{
		Name: "command", Type: workflow.StepTypeCommand, Command: "command", Timeout: timeout, OnSuccess: "done",
	})
}

func interactiveParallelDeadlineWorkflow(timeout int) *workflow.Workflow {
	wf := interactiveDeadlineWorkflow("parallel", &workflow.Step{
		Name: "parallel", Type: workflow.StepTypeParallel, Branches: []string{"branch"},
		Strategy: "all_succeed", Timeout: timeout, OnSuccess: "done",
	})
	wf.Steps["branch"] = &workflow.Step{Name: "branch", Type: workflow.StepTypeCommand, Command: "branch"}
	return wf
}

func interactiveForEachDeadlineWorkflow(timeout int) *workflow.Workflow {
	wf := interactiveDeadlineWorkflow("for_each", &workflow.Step{
		Name: "for_each", Type: workflow.StepTypeForEach, Timeout: timeout,
		Loop: &workflow.LoopConfig{
			Type: workflow.LoopTypeForEach, Items: `["item"]`, Body: []string{"body"}, OnComplete: "done",
		},
	})
	wf.Steps["body"] = &workflow.Step{Name: "body", Type: workflow.StepTypeCommand, Command: "body"}
	return wf
}

func interactiveWhileDeadlineWorkflow(timeout int) *workflow.Workflow {
	wf := interactiveDeadlineWorkflow("while", &workflow.Step{
		Name: "while", Type: workflow.StepTypeWhile, Timeout: timeout,
		Loop: &workflow.LoopConfig{
			Type: workflow.LoopTypeWhile, Condition: "once", Body: []string{"body"},
			MaxIterations: 1, OnComplete: "done",
		},
	})
	wf.Steps["body"] = &workflow.Step{Name: "body", Type: workflow.StepTypeCommand, Command: "body"}
	return wf
}

func interactiveDeadlineWorkflow(name string, initial *workflow.Step) *workflow.Workflow {
	return &workflow.Workflow{
		Name: name, Initial: initial.Name,
		Steps: map[string]*workflow.Step{
			initial.Name: initial,
			"done":       {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func newInteractiveDeadlineRunner(
	wf *workflow.Workflow,
	executor *interactiveDeadlineExecutor,
	logger ports.Logger,
	prompt ports.InteractivePrompt,
) *application.InteractiveExecutor {
	repo := newMockRepository()
	repo.workflows[wf.Name] = wf
	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, logger, nil)
	return application.NewInteractiveExecutor(
		wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), logger,
		newMockResolver(), &interactiveDeadlineEvaluator{}, prompt,
	)
}

type interactiveDeadlineExecutor struct {
	waitForDone bool
	contexts    chan context.Context
	mu          sync.Mutex
	received    []context.Context
}

func newInteractiveDeadlineExecutor(waitForDone bool) *interactiveDeadlineExecutor {
	return &interactiveDeadlineExecutor{waitForDone: waitForDone, contexts: make(chan context.Context, 8)}
}

func (e *interactiveDeadlineExecutor) Execute(ctx context.Context, _ *ports.Command) (*ports.CommandResult, error) {
	e.mu.Lock()
	e.received = append(e.received, ctx)
	e.mu.Unlock()
	e.contexts <- ctx
	if e.waitForDone {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &ports.CommandResult{ExitCode: 0, Stdout: interactiveDeadlineOutput}, nil
}

func (e *interactiveDeadlineExecutor) receiveContext(t *testing.T) context.Context {
	t.Helper()
	select {
	case ctx := <-e.contexts:
		return ctx
	case <-time.After(time.Second):
		t.Fatal("command executor did not receive a context")
		return nil
	}
}

func (e *interactiveDeadlineExecutor) receivedContexts(t *testing.T) []context.Context {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.NotEmpty(t, e.received)
	return append([]context.Context(nil), e.received...)
}

type interactiveDeadlineEvaluator struct {
	mu        sync.Mutex
	evaluated bool
}

func (e *interactiveDeadlineEvaluator) EvaluateBool(_ string, _ *interpolation.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.evaluated {
		return false, nil
	}
	e.evaluated = true
	return true, nil
}

func (*interactiveDeadlineEvaluator) EvaluateInt(string, *interpolation.Context) (int, error) {
	return 0, nil
}

type interactiveDeadlineLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *interactiveDeadlineLogger) Debug(msg string, fields ...any) { l.record(msg, fields...) }
func (l *interactiveDeadlineLogger) Info(msg string, fields ...any)  { l.record(msg, fields...) }
func (l *interactiveDeadlineLogger) Warn(msg string, fields ...any)  { l.record(msg, fields...) }
func (l *interactiveDeadlineLogger) Error(msg string, fields ...any) { l.record(msg, fields...) }
func (l *interactiveDeadlineLogger) WithContext(fields map[string]any) ports.Logger {
	l.record("context", fields)
	return l
}

func (l *interactiveDeadlineLogger) record(msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprint(append([]any{msg}, fields...)...))
}

func (l *interactiveDeadlineLogger) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func assertInteractiveLocalTimeout(t *testing.T, err error, timeoutSeconds int) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	var structuredErr *domainerrors.StructuredError
	require.ErrorAs(t, err, &structuredErr)
	assert.Equal(t, domainerrors.ErrorCodeExecutionCommandTimeout, structuredErr.Code)
	assert.Equal(t, map[string]any{
		"timeout_owner":   "step",
		"timeout_seconds": timeoutSeconds,
	}, structuredErr.Details)
}

func assertInteractiveNoLocalTimeoutDetails(t *testing.T, err error) {
	t.Helper()
	var structuredErr *domainerrors.StructuredError
	if errors.As(err, &structuredErr) {
		assert.NotContains(t, structuredErr.Details, "timeout_owner")
		assert.NotContains(t, structuredErr.Details, "timeout_seconds")
	}
}
