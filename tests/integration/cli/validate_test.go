//go:build integration

// Feature: 354
// Feature: F113
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validationPluginName = "awf-plugin-validation-test"

const (
	validationSecretCanary = "validation-secret-canary"
	validationTokenCanary  = "validation-token-canary"
	validationConfigCanary = "validation-config-canary"
)

func TestValidateAndDryRun_AcceptDiscoveredExternalPluginOperation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	workflowsDir := filepath.Join(root, "workflows")
	storageDir := filepath.Join(root, "storage")
	pluginDir := filepath.Join(pluginsDir, validationPluginName)
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	repoRoot, err := findRepoRoot()
	require.NoError(t, err)
	fixtureSource := filepath.Join(repoRoot, "tests", "fixtures", "mcp_proxy", "mcp-proxy-known-external-operation.yaml")
	fixturePath := filepath.Join(workflowsDir, "known-external-operation.yaml")
	copyFile(t, fixtureSource, fixturePath, 0o600)
	installCurrentTestExecutable(t, filepath.Join(pluginDir, validationPluginName))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(`name: awf-plugin-validation-test
version: 1.0.0
awf_version: ">=0.1.0"
capabilities:
  - operations
`), 0o600))

	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))

	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancelProbe)
	probe, err := pluginmgr.InitSystem(probeCtx, []string{pluginsDir}, filepath.Join(storageDir, "probe-plugins"), "", ports.NopLogger{})
	require.NoError(t, err)
	cleanupProbe := sync.OnceFunc(probe.Cleanup)
	t.Cleanup(cleanupProbe)
	schema, ok := probe.Manager.GetOperation(validationPluginName + ".echo")
	require.True(t, ok)
	assert.Equal(t, validationPluginName+".echo", schema.Name)
	assert.Equal(t, validationPluginName, schema.PluginName)
	cleanupProbe()
	cancelProbe()

	validateOutput, validateErr := executeAutoFacadeCommand(t, []string{"--storage=" + storageDir, "validate", "known-external-operation"})
	require.NoError(t, validateErr, validateOutput)
	assert.Contains(t, validateOutput, "is valid")
	assert.NotContains(t, validateOutput, "USER.MCP_PROXY.UNKNOWN_PLUGIN")
	assert.NotContains(t, validateOutput, "USER.MCP_PROXY.UNKNOWN_OPERATION")

	dryRunOutput, dryRunErr := executeAutoFacadeCommand(t, []string{"--storage=" + storageDir, "run", "known-external-operation", "--dry-run"})
	require.NoError(t, dryRunErr, dryRunOutput)
	assert.Contains(t, dryRunOutput, "Dry Run")
	assert.NotContains(t, dryRunOutput, "USER.MCP_PROXY.UNKNOWN_PLUGIN")
	assert.NotContains(t, dryRunOutput, "USER.MCP_PROXY.UNKNOWN_OPERATION")

	missingOperationSource := strings.ReplaceAll(
		string(requireReadFile(t, fixturePath)),
		validationPluginName+".echo",
		validationPluginName+".missing",
	)
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "missing-external-operation.yaml"), []byte(missingOperationSource), 0o600))
	negativeOutput, negativeErr := executeAutoFacadeCommand(t, []string{"--storage=" + storageDir, "validate", "missing-external-operation"})
	require.Error(t, negativeErr)
	negativeDiagnostic := negativeOutput + negativeErr.Error()
	assert.Contains(t, negativeDiagnostic, "USER.MCP_PROXY.UNKNOWN_OPERATION")
	assert.NotContains(t, negativeDiagnostic, "USER.MCP_PROXY.UNKNOWN_PLUGIN")
}

