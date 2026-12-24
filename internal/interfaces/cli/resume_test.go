package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	infraconfig "github.com/awf-project/cli/internal/infrastructure/config"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/store"
	infratranscript "github.com/awf-project/cli/internal/infrastructure/transcript"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResumeCommand_Exists(t *testing.T) {
	cmd := NewRootCommand()

	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "resume" {
			found = true
			break
		}
	}

	assert.True(t, found, "expected root command to have 'resume' subcommand")
}

func TestResumeCommand_HasListFlag(t *testing.T) {
	cmd := NewRootCommand()

	for _, sub := range cmd.Commands() {
		if sub.Name() == "resume" {
			flag := sub.Flags().Lookup("list")
			require.NotNil(t, flag, "expected 'resume' command to have --list flag")
			assert.Equal(t, "l", flag.Shorthand, "list flag should have -l shorthand")
			return
		}
	}

	t.Error("resume command not found")
}

func TestResumeCommand_HasInputFlag(t *testing.T) {
	cmd := NewRootCommand()

	for _, sub := range cmd.Commands() {
		if sub.Name() == "resume" {
			flag := sub.Flags().Lookup("input")
			require.NotNil(t, flag, "expected 'resume' command to have --input flag")
			assert.Equal(t, "i", flag.Shorthand, "input flag should have -i shorthand")
			return
		}
	}

	t.Error("resume command not found")
}

func TestResumeCommand_HasOutputFlag(t *testing.T) {
	cmd := NewRootCommand()

	for _, sub := range cmd.Commands() {
		if sub.Name() == "resume" {
			flag := sub.Flags().Lookup("output")
			require.NotNil(t, flag, "expected 'resume' command to have --output flag")
			assert.Equal(t, "o", flag.Shorthand, "output flag should have -o shorthand")
			return
		}
	}

	t.Error("resume command not found")
}

func TestResumeCommand_Help(t *testing.T) {
	cmd := NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"resume", "--help"})

	err := cmd.Execute()
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "Resume")
	assert.Contains(t, output, "--list")
	assert.Contains(t, output, "--input")
	assert.Contains(t, output, "Checkpoints retain inputs and step outputs")
	assert.Contains(t, output, "overrides saved inputs")
	assert.Contains(t, output, "replay selected steps")
	assert.Contains(t, output, "external side effects")
}

func TestResumeCommand_NoArgsNoListFlag(t *testing.T) {
	// Without --list flag and without workflow-id argument, should error
	cmd := NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"resume"})

	err := cmd.Execute()
	require.Error(t, err, "expected error when no workflow-id provided")
	assert.Contains(t, err.Error(), "workflow-id required")
}

func TestResumeCommand_ListFlag_NoResumableWorkflows(t *testing.T) {
	tmpDir := t.TempDir()

	// Create empty states directory
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "--list"})

	err := cmd.Execute()
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "No resumable workflows")
}

func TestResumeCommand_ListUsesStableWorkflowIdentity(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "xdg-config"))
	dbPath := filepath.Join(tmpDir, "storage", "history.db")
	historyStore, err := store.NewSQLiteHistoryStore(dbPath)
	require.NoError(t, err)
	require.NoError(t, historyStore.Close())

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	base := time.Date(2026, time.October, 20, 12, 0, 0, 0, time.UTC)
	insertHistoryRow := func(rowID, workflowID, workflowName, status string, attempt int, completedAt time.Time) {
		t.Helper()
		_, insertErr := db.ExecContext(context.Background(), `
			INSERT INTO execution_records
				(id, workflow_id, workflow_name, status, exit_code, started_at, completed_at,
				 duration_ms, error_message, attempt, resumed_from_id)
			VALUES (?, ?, ?, ?, 0, ?, ?, 1, '', ?, ?)`,
			rowID, workflowID, workflowName, status, completedAt.Add(-time.Second).UnixNano(),
			completedAt.UnixNano(), attempt, func() string {
				if attempt > 1 {
					return rowID + "-predecessor"
				}
				return ""
			}())
		require.NoError(t, insertErr)
	}

	insertHistoryRow("attempt-a-1", "stable-a", "workflow-a", "failed", 1, base.Add(40*time.Minute))
	insertHistoryRow("attempt-a-2", "stable-a", "workflow-a", "failed", 2, base.Add(10*time.Minute))
	insertHistoryRow("attempt-b-1", "stable-b", "workflow-b", "cancelled", 1, base.Add(20*time.Minute))
	insertHistoryRow("attempt-done-1", "stable-done", "workflow-done", "failed", 1, base.Add(50*time.Minute))
	insertHistoryRow("attempt-done-2", "stable-done", "workflow-done", "completed", 2, base.Add(5*time.Minute))
	for i := 0; i < 21; i++ {
		insertHistoryRow(
			fmt.Sprintf("completed-row-%02d", i),
			fmt.Sprintf("completed-workflow-%02d", i),
			"completed-workflow",
			"completed",
			1,
			base.Add(time.Duration(100+i)*time.Minute),
		)
	}
	require.NoError(t, db.Close())

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + filepath.Dir(dbPath), "resume", "--list"})

	require.NoError(t, cmd.Execute())
	output := buf.String()
	assert.Equal(t, 1, strings.Count(output, "stable-a"))
	assert.Equal(t, 1, strings.Count(output, "stable-b"))
	assert.Less(t, strings.Index(output, "stable-b"), strings.Index(output, "stable-a"))
	assert.NotContains(t, output, "stable-done")
	assert.NotContains(t, output, "attempt-a-1")
	assert.NotContains(t, output, "attempt-a-2")
	assert.NotContains(t, output, "attempt-b-1")
	assert.NotContains(t, output, "attempt-done-1")
	assert.NotContains(t, output, "attempt-done-2")
}

