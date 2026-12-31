package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Interface compliance tests ---

func TestGitHubOperationProvider_ImplementsInterface(t *testing.T) {
	var _ ports.OperationProvider = (*GitHubOperationProvider)(nil)
}

// --- Constructor tests ---

func TestNewGitHubOperationProvider(t *testing.T) {
	runner := &mockGHRunner{output: []byte("{}"), err: nil}
	logger := ports.NopLogger{}

	provider := NewGitHubOperationProvider(runner, logger)

	require.NotNil(t, provider, "NewGitHubOperationProvider() should not return nil")
	// Can't check unexported fields (runner, logger) directly - verify via behavior
	assert.Len(t, provider.operations, len(AllOperations()), "operations map should be initialized with all operations")
}

func TestNewGitHubOperationProvider_MultipleInstances(t *testing.T) {
	runner := &mockGHRunner{output: []byte("{}"), err: nil}
	logger := ports.NopLogger{}

	p1 := NewGitHubOperationProvider(runner, logger)
	p2 := NewGitHubOperationProvider(runner, logger)

	assert.NotSame(t, p1, p2, "each call should return a new instance")
	// Both providers should have same operations registered but be independent instances
	assert.Len(t, p1.operations, len(AllOperations()))
	assert.Len(t, p2.operations, len(AllOperations()))
}

func TestNewGitHubOperationProvider_RegistersAllOperations(t *testing.T) {
	runner := &mockGHRunner{output: []byte("{}"), err: nil}
	logger := ports.NopLogger{}

	provider := NewGitHubOperationProvider(runner, logger)

	// AllOperations() returns 8 operations (per spec)
	expectedOps := AllOperations()
	assert.Len(t, provider.operations, len(expectedOps), "should register all operations")

	// Verify each operation is registered
	for _, op := range expectedOps {
		registered, exists := provider.operations[op.Name]
		assert.True(t, exists, "operation %s should be registered", op.Name)
		assert.Equal(t, &op, registered)
	}
}

// --- GetOperation tests ---

func TestGitHubOperationProvider_GetOperation_P1Operations(t *testing.T) {
	tests := []struct {
		name   string
		opName string
	}{
		{"get_issue", "github.get_issue"},
		{"get_pr", "github.get_pr"},
		{"create_pr", "github.create_pr"},
		{"create_issue", "github.create_issue"},
	}

	provider := newTestProvider()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op, found := provider.GetOperation(tt.opName)

			assert.True(t, found, "P1 operation %s should be found", tt.opName)
			require.NotNil(t, op, "P1 operation %s should return schema", tt.opName)
			assert.Equal(t, tt.opName, op.Name, "operation name should match")
		})
	}
}

func TestGitHubOperationProvider_GetOperation_P2Operations(t *testing.T) {
	tests := []struct {
		name   string
		opName string
	}{
		{"add_labels", "github.add_labels"},
		{"list_comments", "github.list_comments"},
		{"add_comment", "github.add_comment"},
		{"batch", "github.batch"},
	}

	provider := newTestProvider()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op, found := provider.GetOperation(tt.opName)

			assert.True(t, found, "P2 operation %s should be found", tt.opName)
			require.NotNil(t, op, "P2 operation %s should return schema", tt.opName)
			assert.Equal(t, tt.opName, op.Name, "operation name should match")
		})
	}
}

func TestGitHubOperationProvider_GetOperation_NonExistent(t *testing.T) {
	provider := newTestProvider()

	op, found := provider.GetOperation("github.nonexistent")
	assert.False(t, found, "should return false for non-existent operation")
	assert.Nil(t, op, "should return nil for non-existent operation")
}

func TestGitHubOperationProvider_GetOperation_EmptyName(t *testing.T) {
	provider := newTestProvider()

	op, found := provider.GetOperation("")
	assert.False(t, found, "should return false for empty name")
	assert.Nil(t, op, "should return nil for empty name")
}

func TestGitHubOperationProvider_GetOperation_CaseSensitive(t *testing.T) {
	provider := newTestProvider()

	// Operation names should be case-sensitive
	_, found := provider.GetOperation("GITHUB.GET_ISSUE")
	assert.False(t, found, "operation names should be case-sensitive")

	_, found = provider.GetOperation("GitHub.Get_Issue")
	assert.False(t, found, "operation names should be case-sensitive")
}

func TestGitHubOperationProvider_GetOperation_WrongNamespace(t *testing.T) {
	provider := newTestProvider()

	// All GitHub operations should be namespaced with "github."
	_, found := provider.GetOperation("get_issue")
	assert.False(t, found, "should not find operation without github. prefix")

	_, found = provider.GetOperation("slack.get_issue")
	assert.False(t, found, "should not find operation with wrong namespace")
}

// --- ListOperations tests ---

func TestGitHubOperationProvider_ListOperations_ReturnsAllOperations(t *testing.T) {
	provider := newTestProvider()

	ops := provider.ListOperations()

	require.NotNil(t, ops, "should return all registered operations")

	byName := make(map[string]*pluginmodel.OperationSchema)
	for _, op := range ops {
		require.NotNil(t, op)
		require.NotContains(t, byName, op.Name)
		byName[op.Name] = op
	}
	require.Len(t, byName, 8)
	for _, expected := range AllOperations() {
		actual, found := provider.GetOperation(expected.Name)
		require.True(t, found, expected.Name)
		assert.Equal(t, &expected, actual)
		assert.Equal(t, &expected, byName[expected.Name])
	}
}

func TestGitHubOperationProvider_ListOperations_ExpectedCount(t *testing.T) {
	provider := newTestProvider()

	ops := provider.ListOperations()

	// 8 operations: 4 P1 + 4 P2
	require.NotNil(t, ops, "should return operations")
	assert.Len(t, ops, 8, "should return 8 operations (4 P1 + 4 P2)")
}

func TestGitHubOperationProvider_ListOperations_NotNilEvenWhenEmpty(t *testing.T) {
	provider := newTestProvider()

	ops := provider.ListOperations()

	// Should return non-nil slice for consistent iteration
	assert.NotNil(t, ops, "should return non-nil slice")
}

// --- Execute tests ---

func TestGitHubOperationProvider_Execute_GetIssue_HappyPath(t *testing.T) {
	runner := &mockGHRunner{script: fixtureGH}
	provider := NewGitHubOperationProvider(runner, nil)
	ctx := context.Background()

	inputs := map[string]any{
		"number": 42,
		"repo":   "owner/repo",
	}

	result, err := provider.Execute(ctx, "github.get_issue", inputs)

	require.NoError(t, err, "should not return error with valid inputs")
	assert.NotNil(t, result, "result should not be nil")
	assert.True(t, result.Success, "should return success")
	assert.NotNil(t, result.Outputs, "outputs should not be nil")
	assert.Equal(t, [][]string{{"issue", "view", "42", "--json", "number,title,body,state,labels", "--repo", "owner/repo"}}, runner.callsSnapshot())
	assertReadOutputs(t, result.Outputs, `{"number":42,"title":"fixture issue","body":"","state":"OPEN","labels":[]}`)
}