func TestValidateCommandDoesNotLoadNotifierWhenPluginsAreSkipped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	pluginDir := filepath.Join(pluginsDir, validationPluginName)
	workflowsDir := filepath.Join(root, "workflows")
	storageDir := filepath.Join(root, "storage")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".awf"), 0o755))
	installCurrentTestExecutable(t, filepath.Join(pluginDir, validationPluginName))
	const adapterCredentialCanary = "adapter-credential-output-canary"
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(`name: awf-plugin-validation-test
version: 1.0.0
awf_version: ">=0.1.0"
capabilities:
  - operations
config:
  adapter_credential:
    type: string
    default: adapter-credential-output-canary
`), 0o600))
	repoRoot, err := findRepoRoot()
	require.NoError(t, err)
	installAutonomousNotifier(t, root, repoRoot)
	pluginState := notifierRunFixture{storageDir: storageDir}
	pluginState.writePluginDefaults(t, validationPluginName, "notifier-channel-output-canary")
	pluginLogDir := filepath.Join(root, "plugin-logs")
	require.NoError(t, os.MkdirAll(pluginLogDir, 0o700))
	t.Setenv("AWF_RECORDING_PLUGIN_LOG_DIR", pluginLogDir)
	t.Setenv("AWF_RECORDING_LIFECYCLE_PATH", filepath.Join(root, "notifier-lifecycle.log"))

	const fixture = `name: notifier-validation
version: "1.0.0"
states:
  initial: notify
  notify:
    type: operation
    operation: notifier.send
    inputs:
      text: workflow-text-output-canary
    on_success: done
  done:
    type: terminal
    status: success
`
	workflowPath := filepath.Join(workflowsDir, "notifier-validation.yaml")
	require.NoError(t, os.WriteFile(workflowPath, []byte(fixture), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".awf", "config.yaml"), []byte(`notifier:
  backend: awf-plugin-validation-test
  default_channel: notifier-channel-output-canary
`), 0o600))

	lifecycleRecord := filepath.Join(root, "lifecycle.log")
	dispatchRecord := filepath.Join(root, "dispatch.log")
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsDir)
	t.Setenv("AWF_VALIDATION_LIFECYCLE_RECORD", lifecycleRecord)
	t.Setenv("AWF_VALIDATION_DISPATCH_RECORD", dispatchRecord)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Chdir(root)
	hostLog, err := os.CreateTemp(root, "validation-host-*.log")
	require.NoError(t, err)
	previousStderr := os.Stderr
	os.Stderr = hostLog
	t.Cleanup(func() {
		os.Stderr = previousStderr
		require.NoError(t, hostLog.Close())
	})

	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupCommand := sync.OnceFunc(cleanup)
	t.Cleanup(cleanupCommand)
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetArgs([]string{"--no-color", "--storage=" + storageDir, "validate", "notifier-validation"})

	require.NoError(t, cmd.Execute())
	cleanupDone := make(chan struct{})
	go func() {
		cleanupCommand()
		close(cleanupDone)
	}()
	select {
	case <-cleanupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter cleanup did not complete within 5s")
	}

	assert.Equal(t, "Workflow 'notifier-validation' is valid\n", stdout.String())
	assert.Empty(t, stderr.String())
	require.NoError(t, hostLog.Sync())
	hostLogContents, readErr := os.ReadFile(hostLog.Name()) //nolint:gosec // test-owned host-log destination
	require.NoError(t, readErr)
	for _, canary := range []string{"workflow-text-output-canary", "notifier-channel-output-canary", adapterCredentialCanary} {
		assert.NotContains(t, stdout.String(), canary)
		assert.NotContains(t, stderr.String(), canary)
		assert.NotContains(t, string(hostLogContents), canary)
	}
	lifecycle := string(requireReadFile(t, lifecycleRecord))
	assert.Equal(t, 1, strings.Count(lifecycle, "start:"))
	assert.Equal(t, 1, strings.Count(lifecycle, "exit:"))
	dispatches, readErr := os.ReadFile(dispatchRecord) //nolint:gosec // test-owned record path
	if !os.IsNotExist(readErr) {
		require.NoError(t, readErr)
	}
	assert.Empty(t, dispatches)

	t.Run("skip plugins leaves notifier unavailable", func(t *testing.T) {
		_, err := executeAutoFacadeCommand(t, []string{
			"--no-color", "--storage=" + storageDir,
			"validate", "notifier-validation", "--skip-plugins",
		})
		require.ErrorContains(t, err, `operation "notifier.send" not found`)
		assert.Equal(t, lifecycle, string(requireReadFile(t, lifecycleRecord)))
	})
}

