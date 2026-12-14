//go:build integration

// Feature: 25
// Feature: F113
// Feature: 498
package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	recordingOperationsEnv = "AWF_RECORDING_OPERATIONS"
	recordingFailureEnv    = "AWF_RECORDING_FAILURE"
	recordingModeEnv       = "AWF_RECORDING_MODE"
	recordingPathEnv       = "AWF_RECORDING_PATH"
	recordingCredential    = "adapter-credential-output-canary"
)

type notifierAdapterRecord struct {
	Adapter   string         `json:"adapter"`
	Operation string         `json:"operation"`
	Inputs    map[string]any `json:"inputs"`
}

type notifierRunFixture struct {
	root          string
	repoRoot      string
	workflowDir   string
	storageDir    string
	recordPath    string
	lifecyclePath string
	hostLogPath   string
	pluginLogDir  string
	pluginID      string
	workflowName  string
}

func TestInteractiveRunDispatchesNotifierThroughAutonomousPlugin(t *testing.T) {
	setup := func(t *testing.T) notifierRunFixture {
		t.Helper()
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writeSingleOperationWorkflow(t, "notifier.send",
			"      backend: "+fixture.pluginID+"\n      channel: alerts\n      text: interactive-payload-output-canary\n")
		return fixture
	}

	t.Run("cancellation", func(t *testing.T) {
		fixture := setup(t)

		output, err := fixture.executeInteractive(t, "s\na\n")
		require.NoError(t, err, output)
		assert.Empty(t, fixture.readLifecycle(t), "preview cancellation must not start either plugin process")
		assert.Empty(t, fixture.readRecords(t), "preview cancellation must not dispatch the adapter")
		assert.Contains(t, output, "Type: operation")
		fixture.assertConfidential(t, output, []string{"interactive-payload-output-canary", recordingCredential})
	})

	t.Run("confirmation", func(t *testing.T) {
		fixture := setup(t)

		output, err := fixture.executeInteractive(t, "c\nc\n")
		require.NoError(t, err, output)
		assert.ElementsMatch(t, []string{"notifier", fixture.pluginID}, fixture.readLifecycle(t),
			"confirmation must start the shared notifier and adapter lifecycle exactly once")
		records := fixture.readRecords(t)
		require.Len(t, records, 1, "confirmation must dispatch exactly once")
		assert.Equal(t, "send", records[0].Operation)

		execution := fixture.loadExecution(t)
		assert.Equal(t, "message-001", execution.States["invoke"].Response["message_id"])
		assert.Equal(t, "alerts", execution.States["invoke"].Response["channel"])
		fixture.assertConfidential(t, output, []string{"interactive-payload-output-canary", recordingCredential})
	})
}

