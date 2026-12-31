package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errScriptedFailure = errors.New("fixture failure")

func batchReads(size int) []map[string]any {
	ops := make([]map[string]any, size)
	for i := range ops {
		ops[i] = map[string]any{"name": "github.get_issue", "inputs": map[string]any{"number": i + 1}}
	}
	return ops
}

func batchInputs(ops []map[string]any, config BatchConfig) map[string]any {
	inputs := map[string]any{"operations": ops}
	if config.Strategy != "" {
		inputs["strategy"] = config.Strategy
	}
	if config.MaxConcurrent != 0 {
		inputs["concurrency"] = config.MaxConcurrent
	}
	return inputs
}

func BenchmarkPrepareBatchValid(b *testing.B) {
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("children=%d", size), func(b *testing.B) {
			inputs := batchInputs(batchReads(size), BatchConfig{})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := prepareBatch(inputs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func batchReadScript(_ context.Context, args []string) ([]byte, error) {
	if len(args) < 3 || args[0] != "issue" || args[1] != "view" {
		return nil, errors.New("unexpected read")
	}
	return fmt.Appendf(nil, `{"number":%s,"title":"issue %s","body":"","state":"OPEN","labels":[]}`, args[2], args[2]), nil
}

func failureScript(statuses []string) func(context.Context, []string) ([]byte, error) {
	return func(ctx context.Context, args []string) ([]byte, error) {
		for i, status := range statuses {
			if args[2] == fmt.Sprint(i+1) && status == "failed" {
				return nil, errScriptedFailure
			}
		}
		return batchReadScript(ctx, args)
	}
}

func batchCounts(statuses []string) map[string]int {
	counts := map[string]int{"total": len(statuses), "succeeded": 0, "failed": 0, "cancelled": 0, "skipped": 0}
	for _, status := range statuses {
		counts[status]++
	}
	return counts
}

func checkPublicReport(t *testing.T, result *pluginmodel.OperationResult, ops []map[string]any, statuses []string) []map[string]any {
	t.Helper()
	require.NotNil(t, result)
	assert.Len(t, result.Outputs, 6)
	for key, count := range batchCounts(statuses) {
		assert.Equal(t, count, result.Outputs[key], key)
	}
	raw, err := json.Marshal(result.Outputs["results"])
	require.NoError(t, err)
	var slots []map[string]any
	require.NoError(t, json.Unmarshal(raw, &slots))
	require.Len(t, slots, len(ops))
	require.Len(t, statuses, len(ops))
	for i, status := range statuses {
		require.Less(t, i, len(slots))
		require.Less(t, i, len(ops))
		slot := slots[i]
		assert.Len(t, slot, 6)
		assert.Equal(t, float64(i), slot["index"])
		assert.Equal(t, ops[i]["name"], slot["name"])
		assert.Equal(t, status, slot["status"])
		assert.Equal(t, status == "succeeded", slot["Success"])
		outputs, ok := slot["Outputs"].(map[string]any)
		require.True(t, ok)
		diagnostic, ok := slot["Error"].(string)
		require.True(t, ok)
		switch status {
		case "succeeded":
			assert.Empty(t, diagnostic)
			assert.NotEmpty(t, outputs)
		case "skipped":
			assert.Empty(t, diagnostic)
			assert.Empty(t, outputs)
		default:
			assert.NotEmpty(t, diagnostic)
		}
	}
	return slots
}

func checkExecutorReport(t *testing.T, report *BatchResult, ops []map[string]any, statuses []string) {
	t.Helper()
	checkExecutorReportCause(t, report, ops, statuses, errScriptedFailure)
}

func checkExecutorReportCause(t *testing.T, report *BatchResult, ops []map[string]any, statuses []string, cause error) {
	t.Helper()
	require.NotNil(t, report)
	counts := batchCounts(statuses)
	assert.Equal(t, len(ops), report.Total)
	assert.Equal(t, counts["succeeded"], report.Succeeded)
	assert.Equal(t, counts["failed"], report.Failed)
	assert.Equal(t, counts["cancelled"], report.Cancelled)
	assert.Equal(t, counts["skipped"], report.Skipped)
	assert.Equal(t, report.Total, report.Succeeded+report.Failed+report.Cancelled+report.Skipped)
	require.Len(t, report.Children, len(ops))
	require.Len(t, report.Results, len(ops))
	require.Len(t, statuses, len(ops))
	for i, status := range statuses {
		child := &report.Children[i]
		name, _ := ops[i]["name"].(string)
		assert.Equal(t, i, child.Index)
		assert.Equal(t, name, child.Name)
		assert.Equal(t, status, child.Status)
		assert.Equal(t, status == "succeeded", child.Success)
		assert.Same(t, &child.OperationResult, report.Results[i])
		assert.NotNil(t, child.Outputs)
		switch status {
		case "succeeded":
			assert.Empty(t, child.Error)
			assert.NoError(t, child.cause)
		case "failed":
			assert.NotEmpty(t, child.Error)
			assert.ErrorIs(t, child.cause, cause)
		case "cancelled":
			assert.NotEmpty(t, child.Error)
		case "skipped":
			assert.Empty(t, child.Outputs)
		}
	}
}

func checkEquivalentReports(t *testing.T, report *BatchResult, public *pluginmodel.OperationResult, ops []map[string]any, statuses []string) {
	t.Helper()
	checkExecutorReport(t, report, ops, statuses)
	slots := checkPublicReport(t, public, ops, statuses)
	for i, slot := range slots {
		child := &report.Children[i]
		assert.Equal(t, child.Success, slot["Success"])
		assert.Equal(t, child.Error, slot["Error"])
		raw, err := json.Marshal(child.Outputs)
		require.NoError(t, err)
		var outputs map[string]any
		require.NoError(t, json.Unmarshal(raw, &outputs))
		assert.Equal(t, outputs, slot["Outputs"])
	}
}

func checkRejectedBatch(t *testing.T, ops []map[string]any, config BatchConfig, field, correction string, index int) {
	t.Helper()
	runner := &mockGHRunner{script: fixtureGH}
	executor := NewBatchExecutor(NewGitHubOperationProvider(runner, nil), nil)
	report, err := executor.Execute(t.Context(), ops, config)
	assert.Empty(t, runner.callsSnapshot())
	require.ErrorIs(t, err, operation.ErrInvalidInputs)
	assertPreparationDiagnostic(t, err.Error(), field, correction)
	statuses := make([]string, len(ops))
	for i := range ops {
		statuses[i] = "skipped"
	}
	checkExecutorReport(t, report, ops, statuses)
	for i := range report.Children {
		if i == index {
			assert.Contains(t, err.Error(), fmt.Sprintf("operations[%d]", i))
			assert.Contains(t, report.Children[i].Error, fmt.Sprintf("operations[%d]", i))
			assertPreparationDiagnostic(t, report.Children[i].Error, field, correction)
		} else {
			assert.Empty(t, report.Children[i].Error)
		}
	}
}

func TestPrepareBatchRetainsMultipleIndexedErrors(t *testing.T) {
	ops := []map[string]any{
		batchWrite(),
		{"name": "github.get_pr"},
		{"name": "github.get_issue", "inputs": map[string]any{"number": 0}},
		batchWrite(),
	}
	batch, err := prepareBatch(batchInputs(ops, BatchConfig{}))
	require.ErrorIs(t, err, operation.ErrInvalidInputs)
	assert.Empty(t, batch.Operations)
	checkExecutorReport(t, batch.rejected, ops, []string{"skipped", "skipped", "skipped", "skipped"})
	children := batch.rejected.Children
	assert.Empty(t, children[0].Error)
	assert.Contains(t, children[1].Error, "operations[1]")
	assert.Contains(t, children[2].Error, "operations[2]")
	assert.Empty(t, children[3].Error)
	assert.Contains(t, err.Error(), children[1].Error)
	assert.Contains(t, err.Error(), children[2].Error)
	require.NotNil(t, batch.Rejection)
	slots, ok := batch.Rejection.Outputs["results"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, slots, len(ops))
	for i, slot := range slots {
		assert.Equal(t, children[i].Error, slot["Error"])
		assert.Equal(t, children[i].Name, slot["name"])
		assert.Equal(t, i, slot["index"])
	}
}

func TestBatchExecutor_Execute_EmptyOperations(t *testing.T) {
	checkRejectedBatch(t, []map[string]any{}, BatchConfig{}, "operations", "at least one|nonempty|non-empty|one or more", -1)
}

func TestBatchExecutor_Execute_InvalidStrategy(t *testing.T) {
	checkRejectedBatch(t, batchReads(2), BatchConfig{Strategy: "unknown"}, "strategy", "all_succeed|any_succeed|best_effort", -1)
}

func TestBatchExecutor_Execute_NegativeMaxConcurrent(t *testing.T) {
	checkRejectedBatch(t, batchReads(2), BatchConfig{MaxConcurrent: -1}, "concurrency", "positive integer", -1)
}

func TestBatchExecutor_Execute_InvalidOperationFormat_MissingName(t *testing.T) {
	checkRejectedBatch(t, []map[string]any{batchWrite(), {"inputs": map[string]any{"number": 1}}}, BatchConfig{}, "name", "provide", 1)
}

func TestBatchExecutor_Execute_InvalidOperationFormat_MissingInputs(t *testing.T) {
	checkRejectedBatch(t, []map[string]any{{"name": "github.get_issue"}, batchWrite()}, BatchConfig{}, "inputs", "object", 0)
}

func TestBatchExecutor_Execute_InvalidOperationFormat_NameNotString(t *testing.T) {
	checkRejectedBatch(t, []map[string]any{{"name": 123, "inputs": map[string]any{}}}, BatchConfig{}, "name", "provide", 0)
}

func TestBatchExecutor_Execute_InvalidOperationFormat_InputsNotMap(t *testing.T) {
	checkRejectedBatch(t, []map[string]any{{"name": "github.get_issue", "inputs": "invalid"}}, BatchConfig{}, "inputs", "object", 0)
}

func checkStrategy(t *testing.T, config BatchConfig, statuses []string) {
	t.Helper()
	ops := batchReads(len(statuses))
	runner := &mockGHRunner{script: failureScript(statuses)}
	provider := NewGitHubOperationProvider(runner, nil)
	report, err := NewBatchExecutor(provider, nil).Execute(t.Context(), ops, config)
	if config.Strategy == "any_succeed" && !slices.Contains(statuses, "succeeded") {
		require.Error(t, err)
		assert.Regexp(t, `(?i)fail|no .*success|none succeeded`, err.Error())
	} else {
		require.NoError(t, err)
	}
	assert.Len(t, runner.callsSnapshot(), len(ops))
	checkExecutorReport(t, report, ops, statuses)
	for i, status := range statuses {
		if status == "succeeded" {
			assert.Equal(t, fmt.Sprintf("issue %d", i+1), report.Children[i].Outputs["title"])
		}
	}
}

func TestBatchExecutor_Execute_MissingRunner(t *testing.T) {
	provider := NewGitHubOperationProvider(nil, nil)
	executor := NewBatchExecutor(provider, nil)
	ops := batchReads(1)
	ops[0]["inputs"] = map[string]any{"number": 42}
	report, err := executor.Execute(t.Context(), ops, BatchConfig{})
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, 1, report.Total)
	assert.Equal(t, 1, report.Failed)
	require.Len(t, report.Children, 1)
	child := &report.Children[0]
	assert.Equal(t, "failed", child.Status)
	assert.ErrorIs(t, child.cause, errRunnerNotInitialized)
	assert.EqualError(t, child.cause, "github provider: runner not initialized")
	assert.NotEmpty(t, child.Error)
	assert.Empty(t, child.Outputs)
	require.Len(t, report.Results, 1)
	assert.Same(t, &child.OperationResult, report.Results[0])

	public, err := provider.Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{}))
	require.NoError(t, err)
	require.NotNil(t, public)
	assert.False(t, public.Success)
	checkPublicReport(t, public, ops, []string{"failed"})

	invalid := BatchConfig{MaxConcurrent: -1}
	report, err = executor.Execute(t.Context(), ops, invalid)
	require.ErrorIs(t, err, operation.ErrInvalidInputs)
	checkExecutorReport(t, report, ops, []string{"skipped"})
	public, err = provider.Execute(t.Context(), batchName, batchInputs(ops, invalid))
	require.ErrorIs(t, err, operation.ErrInvalidInputs)
	checkPublicReport(t, public, ops, []string{"skipped"})
}

