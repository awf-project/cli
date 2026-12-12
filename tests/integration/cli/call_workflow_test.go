//go:build integration

// Feature: 478
package cli_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	missingCallWorkflowPlugin   = "absent-call-workflow-plugin"
	installedCallWorkflowPlugin = "validation-test"
)

type callWorkflowPrerequisiteFixture struct {
	env                 rootCommandTestEnvironment
	parentName          string
	fallbackMarker      string
	childStartMarker    string
	childFailureMarker  string
	childStepMarker     string
	withInstalledPlugin bool
	confidentialValues  []string
}

func newCallWorkflowPrerequisiteFixture(t *testing.T, withFallback, withInstalledPlugin bool) callWorkflowPrerequisiteFixture {
	t.Helper()
	env := newRootCommandTestEnvironment(t)
	markerRoot := filepath.Join(t.TempDir(), "markers")
	require.NoError(t, os.MkdirAll(markerRoot, 0o700))
	fixture := callWorkflowPrerequisiteFixture{
		env:                 env,
		parentName:          "prerequisite-parent",
		fallbackMarker:      filepath.Join(markerRoot, "parent-fallback"),
		childStartMarker:    filepath.Join(markerRoot, "child-start"),
		childFailureMarker:  filepath.Join(markerRoot, "child-failure"),
		childStepMarker:     filepath.Join(markerRoot, "child-first-step"),
		withInstalledPlugin: withInstalledPlugin,
		confidentialValues: []string{
			"FIXTURE_INPUT_CANARY",
			"FIXTURE_ENVIRONMENT_CANARY",
			"FIXTURE_PLUGIN_CONFIGURATION_CANARY",
			"FIXTURE_TOKEN_CANARY",
			"FIXTURE_SECRET_CANARY",
			"FIXTURE_CREDENTIAL_CANARY",
			"CHILD_START_MARKER_CONTENT",
			"CHILD_FAILURE_MARKER_CONTENT",
			"CHILD_STEP_MARKER_CONTENT",
		},
	}
	t.Setenv("CALL_WORKFLOW_ENVIRONMENT_CANARY", fixture.confidentialValues[1])

	if withInstalledPlugin {
		pluginDir := filepath.Join(env.xdgDataDir, "awf", "plugins", installedCallWorkflowPlugin)
		require.NoError(t, os.MkdirAll(pluginDir, 0o700))
		testExecutable, executableErr := os.Executable()
		require.NoError(t, executableErr)
		executableBytes, readErr := os.ReadFile(testExecutable)
		require.NoError(t, readErr)
		require.NoError(t, os.WriteFile(
			filepath.Join(pluginDir, "awf-plugin-"+installedCallWorkflowPlugin),
			executableBytes,
			0o700,
		))
		manifest := fmt.Sprintf(`name: %s
version: 1.0.0
description: Isolated installed prerequisite fixture
awf_version: ">=0.1.0"
capabilities:
  - operations
config:
  fixture_value:
    type: string
    default: %q
`, installedCallWorkflowPlugin, fixture.confidentialValues[2])
		require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o600))
	}

	fixture.writeChildWorkflow(t)
	fixture.writeParentWorkflow(t, withFallback)
	return fixture
}

func (f callWorkflowPrerequisiteFixture) writeChildWorkflow(t *testing.T) {
	t.Helper()
	installedRequirement := ""
	if f.withInstalledPlugin {
		installedRequirement = fmt.Sprintf("    %s: \">=1.0.0\"\n", installedCallWorkflowPlugin)
	}
	f.env.writeWorkflow(t, "prerequisite-child", fmt.Sprintf(`name: prerequisite-child
version: "1.0.0"
inputs:
  - name: probe
    type: string
    required: false
requires:
  plugins:
%s    %s: ">=1.0.0"
hooks:
  workflow_start:
    - command: "printf '%%s\\n' CHILD_START_MARKER_CONTENT >> %s"
  workflow_error:
    - command: "printf '%%s\\n' CHILD_FAILURE_MARKER_CONTENT >> %s"
states:
  initial: work
  work:
    type: command
    command: "printf '%%s\\n' CHILD_STEP_MARKER_CONTENT >> %s"
    on_success: done
  done:
    type: terminal
`, installedRequirement, missingCallWorkflowPlugin, interpolation.ShellEscape(f.childStartMarker), interpolation.ShellEscape(f.childFailureMarker), interpolation.ShellEscape(f.childStepMarker)))
}

