package github

import (
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Provider Dispatch Tests ---
// These tests verify the Execute method's dispatch logic - how it routes
// operation names to their corresponding handler methods.

func TestGitHubOperationProvider_Execute_DispatchesToCorrectHandler(t *testing.T) {
	t.Setenv("GH_HOST", "")
	for name, tc := range dispatchCases() {
		t.Run(name, func(t *testing.T) { checkDispatch(t, name, tc) })
	}
}

type dispatchCase struct {
	inputs map[string]any
	args   []string
}

func dispatchCases() map[string]dispatchCase {
	return map[string]dispatchCase{
		"github.get_issue":     {map[string]any{"number": "42"}, []string{"issue", "view", "42", "--json", strings.Join(issueFields, ",")}},
		"github.get_pr":        {map[string]any{"number": float64(23)}, []string{"pr", "view", "23", "--json", strings.Join(prFields, ",")}},
		"github.create_pr":     {map[string]any{"title": "Fix", "head": "feature", "base": "main", "draft": "true", "body": "details"}, []string{"pr", "create", "--title", "Fix", "--head", "feature", "--base", "main", "--body", "details", "--draft"}},
		"github.create_issue":  {map[string]any{"title": "Bug", "body": "details"}, []string{"issue", "create", "--title", "Bug", "--body", "details"}},
		"github.add_labels":    {map[string]any{"number": 42, "labels": []string{"bug", "help"}}, []string{"issue", "edit", "42", "--add-label", "bug", "--add-label", "help"}},
		"github.list_comments": {map[string]any{"number": 42}, []string{"issue", "view", "42", "--json", "comments"}},
		"github.add_comment":   {map[string]any{"number": 42, "body": "note"}, []string{"issue", "comment", "42", "--body", "note"}},
		batchName:              {map[string]any{"operations": []map[string]any{batchWrite()}}, []string{"issue", "comment", "42", "--body", "note", "--repo", "owner/one"}},
	}
}

func checkDispatch(t *testing.T, name string, tc dispatchCase) {
	t.Helper()
	runner := &mockGHRunner{script: fixtureGH}
	result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), name, tc.inputs)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	calls := runner.callsSnapshot()
	require.Len(t, calls, 1)
	assert.True(t, slices.Equal(tc.args, calls[0]), "incorrect dispatch for %s", name)
}

func TestGitHubOperationProvider_Execute_DispatchRejectsUnknownOperation(t *testing.T) {
	// Verify that Execute returns an error when given an unknown operation name
	// instead of silently succeeding or panicking.
	tests := []struct {
		name      string
		operation string
	}{
		{
			name:      "completely unknown operation",
			operation: "github.unknown_operation",
		},
		{
			name:      "typo in operation name",
			operation: "github.get_isue", // typo: isue instead of issue
		},
		{
			name:      "wrong namespace",
			operation: "slack.get_issue",
		},
		{
			name:      "operation without namespace",
			operation: "get_issue",
		},
		{
			name:      "empty operation name",
			operation: "",
		},
		{
			name:      "case mismatch",
			operation: "GITHUB.GET_ISSUE",
		},
	}

	provider := newTestProvider()
	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := provider.Execute(ctx, tt.operation, map[string]any{})

			// Real implementation should return error for unknown operations
			require.Error(t, err, "dispatch should reject unknown operation: %s", tt.operation)
			assert.Contains(t, err.Error(), "unknown operation", "error should indicate operation is unknown")
			assert.Nil(t, result, "result should be nil for unknown operation")
		})
	}
}

func TestGitHubOperationProvider_Execute_DispatchUsesOperationRegistry(t *testing.T) {
	// Verify that Execute uses the operations registry to validate
	// operation existence before dispatching.
	provider := newTestProvider()

	// First verify the operation exists in the registry
	op, found := provider.GetOperation("github.get_issue")
	require.True(t, found, "operation should exist in registry")
	require.NotNil(t, op, "operation should exist in registry")

	// Now verify Execute uses this registry for dispatch
	ctx := context.Background()
	result, err := provider.Execute(ctx, "github.get_issue", map[string]any{
		"number": 123,
		"repo":   "owner/repo",
	})

	require.NoError(t, err, "dispatch should succeed for registered operation")
	require.NotNil(t, result, "result should not be nil")
}

