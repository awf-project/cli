//go:build integration

package plugins_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

const (
	dockerHarnessWatchdog      = 15 * time.Second
	maxDockerCapturedOutputLen = 1 << 20
)

var dockerAPIVersionPrefix = regexp.MustCompile(`^/v[0-9]+(?:\.[0-9]+)?`)

type dockerEngineEvent struct {
	Method, Path, Auth, Lifecycle, Target, Image string
	Environment, Mounts                          []string
	Args                                         []string
}

type dockerWorkflowHarness struct {
	t                                                                          *testing.T
	root                                                                       string
	workspace                                                                  string
	storage                                                                    string
	engine                                                                     *httptest.Server
	cmd                                                                        *cobra.Command
	facadeCleanup                                                              func()
	started, cleaned                                                           chan struct{}
	startedOnce, cleanedOnce, closeOnce, cleanupOnce                           sync.Once
	mu                                                                         sync.Mutex
	events                                                                     []dockerEngineEvent
	composeArgsPath                                                            string
	activeCancel                                                               context.CancelFunc
	activeDone                                                                 <-chan error
	containerStarted                                                           bool
	holdContainerWait                                                          bool
	stopDelay                                                                  time.Duration
	waitDelay                                                                  time.Duration
	inputArgs                                                                  []string
	streamTail                                                                 string
	waitStatus                                                                 int
	waitError                                                                  string
	streamMarker                                                               string
	streamObserved                                                             chan struct{}
	bufferedOutput                                                             bool
	holdStreamAfterObservation                                                 bool
	CredentialMarker, HostMarker, EnvironmentMarker, MountMarker, StderrMarker string
}

type observedBuffer struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	marker   string
	observed chan struct{}
	once     sync.Once
}

func (b *observedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	written, err := b.buffer.Write(data)
	if b.marker != "" && b.observed != nil && strings.Contains(b.buffer.String(), b.marker) {
		b.once.Do(func() { close(b.observed) })
	}
	return written, err
}

func (b *observedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func newDockerWorkflowHarness(t *testing.T, engineHost string) *dockerWorkflowHarness {
	t.Helper()
	root := t.TempDir()
	h := &dockerWorkflowHarness{
		t: t, root: root, storage: filepath.Join(root, "storage"), started: make(chan struct{}), cleaned: make(chan struct{}),
		CredentialMarker:  "docker-registry-credential-canary",
		HostMarker:        "docker-host-canary",
		EnvironmentMarker: "docker-environment-canary",
		MountMarker:       filepath.Join(root, "private-mount-canary"),
		StderrMarker:      "docker-stderr-canary",
	}
	if engineHost == "" {
		h.engine = httptest.NewServer(http.HandlerFunc(h.serveEngine))
		engineHost = "tcp://" + h.engine.Listener.Addr().String()
	}
	// The configured endpoint is the host boundary that must not escape CLI output.
	h.HostMarker = engineHost
	xdgData := filepath.Join(root, "xdg-data")
	pluginsRoot := filepath.Join(xdgData, "awf", "plugins")
	pluginDir := filepath.Join(pluginsRoot, "docker")
	require.NoError(t, os.MkdirAll(pluginDir, 0o750))
	repoRoot := getRepoRoot(t)
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(pluginDir, "awf-plugin-docker"), "./plugins/docker")
	build.Dir = repoRoot
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build Docker plugin: %s", output)
	manifest, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "docker", "plugin.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), manifest, 0o600))
	state, err := json.Marshal(map[string]any{"docker": map[string]any{
		"enabled": true,
		"config":  map[string]any{"docker_host": h.HostMarker, "allowed_bind_roots": fmt.Sprintf(`["%s"]`, root)},
	}})
	require.NoError(t, err)
	stateDir := filepath.Join(h.storage, "plugins")
	require.NoError(t, os.MkdirAll(stateDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "plugins.json"), state, 0o600))
	h.installComposeFake(filepath.Join(root, "bin"))
	h.installCredentialFake(filepath.Join(root, "bin"))
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(workspace, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "compose.yaml"), []byte("services: {}\n"), 0o600))
	h.workspace = workspace
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("AWF_PLUGINS_PATH", pluginsRoot)
	t.Setenv("AWF_AUDIT_LOG", filepath.Join(root, "audit.jsonl"))
	t.Setenv("DOCKER_CONFIG", filepath.Join(root, "docker-config"))
	t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, os.MkdirAll(os.Getenv("DOCKER_CONFIG"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("DOCKER_CONFIG"), "config.json"), []byte(`{"credHelpers":{"registry.example":"awf-test"}}`), 0o600))
	t.Chdir(workspace)
	h.cmd, h.facadeCleanup = cli.NewRootCommandAutoFacade()
	t.Cleanup(h.Close)
	return h
}

func (h *dockerWorkflowHarness) Run(ctx context.Context, workflowYAML string) (string, error) {
	return h.run(ctx, workflowYAML, false)
}

func (h *dockerWorkflowHarness) RunStreaming(ctx context.Context, workflowYAML string) (string, error) {
	h.t.Helper()
	h.streamObserved = make(chan struct{})
	return h.run(ctx, workflowYAML, true)
}

