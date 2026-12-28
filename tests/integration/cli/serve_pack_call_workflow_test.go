//go:build integration

package cli_test

// Issue #464: a pack workflow that calls another pack workflow must run through the HTTP API.
// The CLI builds a per-run execution service with the pack context; `awf serve` shares one
// service, so the pack loader is wired once and the pack name travels with each run.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const helperWorkflow = `name: helper
version: "1.0.0"
states:
  initial: s
  s:
    type: step
    command: echo HELPER_RAN
    on_success: done
  done:
    type: terminal
`

func TestServePackWorkflowCallWorkflow(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, ".awf", "workflow-packs", "demo")
	workflowsDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	manifest := "name: demo\nversion: \"1.0.0\"\nworkflows:\n  - main\n  - main-ns\n  - helper\n"
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(manifest), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "helper.yaml"), []byte(helperWorkflow), 0o644))

	// Bare call: "helper" must resolve inside pack "demo".
	bareCall := `name: main
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main.yaml"), []byte(bareCall), 0o644))

	// Namespaced call: "demo/helper" goes through the pack loader.
	namespacedCall := `name: main-ns
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: demo/helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main-ns.yaml"), []byte(namespacedCall), 0o644))

	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))

	baseURL := startServeForTest(t)

	for _, name := range []string{"main", "main-ns"} {
		t.Run(name, func(t *testing.T) {
			execID := postRun(t, baseURL, "demo/"+name)
			status := waitForTerminalStatus(t, baseURL, execID)
			require.Equal(t, "completed", status, "execution %s must complete", execID)
		})
	}
}

func TestServePackQualifiedCallUsesTargetPack(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	marker := filepath.Join(root, "marker")
	t.Setenv("MARKER_FILE", marker)

	const call = `name: %s
version: "1.0.0"
states:
  initial: call
  call: {type: call_workflow, workflow: %s, on_success: done}
  done: {type: terminal}
`
	const identify = `name: %s
version: "1.0.0"
states:
  initial: identify
  identify:
    type: step
    command: 'echo %s >> "$MARKER_FILE"'
    on_success: done
  done: {type: terminal}
