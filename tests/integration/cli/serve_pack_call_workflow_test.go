//go:build integration

package cli_test

// Issue #464: a pack workflow that calls another pack workflow must run through the HTTP API.
// The CLI builds a per-run execution service with the pack context; `awf serve` shares one
// service, so the pack loader is wired once and the pack name travels with each run.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const helperWorkflow = `name: helper
version: "1.0.0"
states:
  initial: s
  s:
    type: step
    command: echo HELPER_RAN
    on_success: done
  done:
    type: terminal
`

func TestServePackWorkflowCallWorkflow(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, ".awf", "workflow-packs", "demo")
	workflowsDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	manifest := "name: demo\nversion: \"1.0.0\"\nworkflows:\n  - main\n  - main-ns\n  - helper\n"
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(manifest), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "helper.yaml"), []byte(helperWorkflow), 0o644))

	// Bare call: "helper" must resolve inside pack "demo".
	bareCall := `name: main
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main.yaml"), []byte(bareCall), 0o644))

	// Namespaced call: "demo/helper" goes through the pack loader.
	namespacedCall := `name: main-ns
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: demo/helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main-ns.yaml"), []byte(namespacedCall), 0o644))

	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))

	baseURL := startServeForTest(t)

	for _, name := range []string{"main", "main-ns"} {
		t.Run(name, func(t *testing.T) {
			execID := postRun(t, baseURL, "demo/"+name)
			status := waitForTerminalStatus(t, baseURL, execID)
			require.Equal(t, "completed", status, "execution %s must complete", execID)
		})
	}
}

func TestServePackQualifiedCallUsesTargetPack(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	marker := filepath.Join(root, "marker")
	t.Setenv("MARKER_FILE", marker)

	const call = `name: %s
version: "1.0.0"
states:
  initial: call
  call: {type: call_workflow, workflow: %s, on_success: done}
  done: {type: terminal}
`
	const identify = `name: %s
version: "1.0.0"
states:
  initial: identify
  identify:
    type: step
    command: 'echo %s >> "$MARKER_FILE"'
    on_success: done
  done: {type: terminal}
`
	createPackStructure(t, root, "source", map[string]string{
		"main":   fmt.Sprintf(call, "main", "target/helper"),
		"helper": fmt.Sprintf(identify, "helper", "SOURCE_HELPER"),
		"leaf":   fmt.Sprintf(identify, "leaf", "SOURCE_LEAF"),
	})
	createPackStructure(t, root, "target", map[string]string{
		"helper": fmt.Sprintf(call, "helper", "leaf"),
		"leaf":   fmt.Sprintf(identify, "leaf", "TARGET_LEAF"),
	})

	baseURL := startServeForTest(t)
	execID := postRun(t, baseURL, "source/main")
	require.Equal(t, "completed", waitForTerminalStatus(t, baseURL, execID))
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "TARGET_LEAF\n", string(data))
}

// TestServePackDuplicateInstallationsStayInParent covers two installations of a
// pack with the same name. Only the data installation declares main; both declare
// helper with a different marker. A run of split/main must load main from the data
// installation and resolve its bare helper call in that same copy, never mixing in
// the config installation.
func TestServePackDuplicateInstallationsStayInParent(t *testing.T) {
	root := t.TempDir()
	markerFile := filepath.Join(root, "markers.txt")

	writeSplitPack(t, filepath.Join(root, "xdg-config", "awf", "workflow-packs"), "CONFIG_HELPER", "helper")
	writeSplitPack(t, filepath.Join(root, "xdg-data", "awf", "workflow-packs"), "DATA_HELPER", "main", "helper")

	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("MARKER_FILE", markerFile)

	baseURL := startServeForTest(t)
	execID := postRun(t, baseURL, "split/main")
	require.Equal(t, "completed", waitForTerminalStatus(t, baseURL, execID))

	data, err := os.ReadFile(markerFile)
	require.NoError(t, err)
	require.Contains(t, string(data), "DATA_HELPER", "main and its bare helper must both come from the data installation")
	require.NotContains(t, string(data), "CONFIG_HELPER", "the config installation must not be mixed in")
}

// writeSplitPack writes one installation of a pack named "split" exporting the
// given workflows. The helper echoes marker so the test can tell copies apart;
// main calls helper with a bare reference.
func writeSplitPack(t *testing.T, packsRoot, marker string, workflows ...string) {
	t.Helper()
	packDir := filepath.Join(packsRoot, "split")
	workflowsDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	manifest := "name: split\nversion: \"1.0.0\"\nworkflows:\n"
	for _, name := range workflows {
		manifest += "  - " + name + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(manifest), 0o644))

	helper := `name: helper
version: "1.0.0"
states:
  initial: s
  s:
    type: step
    command: 'echo ` + marker + ` >> "$MARKER_FILE"'
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "helper.yaml"), []byte(helper), 0o644))

	main := `name: main
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main.yaml"), []byte(main), 0o644))
}
