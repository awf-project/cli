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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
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
	cmd := cli.NewRootCommand()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if input != nil {
		cmd.SetIn(input)
	}
	rootArgs := []string{"--storage", f.env.storageDir, "--no-color"}
	cmd.SetArgs(slices.Concat(rootArgs, args))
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
	data = []byte(string(data) + "requires:\n  plugins:\n    notifier: '>=1.0.0'\n")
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

func invalidGitHubBatchWorkflow(sibling string) string {
	return `name: invalid-github-batch
states:
  initial: target
  target:
    type: step
    command: printf 42
    on_success: probe
  probe:
    type: operation
    operation: github.batch
    inputs:
      operations:
        - name: github.add_comment
          inputs:
            repo: fixture/repository
            number: "{{.states.target.Output}}"
            body: fixture comment
        - ` + sibling + `
    on_success: done
  done:
    type: terminal
`
}

const ghRecordArguments = `#!/bin/sh
set -eu
record=$(mktemp "$GH_CALLS/call.XXXXXXXX")
printf '%s\0' "$@" > "$record"
`

func githubBatchFixture(t *testing.T) (rootCommandTestEnvironment, string) {
	t.Helper()
	return githubRecordingFixture(t, ghRecordArguments+`case "$1:$2:$3" in
 issue:view:42|issue:view:43)
  printf '{"number":%s,"title":"fixture issue %s","body":"","state":"OPEN","labels":[]}\n' "$3" "$3" ;;
 issue:view:99|issue:view:98) echo 'fixture failure' >&2; exit 1 ;;
 issue:view:95) printf 'private-body private-token private-argv %s\npermission denied\n' "$*" >&2; exit 23 ;;
 issue:view:97) echo 'permission denied' >&2; exit 1 ;;
 issue:view:96) : > "$GH_CALLS/third-admitted"; exec sleep 30 ;;
 issue:view:45)
  # With two workers, admission of the third read proves 97 was recorded.
  while ! test -f "$GH_CALLS/third-admitted"; do sleep 0.01; done
  printf '{"number":45,"title":"fixture issue 45","body":"","state":"OPEN","labels":[]}\n' ;;
 issue:edit:7) printf 'https://github.com/fixture/repository/issues/7\n' ;;
 issue:comment:9) echo "fixture failure: $5" >&2; exit 1 ;;
 issue:comment:8) : > "$GH_CALLS/started"; exec sleep 30 ;;
 issue:view:44)
  for i in $(seq 1 500); do test -f "$GH_CALLS/started" && break; sleep 0.01; done
  test -f "$GH_CALLS/started" || exit 65
  printf '{"number":44,"title":"fixture issue 44","body":"","state":"OPEN","labels":[]}\n' ;;
 *) exit 64 ;;
esac
`)
}

func githubRecordingFixture(t *testing.T, script string) (rootCommandTestEnvironment, string) {
	t.Helper()
	env := newRootCommandTestEnvironment(t)
	root := filepath.Dir(env.storageDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("AWF_PLUGINS_PATH", "")
	t.Setenv("GH_HOST", "")
	t.Setenv("AWF_MCP_PROXY_NO_PURGE", "1")
	installPreflightGH(t, root)
	calls := filepath.Join(root, "calls")
	require.NoError(t, os.Mkdir(calls, 0o700))
	t.Setenv("GH_CALLS", calls)
	path := filepath.Join(root, "gh")
	require.NoError(t, os.WriteFile(path+".tmp", []byte(script), 0o700))
	require.NoError(t, os.Rename(path+".tmp", path))
	return env, calls
}

func checkGitHubCalls(t *testing.T, dir string, expected []string) {
	t.Helper()
	records, err := os.ReadDir(dir)
	require.NoError(t, err)
	var targets []string
	for _, record := range records {
		if record.Name() == "started" || record.Name() == "third-admitted" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(dir, record.Name()))
		require.NoError(t, readErr)
		args := strings.Split(string(raw), "\x00")
		require.GreaterOrEqual(t, len(args), 4)
		require.Empty(t, args[len(args)-1])
		args = args[:len(args)-1]
		target := args[2]
		want := []string{"issue", "view", target, "--json", "number,title,body,state,labels", "--repo", "fixture/repository"}
		switch target {
		case "7":
			want = []string{"issue", "edit", "7", "--add-label", "bug", "--repo", "fixture/repository"}
		case "8", "9":
			want = []string{"issue", "comment", target, "--body", "fixture comment", "--repo", "fixture/repository"}
		}
		require.True(t, slices.Equal(want, args), "unexpected gh invocation")
		targets = append(targets, target)
	}
	assert.ElementsMatch(t, expected, targets)
}

func checkSavedBatch(t *testing.T, response map[string]any, names, statuses []string) []map[string]any {
	t.Helper()
	counts := map[string]float64{"total": float64(len(statuses)), "skipped": 0, "succeeded": 0, "failed": 0, "cancelled": 0}
	for _, status := range statuses {
		counts[status]++
	}
	assert.Len(t, response, 6)
	for key, count := range counts {
		assert.Equal(t, count, response[key], key)
	}
	raw, ok := response["results"].([]any)
	require.True(t, ok)
	require.Len(t, raw, len(statuses))
	slots := make([]map[string]any, len(raw))
	for i, value := range raw {
		slot, object := value.(map[string]any)
		require.True(t, object)
		slots[i] = slot
		assert.Len(t, slot, 6)
		assert.Equal(t, float64(i), slot["index"])
		assert.Equal(t, names[i], slot["name"])
		assert.Equal(t, statuses[i], slot["status"])
		assert.Equal(t, statuses[i] == "succeeded", slot["Success"])
		outputs, object := slot["Outputs"].(map[string]any)
		require.True(t, object)
		diagnostic, text := slot["Error"].(string)
		require.True(t, text)
		switch statuses[i] {
		case "skipped":
			assert.Empty(t, outputs)
		case "succeeded":
			assert.Empty(t, diagnostic)
		case "failed", "cancelled":
			assert.NotEmpty(t, diagnostic)
		}
	}
	return slots
}

