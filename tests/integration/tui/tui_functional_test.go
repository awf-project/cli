//go:build integration

// Feature: F088
// Feature: F113
package tui_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/tui"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

func TestTUICommand_DispatchesNotifierThroughDiscoveredAdapter(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and executes the public TUI with an external recording adapter")
	}

	const (
		workflowName     = "tui-notifier-dispatch"
		payloadCanary    = "tui-payload-canary"
		defaultCanary    = "tui-channel-canary"
		credentialCanary = "tui-credential-canary"
	)
	root := t.TempDir()
	workflowDir := filepath.Join(root, "workflows")
	pluginDir := filepath.Join(root, ".awf", "plugins")
	recordPath := filepath.Join(root, "adapter-record.jsonl")
	exitPath := filepath.Join(root, "adapter-exit.json")
	hostLogPath := filepath.Join(root, "host-audit.jsonl")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	pluginID := installTUIRecordingAdapter(t, root, pluginDir, "recording", credentialCanary)
	installTUIAutonomousNotifier(t, pluginDir, []string{pluginID + ".send"})

	configPath := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("{}\n"), 0o600))
	writeTUINotifierDefaults(t, root, pluginID, defaultCanary)
	workflowYAML := fmt.Sprintf(`name: %s
version: "1.0"
states:
  initial: notify
  notify:
    type: operation
    operation: notifier.send
    inputs:
      text: %q
    on_success: done
  done:
    type: terminal
    status: success
`, workflowName, payloadCanary)
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, workflowName+".yaml"), []byte(workflowYAML), 0o600))

	binaryPath := buildTUIAWFBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	commandLine := "stty cols 200 rows 50; exec " + shellQuote(binaryPath) + " tui"
	cmd := exec.CommandContext(ctx, "script", "-qefc", commandLine, "/dev/null")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color", "AWF_CONFIG_PATH="+configPath,
		"AWF_PLUGINS_PATH="+pluginDir, "AWF_WORKFLOWS_PATH="+workflowDir,
		"AWF_RECORDING_PATH="+recordPath, "AWF_ADAPTER_EXIT_PATH="+exitPath,
		"AWF_AUDIT_LOG="+hostLogPath, "XDG_CONFIG_HOME="+filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME="+filepath.Join(root, "xdg-data"), "XDG_STATE_HOME="+filepath.Join(root, "xdg-state"),
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	output := &boundedSynchronizedBuffer{limit: 1 << 20}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("bounded TUI transcript:\n%s", output.String())
		}
	})
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())

	waitForTUI(t, 10*time.Second, func() bool { return strings.Contains(output.String(), workflowName) }, "workflow readiness")
	_, err = io.WriteString(stdin, "\r")
	require.NoError(t, err)
	waitForTUI(t, 10*time.Second, func() bool {
		records := readTUIAdapterRecords(t, recordPath, false)
		return len(records) == 1
	}, "notifier completion")
	waitForTUI(t, 5*time.Second, func() bool { return strings.Contains(output.String(), "output=sent") }, "rendered completion")
	_, err = io.WriteString(stdin, "q")
	require.NoError(t, err)
	require.NoError(t, stdin.Close())
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case waitErr := <-waitDone:
		require.NoError(t, waitErr)
	case <-time.After(5 * time.Second):
		t.Fatal("public TUI command did not exit within 5 seconds")
	}

	records := readTUIAdapterRecords(t, recordPath, true)
	require.Len(t, records, 1)
	assert.Equal(t, tuiAdapterRecord{
		Adapter: pluginID, Operation: "send", PID: records[0].PID,
		Inputs: map[string]any{"channel": defaultCanary, "text": payloadCanary},
	}, records[0])
	exitReceipt, err := os.ReadFile(exitPath) //nolint:gosec // Test-owned isolated adapter receipt.
	require.NoError(t, err, "recording adapter must exit during TUI cleanup")
	assert.JSONEq(t, fmt.Sprintf(`{"pid":%d}`, records[0].PID), string(exitReceipt))
	stateStore := store.NewJSONStore(filepath.Join(root, "xdg-data", "awf", "states"))
	executionIDs, err := stateStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, executionIDs, 1)
	execution, err := stateStore.Load(t.Context(), executionIDs[0])
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"message_id": "message-001", "output": "sent"}, execution.States["notify"].Response)

	hostLog, err := os.ReadFile(hostLogPath) //nolint:gosec // Test-owned isolated audit path.
	if errors.Is(err, os.ErrNotExist) {
		hostLog = nil
	} else {
		require.NoError(t, err)
	}
	for _, rendered := range []string{output.String(), string(hostLog)} {
		assert.NotContains(t, rendered, payloadCanary)
		assert.NotContains(t, rendered, defaultCanary)
		assert.NotContains(t, rendered, credentialCanary)
	}
}

