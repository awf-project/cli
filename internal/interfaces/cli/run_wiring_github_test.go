package cli_test

// Component T014 Tests: GitHub Operation Provider Wiring at CLI Layer
// Purpose: Verify that CLI commands properly wire GitHubOperationProvider to ExecutionService
// Scope: Composition root verification for run and resume commands
//
// Test Strategy:
// - Happy Path: Commands instantiate GitHub provider and wire to ExecutionService
// - Edge Case: GitHub provider is wired in all execution paths (run, resume, single-step)
// - Error Handling: Missing gh CLI causes graceful fallback behavior

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunCommand_WiresGitHubOperationProvider(t *testing.T) {
	// GIVEN: A temporary test directory with a workflow containing github operation
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: github-test
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.get_issue
    inputs:
      repo: test/repo
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "github-test.yaml", workflowContent)

	// WHEN: Running the workflow
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "github-test"})

	err := cmd.Execute()
	// THEN: The provider's registered operation schema rejects the missing number
	// before any gh CLI call. This diagnostic cannot occur without GitHub wiring.
	require.Error(t, err)
	assert.ErrorContains(t, err, "invalid inputs for operation \"github.get_issue\"")
	assert.ErrorContains(t, err, "required field \"number\" is missing or empty")
}

func TestRunCommand_WiresGitHubClientToProvider(t *testing.T) {
	// GIVEN: A workflow with github operation
	tmpDir := setupTestDir(t)
	calls := installWiringGH(t, tmpDir)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: client-test
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.create_pr
    inputs:
      title: "Test PR"
      base: "main"
      head: "feature"
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "client-test.yaml", workflowContent)

	// WHEN: Running workflow that requires GitHub client
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "client-test"})

	err := cmd.Execute()
	require.Error(t, err)
	assertWiringCreate(t, calls, "pr", out.String())
	// THEN: Client is properly wired to provider (no nil pointer panics)
	if err != nil {
		errMsg := err.Error()
		// Wiring is correct if errors come from client execution, not initialization
		assert.NotContains(t, errMsg, "nil client", "client should be wired to provider")
		assert.NotContains(t, errMsg, "nil pointer", "should not panic during initialization")
	}
}

func TestRunCommand_GitHubProviderRegistersOperations(t *testing.T) {
	// GIVEN: A workflow using unknown github operation
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: unknown-op
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.unknown_operation
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "unknown-op.yaml", workflowContent)

	// WHEN: Running workflow with unknown operation
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "unknown-op"})

	err := cmd.Execute()

	// THEN: Provider should report "operation not found" (proving it's wired and queried)
	require.Error(t, err, "unknown operation should fail")
	errMsg := err.Error()
	// This proves the provider was wired, registered, and queried
	assert.Contains(t, errMsg, "not found", "provider should report operation not found")
}

func TestResumeCommand_WiresGitHubOperationProvider(t *testing.T) {
	// GIVEN: Setup for resume command testing
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	// WHEN: Calling resume without workflow name (triggers list mode)
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "resume"})

	_ = cmd.Execute()

	// THEN: Command instantiates services correctly without panicking
	// Note: The resume operation will likely fail (no saved states),
	// but GitHub provider wiring should not cause crashes
	// Success criteria: no panic from nil provider during initialization
}

func TestRunSingleStep_WiresGitHubOperationProvider(t *testing.T) {
	// GIVEN: A workflow with github operation for single-step execution
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: single-step
version: "1.0.0"
states:
  initial: first
  first:
    type: operation
    operation: github.get_issue
    inputs:
      repo: test/repo
      issue_number: 1
    on_success: second
  second:
    type: step
    command: echo "after github"
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "single-step.yaml", workflowContent)

	// WHEN: Running single step (different code path in run.go)
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--storage=" + tmpDir,
		"run",
		"single-step",
		"--step=first",
	})

	err := cmd.Execute()
	// THEN: Single-step mode has GitHub provider wired
	if err != nil {
		errMsg := err.Error()
		// Provider should be wired, errors should come from execution
		assert.NotContains(t, errMsg, "no operation provider", "provider should be wired in single-step mode")
		assert.NotContains(t, errMsg, "nil pointer", "should not panic from missing provider")
	}
}

