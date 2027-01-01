//go:build integration

package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifierdiscord "github.com/awf-project/cli/plugins/notifier-discord"
	notifierslack "github.com/awf-project/cli/plugins/notifier-slack"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
)

type delegationFixtureRole string

const (
	delegationFixtureRoleCaller   delegationFixtureRole = "caller"
	delegationFixtureRoleTarget   delegationFixtureRole = "target"
	delegationFixtureRoleAdapterA delegationFixtureRole = "adapter-a"
	delegationFixtureRoleAdapterB delegationFixtureRole = "adapter-b"
	delegationFixtureRoleObserver delegationFixtureRole = "observer"
	delegationFixtureRoleLegacy   delegationFixtureRole = "legacy"
	delegationFixtureRoleSchema   delegationFixtureRole = "schema-metadata"
	delegationFixtureRoleSlack    delegationFixtureRole = "notifier-slack"
	delegationFixtureRoleDiscord  delegationFixtureRole = "notifier-discord"
)

const (
	delegationEventInit           = "init"
	delegationEventShutdown       = "shutdown"
	delegationEventListOperations = "list-operations"
	delegationEventExecute        = "execute"
	delegationEventBeforeDelegate = "before-delegate"
	delegationEventSDKResult      = "sdk-result"
	delegationEventSDKError       = "sdk-error"
	delegationEventCapture        = "capture"
	delegationEventTargetEntered  = "target-entered"
	delegationEventTargetExited   = "target-exited"
	delegationEventObserved       = "observed-event"
	delegationEventProcessExited  = "process-exited"
	delegationEventTransportError = "transport-error"
)

const delegationFixtureHandshakeValueEnv = "AWF_DELEGATION_FIXTURE_HANDSHAKE_VALUE"

type delegationFixtureRecord struct {
	Sequence       int64
	Role           delegationFixtureRole
	Event          string
	Scenario       string
	Operation      string
	RootCallID     string
	BarrierKey     string
	PID            int
	AtUnixNano     int64
	DeadlineNano   int64
	Inputs         map[string]any
	Config         map[string]any
	Data           map[string]any
	Success        bool
	Error          string
	ErrorCode      sdk.DelegationErrorCode
	IsCanceled     bool
	IsDeadline     bool
	ObservedType   string
	ObservedSource string
	WaitForRelease bool
}

type delegationFixtureCoordinator struct {
	listener net.Listener
	socket   string

	mu      sync.Mutex
	records []delegationFixtureRecord
	waiters map[string]net.Conn
	changed chan struct{}

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newDelegationFixtureCoordinator(t *testing.T, root string) *delegationFixtureCoordinator {
	t.Helper()
	socket := filepath.Join(root, "delegation.sock")
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "unix", socket)
	require.NoError(t, err)
	coordinator := &delegationFixtureCoordinator{
		listener: listener,
		socket:   socket,
		waiters:  make(map[string]net.Conn),
		changed:  make(chan struct{}),
	}
	coordinator.wg.Add(1)
	go coordinator.accept()
	t.Cleanup(coordinator.close)
	return coordinator
}

func (c *delegationFixtureCoordinator) accept() {
	defer c.wg.Done()
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		c.wg.Add(1)
		go c.receive(conn)
	}
}

func (c *delegationFixtureCoordinator) receive(conn net.Conn) {
	defer c.wg.Done()
	var record delegationFixtureRecord
	if err := json.NewDecoder(conn).Decode(&record); err != nil {
		_ = conn.Close()
		return
	}

	c.mu.Lock()
	record.Sequence = int64(len(c.records) + 1)
	c.records = append(c.records, record)
	close(c.changed)
	c.changed = make(chan struct{})
	if record.WaitForRelease && record.BarrierKey != "" {
		c.waiters[record.BarrierKey] = conn
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	_, _ = io.WriteString(conn, "ack\n")
	_ = conn.Close()
}

// waitForEntry also observes command completion so an early failure cannot
// leave the test waiting for a target that never started.
func (c *delegationFixtureCoordinator) waitForEntry(
	t *testing.T, command *delegationAsyncCommand, rootCallID string,
) delegationFixtureRecord {
	t.Helper()
	match := func(record delegationFixtureRecord) bool {
		return record.Event == delegationEventTargetEntered && record.Role == delegationFixtureRoleTarget &&
			record.RootCallID == rootCallID
	}
	for {
		c.mu.Lock()
		record, found := findDelegationRecord(c.records, match)
		changed := c.changed
		c.mu.Unlock()
		if found {
			return record
		}
		select {
		case <-command.done:
			return requireDelegationRecord(t, command.result.Records, match)
		case <-changed:
		}
	}
}

func (c *delegationFixtureCoordinator) release(key string) error {
	c.mu.Lock()
	conn, found := c.waiters[key]
	if found {
		delete(c.waiters, key)
	}
	c.mu.Unlock()
	if !found {
		return fmt.Errorf("delegation barrier %q is not waiting", key)
	}
	_, err := io.WriteString(conn, "release\n")
	closeErr := conn.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func (c *delegationFixtureCoordinator) snapshot() []delegationFixtureRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	records := make([]delegationFixtureRecord, len(c.records))
	copy(records, c.records)
	return records
}

func (c *delegationFixtureCoordinator) close() {
	c.closeOnce.Do(func() {
		_ = c.listener.Close()
		c.mu.Lock()
		for key, conn := range c.waiters {
			_ = conn.Close()
			delete(c.waiters, key)
		}
		c.mu.Unlock()
		c.wg.Wait()
	})
}

type delegationFixturePaths struct {
	Root               string
	Storage            string
	Workflows          string
	Plugins            string
	XDGData            string
	XDGConfig          string
	XDGState           string
	AuditLog           string
	SlackObserverURL   string
	DiscordObserverURL string
	SocketPath         string
}

type delegationFixture struct {
	t           *testing.T
	paths       delegationFixturePaths
	coordinator *delegationFixtureCoordinator
}

type delegationManifest struct {
	binaryPath   string
	manifestPath string
	role         delegationFixtureRole
	allow        []string
	description  string
}

type delegationPluginState struct {
	Enabled bool
	Config  map[string]any
}

type delegationCommandResult struct {
	Stdout     string
	Stderr     string
	Err        error
	FinishedAt time.Time
	Records    []delegationFixtureRecord
}

type slackObservedRequest struct {
	Method string
	Host   string
	Path   string
	Query  string
	Body   string
}

type slackForwardingDoer struct{}

type discordForwardingDoer struct{}

func (discordForwardingDoer) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Hostname() != "discord.com" && request.URL.Hostname() != "discord.test" {
		return nil, fmt.Errorf("Discord fixture rejected unexpected destination")
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if transportError, readErr := os.ReadFile(executable + ".discord-transport-error"); readErr == nil {
		return nil, errors.New(strings.TrimSpace(string(transportError)))
	} else if !os.IsNotExist(readErr) {
		return nil, fmt.Errorf("read Discord transport-error sidecar: %w", readErr)
	}
	observerURL, err := os.ReadFile(executable + ".discord-observer-url")
	if err != nil {
		return nil, fmt.Errorf("read Discord observer sidecar: %w", err)
	}
	destination, err := url.Parse(strings.TrimSpace(string(observerURL)))
	if err != nil {
		return nil, fmt.Errorf("parse Discord observer sidecar: %w", err)
	}
	if err := validateDiscordObserverDestination(request.Context(), destination); err != nil {
		return nil, err
	}
	forwarded := request.Clone(request.Context())
	forwarded.URL.Scheme = destination.Scheme
	forwarded.URL.Host = destination.Host
	forwarded.Host = request.URL.Host
	forwarded.Header.Set("X-AWF-Original-Host", request.URL.Host)
	return (&http.Client{
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}).Do(forwarded)
}

func validateDiscordObserverDestination(ctx context.Context, destination *url.URL) error {
	if destination.Scheme != "http" && destination.Scheme != "https" {
		return fmt.Errorf("Discord fixture rejected observer URL scheme %q", destination.Scheme)
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, destination.Hostname())
	if err != nil {
		return fmt.Errorf("resolve Discord observer destination: %w", err)
	}
	if len(addresses) == 0 {
		return errors.New("Discord fixture rejected observer destination without an address")
	}
	for _, address := range addresses {
		if !address.IP.IsLoopback() {
			return fmt.Errorf("Discord fixture rejected non-loopback observer destination %q", destination.Hostname())
		}
	}
	return nil
}

func (slackForwardingDoer) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Hostname() != "slack.com" {
		return nil, fmt.Errorf("Slack fixture rejected non-Slack destination")
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if transportError, readErr := os.ReadFile(executable + ".slack-transport-error"); readErr == nil {
		return nil, errors.New(strings.TrimSpace(string(transportError)))
	} else if !os.IsNotExist(readErr) {
		return nil, fmt.Errorf("read Slack transport-error sidecar: %w", readErr)
	}
	observerURL, err := os.ReadFile(executable + ".slack-observer-url")
	if err != nil {
		return nil, fmt.Errorf("read Slack observer sidecar: %w", err)
	}
	destination, err := http.NewRequestWithContext(request.Context(), request.Method, strings.TrimSpace(string(observerURL)), nil)
	if err != nil {
		return nil, err
	}
	if err := validateSlackObserverDestination(request.Context(), destination.URL); err != nil {
		return nil, err
	}
	forwarded := request.Clone(request.Context())
	forwarded.URL.Scheme = destination.URL.Scheme
	forwarded.URL.Host = destination.URL.Host
	forwarded.Host = "slack.com"
	forwarded.Header.Set("X-AWF-Original-Host", request.URL.Host)
	return (&http.Client{
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}).Do(forwarded)
}

func validateSlackObserverDestination(ctx context.Context, destination *url.URL) error {
	if destination.Scheme != "http" && destination.Scheme != "https" {
		return fmt.Errorf("Slack fixture rejected observer URL scheme %q", destination.Scheme)
	}
	host := destination.Hostname()
	if host == "" {
		return errors.New("Slack fixture rejected observer URL without a host")
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve Slack observer destination: %w", err)
	}
	if len(addresses) == 0 {
		return errors.New("Slack fixture rejected observer destination without an address")
	}
	for _, address := range addresses {
		if !address.IP.IsLoopback() {
			return fmt.Errorf("Slack fixture rejected non-loopback observer destination %q", host)
		}
	}
	return nil
}

func TestSlackForwardingDoerRejectsNonLoopbackObserverDestination(t *testing.T) {
	destination, err := url.Parse("http://192.0.2.1:8080")
	require.NoError(t, err)

	err = validateSlackObserverDestination(t.Context(), destination)
	require.EqualError(t, err, `Slack fixture rejected non-loopback observer destination "192.0.2.1"`)
}

type observedSlackPlugin struct {
	*notifierslack.Plugin
}

type observedDiscordPlugin struct {
	*notifierdiscord.Plugin
}

func (p *observedDiscordPlugin) Init(ctx context.Context, config map[string]any) error {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{Role: delegationFixtureRoleDiscord, Event: delegationEventInit, PID: os.Getpid()}); err != nil {
		return err
	}
	return p.Plugin.Init(ctx, config)
}

func (p *observedDiscordPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	_ = sendDelegationFixtureRecord(delegationFixtureRecord{
		Role: delegationFixtureRoleDiscord, Event: "operation-schema", Operation: name, PID: os.Getpid(),
	})
	return p.Plugin.GetOperationSchema(name)
}

func (p *observedDiscordPlugin) HandleOperation(
	ctx context.Context, name string, inputs map[string]any,
) (*sdk.OperationResult, error) {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role: delegationFixtureRoleDiscord, Event: delegationEventExecute, Operation: name, PID: os.Getpid(),
	}); err != nil {
		return nil, err
	}
	return p.Plugin.HandleOperation(ctx, name, inputs)
}

func (p *observedDiscordPlugin) Shutdown(ctx context.Context) error {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{Role: delegationFixtureRoleDiscord, Event: delegationEventShutdown, PID: os.Getpid()}); err != nil {
		return err
	}
	return p.Plugin.Shutdown(ctx)
}

func (p *observedSlackPlugin) Init(ctx context.Context, config map[string]any) error {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{Role: delegationFixtureRoleSlack, Event: delegationEventInit, PID: os.Getpid()}); err != nil {
		return err
	}
	return p.Plugin.Init(ctx, config)
}

func (p *observedSlackPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	_ = sendDelegationFixtureRecord(delegationFixtureRecord{
		Role: delegationFixtureRoleSlack, Event: "operation-schema", Operation: name, PID: os.Getpid(),
	})
	return p.Plugin.GetOperationSchema(name)
}

func (p *observedSlackPlugin) HandleOperation(
	ctx context.Context, name string, inputs map[string]any,
) (*sdk.OperationResult, error) {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role: delegationFixtureRoleSlack, Event: delegationEventExecute, Operation: name, PID: os.Getpid(),
	}); err != nil {
		return nil, err
	}
	return p.Plugin.HandleOperation(ctx, name, inputs)
}

func (p *observedSlackPlugin) Shutdown(ctx context.Context) error {
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{Role: delegationFixtureRoleSlack, Event: delegationEventShutdown, PID: os.Getpid()}); err != nil {
		return err
	}
	return p.Plugin.Shutdown(ctx)
}

type delegationAsyncCommand struct {
	done   chan struct{}
	result delegationCommandResult
}

type delegationFixtureEvent struct {
	Type   string
	Source string
}

const delegationFixtureTransportCauseEnv = "AWF_DELEGATION_FIXTURE_TRANSPORT_CAUSE"

// The SDK encodes handler errors as business results. Fail the reply encoder in
// this target subprocess so gRPC sends the actual cause as a transport status.
type delegationReplyFailureCodec struct {
	encoding.CodecV2
	cause error
}

func init() {
	cause := os.Getenv(delegationFixtureTransportCauseEnv)
	if cause != "" && filepath.Base(os.Args[0]) == "awf-plugin-target" && os.Getenv(sdk.Handshake.MagicCookieKey) == sdk.Handshake.MagicCookieValue {
		encoding.RegisterCodecV2(delegationReplyFailureCodec{CodecV2: encoding.GetCodecV2("proto"), cause: errors.New(cause)})
	}
}

func (c delegationReplyFailureCodec) Marshal(value any) (mem.BufferSlice, error) {
	if _, ok := value.(*pluginv1.ExecuteResponse); !ok {
		return c.CodecV2.Marshal(value)
	}
	err := fmt.Errorf("target reply encoding failed: %w", c.cause)
	if recordErr := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role: delegationFixtureRoleTarget, Event: delegationEventTransportError, PID: os.Getpid(), Error: err.Error(),
	}); recordErr != nil {
		return nil, recordErr
	}
	return nil, err
}

const (
	delegationFixtureRoleTracker     delegationFixtureRole = "tracker"
	delegationFixtureRoleTrackerFake delegationFixtureRole = "tracker-jira"
)

func TestMain(m *testing.M) {
	if handshakeValue := os.Getenv(delegationFixtureHandshakeValueEnv); handshakeValue != "" {
		sdk.Handshake.MagicCookieValue = handshakeValue
	}
	if os.Getenv(sdk.Handshake.MagicCookieKey) == sdk.Handshake.MagicCookieValue {
		role := delegationFixtureRole(strings.TrimPrefix(filepath.Base(os.Args[0]), "awf-plugin-"))
		var plugin sdk.Plugin
		switch role {
		case delegationFixtureRoleCaller,
			delegationFixtureRoleTarget,
			delegationFixtureRoleAdapterA,
			delegationFixtureRoleAdapterB,
			delegationFixtureRoleObserver,
			delegationFixtureRoleSchema:
			plugin = newDelegationFixturePlugin(role)
		case delegationFixtureRoleTrackerFake, "filesystem-local", "filesystem-s3", "filesystem-gcs", "filesystem-azure":
			plugin = newDelegationFixturePlugin(role)
		case delegationFixtureRoleSlack:
			plugin = &observedSlackPlugin{Plugin: notifierslack.NewPlugin(slackForwardingDoer{}, nil)}
		case delegationFixtureRoleDiscord:
			plugin = &observedDiscordPlugin{Plugin: notifierdiscord.NewPlugin(discordForwardingDoer{}, nil)}
		case delegationFixtureRoleLegacy:
			plugin = newLegacyDelegationFixturePlugin()
		default:
			_, _ = fmt.Fprintf(os.Stderr, "unknown delegation fixture role %q\n", role)
			os.Exit(2)
		}
		sdk.Serve(plugin)
		_ = sendDelegationFixtureRecord(delegationFixtureRecord{
			Role:       role,
			Event:      delegationEventProcessExited,
			PID:        os.Getpid(),
			AtUnixNano: time.Now().UnixNano(),
		})
		return
	}
	os.Exit(m.Run())
}

