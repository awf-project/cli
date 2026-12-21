package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTUIBridgePropagatesProjectReference(t *testing.T) {
	const opaque = " org/β ? ../path "

	tests := []struct {
		name          string
		configContent string
		writeConfig   bool
		want          string
	}{
		{name: "configured opaque value", configContent: "project_reference: \" org/β ? ../path \"\n", writeConfig: true, want: opaque},
		{name: "explicit empty value", configContent: "project_reference: \"\"\n", writeConfig: true},
		{name: "absent configuration"},
		{name: "malformed configuration", configContent: "project_reference: \" org/β ? ../path \"\nbroken: [\n", writeConfig: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			workflowDir := filepath.Join(root, "workflows")
			require.NoError(t, os.MkdirAll(workflowDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "project-reference.yaml"), []byte(`name: project-reference
version: "1.0.0"
states:
  initial: done
  done:
    type: terminal
`), 0o600))

			configPath := filepath.Join(root, "project-config.yaml")
			if tt.writeConfig {
				require.NoError(t, os.WriteFile(configPath, []byte(tt.configContent), 0o600))
			}
			t.Setenv("AWF_CONFIG_PATH", configPath)
			t.Setenv("AWF_WORKFLOWS_PATH", workflowDir)
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
			auditPath := filepath.Join(root, "audit.jsonl")
			t.Setenv("AWF_AUDIT_LOG", auditPath)

			stderrR, stderrW, err := os.Pipe()
			require.NoError(t, err)
			oldStderr := os.Stderr
			os.Stderr = stderrW
			t.Cleanup(func() { os.Stderr = oldStderr })
			var diagnostics strings.Builder
			diagnosticsDone := make(chan struct{})
			go func() {
				_, _ = io.Copy(&diagnostics, stderrR)
				close(diagnosticsDone)
			}()

			bridge, inputReader, cleanup, err := buildBridge(t.Context())
			require.NoError(t, err)
			require.NotNil(t, bridge)
			require.NotNil(t, inputReader)
			require.NotNil(t, cleanup)
			t.Cleanup(cleanup)

			msg := bridge.RunWorkflowViaFacade(t.Context(), "project-reference", nil)()
			started, ok := msg.(ExecutionStartedMsg)
			require.True(t, ok, "expected ExecutionStartedMsg, got %T", msg)
			require.NotNil(t, started.Session)

			terminalEvents := 0
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
		eventLoop:
			for {
				select {
				case event, open := <-started.Session.Events():
					if !open {
						break eventLoop
					}
					if event.Kind == ports.EventWorkflowCompleted || event.Kind == ports.EventWorkflowFailed {
						terminalEvents++
						assert.Equal(t, ports.EventWorkflowCompleted, event.Kind)
					}
				case <-deadline.C:
					t.Fatal("timed out waiting for TUI workflow completion")
				}
			}
			assert.Equal(t, 1, terminalEvents)

			contents, err := os.ReadFile(auditPath) //nolint:gosec // test-owned audit path.
			require.NoError(t, err)
			scanner := bufio.NewScanner(strings.NewReader(string(contents)))
			auditEvents := 0
			for scanner.Scan() {
				var event workflow.AuditEvent
				require.NoError(t, json.Unmarshal(scanner.Bytes(), &event))
				auditEvents++
				assertTUIAuditProjectReference(t, scanner.Text(), event, tt.want)
			}
			require.NoError(t, scanner.Err())
			assert.Positive(t, auditEvents)

			require.NoError(t, stderrW.Close())
			<-diagnosticsDone
			assert.NotContains(t, diagnostics.String(), opaque)
			assert.NotContains(t, diagnostics.String(), "project config")
		})
	}
}

func assertTUIAuditProjectReference(t *testing.T, record string, event workflow.AuditEvent, want string) {
	t.Helper()
	if want == "" {
		assert.NotContains(t, record, "project_reference")
		return
	}
	assert.Equal(t, want, event.ProjectReference)
}

func TestNewCommand_Metadata(t *testing.T) {
	cmd := NewCommand()
	require.NotNil(t, cmd)

	assert.Equal(t, "tui", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	assert.NotNil(t, cmd.RunE)
}

func TestValidateTerminal_FailsWithoutTerminal(t *testing.T) {
	t.Setenv("TERM", "")

	err := validateTerminal()

	require.Error(t, err)
	assert.ErrorIs(t, err, errNoTerminal)
}

func TestValidateTerminal_FailsWithDumbTerminal(t *testing.T) {
	t.Setenv("TERM", "dumb")

	err := validateTerminal()

	require.Error(t, err)
	assert.ErrorIs(t, err, errDumbTerminal)
}

func TestValidateTerminal_SucceedsWithCapableTerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")

	err := validateTerminal()

	assert.NoError(t, err)
}

func TestRunTUI_FailsWithoutTerminal(t *testing.T) {
	t.Setenv("TERM", "")

	err := runTUI(NewCommand())

	require.Error(t, err)
	assert.ErrorIs(t, err, errNoTerminal)
}

func TestRunTUI_FailsWithDumbTerminal(t *testing.T) {
	t.Setenv("TERM", "dumb")

	err := runTUI(NewCommand())

	require.Error(t, err)
	assert.ErrorIs(t, err, errDumbTerminal)
}

func TestBuildBridge_ReturnsNonNilBridge(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	bridge, _, cleanup, err := buildBridge(context.Background())
	defer cleanup()

	require.NoError(t, err)
	require.NotNil(t, bridge)
	assert.NotNil(t, bridge.workflows, "bridge must have a workflow lister")
}

func TestBuildBridge_DoesNotSynthesizeNotifierWithoutExternalPlugins(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(root, "workflows"))
	t.Setenv("AWF_AUDIT_LOG", "off")

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".awf"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "workflows"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".awf", "config.yaml"), []byte(
		"notifier:\n  backend: recording\n  default_channel: alerts\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "workflows", "notify.yaml"), []byte(`name: notify
version: "1.0"
states:
  initial: send
  send:
    type: operation
    operation: notifier.send
    inputs:
      text: hello
    on_success: done
  done:
    type: terminal
    status: success
`), 0o600))

	bridge, _, cleanup, err := buildBridge(context.Background())
	defer cleanup()

	require.NoError(t, err)
	require.NotNil(t, bridge)
	assert.Error(t, bridge.workflows.ValidateWorkflow(context.Background(), "notify"))
}

func TestTUICommandValidatesTerminalBeforeStartingInfrastructure(t *testing.T) {
	cmd := NewCommand()
	require.NotNil(t, cmd)
	assert.Equal(t, "tui", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	require.NotNil(t, cmd.RunE)
	terminalRoot := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(terminalRoot, "must-not-exist"))
	t.Setenv("TERM", "")
	require.ErrorIs(t, runTUI(cmd), errNoTerminal)
	_, statErr := os.Stat(filepath.Join(terminalRoot, "must-not-exist"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "terminal validation must precede infrastructure construction")
}

func TestBuildWorkflowPaths_IncludesLocalAndGlobal(t *testing.T) {
	paths := buildWorkflowPaths()

	assert.GreaterOrEqual(t, len(paths), 2, "must include at least local and global paths")
}

func TestNopLogger_SatisfiesInterface(t *testing.T) {
	l := &nopLogger{}
	l.Debug("test")
	l.Info("test")
	l.Warn("test")
	l.Error("test")
	ctx := l.WithContext(map[string]any{"key": "val"})
	assert.NotNil(t, ctx)
}