`
	createPackStructure(t, root, "source", map[string]string{
		"main":   fmt.Sprintf(call, "main", "target/helper"),
		"helper": fmt.Sprintf(identify, "helper", "SOURCE_HELPER"),
		"leaf":   fmt.Sprintf(identify, "leaf", "SOURCE_LEAF"),
	})
	createPackStructure(t, root, "target", map[string]string{
		"helper": fmt.Sprintf(call, "helper", "leaf"),
		"leaf":   fmt.Sprintf(identify, "leaf", "TARGET_LEAF"),
	})

	baseURL := startServeForTest(t)
	execID := postRun(t, baseURL, "source/main")
	require.Equal(t, "completed", waitForTerminalStatus(t, baseURL, execID))
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "TARGET_LEAF\n", string(data))
}

// TestServePackDuplicateInstallationsStayInParent covers two installations of a
// pack with the same name. Only the data installation declares main; both declare
// helper with a different marker. A run of split/main must load main from the data
// installation and resolve its bare helper call in that same copy, never mixing in
// the config installation.
func TestServePackDuplicateInstallationsStayInParent(t *testing.T) {
	root := t.TempDir()
	markerFile := filepath.Join(root, "markers.txt")

	writeSplitPack(t, filepath.Join(root, "xdg-config", "awf", "workflow-packs"), "CONFIG_HELPER", "helper")
	writeSplitPack(t, filepath.Join(root, "xdg-data", "awf", "workflow-packs"), "DATA_HELPER", "main", "helper")

	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("MARKER_FILE", markerFile)

	baseURL := startServeForTest(t)
	execID := postRun(t, baseURL, "split/main")
	require.Equal(t, "completed", waitForTerminalStatus(t, baseURL, execID))

	data, err := os.ReadFile(markerFile)
	require.NoError(t, err)
	require.Contains(t, string(data), "DATA_HELPER", "main and its bare helper must both come from the data installation")
	require.NotContains(t, string(data), "CONFIG_HELPER", "the config installation must not be mixed in")
}

type overlappingPackRun struct {
	packName       string
	workflowName   string
	prompt         string
	reply          string
	startedLabel   string
	packCanary     string
	outputCanary   string
	secretCanary   string
	helperStep     string
	startedMarker  string
	releaseMarker  string
	packMarker     string
	executionID    string
	terminalStatus string
	baseURL        string
	responses      overlapResponses
}

type overlapCanary struct {
	label string
	value string
}

// Capture each raw body before the conversation helpers redact diagnostics.
// Each run has its own proxy so concurrent SSE and status traffic stay attributable.
type overlapResponses struct {
	mu     sync.Mutex
	bodies []*synchronizedBuffer
}

const overlapBodyLimit = 64 * 1024

func (r *overlapResponses) capture(t *testing.T, baseURL string) string {
	t.Helper()
	target, err := url.Parse(baseURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		body := &synchronizedBuffer{}
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.mu.Unlock()
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(io.LimitReader(resp.Body, overlapBodyLimit+1), body), resp.Body}
		return nil
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	return server.URL
}

func (r *overlapResponses) assertSafe(t *testing.T, forbidden []overlapCanary) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.bodies)
	for _, body := range r.bodies {
		data := body.String()
		require.LessOrEqual(t, len(data), overlapBodyLimit, "response evidence exceeded limit")
		assertOverlapCanariesAbsent(t, "HTTP or SSE response", []byte(data), forbidden)
	}
}

func TestServeOverlappingRunsKeepPackAndTranscriptStateIsolated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures require /bin/sh")
	}

	root := t.TempDir()
	xdgData := filepath.Join(root, "xdg-data")
	storagePath := filepath.Join(xdgData, "awf")
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("AWF_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("AWF_CONFIG_PATH", "")
	t.Setenv("AWF_AUDIT_LOG", "off")

	runs := []*overlappingPackRun{
		{
			packName: "overlap-alpha", workflowName: "parent-alpha",
			prompt: "session-one-prompt", reply: "continue-one",
			startedLabel: "ALPHA_STARTED", packCanary: "ALPHA_PACK_RESULT",
			outputCanary: "ALPHA_TRANSCRIPT_OUTPUT", secretCanary: "SECRET_ALPHA_INPUT",
			helperStep: "helper_alpha",
		},
		{
			packName: "overlap-beta", workflowName: "parent-beta",
			prompt: "session-two-prompt", reply: "continue-two",
			startedLabel: "BETA_STARTED", packCanary: "BETA_PACK_RESULT",
			outputCanary: "BETA_TRANSCRIPT_OUTPUT", secretCanary: "SECRET_BETA_INPUT",
			helperStep: "helper_beta",
		},
	}
	for _, run := range runs {
		run.startedMarker = filepath.Join(root, run.packName+".started")
		run.releaseMarker = filepath.Join(root, run.packName+".release")
		run.packMarker = filepath.Join(root, run.packName+".pack")
		writeOverlappingPack(t, root, run)
	}

	invocationDir := t.TempDir()
	installOpenCodeConversationFixture(t, invocationDir)
	testCtx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	confidentialValues := overlapDiagnosticValues(runs, nil)
	output := &synchronizedBuffer{}
	baseURL := startServeWithOutput(t, output)

	for _, run := range runs {
		run.baseURL = run.responses.capture(t, baseURL)
		run.executionID = postOverlappingPackRun(t, testCtx, run, confidentialValues)
	}
	require.NotEqual(t, runs[0].executionID, runs[1].executionID)
	confidentialValues = overlapDiagnosticValues(runs, nil)
	streams := releaseOverlappingRuns(t, testCtx, runs, confidentialValues)
	for _, stream := range streams {
		defer stream.response.Body.Close()
	}
	exerciseOverlappingConversations(t, testCtx, runs, streams, invocationDir, confidentialValues)
	assertOverlapIsolation(t, testCtx, runs, storagePath, output)
	t.Logf("overlap evidence: execution_ids=%s,%s marker_labels=%s,%s terminal_statuses=%s,%s transcript_basenames=%s,%s",
		runs[0].executionID, runs[1].executionID,
		runs[0].startedLabel, runs[1].startedLabel,
		runs[0].terminalStatus, runs[1].terminalStatus,
		filepath.Base(runs[0].executionID+".jsonl"), filepath.Base(runs[1].executionID+".jsonl"))
}

func releaseOverlappingRuns(t *testing.T, testCtx context.Context, runs []*overlappingPackRun, confidentialValues []string) []*conversationSSEStream {
	t.Helper()
	require.Eventually(t, func() bool {
		return fileContains(runs[0].startedMarker, runs[0].startedLabel) &&
			fileContains(runs[1].startedMarker, runs[1].startedLabel)
	}, 10*time.Second, 20*time.Millisecond, "both runs must reach the marker barrier")
	for _, run := range runs {
		assert.NoFileExists(t, run.releaseMarker)
	}

	streams := []*conversationSSEStream{
		openConversationSSE(t, testCtx, runs[0].baseURL, runs[0].executionID, confidentialValues),
		openConversationSSE(t, testCtx, runs[1].baseURL, runs[1].executionID, confidentialValues),
	}

	for _, run := range runs {
		require.NoError(t, os.WriteFile(run.releaseMarker, []byte("release"), 0o600))
	}
	return streams
}

func exerciseOverlappingConversations(t *testing.T, testCtx context.Context, runs []*overlappingPackRun, streams []*conversationSSEStream, invocationDir string, confidentialValues []string) {
	t.Helper()
	waitForConversationEvent(t, testCtx, streams[0], "input.required")
	waitForConversationEvent(t, testCtx, streams[1], "input.required")

	postConversationResponse(t, testCtx, runs[0].baseURL, streams[0], runs[0].reply, confidentialValues)
	waitForConversationEvent(t, testCtx, streams[0], "input.required")
	require.Equal(t, "running", getExecutionStatus(t, testCtx, runs[1].baseURL, streams[1], confidentialValues))
	invocations := readOpenCodeInvocations(t, invocationDir)
	require.Equal(t, 1, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_one", "--", runs[0].reply}))
	require.Zero(t, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_two", "--", runs[0].reply}))
	require.Zero(t, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_two", "--", runs[1].reply}))

	postConversationResponse(t, testCtx, runs[1].baseURL, streams[1], runs[1].reply, confidentialValues)
	waitForConversationEvent(t, testCtx, streams[1], "input.required")
	postConversationResponse(t, testCtx, runs[0].baseURL, streams[0], "", confidentialValues)
	postConversationResponse(t, testCtx, runs[1].baseURL, streams[1], "", confidentialValues)
	waitForConversationTerminal(t, testCtx, streams[0])
	waitForConversationTerminal(t, testCtx, streams[1])

	for i, run := range runs {
		run.terminalStatus = waitForTerminalStatus(t, run.baseURL, run.executionID)
		require.Equal(t, "completed", run.terminalStatus)
		require.Equal(t, "completed", getExecutionStatus(t, testCtx, runs[i].baseURL, streams[i], confidentialValues))
	}
	invocations = readOpenCodeInvocations(t, invocationDir)
	require.Equal(t, 1, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_one", "--", runs[0].reply}))
	require.Equal(t, 1, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_two", "--", runs[1].reply}))
	require.Zero(t, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_two", "--", runs[0].reply}))
	require.Zero(t, countInvocation(invocations, []string{"run", "--format", "json", "-s", "ses_one", "--", runs[1].reply}))
}

func assertOverlapIsolation(t *testing.T, testCtx context.Context, runs []*overlappingPackRun, storagePath string, output *synchronizedBuffer) {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	parentTranscripts := make([][]byte, len(runs))
	childTranscripts := make([][]byte, len(runs))
	parentStates := make([][]byte, len(runs))
	childStates := make([][]byte, len(runs))
	childIDs := make([]string, len(runs))
	for i, run := range runs {
		state, err := stateStore.Load(testCtx, run.executionID)
		require.NoError(t, err)
		assert.Equal(t, workflow.StatusCompleted, state.Status)
		assert.Equal(t, run.packName, state.PackName)
		stateJSON, err := json.Marshal(state)
		require.NoError(t, err)
		parentStates[i] = stateJSON
		assert.Contains(t, string(stateJSON), run.prompt)
		assert.Contains(t, string(stateJSON), run.reply)

		started, err := os.ReadFile(run.startedMarker)
		require.NoError(t, err)
		assert.Equal(t, run.startedLabel+"\n", string(started))
		packResult, err := os.ReadFile(run.packMarker)
		require.NoError(t, err)
		assert.Equal(t, run.packCanary+"\n", string(packResult))

		parentTranscripts[i] = readCapabilityTranscript(t, storagePath, run.executionID)
		assert.Contains(t, string(parentTranscripts[i]), run.prompt)
		assert.Contains(t, string(parentTranscripts[i]), run.reply)
		childIDs[i] = capabilityChildRunID(t, decodeCapabilityTranscript(t, parentTranscripts[i]))
		childTranscripts[i] = readCapabilityTranscript(t, storagePath, childIDs[i])
		childEvents := decodeCapabilityTranscript(t, childTranscripts[i])
		assert.True(t, slicesContainCapabilityChildStep(childEvents, childIDs[i], run.executionID, run.helperStep))
		childState, err := stateStore.Load(testCtx, childIDs[i])
		require.NoError(t, err)
		assert.Equal(t, run.executionID, childState.ParentRunID)
		helperState, ok := childState.GetStepState(run.helperStep)
		require.True(t, ok)
		assert.Equal(t, run.outputCanary, strings.TrimSpace(helperState.Output))
		childStates[i], err = json.Marshal(childState)
		require.NoError(t, err)
		require.NotEqual(t, run.executionID, childIDs[i])
		for _, parent := range runs {
			require.NotEqual(t, parent.executionID, childIDs[i])
		}
	}
	require.NotEqual(t, childIDs[0], childIDs[1])

	for i, run := range runs {
		peer := runs[1-i]
		peerCanaries := overlapCanariesForRuns([]*overlappingPackRun{peer}, []string{childIDs[1-i]})
		assertOverlapCanariesAbsent(t, "parent state", parentStates[i], peerCanaries)
		assertOverlapCanariesAbsent(t, "parent transcript", parentTranscripts[i], peerCanaries)
		assertOverlapCanariesAbsent(t, "child transcript", childTranscripts[i], peerCanaries)
		assertOverlapCanariesAbsent(t, "child state", childStates[i], peerCanaries)

		ownSecret := []overlapCanary{{label: "secret input", value: run.secretCanary}}
		assertOverlapCanariesAbsent(t, "parent transcript", parentTranscripts[i], ownSecret)
		assertOverlapCanariesAbsent(t, "child transcript", childTranscripts[i], ownSecret)
		assertOverlapCanariesAbsent(t, "child state", childStates[i], ownSecret)
	}
	for i, run := range runs {
		peer := runs[1-i]
		forbidden := overlapForbiddenResponseCanaries(run, peer, childIDs[1-i])
		run.responses.assertSafe(t, forbidden)
	}
	for _, confidential := range overlapDiagnosticValues(runs, childIDs) {
		assertOverlapCanariesAbsent(t, "captured command output", []byte(output.String()), []overlapCanary{{label: "confidential value", value: confidential}})
	}
}

func writeOverlappingPack(t *testing.T, root string, run *overlappingPackRun) {
	t.Helper()
	barrierCommand := fmt.Sprintf("printf '%%s\\n' %s > %s; while [ ! -f %s ]; do sleep 0.02; done",
		interpolation.ShellEscape(run.startedLabel), interpolation.ShellEscape(run.startedMarker), interpolation.ShellEscape(run.releaseMarker))
	parent := fmt.Sprintf(`name: %s