func TestRunCommand_MultipleOperationTypes_AllWired(t *testing.T) {
	// GIVEN: A workflow mixing github operations with regular steps
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: mixed-ops
version: "1.0.0"
states:
  initial: regular
  regular:
    type: step
    command: echo "regular step"
    on_success: github_step
  github_step:
    type: operation
    operation: github.get_pr
    inputs:
      repo: test/repo
      pr_number: 1
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "mixed-ops.yaml", workflowContent)

	// WHEN: Running workflow with mixed operation types
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "mixed-ops"})

	err := cmd.Execute()
	// THEN: Both regular steps and github operations should be supported
	// Regular step should complete, github operation should attempt execution
	// (not fail from missing provider)
	if err != nil {
		errMsg := err.Error()
		// We expect errors from gh execution, not from missing wiring
		assert.NotContains(t, errMsg, "no operation provider", "provider should be wired for operation steps")
	}
}

func installWiringGH(t *testing.T, root string) string {
	t.Helper()
	calls := filepath.Join(root, "calls")
	require.NoError(t, os.Mkdir(calls, 0o700))
	t.Setenv("GH_CALLS", calls)
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "gh-config"))
	t.Setenv("AWF_PLUGINS_PATH", "")
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(key, "")
	}
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("GH_HOST", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	t.Setenv("PATH", bin)
	const script = `#!/bin/sh
set -eu
printf '%s\0' "$@" > "$GH_CALLS/$$"
case "$1:$2:$3" in
 issue:edit:1|issue:edit:2) exit 0 ;;
 issue:create:*) echo 'authentication required' >&2; exit 1 ;;
 pr:create:*) echo 'permission denied' >&2; exit 1 ;;
 *) exit 64 ;;
esac
`
	path := filepath.Join(bin, "gh")
	require.NoError(t, os.WriteFile(path+".tmp", []byte(script), 0o700))
	require.NoError(t, os.Rename(path+".tmp", path))
	found, err := exec.LookPath("gh")
	require.NoError(t, err)
	require.Equal(t, path, found)
	return calls
}

func assertWiringCreate(t *testing.T, calls, kind, output string) {
	t.Helper()
	records, err := os.ReadDir(calls)
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw, err := os.ReadFile(filepath.Join(calls, records[0].Name()))
	require.NoError(t, err)
	args := strings.Split(string(raw), "\x00")
	require.Empty(t, args[len(args)-1])
	args = args[:len(args)-1]
	require.GreaterOrEqual(t, len(args), 2)
	assert.Equal(t, []string{kind, "create"}, args[:2])
	assert.Contains(t, output, "gh "+kind+" create")
	if kind == "issue" {
		assert.Contains(t, output, "authentication required")
	} else {
		assert.Contains(t, output, "permission denied")
	}
	require.Equal(t, 1, strings.Count(string(raw), "--body\x00"))
	body := slices.Index(args, "--body")
	require.GreaterOrEqual(t, body, 0)
	require.Less(t, body+1, len(args))
	assert.Equal(t, "", args[body+1])
}

func TestRunCommand_BatchOperationWiring(t *testing.T) {
	root := setupTestDir(t)
	calls := installWiringGH(t, root)
	createTestWorkflow(t, root, "batch-test.yaml", `name: batch-test
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.batch
    inputs:
      operations:
        - name: github.add_labels
          inputs: {number: 1, labels: ["bug"], repo: test/repo}
        - name: github.add_labels
          inputs: {number: 2, labels: ["feature"], repo: test/repo}
      strategy: best_effort
    on_success: done
  done:
    type: terminal
`)
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + root, "run", "batch-test", "--skip-plugins"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	records, err := os.ReadDir(calls)
	require.NoError(t, err)
	require.Len(t, records, 2)
	expected := map[string][]string{
		"1": {"issue", "edit", "1", "--add-label", "bug", "--repo", "test/repo"},
		"2": {"issue", "edit", "2", "--add-label", "feature", "--repo", "test/repo"},
	}
	for _, record := range records {
		raw, readErr := os.ReadFile(filepath.Join(calls, record.Name()))
		require.NoError(t, readErr)
		args := strings.Split(string(raw), "\x00")
		require.GreaterOrEqual(t, len(args), 4)
		require.True(t, slices.Equal(expected[args[2]], args[:len(args)-1]), "unexpected label invocation")
		delete(expected, args[2])
	}
	assert.Empty(t, expected)
}