func TestRunCommandDispatchesNotifierOperationsThroughAutonomousPlugin(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send", "update", "react", "upload"})
	fixture.writePluginDefaults(t, "recording", "default-channel-output-canary")
	fixture.writeWorkflow(t, `
  initial: send
  send:
    type: operation
    operation: notifier.send
    inputs:
      text: "payload ; $(printf injected) ' quoted"
    on_success: update
  update:
    type: operation
    operation: notifier.update
    inputs:
      message_id: message-existing
      text: "updated | & payload"
    on_success: react
  react:
    type: operation
    operation: notifier.react
    inputs:
      message_id: message-existing
      emoji: ":white_check_mark:"
    on_success: upload
  upload:
    type: operation
    operation: notifier.upload
    inputs:
      filename: report.txt
      content: "content > /tmp/not-created"
    on_success: done
  done:
    type: terminal
    status: success
`)

	output, err := fixture.execute(t)
	require.NoError(t, err, output)
	records := fixture.readRecords(t)
	require.Len(t, records, 4)
	assert.Equal(t, []string{"send", "update", "react", "upload"}, recordOperations(records))
	for _, record := range records {
		assert.Equal(t, fixture.pluginID, record.Adapter)
		assert.Equal(t, "default-channel-output-canary", record.Inputs["channel"])
		assert.NotContains(t, record.Inputs, "backend")
	}
	assert.Equal(t, "payload ; $(printf injected) ' quoted", records[0].Inputs["text"])
	assert.Equal(t, "content > /tmp/not-created", records[3].Inputs["content"])

	execution := fixture.loadExecution(t)
	assert.Equal(t, "message-001", execution.States["send"].Response["message_id"])
	assert.Equal(t, "default-channel-output-canary", execution.States["send"].Response["channel"])
	assert.Equal(t, "message-updated-001", execution.States["update"].Response["message_id"])
	assert.Equal(t, true, execution.States["react"].Response["ok"])
	assert.Equal(t, "file-001", execution.States["upload"].Response["file_id"])
	assert.Equal(t, "https://recording.invalid/file-001", execution.States["upload"].Response["permalink"])
	fixture.assertConfidential(t, output, []string{
		"payload ; $(printf injected) ' quoted", "updated | & payload",
		"content > /tmp/not-created", recordingCredential,
	})

	t.Run("simultaneous same-target calls stay isolated", func(t *testing.T) {
		t.Chdir(fixture.repoRoot)
		parallelFixture := newNotifierRunFixture(t, []string{"send"})
		parallelFixture.writePluginDefaults(t, parallelFixture.pluginID, "parallel-channel")
		parallelFixture.writeWorkflow(t, `
  initial: fanout
  fanout:
    type: parallel
    strategy: all_succeed
    max_concurrent: 2
    parallel:
      - first
      - second
    on_success: done
  first:
    type: operation
    operation: notifier.send
    inputs:
      text: parallel-first-input
    on_success: done
  second:
    type: operation
    operation: notifier.send
    inputs:
      text: parallel-second-input
    on_success: done
  done:
    type: terminal
    status: success
`)

		parallelOutput, parallelErr := parallelFixture.execute(t)
		require.NoError(t, parallelErr, parallelOutput)
		records := parallelFixture.readRecords(t)
		require.Len(t, records, 2)
		texts := []string{fmt.Sprint(records[0].Inputs["text"]), fmt.Sprint(records[1].Inputs["text"])}
		assert.ElementsMatch(t, []string{"parallel-first-input", "parallel-second-input"}, texts)
		for _, record := range records {
			assert.Equal(t, parallelFixture.pluginID, record.Adapter)
			assert.Equal(t, "parallel-channel", record.Inputs["channel"])
		}
		parallelFixture.assertConfidential(t, parallelOutput, []string{
			"parallel-first-input", "parallel-second-input", recordingCredential,
		})
	})
}

func TestValidateCommandUsesInstalledNotifierSchema(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send"})
	fixture.writePluginDefaults(t, fixture.pluginID, "plugin-default-channel")
	fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: local only\n")

	output, err := executeAutoFacadeCommand(t, []string{
		"--storage", fixture.storageDir, "--no-color", "validate", fixture.workflowName,
	})
	require.NoError(t, err, output)
	assert.Contains(t, output, "is valid")
	assert.Empty(t, fixture.readRecords(t), "validation must not invoke the adapter")
}

func TestRunCommandAppliesNotifierDefaultsAndPreservesRichPayload(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send"})
	overridePluginID := installRecordingNotifierAdapter(t, fixture.root, fixture.repoRoot, "recording-override", []string{"send"})
	fixture.writePluginDefaults(t, fixture.pluginID, "default-channel-output-canary")
	fixture.writeWorkflow(t, `
  initial: defaulted
  defaulted:
    type: operation
    operation: notifier.send
    inputs:
      text: "default-payload-output-canary ; $HOME"
      rich:
        card:
          title: "rich-title-output-canary"
          actions:
            - label: ""
              command: "$(touch should-not-exist)"
    on_success: overridden
  overridden:
    type: operation
    operation: notifier.send
    inputs:
      backend: recording-override
      channel: explicit-channel
      text: override-payload
      rich:
        nested:
          enabled: true
          count: 2
    on_success: done
  done:
    type: terminal
    status: success
`)

	output, err := fixture.execute(t)
	require.NoError(t, err, output)
	records := fixture.readRecords(t)
	require.Len(t, records, 2)
	assert.Equal(t, []string{fixture.pluginID, overridePluginID}, recordAdapters(records))
	assert.Equal(t, "default-channel-output-canary", records[0].Inputs["channel"])
	assert.Equal(t, "explicit-channel", records[1].Inputs["channel"])
	assert.Equal(t, map[string]any{
		"card": map[string]any{
			"title": "rich-title-output-canary",
			"actions": []any{map[string]any{
				"label":   "",
				"command": "$(touch should-not-exist)",
			}},
		},
	}, records[0].Inputs["rich"])
	assert.Equal(t, map[string]any{
		"nested": map[string]any{"enabled": true, "count": float64(2)},
	}, records[1].Inputs["rich"])

	execution := fixture.loadExecution(t)
	assert.Equal(t, "default-channel-output-canary", execution.States["defaulted"].Response["channel"])
	assert.Equal(t, "explicit-channel", execution.States["overridden"].Response["channel"])
	fixture.assertConfidential(t, output, []string{
		"default-payload-output-canary", "rich-title-output-canary",
		"$(touch should-not-exist)", recordingCredential,
	})
}