version: "1.0.0"
inputs:
  - name: secret
    type: string
    required: false
states:
  initial: barrier
  barrier:
    type: step
    command: %q
    on_success: child
  child:
    type: call_workflow
    workflow: helper
    on_success: converse
  converse:
    type: agent
    mode: conversation
    provider: opencode
    prompt: %s
    timeout: 15
    conversation: {}
    on_success: done
  done:
    type: terminal
    status: success
`, run.workflowName, barrierCommand, run.prompt)
	helperCommand := fmt.Sprintf("printf '%%s\\n' %s > %s; printf '%%s\\n' %s",
		interpolation.ShellEscape(run.packCanary), interpolation.ShellEscape(run.packMarker), interpolation.ShellEscape(run.outputCanary))
	helper := fmt.Sprintf(`name: helper
version: "1.0.0"
states:
  initial: %s
  %s:
    type: step
    command: %q
    on_success: done
  done:
    type: terminal
    status: success
`, run.helperStep, run.helperStep, helperCommand)
	createPackStructure(t, root, run.packName, map[string]string{run.workflowName: parent, "helper": helper})
}

func postOverlappingPackRun(t *testing.T, ctx context.Context, run *overlappingPackRun, confidentialValues []string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"inputs": map[string]any{"secret": run.secretCanary}})
	require.NoError(t, err)
	route := fmt.Sprintf("%s/api/workflows/%s/%s/run", run.baseURL, run.packName, run.workflowName)
	status, body := doConversationRequest(t, ctx, http.MethodPost, route, payload, confidentialValues)
	if status != http.StatusAccepted {
		failConversationHTTP(t, run.workflowName, route, status, body, nil, confidentialValues)
	}
	return acceptedExecutionID(t, body)
}

func overlapCanariesForRuns(runs []*overlappingPackRun, childIDs []string) []overlapCanary {
	canaries := make([]overlapCanary, 0, len(runs)*10)
	for i, run := range runs {
		labelPrefix := fmt.Sprintf("run %d ", i+1)
		canaries = append(canaries,
			overlapCanary{label: labelPrefix + "pack", value: run.packName},
			overlapCanary{label: labelPrefix + "workflow", value: run.workflowName},
			overlapCanary{label: labelPrefix + "prompt", value: run.prompt},
			overlapCanary{label: labelPrefix + "reply", value: run.reply},
			overlapCanary{label: labelPrefix + "started marker", value: run.startedLabel},
			overlapCanary{label: labelPrefix + "pack result", value: run.packCanary},
			overlapCanary{label: labelPrefix + "output", value: run.outputCanary},
			overlapCanary{label: labelPrefix + "secret input", value: run.secretCanary},
			overlapCanary{label: labelPrefix + "helper step", value: run.helperStep},
			overlapCanary{label: labelPrefix + "execution", value: run.executionID},
		)
		if i < len(childIDs) {
			canaries = append(canaries, overlapCanary{label: labelPrefix + "child execution", value: childIDs[i]})
		}
	}
	return canaries
}

func overlapDiagnosticValues(runs []*overlappingPackRun, childIDs []string) []string {
	canaries := overlapCanariesForRuns(runs, childIDs)
	values := make([]string, 0, len(canaries))
	for _, canary := range canaries {
		if canary.value != "" {
			values = append(values, canary.value)
		}
	}
	return values
}

func overlapForbiddenResponseCanaries(run, peer *overlappingPackRun, peerChildID string) []overlapCanary {
	return []overlapCanary{
		{label: "peer pack", value: peer.packName},
		{label: "peer workflow", value: peer.workflowName},
		{label: "peer prompt", value: peer.prompt},
		{label: "peer reply", value: peer.reply},
		{label: "peer started marker", value: peer.startedLabel},
		{label: "peer pack result", value: peer.packCanary},
		{label: "peer output", value: peer.outputCanary},
		{label: "peer secret input", value: peer.secretCanary},
		{label: "peer helper step", value: peer.helperStep},
		{label: "peer execution", value: peer.executionID},
		{label: "peer child execution", value: peerChildID},
		{label: "own reply", value: run.reply},
		{label: "own secret input", value: run.secretCanary},
	}
}

func assertOverlapCanariesAbsent(t *testing.T, artifact string, data []byte, canaries []overlapCanary) {
	t.Helper()
	for _, canary := range canaries {
		if canary.value != "" && bytes.Contains(data, []byte(canary.value)) {
			t.Errorf("%s unexpectedly contains %s", artifact, canary.label)
		}
	}
}

func fileContains(path, want string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(data)) == want
}

// writeSplitPack writes one installation of a pack named "split" exporting the
// given workflows. The helper echoes marker so the test can tell copies apart;
// main calls helper with a bare reference.
func writeSplitPack(t *testing.T, packsRoot, marker string, workflows ...string) {
	t.Helper()
	packDir := filepath.Join(packsRoot, "split")
	workflowsDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))

	manifest := "name: split\nversion: \"1.0.0\"\nworkflows:\n"
	for _, name := range workflows {
		manifest += "  - " + name + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(manifest), 0o644))

	helper := `name: helper
version: "1.0.0"
states:
  initial: s
  s:
    type: step
    command: 'echo ` + marker + ` >> "$MARKER_FILE"'
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "helper.yaml"), []byte(helper), 0o644))

	main := `name: main
version: "1.0.0"
states:
  initial: call
  call:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
`
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "main.yaml"), []byte(main), 0o644))
}