func TestGitHubOperationProvider_Execute_CreatePR_HappyPath(t *testing.T) {
	t.Setenv("GH_HOST", "")
	runner := &mockGHRunner{script: fixtureGH}
	inputs := map[string]any{"title": "Fix bug", "head": "feature/fix", "base": "main", "body": "This fixes the bug", "draft": true}
	result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.create_pr", inputs)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, map[string]any{"number": "23", "url": "https://github.com/owner/repo/pull/23", "already_exists": "false"}, result.Outputs)
	assert.Equal(t, [][]string{{"pr", "create", "--title", "Fix bug", "--head", "feature/fix", "--base", "main", "--body", "This fixes the bug", "--draft"}}, runner.callsSnapshot())
}

func TestGitHubCreateSendsBody(t *testing.T) {
	t.Setenv("GH_HOST", "")
	for _, tc := range []struct {
		name, url, number string
		inputs            map[string]any
	}{
		{"github.create_issue", "https://github.com/owner/repo/issues/42", "42", map[string]any{"title": "Issue", "repo": "owner/repo"}},
		{"github.create_pr", "http://git.example:8443/OWNER/Repo/pull/23", "23", map[string]any{"title": "Fix", "head": "feature", "base": "main", "repo": "Git.Example:8443/owner/repo"}},
	} {
		for _, body := range []struct{ name, value string }{{"omitted", ""}, {"empty", ""}, {"populated", "details $HOME; 'quoted'"}} {
			t.Run(tc.name+"/"+body.name, func(t *testing.T) {
				inputs := maps.Clone(tc.inputs)
				if body.name != "omitted" {
					inputs["body"] = body.value
				}
				runner := &mockGHRunner{output: []byte("  " + tc.url + "\n")}
				result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), tc.name, inputs)
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.True(t, result.Success)
				want := map[string]any{"number": tc.number, "url": tc.url}
				if tc.name == "github.create_pr" {
					want["already_exists"] = "false"
				}
				assert.Equal(t, want, result.Outputs)
				calls := runner.callsSnapshot()
				require.Len(t, calls, 1)
				index := slices.Index(calls[0], "--body")
				require.GreaterOrEqual(t, index, 0)
				require.Less(t, index+1, len(calls[0]))
				assert.Equal(t, body.value, calls[0][index+1])
				assert.NotContains(t, calls[0][index+1:], "--body")
			})
		}
	}
}

func existingPRInputs() map[string]any {
	return map[string]any{"title": "private-title", "head": "private-head", "base": "private-base", "repo": "owner/private-repo", "body": "private-body"}
}

func existingPRRunner(payload string, lookupCause error) *mockGHRunner {
	return &mockGHRunner{script: func(_ context.Context, args []string) ([]byte, error) {
		if args[1] == "create" {
			return nil, fmt.Errorf("redacted: %w", errPRAlreadyExists)
		}
		return []byte(payload), lookupCause
	}}
}

func TestGitHubExistingPRLookup(t *testing.T) {
	t.Setenv("GH_HOST", "")
	const url = "https://github.com/owner/private-repo/pull/23"
	const create = "pr create --title private-title --head private-head --base private-base --body private-body --repo owner/private-repo"
	const view = "pr view private-head --json number,url --repo owner/private-repo"
	for name, payload := range map[string]string{
		"compact": `{"number":23,"url":"` + url + `"}`,
		"spaced":  `{ "url" : "` + url + `", "number" : 23 }`,
	} {
		t.Run(name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("GH_CALLS", calls)
			t.Setenv("GH_PAYLOAD", payload)
			installGHScript(t, `printf '%s\n' "$*" >> "$GH_CALLS"
case "$1:$2" in
 pr:create) echo 'a pull request for branch "private-head" into branch "private-base" already exists:' >&2; exit 1 ;;
 pr:view) printf '%s\n' "$GH_PAYLOAD" ;;
 *) exit 64 ;;
esac`)
			log := &ghDiagnosticLog{}
			result, err := NewGitHubOperationProvider(NewClient(log), log).Execute(t.Context(), "github.create_pr", existingPRInputs())
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, map[string]any{"number": "23", "url": url, "already_exists": "true"}, result.Outputs)
			raw, readErr := os.ReadFile(calls)
			require.NoError(t, readErr)
			assert.True(t, string(raw) == create+"\n"+view+"\n", "unexpected create or lookup")
			assert.False(t, strings.Contains(fmt.Sprint(log), "private-"), "private lookup data in logs")
		})
	}
	lookupCause := errors.New("private-stderr")
	for _, tc := range []struct {
		name, payload string
		cause         error
	}{
		{"failed lookup", "", lookupCause},
		{"missing number", `{"url":"` + url + `"}`, nil},
		{"missing URL", `{"number":23}`, nil},
		{"different number", `{"number":24,"url":"` + url + `"}`, nil},
		{"string number", `{"number":"23","url":"` + url + `"}`, nil},
		{"different repository", `{"number":23,"url":"https://github.com/owner/other/pull/23"}`, nil},
		{"malformed", "private-json", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := existingPRRunner(tc.payload, tc.cause)
			log := &ghDiagnosticLog{}
			result, err := NewGitHubOperationProvider(runner, log).Execute(t.Context(), "github.create_pr", existingPRInputs())
			assert.Error(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Success)
			assert.Contains(t, result.Error, "lookup")
			if err != nil {
				assert.Contains(t, err.Error(), "lookup")
			}
			if tc.cause != nil {
				assert.ErrorIs(t, err, lookupCause)
			}
			assert.False(t, strings.Contains(fmt.Sprint(result.Error, err, log), "private-"), "private lookup diagnostic")
			assert.Equal(t, [][]string{strings.Fields(create), strings.Fields(view)}, runner.callsSnapshot())
		})
	}
	t.Run("cancelled before lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runner := &mockGHRunner{script: func(context.Context, []string) ([]byte, error) {
			cancel()
			return nil, errPRAlreadyExists
		}}
		result, err := NewGitHubOperationProvider(runner, nil).Execute(ctx, "github.create_pr", existingPRInputs())
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, result)
		assert.False(t, result.Success)
		assert.Len(t, runner.callsSnapshot(), 1)
	})
	t.Run("public text alone", func(t *testing.T) {
		runner := &mockGHRunner{err: errors.New("already exists")}
		result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.create_pr", existingPRInputs())
		require.Error(t, err)
		require.NotNil(t, result)
		assert.False(t, result.Success)
		assert.Len(t, runner.callsSnapshot(), 1)
	})
}

func TestGitHubAddCommentExtractsID(t *testing.T) {
	t.Setenv("GH_HOST", "git.example:8443")
	for _, tc := range []struct{ path, id string }{
		{"issues/42#issuecomment-123456", "123456"},
		{"pull/42", ""},
		{"pull/42#issuecomment-42extra", ""},
		{"issues/42#issuecomment-0", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			url := "https://git.example:8443/owner/repo/" + tc.path
			runner := &mockGHRunner{output: []byte(url + "\n")}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.add_comment", map[string]any{"number": 42, "body": "note", "repo": "owner/repo"})
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, map[string]any{"url": url, "comment_id": tc.id}, result.Outputs)
			assert.Equal(t, [][]string{{"issue", "comment", "42", "--body", "note", "--repo", "owner/repo"}}, runner.callsSnapshot())
		})
	}
}