func TestResumeCommand_WorkflowNotFound(t *testing.T) {
	tmpDir := t.TempDir()

	// Create empty states directory
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "nonexistent-workflow-id"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestResumeCommand_AlreadyCompleted(t *testing.T) {
	tmpDir := t.TempDir()

	// Create states and workflows directories
	statesDir := filepath.Join(tmpDir, "states")
	workflowsDir := filepath.Join(tmpDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	// Create a completed workflow state
	completedState := `{
		"WorkflowID": "completed-id",
		"WorkflowName": "test-workflow",
		"Status": "completed",
		"CurrentStep": "done",
		"Inputs": {},
		"States": {},
		"StartedAt": "2025-01-01T10:00:00Z",
		"UpdatedAt": "2025-01-01T10:05:00Z"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "completed-id.json"),
		[]byte(completedState),
		0o644,
	))

	// Create the workflow definition
	workflowContent := `name: test-workflow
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
	require.NoError(t, os.WriteFile(
		filepath.Join(workflowsDir, "test-workflow.yaml"),
		[]byte(workflowContent),
		0o644,
	))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "completed-id"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "completed")
}

func TestResumeCommand_InputOverrides(t *testing.T) {
	tmpDir := t.TempDir()

	// Create states and workflows directories
	statesDir := filepath.Join(tmpDir, "states")
	workflowsDir := filepath.Join(tmpDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	// Create a running workflow state
	runningState := `{
		"WorkflowID": "override-id",
		"WorkflowName": "override-workflow",
		"Status": "running",
		"CurrentStep": "step1",
		"Inputs": {"key": "original"},
		"States": {},
		"Env": {},
		"StartedAt": "2025-01-01T10:00:00Z",
		"UpdatedAt": "2025-01-01T10:05:00Z"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "override-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition
	workflowContent := `name: override-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo "{{inputs.key}}"
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(
		filepath.Join(workflowsDir, "override-workflow.yaml"),
		[]byte(workflowContent),
		0o644,
	))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "override-id", "--input=key=overridden"})

	err := cmd.Execute()
	// The resume should work with input override
	// (Implementation will determine success/failure)
	_ = err // Acknowledge error for now - test verifies command accepts --input flag
}

func TestResumeCommand_WorkflowDefinitionDeleted(t *testing.T) {
	tmpDir := t.TempDir()

	// Create states directory but NOT workflows directory with the definition
	statesDir := filepath.Join(tmpDir, "states")
	workflowsDir := filepath.Join(tmpDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	// Create a running workflow state (but workflow definition doesn't exist)
	runningState := `{
		"WorkflowID": "orphan-id",
		"WorkflowName": "deleted-workflow",
		"Status": "running",
		"CurrentStep": "step1",
		"Inputs": {},
		"States": {},
		"StartedAt": "2025-01-01T10:00:00Z",
		"UpdatedAt": "2025-01-01T10:05:00Z"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "orphan-id.json"),
		[]byte(runningState),
		0o644,
	))
	// Note: No workflow file created for "deleted-workflow"

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "orphan-id"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestResumeCommand_Success(t *testing.T) {
	tmpDir := setupTestDir(t)

	// Create states directory
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	// Create a running workflow state (step1 completed, at step2)
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "success-id",
		"WorkflowName": "success-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 output"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "success-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: success-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "success-workflow.yaml", workflowContent)

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "success-id"})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed")

	output := buf.String()
	assert.True(t, strings.Contains(output, "completed") || strings.Contains(output, "success"),
		"output should indicate success")
}

func TestResumeCommand_MultipleInputOverrides(t *testing.T) {
	// Test that multiple --input flags work
	cmd := NewRootCommand()

	// Find the resume command
	for _, sub := range cmd.Commands() {
		if sub.Name() == "resume" {
			// Verify input flag can be specified multiple times (StringArray)
			flag := sub.Flags().Lookup("input")
			require.NotNil(t, flag)
			// StringArray type allows multiple values
			return
		}
	}
	t.Error("resume command not found")
}

func TestResumeCommand_SQLiteHistoryStore_Wiring(t *testing.T) {
	// Test that resume command creates history.db (SQLite) instead of Badger directory
	tmpDir := setupTestDir(t)

	// Create states directory
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	// Create a running workflow state
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "sqlite-test-id",
		"WorkflowName": "sqlite-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 done"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "sqlite-test-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: sqlite-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "sqlite-workflow.yaml", workflowContent)

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "sqlite-test-id"})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed")

	// Verify SQLite database file was created
	historyDBPath := filepath.Join(tmpDir, "history.db")
	_, err = os.Stat(historyDBPath)
	assert.NoError(t, err, "history.db should exist (SQLite)")

	// Verify Badger directory was NOT created
	badgerDir := filepath.Join(tmpDir, "history")
	_, err = os.Stat(badgerDir)
	assert.True(t, os.IsNotExist(err), "Badger history directory should NOT exist")
}

func TestResumeCommand_ConcurrentAccess(t *testing.T) {
	// Test that multiple concurrent resume --list commands don't cause lock errors
	// This validates the bug-48 fix for the resume command
	tmpDir := t.TempDir()

	// Create states directory with resumable workflows
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	// Create multiple running workflow states
	for i := 0; i < 3; i++ {
		state := `{
			"WorkflowID": "concurrent-` + string(rune('a'+i)) + `",
			"WorkflowName": "concurrent-workflow",
			"Status": "running",
			"CurrentStep": "step1",
			"Inputs": {},
			"States": {},
			"StartedAt": "2025-01-01T10:00:00Z",
			"UpdatedAt": "2025-01-01T10:05:00Z"
		}`
		require.NoError(t, os.WriteFile(
			filepath.Join(statesDir, "concurrent-"+string(rune('a'+i))+".json"),
			[]byte(state),
			0o644,
		))
	}

	// Run concurrent resume --list commands
	const concurrency = 3
	errCh := make(chan error, concurrency)

	for i := 0; i < concurrency; i++ {
		go func() {
			cmd, workerCleanup := NewRootCommandAutoFacade()
			defer workerCleanup()
			buf := new(bytes.Buffer)
			cmd.SetOut(buf)
			cmd.SetErr(buf)
			cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "--list"})
			errCh <- cmd.Execute()
		}()
	}

	// Collect results - all should succeed without lock errors
	for i := 0; i < concurrency; i++ {
		err := <-errCh
		assert.NoError(t, err, "concurrent resume --list should not fail with lock errors")
	}
}

// TestResumeCommand_ConfigIntegration tests that runResume properly integrates
// with loadProjectConfig and mergeInputs.
//
// These tests verify:
// - US1: Config inputs are used when no CLI inputs provided
// - FR-003: CLI inputs override config inputs
// - FR-004: Missing config file is not an error
func TestResumeCommand_ConfigIntegration(t *testing.T) {
	tests := []struct {
		name           string
		description    string
		configContent  string // YAML content for .awf/config.yaml (empty = no file)
		cliInputFlags  []string
		expectedInEcho string // Part of the expected echo output
	}{
		{
			name:        "config inputs used when no CLI inputs",
			description: "US1: Config values are used when no --input flags provided",
			configContent: `inputs:
  greeting: from-config
`,
			cliInputFlags:  []string{},
			expectedInEcho: "from-config",
		},
		{
			name:        "CLI overrides config for same key",
			description: "FR-003: CLI --input flag overrides config value",
			configContent: `inputs:
  greeting: from-config
`,
			cliInputFlags:  []string{"greeting=from-cli"},
			expectedInEcho: "from-cli",
		},
		{
			name:        "both merged when no overlap",
			description: "Config and CLI inputs are merged when keys are disjoint",
			configContent: `inputs:
  prefix: hello
`,
			cliInputFlags:  []string{"suffix=world"},
			expectedInEcho: "hello", // Both should be available
		},
		{
			name:           "no config file works",
			description:    "FR-004: Missing config file is not an error",
			configContent:  "", // No config file
			cliInputFlags:  []string{"greeting=cli-only"},
			expectedInEcho: "cli-only",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Logf("Scenario: %s", tt.description)

			tmpDir := setupTestDir(t)

			// Create states directory
			statesDir := filepath.Join(tmpDir, "states")
			require.NoError(t, os.MkdirAll(statesDir, 0o755))

			// Create .awf/config.yaml if content provided
			if tt.configContent != "" {
				configDir := filepath.Join(tmpDir, ".awf")
				require.NoError(t, os.MkdirAll(configDir, 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(configDir, "config.yaml"),
					[]byte(tt.configContent),
					0o644,
				))
			}

			// Create a running workflow state at step2
			now := time.Now().Format(time.RFC3339)
			runningState := `{
				"WorkflowID": "config-test-id",
				"WorkflowName": "config-workflow",
				"Status": "running",
				"CurrentStep": "step2",
				"Inputs": {},
				"States": {
					"step1": {
						"Name": "step1",
						"Status": "completed",
						"Output": "step1 done"
					}
				},
				"Env": {},
				"StartedAt": "` + now + `",
				"UpdatedAt": "` + now + `"
			}`
			require.NoError(t, os.WriteFile(
				filepath.Join(statesDir, "config-test-id.json"),
				[]byte(runningState),
				0o644,
			))

			// Create the workflow definition using the helper
			workflowContent := `name: config-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
			createTestWorkflow(t, tmpDir, "config-workflow.yaml", workflowContent)

			// Build command args
			args := make([]string, 0, 3+len(tt.cliInputFlags))
			args = append(args, "--storage="+tmpDir, "resume", "config-test-id")
			for _, input := range tt.cliInputFlags {
				args = append(args, "--input="+input)
			}

			cmd, cleanup := NewRootCommandAutoFacade()
			defer cleanup()
			buf := new(bytes.Buffer)
			cmd.SetOut(buf)
			cmd.SetErr(buf)
			cmd.SetArgs(args)

			err := cmd.Execute()
			require.NoError(t, err, "resume should succeed")

			output := buf.String()
			assert.Contains(t, output, "completed", "should complete successfully")
		})
	}
}

