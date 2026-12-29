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
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/executor"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/require"
)

const (
	probeDirEnv  = "AWF_LIFECYCLE_PROBE_DIR"
	probeName    = "lifecycle-probe"
	probeVersion = "1.0.0"
)

type lifecycleProbe struct {
	sdk.BasePlugin
	dir string
	mu  sync.Mutex
}

var _ sdk.EventSubscriber = (*lifecycleProbe)(nil)

func (*lifecycleProbe) Patterns() []string { return []string{"workflow.*", "step.*"} }

func (p *lifecycleProbe) Init(context.Context, map[string]any) error {
	return p.record(&probeRecord{Kind: "init"})
}

func (p *lifecycleProbe) Shutdown(context.Context) error {
	return p.record(&probeRecord{Kind: "shutdown"})
}

func (p *lifecycleProbe) HandleEvent(_ context.Context, e sdk.Event) ([]sdk.Event, error) {
	event := lifecycleRecord(e.Type, e.Metadata)
	event.ID, event.Source = e.ID, e.Source
	return nil, p.record(&event)
}

func (p *lifecycleProbe) record(event *probeRecord) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(p.dir, "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		err = errors.Join(json.NewEncoder(f).Encode(event), f.Close())
	}
	if err == nil {
		return nil
	}

	// Subscriber errors are isolated from the command result. Preserve the first one for the parent.
	report, openErr := os.OpenFile(filepath.Join(p.dir, "fixture.err"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(openErr, os.ErrExist) {
		return err
	}
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	_, writeErr := report.WriteString(err.Error())
	return errors.Join(err, writeErr, report.Close())
}

func lifecycleRecord(kind string, metadata map[string]string) probeRecord {
	return probeRecord{
		Kind: "event", Type: kind, Run: metadata["workflow_id"],
		Workflow: metadata["workflow_name"], Step: metadata["step_name"], Outcome: metadata["outcome"],
	}
}

type probeRecord struct {
	Kind     string `json:"kind"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Source   string `json:"source,omitempty"`
	Run      string `json:"workflow_id,omitempty"`
	Workflow string `json:"workflow_name,omitempty"`
	Step     string `json:"step_name,omitempty"`
	Outcome  string `json:"outcome,omitempty"`
}

func installProbe(t *testing.T, env rootCommandTestEnvironment, enabled bool) string {
	t.Helper()
	dir, err := filepath.Abs(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { checkProbe(t, dir) })
	t.Setenv(probeDirEnv, dir)
	plugins := filepath.Join(dir, "plugins")
	t.Setenv("AWF_PLUGINS_PATH", plugins)
	pluginDir := filepath.Join(plugins, probeName)
	require.NoError(t, os.MkdirAll(pluginDir, 0o700))
	const manifest = `name: lifecycle-probe
version: 1.0.0
awf_version: ">=0.8.0"
capabilities: [events]
events:
  subscribe: ["workflow.*", "step.*"]
`
	manifestPath := filepath.Join(pluginDir, "plugin.yaml")
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o600))
	installed, err := pluginmgr.NewManifestParser().ParseFile(manifestPath)
	require.NoError(t, err)
	require.Equal(t, probeName, installed.Name)
	require.Equal(t, probeVersion, installed.Version)
	require.Equal(t, installed.Events.Subscribe, new(lifecycleProbe).Patterns())
	installCurrentTestExecutable(t, pluginmgr.PluginBinaryPath(pluginDir))
	store := pluginmgr.NewJSONPluginStateStore(pluginmgr.PluginStateDirectory(env.storageDir))
	require.NoError(t, store.SetEnabled(t.Context(), probeName, enabled))
	require.NoError(t, store.Save(t.Context()))
	return dir
}

func checkProbe(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "fixture.err"))
	require.ErrorIs(t, err, os.ErrNotExist, "%s", data)
}

func requireProbeInit(t *testing.T, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	// Read only the marker before submission. Validate the full log after shutdown.
	for {
		checkProbe(t, dir)
		f, err := os.Open(filepath.Join(dir, "events.jsonl"))
		if !errors.Is(err, os.ErrNotExist) {
			require.NoError(t, err)
			line, readErr := bufio.NewReader(f).ReadString('\n')
			require.NoError(t, f.Close())
			if !errors.Is(readErr, io.EOF) {
				require.NoError(t, readErr)
				require.JSONEq(t, `{"kind":"init"}`, line)
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for subscriber initialization: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func probeEvents(t *testing.T, dir string) []probeRecord {
	t.Helper()
	checkProbe(t, dir)
	data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(data, []byte("\n")), "incomplete probe record")
	var records []probeRecord
	for line := range bytes.SplitSeq(data[:len(data)-1], []byte("\n")) {
		var r probeRecord
		require.True(t, json.Valid(line), "malformed probe line %d", len(records)+1)
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		require.NoError(t, decoder.Decode(&r), "probe line %d", len(records)+1)
		records = append(records, r)
	}
	require.GreaterOrEqual(t, len(records), 2)
	require.Equal(t, probeRecord{Kind: "init"}, records[0])
	require.Equal(t, probeRecord{Kind: "shutdown"}, records[len(records)-1])
	events := records[1 : len(records)-1]
	ids := map[string]bool{}
	for i := range events {
		e := &events[i]
		require.Equal(t, "event", e.Kind)
		require.NotEmpty(t, e.ID)
		require.False(t, ids[e.ID])
		ids[e.ID] = true
		require.Equal(t, "core", e.Source)
	}
	return events
}

type lifecycleCase struct {
	name, command, status, outcome, diagnostic string
	types                                      []string
}

var lifecycleCases = []lifecycleCase{
	{"success", "echo ready", "completed", "success", "", []string{"workflow.started", "step.started", "step.completed", "workflow.completed"}},
	{"failure", `echo "data: probe-failure" >&2 && exit 23`, "failed", "failure", "data: probe-failure", []string{"workflow.started", "step.started", "step.failed", "workflow.failed"}},
}

func (c lifecycleCase) write(t *testing.T, env rootCommandTestEnvironment) {
	t.Helper()
	// The commands use shell builtins. Keep host agent CLIs out of discovery.
	t.Setenv("PATH", env.workflowDir)
	env.writeWorkflow(t, c.name, fmt.Sprintf(`name: %[1]s
version: "1.0.0"
states:
  initial: execute-%[1]s
  execute-%[1]s:
    type: step
    command: %q
    on_success: done
  done:
    type: terminal
    status: success
`, c.name, c.command))
}

func (c lifecycleCase) assertEvents(t *testing.T, id string, events []probeRecord) {
	t.Helper()
	require.Len(t, events, len(c.types), "subscriber callbacks for %s: %v", id, lifecycleTypes(events))
	for i, kind := range c.types {
		e := &events[i]
		require.Equal(t, id, e.Run)
		require.Equal(t, kind, e.Type)
		isTerminal := i == len(events)-1
		if i == 0 || isTerminal {
			require.Equal(t, c.name, e.Workflow)
			require.Empty(t, e.Step)
		} else {
			require.Equal(t, "execute-"+c.name, e.Step)
			require.Empty(t, e.Workflow)
		}
		if isTerminal {
			require.Equal(t, c.outcome, e.Outcome)
		} else {
			require.Empty(t, e.Outcome)
		}
	}
}

type lifecycleTerminal struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

type lifecycleResult struct {
	id, frames, body, output, checkpointID string
	err                                    error
}

func (c lifecycleCase) checkHTTP(t *testing.T, ctx context.Context, base, id string, resp *http.Response, peerID string) lifecycleTerminal {
	t.Helper()
	frames := capabilityTerminalEvents(t, resp, id, c.status)
	require.Equal(t, c.status, waitForTerminalStatus(t, base, id))
	body := capabilityStatus(t, ctx, base, id, c.status)
	if peerID != "" {
		require.NotContains(t, frames, peerID)
		require.NotContains(t, body, peerID)
	}
	return assertLifecycleResult(t, c, lifecycleResult{id: id, frames: frames, body: body})
}

func assertLifecycleResult(t *testing.T, c lifecycleCase, observed lifecycleResult) lifecycleTerminal {
	t.Helper()
	if observed.id == "" {
		return assertLifecycleCLI(t, c, observed)
	}
	id, frames, body := observed.id, observed.frames, observed.body
	var terminals []lifecycleTerminal
	// capabilityTerminalEvents concatenates data lines without newlines.
	// Use JSON boundaries because a diagnostic can itself contain "data: ".
	for remaining := frames; remaining != ""; {
		payload, ok := strings.CutPrefix(remaining, "data: ")
		require.True(t, ok, "missing SSE data prefix")
		var frame struct {
			lifecycleTerminal
			Step string `json:"step"`
		}
		decoder := json.NewDecoder(strings.NewReader(payload))
		require.NoError(t, decoder.Decode(&frame))
		remaining = payload[decoder.InputOffset():]
		if frame.Kind == "workflow.completed" || frame.Kind == "workflow.failed" {
			terminals = append(terminals, frame.lifecycleTerminal)
		}
		if strings.HasPrefix(frame.Kind, "step.") || frame.Step != "" {
			require.Equal(t, "execute-"+c.name, frame.Step)
		}
	}
	require.Len(t, terminals, 1)
	terminal := terminals[0]
	require.Equal(t, c.types[len(c.types)-1], terminal.Kind)
	require.Equal(t, c.status, terminal.Status)
	var response struct {
		Body struct {
			ID       string `json:"execution_id"`
			Workflow string `json:"workflow_name"`
			Status   string `json:"status"`
		}
	}
	require.NoError(t, json.Unmarshal([]byte(body), &response))
	require.Equal(t, id, response.Body.ID)
	require.Equal(t, c.name, response.Body.Workflow)
	require.Equal(t, c.status, response.Body.Status)
	require.NotContains(t, body, errProbePublish.Error())
	require.NotContains(t, frames, errProbePublish.Error())
	if c.diagnostic == "" {
		require.Empty(t, terminal.Error)
	} else {
		require.Contains(t, terminal.Error, c.diagnostic)
	}
	return terminal
}

func runLifecycleCLI(t *testing.T, env rootCommandTestEnvironment, name, dir string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if dir != "" {
		// Init can block inside the RPC. Cancel the command on a fixture error
		// and join the watcher before restoring the environment.
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := os.Stat(filepath.Join(dir, "fixture.err")); !errors.Is(err, os.ErrNotExist) {
						cancel()
						return
					}
				}
			}
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	output, err := env.executeArgs(t, ctx, "run", name, "--format=json")
	if dir != "" {
		checkProbe(t, dir)
	}
	require.NoError(t, ctx.Err(), "lifecycle CLI timed out waiting for initialization or completion")
	return output, err
}

func (c lifecycleCase) execute(t *testing.T, env rootCommandTestEnvironment, mode, dir string) (string, lifecycleTerminal) {
	t.Helper()
	c.write(t, env)
	if mode == "serve" {
		base, stop := startRootServe(t, env.storageDir, cli.NewRootCommand(func(cfg *cli.Config) {
			for _, option := range env.options {
				option(cfg)
			}
		}), io.Discard)
		if dir != "" {
			requireProbeInit(t, dir)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		id := postRun(t, base, "local/"+c.name)
		terminal := c.checkHTTP(t, ctx, base, id, capabilityStream(t, ctx, base, id), "")
		stop()
		return id, terminal
	}
	output, err := runLifecycleCLI(t, env, c.name, dir)
	checkpoint := env.loadExecutionByWorkflowName(t, c.name)
	observed := lifecycleResult{output: output, err: err, checkpointID: checkpoint.WorkflowID}
	terminal := assertLifecycleResult(t, c, observed)
	return checkpoint.WorkflowID, terminal
}

func assertLifecycleCLI(t *testing.T, c lifecycleCase, observed lifecycleResult) lifecycleTerminal {
	t.Helper()
	output, err := observed.output, observed.err
	if c.status == "completed" {
		require.NoError(t, err, "%s", output)
	} else {
		var exit interface{ ExitCode() int }
		require.ErrorAs(t, err, &exit)
		require.Equal(t, cli.ExitExecution, exit.ExitCode())
		require.ErrorContains(t, err, c.diagnostic)
		require.NotErrorIs(t, err, errProbePublish)
		require.NotContains(t, err.Error(), errProbePublish.Error())
	}
	var result struct {
		ID     string `json:"workflow_id"`
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result), "%s", output)
	require.NotContains(t, output, errProbePublish.Error())
	require.Equal(t, c.status, result.Status)
	require.NotEmpty(t, result.ID)
	require.Equal(t, observed.checkpointID, result.ID)
	if c.diagnostic == "" {
		require.Empty(t, result.Error)
	} else {
		require.Contains(t, result.Error, c.diagnostic)
	}
	return lifecycleTerminal{Status: result.Status, Error: result.Error}
}

func (c lifecycleCase) subscriberSequence(t *testing.T, mode string) []string {
	t.Helper()
	env := newRootCommandTestEnvironment(t)
	dir := installProbe(t, env, true)
	id, _ := c.execute(t, env, mode, dir)
	events := probeEvents(t, dir)
	c.assertEvents(t, id, events)
	return lifecycleTypes(events)
}

func lifecycleTypes(events []probeRecord) []string {
	types := make([]string, len(events))
	for i := range events {
		types[i] = events[i].Type
	}
	return types
}

func TestConfiguredSubscriberReceivesEquivalentRunAndServeEvents(t *testing.T) {
	for _, c := range lifecycleCases {
		t.Run(c.name, func(t *testing.T) {
			var cliTypes []string
			if !t.Run("run", func(t *testing.T) { cliTypes = c.subscriberSequence(t, "run") }) {
				return
			}
			t.Run("serve", func(t *testing.T) {
				require.Equal(t, cliTypes, c.subscriberSequence(t, "serve"))
			})
		})
	}
}

func TestHTTPExecutionWithDisabledSubscriber(t *testing.T) {
	env := newRootCommandTestEnvironment(t)
	dir := installProbe(t, env, false)
	lifecycleCases[0].execute(t, env, "serve", "")
	checkProbe(t, dir)
	require.NoFileExists(t, filepath.Join(dir, "events.jsonl"))
}

var errProbePublish = errors.New("probe publisher unavailable")

type failingPublisher struct {
	mu       sync.Mutex
	attempts []probeRecord
}

var _ ports.EventPublisher = (*failingPublisher)(nil)

func (p *failingPublisher) Publish(_ context.Context, e *pluginmodel.DomainEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts = append(p.attempts, lifecycleRecord(e.Type, e.Metadata))
	return errProbePublish
}

func (*failingPublisher) Close() error { return nil }

func (p *failingPublisher) snapshot() []probeRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.attempts)
}

func TestPublisherFailuresPreserveCLIAndHTTPResults(t *testing.T) {
	for _, c := range lifecycleCases {
		t.Run(c.name, func(t *testing.T) {
			for _, mode := range []string{"run", "serve"} {
				t.Run(mode, func(t *testing.T) {
					env := newRootCommandTestEnvironment(t)
					t.Setenv("AWF_PLUGINS_PATH", t.TempDir())
					_, ordinary := c.execute(t, env, mode, "")
					env = newRootCommandTestEnvironment(t)
					t.Setenv("AWF_PLUGINS_PATH", t.TempDir())
					p := new(failingPublisher)
					env.options = []cli.RootOption{cli.WithExecutionSetupOptions(application.WithEventPublisher(p))}
					id, faulted := c.execute(t, env, mode, "")
					c.assertEvents(t, id, p.snapshot())
					require.Equal(t, ordinary, faulted)
				})
			}
		})
	}
}

type lifecycleBarrier struct {
	entered chan struct{}
	release chan struct{}
}

func (b *lifecycleBarrier) Execute(ctx context.Context, cmd *ports.Command) (*ports.CommandResult, error) {
	select {
	case b.entered <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-b.release:
		return executor.NewShellExecutor().Execute(ctx, cmd)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// postRun uses t.Context. The barrier needs the same deadline for the POST body,
// both entry signals and the two open SSE streams.
func postLifecycleRun(t *testing.T, ctx context.Context, base, name string) string {
	t.Helper()
	status, body := doConversationRequest(t, ctx, http.MethodPost, base+"/api/workflows/local/"+name+"/run", []byte(`{"inputs":{}}`), nil)
	require.Equal(t, http.StatusAccepted, status, "%s", body)
	var response struct {
		Body struct {
			ID string `json:"execution_id"`
		}
	}
	require.NoError(t, json.Unmarshal(body, &response))
	require.NotEmpty(t, response.Body.ID)
	return response.Body.ID
}

func TestConcurrentHTTPRunsKeepSubscriberEventsScoped(t *testing.T) {
	cliTypes := make([][]string, len(lifecycleCases))
	for i, c := range lifecycleCases {
		cliTypes[i] = c.subscriberSequence(t, "run")
	}
	env := newRootCommandTestEnvironment(t)
	dir := installProbe(t, env, true)
	for _, c := range lifecycleCases {
		c.write(t, env)
	}
	b := &lifecycleBarrier{make(chan struct{}, 2), make(chan struct{})}
	base, stop := startRootServe(t, env.storageDir, cli.NewRootCommand(cli.WithCommandExecutor(b)), io.Discard)
	requireProbeInit(t, dir)
	release := sync.OnceFunc(func() { close(b.release) })
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ids := make([]string, len(lifecycleCases))
	for i, c := range lifecycleCases {
		ids[i] = postLifecycleRun(t, ctx, base, c.name)
	}
	require.NotEqual(t, ids[0], ids[1])
	for range ids {
		select {
		case <-b.entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	streams := make([]*http.Response, len(ids))
	for i, id := range ids {
		streams[i] = capabilityStream(t, ctx, base, id)
		mediaType, _, err := mime.ParseMediaType(streams[i].Header.Get("Content-Type"))
		require.NoError(t, err)
		require.Equal(t, "text/event-stream", mediaType)
	}
	release()
	for i, id := range ids {
		lifecycleCases[i].checkHTTP(t, ctx, base, id, streams[i], ids[1-i])
	}
	stop()
	events := probeEvents(t, dir)
	require.Len(t, events, 8)
	groups := map[string][]probeRecord{}
	for i := range events {
		id := events[i].Run
		require.Contains(t, ids, id)
		groups[id] = append(groups[id], events[i])
	}
	for i, id := range ids {
		lifecycleCases[i].assertEvents(t, id, groups[id])
		require.Equal(t, cliTypes[i], lifecycleTypes(groups[id]))
	}
}