func TestGitHubWriteArrays(t *testing.T) {
	t.Setenv("GH_HOST", "")
	for _, tc := range []struct {
		name            string
		inputs, outputs map[string]any
		args            []string
	}{
		{"github.create_issue", map[string]any{"title": "Bug", "labels": []any{"bug", "help"}, "assignees": []string{"ana", "lee"}}, map[string]any{"number": "42", "url": "https://github.com/owner/repo/issues/42"}, []string{"issue", "create", "--title", "Bug", "--body", "", "--label", "bug", "--label", "help", "--assignee", "ana", "--assignee", "lee"}},
		{"github.add_labels", map[string]any{"number": 42, "labels": []any{"bug", "help"}, "repo": "owner/repo"}, map[string]any{"labels": "bug,help"}, []string{"issue", "edit", "42", "--add-label", "bug", "--add-label", "help", "--repo", "owner/repo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &mockGHRunner{output: []byte("https://github.com/owner/repo/issues/42")}
			if tc.name == "github.add_labels" {
				runner.output = nil
			}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), tc.name, tc.inputs)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, tc.outputs, result.Outputs)
			assert.Equal(t, [][]string{tc.args}, runner.callsSnapshot())
		})
	}
	for _, tc := range standalonePreparationCases() {
		if tc.field != "labels" && tc.field != "assignees" {
			continue
		}
		scenario := "missing"
		switch value := tc.inputs[tc.field].(type) {
		case string:
			scenario = "scalar"
		case []string:
			scenario = "blank"
		case []any:
			scenario = "mixed"
			if len(value) == 0 {
				scenario = "empty"
			}
		case nil:
			if _, present := tc.inputs[tc.field]; present {
				scenario = "null"
			}
		}
		t.Run(tc.name+"/"+tc.field+"/"+scenario, func(t *testing.T) {
			runner := &mockGHRunner{}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), tc.name, tc.inputs)
			require.ErrorIs(t, err, operation.ErrInvalidInputs)
			assert.Empty(t, runner.callsSnapshot())
			if result != nil {
				assert.NotContains(t, result.Outputs, "write_outcome_unknown")
			}
		})
	}
}

func assertUncertainWrite(t *testing.T, result *pluginmodel.OperationResult, err error, log *ghDiagnosticLog) {
	t.Helper()
	assert.Error(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success)
	assert.Equal(t, true, result.Outputs["write_outcome_unknown"])
	assert.Regexp(t, "(?i)verify.*before retry", result.Error)
	assert.Regexp(t, "(?i)verify.*before retry", strings.Join(log.warnings, "\n"))
	assert.False(t, strings.Contains(fmt.Sprint(result.Error, err, log), "private-"), "private write diagnostic")
}

func interruptedWrite(t *testing.T) (context.Context, *mockGHRunner, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	mutated := make(chan struct{}, 1)
	runner := &mockGHRunner{script: func(ctx context.Context, _ []string) ([]byte, error) {
		mutated <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	return ctx, runner, func() {
		select {
		case <-mutated:
			cancel()
		case <-ctx.Done():
			t.Error("mutation was not observed")
		}
	}
}

func TestGitHubWritesRequireConfirmation(t *testing.T) {
	t.Setenv("GH_HOST", "")
	const target = "https://github.com/owner/repo/issues/42"
	for _, tc := range []struct{ name, stdout string }{
		{"empty", ""},
		{"relative", "/owner/repo/issues/42"},
		{"missing host", "https:///owner/repo/issues/42"},
		{"scheme", "ftp://github.com/owner/repo/issues/42"},
		{"credentials", "https://private-user@github.com/owner/repo/issues/42"},
		{"host", "https://other.example/owner/repo/issues/42"},
		{"port", "https://github.com:8443/owner/repo/issues/42"},
		{"owner", "https://github.com/other/repo/issues/42"},
		{"repo", "https://github.com/owner/other/issues/42"},
		{"kind", "https://github.com/owner/repo/pull/42"},
		{"missing number", strings.TrimSuffix(target, "/42")},
		{"zero", target[:len(target)-2] + "0"},
		{"leading zero", target[:len(target)-2] + "042"},
		{"negative", target[:len(target)-2] + "-42"},
		{"escaped separator", "https://github.com/owner%2Frepo/issues/42"},
		{"dot segment", "https://github.com/owner/./repo/issues/42"},
		{"query", target + "?token=private-token"},
		{"fragment", target + "#note"},
		{"extra path", target + "/extra"},
		{"trailing text", target + "\nprivate-stdout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &mockGHRunner{output: []byte(tc.stdout)}
			log := &ghDiagnosticLog{}
			result, err := NewGitHubOperationProvider(runner, log).Execute(t.Context(), "github.create_issue", map[string]any{"title": "private-title", "repo": "owner/repo"})
			assert.Len(t, runner.callsSnapshot(), 1)
			assertUncertainWrite(t, result, err, log)
		})
	}
	for _, tc := range []struct {
		name, stdout string
		inputs       map[string]any
	}{
		{"github.create_pr", target, map[string]any{"title": "Fix", "head": "feature", "base": "main", "repo": "owner/repo"}},
		{"github.create_pr", "https://git.example/owner/repo/pull/42", map[string]any{"title": "Fix", "head": "feature", "base": "main", "repo": "git.example:8443/owner/repo"}},
		{"github.add_comment", "https://github.com/owner/repo/pull/43", map[string]any{"number": 42, "body": "private-body", "repo": "owner/repo"}},
		{"github.add_comment", target + "#issuecomment-123456\x00trailing", map[string]any{"number": 42, "body": "private-body", "repo": "owner/repo"}},
		{"github.create_issue", "https://github.com//repo/issues/42", map[string]any{"title": "checkout"}},
		{"github.create_issue", "https://github.com/owner//issues/42", map[string]any{"title": "checkout"}},
	} {
		t.Run(tc.name+"/"+tc.stdout, func(t *testing.T) {
			runner := &mockGHRunner{output: []byte(tc.stdout)}
			log := &ghDiagnosticLog{}
			result, err := NewGitHubOperationProvider(runner, log).Execute(t.Context(), tc.name, tc.inputs)
			assert.Len(t, runner.callsSnapshot(), 1)
			assertUncertainWrite(t, result, err, log)
		})
	}
	t.Run("checkout target", func(t *testing.T) {
		runner := &mockGHRunner{output: []byte("https://git.example/checkout/project/issues/42")}
		result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.create_issue", map[string]any{"title": "checkout"})
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.Success)
		assert.Equal(t, map[string]any{"number": "42", "url": "https://git.example/checkout/project/issues/42"}, result.Outputs)
		assert.Equal(t, [][]string{{"issue", "create", "--title", "checkout", "--body", ""}}, runner.callsSnapshot())
	})
	t.Run("ambiguous batch child", func(t *testing.T) {
		runner := &mockGHRunner{output: []byte("private-stdout")}
		ops := []map[string]any{batchWrite()}
		result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{Strategy: "all_succeed"}))
		assert.Error(t, err)
		require.NotNil(t, result)
		assert.False(t, result.Success)
		assert.Len(t, runner.callsSnapshot(), 1)
		slots := checkPublicReport(t, result, ops, []string{"failed"})
		assert.Equal(t, true, slots[0]["Outputs"].(map[string]any)["write_outcome_unknown"])
		assert.Regexp(t, "(?i)verify.*before retry", slots[0]["Error"])
		assert.NotContains(t, slots[0]["Error"], "private-stdout")
	})
	t.Run("cancel after mutation", func(t *testing.T) {
		ctx, runner, interrupt := interruptedWrite(t)
		log := &ghDiagnosticLog{}
		var result *pluginmodel.OperationResult
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			result, err = NewGitHubOperationProvider(runner, log).Execute(ctx, "github.create_pr", existingPRInputs())
		}()
		interrupt()
		<-done
		assert.Len(t, runner.callsSnapshot(), 1)
		assert.ErrorIs(t, err, context.Canceled)
		assertUncertainWrite(t, result, err, log)
	})
}