func TestRunCommandResolvesInterpolatedNotifierBackendThroughAutonomousPlugin(t *testing.T) {
	tests := []struct {
		name      string
		backend   string
		wantError bool
	}{
		{name: "authorized target", backend: "recording"},
		{name: "unauthorized target", backend: "recording-denied", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newNotifierRunFixture(t, []string{"send"})
			installRecordingNotifierAdapter(t, fixture.root, fixture.repoRoot, "recording-denied", []string{"send"})
			fixture.writePluginDefaults(t, fixture.pluginID, "alerts")
			contents := "name: " + fixture.workflowName + "\nversion: \"1.0\"\ninputs:\n  - name: backend\n    type: string\n    required: true\nstates:\n  initial: invoke\n  invoke:\n    type: operation\n    operation: notifier.send\n    inputs:\n      backend: \"{{inputs.backend}}\"\n      text: interpolation-payload-output-canary\n    on_success: done\n  done:\n    type: terminal\n    status: success\n"
			require.NoError(t, os.WriteFile(filepath.Join(fixture.workflowDir, fixture.workflowName+".yaml"), []byte(contents), 0o600))

			output, err := fixture.executeWithArgs(t, []string{"--input", "backend=" + tt.backend})
			if tt.wantError {
				require.Error(t, err)
				assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
				assert.Empty(t, fixture.readRecords(t), "authorization denial must precede invocation")
			} else {
				require.NoError(t, err, output)
				records := fixture.readRecords(t)
				require.Len(t, records, 1)
				assert.Equal(t, fixture.pluginID, records[0].Adapter)
			}
			fixture.assertConfidential(t, output, []string{"interpolation-payload-output-canary", recordingCredential})
		})
	}
}

