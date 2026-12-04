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
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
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
	Root       string
	Storage    string
	Workflows  string
	Plugins    string
	XDGData    string
	XDGConfig  string
	XDGState   string
	SocketPath string
}

type delegationFixture struct {
	t           *testing.T
	paths       delegationFixturePaths
	coordinator *delegationFixtureCoordinator
}

type delegationManifest struct {
	role        delegationFixtureRole
	allow       []string
	description string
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
			delegationFixtureRoleObserver:
			plugin = newDelegationFixturePlugin(role)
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
	t.Setenv("AWF_AUDIT_LOG", "off")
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
	cmd := cli.NewRootCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	args := make([]string, 0, 6+2*len(inputs))
	args = append(args, "--storage", storagePath, "--no-color", "--verbose", "run", workflowName)
	for _, input := range inputs {
		args = append(args, "--input", input)
	}
	cmd.SetArgs(args)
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
	case delegationFixtureRoleCaller:
		return []string{"start", "capture"}
	case delegationFixtureRoleTarget:
		return []string{"echo", "barrier"}
	case delegationFixtureRoleAdapterA:
		return []string{"echo", "reenter"}
	case delegationFixtureRoleAdapterB:
		return []string{"echo"}
	default:
		return nil
	}
}

func (p *delegationFixturePlugin) HandleOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	switch {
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