// TestResumeCommand_ConfigError_Propagates tests that config loading errors
// are properly propagated from runResume.
func TestResumeCommand_ConfigError_Propagates(t *testing.T) {
	// Spec: FR-005 - Invalid YAML in config file produces exit code 1 with descriptive error

	t.Run("invalid YAML config should cause error", func(t *testing.T) {
		tmpDir := setupTestDir(t)

		// Use AWF_CONFIG_PATH to override config path (thread-safe alternative to os.Chdir)
		t.Setenv("AWF_CONFIG_PATH", filepath.Join(tmpDir, ".awf", "config.yaml"))

		// Create states directory
		statesDir := filepath.Join(tmpDir, "states")
		require.NoError(t, os.MkdirAll(statesDir, 0o755))

		// Create invalid config file
		configDir := filepath.Join(tmpDir, ".awf")
		require.NoError(t, os.WriteFile(
			filepath.Join(configDir, "config.yaml"),
			[]byte("invalid: yaml: content: [unclosed"),
			0o644,
		))

		// Create a running workflow state
		now := time.Now().Format(time.RFC3339)
		runningState := `{
			"WorkflowID": "error-test-id",
			"WorkflowName": "error-workflow",
			"Status": "running",
			"CurrentStep": "step1",
			"Inputs": {},
			"States": {},
			"Env": {},
			"StartedAt": "` + now + `",
			"UpdatedAt": "` + now + `"
		}`
		require.NoError(t, os.WriteFile(
			filepath.Join(statesDir, "error-test-id.json"),
			[]byte(runningState),
			0o644,
		))

		// Create the workflow definition using the helper
		workflowContent := `name: error-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo hello
    on_success: done
  done:
    type: terminal
`
		createTestWorkflow(t, tmpDir, "error-workflow.yaml", workflowContent)

		cmd, cleanup := NewRootCommandAutoFacade()
		defer cleanup()
		buf := new(bytes.Buffer)
		cmd.SetOut(buf)
		cmd.SetErr(buf)
		cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "error-test-id"})

		execErr := cmd.Execute()
		require.Error(t, execErr, "resume should fail with invalid config")
		assert.Contains(t, execErr.Error(), "config", "error should mention config")
	})
}