func TestBatchExecutor_Execute_DefaultStrategy_BestEffort(t *testing.T) {
	checkStrategy(t, BatchConfig{}, []string{"failed", "succeeded", "succeeded", "succeeded"})
}

func TestBatchExecutor_Execute_BestEffortStrategy_CompletesAllRegardlessOfFailures(t *testing.T) {
	config := BatchConfig{Strategy: "best_effort", MaxConcurrent: 1}
	t.Run("mixed", func(t *testing.T) { checkStrategy(t, config, []string{"failed", "succeeded"}) })
	t.Run("all failed", func(t *testing.T) { checkStrategy(t, config, []string{"failed", "failed"}) })
}

func TestBatchExecutor_Execute_AnySucceedStrategy_ExpectsErrorWhenAllFail(t *testing.T) {
	checkStrategy(t, BatchConfig{Strategy: "any_succeed"}, []string{"failed", "failed"})
}

func TestBatchExecutor_Execute_AnySucceedStrategy(t *testing.T) {
	t.Run("failure before success", func(t *testing.T) {
		checkStrategy(t, BatchConfig{Strategy: "any_succeed", MaxConcurrent: 1}, []string{"failed", "succeeded"})
	})
	t.Run("cancel peer", func(t *testing.T) { checkEarlyStop(t, "any_succeed", []string{"cancelled", "succeeded", "skipped"}) })
}

