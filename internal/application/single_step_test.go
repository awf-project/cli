package application_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteSingleStep_Success(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["test"] = &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := newMockExecutor()
	executor.results["echo hello"] = &ports.CommandResult{Stdout: "hello\n", ExitCode: 0}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	result, err := execSvc.ExecuteSingleStep(context.Background(), "test", "start", nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "start", result.StepName)
	assert.Equal(t, "hello\n", result.Output)
	assert.Equal(t, 0, result.ExitCode)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
}

func TestExecuteSingleStepRejectsMissingRequiredPluginBeforeExecution(t *testing.T) {
	registryFailure := errors.New("agent plugin registry unavailable")
	tests := []struct {
		name         string
		requires     workflow.Requirements
		versions     map[string]string
		installed    map[string]bool
		registryErr  error
		wantPaths    []string
		wantNames    []string
		wantStepName string
	}{
		{
			name: "one missing plugin among available requirements",
			requires: workflow.Requirements{
				Plugins: map[string]string{"available-awf": ">=1.0.0", "missing-awf": ""},
			},
			versions:     map[string]string{"available-awf": "1.2.0"},
			wantPaths:    []string{"requires.plugins.missing-awf"},
			wantNames:    []string{"missing-awf"},
			wantStepName: "step-that-does-not-exist",
		},
		{
			name: "multiple missing plugins",
			requires: workflow.Requirements{
				Plugins: map[string]string{"first-awf": "", "second-awf": ""},
				AgentPlugins: map[string][]string{
					"claude": {"first@market", "second@market"},
				},
			},
			wantPaths: []string{
				"requires.plugins.first-awf",
				"requires.plugins.second-awf",
				"requires.agent_plugins.claude",
				"requires.agent_plugins.claude",
			},
			wantNames:    []string{"first-awf", "second-awf", "first@market", "second@market"},
			wantStepName: "run",
		},
		{
			name: "unreadable agent plugin registry",
			requires: workflow.Requirements{
				Plugins:      map[string]string{"available-awf": ""},
				AgentPlugins: map[string][]string{"claude": {"required@market"}},
			},
			versions:     map[string]string{"available-awf": "1.2.0"},
			registryErr:  registryFailure,
			wantPaths:    []string{"requires.agent_plugins.claude"},
			wantNames:    []string{"claude", registryFailure.Error()},
			wantStepName: "run",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const (
				inputCanary           = "INPUT_SECRET_CANARY_7de1"
				mockCanary            = "MOCK_TOKEN_CANARY_20c4"
				versionCanary         = "INSTALLED_VERSION_CANARY_4b9a"
				registryCanary        = "UNRELATED_REGISTRY_CONFIG_CANARY_951f"
				loggerCanary          = "LOGGER_CAPTURE_CANARY_a28d"
				resolvedCommandCanary = "RESOLVED_COMMAND_CANARY_618c"
			)

			repo := newMockRepository()
			repo.workflows["requires-plugins"] = singleStepRequirementWorkflow(tt.requires, resolvedCommandCanary)
			repo.workflows["requires-plugins"].Steps["run"].TemplateRef = &workflow.WorkflowTemplateRef{
				TemplateName: "must-not-expand-before-preflight",
			}
			repo.workflows["requires-plugins"].Steps["run"].Hooks = workflow.StepHooks{
				Pre:  workflow.Hook{{Command: "echo pre-hook"}},
				Post: workflow.Hook{{Command: "echo post-hook"}},
			}
			executor := &singleStepRecordingExecutor{}
			logger := &singleStepRecordingLogger{trap: loggerCanary}
			resolver := &singleStepRecordingResolver{}
			versions := &singleStepPluginVersions{versions: map[string]string{
				"unrelated-canary-plugin": versionCanary,
			}}
			for name, version := range tt.versions {
				versions.versions[name] = version
			}
			agentPlugins := &singleStepAgentPlugins{
				installed: map[string]bool{"unrelated@private": true, registryCanary: true},
				err:       tt.registryErr,
			}
			for plugin, installed := range tt.installed {
				agentPlugins.installed[plugin] = installed
			}
			templateRepo := &mockTemplateRepository{getError: errors.New("template expansion must not run")}

			wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, logger, nil)
			wfSvc.SetPluginVersionLookup(versions)
			wfSvc.SetAgentPluginRegistry(agentPlugins)
			execSvc := application.NewExecutionService(
				wfSvc,
				executor,
				newMockParallelExecutor(),
				newMockStateStore(),
				logger,
				resolver,
				nil,
			)
			execSvc.SetTemplateService(application.NewTemplateService(templateRepo, logger))

			result, err := execSvc.ExecuteSingleStepWithOptions(
				context.Background(),
				"requires-plugins",
				tt.wantStepName,
				map[string]any{"secret": inputCanary},
				map[string]string{"states.previous.output": mockCanary},
				ports.ValidateOptions{},
			)

			require.Error(t, err)
			assert.Nil(t, result)
			validationErrors := collectSingleStepValidationErrors(err)
			require.Len(t, validationErrors, len(tt.wantPaths))
			paths := make([]string, 0, len(validationErrors))
			for _, validationErr := range validationErrors {
				assert.Equal(t, workflow.ValidationLevelError, validationErr.Level)
				assert.Equal(t, workflow.ErrRequirementNotMet, validationErr.Code)
				paths = append(paths, validationErr.Path)
			}
			assert.Equal(t, tt.wantPaths, paths)
			for _, name := range tt.wantNames {
				assert.Contains(t, err.Error(), name)
			}
			assert.Empty(t, executor.commands)
			assert.Empty(t, resolver.templates)
			assert.Zero(t, templateRepo.getCalls)
			assert.Empty(t, logger.entries)

			diagnostics := err.Error() + strings.Join(logger.entries, "\n")
			for _, canary := range []string{
				inputCanary,
				mockCanary,
				versionCanary,
				registryCanary,
				loggerCanary,
				resolvedCommandCanary,
			} {
				assert.NotContains(t, diagnostics, canary)
			}
		})
	}
}