func prepareDelegationFixture(
	t *testing.T,
	manifests []delegationManifest,
) *delegationFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	root := t.TempDir()
	paths := delegationFixturePaths{
		Root:      root,
		Storage:   filepath.Join(root, "storage"),
		Workflows: filepath.Join(root, "workflows"),
		Plugins:   filepath.Join(root, "plugins"),
		XDGData:   filepath.Join(root, "xdg-data"),
		XDGConfig: filepath.Join(root, "xdg-config"),
		XDGState:  filepath.Join(root, "xdg-state"),
		AuditLog:  filepath.Join(root, "audit.jsonl"),
	}
	for _, path := range []string{
		paths.Storage,
		paths.Workflows,
		paths.Plugins,
		paths.XDGData,
		paths.XDGConfig,
		paths.XDGState,
	} {
		require.NoError(t, os.MkdirAll(path, 0o700))
	}

	coordinator := newDelegationFixtureCoordinator(t, root)
	paths.SocketPath = coordinator.socket
	fixture := &delegationFixture{t: t, paths: paths, coordinator: coordinator}
	for _, manifest := range manifests {
		fixture.install(manifest)
	}

	t.Chdir(root)
	t.Setenv("AWF_WORKFLOWS_PATH", paths.Workflows)
	t.Setenv("AWF_PLUGINS_PATH", paths.Plugins)
	t.Setenv("XDG_DATA_HOME", paths.XDGData)
	t.Setenv("XDG_CONFIG_HOME", paths.XDGConfig)
	t.Setenv("XDG_STATE_HOME", paths.XDGState)
	t.Setenv("AWF_AUDIT_LOG", paths.AuditLog)
	t.Setenv("AWF_MCP_PROXY_NO_PURGE", "1")
	t.Setenv("AWF_DELEGATION_COORDINATOR", paths.SocketPath)
	t.Setenv("AWF_CONFIG_PATH", "")
	raceOptions := strings.TrimSpace(os.Getenv("GORACE"))
	if raceOptions != "" {
		raceOptions += " "
	}
	t.Setenv("GORACE", raceOptions+"atexit_sleep_ms=0")

	t.Cleanup(fixture.assertPluginShutdowns)
	assertDelegationFixtureIsolation(t, paths)
	return fixture
}

func (f *delegationFixture) install(manifest delegationManifest) {
	f.t.Helper()
	dir := filepath.Join(f.paths.Plugins, string(manifest.role))
	require.NoError(f.t, os.MkdirAll(dir, 0o700))
	if manifest.binaryPath != "" {
		destination := filepath.Join(dir, "awf-plugin-"+string(manifest.role))
		copyDelegationFixtureExecutable(f.t, manifest.binaryPath, destination)
		source, err := os.ReadFile(manifest.manifestPath)
		require.NoError(f.t, err)
		require.NoError(f.t, os.WriteFile(filepath.Join(dir, "plugin.yaml"), source, 0o600))
		return
	}
	executable, err := os.Executable()
	require.NoError(f.t, err)
	copyDelegationFixtureExecutable(f.t, executable, filepath.Join(dir, "awf-plugin-"+string(manifest.role)))

	description := manifest.description
	if description == "" {
		description = "local delegation fixture"
	}

	var source strings.Builder
	fmt.Fprintf(
		&source,
		"name: %s\nversion: 1.0.0\nawf_version: \">=0.1.0\"\ndescription: %q\n",
		manifest.role,
		description,
	)
	switch manifest.role {
	case delegationFixtureRoleObserver:
		source.WriteString("capabilities:\n  - events\nevents:\n  subscribe:\n    - \"*\"\n    - \"*.*\"\n    - \"*.*.*\"\n    - \"*.*.*.*\"\n")
	default:
		source.WriteString("capabilities:\n  - operations\n")
		if len(manifest.allow) > 0 {
			source.WriteString("  - delegation\ndelegation:\n  allow:\n")
			for _, operation := range manifest.allow {
				fmt.Fprintf(&source, "    - %s\n", operation)
			}
		}
	}
	require.NoError(
		f.t,
		os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(source.String()), 0o600),
	)
}

func (f *delegationFixture) useHandshakeValue(value string) {
	f.t.Helper()
	require.NotEmpty(f.t, value)
	original := sdk.Handshake.MagicCookieValue
	sdk.Handshake.MagicCookieValue = value
	f.t.Cleanup(func() {
		sdk.Handshake.MagicCookieValue = original
	})
	f.t.Setenv(delegationFixtureHandshakeValueEnv, value)
}

func copyDelegationFixtureExecutable(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(filepath.Clean(source)) //nolint:gosec // os.Executable returns the controlled integration-test binary
	require.NoError(t, err)
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(destination), ".awf-plugin-*")
	require.NoError(t, err)
	tmpPath := tmp.Name()
	t.Cleanup(func() { _ = os.Remove(tmpPath) })
	require.NoError(t, tmp.Chmod(0o700))
	_, err = io.Copy(tmp, in)
	require.NoError(t, err)
	require.NoError(t, tmp.Close())
	require.NoError(t, os.Rename(tmpPath, destination))
}

func (f *delegationFixture) writeWorkflow(name, source string) string {
	f.t.Helper()
	path := filepath.Join(f.paths.Workflows, name+".yaml")
	require.NoError(f.t, os.WriteFile(path, []byte(source), 0o600))
	return path
}

func (f *delegationFixture) newStorage(name string) string {
	f.t.Helper()
	path := filepath.Join(f.paths.Root, "storage-"+name)
	require.NoError(f.t, os.MkdirAll(path, 0o700))
	return path
}

func (f *delegationFixture) writePluginState(
	storagePath string,
	states map[delegationFixtureRole]delegationPluginState,
) {
	f.t.Helper()
	stateDir := filepath.Join(storagePath, "plugins")
	require.NoError(f.t, os.MkdirAll(stateDir, 0o700))
	encoded := make(map[string]map[string]any, len(states))
	for role, state := range states {
		encoded[string(role)] = map[string]any{
			"enabled": state.Enabled,
			"config":  state.Config,
		}
	}
	data, err := json.MarshalIndent(encoded, "", "  ")
	require.NoError(f.t, err)
	require.NoError(f.t, os.WriteFile(filepath.Join(stateDir, "plugins.json"), data, 0o600))
}

func (f *delegationFixture) execute(
	ctx context.Context,
	storagePath, workflowName string,
	inputs []string,
) delegationCommandResult {
	f.t.Helper()
	args := []string{"run", workflowName}
	for _, input := range inputs {
		args = append(args, "--input", input)
	}
	return f.executeCommand(ctx, storagePath, args...)
}

func (f *delegationFixture) executeCommand(ctx context.Context, storagePath string, args ...string) delegationCommandResult {
	f.t.Helper()
	cmd := cli.NewRootCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"--storage", storagePath, "--no-color", "--verbose"}, args...))
	commandErr := cmd.ExecuteContext(ctx)
	result := delegationCommandResult{
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		Err:        commandErr,
		FinishedAt: time.Now(),
		Records:    f.coordinator.snapshot(),
	}
	return result
}

// Each record is acknowledged before the plugin can exit. After all commands
// have reaped their children the snapshot is final, even for concurrent roots.
func (f *delegationFixture) assertPluginShutdowns() {
	f.t.Helper()
	records := f.coordinator.snapshot()
	for i := range records {
		init := &records[i]
		if init.Event != delegationEventInit {
			continue
		}
		for _, event := range []string{delegationEventShutdown, delegationEventProcessExited} {
			_, found := findDelegationRecord(records, func(record delegationFixtureRecord) bool {
				return record.Role == init.Role && record.PID == init.PID && record.Event == event
			})
			assert.True(f.t, found, "fixture role %q (pid %d) did not acknowledge %s", init.Role, init.PID, event)
		}
	}
}

func (f *delegationFixture) executeAsync(
	ctx context.Context,
	storagePath, workflowName string,
	inputs []string,
) *delegationAsyncCommand {
	f.t.Helper()
	command := &delegationAsyncCommand{done: make(chan struct{})}
	go func() {
		defer close(command.done)
		command.result = f.execute(ctx, storagePath, workflowName, inputs)
	}()
	f.t.Cleanup(func() { <-command.done })
	return command
}

func (c *delegationAsyncCommand) wait() delegationCommandResult {
	<-c.done
	return c.result
}

func assertDelegationFixtureIsolation(t *testing.T, paths delegationFixturePaths) {
	t.Helper()
	require.NotEmpty(t, paths.Root)
	isolated := []string{
		paths.Storage,
		paths.Workflows,
		paths.Plugins,
		paths.XDGData,
		paths.XDGConfig,
		paths.XDGState,
		paths.SocketPath,
	}
	seen := make(map[string]struct{}, len(isolated))
	for _, path := range isolated {
		require.True(t, isPathBelow(paths.Root, path), "%s must be below %s", path, paths.Root)
		seen[filepath.Clean(path)] = struct{}{}
	}
	assert.Len(t, seen, len(isolated))
}

func isPathBelow(root, path string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil &&
		relative != "." &&
		relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

func findDelegationRecord(
	records []delegationFixtureRecord,
	match func(delegationFixtureRecord) bool,
) (delegationFixtureRecord, bool) {
	for i := range records {
		if match(records[i]) {
			return records[i], true
		}
	}
	return delegationFixtureRecord{}, false
}

func countDelegationRecords(
	records []delegationFixtureRecord,
	match func(delegationFixtureRecord) bool,
) int {
	count := 0
	for i := range records {
		if match(records[i]) {
			count++
		}
	}
	return count
}

func requireDelegationRecord(
	t *testing.T,
	records []delegationFixtureRecord,
	match func(delegationFixtureRecord) bool,
) delegationFixtureRecord {
	t.Helper()
	record, found := findDelegationRecord(records, match)
	require.True(t, found, "expected delegation fixture record was not observed: %#v", records)
	return record
}

func delegationWorkflow(withConsumer bool) string {
	next := "done"
	consume := ""
	if withConsumer {
		next = "consume"
		consume = "  consume:\n" +
			"    type: operation\n" +
			"    operation: caller.capture\n" +
			"    inputs:\n" +
			"      delegated:\n" +
			"        message: \"{{states.call.Response.reply.message}}\"\n" +
			"        attempt: \"{{states.call.Response.reply.attempt}}\"\n" +
			"        adapter: \"{{states.call.Response.reply.adapter}}\"\n" +
			"    on_success: done\n"
	}
	return fmt.Sprintf(
		"name: delegated\n"+
			"version: \"1.0.0\"\n"+
			"inputs:\n"+
			"  - name: root_call_id\n"+
			"    type: string\n"+
			"    required: true\n"+
			"  - name: message\n"+
			"    type: string\n"+
			"    required: true\n"+
			"states:\n"+
			"  initial: call\n"+
			"  call:\n"+
			"    type: operation\n"+
			"    operation: caller.start\n"+
			"    inputs:\n"+
			"      root_call_id: \"{{inputs.root_call_id}}\"\n"+
			"      message: \"{{inputs.message}}\"\n"+
			"      metadata:\n"+
			"        attempt: 2\n"+
			"        labels:\n"+
			"          - nested\n"+
			"          - enabled: true\n"+
			"    on_success: %s\n"+
			"%s"+
			"  done:\n"+
			"    type: terminal\n"+
			"    status: success\n",
		next,
		consume,
	)
}

func delegationWorkflowInputs(rootCallID string) []string {
	return []string{"root_call_id=" + rootCallID, "message=hello"}
}

type delegationFixturePlugin struct {
	sdk.BasePlugin
	role   delegationFixtureRole
	host   *sdk.HostClient
	config map[string]any
}

func newDelegationFixturePlugin(role delegationFixtureRole) *delegationFixturePlugin {
	return &delegationFixturePlugin{
		BasePlugin: sdk.BasePlugin{
			PluginName:    string(role),
			PluginVersion: "1.0.0",
		},
		role: role,
	}
}

func (p *delegationFixturePlugin) SetHostClient(client *sdk.HostClient) {
	p.host = client
}

func (p *delegationFixturePlugin) Init(_ context.Context, config map[string]any) error {
	p.config = config
	return recordDelegationLifecycle(p.role, delegationEventInit, config)
}

func (p *delegationFixturePlugin) Shutdown(_ context.Context) error {
	return recordDelegationLifecycle(p.role, delegationEventShutdown, nil)
}

func (p *delegationFixturePlugin) Operations() []string {
	_ = sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       p.role,
		Event:      delegationEventListOperations,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	})
	switch p.role {
	case "filesystem-local", "filesystem-s3", "filesystem-gcs", "filesystem-azure":
		if p.config["omit_presign"] == true {
			return []string{"write", "read", "delete", "list", "copy"}
		}
		return []string{"write", "read", "delete", "list", "presign", "copy"}
	case delegationFixtureRoleTrackerFake:
		return []string{"get_issue", "create_issue", "update_issue", "transition", "add_comment", "search"}
	case delegationFixtureRoleCaller:
		return []string{"start", "capture"}
	case delegationFixtureRoleTarget:
		return []string{"echo", "barrier"}
	case delegationFixtureRoleAdapterA:
		return []string{"echo", "reenter"}
	case delegationFixtureRoleAdapterB:
		return []string{"echo"}
	case delegationFixtureRoleSchema:
		return []string{"publish"}
	default:
		return nil
	}
}

func (p *delegationFixturePlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	if p.role != delegationFixtureRoleSchema || name != "publish" {
		return sdk.OperationMeta{}, false
	}
	return sdk.OperationMeta{
		MetadataAvailable: true,
		Description:       "Publish a document",
		Inputs: []sdk.InputMeta{
			{
				Name:        "title",
				Type:        sdk.InputTypeString,
				Required:    true,
				Description: "Document title",
			},
			{
				Name:              "channel",
				Type:              sdk.InputTypeString,
				Description:       "Optional destination",
				HasDefault:        true,
				Default:           `"general"`,
				ExamplesAvailable: true,
				Examples:          []any{"general", "releases"},
			},
		},
		Outputs: []sdk.OutputMeta{{
			Name:        "document_id",
			Type:        sdk.InputTypeString,
			Description: "Published document identity",
		}},
	}, true
}

func (p *delegationFixturePlugin) HandleOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	switch {
	case strings.HasPrefix(string(p.role), "filesystem-"):
		return p.executeFilesystem(name, inputs)
	case p.role == delegationFixtureRoleTrackerFake && (name == "update_issue" || name == "transition" || name == "add_comment"):
		if err := p.record(delegationEventExecute, name, inputs); err != nil {
			return nil, err
		}
		outputs := map[string]any{"id": "124", "key": "TEST-28"}
		switch name {
		case "transition":
			outputs["status"] = "done"
		case "add_comment":
			outputs = map[string]any{"comment_id": "comment-28"}
		}
		return sdk.NewSuccessResult("done", outputs), nil
	case p.role == delegationFixtureRoleTrackerFake && name == "search":
		if err := p.record(delegationEventExecute, name, inputs); err != nil {
			return nil, err
		}
		return sdk.NewSuccessResult("found", map[string]any{
			"total": 1,
			"issues": []any{map[string]any{
				"id": "124", "key": "TEST-28", "title": "Release blocker",
				"status": "done", "description": "", "assignee": "",
				"url": "https://tracker.invalid/TEST-28", "adapter_only": "search-fixture-marker",
			}},
		}), nil
	case p.role == delegationFixtureRoleTrackerFake && name == "create_issue":
		if err := p.record(delegationEventExecute, name, inputs); err != nil {
			return nil, err
		}
		return sdk.NewSuccessResult("created", map[string]any{
			"id": "124", "key": "TEST-28", "url": "https://tracker.invalid/TEST-28",
			"adapter_only": "fixture-marker",
		}), nil
	case p.role == delegationFixtureRoleTrackerFake && name == "get_issue":
		if err := p.record(delegationEventExecute, name, inputs); err != nil {
			return nil, err
		}
		if inputs["key"] == "MALFORMED-27" {
			return sdk.NewSuccessResult("found", map[string]any{
				"id": "123", "key": "MALFORMED-27",
			}), nil
		}
		return sdk.NewSuccessResult("found", map[string]any{
			"id": "123", "key": "TEST-27", "title": "Test issue",
			"status": "open", "description": "", "assignee": "",
			"url": "https://tracker.invalid/TEST-27", "adapter_only": "fixture-marker",
		}), nil
	case p.role == delegationFixtureRoleCaller && name == "start":
		return p.callDelegatedOperation(ctx, inputs)
	case p.role == delegationFixtureRoleCaller && name == "capture":
		if err := p.record(delegationEventCapture, name, inputs); err != nil {
			return nil, err
		}
		return sdk.NewSuccessResult("captured", map[string]any{"captured": inputs}), nil
	case p.role == delegationFixtureRoleTarget && (name == "echo" || name == "barrier"):
		return p.executeTarget(ctx, name, inputs)
	case (p.role == delegationFixtureRoleAdapterA || p.role == delegationFixtureRoleAdapterB) && name == "echo":
		return p.executeAdapter(name, inputs)
	case p.role == delegationFixtureRoleAdapterA && name == "reenter":
		return p.reenterCaller(ctx, name, inputs)
	default:
		return sdk.NewErrorResult("unknown delegation fixture operation"), nil
	}
}

