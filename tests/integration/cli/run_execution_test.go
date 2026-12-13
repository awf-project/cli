//go:build integration

// Feature: 498
package cli_test

// C015 T008: Execution tests extracted from run_test.go
// Thread-safety: All tests use thread-safe patterns (no os.Chdir)
// Tests: 9 functions, ~300 lines
// Scope: Single step execution, history store wiring, concurrent workflows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	runPrerequisiteWorkflowName       = "child"
	runPrerequisiteAvailablePlugin    = "awf-plugin-validation-test"
	runPrerequisiteMissingPlugin      = "missing-review"
	runPrerequisiteMissingAgentPlugin = "missing-agent-review@private-market"
)

type runPrerequisiteFixture struct {
	env                rootCommandTestEnvironment
	markerPath         string
	pluginExecutable   string
	pluginLifecycle    string
	confidentialValues []string
}

type runPrerequisiteResult struct {
	stdout string
	stderr string
	err    error
}

func newRunPrerequisiteFixture(t *testing.T, requirements string, installPlugin bool) runPrerequisiteFixture {
	t.Helper()
	env := newRootCommandTestEnvironment(t)
	pluginsDir := filepath.Join(env.xdgDataDir, "awf", "plugins")
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
	markerPath := filepath.Join(t.TempDir(), "work-completed")
	fixture := runPrerequisiteFixture{
		env:              env,
		markerPath:       markerPath,
		pluginExecutable: filepath.Join(pluginsDir, runPrerequisiteAvailablePlugin, runPrerequisiteAvailablePlugin),
		pluginLifecycle:  filepath.Join(t.TempDir(), "plugin-lifecycle.log"),
		confidentialValues: []string{
			"RUN_PREREQUISITE_INPUT_CANARY",
			"RUN_PREREQUISITE_ENV_CANARY",
			"RUN_PREREQUISITE_CONFIG_CANARY",
			"RUN_PREREQUISITE_TOKEN_CANARY",
			"RUN_PREREQUISITE_MANIFEST_CANARY",
			"RUN_PREREQUISITE_MARKER_CANARY",
			"9.8.7",
		},
	}
	t.Setenv("RUN_PREREQUISITE_ENVIRONMENT", fixture.confidentialValues[1])
	t.Setenv("RUN_PREREQUISITE_TOKEN", fixture.confidentialValues[3])

	if installPlugin {
		t.Setenv("AWF_VALIDATION_LIFECYCLE_RECORD", fixture.pluginLifecycle)
		pluginDir := filepath.Dir(fixture.pluginExecutable)
		require.NoError(t, os.MkdirAll(pluginDir, 0o700))
		installCurrentTestExecutable(t, fixture.pluginExecutable)
		manifest := fmt.Sprintf(`name: %s
version: 9.8.7
description: %s
awf_version: ">=0.1.0"
capabilities:
  - operations
config:
  fixture_value:
    type: string
    default: %q
`, runPrerequisiteAvailablePlugin, fixture.confidentialValues[4], fixture.confidentialValues[2])
		require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o600))
	}

	env.writeWorkflow(t, runPrerequisiteWorkflowName, fmt.Sprintf(`name: %s
version: "1.0.0"
inputs:
  - name: probe
    type: string
    required: false
    default: %q
requires:
%s
states:
  initial: work
  work:
    type: step
    command: "printf '%%s\\n' %s > %s"
    on_success: done
  done:
    type: terminal
`, runPrerequisiteWorkflowName, fixture.confidentialValues[0], requirements,
		fixture.confidentialValues[5], interpolation.ShellEscape(markerPath)))
	return fixture
}