func (h *dockerWorkflowHarness) run(ctx context.Context, workflowYAML string, streaming bool) (string, error) {
	h.t.Helper()
	workflowPath := filepath.Join(h.root, "workflow.yaml")
	require.NoError(h.t, os.WriteFile(workflowPath, []byte(workflowYAML), 0o600))
	output := &observedBuffer{marker: h.streamMarker, observed: h.streamObserved}
	h.cmd.SetOut(output)
	h.cmd.SetErr(output)
	args := []string{"--storage", h.storage, "--no-color", "run"}
	if h.bufferedOutput {
		args = append(args, "--output=buffered")
	} else if streaming {
		args = append(args, "--output=streaming")
	}
	args = append(args, h.inputArgs...)
	args = append(args, workflowPath)
	h.cmd.SetArgs(args)
	executionContext, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	h.mu.Lock()
	h.activeCancel, h.activeDone = cancel, done
	h.mu.Unlock()
	go func() { done <- h.cmd.ExecuteContext(executionContext) }()
	select {
	case err := <-done:
		cancel()
		h.clearActive(done)
		h.cleanupFacade()
		return output.String(), err
	case <-time.After(dockerHarnessWatchdog):
		cancel()
		h.waitForExecution(done)
		h.cleanupFacade()
		h.t.Errorf("Docker workflow command did not finish within %s", dockerHarnessWatchdog)
		return output.String(), context.DeadlineExceeded
	}
}

func (h *dockerWorkflowHarness) Events() []dockerEngineEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recordComposeEventsLocked()
	events := make([]dockerEngineEvent, len(h.events))
	copy(events, h.events)
	return events
}

func (h *dockerWorkflowHarness) Started() <-chan struct{} { return h.started }
func (h *dockerWorkflowHarness) Cleaned() <-chan struct{} { return h.cleaned }

func (h *dockerWorkflowHarness) StateResponse(step string) map[string]any {
	return h.State(step).Response
}

func (h *dockerWorkflowHarness) State(step string) workflow.StepState {
	h.t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(h.storage, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(h.t, err)
	require.Len(h.t, ids, 1)
	execution, err := stateStore.Load(context.Background(), ids[0])
	require.NoError(h.t, err)
	require.Contains(h.t, execution.States, step)
	return execution.States[step]
}

// HoldContainerWait keeps the fake run active until the Engine request is canceled.
// Call it before Run for timeout and cancellation scenarios.
func (h *dockerWorkflowHarness) HoldContainerWait() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holdContainerWait = true
}

func (h *dockerWorkflowHarness) Close() {
	h.closeOnce.Do(func() {
		h.cancelAndWait()
		h.cleanupFacade()
		h.signalCleanedWithoutContainer()
		h.waitForFakeCleanup()
		if h.engine != nil {
			h.engine.Close()
		}
	})
}

func (h *dockerWorkflowHarness) cleanupFacade() {
	h.cleanupOnce.Do(func() {
		done := make(chan struct{})
		go func() { h.facadeCleanup(); close(done) }()
		select {
		case <-done:
		case <-time.After(dockerHarnessWatchdog):
			h.t.Errorf("Docker plugin cleanup did not finish within %s", dockerHarnessWatchdog)
		}
	})
}