func TestGitHubWorkflowRejectsInvalidBatchBeforeWrites(t *testing.T) {
	const name = "invalid-github-batch"
	const read = "name: github.get_issue\n          inputs: {number: 42, repo: fixture/repository}"
	for _, tc := range []struct {
		name, target, sibling, option, diagnostic, field string
		index                                            int
	}{
		{"non object", "42", "malformed", "", "operations[1]", "object", 1},
		{"fractional write", "42", "name: github.add_labels\n          inputs: {number: 1.5, labels: [bug]}", "", "operations[1]", "positive integer", 1},
		{"invalid concurrency", "42", read, "concurrency: 0", "concurrency", "positive integer", -1},
		{"state derived target", "1.5", read, "", "operations[0]", "positive integer", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, calls := githubBatchFixture(t)
			source := invalidGitHubBatchWorkflow(tc.sibling)
			source = strings.Replace(source, "printf 42", "printf "+tc.target, 1)
			if tc.option != "" {
				source = strings.Replace(source, "      operations:", "      "+tc.option+"\n      operations:", 1)
			}
			env.writeWorkflow(t, name, source)
			_, err := env.execute(t, t.Context(), name)
			checkGitHubCalls(t, calls, nil)
			require.ErrorContains(t, err, tc.diagnostic)
			require.ErrorContains(t, err, tc.field)
			if tc.option != "" {
				assert.Equal(t, cli.ExitUser, commandExitCode(t, err))
				return
			}
			assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
			execution := env.loadExecutionByWorkflowName(t, name)
			require.Equal(t, workflow.StatusFailed, execution.Status)
			target := execution.States["target"]
			require.Equal(t, workflow.StatusCompleted, target.Status)
			require.Equal(t, tc.target, target.Output)
			probe := execution.States["probe"]
			require.Equal(t, workflow.StatusFailed, probe.Status)
			require.NotEmpty(t, probe.Error)
			names := []string{"github.add_comment", "github.get_issue"}
			if tc.sibling == "malformed" {
				names[1] = ""
			} else if strings.Contains(tc.sibling, "add_labels") {
				names[1] = "github.add_labels"
			}
			slots := checkSavedBatch(t, probe.Response, names, []string{"skipped", "skipped"})
			for i, slot := range slots {
				if i != tc.index {
					assert.Empty(t, slot["Error"])
					continue
				}
				diagnostic := slot["Error"].(string)
				assert.Contains(t, diagnostic, tc.diagnostic)
				assert.Contains(t, diagnostic, tc.field)
				assert.ErrorContains(t, err, diagnostic)
				if tc.sibling == "malformed" {
					assert.Contains(t, diagnostic, `field "operations"`)
					assert.Contains(t, diagnostic, "provide an object with name and inputs")
				}
			}
		})
	}
}

func githubOutcomeWorkflow(strategy string, targets []string, concurrency int, consume bool) (string, []string) {
	initial := "probe"
	var steps strings.Builder
	if consume {
		initial = "fetch_issue"
		steps.WriteString(`  fetch_issue:
    type: operation
    operation: github.get_issue
    inputs: {number: 42, repo: fixture/repository}
    on_success: consume
  consume:
    type: step
    command: 'printf "%s" "{{.states.fetch_issue.Response.number}} {{.states.fetch_issue.Response.title}}"'
    on_success: probe
`)
	}
	fmt.Fprintf(&steps, "  probe:\n    type: operation\n    operation: github.batch\n    inputs:\n      strategy: %s\n      concurrency: %d\n      operations:\n", strategy, concurrency)
	names := make([]string, len(targets))
	for i, target := range targets {
		names[i] = "github.get_issue"
		extra := ""
		switch target {
		case "7":
			names[i] = "github.add_labels"
			extra = ", labels: [bug]"
		case "8", "9":
			names[i] = "github.add_comment"
			extra = ", body: fixture comment"
		}
		fmt.Fprintf(&steps, "        - name: %s\n          inputs: {number: %s, repo: fixture/repository%s}\n", names[i], target, extra)
	}
	steps.WriteString("    on_success: done\n  done:\n    type: terminal\n")
	return "name: batch-outcomes\nstates:\n  initial: " + initial + "\n" + steps.String(), names
}

func githubWriteFixture(t *testing.T) (rootCommandTestEnvironment, string) {
	t.Helper()
	env, calls := githubRecordingFixture(t, ghRecordArguments+`case "$1:$2:$3:$4" in
 issue:create:--title:private-first) printf 'https://github.com/owner/private-repo/issues/42\n' ;;
 issue:create:--title:private-second)
  : > "$GH_CALLS/pending"
  /bin/mv "$GH_CALLS/pending" "$GH_CALLS/mutated"
  exec /bin/sleep 30 ;;
 issue:create:--title:private-ambiguous) printf 'private-stdout\n' ;;
 pr:create:--title:private-new) printf 'https://github.com/owner/private-repo/pull/23\n' ;;
 pr:create:--title:private-existing|pr:create:--title:private-failed)
  echo 'private-stderr private-token' >&2
  echo 'a pull request for branch "private-head" into branch "private-base" already exists:' >&2
  exit 1 ;;
 pr:view:private-head:--json) printf '{"number": 24, "url": "https://github.com/owner/private-repo/pull/24"}\n' ;;
 pr:view:private-failed:--json)
  printf '{"number": 24, "url": "private-lookup-json"}\n'
  echo 'private-stderr private-token' >&2
  exit 23 ;;
 issue:edit:42:--add-label) exit 0 ;;
 issue:comment:42:--body) printf 'https://github.com/owner/private-repo/issues/42#issuecomment-123456\n' ;;
 issue:comment:23:--body) printf 'https://github.com/owner/private-repo/pull/23\n' ;;
 *) exit 64 ;;
esac
`)
	found, err := exec.LookPath("gh")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(env.storageDir), "gh"), found)
	return env, calls
}

func assertGitHubWriteCalls(t *testing.T, dir string, expected ...[]string) {
	t.Helper()
	records, err := os.ReadDir(dir)
	require.NoError(t, err)
	var actual []string
	for _, record := range records {
		if record.Name() == "mutated" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(dir, record.Name()))
		require.NoError(t, readErr)
		actual = append(actual, string(raw))
	}
	var want []string
	for _, args := range expected {
		want = append(want, strings.Join(args, "\x00")+"\x00")
	}
	slices.Sort(actual)
	slices.Sort(want)
	assert.True(t, slices.Equal(want, actual), "unexpected gh argv or number of invocations (got %d, want %d)", len(actual), len(want))
}

func assertSafeWriteDiagnostics(t *testing.T, messages ...string) {
	t.Helper()
	for _, msg := range messages {
		for _, private := range []string{"private-", "--repo", "--body", "--head", "--base", "--title", "number,url", "issuecomment-123456", "{\"number\":"} {
			assert.False(t, strings.Contains(msg, private), "private data in write diagnostics")
		}
	}
}