func (p *delegationFixturePlugin) callDelegatedOperation(
	ctx context.Context,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	if p.host == nil {
		return nil, errors.New("host client unavailable")
	}
	scenario, _ := p.config["scenario"].(string)
	target, _ := p.config["target"].(string)
	if target == "" {
		target = "target.echo"
	}
	rootCallID := fmt.Sprint(inputs["root_call_id"])
	if err := p.record(delegationEventExecute, "start", inputs); err != nil {
		return nil, err
	}
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       p.role,
		Event:      delegationEventBeforeDelegate,
		Scenario:   scenario,
		Operation:  target,
		RootCallID: rootCallID,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	}); err != nil {
		return nil, err
	}

	delegationCtx := ctx
	var cancel context.CancelFunc
	if scenario == "deadline" {
		delegationCtx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
	}

	result, err := p.host.DelegateOperation(delegationCtx, target, inputs)
	record := delegationFixtureRecord{
		Role:       p.role,
		Scenario:   scenario,
		Operation:  target,
		RootCallID: rootCallID,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	}
	if err == nil {
		record.Event = delegationEventSDKResult
		record.Success = result != nil && result.Success
		if result != nil {
			record.Data = result.Data
			record.Error = result.Error
		}
		if recordErr := sendDelegationFixtureRecord(record); recordErr != nil {
			return nil, recordErr
		}
		return result, nil
	}

	record.Event = delegationEventSDKError
	record.Error = err.Error()
	record.IsCanceled = errors.Is(err, context.Canceled)
	record.IsDeadline = errors.Is(err, context.DeadlineExceeded)
	var delegationErr *sdk.DelegationError
	if errors.As(err, &delegationErr) {
		record.ErrorCode = delegationErr.Code
	}
	if recordErr := sendDelegationFixtureRecord(record); recordErr != nil {
		return nil, recordErr
	}
	return nil, err
}

func (p *delegationFixturePlugin) executeTarget(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	if err := p.record(delegationEventExecute, name, inputs); err != nil {
		return nil, err
	}

	scenario, _ := p.config["scenario"].(string)
	switch scenario {
	case "business-error":
		return sdk.NewErrorResult("delegated business failure"), nil
	case "sensitive-output":
		output, _ := p.config["private_output"].(string)
		return &sdk.OperationResult{
			Success: false,
			Output:  output,
			Error:   "delegated business failure",
		}, nil
	case "cancellation", "deadline", "independent-roots":
		return p.executeBarrier(ctx, name, scenario, fmt.Sprint(inputs["root_call_id"]))
	default:
		metadata, _ := inputs["metadata"].(map[string]any)
		return sdk.NewSuccessResult("delegated", map[string]any{
			"reply": map[string]any{
				"message": inputs["message"],
				"attempt": metadata["attempt"],
				"adapter": "target",
			},
		}), nil
	}
}

func (p *delegationFixturePlugin) executeBarrier(
	ctx context.Context,
	name, scenario, rootCallID string,
) (*sdk.OperationResult, error) {
	key := string(p.role) + ":" + rootCallID
	deadlineNano := int64(0)
	if deadline, ok := ctx.Deadline(); ok {
		deadlineNano = deadline.UnixNano()
	}
	waitErr := waitForDelegationFixtureRelease(ctx, delegationFixtureRecord{
		Role:           p.role,
		Event:          delegationEventTargetEntered,
		Scenario:       scenario,
		Operation:      name,
		RootCallID:     rootCallID,
		BarrierKey:     key,
		PID:            os.Getpid(),
		AtUnixNano:     time.Now().UnixNano(),
		DeadlineNano:   deadlineNano,
		WaitForRelease: true,
	})
	exitRecord := delegationFixtureRecord{
		Role:       p.role,
		Event:      delegationEventTargetExited,
		Scenario:   scenario,
		Operation:  name,
		RootCallID: rootCallID,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	}
	if waitErr != nil {
		exitRecord.Error = waitErr.Error()
		exitRecord.IsCanceled = errors.Is(waitErr, context.Canceled)
		exitRecord.IsDeadline = errors.Is(waitErr, context.DeadlineExceeded)
	}
	if err := sendDelegationFixtureRecord(exitRecord); err != nil {
		return nil, err
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return sdk.NewSuccessResult("released", map[string]any{
		"reply": map[string]any{
			"root":    rootCallID,
			"message": "independent",
		},
	}), nil
}

func (p *delegationFixturePlugin) executeAdapter(
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	if err := p.record(delegationEventExecute, name, inputs); err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("adapted", map[string]any{
		"reply": map[string]any{
			"message": inputs["message"],
			"attempt": float64(2),
			"adapter": string(p.role),
		},
	}), nil
}

func (p *delegationFixturePlugin) reenterCaller(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	if err := p.record(delegationEventExecute, name, inputs); err != nil {
		return nil, err
	}
	if p.host == nil {
		return nil, errors.New("host client unavailable")
	}
	result, err := p.host.DelegateOperation(ctx, "caller.start", inputs)
	record := delegationFixtureRecord{
		Role:       p.role,
		Event:      delegationEventSDKError,
		Scenario:   "indirect-cycle",
		Operation:  "caller.start",
		RootCallID: fmt.Sprint(inputs["root_call_id"]),
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	}
	if err == nil {
		record.Event = delegationEventSDKResult
		record.Success = result != nil && result.Success
		if result != nil {
			record.Data = result.Data
		}
	} else {
		record.Error = err.Error()
		var delegationErr *sdk.DelegationError
		if errors.As(err, &delegationErr) {
			record.ErrorCode = delegationErr.Code
		}
	}
	if recordErr := sendDelegationFixtureRecord(record); recordErr != nil {
		return nil, recordErr
	}
	return result, err
}

func (p *delegationFixturePlugin) record(
	event, operation string,
	inputs map[string]any,
) error {
	scenario, _ := p.config["scenario"].(string)
	return sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       p.role,
		Event:      event,
		Scenario:   scenario,
		Operation:  operation,
		RootCallID: fmt.Sprint(inputs["root_call_id"]),
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
		Inputs:     inputs,
	})
}

func (p *delegationFixturePlugin) Patterns() []string {
	if p.role != delegationFixtureRoleObserver {
		return nil
	}
	return []string{"*", "*.*", "*.*.*", "*.*.*.*"}
}

func (p *delegationFixturePlugin) HandleEvent(
	_ context.Context,
	event sdk.Event,
) ([]sdk.Event, error) {
	if p.role != delegationFixtureRoleObserver {
		return []sdk.Event{}, nil
	}
	err := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:           p.role,
		Event:          delegationEventObserved,
		PID:            os.Getpid(),
		AtUnixNano:     time.Now().UnixNano(),
		ObservedType:   event.Type,
		ObservedSource: event.Source,
	})
	return nil, err
}

type legacyDelegationFixturePlugin struct{}

func newLegacyDelegationFixturePlugin() *legacyDelegationFixturePlugin {
	return &legacyDelegationFixturePlugin{}
}

func (*legacyDelegationFixturePlugin) Name() string {
	return string(delegationFixtureRoleLegacy)
}

func (*legacyDelegationFixturePlugin) Version() string {
	return "1.0.0"
}

func (*legacyDelegationFixturePlugin) Init(_ context.Context, config map[string]any) error {
	return recordDelegationLifecycle(delegationFixtureRoleLegacy, delegationEventInit, config)
}

func (*legacyDelegationFixturePlugin) Shutdown(_ context.Context) error {
	return recordDelegationLifecycle(delegationFixtureRoleLegacy, delegationEventShutdown, nil)
}

func (*legacyDelegationFixturePlugin) Operations() []string {
	_ = sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       delegationFixtureRoleLegacy,
		Event:      delegationEventListOperations,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
	})
	return []string{"echo"}
}

func (*legacyDelegationFixturePlugin) HandleOperation(
	_ context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	data := map[string]any{
		"legacy": "compatible",
		"nested": map[string]any{"message": inputs["message"]},
	}
	if err := sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       delegationFixtureRoleLegacy,
		Event:      delegationEventExecute,
		Operation:  name,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
		Inputs:     inputs,
		Data:       data,
	}); err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("legacy", data), nil
}

func recordDelegationLifecycle(role delegationFixtureRole, event string, config map[string]any) error {
	return sendDelegationFixtureRecord(delegationFixtureRecord{
		Role:       role,
		Event:      event,
		PID:        os.Getpid(),
		AtUnixNano: time.Now().UnixNano(),
		Config:     config,
	})
}

func dialDelegationCoordinator() (*net.UnixConn, error) {
	socket := os.Getenv("AWF_DELEGATION_COORDINATOR")
	if socket == "" {
		return nil, errors.New("delegation fixture coordinator is not configured")
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("connect delegation fixture coordinator: %w", err)
	}
	return conn, nil
}

func sendDelegationFixtureRecord(record delegationFixtureRecord) error {
	conn, err := dialDelegationCoordinator()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(record); err != nil {
		return fmt.Errorf("write delegation fixture record: %w", err)
	}
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		return fmt.Errorf("acknowledge delegation fixture record: %w", err)
	}
	return nil
}

func waitForDelegationFixtureRelease(
	ctx context.Context,
	record delegationFixtureRecord,
) error {
	conn, err := dialDelegationCoordinator()
	if err != nil {
		return err
	}
	if err := json.NewEncoder(conn).Encode(record); err != nil {
		_ = conn.Close()
		return fmt.Errorf("write delegation fixture barrier: %w", err)
	}

	released := make(chan error, 1)
	go func() {
		_, readErr := bufio.NewReader(conn).ReadString('\n')
		released <- readErr
	}()
	select {
	case readErr := <-released:
		_ = conn.Close()
		if readErr != nil {
			return fmt.Errorf("wait for delegation fixture release: %w", readErr)
		}
		return nil
	case <-ctx.Done():
		_ = conn.Close()
		<-released
		return ctx.Err()
	}
}

func TestWorkflowTrackerReportsUnavailableAdapter(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	for _, installed := range []bool{false, true} {
		scenario := "missing"
		if installed {
			scenario = "disabled"
		}
		t.Run(scenario, func(t *testing.T) {
			manifests := []delegationManifest{{
				role:         delegationFixtureRoleTracker,
				binaryPath:   binary,
				manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
			}}
			states := map[delegationFixtureRole]delegationPluginState{
				delegationFixtureRoleTracker: {Enabled: true, Config: map[string]any{"backend": "jira"}},
			}
			if installed {
				manifests = append(manifests, delegationManifest{role: delegationFixtureRoleTrackerFake})
				states[delegationFixtureRoleTrackerFake] = delegationPluginState{Enabled: false}
			}
			fixture := prepareDelegationFixture(t, manifests)
			const workflowName = "tracker-unavailable-adapter"
			fixture.writeWorkflow(workflowName, `name: tracker-unavailable-adapter
version: "1.0.0"
states:
  initial: get
  get:
    type: operation
    operation: tracker.get_issue
    inputs:
      key: TEST-27
    on_success: done
  done:
    type: terminal
    status: success
`)
			storage := fixture.newStorage(workflowName)
			fixture.writePluginState(storage, states)

			result := fixture.execute(t.Context(), storage, workflowName, nil)
			require.Error(t, result.Err)
			diagnostic := result.Err.Error() + "\n" + result.Stdout + "\n" + result.Stderr
			assert.Contains(t, diagnostic, "tracker adapter unavailable for tracker-jira.get_issue")
			assert.Zero(t, countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTrackerFake &&
					record.Event == delegationEventExecute
			}))
		})
	}
}

func TestWorkflowTrackerGuideExample(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	guide, err := os.ReadFile(filepath.Join("..", "..", "plugins", "tracker", "README.md"))
	require.NoError(t, err)
	_, example, found := strings.Cut(string(guide), "\x60\x60\x60yaml\n")
	require.True(t, found, "the guide must contain a YAML workflow example")
	workflow, _, found := strings.Cut(example, "\n\x60\x60\x60")
	require.True(t, found, "the YAML example must have a closing fence")

	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role:         delegationFixtureRoleTracker,
			binaryPath:   binary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
		},
		{role: delegationFixtureRoleCaller},
		{role: delegationFixtureRoleTrackerFake},
	})
	const name = "create-tracker-issue"
	fixture.writeWorkflow(name, workflow+"\n")
	storage := fixture.newStorage(name)
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTracker:     {Enabled: true},
		delegationFixtureRoleTrackerFake: {Enabled: true},
	})

	result := fixture.execute(t.Context(), storage, name, nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	call := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTrackerFake &&
			record.Event == delegationEventExecute && record.Operation == "create_issue"
	})
	assert.Equal(t, map[string]any{
		"project":     "PLATFORM",
		"title":       "Investigate missing export",
		"description": "The export completed without creating a file.",
	}, call.Inputs)
}

func TestWorkflowTrackerSingleStepAndResume(t *testing.T) {
	for _, mode := range []string{"single-step", "resume"} {
		t.Run(mode, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
			build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
			build.Dir = filepath.Join("..", "..")
			output, err := build.CombinedOutput()
			require.NoError(t, err, string(output))

			fixture := prepareDelegationFixture(t, []delegationManifest{
				{
					role:         delegationFixtureRoleTracker,
					binaryPath:   binary,
					manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
				},
				{role: delegationFixtureRoleCaller},
				{role: delegationFixtureRoleTrackerFake},
			})
			const workflowName = "tracker-cli-compatibility"
			fixture.writeWorkflow(workflowName, `name: tracker-cli-compatibility
version: "1.0.0"
states:
  initial: operation
  operation:
    type: operation
    operation: tracker.create_issue
    inputs:
      title: Release blocker
    on_success: done
  done:
    type: terminal
    status: success
`)
			storage := fixture.newStorage(mode)
			fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
				delegationFixtureRoleTracker:     {Enabled: true, Config: map[string]any{"backend": "jira"}},
				delegationFixtureRoleTrackerFake: {Enabled: true},
			})

			args := []string{"run", workflowName, "--step=operation", "--output=buffered"}
			const workflowID = "tracker-resume-checkpoint"
			stateStore := store.NewJSONStore(filepath.Join(storage, "states"))
			if mode == "resume" {
				saved := workflow.NewExecutionContext(workflowID, workflowName)
				saved.CurrentStep = "operation"
				saved.SetStatus(workflow.StatusFailed)
				require.NoError(t, stateStore.Save(t.Context(), saved))
				args = []string{"resume", workflowID}
			}

			result := fixture.executeCommand(t.Context(), storage, args...)
			require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
			isCreate := func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTrackerFake &&
					record.Event == delegationEventExecute && record.Operation == "create_issue"
			}
			require.Equal(t, 1, countDelegationRecords(result.Records, isCreate))
			call := requireDelegationRecord(t, result.Records, isCreate)
			assert.Equal(t, map[string]any{"title": "Release blocker"}, call.Inputs)

			if mode == "resume" {
				saved, err := stateStore.Load(t.Context(), workflowID)
				require.NoError(t, err)
				assert.Equal(t, workflow.StatusCompleted, saved.Status)
			} else {
				assert.Contains(t, result.Stdout, "124")
				assert.Contains(t, result.Stdout, "TEST-28")
				assert.Contains(t, result.Stdout, "https://tracker.invalid/TEST-28")
				assert.NotContains(t, result.Stdout, "fixture-marker")
			}
		})
	}
}

