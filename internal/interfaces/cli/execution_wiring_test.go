package cli

import (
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
	"os/exec"
	"path/filepath"
	"regexp"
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
	"github.com/awf-project/cli/internal/infrastructure/agents"
	infraconfig "github.com/awf-project/cli/internal/infrastructure/config"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/httpx"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunRejectsUnknownMCPProxyKeyAsUserError(t *testing.T) {
	configureExecutionWiringServeEnvironment(t, t.TempDir())
	dir, err := filepath.Abs("../../../tests/fixtures/mcp_proxy")
	require.NoError(t, err)
	t.Setenv("AWF_WORKFLOWS_PATH", dir)
	cmd := NewRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--storage", t.TempDir(), "run", "mcp-proxy-unknown-key-test", "--skip-plugins"})
	err = cmd.ExecuteContext(t.Context())
	var structured *domerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, domerrors.ErrorCodeUserMCPProxyUnknownKey, structured.Code)
	assert.Contains(t, structured.Message, "policy")
	var exit *exitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, ExitUser, exit.ExitCode())
}

func TestTerminalExecutionWiringPreservesCapabilities(t *testing.T) {
	t.Run("fresh run keeps command-owned pack authority", checkFreshRunWiring)
	t.Run("resume keeps persisted pack authority", checkResumeWiring)
}

func checkFreshRunWiring(t *testing.T) {
	checkTerminalWiring(t, "fresh-pack", executeFreshRunFixture)
}

func checkResumeWiring(t *testing.T) {
	checkTerminalWiring(t, "", executeResumeFixture)
}

func executeFreshRunFixture(t *testing.T, endpoint, dataRoot string, events *executionWiringEventPublisher, recorders *executionWiringRecorderFactory) *workflow.ExecutionContext {
	t.Helper()
	cfg := DefaultConfig()
	cfg.StoragePath = t.TempDir()
	packDir := filepath.Join(dataRoot, "awf", "workflow-packs", "fresh-pack")
	workflowDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	createPackManifest(t, packDir, "fresh-pack", "1.0.0", []string{"child"})
	createPackState(t, packDir, "fresh-pack", "1.0.0", true)
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "child.yaml"), []byte(terminalWiringChildYAML), 0o600))
	_, err := newPackDiscoverer().LoadWorkflow(t.Context(), "fresh-pack", "child")
	require.NoError(t, err)
	logger := testmocks.NewMockLogger()
	originalRecorderFactory := newRunRecorderFactory
	newRunRecorderFactory = func() ports.RecorderFactory { return recorders.create }
	t.Cleanup(func() { newRunRecorderFactory = originalRecorderFactory })
	cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
		return &PluginSystemResult{
			Service: application.NewPluginService(nil, nil, logger), EventPublisher: events, Cleanup: func() {},
		}, nil
	}
	setup, err := openRunSetup(t.Context(), cfg, logger, true)
	require.NoError(t, err)
	t.Cleanup(setup.cleanup)

	projectCfg := &infraconfig.ProjectConfig{Agents: map[string]infraconfig.AgentAlias{
		"probe": {Provider: "openai_compatible", Options: map[string]any{"base_url": endpoint, "model": "probe-model"}},
	}}
	parent := terminalWiringParentWorkflow()
	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow(parent.Name, parent)
	commandExecutor := testmocks.NewMockCommandExecutor()
	commandExecutor.SetCommandResult("true", &ports.CommandResult{ExitCode: 0})
	result, err := setup.build(
		t.Context(), projectCfg, "fresh-pack", repo, testmocks.NewMockStateStore(),
		commandExecutor,
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	t.Cleanup(result.Cleanup)

	execCtx, err := result.ExecService.RunWithWorkflowAndRunID(t.Context(), parent, nil, "fresh-terminal-wiring")
	require.NoError(t, err)
	require.NotEmpty(t, recorders.paths, "production fresh-run wiring must create a child recorder")
	assert.True(t, strings.HasPrefix(recorders.paths[0], filepath.Join(cfg.StoragePath, "transcripts")+string(filepath.Separator)))
	return execCtx
}

func executeResumeFixture(t *testing.T, endpoint, _ string, events *executionWiringEventPublisher, recorders *executionWiringRecorderFactory) *workflow.ExecutionContext {
	t.Helper()
	root := t.TempDir()
	workflowDir := filepath.Join(root, "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	configPath := filepath.Join(root, "config.yaml")
	configBody := fmt.Sprintf("agents:\n  probe:\n    provider: openai_compatible\n    options:\n      base_url: %q\n      model: probe-model\n", endpoint)
	require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "parent.yaml"), []byte(terminalWiringParentYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "child.yaml"), []byte(terminalWiringChildYAML), 0o600))
	t.Setenv("AWF_CONFIG_PATH", configPath)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowDir)

	cfg := DefaultConfig()
	cfg.StoragePath = filepath.Join(root, "storage")
	commandExecutor := testmocks.NewMockCommandExecutor()
	commandExecutor.SetCommandResult("true", &ports.CommandResult{ExitCode: 0})
	cfg.CommandExecutor = commandExecutor
	logger := testmocks.NewMockLogger()
	cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
		return &PluginSystemResult{
			Service: application.NewPluginService(nil, nil, logger), EventPublisher: events, Cleanup: func() {},
		}, nil
	}
	cfg.ExecutionSetupOptions = []application.SetupOption{
		application.WithRecorderFactory(recorders.create),
		application.WithTranscriptDir(filepath.Join(root, "child-transcripts")),
	}
	output := new(bytes.Buffer)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(output)
	cmd.SetErr(output)
	formatter := ui.NewFormatter(output, ui.FormatOptions{NoColor: true})

	facade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
	require.NoError(t, err)
	require.NotNil(t, facade)
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)
	session, err := facade.Run(t.Context(), ports.RunRequest{Identifier: "parent"})
	require.NoError(t, err)
	for range session.Events() {
	}
	require.NoError(t, session.Err())

	execCtx, err := store.NewJSONStore(filepath.Join(cfg.StoragePath, "states")).Load(t.Context(), session.ID())
	require.NoError(t, err)
	return execCtx
}