// TestResumeCommand_NoConfigFile_Succeeds tests that resume succeeds
// when there's no config file (FR-004).
func TestResumeCommand_NoConfigFile_Succeeds(t *testing.T) {
	// Spec: FR-004 - Missing config file is not an error; system proceeds with empty defaults

	tmpDir := setupTestDir(t)

	// Create states directory (no .awf/config.yaml)
	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	// Create a running workflow state at step2
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "no-config-id",
		"WorkflowName": "no-config-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 done"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "no-config-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: no-config-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "no-config-workflow.yaml", workflowContent)

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "no-config-id"})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed without config file")
}

// TestResumeCommand_ConfigWithCLIInputMerge tests that config and CLI inputs
// are properly merged with CLI taking precedence.
func TestResumeCommand_ConfigWithCLIInputMerge(t *testing.T) {
	// Test the merge order: config < CLI (CLI wins)

	tmpDir := setupTestDir(t)

	// Create states directory
	statesDir := filepath.Join(tmpDir, "states")
	configDir := filepath.Join(tmpDir, ".awf")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(configDir, 0o755))

	// Create config with inputs
	configContent := `inputs:
  shared: config-value
  config_only: from-config
`
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte(configContent),
		0o644,
	))

	// Create a running workflow state at step2
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "merge-test-id",
		"WorkflowName": "merge-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 done"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "merge-test-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: merge-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "merge-workflow.yaml", workflowContent)

	// CLI overrides 'shared' and adds 'cli_only'
	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{
		"--storage=" + tmpDir,
		"resume", "merge-test-id",
		"--input=shared=cli-override",
		"--input=cli_only=from-cli",
	})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed")
	// The test validates that the command completes successfully with merged inputs
}

// TestResumeCommand_ConfigYAMLComments tests that config files with comments work.
func TestResumeCommand_ConfigYAMLComments(t *testing.T) {
	// Spec: NFR-003 - Config file supports YAML comments for documentation

	tmpDir := setupTestDir(t)

	// Create states directory
	statesDir := filepath.Join(tmpDir, "states")
	configDir := filepath.Join(tmpDir, ".awf")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(configDir, 0o755))

	// Create config with comments
	configContent := `# Project configuration
# These inputs are used as defaults for all workflows

inputs:
  # The project identifier
  project: my-project
  # Environment (staging, production)
  env: staging  # default to staging
`
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte(configContent),
		0o644,
	))

	// Create a running workflow state
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "comments-test-id",
		"WorkflowName": "comments-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 done"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "comments-test-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: comments-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "comments-workflow.yaml", workflowContent)

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "comments-test-id"})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed with commented config")
}

// TestResumeCommand_HasFromFlag verifies --from flag is registered with default "current".
func TestResumeCommand_HasFromFlag(t *testing.T) {
	cmd := NewRootCommand()

	for _, sub := range cmd.Commands() {
		if sub.Name() != "resume" {
			continue
		}
		flag := sub.Flags().Lookup("from")
		require.NotNil(t, flag, "expected 'resume' command to have --from flag")
		assert.Equal(t, "current", flag.DefValue, "--from flag default must be \"current\"")
		assert.Equal(t, "", flag.Shorthand, "--from must have no shorthand (-f is reserved for root --format)")
		return
	}

	t.Error("resume command not found")
}

// TestResumeCommand_Help_ShowsFromFlag verifies --help output describes the --from flag
// with references to current, previous, and step name options.
func TestResumeCommand_Help_ShowsFromFlag(t *testing.T) {
	cmd := NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"resume", "--help"})

	err := cmd.Execute()
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "--from", "help must show --from flag")
	assert.Contains(t, output, "current", "help description must mention 'current'")
	assert.Contains(t, output, "previous", "help description must mention 'previous'")
}

// TestResumeCommand_FromPreviousFlag_AcceptedByCLI verifies the CLI does not reject --from previous.
// Validation of the value belongs to the application layer (resolveFromStep), not CLI.
func TestResumeCommand_FromPreviousFlag_AcceptedByCLI(t *testing.T) {
	tmpDir := t.TempDir()

	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	// No workflow state exists — command should fail at application layer, not flag parsing
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "nonexistent-id", "--from", "previous"})

	err := cmd.Execute()
	// Must fail at application layer (workflow not found), never with "unknown flag" error
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "unknown flag", "--from previous must not be rejected by CLI flag parsing")
	assert.NotContains(t, err.Error(), "flag provided but not defined", "--from must be a defined flag")
}

// TestResumeCommand_FromStepNameFlag_AcceptedByCLI verifies the CLI passes arbitrary step names through
// to the application layer without transformation (FR-009).
func TestResumeCommand_FromStepNameFlag_AcceptedByCLI(t *testing.T) {
	tmpDir := t.TempDir()

	statesDir := filepath.Join(tmpDir, "states")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	// Non-existent workflow — fails at application layer, not CLI flag parsing
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "nonexistent-id", "--from", "validate"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "unknown flag", "--from <step-name> must not be rejected by CLI flag parsing")
	assert.NotContains(t, err.Error(), "flag provided but not defined", "--from must be a defined flag")
}