func TestWorkflowTrackerValidationModes(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role:         delegationFixtureRoleTracker,
			binaryPath:   binary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
		},
		{role: delegationFixtureRoleCaller},
		{role: delegationFixtureRoleTrackerFake},
	})
	const workflowName = "tracker-validation"
	fixture.writeWorkflow(workflowName, `name: tracker-validation
version: "1.0.0"
states:
  initial: operation
  operation:
    type: operation
    operation: tracker.create_issue
    inputs:
      title: Release blocker
    on_success: done
  done:
    type: terminal
    status: success
`)
	storage := fixture.newStorage(workflowName)
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTracker:     {Enabled: true, Config: map[string]any{"backend": "jira"}},
		delegationFixtureRoleTrackerFake: {Enabled: true},
	})

	validate := func(flags ...string) (string, error) {
		cmd, cleanup := cli.NewRootCommandAutoFacade()
		defer cleanup()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(append([]string{"--storage", storage, "--no-color", "validate", workflowName}, flags...))
		err := cmd.ExecuteContext(t.Context())
		return output.String(), err
	}

	skipOutput, skipErr := validate("--skip-plugins")
	require.ErrorContains(t, skipErr, `operation "tracker.create_issue" not found`, skipOutput)
	require.Empty(t, fixture.coordinator.snapshot(), "skip-plugins must not start the adapter fixture")

	validationOutput, validationErr := validate()
	require.NoError(t, validationErr, validationOutput)
	assert.Contains(t, validationOutput, "is valid")
	assert.Zero(t, countDelegationRecords(fixture.coordinator.snapshot(), func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTrackerFake && record.Event == delegationEventExecute
	}))
}

func TestWorkflowTrackerMutationsDelegateToAdapter(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role:         delegationFixtureRoleTracker,
			binaryPath:   binary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
		},
		{role: delegationFixtureRoleCaller},
		{role: delegationFixtureRoleTrackerFake},
	})
	const name = "tracker-delegated-create"
	fixture.writeWorkflow(name, `name: tracker-delegated-create
version: "1.0.0"
states:
  initial: create
  create:
    type: operation
    operation: tracker.create_issue
    inputs:
      title: Release blocker
      labels: [test]
    on_success: update
  update:
    type: operation
    operation: tracker.update_issue
    inputs:
      id: "{{states.create.Response.id}}"
      description: Updated from the workflow
    on_success: transition
  transition:
    type: operation
    operation: tracker.transition
    inputs:
      key: "{{states.update.Response.key}}"
      transition: done
    on_success: comment
  comment:
    type: operation
    operation: tracker.add_comment
    inputs:
      key: "{{states.transition.Response.key}}"
      body: Verified by the workflow
    on_success: search
  search:
    type: operation
    operation: tracker.search
    inputs:
      query: "{{states.transition.Response.key}}"
      max_results: 1
    on_success: consume
  consume:
    type: operation
    operation: caller.capture
    inputs:
      id: "{{states.create.Response.id}}"
      key: "{{states.create.Response.key}}"
      url: "{{states.create.Response.url}}"
      response_text: "{{states.create.Response}}"
      status: "{{states.transition.Response.status}}"
      comment_id: "{{states.comment.Response.comment_id}}"
      search_total: "{{states.search.Response.total}}"
      search_response: "{{states.search.Response}}"
    on_success: done
  done:
    type: terminal
    status: success
`)
	storage := fixture.newStorage(name)
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTracker:     {Enabled: true, Config: map[string]any{"backend": "jira"}},
		delegationFixtureRoleTrackerFake: {Enabled: true},
	})
	result := fixture.execute(context.Background(), storage, name, nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	adapter := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTrackerFake &&
			record.Event == delegationEventExecute && record.Operation == "create_issue"
	})
	assert.Equal(t, map[string]any{"title": "Release blocker", "labels": []any{"test"}}, adapter.Inputs)
	consumer := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventCapture
	})
	assert.Equal(t, "124", consumer.Inputs["id"])
	assert.Equal(t, "TEST-28", consumer.Inputs["key"])
	assert.Equal(t, "https://tracker.invalid/TEST-28", consumer.Inputs["url"])
	assert.NotContains(t, consumer.Inputs["response_text"], "fixture-marker")
	assert.Equal(t, "done", consumer.Inputs["status"])
	assert.Equal(t, "comment-28", consumer.Inputs["comment_id"])
	assert.Equal(t, "1", consumer.Inputs["search_total"])
	searchResponse, ok := consumer.Inputs["search_response"].(string)
	require.True(t, ok, "the workflow must receive the search response")
	assert.Contains(t, searchResponse, "issues:[map[")
	assert.Contains(t, searchResponse, "key:TEST-28")
	assert.NotContains(t, consumer.Inputs["search_response"], "search-fixture-marker")

	expectedInputs := map[string]map[string]any{
		"search":       {"query": "TEST-28", "max_results": float64(1)},
		"update_issue": {"id": "124", "description": "Updated from the workflow"},
		"transition":   {"key": "TEST-28", "transition": "done"},
		"add_comment":  {"key": "TEST-28", "body": "Verified by the workflow"},
	}
	for operation, inputs := range expectedInputs {
		call := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleTrackerFake &&
				record.Event == delegationEventExecute && record.Operation == operation
		})
		assert.Equal(t, inputs, call.Inputs, operation)
	}
}

func TestWorkflowTrackerGetIssueDelegatesToAdapter(t *testing.T) {
	t.Run("configured backend", func(t *testing.T) {
		runTrackerGetIssueDelegation(t, "jira", "", "TEST-27", "")
	})
	t.Run("workflow override", func(t *testing.T) {
		runTrackerGetIssueDelegation(t, "other", "jira", "TEST-27", "")
	})
	t.Run("missing identity", func(t *testing.T) {
		runTrackerGetIssueDelegation(t, "jira", "", "", "id or key is required")
	})
	t.Run("malformed adapter response", func(t *testing.T) {
		runTrackerGetIssueDelegation(t, "jira", "", "MALFORMED-27", "malformed tracker adapter result")
	})
}

func runTrackerGetIssueDelegation(t *testing.T, defaultBackend, override, inputKey, wantError string) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "awf-plugin-tracker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/tracker")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))

	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role:         delegationFixtureRoleTracker,
			binaryPath:   binary,
			manifestPath: filepath.Join("..", "..", "plugins", "tracker", "plugin.yaml"),
		},
		{role: delegationFixtureRoleCaller},
		{role: delegationFixtureRoleTrackerFake},
	})
	const name = "tracker-delegated-get"
	workflow := `name: tracker-delegated-get
version: "1.0.0"
states:
  initial: get
  get:
    type: operation
    operation: tracker.get_issue
    inputs:
      key: TEST-27
    on_success: consume
  consume:
    type: operation
    operation: caller.capture
    inputs:
      issue:
        id: "{{states.get.Response.id}}"
        key: "{{states.get.Response.key}}"
        title: "{{states.get.Response.title}}"
        status: "{{states.get.Response.status}}"
        description: "{{states.get.Response.description}}"
        assignee: "{{states.get.Response.assignee}}"
        url: "{{states.get.Response.url}}"
      response_text: "{{states.get.Response}}"
    on_success: done
  done:
    type: terminal
    status: success
`
	if override != "" {
		workflow = strings.Replace(workflow, "      key: TEST-27\n",
			"      key: TEST-27\n      backend: "+override+"\n", 1)
	}
	if inputKey != "TEST-27" {
		workflow = strings.Replace(workflow, "      key: TEST-27\n",
			"      key: '"+inputKey+"'\n", 1)
	}
	fixture.writeWorkflow(name, workflow)
	storage := fixture.newStorage(name)
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTracker: {
			Enabled: true,
			Config:  map[string]any{"backend": defaultBackend},
		},
		delegationFixtureRoleTrackerFake: {Enabled: true},
	})

	result := fixture.execute(context.Background(), storage, name, nil)
	if wantError != "" {
		require.Error(t, result.Err)
		assert.Contains(t, result.Err.Error()+"\n"+result.Stdout+"\n"+result.Stderr, wantError)
		calls := countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleTrackerFake &&
				record.Event == delegationEventExecute && record.Operation == "get_issue"
		})
		if inputKey == "" {
			assert.Zero(t, calls)
		} else {
			assert.Equal(t, 1, calls)
		}
		assert.Zero(t, countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventCapture
		}))
		return
	}
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)

	adapter := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTrackerFake &&
			record.Event == delegationEventExecute && record.Operation == "get_issue"
	})
	assert.Equal(t, map[string]any{"key": "TEST-27"}, adapter.Inputs)

	consumer := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventCapture
	})
	assert.Equal(t, map[string]any{
		"id": "123", "key": "TEST-27", "title": "Test issue",
		"status": "open", "description": "", "assignee": "",
		"url": "https://tracker.invalid/TEST-27",
	}, consumer.Inputs["issue"])
	assert.NotContains(t, consumer.Inputs["response_text"], "adapter_only")
	assert.NotContains(t, consumer.Inputs["response_text"], "fixture-marker")
	assert.NotEqual(t, adapter.PID, consumer.PID)
}

func TestWorkflowUsesStructuredOutputFromDelegatedPluginOperation(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: delegationFixtureRoleCaller, allow: []string{"target.echo"}},
		{role: delegationFixtureRoleTarget},
	})
	workflowName := "structured-output"
	fixture.writeWorkflow(workflowName, delegationWorkflow(true))
	storagePath := fixture.newStorage(workflowName)
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleCaller: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName, "target": "target.echo"},
		},
		delegationFixtureRoleTarget: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName},
		},
	})

	result := fixture.execute(
		context.Background(),
		storagePath,
		workflowName,
		delegationWorkflowInputs("structured-root"),
	)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)

	callerInit := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventInit
	})
	targetExecute := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTarget && record.Event == delegationEventExecute
	})
	assert.NotEqual(t, callerInit.PID, targetExecute.PID)
	assert.Equal(t, map[string]any{
		"root_call_id": "structured-root",
		"message":      "hello",
		"metadata": map[string]any{
			"attempt": float64(2),
			"labels":  []any{"nested", map[string]any{"enabled": true}},
		},
	}, targetExecute.Inputs)

	sdkResult := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventSDKResult
	})
	assert.Equal(t, map[string]any{
		"message": "hello",
		"attempt": float64(2),
		"adapter": "target",
	}, sdkResult.Data["reply"])
	capture := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventCapture
	})
	assert.Equal(t, map[string]any{
		"message": "hello",
		"attempt": "2",
		"adapter": "target",
	}, capture.Inputs["delegated"])
}

func TestWorkflowSelectsDelegatedAdapterFromCallerConfiguration(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{
			role: delegationFixtureRoleCaller,
			allow: []string{
				"adapter-a.echo",
				"adapter-b.echo",
			},
		},
		{role: delegationFixtureRoleAdapterA},
		{role: delegationFixtureRoleAdapterB},
	})
	workflowName := "adapter-selection"
	workflowPath := fixture.writeWorkflow(workflowName, delegationWorkflow(true))
	sourceBefore, err := os.ReadFile(workflowPath) //nolint:gosec // test-owned path under t.TempDir
	require.NoError(t, err)
	digestBefore := sha256.Sum256(sourceBefore)

	executeAdapter := func(adapter delegationFixtureRole) delegationCommandResult {
		storagePath := fixture.newStorage(string(adapter))
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {
				Enabled: true,
				Config: map[string]any{
					"scenario": workflowName,
					"target":   string(adapter) + ".echo",
				},
			},
			delegationFixtureRoleAdapterA: {Enabled: true},
			delegationFixtureRoleAdapterB: {Enabled: true},
		})
		return fixture.execute(
			context.Background(),
			storagePath,
			workflowName,
			delegationWorkflowInputs("adapter-root"),
		)
	}

	adapterA := executeAdapter(delegationFixtureRoleAdapterA)
	adapterB := executeAdapter(delegationFixtureRoleAdapterB)
	require.NoError(t, adapterA.Err, adapterA.Stdout+"\n"+adapterA.Stderr)
	require.NoError(t, adapterB.Err, adapterB.Stdout+"\n"+adapterB.Stderr)
	for _, result := range []delegationCommandResult{adapterA, adapterB} {
		requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventExecute &&
				record.Operation == "start" &&
				record.RootCallID == "adapter-root"
		})
	}
	callerPID := func(t *testing.T, records []delegationFixtureRecord, target string) int {
		t.Helper()
		caller := requireDelegationRecord(t, records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventInit &&
				fmt.Sprint(record.Config["target"]) == target
		})
		return caller.PID
	}
	callerA := callerPID(t, adapterA.Records, "adapter-a.echo")
	callerB := callerPID(t, adapterB.Records, "adapter-b.echo")
	captureA := requireDelegationRecord(t, adapterA.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller &&
			record.Event == delegationEventCapture &&
			record.PID == callerA
	})
	captureB := requireDelegationRecord(t, adapterB.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller &&
			record.Event == delegationEventCapture &&
			record.PID == callerB
	})
	delegatedA, ok := captureA.Inputs["delegated"].(map[string]any)
	require.True(t, ok)
	delegatedB, ok := captureB.Inputs["delegated"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "adapter-a", delegatedA["adapter"])
	assert.Equal(t, "adapter-b", delegatedB["adapter"])
	sourceAfter, err := os.ReadFile(workflowPath) //nolint:gosec // test-owned path under t.TempDir
	require.NoError(t, err)
	assert.Equal(t, digestBefore, sha256.Sum256(sourceAfter))
}

func TestWorkflowRejectsUnavailableUnknownOrUnauthorizedDelegation(t *testing.T) {
	tests := []struct {
		name               string
		target             string
		allow              []string
		installTarget      bool
		targetEnabled      bool
		wantCode           domainerrors.ErrorCode
		wantListDelta      int
		wantExecutionDelta int
	}{
		{
			name:          "missing target",
			target:        "missing.echo",
			allow:         []string{"missing.echo"},
			wantCode:      domainerrors.ErrorCodeExecutionPluginDelegationTargetMissing,
			wantListDelta: 0,
		},
		{
			name:          "disabled target",
			target:        "target.echo",
			allow:         []string{"target.echo"},
			installTarget: true,
			wantCode:      domainerrors.ErrorCodeExecutionPluginDisabled,
			wantListDelta: 0,
		},
		{
			name:          "unknown operation from live target",
			target:        "target.unknown",
			allow:         []string{"target.unknown"},
			installTarget: true,
			targetEnabled: true,
			wantCode:      domainerrors.ErrorCodeExecutionPluginDelegationOperationUnknown,
			wantListDelta: 1,
		},
		{
			name:               "unauthorized operation",
			target:             "target.echo",
			allow:              []string{"target.allowed"},
			installTarget:      true,
			targetEnabled:      true,
			wantCode:           domainerrors.ErrorCodeExecutionPluginDelegationDenied,
			wantListDelta:      0,
			wantExecutionDelta: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifests := []delegationManifest{{
				role:  delegationFixtureRoleCaller,
				allow: tt.allow,
			}}
			if tt.installTarget {
				manifests = append(manifests, delegationManifest{role: delegationFixtureRoleTarget})
			}
			fixture := prepareDelegationFixture(t, manifests)
			workflowName := strings.ReplaceAll(tt.name, " ", "-")
			fixture.writeWorkflow(workflowName, delegationWorkflow(false))
			storagePath := fixture.newStorage(workflowName)
			states := map[delegationFixtureRole]delegationPluginState{
				delegationFixtureRoleCaller: {
					Enabled: true,
					Config: map[string]any{
						"scenario": workflowName,
						"target":   tt.target,
					},
				},
			}
			if tt.installTarget {
				states[delegationFixtureRoleTarget] = delegationPluginState{
					Enabled: tt.targetEnabled,
					Config:  map[string]any{"scenario": workflowName},
				}
			}
			fixture.writePluginState(storagePath, states)

			result := fixture.execute(
				context.Background(),
				storagePath,
				workflowName,
				delegationWorkflowInputs("rejection-root"),
			)
			require.Error(t, result.Err)
			sdkError := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleCaller &&
					record.Event == delegationEventSDKError
			})
			assert.Equal(t, string(tt.wantCode), string(sdkError.ErrorCode))
			assert.Contains(t, result.Err.Error(), string(tt.wantCode))

			before := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleCaller &&
					record.Event == delegationEventBeforeDelegate
			})
			listBefore := countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTarget &&
					record.Event == delegationEventListOperations &&
					record.Sequence < before.Sequence
			})
			listAfter := countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTarget &&
					record.Event == delegationEventListOperations
			})
			executeBefore := countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTarget &&
					record.Event == delegationEventExecute &&
					record.Sequence < before.Sequence
			})
			executeAfter := countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTarget &&
					record.Event == delegationEventExecute
			})
			if tt.installTarget && tt.targetEnabled {
				assert.Positive(t, listBefore)
			}
			assert.Equal(t, tt.wantListDelta, listAfter-listBefore)
			assert.Equal(t, tt.wantExecutionDelta, executeAfter-executeBefore)
		})
	}
}