func TestBatchExecutor_Execute_AllSucceedStrategy_ExpectsCancellationOnFailure(t *testing.T) {
	checkEarlyStop(t, "all_succeed", []string{"cancelled", "failed", "skipped"})
}

func checkEarlyStop(t *testing.T, strategy string, statuses []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	runner := &mockGHRunner{script: func(ctx context.Context, args []string) ([]byte, error) {
		switch args[2] {
		case "1":
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		case "2":
			select {
			case <-started:
				return failureScript(statuses)(ctx, args)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			return nil, errors.New("unexpected admission")
		}
	}}
	ops := batchReads(3)
	report, err := NewBatchExecutor(NewGitHubOperationProvider(runner, nil), nil).Execute(ctx, ops, BatchConfig{Strategy: strategy, MaxConcurrent: 2})
	require.NoError(t, ctx.Err())
	if strategy == "all_succeed" {
		require.ErrorIs(t, err, errScriptedFailure)
	} else {
		require.NoError(t, err)
	}
	assert.Len(t, runner.callsSnapshot(), 2)
	checkExecutorReport(t, report, ops, statuses)
	assert.ErrorIs(t, report.Children[0].cause, context.Canceled)
	assert.Empty(t, report.Children[2].Error)
	assert.Empty(t, report.Children[0].Outputs)
	if strategy == "any_succeed" {
		assert.Equal(t, "issue 2", report.Children[1].Outputs["title"])
	}
}

func TestBatchExecutor_Execute_ContextCancellation(t *testing.T) {
	checkParentStop(t, context.Canceled)
}

func TestBatchExecutor_Execute_ContextTimeout(t *testing.T) {
	checkParentStop(t, context.DeadlineExceeded)
}

func checkParentStop(t *testing.T, cause error) {
	t.Helper()
	parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx := parent
	if cause == context.DeadlineExceeded {
		deadline, stop := context.WithTimeout(parent, time.Second)
		defer stop()
		ctx = deadline
	}
	ops := batchReads(3)
	runner := &mockGHRunner{script: func(ctx context.Context, args []string) ([]byte, error) {
		if args[2] == "1" {
			return batchReadScript(ctx, args)
		}
		if args[2] != "2" {
			return nil, errors.New("unexpected admission")
		}
		if cause == context.Canceled {
			cancel()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	report, err := NewBatchExecutor(NewGitHubOperationProvider(runner, nil), nil).Execute(ctx, ops, BatchConfig{Strategy: "best_effort", MaxConcurrent: 1})
	require.ErrorIs(t, err, cause)
	assert.Len(t, runner.callsSnapshot(), 2)
	checkExecutorReport(t, report, ops, []string{"succeeded", "cancelled", "skipped"})
	assert.Equal(t, "issue 1", report.Children[0].Outputs["title"])
	assert.ErrorIs(t, report.Children[1].cause, cause)
}

func TestNewBatchExecutor(t *testing.T) {
	provider := newTestProvider()
	logger := ports.NopLogger{}

	executor := NewBatchExecutor(provider, logger)

	require.NotNil(t, executor, "NewBatchExecutor() should not return nil")
	// Can't check unexported fields directly, verify via behavior
}

func TestBatchExecutor_Execute_AllSucceedStrategy_AllSuccess(t *testing.T) {
	t.Setenv("GH_HOST", "")
	// Given: a batch executor with 3 successful operations
	executor := NewBatchExecutor(newTestProvider(), ports.NopLogger{})

	operations := []map[string]any{
		{"name": "github.get_issue", "inputs": map[string]any{"number": 1}},
		{"name": "github.add_labels", "inputs": map[string]any{"number": 1, "labels": []string{"bug"}}},
		{"name": "github.add_comment", "inputs": map[string]any{"number": 1, "body": "test"}},
	}

	config := BatchConfig{
		Strategy:      "all_succeed",
		MaxConcurrent: 2,
	}

	// When: executing batch with all_succeed strategy
	result, err := executor.Execute(context.Background(), operations, config)

	// Then: all operations should succeed (mock returns {})
	require.NoError(t, err, "all_succeed should not error when all succeed")
	require.NotNil(t, result)
	assert.Equal(t, 3, result.Total, "should execute all 3 operations")
	assert.Equal(t, 3, result.Succeeded, "all operations should succeed")
	assert.Equal(t, 0, result.Failed, "no operations should fail")
	assert.Len(t, result.Results, 3, "should have 3 results")
}

func TestBatchExecutor_Execute_BestEffortStrategy_AllSuccess(t *testing.T) {
	// Given: a batch executor with 2 operations
	executor := NewBatchExecutor(newTestProvider(), ports.NopLogger{})

	operations := []map[string]any{
		{"name": "github.get_issue", "inputs": map[string]any{"number": 1}},
		{"name": "github.get_pr", "inputs": map[string]any{"number": 2}},
	}

	config := BatchConfig{
		Strategy:      "best_effort",
		MaxConcurrent: 3,
	}

	// When: executing batch with best_effort strategy
	result, err := executor.Execute(context.Background(), operations, config)

	// Then: all operations should succeed (mock returns {})
	require.NoError(t, err, "best_effort should not error")
	require.NotNil(t, result, "should return result")
	assert.Equal(t, 2, result.Total, "should execute both operations")
	assert.Equal(t, 2, result.Succeeded, "both operations should succeed")
	assert.Equal(t, 0, result.Failed, "no operations should fail")
}

func TestBatchExecutor_Execute_SingleOperation(t *testing.T) {
	// Given: a batch executor with single operation
	executor := NewBatchExecutor(newTestProvider(), ports.NopLogger{})

	operations := []map[string]any{
		{"name": "github.get_issue", "inputs": map[string]any{"number": 1}},
	}

	config := BatchConfig{
		Strategy:      "all_succeed",
		MaxConcurrent: 1,
	}

	// When: executing batch with single operation
	result, err := executor.Execute(context.Background(), operations, config)

	// Then: returns valid result structure
	require.NoError(t, err, "should succeed")
	require.NotNil(t, result)
	assert.Equal(t, 1, result.Total)
	assert.Equal(t, 1, result.Succeeded)
	assert.Equal(t, 0, result.Failed)
}

func TestBatchExecutor_Execute_LargeBatch_100Operations(t *testing.T) {
	// Given: a batch executor with large number of operations
	executor := NewBatchExecutor(newTestProvider(), ports.NopLogger{})

	operations := make([]map[string]any, 100)
	for i := range 100 {
		operations[i] = map[string]any{
			"name":   "github.get_issue",
			"inputs": map[string]any{"number": i + 1},
		}
	}

	config := BatchConfig{
		Strategy:      "best_effort",
		MaxConcurrent: 10,
	}

	// When: executing large batch
	result, err := executor.Execute(context.Background(), operations, config)

	// Then: handles large batch without panic
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 100, result.Total)
	assert.Equal(t, 100, result.Succeeded, "all real operations succeed")
	assert.Equal(t, 0, result.Failed)
}

func TestBatchExecutor_Execute_OmittedConcurrencyUsesDefault(t *testing.T) {
	t.Run("provider", func(t *testing.T) { checkBatchPeak(t, 0, 3, true) })
	t.Run("direct", func(t *testing.T) { checkBatchPeak(t, 0, 3, false) })
}

func TestBatchExecutor_Execute_ConcurrencyLimit_RespectsSemaphore(t *testing.T) {
	for _, limit := range []int{1, 2, 8} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) { checkBatchPeak(t, limit, min(limit, 4), false) })
	}
}