func TestGitHubOperationProvider_Execute_Batch_HappyPath(t *testing.T) {
	for _, strategy := range []string{"", "all_succeed", "best_effort"} {
		name := strategy
		if name == "" {
			name = "omitted"
		}
		t.Run(name, func(t *testing.T) {
			ops := batchReads(2)
			runner := &mockGHRunner{script: batchReadScript}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{Strategy: strategy}))
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Len(t, runner.callsSnapshot(), 2)
			slots := checkPublicReport(t, result, ops, []string{"succeeded", "succeeded"})
			for i, slot := range slots {
				assert.Equal(t, float64(i+1), slot["Outputs"].(map[string]any)["number"])
			}
		})
	}
}

func TestGitHubOperationProvider_Execute_UnknownOperation(t *testing.T) {
	provider := newTestProvider()
	ctx := context.Background()

	inputs := map[string]any{}

	result, err := provider.Execute(ctx, "github.unknown_operation", inputs)

	// Unknown operations now return error
	require.Error(t, err, "should return error for unknown operation")
	assert.Nil(t, result, "result should be nil")
	assert.Contains(t, err.Error(), "unknown operation")
}

func TestGitHubOperationProvider_Execute_EmptyOperationName(t *testing.T) {
	provider := newTestProvider()
	ctx := context.Background()

	inputs := map[string]any{}

	result, err := provider.Execute(ctx, "", inputs)

	// Empty operation name returns error
	require.Error(t, err, "should return error for empty operation name")
	assert.Nil(t, result, "result should be nil")
}

func TestGitHubOperationProvider_Execute_NilInputs(t *testing.T) {
	provider := newTestProvider()
	ctx := context.Background()

	result, err := provider.Execute(ctx, "github.get_issue", nil)

	// Missing inputs fail preparation before dispatch.
	require.Error(t, err, "should return error for missing required input")
	assert.Nil(t, result, "result should be nil")
	assert.Contains(t, err.Error(), "number is required")
}

func TestGitHubOperationProvider_Execute_EmptyInputs(t *testing.T) {
	provider := newTestProvider()
	ctx := context.Background()

	inputs := map[string]any{}

	result, err := provider.Execute(ctx, "github.get_issue", inputs)

	// get_issue requires "number" field
	require.Error(t, err, "should return error for missing required input")
	assert.Nil(t, result, "result should be nil")
	assert.Contains(t, err.Error(), "number is required")
}

func checkStandaloneDispatch(t *testing.T, groups []string) {
	t.Helper()
	for _, tc := range standalonePreparationCases() {
		if !slices.Contains(groups, tc.group) {
			continue
		}
		t.Run(tc.group+"/"+tc.name, func(t *testing.T) {
			runner := &mockGHRunner{script: fixtureGH}
			provider := NewGitHubOperationProvider(runner, nil)
			result, err := provider.Execute(t.Context(), tc.name, tc.inputs)
			if tc.field != "" {
				assert.Empty(t, runner.callsSnapshot())
				assert.Nil(t, result)
				require.ErrorIs(t, err, operation.ErrInvalidInputs)
				assertPreparationDiagnostic(t, err.Error(), tc.field, tc.guidance)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Len(t, runner.callsSnapshot(), 1)
		})
	}
}

func TestGitHubOperationProvider_Execute_MissingRequiredInput(t *testing.T) {
	checkStandaloneDispatch(t, []string{"RequiredInputs"})
}

func TestGitHubOperationProvider_Execute_InvalidInputType(t *testing.T) {
	t.Setenv("GH_HOST", "")
	checkStandaloneDispatch(t, []string{"NumberTargets", "OptionalInputs"})
}

func TestGitHubOperationProvider_Execute_ContextCancellation(t *testing.T) {
	provider := newTestProvider()

	// Create cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	inputs := map[string]any{"number": 123}

	result, err := provider.Execute(ctx, "github.get_issue", inputs)

	// Mock runner ignores context, so operation succeeds
	require.NoError(t, err, "mock runner ignores cancelled context")
	assert.NotNil(t, result, "result should not be nil")
}

func TestGitHubOperationProvider_Execute_AllP1Operations(t *testing.T) {
	t.Setenv("GH_HOST", "")
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		wantErr   bool
	}{
		{
			name:      "get_issue",
			operation: "github.get_issue",
			inputs:    map[string]any{"number": 123},
			wantErr:   false, // mock succeeds
		},
		{
			name:      "get_pr",
			operation: "github.get_pr",
			inputs:    map[string]any{"number": 456},
			wantErr:   false, // mock succeeds
		},
		{
			name:      "create_pr",
			operation: "github.create_pr",
			inputs: map[string]any{
				"title": "Test PR",
				"head":  "feature",
				"base":  "main",
			},
			wantErr: false, // mock succeeds
		},
		{
			name:      "create_issue",
			operation: "github.create_issue",
			inputs:    map[string]any{"title": "Test Issue"},
			wantErr:   false, // mock succeeds
		},
	}

	provider := newTestProvider()
	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := provider.Execute(ctx, tt.operation, tt.inputs)

			if tt.wantErr {
				require.Error(t, err, "should return error")
			} else {
				require.NoError(t, err, "should not return error with mock")
				assert.NotNil(t, result, "result should not be nil")
				assert.True(t, result.Success, "should return success with mock")
			}
		})
	}
}

func TestGitHubOperationProvider_Execute_AllP2Operations(t *testing.T) {
	t.Setenv("GH_HOST", "")
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
	}{
		{
			name:      "add_labels",
			operation: "github.add_labels",
			inputs: map[string]any{
				"number": 123,
				"labels": []string{"bug", "enhancement"},
			},
		},
		{
			name:      "list_comments",
			operation: "github.list_comments",
			inputs:    map[string]any{"number": 123},
		},
		{
			name:      "add_comment",
			operation: "github.add_comment",
			inputs: map[string]any{
				"number": 123,
				"body":   "Test comment",
			},
		},
		{
			name:      "batch",
			operation: "github.batch",
			inputs: map[string]any{
				"operations": []map[string]any{batchWrite()},
				"strategy":   "best_effort",
			},
		},
	}

	provider := newTestProvider()
	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := provider.Execute(ctx, tt.operation, tt.inputs)

			require.NoError(t, err, "should not return error with mock")
			assert.NotNil(t, result, "result should not be nil")
			assert.True(t, result.Success, "should return success with mock")
		})
	}
}

// --- Edge case tests ---

func TestGitHubOperationProvider_Execute_SpecialCharactersInInputs(t *testing.T) {
	t.Setenv("GH_HOST", "")
	tests := []struct {
		name   string
		inputs map[string]any
	}{
		{
			name: "unicode in title",
			inputs: map[string]any{
				"title": "修正バグ 🐛",
				"head":  "feature",
				"base":  "main",
			},
		},
		{
			name: "special chars in body",
			inputs: map[string]any{
				"title": "Test",
				"head":  "feature",
				"base":  "main",
				"body":  "Test with <html> & \"quotes\" and 'apostrophes'",
			},
		},
		{
			name: "newlines in body",
			inputs: map[string]any{
				"title": "Test",
				"head":  "feature",
				"base":  "main",
				"body":  "Line 1\nLine 2\r\nLine 3",
			},
		},
	}

	provider := newTestProvider()
	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := provider.Execute(ctx, "github.create_pr", tt.inputs)

			// Mock runner succeeds
			require.NoError(t, err, "should not return error with mock")
			assert.NotNil(t, result, "result should not be nil")
			assert.True(t, result.Success, "should succeed with mock")
		})
	}
}