func TestWorkflowPreservesDelegatedBusinessError(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: delegationFixtureRoleCaller, allow: []string{"target.echo"}},
		{role: delegationFixtureRoleTarget},
	})
	workflowName := "business-error"
	fixture.writeWorkflow(workflowName, delegationWorkflow(false))
	storagePath := fixture.newStorage(workflowName)
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleCaller: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName, "target": "target.echo"},
		},
		delegationFixtureRoleTarget: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName},
		},
	})

	result := fixture.execute(
		context.Background(),
		storagePath,
		workflowName,
		delegationWorkflowInputs("business-root"),
	)
	require.Error(t, result.Err)
	sdkResult := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleCaller &&
			record.Event == delegationEventSDKResult
	})
	assert.False(t, sdkResult.Success)
	assert.Equal(t, "delegated business failure", sdkResult.Error)
	assert.Contains(t, result.Err.Error(), "delegated business failure")
	assert.NotContains(t, result.Err.Error(), "DELEGATION_TARGET_UNAVAILABLE")
}

func TestWorkflowStopsDelegatedOperationOnCancellationOrDeadline(t *testing.T) {
	tests := []struct {
		name         string
		scenario     string
		wantCode     sdk.DelegationErrorCode
		wantSentinel error
	}{
		{
			name:         "cancellation",
			scenario:     "cancellation",
			wantCode:     sdk.DelegationErrorCodeCanceled,
			wantSentinel: context.Canceled,
		},
		{
			name:         "deadline",
			scenario:     "deadline",
			wantCode:     sdk.DelegationErrorCodeDeadlineExceeded,
			wantSentinel: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := prepareDelegationFixture(t, []delegationManifest{
				{role: delegationFixtureRoleCaller, allow: []string{"target.barrier"}},
				{role: delegationFixtureRoleTarget},
			})
			workflowName := "lifecycle-" + tt.scenario
			fixture.writeWorkflow(workflowName, delegationWorkflow(false))
			storagePath := fixture.newStorage(workflowName)
			fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
				delegationFixtureRoleCaller: {
					Enabled: true,
					Config: map[string]any{
						"scenario": tt.scenario,
						"target":   "target.barrier",
					},
				},
				delegationFixtureRoleTarget: {
					Enabled: true,
					Config:  map[string]any{"scenario": tt.scenario},
				},
			})

			commandCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			command := fixture.executeAsync(
				commandCtx,
				storagePath,
				workflowName,
				delegationWorkflowInputs(tt.scenario+"-root"),
			)
			entered := fixture.coordinator.waitForEntry(t, command, tt.scenario+"-root")

			signalAt := time.Now()
			if tt.scenario == "cancellation" {
				cancel()
			} else {
				require.NotZero(t, entered.DeadlineNano)
				signalAt = time.Unix(0, entered.DeadlineNano)
			}
			result := command.wait()
			exited := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleTarget &&
					record.Event == delegationEventTargetExited
			})

			sdkError := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
				return record.Role == delegationFixtureRoleCaller &&
					record.Event == delegationEventSDKError
			})
			assert.Equal(t, tt.wantCode, sdkError.ErrorCode)
			assert.Equal(t, tt.wantSentinel == context.Canceled, sdkError.IsCanceled)
			assert.Equal(t, tt.wantSentinel == context.DeadlineExceeded, sdkError.IsDeadline)
			assert.True(t, exited.IsCanceled || exited.IsDeadline)
			assert.LessOrEqual(t, time.Unix(0, exited.AtUnixNano).Sub(signalAt), time.Second)
			assert.LessOrEqual(t, result.FinishedAt.Sub(signalAt), time.Second)
			require.Error(t, result.Err)
			if tt.scenario == "cancellation" {
				assert.ErrorIs(t, result.Err, context.Canceled)
			} else {
				assert.Contains(t, result.Err.Error(), string(tt.wantCode))
			}
		})
	}
}

func TestWorkflowRejectsDirectAndIndirectDelegationCycles(t *testing.T) {
	t.Run("direct cycle", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{role: delegationFixtureRoleCaller, allow: []string{"caller.start"}},
		})
		workflowName := "direct-cycle"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		storagePath := fixture.newStorage(workflowName)
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {
				Enabled: true,
				Config:  map[string]any{"scenario": workflowName, "target": "caller.start"},
			},
		})

		result := fixture.execute(
			context.Background(),
			storagePath,
			workflowName,
			delegationWorkflowInputs("direct-root"),
		)
		require.Error(t, result.Err)
		sdkError := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventSDKError
		})
		assert.Equal(t, sdk.DelegationErrorCodeCycle, sdkError.ErrorCode)
		assert.Equal(t, 1, countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventExecute &&
				record.Operation == "start"
		}))
	})

	t.Run("indirect cycle", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{role: delegationFixtureRoleCaller, allow: []string{"adapter-a.reenter"}},
			{role: delegationFixtureRoleAdapterA, allow: []string{"caller.start"}},
		})
		workflowName := "indirect-cycle"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		storagePath := fixture.newStorage(workflowName)
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {
				Enabled: true,
				Config:  map[string]any{"scenario": workflowName, "target": "adapter-a.reenter"},
			},
			delegationFixtureRoleAdapterA: {Enabled: true},
		})

		result := fixture.execute(
			context.Background(),
			storagePath,
			workflowName,
			delegationWorkflowInputs("indirect-root"),
		)
		require.Error(t, result.Err)
		sdkError := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleAdapterA &&
				record.Event == delegationEventSDKError
		})
		assert.Equal(t, sdk.DelegationErrorCodeCycle, sdkError.ErrorCode)
		assert.Equal(t, 1, countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventExecute &&
				record.Operation == "start"
		}))
	})

	t.Run("independent concurrent roots isolate cancellation and results", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{role: delegationFixtureRoleCaller, allow: []string{"target.barrier"}},
			{role: delegationFixtureRoleTarget},
		})
		workflowName := "independent-roots"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		canceledStorage := fixture.newStorage("canceled-root")
		successStorage := fixture.newStorage("successful-root")
		for _, storagePath := range []string{canceledStorage, successStorage} {
			fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
				delegationFixtureRoleCaller: {
					Enabled: true,
					Config: map[string]any{
						"scenario": workflowName,
						"target":   "target.barrier",
					},
				},
				delegationFixtureRoleTarget: {
					Enabled: true,
					Config:  map[string]any{"scenario": workflowName},
				},
			})
		}

		canceledCtx, cancelCanceled := context.WithCancel(context.Background())
		defer cancelCanceled()
		successCtx, cancelSuccess := context.WithCancel(context.Background())
		defer cancelSuccess()
		canceledCommand := fixture.executeAsync(
			canceledCtx,
			canceledStorage,
			workflowName,
			delegationWorkflowInputs("canceled"),
		)
		successCommand := fixture.executeAsync(
			successCtx,
			successStorage,
			workflowName,
			delegationWorkflowInputs("successful"),
		)

		fixture.coordinator.waitForEntry(t, canceledCommand, "canceled")
		fixture.coordinator.waitForEntry(t, successCommand, "successful")
		cancelCanceled()
		require.NoError(t, fixture.coordinator.release("target:successful"))

		canceledResult := canceledCommand.wait()
		successResult := successCommand.wait()
		require.Error(t, canceledResult.Err)
		assert.ErrorIs(t, canceledResult.Err, context.Canceled)
		require.NoError(t, successResult.Err, successResult.Stdout+"\n"+successResult.Stderr)

		successSDKResult := requireDelegationRecord(t, successResult.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller &&
				record.Event == delegationEventSDKResult &&
				record.RootCallID == "successful"
		})
		assert.True(t, successSDKResult.Success)
		assert.Equal(t, map[string]any{
			"root":    "successful",
			"message": "independent",
		}, successSDKResult.Data["reply"])
		assert.NotContains(t, fmt.Sprint(successSDKResult.Data), "canceled")
	})
}

func TestWorkflowDelegationPreservesExistingEventPublicationSequence(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: delegationFixtureRoleCaller, allow: []string{"target.echo"}},
		{role: delegationFixtureRoleTarget},
		{role: delegationFixtureRoleObserver},
	})
	workflowName := "event-sequence"
	fixture.writeWorkflow(workflowName, delegationWorkflow(false))
	storagePath := fixture.newStorage(workflowName)
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleCaller: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName, "target": "target.echo"},
		},
		delegationFixtureRoleTarget: {
			Enabled: true,
			Config:  map[string]any{"scenario": workflowName},
		},
		delegationFixtureRoleObserver: {Enabled: true},
	})

	result := fixture.execute(
		context.Background(),
		storagePath,
		workflowName,
		delegationWorkflowInputs("event-root"),
	)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	observerInit := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleObserver && record.Event == delegationEventInit
	})
	observerShutdown := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleObserver && record.Event == delegationEventShutdown
	})
	assert.Less(t, observerInit.Sequence, observerShutdown.Sequence)

	events := make([]delegationFixtureEvent, 0, 4)
	for _, record := range result.Records {
		if record.Role == delegationFixtureRoleObserver && record.Event == delegationEventObserved {
			events = append(events, delegationFixtureEvent{
				Type:   record.ObservedType,
				Source: record.ObservedSource,
			})
		}
	}
	assert.Equal(t, []delegationFixtureEvent{
		{Type: "workflow.started", Source: "core"},
		{Type: "step.started", Source: "core"},
		{Type: "step.completed", Source: "core"},
		{Type: "workflow.completed", Source: "core"},
	}, events)
	for _, event := range events {
		assert.NotContains(t, event.Type, "delegation")
	}
}

func TestWorkflowDelegationDoesNotExposeSensitiveDataOrAuthorizationDetails(t *testing.T) {
	const (
		inputSecret         = "input-secret"
		outputSecret        = "output-secret"
		allowRuleSecret     = "allow-rule-secret" //nolint:gosec // Synthetic marker used to assert redaction.
		configurationSecret = "configuration-secret"
		wrappedCauseSecret  = "wrapped-cause-secret"
		handshakeSecret     = "handshake-cookie-secret"
		environmentSecret   = "environment-map-secret"
		developerPathSecret = "developer-global-path-secret"
		manifestBodySecret  = "manifest-body-secret"
	)
	assertRedacted := func(t *testing.T, result delegationCommandResult, stableCode string, secrets []string) {
		t.Helper()
		require.Error(t, result.Err)
		assert.Contains(t, result.Err.Error(), stableCode)
		hostLogs := result.Stdout + "\n" + result.Stderr
		for _, surface := range []string{result.Err.Error(), result.Stdout, result.Stderr, hostLogs} {
			for _, secret := range secrets {
				assert.NotContains(t, surface, secret)
			}
		}
	}

	t.Run("denial redacts request and configuration details", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{
				role:        delegationFixtureRoleCaller,
				allow:       []string{"target." + allowRuleSecret},
				description: manifestBodySecret,
			},
			{role: delegationFixtureRoleTarget},
		})
		fixture.useHandshakeValue(handshakeSecret)
		t.Setenv("AWF_PRIVATE_ENV_SENTINEL", environmentSecret)
		t.Setenv("AWF_PRIVATE_DEVELOPER_PATH", filepath.Join(fixture.paths.Root, developerPathSecret))
		manifestSource, err := os.ReadFile(filepath.Join(
			fixture.paths.Plugins,
			string(delegationFixtureRoleCaller),
			"plugin.yaml",
		))
		require.NoError(t, err)
		require.Contains(t, string(manifestSource), manifestBodySecret)

		workflowName := "confidentiality-denial"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		storagePath := fixture.newStorage(workflowName)
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {
				Enabled: true,
				Config: map[string]any{
					"scenario":       workflowName,
					"target":         "target.echo",
					"private_config": configurationSecret,
				},
			},
			delegationFixtureRoleTarget: {Enabled: true, Config: map[string]any{"scenario": workflowName}},
		})

		result := fixture.execute(
			context.Background(), storagePath, workflowName,
			[]string{"root_call_id=confidentiality-root", "message=" + inputSecret},
		)
		sdkError := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventSDKError
		})
		assert.Equal(t, sdk.DelegationErrorCodeDenied, sdkError.ErrorCode)
		assertRedacted(t, result, string(sdk.DelegationErrorCodeDenied), []string{
			inputSecret, allowRuleSecret, configurationSecret, handshakeSecret, environmentSecret,
			developerPathSecret, manifestBodySecret,
		})
	})

	t.Run("returned failure output remains private", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{role: delegationFixtureRoleCaller, allow: []string{"target.echo"}},
			{role: delegationFixtureRoleTarget},
		})
		workflowName := "confidentiality-output"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		storagePath := fixture.newStorage(workflowName)
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {Enabled: true, Config: map[string]any{"scenario": workflowName, "target": "target.echo"}},
			delegationFixtureRoleTarget: {Enabled: true, Config: map[string]any{"scenario": "sensitive-output", "private_output": outputSecret}},
		})

		result := fixture.execute(
			context.Background(), storagePath, workflowName,
			[]string{"root_call_id=confidentiality-output", "message=" + inputSecret},
		)
		sdkResult := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventSDKResult
		})
		assert.False(t, sdkResult.Success)
		assert.Equal(t, "delegated business failure", sdkResult.Error)
		assertRedacted(t, result, "delegated business failure", []string{inputSecret, outputSecret})
	})

	t.Run("wrapped target cause is reduced to the stable routing code", func(t *testing.T) {
		fixture := prepareDelegationFixture(t, []delegationManifest{
			{role: delegationFixtureRoleCaller, allow: []string{"target.echo"}},
			{role: delegationFixtureRoleTarget},
		})
		t.Setenv(delegationFixtureTransportCauseEnv, wrappedCauseSecret)
		workflowName := "confidentiality-cause"
		fixture.writeWorkflow(workflowName, delegationWorkflow(false))
		storagePath := fixture.newStorage(workflowName)
		fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
			delegationFixtureRoleCaller: {Enabled: true, Config: map[string]any{"scenario": workflowName, "target": "target.echo"}},
			delegationFixtureRoleTarget: {Enabled: true, Config: map[string]any{"scenario": workflowName}},
		})

		result := fixture.execute(
			context.Background(), storagePath, workflowName,
			[]string{"root_call_id=confidentiality-cause", "message=" + inputSecret},
		)
		wrappedCause := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleTarget && record.Event == delegationEventTransportError
		})
		assert.Contains(t, wrappedCause.Error, wrappedCauseSecret)
		sdkError, found := findDelegationRecord(result.Records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleCaller && record.Event == delegationEventSDKError
		})
		assert.True(t, found, "wrapped target failures must be surfaced as a routing error")
		if found {
			assert.Equal(t, sdk.DelegationErrorCodeTargetUnavailable, sdkError.ErrorCode)
		}
		assertRedacted(t, result, string(sdk.DelegationErrorCodeTargetUnavailable), []string{inputSecret, wrappedCauseSecret})
	})
}