func checkBatchPeak(t *testing.T, limit, expected int, public bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ops := batchReads(4)
	started := make(chan struct{}, len(ops))
	release := make(chan struct{})
	var mu sync.Mutex
	var active, peak, completed int
	runner := &mockGHRunner{script: func(ctx context.Context, args []string) ([]byte, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		mu.Lock()
		active--
		completed++
		mu.Unlock()
		return batchReadScript(ctx, args)
	}}
	provider := NewGitHubOperationProvider(runner, nil)
	config := BatchConfig{MaxConcurrent: limit}
	done := make(chan error, 1)
	go func() {
		var err error
		if public {
			_, err = provider.Execute(ctx, batchName, batchInputs(ops, config))
		} else {
			_, err = NewBatchExecutor(provider, nil).Execute(ctx, ops, config)
		}
		done <- err
	}()
	for range expected {
		select {
		case <-started:
		case <-ctx.Done():
			close(release)
			<-done
			t.Fatal("workers did not reach expected peak")
		}
	}
	close(release)
	err := <-done
	t.Logf("fixture size=%d configured limit=%d observed peak=%d completions=%d", len(ops), limit, peak, completed)
	require.NoError(t, ctx.Err())
	require.NoError(t, err)
	assert.Equal(t, expected, peak)
	assert.Equal(t, 4, completed)
	assert.Zero(t, active)
	calls := runner.callsSnapshot()
	require.Len(t, calls, 4)
	targets := make([]string, len(calls))
	for i, args := range calls {
		targets[i] = args[2]
	}
	assert.ElementsMatch(t, []string{"1", "2", "3", "4"}, targets)
}