func (f runPrerequisiteFixture) execute(t *testing.T, input io.Reader, args ...string) runPrerequisiteResult {
	t.Helper()
	cmd := cli.NewRootCommand(f.env.options...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if input != nil {
		cmd.SetIn(input)
	}
	rootArgs := []string{"--storage", f.env.storageDir, "--no-color"}
	cmd.SetArgs(append(rootArgs, args...))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	return runPrerequisiteResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func (f runPrerequisiteFixture) assertConfidentialValuesAbsent(t *testing.T, result runPrerequisiteResult) {
	t.Helper()
	observed := []string{result.stdout, result.stderr}
	if result.err != nil {
		observed = append(observed, result.err.Error())
	}
	for _, output := range observed {
		for _, value := range append(f.confidentialValues, f.pluginExecutable) {
			assert.NotContains(t, output, value)
		}
	}
}

func (f runPrerequisiteFixture) requireMarker(t *testing.T) {
	t.Helper()
	contents, err := os.ReadFile(f.markerPath)
	require.NoError(t, err)
	assert.Equal(t, "RUN_PREREQUISITE_MARKER_CANARY\n", string(contents))
}

func (f runPrerequisiteFixture) requirePluginLifecycle(t *testing.T) {
	t.Helper()
	contents, err := os.ReadFile(f.pluginLifecycle)
	require.NoError(t, err)
	lifecycle := string(contents)
	assert.Equal(t, 1, strings.Count(lifecycle, "start:"))
	assert.Equal(t, 1, strings.Count(lifecycle, "exit:"))
}

func availableAndMissingPluginRequirements() string {
	return fmt.Sprintf("  plugins:\n    %s: \">=1.0.0\"\n    %s: \">=1.0.0\"",
		runPrerequisiteAvailablePlugin, runPrerequisiteMissingPlugin)
}

func availablePluginRequirements() string {
	return fmt.Sprintf("  plugins:\n    %s: \">=1.0.0\"", runPrerequisiteAvailablePlugin)
}

func skippedPluginRequirements() string {
	return fmt.Sprintf("  plugins:\n    %s: \">=1.0.0\"\n  agent_plugins:\n    claude:\n      - %q",
		runPrerequisiteMissingPlugin, runPrerequisiteMissingAgentPlugin)
}

func TestRunStepRejectsMissingRequiredPlugin(t *testing.T) {
	fixture := newRunPrerequisiteFixture(t, availableAndMissingPluginRequirements(), true)
	result := fixture.execute(t, nil,
		"run", runPrerequisiteWorkflowName,
		"--step", "work",
		"--input", "probe="+fixture.confidentialValues[0],
	)

	require.Error(t, result.err, result.stdout+result.stderr)
	var exitErr interface{ ExitCode() int }
	require.True(t, errors.As(result.err, &exitErr))
	assert.Equal(t, cli.ExitExecution, exitErr.ExitCode())
	diagnostic := strings.Join([]string{result.stdout, result.stderr, result.err.Error()}, "\n")
	assert.Contains(t, diagnostic, "requires.plugins."+runPrerequisiteMissingPlugin)
	assert.Contains(t, diagnostic, runPrerequisiteMissingPlugin)
	assert.NotContains(t, diagnostic, "requires.plugins."+runPrerequisiteAvailablePlugin)
	assert.NoFileExists(t, fixture.markerPath)
	fixture.requirePluginLifecycle(t)
	fixture.assertConfidentialValuesAbsent(t, result)
}

func TestRunExecutesWhenRequiredPluginsAreAvailable(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "targeted_step", args: []string{"run", runPrerequisiteWorkflowName, "--step", "work"}},
		{name: "interactive", args: []string{"run", runPrerequisiteWorkflowName, "--interactive", "--breakpoint", "unused"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newRunPrerequisiteFixture(t, availablePluginRequirements(), true)
			result := fixture.execute(t, nil, tt.args...)

			require.NoError(t, result.err, result.stdout+result.stderr)
			fixture.requireMarker(t)
			fixture.requirePluginLifecycle(t)
		})
	}
}