func startExecutionWiringAgent(t *testing.T) (*httptest.Server, <-chan map[string]any) {
	t.Helper()
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer request.Body.Close()
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err == nil {
			requests <- payload
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},"model":"probe-model"}`)
	}))
	t.Cleanup(server.Close)
	return server, requests
}

func checkTerminalWiring(t *testing.T, wantPack string, build func(*testing.T, string, string, *executionWiringEventPublisher, *executionWiringRecorderFactory) *workflow.ExecutionContext) {
	t.Helper()
	const roleCanary = "terminal-wiring-role-canary"
	t.Setenv("AWF_CONFIG_HOME", t.TempDir())
	dataRoot := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataRoot)
	rolesDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(rolesDir, "expert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(rolesDir, "expert", "AGENTS.md"), []byte(roleCanary), 0o600))
	t.Setenv("AWF_ROLES_PATH", rolesDir)

	server, requests := startExecutionWiringAgent(t)

	events := &executionWiringEventPublisher{}
	recorders := &executionWiringRecorderFactory{}
	execCtx := build(t, server.URL, dataRoot, events, recorders)
	require.NotNil(t, execCtx)
	assert.Equal(t, wantPack, execCtx.PackName)
	select {
	case payload := <-requests:
		encoded, err := json.Marshal(payload["messages"])
		require.NoError(t, err)
		assert.Contains(t, string(encoded), roleCanary)
		assert.NotEmpty(t, payload["tools"], "terminal builder must wire the tool proxy")
	case <-time.After(time.Second):
		t.Fatal("agent provider did not receive a request")
	}
	assert.NotEmpty(t, events.events)
	assert.NotEmpty(t, recorders.paths, "call_workflow must create a child recorder")
}

func TestServeExecutionWiringPreservesCapabilities(t *testing.T) {
	const roleCanary = "serve-wiring-role-canary"

	root := t.TempDir()
	dataRoot := filepath.Join(root, "data")
	storagePath := filepath.Join(root, "storage")
	configureExecutionWiringServeEnvironment(t, root)

	rolesDir := filepath.Join(root, "roles")
	require.NoError(t, os.MkdirAll(filepath.Join(rolesDir, "expert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(rolesDir, "expert", "AGENTS.md"), []byte(roleCanary), 0o600))
	t.Setenv("AWF_ROLES_PATH", rolesDir)

	agentServer, requests := startExecutionWiringAgent(t)

	configPath := filepath.Join(root, "project", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
	configBody := fmt.Sprintf("agents:\n  probe:\n    provider: openai_compatible\n    options:\n      base_url: %q\n      model: probe-model\n", agentServer.URL)
	require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))
	t.Setenv("AWF_CONFIG_PATH", configPath)

	packDir := filepath.Join(dataRoot, "awf", "workflow-packs", "serve-pack")
	workflowDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	createPackManifest(t, packDir, "serve-pack", "1.0.0", []string{"parent", "child"})
	createPackState(t, packDir, "serve-pack", "1.0.0", true)
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "parent.yaml"), []byte(terminalWiringParentYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "child.yaml"), []byte(terminalWiringChildYAML), 0o600))

	logger := testmocks.NewMockLogger()
	eventBus := pluginmgr.NewEventBus(logger)
	deliverer := &executionWiringEventDeliverer{}
	eventBus.Subscribe("observer", []string{"*"}, deliverer)
	originalInit := serveInitPluginSystem
	serveInitPluginSystem = func(context.Context, []string, string, string, ports.Logger) (*pluginmgr.SystemResult, error) {
		return &pluginmgr.SystemResult{
			Service:  application.NewPluginService(nil, nil, logger),
			EventBus: eventBus,
			Cleanup:  func() { _ = eventBus.Close() },
		}, nil
	}
	t.Cleanup(func() { serveInitPluginSystem = originalInit })

	cfg := DefaultConfig()
	cfg.StoragePath = storagePath
	output := new(bytes.Buffer)
	cmd := newServeCommand(cfg)
	cmd.SetOut(output)
	cmd.SetErr(output)
	baseURL, client, stop := startExecutionWiringServe(t, cmd)
	parentRunID := postExecutionWiringRun(t, client, baseURL, "serve-pack/parent", map[string]any{})
	transcriptDir := filepath.Join(storagePath, "transcripts")
	require.Equal(t, string(ports.RunStateCompleted), waitExecutionWiringStatus(t, client, baseURL, parentRunID, transcriptDir, roleCanary))

	execCtx, err := store.NewJSONStore(filepath.Join(storagePath, "states")).Load(t.Context(), parentRunID)
	require.NoError(t, err)
	require.NotNil(t, execCtx)
	assert.Equal(t, "serve-pack", execCtx.PackName)

	select {
	case payload := <-requests:
		encoded, err := json.Marshal(payload["messages"])
		require.NoError(t, err)
		assert.Contains(t, string(encoded), roleCanary)
		assert.NotEmpty(t, payload["tools"], "serve builder must wire the tool proxy")
	case <-time.After(time.Second):
		t.Fatal("served agent provider did not receive a request")
	}
	// Shutdown drains queued callbacks, including any late duplicates.
	stop()
	var lifecycle []string
	for _, event := range deliverer.snapshot() {
		if event.Metadata["workflow_id"] == parentRunID && strings.HasPrefix(event.Type, "workflow.") {
			lifecycle = append(lifecycle, event.Type)
		}
	}
	require.Equal(t, []string{workflow.EventWorkflowStarted, workflow.EventWorkflowCompleted}, lifecycle)
	assertExecutionWiringOutputSafe(t, output.String(), transcriptDir, roleCanary)
	assertServeChildTranscript(t, transcriptDir, parentRunID)
}

func assertServeChildTranscript(t *testing.T, dir, parentRunID string) {
	t.Helper()
	require.Equal(t, filepath.Base(parentRunID), parentRunID)
	parentPath := filepath.Join(dir, parentRunID+".jsonl")
	parent := waitExecutionWiringTranscript(t, parentPath, transcript.EventTypeStepCallWorkflowCompleted, "child")
	var started, completed []*transcript.ExchangeEvent
	for i := range parent {
		event := &parent[i]
		if event.Type == transcript.EventTypeStepCallWorkflowStarted {
			started = append(started, event)
		}
		if event.Type == transcript.EventTypeStepCallWorkflowCompleted {
			completed = append(completed, event)
		}
	}
	require.Len(t, started, 1)
	require.Len(t, completed, 1)
	childRunID := started[0].ChildRunID
	require.NotEmpty(t, childRunID)
	require.NotEqual(t, parentRunID, childRunID)
	for _, event := range []*transcript.ExchangeEvent{started[0], completed[0]} {
		assert.Equal(t, parentRunID, event.RunID)
		require.Equal(t, childRunID, event.ChildRunID)
		payload, ok := event.Payload.(*transcript.StepPayload)
		require.True(t, ok)
		assert.Equal(t, "child", payload.Name)
		assert.Equal(t, string(workflow.StepTypeCallWorkflow), payload.Kind)
		assert.Empty(t, payload.Error)
	}

	require.Equal(t, filepath.Base(childRunID), childRunID)
	childPath := filepath.Join(dir, childRunID+".jsonl")
	require.NotEqual(t, parentPath, childPath)
	child := waitExecutionWiringTranscript(t, childPath, transcript.EventTypeStepCompleted, "command")
	parentInfo, err := os.Stat(filepath.Clean(parentPath))
	require.NoError(t, err)
	childInfo, err := os.Stat(filepath.Clean(childPath))
	require.NoError(t, err)
	require.False(t, os.SameFile(parentInfo, childInfo), "parent and child must have separate transcript files")

	var commandCompleted []*transcript.ExchangeEvent
	for i := range child {
		event := &child[i]
		if event.Type == transcript.EventTypeStepCompleted && event.Path == "command" {
			commandCompleted = append(commandCompleted, event)
		}
	}
	require.NotEmpty(t, commandCompleted)
	for _, event := range commandCompleted {
		assert.Equal(t, childRunID, event.RunID)
		assert.Equal(t, parentRunID, event.ParentRunID)
		payload, ok := event.Payload.(*transcript.StepPayload)
		require.True(t, ok)
		assert.Equal(t, string(workflow.StatusCompleted), payload.Status)
		assert.Empty(t, payload.Error)
	}
}

func waitExecutionWiringTranscript(t *testing.T, path string, wantType transcript.EventType, wantPath string) []transcript.ExchangeEvent {
	t.Helper()
	var events []transcript.ExchangeEvent
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
			return false
		}
		lines := bytes.Split(data[:len(data)-1], []byte("\n"))
		events = make([]transcript.ExchangeEvent, len(lines))
		found := false
		for i, line := range lines {
			if json.Unmarshal(line, &events[i]) != nil {
				return false
			}
			if events[i].Type == wantType && events[i].Path == wantPath {
				found = true
			}
		}
		return found
	}, 5*time.Second, 10*time.Millisecond, "waiting for complete transcript with %s at %s", wantType, wantPath)
	return events
}

func TestServeExecutionWiringPreservesFailureContracts(t *testing.T) {
	const (
		projectCanary    = "serve-project-reference-canary"
		pathCanary       = "SECRET_serve-storage-path-canary"
		pluginCanary     = "serve-plugin-canary"
		inputCanary      = "serve-workflow-input-canary"
		transcriptCanary = "serve-transcript-canary"
	)

	t.Run("plugin initialization error degrades gracefully", func(t *testing.T) {
		root := t.TempDir()
		configureExecutionWiringServeEnvironment(t, root)
		originalInit := serveInitPluginSystem
		serveInitPluginSystem = func(context.Context, []string, string, string, ports.Logger) (*pluginmgr.SystemResult, error) {
			return nil, errors.New(pluginCanary)
		}
		t.Cleanup(func() { serveInitPluginSystem = originalInit })
		output := new(bytes.Buffer)
		cmd := NewServeCommand()
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetOut(output)
		cmd.SetErr(output)
		_, _, stop := startExecutionWiringServe(t, cmd)
		stop()
		assertExecutionWiringOutputSafe(t, output.String(), projectCanary, pathCanary, pluginCanary, inputCanary, transcriptCanary)
		assert.NotContains(t, output.String(), "serve: failed to initialize plugins:")
	})

	for _, scenario := range []struct {
		name        string
		serviceOnly bool
	}{
		{name: "service-only initialization remains valid", serviceOnly: true},
		{name: "absent plugin directory"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			configureExecutionWiringServeEnvironment(t, root)
			t.Setenv("AWF_WORKFLOWS_PATH", root)
			pluginDir := filepath.Join(root, "plugins")
			t.Setenv("AWF_PLUGINS_PATH", pluginDir)
			require.NoError(t, os.WriteFile(filepath.Join(root, "child.yaml"), []byte(terminalWiringChildYAML), 0o600))
			var initializedDirs []string
			cleanupCalls := 0
			if scenario.serviceOnly {
				require.NoError(t, os.Mkdir(pluginDir, 0o700))
				originalInit := serveInitPluginSystem
				serveInitPluginSystem = func(_ context.Context, dirs []string, _, _ string, logger ports.Logger) (*pluginmgr.SystemResult, error) {
					initializedDirs = slices.Clone(dirs)
					return &pluginmgr.SystemResult{
						Service: application.NewPluginService(nil, nil, logger),
						Cleanup: func() { cleanupCalls++ },
					}, nil
				}
				t.Cleanup(func() { serveInitPluginSystem = originalInit })
			} else {
				require.NoDirExists(t, pluginDir)
			}
			cfg := DefaultConfig()
			cfg.StoragePath = filepath.Join(root, "storage")
			base, client, stop := startExecutionWiringServe(t, newServeCommand(cfg))
			id := postExecutionWiringRun(t, client, base, "local/child", map[string]any{})
			require.Equal(t, string(ports.RunStateCompleted), waitExecutionWiringStatus(t, client, base, id))
			stop()
			if scenario.serviceOnly {
				require.Equal(t, []string{pluginDir}, initializedDirs)
				require.Equal(t, 1, cleanupCalls)
			}
		})
	}

	t.Run("post-acquisition alias error preserves identity and cleanup", func(t *testing.T) {
		root := t.TempDir()
		configureExecutionWiringServeEnvironment(t, root)
		configPath := filepath.Join(root, pathCanary, "config.yaml")
		localPath := filepath.Join(filepath.Dir(configPath), "config.local.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
		require.NoError(t, os.WriteFile(configPath, []byte("project_reference: "+projectCanary+"\n"), 0o600))
		require.NoError(t, os.WriteFile(localPath, []byte("agents: [x]"), 0o600))
		t.Setenv("AWF_CONFIG_PATH", configPath)

		pluginCleanupCalls := 0
		tracerCleanupCalls := 0
		auditWriter := &executionWiringAuditWriter{}
		history := &executionWiringHistoryStore{}
		deps := defaultServeDependencies()
		deps.initPlugins = func(context.Context, []string, string, string, ports.Logger) (*pluginmgr.SystemResult, error) {
			return &pluginmgr.SystemResult{
				Service: application.NewPluginService(nil, nil, testmocks.NewMockLogger()),
				Cleanup: func() { pluginCleanupCalls++ },
			}, nil
		}
		deps.newTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
			return ports.NopTracer{}, func() { tracerCleanupCalls++ }, nil
		}
		deps.newAudit = func() (ports.AuditTrailWriter, func(), error) {
			return auditWriter, func() { _ = auditWriter.Close() }, nil
		}
		deps.openHistory = func(string) (ports.HistoryStore, error) { return history, nil }
		output := new(bytes.Buffer)
		cmd := newServeCommandWithDependencies(DefaultConfig(), deps)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetOut(output)
		cmd.SetErr(output)
		err := cmd.ExecuteContext(t.Context())

		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "config error: "))
		var cfgErr *infraconfig.ConfigError
		require.ErrorAs(t, err, &cfgErr)
		assert.Equal(t, "parse", cfgErr.Op)
		assert.Equal(t, localPath, cfgErr.Path)
		require.NotNil(t, cfgErr.Cause)
		assert.ErrorIs(t, err, cfgErr.Cause)
		_, secondErr := agents.LoadAliases(&infraconfig.ProjectConfig{})
		var secondCfgErr *infraconfig.ConfigError
		require.ErrorAs(t, secondErr, &secondCfgErr)
		assert.NotSame(t, cfgErr.Cause, secondCfgErr.Cause)
		assert.Equal(t, 1, pluginCleanupCalls)
		assert.Equal(t, 1, tracerCleanupCalls)
		assert.Equal(t, 1, auditWriter.closeCount())
		assert.Equal(t, 1, history.CloseCount())
		assertExecutionWiringOutputSafe(t, output.String(), projectCanary, pathCanary, pluginCanary, inputCanary, transcriptCanary)
	})
}

func TestExecutionWiringPreservesCapabilitiesAcrossCommands(t *testing.T) {
	for _, mode := range []string{"run", "serve", "resume"} {
		t.Run(mode, func(t *testing.T) {
			isolatedExecutionWiringCommand(t, mode, nil)
		})
	}
}

func TestExecutionWiringPreservesProviderErrorsAcrossCommands(t *testing.T) {
	sentinel := errors.New("provider transport failure")
	for _, mode := range []string{"run", "serve", "resume"} {
		t.Run(mode, func(t *testing.T) {
			isolatedExecutionWiringCommand(t, mode, sentinel)
		})
	}
}

// The command fixtures observe process-wide logging and lifecycle factories.
// Isolate each scenario so those observations cannot affect other commands.
func isolatedExecutionWiringCommand(t *testing.T, mode string, sentinel error) {
	t.Helper()
	const childKey = "AWF_EXECUTION_WIRING_TEST_CHILD"
	if os.Getenv(childKey) == t.Name() {
		checkExecutionWiringCommand(t, mode, sentinel)
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	parts := strings.Split(t.Name(), "/")
	for i := range parts {
		parts[i] = "^" + regexp.QuoteMeta(parts[i]) + "$"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run="+strings.Join(parts, "/"), "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), childKey+"="+t.Name())
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "isolated scenario timed out: %s", output)
	require.NoError(t, err, "isolated scenario failed: %s", output)
	assert.Contains(t, string(output), "--- PASS: "+t.Name())
}

type executionWiringDoer func(*http.Request) (*http.Response, error)

func (do executionWiringDoer) Do(req *http.Request) (*http.Response, error) {
	return do(req)
}

const (
	wiringPack       = "probe-pack"
	wiringRole       = "private-role-canary"
	wiringArgument   = "private-tool-argument"
	wiringResult     = "private-tool-result"
	wiringCredential = "private-credential"
	wiringPayload    = "private-provider-payload"
	wiringPersisted  = "private-persisted-input"
	wiringProxy      = "intercept_builtins"
	wiringSecret     = "SECRET_independent-canary"
)

func checkExecutionWiringCommand(t *testing.T, mode string, sentinel error) {
	t.Helper()
	canaries := []string{wiringRole, wiringArgument, wiringResult, wiringCredential, wiringPayload, wiringPersisted, wiringProxy, wiringSecret}
	root := t.TempDir()
	output := new(bytes.Buffer)
	logPath := filepath.Join(root, "command.log")
	logFile, err := os.Create(logPath)
	require.NoError(t, err)
	previous := chiMiddleware.DefaultLogger
	chiMiddleware.DefaultLogger = chiMiddleware.RequestLogger(&chiMiddleware.DefaultLogFormatter{
		Logger:  log.New(logFile, "", log.LstdFlags),
		NoColor: true,
	})
	t.Cleanup(func() {
		chiMiddleware.DefaultLogger = previous
		assert.NoError(t, logFile.Close())
	})

	cfg, packDir, entered, unblock := prepareExecutionWiringCommand(t, root, mode, sentinel)
	states := store.NewJSONStore(filepath.Join(cfg.StoragePath, "states"))
	id, runErr := executeWiringCommand(t, cfg, states, packDir, mode, sentinel, entered, unblock, output, canaries)
	logs, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assertExecutionWiringOutputSafe(t, string(logs), canaries...)
	if mode == "serve" {
		assert.Contains(t, string(logs), "/api/workflows/"+wiringPack+"/parent/run")
	} else {
		assert.Contains(t, output.String(), "executing agent step")
	}
	assertExecutionWiringOutputSafe(t, output.String(), canaries...)
	assertExecutionWiringOutputSafe(t, fmt.Sprint(runErr), canaries...)
	state, err := states.Load(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, wiringPack, state.PackName)
	if mode == "resume" {
		assert.Equal(t, wiringPersisted, state.GetInputs()["saved"])
		assert.Equal(t, "other-pack", state.GetInputs()["pack"])
	}
	prepared, found := state.GetStepState("prepare")
	require.True(t, found)
	assert.Equal(t, workflow.StatusCompleted, prepared.Status)
	assert.Equal(t, "ready", strings.TrimSpace(prepared.Output))
	probe, found := state.GetStepState("probe")
	require.True(t, found)
	if sentinel != nil {
		assert.ErrorIs(t, runErr, sentinel)
		assert.Equal(t, workflow.StatusFailed, state.Status)
		assert.Equal(t, workflow.StatusFailed, probe.Status)
		assertExecutionWiringOutputSafe(t, probe.Error, canaries...)
	} else {
		assert.NoError(t, runErr)
		assert.Equal(t, workflow.StatusCompleted, state.Status)
		assert.Equal(t, "ok", probe.Output)
	}
}

func prepareExecutionWiringCommand(t *testing.T, root, mode string, sentinel error) (*Config, string, <-chan string, func()) {
	t.Helper()
	t.Chdir(root)
	configureExecutionWiringServeEnvironment(t, root)
	t.Setenv("AWF_ROLES_PATH", root)
	t.Setenv("AWF_AUDIT_LOG", filepath.Join(root, "audit.jsonl"))
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(root, "local"))
	t.Setenv("AWF_CONFIG_PATH", filepath.Join(root, "config.yaml"))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	require.NoError(t, os.Mkdir(filepath.Join(root, "expert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "expert", "AGENTS.md"), []byte(wiringRole), 0o600))
	require.NoError(t, os.WriteFile(wiringArgument, []byte(wiringResult), 0o600))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer req.Body.Close()
		body, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), wiringResult) {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"read-file","type":"function","function":{"name":"Read","arguments":"{\"path\":\"`+wiringArgument+`\"}"}}]}}]}`)
	}))
	t.Cleanup(server.Close)
	config := fmt.Sprintf("agents:\n  probe:\n    provider: openai_compatible\n    options:\n      base_url: %q\n      model: probe-model\n      api_key: %q\n", server.URL, wiringCredential)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte(config), 0o600))
	packDir := filepath.Join(root, "data", "awf", "workflow-packs", wiringPack)
	dir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	createPackManifest(t, packDir, wiringPack, "1.0.0", []string{"parent", "child"})
	createPackState(t, packDir, wiringPack, "1.0.0", true)
	parent := strings.Replace(terminalWiringParentYAML, "initial: probe", `initial: prepare
  prepare:
    type: step
    command: echo ready
    on_success: probe`, 1)
	parent = strings.Replace(parent, "test terminal wiring", wiringPayload+" "+wiringSecret, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "parent.yaml"), []byte(parent), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(terminalWiringChildYAML), 0o600))

	cfg := DefaultConfig()
	cfg.StoragePath = filepath.Join(root, "storage")
	cfg.Verbose = true

	entered := make(chan string, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	if mode != "serve" || sentinel == nil {
		unblock()
	}
	cfg.ExecutionSetupOptions = append(cfg.ExecutionSetupOptions, application.WithExecutionHTTPClientOptions(
		httpx.WithDoerDecorator(func(next httpx.HTTPDoer) httpx.HTTPDoer {
			return executionWiringDoer(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.String() != server.URL+"/chat/completions" {
					return next.Do(req)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				if !bytes.Contains(body, []byte(wiringResult)) {
					return next.Do(req)
				}
				select {
				case entered <- string(body) + " " + req.Header.Get("Authorization"):
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				if sentinel != nil {
					return nil, sentinel
				}
				return next.Do(req)
			})
		}),
	))

	return cfg, packDir, entered, unblock
}

func executeWiringCommand(t *testing.T, cfg *Config, states *store.JSONStore, packDir, mode string, sentinel error, entered <-chan string, unblock func(), output *bytes.Buffer, canaries []string) (string, error) {
	t.Helper()
	var cleanup []string
	var mu sync.Mutex
	record := func(name string) func() {
		return func() {
			mu.Lock()
			defer mu.Unlock()
			cleanup = append(cleanup, name)
		}
	}
	tracer := func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
		return ports.NopTracer{}, record("tracer"), nil
	}
	cfg.pluginSystemInitializer = func(_ context.Context, _ *Config, logger ports.Logger) (*PluginSystemResult, error) {
		return &PluginSystemResult{Service: application.NewPluginService(nil, nil, logger), Cleanup: record("plugins")}, nil
	}
	cfg.ExecutionSetupOptions = append(cfg.ExecutionSetupOptions, application.WithHTTPToolRouterDecorator(
		func(_ string, router ports.ToolRouter, closeRouter func() error) (ports.ToolRouter, func() error) {
			return router, func() error {
				defer record("router")()
				return closeRouter()
			}
		},
	))

	var id string
	var runErr error
	if mode == "serve" {
		registries := make(chan *application.SessionRegistry, 1)
		cfg.ObserveHTTPRegistry = func(reg *application.SessionRegistry) { registries <- reg }
		deps := defaultServeDependencies()
		deps.newTracer = tracer
		deps.newAudit = func() (ports.AuditTrailWriter, func(), error) {
			return &executionWiringAuditWriter{}, record("audit"), nil
		}
		deps.initPlugins = func(_ context.Context, _ []string, _, _ string, logger ports.Logger) (*pluginmgr.SystemResult, error) {
			return &pluginmgr.SystemResult{Service: application.NewPluginService(nil, nil, logger), Cleanup: record("plugins")}, nil
		}
		deps.openHistory = func(string) (ports.HistoryStore, error) {
			return &executionWiringHistoryStore{onClose: record("history")}, nil
		}
		cmd := newServeCommandWithDependencies(cfg, deps)
		cmd.SetOut(output)
		cmd.SetErr(output)
		base, client, stop := startExecutionWiringServe(t, cmd)
		defer unblock()
		id = postExecutionWiringRun(t, client, base, wiringPack+"/parent", map[string]any{})
		var session ports.RunSession
		assertExecutionWiringRequest(t, entered)
		if sentinel != nil {
			select {
			case registry := <-registries:
				var found bool
				session, found = registry.Get(id)
				require.True(t, found)
				unblock()
			default:
				t.Fatal("serve did not expose its session registry before listening")
			}
		}
		status := waitExecutionWiringStatus(t, client, base, id, append(canaries, "provider transport failure")...)
		if sentinel != nil {
			assert.Equal(t, "failed", status)
			require.Eventually(t, func() bool { return session.Err() != nil }, 5*time.Second, 10*time.Millisecond)
			runErr = session.Err()
		} else {
			assert.Equal(t, "completed", status)
		}
		stop()
		assert.Equal(t, []string{"router", "history", "tracer", "audit", "plugins"}, cleanup)
	} else {
		var cmd *cobra.Command
		if mode == "resume" {
			id = "failed-checkpoint"
			saved := workflow.NewExecutionContext(id, "parent")
			saved.PackName, saved.PackDir = wiringPack, packDir
			saved.Status, saved.CurrentStep = workflow.StatusFailed, "prepare"
			saved.SetStepState("prepare", workflow.StepState{Name: "prepare", Status: workflow.StatusFailed, ExitCode: 1})
			saved.SetInput("saved", wiringPersisted)
			require.NoError(t, states.Save(t.Context(), saved))
			oldAudit, oldTranscript := newResumeAuditWriter, wireResumeTranscript
			t.Cleanup(func() { newResumeAuditWriter, wireResumeTranscript = oldAudit, oldTranscript })
			newResumeAuditWriter = func() (ports.AuditTrailWriter, func(), error) {
				return &executionWiringAuditWriter{}, record("audit"), nil
			}
			wireResumeTranscript = func(runID, storage string) (ports.Recorder, func() error, error) {
				recorder, closeTranscript, err := oldTranscript(runID, storage)
				return recorder, func() error {
					defer record("transcript")()
					return closeTranscript()
				}, err
			}
			old := newResumeTracer
			newResumeTracer = tracer
			t.Cleanup(func() { newResumeTracer = old })
			cmd = newResumeCommand(cfg)
			cmd.SetArgs([]string{id, "--input", "pack=other-pack"})
		} else {
			old := newRunTracer
			newRunTracer = tracer
			t.Cleanup(func() { newRunTracer = old })
			cmd = newRunCommand(cfg)
			cmd.SetArgs([]string{wiringPack + "/parent"})
		}
		cmd.SetOut(output)
		cmd.SetErr(output)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		runErr = cmd.ExecuteContext(t.Context())
		if sentinel != nil {
			var exit *exitError
			if assert.ErrorAs(t, runErr, &exit) {
				assert.Equal(t, 3, exit.ExitCode())
			}
		}
		if mode == "resume" {
			assert.Equal(t, []string{"router", "plugins", "audit", "transcript", "tracer"}, cleanup)
		} else {
			assert.Equal(t, []string{"router", "plugins", "tracer"}, cleanup)
			ids, err := states.List(t.Context())
			require.NoError(t, err)
			for _, candidate := range ids {
				saved, err := states.Load(t.Context(), candidate)
				require.NoError(t, err)
				if saved.WorkflowName == "parent" {
					require.Empty(t, id)
					id = candidate
				}
			}
			require.NotEmpty(t, id)
		}
		assertExecutionWiringRequest(t, entered)
	}

	return id, runErr
}