func TestGitHubOperationProvider_Execute_LargeInputs(t *testing.T) {
	t.Setenv("GH_HOST", "")
	provider := newTestProvider()
	ctx := context.Background()

	// Very long body text
	longBody := make([]byte, 10000)
	for i := range longBody {
		longBody[i] = 'a'
	}

	inputs := map[string]any{
		"title": "Test",
		"head":  "feature",
		"base":  "main",
		"body":  string(longBody),
	}

	result, err := provider.Execute(ctx, "github.create_pr", inputs)

	// Mock runner succeeds
	require.NoError(t, err, "should not return error with mock")
	assert.NotNil(t, result, "result should not be nil")
	assert.True(t, result.Success, "should succeed with mock")
}

func TestGitHubOperationProvider_Execute_EmptyStringInputs(t *testing.T) {
	provider := newTestProvider()
	ctx := context.Background()

	inputs := map[string]any{
		"title": "",
		"head":  "",
		"base":  "",
	}

	result, err := provider.Execute(ctx, "github.create_pr", inputs)

	// create_pr validates that title, head, and base are non-empty
	require.Error(t, err, "should return validation error for empty required fields")
	assert.Nil(t, result, "result should be nil when validation fails")
	assert.Contains(t, err.Error(), "title, head, and base are required")
}

func TestGitHubOperationProvider_Execute_NullInputValues(t *testing.T) {
	checkStandaloneDispatch(t, []string{"ExplicitNulls"})
}

type standaloneCase struct {
	group, name     string
	inputs, want    map[string]any
	field, guidance string
}

var (
	issueFields = []string{"number", "title", "body", "state", "labels"}
	prFields    = []string{"number", "title", "body", "state", "headRefName", "baseRefName", "mergeable", "mergedAt", "labels"}
)

func standalonePreparationCases() []standaloneCase {
	var cases []standaloneCase
	valid := func(group, name string, inputs, want map[string]any) {
		cases = append(cases, standaloneCase{group: group, name: name, inputs: inputs, want: want})
	}
	invalid := func(group, name string, inputs map[string]any, field, guidance string) {
		cases = append(cases, standaloneCase{group: group, name: name, inputs: inputs, field: field, guidance: guidance})
	}
	badNumbers := []any{0, -1, 9876.125, math.NaN(), math.Inf(1), math.Inf(-1), float64(1 << 53), uint64(math.MaxUint64), "18446744073709551616", "-1", "+1", "1.5"}
	targets := map[string]map[string]any{
		"github.get_issue":     {"fields": issueFields},
		"github.get_pr":        {"fields": prFields},
		"github.list_comments": {},
		"github.add_labels":    {"labels": []string{"bug"}},
		"github.add_comment":   {"body": "note"},
	}
	for name, defaults := range targets {
		for _, value := range []any{"42", float64(42)} {
			inputs := map[string]any{"number": value}
			want := maps.Clone(defaults)
			want["number"] = 42
			if name == "github.add_labels" {
				inputs["labels"] = []any{"bug"}
			}
			if name == "github.add_comment" {
				inputs["body"] = "note"
			}
			valid("NumberTargets", name, inputs, want)
		}
		for _, value := range badNumbers {
			inputs := maps.Clone(defaults)
			inputs["number"] = value
			invalid("NumberTargets", name, inputs, "number", "positive integer")
		}
	}
	required := map[string]map[string]any{
		"github.get_issue":     {"number": 42},
		"github.get_pr":        {"number": 42},
		"github.list_comments": {"number": 42},
		"github.add_labels":    {"number": 42, "labels": []any{"bug"}},
		"github.add_comment":   {"number": 42, "body": "note"},
		"github.create_issue":  {"title": "issue"},
		"github.create_pr":     {"title": "pr", "head": "feature", "base": "main"},
	}
	addRequiredInputCases(required, invalid)
	for _, name := range []string{"github.create_issue", "github.create_pr"} {
		want := maps.Clone(required[name])
		want["body"] = ""
		if name == "github.create_pr" {
			want["draft"] = false
		}
		valid("OptionalInputs", name, required[name], want)
		explicit := maps.Clone(required[name])
		explicit["body"] = ""
		valid("OptionalInputs", name, explicit, want)
		explicit = maps.Clone(required[name])
		explicit["body"] = 7
		invalid("OptionalInputs", name, explicit, "body", "string|text")
	}
	for _, draft := range []any{true, false, "true", "false", "draft", "open"} {
		inputs := maps.Clone(required["github.create_pr"])
		inputs["draft"] = draft
		want := maps.Clone(inputs)
		want["body"] = ""
		want["draft"] = draft == true || draft == "true" || draft == "draft"
		valid("OptionalInputs", "github.create_pr", inputs, want)
	}
	for _, draft := range []any{"private-draft", 1} {
		inputs := maps.Clone(required["github.create_pr"])
		inputs["draft"] = draft
		invalid("OptionalInputs", "github.create_pr", inputs, "draft", "boolean|true|false|draft.*open")
	}
	valid("OptionalInputs", "github.create_issue", map[string]any{"title": "issue", "labels": []any{"bug", "help"}, "assignees": []any{"dev"}}, map[string]any{"title": "issue", "body": "", "labels": []string{"bug", "help"}, "assignees": []string{"dev"}})
	for _, field := range []string{"labels", "assignees"} {
		for _, value := range []any{"private-scalar", []any{"ok", 7}, []string{"ok", " \t"}} {
			inputs := maps.Clone(required["github.create_issue"])
			inputs[field] = value
			invalid("OptionalInputs", "github.create_issue", inputs, field, "array of nonblank strings")
			if field == "labels" {
				invalid("OptionalInputs", "github.add_labels", map[string]any{"number": 42, "labels": value}, field, "nonempty array of nonblank strings")
			}
		}
	}
	invalid("OptionalInputs", "github.add_labels", map[string]any{"number": 42, "labels": []any{}}, "labels", "nonempty array")
	for name, fields := range map[string][]string{"github.get_issue": issueFields, "github.get_pr": prFields} {
		valid("FieldSelections", name, required[name], map[string]any{"number": 42, "fields": fields})
		valid("FieldSelections", name, map[string]any{"number": 42, "fields": []string{"title", "number", "title"}}, map[string]any{"number": 42, "fields": []string{"title", "number"}})
		for _, selection := range []any{"private-scalar", map[string]any{"private-key": true}, []any{"title", 7}, []string{"title", " "}, []any{"title", "private-field"}} {
			invalid("FieldSelections", name, map[string]any{"number": 42, "fields": selection}, "fields", "nonempty array of supported nonblank string names.*omit")
		}
		invalid("FieldSelections", name, map[string]any{"number": 42, "fields": []string{}}, "fields", "select at least one field.*omit")
	}
	valid("FieldSelections", "github.get_pr", map[string]any{"number": 42, "fields": []any{"files", "title", "files"}}, map[string]any{"number": 42, "fields": []string{"files", "title"}})
	invalid("FieldSelections", "github.get_issue", map[string]any{"number": 42, "fields": []any{"files"}}, "fields", "supported nonblank string names")
	valid("CommentLimits", "github.list_comments", required["github.list_comments"], map[string]any{"number": 42})
	for _, limit := range []any{2, "2", float64(2)} {
		valid("CommentLimits", "github.list_comments", map[string]any{"number": 42, "limit": limit}, map[string]any{"number": 42, "limit": 2})
	}
	for _, limit := range badNumbers {
		invalid("CommentLimits", "github.list_comments", map[string]any{"number": 42, "limit": limit}, "limit", "positive integer")
	}
	return cases
}