func (h *dockerWorkflowHarness) record(request *http.Request, route string) {
	event := dockerEngineEvent{
		Method: request.Method, Path: route, Auth: redactedAuth(request.Header.Get("X-Registry-Auth")),
		Lifecycle: request.Method + " " + route,
		Target:    request.URL.Query().Get("target"),
	}
	if request.Method == http.MethodPost && route == "/containers/create" {
		var create struct {
			Env        []string `json:"Env"`
			Image      string   `json:"Image"`
			Cmd        []string `json:"Cmd"`
			HostConfig struct {
				Binds []string `json:"Binds"`
			} `json:"HostConfig"`
		}
		if err := json.NewDecoder(request.Body).Decode(&create); err == nil {
			event.Environment, event.Mounts = create.Env, create.HostConfig.Binds
			event.Image, event.Args = create.Image, create.Cmd
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
	if request.Method == http.MethodPost && strings.HasSuffix(route, "/start") {
		h.containerStarted = true
	}
	if request.Method == http.MethodDelete && strings.HasPrefix(route, "/containers/") {
		h.cleanedOnce.Do(func() { close(h.cleaned) })
	}
}

func (h *dockerWorkflowHarness) serveEngine(writer http.ResponseWriter, request *http.Request) {
	route := dockerAPIVersionPrefix.ReplaceAllString(request.URL.Path, "")
	h.record(request, route)
	writer.Header().Set("Content-Type", "application/json")
	switch {
	case route == "/_ping" && (request.Method == http.MethodHead || request.Method == http.MethodGet):
		writer.Header().Set("API-Version", "1.48")
		_, _ = io.WriteString(writer, "OK")
	case request.Method == http.MethodGet && route == "/version":
		writeDockerJSON(writer, map[string]any{"ApiVersion": "1.48", "MinAPIVersion": "1.24", "Version": "28.0.0"})
	case request.Method == http.MethodPost && route == "/build":
		if h.streamMarker != "" {
			_ = json.NewEncoder(writer).Encode(map[string]string{"stream": h.streamMarker + "\n"})
			flushDockerResponse(writer)
			if !h.awaitStreamObservation(request.Context()) {
				return
			}
		}
		_, _ = io.WriteString(writer, "{\"stream\":\"Step 1/1\"}\n{\"aux\":{\"ID\":\"sha256:awf-test-image\"}}\n")
	case request.Method == http.MethodPost && strings.HasSuffix(route, "/tag"):
		writer.WriteHeader(http.StatusCreated)
	case request.Method == http.MethodPost && strings.HasSuffix(route, "/push"):
		_, _ = io.WriteString(writer, "{\"status\":\"pushed\",\"aux\":{\"Digest\":\"sha256:awf-test-digest\"}}\n")
	case request.Method == http.MethodGet && strings.HasPrefix(route, "/images/") && strings.HasSuffix(route, "/json"):
		writeDockerJSON(writer, map[string]any{"Id": "sha256:awf-test-image", "RepoTags": []string{"awf:test"}, "Size": 64})
	case request.Method == http.MethodPost && route == "/containers/create":
		writeDockerJSON(writer, map[string]any{"Id": "awf-test-container", "Warnings": []string{}})
	case request.Method == http.MethodPost && strings.HasSuffix(route, "/start"):
		writer.WriteHeader(http.StatusNoContent)
	case request.Method == http.MethodGet && strings.HasSuffix(route, "/logs"):
		writer.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		stdout := "container stdout\n"
		if h.streamMarker != "" {
			stdout = h.streamMarker + "\n"
		}
		writeDockerFrame(writer, 1, stdout)
		flushDockerResponse(writer)
		if h.streamMarker != "" && !h.awaitStreamObservation(request.Context()) {
			return
		}
		writeDockerFrame(writer, 2, h.StderrMarker+"\n")
		if h.streamTail != "" {
			writeDockerFrame(writer, 1, h.streamTail)
		}
	case request.Method == http.MethodPost && strings.HasSuffix(route, "/wait"):
		h.mu.Lock()
		hold := h.holdContainerWait
		h.mu.Unlock()
		h.startedOnce.Do(func() { close(h.started) })
		if hold {
			<-request.Context().Done()
			return
		}
		h.mu.Lock()
		status := h.waitStatus
		h.mu.Unlock()
		if h.waitDelay > 0 {
			timer := time.NewTimer(h.waitDelay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-request.Context().Done():
				return
			}
		}
		response := map[string]any{"StatusCode": status}
		if h.waitError != "" {
			response["Error"] = map[string]string{"Message": h.waitError}
		}
		writeDockerJSON(writer, response)
	case request.Method == http.MethodPost && strings.HasSuffix(route, "/stop"):
		if h.stopDelay != 0 {
			timer := time.NewTimer(h.stopDelay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-request.Context().Done():
				return
			}
		}
		writer.WriteHeader(http.StatusNoContent)
	case request.Method == http.MethodDelete && strings.HasPrefix(route, "/containers/"):
		writer.WriteHeader(http.StatusNoContent)
	case request.Method == http.MethodGet && strings.HasPrefix(route, "/containers/") && strings.HasSuffix(route, "/json"):
		writeDockerJSON(writer, map[string]any{"Id": "awf-test-container", "Name": "/awf-test", "State": map[string]any{"Status": "exited", "ExitCode": 0}})
	default:
		h.t.Errorf("unexpected fake Docker Engine request: %s %s", request.Method, route)
		http.Error(writer, "unexpected Docker Engine route", http.StatusNotFound)
	}
}

func (h *dockerWorkflowHarness) awaitStreamObservation(ctx context.Context) bool {
	if h.bufferedOutput {
		watch := time.NewTimer(250 * time.Millisecond)
		defer watch.Stop()
		select {
		case <-h.streamObserved:
			h.t.Error("buffered output appeared while the Docker response was still open")
			return true
		case <-watch.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
	select {
	case <-h.streamObserved:
	case <-ctx.Done():
		return false
	case <-time.After(dockerHarnessWatchdog):
		h.t.Errorf("CLI did not display Docker stream fragment within %s", dockerHarnessWatchdog)
		return false
	}
	if !h.holdStreamAfterObservation {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(dockerHarnessWatchdog):
		h.t.Errorf("streaming Docker request was not canceled within %s", dockerHarnessWatchdog)
		return false
	}
}

func flushDockerResponse(writer http.ResponseWriter) {
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (h *dockerWorkflowHarness) installComposeFake(binDir string) {
	h.t.Helper()
	require.NoError(h.t, os.MkdirAll(binDir, 0o750))
	h.composeArgsPath = filepath.Join(h.root, "compose-argv")
	script := `#!/bin/sh
for arg in "$@"; do printf '%s\000' "$arg" >> "$AWF_DOCKER_COMPOSE_ARGS"; done
printf '\000' >> "$AWF_DOCKER_COMPOSE_ARGS"
if [ "$1" != "compose" ]; then exit 64; fi
case " $* " in
  *" config "*) printf '%s\n' '{"services":{"web":{}}}' ;;
  *" ps "*) printf '%s\n' '[{"Name":"awf-web-1","Service":"web","State":"running"}]' ;;
  *" up "*|*" down "*) printf '%s\n' 'compose completed' ;;
  *) printf '%s\n' 'unsupported compose invocation' >&2; exit 64 ;;
esac
`
	require.NoError(h.t, os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o700))
	h.t.Setenv("AWF_DOCKER_COMPOSE_ARGS", h.composeArgsPath)
}

func (h *dockerWorkflowHarness) installCredentialFake(binDir string) {
	h.t.Helper()
	script := "#!/bin/sh\nprintf '%s\\n' '{\"Username\":\"awf\",\"Secret\":\"" + h.CredentialMarker + "\"}'\n"
	require.NoError(h.t, os.WriteFile(filepath.Join(binDir, "docker-credential-awf-test"), []byte(script), 0o700))
}

func (h *dockerWorkflowHarness) clearActive(done <-chan error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeDone == done {
		h.activeDone, h.activeCancel = nil, nil
	}
}

func (h *dockerWorkflowHarness) waitForExecution(done <-chan error) {
	select {
	case <-done:
		h.clearActive(done)
	case <-time.After(dockerHarnessWatchdog):
		h.t.Errorf("Docker workflow command did not stop within %s", dockerHarnessWatchdog)
	}
}

func (h *dockerWorkflowHarness) cancelAndWait() {
	h.mu.Lock()
	cancel, done := h.activeCancel, h.activeDone
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		h.waitForExecution(done)
	}
}

func (h *dockerWorkflowHarness) signalCleanedWithoutContainer() {
	h.mu.Lock()
	started := h.containerStarted
	h.mu.Unlock()
	if !started {
		h.cleanedOnce.Do(func() { close(h.cleaned) })
	}
}

func (h *dockerWorkflowHarness) waitForFakeCleanup() {
	h.mu.Lock()
	started := h.containerStarted
	h.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-h.cleaned:
	case <-time.After(dockerHarnessWatchdog):
		h.t.Errorf("Docker container cleanup did not finish within %s", dockerHarnessWatchdog)
	}
}

func (h *dockerWorkflowHarness) recordComposeEventsLocked() {
	data, err := os.ReadFile(h.composeArgsPath)
	if err != nil || len(data) == 0 {
		return
	}
	for _, invocation := range bytes.Split(data, []byte{0, 0}) {
		if len(invocation) == 0 {
			continue
		}
		parts := bytes.Split(invocation, []byte{0})
		args := make([]string, 0, len(parts))
		for _, part := range parts {
			if len(part) > 0 {
				args = append(args, string(part))
			}
		}
		h.events = append(h.events, dockerEngineEvent{Method: "EXEC", Path: "docker compose", Lifecycle: "docker compose", Args: args})
	}
	_ = os.WriteFile(h.composeArgsPath, nil, 0o600)
}

func redactedAuth(value string) string {
	if value == "" {
		return value
	}

	auth, err := authconfig.Decode(value)
	if err != nil {
		return "[registry auth malformed]"
	}
	if auth.IdentityToken != "" {
		return "[registry auth identity-token]"
	}
	if auth.RegistryToken != "" {
		return "[registry auth registry-token]"
	}
	identity := auth.Username
	if identity == "" && auth.Auth != "" {
		basic, err := base64.StdEncoding.DecodeString(auth.Auth)
		if err == nil {
			identity, _, _ = strings.Cut(string(basic), ":")
		}
	}
	if identity == "" {
		return "[registry auth present]"
	}
	if identity == "awf" {
		return "[registry auth basic helper]"
	}
	// A stable fingerprint distinguishes static fake identities without exposing
	// a user-supplied identity or any credential in test failures or logs.
	fingerprint := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("[registry auth basic identity-%x]", fingerprint[:6])
}

func writeDockerJSON(writer http.ResponseWriter, value any) {
	_ = json.NewEncoder(writer).Encode(value)
}

func writeDockerFrame(writer io.Writer, stream byte, payload string) {
	frame := make([]byte, 8+len(payload))
	frame[0] = stream
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload))) //nolint:gosec // bounded test fixture payload
	copy(frame[8:], payload)
	_, _ = writer.Write(frame)
}