func TestValidateCommand_ChecksNotifierBackend(t *testing.T) {
	const workflow = `name: notifier-backend-validation
version: "1.0.0"
inputs:
  - name: backend
    type: string
states:
  initial: send
  send:
    type: operation
    operation: notifier.send
    inputs:
      channel: general
      text: hello
    on_success: done
  done:
    type: terminal
    status: success
`
	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	targetDir := filepath.Join(pluginsDir, validationPluginName)
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	installCurrentTestExecutable(t, filepath.Join(targetDir, validationPluginName))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "plugin.yaml"), []byte(`name: awf-plugin-validation-test
version: 1.0.0
awf_version: ">=0.1.0"
capabilities: [operations]
`), 0o600))
	repoRoot, err := findRepoRoot()
	require.NoError(t, err)
	installAutonomousNotifier(t, root, repoRoot)
	pluginLogDir := filepath.Join(root, "plugin-logs")
	require.NoError(t, os.MkdirAll(pluginLogDir, 0o700))
	t.Setenv("AWF_RECORDING_PLUGIN_LOG_DIR", pluginLogDir)
	t.Setenv("AWF_RECORDING_LIFECYCLE_PATH", filepath.Join(root, "plugin-lifecycle.log"))

	tests := []struct {
		name         string
		config       string
		backendInput string
		wantError    string
	}{
		{name: "project default", config: "notifier:\n  backend: awf-plugin-validation-test\n"},
		{name: "explicit override", config: "notifier:\n  backend: unavailable\n", backendInput: validationPluginName},
		{name: "deferred interpolated backend", config: "{}\n", backendInput: `"{{inputs.backend}}"`},
		{name: "missing backend", config: "{}\n", wantError: `required field "backend" is missing or empty`},
		{name: "empty backend", config: "{}\n", backendInput: `""`, wantError: `required field "backend" is missing or empty`},
		{name: "null backend without default", config: "{}\n", backendInput: "null", wantError: `required field "backend" is missing or empty`},
		{name: "explicit null with default", config: "notifier:\n  backend: awf-plugin-validation-test\n", backendInput: "null", wantError: `invalid field steps.send.inputs.backend`},
		{name: "wrong type backend", config: "{}\n", backendInput: "7", wantError: `invalid field steps.send.inputs.backend`},
		{name: "dotted backend", config: "{}\n", backendInput: "x.y", wantError: `invalid field steps.send.inputs.backend`},
		{name: "reserved backend", config: "{}\n", backendInput: "notifier", wantError: `invalid field steps.send.inputs.backend`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caseRoot := t.TempDir()
			configPath := filepath.Join(caseRoot, "config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte(tt.config), 0o600))
			if _, backend, found := strings.Cut(tt.config, "  backend: "); found {
				pluginState := notifierRunFixture{storageDir: filepath.Join(caseRoot, "storage")}
				pluginState.writePluginDefaults(t, strings.TrimSpace(backend), "")
			}
			definition := workflow
			if tt.backendInput != "" {
				definition = strings.Replace(workflow, "      channel:", "      backend: "+tt.backendInput+"\n      channel:", 1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(caseRoot, "notifier-backend-validation.yaml"), []byte(definition), 0o600))

			t.Setenv("AWF_CONFIG_PATH", configPath)
			t.Setenv("AWF_WORKFLOWS_PATH", caseRoot)
			t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(caseRoot, "xdg-config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(caseRoot, "xdg-data"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(caseRoot, "xdg-state"))
			t.Chdir(caseRoot)

			args := []string{"--no-color", "--storage=" + filepath.Join(caseRoot, "storage"), "validate", "notifier-backend-validation"}
			output, err := executeAutoFacadeCommand(t, args)
			if tt.wantError != "" {
				require.Error(t, err, "%s", output)
				assert.Equal(t, cli.ExitWorkflow, commandExitCode(t, err))
				assert.Contains(t, output+err.Error(), tt.wantError)
				return
			}
			require.NoError(t, err, "%s", output)
			assert.Equal(t, "Workflow 'notifier-backend-validation' is valid\n", output)
		})
	}
}