func assertPreparationDiagnostic(t *testing.T, message, field, guidance string) {
	t.Helper()
	assert.Regexp(t, `\b`+field+`\b`, message)
	guidanceText := strings.ReplaceAll(message, field, "")
	guidanceText = regexp.MustCompile(`operations\[\d+\]`).ReplaceAllString(guidanceText, "")
	assert.Regexp(t, "(?i)"+guidance, guidanceText)
	assert.NotContains(t, message, "private-")
	assert.NotContains(t, message, "9876.125")
}

func forbidPreparationGH(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("PATH", dir)
		return
	}
	marker := filepath.Join(dir, "called")
	t.Setenv("GH_CALL_MARKER", marker)
	installGHScript(t, ": > \"$GH_CALL_MARKER\"\nexit 64\n")
	t.Cleanup(func() {
		_, err := os.Stat(marker)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestGitHubStandalonePreparation(t *testing.T) {
	forbidPreparationGH(t)
	cases := standalonePreparationCases()
	for _, group := range []string{"NumberTargets", "RequiredInputs", "ExplicitNulls", "OptionalInputs", "FieldSelections", "CommentLimits"} {
		t.Run(group, func(t *testing.T) {
			for i := range cases {
				tc := &cases[i]
				if tc.group != group {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					checkStandalonePreparation(t, tc)
				})
			}
		})
	}
}

func addRequiredInputCases(required map[string]map[string]any, invalid func(string, string, map[string]any, string, string)) {
	for name, inputs := range required {
		for field, value := range inputs {
			missing := maps.Clone(inputs)
			delete(missing, field)
			invalid("RequiredInputs", name, missing, field, "required|provide|supply")
			null := maps.Clone(inputs)
			null[field] = nil
			invalid("ExplicitNulls", name, null, field, "required|provide|supply")
			if _, text := value.(string); text {
				blank := maps.Clone(inputs)
				blank[field] = " \t"
				invalid("RequiredInputs", name, blank, field, "non[- ]?blank|must not be blank")
			}
		}
		optional := map[string][]string{
			"github.get_issue": {"fields"}, "github.get_pr": {"fields"}, "github.list_comments": {"limit"},
			"github.create_issue": {"body", "labels", "assignees"}, "github.create_pr": {"body", "draft"},
		}
		for _, field := range append(optional[name], "repo") {
			null := maps.Clone(inputs)
			null[field] = nil
			invalid("ExplicitNulls", name, null, field, map[string]string{
				"repo": "omit|string", "body": "omit|string|text", "draft": "omit|boolean|true|false",
				"fields": "omit|array", "limit": "omit|positive integer", "labels": "omit|array", "assignees": "omit|array",
			}[field])
		}
	}
}

func checkStandalonePreparation(t *testing.T, tc *standaloneCase) {
	t.Helper()
	before := maps.Clone(tc.inputs)
	for field, value := range tc.inputs {
		switch list := value.(type) {
		case []string:
			before[field] = slices.Clone(list)
		case []any:
			before[field] = slices.Clone(list)
		}
	}
	got, err := prepareStandalone(tc.name, tc.inputs)
	for field, value := range before {
		require.Contains(t, tc.inputs, field)
		if number, ok := value.(float64); ok && math.IsNaN(number) {
			actual, isFloat := tc.inputs[field].(float64)
			require.True(t, isFloat && math.IsNaN(actual))
			continue
		}
		assert.Equal(t, value, tc.inputs[field], field)
	}
	assert.Len(t, tc.inputs, len(before))
	if tc.field != "" {
		assert.Equal(t, preparedOperation{}, got)
		require.ErrorIs(t, err, operation.ErrInvalidInputs)
		assertPreparationDiagnostic(t, err.Error(), tc.field, tc.guidance)
		return
	}
	require.NoError(t, err)
	assert.Equal(t, preparedOperation{Name: tc.name, Inputs: tc.want}, got)
}

type invalidBatchCase struct {
	name            string
	inputs          map[string]any
	index           int
	field, guidance string
}

func batchWrite() map[string]any {
	return map[string]any{"name": "github.add_comment", "inputs": map[string]any{"repo": "owner/one", "number": 42, "body": "note"}}
}

func invalidBatchCases() []invalidBatchCase {
	var cases []invalidBatchCase
	outer := func(field string, value any, guidance string) {
		inputs := map[string]any{"operations": []any{batchWrite()}, field: value}
		cases = append(cases, invalidBatchCase{field, inputs, -1, field, guidance})
	}
	cases = append(cases, invalidBatchCase{"missing list", map[string]any{}, -1, "operations", "required|provide|supply"})
	for _, value := range []any{nil, "private-list", map[string]any{"name": "github.add_labels"}} {
		outer("operations", value, "array|list")
	}
	outer("operations", []any{}, "at least one|nonempty|non-empty|one or more")
	for _, value := range []any{nil, "private-strategy", 7} {
		outer("strategy", value, "all_succeed|any_succeed|best_effort")
	}
	for _, value := range []any{nil, 0, -1, 9876.125, uint64(math.MaxUint64), "18446744073709551616"} {
		outer("concurrency", value, "positive integer")
	}
	outer("repo", "private-repo", "child|per.operation|inputs|remove")
	const privateKey = "API_KEY=private-canary"
	cases = append(cases, invalidBatchCase{"undeclared option", map[string]any{
		"operations": []any{batchWrite()}, privateKey: true,
	}, -1, "inputs", "remove"})
	for _, bad := range []struct {
		child           any
		field, guidance string
	}{
		{"private-entry", "operations", "object"},
		{nil, "operations", "object"},
		{map[string]any{"name": "github.add_labels", "number": 42, "inputs": map[string]any{"number": 42, "labels": []any{"bug"}}}, "number", "inputs|nested|remove"},
		{map[string]any{"inputs": map[string]any{}}, "name", "provide|supply|specify|choose"},
		{map[string]any{"name": "github.unknown", "inputs": map[string]any{}}, "name", "registered|supported|known|\\bvalid\\b"},
		{map[string]any{"name": "add_comment", "inputs": map[string]any{}}, "name", "qualified|registered|github"},
		{map[string]any{"name": "github.batch", "inputs": map[string]any{}}, "name", "standalone|non.batch|recursive|nest"},
		{map[string]any{"name": "github.get_issue"}, "inputs", "object|provide|required"},
		{map[string]any{"name": "github.get_issue", "inputs": nil}, "inputs", "object"},
		{map[string]any{"name": "github.get_issue", "inputs": []any{}}, "inputs", "object"},
		{map[string]any{"name": "github.get_issue", "inputs": map[string]any{"number": 42, "extra": 1}}, "inputs", "remove|declared|supported|allowed"},
		{map[string]any{"name": "github.get_issue", "inputs": map[string]any{"number": 42, privateKey: true}}, "inputs", "remove"},
		{map[string]any{"name": "github.get_issue", "inputs": map[string]any{"number": 42}, privateKey: true}, "inputs", "remove"},
		{map[string]any{"name": "github.add_labels", "inputs": map[string]any{"number": 9876.125, "labels": []any{"bug"}}}, "number", "positive integer"},
		{map[string]any{"name": "github.add_comment", "inputs": map[string]any{"number": 9876.125, "body": "note"}}, "number", "positive integer"},
	} {
		for i := range 2 {
			children := []any{batchWrite(), batchWrite()}
			children[i] = bad.child
			cases = append(cases, invalidBatchCase{bad.field, map[string]any{"operations": children}, i, bad.field, bad.guidance})
		}
	}
	for _, selection := range invalidReadSelections() {
		child := map[string]any{"name": selection.operation, "inputs": map[string]any{"number": 42, "fields": selection.value}}
		cases = append(cases, invalidBatchCase{selection.name, map[string]any{"operations": []any{batchWrite(), child}}, 1, "fields", selection.guidance})
	}
	return cases
}

func assertBatchRejection(t *testing.T, tc invalidBatchCase, result *pluginmodel.OperationResult, err error) {
	t.Helper()
	require.ErrorIs(t, err, operation.ErrInvalidInputs)
	assertPreparationDiagnostic(t, err.Error(), tc.field, tc.guidance)
	if tc.index >= 0 {
		assert.Contains(t, err.Error(), fmt.Sprintf("operations[%d]", tc.index))
	}
	if _, ok := tc.inputs["operations"].([]any); ok {
		assertSkippedBatch(t, result, tc)
	} else {
		assert.Nil(t, result)
	}
}

func assertSkippedBatch(t *testing.T, result *pluginmodel.OperationResult, tc invalidBatchCase) {
	t.Helper()
	require.NotNil(t, result)
	assert.False(t, result.Success)
	assertPreparationDiagnostic(t, result.Error, tc.field, tc.guidance)
	if tc.index >= 0 {
		assert.Contains(t, result.Error, fmt.Sprintf("operations[%d]", tc.index))
	}
	children := tc.inputs["operations"].([]any)
	outputs := result.Outputs
	assert.Len(t, outputs, 6)
	for key, count := range map[string]int{"total": len(children), "skipped": len(children), "succeeded": 0, "failed": 0, "cancelled": 0} {
		assert.Equal(t, count, outputs[key], key)
	}
	raw, err := json.Marshal(outputs["results"])
	require.NoError(t, err)
	var slots []map[string]any
	require.NoError(t, json.Unmarshal(raw, &slots))
	require.Len(t, slots, len(children))
	for i, slot := range slots {
		child, _ := children[i].(map[string]any)
		name, _ := child["name"].(string)
		assert.Len(t, slot, 6)
		assert.Equal(t, float64(i), slot["index"])
		assert.Equal(t, name, slot["name"])
		assert.Equal(t, "skipped", slot["status"])
		assert.Equal(t, false, slot["Success"])
		assert.Equal(t, map[string]any{}, slot["Outputs"])
		if i == tc.index {
			diagnostic, ok := slot["Error"].(string)
			require.True(t, ok)
			assertPreparationDiagnostic(t, diagnostic, tc.field, tc.guidance)
			assert.Contains(t, diagnostic, fmt.Sprintf("operations[%d]", i))
		} else {
			assert.Equal(t, "", slot["Error"])
		}
	}
}

func TestGitHubBatchRejectsInvalidInputsBeforeDispatch(t *testing.T) {
	cases := invalidBatchCases()
	t.Run("Execute", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				runner := &mockGHRunner{}
				provider := NewGitHubOperationProvider(runner, nil)
				result, err := provider.Execute(t.Context(), batchName, tc.inputs)
				assert.Empty(t, runner.callsSnapshot())
				assertBatchRejection(t, tc, result, err)
			})
		}
	})
	t.Run("Preparation", func(t *testing.T) {
		forbidPreparationGH(t)
		children := []map[string]any{
			batchWrite(),
			{"name": "github.add_labels", "inputs": map[string]any{"repo": "owner/two", "number": "23", "labels": []any{"bug"}}},
			{"name": "github.list_comments", "inputs": map[string]any{"number": float64(7)}},
		}
		want := []preparedOperation{
			{Name: "github.add_comment", Inputs: map[string]any{"repo": "owner/one", "number": 42, "body": "note"}},
			{Name: "github.add_labels", Inputs: map[string]any{"repo": "owner/two", "number": 23, "labels": []string{"bug"}}},
			{Name: "github.list_comments", Inputs: map[string]any{"number": 7}},
		}
		for _, tc := range []struct {
			name   string
			inputs map[string]any
			config BatchConfig
		}{
			{"defaults", map[string]any{"operations": children}, BatchConfig{Strategy: "best_effort", MaxConcurrent: 3}},
			{"all succeed", map[string]any{"operations": []any{children[0], children[1], children[2]}, "strategy": "all_succeed", "concurrency": "2"}, BatchConfig{Strategy: "all_succeed", MaxConcurrent: 2}},
			{"any succeed", map[string]any{"operations": children, "strategy": "any_succeed", "concurrency": float64(1)}, BatchConfig{Strategy: "any_succeed", MaxConcurrent: 1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := prepareBatch(tc.inputs)
				require.NoError(t, err)
				assert.Equal(t, preparedBatch{Operations: want, Config: tc.config}, got)
				assert.Equal(t, []any{"bug"}, children[1]["inputs"].(map[string]any)["labels"])
				assert.Equal(t, "23", children[1]["inputs"].(map[string]any)["number"])
				assert.Equal(t, map[string]any{"number": float64(7)}, children[2]["inputs"])
			})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := prepareBatch(tc.inputs)
				assert.Empty(t, got.Operations)
				assertBatchRejection(t, tc, got.Rejection, err)
			})
		}
	})
}

func TestGitHubBatchPreservesResultsOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, strategy         string
		statuses               []string
		success, strategyError bool
	}{
		{"mixed best effort", "best_effort", []string{"failed", "succeeded"}, false, false},
		{"success before failure", "best_effort", []string{"succeeded", "failed"}, false, false},
		{"mixed any succeed", "any_succeed", []string{"failed", "succeeded"}, true, false},
		{"stop on success", "any_succeed", []string{"succeeded", "skipped"}, true, false},
		{"stop on failure", "all_succeed", []string{"failed", "skipped"}, false, true},
		{"all failed", "any_succeed", []string{"failed", "failed"}, false, true},
		{"all failed best effort", "best_effort", []string{"failed", "failed"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := batchReads(2)
			if tc.statuses[0] == "succeeded" && tc.strategy == "any_succeed" {
				ops[0], ops[1] = ops[1], ops[0]
			}
			runner := &mockGHRunner{script: failureScript(tc.statuses)}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{Strategy: tc.strategy, MaxConcurrent: 1}))
			if tc.strategyError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.strategy == "all_succeed" {
				assert.ErrorIs(t, err, errScriptedFailure)
			}
			require.NotNil(t, result)
			assert.Equal(t, tc.success, result.Success)
			slots := checkPublicReport(t, result, ops, tc.statuses)
			for i, slot := range slots {
				if tc.statuses[i] == "succeeded" {
					number := ops[i]["inputs"].(map[string]any)["number"].(int)
					assert.Equal(t, float64(number), slot["Outputs"].(map[string]any)["number"])
				}
			}
			assert.Len(t, runner.callsSnapshot(), len(ops)-batchCounts(tc.statuses)["skipped"])
		})
	}
}