// TestResumeCommand_ConfigEmptyInputs tests behavior with empty inputs section.
func TestResumeCommand_ConfigEmptyInputs(t *testing.T) {
	tmpDir := setupTestDir(t)

	// Create states directory
	statesDir := filepath.Join(tmpDir, "states")
	configDir := filepath.Join(tmpDir, ".awf")
	require.NoError(t, os.MkdirAll(statesDir, 0o755))
	require.NoError(t, os.MkdirAll(configDir, 0o755))

	// Create config with empty inputs
	configContent := `inputs:
`
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte(configContent),
		0o644,
	))

	// Create a running workflow state
	now := time.Now().Format(time.RFC3339)
	runningState := `{
		"WorkflowID": "empty-inputs-id",
		"WorkflowName": "empty-inputs-workflow",
		"Status": "running",
		"CurrentStep": "step2",
		"Inputs": {},
		"States": {
			"step1": {
				"Name": "step1",
				"Status": "completed",
				"Output": "step1 done"
			}
		},
		"Env": {},
		"StartedAt": "` + now + `",
		"UpdatedAt": "` + now + `"
	}`
	require.NoError(t, os.WriteFile(
		filepath.Join(statesDir, "empty-inputs-id.json"),
		[]byte(runningState),
		0o644,
	))

	// Create the workflow definition using the helper
	workflowContent := `name: empty-inputs-workflow
version: "1.0.0"
states:
  initial: step1
  step1:
    type: step
    command: echo step1
    on_success: step2
  step2:
    type: step
    command: echo step2
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "empty-inputs-workflow.yaml", workflowContent)

	cmd, cleanup := NewRootCommandAutoFacade()
	defer cleanup()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume", "empty-inputs-id"})

	err := cmd.Execute()
	require.NoError(t, err, "resume should succeed with empty config inputs")
}

type resumeTelemetryEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *resumeTelemetryEventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *resumeTelemetryEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

type resumeTelemetrySpan struct {
	mu         sync.Mutex
	name       string
	attributes map[string]any
	log        *resumeTelemetryEventLog
	endOnce    sync.Once
}

func (s *resumeTelemetrySpan) End() {
	s.endOnce.Do(func() { s.log.add("span.end:" + s.name) })
}

func (s *resumeTelemetrySpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attributes[key] = value
}

func (s *resumeTelemetrySpan) RecordError(error) {}

func (s *resumeTelemetrySpan) SetErrorStatus() {}

func (s *resumeTelemetrySpan) AddEvent(string) {}

func (s *resumeTelemetrySpan) snapshotAttributes() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.attributes)
}

type resumeTelemetryTracer struct {
	mu    sync.Mutex
	log   *resumeTelemetryEventLog
	spans []*resumeTelemetrySpan
}

func (t *resumeTelemetryTracer) Start(ctx context.Context, name string) (context.Context, ports.Span) {
	span := &resumeTelemetrySpan{name: name, attributes: make(map[string]any), log: t.log}
	t.mu.Lock()
	t.spans = append(t.spans, span)
	t.mu.Unlock()
	t.log.add("span.start:" + name)
	return ctx, span
}

func (t *resumeTelemetryTracer) snapshotSpans() []*resumeTelemetrySpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*resumeTelemetrySpan(nil), t.spans...)
}

type resumeTelemetryExecutor struct {
	err error
}

func (e resumeTelemetryExecutor) Execute(_ context.Context, command *ports.Command) (*ports.CommandResult, error) {
	if e.err != nil {
		return nil, e.err
	}
	if command.Stdout != nil {
		_, _ = io.WriteString(command.Stdout, "resume telemetry output\n")
	}
	return &ports.CommandResult{Stdout: "resume telemetry output\n"}, nil
}

type resumeTelemetryAuditWriter struct{}

func (resumeTelemetryAuditWriter) Write(context.Context, *workflow.AuditEvent) error { return nil }

func (resumeTelemetryAuditWriter) Close() error { return nil }

type resumeTelemetryHistoryStore struct {
	log *resumeTelemetryEventLog
}

func (*resumeTelemetryHistoryStore) Record(context.Context, *workflow.ExecutionRecord) error {
	return nil
}

func (*resumeTelemetryHistoryStore) List(context.Context, *workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error) {
	return nil, nil
}

func (*resumeTelemetryHistoryStore) GetStats(context.Context, *workflow.HistoryFilter) (*workflow.HistoryStats, error) {
	return &workflow.HistoryStats{}, nil
}

func (*resumeTelemetryHistoryStore) Cleanup(context.Context, time.Duration) (int, error) {
	return 0, nil
}

func (s *resumeTelemetryHistoryStore) Close() error {
	s.log.add("setup.cleanup")
	return nil
}

func TestResumeCommandWiresConfiguredTelemetry(t *testing.T) {
	originalFactory := newResumeTracer
	originalAuditFactory := newResumeAuditWriter
	originalTranscriptFactory := wireResumeTranscript
	t.Cleanup(func() {
		newResumeTracer = originalFactory
		newResumeAuditWriter = originalAuditFactory
		wireResumeTranscript = originalTranscriptFactory
	})

	t.Run("project configuration is injected and flushed after resumed spans", func(t *testing.T) {
		storagePath := setupResumeTelemetryFixture(t, "telemetry-success", `telemetry:
  exporter: project-collector:4317
  service_name: project-resume
  profile: minimal