func TestExecuteSingleStepExecutesWhenRequiredPluginsAreAvailable(t *testing.T) {
	requires := workflow.Requirements{
		Plugins:      map[string]string{"available-awf": ">=1.0.0"},
		AgentPlugins: map[string][]string{"claude": {"available@market"}},
	}
	repo := newMockRepository()
	repo.workflows["available-plugins"] = singleStepRequirementWorkflow(requires, "echo available")
	executor := &singleStepRecordingExecutor{}
	versions := &singleStepPluginVersions{versions: map[string]string{"available-awf": "1.2.0"}}
	agentPlugins := &singleStepAgentPlugins{installed: map[string]bool{"available@market": true}}
	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	wfSvc.SetPluginVersionLookup(versions)
	wfSvc.SetAgentPluginRegistry(agentPlugins)
	execSvc := application.NewExecutionService(
		wfSvc,
		executor,
		newMockParallelExecutor(),
		newMockStateStore(),
		&mockLogger{},
		newMockResolver(),
		nil,
	)

	result, err := execSvc.ExecuteSingleStepWithOptions(
		context.Background(), "available-plugins", "run", nil, nil, ports.ValidateOptions{},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Equal(t, []string{"echo available"}, executor.commands)
	assert.Equal(t, []string{"available-awf"}, versions.lookups)
	assert.Equal(t, []string{"claude/available@market"}, agentPlugins.installedLookups)
}

func TestExecuteSingleStepHonorsSkipPlugins(t *testing.T) {
	requires := workflow.Requirements{
		Plugins:      map[string]string{"missing-awf": ""},
		AgentPlugins: map[string][]string{"claude": {"missing@market"}},
	}
	repo := newMockRepository()
	repo.workflows["skip-plugins"] = singleStepRequirementWorkflow(requires, "echo skipped checks")
	executor := &singleStepRecordingExecutor{}
	versions := &singleStepPluginVersions{versions: map[string]string{}}
	agentPlugins := &singleStepAgentPlugins{installed: map[string]bool{}}
	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	wfSvc.SetPluginVersionLookup(versions)
	wfSvc.SetAgentPluginRegistry(agentPlugins)
	execSvc := application.NewExecutionService(
		wfSvc,
		executor,
		newMockParallelExecutor(),
		newMockStateStore(),
		&mockLogger{},
		newMockResolver(),
		nil,
	)

	result, err := execSvc.ExecuteSingleStepWithOptions(
		context.Background(),
		"skip-plugins",
		"run",
		nil,
		nil,
		ports.ValidateOptions{SkipPlugins: true},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Equal(t, []string{"echo skipped checks"}, executor.commands)
	assert.Empty(t, versions.lookups)
	assert.Empty(t, agentPlugins.supportsLookups)
	assert.Empty(t, agentPlugins.installedLookups)
}

func TestExecuteSingleStepPackLoadErrorsAndPrerequisites(t *testing.T) {
	const identifier = "utils/child"
	packFailure := errors.New("pack is unreadable")
	for _, tt := range []struct {
		name      string
		loaderErr error
		fallback  bool
	}{
		{name: "loader error prevents repository fallback", loaderErr: packFailure},
		{name: "pack workflow requires plugin"},
		{name: "repository fallback requires plugin", fallback: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wf := singleStepRequirementWorkflow(workflow.Requirements{
				Plugins: map[string]string{"missing": ""},
			}, "echo child")
			repo := newMockRepository()
			if tt.fallback || tt.loaderErr != nil {
				repo.workflows[identifier] = wf
			}
			command := &singleStepRecordingExecutor{}
			store := newMockStateStore()
			logger := &mockLogger{}
			wfSvc := application.NewWorkflowService(repo, store, command, logger, nil)
			versions := &singleStepPluginVersions{}
			wfSvc.SetPluginVersionLookup(versions)
			svc := application.NewExecutionService(wfSvc, command, newMockParallelExecutor(), store, logger, newMockResolver(), nil)
			if !tt.fallback {
				svc.SetPackWorkflowLoader(func(_ context.Context, pack, name string) (*workflow.Workflow, string, error) {
					assert.Equal(t, "utils", pack)
					assert.Equal(t, "child", name)
					if tt.loaderErr != nil {
						return nil, "", tt.loaderErr
					}
					return wf, "", nil
				})
			}

			result, err := svc.ExecuteSingleStepWithOptions(context.Background(), identifier, "run", nil, nil, ports.ValidateOptions{})

			assert.Nil(t, result)
			assert.Empty(t, command.commands)
			if tt.loaderErr != nil {
				require.ErrorIs(t, err, tt.loaderErr)
				assert.Empty(t, versions.lookups)
				return
			}
			var validationErr workflow.ValidationError
			require.ErrorAs(t, err, &validationErr)
			assert.Equal(t, workflow.ErrRequirementNotMet, validationErr.Code)
			assert.Equal(t, "requires.plugins.missing", validationErr.Path)
		})
	}
}

func TestExecuteSingleStepReportsCommandInterpolationFailureWhenSkippingPlugins(t *testing.T) {
	wf := singleStepRequirementWorkflow(workflow.Requirements{Plugins: map[string]string{"missing": ""}}, "echo {{")
	repo := newMockRepository()
	repo.workflows[wf.Name] = wf
	command := &singleStepRecordingExecutor{}
	store := newMockStateStore()
	logger := &mockLogger{}
	wfSvc := application.NewWorkflowService(repo, store, command, logger, nil)
	svc := application.NewExecutionService(wfSvc, command, newMockParallelExecutor(), store, logger, newRealResolver(), nil)

	result, err := svc.ExecuteSingleStepWithOptions(context.Background(), wf.Name, wf.Initial, nil, nil, ports.ValidateOptions{SkipPlugins: true})

	var parseErr *interpolation.ParseError
	require.ErrorAs(t, err, &parseErr)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusFailed, result.Status)
	assert.Equal(t, err.Error(), result.Error)
	assert.False(t, result.CompletedAt.IsZero())
	assert.Empty(t, command.commands)
}

