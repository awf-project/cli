//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type executionCapabilityEventRecorder struct {
	mu     sync.Mutex
	events []*pluginmodel.DomainEvent
}

func (r *executionCapabilityEventRecorder) Publish(_ context.Context, event *pluginmodel.DomainEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (*executionCapabilityEventRecorder) Close() error { return nil }

func (r *executionCapabilityEventRecorder) observedStep(runID, stepName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range r.events {
		if event.Type == workflow.EventStepStarted &&
			event.Metadata["workflow_id"] == runID && event.Metadata["step_name"] == stepName {
			return true
		}
	}
	return false
}

type executionCapabilityFixture struct {
	root          string
	storage       string
	packName      string
	workflowName  string
	roleCanary    string
	outputCanary  string
	toolCanary    string
	packCanary    string
	toolMarker    string
	packMarker    string
	releaseMarker string
	agentServer   *httptest.Server
}

func newExecutionCapabilityFixture(t *testing.T, label string, resumable bool) executionCapabilityFixture {
	t.Helper()
	root := t.TempDir()
	fixture := executionCapabilityFixture{
		root:          root,
		storage:       filepath.Join(root, "storage"),
		packName:      label + "-pack",
		workflowName:  label + "-parent",
		roleCanary:    label + "-resolved-role",
		outputCanary:  label + "-role-and-tool-output",
		toolCanary:    label + "-proxied-tool-marker",
		packCanary:    label + "-pack-helper-marker",
		toolMarker:    filepath.Join(root, label+"-tool.marker"),
		packMarker:    filepath.Join(root, label+"-pack.marker"),
		releaseMarker: filepath.Join(root, label+"-release.marker"),
	}

	t.Chdir(root)
	t.Setenv("AWF_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("AWF_AUDIT_LOG", "off")

	rolesDir := filepath.Join(root, "roles", "expert")
	require.NoError(t, os.MkdirAll(rolesDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(rolesDir, "AGENTS.md"), []byte(fixture.roleCanary), 0o600))
	t.Setenv("AWF_ROLES_PATH", filepath.Dir(rolesDir))

	fixture.agentServer = newExecutionCapabilityAgentServer(t, fixture)
	configPath := filepath.Join(root, "project.yaml")
	config := fmt.Sprintf("agents:\n  probe:\n    provider: openai_compatible\n    options:\n      base_url: %q\n      model: capability-probe\n", fixture.agentServer.URL)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	t.Setenv("AWF_CONFIG_PATH", configPath)

	initial := "probe"
	checkpoint := ""
	if resumable {
		initial = "checkpoint"
		checkpoint = fmt.Sprintf("  checkpoint:\n    type: step\n    command: 'test -f %s'\n    on_success: probe\n", interpolation.ShellEscape(fixture.releaseMarker))
	}
	parent := fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
%s  probe:
    type: agent
    provider: probe
    role: expert
    prompt: prove public execution capability wiring
    mcp_proxy:
      enable: true
      intercept_builtins: true
    on_success: child
  child:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
    status: success
`, fixture.workflowName, initial, checkpoint)
	helper := fmt.Sprintf(`name: helper
version: "1.0.0"
states:
  initial: pack_probe
  pack_probe:
    type: step
    command: "printf '%%s\\n' %s > %s"
    on_success: done
  done:
    type: terminal
    status: success
`, interpolation.ShellEscape(fixture.packCanary), interpolation.ShellEscape(fixture.packMarker))
	createPackStructure(t, root, fixture.packName, map[string]string{
		fixture.workflowName: parent,
		"helper":             helper,
	})
	return fixture
}

func newExecutionCapabilityAgentServer(t *testing.T, fixture executionCapabilityFixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer request.Body.Close()
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, "invalid provider request", http.StatusBadRequest)
			return
		}
		messages, err := json.Marshal(payload["messages"])
		if err != nil || !bytes.Contains(messages, []byte(fixture.roleCanary)) {
			http.Error(writer, "resolved role missing", http.StatusUnprocessableEntity)
			return
		}
		tools, err := json.Marshal(payload["tools"])
		if err != nil || !bytes.Contains(tools, []byte(`"name":"Write"`)) {
			http.Error(writer, "proxied Write tool missing", http.StatusUnprocessableEntity)
			return
		}

		writer.Header().Set("Content-Type", "application/json")
		if !bytes.Contains(messages, []byte(`"role":"tool"`)) {
			arguments, marshalErr := json.Marshal(map[string]string{
				"path": fixture.toolMarker, "content": fixture.toolCanary,
			})
			if marshalErr != nil {
				http.Error(writer, "encode tool call", http.StatusInternalServerError)
				return
			}
			response := map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
						"id": "capability-write", "type": "function", "function": map[string]any{"name": "Write", "arguments": string(arguments)},
					}}},
					"finish_reason": "tool_calls", "index": 0,
				}},
				"usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
				"model": "capability-probe",
			}
			if err := json.NewEncoder(writer).Encode(response); err != nil {
				return
			}
			return
		}

		marker, readErr := os.ReadFile(fixture.toolMarker)
		if readErr != nil || string(marker) != fixture.toolCanary {
			http.Error(writer, "proxied Write result missing", http.StatusUnprocessableEntity)
			return
		}
		response := map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": fixture.outputCanary},
				"finish_reason": "stop", "index": 0,
			}},
			"usage": map[string]int{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			"model": "capability-probe",
		}
		_ = json.NewEncoder(writer).Encode(response)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestExecutionCapabilitiesRemainAvailableThroughRootCommands(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		fixture := newExecutionCapabilityFixture(t, "run", false)
		recorder := &executionCapabilityEventRecorder{}
		output, err := executeCapabilityRoot(t, fixture.storage, recorder, "run", fixture.packName+"/"+fixture.workflowName, "--skip-plugins")
		require.NoError(t, err, output)
		state := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		assertExecutionCapabilities(t, fixture, recorder, state, true)
	})

	t.Run("serve", func(t *testing.T) {
		fixture := newExecutionCapabilityFixture(t, "serve", false)
		recorder := &executionCapabilityEventRecorder{}
		baseURL, stop := startCapabilityServe(t, fixture.storage, recorder)
		executionID := postRun(t, baseURL, fixture.packName+"/"+fixture.workflowName)
		require.Equal(t, "completed", waitForTerminalStatus(t, baseURL, executionID))
		stop()

		state, err := store.NewJSONStore(filepath.Join(fixture.storage, "states")).Load(t.Context(), executionID)
		require.NoError(t, err)
		assertExecutionCapabilities(t, fixture, recorder, state, true)
		parentTranscript := readCapabilityTranscript(t, fixture.storage, state.WorkflowID)
		assert.Contains(t, string(parentTranscript), fixture.outputCanary)
	})

	t.Run("resume", func(t *testing.T) {
		fixture := newExecutionCapabilityFixture(t, "resume", true)
		initialRecorder := &executionCapabilityEventRecorder{}
		output, err := executeCapabilityRoot(t, fixture.storage, initialRecorder, "run", fixture.packName+"/"+fixture.workflowName, "--skip-plugins")
		require.Error(t, err, output)
		checkpoint := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		assert.Equal(t, workflow.StatusFailed, checkpoint.Status)
		assert.NoFileExists(t, fixture.toolMarker)
		assert.NoFileExists(t, fixture.packMarker)

		localDir := filepath.Join(fixture.root, "local-workflows")
		require.NoError(t, os.MkdirAll(localDir, 0o700))
		wrongMarker := filepath.Join(fixture.root, "wrong-default-pack.marker")
		wrongHelper := fmt.Sprintf("name: helper\nstates:\n  initial: wrong\n  wrong: {type: step, command: %q, on_success: done}\n  done: {type: terminal}\n",
			"touch "+interpolation.ShellEscape(wrongMarker))
		require.NoError(t, os.WriteFile(filepath.Join(localDir, "helper.yaml"), []byte(wrongHelper), 0o600))
		t.Setenv("AWF_WORKFLOWS_PATH", localDir)
		require.NoError(t, os.WriteFile(fixture.releaseMarker, []byte("release"), 0o600))

		resumeRecorder := &executionCapabilityEventRecorder{}
		output, err = executeCapabilityRoot(t, fixture.storage, resumeRecorder, "resume", checkpoint.WorkflowID)
		require.NoError(t, err, output)
		state, loadErr := store.NewJSONStore(filepath.Join(fixture.storage, "states")).Load(t.Context(), checkpoint.WorkflowID)
		require.NoError(t, loadErr)
		assertExecutionCapabilities(t, fixture, resumeRecorder, state, true)
		assert.NoFileExists(t, wrongMarker)
	})
}

func executeCapabilityRoot(
	t *testing.T,
	storagePath string,
	recorder *executionCapabilityEventRecorder,
	args ...string,
) (string, error) {
	t.Helper()
	cmd := cli.NewRootCommand(cli.WithExecutionSetupOptions(application.WithEventPublisher(recorder)))
	output := new(bytes.Buffer)
	cmd.SetOut(output)
	cmd.SetErr(output)
	rootArgs := []string{"--storage", storagePath, "--no-color"}
	cmd.SetArgs(append(rootArgs, args...))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	return output.String(), err
}

func startCapabilityServe(
	t *testing.T,
	storagePath string,
	recorder *executionCapabilityEventRecorder,
) (string, func()) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	cmd := cli.NewRootCommand(cli.WithExecutionSetupOptions(application.WithEventPublisher(recorder)))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--storage", storagePath, "serve", "--host", "127.0.0.1", "--port", fmt.Sprint(port)})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/docs", http.NoBody)
		if reqErr != nil {
			return false
		}
		resp, requestErr := http.DefaultClient.Do(req)
		if requestErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case serveErr := <-done:
				require.NoError(t, serveErr)
			case <-time.After(5 * time.Second):
				t.Error("serve command did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return baseURL, stop
}

func loadCapabilityParent(t *testing.T, storagePath, workflowName string) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	ids, err := stateStore.List(t.Context())
	require.NoError(t, err)
	for _, id := range ids {
		state, loadErr := stateStore.Load(t.Context(), id)
		require.NoError(t, loadErr)
		if state.WorkflowName == workflowName && state.ParentRunID == "" {
			return state
		}
	}
	t.Fatalf("parent state for %q not found", workflowName)
	return nil
}

func assertExecutionCapabilities(
	t *testing.T,
	fixture executionCapabilityFixture,
	recorder *executionCapabilityEventRecorder,
	state *workflow.ExecutionContext,
	wantChild bool,
) {
	t.Helper()
	require.NotNil(t, state)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, fixture.packName, state.PackName)
	probe, ok := state.GetStepState("probe")
	require.True(t, ok)
	assert.Equal(t, fixture.outputCanary, strings.TrimSpace(probe.Output))
	require.FileExists(t, fixture.toolMarker)
	toolMarker, err := os.ReadFile(fixture.toolMarker)
	require.NoError(t, err)
	assert.Equal(t, fixture.toolCanary, string(toolMarker))
	packMarker, err := os.ReadFile(fixture.packMarker)
	require.NoError(t, err)
	assert.Equal(t, fixture.packCanary+"\n", string(packMarker))
	assert.True(t, recorder.observedStep(state.WorkflowID, "probe"))

	if wantChild {
		parentEvents := decodeCapabilityTranscript(t, readCapabilityTranscript(t, fixture.storage, state.WorkflowID))
		childID := capabilityChildRunID(t, parentEvents)
		childEvents := decodeCapabilityTranscript(t, readCapabilityTranscript(t, fixture.storage, childID))
		assert.NotEqual(t, state.WorkflowID, childID)
		assert.True(t, slicesContainCapabilityChildStep(childEvents, childID, state.WorkflowID, "pack_probe"))
	}
}

func readCapabilityTranscript(t *testing.T, storagePath, runID string) []byte {
	t.Helper()
	transcriptDir := filepath.Join(storagePath, "transcripts")
	directPath := filepath.Join(transcriptDir, runID+".jsonl")
	if data, err := os.ReadFile(directPath); err == nil {
		return data
	}

	paths, err := filepath.Glob(filepath.Join(transcriptDir, "*.jsonl"))
	require.NoError(t, err)
	needle := []byte(`"run_id":"` + runID + `"`)
	var matches [][]byte
	for _, path := range paths {
		data, readErr := os.ReadFile(path) //nolint:gosec // test-owned temporary storage.
		require.NoError(t, readErr)
		if bytes.Contains(data, needle) {
			matches = append(matches, data)
		}
	}
	require.NotEmpty(t, matches, "transcript for run %s not found", runID)
	return bytes.Join(matches, []byte("\n"))
}

func decodeCapabilityTranscript(t *testing.T, data []byte) []transcript.ExchangeEvent {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	events := make([]transcript.ExchangeEvent, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var event transcript.ExchangeEvent
		require.NoError(t, json.Unmarshal(line, &event))
		events = append(events, event)
	}
	return events
}

func capabilityChildRunID(t *testing.T, events []transcript.ExchangeEvent) string {
	t.Helper()
	var started, completed string
	for _, event := range events {
		switch event.Type {
		case transcript.EventTypeStepCallWorkflowStarted:
			started = event.ChildRunID
		case transcript.EventTypeStepCallWorkflowCompleted:
			completed = event.ChildRunID
		}
	}
	require.NotEmpty(t, started)
	require.Equal(t, started, completed)
	return started
}

func slicesContainCapabilityChildStep(events []transcript.ExchangeEvent, childID, parentID, stepName string) bool {
	for _, event := range events {
		if event.RunID == childID && event.ParentRunID == parentID &&
			event.Type == transcript.EventTypeStepCompleted && event.Path == stepName {
			return true
		}
	}
	return false
}
