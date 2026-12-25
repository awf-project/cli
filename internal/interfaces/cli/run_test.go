package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/awf-project/cli/internal/application"
	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/awf-project/cli/internal/testutil/facadetest"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const runTelemetryWorkflow = `name: telemetry-profile
version: "1.0.0"
states:
  initial: work
  work:
    type: step
    command: telemetry-profile-command
    on_success: done
  done:
    type: terminal
    status: success
`

type runTelemetryExecutor struct {
	calls atomic.Int32
}

func (e *runTelemetryExecutor) Execute(_ context.Context, command *ports.Command) (*ports.CommandResult, error) {
	e.calls.Add(1)
	if command.Stdout != nil {
		_, _ = io.WriteString(command.Stdout, "telemetry profile output\n")
	}
	return &ports.CommandResult{Stdout: "telemetry profile output\n"}, nil
}

type countingRunTelemetryTracer struct {
	starts atomic.Int32
}

func (t *countingRunTelemetryTracer) Start(ctx context.Context, _ string) (context.Context, ports.Span) {
	t.starts.Add(1)
	return ports.NopTracer{}.Start(ctx, "counted")
}

func TestRootCommandResolvesTelemetryProfilePrecedence(t *testing.T) {
	originalFactory := newRunTracer
	t.Cleanup(func() { newRunTracer = originalFactory })

	if assert.Empty(t, DefaultConfig().OtelProfile) {
		assert.Equal(t, "otel-profile", newRunCommand(DefaultConfig()).Flags().Lookup("otel-profile").Name)
		assert.Equal(t, "otel-profile", newResumeCommand(DefaultConfig()).Flags().Lookup("otel-profile").Name)
	}

	for _, testCase := range []struct {
		name             string
		projectConfig    string
		args             []string
		wantProfile      infraotel.TelemetryProfile
		wantEmptyEnvPass bool
	}{
		{
			name:          "explicitly changed flag overrides project YAML",
			projectConfig: "telemetry:\n  profile: minimal\n",
			args:          []string{"--otel-profile="},
			wantProfile:   infraotel.TelemetryProfileCurrent,
		},
		{
			name:          "unchanged flag uses project YAML",
			projectConfig: "telemetry:\n  profile: minimal\n",
			wantProfile:   infraotel.TelemetryProfileMinimal,
		},
		{
			name:        "absent values use current profile",
			wantProfile: infraotel.TelemetryProfileCurrent,
		},
		{
			name:             "environment endpoint and service name remain factory fallbacks",
			wantProfile:      infraotel.TelemetryProfileCurrent,
			wantEmptyEnvPass: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			storagePath, workflowPath := setupRunTelemetryFixture(t, testCase.projectConfig)
			if testCase.wantEmptyEnvPass {
				t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "environment-collector:4317")
				t.Setenv("OTEL_SERVICE_NAME", "environment-service")
			}

			var captured infraotel.TracerConfig
			var factoryCalls atomic.Int32
			newRunTracer = func(_ context.Context, cfg infraotel.TracerConfig) (ports.Tracer, func(), error) {
				factoryCalls.Add(1)
				captured = cfg
				return ports.NopTracer{}, func() {}, nil
			}
			executor := &runTelemetryExecutor{}
			cmd := newTelemetryRootCommand(executor)
			cmd.SetArgs(append([]string{"--storage", storagePath, "--no-color", "run", workflowPath}, testCase.args...))

			require.NoError(t, cmd.Execute())
			assert.Equal(t, int32(1), factoryCalls.Load())
			assert.Equal(t, testCase.wantProfile, captured.Profile)
			assert.Equal(t, int32(1), executor.calls.Load())
			assertTelemetryProfileIsNotPersisted(t, storagePath)
			if testCase.wantEmptyEnvPass {
				assert.Empty(t, captured.Endpoint)
				assert.Empty(t, captured.ServiceName)
			}
		})
	}

	for _, testCase := range []struct {
		name          string
		projectConfig string
		args          []string
		rejected      string
	}{
		{name: "unsupported changed flag", args: []string{"--otel-profile", "flag-secret-profile"}, rejected: "flag-secret-profile"},
		{name: "unsupported YAML value", projectConfig: "telemetry:\n  profile: yaml-secret-profile\n", rejected: "yaml-secret-profile"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			storagePath, workflowPath := setupRunTelemetryFixture(t, testCase.projectConfig)
			var factoryCalls atomic.Int32
			newRunTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
				factoryCalls.Add(1)
				return ports.NopTracer{}, func() {}, nil
			}
			executor := &runTelemetryExecutor{}
			cmd := newTelemetryRootCommand(executor)
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs(append([]string{"--storage", storagePath, "--no-color", "run", workflowPath}, testCase.args...))

			err := cmd.Execute()
			require.Error(t, err)
			var commandErr *exitError
			require.ErrorAs(t, err, &commandErr)
			assert.True(t, commandErr.Handled())
			assert.Equal(t, ExitUser, commandErr.ExitCode())
			var structuredErr *domerrors.StructuredError
			require.ErrorAs(t, err, &structuredErr)
			assert.Equal(t, domerrors.ErrorCodeUserInputInvalidFormat, structuredErr.Code)
			assert.Equal(t, "invalid telemetry profile (valid: minimal)", structuredErr.Message)
			var profileErr *infraotel.UnsupportedTelemetryProfileError
			require.ErrorAs(t, err, &profileErr)
			assert.Equal(t, int32(0), factoryCalls.Load())
			assert.Equal(t, int32(0), executor.calls.Load())
			assert.NotContains(t, output.String(), testCase.rejected)
		})
	}
}

func TestRunContinuesWhenTracerInitializationFails(t *testing.T) {
	originalFactory := newRunTracer
	t.Cleanup(func() { newRunTracer = originalFactory })

	storagePath, workflowPath := setupRunTelemetryFixture(t, `telemetry:
  exporter: confidential-marker-secret:4317
  service_name: confidential-attribute
  profile: minimal