func TestRunSkipsUnmetPluginPrerequisitesWhenRequested(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "targeted_step", args: []string{
			"run", runPrerequisiteWorkflowName, "--step", "work", "--skip-plugins",
		}},
		{name: "interactive", args: []string{
			"run", runPrerequisiteWorkflowName, "--interactive", "--breakpoint", "unused", "--skip-plugins",
		}},
	}
	forbidden := []string{
		"requires.plugins",
		"requires.agent_plugins",
		runPrerequisiteMissingPlugin,
		runPrerequisiteMissingAgentPlugin,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newRunPrerequisiteFixture(t, skippedPluginRequirements(), false)
			result := fixture.execute(t, nil, tt.args...)

			require.NoError(t, result.err, result.stdout+result.stderr)
			fixture.requireMarker(t)
			for _, output := range []string{result.stdout, result.stderr} {
				for _, value := range forbidden {
					assert.NotContains(t, output, value)
				}
			}
			fixture.assertConfidentialValuesAbsent(t, result)
		})
	}
}

func TestInteractiveRunSharesRequiredPluginWithConfirmedOperation(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send"})
	fixture.writePluginDefaults(t, fixture.pluginID, "alerts")
	fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: confirmed\n")
	path := filepath.Join(fixture.workflowDir, fixture.workflowName+".yaml")
	data, err := os.ReadFile(path) //nolint:gosec // Test-owned workflow under t.TempDir.
	require.NoError(t, err)
	data = append(data, "requires:\n  plugins:\n    notifier: '>=1.0.0'\n"...)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	output, err := fixture.executeInteractive(t, "c\nc\n")
	require.NoError(t, err, output)
	assert.ElementsMatch(t, []string{"notifier", fixture.pluginID}, fixture.readLifecycle(t))
	require.Len(t, fixture.readRecords(t), 1)
}

func TestSingleStepCommandDispatchesNotifierThroughAutonomousPlugin(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send"})
	const (
		defaultChannel = "single-step-default-channel-canary"
		payload        = "single-step-payload-canary"
	)
	fixture.writePluginDefaults(t, fixture.pluginID, defaultChannel)
	fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payload+"\n")

	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupOnce := sync.OnceFunc(cleanup)
	t.Cleanup(cleanupOnce)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"--storage", fixture.storageDir,
		"--no-color",
		"--quiet",
		"run", fixture.workflowName,
		"--step=invoke",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	cleanupOnce()

	require.NoError(t, err, stdout.String()+stderr.String())
	records := fixture.readRecords(t)
	require.Len(t, records, 1)
	assert.Equal(t, fixture.pluginID, records[0].Adapter)
	assert.Equal(t, "send", records[0].Operation)
	assert.Equal(t, defaultChannel, records[0].Inputs["channel"])
	assert.Equal(t, payload, records[0].Inputs["text"])
	execution := fixture.loadExecution(t)
	assert.Equal(t, map[string]any{
		"message_id": "message-001",
		"channel":    defaultChannel,
		"permalink":  "https://recording.invalid/message-001",
		"output":     "sent",
	}, execution.States["invoke"].Response)
	recordInfo, statErr := os.Stat(fixture.recordPath)
	require.NoError(t, statErr)
	assert.LessOrEqual(t, recordInfo.Size(), int64(64*1024))
	fixture.assertConfidential(t, stdout.String()+stderr.String(), []string{
		payload, defaultChannel, recordingCredential,
	})
}