func TestGitHubWorkflowConfirmsWrites(t *testing.T) {
	const name = "confirmed-writes"
	env, calls := githubWriteFixture(t)
	env.writeWorkflow(t, name, `name: confirmed-writes
states:
  initial: issue
  issue:
    type: operation
    operation: github.create_issue
    inputs: {title: private-first, repo: owner/private-repo, labels: [bug, help], assignees: [ana, lee]}
    on_success: labels
  labels:
    type: operation
    operation: github.add_labels
    inputs: {number: 42, labels: [bug, help], repo: owner/private-repo}
    on_success: comment
  comment:
    type: operation
    operation: github.add_comment
    inputs: {number: 42, body: private-body, repo: owner/private-repo}
    on_success: create
  create:
    type: operation
    operation: github.create_pr
    inputs: {title: private-new, head: private-new-head, base: private-base, body: private-body, draft: true, repo: owner/private-repo}
    on_success: reply
  reply:
    type: operation
    operation: github.add_comment
    inputs: {number: 23, body: private-body, repo: owner/private-repo}
    on_success: lookup
  lookup:
    type: operation
    operation: github.create_pr
    inputs: {title: private-existing, head: private-head, base: private-base, repo: owner/private-repo}
    on_success: done
  done:
    type: terminal
`)
	output, err := env.executeArgs(t, t.Context(), "--verbose", "--log-level=debug", "run", name, "--skip-plugins")
	assertSafeWriteDiagnostics(t, output)
	assert.Contains(t, output, "executing github operation")
	assert.NoError(t, err)
	assertGitHubWriteCalls(t, calls,
		[]string{"issue", "create", "--title", "private-first", "--body", "", "--repo", "owner/private-repo", "--label", "bug", "--label", "help", "--assignee", "ana", "--assignee", "lee"},
		[]string{"issue", "edit", "42", "--add-label", "bug", "--add-label", "help", "--repo", "owner/private-repo"},
		[]string{"issue", "comment", "42", "--body", "private-body", "--repo", "owner/private-repo"},
		[]string{"pr", "create", "--title", "private-new", "--head", "private-new-head", "--base", "private-base", "--body", "private-body", "--repo", "owner/private-repo", "--draft"},
		[]string{"issue", "comment", "23", "--body", "private-body", "--repo", "owner/private-repo"},
		[]string{"pr", "create", "--title", "private-existing", "--head", "private-head", "--base", "private-base", "--body", "", "--repo", "owner/private-repo"},
		[]string{"pr", "view", "private-head", "--json", "number,url", "--repo", "owner/private-repo"})
	state := env.loadExecutionByWorkflowName(t, name)
	assertPersistedExecution(t, state, workflow.StatusCompleted)
	const issue = "https://github.com/owner/private-repo/issues/42"
	const pr = "https://github.com/owner/private-repo/pull/23"
	for step, want := range map[string]map[string]any{
		"issue":   {"number": "42", "url": issue},
		"labels":  {"labels": "bug,help"},
		"comment": {"url": issue + "#issuecomment-123456", "comment_id": "123456"},
		"create":  {"number": "23", "url": pr, "already_exists": "false"},
		"reply":   {"url": pr, "comment_id": ""},
		"lookup":  {"number": "24", "url": "https://github.com/owner/private-repo/pull/24", "already_exists": "true"},
	} {
		saved, ok := state.States[step]
		if assert.True(t, ok, "missing step %s", step) {
			assert.Equal(t, workflow.StatusCompleted, saved.Status)
			assert.Equal(t, want, saved.Response, step)
			assertSafeWriteDiagnostics(t, saved.Error, saved.Stderr)
		}
	}
}

func githubWriteFailureWorkflow(operation, inputs string) string {
	return fmt.Sprintf(`name: write-failure
states:
  initial: invoke
  invoke:
    type: operation
    operation: %s
    inputs: %s
    on_success: done
  done:
    type: terminal
`, operation, inputs)
}

func runFailedGitHubWorkflow(t *testing.T, env rootCommandTestEnvironment, name, binary string, useBinary bool) string {
	t.Helper()
	args := []string{"--verbose", "--log-level=debug", "run", name, "--skip-plugins"}
	if useBinary {
		cmd := exec.CommandContext(t.Context(), binary, append([]string{"--storage", env.storageDir, "--no-color"}, args...)...)
		cmd.Dir = filepath.Dir(env.storageDir)
		raw, err := cmd.CombinedOutput()
		var failure *exec.ExitError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, cli.ExitExecution, failure.ExitCode())
		return string(raw)
	}
	output, err := env.executeArgs(t, t.Context(), args...)
	require.Error(t, err)
	assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
	return output + "\n" + err.Error()
}

func TestGitHubWorkflowReportsUncertainWrite(t *testing.T) {
	const name = "write-failure"
	const lookup = "{title: private-failed, head: private-failed, base: private-base, body: private-body, repo: owner/private-repo}"
	lookupCalls := [][]string{
		{"pr", "create", "--title", "private-failed", "--head", "private-failed", "--base", "private-base", "--body", "private-body", "--repo", "owner/private-repo"},
		{"pr", "view", "private-failed", "--json", "number,url", "--repo", "owner/private-repo"},
	}
	binary := buildTelemetryCorrelationAWF(t)
	for _, tc := range []struct {
		name, operation, inputs string
		calls                   [][]string
	}{
		{"ambiguous stdout", "github.create_issue", "{title: private-ambiguous, repo: owner/private-repo}", [][]string{{"issue", "create", "--title", "private-ambiguous", "--body", "", "--repo", "owner/private-repo"}}},
		{"lookup", "github.create_pr", lookup, lookupCalls},
		{"batch lookup", "github.batch", "{strategy: all_succeed, operations: [{name: github.create_pr, inputs: " + lookup + "}]}", lookupCalls},
	} {
		for _, mode := range []string{"root", "binary"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				env, calls := githubWriteFixture(t)
				env.writeWorkflow(t, name, githubWriteFailureWorkflow(tc.operation, tc.inputs))
				diagnostic := runFailedGitHubWorkflow(t, env, name, binary, mode == "binary")
				assertSafeWriteDiagnostics(t, diagnostic)
				assert.Contains(t, diagnostic, "executing github operation")
				assertGitHubWriteCalls(t, calls, tc.calls...)
				state := env.loadExecutionByWorkflowName(t, name)
				assertPersistedExecution(t, state, workflow.StatusFailed)
				step := state.States["invoke"]
				require.NotNil(t, step)
				assert.Equal(t, workflow.StatusFailed, step.Status)
				assertSafeWriteDiagnostics(t, step.Error, step.Stderr)
				switch tc.operation {
				case "github.create_issue":
					assert.Equal(t, true, step.Response["write_outcome_unknown"])
					assert.Regexp(t, "(?i)verify.*before retry", diagnostic)
					assert.Regexp(t, "(?i)verify.*before retry", step.Error)
				case "github.create_pr":
					assert.Contains(t, diagnostic, "lookup")
				case "github.batch":
					slots := checkSavedBatch(t, step.Response, []string{"github.create_pr"}, []string{"failed"})
					assert.Contains(t, slots[0]["Error"], "lookup")
					assertSafeWriteDiagnostics(t, slots[0]["Error"].(string))
				}
			})
		}
	}
	for _, tc := range []struct{ name, operation, inputs, field string }{
		{"mixed labels", "github.create_issue", "{title: issue, labels: [bug, 7]}", "labels"},
		{"blank assignee", "github.create_issue", "{title: issue, assignees: [ana, ' ']}", "assignees"},
		{"empty labels", "github.add_labels", "{number: 42, labels: []}", "labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, calls := githubWriteFixture(t)
			env.writeWorkflow(t, name, githubWriteFailureWorkflow(tc.operation, tc.inputs))
			_, err := env.execute(t, t.Context(), name)
			require.ErrorContains(t, err, tc.field)
			assert.Equal(t, cli.ExitUser, commandExitCode(t, err))
			assertGitHubWriteCalls(t, calls)
		})
	}
}