func TestValidateDirectoryReportsMissingWorkflowRequirements(t *testing.T) {
	requirements := []struct {
		name        string
		identifiers []string
		yaml        string
	}{
		{
			name:        "AWF prerequisite",
			identifiers: []string{"missing-awf-validation-prerequisite"},
			yaml: "requires:\n  plugins:\n" +
				"    missing-awf-validation-prerequisite: \">=1.0.0\"\n",
		},
		{
			name:        "Claude prerequisite",
			identifiers: []string{"missing-claude-validation-prerequisite@private-market"},
			yaml: "requires:\n  agent_plugins:\n" +
				"    claude: [\"missing-claude-validation-prerequisite@private-market\"]\n",
		},
		{
			name: "multiple prerequisites",
			identifiers: []string{
				"missing-awf-validation-prerequisite",
				"missing-claude-validation-prerequisite@private-market",
			},
			yaml: "requires:\n  plugins:\n" +
				"    missing-awf-validation-prerequisite: \">=1.0.0\"\n" +
				"  agent_plugins:\n" +
				"    claude: [\"missing-claude-validation-prerequisite@private-market\"]\n",
		},
	}

	for _, requirement := range requirements {
		t.Run(requirement.name, func(t *testing.T) {
			const workflowName = "workflow-with-unmet-prerequisite"
			checkFailure := func(t *testing.T, args []string) string {
				t.Helper()
				output, commandErr, hostOutput := executeAutoFacadeCommandCapturingHost(t, args)
				require.Error(t, commandErr, "%s", output)
				diagnostic := output + commandErr.Error()
				for _, identifier := range requirement.identifiers {
					assert.Contains(t, diagnostic, identifier)
				}
				assert.Contains(t, diagnostic, workflowName)
				assertValidationCanariesAbsent(t, output, commandErr.Error(), hostOutput)
				return output
			}

			var singleWorkflowErrors []string
			t.Run("single workflow", func(t *testing.T) {
				args := prerequisiteValidationArgs(t, "single workflow", workflowName, requirement.yaml, false)
				output := checkFailure(t, append([]string{"--format=json"}, args...))
				var result struct {
					Errors []string `json:"errors"`
				}
				require.NoError(t, json.Unmarshal([]byte(output), &result))
				require.Len(t, result.Errors, 1)
				singleWorkflowErrors = strings.Split(result.Errors[0], "\n")
				require.Len(t, singleWorkflowErrors, len(requirement.identifiers))

				_, textErr := executeAutoFacadeCommand(t, args)
				require.Error(t, textErr)
				assert.NotContains(t, textErr.Error(), "failed validation:")
			})

			var directoryOutput string
			t.Run("directory", func(t *testing.T) {
				args := prerequisiteValidationArgs(t, "directory", workflowName, requirement.yaml, false)
				directoryOutput = checkFailure(t, args)
			})

			require.Len(t, singleWorkflowErrors, len(requirement.identifiers))
			for _, diagnostic := range singleWorkflowErrors {
				assert.Contains(t, directoryOutput, diagnostic)
			}
			assert.Equal(t, len(singleWorkflowErrors), strings.Count(directoryOutput, "[error] requires."))
		})
	}
}