func TestRunCommandExecutesBuiltinOperations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX gh executable fixture")
	}

	env := newRootCommandTestEnvironment(t)
	binDir := t.TempDir()
	ghPath := filepath.Join(binDir, "gh")
	ghFixture := "#!/bin/sh\nprintf '%s\\n' '{\"number\":42,\"title\":\"fixture issue\",\"state\":\"OPEN\"}'\n"
	require.NoError(t, os.WriteFile(ghPath, []byte(ghFixture), 0o700)) //nolint:gosec // Test-owned executable fixture.
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWF_PLUGINS_PATH", "")
	t.Setenv("AWF_TEST_MODE", "1")

	httpServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("X-AWF-Fixture", "builtin-http")
		_, err := writer.Write([]byte("builtin-http-response"))
		require.NoError(t, err)
	}))
	t.Cleanup(httpServer.Close)

	tests := []struct {
		name         string
		workflowName string
		workflow     string
		want         map[string]any
		wantHeader   string
	}{
		{
			name:         "GitHub issue",
			workflowName: "builtin-github",
			workflow: `name: builtin-github
states:
  initial: invoke
  invoke:
    type: operation
    operation: github.get_issue
    inputs:
      repo: fixture/repository
      number: 42
    on_success: done
  done:
    type: terminal
`,
			want: map[string]any{"number": float64(42), "title": "fixture issue", "state": "OPEN"},
		},
		{
			name:         "HTTP request",
			workflowName: "builtin-http",
			workflow: fmt.Sprintf(`name: builtin-http
states:
  initial: invoke
  invoke:
    type: operation
    operation: http.request
    inputs:
      method: GET
      url: %q
    on_success: done
  done:
    type: terminal
`, httpServer.URL),
			want: map[string]any{
				"status_code":    float64(http.StatusOK),
				"body":           "builtin-http-response",
				"body_truncated": false,
			},
			wantHeader: "builtin-http",
		},
		{
			name:         "desktop notification",
			workflowName: "builtin-notify",
			workflow: `name: builtin-notify
states:
  initial: invoke
  invoke:
    type: operation
    operation: notify.send
    inputs:
      backend: desktop
      message: fixture notification
    on_success: done
  done:
    type: terminal
`,
			want: map[string]any{
				"backend":  "desktop",
				"status":   float64(0),
				"response": "test mode: notification not sent",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env.writeWorkflow(t, tt.workflowName, tt.workflow)
			cmd, cleanup := cli.NewRootCommandAutoFacade()
			cleanupOnce := sync.OnceFunc(cleanup)
			t.Cleanup(cleanupOnce)
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{"--storage", env.storageDir, "--no-color", "run", tt.workflowName, "--step=invoke"})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			err := cmd.ExecuteContext(ctx)
			cleanupOnce()
			require.NoError(t, err, output.String())

			execution := env.loadExecutionByWorkflowName(t, tt.workflowName)
			response := execution.States["invoke"].Response
			for key, value := range tt.want {
				assert.Equal(t, value, response[key], "response field %q", key)
			}
			if tt.wantHeader != "" {
				headers, ok := response["headers"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, tt.wantHeader, headers["X-Awf-Fixture"])
			}
		})
	}
}

func TestRunCommand_SingleStep_WorkflowNotFound(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create .awf directory but no workflow

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "nonexistent", "--step=mystep"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRunCommand_SingleStep_StepNotFound(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create a workflow without the requested step
	workflowContent := `name: test
version: "1.0.0"
states:
  initial: start
  start:
    type: step
    command: echo hello
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "test", "--step=nonexistent"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRunCommand_SingleStep_Success(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create storage directories (states and history for Badger)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	// Create a simple workflow
	workflowContent := `name: test
version: "1.0.0"
states:
  initial: greet
  greet:
    type: step
    command: echo hello
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "test", "--step=greet"})

	err := cmd.Execute()
	// Should succeed (once implemented)
	require.NoError(t, err)
}

func TestRunCommand_SingleStep_WithInputs(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create storage directories (states and history for Badger)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	// Create a workflow with inputs
	workflowContent := `name: input-test
version: "1.0.0"
inputs:
  - name: message
    type: string
states:
  initial: show
  show:
    type: step
    command: echo "{{.inputs.message}}"
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "input-test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "input-test", "--step=show", "--input=message=test-value"})

	err := cmd.Execute()
	require.NoError(t, err)
}

func TestRunCommand_SingleStep_WithMocks(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create storage directories (states and history for Badger)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	// Create a workflow where process depends on fetch output
	workflowContent := `name: mock-test
version: "1.0.0"
states:
  initial: fetch
  fetch:
    type: step
    command: curl http://api
    on_success: process
  process:
    type: step
    command: echo "{{.states.fetch.Output}}"
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "mock-test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	// Execute the process step with mocked fetch output
	cmd.SetArgs([]string{
		"--storage=" + tmpDir,
		"run", "mock-test",
		"--step=process",
		"--mock=states.fetch.output=mocked-data",
	})

	err := cmd.Execute()
	require.NoError(t, err)
}