func TestDockerWorkflowStreamsBuildOutputThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.streamMarker = "live-build-fragment"
	output, err := h.RunStreaming(t.Context(), dockerOperationWorkflow("build", fmt.Sprintf(`
      context: "."
      working_dir: %q
      tag: "awf:test"`, h.workspace)))
	require.NoError(t, err, output)
	require.Contains(t, output, h.streamMarker)
	require.Contains(t, output, "status=completed")
	require.Equal(t, "sha256:awf-test-image", h.StateResponse("execute")["image_id"])
}

func TestDockerWorkflowBuffersBuildOutputUntilCompletion(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.bufferedOutput = true
	h.streamMarker = "buffered-build-fragment"
	h.streamObserved = make(chan struct{})
	output, err := h.Run(t.Context(), dockerOperationWorkflow("build", fmt.Sprintf(`
      context: "."
      working_dir: %q
      tag: "awf:test"`, h.workspace)))
	require.NoError(t, err, output)
	require.Contains(t, output, h.streamMarker)
	require.Equal(t, "sha256:awf-test-image", h.StateResponse("execute")["image_id"])
}

func TestDockerWorkflowStreamsRunOutputThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.streamMarker = "live-run-fragment"
	h.streamTail = "unterminated tail"
	output, err := h.RunStreaming(t.Context(), dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q`, h.workspace)))
	require.NoError(t, err, output)
	require.Contains(t, output, h.streamMarker)
	require.Contains(t, output, "status=completed")
	require.Contains(t, output, h.streamTail)
	require.Equal(t, h.streamMarker+"\n"+h.streamTail, h.StateResponse("execute")["stdout"])
	require.EqualValues(t, 0, h.StateResponse("execute")["exit_code"])
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowStreamsCustomStepOutputThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.streamMarker = "live-custom-step-fragment"
	h.inputArgs = []string{"--input=image=override:2", "--input=command=override", "--input=timeout=1"}
	h.waitDelay = 1200 * time.Millisecond
	workflowYAML := fmt.Sprintf(`name: docker-custom-stream
version: "1.0"
states:
  initial: execute
  execute:
    type: docker.run
    config:
      image: "awf:test"
      argv: ["configured", "two words"]
      timeout: 0
      working_dir: %q
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
`, h.workspace)
	output, err := h.RunStreaming(t.Context(), workflowYAML)
	require.NoError(t, err, output)
	create := requireDockerEvent(t, h.Events(), http.MethodPost, "/containers/create")
	require.Equal(t, "awf:test", create.Image)
	require.Equal(t, []string{"configured", "two words"}, create.Args)
	require.Contains(t, output, h.streamMarker)
	require.Contains(t, output, "status=completed")
	executeState := h.State("execute")
	require.Equal(t, h.streamMarker+"\n", executeState.Data["stdout"])
	require.Equal(t, 0, executeState.ExitCode)
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowStreamsOutputUntilCallerCancellationThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.streamMarker = "live-cancellation-fragment"
	h.holdStreamAfterObservation = true
	ctx, cancel := context.WithCancel(t.Context())
	result := runDockerWorkflowStreamingAsyncContext(h, ctx, dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q`, h.workspace)))
	requireSignal(t, h.streamObserved, "CLI stream fragment")
	cancel()
	requireSignal(t, h.Cleaned(), "container cleanup")
	completed := requireDockerRunResult(t, result)
	require.True(t, completed.cleanupAtCompletion, "container cleanup must precede public workflow completion")
	require.ErrorIs(t, completed.err, context.Canceled)
	require.Contains(t, completed.output, h.streamMarker)
	require.Equal(t, workflow.StatusFailed, h.State("execute").Status)
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowBuildsImageThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	require.NoError(t, os.WriteFile(
		filepath.Join(h.workspace, "Dockerfile"),
		[]byte("FROM scratch AS build\nFROM scratch AS runtime\n"),
		0o600,
	))
	output, err := h.Run(t.Context(), dockerOperationWorkflow("build", fmt.Sprintf(`
      context: "."
      working_dir: %q
      tag: "awf:test"
      target: "runtime"`, h.workspace)))
	require.NoError(t, err, "%s\nevents: %#v", output, h.Events())
	require.Contains(t, output, "status=completed")
	require.Equal(t, "sha256:awf-test-image", h.StateResponse("execute")["image_id"])
	buildEvent := requireDockerEvent(t, h.Events(), http.MethodPost, "/build")
	require.Equal(t, "runtime", buildEvent.Target)
}

