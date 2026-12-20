//go:build linux && integration && performance

package state_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/audit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	correlationPerformanceWarmupPairs = 1_000
	correlationPerformanceSamplePairs = 20_000
	correlationPerformanceMaxDelta    = time.Millisecond
)

func TestCorrelationFieldsKeepLocalRecordCreationWithinLatencyBudget(t *testing.T) {
	root := requirePerformanceDiskRoot(t)
	filesystemType := requireDiskBackedFilesystem(t, root)
	testDir, err := os.MkdirTemp(root, "awf-correlation-performance-")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.RemoveAll(testDir))
	})

	baselinePath := filepath.Join(testDir, "baseline.jsonl")
	correlatedPath := filepath.Join(testDir, "correlated.jsonl")
	baselineWriter, err := audit.NewFileAuditTrailWriter(baselinePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, baselineWriter.Close()) })
	correlatedWriter, err := audit.NewFileAuditTrailWriter(correlatedPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, correlatedWriter.Close()) })

	ctx := context.Background()
	baselineEvent := workflow.AuditEvent{
		SchemaVersion: 1,
		Event:         workflow.EventWorkflowStarted,
		Timestamp:     time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC),
		ExecutionID:   "execution-local-correlation",
		User:          "performance-test",
		WorkflowName:  "local-correlation",
		Inputs:        map[string]any{"input": "value"},
	}
	correlatedEvent := baselineEvent
	correlatedEvent.WorkflowID = "workflow-local-correlation"
	correlatedEvent.AttemptID = "attempt-local-correlation"

	writeUntimed := func(writer *audit.FileAuditTrailWriter, event *workflow.AuditEvent) {
		t.Helper()
		require.NoError(t, writer.Write(ctx, event))
	}
	for pair := range correlationPerformanceWarmupPairs {
		if pair%2 == 0 {
			writeUntimed(baselineWriter, &baselineEvent)
			writeUntimed(correlatedWriter, &correlatedEvent)
			continue
		}
		writeUntimed(correlatedWriter, &correlatedEvent)
		writeUntimed(baselineWriter, &baselineEvent)
	}

	baselineDurations := make([]time.Duration, correlationPerformanceSamplePairs)
	correlatedDurations := make([]time.Duration, correlationPerformanceSamplePairs)
	writeTimed := func(writer *audit.FileAuditTrailWriter, event *workflow.AuditEvent) time.Duration {
		t.Helper()
		startedAt := time.Now()
		err := writer.Write(ctx, event)
		elapsed := time.Since(startedAt)
		require.NoError(t, err)
		return elapsed
	}
	for pair := range correlationPerformanceSamplePairs {
		if pair%2 == 0 {
			baselineDurations[pair] = writeTimed(baselineWriter, &baselineEvent)
			correlatedDurations[pair] = writeTimed(correlatedWriter, &correlatedEvent)
			continue
		}
		correlatedDurations[pair] = writeTimed(correlatedWriter, &correlatedEvent)
		baselineDurations[pair] = writeTimed(baselineWriter, &baselineEvent)
	}

	baselineP95 := nearestRankP95(baselineDurations)
	correlatedP95 := nearestRankP95(correlatedDurations)
	delta := correlatedP95 - baselineP95
	t.Logf(
		"directory=%s filesystem=%s go=%s samples=%d baseline_p95=%s correlated_p95=%s delta=%s",
		testDir,
		filesystemType,
		runtime.Version(),
		correlationPerformanceSamplePairs,
		baselineP95,
		correlatedP95,
		delta,
	)
	assert.LessOrEqual(t, delta, correlationPerformanceMaxDelta)

	baselineCloseErr := baselineWriter.Close()
	correlatedCloseErr := correlatedWriter.Close()
	require.NoError(t, baselineCloseErr)
	require.NoError(t, correlatedCloseErr)

	expectedRecords := correlationPerformanceWarmupPairs + correlationPerformanceSamplePairs
	verifyCorrelationRecords(t, baselinePath, expectedRecords, "", "")
	verifyCorrelationRecords(
		t,
		correlatedPath,
		expectedRecords,
		correlatedEvent.WorkflowID,
		correlatedEvent.AttemptID,
	)
}

func requirePerformanceDiskRoot(t *testing.T) string {
	t.Helper()

	configuredRoot := os.Getenv("AWF_PERFORMANCE_DISK_DIR")
	require.NotEmpty(t, configuredRoot, "AWF_PERFORMANCE_DISK_DIR must name an existing absolute directory")
	require.True(t, filepath.IsAbs(configuredRoot), "AWF_PERFORMANCE_DISK_DIR must be absolute: %q", configuredRoot)

	rootInfo, err := os.Stat(configuredRoot) //nolint:gosec // G703: this opt-in test intentionally validates and uses the caller-selected absolute disk root.
	require.NoError(t, err, "AWF_PERFORMANCE_DISK_DIR must exist")
	require.True(t, rootInfo.IsDir(), "AWF_PERFORMANCE_DISK_DIR must be a directory: %q", configuredRoot)

	resolvedRoot, err := filepath.EvalSymlinks(configuredRoot)
	require.NoError(t, err)
	resolvedRoot, err = filepath.Abs(resolvedRoot)
	require.NoError(t, err)
	return resolvedRoot
}

func requireDiskBackedFilesystem(t *testing.T, path string) string {
	t.Helper()

	var filesystem unix.Statfs_t
	require.NoError(t, unix.Statfs(path, &filesystem))
	require.NotEqual(t, int64(unix.TMPFS_MAGIC), filesystem.Type, "tmpfs does not provide disk-backed evidence")
	require.NotEqual(t, int64(unix.RAMFS_MAGIC), filesystem.Type, "ramfs does not provide disk-backed evidence")
	return fmt.Sprintf("0x%x", filesystem.Type)
}

func nearestRankP95(samples []time.Duration) time.Duration {
	sort.Slice(samples, func(left, right int) bool {
		return samples[left] < samples[right]
	})
	index := int(math.Ceil(0.95*float64(len(samples)))) - 1
	return samples[index]
}

func verifyCorrelationRecords(
	t *testing.T,
	path string,
	expectedCount int,
	expectedWorkflowID string,
	expectedAttemptID string,
) {
	t.Helper()

	file, err := os.Open(path) //nolint:gosec // the path is created beneath the explicit test-owned disk directory
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	decoder := json.NewDecoder(file)
	count := 0
	for {
		var raw json.RawMessage
		err = decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		count++
		require.LessOrEqual(t, count, expectedCount, "audit file contains more records than expected")

		var event workflow.AuditEvent
		require.NoError(t, json.Unmarshal(raw, &event))
		assert.Equal(t, workflow.EventWorkflowStarted, event.Event)
		assert.Equal(t, expectedWorkflowID, event.WorkflowID)
		assert.Equal(t, expectedAttemptID, event.AttemptID)
		assert.Empty(t, event.ParentAttemptID)

		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &fields))
		assert.NotContains(t, fields, "parent_attempt_id")
	}
	require.Equal(t, expectedCount, count)
}