func TestRunCommand_SingleStep_TerminalStepError(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Create storage directories (states and history for Badger)
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	// Create a workflow with a terminal step
	workflowContent := `name: terminal-test
version: "1.0.0"
states:
  initial: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "terminal-test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	// Try to execute a terminal step (should error)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "terminal-test", "--step=done"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "terminal")
}

// TestRunCommand_SQLiteHistoryStore_Wiring tests that workflows correctly use SQLiteHistoryStore
// This validates the T004 CLI wiring update from BadgerDB to SQLite
func TestRunCommand_SQLiteHistoryStore_Wiring(t *testing.T) {
	tests := []struct {
		name        string
		wantErr     bool
		errContains string
	}{
		{
			name:    "workflow execution uses SQLite history store",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := setupInitTestDir(t)

			// Setup workflow and directories
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755))

			workflowContent := `name: sqlite-test
version: "1.0.0"
states:
  initial: echo
  echo:
    type: step
    command: echo "testing sqlite"
    on_success: done
  done:
    type: terminal
`
			createTestWorkflow(t, tmpDir, "sqlite-test.yaml", workflowContent)

			cmd := cli.NewRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "sqlite-test"})

			err := cmd.Execute()

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
			} else {
				require.NoError(t, err)

				// Verify SQLite database file was created (not Badger directory)
				historyDBPath := filepath.Join(tmpDir, "history.db")
				_, statErr := os.Stat(historyDBPath)
				assert.NoError(t, statErr, "SQLite history.db should exist after workflow execution")

				// Verify no Badger directory was created
				badgerPath := filepath.Join(tmpDir, "history")
				_, badgerErr := os.Stat(badgerPath)
				assert.True(t, os.IsNotExist(badgerErr), "Badger history directory should NOT exist")
			}
		})
	}
}

// TestRunCommand_SingleStep_SQLiteHistory verifies single step execution uses SQLite
func TestRunCommand_SingleStep_SQLiteHistory(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Setup
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755))

	workflowContent := `name: step-test
version: "1.0.0"
states:
  initial: greet
  greet:
    type: step
    command: echo hello
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "step-test.yaml", workflowContent)

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "step-test", "--step=greet"})

	err := cmd.Execute()
	require.NoError(t, err)

	// Verify SQLite database was used
	historyDBPath := filepath.Join(tmpDir, "history.db")
	_, statErr := os.Stat(historyDBPath)
	assert.NoError(t, statErr, "SQLite history.db should exist after single step execution")
}

// TestRunCommand_ConcurrentWorkflows validates that bug-48 is fixed
// Multiple workflows should be able to run concurrently without lock errors
func TestRunCommand_ConcurrentWorkflows(t *testing.T) {
	tmpDir := setupInitTestDir(t)

	// Setup workflow and directories
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755))

	// Create a workflow that takes a bit of time
	workflowContent := `name: concurrent-test
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: echo "workflow running" && sleep 0.1
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "concurrent-test.yaml", workflowContent)

	// Run multiple workflows concurrently
	const numConcurrent = 3
	errChan := make(chan error, numConcurrent)
	doneChan := make(chan struct{}, numConcurrent)

	for i := 0; i < numConcurrent; i++ {
		go func(workerID int) {
			// Each goroutine needs its own command instance
			cmd := cli.NewRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "concurrent-test"})

			err := cmd.Execute()
			if err != nil {
				errChan <- fmt.Errorf("worker %d failed: %w (output: %s)", workerID, err, out.String())
			}
			doneChan <- struct{}{}
		}(i)
	}

	// Wait for all workers to complete
	for i := 0; i < numConcurrent; i++ {
		<-doneChan
	}
	close(errChan)

	// Check if any worker failed
	// Preallocate for potential errors
	errors := make([]error, 0, numConcurrent)
	for err := range errChan {
		errors = append(errors, err)
	}

	// All concurrent executions should succeed (bug-48 fix validation)
	assert.Empty(t, errors, "concurrent workflow executions should not fail with lock errors")

	// Verify history.db exists and is a valid SQLite file
	historyDBPath := filepath.Join(tmpDir, "history.db")
	info, err := os.Stat(historyDBPath)
	require.NoError(t, err)
	assert.True(t, info.Size() > 0, "history.db should have content")
}