func checkCancelledGitHubWrites(t *testing.T) {
	const name = "cancelled-writes"
	env, calls := githubWriteFixture(t)
	env.writeWorkflow(t, name, `name: cancelled-writes
states:
  initial: probe
  probe:
    type: operation
    operation: github.batch
    inputs:
      strategy: best_effort
      concurrency: 1
      operations:
        - name: github.create_issue
          inputs: {title: private-first, repo: owner/private-repo}
        - name: github.create_issue
          inputs: {title: private-second, repo: owner/private-repo}
    on_success: done
  done:
    type: terminal
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := cli.NewRootCommand()
	var logs bytes.Buffer
	cmd.SetOut(&logs)
	cmd.SetErr(&logs)
	cmd.SetArgs([]string{"--storage", env.storageDir, "--no-color", "run", name, "--skip-plugins"})
	done := make(chan rootCommandOutcome, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		done <- rootCommandOutcome{output: logs.String(), err: err}
	}()
	observed := assert.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(calls, "mutated"))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "second mutation was not observed")
	cancel()
	result := receiveRootCommandOutcome(t, done)
	require.True(t, observed)
	require.ErrorIs(t, result.err, context.Canceled)
	assert.Equal(t, cli.ExitExecution, commandExitCode(t, result.err))
	assertSafeWriteDiagnostics(t, result.output, result.err.Error())
	assert.Regexp(t, "(?i)verify.*before retry", result.output)
	assertGitHubWriteCalls(t, calls,
		[]string{"issue", "create", "--title", "private-first", "--body", "", "--repo", "owner/private-repo"},
		[]string{"issue", "create", "--title", "private-second", "--body", "", "--repo", "owner/private-repo"})
	state := env.loadExecutionByWorkflowName(t, name)
	assertPersistedExecution(t, state, workflow.StatusCancelled)
	probe := state.States["probe"]
	require.NotNil(t, probe)
	slots := checkSavedBatch(t, probe.Response, []string{"github.create_issue", "github.create_issue"}, []string{"succeeded", "cancelled"})
	assert.Equal(t, map[string]any{"number": "42", "url": "https://github.com/owner/private-repo/issues/42"}, slots[0]["Outputs"])
	assert.Equal(t, true, slots[1]["Outputs"].(map[string]any)["write_outcome_unknown"])
	assert.Regexp(t, "(?i)verify.*before retry", slots[1]["Error"])
	assertSafeWriteDiagnostics(t, probe.Error, probe.Stderr, slots[1]["Error"].(string))
}

func checkBatchChildOutputs(t *testing.T, slots []map[string]any, targets, statuses []string) {
	t.Helper()
	for i, slot := range slots {
		outputs := slot["Outputs"].(map[string]any)
		switch statuses[i] {
		case "succeeded":
			if targets[i] == "7" {
				assert.Equal(t, "bug", outputs["labels"])
			} else {
				assert.Equal(t, "fixture issue "+targets[i], outputs["title"])
				number, parseErr := strconv.Atoi(targets[i])
				require.NoError(t, parseErr)
				assert.Equal(t, float64(number), outputs["number"])
				assert.Equal(t, map[string]any{
					"body": "", "labels": []any{}, "number": float64(number),
					"state": "OPEN", "title": "fixture issue " + targets[i],
				}, outputs)
			}
			assert.NotContains(t, outputs, "write_outcome_unknown")
		case "cancelled":
			if targets[i] == "96" {
				assert.Empty(t, outputs)
				assert.Contains(t, slot["Error"], "cancelled")
				continue
			}
			assert.Equal(t, true, outputs["write_outcome_unknown"])
			assert.Contains(t, slot["Error"], "verify")
		case "skipped":
			assert.Empty(t, slot["Error"])
		case "failed":
			assert.Empty(t, outputs)
			if targets[i] == "97" {
				assert.Contains(t, slot["Error"], "permission denied")
			}
		}
	}
}

func TestGitHubWorkflowRetainsBatchOutcomes(t *testing.T) {
	t.Run("labels target each child repository outside a checkout", func(t *testing.T) {
		const name = "label-multiple"
		env, calls := githubRecordingFixture(t, ghRecordArguments+`test "$1:$2" = issue:edit
`)
		env.writeWorkflow(t, name, `name: label-multiple
states:
  initial: label_multiple
  label_multiple:
    type: operation
    operation: github.batch
    inputs:
      strategy: best_effort
      concurrency: 3
      operations:
        - name: github.add_labels
          inputs: {repo: owner/one, number: 1, labels: [reviewed]}
        - name: github.add_labels
          inputs: {repo: owner/two, number: 2, labels: [reviewed]}
    on_success: done
  done:
    type: terminal
`)
		_, err := env.execute(t, t.Context(), name)
		require.NoError(t, err)
		assertGitHubWriteCalls(t, calls,
			[]string{"issue", "edit", "1", "--add-label", "reviewed", "--repo", "owner/one"},
			[]string{"issue", "edit", "2", "--add-label", "reviewed", "--repo", "owner/two"})
		state := env.loadExecutionByWorkflowName(t, name)
		assertPersistedExecution(t, state, workflow.StatusCompleted)
		slots := checkSavedBatch(t, state.States["label_multiple"].Response,
			[]string{"github.add_labels", "github.add_labels"}, []string{"succeeded", "succeeded"})
		for _, slot := range slots {
			assert.Equal(t, map[string]any{"labels": "reviewed"}, slot["Outputs"])
		}
	})
	t.Run("parent cancellation after second mutation", checkCancelledGitHubWrites)
	const name = "batch-outcomes"
	const (
		readFailure  = "map[Error:github.get_issue: gh issue view failed Outputs:map[] Success:false index:0 name:github.get_issue status:failed]"
		labelSuccess = "map[Error: Outputs:map[labels:bug] Success:true index:0 name:github.add_labels status:succeeded]"
		skippedLabel = "map[Error: Outputs:map[] Success:false index:1 name:github.add_labels status:skipped]"
		failedRead   = "map[Error:github.get_issue: gh issue view failed Outputs:map[] Success:false index:1 name:github.get_issue status:failed]"
	)
	for _, tc := range []struct {
		name, strategy           string
		targets, statuses, calls []string
		success, consume         bool
		concurrency              int
		expectedOutput           string
	}{
		{"all success", "all_succeed", []string{"42", "43"}, []string{"succeeded", "succeeded"}, []string{"42", "42", "43"}, true, true, 2, "cancelled=0\nfailed=0\nresults=[" +
			"map[Error: Outputs:map[body: labels:[] number:42 state:OPEN title:fixture issue 42] Success:true index:0 name:github.get_issue status:succeeded] " +
			"map[Error: Outputs:map[body: labels:[] number:43 state:OPEN title:fixture issue 43] Success:true index:1 name:github.get_issue status:succeeded]" +
			"]\nskipped=0\nsucceeded=2\ntotal=2"},
		{"failure before success", "any_succeed", []string{"99", "7"}, []string{"failed", "succeeded"}, []string{"99", "7"}, true, false, 1, ""},
		{"success before failure", "any_succeed", []string{"7", "99"}, []string{"succeeded", "skipped"}, []string{"7"}, true, false, 1, ""},
		{"success index before recorded failure", "any_succeed", []string{"45", "97", "96"}, []string{"succeeded", "failed", "cancelled"}, []string{"45", "97", "96"}, true, false, 2, ""},
		{"mixed best effort", "best_effort", []string{"7", "99"}, []string{"succeeded", "failed"}, []string{"7", "99"}, false, false, 1, "cancelled=0\nfailed=1\nresults=[" + labelSuccess + " " + failedRead + "]\nskipped=0\nsucceeded=1\ntotal=2"},
		{"all succeed failure", "all_succeed", []string{"99", "7"}, []string{"failed", "skipped"}, []string{"99"}, false, false, 1, "cancelled=0\nfailed=1\nresults=[" + readFailure + " " + skippedLabel + "]\nskipped=1\nsucceeded=0\ntotal=2"},
		{"all failed", "any_succeed", []string{"99", "98"}, []string{"failed", "failed"}, []string{"99", "98"}, false, false, 2, ""},
		{"cancelled peer", "any_succeed", []string{"44", "8"}, []string{"succeeded", "cancelled"}, []string{"44", "8"}, true, false, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, calls := githubBatchFixture(t)
			run := func(t *testing.T, env rootCommandTestEnvironment, calls string) string {
				source, names := githubOutcomeWorkflow(tc.strategy, tc.targets, tc.concurrency, tc.consume)
				env.writeWorkflow(t, name, source)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				var err error
				if tc.consume {
					_, err = executeAutoFacadeCommand(t, []string{"--storage", env.storageDir, "--no-color", "run", name, "--skip-plugins"})
				} else {
					_, err = env.execute(t, ctx, name)
				}
				require.NoError(t, ctx.Err())
				checkGitHubCalls(t, calls, tc.calls)
				status := workflow.StatusCompleted
				if tc.success {
					assert.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.Equal(t, cli.ExitExecution, commandExitCode(t, err))
					status = workflow.StatusFailed
				}
				execution := env.loadExecutionByWorkflowName(t, name)
				assert.Equal(t, status, execution.Status)
				if tc.consume {
					fetch := execution.States["fetch_issue"]
					assert.Equal(t, float64(42), fetch.Response["number"])
					assert.Equal(t, "fixture issue 42", fetch.Response["title"])
					assert.Equal(t, "42 fixture issue 42", execution.States["consume"].Output)
					assert.Equal(t, "body=\nlabels=[]\nnumber=42\nstate=OPEN\ntitle=fixture issue 42", fetch.Output)
				}
				probe := execution.States["probe"]
				assert.Equal(t, status, probe.Status)
				assert.NotContains(t, probe.Response, "number")
				assert.NotContains(t, probe.Response, "title")
				slots := checkSavedBatch(t, probe.Response, names, tc.statuses)
				checkBatchChildOutputs(t, slots, tc.targets, tc.statuses)
				return probe.Output
			}
			first := run(t, env, calls)
			if tc.expectedOutput == "" {
				return
			}
			assert.Equal(t, tc.expectedOutput, first)
			t.Run("equivalent run", func(t *testing.T) {
				repeat := env
				repeat.storageDir = t.TempDir()
				repeatCalls := t.TempDir()
				t.Setenv("GH_CALLS", repeatCalls)
				second := run(t, repeat, repeatCalls)
				assert.Equal(t, tc.expectedOutput, second)
				assert.Equal(t, first, second)
			})
		})
	}
	binary := buildTelemetryCorrelationAWF(t)
	t.Run("verbose failing comment", func(t *testing.T) {
		env, calls := githubBatchFixture(t)
		source, names := githubOutcomeWorkflow("all_succeed", []string{"9"}, 1, false)
		env.writeWorkflow(t, name, source)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "--verbose", "--storage", env.storageDir, "--no-color", "run", name, "--skip-plugins")
		cmd.Dir = filepath.Dir(env.storageDir)
		output, err := cmd.CombinedOutput()
		var failure *exec.ExitError
		require.ErrorAs(t, err, &failure)
		require.NoError(t, ctx.Err())
		require.Equal(t, 3, failure.ExitCode())
		checkGitHubCalls(t, calls, []string{"9"})
		probe := env.loadExecutionByWorkflowName(t, name).States["probe"]
		require.Equal(t, workflow.StatusFailed, probe.Status)
		slots := checkSavedBatch(t, probe.Response, names, []string{"failed"})
		assert.Contains(t, slots[0]["Error"], "verify")
		assert.True(t, bytes.Contains(output, []byte("github.add_comment")), "missing operation diagnostic")
		assert.False(t, bytes.Contains(output, []byte("fixture comment")), "comment body leaked in verbose output")
		assert.False(t, bytes.Contains(output, []byte("--body")), "raw gh arguments leaked in verbose output")
	})
	t.Run("binary execution failure", func(t *testing.T) {
		env, calls := githubBatchFixture(t)
		source, names := githubOutcomeWorkflow("all_succeed", []string{"99", "7"}, 1, false)
		env.writeWorkflow(t, name, source)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "--storage", env.storageDir, "--no-color", "run", name, "--skip-plugins")
		cmd.Dir = filepath.Dir(env.storageDir)
		var failure *exec.ExitError
		require.ErrorAs(t, cmd.Run(), &failure)
		require.NoError(t, ctx.Err())
		assert.Equal(t, 3, failure.ExitCode())
		checkGitHubCalls(t, calls, []string{"99"})
		probe := env.loadExecutionByWorkflowName(t, name).States["probe"]
		assert.Equal(t, workflow.StatusFailed, probe.Status)
		checkSavedBatch(t, probe.Response, names, []string{"failed", "skipped"})
	})
}

func TestGitHubWorkflowReportsCommandFailure(t *testing.T) {
	binary := buildTelemetryCorrelationAWF(t)
	for _, tc := range []struct {
		name, number, diagnostic string
		status                   workflow.ExecutionStatus
	}{
		{"MissingExecutable", "42", "gh issue view failed", workflow.StatusFailed},
		{"NonzeroExit", "95", "permission denied", workflow.StatusFailed},
		{"ParentCancellation", "96", "cancelled", workflow.StatusCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modes := []string{"Root", "AutoFacadeDebug"}
			if tc.status == workflow.StatusFailed {
				modes = append(modes, "Binary", "BinaryDebug")
			}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					env, calls := githubBatchFixture(t)
					root := filepath.Dir(env.storageDir)
					for _, tool := range []string{"mktemp", "sleep"} {
						utility, err := exec.LookPath(tool)
						require.NoError(t, err)
						require.NoError(t, os.Symlink(utility, filepath.Join(root, tool)))
					}
					t.Setenv("PATH", root)
					var expected []string
					if tc.name == "MissingExecutable" {
						require.NoError(t, os.Remove(filepath.Join(root, "gh")))
					} else {
						expected = []string{tc.number}
					}
					const name = "github-read"
					env.writeWorkflow(t, name, fmt.Sprintf(`name: github-read
states:
  initial: invoke
  invoke:
    type: operation
    operation: github.get_issue
    inputs: {repo: fixture/repository, number: %s}
    on_success: done
  done:
    type: terminal
`, tc.number))
					args := []string{"--storage", env.storageDir, "--no-color", "run", name, "--skip-plugins"}
					if strings.HasSuffix(mode, "Debug") {
						args = append([]string{"--verbose", "--log-level=debug"}, args...)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
					defer cancel()
					var output string
					if strings.HasPrefix(mode, "Binary") {
						cmd := exec.CommandContext(ctx, binary, args...)
						cmd.Dir = root
						raw, err := cmd.CombinedOutput()
						output = string(raw)
						require.NoError(t, ctx.Err())
						var failure *exec.ExitError
						require.ErrorAs(t, err, &failure)
						assert.Equal(t, 3, failure.ExitCode())
					} else {
						cmd := cli.NewRootCommand()
						if mode == "AutoFacadeDebug" {
							var cleanup func()
							cmd, cleanup = cli.NewRootCommandAutoFacade()
							defer cleanup()
						}
						var logs bytes.Buffer
						cmd.SetOut(&logs)
						cmd.SetErr(&logs)
						cmd.SetArgs(args)
						done := make(chan rootCommandOutcome, 1)
						go func() {
							err := cmd.ExecuteContext(ctx)
							done <- rootCommandOutcome{output: logs.String(), err: err}
						}()
						if tc.status == workflow.StatusCancelled {
							require.Eventually(t, func() bool {
								_, err := os.Stat(filepath.Join(calls, "third-admitted"))
								return err == nil && ctx.Err() == nil
							}, 5*time.Second, 10*time.Millisecond, "gh must start before cancellation")
							cancel()
						}
						result := receiveRootCommandOutcome(t, done)
						output = result.output
						require.Error(t, result.err)
						code := commandExitCode(t, result.err)
						assert.Equal(t, cli.ExitExecution, code)
						assert.Equal(t, 3, code)
						switch tc.name {
						case "MissingExecutable":
							assert.ErrorIs(t, result.err, exec.ErrNotFound)
						case "NonzeroExit":
							var exit *exec.ExitError
							if assert.ErrorAs(t, result.err, &exit) {
								assert.Equal(t, 23, exit.ExitCode())
							}
						case "ParentCancellation":
							assert.ErrorIs(t, result.err, context.Canceled)
						}
						output += "\n" + result.err.Error()
					}
					checkGitHubCalls(t, calls, expected)
					state := env.loadExecutionByWorkflowName(t, name)
					assertPersistedExecution(t, state, tc.status)
					step, found := state.States["invoke"]
					require.True(t, found)
					if tc.status == workflow.StatusFailed {
						assert.Equal(t, workflow.StatusFailed, step.Status)
						assert.Equal(t, "step execution failed", step.Error)
					}
					assert.Contains(t, output, tc.diagnostic)
					if strings.HasSuffix(mode, "Debug") {
						assert.Contains(t, output, "executing github operation")
					}
					for _, diagnostic := range []string{output, step.Error, step.Stderr} {
						assert.False(t, strings.Contains(diagnostic, "private-"), "private diagnostic value exposed")
						assert.False(t, strings.Contains(diagnostic, "number,title,body,state,labels"), "gh fields exposed")
						assert.False(t, strings.Contains(diagnostic, "--repo"), "gh arguments exposed")
					}
				})
			}
		})
	}
}

func TestRunCommandExecutesBuiltinOperations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX gh executable fixture")
	}

	env, calls := githubReadFixture(t, `{"number":42,"title":"fixture issue","body":"Reproduce on Linux","state":"OPEN","labels":[{"name":"bug"}]}`)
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
			want: map[string]any{"number": float64(42), "title": "fixture issue", "body": "Reproduce on Linux", "state": "OPEN", "labels": []any{map[string]any{"name": "bug"}}},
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
			if tt.workflowName == "builtin-github" {
				checkGitHubCalls(t, calls, []string{"42"})
				assert.Equal(t, tt.want, response)
			}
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

func githubReadFixture(t *testing.T, payload string) (rootCommandTestEnvironment, string) {
	t.Helper()
	env, calls := githubRecordingFixture(t, ghRecordArguments+`printf '%s\n' "$GH_READ_PAYLOAD"
`)
	t.Setenv("GH_READ_PAYLOAD", payload)
	return env, calls
}

func assertGitHubReadCall(t *testing.T, calls string, expected ...string) {
	t.Helper()
	records, err := os.ReadDir(calls)
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw, err := os.ReadFile(filepath.Join(calls, records[0].Name()))
	require.NoError(t, err)
	assert.True(t, string(raw) == strings.Join(expected, "\x00")+"\x00", "unexpected gh argv")
}

func assertGitHubReadResponse(t *testing.T, response map[string]any, expected string) {
	t.Helper()
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(expected), &want))
	assert.Equal(t, want, response)
}

func TestGitHubWorkflowSelectsReadFields(t *testing.T) {
	t.Run("ExactIntegers", func(t *testing.T) {
		if strconv.IntSize < 64 {
			t.Skip("target requires a 64-bit int")
		}
		const payload = `{"files":[{"additions":9007199254740993,"path":"src/parser.go"}],"number":9007199254740993}`
		env, calls := githubReadFixture(t, payload)
		const name = "exact-integers"
		env.writeWorkflow(t, name, `name: exact-integers
states:
  initial: invoke
  invoke:
    type: operation
    operation: github.get_pr
    inputs:
      number: "9007199254740993"
      fields: [number, files]
    on_success: done
  done:
    type: terminal
`)
		output, err := env.execute(t, t.Context(), name)
		require.NoError(t, err, output)
		assertGitHubReadCall(t, calls, "pr", "view", "9007199254740993", "--json", "number,files")
		state := env.loadExecutionByWorkflowName(t, name)
		assertPersistedExecution(t, state, workflow.StatusCompleted)
		step := state.States["invoke"]
		raw, err := json.Marshal(step.Response)
		require.NoError(t, err)
		assert.Equal(t, payload, string(raw))
		assert.Contains(t, step.Output, "number=9007199254740993")
		assert.Contains(t, step.Output, "additions:9007199254740993")
	})

	const selected = `{"number":509,"title":"Fix parser","body":"Keep paths","files":[{"path":"src/parser.go","additions":3}]}`
	const projected = `{"title":"Fix parser","body":"Keep paths","files":[{"path":"src/parser.go","additions":3}]}`
	const defaults = `{"number":509,"title":"Fix parser","body":"Keep paths","state":"OPEN","headRefName":"fix","baseRefName":"main","mergeable":"MERGEABLE","mergedAt":null,"labels":[{"name":"bug"}]}`
	for _, tc := range []struct {
		name, view, fields, jsonFields, payload, expected string
	}{
		{"SelectedFields", "pr", "[title, body, files]", "title,body,files", selected, projected},
		{"RepeatedFields", "pr", "[title, body, title, files]", "title,body,files", selected, projected},
		{"DefaultPR", "pr", "", "number,title,body,state,headRefName,baseRefName,mergeable,mergedAt,labels", defaults, defaults},
		{"IssueTitle", "issue", "[title]", "title", selected, `{"title":"Fix parser"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, calls := githubReadFixture(t, tc.payload)
			fields, next, consumer := "", "done", ""
			if tc.fields != "" {
				fields = "      fields: " + tc.fields + "\n"
			}
			if tc.jsonFields == "title,body,files" {
				next = "consume"
				consumer = `  consume:
    type: step
    command: |
      printf '%s|%s|' "{{.states.invoke.Response.title}}" "{{.states.invoke.Response.body}}"
      printf '%s' '{{json .states.invoke.Response.files}}' | jq -j '.[0].path'
    on_success: done
`
			}
			const name = "select-fields"
			env.writeWorkflow(t, name, fmt.Sprintf(`name: select-fields
inputs:
  - name: repository
    type: string
  - name: target
    type: string
states:
  initial: invoke
  invoke:
    type: operation
    operation: github.get_%s
    inputs:
      repo: "{{.inputs.repository}}"
      number: "{{.inputs.target}}"
%s    on_success: %s
%s  done:
    type: terminal
`, tc.view, fields, next, consumer))
			output, err := env.executeWithRunFlags(t, t.Context(), name, "--input=repository=owner/repo", "--input=target=509")
			require.NoError(t, err, output)
			assertGitHubReadCall(t, calls, tc.view, "view", "509", "--json", tc.jsonFields, "--repo", "owner/repo")
			state := env.loadExecutionByWorkflowName(t, name)
			assertPersistedExecution(t, state, workflow.StatusCompleted)
			assertGitHubReadResponse(t, state.States["invoke"].Response, tc.expected)
			if consumer != "" {
				assert.Equal(t, "Fix parser|Keep paths|src/parser.go", state.States["consume"].Output)
			}
		})
	}
}