func TestHostExecutesPluginUsingLegacyOperationAPI(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: delegationFixtureRoleLegacy},
	})
	workflowName := "legacy-operation-api"
	fixture.writeWorkflow(
		workflowName,
		"name: legacy\n"+
			"version: \"1.0.0\"\n"+
			"states:\n"+
			"  initial: call\n"+
			"  call:\n"+
			"    type: operation\n"+
			"    operation: legacy.echo\n"+
			"    inputs:\n"+
			"      message: compatible\n"+
			"    on_success: done\n"+
			"  done:\n"+
			"    type: terminal\n"+
			"    status: success\n",
	)
	storagePath := fixture.newStorage(workflowName)
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleLegacy: {Enabled: true},
	})

	result := fixture.execute(context.Background(), storagePath, workflowName, nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	execution := requireDelegationRecord(t, result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleLegacy &&
			record.Event == delegationEventExecute &&
			record.Operation == "echo"
	})
	assert.Equal(t, map[string]any{
		"legacy": "compatible",
		"nested": map[string]any{"message": "compatible"},
	}, execution.Data)
}

func TestWorkflowSendsNotificationThroughSlackAdapter(t *testing.T) {
	for _, test := range []struct {
		name             string
		operation        string
		responses        []slackFixtureResponse
		wantError        string
		wantRequestCount int
		transportError   string
	}{
		{
			name: "automatic throttle retry", operation: "notifier.send", wantRequestCount: 2,
			responses: []slackFixtureResponse{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "1"}, body: `{"ok":false}`},
				{status: http.StatusOK, body: `{"ok":true,"ts":"171.001","channel":"C-SEND"}`},
			},
		},
		{
			name: "portable router failure", operation: "notifier.send", wantRequestCount: 1,
			responses: []slackFixtureResponse{{status: http.StatusOK, body: `{"ok":false,"error":"provider-raw-canary"}`}},
			wantError: "notification adapter operation failed",
		},
		{
			name: "qualified provider exhaustion", operation: "notifier-slack.send", wantRequestCount: 3,
			responses: []slackFixtureResponse{
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "1"}, body: `{"ok":false}`},
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "1"}, body: `{"ok":false}`},
				{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "1"}, body: `{"ok":false}`},
			},
			wantError: "notifier-slack: operation failed: rate limit exhausted after 3 attempts",
		},
		{
			name: "transport failure is portable", operation: "notifier.send", wantRequestCount: 0,
			transportError: "slack-transport-error-canary",
			wantError:      "notification adapter operation failed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, requests := prepareSlackWorkflowFixture(t, test.responses)
			if test.transportError != "" {
				fixture.setSlackTransportError(test.transportError)
			}
			backend := ""
			if test.operation == "notifier.send" {
				backend = "\n      backend: notifier-slack"
			}
			fixture.writeWorkflow("slack-send", slackWorkflow(test.operation, backend+`
      channel: C-SEND
      text: deterministic-send-text`))
			storagePath := fixture.newStorage("slack-send")
			writeSlackPluginState(fixture, storagePath)

			result := fixture.execute(t.Context(), storagePath, "slack-send", nil)
			if test.wantError == "" {
				require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
				response := loadSlackWorkflowResponse(t, storagePath)
				assert.NotEmpty(t, response["message_id"])
				assert.NotEmpty(t, response["channel"])
			} else {
				require.ErrorContains(t, result.Err, test.wantError)
				assertSlackConfidential(t, fixture, result, storagePath, test.transportError, "deterministic-send-text", "provider-raw-canary")
			}
			recorded := requests.snapshot()
			require.Len(t, recorded, test.wantRequestCount)
			for _, request := range recorded {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "slack.com", request.Host)
				assert.Equal(t, "/api/chat.postMessage", request.Path)
				assert.JSONEq(t, `{"channel":"C-SEND","text":"deterministic-send-text"}`, request.Body)
			}
			assertSlackPluginLifecycle(t, result.Records, "send")
			if test.wantError == "" {
				assertSlackConfidential(t, fixture, result, storagePath, "deterministic-send-text")
			}
		})
	}
}

func TestWorkflowUpdatesNotificationThroughSlackAdapter(t *testing.T) {
	fixture, requests := prepareSlackWorkflowFixture(t, []slackFixtureResponse{{
		status: http.StatusOK, body: `{"ok":true,"ts":"171.002"}`,
	}})
	fixture.writeWorkflow("slack-update", slackWorkflow("notifier.update", `
      backend: notifier-slack
      channel: C-UPDATE
      message_id: "171.001"
      text: deterministic-edited-text`))
	storagePath := fixture.newStorage("slack-update")
	writeSlackPluginState(fixture, storagePath)

	result := fixture.execute(t.Context(), storagePath, "slack-update", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	request := requireSingleSlackRequest(t, requests)
	assert.Equal(t, "/api/chat.update", request.Path)
	assert.JSONEq(t, `{"channel":"C-UPDATE","ts":"171.001","text":"deterministic-edited-text"}`, request.Body)
	assert.NotEmpty(t, loadSlackWorkflowResponse(t, storagePath)["message_id"])
	assertSlackPluginLifecycle(t, result.Records, "update")
	assertSlackConfidential(t, fixture, result, storagePath, "deterministic-edited-text")
}

func TestWorkflowReactsToNotificationThroughSlackAdapter(t *testing.T) {
	fixture, requests := prepareSlackWorkflowFixture(t, []slackFixtureResponse{{
		status: http.StatusOK, body: `{"ok":true}`,
	}})
	fixture.writeWorkflow("slack-react", slackWorkflow("notifier.react", `
      backend: notifier-slack
      channel: C-REACT
      message_id: "171.003"
      emoji: white_check_mark`))
	storagePath := fixture.newStorage("slack-react")
	writeSlackPluginState(fixture, storagePath)

	result := fixture.execute(t.Context(), storagePath, "slack-react", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	request := requireSingleSlackRequest(t, requests)
	assert.Equal(t, "/api/reactions.add", request.Path)
	assert.JSONEq(t, `{"channel":"C-REACT","timestamp":"171.003","name":"white_check_mark"}`, request.Body)
	assert.Equal(t, true, loadSlackWorkflowResponse(t, storagePath)["ok"])
	assertSlackPluginLifecycle(t, result.Records, "react")
}

func TestWorkflowUploadsPortableFileThroughSlackAdapter(t *testing.T) {
	fixture, requests := prepareSlackWorkflowFixture(t, slackUploadResponses("F-PORTABLE", "https://slack.invalid/F-PORTABLE"))
	fixture.writeWorkflow("slack-portable-upload", slackWorkflow("notifier.upload", `
      backend: notifier-slack
      channel: C-UPLOAD
      filename: portable.txt
      content: deterministic-portable-content`))
	storagePath := fixture.newStorage("slack-portable-upload")
	writeSlackPluginState(fixture, storagePath)

	result := fixture.execute(t.Context(), storagePath, "slack-portable-upload", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	assertSlackUploadRequests(t, requests.snapshot(), "portable.txt", "deterministic-portable-content", "C-UPLOAD", "", "")
	response := loadSlackWorkflowResponse(t, storagePath)
	assert.NotEmpty(t, response["file_id"])
	assert.NotEmpty(t, response["permalink"])
	assert.NotContains(t, response, "name")
	assert.NotContains(t, response, "title")
	assertSlackPluginLifecycle(t, result.Records, "upload")
	assertSlackConfidential(t, fixture, result, storagePath, "deterministic-portable-content")
}

func TestWorkflowReadsSlackThreadReplies(t *testing.T) {
	fixture, requests := prepareSlackWorkflowFixture(t, []slackFixtureResponse{{status: http.StatusOK, body: `{
  "ok":true,
  "messages":[
    {"ts":"171.100","text":"parent","user":"U-PARENT"},
    {"ts":"171.101","thread_ts":"171.100","text":"first reply","user":"U-ONE"}
  ],
  "response_metadata":{"next_cursor":""}
}`}})
	fixture.writeWorkflow("slack-thread-replies", slackWorkflow("notifier-slack.thread_replies", `
      channel: C-THREAD
      thread_id: "171.100"`))
	storagePath := fixture.newStorage("slack-thread-replies")
	writeSlackPluginState(fixture, storagePath)

	result := fixture.execute(t.Context(), storagePath, "slack-thread-replies", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	request := requireSingleSlackRequest(t, requests)
	assert.Equal(t, http.MethodGet, request.Method)
	assert.Equal(t, "/api/conversations.replies", request.Path)
	assert.Equal(t, "channel=C-THREAD&limit=200&ts=171.100", request.Query)
	assert.Equal(t, []any{map[string]any{
		"message_id": "171.101", "thread_id": "171.100", "text": "first reply", "user": "U-ONE",
	}}, loadSlackWorkflowResponse(t, storagePath)["replies"])
	assertSlackPluginLifecycle(t, result.Records, "thread_replies")
	assertSlackConfidential(t, fixture, result, storagePath)
}

func TestWorkflowUploadsFileThroughSlackAdapter(t *testing.T) {
	fixture, requests := prepareSlackWorkflowFixture(t, slackUploadResponses("F-NATIVE", "https://slack.invalid/F-NATIVE"))
	fixture.writeWorkflow("slack-native-upload", slackWorkflow("notifier-slack.upload", `
      channel: C-NATIVE
      filename: native.txt
      title: Native title
      content: deterministic-native-content
      initial_comment: deterministic-comment
      thread_id: "171.200"`))
	storagePath := fixture.newStorage("slack-native-upload")
	writeSlackPluginState(fixture, storagePath)

	result := fixture.execute(t.Context(), storagePath, "slack-native-upload", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	assertSlackUploadRequests(t, requests.snapshot(), "native.txt", "deterministic-native-content", "C-NATIVE", "deterministic-comment", "171.200")
	assert.Equal(t, map[string]any{
		"file_id": "F-NATIVE", "permalink": "https://slack.invalid/F-NATIVE", "name": "native.txt", "title": "Native title",
	}, loadSlackWorkflowResponse(t, storagePath))
	assertSlackPluginLifecycle(t, result.Records, "upload")
	assertSlackConfidential(t, fixture, result, storagePath, "deterministic-native-content", "deterministic-comment")
}

type slackFixtureResponse struct {
	status  int
	headers map[string]string
	body    string
}

type slackRequestRecorder struct {
	mu       sync.Mutex
	requests []slackObservedRequest
}

func (r *slackRequestRecorder) append(request slackObservedRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, request)
}

func (r *slackRequestRecorder) snapshot() []slackObservedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]slackObservedRequest(nil), r.requests...)
}

func prepareSlackWorkflowFixture(
	t *testing.T, responses []slackFixtureResponse,
) (*delegationFixture, *slackRequestRecorder) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	buildRoot := t.TempDir()
	notifierBinary := filepath.Join(buildRoot, "awf-plugin-notifier")
	slackBinary := filepath.Join(buildRoot, "awf-plugin-notifier-slack")
	for _, build := range []struct{ output, pkg string }{
		{notifierBinary, "./plugins/notifier"},
		{slackBinary, "./plugins/notifier-slack/cmd"},
	} {
		command := exec.CommandContext(t.Context(), "go", "build", "-o", build.output, build.pkg)
		command.Dir = repoRoot
		output, buildErr := command.CombinedOutput()
		require.NoError(t, buildErr, string(output))
	}
	selfHostedExecutable, err := os.Executable()
	require.NoError(t, err)

	routerManifestSource, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "notifier", "plugin.yaml"))
	require.NoError(t, err)
	routerManifest := strings.Replace(string(routerManifestSource), "  allow: []", `  allow:
    - notifier-slack.send
    - notifier-slack.update
    - notifier-slack.react
    - notifier-slack.upload`, 1)
	routerManifestPath := filepath.Join(buildRoot, "notifier-plugin.yaml")
	require.NoError(t, os.WriteFile(routerManifestPath, []byte(routerManifest), 0o600))

	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: "notifier", binaryPath: notifierBinary, manifestPath: routerManifestPath},
		{role: delegationFixtureRoleSlack, binaryPath: selfHostedExecutable, manifestPath: filepath.Join(repoRoot, "plugins", "notifier-slack", "plugin.yaml")},
	})
	recorder := &slackRequestRecorder{}
	var responseMu sync.Mutex
	responseIndex := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, readErr := io.ReadAll(request.Body)
		require.NoError(t, readErr)
		recorder.append(slackObservedRequest{
			Method: request.Method, Host: request.Header.Get("X-AWF-Original-Host"), Path: request.URL.Path,
			Query: request.URL.RawQuery, Body: string(body),
		})
		responseMu.Lock()
		defer responseMu.Unlock()
		require.Less(t, responseIndex, len(responses), "unexpected Slack request: %s", request.URL.String())
		response := responses[responseIndex]
		responseIndex++
		for name, value := range response.headers {
			writer.Header().Set(name, value)
		}
		writer.WriteHeader(response.status)
		_, _ = io.WriteString(writer, response.body)
	}))
	t.Cleanup(server.Close)
	fixture.paths.SlackObserverURL = server.URL
	sidecar := filepath.Join(fixture.paths.Plugins, string(delegationFixtureRoleSlack), "awf-plugin-notifier-slack.slack-observer-url")
	require.NoError(t, os.WriteFile(sidecar, []byte(server.URL), 0o600))
	return fixture, recorder
}

func (f *delegationFixture) setSlackTransportError(message string) {
	f.t.Helper()
	path := filepath.Join(f.paths.Plugins, string(delegationFixtureRoleSlack), "awf-plugin-notifier-slack.slack-transport-error")
	require.NoError(f.t, os.WriteFile(path, []byte(message), 0o600))
}

func writeSlackPluginState(fixture *delegationFixture, storagePath string) {
	fixture.t.Helper()
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		"notifier": {Enabled: true},
		delegationFixtureRoleSlack: {
			Enabled: true,
			Config:  map[string]any{"token": "xoxb-deterministic-canary", "default_channel": "C-DEFAULT"},
		},
	})
}

func slackWorkflow(operation, inputs string) string {
	return fmt.Sprintf(`name: slack-workflow
version: "1.0.0"
states:
  initial: invoke
  invoke:
    type: operation
    operation: %s
    inputs:%s
    on_success: done
  done:
    type: terminal
    status: success
`, operation, inputs)
}

func loadSingleDelegationExecution(t *testing.T, storagePath string) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	ids, err := stateStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	execution, err := stateStore.Load(t.Context(), ids[0])
	require.NoError(t, err)
	require.NotNil(t, execution)
	return execution
}

func loadSlackWorkflowResponse(t *testing.T, storagePath string) map[string]any {
	t.Helper()
	return loadSingleDelegationExecution(t, storagePath).States["invoke"].Response
}

func assertSlackPluginLifecycle(t *testing.T, records []delegationFixtureRecord, operation string) {
	t.Helper()
	execution := requireDelegationRecord(t, records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleSlack && record.Event == delegationEventExecute && record.Operation == operation
	})
	require.Equal(t, 1, countDelegationRecords(records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleSlack && record.Event == delegationEventExecute && record.Operation == operation
	}))
	for _, event := range []string{delegationEventInit, delegationEventShutdown, delegationEventProcessExited} {
		require.Equal(t, 1, countDelegationRecords(records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleSlack && record.PID == execution.PID && record.Event == event
		}), "Slack process must record %s exactly once", event)
	}
	assert.GreaterOrEqual(t, countDelegationRecords(records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleSlack && record.Event == "operation-schema" && record.Operation == operation
	}), 1)
}

func requireSingleSlackRequest(t *testing.T, recorder *slackRequestRecorder) slackObservedRequest {
	t.Helper()
	requests := recorder.snapshot()
	require.Len(t, requests, 1)
	assert.Equal(t, "slack.com", requests[0].Host)
	return requests[0]
}

func slackUploadResponses(fileID, permalink string) []slackFixtureResponse {
	return []slackFixtureResponse{
		{status: http.StatusOK, body: fmt.Sprintf(`{"ok":true,"upload_url":"https://slack.com/upload/%s","file_id":%q}`, fileID, fileID)},
		{status: http.StatusOK, body: "uploaded"},
		{status: http.StatusOK, body: fmt.Sprintf(`{"ok":true,"files":[{"id":%q,"permalink":%q}]}`, fileID, permalink)},
	}
}