func TestRunCommandReportsMissingUnauthorizedOrUnavailableNotifierTarget(t *testing.T) {
	const (
		payloadCanary = "failure-payload-output-canary"
		tokenCanary   = "failure-token-output-canary"
		channelCanary = "failure-channel-output-canary"
		encodedCanary = "ZW5jb2RlZC1pbnB1dC1vdXRwdXQtY2FuYXJ5"
		rawCanary     = "raw-transport-output-canary"
	)
	confidentialCanaries := []string{payloadCanary, tokenCanary, channelCanary, encodedCanary, rawCanary, recordingCredential}
	// Invalid backends must be rejected before adapter invocation.
	for _, tt := range []struct {
		name, configBackend, backendYAML, reason string
		exitCode                                 int
	}{
		{"missing defaultless backend", "", "", `required field "backend" is missing or empty`, cli.ExitUser},
		{"blank backend", "recording", "      backend: \" \"\n", `invalid field steps.invoke.inputs.backend`, cli.ExitUser},
		{"wrong type backend", "recording", "      backend: 7\n", `invalid field steps.invoke.inputs.backend`, cli.ExitUser},
		{"dotted backend", "recording", "      backend: bad.backend\n", `invalid field steps.invoke.inputs.backend`, cli.ExitUser},
		{"reserved backend", "recording", "      backend: notifier\n", `invalid field steps.invoke.inputs.backend`, cli.ExitUser},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newNotifierRunFixture(t, []string{"send"})
			installRecordingNotifierAdapter(t, fixture.root, fixture.repoRoot, "recording-fallback", []string{"send"})
			configBackend := tt.configBackend
			if configBackend == "recording" {
				configBackend = "failure-backend-output-canary"
			}
			fixture.writePluginDefaults(t, configBackend, channelCanary)
			fixture.writeSingleOperationWorkflow(t, "notifier.send", tt.backendYAML+
				"      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")

			output, err := fixture.execute(t)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.reason)
			assert.Equal(t, tt.exitCode, commandExitCode(t, err))
			assert.Empty(t, fixture.readRecords(t), "validation must precede adapter invocation")
			fixture.assertNoOperationResult(t)
			fixture.assertConfidential(t, output, append(confidentialCanaries, configBackend))
		})
	}

	t.Run("missing adapter", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, nil)
		fixture.removePlugin(t)
		fixture.writePluginDefaults(t, "recording", channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeTargetMissing, "plugin delegation target is unavailable")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		assert.Empty(t, fixture.readRecords(t))
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("disabled adapter", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, "alerts")
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: payload\n")

		output, err := fixture.execute(t)
		require.NoError(t, err, output)
		before := fixture.readRecords(t)
		require.Len(t, before, 1)
		assert.Equal(t, "send", before[0].Operation)

		cmd := cli.NewRootCommand()
		cmd.SetArgs([]string{"plugin", "disable", fixture.pluginID, "--storage", fixture.storageDir})
		require.NoError(t, cmd.Execute())

		output, err = fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeDisabled, "plugin delegation target is disabled")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		assert.Equal(t, before, fixture.readRecords(t), "disabled adapter must not receive another call")
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("unsupported adapter operation", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.update", "      message_id: message-001\n      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeOperationUnknown, "plugin delegation operation is unknown")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		assert.Empty(t, fixture.readRecords(t))
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("manifest denied adapter", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writeNotifierAllowList(t, []string{"recording-fallback.send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeDenied, "plugin delegation is denied")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		assert.Empty(t, fixture.readRecords(t))
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("transport failing adapter", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")
		t.Setenv(recordingModeEnv, "transport")
		t.Setenv(recordingFailureEnv, rawCanary)

		output, err := fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("malformed adapter response", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")
		t.Setenv(recordingModeEnv, "malformed")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assertDelegationFailure(t, err, sdk.DelegationErrorCodeTargetUnavailable, "invalid delegation response")
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		fixture.assertNoOperationResult(t)
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("structured business failure", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: "+payloadCanary+"\n      token: "+tokenCanary+"\n")
		t.Setenv(recordingModeEnv, "business")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
		assert.Contains(t, err.Error(), "notification adapter operation failed")
		assert.NotContains(t, err.Error(), string(sdk.DelegationErrorCodeTargetUnavailable))
		assert.Equal(t, "step invoke: notification adapter operation failed", err.Error())
		fixture.assertConfidential(t, output, confidentialCanaries)
	})

	t.Run("empty required value", func(t *testing.T) {
		fixture := newNotifierRunFixture(t, []string{"send"})
		fixture.writePluginDefaults(t, fixture.pluginID, channelCanary)
		fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: \"\"\n")

		output, err := fixture.execute(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "text")
		assert.Empty(t, fixture.readRecords(t))
		fixture.assertConfidential(t, output, confidentialCanaries)
	})
}

func TestRunCommandReportsNotifierAdapterFailure(t *testing.T) {
	fixture := newNotifierRunFixture(t, []string{"send"})
	fixture.writePluginDefaults(t, fixture.pluginID, "failure-channel")
	fixture.writeSingleOperationWorkflow(t, "notifier.send", "      text: failure-payload-output-canary\n")
	t.Setenv(recordingModeEnv, "echo-input-error")

	output, err := fixture.execute(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "notification adapter operation failed")
	assert.NotContains(t, err.Error(), "failure-payload-output-canary")
	assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
	records := fixture.readRecords(t)
	require.Len(t, records, 1)
	assert.Equal(t, "send", records[0].Operation)
	fixture.assertConfidential(t, output, []string{"failure-payload-output-canary", recordingCredential})
}

func newNotifierRunFixture(t *testing.T, operations []string) notifierRunFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and executes an external recording adapter")
	}
	root := t.TempDir()
	repoRoot, err := findRepoRoot()
	require.NoError(t, err)
	fixture := notifierRunFixture{
		root:          root,
		repoRoot:      repoRoot,
		workflowDir:   filepath.Join(root, "workflows"),
		storageDir:    filepath.Join(root, "storage"),
		recordPath:    filepath.Join(root, "adapter-records.jsonl"),
		lifecyclePath: filepath.Join(root, "plugin-lifecycle.jsonl"),
		hostLogPath:   filepath.Join(root, "host-audit.jsonl"),
		pluginLogDir:  filepath.Join(root, "plugin-logs"),
		workflowName:  "notifier-public-dispatch",
	}
	require.NoError(t, os.MkdirAll(fixture.workflowDir, 0o700))
	require.NoError(t, os.MkdirAll(fixture.pluginLogDir, 0o700))
	fixture.pluginID = installRecordingNotifierAdapter(t, root, fixture.repoRoot, "recording", operations)
	installAutonomousNotifier(t, root, fixture.repoRoot)
	t.Setenv("AWF_PLUGINS_PATH", filepath.Join(root, "plugins"))
	t.Setenv("AWF_WORKFLOWS_PATH", fixture.workflowDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("AWF_AUDIT_LOG", fixture.hostLogPath)
	t.Setenv(recordingPathEnv, fixture.recordPath)
	t.Setenv("AWF_RECORDING_LIFECYCLE_PATH", fixture.lifecyclePath)
	t.Setenv("AWF_RECORDING_PLUGIN_LOG_DIR", fixture.pluginLogDir)
	t.Setenv(recordingOperationsEnv, strings.Join(operations, ","))
	t.Chdir(root)
	return fixture
}

func installAutonomousNotifier(t *testing.T, root, repoRoot string) {
	t.Helper()
	pluginDir := filepath.Join(root, "plugins", "notifier")
	require.NoError(t, os.MkdirAll(pluginDir, 0o700))
	const manifest = `name: notifier
version: 1.0.0
awf_version: ">=0.4.0"
capabilities:
  - operations
  - delegation
delegation:
  allow:
    - recording.send
    - recording.update
    - recording.react
    - recording.upload
    - recording-override.send
`
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o600))
	buildCtx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	buildDir := filepath.Join(root, "notifier-source")
	require.NoError(t, os.MkdirAll(buildDir, 0o700))
	moduleFile := fmt.Sprintf("module notifierfixture\n\ngo 1.24\n\nrequire github.com/awf-project/cli v0.0.0\n\nreplace github.com/awf-project/cli => %s\n", repoRoot)
	require.NoError(t, os.WriteFile(filepath.Join(buildDir, "go.mod"), []byte(moduleFile), 0o600))
	for _, name := range []string{"main.go", "plugin.go"} {
		source, readErr := os.ReadFile(filepath.Join(repoRoot, "plugins", "notifier", name)) //nolint:gosec // Repository-owned fixture source.
		require.NoError(t, readErr)
		require.NoError(t, os.WriteFile(filepath.Join(buildDir, name), source, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(buildDir, "malformed_response_fixture.go"), []byte(notifierMalformedResponseFixtureSource), 0o600))
	realBinary := filepath.Join(pluginDir, "awf-plugin-notifier.real")
	build := exec.CommandContext(
		buildCtx,
		"go", "build", "-mod=mod", "-o", realBinary, ".",
	)
	build.Dir = buildDir
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, string(buildOutput))
	writePluginLifecycleWrapper(t, filepath.Join(pluginDir, "awf-plugin-notifier"), realBinary, "notifier")
}

