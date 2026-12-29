//go:build integration

package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/roles"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/interpolation"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type executionCapabilityEventRecorder struct {
	mu         sync.Mutex
	events     []*pluginmodel.DomainEvent
	onProbe    func(context.Context)
	fixtures   []executionCapabilityFixture
	bindings   map[string][]*capabilityBinding
	registry   *application.SessionRegistry
	logs       synchronizedBuffer
	input      string
	blockTools bool
	operations *mocks.MockOperationProvider
}

func (r *executionCapabilityEventRecorder) Publish(ctx context.Context, event *pluginmodel.DomainEvent) error {
	if r.onProbe != nil && event.Type == workflow.EventStepStarted && event.Metadata["step_name"] == "probe" {
		r.onProbe(ctx)
	}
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

type capabilityScenario struct {
	policy       string
	forbidden    string
	conversation bool
	roleName     string
	barrier      *capabilityBarrier
}

type executionCapabilityFixture struct {
	root         string
	storage      string
	packName     string
	workflowName string
	roleCanary   string
	credential   string
	prompt       string
	inline       string
	provider     *capabilityProvider
	capabilityScenario
	outputCanary  string
	toolCanary    string
	packCanary    string
	toolMarker    string
	packMarker    string
	releaseMarker string
	agentServer   *httptest.Server
}

func newExecutionCapabilityFixture(t *testing.T, label string, resumable bool, scenario capabilityScenario) executionCapabilityFixture {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	// These workflows use HTTP and shell builtins. Keep host agent CLIs out of provider discovery.
	t.Setenv("PATH", root)
	t.Setenv("AWF_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("AWF_AUDIT_LOG", "off")
	t.Setenv("AWF_ROLES_PATH", filepath.Join(root, "roles"))
	t.Setenv("AWF_CONFIG_PATH", filepath.Join(root, "project.yaml"))
	require.NoError(t, os.WriteFile(filepath.Join(root, "project.yaml"), []byte("agents:\n"), 0o600))
	return addCapabilityFixture(t, root, label, resumable, scenario)
}

func addCapabilityFixture(t *testing.T, root, label string, resumable bool, scenario capabilityScenario) executionCapabilityFixture {
	t.Helper()
	fixture := executionCapabilityFixture{
		root:               root,
		capabilityScenario: scenario,
		provider:           &capabilityProvider{entered: make(chan struct{}), cancelled: make(chan error, 1)},
		credential:         label + "-private-credential",
		prompt:             label + "-user-prompt",
		inline:             label + "-inline-system",
		storage:            filepath.Join(root, "storage"),
		packName:           label + "-pack",
		workflowName:       label + "-parent",
		roleCanary:         label + "-resolved-role",
		outputCanary:       label + "-role-and-tool-output",
		toolCanary:         label + "-proxied-tool-marker",
		packCanary:         label + "-pack-helper-marker",
		toolMarker:         filepath.Join(root, label+"-tool.marker"),
		packMarker:         filepath.Join(root, label+"-pack.marker"),
		releaseMarker:      filepath.Join(root, label+"-release.marker"),
	}

	rolesDir := filepath.Join(root, "roles", label)
	require.NoError(t, os.MkdirAll(rolesDir, 0o700))
	rolePath := filepath.Join(rolesDir, "AGENTS.md")
	require.NoError(t, os.WriteFile(rolePath, []byte(fixture.roleCanary), 0o600))
	content, err := os.ReadFile(rolePath)
	require.NoError(t, err)
	require.Equal(t, fixture.roleCanary, string(content))
	role := label
	if scenario.roleName != "" {
		role = scenario.roleName
	}
	proxy := "intercept_builtins: true"
	switch scenario.policy {
	case "missing_role":
		role = "missing"
	case "cancel", "disabled_builtin", "operation_outside_allowlist", "repository_boundary":
		proxy = fmt.Sprintf("intercept_builtins: %t\n      plugin_tools:\n        - plugin: capability\n          expose: [send]", scenario.policy != "disabled_builtin")
	}
	fixture.agentServer = newExecutionCapabilityAgentServer(t, fixture)
	configPath := filepath.Join(root, "project.yaml")
	config := fmt.Sprintf("  %s:\n    provider: openai_compatible\n    options:\n      base_url: %q\n      model: capability-probe\n      api_key: %q\n", label, fixture.agentServer.URL, fixture.credential)
	existing, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, append(existing, config...), 0o600)) //nolint:gosec // configPath is inside the test-owned temporary root.

	const agent = `  %s:
    type: agent
    provider: %s
    role: %s
    system_prompt: %s
    prompt: %s
%s    mcp_proxy:
      enable: true
      %s
    on_success: %s
`
	initial := "probe"
	prefix := ""
	conversation := ""
	if resumable {
		initial = "checkpoint"
		prefix = fmt.Sprintf("  checkpoint:\n    type: step\n    command: 'test -f %s'\n    on_success: probe\n", interpolation.ShellEscape(fixture.releaseMarker))
	}
	if scenario.conversation {
		conversation = "    mode: conversation\n    conversation: {}\n"
		if resumable {
			initial = "prior"
			prefix += fmt.Sprintf(agent, "prior", label, role, fixture.inline, fixture.prompt+"-prior", conversation, proxy, "checkpoint")
			conversation = "    mode: conversation\n    conversation: {continue_from: prior}\n"
		}
	} else if scenario.policy == "cancel" {
		// Keep an HTTP request active while the permitted plugin operation is blocked.
		initial = "parallel"
		prefix = fmt.Sprintf(`  parallel:
    type: parallel
    parallel: [probe, pending]
    strategy: all_succeed
    on_success: child
  pending:
    type: agent
    provider: %s
    role: %s
    system_prompt: %s
    prompt: %s-pending
    on_success: done
`, label, role, fixture.inline, fixture.prompt)
	}
	probe := fmt.Sprintf(agent, "probe", label, role, fixture.inline, fixture.prompt, conversation, proxy, "child")
	parent := fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
%s%s  child:
    type: call_workflow
    workflow: helper
    on_success: done
  done:
    type: terminal
    status: success
`, fixture.workflowName, initial, prefix, probe)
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
	generated, err := os.ReadFile(filepath.Join(root, ".awf", "workflow-packs", fixture.packName, "workflows", fixture.workflowName+".yaml"))
	require.NoError(t, err)
	require.Equal(t, parent, string(generated))
	require.NotContains(t, parent, fixture.credential)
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
		if fixture.barrier != nil {
			if err != nil || !bytes.Contains(tools, []byte(`"name":"capability_send"`)) {
				http.Error(writer, "permitted tool missing", http.StatusUnprocessableEntity)
				return
			}
			fixture.barrier.wait(request.Context())
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
			return
		}
		name := "Write"
		args := map[string]string{"path": fixture.toolMarker, "content": fixture.toolCanary}
		if fixture.policy == "cancel" || fixture.policy == "disabled_builtin" {
			name = "capability_send"
			args = map[string]string{"message": fixture.toolCanary}
		}
		if err != nil || !bytes.Contains(tools, []byte(`"name":"`+name+`"`)) {
			http.Error(writer, "permitted tool missing", http.StatusUnprocessableEntity)
			return
		}

		writer.Header().Set("Content-Type", "application/json")
		if !bytes.Contains(messages, []byte(`"role":"tool"`)) {
			arguments, marshalErr := json.Marshal(args)
			if marshalErr != nil {
				http.Error(writer, "encode tool call", http.StatusInternalServerError)
				return
			}
			calls := []map[string]any{{
				"id": "permitted", "type": "function", "function": map[string]any{"name": name, "arguments": string(arguments)},
			}}
			if fixture.forbidden != "" {
				blocked, encodeErr := json.Marshal(fixture.forbiddenArgs())
				if encodeErr != nil {
					http.Error(writer, "encode forbidden call", http.StatusInternalServerError)
					return
				}
				calls = append(calls, map[string]any{
					"id": "forbidden", "type": "function", "function": map[string]any{"name": fixture.forbidden, "arguments": string(blocked)},
				})
			}
			response := map[string]any{
				"choices": []map[string]any{{
					"message":       map[string]any{"role": "assistant", "content": "", "tool_calls": calls},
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

		if name == "Write" {
			marker, readErr := os.ReadFile(fixture.toolMarker)
			if readErr != nil || string(marker) != fixture.toolCanary {
				http.Error(writer, "proxied Write result missing", http.StatusUnprocessableEntity)
				return
			}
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
		fixture := newExecutionCapabilityFixture(t, "parity", false, capabilityScenario{})
		recorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture}}
		output, err := executeCapabilityRoot(t, fixture.storage, recorder, "run", fixture.packName+"/"+fixture.workflowName, "--skip-plugins")
		require.NoError(t, err, output)
		state := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		linked := assertExecutionCapabilities(t, fixture, recorder, state)
		assertProbeTranscript(t, linked.parent.events)
	})

	t.Run("serve", func(t *testing.T) {
		fixture := newExecutionCapabilityFixture(t, "parity", false, capabilityScenario{})
		recorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture}}
		baseURL, stop := startCapabilityServe(t, fixture.storage, recorder)
		executionID := postRun(t, baseURL, fixture.packName+"/"+fixture.workflowName)
		require.Equal(t, string(ports.RunStateCompleted), waitForTerminalStatus(t, baseURL, executionID))
		stop()

		state, err := store.NewJSONStore(filepath.Join(fixture.storage, "states")).Load(t.Context(), executionID)
		require.NoError(t, err)
		linked := assertExecutionCapabilities(t, fixture, recorder, state)
		assertProbeTranscript(t, linked.parent.events)
		assert.Contains(t, string(linked.parent.data), fixture.outputCanary)
	})

	t.Run("resume", func(t *testing.T) {
		fixture := newExecutionCapabilityFixture(t, "parity", true, capabilityScenario{})
		initialRecorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture}}
		output, err := executeCapabilityRoot(t, fixture.storage, initialRecorder, "run", fixture.packName+"/"+fixture.workflowName, "--skip-plugins")
		require.Error(t, err, output)
		checkpoint := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		assert.Equal(t, workflow.StatusFailed, checkpoint.Status)
		require.Equal(t, fixture.packName, checkpoint.PackName)
		require.NotEmpty(t, checkpoint.PackDir)
		fixture.assertPrivate(t, output, err.Error(), capabilityJSON(t, checkpoint))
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

		resumeRecorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture}}
		output, err = executeCapabilityRoot(t, fixture.storage, resumeRecorder, "resume", checkpoint.WorkflowID)
		require.NoError(t, err, output)
		state, loadErr := store.NewJSONStore(filepath.Join(fixture.storage, "states")).Load(t.Context(), checkpoint.WorkflowID)
		require.NoError(t, loadErr)
		assertExecutionCapabilities(t, fixture, resumeRecorder, state)
		assert.NoFileExists(t, wrongMarker)
	})
}

func TestExecutionCapabilityFailuresRemainConsistentThroughRootCommands(t *testing.T) {
	for _, mode := range []string{"run", "serve", "resume"} {
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []capabilityScenario{
				{policy: "missing_role"},
				{policy: "disabled_builtin", forbidden: "Write"},
				{policy: "operation_outside_allowlist", forbidden: "capability_hidden"},
				{policy: "repository_boundary"},
			} {
				t.Run(scenario.policy, func(t *testing.T) {
					checkCapabilityFailure(t, mode, scenario)
				})
			}
		})
	}
}

func requireCapabilityUserError(t *testing.T, err error, code domerrors.ErrorCode) {
	t.Helper()
	require.True(t, errors.Is(err, &domerrors.StructuredError{Code: code}))
	var se *domerrors.StructuredError
	require.True(t, errors.As(err, &se))
	require.Equal(t, code, se.Code)
	if code == domerrors.ErrorCodeUserInputMissingRole {
		require.Equal(t, "USER.INPUT.MISSING_ROLE", string(se.Code))
	} else {
		require.Equal(t, "USER.MCP_PROXY.UNKNOWN_KEY", string(se.Code))
	}
	require.Equal(t, 1, se.ExitCode())
}

// Hold the probe step for registry lookup, or the real completion request
// for direct dispatch while the execution still owns its router.
type capabilityBarrier struct {
	entered chan struct{}
	release chan struct{}
}

func (b *capabilityBarrier) wait(ctx context.Context) {
	close(b.entered)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
}

func capabilityOperations() *mocks.MockOperationProvider {
	operations := mocks.NewMockOperationProvider()
	for _, name := range []string{"send", "hidden"} {
		operations.AddOperation(&pluginmodel.OperationSchema{
			PluginName: "capability", Name: name,
			Inputs: map[string]pluginmodel.InputSchema{"message": {Type: "string", Required: true}},
		})
	}
	return operations
}

func checkCapabilityFailure(t *testing.T, mode string, scenario capabilityScenario) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	barrier := &capabilityBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(barrier.release) })
	defer release()
	recorder := &executionCapabilityEventRecorder{}
	missingRole := scenario.policy == "missing_role"
	if !missingRole {
		scenario.barrier = barrier
	} else if mode == "serve" {
		recorder.onProbe = barrier.wait
	}
	fixture := newExecutionCapabilityFixture(t, mode, mode == "resume", scenario)
	recorder.fixtures = []executionCapabilityFixture{fixture}
	identifier := fixture.packName + "/" + fixture.workflowName
	args := []string{"run", identifier, "--skip-plugins"}
	operations := capabilityOperations()
	options := []cli.RootOption{
		cli.WithExecutionSetupOptions(application.WithPluginProviders(application.PluginProviders{Operations: operations})),
	}

	var id string
	if mode == "resume" {
		cmd := newCapabilityRoot(&executionCapabilityEventRecorder{}, options...)
		output, err := executeCapabilityCommand(t, cmd, fixture.storage, args...)
		require.Error(t, err, output)
		checkpoint := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		require.Equal(t, workflow.StatusFailed, checkpoint.Status, output)
		fixture.assertPrivate(t, output, err.Error(), capabilityJSON(t, checkpoint))
		_, started := checkpoint.GetStepState("probe")
		require.False(t, started)
		require.NoError(t, os.WriteFile(fixture.releaseMarker, []byte("release"), 0o600))
		id = checkpoint.WorkflowID
		args = []string{"resume", id}
	}

	var session ports.RunSession
	var baseURL string
	var stopServer func()
	done := make(chan error, 1)
	if mode == "serve" {
		baseURL, stopServer = startCapabilityServe(t, fixture.storage, recorder, options...)
		defer stopServer()
		defer release()
		id = postRun(t, baseURL, identifier)
	} else {
		cmd := newCapabilityRoot(recorder, options...)
		cmd.SetArgs(append([]string{"--storage", fixture.storage, "--no-color"}, args...))
		cmd.SetOut(&recorder.logs)
		cmd.SetErr(&recorder.logs)
		go func() { done <- cmd.ExecuteContext(ctx) }()
	}
	if !missingRole || mode == "serve" {
		select {
		case <-barrier.entered:
		case err := <-done:
			t.Fatalf("command ended before probe: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for probe")
		}
	}
	if mode == "serve" {
		var found bool
		session, found = recorder.registry.Get(id)
		require.True(t, found)
	}
	var expectedCalls int
	if !missingRole {
		if id == "" {
			recorder.mu.Lock()
			for runID := range recorder.bindings {
				id = runID
			}
			recorder.mu.Unlock()
		}
		expectedCalls = checkCapabilityDispatch(t, ctx, recorder.binding(t, id), fixture)
	}
	release()

	var runErr error
	if mode == "serve" {
		wantStatus := "failed"
		if !missingRole {
			wantStatus = "completed"
		}
		require.Equal(t, wantStatus, waitForTerminalStatus(t, baseURL, id))
		runErr = session.Err()
	} else {
		select {
		case runErr = <-done:
		case <-ctx.Done():
			t.Fatal("command did not finish")
		}
	}
	if missingRole {
		requireCapabilityUserError(t, runErr, domerrors.ErrorCodeUserInputMissingRole)
		if mode != "serve" {
			var exit interface{ ExitCode() int }
			require.ErrorAs(t, runErr, &exit)
			require.Equal(t, 1, exit.ExitCode())
		}
		var missing *workflow.AgentRoleNotFoundError
		require.ErrorAs(t, runErr, &missing)
		require.Equal(t, "missing", missing.Name)
		require.NoFileExists(t, fixture.packMarker)
	} else {
		require.NoError(t, runErr)
		require.FileExists(t, fixture.packMarker)
	}
	if mode == "serve" {
		stopServer()
	}
	if !missingRole {
		recorder.binding(t, id).assertClosed(t, expectedCalls)
	}
	expected := 1
	if missingRole {
		expected = 0
	}
	fixture.assertRequests(t, recorder, expected)
	fixture.assertLogs(t, recorder.logs.String())
	fixture.assertPrivate(t, fmt.Sprint(runErr))
	require.Empty(t, operations.GetExecuteCalls())
	state := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
	fixture.assertPrivate(t, capabilityJSON(t, state), string(readCapabilityTranscript(t, fixture.storage, state.WorkflowID)))
	require.NoFileExists(t, fixture.toolMarker)
}

func checkCapabilityDispatch(t *testing.T, ctx context.Context, router ports.ToolRouter, fixture executionCapabilityFixture) int {
	t.Helper()
	if fixture.policy != "repository_boundary" {
		checkRestrictedCapability(t, ctx, router, fixture)
		return 1
	}

	const original = "external-file-canary"
	path := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	calls := []struct {
		name string
		args map[string]any
	}{
		{"Read", map[string]any{"path": path}},
		{"Edit", map[string]any{"path": path, "old": original, "new": "modified"}},
	}
	for _, call := range calls {
		result, err := router.CallTool(ctx, call.name, call.args)
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.IsError, "%s accepted a path outside the repository", call.name)
		if call.name == "Read" {
			assert.NotContains(t, capabilityJSON(t, result), original)
		}
	}
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
	return len(calls)
}

func (f executionCapabilityFixture) forbiddenArgs() map[string]any {
	if f.forbidden == "Write" {
		return map[string]any{"path": f.toolMarker, "content": "blocked"}
	}
	return map[string]any{"message": "blocked"}
}

func checkRestrictedCapability(t *testing.T, ctx context.Context, router ports.ToolRouter, fixture executionCapabilityFixture) {
	t.Helper()
	tools, err := router.ListTools(ctx)
	require.NoError(t, err)
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, "capability_send")
	require.NotContains(t, names, fixture.forbidden)
	result, err := router.CallTool(ctx, fixture.forbidden, fixture.forbiddenArgs())
	fixture.assertPrivate(t, fmt.Sprint(result), fmt.Sprint(err))
	requireCapabilityUserError(t, err, domerrors.ErrorCodeUserMCPProxyUnknownKey)
}

func newCapabilityRoot(recorder *executionCapabilityEventRecorder, options ...cli.RootOption) *cobra.Command {
	recorder.bindings = make(map[string][]*capabilityBinding)
	if recorder.operations != nil {
		options = append(options, cli.WithExecutionSetupOptions(application.WithPluginProviders(application.PluginProviders{Operations: recorder.operations})))
	}
	return cli.NewRootCommand(append([]cli.RootOption{cli.WithExecutionSetupOptions(
		application.WithEventPublisher(recorder),
		application.WithHTTPToolRouterDecorator(recorder.decorate),
		application.WithExecutionHTTPClientOptions(httpx.WithDoerDecorator(func(next httpx.HTTPDoer) httpx.HTTPDoer {
			return capabilityDoer{next: next, fixtures: recorder.fixtures}
		})),
	), func(cfg *cli.Config) {
		cfg.ObserveHTTPRegistry = func(reg *application.SessionRegistry) { recorder.registry = reg }
	}}, options...)...)
}

func executeCapabilityRoot(
	t *testing.T,
	storagePath string,
	recorder *executionCapabilityEventRecorder,
	args ...string,
) (string, error) {
	t.Helper()
	cmd := newCapabilityRoot(recorder)
	cmd.SetIn(strings.NewReader(recorder.input))
	output, err := executeCapabilityCommand(t, cmd, storagePath, args...)
	_, errLog := recorder.logs.Write([]byte(output))
	require.NoError(t, errLog)
	return output, err
}

func executeCapabilityCommand(t *testing.T, cmd *cobra.Command, storagePath string, args ...string) (string, error) {
	t.Helper()
	output := new(bytes.Buffer)
	cmd.SetOut(output)
	cmd.SetErr(output)
	rootArgs := make([]string, 0, 3+len(args))
	rootArgs = append(rootArgs, "--storage", storagePath, "--no-color")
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
	options ...cli.RootOption,
) (string, func()) {
	t.Helper()
	// Chi's request logger writes independently of Cobra. Capture its original
	// request fields and restore the default after the server has stopped.
	previousLogger := chiMiddleware.DefaultLogger
	chiMiddleware.DefaultLogger = chiMiddleware.RequestLogger(&chiMiddleware.DefaultLogFormatter{
		Logger:  log.New(&recorder.logs, "", log.LstdFlags),
		NoColor: true,
	})
	t.Cleanup(func() { chiMiddleware.DefaultLogger = previousLogger })

	return startRootServe(t, storagePath, newCapabilityRoot(recorder, options...), &recorder.logs)
}

func startRootServe(t *testing.T, storagePath string, cmd *cobra.Command, output io.Writer) (string, func()) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	cmd.SetOut(output)
	cmd.SetErr(output)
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

type linkedTranscripts struct {
	parent, child capabilityTranscript
	childID       string
}

func assertExecutionCapabilities(
	t *testing.T,
	fixture executionCapabilityFixture,
	recorder *executionCapabilityEventRecorder,
	state *workflow.ExecutionContext,
) linkedTranscripts {
	t.Helper()
	require.NotNil(t, state)
	if !fixture.conversation {
		fixture.assertRequests(t, recorder, 2)
		recorder.binding(t, state.WorkflowID).assertWrite(t, fixture, 1)
	}
	parentTranscript := waitCapabilityTranscript(t, fixture.storage, state.WorkflowID, transcript.EventTypeStepCallWorkflowCompleted, "child")
	fixture.assertPrivate(t, recorder.logs.String(), string(parentTranscript.data), capabilityJSON(t, state))
	fixture.assertLogs(t, recorder.logs.String())
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, fixture.packName, state.PackName)
	probe, ok := state.GetStepState("probe")
	require.True(t, ok)
	assert.Equal(t, fixture.outputCanary, strings.TrimSpace(probe.Output))
	if fixture.policy == "disabled_builtin" {
		require.NoFileExists(t, fixture.toolMarker)
	} else {
		toolMarker, err := os.ReadFile(fixture.toolMarker)
		require.NoError(t, err)
		assert.Equal(t, fixture.toolCanary, string(toolMarker))
	}
	packMarker, err := os.ReadFile(fixture.packMarker)
	require.NoError(t, err)
	assert.Equal(t, fixture.packCanary+"\n", string(packMarker))
	assert.True(t, recorder.observedStep(state.WorkflowID, "probe"))

	childID := capabilityChildRunID(t, parentTranscript.events, state.WorkflowID, "")
	childTranscript := waitCapabilityTranscript(t, fixture.storage, childID, transcript.EventTypeStepCompleted, "pack_probe")
	fixture.assertPrivate(t, string(childTranscript.data))
	assertCapabilityStep(t, childTranscript.events, childID, state.WorkflowID, "pack_probe", workflow.StatusCompleted, "")
	assertLinkedTranscriptFiles(t, recorder.logs.String(), parentTranscript, childTranscript)
	fixture.assertPrivate(t, capabilityJSON(t, childTranscript.events))
	assertTranscriptSequence(t, childTranscript.events, transcript.EventTypeStepStarted, transcript.EventTypeStepCompleted)
	return linkedTranscripts{parent: parentTranscript, child: childTranscript, childID: childID}
}

func assertProbeTranscript(t *testing.T, events []transcript.ExchangeEvent) {
	t.Helper()
	assertTranscriptSequence(t, events,
		transcript.EventTypeStepStarted, transcript.EventTypeMessageUser,
		transcript.EventTypeToolCall, transcript.EventTypeToolResult,
		transcript.EventTypeMessageAssistant, transcript.EventTypeStepCompleted,
		transcript.EventTypeStepCallWorkflowStarted, transcript.EventTypeStepCallWorkflowCompleted)
}

func assertTranscriptSequence(t *testing.T, events []transcript.ExchangeEvent, expected ...transcript.EventType) {
	t.Helper()
	actual := make([]transcript.EventType, len(events))
	for i := range events {
		require.Equal(t, uint64(i+1), events[i].Seq, "record %d", i+1)
		actual[i] = events[i].Type
	}
	require.Equal(t, expected, actual)
}

func readCapabilityTranscript(t *testing.T, storagePath, runID string) []byte {
	t.Helper()
	return waitCapabilityTranscript(t, storagePath, runID, "", "").data
}

type capabilityTranscript struct {
	path   string
	data   []byte
	events []transcript.ExchangeEvent
}

func waitCapabilityTranscript(t *testing.T, storagePath, runID string, wantType transcript.EventType, wantPath string) capabilityTranscript {
	t.Helper()
	transcriptDir := filepath.Join(storagePath, "transcripts")
	require.Equal(t, filepath.Base(runID), runID)
	// CLI run and resume allocate recorder filenames independently of the facade run ID.
	var result capabilityTranscript
	require.Eventually(t, func() bool {
		paths, err := filepath.Glob(filepath.Join(transcriptDir, "*.jsonl"))
		if err != nil {
			return false
		}
		for _, path := range paths {
			candidate, readErr := os.ReadFile(filepath.Clean(path))
			if readErr != nil || !bytes.HasSuffix(candidate, []byte("\n")) {
				continue
			}
			events, parseErr := parseCapabilityTranscript(candidate)
			if parseErr != nil {
				continue
			}
			for i := range events {
				event := &events[i]
				if event.RunID == runID && (wantType == "" || (event.Type == wantType && event.Path == wantPath)) {
					result = capabilityTranscript{path: path, data: candidate, events: events}
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "waiting for complete JSONL for %s with %s at %s", runID, wantType, wantPath)
	return result
}

func parseCapabilityTranscript(data []byte) ([]transcript.ExchangeEvent, error) {
	lines := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
	events := make([]transcript.ExchangeEvent, 0, len(lines))
	for _, line := range lines {
		var event transcript.ExchangeEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func capabilityChildRunID(t *testing.T, events []transcript.ExchangeEvent, parentID, wantError string) string {
	t.Helper()
	return linkedChildRunID(t, events, parentID, "", "child", wantError)
}

func linkedChildRunID(t *testing.T, events []transcript.ExchangeEvent, runID, parentID, path, wantError string) string {
	t.Helper()
	var started, completed []*transcript.ExchangeEvent
	for i := range events {
		event := &events[i]
		require.Equal(t, runID, event.RunID)
		require.Equal(t, parentID, event.ParentRunID)
		switch event.Type {
		case transcript.EventTypeStepCallWorkflowStarted:
			started = append(started, event)
		case transcript.EventTypeStepCallWorkflowCompleted:
			completed = append(completed, event)
		}
	}
	require.Len(t, started, 1)
	require.Len(t, completed, 1)
	childID := started[0].ChildRunID
	require.NotEmpty(t, childID)
	require.NotEqual(t, runID, childID)
	require.NotEqual(t, parentID, childID)
	for _, event := range []*transcript.ExchangeEvent{started[0], completed[0]} {
		require.Equal(t, childID, event.ChildRunID)
		require.Equal(t, path, event.Path)
	}
	payload, ok := completed[0].Payload.(*transcript.StepPayload)
	require.True(t, ok)
	require.Equal(t, wantError, payload.Error)
	return childID
}

func assertCapabilityStep(t *testing.T, events []transcript.ExchangeEvent, runID, parentID, path string, status workflow.ExecutionStatus, wantError string) {
	t.Helper()
	count := 0
	for i := range events {
		event := &events[i]
		require.Equal(t, runID, event.RunID)
		require.Equal(t, parentID, event.ParentRunID)
		if event.Type != transcript.EventTypeStepCompleted || event.Path != path {
			continue
		}
		payload, ok := event.Payload.(*transcript.StepPayload)
		require.True(t, ok)
		require.Equal(t, string(status), payload.Status)
		require.Equal(t, wantError, payload.Error)
		count++
	}
	require.Equal(t, 1, count, "step.completed at %s", path)
}

func assertLinkedTranscriptFiles(t *testing.T, output string, parent, child capabilityTranscript) {
	t.Helper()
	require.NotEqual(t, parent.path, child.path)
	parentInfo, err := os.Stat(filepath.Clean(parent.path))
	require.NoError(t, err)
	childInfo, err := os.Stat(filepath.Clean(child.path))
	require.NoError(t, err)
	require.False(t, os.SameFile(parentInfo, childInfo))
	lowerOutput := strings.ToLower(output)
	require.False(t, strings.Contains(lowerOutput, "transcript"), "transcript path or diagnostic in command output")
	require.False(t, strings.Contains(lowerOutput, "recorder"), "recorder diagnostic in command output")
	for _, file := range []capabilityTranscript{parent, child} {
		require.False(t, strings.Contains(output, file.path), "transcript path in command output")
		for _, line := range bytes.Split(file.data, []byte("\n")) {
			if len(line) != 0 && strings.Contains(output, string(line)) {
				t.Fatal("transcript record in command output")
			}
		}
	}
}

type capabilityProvider struct {
	mu        sync.Mutex
	requests  []capabilityRequest
	entered   chan struct{}
	cancelled chan error
	once      sync.Once
}

type capabilityRequest struct {
	authorization []string
	body          string
}

type capabilityDoer struct {
	next     httpx.HTTPDoer
	fixtures []executionCapabilityFixture
}

func (d capabilityDoer) Do(req *http.Request) (*http.Response, error) {
	for i := range d.fixtures {
		f := &d.fixtures[i]
		if req.URL.Host != strings.TrimPrefix(f.agentServer.URL, "http://") {
			continue
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		p := f.provider
		p.mu.Lock()
		p.requests = append(p.requests, capabilityRequest{req.Header.Values("Authorization"), string(body)})
		p.mu.Unlock()
		if f.policy == "cancel" && bytes.Contains(body, []byte(f.prompt+"-pending")) {
			p.once.Do(func() { close(p.entered) })
			<-req.Context().Done()
			p.cancelled <- req.Context().Err()
			return nil, req.Context().Err()
		}
		if f.policy != "cancel" {
			p.once.Do(func() { close(p.entered) })
		}
		break
	}
	return d.next.Do(req)
}

type capabilityBinding struct {
	ports.ToolRouter
	mu                sync.Mutex
	calls             []capabilityCall
	cleanups          int
	returnedAtCleanup int
	closed            chan struct{}
	entered           chan struct{}
	release           chan struct{}
}

type capabilityCall struct {
	name   string
	args   string
	result string
	err    error
}

func (r *executionCapabilityEventRecorder) decorate(id string, router ports.ToolRouter, cleanup func() error) (ports.ToolRouter, func() error) {
	binding := &capabilityBinding{ToolRouter: router, closed: make(chan struct{}), entered: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	if !r.blockTools {
		close(binding.release)
	}
	r.bindings[id] = append(r.bindings[id], binding)
	r.mu.Unlock()
	return binding, func() error {
		binding.mu.Lock()
		binding.cleanups++
		binding.returnedAtCleanup = len(binding.calls)
		binding.mu.Unlock()
		err := cleanup()
		binding.mu.Lock()
		defer binding.mu.Unlock()
		select {
		case <-binding.closed:
		default:
			close(binding.closed)
		}
		return err
	}
}

func (b *capabilityBinding) CallTool(ctx context.Context, name string, args map[string]any) (*ports.ToolResult, error) {
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if name == "Write" {
		b.mu.Lock()
		select {
		case <-b.entered:
		default:
			close(b.entered)
		}
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-b.release:
		}
	}
	var result *ports.ToolResult
	if err == nil {
		result, err = b.ToolRouter.CallTool(ctx, name, args)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, capabilityCall{name, string(encoded), fmt.Sprint(result), err})
	return result, err
}

func (r *executionCapabilityEventRecorder) binding(t *testing.T, id string) *capabilityBinding {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.bindings[id], 1, id)
	return r.bindings[id][0]
}

func (b *capabilityBinding) assertClosed(t *testing.T, count int) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	require.Equal(t, 1, b.cleanups)
	require.Len(t, b.calls, count)
	require.Equal(t, count, b.returnedAtCleanup)
}

func (b *capabilityBinding) assertWrite(t *testing.T, f executionCapabilityFixture, count int) {
	t.Helper()
	b.assertClosed(t, count)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, call := range b.calls {
		f.assertWriteCall(t, call)
	}
}

func (f executionCapabilityFixture) assertWriteCall(t *testing.T, call capabilityCall) {
	t.Helper()
	require.Equal(t, "Write", call.name)
	require.NoError(t, call.err)
	require.Contains(t, call.result, "OK")
	require.JSONEq(t, capabilityJSON(t, map[string]string{"path": f.toolMarker, "content": f.toolCanary}), call.args)
	f.assertPrivate(t, call.args, call.result)
}

func capabilityJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return string(data)
}

func (f executionCapabilityFixture) assertPrivate(t *testing.T, sources ...string) {
	t.Helper()
	for _, source := range sources {
		assert.NotContains(t, source, f.credential)
	}
}

func (f executionCapabilityFixture) assertRequests(t *testing.T, r *executionCapabilityEventRecorder, count int) {
	t.Helper()
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	require.Len(t, f.provider.requests, count)
	for index, request := range f.provider.requests {
		require.Equal(t, []string{"Bearer " + f.credential}, request.authorization)
		f.assertPrivate(t, request.body)
		for i := range r.fixtures {
			peer := &r.fixtures[i]
			if peer.provider != f.provider {
				peer.assertAbsent(t, request.body)
			}
		}
		var payload struct {
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
		require.NotEmpty(t, payload.Messages)
		require.Equal(t, "system", payload.Messages[0].Role)
		require.Equal(t, f.roleCanary+"\n\n"+f.inline, payload.Messages[0].Content)
		require.GreaterOrEqual(t, len(payload.Messages), 2)
		if f.conversation {
			require.GreaterOrEqual(t, len(payload.Messages), 3)
			require.Equal(t, "system", payload.Messages[1].Role)
			require.Equal(t, payload.Messages[0].Content, payload.Messages[1].Content)
			payload.Messages = payload.Messages[1:]
		}
		switch {
		case f.conversation && count > 4:
			require.Equal(t, f.prompt+"-prior", payload.Messages[1].Content)
		case f.policy == "cancel" && len(payload.Tools) == 0:
			require.Equal(t, f.prompt+"-pending", payload.Messages[1].Content)
			continue
		default:
			require.Equal(t, f.prompt, payload.Messages[1].Content)
		}
		if count >= 2 && f.policy != "cancel" {
			last := payload.Messages[len(payload.Messages)-1]
			if index%2 == 1 {
				require.Equal(t, "tool", last.Role)
				if f.forbidden != "" {
					require.Contains(t, last.Content, "unknown tool")
					require.Contains(t, last.Content, f.forbidden)
					last = payload.Messages[len(payload.Messages)-2]
					require.Equal(t, "tool", last.Role)
				}
				if f.policy == "disabled_builtin" {
					require.Contains(t, last.Content, f.toolCanary)
				} else {
					require.Equal(t, "OK", last.Content)
				}
			} else {
				require.Equal(t, "user", last.Role)
			}
		}
		names := make([]string, 0, len(payload.Tools))
		for _, tool := range payload.Tools {
			names = append(names, tool.Function.Name)
		}
		slices.Sort(names)
		want := []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
		switch f.policy {
		case "disabled_builtin":
			want = []string{"capability_send"}
		case "operation_outside_allowlist", "cancel", "repository_boundary":
			want = append(want, "capability_send")
		}
		require.Equal(t, want, names)
	}
}

func (f executionCapabilityFixture) assertAbsent(t *testing.T, sources ...string) {
	t.Helper()
	for _, source := range sources {
		for _, canary := range []string{f.credential, f.roleCanary, f.prompt, f.inline, f.toolCanary, f.toolMarker, f.packCanary, f.packMarker, f.outputCanary, f.workflowName, f.packName} {
			assert.NotContains(t, source, canary)
		}
	}
}

func (f executionCapabilityFixture) assertLogs(t *testing.T, logs string) {
	t.Helper()
	f.assertPrivate(t, logs)
	assert.NotContains(t, logs, f.toolCanary)
	assert.NotContains(t, logs, f.toolMarker)
}

func (f executionCapabilityFixture) assertSessionLogs(t *testing.T, logs, id string, peer executionCapabilityFixture, peerID string) {
	t.Helper()
	f.assertLogs(t, logs)
	require.Contains(t, logs, id)
	for _, line := range strings.Split(logs, "\n") {
		owned := strings.Contains(line, id) || strings.Contains(line, f.workflowName)
		peerOwned := strings.Contains(line, peerID) || strings.Contains(line, peer.workflowName)
		if owned || !peerOwned {
			peer.assertAbsent(t, line)
			assert.NotContains(t, line, peerID)
		}
	}
}

// openCapabilityConversationSSE checks complete data payloads before decoding them.
func openCapabilityConversationSSE(t *testing.T, ctx context.Context, base, id, credential string) *conversationSSEStream {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/executions/"+id+"/events", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	if resp.StatusCode != http.StatusOK {
		body := readBoundedResponse(t, resp.Body, []string{credential})
		_ = resp.Body.Close()
		failConversationHTTP(t, id, req.URL.String(), resp.StatusCode, body, nil, []string{credential})
	}
	results := make(chan sseReadResult, 16)
	go func() {
		defer close(results)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			var result sseReadResult
			if strings.Contains(payload, credential) {
				t.Error("credential present in SSE data payload")
				result.err = errors.New("credential present in SSE data payload")
			} else if err := json.Unmarshal([]byte(payload), &result.event); err != nil {
				result.err = fmt.Errorf("decode SSE data: %w", err)
			}
			select {
			case results <- result:
			case <-ctx.Done():
				return
			}
			if result.err != nil {
				return
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
			select {
			case results <- sseReadResult{err: fmt.Errorf("read SSE stream: %w", err)}:
			case <-ctx.Done():
			}
		}
	}()
	return &conversationSSEStream{executionID: id, response: resp, results: results}
}

func TestConversationExecutionCapabilitiesRemainAvailableThroughPublicEntryPoints(t *testing.T) {
	for _, mode := range []string{"run", "serve", "resume"} {
		t.Run(mode, func(t *testing.T) {
			checkConversationCapabilities(t, mode, capabilityScenario{})
			for _, scenario := range []capabilityScenario{
				{policy: "disabled_builtin", forbidden: "Write"},
				{policy: "operation_outside_allowlist", forbidden: "capability_hidden"},
			} {
				t.Run(scenario.policy, func(t *testing.T) {
					checkConversationCapabilities(t, mode, scenario)
				})
			}
		})
	}
}

func checkConversationCapabilities(t *testing.T, mode string, scenario capabilityScenario) {
	t.Helper()
	scenario.conversation = true
	fixture := newExecutionCapabilityFixture(t, "conversation", mode == "resume", scenario)
	recorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture}, input: "follow-up\n\n"}
	if scenario.forbidden != "" {
		recorder.operations = capabilityOperations()
		recorder.operations.SetExecuteFunc(func(_ context.Context, _ string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
			return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"message": inputs["message"]}}, nil
		})
	}
	identifier := fixture.packName + "/" + fixture.workflowName
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var id string
	turns := 2
	switch mode {
	case "serve":
		base, stop := startCapabilityServe(t, fixture.storage, recorder)
		id = postRun(t, base, identifier)
		stream := openCapabilityConversationSSE(t, ctx, base, id, fixture.credential)
		defer stream.response.Body.Close()
		for _, reply := range []string{"follow-up", ""} {
			waitForConversationEvent(t, ctx, stream, "input.required")
			postConversationResponse(t, ctx, base, stream, reply, []string{fixture.credential})
		}
		waitForConversationTerminal(t, ctx, stream)
		require.Equal(t, "completed", waitForTerminalStatus(t, base, id))
		stop()
	case "run":
		output, err := executeCapabilityRoot(t, fixture.storage, recorder, "run", identifier, "--skip-plugins")
		require.NoError(t, err, output)
		id = loadCapabilityParent(t, fixture.storage, fixture.workflowName).WorkflowID
	case "resume":
		first := &executionCapabilityEventRecorder{fixtures: recorder.fixtures, operations: recorder.operations, input: "follow-up\n\n"}
		output, err := executeCapabilityRoot(t, fixture.storage, first, "run", identifier, "--skip-plugins")
		require.Error(t, err, output)
		saved := loadCapabilityParent(t, fixture.storage, fixture.workflowName)
		id = saved.WorkflowID
		require.Equal(t, workflow.StatusFailed, saved.Status)
		fixture.assertPrivate(t, output, err.Error(), capabilityJSON(t, saved), string(readCapabilityTranscript(t, fixture.storage, id)))
		require.Equal(t, fixture.packName, saved.PackName)
		require.Equal(t, "checkpoint", saved.CurrentStep)
		require.NotEmpty(t, saved.PackDir)
		prior, ok := saved.GetStepState("prior")
		require.True(t, ok)
		require.Equal(t, workflow.StatusCompleted, prior.Status)
		require.NotNil(t, prior.Conversation)
		require.Len(t, prior.Conversation.Turns, 5)
		first.binding(t, id).assertConversationCalls(t, fixture, 2)
		require.NoFileExists(t, fixture.packMarker)
		require.NoError(t, os.WriteFile(fixture.releaseMarker, []byte("release"), 0o600))
		recorder.input = "\n"
		output, err = executeCapabilityRoot(t, fixture.storage, recorder, "resume", id)
		assert.NoError(t, err, output)
		fixture.assertPrivate(t, output, fmt.Sprint(err))
		first.binding(t, id).assertConversationCalls(t, fixture, 2)

		fixture.assertLogs(t, first.logs.String())
		turns = 3
	}
	state, err := store.NewJSONStore(filepath.Join(fixture.storage, "states")).Load(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	fixture.assertLogs(t, recorder.logs.String())
	fixture.assertPrivate(t, capabilityJSON(t, state), string(readCapabilityTranscript(t, fixture.storage, id)))
	fixture.assertRequests(t, recorder, turns*2)
	binding := recorder.binding(t, id)
	if mode == "resume" {
		binding.assertConversationCalls(t, fixture, 1)
	} else {
		binding.assertConversationCalls(t, fixture, 2)
	}
	if recorder.operations != nil {
		calls := recorder.operations.GetExecuteCalls()
		if scenario.policy == "disabled_builtin" {
			require.Len(t, calls, turns)
			for _, call := range calls {
				require.Equal(t, "capability.send", call.Name)
				require.Equal(t, fixture.toolCanary, call.Inputs["message"])
			}
		} else {
			require.Empty(t, calls)
		}
	}
	assertCapabilityTurns(t, fixture, mode, turns, state)
	if state.Status == workflow.StatusCompleted {
		assertExecutionCapabilities(t, fixture, recorder, state)
	}
}

func (b *capabilityBinding) assertConversationCalls(t *testing.T, f executionCapabilityFixture, turns int) {
	t.Helper()
	if f.forbidden == "" {
		b.assertWrite(t, f, turns)
		return
	}
	b.assertClosed(t, turns*2)
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range turns {
		allowed, denied := b.calls[2*i], b.calls[2*i+1]
		require.NoError(t, allowed.err)
		if f.policy == "disabled_builtin" {
			require.Equal(t, "capability_send", allowed.name)
			require.Contains(t, allowed.result, f.toolCanary)
		} else {
			f.assertWriteCall(t, allowed)
		}
		require.Equal(t, f.forbidden, denied.name)
		require.JSONEq(t, capabilityJSON(t, f.forbiddenArgs()), denied.args)
		requireCapabilityUserError(t, denied.err, domerrors.ErrorCodeUserMCPProxyUnknownKey)
		f.assertPrivate(t, allowed.args, allowed.result, denied.args, denied.result, denied.err.Error())
	}
}

func assertCapabilityTurns(t *testing.T, fixture executionCapabilityFixture, mode string, turns int, state *workflow.ExecutionContext) {
	t.Helper()
	probe, ok := state.GetStepState("probe")
	require.True(t, ok)
	require.NotNil(t, probe.Conversation)
	require.Len(t, probe.Conversation.Turns, turns*2+1)
	require.Equal(t, fixture.roleCanary+"\n\n"+fixture.inline, probe.Conversation.Turns[0].Content)
	want := []string{fixture.prompt, "follow-up"}
	if mode == "resume" {
		want = []string{fixture.prompt + "-prior", "follow-up", fixture.prompt}
	}
	for i, prompt := range want {
		require.Equal(t, prompt, probe.Conversation.Turns[2*i+1].Content)
		require.Equal(t, fixture.outputCanary, probe.Conversation.Turns[2*i+2].Content)
	}
	fixture.provider.mu.Lock()
	defer fixture.provider.mu.Unlock()
	for i, request := range fixture.provider.requests {
		var payload struct {
			Messages []struct{ Role, Content string }
		}
		require.NoError(t, json.Unmarshal([]byte(request.body), &payload))
		require.GreaterOrEqual(t, len(payload.Messages), 2*(i/2)+3)
		for j := 0; j <= i/2; j++ {
			require.Equal(t, want[j], payload.Messages[2*j+2].Content)
			if j < i/2 {
				require.Equal(t, fixture.outputCanary, payload.Messages[2*j+3].Content)
			}
		}
	}
}

func awaitCapability[T any](t *testing.T, ctx context.Context, signal <-chan T) T {
	t.Helper()
	select {
	case value := <-signal:
		return value
	case <-ctx.Done():
		t.Fatalf("waiting for capability lifecycle: %v", ctx.Err())
	}
	var zero T
	return zero
}

func capabilityStatus(t *testing.T, ctx context.Context, base, id, want string) string {
	t.Helper()
	status, body := doConversationRequest(t, ctx, http.MethodGet, base+"/api/executions/"+id, nil, nil)
	require.Equal(t, http.StatusOK, status)
	var response struct{ Body struct{ Status string } }
	require.NoError(t, json.Unmarshal(body, &response))
	assert.Equal(t, want, response.Body.Status)
	require.Contains(t, string(body), id)
	return string(body)
}

func capabilityStream(t *testing.T, ctx context.Context, base, id string) *http.Response {
	t.Helper()
	req := newConversationRequest(t, ctx, http.MethodGet, base+"/api/executions/"+id+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return resp
}

func capabilityTerminalEvents(t *testing.T, resp *http.Response, id, want string) string {
	t.Helper()
	scanner := bufio.NewScanner(resp.Body)
	var payloads strings.Builder
	var terminal string
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payloads.WriteString(line)
		var event sseEventData
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
		require.Equal(t, id, event.RunID)
		if event.Kind == "workflow.completed" || event.Kind == "workflow.failed" {
			terminal = event.Status
		}
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, want, terminal)
	return payloads.String()
}

// Check the original file because decoding drops fields unknown to ExecutionContext.
func readCapabilityState(t *testing.T, storagePath, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(storagePath, "states", id+".json"))
	require.NoError(t, err)
	return string(data)
}

func capabilityState(t *testing.T, f executionCapabilityFixture, id string) *workflow.ExecutionContext {
	t.Helper()
	state, err := store.NewJSONStore(filepath.Join(f.storage, "states")).Load(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, id, state.WorkflowID)
	require.Equal(t, f.workflowName, state.WorkflowName)
	require.Equal(t, f.packName, state.PackName)
	return state
}

func (linked linkedTranscripts) persistedCapabilitySources(t *testing.T, ctx context.Context, f executionCapabilityFixture, state *workflow.ExecutionContext) []string {
	t.Helper()
	require.Contains(t, string(linked.parent.data), f.outputCanary)
	require.Contains(t, string(linked.parent.data), f.toolCanary)
	child := linked.childID
	childState, err := store.NewJSONStore(filepath.Join(f.storage, "states")).Load(ctx, child)
	require.NoError(t, err)
	require.Equal(t, state.WorkflowID, childState.ParentRunID)
	require.Equal(t, f.packName, childState.PackName)
	return []string{
		string(linked.parent.data), string(linked.child.data),
		capabilityJSON(t, state), capabilityJSON(t, childState),
		readCapabilityState(t, f.storage, state.WorkflowID), readCapabilityState(t, f.storage, child),
	}
}

func TestHTTPExecutionCapabilitiesRemainSessionScoped(t *testing.T) {
	first := newExecutionCapabilityFixture(t, "alpha", false, capabilityScenario{})
	second := addCapabilityFixture(t, first.root, "bravo", false, capabilityScenario{policy: "operation_outside_allowlist"})
	fixtures := []executionCapabilityFixture{first, second}
	recorder := &executionCapabilityEventRecorder{fixtures: fixtures, blockTools: true, operations: capabilityOperations()}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base, stop := startCapabilityServe(t, first.storage, recorder)
	defer stop()
	ids := make([]string, 2)
	bindings := make([]*capabilityBinding, 2)
	streams := make([]*http.Response, 2)
	sessions := make([]ports.RunSession, 2)
	for i := range fixtures {
		f := &fixtures[i]
		ids[i] = postRun(t, base, f.packName+"/"+f.workflowName)
	}
	require.NotEqual(t, ids[0], ids[1])
	for i := range fixtures {
		f := &fixtures[i]
		awaitCapability(t, ctx, f.provider.entered)
		bindings[i] = recorder.binding(t, ids[i])
		awaitCapability(t, ctx, bindings[i].entered)
		var found bool
		sessions[i], found = recorder.registry.Get(ids[i])
		require.True(t, found)
		require.Equal(t, ids[i], sessions[i].ID())
	}
	require.NotSame(t, bindings[0].ToolRouter, bindings[1].ToolRouter)
	for i, binding := range bindings {
		tools, err := binding.ListTools(ctx)
		require.NoError(t, err)
		require.Equal(t, i == 1, slices.ContainsFunc(tools, func(tool ports.ToolDefinition) bool {
			return tool.Name == "capability_send"
		}))
	}
	denied, err := bindings[0].ToolRouter.CallTool(ctx, "capability_send", map[string]any{"message": first.toolCanary})
	require.Nil(t, denied)
	requireCapabilityUserError(t, err, domerrors.ErrorCodeUserMCPProxyUnknownKey)
	second.assertAbsent(t, err.Error())
	require.Empty(t, recorder.operations.GetExecuteCalls())
	allowed, err := bindings[1].ToolRouter.CallTool(ctx, "capability_send", map[string]any{"message": second.toolCanary})
	require.NoError(t, err)
	require.NotNil(t, allowed)
	require.False(t, allowed.IsError)
	first.assertAbsent(t, capabilityJSON(t, allowed))
	require.Equal(t, []mocks.MockOperationCall{{Name: "capability.send", Inputs: map[string]any{"message": second.toolCanary}}}, recorder.operations.GetExecuteCalls())
	for i := range fixtures {
		f := &fixtures[i]
		status := capabilityStatus(t, ctx, base, ids[i], "running")
		fixtures[1-i].assertAbsent(t, status)
		f.assertPrivate(t, status)
		streams[i] = capabilityStream(t, ctx, base, ids[i])
		require.NoFileExists(t, f.toolMarker)
	}
	for _, b := range bindings {
		close(b.release)
	}
	for i := range fixtures {
		f := &fixtures[i]
		awaitCapability(t, ctx, bindings[i].closed)
		events := capabilityTerminalEvents(t, streams[i], ids[i], "completed")
		require.Equal(t, "completed", waitForTerminalStatus(t, base, ids[i]))
		status := capabilityStatus(t, ctx, base, ids[i], "completed")
		require.NoError(t, sessions[i].Err())
		state := capabilityState(t, *f, ids[i])
		linked := assertExecutionCapabilities(t, *f, recorder, state)
		sources := linked.persistedCapabilitySources(t, ctx, *f, state)
		sources = append(sources, events, status)
		peer := &fixtures[1-i]
		peer.assertAbsent(t, sources...)
		f.assertPrivate(t, sources...)
		for _, source := range sources {
			assert.NotContains(t, source, ids[1-i])
		}
		bindings[i].mu.Lock()
		call := bindings[i].calls[0]
		bindings[i].mu.Unlock()
		peer.assertAbsent(t, call.args, call.result, fmt.Sprint(call.err))
		for _, path := range []string{f.toolMarker, f.packMarker, filepath.Join(f.root, ".awf", "workflow-packs", f.packName, "workflows", f.workflowName+".yaml"), filepath.Join(f.root, "roles", strings.TrimSuffix(f.packName, "-pack"), "AGENTS.md")} {
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			peer.assertAbsent(t, string(data))
			f.assertPrivate(t, string(data))
		}
	}
	stop()
	require.Len(t, recorder.operations.GetExecuteCalls(), 1)
	for i := range fixtures {
		f := &fixtures[i]
		bindings[i].assertWrite(t, *f, 1)
		f.assertSessionLogs(t, recorder.logs.String(), ids[i], fixtures[1-i], ids[1-i])
	}
}

type observedRoleRepository struct {
	ports.AgentRoleRepository
	loaded chan context.Context
}

func (r observedRoleRepository) Load(ctx context.Context, name string) (*workflow.AgentRole, error) {
	role, err := r.AgentRoleRepository.Load(ctx, name)
	if err == nil {
		select {
		case r.loaded <- ctx:
		case <-ctx.Done():
		}
	}
	return role, err
}

func TestHTTPExecutionCapabilityCancellationReleasesToolResources(t *testing.T) {
	fixture := newExecutionCapabilityFixture(t, "cancel", false, capabilityScenario{policy: "cancel"})
	next := addCapabilityFixture(t, fixture.root, "fresh", false, capabilityScenario{roleName: "cancel"})
	roleRepo := observedRoleRepository{AgentRoleRepository: roles.NewFilesystemAgentRoleRepository(nil), loaded: make(chan context.Context, 3)}
	recorder := &executionCapabilityEventRecorder{fixtures: []executionCapabilityFixture{fixture, next}, blockTools: true}
	operations := capabilityOperations()
	toolEntered := make(chan struct{})
	toolCancelled := make(chan error, 1)
	operations.SetExecuteFunc(func(ctx context.Context, _ string, _ map[string]any) (*pluginmodel.OperationResult, error) {
		close(toolEntered)
		<-ctx.Done()
		toolCancelled <- ctx.Err()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base, stop := startCapabilityServe(t, fixture.storage, recorder, cli.WithExecutionSetupOptions(
		application.WithAgentRoleRepository(roleRepo),
		application.WithPluginProviders(application.PluginProviders{Operations: operations}),
	))
	defer stop()
	id := postRun(t, base, fixture.packName+"/"+fixture.workflowName)
	awaitCapability(t, ctx, fixture.provider.entered)
	awaitCapability(t, ctx, toolEntered)
	roleContexts := []context.Context{awaitCapability(t, ctx, roleRepo.loaded), awaitCapability(t, ctx, roleRepo.loaded)}
	binding := recorder.binding(t, id)
	session, ok := recorder.registry.Get(id)
	require.True(t, ok)
	running := capabilityStatus(t, ctx, base, id, "running")
	stream := capabilityStream(t, ctx, base, id)
	status, body := doConversationRequest(t, ctx, http.MethodDelete, base+"/api/executions/"+id, nil, nil)
	require.Equal(t, http.StatusNoContent, status)
	require.Empty(t, body)
	require.ErrorIs(t, awaitCapability(t, ctx, fixture.provider.cancelled), context.Canceled)
	require.ErrorIs(t, awaitCapability(t, ctx, toolCancelled), context.Canceled)
	for _, roleCtx := range roleContexts {
		awaitCapability(t, ctx, roleCtx.Done())
		require.ErrorIs(t, roleCtx.Err(), context.Canceled)
	}
	awaitCapability(t, ctx, binding.closed)
	binding.assertClosed(t, 1)
	binding.mu.Lock()
	call := binding.calls[0]
	binding.mu.Unlock()
	require.ErrorIs(t, call.err, context.Canceled)
	require.Equal(t, "capability_send", call.name)
	require.JSONEq(t, capabilityJSON(t, map[string]string{"message": fixture.toolCanary}), call.args)
	require.Len(t, operations.GetExecuteCalls(), 1)
	events := capabilityTerminalEvents(t, stream, id, "cancelled")

	terminal := capabilityStatus(t, ctx, base, id, "cancelled")
	state := capabilityState(t, fixture, id)
	require.Equal(t, workflow.StatusCancelled, state.Status)
	outcome, err := workflow.WorkflowOutcomeFromExecutionStatus(state.Status)
	require.NoError(t, err)
	require.Equal(t, workflow.WorkflowOutcomeCancellation, outcome)
	history, err := store.NewSQLiteHistoryStore(filepath.Join(fixture.storage, "history.db"))
	require.NoError(t, err)
	records, err := history.List(ctx, &workflow.HistoryFilter{WorkflowID: id})
	require.NoError(t, history.Close())
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "cancelled", records[0].Status)
	historyJSON := capabilityJSON(t, records)
	fixture.assertPrivate(t, historyJSON)
	next.assertAbsent(t, historyJSON)
	require.NoFileExists(t, fixture.toolMarker)
	require.NoFileExists(t, fixture.packMarker)
	fixture.assertRequests(t, recorder, 2)
	sources := []string{running, events, terminal, capabilityJSON(t, state), readCapabilityState(t, fixture.storage, id), string(readCapabilityTranscript(t, fixture.storage, id)), fmt.Sprint(session.Err()), call.args, call.result, call.err.Error()}
	next.assertAbsent(t, sources...)
	fixture.assertPrivate(t, sources...)
	// Reuse the same role reference to expose caching across cancelled sessions.
	rolePath := filepath.Join(fixture.root, "roles", "cancel", "AGENTS.md")
	require.NoError(t, os.Rename(filepath.Join(fixture.root, "roles", "fresh", "AGENTS.md"), rolePath))
	nextID := postRun(t, base, next.packName+"/"+next.workflowName)
	awaitCapability(t, ctx, roleRepo.loaded)
	require.NotEqual(t, id, nextID)
	awaitCapability(t, ctx, next.provider.entered)
	fresh := recorder.binding(t, nextID)
	require.NotSame(t, binding.ToolRouter, fresh.ToolRouter)
	awaitCapability(t, ctx, fresh.entered)
	close(fresh.release)
	awaitCapability(t, ctx, fresh.closed)
	require.Equal(t, "completed", waitForTerminalStatus(t, base, nextID))
	freshStatus := capabilityStatus(t, ctx, base, nextID, "completed")
	stop()
	freshState := capabilityState(t, next, nextID)
	linked := assertExecutionCapabilities(t, next, recorder, freshState)
	freshSources := append(linked.persistedCapabilitySources(t, ctx, next, freshState), freshStatus)
	fixture.assertAbsent(t, freshSources...)
	next.assertPrivate(t, freshSources...)
	fresh.mu.Lock()
	freshCall := fresh.calls[0]
	fresh.mu.Unlock()
	fixture.assertAbsent(t, freshCall.args, freshCall.result, fmt.Sprint(freshCall.err))
	binding.assertClosed(t, 1)
	require.Len(t, operations.GetExecuteCalls(), 1)
	logs := recorder.logs.String()
	fixture.assertSessionLogs(t, logs, id, next, nextID)
	next.assertSessionLogs(t, logs, nextID, fixture, id)
}