func assertExecutionWiringRequest(t *testing.T, entered <-chan string) {
	t.Helper()
	select {
	case request := <-entered:
		for _, value := range []string{wiringRole, wiringArgument, wiringResult, wiringCredential, wiringPayload, wiringSecret} {
			assert.Contains(t, request, value)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not receive the tool result")
	}
}

type executionWiringEventDeliverer struct {
	mu     sync.Mutex
	events []*pluginmodel.DomainEvent
}

func (d *executionWiringEventDeliverer) DeliverEvent(_ context.Context, event *pluginmodel.DomainEvent) ([]*pluginmodel.DomainEvent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, event)
	return []*pluginmodel.DomainEvent{}, nil
}

func (d *executionWiringEventDeliverer) snapshot() []*pluginmodel.DomainEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.events)
}

func configureExecutionWiringServeEnvironment(t *testing.T, root string) {
	t.Helper()
	t.Setenv("AWF_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
}

func startExecutionWiringServe(t *testing.T, cmd *cobra.Command) (string, *http.Client, func()) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	ctx, cancel := context.WithCancel(t.Context())
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--host", "127.0.0.1", "--port", fmt.Sprint(port)})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case serveErr := <-done:
				require.NoError(t, serveErr)
			case <-time.After(5 * time.Second):
				t.Fatal("serve command did not stop")
			}
		})
	}
	t.Cleanup(stop)
	// Keep spare connections from the shared transport out of server shutdown.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/docs", http.NoBody)
		if reqErr != nil {
			return false
		}
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)
	return baseURL, client, stop
}

