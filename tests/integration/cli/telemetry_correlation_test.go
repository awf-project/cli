//go:build integration

package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

const correlationWorkflowSource = `name: telemetry-correlation
version: "1.0.0"
inputs:
  - name: behavior
    type: string
    required: true
    validation:
      enum: [fail, success]
states:
  initial: work
  work:
    type: step
    command: >-
      case {{inputs.behavior}} in
        fail) exit 17 ;;
        success) exit 0 ;;
      esac
    on_success: done
  done:
    type: terminal
`

type telemetryCorrelationFixture struct {
	projectDir string
	storageDir string
	configPath string
	auditPath  string
	pluginLog  string
}

type correlationTuple struct {
	workflowID      string
	attemptID       string
	parentAttemptID string
}

type pluginEventRecord struct {
	eventType string
	metadata  map[string]string
}

type exportedSpan struct {
	name         string
	attributes   map[string]string
	traceID      []byte
	spanID       []byte
	parentSpanID []byte
}

type runResumeEvidence struct {
	rootState   *workflow.ExecutionContext
	resumeState *workflow.ExecutionContext
	audits      []workflow.AuditEvent
	plugins     []pluginEventRecord
	history     []*workflow.ExecutionRecord
	rootSpans   []exportedSpan
	resumeSpans []exportedSpan
}

func TestRunAndResumeCorrelateAttemptsAcrossTelemetryChannels(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	evidence := fixture.runFailedThenResume(t, collector)

	root := correlationTuple{workflowID: evidence.rootState.WorkflowID, attemptID: evidence.rootState.HistoryRecordID}
	resumed := correlationTuple{
		workflowID:      evidence.resumeState.WorkflowID,
		attemptID:       evidence.resumeState.HistoryRecordID,
		parentAttemptID: evidence.resumeState.PreviousHistoryRecordID,
	}
	require.NotEqual(t, root.attemptID, resumed.attemptID)
	assert.Equal(t, root.workflowID, resumed.workflowID)
	assert.Equal(t, root.attemptID, resumed.parentAttemptID)

	assertAuditCorrelation(t, evidence.audits, root, resumed)
	assertPluginCorrelation(t, evidence.plugins, root, resumed)
	assertSpanCorrelation(t, evidence.rootSpans, root, "step.work")
	assertSpanCorrelation(t, evidence.resumeSpans, resumed, "step.work")
	assertHistoryCorrelation(t, evidence.history, root, resumed)
}

func TestResumedWorkflowKeepsChildTraceAndIndependentAttempt(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	fixture.writeTelemetryConfig(t, "")
	fixture.writeWorkflow(t, "telemetry-correlation", successfulCorrelationWorkflowSource())
	fixture.writeWorkflow(t, "parent", `name: parent
inputs:
  - name: behavior
    type: string
    required: true
states:
  initial: gate
  gate:
    type: step
    command: test {{inputs.behavior}} = success
    on_success: invoke
  invoke:
    type: call_workflow
    workflow: telemetry-correlation
    on_success: done
  done:
    type: terminal
`)
	_, runErr := fixture.execute(t, "run", "parent", "--input=behavior=fail")
	require.Error(t, runErr)
	initial := fixture.loadOnlyCheckpoint(t)
	require.Equal(t, workflow.StatusFailed, initial.Status)

	// Only the resumed attempt and its fresh child share this trace.
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	output, err := fixture.execute(t, "resume", initial.WorkflowID, "--input=behavior=success")
	require.NoError(t, err, output)
	parent := fixture.loadCheckpoint(t, initial.WorkflowID)
	child := rootCommandTestEnvironment{storageDir: fixture.storageDir}.loadExecutionByWorkflowName(t, "telemetry-correlation")
	require.Equal(t, workflow.StatusCompleted, child.Status)
	require.Equal(t, 1, child.HistoryAttempt)
	require.Empty(t, child.PreviousHistoryRecordID)
	require.NotEqual(t, parent.HistoryRecordID, child.HistoryRecordID)

	byWorkflow := make(map[string][]exportedSpan)
	for _, span := range receiveExportedSpans(t, collector) {
		id := span.attributes["workflow_id"]
		require.NotEmpty(t, id, span.name)
		byWorkflow[id] = append(byWorkflow[id], span)
	}
	require.Len(t, byWorkflow, 2)
	parentSpan := assertSpanCorrelation(t, byWorkflow[parent.WorkflowID], correlationTuple{
		workflowID: parent.WorkflowID, attemptID: parent.HistoryRecordID, parentAttemptID: initial.HistoryRecordID,
	}, "step.gate")
	childSpan := assertSpanCorrelation(t, byWorkflow[child.WorkflowID], correlationTuple{
		workflowID: child.WorkflowID, attemptID: child.HistoryRecordID,
	}, "step.work")
	require.NotEmpty(t, parentSpan.traceID)
	require.NotEmpty(t, parentSpan.spanID)
	assert.Equal(t, parentSpan.traceID, childSpan.traceID)
	assert.Equal(t, parentSpan.spanID, childSpan.parentSpanID)
}

