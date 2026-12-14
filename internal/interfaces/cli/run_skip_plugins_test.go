package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	prerequisiteInputCanary  = "SECRET_INPUT_CANARY"
	prerequisiteTokenCanary  = "TOKEN_INPUT_CANARY"
	prerequisiteConfigCanary = "CONFIG_REGISTRY_CANARY"
	prerequisiteLoggerCanary = "LOGGER_BUFFER_CANARY"
)

type prerequisiteCommandExecutor struct {
	commands []string
}

func (e *prerequisiteCommandExecutor) Execute(
	_ context.Context,
	cmd *ports.Command,
) (*ports.CommandResult, error) {
	e.commands = append(e.commands, cmd.Program)
	return &ports.CommandResult{Stdout: "targeted execution observed\n"}, nil
}

type prerequisiteCanaryBuffer struct {
	bytes.Buffer
	canary string
}

type prerequisiteRunResult struct {
	err       error
	stdout    *prerequisiteCanaryBuffer
	stderr    *prerequisiteCanaryBuffer
	prompt    *strings.Reader
	executor  *prerequisiteCommandExecutor
	marker    string
	stepInput string
}

func TestRunStepAndInteractiveHonorSkipPluginsForPrerequisites(t *testing.T) {
	for _, mode := range []string{"targeted", "interactive"} {
		t.Run(mode, func(t *testing.T) {
			blocked := executePrerequisiteRun(t, mode, false)

			require.Error(t, blocked.err)
			validationErrors := collectPrerequisiteValidationErrors(blocked.err)
			require.Len(t, validationErrors, 2)
			assert.ElementsMatch(t, []workflow.ValidationError{
				{
					Level: workflow.ValidationLevelError,
					Code:  workflow.ErrRequirementNotMet,
					Path:  "requires.plugins.missing-awf",
				},
				{
					Level: workflow.ValidationLevelError,
					Code:  workflow.ErrRequirementNotMet,
					Path:  "requires.agent_plugins.claude",
				},
			}, validationErrors)
			assert.Empty(t, blocked.executor.commands)
			assert.Equal(t, len(blocked.stepInput), blocked.prompt.Len())
			if blocked.marker != "" {
				_, statErr := os.Stat(blocked.marker)
				assert.ErrorIs(t, statErr, os.ErrNotExist)
			}
			assertPrerequisiteCanariesAbsent(t, blocked)

			skipped := executePrerequisiteRun(t, mode, true)

			require.NoError(t, skipped.err, "stdout=%s stderr=%s", skipped.stdout.String(), skipped.stderr.String())
			assert.Equal(t, len(skipped.stepInput), skipped.prompt.Len())
			if mode == "targeted" {
				require.Equal(t, []string{"printf targeted-executed"}, skipped.executor.commands)
				assert.Contains(t, skipped.stdout.String(), "targeted execution observed")
			} else {
				contents, readErr := os.ReadFile(skipped.marker) //nolint:gosec // marker is created below t.TempDir().
				require.NoError(t, readErr)
				assert.Equal(t, "interactive-executed", string(contents))
			}
			assertPrerequisiteCanariesAbsent(t, skipped)
		})
	}
}

func TestRunClosesHistoryStoreWhenAliasLoadingFails(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("requires procfs file descriptor inspection")
	}

	t.Setenv("AWF_MCP_PROXY_NO_PURGE", "1")
	root := setupTestDir(t)
	createTestWorkflow(t, root, "child.yaml", `name: child
states:
  initial: work
  work:
    type: step
    command: "true"
    on_success: done
  done:
    type: terminal
    status: success
`)
	configPath := setupProjectConfig(t, root, "{}\n")
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(configPath), "config.local.yaml"),
		[]byte("agents: [invalid]\n"),
		0o600,
	))

	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"workflow", nil},
		{"targeted", []string{"--step", "work"}},
		{"interactive", []string{"--interactive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storagePath := t.TempDir()
			cmd := cli.NewRootCommand()
			cmd.SetOut(new(bytes.Buffer))
			cmd.SetErr(new(bytes.Buffer))
			cmd.SetArgs(append([]string{"--storage=" + storagePath, "run", "child", "--skip-plugins"}, tc.flags...))

			require.ErrorContains(t, cmd.Execute(), "config error")
			assert.Zero(t, countOpenFileDescriptors(t, filepath.Join(storagePath, "history.db")))
		})
	}
}