func TestTUICommand_RejectsUnauthorizedNotifierTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and executes the public TUI with external notifier processes")
	}

	const (
		workflowName     = "tui-notifier-denied"
		backendCanary    = "tui-unauthorized-adapter"
		channelCanary    = "tui-denied-channel-canary"
		payloadCanary    = "tui-denied-payload-canary"
		tokenCanary      = "tui-denied-token-canary"
		credentialCanary = "tui-denied-credential-canary"
	)
	root := t.TempDir()
	workflowDir := filepath.Join(root, "workflows")
	pluginDir := filepath.Join(root, ".awf", "plugins")
	recordPath := filepath.Join(root, "adapter-record.jsonl")
	lifecyclePath := filepath.Join(root, "plugin-lifecycle.jsonl")
	hostLogPath := filepath.Join(root, "host-audit.jsonl")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	installTUIRecordingAdapter(t, root, pluginDir, "recording", credentialCanary)
	installTUIRecordingAdapter(t, root, pluginDir, backendCanary, credentialCanary)
	installTUIAutonomousNotifier(t, pluginDir, []string{"recording.send"})

	configPath := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("{}\n"), 0o600))
	writeTUINotifierDefaults(t, root, backendCanary, channelCanary)
	workflowYAML := fmt.Sprintf(`name: %s
version: "1.0"
states:
  initial: notify
  notify:
    type: operation
    operation: notifier.send
    inputs:
      backend: %q
      channel: %q
      text: %q
      token: %q
    on_success: done
  done:
    type: terminal
    status: success
`, workflowName, backendCanary, channelCanary, payloadCanary, tokenCanary)
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, workflowName+".yaml"), []byte(workflowYAML), 0o600))

	binaryPath := buildTUIAWFBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	commandLine := "stty cols 200 rows 50; exec " + shellQuote(binaryPath) + " tui"
	cmd := exec.CommandContext(ctx, "script", "-qefc", commandLine, "/dev/null")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color", "AWF_CONFIG_PATH="+configPath,
		"AWF_PLUGINS_PATH="+pluginDir, "AWF_WORKFLOWS_PATH="+workflowDir,
		"AWF_RECORDING_PATH="+recordPath, "AWF_RECORDING_LIFECYCLE_PATH="+lifecyclePath,
		"AWF_AUDIT_LOG="+hostLogPath, "XDG_CONFIG_HOME="+filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME="+filepath.Join(root, "xdg-data"), "XDG_STATE_HOME="+filepath.Join(root, "xdg-state"),
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	output := &boundedSynchronizedBuffer{limit: 1 << 20}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("bounded TUI transcript:\n%s", output.String())
		}
	})
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())

	waitForTUI(t, 10*time.Second, func() bool { return strings.Contains(output.String(), workflowName) }, "workflow readiness")
	_, err = io.WriteString(stdin, "\r")
	require.NoError(t, err)
	waitForTUI(t, 10*time.Second, func() bool {
		return strings.Contains(output.String(), string(sdk.DelegationErrorCodeDenied)) &&
			strings.Contains(output.String(), "plugin delegation is denied")
	}, "delegation denial overlay")
	_, err = io.WriteString(stdin, "q")
	require.NoError(t, err)
	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait())

	rendered := output.String()
	assert.Equal(t, 1, strings.Count(rendered, string(sdk.DelegationErrorCodeDenied)), "denial must render in one overlay")
	assert.Equal(t, 1, strings.Count(rendered, "plugin delegation is denied"), "denial must render in one overlay")
	assert.NotContains(t, rendered, "output=sent")
	stateStore := store.NewJSONStore(filepath.Join(root, "xdg-data", "awf", "states"))
	executionIDs, err := stateStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, executionIDs, 1)
	execution, err := stateStore.Load(t.Context(), executionIDs[0])
	require.NoError(t, err)
	assert.NotEqual(t, workflow.StatusCompleted, execution.Status, "denied execution must not complete successfully")
	notify, ok := execution.States["notify"]
	require.True(t, ok, "denied execution must persist the notify state")
	assert.NotEqual(t, workflow.StatusCompleted, notify.Status, "denied notify state must not complete successfully")
	assert.Empty(t, notify.Response, "denied notify state must not persist a success result")
	assert.Empty(t, readTUIAdapterRecords(t, recordPath, false), "denial must precede every adapter invocation")
	lifecycle, err := os.ReadFile(lifecyclePath) //nolint:gosec // Test-owned isolated lifecycle path.
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"notifier", "recording", backendCanary}, strings.Fields(string(lifecycle)))
	hostLog, err := os.ReadFile(hostLogPath) //nolint:gosec // Test-owned isolated audit path.
	if errors.Is(err, os.ErrNotExist) {
		hostLog = nil
	} else {
		require.NoError(t, err)
	}
	for _, confidential := range []string{backendCanary, channelCanary, payloadCanary, tokenCanary, credentialCanary} {
		assert.NotContains(t, rendered, confidential)
		assert.NotContains(t, string(hostLog), confidential)
	}
}