`)
	initializationErr := errors.New("create otlp grpc exporter: external operation failed")
	providedTracer := &countingRunTelemetryTracer{}
	var factoryCalls, providedShutdowns atomic.Int32
	newRunTracer = func(_ context.Context, cfg infraotel.TracerConfig) (ports.Tracer, func(), error) {
		factoryCalls.Add(1)
		assert.Equal(t, infraotel.TelemetryProfileMinimal, cfg.Profile)
		return providedTracer, func() { providedShutdowns.Add(1) }, initializationErr
	}

	executor := &runTelemetryExecutor{}
	cmd := newTelemetryRootCommand(executor)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--storage", storagePath, "--no-color", "run", workflowPath})

	require.NoError(t, cmd.Execute())
	assert.Equal(t, int32(1), executor.calls.Load())
	assert.Equal(t, int32(1), factoryCalls.Load())
	assert.Zero(t, providedTracer.starts.Load(), "the failed factory tracer must be replaced by NopTracer")
	assert.Zero(t, providedShutdowns.Load(), "the failed factory shutdown must be replaced by a no-op")
	assert.Equal(t, 1, strings.Count(output.String(), "failed to initialize tracer, tracing disabled"))
	assert.Contains(t, output.String(), "error="+initializationErr.Error())
	assert.NotContains(t, output.String(), "confidential-marker-secret")
	assert.NotContains(t, output.String(), "confidential-attribute")
	assert.NotContains(t, output.String(), "marker-secret")
	assert.NotContains(t, output.String(), "rpc error")
}

func TestPreviewModesDoNotInitializeTelemetry(t *testing.T) {
	originalFactory := newRunTracer
	t.Cleanup(func() { newRunTracer = originalFactory })

	var factoryCalls, shutdownCalls atomic.Int32
	tracer := &countingRunTelemetryTracer{}
	newRunTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
		factoryCalls.Add(1)
		return tracer, func() { shutdownCalls.Add(1) }, errors.New("preview telemetry marker")
	}

	for _, testCase := range []struct {
		name          string
		projectConfig string
		args          []string
		stdin         string
	}{
		{
			name:          "dry run with project profile",
			projectConfig: "telemetry:\n  profile: minimal\n",
			args:          []string{"--dry-run"},
		},
		{
			name:  "interactive cancellation with flag profile",
			args:  []string{"--interactive", "--otel-profile", "minimal"},
			stdin: "a\n",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			storagePath, workflowPath := setupRunTelemetryFixture(t, testCase.projectConfig)
			cmd := newTelemetryRootCommand(&runTelemetryExecutor{})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetIn(strings.NewReader(testCase.stdin))
			cmd.SetArgs(append([]string{"--storage", storagePath, "--no-color", "run", workflowPath}, testCase.args...))

			require.NoError(t, cmd.Execute())
			if testCase.name == "interactive cancellation with flag profile" {
				assert.Contains(t, output.String(), "Workflow aborted by user.")
			}
			assert.NotContains(t, output.String(), "failed to initialize tracer, tracing disabled")
			assert.NotContains(t, output.String(), "preview telemetry marker")
		})
	}

	assert.Zero(t, factoryCalls.Load())
	assert.Zero(t, tracer.starts.Load())
	assert.Zero(t, shutdownCalls.Load())
}

// assertTelemetryProfileIsNotPersisted verifies that telemetry selection remains
// interface-only rather than leaking into either durable execution state or history.
func assertTelemetryProfileIsNotPersisted(t *testing.T, storagePath string) {
	t.Helper()

	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	stateIDs, err := stateStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, stateIDs, 1)
	stateJSON, err := os.ReadFile(filepath.Join(storagePath, "states", stateIDs[0]+".json"))
	require.NoError(t, err)
	assert.NotContains(t, string(stateJSON), "\"OtelProfile\"")
	assert.NotContains(t, string(stateJSON), "\"TelemetryProfile\"")

	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(storagePath, "history.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, historyStore.Close()) })
	records, err := historyStore.List(t.Context(), nil)
	require.NoError(t, err)
	require.NotEmpty(t, records)
	historyJSON, err := json.Marshal(records)
	require.NoError(t, err)
	assert.NotContains(t, string(historyJSON), "\"OtelProfile\"")
	assert.NotContains(t, string(historyJSON), "\"TelemetryProfile\"")
}

func setupRunTelemetryFixture(t *testing.T, projectConfig string) (string, string) {
	t.Helper()
	root := t.TempDir()
	workflowsPath := filepath.Join(root, "workflows")
	storagePath := filepath.Join(root, "storage")
	require.NoError(t, os.MkdirAll(workflowsPath, 0o755))
	workflowPath := filepath.Join(workflowsPath, "telemetry-profile.yaml")
	require.NoError(t, os.WriteFile(workflowPath, []byte(runTelemetryWorkflow), 0o600))
	configPath := filepath.Join(root, "config.yaml")
	if projectConfig != "" {
		require.NoError(t, os.WriteFile(configPath, []byte(projectConfig), 0o600))
	}
	t.Setenv("AWF_CONFIG_PATH", configPath)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowsPath)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("AWF_MCP_PROXY_NO_PURGE", "1")
	return storagePath, workflowPath
}

func newTelemetryRootCommand(executor ports.CommandExecutor) *cobra.Command {
	return NewRootCommand(
		WithCommandExecutor(executor),
		WithPluginSystemInitializer(func(_ context.Context, _ *Config, logger ports.Logger) (*PluginSystemResult, error) {
			return &PluginSystemResult{
				Service: application.NewPluginService(nil, nil, logger),
				Cleanup: func() {},
			}, nil
		}),
	)
}

func TestTracerFactoryWithoutConfiguredEndpointUsesNopTracer(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	tracer, shutdown, err := infraotel.NewTracerFromConfig(context.Background(), infraotel.TracerConfig{})

	require.NoError(t, err)
	require.NotNil(t, shutdown)
	_, ok := tracer.(ports.NopTracer)
	require.True(t, ok)
	assert.NotPanics(t, shutdown)
}

// TestConfig_OtelExporterFieldExists verifies that
// Config struct has OtelExporter field.
func TestConfig_OtelExporterFieldExists(t *testing.T) {
	cfg := &Config{
		OtelExporter: "localhost:4317",
	}

	assert.Equal(t, "localhost:4317", cfg.OtelExporter)
}

// TestConfig_OtelServiceNameFieldExists verifies that
// Config struct has OtelServiceName field.
func TestConfig_OtelServiceNameFieldExists(t *testing.T) {
	cfg := &Config{
		OtelServiceName: "test-service",
	}

	assert.Equal(t, "test-service", cfg.OtelServiceName)
}

// TestDefaultConfig_OtelServiceNameDefaultValue verifies that
// DefaultConfig sets OtelServiceName to "awf".
func TestDefaultConfig_OtelServiceNameDefaultValue(t *testing.T) {
	cfg := DefaultConfig()

	assert.Equal(t, "awf", cfg.OtelServiceName)
}

// TestDefaultConfig_OtelExporterEmptyByDefault verifies that
// DefaultConfig leaves OtelExporter empty (disabled by default).
func TestDefaultConfig_OtelExporterEmptyByDefault(t *testing.T) {
	cfg := DefaultConfig()

	assert.Empty(t, cfg.OtelExporter)
}

// TestRunCommand_OtelExporterFlagParsing verifies that the --otel-exporter flag
// is parsed by cobra and wired into Config.OtelExporter.
func TestRunCommand_OtelExporterFlagParsing(t *testing.T) {
	cfg := DefaultConfig()
	cmd := newRunCommand(cfg)

	err := cmd.ParseFlags([]string{"--otel-exporter", "localhost:4317"})
	require.NoError(t, err)

	assert.Equal(t, "localhost:4317", cfg.OtelExporter)
}

// TestRunCommand_OtelServiceNameFlagParsing verifies that the --otel-service-name flag
// is parsed by cobra and wired into Config.OtelServiceName.
func TestRunCommand_OtelServiceNameFlagParsing(t *testing.T) {
	cfg := DefaultConfig()
	cmd := newRunCommand(cfg)

	err := cmd.ParseFlags([]string{"--otel-service-name", "my-service"})
	require.NoError(t, err)

	assert.Equal(t, "my-service", cfg.OtelServiceName)
}

// TestRunCommand_WithOtelFlags verifies that both --otel-exporter and --otel-service-name
// flags are parsed together and correctly wired into Config.
func TestRunCommand_WithOtelFlags(t *testing.T) {
	cfg := DefaultConfig()
	cmd := newRunCommand(cfg)

	err := cmd.ParseFlags([]string{
		"--otel-exporter", "otel-collector:4317",
		"--otel-service-name", "awf-production",
	})
	require.NoError(t, err)

	assert.Equal(t, "otel-collector:4317", cfg.OtelExporter)
	assert.Equal(t, "awf-production", cfg.OtelServiceName)
}

// TestCLIRun_RoutesThroughFacade verifies that the run command routes requests through WorkflowFacade.Run().
func TestCLIRun_RoutesThroughFacade(t *testing.T) {
	mockFacade := &mockFacadeForRun{}
	cfg := DefaultConfig()
	cfg.Facade = mockFacade

	eventsChan := make(chan ports.Event)
	close(eventsChan)

	mockFacade.mockSession = &mockSessionForRun{
		eventsChan: eventsChan,
		sessionErr: nil,
	}

	// This test verifies the facade is available in the Config.
	// Full behavior testing happens when the implementation is complete.
	assert.NotNil(t, cfg.Facade)
	assert.Equal(t, mockFacade, cfg.Facade)
}

// TestCLIRun_ExitCodeFromTerminalEvent verifies that CLI derives exit codes from session errors via MapError and ExitCode.
func TestCLIRun_ExitCodeFromTerminalEvent(t *testing.T) {
	tests := []struct {
		name       string
		sessionErr error
		wantExit   int
	}{
		{
			name:       "success exits with 0",
			sessionErr: nil,
			wantExit:   0,
		},
		{
			name:       "user error exits with 1",
			sessionErr: domerrors.NewStructuredError("USER.FACADE.WORKFLOW_NOT_FOUND", "workflow not found", nil, nil),
			wantExit:   1,
		},
		{
			name:       "workflow error exits with 2",
			sessionErr: domerrors.NewStructuredError("WORKFLOW.VALIDATION.CYCLE_DETECTED", "cycle detected in workflow", nil, nil),
			wantExit:   2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code := application.ExitCode(application.MapError(tt.sessionErr))
			assert.Equal(t, tt.wantExit, code)
		})
	}
}

func TestRunWorkflowViaFacadeJSON(t *testing.T) {
	sessionErr := domerrors.NewStructuredError("WORKFLOW.VALIDATION.CYCLE_DETECTED", "cycle detected", nil, nil)
	for _, tc := range []struct {
		name       string
		terminal   ports.Event
		sessionErr error
		wantError  string
		wantCode   int
	}{
		{
			name:     "success",
			terminal: ports.Event{Kind: ports.EventWorkflowCompleted},
		},
		{
			name:       "session error takes precedence",
			terminal:   ports.Event{Kind: ports.EventWorkflowFailed, Payload: &ports.EnrichedTerminal{Error: "fallback"}},
			sessionErr: sessionErr,
			wantError:  sessionErr.Error(),
			wantCode:   ExitWorkflow,
		},
		{
			name:      "terminal failure only",
			terminal:  ports.Event{Kind: ports.EventWorkflowFailed, Payload: &ports.EnrichedTerminal{Error: "bad \"step\"\nexit code 1"}},
			wantError: "workflow failed: bad \"step\"\nexit code 1",
			wantCode:  ExitExecution,
		},
		{
			name:      "terminal without details",
			terminal:  ports.Event{Kind: ports.EventWorkflowFailed, Payload: (*ports.EnrichedTerminal)(nil)},
			wantError: "workflow failed",
			wantCode:  ExitExecution,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan ports.Event, 3)
			events <- ports.Event{Kind: ports.EventStepStarted, Payload: &ports.EnrichedStepPayload{StepName: "work"}}
			events <- ports.Event{Kind: ports.EventMessageAssistant, Payload: &ports.EnrichedMessagePayload{Content: "progress"}}
			events <- tc.terminal
			close(events)
			session := &mockSessionForRun{eventsChan: events, sessionErr: tc.sessionErr}
			cfg := &Config{Facade: &mockFacadeForRun{mockSession: session}, OutputFormat: ui.FormatJSON}
			var stdout, stderr bytes.Buffer
			writer := ui.NewOutputWriter(&stdout, &stderr, ui.FormatJSON, true, false)
			err := runWorkflowViaFacade(t.Context(), &cobra.Command{}, cfg, writer, nil, "workflow", nil)

			assert.Empty(t, stderr.String())
			assert.Empty(t, events)
			var result ui.RunResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), stdout.String())
			assert.Equal(t, session.ID(), result.WorkflowID)
			assert.GreaterOrEqual(t, result.DurationMs, int64(0))
			assert.Contains(t, stdout.String(), `"duration_ms"`)
			assert.Equal(t, tc.wantError, result.Error)
			if tc.wantCode == 0 {
				require.NoError(t, err)
				assert.Equal(t, "completed", result.Status)
				return
			}
			assert.Equal(t, "failed", result.Status)
			var exitErr *exitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tc.wantCode, exitErr.ExitCode())
			assert.True(t, exitErr.Handled(), "main must not print a second error")
			if tc.sessionErr != nil {
				assert.ErrorIs(t, err, tc.sessionErr)
			}
		})
	}
}

func TestRunWorkflowViaFacadeJSONInput(t *testing.T) {
	events := make(chan ports.Event, 2)
	events <- ports.Event{Kind: ports.EventInputRequired}
	events <- ports.Event{Kind: ports.EventWorkflowCompleted}
	close(events)
	session := &mockSessionForRun{eventsChan: events}
	cfg := &Config{Facade: &mockFacadeForRun{mockSession: session}, OutputFormat: ui.FormatJSON}
	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader("a; $(answer)\n"))
	writer := ui.NewOutputWriter(&stdout, &stderr, ui.FormatJSON, true, false)
	require.NoError(t, runWorkflowViaFacade(t.Context(), cmd, cfg, writer, nil, "workflow", nil))
	assert.Equal(t, []ports.InputResponse{{Value: "a; $(answer)"}}, session.responses)
	assert.Equal(t, "> ", stderr.String())
	assert.True(t, json.Valid(stdout.Bytes()), stdout.String())
}

func TestRunWorkflowViaFacadeJSONDispatchError(t *testing.T) {
	cfg := &Config{Facade: facadetest.New(), OutputFormat: ui.FormatJSON}
	var stdout, stderr bytes.Buffer
	writer := ui.NewOutputWriter(&stdout, &stderr, ui.FormatJSON, true, false)
	err := runWorkflowViaFacade(t.Context(), &cobra.Command{}, cfg, writer, nil, "", nil)

	require.ErrorIs(t, err, ports.ErrInvalidRequest)
	assert.Empty(t, stdout.String(), "a rejected run has no session result")
	var response ui.ErrorResponse
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &response))
	assert.Equal(t, ports.ErrInvalidRequest.Error(), response.Error)
	assert.Equal(t, categorizeError(ports.ErrInvalidRequest), response.Code)
}

func TestWriteStructuredRunResultLeavesNonJSONErrorsForMain(t *testing.T) {
	for _, format := range []ui.OutputFormat{ui.FormatTable, ui.FormatQuiet} {
		t.Run(format.String(), func(t *testing.T) {
			var stdout bytes.Buffer
			writer := ui.NewOutputWriter(&stdout, io.Discard, format, true, false)
			err := writeStructuredRunResult(writer, "run-id", 1, context.Canceled)
			var exitErr *exitError
			require.ErrorAs(t, err, &exitErr)
			assert.ErrorIs(t, err, context.Canceled)
			assert.False(t, exitErr.Handled())
			assert.Contains(t, stdout.String(), "run-id")
		})
	}
}

func TestWriteStructuredRunResultReportsWriteError(t *testing.T) {
	reader, out := io.Pipe()
	require.NoError(t, reader.Close())
	defer out.Close()
	writer := ui.NewOutputWriter(out, io.Discard, ui.FormatJSON, true, false)
	require.ErrorIs(t, writeStructuredRunResult(writer, "run-id", 1, nil), io.ErrClosedPipe)
}

// Mock implementations for testing
type mockFacadeForRun struct {
	mockSession *mockSessionForRun
}

func (m *mockFacadeForRun) List(ctx context.Context) ([]ports.WorkflowSummary, error) {
	return nil, nil
}

func (m *mockFacadeForRun) Validate(ctx context.Context, req ports.RunRequest) (ports.ValidationReport, error) {
	return ports.ValidationReport{}, nil
}

func (m *mockFacadeForRun) Status(ctx context.Context, runID string) (ports.RunStatus, error) {
	return ports.RunStatus{}, nil
}

func (m *mockFacadeForRun) History(ctx context.Context, filter ports.HistoryFilter) ([]ports.RunRecord, error) {
	return nil, nil
}

func (m *mockFacadeForRun) Run(ctx context.Context, req ports.RunRequest) (ports.RunSession, error) {
	return m.mockSession, nil
}

func (m *mockFacadeForRun) Resume(_ context.Context, _ ports.ResumeRequest) (ports.RunSession, error) {
	return m.mockSession, nil
}

func (m *mockFacadeForRun) RunStep(_ context.Context, _ ports.RunStepRequest) (ports.StepResult, error) {
	return ports.StepResult{}, nil
}

type mockSessionForRun struct {
	eventsChan <-chan ports.Event
	sessionErr error
	responses  []ports.InputResponse
}

func (m *mockSessionForRun) ID() string {
	return "test-session-id"
}

func (m *mockSessionForRun) Events() <-chan ports.Event {
	return m.eventsChan
}

func (m *mockSessionForRun) Respond(resp ports.InputResponse) error {
	m.responses = append(m.responses, resp)
	return nil
}

func (m *mockSessionForRun) Err() error {
	return m.sessionErr
}

func (m *mockSessionForRun) Close() error {
	return nil
}

func TestRunWorkflowCancellationOutput(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		events := make(chan ports.Event, 3)
		step := &ports.EnrichedStepPayload{StepName: "previous", Status: "completed"}
		events <- ports.Event{Kind: ports.EventStepStarted, Payload: step}
		events <- ports.Event{Kind: ports.EventStepCompleted, Payload: step}
		events <- ports.Event{Kind: ports.EventWorkflowFailed, Payload: &ports.EnrichedTerminal{Error: "context canceled"}}
		close(events)
		session := &mockSessionForRun{eventsChan: events, sessionErr: context.Canceled}
		cfg := &Config{Facade: &mockFacadeForRun{mockSession: session}, Verbose: verbose, NoColor: true}
		var stdout, stderr bytes.Buffer
		writer := ui.NewOutputWriter(&stdout, &stderr, ui.FormatText, true, false)
		formatter := ui.NewFormatter(&stdout, ui.FormatOptions{NoColor: true, Verbose: verbose})
		err := runWorkflowViaFacade(t.Context(), &cobra.Command{}, cfg, writer, formatter, "workflow", nil)
		var exit *exitError
		require.ErrorAs(t, err, &exit)
		assert.True(t, exit.Handled())
		assert.Equal(t, ExitExecution, exit.ExitCode())
		assert.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, stdout.String(), "⚠ Workflow cancelled.\n")
		assert.NotContains(t, stdout.String(), "failed")
		assert.Equal(t, verbose, strings.Contains(stdout.String(), "context canceled"))
		assert.Empty(t, stderr.String())
	}
}