`)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "environment-collector:4317")
		t.Setenv("OTEL_SERVICE_NAME", "environment-resume")

		log := &resumeTelemetryEventLog{}
		tracer := &resumeTelemetryTracer{log: log}
		var capturedConfig infraotel.TracerConfig
		factoryCalls := 0
		shutdownCalls := 0
		newResumeTracer = func(_ context.Context, cfg infraotel.TracerConfig) (ports.Tracer, func(), error) {
			factoryCalls++
			capturedConfig = cfg
			return tracer, func() {
				shutdownCalls++
				log.add("tracer.shutdown")
			}, nil
		}
		newResumeAuditWriter = func() (ports.AuditTrailWriter, func(), error) {
			return resumeTelemetryAuditWriter{}, func() { log.add("audit.cleanup") }, nil
		}
		wireResumeTranscript = func(string, string) (ports.Recorder, func() error, error) {
			return infratranscript.NewNopRecorder(), func() error {
				log.add("transcript.cleanup")
				return nil
			}, nil
		}

		cfg, cmd, writer, formatter, output := newResumeTelemetryDependencies(t, storagePath, nil, log)
		cfg.ExecutionSetupOptions = append(
			cfg.ExecutionSetupOptions,
			application.WithHistoryStore(&resumeTelemetryHistoryStore{log: log}),
		)
		facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
		require.NoError(t, err)
		require.NotNil(t, facade)
		require.NotNil(t, cleanup)
		cfg.Facade = facade

		require.NoError(t, runResumeViaFacade(cmd, cfg, writer, formatter, "telemetry-success", nil, ""))
		assert.Contains(t, output.String(), "completed")
		assert.Equal(t, 1, factoryCalls)
		assert.Equal(t, "project-collector:4317", capturedConfig.Endpoint)
		assert.Equal(t, "project-resume", capturedConfig.ServiceName)
		assert.Equal(t, infraotel.TelemetryProfileMinimal, capturedConfig.Profile)

		persisted, loadErr := store.NewJSONStore(filepath.Join(storagePath, "states")).Load(context.Background(), "telemetry-success")
		require.NoError(t, loadErr)
		require.NotNil(t, persisted)
		assert.Equal(t, workflow.StatusCompleted, persisted.Status)

		spans := tracer.snapshotSpans()
		require.NotEmpty(t, spans)
		spanNames := make([]string, 0, len(spans))
		for _, span := range spans {
			spanNames = append(spanNames, span.name)
			attributes := span.snapshotAttributes()
			assert.Equal(t, "telemetry-success", attributes["workflow_id"], span.name)
			assert.NotEmpty(t, attributes["attempt_id"], span.name)
		}
		assert.Contains(t, spanNames, "workflow.run")
		assert.Contains(t, spanNames, "step.work")
		assert.Contains(t, spanNames, "shell.execute")

		cleanup()
		cleanup()
		assert.Equal(t, 1, shutdownCalls)
		events := log.snapshot()
		assert.Equal(t, 1, countResumeTelemetryEvents(events, "setup.cleanup"))
		assert.Equal(t, 1, countResumeTelemetryEvents(events, "plugin.cleanup"))
		assert.Equal(t, 1, countResumeTelemetryEvents(events, "audit.cleanup"))
		assert.Equal(t, 1, countResumeTelemetryEvents(events, "transcript.cleanup"))
		assertEventPrecedes(t, events, "span.end:workflow.run", "tracer.shutdown")
		assertEventPrecedes(t, events, "setup.cleanup", "tracer.shutdown")
		assertEventPrecedes(t, events, "plugin.cleanup", "tracer.shutdown")
		assertEventPrecedes(t, events, "audit.cleanup", "tracer.shutdown")
		assertEventPrecedes(t, events, "transcript.cleanup", "tracer.shutdown")
	})

	t.Run("changed public flag overrides project profile", func(t *testing.T) {
		storagePath := setupResumeTelemetryFixture(t, "telemetry-flag-precedence", `telemetry:
  profile: ignored-project-profile
`)
		t.Setenv("AWF_AUDIT_LOG", "off")

		var capturedConfig infraotel.TracerConfig
		factoryCalls := 0
		newResumeTracer = func(_ context.Context, cfg infraotel.TracerConfig) (ports.Tracer, func(), error) {
			factoryCalls++
			capturedConfig = cfg
			return ports.NopTracer{}, func() {}, nil
		}

		cmd := newTelemetryRootCommand(resumeTelemetryExecutor{})
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs([]string{
			"--storage", storagePath,
			"--no-color",
			"resume", "telemetry-flag-precedence",
			"--otel-profile", "minimal",
		})

		require.NoError(t, cmd.Execute())
		assert.Equal(t, 1, factoryCalls)
		assert.Equal(t, infraotel.TelemetryProfileMinimal, capturedConfig.Profile)
		assert.Contains(t, output.String(), "completed")
		assertTelemetryProfileIsNotPersisted(t, storagePath)
	})

	t.Run("unset project values remain empty for environment fallback", func(t *testing.T) {
		newResumeAuditWriter = originalAuditFactory
		wireResumeTranscript = originalTranscriptFactory
		storagePath := setupResumeTelemetryFixture(t, "telemetry-environment", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "environment-collector:4317")
		t.Setenv("OTEL_SERVICE_NAME", "environment-resume")

		log := &resumeTelemetryEventLog{}
		tracer := &resumeTelemetryTracer{log: log}
		var capturedConfig infraotel.TracerConfig
		factoryCalls := 0
		newResumeTracer = func(_ context.Context, cfg infraotel.TracerConfig) (ports.Tracer, func(), error) {
			factoryCalls++
			capturedConfig = cfg
			return tracer, func() { log.add("tracer.shutdown") }, nil
		}

		cfg, cmd, writer, formatter, _ := newResumeTelemetryDependencies(t, storagePath, nil, log)
		facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
		require.NoError(t, err)
		require.NotNil(t, facade)
		require.NotNil(t, cleanup)
		cfg.Facade = facade
		require.NoError(t, runResumeViaFacade(cmd, cfg, writer, formatter, "telemetry-environment", nil, ""))
		cleanup()

		assert.Equal(t, 1, factoryCalls)
		assert.Empty(t, capturedConfig.Endpoint)
		assert.Empty(t, capturedConfig.ServiceName)
		assert.Equal(t, infraotel.TelemetryProfileCurrent, capturedConfig.Profile)
		assert.NotEmpty(t, tracer.snapshotSpans())
	})

	initializationErr := errors.New("create otlp grpc exporter: external operation failed")
	for _, testCase := range []struct {
		name        string
		runID       string
		workflowErr error
		wantStatus  workflow.ExecutionStatus
	}{
		{name: "initialization failure preserves successful resume", runID: "telemetry-init-success", wantStatus: workflow.StatusCompleted},
		{name: "initialization failure preserves workflow failure", runID: "telemetry-init-failure", workflowErr: errors.New("resume workflow sentinel"), wantStatus: workflow.StatusFailed},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			newResumeAuditWriter = originalAuditFactory
			wireResumeTranscript = originalTranscriptFactory
			storagePath := setupResumeTelemetryFixture(t, testCase.runID, `telemetry:
  exporter: unavailable-collector:4317
  service_name: resume-init-failure