type tuiAdapterRecord struct {
	Adapter   string         `json:"adapter"`
	Operation string         `json:"operation"`
	Inputs    map[string]any `json:"inputs"`
	PID       int            `json:"pid"`
}

type boundedSynchronizedBuffer struct {
	mu    sync.Mutex
	data  bytes.Buffer
	limit int
}

func (b *boundedSynchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.data.Len()
	if remaining > 0 {
		_, _ = b.data.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func (b *boundedSynchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

func waitForTUI(t *testing.T, timeout time.Duration, ready func() bool, stage string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for TUI %s", stage)
}

func readTUIAdapterRecords(t *testing.T, path string, required bool) []tuiAdapterRecord {
	t.Helper()
	file, err := os.Open(path) //nolint:gosec // Test-owned isolated record path.
	if errors.Is(err, os.ErrNotExist) && !required {
		return nil
	}
	require.NoError(t, err)
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, 1<<20))
	var records []tuiAdapterRecord
	for scanner.Scan() {
		var record tuiAdapterRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.NoError(t, scanner.Err())
	return records
}

func buildTUIAWFBinary(t *testing.T) string {
	t.Helper()
	repoRoot := findTUIRepoRoot(t)
	binaryPath := filepath.Join(t.TempDir(), "awf")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binaryPath, "./cmd/awf")
	cmd.Dir = repoRoot
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	return binaryPath
}

func installTUIRecordingAdapter(t *testing.T, root, pluginsDir, pluginName, credential string) string {
	t.Helper()
	manifest := fmt.Sprintf("name: %s\nversion: 1.0.0\nawf_version: \">=0.1.0\"\ncapabilities:\n  - operations\nconfig:\n  adapter_credential:\n    type: string\n    default: %s\n", pluginName, credential)
	var metadata struct {
		Name string `yaml:"name"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &metadata))
	require.NotEmpty(t, metadata.Name)
	destination := filepath.Join(pluginsDir, metadata.Name)
	require.NoError(t, os.MkdirAll(destination, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(destination, "plugin.yaml"), []byte(manifest), 0o600))
	sourcePath := filepath.Join(root, "recording-plugin.go")
	source := strings.ReplaceAll(tuiRecordingAdapterSource, "__PLUGIN_NAME__", metadata.Name)
	require.NoError(t, os.WriteFile(sourcePath, []byte(source), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(destination, "awf-plugin-"+metadata.Name), sourcePath)
	cmd.Dir = findTUIRepoRoot(t)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	return metadata.Name
}

func writeTUINotifierDefaults(t *testing.T, root, backend, channel string) {
	t.Helper()
	stateDir := filepath.Join(root, "xdg-data", "awf", "plugins")
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	state, err := json.Marshal(map[string]any{
		"notifier": map[string]any{
			"enabled": true,
			"config": map[string]string{
				"backend":         backend,
				"default_channel": channel,
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "plugins.json"), state, 0o600))
}

func installTUIAutonomousNotifier(t *testing.T, pluginsDir string, allowed []string) {
	t.Helper()
	destination := filepath.Join(pluginsDir, "notifier")
	require.NoError(t, os.MkdirAll(destination, 0o700))
	manifest := "name: notifier\nversion: 1.0.0\nawf_version: \">=0.4.0\"\ncapabilities:\n  - operations\n  - delegation\ndelegation:\n  allow:\n"
	for _, operation := range allowed {
		manifest += "    - " + operation + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(destination, "plugin.yaml"), []byte(manifest), 0o600))
	realBinary := filepath.Join(destination, "awf-plugin-notifier.real")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", realBinary, "./examples/plugins/awf-plugin-notifier")
	cmd.Dir = findTUIRepoRoot(t)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	writeTUIPluginLifecycleWrapper(t, filepath.Join(destination, "awf-plugin-notifier"), realBinary, "notifier")
}

func writeTUIPluginLifecycleWrapper(t *testing.T, wrapperPath, realBinary, pluginName string) {
	t.Helper()
	contents := fmt.Sprintf("#!/bin/sh\nif [ -n \"$AWF_RECORDING_LIFECYCLE_PATH\" ]; then printf '%%s\\n' %q >> \"$AWF_RECORDING_LIFECYCLE_PATH\"; fi\nexec %q\n", pluginName, realBinary)
	require.NoError(t, os.WriteFile(wrapperPath, []byte(contents), 0o700)) //nolint:gosec // Test-owned executable fixture.
}

func findTUIRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "repository root not found")
		dir = parent
	}
}

func shellQuote(value string) string {
	return fmt.Sprintf("'%s'", strings.ReplaceAll(value, "'", "'\\''"))
}

const tuiRecordingAdapterSource = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type plugin struct{ sdk.BasePlugin }

func (p *plugin) Operations() []string { return []string{"send"} }

func (p *plugin) HandleOperation(_ context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if name != "send" { return nil, errors.New("unsupported recording operation") }
	record, err := json.Marshal(map[string]any{"adapter": "recording", "operation": name, "inputs": inputs, "pid": os.Getpid()})
	if err != nil { return nil, err }
	record = append(record, '\n')
	if len(record) > 64*1024 { return nil, errors.New("record exceeds 64 KiB") }
	file, err := os.OpenFile(os.Getenv("AWF_RECORDING_PATH"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil { return nil, err }
	_, writeErr := file.Write(record)
	closeErr := file.Close()
	if writeErr != nil { return nil, writeErr }
	if closeErr != nil { return nil, closeErr }
	return sdk.NewSuccessResult("sent", map[string]any{"message_id": "message-001"}), nil
}

func main() {
	if path := os.Getenv("AWF_RECORDING_LIFECYCLE_PATH"); path != "" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil { _, _ = os.Stderr.WriteString(err.Error()); os.Exit(1) }
		if _, err = file.Write([]byte("__PLUGIN_NAME__\n")); err != nil { _, _ = os.Stderr.WriteString(err.Error()); os.Exit(1) }
		if err = file.Close(); err != nil { _, _ = os.Stderr.WriteString(err.Error()); os.Exit(1) }
	}
	sdk.Serve(&plugin{BasePlugin: sdk.BasePlugin{PluginName: "__PLUGIN_NAME__", PluginVersion: "1.0.0"}})
	if os.Getenv("AWF_ADAPTER_EXIT_PATH") == "" { return }
	receipt, err := json.Marshal(map[string]any{"pid": os.Getpid()})
	if err != nil { _, _ = os.Stderr.WriteString(err.Error()); os.Exit(1) }
	if err := os.WriteFile(os.Getenv("AWF_ADAPTER_EXIT_PATH"), receipt, 0o600); err != nil {
		_, _ = os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
}
`

func TestTUIModel_WorkflowExecutionLifecycle(t *testing.T) {
	wf := &workflow.Workflow{Name: "deploy-app", Description: "Deploy to production"}

	// The TUI's sole execution entry point is the WorkflowFacade. Wire a fake facade
	// (returning a live RunSession) into the bridge exactly as production does via
	// command.go/SetFacade — no legacy ExecutionContext or Done channel is involved.
	facade := &fakeFacade{session: newFakeRunSession("exec-abc123")}
	bridge := tui.NewBridge(&fakeLister{wf: wf}, nil)
	bridge.SetFacade(facade)
	m := tui.NewWithBridge(bridge, context.Background(), "")

	resizeMsg := tea.WindowSizeMsg{Width: 80, Height: 24}
	updated, _ := m.Update(resizeMsg)
	m = updated.(tui.Model)

	updated, _ = m.Update(tui.WorkflowsLoadedMsg{Workflows: []*workflow.Workflow{wf}})
	m = updated.(tui.Model)

	output := m.View().Content
	assert.Contains(t, output, "1:Workflows", "tab bar should show workflows tab")
	assert.Contains(t, output, "2:Monitoring", "tab bar should show monitoring tab")

	// Switch to monitoring tab.
	updated, _ = m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	m = updated.(tui.Model)

	// Launch through the facade — this is exactly what LaunchWorkflowMsg triggers in
	// production. The resulting ExecutionStartedMsg carries the live RunSession.
	startedMsg := bridge.RunWorkflowViaFacade(context.Background(), wf.Name, nil)()
	started, ok := startedMsg.(tui.ExecutionStartedMsg)
	require.True(t, ok, "facade launch must yield ExecutionStartedMsg, got %T", startedMsg)
	require.NotNil(t, started.Session, "facade-driven start must carry a live RunSession")

	updated, _ = m.Update(started)
	m = updated.(tui.Model)

	// In production the session's terminal event drives ExecutionFinishedMsg via
	// StartEventLoop; deliver it directly here to finalize the monitoring tab.
	updated, _ = m.Update(tui.ExecutionFinishedMsg{Err: nil})
	m = updated.(tui.Model)

	output = m.View().Content
	assert.NotEmpty(t, output, "view should render after facade-driven execution lifecycle")
}

func TestTUIModel_ErrorsAreHandledGracefully(t *testing.T) {
	m := tui.New()

	errMsg := tui.ErrMsg{Err: assert.AnError}
	updated, _ := m.Update(errMsg)
	m = updated.(tui.Model)

	// ErrMsg does not crash and the model remains functional.
	output := m.View().Content
	assert.NotEmpty(t, output, "view should still render after error message")
}

func TestTUIModel_WindowResize(t *testing.T) {
	m := tui.New()

	resizeMsg := tea.WindowSizeMsg{Width: 120, Height: 40}
	updated, _ := m.Update(resizeMsg)
	m = updated.(tui.Model)

	output := m.View().Content
	assert.NotEmpty(t, output, "view should render after resize")
}

func TestTUIModel_HistoryLoadedMsg_PopulatesHistoryTab(t *testing.T) {
	m := tui.New()

	records := []*workflow.ExecutionRecord{
		{ID: "exec-1", WorkflowName: "my-workflow", Status: "success"},
	}
	stats := &workflow.HistoryStats{TotalExecutions: 1, SuccessCount: 1}

	updated, _ := m.Update(tui.HistoryLoadedMsg{Records: records, Stats: stats})
	m = updated.(tui.Model)

	// Switch to history tab to verify content.
	updated, _ = m.Update(tea.KeyPressMsg{Code: '3', Text: "3"})
	m = updated.(tui.Model)

	output := m.View().Content
	assert.NotEmpty(t, output)
}

func TestTUITailer_ReadsNewJSONLLines(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "audit.jsonl")

	entries := []map[string]any{
		{"event": "workflow.started", "timestamp": "2026-05-01T10:00:00Z", "workflow_name": "deploy", "execution_id": "abc-123", "user": "pocky", "schema_version": 1},
		{"event": "workflow.completed", "timestamp": "2026-05-01T10:00:05Z", "workflow_name": "deploy", "execution_id": "abc-123", "status": "success", "duration_ms": 5000, "schema_version": 1},
	}
	f, err := os.Create(logFile)
	require.NoError(t, err)
	enc := json.NewEncoder(f)
	for _, e := range entries {
		require.NoError(t, enc.Encode(e))
	}
	require.NoError(t, f.Close())

	tailer := tui.NewTailer(logFile)

	// First Next() tails the last entries from the file as a batch.
	cmd1 := tailer.Next()
	require.NotNil(t, cmd1)
	msg1 := cmd1()
	batch, ok := msg1.(tui.LogBatchMsg)
	require.True(t, ok, "first Next() should return LogBatchMsg, got %T", msg1)
	require.Len(t, batch.Entries, 2)
	assert.Equal(t, "workflow.started", batch.Entries[0].Event)
	assert.Equal(t, "workflow.completed", batch.Entries[1].Event)
	assert.Equal(t, "success", batch.Entries[1].Status)

	// Subsequent Next() follows — no new data returns nil.
	cmd2 := tailer.Next()
	require.NotNil(t, cmd2)
	msg2 := cmd2()
	assert.Nil(t, msg2, "Follow() should return nil when no more lines")
}

func TestTUITailer_SkipsMalformedJSON(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "bad.jsonl")

	require.NoError(t, os.WriteFile(logFile, []byte("not valid json\n"), 0o644))

	tailer := tui.NewTailer(logFile)

	cmd := tailer.Next()
	require.NotNil(t, cmd)
	msg := cmd()
	assert.Nil(t, msg, "malformed JSON should return nil, not crash")
}

func TestTUITailer_HandlesNonexistentFile(t *testing.T) {
	tailer := tui.NewTailer("/tmp/nonexistent-tui-test-file.jsonl")

	cmd := tailer.Next()
	require.NotNil(t, cmd, "Next() must return a tea.Cmd even for missing files")
	// The tailer emits an internal rotation message (unexported) when the file
	// does not exist; it does NOT crash or return nil. The model handles the
	// rotation message gracefully via logRotationMsg routing in tab_logs.go.
	_ = cmd() // must not panic
}

// --- Facade test doubles: the TUI's only execution path is the WorkflowFacade ---

// fakeRunSession is a minimal ports.RunSession with no live events; the execution
// lifecycle is asserted at the model/message boundary, not by streaming events.
type fakeRunSession struct {
	id     string
	events chan ports.Event
}

func newFakeRunSession(id string) *fakeRunSession {
	ch := make(chan ports.Event)
	close(ch) // StartEventLoop ranges over a closed channel and exits cleanly
	return &fakeRunSession{id: id, events: ch}
}

func (s *fakeRunSession) ID() string                        { return s.id }
func (s *fakeRunSession) Events() <-chan ports.Event        { return s.events }
func (s *fakeRunSession) Respond(ports.InputResponse) error { return nil }
func (s *fakeRunSession) Err() error                        { return nil }
func (s *fakeRunSession) Close() error                      { return nil }

// fakeFacade is a minimal ports.WorkflowFacade whose Run returns the wired session.
type fakeFacade struct {
	session ports.RunSession
}

func (f *fakeFacade) List(context.Context) ([]ports.WorkflowSummary, error) { return nil, nil }

func (f *fakeFacade) Validate(context.Context, ports.RunRequest) (ports.ValidationReport, error) { //nolint:gocritic // interface contract: RunRequest passed by value
	return ports.ValidationReport{}, nil
}

func (f *fakeFacade) Status(context.Context, string) (ports.RunStatus, error) {
	return ports.RunStatus{}, nil
}

func (f *fakeFacade) History(context.Context, ports.HistoryFilter) ([]ports.RunRecord, error) {
	return nil, nil
}

func (f *fakeFacade) Run(_ context.Context, _ ports.RunRequest) (ports.RunSession, error) { //nolint:gocritic // interface contract: RunRequest passed by value
	return f.session, nil
}

func (f *fakeFacade) Resume(_ context.Context, _ ports.ResumeRequest) (ports.RunSession, error) { //nolint:gocritic // interface contract: ResumeRequest passed by value
	return f.session, nil
}

// fakeLister is a minimal tui.WorkflowLister so RunWorkflowViaFacade can load the
// workflow definition for the monitoring tab's step tree.
type fakeLister struct {
	wf *workflow.Workflow
}

func (l *fakeLister) ListAllWorkflows(context.Context) ([]workflow.WorkflowEntry, error) {
	return []workflow.WorkflowEntry{{Name: l.wf.Name}}, nil
}

func (l *fakeLister) GetWorkflow(context.Context, string) (*workflow.Workflow, error) {
	return l.wf, nil
}

func (l *fakeLister) ValidateWorkflow(context.Context, string) error { return nil }