func countOpenFileDescriptors(t *testing.T, target string) int {
	t.Helper()

	target, err := filepath.Abs(target)
	require.NoError(t, err)

	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)

	count := 0
	for _, entry := range entries {
		path, readErr := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if readErr == nil && path == target {
			count++
		}
	}
	return count
}

func executePrerequisiteRun(t *testing.T, mode string, skipPlugins bool) prerequisiteRunResult {
	t.Helper()

	root := setupTestDir(t)
	pluginsDir := t.TempDir()
	claudeConfigDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(claudeConfigDir, "plugins"), 0o755))
	registry := fmt.Sprintf(`{"plugins":{"%s@private":[{"scope":"user","installPath":"/secret/config"}]}}`, prerequisiteConfigCanary)
	require.NoError(t, os.WriteFile(
		filepath.Join(claudeConfigDir, "plugins", "installed_plugins.json"),
		[]byte(registry),
		0o600,
	))
	t.Setenv("CLAUDE_CONFIG_DIR", claudeConfigDir)
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)

	marker := filepath.Join(root, "interactive-marker")
	command := "printf targeted-executed"
	if mode == "interactive" {
		command = "printf interactive-executed > " + interpolation.ShellEscape(marker)
	}
	workflowYAML := fmt.Sprintf(`name: child
requires:
  plugins:
    missing-awf: ""
  agent_plugins:
    claude: ["missing-agent@market"]
inputs:
  - name: secret
    type: string
  - name: token
    type: string
states:
  initial: work
  work:
    type: step
    command: %q
    on_success: done
  done:
    type: terminal
    status: success
`, command)
	createTestWorkflow(t, root, "child.yaml", workflowYAML)

	executor := &prerequisiteCommandExecutor{}
	missingPlugins := application.NewPluginService(nil, nil, nil)
	options := []cli.RootOption{
		cli.WithExecutionSetupOptions(application.WithPluginService(missingPlugins)),
		func(cfg *cli.Config) { cfg.PluginsDir = pluginsDir },
	}
	if mode == "targeted" {
		options = append(options, cli.WithCommandExecutor(executor))
	}
	cmd := cli.NewRootCommand(options...)
	stdout := &prerequisiteCanaryBuffer{canary: prerequisiteLoggerCanary}
	stderr := &prerequisiteCanaryBuffer{canary: prerequisiteLoggerCanary}
	const promptInput = "PROMPT_INPUT_CANARY\n"
	prompt := strings.NewReader(promptInput)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetIn(prompt)

	args := []string{
		"--no-color",
		"--no-hints",
		"--storage=" + filepath.Join(root, "storage"),
		"run",
		"child",
		"--input=secret=" + prerequisiteInputCanary,
		"--input=token=" + prerequisiteTokenCanary,
	}
	if mode == "targeted" {
		args = append(args, "--step", "work")
	} else {
		args = append(args, "--interactive", "--breakpoint", "unused")
	}
	if skipPlugins {
		args = append(args, "--skip-plugins")
	}
	cmd.SetArgs(args)

	return prerequisiteRunResult{
		err:       cmd.Execute(),
		stdout:    stdout,
		stderr:    stderr,
		prompt:    prompt,
		executor:  executor,
		marker:    marker,
		stepInput: promptInput,
	}
}

func collectPrerequisiteValidationErrors(err error) []workflow.ValidationError {
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		validationErrors := make([]workflow.ValidationError, 0, len(children))
		for _, child := range children {
			validationErrors = append(validationErrors, collectPrerequisiteValidationErrors(child)...)
		}
		return validationErrors
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return collectPrerequisiteValidationErrors(wrapped.Unwrap())
	}

	var validationErr workflow.ValidationError
	if errors.As(err, &validationErr) {
		validationErr.Message = ""
		return []workflow.ValidationError{validationErr}
	}
	return nil
}

func assertPrerequisiteCanariesAbsent(t *testing.T, result prerequisiteRunResult) {
	t.Helper()

	diagnostics := strings.Join([]string{
		fmt.Sprint(result.err),
		result.stdout.String(),
		result.stderr.String(),
	}, "\n")
	for _, canary := range []string{
		prerequisiteInputCanary,
		prerequisiteTokenCanary,
		prerequisiteConfigCanary,
		result.stdout.canary,
		"/secret/config",
	} {
		assert.NotContains(t, diagnostics, canary)
	}
}

// TestRunCommand_SkipPluginsFlag tests the --skip-plugins flag parsing in run command
func TestRunCommand_SkipPluginsFlag(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")

	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run with --skip-plugins flag
	cmd.SetArgs([]string{"run", "diagram-simple", "--skip-plugins"})

	err := cmd.Execute()
	// Should not error (flag should parse)
	assert.NoError(t, err, "run with --skip-plugins should not error")
}