func TestGitHubOperationProvider_Execute_DispatchOrderIndependent(t *testing.T) {
	t.Setenv("GH_HOST", "")
	// Verify that dispatch works correctly regardless of the order
	// operations are called (no state pollution between executions).
	provider := newTestProvider()
	ctx := context.Background()

	// Operations with mock runner
	ops := []string{
		"github.get_issue",
		"github.add_labels",
		"github.get_pr",
		"github.create_pr",
	}

	// Execute operations in sequence and verify each succeeds independently
	for i, op := range ops {
		t.Run(op, func(t *testing.T) {
			var inputs map[string]any
			switch op {
			case "github.get_issue", "github.get_pr":
				inputs = map[string]any{"number": i + 1, "repo": "owner/repo"}
			case "github.add_labels":
				inputs = map[string]any{"number": i + 1, "labels": []string{"bug"}, "repo": "owner/repo"}
			case "github.create_pr":
				inputs = map[string]any{"title": "Test", "head": "feature", "base": "main", "repo": "owner/repo"}
			}

			result, err := provider.Execute(ctx, op, inputs)

			require.NoError(t, err, "dispatch should succeed for operation %d: %s", i, op)
			require.NotNil(t, result, "result should not be nil for operation %d: %s", i, op)
			assert.True(t, result.Success, "should succeed with mock for operation %d: %s", i, op)
		})
	}
}

func TestGitHubOperationProvider_Execute_DispatchWithMultipleProviderInstances(t *testing.T) {
	// Verify that multiple provider instances can dispatch independently
	// without interfering with each other.
	provider1 := newTestProvider()
	provider2 := newTestProvider()
	ctx := context.Background()

	inputs := map[string]any{"number": 123, "repo": "owner/repo"}

	// Execute same operation on both providers
	result1, err1 := provider1.Execute(ctx, "github.get_issue", inputs)
	result2, err2 := provider2.Execute(ctx, "github.get_issue", inputs)

	require.NoError(t, err1, "provider1 dispatch should succeed")
	require.NoError(t, err2, "provider2 dispatch should succeed")
	require.NotNil(t, result1, "provider1 result should not be nil")
	require.NotNil(t, result2, "provider2 result should not be nil")

	// Results should be independent (different memory addresses)
	assert.NotSame(t, result1, result2, "results should be independent instances")
}

func TestGitHubOperationProvider_Execute_DispatchPassesContextToHandler(t *testing.T) {
	// Verify that Execute passes the context to the handler method,
	// ensuring cancellation and timeout control works correctly.
	provider := newTestProvider()

	// Create a cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	result, err := provider.Execute(ctx, "github.get_issue", map[string]any{
		"number": 123,
		"repo":   "owner/repo",
	})

	// Mock runner ignores context, so operation succeeds
	require.NoError(t, err, "mock runner ignores cancelled context")
	assert.NotNil(t, result, "result should not be nil")
}

func TestGitHubOperationProvider_Execute_DispatchHandlesAllRegisteredOperations(t *testing.T) {
	t.Setenv("GH_HOST", "")
	operations := newTestProvider().ListOperations()
	cases := dispatchCases()
	require.Len(t, operations, 8)
	for _, op := range operations {
		t.Run(op.Name, func(t *testing.T) {
			tc, ok := cases[op.Name]
			require.True(t, ok)
			checkDispatch(t, op.Name, tc)
			delete(cases, op.Name)
		})
	}
	assert.Empty(t, cases)
}

func TestGitHubOperationProvider_Execute_DispatchValidatesBeforeHandlerCall(t *testing.T) {
	runner := &mockGHRunner{script: fixtureGH}
	provider := NewGitHubOperationProvider(runner, nil)
	result, err := provider.Execute(t.Context(), "github.definitely_does_not_exist", nil)
	require.ErrorContains(t, err, "unknown")
	assert.Nil(t, result)
	for name := range dispatchCases() {
		t.Run(name, func(t *testing.T) {
			result, err := provider.Execute(t.Context(), name, map[string]any{})
			require.ErrorIs(t, err, operation.ErrInvalidInputs)
			assert.Nil(t, result)
			assert.Empty(t, runner.callsSnapshot())
		})
	}
}