func postExecutionWiringRun(t *testing.T, client *http.Client, baseURL, identifier string, inputs map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"inputs": inputs})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/workflows/"+identifier+"/run", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	var response struct {
		Body struct {
			ExecutionID string `json:"execution_id"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &response))
	require.NotEmpty(t, response.Body.ExecutionID)
	return response.Body.ExecutionID
}

func waitExecutionWiringStatus(t *testing.T, client *http.Client, baseURL, executionID string, forbidden ...string) string {
	t.Helper()
	var status string
	var terminalBody []byte
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/executions/"+executionID, http.NoBody)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var response struct {
			Body struct {
				Status string `json:"status"`
			} `json:"body"`
		}
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil || json.Unmarshal(body, &response) != nil {
			return false
		}
		terminalBody = body
		status = response.Body.Status
		return status == "completed" || status == "failed" || status == "cancelled"
	}, 30*time.Second, 50*time.Millisecond)
	assertExecutionWiringOutputSafe(t, string(terminalBody), forbidden...)
	return status
}

func assertExecutionWiringOutputSafe(t *testing.T, output string, canaries ...string) {
	t.Helper()
	for _, canary := range canaries {
		assert.NotContains(t, output, canary)
	}
}

const terminalWiringParentYAML = `name: parent
version: "1.0.0"
states:
  initial: probe
  probe:
    type: agent
    provider: probe
    role: expert
    prompt: test terminal wiring
    mcp_proxy:
      enable: true
      intercept_builtins: true
    on_success: child
  child:
    type: call_workflow
    workflow: child
    on_success: done
  done:
    type: terminal
    status: success
`

const terminalWiringChildYAML = `name: child
version: "1.0.0"
states:
  initial: command
  command:
    type: step
    command: "true"
    on_success: done
  done:
    type: terminal
    status: success
`

func terminalWiringParentWorkflow() *workflow.Workflow {
	return &workflow.Workflow{
		Name: "parent", Initial: "probe",
		Steps: map[string]*workflow.Step{
			"probe": {
				Name: "probe", Type: workflow.StepTypeAgent, OnSuccess: "child",
				Agent:    &workflow.AgentConfig{Provider: "probe", Prompt: "test terminal wiring", Role: "expert"},
				MCPProxy: &workflow.MCPProxyConfig{Enable: true, InterceptBuiltins: true},
			},
			"child": {Name: "child", Type: workflow.StepTypeCallWorkflow, CallWorkflow: &workflow.CallWorkflowConfig{Workflow: "child"}, OnSuccess: "done"},
			"done":  {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func TestTerminalExecutionWiringPreservesFailureContracts(t *testing.T) {
	const (
		configCanary  = "SECRET_terminal-config-canary"
		projectCanary = "terminal-project-reference-canary"
		pluginCanary  = "terminal-plugin-canary"
		inputCanary   = "terminal-input-canary"
	)

	t.Run("resume keeps existing options when transcript storage is unavailable", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "transcripts"), nil, 0o600))
		logger := testmocks.NewMockLogger()
		resources := &resumeResources{}
		opts := []application.SetupOption{application.WithTracer(ports.NopTracer{})}

		got, recorder := resources.withTranscript(opts, logger, root)

		require.Len(t, got, 1)
		assert.Same(t, &opts[0], &got[0])
		assert.Nil(t, recorder)
		assert.Nil(t, resources.transcriptCleanup)
		warnings := logger.GetMessagesByLevel("WARN")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Msg, "transcripts disabled")
	})

	t.Run("service-only run needs no plugin cleanup callback", func(t *testing.T) {
		cfg := DefaultConfig()
		history := &executionWiringHistoryStore{}
		logger := testmocks.NewMockLogger()
		cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
			return &PluginSystemResult{Service: application.NewPluginService(nil, nil, logger)}, nil
		}
		setup, err := openRunSetupWithHistoryStore(t.Context(), cfg, logger, true, func(string) (ports.HistoryStore, error) { return history, nil })
		require.NoError(t, err)
		require.NotNil(t, setup.plugins)
		require.Nil(t, setup.plugins.Cleanup)
		setup.cleanup()
		setup.cleanup()
		assert.Equal(t, 1, history.CloseCount())
	})

	t.Run("run plugin initializer failure leaves no partial setup", func(t *testing.T) {
		root := t.TempDir()
		cfg := DefaultConfig()
		cfg.StoragePath = filepath.Join(root, "storage", configCanary)
		history := &executionWiringHistoryStore{}
		sentinel := errors.New(pluginCanary)
		partialCleanupCalls := 0
		cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
			return &PluginSystemResult{Cleanup: func() { partialCleanupCalls++ }}, sentinel
		}
		logger := testmocks.NewMockLogger()

		setup, err := openRunSetupWithHistoryStore(t.Context(), cfg, logger, true, func(string) (ports.HistoryStore, error) {
			return history, nil
		})

		assert.Nil(t, setup)
		require.ErrorIs(t, err, sentinel)
		assert.True(t, strings.HasPrefix(err.Error(), "failed to initialize plugins: "))
		assert.Zero(t, partialCleanupCalls, "run does not acquire a partial plugin result")
		assert.Equal(t, 1, history.CloseCount(), "plugin initialization failure closes acquired history once")
		logged := fmt.Sprint(logger.GetMessages())
		for _, canary := range []string{configCanary, projectCanary, pluginCanary, inputCanary} {
			assert.NotContains(t, logged, canary)
		}
	})

	t.Run("run alias failure retains configuration identity and command cleanup", func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "project", "config.yaml")
		localPath := filepath.Join(filepath.Dir(configPath), "config.local.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
		require.NoError(t, os.WriteFile(configPath, []byte("project_reference: "+projectCanary+"\n"), 0o600))
		require.NoError(t, os.WriteFile(localPath, []byte("agents: [x]"), 0o600))
		t.Setenv("AWF_CONFIG_HOME", t.TempDir())
		t.Setenv("AWF_CONFIG_PATH", configPath)

		cfg := DefaultConfig()
		cfg.StoragePath = filepath.Join(root, "storage")
		logger := testmocks.NewMockLogger()
		history := &executionWiringHistoryStore{}
		setup, err := openRunSetupWithHistoryStore(t.Context(), cfg, logger, false, func(string) (ports.HistoryStore, error) {
			return history, nil
		})
		require.NoError(t, err)
		result, buildErr := setup.build(
			t.Context(), &infraconfig.ProjectConfig{}, inputCanary,
			testmocks.NewMockWorkflowRepository(), testmocks.NewMockStateStore(), testmocks.NewMockCommandExecutor(),
		)

		assert.Nil(t, result)
		require.Error(t, buildErr)
		assert.True(t, strings.HasPrefix(buildErr.Error(), "config error: "))
		var cfgErr *infraconfig.ConfigError
		require.ErrorAs(t, buildErr, &cfgErr)
		assert.Equal(t, "parse", cfgErr.Op)
		assert.Equal(t, localPath, cfgErr.Path)
		require.NotNil(t, cfgErr.Cause)
		assert.ErrorIs(t, buildErr, cfgErr.Cause)

		_, secondErr := agents.LoadAliases(&infraconfig.ProjectConfig{})
		var secondCfgErr *infraconfig.ConfigError
		require.ErrorAs(t, secondErr, &secondCfgErr)
		assert.NotSame(t, cfgErr.Cause, secondCfgErr.Cause)

		setup.cleanup()
		setup.cleanup()
		assert.Equal(t, 1, history.CloseCount(), "pre-transfer run cleanup closes history exactly once")
		for _, canary := range []string{configCanary, projectCanary, pluginCanary, inputCanary} {
			assert.NotContains(t, fmt.Sprint(logger.GetMessages()), canary)
		}
	})

	for _, tt := range []struct {
		name       string
		wantError  string
		wantEvents []string
		sentinel   error
	}{
		{
			name:       "resume plugin initializer error returns idempotent cleanup",
			sentinel:   errors.New(pluginCanary),
			wantEvents: []string{"plugin.cleanup", "tracer.shutdown"},
		},
		{
			name:       "resume nil plugin success retains missing-system error",
			wantError:  "failed to initialize plugins: missing plugin system",
			wantEvents: []string{"tracer.shutdown"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte("project_reference: "+projectCanary+"\n"), 0o600))
			t.Setenv("AWF_CONFIG_HOME", t.TempDir())
			t.Setenv("AWF_CONFIG_PATH", configPath)
			t.Setenv("XDG_DATA_HOME", t.TempDir())

			var eventMu sync.Mutex
			var events []string
			addEvent := func(event string) {
				eventMu.Lock()
				defer eventMu.Unlock()
				events = append(events, event)
			}
			originalTracer := newResumeTracer
			newResumeTracer = func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error) {
				return ports.NopTracer{}, func() { addEvent("tracer.shutdown") }, nil
			}
			t.Cleanup(func() { newResumeTracer = originalTracer })

			cfg := DefaultConfig()
			cfg.StoragePath = filepath.Join(root, "storage")
			history := &executionWiringHistoryStore{onClose: func() { addEvent("history.close") }}
			if tt.sentinel != nil {
				cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
					return &PluginSystemResult{Cleanup: func() { addEvent("plugin.cleanup") }}, tt.sentinel
				}
			} else {
				cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
					return nil, nil
				}
			}
			output := new(bytes.Buffer)
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(output)
			cmd.SetErr(output)
			formatter := ui.NewFormatter(output, ui.FormatOptions{NoColor: true})

			facade, cleanup, err := buildResumeFacadeWithHistoryStore(cmd, cfg, formatter, func(string) (ports.HistoryStore, error) {
				return history, nil
			})

			assert.Nil(t, facade)
			require.NotNil(t, cleanup)
			if tt.sentinel != nil {
				require.ErrorIs(t, err, tt.sentinel)
				assert.True(t, strings.HasPrefix(err.Error(), "failed to initialize plugins: "))
			} else {
				assert.EqualError(t, err, tt.wantError)
			}
			cleanup()
			cleanup()
			eventMu.Lock()
			assert.Equal(t, append([]string{"history.close"}, tt.wantEvents...), append([]string(nil), events...))
			eventMu.Unlock()
			assert.Equal(t, 1, history.CloseCount(), "resume pre-transfer cleanup closes history exactly once")
			for _, canary := range []string{configCanary, projectCanary, pluginCanary, inputCanary} {
				assert.NotContains(t, output.String(), canary)
			}
		})
	}
}

type executionWiringHistoryStore struct {
	mu      sync.Mutex
	closes  int
	onClose func()
	records []*workflow.ExecutionRecord
}

func (s *executionWiringHistoryStore) Record(_ context.Context, record *workflow.ExecutionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
	return nil
}

func (s *executionWiringHistoryStore) List(_ context.Context, _ *workflow.HistoryFilter) ([]*workflow.ExecutionRecord, error) {
	return nil, nil
}

func (s *executionWiringHistoryStore) GetStats(_ context.Context, _ *workflow.HistoryFilter) (*workflow.HistoryStats, error) {
	return &workflow.HistoryStats{}, nil
}

func (s *executionWiringHistoryStore) Cleanup(_ context.Context, _ time.Duration) (int, error) {
	return 0, nil
}

func (s *executionWiringHistoryStore) Close() error {
	s.mu.Lock()
	s.closes++
	onClose := s.onClose
	s.mu.Unlock()
	if onClose != nil {
		onClose()
	}
	return nil
}

func (s *executionWiringHistoryStore) CloseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

func TestExecutionWiringProvidesDefaultRoleAndToolCapabilities(t *testing.T) {
	const (
		roleBody   = "private-role-body"
		toolArg    = "private-tool-argument"
		credential = "private-api-key"
		config     = "private-model-config"
	)
	root := t.TempDir()
	configureExecutionWiringServeEnvironment(t, root)
	t.Setenv("AWF_ROLES_PATH", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("PATH", root)
	t.Chdir(root)
	require.NoError(t, os.Mkdir(filepath.Join(root, "expert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "expert", "AGENTS.md"), []byte(roleBody), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, toolArg), []byte("tool-result"), 0o600))

	logger := testmocks.NewMockLogger()
	executor := testmocks.NewMockCommandExecutor()
	executor.SetCommandResult("", &ports.CommandResult{ExitCode: 0})
	result, err := assembleExecutionWiring(t.Context(), executionWiringParams{
		Repository:      testmocks.NewMockWorkflowRepository(),
		StateStore:      testmocks.NewMockStateStore(),
		CommandExecutor: executor,
		Logger:          logger,
		ModeOptions:     []application.SetupOption{application.WithTracer(ports.NopTracer{})},
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, logger.GetMessages())
	t.Cleanup(func() {
		assertExecutionWiringOutputSafe(t, fmt.Sprint(logger.GetMessages()), roleBody, toolArg, credential, config)
	})

	t.Cleanup(result.Cleanup)

	t.Run("filesystem role and live tool result reach the provider", func(t *testing.T) {
		type request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		requests := make(chan request, 2)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload request
			defer r.Body.Close()
			if decodeErr := json.NewDecoder(r.Body).Decode(&payload); decodeErr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case requests <- payload:
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if len(requests) == 1 {
				_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"read-file","type":"function","function":{"name":"Read","arguments":"{\"path\":\"`+toolArg+`\"}"}}]}}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
		}))
		t.Cleanup(server.Close)

		wf := executionWiringAgentWorkflow("openai_compatible")
		wf.Steps["review"].Agent.Options = map[string]any{"base_url": server.URL, "api_key": credential, "model": config}
		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), wf, nil, "role-tool-run")
		assertExecutionWiringOutputSafe(t, fmt.Sprint(runErr), roleBody, toolArg, credential, config)
		require.NoError(t, runErr)
		require.Len(t, requests, 2)
		first, second := <-requests, <-requests
		require.NotEmpty(t, first.Messages)
		assert.Equal(t, "system", first.Messages[0].Role)
		assert.Equal(t, roleBody, first.Messages[0].Content)
		assert.NotEmpty(t, first.Tools)
		require.NotEmpty(t, second.Messages)
		last := second.Messages[len(second.Messages)-1]
		assert.Equal(t, "tool", last.Role)
		assert.Equal(t, "tool-result", last.Content)
	})

	t.Run("missing role stops execution", func(t *testing.T) {
		wf := executionWiringAgentWorkflow("gemini")
		wf.Steps["review"].Agent.Role = "missing"
		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), wf, nil, "missing-role")
		var missing *workflow.AgentRoleNotFoundError
		assertExecutionWiringOutputSafe(t, fmt.Sprint(runErr), roleBody, toolArg, credential, config)
		var structured *domerrors.StructuredError
		require.ErrorAs(t, runErr, &structured)
		assert.Equal(t, domerrors.ErrorCodeUserInputMissingRole, structured.Code)
		assert.Equal(t, ExitUser, categorizeError(runErr))
		require.ErrorAs(t, runErr, &missing)
		assert.Equal(t, "missing", missing.Name)
		assert.Empty(t, executor.GetCalls())
	})

	t.Run("stdio proxy supplies a temporary config to the provider", func(t *testing.T) {
		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), executionWiringAgentWorkflow("gemini"), nil, "stdio-run")
		require.ErrorContains(t, runErr, "gemini")
		assertExecutionWiringOutputSafe(t, runErr.Error(), roleBody, toolArg, credential, config)
		calls := executor.GetCalls()
		require.NotEmpty(t, calls)
		assert.Contains(t, calls[0].Program, "mcp-serve")
		assert.Contains(t, calls[0].Program, "awf-mcp-proxy-")
		paths, globErr := filepath.Glob(filepath.Join(root, "awf-mcp-proxy-*.json"))
		require.NoError(t, globErr)
		assert.Empty(t, paths)
	})
}

func executionWiringAgentWorkflow(provider string) *workflow.Workflow {
	return &workflow.Workflow{
		Name: "agent-workflow", Initial: "review",
		Steps: map[string]*workflow.Step{
			"review": {
				Name: "review", Type: workflow.StepTypeAgent, OnSuccess: "done",
				Agent:    &workflow.AgentConfig{Provider: provider, Prompt: "review this", Role: "expert"},
				MCPProxy: &workflow.MCPProxyConfig{Enable: true, InterceptBuiltins: true},
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func TestExecutionWiringBuildsSharedCapabilities(t *testing.T) {
	const secretCanary = "SECRET_execution-wiring-canary"

	repo := testmocks.NewMockWorkflowRepository()
	stateStore := testmocks.NewMockStateStore()
	executor := testmocks.NewMockCommandExecutor()
	executor.SetCommandResult("", &ports.CommandResult{ExitCode: 0})
	logger := testmocks.NewMockLogger()
	operationProvider := testmocks.NewMockOperationProvider()
	operationProvider.AddOperation(&pluginmodel.OperationSchema{Name: "run", PluginName: "fixture"})
	eventPublisher := testmocks.NewMockEventPublisher()
	pluginState := &executionWiringPluginState{}
	pluginManager := testmocks.NewMockPluginManager()
	pluginManager.AddPlugin("fixture", pluginmodel.StatusRunning)
	pluginStateStore := testmocks.NewMockPluginStateStore()
	pluginService := application.NewPluginService(pluginManager, pluginStateStore, logger)
	cliExecutor := testmocks.NewMockCLIExecutor()
	proxyErr := errors.New("tool proxy start sentinel")
	cliExecutor.StartFunc = func(context.Context, string, ...string) (ports.CLIProcess, error) {
		return nil, proxyErr
	}

	var roleNames []string
	roleRepo := &testmocks.MockAgentRoleRepository{
		LoadFunc: func(_ context.Context, name string) (*workflow.AgentRole, error) {
			roleNames = append(roleNames, name)
			return &workflow.AgentRole{Name: name, Content: "role-content"}, nil
		},
	}

	child := executionWiringCommandWorkflow("child")
	var packLoads []string
	packLoader := func(_ context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		packLoads = append(packLoads, packName+"/"+workflowName)
		return child, "/packs/" + packName, nil
	}

	var recorderPaths []string
	var childRecorders []*executionWiringRecorder
	recorderFactory := func(path string) (ports.Recorder, error) {
		recorder := &executionWiringRecorder{}
		recorderPaths = append(recorderPaths, path)
		childRecorders = append(childRecorders, recorder)
		return recorder, nil
	}

	result, err := assembleExecutionWiring(t.Context(), executionWiringParams{
		Repository:          repo,
		StateStore:          stateStore,
		CommandExecutor:     executor,
		Logger:              logger,
		AgentAliases:        map[string]agents.Alias{"reviewer": {Provider: "gemini"}},
		NotifyConfig:        application.NotifyConfig{DefaultBackend: "desktop"},
		ProjectReference:    secretCanary,
		TemplatePaths:       []string{filepath.Join("..", "..", "..", "tests", "fixtures", "templates")},
		AgentRoleRepository: roleRepo,
		CLIExecutor:         cliExecutor,
		PackName:            "shared-pack",
		PackWorkflowLoader:  packLoader,
		PluginProviders: application.PluginProviders{
			Operations: operationProvider,
		},
		PluginState:     pluginState,
		PluginService:   pluginService,
		EventPublisher:  eventPublisher,
		RecorderFactory: recorderFactory,
		TranscriptDir:   filepath.Join(t.TempDir(), secretCanary),
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	t.Cleanup(result.Cleanup)
	assert.NotContains(t, fmt.Sprint(logger.GetMessages()), secretCanary)

	t.Run("roles and tool proxy are observable before provider execution", func(t *testing.T) {
		wf := executionWiringAgentWorkflow("reviewer")

		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), wf, nil, "agent-run")

		require.ErrorIs(t, runErr, proxyErr)
		assertExecutionWiringOutputSafe(t, runErr.Error(), "role-content", secretCanary)
		assertExecutionWiringOutputSafe(t, fmt.Sprint(logger.GetMessages()), "role-content", secretCanary)
		assert.Equal(t, []string{"expert"}, roleNames)
		calls := cliExecutor.GetStartCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "mcp-serve", calls[0].Args[0])
	})

	t.Run("mode and injected options override shared capabilities in order", func(t *testing.T) {
		for _, stage := range []string{"mode", "injected"} {
			t.Run(stage, func(t *testing.T) {
				var selected string
				options := func(name string) []application.SetupOption {
					roles := &testmocks.MockAgentRoleRepository{
						LoadFunc: func(_ context.Context, role string) (*workflow.AgentRole, error) {
							selected = name
							return &workflow.AgentRole{Name: role, Content: "role-content"}, nil
						},
					}
					cli := testmocks.NewMockCLIExecutor()
					cli.StartFunc = func(context.Context, string, ...string) (ports.CLIProcess, error) {
						return nil, fmt.Errorf("%s proxy: %w", name, proxyErr)
					}
					return []application.SetupOption{application.WithAgentRoleRepository(roles), application.WithToolProxy(cli)}
				}
				params := executionWiringParams{
					Repository: repo, StateStore: stateStore, CommandExecutor: executor, Logger: logger,
					AgentRoleRepository: roleRepo, CLIExecutor: cliExecutor, ModeOptions: options("mode"),
				}
				if stage == "injected" {
					params.InjectedOptions = options("injected")
				}
				setup, setupErr := assembleExecutionWiring(t.Context(), params)
				require.NoError(t, setupErr)
				t.Cleanup(setup.Cleanup)
				_, runErr := setup.ExecService.RunWithWorkflowAndRunID(t.Context(), executionWiringAgentWorkflow("gemini"), nil, stage)
				require.ErrorIs(t, runErr, proxyErr)
				assert.ErrorContains(t, runErr, stage+" proxy")
				assert.Equal(t, stage, selected)
			})
		}
	})

	t.Run("plugin operations publish execution events", func(t *testing.T) {
		wf := &workflow.Workflow{
			Name:    "plugin-workflow",
			Initial: "plugin",
			Steps: map[string]*workflow.Step{
				"plugin": {
					Name:      "plugin",
					Type:      workflow.StepTypeOperation,
					Operation: "fixture.run",
					OnSuccess: "done",
				},
				"done": {Name: "done", Type: workflow.StepTypeTerminal},
			},
		}

		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), wf, nil, "plugin-run")

		require.NoError(t, runErr)
		calls := operationProvider.GetExecuteCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "fixture.run", calls[0].Name)
		events := eventPublisher.GetEvents()
		require.NotEmpty(t, events)
		for _, event := range events {
			assert.Equal(t, secretCanary, event.Metadata["project_reference"])
		}
	})

	t.Run("notification defaults, template paths, and plugin service reach execution", func(t *testing.T) {
		t.Setenv("AWF_TEST_MODE", "1")
		notifyWorkflow := &workflow.Workflow{
			Name:    "notify-default",
			Initial: "notify",
			Steps: map[string]*workflow.Step{
				"notify": {Name: "notify", Type: workflow.StepTypeOperation, Operation: "notify.send", OperationInputs: map[string]any{"message": "wiring notification"}, OnSuccess: "done"},
				"done":   {Name: "done", Type: workflow.StepTypeTerminal},
			},
		}
		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), notifyWorkflow, nil, "notify-run")
		require.NoError(t, runErr, "configured notification default must make backend-less notify.send executable")

		templateWorkflow := &workflow.Workflow{
			Name:    "template-path",
			Initial: "templated",
			Steps: map[string]*workflow.Step{
				"templated": {Name: "templated", OnSuccess: "done", TemplateRef: &workflow.WorkflowTemplateRef{TemplateName: "simple-echo", Parameters: map[string]any{"message": "from configured path"}}},
				"done":      {Name: "done", Type: workflow.StepTypeTerminal},
			},
		}
		_, runErr = result.ExecService.RunWithWorkflowAndRunID(t.Context(), templateWorkflow, nil, "template-run")
		require.NoError(t, runErr, "template must resolve from configured template paths")
		assert.Nil(t, templateWorkflow.Steps["templated"].TemplateRef)

		require.NoError(t, pluginStateStore.SetEnabled(t.Context(), "fixture", false))
		_, runErr = result.ExecService.RunWithWorkflowAndRunID(t.Context(), &workflow.Workflow{
			Name: "disabled-plugin", Initial: "plugin",
			Steps: map[string]*workflow.Step{
				"plugin": {Name: "plugin", Type: workflow.StepTypeOperation, Operation: "fixture.run", OnSuccess: "done"},
				"done":   {Name: "done", Type: workflow.StepTypeTerminal},
			},
		}, nil, "disabled-plugin-run")
		require.ErrorContains(t, runErr, `plugin "fixture" is disabled`)
		assert.ElementsMatch(t, []string{"github", "notify", "http"}, pluginState.calls())
	})

	t.Run("pack resolution creates a child recorder", func(t *testing.T) {
		wf := executionWiringParentWorkflow("shared-pack/child")

		_, runErr := result.ExecService.RunWithWorkflowAndRunID(t.Context(), wf, nil, "pack-run")

		require.NoError(t, runErr)
		assert.Equal(t, []string{"shared-pack/child"}, packLoads)
		require.Len(t, recorderPaths, 1)
		assert.True(t, strings.HasSuffix(recorderPaths[0], ".jsonl"))
		assert.Contains(t, recorderPaths[0], secretCanary)
		require.Len(t, childRecorders, 1)
		assert.NotEmpty(t, childRecorders[0].snapshot())
		assert.Equal(t, 1, childRecorders[0].closeCount())
	})
}

func TestExecutionWiringOmitsUnavailablePluginCapabilities(t *testing.T) {
	t.Run("empty RPC manager preserves operation provider precedence", func(t *testing.T) {
		cfg := DefaultConfig()
		logger := testmocks.NewMockLogger()
		plugins := &PluginSystemResult{
			Manager:    testmocks.NewMockOperationProvider(),
			RPCManager: pluginmgr.NewRPCPluginManager(nil),
		}
		providers := terminalPluginProviders(cfg, plugins, logger)
		assert.Same(t, plugins.Manager, providers.Operations)
		assert.Nil(t, providers.Validators)
		assert.Nil(t, providers.StepTypes)

		cfg.DiscoveredOperations = testmocks.NewMockOperationProvider()
		providers = terminalPluginProviders(cfg, plugins, logger)
		assert.Same(t, cfg.DiscoveredOperations, providers.Operations)
	})

	tests := []struct {
		name          string
		pluginService *application.PluginService
	}{
		{name: "all normalized plugin fields are nil"},
		{
			name: "service-only graceful degradation",
			pluginService: application.NewPluginService(
				nil,
				nil,
				testmocks.NewMockLogger(),
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := testmocks.NewMockEventPublisher()
			result, err := assembleExecutionWiring(t.Context(), executionWiringParams{
				Repository:      testmocks.NewMockWorkflowRepository(),
				StateStore:      testmocks.NewMockStateStore(),
				CommandExecutor: testmocks.NewMockCommandExecutor(),
				Logger:          testmocks.NewMockLogger(),
				PluginService:   tt.pluginService,
				EventPublisher:  events,
			})

			require.NoError(t, err)
			require.NotNil(t, result)
			t.Cleanup(result.Cleanup)
			require.NotNil(t, result.ExecService)
			require.NotNil(t, result.WorkflowSvc)
			assert.Empty(t, events.GetEvents(), "assembling unavailable plugin capabilities must not synthesize plugin events")
		})
	}
}

func TestExecutionWiringKeepsModeSpecificStateExplicit(t *testing.T) {
	t.Run("injected publisher replaces configured publisher", func(t *testing.T) {
		configured := testmocks.NewMockEventPublisher()
		override := testmocks.NewMockEventPublisher()
		wiring, err := assembleExecutionWiring(t.Context(), executionWiringParams{
			Repository:      testmocks.NewMockWorkflowRepository(),
			StateStore:      testmocks.NewMockStateStore(),
			CommandExecutor: testmocks.NewMockCommandExecutor(),
			Logger:          testmocks.NewMockLogger(),
			EventPublisher:  configured,
			InjectedOptions: []application.SetupOption{application.WithEventPublisher(override)},
		})
		require.NoError(t, err)
		t.Cleanup(wiring.Cleanup)
		const id = "override-run"
		_, err = wiring.ExecService.RunWithWorkflowAndRunID(t.Context(), executionWiringTerminalWorkflow("override"), nil, id)
		require.NoError(t, err)
		require.Empty(t, configured.GetEvents())
		events := override.GetEvents()
		require.Len(t, events, 2)
		for i, kind := range []string{workflow.EventWorkflowStarted, workflow.EventWorkflowCompleted} {
			require.Equal(t, kind, events[i].Type)
			require.Equal(t, id, events[i].Metadata["workflow_id"])
		}
	})

	modeRecorder := &executionWiringRecorder{}
	reader := &executionWiringInputReader{}
	sharedFactory := &executionWiringRecorderFactory{}
	firstEvents := &executionWiringEventPublisher{}
	secondEvents := &executionWiringEventPublisher{}

	firstLoader := &executionWiringPackLoader{workflow: executionWiringTerminalWorkflow("first-child")}
	first, err := assembleExecutionWiring(t.Context(), executionWiringParams{
		Repository:         testmocks.NewMockWorkflowRepository(),
		StateStore:         testmocks.NewMockStateStore(),
		CommandExecutor:    testmocks.NewMockCommandExecutor(),
		Logger:             testmocks.NewMockLogger(),
		ProjectReference:   "production-project",
		PackName:           "fresh-pack",
		PackWorkflowLoader: firstLoader.load,
		EventPublisher:     firstEvents,
		RecorderFactory:    sharedFactory.create,
		TranscriptDir:      t.TempDir(),
		ModeOptions: []application.SetupOption{
			application.WithUserInputReader(reader),
			application.WithRecorder(modeRecorder),
			application.WithProjectReference("mode-project"),
		},
		InjectedOptions: []application.SetupOption{
			application.WithProjectReference("injected-project"),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, first)
	t.Cleanup(first.Cleanup)
	conversation := &workflow.Workflow{
		Name: "reader-probe", Initial: "agent",
		Steps: map[string]*workflow.Step{
			"agent": {Name: "agent", Type: workflow.StepTypeAgent, OnSuccess: "done", Agent: &workflow.AgentConfig{Provider: "missing", Prompt: "reader probe", Mode: "conversation", Conversation: &workflow.ConversationConfig{}}},
			"done":  {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
	require.Error(t, first.WorkflowSvc.ValidateLoadedWorkflow(t.Context(), conversation, conversation.Name, ports.ValidateOptions{}))
	assert.Equal(t, 1, reader.preflightCount(), "terminal reader must be available to the built workflow service")

	freshCtx, err := first.ExecService.RunWithWorkflowAndRunID(
		t.Context(), executionWiringTerminalWorkflow("fresh"), nil, "fresh-run",
	)
	require.NoError(t, err)
	assert.Equal(t, "fresh-pack", freshCtx.PackName)

	_, err = first.ExecService.RunWithWorkflowInPackAndRunID(
		t.Context(), executionWiringParentWorkflow("first-child"), nil, "first-run", "first-pack",
	)
	require.NoError(t, err)
	firstTopLevelEvents := len(modeRecorder.snapshot())
	require.Positive(t, firstTopLevelEvents)
	assert.Equal(t, []string{"first-pack/first-child"}, firstLoader.calls)
	require.NotEmpty(t, firstEvents.events)
	for _, event := range firstEvents.events {
		assert.Equal(t, "injected-project", event.Metadata["project_reference"])
	}

	secondLoader := &executionWiringPackLoader{workflow: executionWiringTerminalWorkflow("second-child")}
	second, err := assembleExecutionWiring(t.Context(), executionWiringParams{
		Repository:         testmocks.NewMockWorkflowRepository(),
		StateStore:         testmocks.NewMockStateStore(),
		CommandExecutor:    testmocks.NewMockCommandExecutor(),
		Logger:             testmocks.NewMockLogger(),
		ProjectReference:   "second-project",
		PackName:           "persisted-pack",
		PackWorkflowLoader: secondLoader.load,
		EventPublisher:     secondEvents,
		RecorderFactory:    sharedFactory.create,
		TranscriptDir:      t.TempDir(),
	})
	require.NoError(t, err)
	require.NotNil(t, second)
	t.Cleanup(second.Cleanup)

	persistedCtx, err := second.ExecService.RunWithWorkflowAndRunID(
		t.Context(), executionWiringTerminalWorkflow("persisted"), nil, "persisted-run",
	)
	require.NoError(t, err)
	assert.Equal(t, "persisted-pack", persistedCtx.PackName)

	_, err = second.ExecService.RunWithWorkflowInPackAndRunID(
		t.Context(), executionWiringParentWorkflow("second-child"), nil, "second-run", "second-pack",
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"second-pack/second-child"}, secondLoader.calls)
	assert.Len(t, sharedFactory.paths, 2)
	assert.Len(t, modeRecorder.snapshot(), firstTopLevelEvents)
	require.NotEmpty(t, secondEvents.events)
	for _, event := range secondEvents.events {
		assert.Equal(t, "second-project", event.Metadata["project_reference"])
	}
}

func TestExecutionWiringTransfersSetupCleanupOwnership(t *testing.T) {
	history := &executionWiringHistoryStore{}
	recorder := &executionWiringRecorder{}
	audit := &executionWiringAuditWriter{}
	events := &executionWiringEventPublisher{}
	tracer := testmocks.NewMockTracer()
	pluginManager := testmocks.NewMockPluginManager()
	pluginManager.AddPlugin("fixture", pluginmodel.StatusRunning)
	pluginService := application.NewPluginService(pluginManager, nil, testmocks.NewMockLogger())

	result, err := assembleExecutionWiring(t.Context(), executionWiringParams{
		Repository:      testmocks.NewMockWorkflowRepository(),
		StateStore:      testmocks.NewMockStateStore(),
		CommandExecutor: testmocks.NewMockCommandExecutor(),
		Logger:          testmocks.NewMockLogger(),
		HistoryStore:    history,
		PluginService:   pluginService,
		EventPublisher:  events,
		ModeOptions: []application.SetupOption{
			application.WithRecorder(recorder),
			application.WithAuditWriter(audit),
			application.WithTracer(tracer),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 0, history.CloseCount())

	result.Cleanup()
	result.Cleanup()

	assert.Equal(t, 1, history.CloseCount())
	assert.Equal(t, 0, recorder.closeCount())
	assert.Equal(t, 0, audit.closeCount())
	assert.Equal(t, 0, events.closeCount())
	plugin, found := pluginManager.Get("fixture")
	require.True(t, found)
	assert.Equal(t, pluginmodel.StatusRunning, plugin.Status)
	_, span := tracer.Start(t.Context(), "still-owned-by-command")
	span.End()
	assert.Len(t, tracer.GetSpans(), 1)
}

func executionWiringParentWorkflow(child string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    "parent",
		Initial: "call",
		Steps: map[string]*workflow.Step{
			"call": {
				Name:         "call",
				Type:         workflow.StepTypeCallWorkflow,
				CallWorkflow: &workflow.CallWorkflowConfig{Workflow: child},
				OnSuccess:    "done",
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func executionWiringTerminalWorkflow(name string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    name,
		Initial: "done",
		Steps: map[string]*workflow.Step{
			"done": {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

func executionWiringCommandWorkflow(name string) *workflow.Workflow {
	return &workflow.Workflow{
		Name:    name,
		Initial: "command",
		Steps: map[string]*workflow.Step{
			"command": {Name: "command", Type: workflow.StepTypeCommand, Command: "true", OnSuccess: "done"},
			"done":    {Name: "done", Type: workflow.StepTypeTerminal},
		},
	}
}

type executionWiringRecorder struct {
	mu         sync.Mutex
	events     []transcript.ExchangeEvent
	closeCalls int
}

func (r *executionWiringRecorder) Record(_ context.Context, event transcript.ExchangeEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (*executionWiringRecorder) Subscribe() (<-chan transcript.ExchangeEvent, func()) {
	ch := make(chan transcript.ExchangeEvent)
	return ch, func() { close(ch) }
}

func (r *executionWiringRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeCalls++
	return nil
}

func (r *executionWiringRecorder) snapshot() []transcript.ExchangeEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]transcript.ExchangeEvent(nil), r.events...)
}

func (r *executionWiringRecorder) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeCalls
}

type executionWiringRecorderFactory struct {
	paths []string
}

func (f *executionWiringRecorderFactory) create(path string) (ports.Recorder, error) {
	f.paths = append(f.paths, path)
	return &executionWiringRecorder{}, nil
}

type executionWiringPackLoader struct {
	workflow *workflow.Workflow
	calls    []string
}

func (l *executionWiringPackLoader) load(
	_ context.Context,
	packName string,
	workflowName string,
) (*workflow.Workflow, string, error) {
	l.calls = append(l.calls, packName+"/"+workflowName)
	return l.workflow, "/packs/" + packName, nil
}

type executionWiringInputReader struct {
	mu             sync.Mutex
	preflightCalls int
}

func (*executionWiringInputReader) ReadInput(context.Context) (string, error) { return "", nil }

func (r *executionWiringInputReader) PreflightInput(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.preflightCalls++
	return nil
}

func (r *executionWiringInputReader) preflightCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.preflightCalls
}

type executionWiringPluginState struct {
	mu      sync.Mutex
	checked []string
}

func (s *executionWiringPluginState) IsPluginEnabled(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checked = append(s.checked, name)
	return true
}

func (s *executionWiringPluginState) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.checked...)
}

type executionWiringAuditWriter struct {
	mu         sync.Mutex
	closeCalls int
}

func (*executionWiringAuditWriter) Write(context.Context, *workflow.AuditEvent) error { return nil }

func (w *executionWiringAuditWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closeCalls++
	return nil
}

func (w *executionWiringAuditWriter) closeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closeCalls
}

type executionWiringEventPublisher struct {
	mu         sync.Mutex
	events     []*pluginmodel.DomainEvent
	closeCalls int
}

func (p *executionWiringEventPublisher) Publish(_ context.Context, event *pluginmodel.DomainEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *executionWiringEventPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeCalls++
	return nil
}

func (p *executionWiringEventPublisher) closeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closeCalls
}

var (
	_ io.Closer              = (*executionWiringHistoryStore)(nil)
	_ ports.HistoryStore     = (*executionWiringHistoryStore)(nil)
	_ ports.Recorder         = (*executionWiringRecorder)(nil)
	_ ports.AuditTrailWriter = (*executionWiringAuditWriter)(nil)
	_ ports.EventPublisher   = (*executionWiringEventPublisher)(nil)
)