// TestRunCommand_SkipPluginsFlagDefault tests that --skip-plugins defaults to false
func TestRunCommand_SkipPluginsFlagDefault(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")

	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run without --skip-plugins flag
	cmd.SetArgs([]string{"run", "diagram-simple"})

	err := cmd.Execute()
	// Should execute without error
	assert.NoError(t, err, "run without --skip-plugins should work with default")
}

// TestRunCommand_SkipPluginsWithDryRun tests that --skip-plugins works with --dry-run
func TestRunCommand_SkipPluginsWithDryRun(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run with both --skip-plugins and --dry-run
	cmd.SetArgs([]string{"run", "diagram-simple", "--skip-plugins", "--dry-run"})

	err := cmd.Execute()
	// Should not error (flags should parse together)
	assert.NoError(t, err, "run with --skip-plugins and --dry-run should not error")
}

// TestRunCommand_SkipPluginsWithStep tests that --skip-plugins works with --step
func TestRunCommand_SkipPluginsWithStep(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run with both --skip-plugins and --step
	cmd.SetArgs([]string{"run", "diagram-simple", "--skip-plugins", "--step", "start"})

	err := cmd.Execute()
	// Should not error (flags should parse together)
	assert.NoError(t, err, "run with --skip-plugins and --step should not error")
}

// TestRunCommand_SkipPluginsWithInput tests that --skip-plugins works with --input
func TestRunCommand_SkipPluginsWithInput(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run with both --skip-plugins and --input
	cmd.SetArgs([]string{"run", "diagram-simple", "--skip-plugins", "--input", "key=value"})

	err := cmd.Execute()
	// Should not error (flags should parse together)
	assert.NoError(t, err, "run with --skip-plugins and --input should not error")
}

// TestRunCommand_SkipPluginsMultipleFlagsExpanded tests that --skip-plugins works with all major flags
func TestRunCommand_SkipPluginsMultipleFlagsExpanded(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Execute run with --skip-plugins and multiple other flags
	cmd.SetArgs([]string{
		"run", "diagram-simple",
		"--skip-plugins",
		"--input", "param1=value1",
		"--output", "silent",
	})

	err := cmd.Execute()
	// Should not error
	assert.NoError(t, err, "run with --skip-plugins and multiple flags should not error")
}

// TestRunCommand_SkipPluginsFlagHelpText tests that flag description appears in help
func TestRunCommand_SkipPluginsFlagHelpText(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	cmd.SetArgs([]string{"run", "--help"})
	_ = cmd.Execute()

	output := buf.String()

	// Help should mention the skip-plugins flag
	assert.True(t,
		strings.Contains(output, "skip-plugins") || strings.Contains(output, "skip-validators"),
		"help should mention skip-plugins or similar flag")
}

// TestRunCommand_SkipPluginsDisablesBehavior tests that --skip-plugins affects execution
func TestRunCommand_SkipPluginsDisablesBehavior(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	// Run without --skip-plugins
	cmd1 := cli.NewRootCommand()
	buf1 := new(bytes.Buffer)
	cmd1.SetOut(buf1)
	cmd1.SetErr(buf1)
	cmd1.SetArgs([]string{"run", "diagram-simple"})
	_ = cmd1.Execute()
	outputWithPlugins := buf1.String()

	// Run with --skip-plugins
	cmd2 := cli.NewRootCommand()
	buf2 := new(bytes.Buffer)
	cmd2.SetOut(buf2)
	cmd2.SetErr(buf2)
	cmd2.SetArgs([]string{"run", "diagram-simple", "--skip-plugins"})
	_ = cmd2.Execute()
	outputWithoutPlugins := buf2.String()

	// Behavior should differ between the two runs
	// (plugin system may initialize differently, or warnings may appear)
	assert.NotEqual(t, outputWithPlugins, outputWithoutPlugins,
		"output with --skip-plugins should differ from output without flag")
}

// TestRunCommand_SkipPluginsBoolValue tests that --skip-plugins is a boolean flag (not string-valued)
func TestRunCommand_SkipPluginsBoolValue(t *testing.T) {
	t.Setenv("AWF_WORKFLOWS_PATH", "../../../tests/fixtures/workflows")
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	// Try using flag in boolean context (no value)
	cmd.SetArgs([]string{"run", "diagram-simple", "--skip-plugins"})

	err := cmd.Execute()
	assert.NoError(t, err, "--skip-plugins should work as boolean flag without value")
}