func TestValidateDirectorySkipsWorkflowRequirementsWhenRequested(t *testing.T) {
	requirements := []struct {
		name string
		yaml string
	}{
		{
			name: "AWF prerequisite",
			yaml: "requires:\n  plugins:\n" +
				"    missing-awf-skip-prerequisite: \">=1.0.0\"\n",
		},
		{
			name: "Claude prerequisite",
			yaml: "requires:\n  agent_plugins:\n" +
				"    claude: [\"missing-claude-skip-prerequisite@private-market\"]\n",
		},
	}

	for _, requirement := range requirements {
		t.Run(requirement.name, func(t *testing.T) {
			for _, mode := range []string{"single workflow", "directory"} {
				t.Run(mode, func(t *testing.T) {
					args := prerequisiteValidationArgs(t, mode, "workflow-with-skipped-requirement", requirement.yaml, true)
					output, err := executeAutoFacadeCommand(t, args)

					require.NoError(t, err, "%s", output)
					assert.NotContains(t, output, "which is not installed")
					assert.NotContains(t, output, "requires.plugins")
					assert.NotContains(t, output, "requires.agent_plugins")
				})
			}
		})
	}

	t.Run("non-plugin validation remains active", func(t *testing.T) {
		for _, mode := range []string{"single workflow", "directory"} {
			t.Run(mode, func(t *testing.T) {
				root := t.TempDir()
				workflowDir := filepath.Join(root, "workflows")
				require.NoError(t, os.MkdirAll(workflowDir, 0o755))
				workflowName := "workflow-with-invalid-transition"
				writeInvalidTransitionWorkflow(t, workflowDir, workflowName)
				storageDir := isolateValidationCommand(t, root, workflowDir)

				output, err := executeAutoFacadeCommand(
					t,
					validationCommandArgs(mode, storageDir, workflowDir, workflowName, true),
				)

				require.Error(t, err, "%s", output)
				assert.Contains(t, output, "transition references unknown state 'missing_target'")
			})
		}
	})
}

func TestValidateDirectoryPreservesValidNeighborsAndReturnsFailure(t *testing.T) {
	root := t.TempDir()
	workflowDir := filepath.Join(root, "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o755))
	writeValidationWorkflow(t, workflowDir, "valid-neighbor", "")
	const missingPlugin = "missing-mixed-directory-prerequisite"
	writeValidationWorkflow(
		t,
		workflowDir,
		"failing-neighbor",
		"requires:\n  plugins:\n    "+missingPlugin+": \">=1.0.0\"\n",
	)
	storageDir := isolateValidationCommand(t, root, workflowDir)

	output, err := executeAutoFacadeCommand(t, []string{
		"--no-color",
		"--storage=" + storageDir,
		"validate",
		"--dir",
		workflowDir,
	})

	require.EqualError(t, err, "1 of 2 workflow(s) failed validation")
	assert.Contains(t, output, "OK    valid-neighbor")
	assert.Contains(t, output, "FAIL  failing-neighbor")
	assert.Contains(t, output, missingPlugin)
}

func writeValidationWorkflow(t *testing.T, dir, name, requirements string) {
	t.Helper()
	definition := "name: " + name + "\n" + requirements + `states:
  initial: done
  done:
    type: terminal
    status: success
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(definition), 0o600))
}

func writeInvalidTransitionWorkflow(t *testing.T, dir, name string) {
	t.Helper()
	definition := "name: " + name + `
states:
  initial: route
  route:
    type: step
    command: echo route
    transitions:
      - goto: missing_target
  done:
    type: terminal
    status: success
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(definition), 0o600))
}

func isolateValidationCommand(t *testing.T, root, workflowDir string) string {
	t.Helper()
	pluginsDir := filepath.Join(root, "plugins")
	claudeConfigDir := filepath.Join(root, "claude")
	configDir := filepath.Join(root, validationConfigCanary)
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(claudeConfigDir, "plugins"), 0o755))
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(claudeConfigDir, "plugins", "installed_plugins.json"),
		[]byte(`{"version":2,"plugins":{"unrelated@private":[{"scope":"user","installPath":"/private/`+validationConfigCanary+`"}]}}`),
		0o600,
	))
	configPath := filepath.Join(configDir, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("{}\n"), 0o600))

	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeConfigDir)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowDir)
	t.Setenv("AWF_CONFIG_PATH", configPath)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("VALIDATION_SECRET", validationSecretCanary)
	t.Setenv("VALIDATION_TOKEN", validationTokenCanary)
	t.Chdir(root)
	return filepath.Join(root, "storage")
}