func TestBatchExecutor_Execute_ResultAggregation_PreservesIndividualResults(t *testing.T) {
	for _, first := range []string{"1", "2"} {
		t.Run("first "+first, func(t *testing.T) {
			ops := batchReads(3)
			statuses := []string{"succeeded", "succeeded", "succeeded"}
			config := BatchConfig{Strategy: "best_effort", MaxConcurrent: 2}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			run := func() *GitHubOperationProvider {
				recorded := make(chan struct{})
				runner := &mockGHRunner{script: func(ctx context.Context, args []string) ([]byte, error) {
					// Admission of the third read proves a worker has recorded the first result.
					if args[2] == "3" {
						close(recorded)
					} else if args[2] != first {
						select {
						case <-recorded:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return batchReadScript(ctx, args)
				}}
				return NewGitHubOperationProvider(runner, nil)
			}
			report, err := NewBatchExecutor(run(), nil).Execute(ctx, ops, config)
			require.NoError(t, err)
			public, err := run().Execute(ctx, batchName, batchInputs(ops, config))
			require.NoError(t, err)
			require.NoError(t, ctx.Err())
			checkEquivalentReports(t, report, public, ops, statuses)
			for i, entry := range report.Results {
				assert.Equal(t, fmt.Sprintf("issue %d", i+1), entry.Outputs["title"])
				if i > 0 {
					assert.NotSame(t, report.Results[i-1], entry)
				}
			}
		})
	}
}

func TestBatchExecutor_Execute_ResultAggregation_CountsMatch(t *testing.T) {
	checkEarlyStop(t, "all_succeed", []string{"cancelled", "failed", "skipped"})
}

func TestBatchExecutor_Execute_ResultAggregation_PreservesOutputs(t *testing.T) {
	t.Setenv("GH_HOST", "")
	ops := []map[string]any{batchWrite(), {"name": "github.add_labels", "inputs": map[string]any{"number": 42, "labels": []string{"bug", "help"}}}}
	config := BatchConfig{Strategy: "all_succeed"}
	provider := newTestProvider()
	report, err := NewBatchExecutor(provider, nil).Execute(t.Context(), ops, config)
	require.NoError(t, err)
	public, err := provider.Execute(t.Context(), batchName, batchInputs(ops, config))
	require.NoError(t, err)
	checkEquivalentReports(t, report, public, ops, []string{"succeeded", "succeeded"})
	assert.Equal(t, "https://github.com/owner/one/issues/42#issuecomment-123456", report.Results[0].Outputs["url"])
	assert.Equal(t, "bug,help", report.Results[1].Outputs["labels"])
}

func TestBatchExecutor_Execute_ResultAggregation_PreservesErrors(t *testing.T) {
	lookupCause := errors.New("private-stderr")
	lookup := []map[string]any{{"name": "github.create_pr", "inputs": existingPRInputs()}}
	for _, strategy := range []string{"all_succeed", "any_succeed", "best_effort"} {
		t.Run("failed lookup/"+strategy, func(t *testing.T) {
			config := BatchConfig{Strategy: strategy, MaxConcurrent: 1}
			runner := existingPRRunner("", lookupCause)
			provider := NewGitHubOperationProvider(runner, nil)
			report, err := NewBatchExecutor(provider, nil).Execute(t.Context(), lookup, config)
			assert.Len(t, runner.callsSnapshot(), 2)
			public, publicErr := provider.Execute(t.Context(), batchName, batchInputs(lookup, config))
			assert.Len(t, runner.callsSnapshot(), 4)
			for _, strategyErr := range []error{err, publicErr} {
				switch strategy {
				case "all_succeed":
					require.ErrorIs(t, strategyErr, lookupCause)
				case "any_succeed":
					require.ErrorContains(t, strategyErr, "none of the 1 operations succeeded")
				case "best_effort":
					require.NoError(t, strategyErr)
				}
				if strategyErr != nil {
					assert.NotContains(t, strategyErr.Error(), "private-")
				}
			}
			require.NotNil(t, public)
			assert.False(t, public.Success)
			assert.NotContains(t, public.Error, "private-")
			statuses := []string{"failed"}
			checkExecutorReportCause(t, report, lookup, statuses, lookupCause)
			slots := checkPublicReport(t, public, lookup, statuses)
			child := report.Results[0]
			assert.Contains(t, child.Error, "lookup")
			assert.NotContains(t, child.Error, "private-")
			assert.Equal(t, child.Success, slots[0]["Success"])
			assert.Equal(t, child.Outputs, slots[0]["Outputs"])
			assert.Equal(t, child.Error, slots[0]["Error"])
		})
	}
	ops := batchReads(2)
	for _, strategy := range []string{"all_succeed", "any_succeed", "best_effort"} {
		t.Run(strategy, func(t *testing.T) {
			statuses := []string{"failed", "failed"}
			if strategy == "all_succeed" {
				statuses[1] = "skipped"
			}
			config := BatchConfig{Strategy: strategy, MaxConcurrent: 1}
			provider := NewGitHubOperationProvider(&mockGHRunner{script: failureScript(statuses)}, nil)
			report, err := NewBatchExecutor(provider, nil).Execute(t.Context(), ops, config)
			public, publicErr := provider.Execute(t.Context(), batchName, batchInputs(ops, config))
			switch strategy {
			case "all_succeed":
				require.ErrorIs(t, err, errScriptedFailure)
				require.ErrorIs(t, publicErr, errScriptedFailure)
			case "any_succeed":
				require.Error(t, err)
				require.Error(t, publicErr)
			case "best_effort":
				require.NoError(t, err)
				require.NoError(t, publicErr)
			}
			require.NotNil(t, public)
			assert.False(t, public.Success)
			checkEquivalentReports(t, report, public, ops, statuses)
			assert.Empty(t, report.Results[0].Outputs)
		})
	}
}

func TestGitHubBatchChildOutcome(t *testing.T) {
	t.Setenv("GH_HOST", "")
	t.Run("cancelled after mutation", func(t *testing.T) {
		ctx, runner, interrupt := interruptedWrite(t)
		ops := []map[string]any{batchWrite()}
		config := BatchConfig{Strategy: "best_effort", MaxConcurrent: 1}
		executor := NewBatchExecutor(NewGitHubOperationProvider(runner, nil), nil)
		var report *BatchResult
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			report, err = executor.Execute(ctx, ops, config)
		}()
		interrupt()
		<-done
		assert.Len(t, runner.callsSnapshot(), 1)
		require.ErrorIs(t, err, context.Canceled)
		checkExecutorReport(t, report, ops, []string{"cancelled"})
		assert.ErrorIs(t, report.Children[0].cause, context.Canceled)
		assert.Equal(t, true, report.Results[0].Outputs["write_outcome_unknown"])
		assert.Regexp(t, "(?i)verify.*before retry", report.Results[0].Error)
	})
	t.Run("private runner diagnostic", func(t *testing.T) {
		cause := errors.New("private runner diagnostic")
		runner := &mockGHRunner{err: cause}
		ops := []map[string]any{batchWrite()}
		result, err := NewGitHubOperationProvider(runner, nil).Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{Strategy: "all_succeed"}))
		require.ErrorIs(t, err, cause)
		assert.NotContains(t, err.Error(), cause.Error())
		assert.NotContains(t, result.Error, cause.Error())
		slots := checkPublicReport(t, result, ops, []string{"failed"})
		assert.NotContains(t, slots[0]["Error"], cause.Error())
		assert.Contains(t, slots[0]["Error"], "verify")
		assert.Len(t, runner.callsSnapshot(), 1)
	})

	for _, tc := range []struct {
		name   string
		result *pluginmodel.OperationResult
	}{
		{"nil result", nil},
		{"explicit failure", &pluginmodel.OperationResult{Outputs: map[string]any{"partial": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch, err := prepareBatch(batchInputs(batchReads(1), BatchConfig{Strategy: "any_succeed"}))
			require.NoError(t, err)
			report, err := executePreparedBatch(t.Context(), batch, func(context.Context, preparedOperation) (*pluginmodel.OperationResult, error) {
				return tc.result, nil
			})
			require.Error(t, err)
			require.Len(t, report.Children, 1)
			child := &report.Children[0]
			assert.Equal(t, 0, child.Index)
			assert.Equal(t, "github.get_issue", child.Name)
			assert.Equal(t, "failed", child.Status)
			assert.False(t, child.Success)
			assert.Zero(t, report.Succeeded)
			assert.Equal(t, 1, report.Failed)
			assert.Contains(t, child.Error, child.Name)
			assert.Error(t, child.cause)
			assert.Same(t, &child.OperationResult, report.Results[0])
			if tc.result != nil {
				assert.Equal(t, tc.result.Outputs, child.Outputs)
			} else {
				assert.Equal(t, map[string]any{}, child.Outputs)
			}
		})
	}

	ops := []map[string]any{batchWrite(), {"name": "github.create_pr", "inputs": map[string]any{"title": "Fix", "head": "feature", "base": "main"}}}
	runner := &mockGHRunner{script: func(ctx context.Context, args []string) ([]byte, error) {
		if args[0] == "pr" {
			return nil, errScriptedFailure
		}
		return fixtureGH(ctx, args)
	}}
	provider := NewGitHubOperationProvider(runner, nil)
	report, err := NewBatchExecutor(provider, nil).Execute(t.Context(), ops, BatchConfig{MaxConcurrent: 1})
	require.NoError(t, err)
	assert.Len(t, runner.callsSnapshot(), 2)
	checkExecutorReport(t, report, ops, []string{"succeeded", "failed"})
	assert.NotEmpty(t, report.Children[0].Outputs["url"])
	assert.Equal(t, true, report.Children[1].Outputs["write_outcome_unknown"])
	assert.Contains(t, report.Children[1].Error, "verify")
	public, publicErr := provider.Execute(t.Context(), batchName, batchInputs(ops, BatchConfig{MaxConcurrent: 1}))
	require.NoError(t, publicErr)
	assert.False(t, public.Success)
	checkEquivalentReports(t, report, public, ops, []string{"succeeded", "failed"})
	assert.Len(t, runner.callsSnapshot(), 4)
}