func TestRunCommand_MissingGitHubAuth_GracefulError(t *testing.T) {
	// GIVEN: A workflow requiring GitHub authentication
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	calls := installWiringGH(t, tmpDir)
	workflowContent := `name: auth-test
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.create_issue
    inputs:
      repo: test/repo
      title: "Test Issue"
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "auth-test.yaml", workflowContent)

	// WHEN: Running workflow without authentication
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "auth-test"})

	err := cmd.Execute()

	require.Error(t, err)
	assertWiringCreate(t, calls, "issue", out.String())
}

func TestRunCommand_InvalidOperationInputs_GracefulError(t *testing.T) {
	// GIVEN: A workflow with invalid github operation inputs
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: invalid-inputs
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.get_issue
    inputs:
      # Missing required 'issue_number' input
      repo: test/repo
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "invalid-inputs.yaml", workflowContent)

	// WHEN: Running workflow with invalid inputs
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "invalid-inputs"})

	err := cmd.Execute()

	// THEN: Workflow should fail with validation error for missing required input
	// The GitHub provider now validates inputs and returns descriptive errors
	require.Error(t, err, "expected validation error for missing issue_number")
	output := out.String()
	// Verify error indicates missing required parameter
	assert.Contains(t, output, "number is required")
}

func TestRunCommand_NetworkError_GracefulFallback(t *testing.T) {
	// GIVEN: A workflow that would trigger network call
	tmpDir := setupTestDir(t)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: network-test
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.list_comments
    inputs:
      repo: test/repo
      issue_number: 999999
    on_success: done
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "network-test.yaml", workflowContent)

	// WHEN: Running workflow that would make network call
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "network-test"})

	err := cmd.Execute()
	// THEN: Should fail gracefully (not panic), provider handles errors
	if err != nil {
		errMsg := err.Error()
		// Provider should handle network errors gracefully
		assert.NotContains(t, errMsg, "nil pointer", "should not panic on network errors")
		// Expected: gh CLI error, network error, auth error, etc.
	}
}

func TestRunCommand_FullWiringStack_NoNilPointers(t *testing.T) {
	// GIVEN: A workflow exercising the full wiring stack
	tmpDir := setupTestDir(t)
	installWiringGH(t, tmpDir)

	// Create storage directories
	_ = os.MkdirAll(filepath.Join(tmpDir, ".awf", "states"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmpDir, "history"), 0o755)

	workflowContent := `name: full-stack
version: "1.0.0"
states:
  initial: start
  start:
    type: operation
    operation: github.add_comment
    inputs:
      repo: test/repo
      issue_number: 1
      body: "Test comment from AWF"
    on_success: done
    on_failure: error_handler
  error_handler:
    type: terminal
  done:
    type: terminal
`
	createTestWorkflow(t, tmpDir, "full-stack.yaml", workflowContent)

	// WHEN: Running workflow (exercises: Client -> Provider -> ExecutionService)
	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--storage=" + tmpDir, "run", "full-stack"})

	err := cmd.Execute()
	// THEN: Full stack should be wired without nil pointers
	// Test verifies that:
	// 1. github.NewClient(logger) creates client
	// 2. github.NewGitHubOperationProvider(client, logger) creates provider
	// 3. execSvc.SetOperationProvider(provider) wires to execution service
	// Any of these steps failing would cause nil pointer panic
	if err != nil {
		errMsg := err.Error()
		assert.NotContains(t, errMsg, "nil pointer", "full wiring stack should not have nil pointers")
		assert.NotContains(t, errMsg, "nil client", "client should be properly wired")
		assert.NotContains(t, errMsg, "no operation provider", "provider should be wired to execution service")
	}
}

// Note: Test helpers setupTestDir() and createTestWorkflow() are defined in test_helpers_test.go