func writePluginLifecycleWrapper(t *testing.T, wrapperPath, realBinary, pluginName string) {
	t.Helper()
	contents := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q >> \"$AWF_RECORDING_LIFECYCLE_PATH\"\nlog_path=\"$AWF_RECORDING_PLUGIN_LOG_DIR\"/%q\nexec %q 2>> \"$log_path\"\n", pluginName, pluginName+".log", realBinary)
	require.NoError(t, os.WriteFile(wrapperPath, []byte(contents), 0o700)) //nolint:gosec // Test-owned executable fixture.
}

func writePluginStderrWrapper(t *testing.T, wrapperPath, realBinary, pluginName string) {
	t.Helper()
	contents := fmt.Sprintf("#!/bin/sh\nlog_path=\"$AWF_RECORDING_PLUGIN_LOG_DIR\"/%q\nexec %q 2>> \"$log_path\"\n", pluginName+".log", realBinary)
	require.NoError(t, os.WriteFile(wrapperPath, []byte(contents), 0o700)) //nolint:gosec // Test-owned executable fixture.
}

func installRecordingNotifierAdapter(t *testing.T, root, repoRoot, pluginName string, operations []string) string {
	t.Helper()
	const manifestTemplate = `name: %s
version: 1.0.0
awf_version: ">=0.1.0"
capabilities:
  - operations
config:
  adapter_credential:
    type: string
    default: adapter-credential-output-canary
`
	manifest := fmt.Sprintf(manifestTemplate, pluginName)
	var metadata struct {
		Name string `yaml:"name"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &metadata))
	require.NotEmpty(t, metadata.Name)
	pluginDir := filepath.Join(root, "plugins", metadata.Name)
	require.NoError(t, os.MkdirAll(pluginDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o600))
	if operations == nil {
		return metadata.Name
	}
	sourcePath := filepath.Join(root, "recording-plugin.go")
	source := strings.ReplaceAll(recordingNotifierAdapterSource, "__PLUGIN_NAME__", metadata.Name)
	require.NoError(t, os.WriteFile(sourcePath, []byte(source), 0o600))
	buildCtx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	realBinary := filepath.Join(pluginDir, "awf-plugin-"+metadata.Name+".real")
	build := exec.CommandContext(buildCtx, "go", "build", "-o", realBinary, sourcePath)
	build.Dir = repoRoot
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, string(buildOutput))
	writePluginStderrWrapper(t, filepath.Join(pluginDir, "awf-plugin-"+metadata.Name), realBinary, metadata.Name)
	return metadata.Name
}

func (f notifierRunFixture) removePlugin(t *testing.T) {
	t.Helper()
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, "plugins", f.pluginID)))
}

func (f notifierRunFixture) writePluginDefaults(t *testing.T, backend, channel string) {
	t.Helper()
	stateDir := filepath.Join(f.storageDir, "plugins")
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	state, err := json.Marshal(map[string]any{
		"notifier": map[string]any{
			"enabled": true,
			"config": map[string]string{
				"backend":         backend,
				"default_channel": channel,
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "plugins.json"), state, 0o600))
}

func (f notifierRunFixture) writeConfig(t *testing.T, backend, channel string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(f.root, ".awf"), 0o700))
	contents := fmt.Sprintf("notifier:\n  backend: %s\n  default_channel: %s\n", backend, channel)
	require.NoError(t, os.WriteFile(filepath.Join(f.root, ".awf", "config.yaml"), []byte(contents), 0o600))
}

func (f notifierRunFixture) writeNotifierAllowList(t *testing.T, operations []string) {
	t.Helper()
	var allow strings.Builder
	for _, operation := range operations {
		allow.WriteString("    - ")
		allow.WriteString(operation)
		allow.WriteByte('\n')
	}
	manifest := "name: notifier\nversion: 1.0.0\nawf_version: \">=0.4.0\"\ncapabilities:\n  - operations\n  - delegation\ndelegation:\n  allow:\n" + allow.String()
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "plugins", "notifier", "plugin.yaml"), []byte(manifest), 0o600))
}

func (f notifierRunFixture) writeWorkflow(t *testing.T, states string) {
	t.Helper()
	contents := "name: " + f.workflowName + "\nversion: \"1.0\"\nstates:\n" + states
	require.NoError(t, os.WriteFile(filepath.Join(f.workflowDir, f.workflowName+".yaml"), []byte(contents), 0o600))
}

func (f notifierRunFixture) writeSingleOperationWorkflow(t *testing.T, operation, inputs string) {
	t.Helper()
	f.writeWorkflow(t, "  initial: invoke\n  invoke:\n    type: operation\n    operation: "+operation+"\n    inputs:\n"+inputs+"    on_success: done\n  done:\n    type: terminal\n    status: success\n")
}

func (f notifierRunFixture) execute(t *testing.T) (string, error) {
	return f.executeWithArgs(t, nil)
}

func (f notifierRunFixture) executeWithArgs(t *testing.T, extraArgs []string) (string, error) {
	t.Helper()
	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupOnce := sync.OnceFunc(cleanup)
	t.Cleanup(cleanupOnce)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	args := []string{"--storage", f.storageDir, "--no-color", "run", f.workflowName}
	for _, arg := range extraArgs {
		args = append(args, arg)
	}
	cmd.SetArgs(args)
	execCtx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(execCtx)
	cleanupOnce()
	return output.String(), err
}

func (f notifierRunFixture) executeInteractive(t *testing.T, input string) (string, error) {
	t.Helper()
	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupOnce := sync.OnceFunc(cleanup)
	t.Cleanup(cleanupOnce)
	var output bytes.Buffer
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--storage", f.storageDir, "--no-color", "run", f.workflowName, "--interactive"})
	execCtx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(execCtx)
	cleanupOnce()
	return output.String(), err
}

func (f notifierRunFixture) loadExecution(t *testing.T) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(f.storageDir, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	execution, err := stateStore.Load(context.Background(), ids[0])
	require.NoError(t, err)
	return execution
}

func (f notifierRunFixture) assertNoOperationResult(t *testing.T) {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(f.storageDir, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(t, err)
	for _, id := range ids {
		execution, loadErr := stateStore.Load(context.Background(), id)
		require.NoError(t, loadErr)
		state, exists := execution.States["invoke"]
		if exists && state.Status == workflow.StatusFailed {
			assert.Empty(t, state.Response, "routing failures must not expose an operation result")
		}
	}
}

func (f notifierRunFixture) readRecords(t *testing.T) []notifierAdapterRecord {
	t.Helper()
	file, err := os.Open(f.recordPath) //nolint:gosec // test-owned path.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	defer file.Close()
	limited := io.LimitReader(file, 1<<20)
	scanner := bufio.NewScanner(limited)
	var records []notifierAdapterRecord
	for scanner.Scan() {
		var record notifierAdapterRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.NoError(t, scanner.Err())
	return records
}

func (f notifierRunFixture) readLifecycle(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.lifecyclePath) //nolint:gosec // Test-owned path.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Fields(string(data))
}

func (f notifierRunFixture) assertConfidential(t *testing.T, commandOutput string, canaries []string) {
	t.Helper()
	hostLog, err := os.ReadFile(f.hostLogPath) //nolint:gosec // test-owned path.
	if errors.Is(err, os.ErrNotExist) {
		hostLog = nil
	} else {
		require.NoError(t, err)
	}
	var pluginLogs []byte
	for _, pluginName := range f.readLifecycle(t) {
		path := filepath.Join(f.pluginLogDir, pluginName+".log")
		pluginLog, err := os.ReadFile(path) //nolint:gosec // test-owned path derived from fixture-owned plugin names.
		require.NoError(t, err, "started plugin %s must have captured stderr", pluginName)
		for _, logByte := range pluginLog {
			pluginLogs = append(pluginLogs, logByte)
		}
	}
	for _, canary := range canaries {
		if canary == "" {
			continue
		}
		assert.NotContains(t, commandOutput, canary)
		assert.NotContains(t, string(hostLog), canary)
		assert.NotContains(t, string(pluginLogs), canary)
	}
}

func recordOperations(records []notifierAdapterRecord) []string {
	operations := make([]string, len(records))
	for i := range records {
		operations[i] = records[i].Operation
	}
	return operations
}

func recordAdapters(records []notifierAdapterRecord) []string {
	adapters := make([]string, len(records))
	for i := range records {
		adapters[i] = records[i].Adapter
	}
	return adapters
}

func commandExitCode(t *testing.T, err error) int {
	t.Helper()
	var exitCoder interface{ ExitCode() int }
	require.ErrorAs(t, err, &exitCoder)
	return exitCoder.ExitCode()
}

func assertDelegationFailure(t *testing.T, err error, code sdk.DelegationErrorCode, message string) {
	t.Helper()
	assert.Contains(t, err.Error(), string(code)+": "+message)
}

const notifierMalformedResponseFixtureSource = `package main

import (
	"os"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
)

type malformedDelegationCodec struct{ encoding.CodecV2 }

func init() {
	if os.Getenv("AWF_RECORDING_MODE") == "malformed" {
		encoding.RegisterCodecV2(malformedDelegationCodec{CodecV2: encoding.GetCodecV2("proto")})
	}
}

func (c malformedDelegationCodec) Unmarshal(data mem.BufferSlice, value any) error {
	if err := c.CodecV2.Unmarshal(data, value); err != nil { return err }
	if response, ok := value.(*pluginv1.DelegateOperationResponse); ok {
		response.Result = nil
		response.ErrorCode = ""
		response.ErrorMessage = ""
	}
	return nil
}
`

const recordingNotifierAdapterSource = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
)

type recordingReplyFailureCodec struct {
	encoding.CodecV2
	cause error
}

func init() {
	if os.Getenv("AWF_RECORDING_MODE") == "transport" {
		encoding.RegisterCodecV2(recordingReplyFailureCodec{CodecV2: encoding.GetCodecV2("proto"), cause: errors.New(os.Getenv("AWF_RECORDING_FAILURE"))})
	}
}

func (c recordingReplyFailureCodec) Marshal(value any) (mem.BufferSlice, error) {
	if _, ok := value.(*pluginv1.ExecuteResponse); ok { return nil, c.cause }
	return c.CodecV2.Marshal(value)
}

type plugin struct{ sdk.BasePlugin }

func (p *plugin) Operations() []string {
	configured := strings.TrimSpace(os.Getenv("AWF_RECORDING_OPERATIONS"))
	if configured == "" { return nil }
	return strings.Split(configured, ",")
}

func (p *plugin) HandleOperation(_ context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	record, err := json.Marshal(map[string]any{"adapter": "__PLUGIN_NAME__", "operation": name, "inputs": inputs})
	if err != nil { return nil, err }
	record = append(record, '\n')
	if len(record) > 64*1024 { return nil, errors.New("record exceeds 64 KiB") }
	file, err := os.OpenFile(os.Getenv("AWF_RECORDING_PATH"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil { return nil, err }
	_, writeErr := file.Write(record)
	closeErr := file.Close()
	if writeErr != nil { return nil, writeErr }
	if closeErr != nil { return nil, closeErr }
	if failure := os.Getenv("AWF_RECORDING_FAILURE"); failure != "" { return nil, errors.New(failure) }
	if os.Getenv("AWF_RECORDING_MODE") == "echo-input-error" { return nil, fmt.Errorf("provider rejected notification: %v", inputs["text"]) }
	if os.Getenv("AWF_RECORDING_MODE") == "business" { return sdk.NewErrorResult("recording business failure"), nil }
	channel, _ := inputs["channel"].(string)
	switch name {
	case "send":
		return sdk.NewSuccessResult("sent", map[string]any{"message_id": "message-001", "channel": channel, "permalink": "https://recording.invalid/message-001"}), nil
	case "update":
		return sdk.NewSuccessResult("updated", map[string]any{"message_id": "message-updated-001"}), nil
	case "react":
		return sdk.NewSuccessResult("ok", map[string]any{"ok": true}), nil
	case "upload":
		return sdk.NewSuccessResult("uploaded", map[string]any{"file_id": "file-001", "permalink": "https://recording.invalid/file-001"}), nil
	default:
		return nil, errors.New("unsupported recording operation")
	}
}

func main() {
	if path := os.Getenv("AWF_RECORDING_LIFECYCLE_PATH"); path != "" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil { fatal(err) }
		if _, err = file.Write([]byte("__PLUGIN_NAME__\n")); err != nil { fatal(err) }
		if err = file.Close(); err != nil { fatal(err) }
	}
	sdk.Serve(&plugin{BasePlugin: sdk.BasePlugin{PluginName: "__PLUGIN_NAME__", PluginVersion: "1.0.0"}})
}

func fatal(err error) {
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
`