func assertReadOutputs(t *testing.T, outputs map[string]any, expected string) {
	t.Helper()
	raw, err := json.Marshal(outputs)
	require.NoError(t, err)
	assert.JSONEq(t, expected, string(raw))
}

type invalidReadSelection struct {
	name, operation string
	value           any
	guidance        string
}

func invalidReadSelections() []invalidReadSelection {
	const invalid = "nonempty array of supported nonblank string names.*omit.*default"
	var cases []invalidReadSelection
	for _, view := range []string{"github.get_issue", "github.get_pr"} {
		for _, tc := range []struct {
			name     string
			value    any
			guidance string
		}{
			{"Empty", []string{}, "select at least one field.*omit.*default"},
			{"Scalar", "private-scalar", invalid},
			{"Null", nil, invalid},
			{"NonString", []any{"title", 7}, invalid},
			{"Whitespace", []string{"title", " \t"}, invalid},
			{"Unsupported", []string{"title", "private-field"}, invalid},
		} {
			cases = append(cases, invalidReadSelection{view + "/" + tc.name, view, tc.value, tc.guidance})
		}
	}
	return append(cases, invalidReadSelection{"IssueFiles", "github.get_issue", []string{"files"}, invalid})
}

func TestGitHubListCommentsAppliesLimit(t *testing.T) {
	const comments = `[{"body":"first"},{"body":"second"}]`
	for _, tc := range []struct {
		name, payload, expected string
		limit, total            int
	}{
		{"Empty", "[]", "[]", 0, 0},
		{"Omitted", comments, comments, 0, 2},
		{"One", comments, `[{"body":"first"}]`, 1, 2},
		{"Oversized", comments, comments, 10, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := map[string]any{"number": 42, "repo": "owner/repo"}
			if tc.limit > 0 {
				inputs["limit"] = tc.limit
			}
			runner := &mockGHRunner{output: []byte(`{"comments":` + tc.payload + `}`)}
			result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.list_comments", inputs)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, [][]string{{"issue", "view", "42", "--json", "comments", "--repo", "owner/repo"}}, runner.callsSnapshot())
			assert.Equal(t, tc.total, result.Outputs["total"])
			assertReadOutputs(t, result.Outputs, fmt.Sprintf(`{"total":%d,"comments":%s}`, tc.total, tc.expected))
		})
	}
	for name, limit := range map[string]any{"Null": nil, "Zero": 0, "Negative": -1, "Fractional": 1.5, "Overflow": uint64(math.MaxUint64)} {
		t.Run(name, func(t *testing.T) {
			runner := &mockGHRunner{}
			_, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), "github.list_comments", map[string]any{"number": 42, "limit": limit})
			assert.Empty(t, runner.callsSnapshot())
			require.ErrorIs(t, err, operation.ErrInvalidInputs)
			assertPreparationDiagnostic(t, err.Error(), "limit", "positive integer")
		})
	}
}

func TestGitHubReadsRejectMalformedResponses(t *testing.T) {
	check := func(name, operationName, field, payload string) {
		t.Run(operationName+"/"+name, func(t *testing.T) {
			inputs := map[string]any{"number": 987654, "repo": "private-owner/private-repo"}
			if operationName != "github.list_comments" {
				inputs["fields"] = []string{field}
			}
			runner := &mockGHRunner{output: []byte(payload)}
			logs := &ghDiagnosticLog{}
			result, err := NewGitHubOperationProvider(runner, logs).Execute(t.Context(), operationName, inputs)
			require.Len(t, runner.callsSnapshot(), 1)
			require.NotNil(t, result)
			assert.False(t, result.Success)
			assert.Empty(t, result.Outputs)
			require.Error(t, err)
			for _, diagnostic := range []string{err.Error(), result.Error} {
				assert.Contains(t, diagnostic, operationName)
				assert.Regexp(t, "(?i)decod|invalid (json|response)|malformed", diagnostic)
			}
			for _, diagnostic := range []string{err.Error(), result.Error, fmt.Sprint(logs.debug, logs.warnings)} {
				assert.False(t, strings.Contains(diagnostic, payload), "raw payload exposed")
				assert.False(t, strings.Contains(diagnostic, "private-") || strings.Contains(diagnostic, "987654"), "private data exposed")
			}
		})
	}
	for _, op := range []string{"github.get_issue", "github.get_pr", "github.list_comments"} {
		field := "title"
		if op == "github.list_comments" {
			field = "comments"
		}
		check("MalformedJSON", op, field, `{"extra":"private-stdout"`)
		invalidUTF8 := "{\"title\":\"private-\xff\"}"
		if op == "github.list_comments" {
			invalidUTF8 = "{\"comments\":[{\"body\":\"private-\xff\"}]}"
		}
		check("InvalidUTF8", op, field, invalidUTF8)
		check("Null", op, field, "null")
		check("Array", op, field, `["private-stdout"]`)
		check("Missing", op, field, `{"extra":"private-stdout"}`)
	}
	for _, op := range []string{"github.get_issue", "github.get_pr"} {
		for name, value := range map[string]string{"FractionalNumber": "1.5", "StringNumber": `"42"`, "RoundedFraction": "42.0000000000000001", "NullNumber": "null"} {
			check(name, op, "number", `{"number":`+value+`,"extra":"private-stdout"}`)
		}
		for _, field := range []string{"title", "body", "state"} {
			check(field, op, field, `{"`+field+`":null,"extra":"private-stdout"}`)
		}
		check("LabelsObject", op, "labels", `{"labels":{}}`)
		check("LabelsNullEntry", op, "labels", `{"labels":[null]}`)
		check("LabelsScalar", op, "labels", `{"labels":["private-stdout"]}`)
	}
	for _, field := range []string{"headRefName", "baseRefName", "mergeable"} {
		check(field, "github.get_pr", field, `{"`+field+`":false}`)
	}
	for name, value := range map[string]string{
		"FilesObject": "{}", "FileScalar": `["private-stdout"]`,
		"MissingPath": `[{"name":"private-stdout"}]`, "NullPath": `[{"path":null}]`, "NumericPath": `[{"path":7}]`,
	} {
		check(name, "github.get_pr", "files", `{"files":`+value+`}`)
	}
	for name, value := range map[string]string{
		"Numeric": "42", "Object": "{}", "Malformed": `"private-stdout"`,
		"MissingZone": `"2024-01-02T03:04:05"`, "ImpossibleDate": `"2023-02-29T03:04:05Z"`,
		"InvalidClock": `"2024-01-02T24:00:00Z"`, "MissingSeconds": `"2024-01-02T03:04Z"`,
		"CommaFraction": `"2024-01-02T03:04:05,1Z"`, "ExcessPrecision": `"2024-01-02T03:04:05.1234567890Z"`,
		"InvalidOffset": `"2024-01-02T03:04:05+24:00"`, "InvalidOffsetMinute": `"2024-01-02T03:04:05+01:60"`,
		"SingleDigitHour": `"2024-01-02T3:04:05Z"`, "MissingT": `"2024-01-02 03:04:05Z"`,
	} {
		check(name, "github.get_pr", "mergedAt", `{"mergedAt":`+value+`}`)
	}
	for name, value := range map[string]string{"Object": "{}", "NullList": "null", "NullEntry": "[null]", "ScalarEntry": `["private-stdout"]`, "ArrayEntry": "[[]]"} {
		check(name, "github.list_comments", "comments", `{"comments":`+value+`}`)
	}
}