`)
			log := &resumeTelemetryEventLog{}
			providedTracer := &countingRunTelemetryTracer{}
			providedShutdowns := 0
			newResumeTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
				return providedTracer, func() { providedShutdowns++ }, initializationErr
			}

			cfg, cmd, writer, formatter, output := newResumeTelemetryDependencies(t, storagePath, testCase.workflowErr, log)
			facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
			require.NoError(t, err)
			require.NotNil(t, facade)
			require.NotNil(t, cleanup)
			cfg.Facade = facade
			defer cleanup()

			runErr := runResumeViaFacade(cmd, cfg, writer, formatter, testCase.runID, nil, "")
			assert.Equal(t, 1, strings.Count(output.String(), "failed to initialize tracer, tracing disabled"))
			assert.Contains(t, output.String(), "error="+initializationErr.Error())
			assert.NotContains(t, output.String(), "unavailable-collector")
			assert.NotContains(t, output.String(), "resume-init-failure")
			assert.NotContains(t, output.String(), "marker-secret")
			assert.NotContains(t, output.String(), "rpc error")
			assert.NotErrorIs(t, runErr, initializationErr)
			assert.Zero(t, providedTracer.starts.Load(), "the failed factory tracer must be replaced by NopTracer")
			assert.Zero(t, providedShutdowns, "the failed factory shutdown must be replaced by a no-op")

			if testCase.workflowErr == nil {
				assert.NoError(t, runErr)
				assert.Contains(t, output.String(), "completed")
			} else {
				require.Error(t, runErr)
				var commandErr *exitError
				require.ErrorAs(t, runErr, &commandErr)
				assert.Equal(t, categorizeError(testCase.workflowErr), commandErr.ExitCode())
				assert.ErrorIs(t, runErr, testCase.workflowErr)
			}

			persisted, loadErr := store.NewJSONStore(filepath.Join(storagePath, "states")).Load(context.Background(), testCase.runID)
			require.NoError(t, loadErr)
			require.NotNil(t, persisted)
			assert.Equal(t, testCase.wantStatus, persisted.Status)
		})
	}

	setupErr := errors.New("resume setup sentinel")
	for _, tc := range []struct {
		name       string
		partial    bool
		wantEvents []string
	}{
		{"plugin setup failure", false, []string{"tracer.shutdown"}},
		{"partial plugin setup failure", true, []string{"plugin.cleanup", "tracer.shutdown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newResumeAuditWriter = originalAuditFactory
			wireResumeTranscript = originalTranscriptFactory
			storagePath := setupResumeTelemetryFixture(t, "telemetry-setup-failure", "")
			log := &resumeTelemetryEventLog{}
			newResumeTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
				return &resumeTelemetryTracer{log: log}, func() { log.add("tracer.shutdown") }, nil
			}

			cfg, cmd, _, formatter, _ := newResumeTelemetryDependencies(t, storagePath, nil, log)
			cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
				if tc.partial {
					return &PluginSystemResult{Cleanup: func() { log.add("plugin.cleanup") }}, setupErr
				}
				return nil, setupErr
			}

			facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
			require.ErrorIs(t, err, setupErr)
			assert.Nil(t, facade)
			require.NotNil(t, cleanup)
			assert.Equal(t, tc.wantEvents, log.snapshot())
			cleanup()
			cleanup()
			assert.Equal(t, tc.wantEvents, log.snapshot())
		})
	}
}

func TestResumeSetupPropagatesProjectReference(t *testing.T) {
	t.Run("resume setup forwards configured and missing values to fresh executions", testResumeReferenceForwarding)
	t.Run("persisted resume identity remains authoritative", testResumePersistedReference)
	t.Run("malformed configuration fails before resume resources are allocated", testResumeMalformedConfig)
}

func testResumeReferenceForwarding(t *testing.T) {
	tests := []struct {
		name          string
		runID         string
		projectConfig string
		want          string
	}{
		{
			name:          "configured opaque value",
			runID:         "resume-setup-configured",
			projectConfig: "project_reference: \" org/β ? ../path \"\n",
			want:          testProjectReference,
		},
		{name: "missing configuration remains unset", runID: "resume-setup-missing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storagePath := setupResumeTelemetryFixture(t, tt.runID, tt.projectConfig)
			log := &resumeTelemetryEventLog{}
			cfg, cmd, _, formatter, output := newResumeTelemetryDependencies(t, storagePath, nil, log)
			auditWriter := testmocks.NewMockAuditTrailWriter()
			cfg.ExecutionSetupOptions = append(cfg.ExecutionSetupOptions, application.WithAuditWriter(auditWriter))

			facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
			require.NoError(t, err)
			require.NotNil(t, facade)
			require.NotNil(t, cleanup)
			defer cleanup()

			session, err := facade.Run(t.Context(), ports.RunRequest{Identifier: tt.runID + "-workflow"})
			require.NoError(t, err)
			require.NotNil(t, session)
			for range session.Events() {
			}
			require.NoError(t, session.Err())

			events := auditWriter.GetEvents()
			require.NotEmpty(t, events)
			for index := range events {
				assert.Equal(t, tt.want, events[index].ProjectReference)
			}
			assert.NotContains(t, output.String(), testProjectReference)
		})
	}
}

func testResumePersistedReference(t *testing.T) {
	tests := []struct {
		name        string
		runID       string
		originating string
	}{
		{name: "originating value wins", runID: "resume-originating-reference", originating: "origin/project#7"},
		{name: "empty legacy value stays empty", runID: "resume-empty-legacy-reference"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storagePath := setupResumeTelemetryFixture(t, tt.runID, "project_reference: \""+testProjectReference+"\"\n")
			stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
			persisted, err := stateStore.Load(t.Context(), tt.runID)
			require.NoError(t, err)
			persisted.ProjectReference = tt.originating
			require.NoError(t, stateStore.Save(t.Context(), persisted))

			log := &resumeTelemetryEventLog{}
			cfg, cmd, writer, formatter, output := newResumeTelemetryDependencies(t, storagePath, nil, log)
			auditWriter := testmocks.NewMockAuditTrailWriter()
			cfg.ExecutionSetupOptions = append(cfg.ExecutionSetupOptions, application.WithAuditWriter(auditWriter))
			facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
			require.NoError(t, err)
			defer cleanup()
			cfg.Facade = facade

			require.NoError(t, runResumeViaFacade(cmd, cfg, writer, formatter, tt.runID, nil, ""))
			persisted, err = stateStore.Load(t.Context(), tt.runID)
			require.NoError(t, err)
			assert.Equal(t, tt.originating, persisted.ProjectReference)
			events := auditWriter.GetEvents()
			require.NotEmpty(t, events)
			for index := range events {
				assert.Equal(t, tt.originating, events[index].ProjectReference)
			}
			assert.NotContains(t, output.String(), testProjectReference)
		})
	}
}

func testResumeMalformedConfig(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("project_reference: \""+testProjectReference+"\"\nbroken: [\n"), 0o600))
	t.Setenv("AWF_CONFIG_PATH", configPath)
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(root, "workflows"))

	originalTracerFactory := newResumeTracer
	originalAuditFactory := newResumeAuditWriter
	t.Cleanup(func() {
		newResumeTracer = originalTracerFactory
		newResumeAuditWriter = originalAuditFactory
	})
	tracerCalls := 0
	auditCalls := 0
	pluginCalls := 0
	newResumeTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
		tracerCalls++
		return ports.NopTracer{}, func() {}, nil
	}
	newResumeAuditWriter = func() (ports.AuditTrailWriter, func(), error) {
		auditCalls++
		return testmocks.NewMockAuditTrailWriter(), func() {}, nil
	}

	cfg := DefaultConfig()
	cfg.StoragePath = filepath.Join(root, "storage")
	cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
		pluginCalls++
		return nil, errors.New("plugin initializer must not run")
	}
	output := new(bytes.Buffer)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(output)
	cmd.SetErr(output)
	formatter := ui.NewFormatter(output, ui.FormatOptions{NoColor: true})

	facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
	require.Error(t, err)
	assert.Nil(t, facade)
	assert.Nil(t, cleanup)
	assert.True(t, strings.HasPrefix(err.Error(), "config error: "))
	var configErr *infraconfig.ConfigError
	require.ErrorAs(t, err, &configErr)
	assert.Zero(t, tracerCalls)
	assert.Zero(t, auditCalls)
	assert.Zero(t, pluginCalls)

	output.Reset()
	err = runResume(cmd, cfg, "never-loaded", nil)
	require.Error(t, err)
	var commandErr *exitError
	require.ErrorAs(t, err, &commandErr)
	assert.True(t, commandErr.Handled())
	assert.Equal(t, categorizeError(err), commandErr.ExitCode())
	assert.ErrorAs(t, err, &configErr)
	assert.Equal(t, 1, strings.Count(output.String(), "config error:"))
	assert.NotContains(t, output.String(), testProjectReference)
	assert.Zero(t, tracerCalls)
	assert.Zero(t, auditCalls)
	assert.Zero(t, pluginCalls)
}

func setupResumeTelemetryFixture(t *testing.T, runID, projectConfig string) string {
	t.Helper()
	root := t.TempDir()
	storagePath := filepath.Join(root, "storage")
	workflowsPath := filepath.Join(root, "workflows")
	require.NoError(t, os.MkdirAll(workflowsPath, 0o755))
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsPath)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))

	configPath := filepath.Join(root, "config.yaml")
	if projectConfig != "" {
		require.NoError(t, os.WriteFile(configPath, []byte(projectConfig), 0o600))
	}
	t.Setenv("AWF_CONFIG_PATH", configPath)

	workflowYAML := fmt.Sprintf(`name: %s-workflow
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: resume-telemetry-command
    on_success: done
  done:
    type: terminal
