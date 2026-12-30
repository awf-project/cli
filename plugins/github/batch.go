package github

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
)

// BatchExecutor handles batch execution of GitHub operations with configurable
// concurrency and execution strategies (all_succeed, any_succeed, best_effort).
type BatchExecutor struct {
	provider *GitHubOperationProvider
}

func NewBatchExecutor(provider *GitHubOperationProvider, _ ports.Logger) *BatchExecutor {
	return &BatchExecutor{
		provider: provider,
	}
}

// BatchConfig defines configuration for batch execution.
type BatchConfig struct {
	// Strategy determines failure handling: "all_succeed", "any_succeed", "best_effort"
	Strategy string
	// MaxConcurrent limits parallel operation execution (default: 3)
	MaxConcurrent int
}

// BatchResult represents the aggregate result of batch execution.
type BatchResult struct {
	Total     int // Total operations supplied
	Succeeded int // Successfully completed operations
	Failed    int // Failed operations
	Cancelled int
	Skipped   int
	Children  []BatchChildResult
	Results   []*pluginmodel.OperationResult // Individual operation results
}

type BatchChildResult struct {
	Index  int
	Name   string
	Status string
	pluginmodel.OperationResult
	cause error
}

// Execute validates the entire list before admitting any work. A zero config
// omits both options so direct callers share the workflow defaults.
func (e *BatchExecutor) Execute(ctx context.Context, operations []map[string]any, config BatchConfig) (*BatchResult, error) {
	inputs := map[string]any{"operations": operations}
	if config.Strategy != "" {
		inputs["strategy"] = config.Strategy
	}
	if config.MaxConcurrent != 0 {
		inputs["concurrency"] = config.MaxConcurrent
	}
	batch, err := prepareBatch(inputs)
	if err != nil {
		return batch.rejected, err
	}
	return executePreparedBatch(ctx, batch, e.provider.dispatchPrepared)
}

func newSkippedBatch(size int) *BatchResult {
	report := &BatchResult{Children: make([]BatchChildResult, size)}
	for i := range report.Children {
		child := &report.Children[i]
		child.Index = i
		child.Status = "skipped"
		child.Outputs = map[string]any{}
	}
	return report
}

func executePreparedBatch(ctx context.Context, batch preparedBatch, dispatch func(context.Context, preparedOperation) (*pluginmodel.OperationResult, error)) (*BatchResult, error) {
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	report := newSkippedBatch(len(batch.Operations))
	for i, op := range batch.Operations {
		report.Children[i].Name = op.Name
	}

	// Admission and the first decisive result share a lock. Cancellation
	// closes admission before a worker can claim another index.
	var mu sync.Mutex
	var workers sync.WaitGroup
	var stopErr error
	next := 0
	worker := func() {
		defer workers.Done()
		for {
			mu.Lock()
			if next == len(batch.Operations) || workerCtx.Err() != nil {
				mu.Unlock()
				return
			}
			index := next
			next++
			mu.Unlock()

			result, err := dispatch(workerCtx, batch.Operations[index])
			mu.Lock()
			child := &report.Children[index]
			child.record(result, err)
			switch {
			case workerCtx.Err() != nil:
				// Preserve the first decisive result when other workers finish.
			case batch.Config.Strategy == "all_succeed" && !child.Success:
				stopErr = child.cause
				cancel()
			case batch.Config.Strategy == "any_succeed" && child.Success:
				cancel()
			}
			mu.Unlock()
		}
	}
	for range min(batch.Config.MaxConcurrent, len(batch.Operations)) {
		workers.Add(1)
		go worker()
	}
	workers.Wait()
	report.collect()

	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("batch execution interrupted: %w", err)
	}
	if stopErr != nil {
		return report, stopErr
	}
	if batch.Config.Strategy == "any_succeed" && report.Succeeded == 0 {
		return report, fmt.Errorf("none of the %d operations succeeded (%d failed, %d cancelled)", report.Total, report.Failed, report.Cancelled)
	}
	return report, nil
}

func (child *BatchChildResult) record(result *pluginmodel.OperationResult, err error) {
	if result != nil {
		if result.Outputs != nil {
			child.Outputs = result.Outputs
		}
		if err == nil && result.Success {
			child.Status = "succeeded"
			child.Success = true
			return
		}
		child.Error = result.Error
	}
	child.Status = "failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		child.Status = "cancelled"
		if child.Error == "" {
			child.Error = child.Name + " cancelled"
		}
	case child.Error == "":
		child.Error = child.Name + " failed"
	}
	if err == nil {
		err = errors.New(child.Error)
	}
	child.cause = err
}

func (report *BatchResult) collect() {
	report.Total = len(report.Children)
	report.Results = make([]*pluginmodel.OperationResult, report.Total)
	for i := range report.Children {
		child := &report.Children[i]
		report.Results[i] = &child.OperationResult
		switch child.Status {
		case "succeeded":
			report.Succeeded++
		case "failed":
			report.Failed++
		case "cancelled":
			report.Cancelled++
		case "skipped":
			report.Skipped++
		}
	}
}

func (report *BatchResult) publicResult(strategy string, err error) *pluginmodel.OperationResult {
	slots := make([]map[string]any, report.Total)
	for i := range report.Children {
		child := &report.Children[i]
		slots[i] = map[string]any{
			"index": child.Index, "name": child.Name, "status": child.Status,
			"Success": child.Success, "Outputs": child.Outputs, "Error": child.Error,
		}
	}
	result := &pluginmodel.OperationResult{
		Success: err == nil && (strategy == "any_succeed" || report.Succeeded == report.Total),
		Outputs: map[string]any{
			"total": report.Total, "succeeded": report.Succeeded, "failed": report.Failed,
			"cancelled": report.Cancelled, "skipped": report.Skipped, "results": slots,
		},
	}
	if err != nil {
		result.Error = err.Error()
	} else if !result.Success {
		result.Error = fmt.Sprintf("github.batch: %d failed, %d cancelled", report.Failed, report.Cancelled)
	}
	return result
}