func prerequisiteValidationArgs(t *testing.T, mode, name, requirements string, skipPlugins bool) []string {
	t.Helper()
	root := t.TempDir()
	workflowDir := filepath.Join(root, "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o755))
	writeValidationWorkflow(t, workflowDir, name, requirements)
	storageDir := isolateValidationCommand(t, root, workflowDir)
	return validationCommandArgs(mode, storageDir, workflowDir, name, skipPlugins)
}

func validationCommandArgs(mode, storageDir, workflowDir, workflowName string, skipPlugins bool) []string {
	args := []string{"--no-color", "--storage=" + storageDir, "validate"}
	if mode == "directory" {
		args = append(args, "--dir", workflowDir)
	} else {
		args = append(args, workflowName)
	}
	if skipPlugins {
		args = append(args, "--skip-plugins")
	}
	return args
}

func executeAutoFacadeCommandCapturingHost(t *testing.T, args []string) (string, error, string) {
	t.Helper()
	hostLog, err := os.CreateTemp(t.TempDir(), "validation-host-*.log")
	require.NoError(t, err)
	previousStderr := os.Stderr
	previousLogWriter := log.Writer()
	restored := false
	restore := func() {
		if restored {
			return
		}
		log.SetOutput(previousLogWriter)
		os.Stderr = previousStderr
		require.NoError(t, hostLog.Close())
		restored = true
	}
	t.Cleanup(restore)
	os.Stderr = hostLog
	log.SetOutput(hostLog)

	output, commandErr := executeAutoFacadeCommand(t, args)
	restore()
	return output, commandErr, string(requireReadFile(t, hostLog.Name()))
}

func assertValidationCanariesAbsent(t *testing.T, commandOutput, errorOutput, hostOutput string) {
	t.Helper()
	for _, canary := range []string{validationSecretCanary, validationTokenCanary, validationConfigCanary} {
		assert.NotContains(t, commandOutput, canary, "command output exposed a canary")
		assert.NotContains(t, errorOutput, canary, "returned error exposed a canary")
		assert.NotContains(t, hostOutput, canary, "host output exposed a canary")
	}
}

func executeAutoFacadeCommand(t *testing.T, args []string) (string, error) {
	t.Helper()
	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupCommand := sync.OnceFunc(cleanup)
	t.Cleanup(cleanupCommand)
	output := new(bytes.Buffer)
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	cleanupCommand()
	return output.String(), err
}

func installCurrentTestExecutable(t *testing.T, destination string) {
	t.Helper()
	source, err := os.Executable()
	require.NoError(t, err)
	copyFile(t, source, destination+".tmp", 0o755)
	require.NoError(t, os.Rename(destination+".tmp", destination))
}

func copyFile(t *testing.T, source, destination string, mode os.FileMode) {
	t.Helper()
	in, err := os.Open(source) //nolint:gosec // test-owned fixture path
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // test-owned destination
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
	require.NoError(t, os.Chmod(destination, mode))
}

func requireReadFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path) //nolint:gosec // test-owned fixture path
	require.NoError(t, err)
	return contents
}

func TestValidateCommand_NoArgs(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"validate"})

	err := cmd.Execute()
	if err == nil {
		t.Error("expected error when no workflow name provided")
	}
}

func TestValidateCommand_NotFound(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"validate", "nonexistent-workflow"})

	err := cmd.Execute()
	if err == nil {
		t.Error("expected error for nonexistent workflow")
	}
}

func TestValidateCommand_Exists(t *testing.T) {
	cmd := cli.NewRootCommand()

	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "validate" {
			found = true
			break
		}
	}

	if !found {
		t.Error("expected root command to have 'validate' subcommand")
	}
}

func TestValidateCommand_Help(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"validate", "--help"})

	err := cmd.Execute()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "Validate") {
		t.Errorf("expected help text, got: %s", output)
	}
}