func singleStepRequirementWorkflow(requires workflow.Requirements, command string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:     "requires-plugins",
		Initial:  "run",
		Requires: requires,
		Steps: map[string]*workflow.Step{
			"run": {
				Name:      "run",
				Type:      workflow.StepTypeCommand,
				Command:   command,
				OnSuccess: "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func collectSingleStepValidationErrors(err error) []workflow.ValidationError {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var validationErrors []workflow.ValidationError
		for _, child := range joined.Unwrap() {
			validationErrors = append(validationErrors, collectSingleStepValidationErrors(child)...)
		}
		return validationErrors
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return collectSingleStepValidationErrors(wrapped.Unwrap())
	}
	var validationErr workflow.ValidationError
	if errors.As(err, &validationErr) {
		return []workflow.ValidationError{validationErr}
	}
	return nil
}

type singleStepPluginVersions struct {
	versions map[string]string
	lookups  []string
}

func (v *singleStepPluginVersions) EnabledPluginVersion(name string) (string, bool) {
	v.lookups = append(v.lookups, name)
	version, ok := v.versions[name]
	return version, ok
}

type singleStepAgentPlugins struct {
	installed        map[string]bool
	err              error
	supportsLookups  []string
	installedLookups []string
}

func (p *singleStepAgentPlugins) Supports(provider string) bool {
	p.supportsLookups = append(p.supportsLookups, provider)
	return provider == "claude"
}

func (p *singleStepAgentPlugins) Installed(_ context.Context, provider, plugin string) (bool, error) {
	p.installedLookups = append(p.installedLookups, provider+"/"+plugin)
	return p.installed[plugin], p.err
}

type singleStepRecordingExecutor struct {
	commands []string
}

func (e *singleStepRecordingExecutor) Execute(_ context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	e.commands = append(e.commands, cmd.Program)
	return &ports.CommandResult{Stdout: "ok\n", ExitCode: 0}, nil
}

type singleStepRecordingResolver struct {
	templates []string
}

func (r *singleStepRecordingResolver) Resolve(template string, _ *interpolation.Context) (string, error) {
	r.templates = append(r.templates, template)
	return template, nil
}

type singleStepRecordingLogger struct {
	trap    string
	entries []string
}

func (l *singleStepRecordingLogger) record(level, msg string, fields ...any) {
	l.entries = append(l.entries, l.trap+" "+level+" "+msg+" "+fmt.Sprint(fields...))
}

func (l *singleStepRecordingLogger) Debug(msg string, fields ...any) {
	l.record("debug", msg, fields...)
}

func (l *singleStepRecordingLogger) Info(msg string, fields ...any) {
	l.record("info", msg, fields...)
}

func (l *singleStepRecordingLogger) Warn(msg string, fields ...any) {
	l.record("warn", msg, fields...)
}

func (l *singleStepRecordingLogger) Error(msg string, fields ...any) {
	l.record("error", msg, fields...)
}

func (l *singleStepRecordingLogger) WithContext(map[string]any) ports.Logger {
	return l
}

func TestExecuteSingleStep_StepNotFound(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["test"] = &workflow.Workflow{
		Name:    "test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo hello",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, newMockExecutor(), newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	_, err := execSvc.ExecuteSingleStep(context.Background(), "test", "nonexistent", nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestExecuteSingleStep_WorkflowNotFound(t *testing.T) {
	wfSvc := application.NewWorkflowService(newMockRepository(), newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, newMockExecutor(), newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	_, err := execSvc.ExecuteSingleStep(context.Background(), "nonexistent", "step", nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestExecuteSingleStep_WithInputs(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["input-test"] = &workflow.Workflow{
		Name:    "input-test",
		Initial: "process",
		Inputs:  []workflow.Input{{Name: "data", Type: "string"}},
		Steps: map[string]*workflow.Step{
			"process": {
				Name:      "process",
				Type:      workflow.StepTypeCommand,
				Command:   "echo {{inputs.data}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := newMockExecutor()
	executor.results["echo test-value"] = &ports.CommandResult{Stdout: "test-value\n", ExitCode: 0}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	// Use a resolver that actually interpolates
	resolver := &interpolatingMockResolver{
		mapping: map[string]string{
			"echo {{inputs.data}}": "echo test-value",
		},
	}
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

	inputs := map[string]any{"data": "test-value"}
	result, err := execSvc.ExecuteSingleStep(context.Background(), "input-test", "process", inputs, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "test-value\n", result.Output)
}

func TestExecuteSingleStep_WithMocks(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["mock-test"] = &workflow.Workflow{
		Name:    "mock-test",
		Initial: "fetch",
		Steps: map[string]*workflow.Step{
			"fetch": {
				Name:      "fetch",
				Type:      workflow.StepTypeCommand,
				Command:   "curl http://api",
				OnSuccess: "process",
			},
			"process": {
				Name:      "process",
				Type:      workflow.StepTypeCommand,
				Command:   "echo {{states.fetch.output}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := newMockExecutor()
	executor.results["echo mocked-data"] = &ports.CommandResult{Stdout: "mocked-data\n", ExitCode: 0}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	// Use a resolver that interpolates the mocked state
	resolver := &interpolatingMockResolver{
		mapping: map[string]string{
			"echo {{states.fetch.output}}": "echo mocked-data",
		},
	}
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

	// Mock the output of the "fetch" step
	mocks := map[string]string{
		"states.fetch.output": "mocked-data",
	}

	result, err := execSvc.ExecuteSingleStep(context.Background(), "mock-test", "process", nil, mocks)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "mocked-data\n", result.Output)
}

func TestExecuteSingleStep_ExecutesHooks(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["hook-test"] = &workflow.Workflow{
		Name:    "hook-test",
		Initial: "start",
		Steps: map[string]*workflow.Step{
			"start": {
				Name:      "start",
				Type:      workflow.StepTypeCommand,
				Command:   "echo main",
				OnSuccess: "done",
				Hooks: workflow.StepHooks{
					Pre:  workflow.Hook{{Command: "echo pre-hook"}},
					Post: workflow.Hook{{Command: "echo post-hook"}},
				},
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := &hookTrackingExecutor{
		executedCommands: []string{},
	}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	_, err := execSvc.ExecuteSingleStep(context.Background(), "hook-test", "start", nil, nil)

	require.NoError(t, err)
	// Verify hooks were executed
	assert.Contains(t, executor.executedCommands, "echo pre-hook")
	assert.Contains(t, executor.executedCommands, "echo post-hook")
}

func TestExecuteSingleStep_TerminalStepError(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["terminal-test"] = &workflow.Workflow{
		Name:    "terminal-test",
		Initial: "done",
		Steps: map[string]*workflow.Step{
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, newMockExecutor(), newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	_, err := execSvc.ExecuteSingleStep(context.Background(), "terminal-test", "done", nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "terminal")
}

func TestExecuteSingleStep_CommandFails(t *testing.T) {
	repo := newMockRepository()
	repo.workflows["fail-test"] = &workflow.Workflow{
		Name:    "fail-test",
		Initial: "fail",
		Steps: map[string]*workflow.Step{
			"fail": {
				Name:      "fail",
				Type:      workflow.StepTypeCommand,
				Command:   "exit 1",
				OnSuccess: "done",
				OnFailure: "error",
			},
			"done":  {Name: "done", Type: workflow.StepTypeTerminal},
			"error": {Name: "error", Type: workflow.StepTypeTerminal},
		},
	}

	executor := newMockExecutor()
	executor.results["exit 1"] = &ports.CommandResult{ExitCode: 1, Stderr: "command failed"}

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

	result, err := execSvc.ExecuteSingleStep(context.Background(), "fail-test", "fail", nil, nil)

	// Single step execution returns result even on failure (no state machine transition)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 1, result.ExitCode)
	assert.Equal(t, workflow.StatusFailed, result.Status)
	assert.Equal(t, "command failed", result.Stderr)
}

// hookTrackingExecutor records all executed commands
type hookTrackingExecutor struct {
	executedCommands []string
}

func (h *hookTrackingExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	h.executedCommands = append(h.executedCommands, cmd.Program)
	return &ports.CommandResult{ExitCode: 0, Stdout: "ok"}, nil
}

// interpolatingMockResolver resolves templates based on a predefined mapping
type interpolatingMockResolver struct {
	mapping map[string]string
}

func (r *interpolatingMockResolver) Resolve(template string, ctx *interpolation.Context) (string, error) {
	if resolved, ok := r.mapping[template]; ok {
		return resolved, nil
	}
	return template, nil
}

// Feature: C054 - Increase Application Layer Test Coverage
// Component: T008 - Extend ExecuteSingleStep tests
//
// These tests target uncovered paths in ExecuteSingleStep to increase coverage
// from 62.3% to 80%+. Focus areas:
// - Template service expansion errors (lines 46-48)
// - Dir interpolation (success and error paths, lines 94-103)
// - Step timeout enforcement (lines 72-76)
//
// Tests follow existing manual mock wiring pattern (pre-C012) to maintain
// consistency with existing tests in this file. New tests are additive only.

func TestExecuteSingleStep_TemplateExpansionError(t *testing.T) {
	tests := []struct {
		name          string
		workflow      *workflow.Workflow
		expectedError string
	}{
		{
			name: "template service returns expansion error",
			workflow: &workflow.Workflow{
				Name:    "template-error-test",
				Initial: "start",
				Steps: map[string]*workflow.Step{
					"start": {
						Name:      "start",
						Type:      workflow.StepTypeCommand,
						Command:   "echo test",
						OnSuccess: "done",
					},
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			},
			expectedError: "expand templates: load template failing-template: template not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockRepository()

			// Add template reference to trigger template expansion
			wfWithTemplate := *tt.workflow
			wfWithTemplate.Steps["start"].TemplateRef = &workflow.WorkflowTemplateRef{
				TemplateName: "failing-template",
			}
			repo.workflows[tt.workflow.Name] = &wfWithTemplate

			// Create template service with failing template repository
			templateRepo := &mockTemplateRepository{
				getError: errors.New("template not found"),
			}
			templateSvc := application.NewTemplateService(templateRepo, &mockLogger{})

			wfSvc := application.NewWorkflowService(repo, newMockStateStore(), newMockExecutor(), &mockLogger{}, nil)
			execSvc := application.NewExecutionService(wfSvc, newMockExecutor(), newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)
			execSvc.SetTemplateService(templateSvc)

			result, err := execSvc.ExecuteSingleStep(context.Background(), tt.workflow.Name, "start", nil, nil)

			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.expectedError)
		})
	}
}

func TestExecuteSingleStep_DirInterpolation(t *testing.T) {
	tests := []struct {
		name           string
		workdir        string
		expectedDir    string
		commandMapping map[string]string
	}{
		{
			name:        "dir interpolated from input",
			workdir:     "/tmp/workspace",
			expectedDir: "/tmp/workspace",
			commandMapping: map[string]string{
				"pwd": "pwd",
			},
		},
		{
			name:        "dir interpolated with nested path",
			workdir:     "/home/user/project",
			expectedDir: "/home/user/project",
			commandMapping: map[string]string{
				"ls -la": "ls -la",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockRepository()
			repo.workflows["dir-test"] = &workflow.Workflow{
				Name:    "dir-test",
				Initial: "work",
				Inputs:  []workflow.Input{{Name: "workdir", Type: "string"}},
				Steps: map[string]*workflow.Step{
					"work": {
						Name:      "work",
						Type:      workflow.StepTypeCommand,
						Command:   "pwd",
						Dir:       "{{inputs.workdir}}",
						OnSuccess: "done",
					},
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			executor := &dirCapturingExecutor{
				capturedDir: "",
				result:      &ports.CommandResult{Stdout: tt.expectedDir + "\n", ExitCode: 0},
			}

			// Resolver that handles Dir interpolation
			resolver := &interpolatingMockResolver{
				mapping: map[string]string{
					"{{inputs.workdir}}": tt.expectedDir,
					"pwd":                "pwd",
				},
			}

			wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
			execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

			inputs := map[string]any{"workdir": tt.workdir}
			result, err := execSvc.ExecuteSingleStep(context.Background(), "dir-test", "work", inputs, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, workflow.StatusCompleted, result.Status)
			assert.Equal(t, tt.expectedDir, executor.capturedDir, "command should be executed in interpolated directory")
		})
	}
}

func TestExecuteSingleStep_DirInterpolationError(t *testing.T) {
	tests := []struct {
		name          string
		dir           string
		resolverError error
		expectedError string
	}{
		{
			name:          "dir interpolation fails with invalid template",
			dir:           "{{inputs.missing}}",
			resolverError: errors.New("undefined variable: inputs.missing"),
			expectedError: "interpolate dir:",
		},
		{
			name:          "dir interpolation fails with malformed template",
			dir:           "{{invalid",
			resolverError: errors.New("unclosed template"),
			expectedError: "interpolate dir:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockRepository()
			repo.workflows["dir-error-test"] = &workflow.Workflow{
				Name:    "dir-error-test",
				Initial: "work",
				Steps: map[string]*workflow.Step{
					"work": {
						Name:      "work",
						Type:      workflow.StepTypeCommand,
						Command:   "pwd",
						Dir:       tt.dir,
						OnSuccess: "done",
					},
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			// Resolver that returns error for dir, but succeeds for command
			resolver := &selectiveErrorResolver{
				commandMapping: map[string]string{
					"pwd": "pwd",
				},
				dirError: tt.resolverError,
			}

			executor := newMockExecutor()
			wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
			execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

			result, err := execSvc.ExecuteSingleStep(context.Background(), "dir-error-test", "work", nil, nil)

			require.Error(t, err)
			require.NotNil(t, result, "result should be returned even on error")
			assert.Contains(t, err.Error(), tt.expectedError)
			assert.Equal(t, workflow.StatusFailed, result.Status)
			assert.Contains(t, result.Error, "interpolate dir:")
		})
	}
}

func TestExecuteSingleStep_StepTimeout(t *testing.T) {
	tests := []struct {
		name           string
		timeout        int
		executorDelay  time.Duration
		expectTimeout  bool
		expectedStatus workflow.ExecutionStatus
	}{
		{
			name:           "command completes within timeout",
			timeout:        2,
			executorDelay:  100 * time.Millisecond,
			expectTimeout:  false,
			expectedStatus: workflow.StatusCompleted,
		},
		{
			name:           "command exceeds timeout",
			timeout:        1,
			executorDelay:  2 * time.Second,
			expectTimeout:  true,
			expectedStatus: workflow.StatusFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockRepository()
			repo.workflows["timeout-test"] = &workflow.Workflow{
				Name:    "timeout-test",
				Initial: "slow",
				Steps: map[string]*workflow.Step{
					"slow": {
						Name:      "slow",
						Type:      workflow.StepTypeCommand,
						Command:   "sleep 10",
						Timeout:   tt.timeout,
						OnSuccess: "done",
					},
					"done": {
						Name: "done",
						Type: workflow.StepTypeTerminal,
					},
				},
			}

			// Executor that simulates delay
			executor := &delayedExecutor{
				delay: tt.executorDelay,
			}

			wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
			execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, newMockResolver(), nil)

			result, err := execSvc.ExecuteSingleStep(context.Background(), "timeout-test", "slow", nil, nil)

			if tt.expectTimeout {
				// Timeout results in failed status with context deadline error
				require.NoError(t, err, "ExecuteSingleStep returns result, not error")
				require.NotNil(t, result)
				assert.Equal(t, tt.expectedStatus, result.Status)
				assert.Contains(t, result.Error, "context deadline exceeded")
			} else {
				// Success case
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, tt.expectedStatus, result.Status)
			}
		})
	}
}

// dirCapturingExecutor captures the Dir field from Command to verify interpolation
type dirCapturingExecutor struct {
	capturedDir string
	result      *ports.CommandResult
}

func (d *dirCapturingExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	d.capturedDir = cmd.Dir
	return d.result, nil
}

// selectiveErrorResolver returns error for dir interpolation but succeeds for commands
type selectiveErrorResolver struct {
	commandMapping map[string]string
	dirError       error
}

func (s *selectiveErrorResolver) Resolve(template string, ctx *interpolation.Context) (string, error) {
	// Check if this is a dir template (contains inputs.workdir or similar patterns)
	if s.dirError != nil && (strings.Contains(template, "{{inputs.") || strings.Contains(template, "{{invalid")) {
		return "", s.dirError
	}

	// Otherwise resolve normally using mapping
	if resolved, ok := s.commandMapping[template]; ok {
		return resolved, nil
	}
	return template, nil
}

// delayedExecutor simulates command execution delay for timeout testing
type delayedExecutor struct {
	delay time.Duration
}

func (d *delayedExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	select {
	case <-time.After(d.delay):
		return &ports.CommandResult{Stdout: "completed", ExitCode: 0}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// mockTemplateRepository is a failing template repository for testing template expansion errors
type mockTemplateRepository struct {
	getError error
	getCalls int
}

func (m *mockTemplateRepository) GetTemplate(ctx context.Context, name string) (*workflow.Template, error) {
	m.getCalls++
	return nil, m.getError
}

func (m *mockTemplateRepository) ListTemplates(ctx context.Context) ([]string, error) {
	return nil, nil
}

func (m *mockTemplateRepository) Exists(ctx context.Context, name string) bool {
	return false
}

// TestExecuteSingleStep_LocalOverGlobal_CommandResolution tests that {{.awf.scripts_dir}} in command
// field resolves to local .awf/scripts/ when file exists locally (B011: FR-001, FR-002).
func TestExecuteSingleStep_LocalOverGlobal_CommandResolution(t *testing.T) {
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

	executor := &commandCapturingExecutor{
		capturedCmd: "",
		result:      &ports.CommandResult{Stdout: "executed", ExitCode: 0},
	}

	resolver := newRealResolver()

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

	execSvc.SetAWFPaths(map[string]string{
		"scripts_dir": globalScriptsDir,
	})

	result, err := execSvc.ExecuteSingleStep(context.Background(), "local-override-test", "deploy", nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Contains(t, executor.capturedCmd, localScriptsDir, "command should resolve to local .awf/scripts directory")
	assert.NotContains(t, executor.capturedCmd, globalScriptsDir, "command should not contain global directory path")
}

// TestExecuteSingleStep_LocalOverGlobal_DirResolution tests that {{.awf.prompts_dir}} in dir field
// resolves to local .awf/prompts/ when directory exists locally.
func TestExecuteSingleStep_LocalOverGlobal_DirResolution(t *testing.T) {
	tmpDir := t.TempDir()

	localPromptsDir := filepath.Join(tmpDir, ".awf", "prompts")
	globalPromptsDir := filepath.Join(tmpDir, "global-prompts")
	require.NoError(t, os.MkdirAll(localPromptsDir, 0o755))
	require.NoError(t, os.MkdirAll(globalPromptsDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(localPromptsDir, "template.md"), []byte("local template"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(globalPromptsDir, "template.md"), []byte("global template"), 0o644))

	repo := newMockRepository()
	repo.workflows["dir-override-test"] = &workflow.Workflow{
		Name:      "dir-override-test",
		SourceDir: filepath.Join(tmpDir, ".awf", "workflows"),
		Initial:   "process",
		Steps: map[string]*workflow.Step{
			"process": {
				Name:      "process",
				Type:      workflow.StepTypeCommand,
				Command:   "ls -la",
				Dir:       "{{.awf.prompts_dir}}",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := &dirCapturingExecutor{
		capturedDir: "",
		result:      &ports.CommandResult{Stdout: "ok", ExitCode: 0},
	}

	resolver := newRealResolver()

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

	execSvc.SetAWFPaths(map[string]string{
		"prompts_dir": globalPromptsDir,
	})

	result, err := execSvc.ExecuteSingleStep(context.Background(), "dir-override-test", "process", nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Equal(t, localPromptsDir, executor.capturedDir, "dir field should resolve to local .awf/prompts directory")
}

// TestExecuteSingleStep_LocalOverGlobal_GlobalFallback tests that {{.awf.scripts_dir}} falls back
// to global path when no local file exists.
func TestExecuteSingleStep_LocalOverGlobal_GlobalFallback(t *testing.T) {
	tmpDir := t.TempDir()

	localScriptsDir := filepath.Join(tmpDir, ".awf", "scripts")
	globalScriptsDir := filepath.Join(tmpDir, "global-scripts")
	require.NoError(t, os.MkdirAll(localScriptsDir, 0o755))
	require.NoError(t, os.MkdirAll(globalScriptsDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(globalScriptsDir, "missing.sh"), []byte("global only"), 0o755))

	repo := newMockRepository()
	repo.workflows["fallback-test"] = &workflow.Workflow{
		Name:      "fallback-test",
		SourceDir: filepath.Join(tmpDir, ".awf", "workflows"),
		Initial:   "run",
		Steps: map[string]*workflow.Step{
			"run": {
				Name:      "run",
				Type:      workflow.StepTypeCommand,
				Command:   "bash {{.awf.scripts_dir}}/missing.sh",
				OnSuccess: "done",
			},
			"done": {
				Name: "done",
				Type: workflow.StepTypeTerminal,
			},
		},
	}

	executor := &commandCapturingExecutor{
		capturedCmd: "",
		result:      &ports.CommandResult{Stdout: "completed", ExitCode: 0},
	}

	resolver := newRealResolver()

	wfSvc := application.NewWorkflowService(repo, newMockStateStore(), executor, &mockLogger{}, nil)
	execSvc := application.NewExecutionService(wfSvc, executor, newMockParallelExecutor(), newMockStateStore(), &mockLogger{}, resolver, nil)

	execSvc.SetAWFPaths(map[string]string{
		"scripts_dir": globalScriptsDir,
	})

	result, err := execSvc.ExecuteSingleStep(context.Background(), "fallback-test", "run", nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, workflow.StatusCompleted, result.Status)
	assert.Contains(t, executor.capturedCmd, globalScriptsDir, "should fall back to global directory when local file doesn't exist")
}

// commandCapturingExecutor captures the Program field from Command to verify command interpolation
type commandCapturingExecutor struct {
	capturedCmd string
	result      *ports.CommandResult
}

func (c *commandCapturingExecutor) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	c.capturedCmd = cmd.Program
	return c.result, nil
}

// newRealResolver creates a real interpolation resolver for testing AWF path resolution
func newRealResolver() *realResolverAdapter {
	return &realResolverAdapter{
		resolver: interpolation.NewTemplateResolver(),
	}
}

// realResolverAdapter wraps the real template resolver for testing
type realResolverAdapter struct {
	resolver interpolation.Resolver
}

func (r *realResolverAdapter) Resolve(template string, ctx *interpolation.Context) (string, error) {
	return r.resolver.Resolve(template, ctx)
}