func assertSlackUploadRequests(
	t *testing.T, requests []slackObservedRequest, filename, content, channel, comment, threadID string,
) {
	t.Helper()
	require.Len(t, requests, 3)
	assert.Equal(t, []string{"/api/files.getUploadURLExternal", "/upload/" + strings.TrimPrefix(strings.Split(requests[1].Path, "/upload/")[1], "/"), "/api/files.completeUploadExternal"}, []string{requests[0].Path, requests[1].Path, requests[2].Path})
	assert.Equal(t, "filename="+filename+"&length="+fmt.Sprint(len([]byte(content))), requests[0].Body)
	assert.Equal(t, content, requests[1].Body)
	var completion map[string]any
	require.NoError(t, json.Unmarshal([]byte(requests[2].Body), &completion))
	assert.Equal(t, channel, completion["channel_id"])
	if comment == "" {
		assert.NotContains(t, completion, "initial_comment")
		assert.NotContains(t, completion, "thread_ts")
	} else {
		assert.Equal(t, comment, completion["initial_comment"])
		assert.Equal(t, threadID, completion["thread_ts"])
	}
}

func assertSlackConfidential(t *testing.T, fixture *delegationFixture, result delegationCommandResult, storagePath string, scenarioCanaries ...string) {
	t.Helper()
	stateFiles, err := filepath.Glob(filepath.Join(storagePath, "states", "*.json"))
	require.NoError(t, err)
	var persisted strings.Builder
	for _, path := range stateFiles {
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		persisted.Write(data)
	}
	audit, err := os.ReadFile(fixture.paths.AuditLog)
	require.NoError(t, err)
	records, err := json.Marshal(result.Records)
	require.NoError(t, err)
	surfaces := []string{result.Stdout, result.Stderr, persisted.String(), string(audit), string(records)}
	if result.Err != nil {
		surfaces = append(surfaces, result.Err.Error())
	}
	canaries := append([]string{"xoxb-deterministic-canary", fixture.paths.SlackObserverURL, "slack.com/api"}, scenarioCanaries...)
	for _, surface := range surfaces {
		for _, secret := range canaries {
			if secret == "" {
				continue
			}
			assert.NotContains(t, surface, secret)
		}
	}
}

type discordFixtureResponse struct {
	status  int
	headers map[string]string
	body    string
}

type discordObservedRequest struct {
	Method        string
	Host          string
	Path          string
	EscapedPath   string
	Query         string
	Authorization string
	ContentType   string
	Body          []byte
}

type discordRequestRecorder struct {
	mu       sync.Mutex
	requests []discordObservedRequest
}

func (r *discordRequestRecorder) append(request discordObservedRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, request)
}

func (r *discordRequestRecorder) snapshot() []discordObservedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]discordObservedRequest(nil), r.requests...)
}

func prepareDiscordWorkflowFixture(
	t *testing.T, responses []discordFixtureResponse,
) (*delegationFixture, *discordRequestRecorder) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	buildRoot := t.TempDir()
	notifierBinary := filepath.Join(buildRoot, "awf-plugin-notifier")
	command := exec.CommandContext(t.Context(), "go", "build", "-o", notifierBinary, "./plugins/notifier")
	command.Dir = repoRoot
	output, buildErr := command.CombinedOutput()
	require.NoError(t, buildErr, string(output))

	routerManifestSource, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "notifier", "plugin.yaml"))
	require.NoError(t, err)
	routerManifest := strings.Replace(string(routerManifestSource), "  allow: []", `  allow:
    - notifier-discord.send
    - notifier-discord.update
    - notifier-discord.react
    - notifier-discord.upload`, 1)
	routerManifestPath := filepath.Join(buildRoot, "notifier-plugin.yaml")
	require.NoError(t, os.WriteFile(routerManifestPath, []byte(routerManifest), 0o600))
	selfHostedExecutable, err := os.Executable()
	require.NoError(t, err)
	fixture := prepareDelegationFixture(t, []delegationManifest{
		{role: "notifier", binaryPath: notifierBinary, manifestPath: routerManifestPath},
		{role: delegationFixtureRoleDiscord, binaryPath: selfHostedExecutable, manifestPath: filepath.Join(repoRoot, "plugins", "notifier-discord", "plugin.yaml")},
	})

	recorder := &discordRequestRecorder{}
	var responseMu sync.Mutex
	responseIndex := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, readErr := io.ReadAll(request.Body)
		require.NoError(t, readErr)
		recorder.append(discordObservedRequest{
			Method: request.Method, Host: request.Header.Get("X-AWF-Original-Host"), Path: request.URL.Path,
			EscapedPath: request.URL.EscapedPath(),
			Query:       request.URL.RawQuery, Authorization: request.Header.Get("Authorization"),
			ContentType: request.Header.Get("Content-Type"), Body: body,
		})
		responseMu.Lock()
		defer responseMu.Unlock()
		require.Less(t, responseIndex, len(responses), "unexpected Discord request: %s", request.URL.String())
		response := responses[responseIndex]
		responseIndex++
		for name, value := range response.headers {
			writer.Header().Set(name, value)
		}
		writer.WriteHeader(response.status)
		_, _ = io.WriteString(writer, response.body)
	}))
	t.Cleanup(server.Close)
	fixture.paths.DiscordObserverURL = server.URL
	sidecar := filepath.Join(fixture.paths.Plugins, string(delegationFixtureRoleDiscord), "awf-plugin-notifier-discord.discord-observer-url")
	require.NoError(t, os.WriteFile(sidecar, []byte(server.URL), 0o600))
	return fixture, recorder
}

func writeDiscordPluginState(fixture *delegationFixture, storagePath string, webhookOnly bool) {
	fixture.t.Helper()
	config := map[string]any{"bot_token": "discord-bot-token-canary"}
	if webhookOnly {
		config = map[string]any{"webhook_url": "https://discord.test/api/webhooks/id/webhook-secret-canary"}
	}
	fixture.writePluginState(storagePath, map[delegationFixtureRole]delegationPluginState{
		"notifier":                   {Enabled: true},
		delegationFixtureRoleDiscord: {Enabled: true, Config: config},
	})
}

func (f *delegationFixture) setDiscordTransportError(message string) {
	f.t.Helper()
	path := filepath.Join(f.paths.Plugins, string(delegationFixtureRoleDiscord), "awf-plugin-notifier-discord.discord-transport-error")
	require.NoError(f.t, os.WriteFile(path, []byte(message), 0o600))
}

func discordWorkflow(operation, inputs string) string {
	return fmt.Sprintf(`name: discord-workflow
version: "1.0.0"
states:
  initial: invoke
  invoke:
    type: operation
    operation: %s
    inputs:%s
    on_success: done
  done:
    type: terminal
    status: success
`, operation, inputs)
}

func loadDiscordWorkflowResponse(t *testing.T, storagePath string) map[string]any {
	t.Helper()
	return loadSingleDelegationExecution(t, storagePath).States["invoke"].Response
}

func assertDiscordPluginLifecycle(t *testing.T, records []delegationFixtureRecord, operation string) {
	t.Helper()
	execution := requireDelegationRecord(t, records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleDiscord && record.Event == delegationEventExecute && record.Operation == operation
	})
	executionIndex := -1
	for index := range records {
		if records[index].Role == delegationFixtureRoleDiscord &&
			records[index].Event == delegationEventExecute &&
			records[index].Operation == operation {
			executionIndex = index
			break
		}
	}
	require.NotEqual(t, -1, executionIndex, "Discord execution record must appear in lifecycle records")
	require.Equal(t, 1, countDelegationRecords(records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleDiscord && record.Event == delegationEventExecute && record.Operation == operation
	}))
	for _, event := range []string{delegationEventInit, delegationEventShutdown, delegationEventProcessExited} {
		require.Equal(t, 1, countDelegationRecords(records, func(record delegationFixtureRecord) bool {
			return record.Role == delegationFixtureRoleDiscord && record.PID == execution.PID && record.Event == event
		}), "Discord process must record %s exactly once", event)
	}
	for _, discovered := range []string{"send", "update", "react", "upload", "webhook", "thread_create"} {
		discoveryIndex := -1
		for index := range records {
			if records[index].Role == delegationFixtureRoleDiscord &&
				records[index].Event == "operation-schema" &&
				records[index].Operation == discovered {
				discoveryIndex = index
				break
			}
		}
		require.NotEqual(t, -1, discoveryIndex, "Discord discovery must request %s", discovered)
		assert.Less(t, discoveryIndex, executionIndex, "Discord discovery must request %s before execution", discovered)
	}
}

func assertDiscordConfidential(
	t *testing.T, fixture *delegationFixture, result delegationCommandResult, storagePath string, canaries ...string,
) {
	t.Helper()
	stateFiles, err := filepath.Glob(filepath.Join(storagePath, "states", "*.json"))
	require.NoError(t, err)
	var persisted strings.Builder
	for _, path := range stateFiles {
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		persisted.Write(data)
	}
	audit, err := os.ReadFile(fixture.paths.AuditLog)
	require.NoError(t, err)
	records, err := json.Marshal(result.Records)
	require.NoError(t, err)
	surfaces := []string{result.Stdout, result.Stderr, persisted.String(), string(audit), string(records)}
	if result.Err != nil {
		surfaces = append(surfaces, result.Err.Error())
	}
	canaries = append(canaries, "discord-bot-token-canary", "webhook-secret-canary", fixture.paths.DiscordObserverURL)
	for _, surface := range surfaces {
		for _, canary := range canaries {
			if canary != "" {
				assert.NotContains(t, surface, canary)
			}
		}
	}
}

func TestWorkflowSendsNotificationThroughDiscordAdapter(t *testing.T) {
	for _, test := range []struct {
		name           string
		operation      string
		responses      []discordFixtureResponse
		wantError      string
		transportError string
	}{
		{name: "body throttle retry", operation: "notifier.send", responses: []discordFixtureResponse{
			{status: http.StatusTooManyRequests, body: `{"retry_after":0.001}`},
			{status: http.StatusOK, body: `{"id":"M-SEND","channel_id":"C-SEND"}`},
		}},
		{name: "header throttle retry", operation: "notifier.send", responses: []discordFixtureResponse{
			{status: http.StatusTooManyRequests, headers: map[string]string{"Retry-After": "0.001"}, body: `{}`},
			{status: http.StatusOK, body: `{"id":"M-SEND","channel_id":"C-SEND"}`},
		}},
		{name: "portable router failure", operation: "notifier.send", responses: []discordFixtureResponse{
			{status: http.StatusInternalServerError, body: `{"message":"raw-response-canary"}`},
		}, wantError: "notification adapter operation failed"},
		{name: "qualified provider exhaustion", operation: "notifier-discord.send", responses: []discordFixtureResponse{
			{status: http.StatusTooManyRequests, body: `{"retry_after":0.001}`},
			{status: http.StatusTooManyRequests, body: `{"retry_after":0.001}`},
			{status: http.StatusTooManyRequests, body: `{"retry_after":0.001}`},
		}, wantError: "notifier-discord: operation failed: rate limit exhausted after 3 attempts"},
		{
			name: "transport failure is portable", operation: "notifier.send",
			transportError: "discord-transport-error-canary", wantError: "notification adapter operation failed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, requests := prepareDiscordWorkflowFixture(t, test.responses)
			if test.transportError != "" {
				fixture.setDiscordTransportError(test.transportError)
			}
			backend := ""
			if test.operation == "notifier.send" {
				backend = "\n      backend: notifier-discord"
			}
			fixture.writeWorkflow("discord-send", discordWorkflow(test.operation, backend+`
      channel: C-SEND
      text: discord-payload-canary`))
			storagePath := fixture.newStorage("discord-send")
			writeDiscordPluginState(fixture, storagePath, false)
			result := fixture.execute(t.Context(), storagePath, "discord-send", nil)
			if test.wantError == "" {
				require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
				response := loadDiscordWorkflowResponse(t, storagePath)
				messageID, ok := response["message_id"].(string)
				require.True(t, ok, "Discord send message_id must be a string, got %T", response["message_id"])
				assert.NotEmpty(t, strings.TrimSpace(messageID))
				channel, ok := response["channel"].(string)
				require.True(t, ok, "Discord send channel must be a string, got %T", response["channel"])
				assert.NotEmpty(t, strings.TrimSpace(channel))
			} else {
				require.ErrorContains(t, result.Err, test.wantError)
			}
			recorded := requests.snapshot()
			require.Len(t, recorded, len(test.responses))
			for _, request := range recorded {
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "discord.com", request.Host)
				assert.Equal(t, "/api/v10/channels/C-SEND/messages", request.Path)
				assert.Equal(t, "Bot discord-bot-token-canary", request.Authorization)
				assert.JSONEq(t, `{"content":"discord-payload-canary"}`, string(request.Body))
			}
			assertDiscordPluginLifecycle(t, result.Records, "send")
			assertDiscordConfidential(
				t, fixture, result, storagePath, test.transportError, "discord-payload-canary", "raw-response-canary",
			)
		})
	}
}