func TestDockerWorkflowPushesImageThroughRootCommand(t *testing.T) {
	staticAuth := base64.StdEncoding.EncodeToString([]byte("static-user:static-password"))
	tests := []struct {
		name         string
		registry     string
		config       string
		helpers      map[string]string
		expectedAuth string
		expectedTag  string
		wantError    bool
	}{
		{
			name:         "Docker Hub static auth",
			registry:     "docker.io",
			config:       `{"auths":{"https://index.docker.io/v1/":{"auth":"` + staticAuth + `"}}}`,
			expectedAuth: "[registry auth basic identity-b1e8ad6c2e8d]",
		},
		{
			name:        "GHCR namespace uses credentials for the registry host",
			registry:    "ghcr.io/myorg",
			expectedTag: "ghcr.io/myorg/myapp:1",
			config:      `{"credHelpers":{"ghcr.io":"ghcr"},"credsStore":"global"}`,
			helpers: map[string]string{
				"ghcr":   `[ "$registry" = ghcr.io ] || exit 1; printf '%s\n' '{"Username":"awf","Secret":"ghcr-helper-secret"}'`,
				"global": `printf '%s\n' '{"Username":"wrong-global-user","Secret":"wrong-global-secret"}'`,
			},
			expectedAuth: "[registry auth basic helper]",
		},
		{
			name:     "ECR token from global helper",
			registry: "123456789012.dkr.ecr.eu-west-1.amazonaws.com",
			config:   `{"credsStore":"ecr-login"}`,
			helpers: map[string]string{
				"ecr-login": `printf '%s\n' '{"Username":"<token>","Secret":"opaque-ecr-token"}'`,
			},
			expectedAuth: "[registry auth identity-token]",
		},
		{
			name:      "helper failure is sanitized",
			registry:  "private.example",
			config:    `{"credHelpers":{"private.example":"failing"}}`,
			helpers:   map[string]string{"failing": `printf '%s\n' 'credential-helper-private-secret' >&2; exit 1`},
			wantError: true,
		},
	}
	for index := range tests {
		test := &tests[index]
		t.Run(test.name, func(t *testing.T) {
			h := newDockerWorkflowHarness(t, "")
			configDir := os.Getenv("DOCKER_CONFIG")
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(test.config), 0o600))
			for name, command := range test.helpers {
				script := "#!/bin/sh\nread registry\n" + command + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(h.root, "bin", "docker-credential-"+name), []byte(script), 0o700))
			}

			output, err := h.Run(t.Context(), dockerOperationWorkflow("push", fmt.Sprintf(`
      tag: "myapp:1"
      registry: %q`, test.registry)))
			if test.wantError {
				require.EqualError(t, err, "workflow reached terminal failure state: failed")
				require.Equal(t, "step execution failed", h.State("execute").Error)
				require.NotContains(t, output+h.State("execute").Error+h.capturedLogs(), "credential-helper-private-secret")
				for _, event := range h.Events() {
					require.False(t, event.Method == http.MethodPost && strings.HasSuffix(event.Path, "/push"))
				}
				return
			}

			require.NoError(t, err, output)
			require.Contains(t, output, "status=completed")
			require.Equal(t, "sha256:awf-test-digest", h.StateResponse("execute")["digest"])
			event := requireDockerEventSuffix(t, h.Events(), http.MethodPost, "/push")
			require.Equal(t, test.expectedAuth, event.Auth)
			if test.expectedTag != "" {
				require.Equal(t, test.expectedTag, h.StateResponse("execute")["tag"])
				require.Equal(t, "/images/ghcr.io/myorg/myapp/push", event.Path)
			}
			require.NotContains(t, output+fmt.Sprintf("%#v", h.Events())+h.capturedLogs(), "secret")
		})
	}
}

func TestDockerWorkflowRunsContainerThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	require.NoError(t, os.WriteFile(h.MountMarker, []byte("private\n"), 0o600))
	inputs := fmt.Sprintf(`
      image: "awf:test"
      command: "go test -v ./..."
      working_dir: %q
      env:
        CANARY: %q
      volumes:
        - %q`, h.workspace, h.EnvironmentMarker, h.MountMarker+":/private:ro")
	output, err := h.Run(t.Context(), dockerOperationWorkflow("run", inputs))
	require.NoError(t, err, output)
	require.Contains(t, output, "status=completed")
	require.EqualValues(t, 0, h.StateResponse("execute")["exit_code"])
	create := requireDockerEvent(t, h.Events(), http.MethodPost, "/containers/create")
	require.Contains(t, create.Environment, "CANARY="+h.EnvironmentMarker)
	require.Contains(t, create.Mounts, h.MountMarker+":/private:ro")
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowKeepsValidTextWhenCaptureTruncatesATwoByteRune(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	const captureLimit = 1 << 20
	const marker = "[output truncated]"
	h.streamTail = strings.Repeat("x", captureLimit-len(marker)-len("container stdout\n")-1) + "é" + strings.Repeat("x", 100)
	output, err := h.Run(t.Context(), dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q`, h.workspace)))
	require.NoError(t, err, output)
	captured, ok := h.StateResponse("execute")["stdout"].(string)
	require.True(t, ok)
	require.True(t, strings.HasSuffix(captured, marker))
	require.LessOrEqual(t, len(captured), captureLimit)
	require.NotContains(t, captured, "�")
}

func TestDockerWorkflowStopsContainerThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	output, err := h.Run(t.Context(), dockerOperationWorkflow("stop", `
      container_id: "awf-test-container"
      timeout: 2`))
	require.NoError(t, err, output)
	require.Equal(t, true, h.StateResponse("execute")["ok"])
	requireDockerEventSuffix(t, h.Events(), http.MethodPost, "/stop")
}

func TestDockerWorkflowInspectsTargetThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	output, err := h.Run(t.Context(), dockerOperationWorkflow("inspect", `
      target: "awf-test-container"`))
	require.NoError(t, err, output)
	info, ok := h.StateResponse("execute")["info"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "awf-test-container", info["Id"])
	requireDockerEventSuffix(t, h.Events(), http.MethodGet, "/json")
}

func TestDockerWorkflowStartsComposeServicesThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	inputs := fmt.Sprintf(`
      working_dir: %q
      services: ["web"]
      detach: true`, h.workspace)
	output, err := h.Run(t.Context(), dockerOperationWorkflow("compose_up", inputs))
	require.NoError(t, err, output)
	services, ok := h.StateResponse("execute")["services"].([]any)
	require.True(t, ok, "services response has type %T", h.StateResponse("execute")["services"])
	require.Len(t, services, 1)
	service, ok := services[0].(map[string]any)
	require.True(t, ok, "service response has type %T", services[0])
	require.Equal(t, "awf-web-1", service["Name"])
	require.Equal(t, "web", service["Service"])
	require.Equal(t, "running", service["State"])
	events := h.Events()
	requireComposeArgs(t, events, []string{"compose", "-f", filepath.Join(h.workspace, "compose.yaml"), "up", "--detach", "web"})
	requireComposeArgs(t, events, []string{"compose", "-f", filepath.Join(h.workspace, "compose.yaml"), "ps", "--all", "--format", "json", "web"})
}

func TestDockerWorkflowStopsComposeServicesThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	inputs := fmt.Sprintf(`
      working_dir: %q
      volumes: true`, h.workspace)
	output, err := h.Run(t.Context(), dockerOperationWorkflow("compose_down", inputs))
	require.NoError(t, err, output)
	require.Equal(t, true, h.StateResponse("execute")["ok"])
	event := requireDockerEvent(t, h.Events(), "EXEC", "docker compose")
	require.Equal(t, []string{"compose", "-f", filepath.Join(h.workspace, "compose.yaml"), "down", "--volumes"}, event.Args)
}

func TestDockerWorkflowCustomStepFollowsFailureTransitionThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.waitStatus = 23
	workflowYAML := fmt.Sprintf(`name: docker-custom-failure
version: "1.0"
states:
  initial: execute
  execute:
    type: docker.run
    config:
      image: "awf:test"
      working_dir: %q
    on_success: unexpected
    on_failure: recovered
  unexpected:
    type: terminal
    status: failure
  recovered:
    type: terminal
    status: success
`, h.workspace)
	result := runDockerWorkflowAsync(h, workflowYAML)
	requireSignal(t, h.Cleaned(), "container cleanup before failure transition")
	completed := requireDockerRunResult(t, result)
	require.True(t, completed.cleanupAtCompletion, "container cleanup must precede public workflow completion")
	require.NoError(t, completed.err, completed.output)
	executeState := h.State("execute")
	require.Equal(t, workflow.StatusFailed, executeState.Status)
	require.Equal(t, "container stdout\n", executeState.Output)
	require.Equal(t, "container stdout\n", executeState.Data["stdout"])
	require.Equal(t, h.StderrMarker+"\n", executeState.Data["stderr"])
	require.LessOrEqual(t, len(executeState.Data["stdout"].(string)), maxDockerCapturedOutputLen)
	require.LessOrEqual(t, len(executeState.Data["stderr"].(string)), maxDockerCapturedOutputLen)
	require.Equal(t, 23, executeState.ExitCode)
	require.Contains(t, completed.output, "step=recovered status=completed")
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowFailsWhenEngineWaitReportsErrorWithZeroExitCode(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.waitError = "private Docker engine wait detail"
	output, err := h.Run(t.Context(), dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q`, h.workspace)))

	require.EqualError(t, err, "workflow reached terminal failure state: failed")
	execute := h.State("execute")
	require.Equal(t, workflow.StatusFailed, execute.Status)
	require.Contains(t, output, "docker: operation failed: wait for container")
	require.Contains(t, output, "step=failed")
	require.NotContains(t, output+err.Error()+execute.Error+h.capturedLogs(), h.waitError)
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
}