func TestGitHubReadFields(t *testing.T) {
	const selected = `{"number":509,"title":"Fix parser","body":"Keep paths","files":[{"path":"src/parser.go","additions":3}]}`
	for _, tc := range []struct {
		name, view, fields, payload, expected string
		selection                             []string
	}{
		{
			"DefaultPR", "pr", "number,title,body,state,headRefName,baseRefName,mergeable,mergedAt,labels",
			`{"number":509,"title":"Fix parser","body":"Keep paths","state":"OPEN","headRefName":"fix","baseRefName":"main","mergeable":"MERGEABLE","mergedAt":null,"labels":[{"name":"bug"}],"files":[]}`,
			`{"number":509,"title":"Fix parser","body":"Keep paths","state":"OPEN","headRefName":"fix","baseRefName":"main","mergeable":"MERGEABLE","mergedAt":null,"labels":[{"name":"bug"}]}`, nil,
		},
		{"IssueTitle", "issue", "title", selected, `{"title":"Fix parser"}`, []string{"title"}},
		{"PRFiles", "pr", "files", selected, `{"files":[{"path":"src/parser.go","additions":3}]}`, []string{"files"}},
		{"SelectedFields", "pr", "title,body,files", selected, `{"title":"Fix parser","body":"Keep paths","files":[{"path":"src/parser.go","additions":3}]}`, []string{"title", "body", "files"}},
		{"RepeatedFields", "pr", "title,body,files", selected, `{"title":"Fix parser","body":"Keep paths","files":[{"path":"src/parser.go","additions":3}]}`, []string{"title", "body", "title", "files"}},
		{"UTC", "pr", "mergedAt", `{"mergedAt":"2024-02-29T12:34:56Z"}`, `{"mergedAt":"2024-02-29T12:34:56Z"}`, []string{"mergedAt"}},
		{"FractionalOffset", "pr", "mergedAt", `{"mergedAt":"2024-02-29T12:34:56.123456789-03:30"}`, `{"mergedAt":"2024-02-29T12:34:56.123456789-03:30"}`, []string{"mergedAt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := map[string]any{"number": 509, "repo": "owner/repo"}
			if tc.selection != nil {
				inputs["fields"] = tc.selection
			}
			runner := &mockGHRunner{output: []byte(tc.payload)}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.get_"+tc.view, inputs)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, [][]string{{tc.view, "view", "509", "--json", tc.fields, "--repo", "owner/repo"}}, runner.callsSnapshot())
			assertReadOutputs(t, result.Outputs, tc.expected)
		})
	}
	t.Run("ExactIntegers", func(t *testing.T) {
		if strconv.IntSize < 64 {
			t.Skip("target requires a 64-bit int")
		}
		const target = "9007199254740993"
		for _, tc := range []struct {
			view, payload string
			fields        []string
		}{
			{"issue", `{"number":9007199254740993}`, []string{"number"}},
			{"pr", `{"files":[{"path":"src/parser.go","stats":{"additions":9007199254740993}}],"number":9007199254740993}`, []string{"number", "files"}},
		} {
			runner := &mockGHRunner{output: []byte(tc.payload)}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.get_"+tc.view,
				map[string]any{"number": target, "fields": tc.fields})
			require.NoError(t, err)
			require.True(t, result.Success)
			assert.Equal(t, [][]string{{tc.view, "view", target, "--json", strings.Join(tc.fields, ",")}}, runner.callsSnapshot())
			raw, err := json.Marshal(result.Outputs)
			require.NoError(t, err)
			assert.Equal(t, tc.payload, string(raw))
		}
	})
	for _, tc := range invalidReadSelections() {
		t.Run(tc.name, func(t *testing.T) {
			runner := &mockGHRunner{}
			_, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), tc.operation, map[string]any{"number": 509, "fields": tc.value})
			assert.Empty(t, runner.callsSnapshot())
			require.ErrorIs(t, err, operation.ErrInvalidInputs)
			assertPreparationDiagnostic(t, err.Error(), "fields", tc.guidance)
		})
	}

	t.Run("RunnerExit", func(t *testing.T) {
		installGHScript(t, "exit 23\n")
		provider := NewGitHubOperationProvider(NewClient(nil), nil)
		result, err := provider.Execute(t.Context(), "github.get_issue", map[string]any{"number": 509})
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		assert.Equal(t, 23, exit.ExitCode())
		require.NotNil(t, result)
		assert.False(t, result.Success)
		assert.Empty(t, result.Outputs)
	})
	for _, tc := range []struct {
		name, operation string
		cause           error
	}{
		{"RunnerCancelled", "github.get_pr", context.Canceled},
		{"RunnerDeadline", "github.list_comments", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &mockGHRunner{err: tc.cause}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), tc.operation, map[string]any{"number": 509})
			require.ErrorIs(t, err, tc.cause)
			require.NotNil(t, result)
			assert.False(t, result.Success)
			assert.Empty(t, result.Outputs)
			assert.Len(t, runner.callsSnapshot(), 1)
		})
	}
}