func TestWorkflowUpdatesNotificationThroughDiscordAdapter(t *testing.T) {
	fixture, requests := prepareDiscordWorkflowFixture(t, []discordFixtureResponse{{status: http.StatusOK, body: `{"id":"M-UPDATED"}`}})
	fixture.writeWorkflow("discord-update", discordWorkflow("notifier.update", `
      backend: notifier-discord
      channel: C-UPDATE
      message_id: M-ORIGINAL
      text: discord-edited-canary`))
	storagePath := fixture.newStorage("discord-update")
	writeDiscordPluginState(fixture, storagePath, false)
	result := fixture.execute(t.Context(), storagePath, "discord-update", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	request := requests.snapshot()
	require.Len(t, request, 1)
	assert.Equal(t, http.MethodPatch, request[0].Method)
	assert.Equal(t, "/api/v10/channels/C-UPDATE/messages/M-ORIGINAL", request[0].Path)
	assert.JSONEq(t, `{"content":"discord-edited-canary"}`, string(request[0].Body))
	messageID, ok := loadDiscordWorkflowResponse(t, storagePath)["message_id"].(string)
	require.True(t, ok, "Discord update message_id must be a string")
	assert.NotEmpty(t, strings.TrimSpace(messageID))
	assertDiscordPluginLifecycle(t, result.Records, "update")
	assertDiscordConfidential(t, fixture, result, storagePath, "discord-edited-canary")
}

func TestWorkflowReactsToNotificationThroughDiscordAdapter(t *testing.T) {
	fixture, requests := prepareDiscordWorkflowFixture(t, []discordFixtureResponse{{status: http.StatusNoContent}})
	fixture.writeWorkflow("discord-react", discordWorkflow("notifier.react", `
      backend: notifier-discord
      channel: C-REACT
      message_id: M-REACT
      emoji: "white check/mark"`))
	storagePath := fixture.newStorage("discord-react")
	writeDiscordPluginState(fixture, storagePath, false)
	result := fixture.execute(t.Context(), storagePath, "discord-react", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	request := requests.snapshot()
	require.Len(t, request, 1)
	assert.Equal(t, http.MethodPut, request[0].Method)
	assert.Equal(t, "/api/v10/channels/C-REACT/messages/M-REACT/reactions/white%20check%2Fmark/@me", request[0].EscapedPath)
	assert.Equal(t, true, loadDiscordWorkflowResponse(t, storagePath)["ok"])
	assertDiscordPluginLifecycle(t, result.Records, "react")
}

func TestWorkflowUploadsPortableFileThroughDiscordAdapter(t *testing.T) {
	fixture, requests := prepareDiscordWorkflowFixture(t, []discordFixtureResponse{{
		status: http.StatusOK, body: `{"id":"M-UPLOAD","channel_id":"C-UPLOAD","attachments":[{"id":"F-UPLOAD","url":"https://cdn.discord.test/F-UPLOAD"}]}`,
	}})
	fixture.writeWorkflow("discord-upload", discordWorkflow("notifier.upload", `
      backend: notifier-discord
      channel: C-UPLOAD
      filename: portable.txt
      content: discord-file-canary`))
	storagePath := fixture.newStorage("discord-upload")
	writeDiscordPluginState(fixture, storagePath, false)
	result := fixture.execute(t.Context(), storagePath, "discord-upload", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	recorded := requests.snapshot()
	require.Len(t, recorded, 1)
	mediaType, params, err := mime.ParseMediaType(recorded[0].ContentType)
	require.NoError(t, err)
	assert.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(bytes.NewReader(recorded[0].Body), params["boundary"])
	parts := map[string]string{}
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		require.NoError(t, nextErr)
		data, readErr := io.ReadAll(part)
		require.NoError(t, readErr)
		parts[part.FormName()] = string(data)
	}
	assert.Equal(t, "discord-file-canary", parts["files[0]"])
	assert.JSONEq(t, `{"attachments":[{"filename":"portable.txt","id":"0"}]}`, parts["payload_json"])
	response := loadDiscordWorkflowResponse(t, storagePath)
	fileID, ok := response["file_id"].(string)
	require.True(t, ok, "Discord upload file_id must be a string, got %T", response["file_id"])
	assert.NotEmpty(t, strings.TrimSpace(fileID))
	permalink, ok := response["permalink"].(string)
	require.True(t, ok, "Discord upload permalink must be a string, got %T", response["permalink"])
	assert.NotEmpty(t, strings.TrimSpace(permalink))
	assertDiscordPluginLifecycle(t, result.Records, "upload")
	assertDiscordConfidential(t, fixture, result, storagePath, "discord-file-canary")
}

func TestWorkflowPostsDiscordWebhook(t *testing.T) {
	fixture, requests := prepareDiscordWorkflowFixture(t, []discordFixtureResponse{{status: http.StatusOK, body: `{"id":"M-WEBHOOK"}`}})
	fixture.writeWorkflow("discord-webhook", discordWorkflow("notifier-discord.webhook", `
      text: discord-webhook-payload-canary`))
	storagePath := fixture.newStorage("discord-webhook")
	writeDiscordPluginState(fixture, storagePath, true)
	result := fixture.execute(t.Context(), storagePath, "discord-webhook", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	recorded := requests.snapshot()
	require.Len(t, recorded, 1)
	assert.Equal(t, "discord.test", recorded[0].Host)
	assert.Equal(t, "/api/webhooks/id/webhook-secret-canary", recorded[0].Path)
	assert.Equal(t, "wait=true", recorded[0].Query)
	assert.Empty(t, recorded[0].Authorization)
	assert.JSONEq(t, `{"content":"discord-webhook-payload-canary"}`, string(recorded[0].Body))
	assert.Equal(t, map[string]any{"message_id": "M-WEBHOOK"}, loadDiscordWorkflowResponse(t, storagePath))
	assertDiscordPluginLifecycle(t, result.Records, "webhook")
	assertDiscordConfidential(t, fixture, result, storagePath, "discord-webhook-payload-canary")
}

func TestWorkflowCreatesDiscordThread(t *testing.T) {
	fixture, requests := prepareDiscordWorkflowFixture(t, []discordFixtureResponse{{status: http.StatusCreated, body: `{"id":"T-CREATED"}`}})
	fixture.writeWorkflow("discord-thread", discordWorkflow("notifier-discord.thread_create", `
      channel: C-THREAD
      message_id: M-PARENT
      name: discord-thread-name-canary`))
	storagePath := fixture.newStorage("discord-thread")
	writeDiscordPluginState(fixture, storagePath, false)
	result := fixture.execute(t.Context(), storagePath, "discord-thread", nil)
	require.NoError(t, result.Err, result.Stdout+"\n"+result.Stderr)
	recorded := requests.snapshot()
	require.Len(t, recorded, 1)
	assert.Equal(t, http.MethodPost, recorded[0].Method)
	assert.Equal(t, "/api/v10/channels/C-THREAD/messages/M-PARENT/threads", recorded[0].Path)
	assert.Equal(t, "Bot discord-bot-token-canary", recorded[0].Authorization)
	assert.JSONEq(t, `{"name":"discord-thread-name-canary"}`, string(recorded[0].Body))
	assert.Equal(t, map[string]any{"thread_id": "T-CREATED"}, loadDiscordWorkflowResponse(t, storagePath))
	assertDiscordPluginLifecycle(t, result.Records, "thread_create")
	assertDiscordConfidential(t, fixture, result, storagePath, "discord-thread-name-canary")
}

const filesystemPrivate = "private-storage-marker"

func (p *delegationFixturePlugin) executeFilesystem(name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if err := p.record(delegationEventExecute, name, inputs); err != nil {
		return nil, err
	}
	data := map[string]any{"internal": filesystemPrivate}
	switch name {
	case "write":
		data["uri"] = "s3://logs/daily.txt"
		if inputs["source"] != nil {
			data["uri"] = "gs://archive/upload"
		}
		data["size"], data["etag"] = 5, "v1"
	case "presign":
		data["url"], data["expires_at"] = "https://storage.invalid/daily", "2030-01-01T00:00:00Z"
	case "read":
		data["size"] = 5
		if destination, ok := inputs["destination"]; ok {
			data["path"] = destination
		} else {
			data["content"] = "hello"
		}
	case "list":
		data["entries"] = []any{map[string]any{"uri": "azblob://logs/a", "size": 5, "metadata": map[string]any{"token": filesystemPrivate}}}
	case "copy":
		if inputs["destination_uri"] == "gs://archive/unsupported" {
			return sdk.NewErrorResult("unsupported pair: " + filesystemPrivate), nil
		}
		data["ok"], data["destination_uri"] = true, inputs["destination_uri"]
	case "delete":
		data["ok"] = true
	default:
		return sdk.NewErrorResult("unknown storage operation"), nil
	}
	return sdk.NewSuccessResult(filesystemPrivate, data), nil
}

func buildFilesystemPlugin(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "awf-plugin-filesystem")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./plugins/filesystem")
	build.Dir = filepath.Join("..", "..")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

type filesystemCall struct {
	target string
	inputs map[string]any
}

func runFilesystemWorkflow(t *testing.T, binary, states string, s3 *delegationPluginState) (delegationCommandResult, []filesystemCall) {
	t.Helper()
	manifests := []delegationManifest{
		{role: "filesystem", binaryPath: binary, manifestPath: filepath.Join("..", "..", "plugins", "filesystem", "plugin.yaml")},
		{role: delegationFixtureRoleCaller},
	}
	plugins := map[delegationFixtureRole]delegationPluginState{
		"filesystem": {Enabled: true, Config: map[string]any{"backend": "local", "root": "/srv/reports"}},
	}
	for _, role := range []delegationFixtureRole{"filesystem-local", "filesystem-gcs", "filesystem-azure"} {
		manifests = append(manifests, delegationManifest{role: role})
		plugins[role] = delegationPluginState{Enabled: true}
	}
	if s3 != nil {
		manifests = append(manifests, delegationManifest{role: "filesystem-s3"})
		plugins["filesystem-s3"] = *s3
	}
	fixture := prepareDelegationFixture(t, manifests)
	const name = "portable-storage"
	fixture.writeWorkflow(name, `name: portable-storage
version: "1.0.0"
states:
`+states+`
  done:
    type: terminal
    status: success
`)
	storage := fixture.newStorage(name)
	fixture.writePluginState(storage, plugins)
	result := fixture.execute(t.Context(), storage, name, nil)
	saved := loadSingleDelegationExecution(t, storage)
	if result.Err == nil {
		assert.Equal(t, workflow.StatusCompleted, saved.Status)
	} else {
		assert.Equal(t, workflow.StatusFailed, saved.Status)
	}
	assert.NotContains(t, fmt.Sprint(saved.States), filesystemPrivate)
	var calls []filesystemCall
	for i := range result.Records {
		r := &result.Records[i]
		if r.Event == delegationEventExecute {
			calls = append(calls, filesystemCall{string(r.Role) + "." + r.Operation, r.Inputs})
		}
	}
	audit, err := os.ReadFile(fixture.paths.AuditLog)
	require.NoError(t, err)
	assert.NotContains(t, string(audit), filesystemPrivate)
	assert.NotContains(t, fmt.Sprint(result.Err, result.Stdout, result.Stderr), filesystemPrivate)
	return result, calls
}

func TestWorkflowFilesystemRoutesPortableOperations(t *testing.T) {
	binary := buildFilesystemPlugin(t)
	t.Run("chained operations", func(t *testing.T) {
		result, calls := runFilesystemWorkflow(t, binary, `  initial: write
  write:
    type: operation
    operation: filesystem.write
    inputs: {backend: s3, path: logs/daily.txt, content: hello}
    on_success: sign
  sign:
    type: operation
    operation: filesystem.presign
    inputs: {uri: "{{states.write.Response.uri}}"}
    on_success: upload
  upload:
    type: operation
    operation: filesystem.write
    inputs: {uri: "gs://archive/upload", source: upload.txt}
    on_success: inline
  inline:
    type: operation
    operation: filesystem.read
    inputs: {uri: "file:///srv/reports/a%20b"}
    on_success: download
  download:
    type: operation
    operation: filesystem.read
    inputs: {uri: "gs://logs/a%2Fb", destination: saved}
    on_success: list
  list:
    type: operation
    operation: filesystem.list
    inputs: {uri: "azblob://logs"}
    on_success: copy
  copy:
    type: operation
    operation: filesystem.copy
    inputs: {source_uri: "s3://logs/a", destination_uri: "gs://archive/a", metadata: {kind: report}}
    on_success: consume
  consume:
    type: operation
    operation: caller.capture
    inputs:
      uri: "{{states.write.Response.uri}}"
      size: "{{states.write.Response.size}}"
      etag: "{{states.write.Response.etag}}"
      url: "{{states.sign.Response.url}}"
      expiry: "{{states.sign.Response.expires_at}}"
      uploaded: "{{states.upload.Response.uri}}"
      inline: "{{states.inline.Response}}"
      content: "{{states.inline.Response.content}}"
      download: "{{states.download.Response}}"
      path: "{{states.download.Response.path}}"
      entries: "{{states.list.Response.entries}}"
      copied: "{{states.copy.Response.ok}}"
      destination: "{{states.copy.Response.destination_uri}}"
    on_success: done
`, &delegationPluginState{Enabled: true})
		require.NoError(t, result.Err, result.Stdout+result.Stderr)
		assert.Equal(t, []filesystemCall{
			{"filesystem-s3.write", map[string]any{"path": "logs/daily.txt", "content": "hello"}},
			{"filesystem-s3.presign", map[string]any{"uri": "s3://logs/daily.txt"}},
			{"filesystem-gcs.write", map[string]any{"uri": "gs://archive/upload", "source": "/srv/reports/upload.txt"}},
			{"filesystem-local.read", map[string]any{"uri": "file:///srv/reports/a%20b"}},
			{"filesystem-gcs.read", map[string]any{"uri": "gs://logs/a%2Fb", "destination": "/srv/reports/saved"}},
			{"filesystem-azure.list", map[string]any{"uri": "azblob://logs"}},
			{"filesystem-gcs.copy", map[string]any{"source_uri": "s3://logs/a", "destination_uri": "gs://archive/a", "metadata": map[string]any{"kind": "report"}}},
		}, calls)
		capture := requireDelegationRecord(t, result.Records, func(r delegationFixtureRecord) bool {
			return r.Role == delegationFixtureRoleCaller && r.Event == delegationEventCapture
		})
		assert.Equal(t, map[string]any{
			"uri": "s3://logs/daily.txt", "size": "5", "etag": "v1", "url": "https://storage.invalid/daily", "expiry": "2030-01-01T00:00:00Z",
			"uploaded": "gs://archive/upload",
			"inline":   "map[content:hello output:filesystem operation completed size:5]",
			"content":  "hello",
			"download": "map[output:filesystem operation completed path:/srv/reports/saved size:5]",
			"path":     "/srv/reports/saved",
			"entries":  "[map[size:5 uri:azblob://logs/a]]", "copied": "true", "destination": "gs://archive/a",
		}, capture.Inputs)
	})
	for _, tc := range []struct {
		name, location, target string
		inputs                 map[string]any
	}{
		{"default path", `{path: daily/a}`, "filesystem-local.delete", map[string]any{"path": "/srv/reports/daily/a"}},
		{"explicit override", `{backend: s3, path: daily/a}`, "filesystem-s3.delete", map[string]any{"path": "daily/a"}},
		{"file URI", `{uri: "file:///srv/reports/daily/a"}`, "filesystem-local.delete", map[string]any{"uri": "file:///srv/reports/daily/a"}},
		{"s3 URI", `{uri: "s3://logs/a"}`, "filesystem-s3.delete", map[string]any{"uri": "s3://logs/a"}},
		{"gs URI", `{uri: "gs://logs/a"}`, "filesystem-gcs.delete", map[string]any{"uri": "gs://logs/a"}},
		{"azblob URI", `{uri: "azblob://logs/a"}`, "filesystem-azure.delete", map[string]any{"uri": "azblob://logs/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, calls := runFilesystemWorkflow(t, binary, `  initial: delete
  delete:
    type: operation
    operation: filesystem.delete
    inputs: `+tc.location+`
    on_success: consume
  consume:
    type: operation
    operation: caller.capture
    inputs:
      deleted: "{{states.delete.Response.ok}}"
    on_success: done
`, &delegationPluginState{Enabled: true})
			require.NoError(t, result.Err, result.Stdout+result.Stderr)
			assert.Equal(t, []filesystemCall{{tc.target, tc.inputs}}, calls)
			capture := requireDelegationRecord(t, result.Records, func(r delegationFixtureRecord) bool {
				return r.Role == delegationFixtureRoleCaller && r.Event == delegationEventCapture
			})
			assert.Equal(t, map[string]any{"deleted": "true"}, capture.Inputs)
		})
	}
}

func TestWorkflowFilesystemRejectsInvalidRequests(t *testing.T) {
	binary := buildFilesystemPlugin(t)
	for _, tc := range []struct {
		name, verb, inputs, reason string
	}{
		{"competing locators", "read", `{uri: "s3://logs/a", path: daily/a}`, "expected exactly one uri or path"},
		{"backend conflict", "read", `{backend: azure, uri: "gs://logs/a"}`, "backend conflicts with URI scheme"},
		{"invalid write", "write", `{path: daily/a, source: upload.txt, content: hello}`, "write requires exactly one of source or content"},
		{"root escape", "read", `{path: ../outside}`, "invalid local path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkFilesystemFailure(t, binary, tc.verb, tc.inputs, &delegationPluginState{Enabled: true}, "filesystem request: invalid input: "+tc.reason, nil)
		})
	}
}

func TestWorkflowFilesystemReportsAdapterFailures(t *testing.T) {
	binary := buildFilesystemPlugin(t)
	const unavailable = "filesystem adapter unavailable for filesystem-s3"
	for _, tc := range []struct {
		name string
		s3   *delegationPluginState
		want string
	}{
		{"missing", nil, unavailable},
		{"disabled", &delegationPluginState{Enabled: false}, unavailable},
		{"presign not advertised", &delegationPluginState{Enabled: true, Config: map[string]any{"omit_presign": true}}, "filesystem presign unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkFilesystemFailure(t, binary, "presign", `{uri: "s3://logs/a"}`, tc.s3, tc.want, nil)
		})
	}
	t.Run("rejected cross-backend copy", func(t *testing.T) {
		checkFilesystemFailure(t, binary, "copy", `{source_uri: "s3://logs/a", destination_uri: "gs://archive/unsupported"}`, &delegationPluginState{Enabled: true}, "filesystem adapter reported failure", []filesystemCall{
			{"filesystem-gcs.copy", map[string]any{"source_uri": "s3://logs/a", "destination_uri": "gs://archive/unsupported"}},
		})
	})
}

func checkFilesystemFailure(t *testing.T, binary, verb, inputs string, s3 *delegationPluginState, want string, expected []filesystemCall) {
	t.Helper()
	result, calls := runFilesystemWorkflow(t, binary, fmt.Sprintf(`  initial: request
  request:
    type: operation
    operation: filesystem.%s
    inputs: %s
    on_success: consume
  consume:
    type: operation
    operation: caller.capture
    inputs: {unexpected: success}
    on_success: done
`, verb, inputs), s3)
	require.Error(t, result.Err)
	diagnostic := result.Err.Error() + result.Stdout + result.Stderr
	assert.Contains(t, diagnostic, want)
	if want != "filesystem presign unsupported" {
		assert.NotContains(t, diagnostic, "filesystem presign unsupported")
	}
	assert.Equal(t, expected, calls)
	assert.Zero(t, countDelegationRecords(result.Records, func(r delegationFixtureRecord) bool { return r.Event == delegationEventCapture }))
}