func TestDockerWorkflowStopsAndCleansContainerAfterConfiguredTimeoutThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.HoldContainerWait()
	result := runDockerWorkflowAsync(h, dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q
      timeout: 1`, h.workspace)))
	requireSignal(t, h.Started(), "container start")
	requireSignal(t, h.Cleaned(), "container cleanup")
	completed := requireDockerRunResult(t, result)
	require.True(t, completed.cleanupAtCompletion, "container cleanup must precede public workflow completion")
	require.Error(t, completed.err)
	require.EqualError(t, completed.err, "workflow reached terminal failure state: failed")
	require.Equal(t, workflow.StatusFailed, h.State("execute").Status)
	require.Equal(t, "step execution failed", h.State("execute").Error)
	requireDockerEventSuffix(t, h.Events(), http.MethodPost, "/stop")
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
	require.Contains(t, completed.output, "docker: operation failed: wait for container: context deadline exceeded")
	requireNoDockerMarkers(t, h, completed.output)
}

func TestDockerWorkflowStopsAndCleansContainerAfterCallerCancellationThroughRootCommand(t *testing.T) {
	h := newDockerWorkflowHarness(t, "")
	h.HoldContainerWait()
	h.stopDelay = 2 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	result := runDockerWorkflowAsyncContext(h, ctx, dockerOperationWorkflow("run", fmt.Sprintf(`
      image: "awf:test"
      working_dir: %q
      timeout: 0`, h.workspace)))
	requireSignal(t, h.Started(), "container start")
	cancel()
	requireSignal(t, h.Cleaned(), "container cleanup")
	completed := requireDockerRunResult(t, result)
	require.True(t, completed.cleanupAtCompletion, "container cleanup must precede public workflow completion")
	require.ErrorIs(t, completed.err, context.Canceled)
	require.Equal(t, workflow.StatusFailed, h.State("execute").Status)
	require.Equal(t, "context canceled", h.State("execute").Error)
	require.Contains(t, completed.err.Error(), "context canceled")
	requireDockerEventSuffix(t, h.Events(), http.MethodPost, "/stop")
	requireDockerEventSuffix(t, h.Events(), http.MethodDelete, "/containers/awf-test-container")
	requireNoDockerMarkers(t, h, completed.output+completed.err.Error())
}

type dockerRunResult struct {
	output              string
	err                 error
	cleanupAtCompletion bool
}

func runDockerWorkflowAsync(h *dockerWorkflowHarness, workflow string) <-chan dockerRunResult {
	return runDockerWorkflowAsyncContext(h, h.t.Context(), workflow)
}

func runDockerWorkflowAsyncContext(h *dockerWorkflowHarness, ctx context.Context, workflow string) <-chan dockerRunResult {
	return runDockerWorkflowWithModeAsyncContext(h, ctx, workflow, false)
}

func runDockerWorkflowStreamingAsyncContext(h *dockerWorkflowHarness, ctx context.Context, workflow string) <-chan dockerRunResult {
	h.streamObserved = make(chan struct{})
	return runDockerWorkflowWithModeAsyncContext(h, ctx, workflow, true)
}

func runDockerWorkflowWithModeAsyncContext(h *dockerWorkflowHarness, ctx context.Context, workflow string, streaming bool) <-chan dockerRunResult {
	result := make(chan dockerRunResult, 1)
	go func() {
		var output string
		var err error
		if streaming {
			output, err = h.run(ctx, workflow, true)
		} else {
			output, err = h.Run(ctx, workflow)
		}
		select {
		case <-h.Cleaned():
			result <- dockerRunResult{output: output, err: err, cleanupAtCompletion: true}
		default:
			result <- dockerRunResult{output: output, err: err}
		}
	}()
	return result
}

func requireDockerRunResult(t *testing.T, result <-chan dockerRunResult) dockerRunResult {
	t.Helper()
	select {
	case completed := <-result:
		return completed
	case <-time.After(dockerHarnessWatchdog):
		require.Fail(t, "Docker workflow did not complete")
		return dockerRunResult{}
	}
}

func requireSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(dockerHarnessWatchdog):
		require.Failf(t, "timed out", "did not observe %s", name)
	}
}

func requireNoDockerMarkers(t *testing.T, h *dockerWorkflowHarness, observed string) {
	t.Helper()
	observed += h.capturedLogs()
	for _, marker := range []string{h.CredentialMarker, h.HostMarker, h.EnvironmentMarker, h.MountMarker, h.StderrMarker} {
		require.NotContains(t, observed, marker)
	}
}

func (h *dockerWorkflowHarness) capturedLogs() string {
	h.t.Helper()
	var captured strings.Builder
	paths := []string{filepath.Join(h.root, "audit.jsonl"), filepath.Join(h.storage, "logs")}
	for _, root := range paths {
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil || info.Size() > 1<<20 {
				return nil
			}
			data, err := os.ReadFile(path)
			if err == nil {
				captured.Write(data)
			}
			return nil
		})
	}
	return captured.String()
}

func dockerOperationWorkflow(operation, inputs string) string {
	return fmt.Sprintf(`name: docker-%s
version: "1.0"
states:
  initial: execute
  execute:
    type: operation
    operation: docker.%s
    inputs:%s
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
`, operation, operation, inputs)
}

func requireDockerEvent(t *testing.T, events []dockerEngineEvent, method, path string) dockerEngineEvent {
	t.Helper()
	for _, event := range events {
		if event.Method == method && event.Path == path {
			return event
		}
	}
	require.Failf(t, "missing Docker event", "%s %s not found in %#v", method, path, events)
	return dockerEngineEvent{}
}

func requireDockerEventSuffix(t *testing.T, events []dockerEngineEvent, method, suffix string) dockerEngineEvent {
	t.Helper()
	for _, event := range events {
		if event.Method == method && strings.HasSuffix(event.Path, suffix) {
			return event
		}
	}
	require.Failf(t, "missing Docker event", "%s *%s not found in %#v", method, suffix, events)
	return dockerEngineEvent{}
}

func requireComposeArgs(t *testing.T, events []dockerEngineEvent, expected []string) {
	t.Helper()
	for _, event := range events {
		if event.Method == "EXEC" && event.Path == "docker compose" && fmt.Sprint(event.Args) == fmt.Sprint(expected) {
			return
		}
	}
	require.Failf(t, "missing Compose invocation", "%#v not found in %#v", expected, events)
}