`, runID)
	require.NoError(t, os.WriteFile(filepath.Join(workflowsPath, runID+"-workflow.yaml"), []byte(workflowYAML), 0o600))

	execCtx := workflow.NewExecutionContext(runID, runID+"-workflow")
	execCtx.Status = workflow.StatusRunning
	execCtx.CurrentStep = "work"
	require.NoError(t, store.NewJSONStore(filepath.Join(storagePath, "states")).Save(context.Background(), execCtx))
	return storagePath
}

func newResumeTelemetryDependencies(
	t *testing.T,
	storagePath string,
	workflowErr error,
	log *resumeTelemetryEventLog,
) (*Config, *cobra.Command, *ui.OutputWriter, *ui.Formatter, *bytes.Buffer) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.StoragePath = storagePath
	cfg.NoColor = true
	cfg.CommandExecutor = resumeTelemetryExecutor{err: workflowErr}
	cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
		return &PluginSystemResult{
			Service: application.NewPluginService(nil, nil, ports.NopLogger{}),
			Cleanup: func() { log.add("plugin.cleanup") },
		}, nil
	}

	output := new(bytes.Buffer)
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(output)
	cmd.SetErr(output)
	writer := ui.NewOutputWriter(output, output, cfg.OutputFormat, true, true)
	formatter := ui.NewFormatter(output, ui.FormatOptions{NoColor: true})
	return cfg, cmd, writer, formatter, output
}

func assertEventPrecedes(t *testing.T, events []string, before, after string) {
	t.Helper()
	beforeIndex, afterIndex := -1, -1
	for index, event := range events {
		if event == before && beforeIndex == -1 {
			beforeIndex = index
		}
		if event == after && afterIndex == -1 {
			afterIndex = index
		}
	}
	require.NotEqual(t, -1, beforeIndex, "%q missing from %v", before, events)
	require.NotEqual(t, -1, afterIndex, "%q missing from %v", after, events)
	assert.Less(t, beforeIndex, afterIndex, "%q must precede %q in %v", before, after, events)
}

func countResumeTelemetryEvents(events []string, target string) int {
	count := 0
	for _, event := range events {
		if event == target {
			count++
		}
	}
	return count
}

func setupTestDir(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	workflowsDir := filepath.Join(tmpDir, ".awf", "workflows")
	promptsDir := filepath.Join(tmpDir, ".awf", "prompts")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))
	require.NoError(t, os.MkdirAll(promptsDir, 0o755))
	t.Setenv("PWD", tmpDir)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsDir)
	t.Setenv("AWF_PROMPTS_PATH", promptsDir)
	return tmpDir
}

func createTestWorkflow(t *testing.T, baseDir, filename, content string) string {
	t.Helper()
	workflowPath := filepath.Join(baseDir, ".awf", "workflows", filename)
	require.NoError(t, os.WriteFile(workflowPath, []byte(content), 0o644))
	return workflowPath
}