func TestGitHubWorkflowRejectsInvalidSelection(t *testing.T) {
	const invalid = "nonempty array of supported nonblank string names for this operation or omit the field for defaults"
	for _, view := range []string{"github.get_issue", "github.get_pr"} {
		for _, tc := range []struct{ name, fields, correction string }{
			{"Empty", "[]", "select at least one field or omit fields for defaults"},
			{"Unsupported", "[title, private-field]", invalid},
			{"Resolved", `["{{.states.select.Output}}"]`, invalid},
		} {
			t.Run(view+"/"+tc.name, func(t *testing.T) {
				env, calls := githubReadFixture(t, "{}")
				const name = "invalid-selection"
				env.writeWorkflow(t, name, fmt.Sprintf(`name: invalid-selection
states:
  initial: select
  select:
    type: step
    command: 'printf "private-field"'
    on_success: invalid
  invalid:
    type: operation
    operation: %s
    inputs:
      number: 42
      fields: %s
    on_success: done
  done:
    type: terminal
`, view, tc.fields))
				output, err := env.execute(t, t.Context(), name)
				checkGitHubCalls(t, calls, nil)
				require.Error(t, err)
				diagnostic := err.Error() + "\n" + output
				assert.Contains(t, diagnostic, tc.correction)
				assert.Contains(t, diagnostic, "fields")
				assert.False(t, strings.Contains(diagnostic, "private-field") || strings.Contains(diagnostic, "title"), "submitted selection exposed")
				if tc.name == "Resolved" {
					state := env.loadExecutionByWorkflowName(t, name)
					assertPersistedExecution(t, state, workflow.StatusFailed)
					assert.Equal(t, "private-field", state.States["select"].Output)
					assert.Equal(t, workflow.StatusFailed, state.States["invalid"].Status)
				} else {
					assertViewPreflightDiagnostic(t, err.Error(), output, tc.correction)
				}
			})
		}
	}
}