func assertRunJSON(t *testing.T, output, workflowID, status string) {
	t.Helper()
	var result struct {
		WorkflowID string `json:"workflow_id"`
		Status     string `json:"status"`
		Error      string `json:"error"`
		DurationMs *int64 `json:"duration_ms"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result), output)
	assert.Equal(t, workflowID, result.WorkflowID)
	assert.Equal(t, status, result.Status)
	require.NotNil(t, result.DurationMs)
	assert.GreaterOrEqual(t, *result.DurationMs, int64(0))
	if status == "failed" {
		assert.NotEmpty(t, result.Error)
	} else {
		assert.Empty(t, result.Error)
	}
}

func TestRepeatedResumesFormAuditAttemptAncestry(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	fixture.writeTelemetryConfig(t, "")
	fixture.writeWorkflow(t, "telemetry-correlation", correlationWorkflowSource)

	output, runErr := fixture.execute(t, "--format=json", "run", "telemetry-correlation", "--input=behavior=fail")
	require.Error(t, runErr)
	rootAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, rootAuditMaps, 2)
	root := tupleFromStartedAudit(t, fixture.readAudits(t))
	assertRunJSON(t, output, root.workflowID, "failed")
	_, rootHasParent := rootAuditMaps[0]["parent_attempt_id"]
	assert.False(t, rootHasParent)

	firstOutput, firstResumeErr := fixture.execute(t, "--format=json", "resume", root.workflowID, "--input=behavior=fail")
	require.Error(t, firstResumeErr)
	assertRunJSON(t, firstOutput, root.workflowID, "failed")
	firstResumeAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, firstResumeAuditMaps, 4)
	firstResume := tupleFromStartedAudit(t, fixture.readAudits(t)[2:])

	secondOutput, secondResumeErr := fixture.execute(t, "--format=json", "resume", root.workflowID, "--input=behavior=success")
	require.NoError(t, secondResumeErr, secondOutput)
	assertRunJSON(t, secondOutput, root.workflowID, "completed")
	secondResumeAuditMaps := fixture.readAuditMaps(t)
	require.Len(t, secondResumeAuditMaps, 6)
	secondResume := tupleFromStartedAudit(t, fixture.readAudits(t)[4:])

	assert.Equal(t, root.workflowID, firstResume.workflowID)
	assert.Equal(t, root.workflowID, secondResume.workflowID)
	assert.Equal(t, root.attemptID, firstResume.parentAttemptID)
	assert.Equal(t, firstResume.attemptID, secondResume.parentAttemptID)
	require.Len(t, map[string]struct{}{
		root.attemptID: {}, firstResume.attemptID: {}, secondResume.attemptID: {},
	}, 3)

	checkpoint := fixture.loadCheckpoint(t, root.workflowID)
	assert.Equal(t, secondResume.workflowID, checkpoint.WorkflowID)
	assert.Equal(t, secondResume.attemptID, checkpoint.HistoryRecordID)
	assert.Equal(t, secondResume.parentAttemptID, checkpoint.PreviousHistoryRecordID)
	assert.Equal(t, 3, checkpoint.HistoryAttempt)

	history := fixture.readHistory(t, root.workflowID)
	require.Len(t, history, 3)
	assertRecordTuple(t, history[0], root, 1)
	assertRecordTuple(t, history[1], firstResume, 2)
	assertRecordTuple(t, history[2], secondResume, 3)
}

func TestReplayedTelemetryRecordsDoNotCreateAdditionalAttempts(t *testing.T) {
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	evidence := fixture.runFailedThenResume(t, collector)
	originals := evidence.history
	require.Len(t, originals, 2)

	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(fixture.storageDir, "history.db"))
	require.NoError(t, err)
	historyService := application.NewHistoryService(historyStore, ports.NopLogger{})
	t.Cleanup(func() { require.NoError(t, historyStore.Close()) })

	for replay := 0; replay < 2; replay++ {
		for index := len(originals) - 1; index >= 0; index-- {
			require.NoError(t, historyService.Record(context.Background(), originals[index]))
		}
	}

	changed := *originals[0]
	changed.Status = "completed"
	changedErr := historyService.Record(context.Background(), &changed)
	require.ErrorIs(t, changedErr, ports.ErrHistoryRecordConflict)

	duplicateOrdinal := *originals[0]
	duplicateOrdinal.ID = uuid.NewString()
	ordinalErr := historyService.Record(context.Background(), &duplicateOrdinal)
	require.ErrorIs(t, ordinalErr, ports.ErrHistoryRecordConflict)

	finalRecords, err := historyService.List(context.Background(), &workflow.HistoryFilter{
		WorkflowID: evidence.rootState.WorkflowID,
		Limit:      10,
	})
	require.NoError(t, err)
	require.Len(t, finalRecords, 2)
	assert.ElementsMatch(t,
		[]string{originals[0].ID, originals[1].ID},
		[]string{finalRecords[0].ID, finalRecords[1].ID},
	)

	reconciled := reconcileTelemetryAttempts(t, evidence)
	require.Len(t, reconciled, 2)
	assert.Contains(t, reconciled, originals[0].ID)
	assert.Contains(t, reconciled, originals[1].ID)
}

func TestUnavailableTelemetryExporterPreservesLocalCorrelationRecords(t *testing.T) {
	runScenario := func(t *testing.T, endpoint string, collector *telemetryCollector) {
		t.Helper()
		fixture := newTelemetryCorrelationFixture(t)
		fixture.writeTelemetryConfig(t, endpoint)
		fixture.writeWorkflow(t, "telemetry-success", successfulCorrelationWorkflowSource())

		output, err := fixture.execute(t, "--format=json", "run", "telemetry-success")
		require.NoError(t, err, output)

		checkpoint := fixture.loadOnlyCheckpoint(t)
		require.Equal(t, workflow.StatusCompleted, checkpoint.Status)
		assert.Zero(t, checkpoint.ExitCode)
		assertRunJSON(t, output, checkpoint.WorkflowID, "completed")

		history := fixture.readHistory(t, checkpoint.WorkflowID)
		require.Len(t, history, 1)
		assert.Equal(t, "completed", history[0].Status)
		assert.Zero(t, history[0].ExitCode)
		assert.Empty(t, history[0].ErrorMessage)
		tuple := correlationTuple{workflowID: checkpoint.WorkflowID, attemptID: checkpoint.HistoryRecordID}
		assertAuditCorrelation(t, fixture.readAudits(t), tuple)
		assertPluginCorrelation(t, fixture.readPluginEvents(t, 3), tuple)
		assertRecordTuple(t, history[0], tuple, 1)
		if collector != nil {
			assertSpanCorrelation(t, receiveExportedSpans(t, collector), tuple, "step.work")
		}
	}

	t.Run("reachable collector baseline", func(t *testing.T) {
		collector, endpoint := newTelemetryCollector(t)
		runScenario(t, endpoint, collector)
	})

	t.Run("known closed receiver", func(t *testing.T) {
		var config net.ListenConfig
		listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		endpoint := listener.Addr().String()
		require.NoError(t, listener.Close())
		runScenario(t, endpoint, nil)
	})
}

func TestCorrelationIdentifiersExcludeSensitiveValues(t *testing.T) {
	const (
		ordinaryCanary = "ordinary-input-correlation-canary"
		secretCanary   = "secret-input-correlation-canary"
		promptCanary   = "prompt-correlation-canary"
	)
	fixture := newTelemetryCorrelationFixture(t)
	collector, endpoint := newTelemetryCollector(t)
	fixture.writeTelemetryConfig(t, endpoint)
	fixture.writeWorkflow(t, "telemetry-confidentiality", fmt.Sprintf(`name: telemetry-confidentiality
version: "1.0.0"
inputs:
  - name: ordinary
    type: string
    required: true
  - name: SECRET_TOKEN
    type: string
    required: true
states:
  initial: work
  work:
    type: step
    command: "printf '%%s%%s' '{{inputs.ordinary}}' '{{inputs.SECRET_TOKEN}}' >/dev/null"
    prompt: %s
    on_success: done
  done:
    type: terminal
`, promptCanary))

	_, runErr := fixture.execute(t,
		"run", "telemetry-confidentiality",
		"--input=ordinary="+ordinaryCanary,
		"--input=SECRET_TOKEN="+secretCanary,
	)
	if runErr != nil {
		t.Fatalf("public command failed with %T", runErr)
	}
	checkpoint := fixture.loadOnlyCheckpoint(t)
	history := fixture.readHistory(t, checkpoint.WorkflowID)
	plugins := fixture.readPluginEvents(t, 3)
	audits := fixture.readAudits(t)
	spans := receiveExportedSpans(t, collector)

	type identifier struct {
		channel string
		field   string
		value   string
	}
	var identifiers []identifier
	for _, event := range plugins {
		identifiers = append(identifiers,
			identifier{channel: "plugin", field: "workflow_id", value: event.metadata["workflow_id"]},
			identifier{channel: "plugin", field: "attempt_id", value: event.metadata["attempt_id"]},
		)
		if parent := event.metadata["parent_attempt_id"]; parent != "" {
			identifiers = append(identifiers, identifier{channel: "plugin", field: "parent_attempt_id", value: parent})
		}
	}
	for i := range audits {
		identifiers = append(identifiers,
			identifier{channel: "audit", field: "workflow_id", value: audits[i].WorkflowID},
			identifier{channel: "audit", field: "attempt_id", value: audits[i].AttemptID},
		)
		if audits[i].ParentAttemptID != "" {
			identifiers = append(identifiers, identifier{channel: "audit", field: "parent_attempt_id", value: audits[i].ParentAttemptID})
		}
	}
	for _, span := range spans {
		for _, field := range []string{"workflow_id", "attempt_id", "parent_attempt_id"} {
			if value := span.attributes[field]; value != "" {
				identifiers = append(identifiers, identifier{channel: "otlp", field: field, value: value})
			}
		}
	}
	identifiers = append(identifiers,
		identifier{channel: "checkpoint", field: "workflow_id", value: checkpoint.WorkflowID},
		identifier{channel: "checkpoint", field: "attempt_id", value: checkpoint.HistoryRecordID},
	)
	if checkpoint.PreviousHistoryRecordID != "" {
		identifiers = append(identifiers, identifier{channel: "checkpoint", field: "parent_attempt_id", value: checkpoint.PreviousHistoryRecordID})
	}
	for _, record := range history {
		identifiers = append(identifiers,
			identifier{channel: "history", field: "workflow_id", value: record.WorkflowID},
			identifier{channel: "history", field: "attempt_id", value: record.ID},
		)
		if record.ResumedFromID != "" {
			identifiers = append(identifiers, identifier{channel: "history", field: "parent_attempt_id", value: record.ResumedFromID})
		}
	}

	require.NotEmpty(t, identifiers)
	for _, id := range identifiers {
		if _, err := uuid.Parse(id.value); err != nil {
			t.Errorf("%s %s is not a UUID", id.channel, id.field)
		}
		for _, canary := range []string{ordinaryCanary, secretCanary, promptCanary} {
			if id.value == canary || strings.Contains(id.value, canary) {
				t.Errorf("%s %s contains sensitive input", id.channel, id.field)
			}
		}
	}
}

func newTelemetryCorrelationFixture(t *testing.T) telemetryCorrelationFixture {
	t.Helper()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	pluginsDir := filepath.Join(root, "plugins")
	storageDir := filepath.Join(root, "storage")
	workflowsDir := filepath.Join(projectDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o700))

	originalDir, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
	// buildPlugin resolves example sources relative to tests/integration.
	require.NoError(t, os.Chdir(filepath.Dir(originalDir)))
	buildPlugin(t, pluginsDir, "awf-plugin-event-logger", "awf-plugin-event-logger")
	manifest, err := os.ReadFile(filepath.Join("..", "..", "examples", "plugins", "awf-plugin-event-logger", "plugin.yaml"))
	require.NoError(t, err)
	manifestPath := filepath.Join(pluginsDir, "awf-plugin-event-logger", "plugin.yaml")
	require.NoError(t, os.WriteFile(manifestPath, manifest, 0o600)) //nolint:gosec // G703: fixed plugin path under t.TempDir().
	pluginState := pluginmgr.NewJSONPluginStateStore(pluginmgr.PluginStateDirectory(storageDir))
	require.NoError(t, pluginState.SetEnabled(context.Background(), "event-logger", true))
	require.NoError(t, pluginState.Save(context.Background()))

	require.NoError(t, os.Chdir(projectDir))

	fixture := telemetryCorrelationFixture{
		projectDir: projectDir,
		storageDir: storageDir,
		configPath: filepath.Join(projectDir, ".awf", "config.yaml"),
		auditPath:  filepath.Join(root, "audit.jsonl"),
		pluginLog:  filepath.Join(projectDir, ".awf", "logs", "event-logger.log"),
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("AWF_CONFIG_PATH", fixture.configPath)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsDir)
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)
	t.Setenv("AWF_AUDIT_LOG", fixture.auditPath)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	return fixture
}

func (f telemetryCorrelationFixture) writeTelemetryConfig(t *testing.T, endpoint string) {
	t.Helper()
	content := "{}\n"
	if endpoint != "" {
		content = fmt.Sprintf("telemetry:\n  exporter: %q\n  service_name: telemetry-correlation-test\n", endpoint)
	}
	require.NoError(t, os.WriteFile(f.configPath, []byte(content), 0o600))
}

func (f telemetryCorrelationFixture) writeWorkflow(t *testing.T, name, source string) {
	t.Helper()
	path := filepath.Join(f.projectDir, ".awf", "workflows", name+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
}

func (f telemetryCorrelationFixture) execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := cli.NewRootCommand()
	var output strings.Builder
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(append([]string{"--storage", f.storageDir, "--no-color"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	return output.String(), err
}

func (f telemetryCorrelationFixture) runFailedThenResume(t *testing.T, collector *telemetryCollector) runResumeEvidence {
	t.Helper()
	f.writeWorkflow(t, "telemetry-correlation", correlationWorkflowSource)
	_, runErr := f.execute(t, "run", "telemetry-correlation", "--input=behavior=fail")
	require.Error(t, runErr)
	rootState := f.loadOnlyCheckpoint(t)
	rootSpans := receiveExportedSpans(t, collector)
	require.Len(t, f.readAudits(t), 2)

	resumeOutput, resumeErr := f.execute(t, "--format=json", "resume", rootState.WorkflowID, "--input=behavior=success")
	require.NoError(t, resumeErr, resumeOutput)
	resumeState := f.loadCheckpoint(t, rootState.WorkflowID)
	resumeSpans := receiveExportedSpans(t, collector)
	return runResumeEvidence{
		rootState: rootState, resumeState: resumeState,
		audits: f.readAudits(t), plugins: f.readPluginEvents(t, 6),
		history:   f.readHistory(t, rootState.WorkflowID),
		rootSpans: rootSpans, resumeSpans: resumeSpans,
	}
}

func (f telemetryCorrelationFixture) loadOnlyCheckpoint(t *testing.T) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(f.storageDir, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	return f.loadCheckpoint(t, ids[0])
}

func (f telemetryCorrelationFixture) loadCheckpoint(t *testing.T, workflowID string) *workflow.ExecutionContext {
	t.Helper()
	execution, err := store.NewJSONStore(filepath.Join(f.storageDir, "states")).Load(context.Background(), workflowID)
	require.NoError(t, err)
	return execution
}

func (f telemetryCorrelationFixture) readHistory(t *testing.T, workflowID string) []*workflow.ExecutionRecord {
	t.Helper()
	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(f.storageDir, "history.db"))
	require.NoError(t, err)
	records, err := historyStore.List(context.Background(), &workflow.HistoryFilter{WorkflowID: workflowID, Limit: 10})
	require.NoError(t, err)
	require.NoError(t, historyStore.Close())
	sort.Slice(records, func(i, j int) bool { return records[i].Attempt < records[j].Attempt })
	return records
}

func (f telemetryCorrelationFixture) readAudits(t *testing.T) []workflow.AuditEvent {
	t.Helper()
	events, err := readSignalAuditEvents(f.auditPath)
	require.NoError(t, err)
	return events
}

func (f telemetryCorrelationFixture) readAuditMaps(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(f.auditPath)
	require.NoError(t, err)
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		records = append(records, record)
	}
	return records
}

func (f telemetryCorrelationFixture) readPluginEvents(t *testing.T, minimum int) []pluginEventRecord {
	t.Helper()
	var records []pluginEventRecord
	var parseErr error
	require.Eventually(t, func() bool {
		records, parseErr = parsePluginEventLog(f.pluginLog)
		return parseErr == nil && len(records) >= minimum
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, parseErr)
	return records
}

func parsePluginEventLog(path string) ([]pluginEventRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var records []pluginEventRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " | ", 4)
		if len(parts) != 4 {
			return nil, fmt.Errorf("malformed event plugin record")
		}
		var metadata map[string]string
		if err := json.Unmarshal([]byte(parts[3]), &metadata); err != nil {
			return nil, err
		}
		records = append(records, pluginEventRecord{eventType: strings.TrimSpace(parts[1]), metadata: metadata})
	}
	return records, nil
}

func receiveExportedSpans(t *testing.T, collector *telemetryCollector) []exportedSpan {
	t.Helper()
	var request *collectorpb.ExportTraceServiceRequest
	select {
	case request = <-collector.exports:
	case <-time.After(2 * time.Second):
		t.Fatal("telemetry export was not flushed before command return")
	}
	var spans []exportedSpan
	for _, resource := range request.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, span := range scope.Spans {
				attributes := make(map[string]string, len(span.Attributes))
				for _, attribute := range span.Attributes {
					attributes[attribute.Key] = attribute.Value.GetStringValue()
				}
				spans = append(spans, exportedSpan{
					name: span.Name, attributes: attributes,
					traceID: span.TraceId, spanID: span.SpanId, parentSpanID: span.ParentSpanId,
				})
			}
		}
	}
	require.NotEmpty(t, spans)
	return spans
}

func tupleFromStartedAudit(t *testing.T, events []workflow.AuditEvent) correlationTuple {
	t.Helper()
	for i := range events {
		if events[i].Event == workflow.EventWorkflowStarted {
			return correlationTuple{
				workflowID: events[i].WorkflowID, attemptID: events[i].AttemptID,
				parentAttemptID: events[i].ParentAttemptID,
			}
		}
	}
	t.Fatal("workflow.started audit record not found")
	return correlationTuple{}
}

func assertAuditCorrelation(t *testing.T, events []workflow.AuditEvent, tuples ...correlationTuple) {
	t.Helper()
	require.Len(t, events, len(tuples)*2)
	byAttempt := make(map[string]correlationTuple, len(tuples))
	for _, tuple := range tuples {
		byAttempt[tuple.attemptID] = tuple
	}
	for i := range events {
		tuple, ok := byAttempt[events[i].AttemptID]
		require.True(t, ok)
		assert.Equal(t, tuple.workflowID, events[i].WorkflowID)
		assert.Equal(t, tuple.parentAttemptID, events[i].ParentAttemptID)
		assert.Equal(t, tuple.attemptID, events[i].ExecutionID)
		assert.Equal(t, "telemetry-correlation", events[i].WorkflowName)
		assert.Equal(t, 1, events[i].SchemaVersion)
	}
}

func assertPluginCorrelation(t *testing.T, events []pluginEventRecord, tuples ...correlationTuple) {
	t.Helper()
	require.NotEmpty(t, events)
	byAttempt := make(map[string]correlationTuple, len(tuples))
	seen := make(map[string]bool, len(tuples))
	for _, tuple := range tuples {
		byAttempt[tuple.attemptID] = tuple
	}
	for _, event := range events {
		tuple, ok := byAttempt[event.metadata["attempt_id"]]
		require.True(t, ok, event.eventType)
		seen[tuple.attemptID] = true
		assert.Equal(t, tuple.workflowID, event.metadata["workflow_id"], event.eventType)
		assert.Equal(t, tuple.parentAttemptID, event.metadata["parent_attempt_id"], event.eventType)
		if strings.HasPrefix(event.eventType, "workflow.") {
			assert.NotEmpty(t, event.metadata["workflow_name"], event.eventType)
		}
		if strings.HasPrefix(event.eventType, "step.") {
			assert.NotEmpty(t, event.metadata["step_name"], event.eventType)
		}
	}
	for _, tuple := range tuples {
		assert.True(t, seen[tuple.attemptID])
	}
}

func assertSpanCorrelation(t *testing.T, spans []exportedSpan, tuple correlationTuple, step string) exportedSpan {
	t.Helper()
	var root exportedSpan
	seen := map[string]bool{}
	for _, span := range spans {
		seen[span.name] = true
		assert.Equal(t, tuple.workflowID, span.attributes["workflow_id"], span.name)
		assert.Equal(t, tuple.attemptID, span.attributes["attempt_id"], span.name)
		if tuple.parentAttemptID == "" {
			assert.NotContains(t, span.attributes, "parent_attempt_id", span.name)
		} else {
			assert.Equal(t, tuple.parentAttemptID, span.attributes["parent_attempt_id"], span.name)
		}
		if span.name == "workflow.run" {
			require.Empty(t, root.name, "duplicate workflow root")
			root = span
			assert.Equal(t, tuple.workflowID, span.attributes["execution_id"])
		}
	}
	require.True(t, seen["workflow.run"])
	assert.True(t, seen[step], step)
	assert.True(t, seen["shell.execute"])
	return root
}

func reconcileTelemetryAttempts(t *testing.T, evidence runResumeEvidence) map[string]correlationTuple {
	t.Helper()
	type observedTuple struct {
		channel string
		tuple   correlationTuple
	}

	records := make([]observedTuple, 0, len(evidence.audits)+len(evidence.plugins)+len(evidence.rootSpans)+len(evidence.resumeSpans))
	for i := range evidence.audits {
		records = append(records, observedTuple{channel: "audit", tuple: correlationTuple{
			workflowID: evidence.audits[i].WorkflowID, attemptID: evidence.audits[i].AttemptID,
			parentAttemptID: evidence.audits[i].ParentAttemptID,
		}})
	}
	for _, event := range evidence.plugins {
		records = append(records, observedTuple{channel: "plugin", tuple: correlationTuple{
			workflowID: event.metadata["workflow_id"], attemptID: event.metadata["attempt_id"],
			parentAttemptID: event.metadata["parent_attempt_id"],
		}})
	}
	for _, span := range append(evidence.rootSpans, evidence.resumeSpans...) {
		if span.attributes["attempt_id"] == "" {
			continue
		}
		records = append(records, observedTuple{channel: "otlp", tuple: correlationTuple{
			workflowID: span.attributes["workflow_id"], attemptID: span.attributes["attempt_id"],
			parentAttemptID: span.attributes["parent_attempt_id"],
		}})
	}

	reconciled := make(map[string]correlationTuple)
	channels := make(map[string]map[string]struct{})
	for replay := 0; replay < 2; replay++ {
		for index := len(records) - 1; index >= 0; index-- {
			record := records[index]
			require.NotEmpty(t, record.tuple.workflowID, record.channel)
			require.NotEmpty(t, record.tuple.attemptID, record.channel)
			if previous, exists := reconciled[record.tuple.attemptID]; exists {
				assert.Equal(t, previous, record.tuple, record.channel)
			} else {
				reconciled[record.tuple.attemptID] = record.tuple
			}
			if channels[record.tuple.attemptID] == nil {
				channels[record.tuple.attemptID] = make(map[string]struct{})
			}
			channels[record.tuple.attemptID][record.channel] = struct{}{}
		}
	}
	for attemptID := range reconciled {
		assert.ElementsMatch(t, []string{"audit", "plugin", "otlp"}, mapKeys(channels[attemptID]))
	}
	return reconciled
}

func mapKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func assertHistoryCorrelation(t *testing.T, records []*workflow.ExecutionRecord, tuples ...correlationTuple) {
	t.Helper()
	require.Len(t, records, len(tuples))
	for index, tuple := range tuples {
		assertRecordTuple(t, records[index], tuple, index+1)
	}
}

func assertRecordTuple(t *testing.T, record *workflow.ExecutionRecord, tuple correlationTuple, attempt int) {
	t.Helper()
	assert.Equal(t, tuple.workflowID, record.WorkflowID)
	assert.Equal(t, tuple.attemptID, record.ID)
	assert.Equal(t, tuple.parentAttemptID, record.ResumedFromID)
	assert.Equal(t, attempt, record.Attempt)
}

func successfulCorrelationWorkflowSource() string {
	return `name: telemetry-correlation
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: exit 0
    on_success: done
  done:
    type: terminal
`
}