func (f callWorkflowPrerequisiteFixture) writeParentWorkflow(t *testing.T, withFallback bool) {
	t.Helper()
	fallbackTransition := ""
	fallbackState := ""
	if withFallback {
		fallbackTransition = "\n    on_failure: fallback"
		fallbackState = fmt.Sprintf(`
  fallback:
    type: command
    command: "printf '%%s\\n' PARENT_FALLBACK >> %s"
    on_success: done
`, interpolation.ShellEscape(f.fallbackMarker))
	}
	f.env.writeWorkflow(t, f.parentName, fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: call-child
  call-child:
    type: call_workflow
    workflow: prerequisite-child
    inputs:
      probe: %q
    on_success: done%s
%s  done:
    type: terminal
`, f.parentName, f.confidentialValues[0], fallbackTransition, fallbackState))
}

func (f callWorkflowPrerequisiteFixture) assertChildNeverStarted(t *testing.T, output string) {
	t.Helper()
	assert.NoFileExists(t, f.childStartMarker)
	assert.NoFileExists(t, f.childFailureMarker)
	assert.NoFileExists(t, f.childStepMarker)
	assert.NotContains(t, output, "executing sub-workflow")
	assert.NotContains(t, output, "step.call_workflow.started")
	assert.NotContains(t, output, "step.call_workflow.completed")
}

func (f callWorkflowPrerequisiteFixture) assertConfidentialValuesAbsent(t *testing.T, diagnostic string) {
	t.Helper()
	for _, value := range f.confidentialValues {
		assert.NotContains(t, diagnostic, value)
	}
}

func TestRun_CallWorkflowMissingPrerequisiteRoutesToOnFailure(t *testing.T) {
	fixture := newCallWorkflowPrerequisiteFixture(t, true, false)

	output, err := fixture.env.executeArgs(t, context.Background(), "run", fixture.parentName)

	require.NoError(t, err, output)
	parent := fixture.env.loadExecutionByWorkflowName(t, fixture.parentName)
	assert.Equal(t, workflow.StatusCompleted, parent.Status)
	callState, ok := parent.GetStepState("call-child")
	require.True(t, ok)
	assert.Equal(t, workflow.StatusFailed, callState.Status)
	fallbackContents, readErr := os.ReadFile(fixture.fallbackMarker)
	require.NoError(t, readErr)
	assert.Equal(t, "PARENT_FALLBACK\n", string(fallbackContents))
	fixture.assertChildNeverStarted(t, output)
}

func TestRun_CallWorkflowMissingPrerequisiteWithoutFallbackReportsPlugin(t *testing.T) {
	fixture := newCallWorkflowPrerequisiteFixture(t, false, true)

	output, err := fixture.env.executeArgs(t, context.Background(), "run", fixture.parentName)

	require.Error(t, err, output)
	var exitErr interface{ ExitCode() int }
	require.True(t, errors.As(err, &exitErr))
	assert.Equal(t, 3, exitErr.ExitCode())
	diagnostic := output + "\n" + err.Error()
	assert.Contains(t, diagnostic, `requires.plugins.`+missingCallWorkflowPlugin)
	assert.Contains(t, diagnostic, `awf plugin "`+missingCallWorkflowPlugin+`", which is not installed or not enabled`)
	assert.Contains(t, diagnostic, "awf plugin enable "+missingCallWorkflowPlugin)
	assert.NotContains(t, diagnostic, `awf plugin "`+installedCallWorkflowPlugin+`", which is not installed or not enabled`)
	fixture.assertConfidentialValuesAbsent(t, diagnostic)
	fixture.assertChildNeverStarted(t, output)
}