func TestGitHubWorkflowListsComments(t *testing.T) {
	env, calls := githubReadFixture(t, `{"comments":[{"body":"first"},{"body":"second"},{"body":"third"}]}`)
	const name = "list-comments"
	env.writeWorkflow(t, name, `name: list-comments
states:
  initial: invoke
  invoke:
    type: operation
    operation: github.list_comments
    inputs: {number: 42, repo: owner/repo, limit: 2}
    on_success: done
  done:
    type: terminal
`)
	output, err := env.execute(t, t.Context(), name)
	assertGitHubReadCall(t, calls, "issue", "view", "42", "--json", "comments", "--repo", "owner/repo")
	require.NoError(t, err, output)
	state := env.loadExecutionByWorkflowName(t, name)
	assertPersistedExecution(t, state, workflow.StatusCompleted)
	assertGitHubReadResponse(t, state.States["invoke"].Response, `{"total":3,"comments":[{"body":"first"},{"body":"second"}]}`)
}

func TestGitHubWorkflowRejectsMalformedRead(t *testing.T) {
	binary := buildTelemetryCorrelationAWF(t)
	for _, view := range []string{"issue", "pr", "comments"} {
		field := "title"
		if view == "comments" {
			field = "comments"
		}
		for name, payload := range map[string]string{
			"MalformedJSON": `{"extra":"private-stdout"`, "Null": "null", "Array": `["private-stdout"]`, "Missing": `{"extra":"private-stdout"}`,
		} {
			checkMalformedGitHubRead(t, binary, view, name, field, payload)
		}
		if view != "comments" {
			for _, key := range []string{"title", "body", "state"} {
				checkMalformedGitHubRead(t, binary, view, key, key, `{"`+key+`":null}`)
			}
			checkMalformedGitHubRead(t, binary, view, "LabelsObject", "labels", `{"labels":{}}`)
			checkMalformedGitHubRead(t, binary, view, "LabelsScalar", "labels", `{"labels":["private-stdout"]}`)
			checkMalformedGitHubRead(t, binary, view, "LabelsNullEntry", "labels", `{"labels":[null]}`)
			checkMalformedGitHubRead(t, binary, view, "NullNumber", "number", `{"number":null}`)
			checkMalformedGitHubRead(t, binary, view, "RoundedFraction", "number", `{"number":42.0000000000000001}`)
			checkMalformedGitHubRead(t, binary, view, "FractionalNumber", "number", `{"number":1.5}`)
			checkMalformedGitHubRead(t, binary, view, "StringNumber", "number", `{"number":"42"}`)
		}
	}
	for _, key := range []string{"headRefName", "baseRefName", "mergeable"} {
		checkMalformedGitHubRead(t, binary, "pr", key, key, `{"`+key+`":false}`)
	}
	for name, value := range map[string]string{"FilesObject": "{}", "FileScalar": `["private-stdout"]`, "MissingPath": `[{"name":"private-stdout"}]`, "NullPath": `[{"path":null}]`, "NumericPath": `[{"path":7}]`} {
		checkMalformedGitHubRead(t, binary, "pr", name, "files", `{"files":`+value+`}`)
	}
	for name, value := range map[string]string{
		"Numeric": "42", "Object": "{}", "Malformed": `"private-stdout"`, "MissingZone": `"2024-01-02T03:04:05"`, "ImpossibleDate": `"2023-02-29T03:04:05Z"`,
		"InvalidClock": `"2024-01-02T24:00:00Z"`, "MissingSeconds": `"2024-01-02T03:04Z"`,
		"CommaFraction": `"2024-01-02T03:04:05,1Z"`, "ExcessPrecision": `"2024-01-02T03:04:05.1234567890Z"`,
		"InvalidOffset": `"2024-01-02T03:04:05+24:00"`, "InvalidOffsetMinute": `"2024-01-02T03:04:05+01:60"`,
		"SingleDigitHour": `"2024-01-02T3:04:05Z"`, "MissingT": `"2024-01-02 03:04:05Z"`,
	} {
		checkMalformedGitHubRead(t, binary, "pr", name, "mergedAt", `{"mergedAt":`+value+`}`)
	}
	for name, value := range map[string]string{"Object": "{}", "NullList": "null", "NullEntry": "[null]", "ScalarEntry": `["private-stdout"]`, "ArrayEntry": "[[]]"} {
		checkMalformedGitHubRead(t, binary, "comments", name, "comments", `{"comments":`+value+`}`)
	}
}

func checkMalformedGitHubRead(t *testing.T, binary, view, scenario, field, payload string) {
	t.Helper()
	for _, mode := range []string{"Root", "Binary"} {
		t.Run(view+"/"+scenario+"/"+mode, func(t *testing.T) {
			env, calls := githubReadFixture(t, payload)
			operation, kind, selection := "github.get_"+view, view, ", fields: ["+field+"]"
			if view == "comments" {
				operation, kind, selection = "github.list_comments", "issue", ""
			}
			const name = "malformed-read"
			env.writeWorkflow(t, name, fmt.Sprintf(`name: malformed-read
states:
  initial: invoke
  invoke:
    type: operation
    operation: %s
    inputs: {number: 987654, repo: private-owner/private-repo%s}
    on_success: done
  done:
    type: terminal
`, operation, selection))
			diagnostic := runFailedGitHubWorkflow(t, env, name, binary, mode == "Binary")
			assertGitHubReadCall(t, calls, kind, "view", "987654", "--json", field, "--repo", "private-owner/private-repo")
			state := env.loadExecutionByWorkflowName(t, name)
			assert.Equal(t, workflow.StatusFailed, state.Status)
			step, found := state.States["invoke"]
			require.True(t, found)
			assert.Equal(t, workflow.StatusFailed, step.Status)
			assert.Empty(t, step.Response)
			assert.Empty(t, step.Output)
			for _, message := range []string{diagnostic, step.Error} {
				assert.Contains(t, message, operation)
				assert.Regexp(t, "(?i)decod|invalid (json|response)|malformed", message)
			}
			for _, message := range []string{diagnostic, step.Error, step.Stderr, step.Output, fmt.Sprint(step.Response)} {
				assert.False(t, strings.Contains(message, payload), "raw payload exposed")
				assert.False(t, strings.Contains(message, "private-") || strings.Contains(message, "987654"), "private data exposed")
			}
		})
	}
}
