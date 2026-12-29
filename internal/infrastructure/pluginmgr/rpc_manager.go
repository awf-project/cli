package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	infralogger "github.com/awf-project/cli/internal/infrastructure/logger"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/registry"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

// ErrNoPluginsConfigured indicates no plugin loader or directory is configured.
var ErrNoPluginsConfigured = errors.New("rpc_manager: no plugins configured")

var _ ports.PluginSchemaProvider = (*RPCPluginManager)(nil)

// operationsNotImplementedMarker is the exact error string returned by
// pkg/plugin/sdk/grpc_plugin.go operationServiceServer.Execute when the plugin
// does not implement the OperationProvider interface. It is a structured gRPC
// success response (err==nil, resp.Success==false) rather than a gRPC error, so
// the caller must check it explicitly to distinguish "wrong plugin" from "real failure".
const operationsNotImplementedMarker = "plugin does not implement operations"

// Default plugins directory relative to config.
const DefaultPluginsDir = "plugins"

// RPCManagerError represents an error during plugin lifecycle operations.
type RPCManagerError struct {
	Op      string // operation (load, init, shutdown)
	Plugin  string // plugin name
	Message string // error message
	Cause   error  // underlying error
}

// Error implements the error interface.
func (e *RPCManagerError) Error() string {
	if e.Plugin != "" {
		return fmt.Sprintf("%s [%s]: %s", e.Op, e.Plugin, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Op, e.Message)
}

// Unwrap returns the underlying error.
func (e *RPCManagerError) Unwrap() error {
	return e.Cause
}

// NewRPCManagerError creates a new RPCManagerError.
func NewRPCManagerError(op, pluginName, message string) *RPCManagerError {
	return &RPCManagerError{
		Op:      op,
		Plugin:  pluginName,
		Message: message,
	}
}

// WrapRPCManagerError wraps an existing error as an RPCManagerError.
func WrapRPCManagerError(op, pluginName string, cause error) *RPCManagerError {
	return &RPCManagerError{
		Op:      op,
		Plugin:  pluginName,
		Message: cause.Error(),
		Cause:   cause,
	}
}

// pluginConnection holds an active go-plugin connection to a running plugin process.
type pluginConnection struct {
	client        *goplugin.Client
	plugin        pluginv1.PluginServiceClient
	operation     pluginv1.OperationServiceClient
	validator     pluginv1.ValidatorServiceClient
	stepType      pluginv1.StepTypeServiceClient
	event         pluginv1.EventServiceClient
	broker        *goplugin.GRPCBroker // per-plugin broker instance for host service wiring
	processCancel context.CancelFunc   // cancels the long-lived process context on Shutdown
}

// brokerHostServiceStarter is a per-manager seam for observing the caller
// selected by Init without changing the production broker registration path.
type brokerHostServiceStarter func(caller string, conn *pluginConnection)

// clientPlugin implements goplugin.GRPCPlugin for the host side.
// GRPCClient() is called by go-plugin when the host calls Dispense(); it creates the gRPC stubs.
// GRPCServer() is never called on the host (only on the plugin binary side).
type clientPlugin struct {
	goplugin.NetRPCUnsupportedPlugin
}

// grpcClientBundle holds the gRPC service clients dispensed on the host side.
type grpcClientBundle struct {
	plugin    pluginv1.PluginServiceClient
	operation pluginv1.OperationServiceClient
	validator pluginv1.ValidatorServiceClient
	stepType  pluginv1.StepTypeServiceClient
	event     pluginv1.EventServiceClient
	broker    *goplugin.GRPCBroker
}

// GRPCClient creates gRPC service clients from the connection established by go-plugin.
// Called by go-plugin on the host side when Dispense("awf-plugin") is invoked.
func (p *clientPlugin) GRPCClient(_ context.Context, broker *goplugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	execution := sdk.NewExecutionClient(conn)
	return &grpcClientBundle{
		plugin:    pluginv1.NewPluginServiceClient(conn),
		operation: execution,
		validator: pluginv1.NewValidatorServiceClient(conn),
		stepType:  execution,
		event:     pluginv1.NewEventServiceClient(conn),
		broker:    broker,
	}, nil
}

// GRPCServer is never called on the host side; provided for interface completeness.
func (p *clientPlugin) GRPCServer(_ *goplugin.GRPCBroker, _ *grpc.Server) error {
	return fmt.Errorf("GRPCServer called on host side — this is a bug")
}

var (
	_ goplugin.Plugin     = (*clientPlugin)(nil)
	_ goplugin.GRPCPlugin = (*clientPlugin)(nil)
)

// RPCPluginManager implements PluginManager using HashiCorp go-plugin for RPC.
// It manages plugin lifecycle: discovery, loading, initialization, and shutdown.
type RPCPluginManager struct {
	mu                 sync.RWMutex
	plugins            map[string]*pluginmodel.PluginInfo // plugin name -> info
	connections        map[string]*pluginConnection       // active connections, protected by mu (NFR-004)
	loader             *FileSystemLoader                  // for plugin discovery
	pluginsDirs        []string                           // directories to discover plugins from
	hostVersion        string                             // current AWF version for plugin compatibility checks
	eventBus           *EventBus                          // optional; nil means no event wiring
	operationDelegator ports.PluginOperationDelegator
	agentEvaluator     ports.AgentEvaluator
	evaluationVerifier ports.PluginEvaluationScopeVerifier
	evaluationAllowed  func(string) bool
	brokerHostService  brokerHostServiceStarter
	streamManager      *StreamManager        // optional; nil falls back to unary event delivery
	stateStore         *JSONPluginStateStore // optional; nil means no checksum verification
	zapLogger          *zap.Logger           // optional; nil falls back to zap.NewNop()
}

// NewRPCPluginManager creates a new RPCPluginManager.
func NewRPCPluginManager(loader *FileSystemLoader) *RPCPluginManager {
	return &RPCPluginManager{
		plugins:     make(map[string]*pluginmodel.PluginInfo),
		connections: make(map[string]*pluginConnection),
		loader:      loader,
		hostVersion: "999.0.0",
	}
}

func (m *RPCPluginManager) SetOperationDelegator(delegator ports.PluginOperationDelegator) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.operationDelegator = delegator
}

func (m *RPCPluginManager) SetAgentEvaluator(
	evaluator ports.AgentEvaluator,
	verifier ports.PluginEvaluationScopeVerifier,
	allowed func(string) bool,
) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agentEvaluator = evaluator
	m.evaluationVerifier = verifier
	m.evaluationAllowed = allowed
}

// connectWithTimeout establishes a gRPC connection to a plugin process with a 5s hard timeout (NFR-002).
// go-plugin's client.Client() is blocking and not context-aware; this wrapper enforces the deadline.
// Uses goroutine+buffered channel+select pattern for timeout enforcement (consistent with B008).
// ctx cancellation kills the client immediately (used when Init ctx times out).
func (m *RPCPluginManager) connectWithTimeout(ctx context.Context, client *goplugin.Client) (*pluginConnection, error) {
	return m.connectWithTimeoutAndCancel(ctx, client, func() {})
}

func (m *RPCPluginManager) connectWithTimeoutAndCancel(
	ctx context.Context,
	client *goplugin.Client,
	processCancel context.CancelFunc,
) (*pluginConnection, error) {
	if client == nil {
		var connection *pluginConnection
		return connection, nil
	}

	// Buffered channel for result (capacity 1 so goroutine can send without blocking)
	resultChan := make(chan any, 1)

	go func() {
		// client.Client() returns the ClientProtocol; Dispense("awf-plugin") then calls GRPCClient()
		// and returns the *grpcClientBundle with the gRPC service clients.
		rpc, err := client.Client()
		if err != nil {
			resultChan <- err
			return
		}
		dispensed, err := rpc.Dispense("awf-plugin")
		if err != nil {
			resultChan <- err
			return
		}
		resultChan <- dispensed
	}()

	select {
	case result := <-resultChan:
		if err, ok := result.(error); ok {
			return nil, err
		}

		// result is *grpcClientBundle returned by clientPlugin.GRPCClient().
		conn := &pluginConnection{
			client: client,
		}
		if bundle, ok := result.(*grpcClientBundle); ok {
			conn.plugin = bundle.plugin
			conn.operation = bundle.operation
			conn.validator = bundle.validator
			conn.stepType = bundle.stepType
			conn.event = bundle.event
			conn.broker = bundle.broker
		}

		return conn, nil
	case <-ctx.Done():
		processCancel()
		client.Kill()
		return nil, fmt.Errorf("plugin connection canceled: %w", ctx.Err())
	case <-time.After(5 * time.Second):
		processCancel()
		client.Kill()
		return nil, fmt.Errorf("plugin connection timeout: exceeded 5s deadline")
	}
}

// SetPluginsDir sets the directory to discover plugins from.
// SetPluginsDir configures a single plugin directory (replaces any previous config).
func (m *RPCPluginManager) SetPluginsDir(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pluginsDirs = []string{dir}
}

// SetPluginsDirs configures multiple plugin directories to scan.
// Plugins are discovered from all directories; first-found wins on name conflicts.
func (m *RPCPluginManager) SetPluginsDirs(dirs []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pluginsDirs = dirs
}

// Discover finds plugins in the plugins directory.
// Returns ErrNoPluginsConfigured if no loader or plugins directory is configured.
func (m *RPCPluginManager) Discover(ctx context.Context) ([]*pluginmodel.PluginInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover: %w", err)
	}

	if m.loader == nil {
		return nil, ErrNoPluginsConfigured
	}

	m.mu.RLock()
	dirs := m.pluginsDirs
	m.mu.RUnlock()

	if len(dirs) == 0 {
		return nil, ErrNoPluginsConfigured
	}

	// Discover from all directories; first-found wins on manifest name conflicts.
	var allDiscovered []*pluginmodel.PluginInfo
	for _, dir := range dirs {
		discovered, err := m.loader.DiscoverPlugins(ctx, dir)
		if err != nil {
			continue // skip dirs that fail (e.g. missing directory)
		}
		allDiscovered = append(allDiscovered, discovered...)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	valid := make([]*pluginmodel.PluginInfo, 0, len(allDiscovered))
	for _, info := range allDiscovered {
		if info.Manifest == nil || info.Manifest.Name == "" {
			continue
		}
		if err := m.loader.ValidatePlugin(info); err != nil {
			continue
		}
		// First-found wins: skip if already registered by an earlier directory
		if _, exists := m.plugins[info.Manifest.Name]; exists {
			continue
		}
		m.plugins[info.Manifest.Name] = info
		valid = append(valid, info)
	}

	return valid, nil
}

// Load loads a plugin by name.
// The plugin must have been discovered first, or a pluginsDir must be configured.
func (m *RPCPluginManager) Load(ctx context.Context, name string) error {
	// Check context first
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("load: %w", err)
	}

	// Validate name
	if name == "" {
		return NewRPCManagerError("load", "", "plugin name is required")
	}

	// Check if loader is configured
	if m.loader == nil {
		return ErrNoPluginsConfigured
	}

	// Check if already loaded
	m.mu.RLock()
	existing, found := m.plugins[name]
	dirs := m.pluginsDirs
	m.mu.RUnlock()

	if found {
		// Already loaded - check status
		if existing.Status == pluginmodel.StatusLoaded ||
			existing.Status == pluginmodel.StatusRunning ||
			existing.Status == pluginmodel.StatusInitialized {
			// Already in a valid state, just return success
			return nil
		}
		// Plugin exists but in invalid state - try to reload
	}

	// Need to load from filesystem
	if len(dirs) == 0 {
		// Not fully configured
		return ErrNoPluginsConfigured
	}

	// Try to load the plugin from any configured directory
	pluginPath := ""
	for _, dir := range dirs {
		candidate := dir + "/" + name
		if _, err := os.Stat(candidate); err == nil {
			pluginPath = candidate
			break
		}
	}
	if pluginPath == "" {
		return NewRPCManagerError("load", name, "plugin directory not found in any search path")
	}
	info, err := m.loader.LoadPlugin(ctx, pluginPath)
	if err != nil {
		return WrapRPCManagerError("load", name, err)
	}

	// Validate the plugin
	if err := m.loader.ValidatePlugin(info); err != nil {
		return WrapRPCManagerError("load", name, err)
	}

	// Store the loaded plugin
	m.mu.Lock()
	m.plugins[name] = info
	m.mu.Unlock()

	return nil
}

// Init initializes a loaded plugin with configuration.
func (m *RPCPluginManager) Init(ctx context.Context, name string, config map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("init: %w", err)
	}

	if name == "" {
		return NewRPCManagerError("init", "", "plugin name is required")
	}

	if m.loader == nil {
		return ErrNoPluginsConfigured
	}

	binaryPath, info, err := m.resolvePluginBinary(name)
	if err != nil {
		return err
	}

	if binaryPath == "" {
		return nil // Already running
	}

	if compatErr := m.checkVersionCompatibility(name, info); compatErr != nil {
		return compatErr
	}

	checksumBytes, err := m.verifyChecksum(name, binaryPath)
	if err != nil {
		return err
	}

	conn, err := m.startPluginProcess(ctx, name, binaryPath, checksumBytes)
	if err != nil {
		return err
	}

	// Store the connection before registering callbacks so reverse RPCs during
	// plugin initialization can use the live broker. Snapshot the caller and
	// starter under the manager lock, then serve outside it.
	m.mu.Lock()
	m.connections[name] = conn
	caller := info.Manifest.Name
	starter := m.startBrokerHostService
	if m.brokerHostService != nil {
		starter = m.brokerHostService
	}
	m.mu.Unlock()
	starter(caller, conn)
	if err := m.sendInitRPC(ctx, name, conn, config); err != nil {
		m.mu.Lock()
		if m.connections[name] == conn {
			delete(m.connections, name)
		}
		m.mu.Unlock()
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if pluginInfo, found := m.plugins[name]; found {
		pluginInfo.Status = pluginmodel.StatusRunning
		pluginInfo.Operations = m.queryOperationNames(ctx, name, conn)
		pluginInfo.StepTypes = m.queryStepTypeNames(ctx, name, conn)
		m.wireEventSubscriptions(name, conn, pluginInfo)
	}

	return nil
}

// PluginBinaryPath returns the executable selected by runtime discovery for a plugin directory.
func PluginBinaryPath(pluginDir string) string {
	name := filepath.Base(pluginDir)
	if !strings.HasPrefix(name, "awf-plugin-") {
		name = "awf-plugin-" + name
	}
	return filepath.Join(pluginDir, name)
}

// resolvePluginBinary validates plugin state and resolves the binary path.
func (m *RPCPluginManager) resolvePluginBinary(
	name string,
) (binaryPath string, info *pluginmodel.PluginInfo, resolveErr error) {
	m.mu.Lock()
	var found bool
	info, found = m.plugins[name]
	if !found {
		m.mu.Unlock()
		resolveErr = NewRPCManagerError("init", name, "plugin not loaded")
		return binaryPath, info, resolveErr
	}

	if info.Status == pluginmodel.StatusRunning {
		m.mu.Unlock()
		info = nil
		return binaryPath, info, resolveErr // Already initialized; caller checks for an empty path.
	}

	if info.Status != pluginmodel.StatusLoaded && info.Status != pluginmodel.StatusDiscovered {
		m.mu.Unlock()
		resolveErr = NewRPCManagerError("init", name, fmt.Sprintf("cannot initialize plugin in state %q", info.Status))
		info = nil
		return binaryPath, info, resolveErr
	}

	pluginPath := info.Path
	m.mu.Unlock()

	if pluginPath == "" {
		resolveErr = NewRPCManagerError("init", name, "plugin path not set")
		info = nil
		return binaryPath, info, resolveErr
	}

	resolvedPath := PluginBinaryPath(pluginPath)

	binaryInfo, err := os.Stat(resolvedPath)
	if err != nil {
		if os.IsNotExist(err) {
			resolveErr = WrapRPCManagerError("init", name, fmt.Errorf("plugin binary not found at %s", resolvedPath))
			info = nil
			return binaryPath, info, resolveErr
		}
		resolveErr = WrapRPCManagerError("init", name, err)
		info = nil
		return binaryPath, info, resolveErr
	}

	if binaryInfo.IsDir() {
		resolveErr = NewRPCManagerError("init", name, fmt.Sprintf("plugin binary path is a directory, not executable: %s", resolvedPath))
		info = nil
		return binaryPath, info, resolveErr
	}
	if binaryInfo.Mode()&0o111 == 0 {
		resolveErr = NewRPCManagerError("init", name, fmt.Sprintf("plugin binary is not executable: %s (run: chmod +x %s)", resolvedPath, resolvedPath))
		info = nil
		return binaryPath, info, resolveErr
	}

	binaryPath = resolvedPath
	return binaryPath, info, resolveErr
}

// checkVersionCompatibility validates manifest presence and AWF version constraints.
func (m *RPCPluginManager) checkVersionCompatibility(name string, info *pluginmodel.PluginInfo) error {
	m.mu.RLock()
	manifest := info.Manifest
	m.mu.RUnlock()

	if manifest == nil {
		return NewRPCManagerError("init", name, "plugin manifest is nil")
	}

	if manifest.Version == "" {
		return NewRPCManagerError("init", name, "plugin version is empty")
	}

	if manifest.AWFVersion == "" {
		return nil
	}

	compatible, err := registry.CheckVersionConstraint(manifest.AWFVersion, m.hostVersion)
	if err != nil {
		return WrapRPCManagerError("init", name, fmt.Errorf("version compatibility check failed: %w", err))
	}
	if !compatible {
		return NewRPCManagerError("init", name, fmt.Sprintf("plugin requires AWF version %s (host is %s)", manifest.AWFVersion, m.hostVersion))
	}

	return nil
}

// startPluginProcess creates a go-plugin client, establishes gRPC connection,
// verifies the plugin via GetInfo, and returns the live connection. Init is sent
// only after the caller has registered the reverse-RPC broker services.
// checksumBytes, when non-nil, enables go-plugin SecureConfig verification (redundant layer after Init checksum check).
func (m *RPCPluginManager) startPluginProcess(
	ctx context.Context,
	name, binaryPath string,
	checksumBytes []byte,
) (*pluginConnection, error) {
	processCtx, processCancel := context.WithCancel(context.Background())

	zapLog := m.zapLogger
	if zapLog == nil {
		zapLog = zap.NewNop()
	}

	clientCfg := &goplugin.ClientConfig{
		HandshakeConfig:  sdk.Handshake,
		Plugins:          goplugin.PluginSet{"awf-plugin": &clientPlugin{}},
		Cmd:              exec.CommandContext(processCtx, binaryPath), //nolint:gosec // binaryPath is validated by resolvePluginBinary
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           infralogger.NewHCLogAdapter(zapLog, name),
		SyncStdout:       infralogger.NewLogWriter(zapLog, zapcore.WarnLevel),
		SyncStderr:       infralogger.NewLogWriter(zapLog, zapcore.WarnLevel),
	}
	if len(checksumBytes) > 0 {
		clientCfg.SecureConfig = &goplugin.SecureConfig{
			Checksum: checksumBytes,
			Hash:     sha256.New(),
		}
	}

	client := goplugin.NewClient(clientCfg)

	conn, err := m.connectWithTimeoutAndCancel(ctx, client, processCancel)
	if err != nil {
		processCancel()
		return nil, WrapRPCManagerError("init", name, fmt.Errorf("failed to establish gRPC connection: %w", err))
	}

	if conn == nil {
		processCancel()
		client.Kill()
		return nil, NewRPCManagerError("init", name, "connection is nil after connectWithTimeout")
	}

	infoResp, err := conn.plugin.GetInfo(ctx, &pluginv1.GetInfoRequest{})
	if err != nil {
		processCancel()
		client.Kill()
		return nil, WrapRPCManagerError("init", name, fmt.Errorf("GetInfo RPC failed: %w", err))
	}

	if infoResp == nil {
		processCancel()
		client.Kill()
		return nil, NewRPCManagerError("init", name, "GetInfo RPC returned nil response")
	}

	conn.processCancel = processCancel

	return conn, nil
}

// sendInitRPC encodes config and calls the Init RPC. Cleans up on failure.
func (m *RPCPluginManager) sendInitRPC(
	ctx context.Context,
	name string,
	conn *pluginConnection,
	config map[string]any,
) error {
	initRequest := &pluginv1.InitRequest{
		Config: make(map[string][]byte),
	}

	for key, val := range config {
		encoded, encErr := json.Marshal(val)
		if encErr != nil {
			conn.processCancel()
			conn.client.Kill()
			return WrapRPCManagerError("init", name, fmt.Errorf("failed to encode config: %w", encErr))
		}
		initRequest.Config[key] = encoded
	}

	_, err := conn.plugin.Init(ctx, initRequest)
	if err != nil {
		conn.processCancel()
		conn.client.Kill()
		return WrapRPCManagerError("init", name, fmt.Errorf("Init RPC failed: %w", err))
	}

	return nil
}

// queryOperationNames lists operation names from a connected plugin via gRPC.
// Returns nil on failure (non-fatal — operations are optional metadata).
func (m *RPCPluginManager) queryOperationNames(ctx context.Context, pluginID string, conn *pluginConnection) []string {
	if conn.operation == nil {
		return nil
	}

	opCtx, opCancel := context.WithTimeout(ctx, 5*time.Second)
	defer opCancel()

	resp, err := conn.operation.ListOperations(opCtx, &pluginv1.ListOperationsRequest{})
	if err != nil || resp == nil {
		return nil
	}

	names := make([]string, 0, len(resp.Operations))
	for _, schema := range resp.Operations {
		if schema != nil && schema.Name != "" {
			names = append(names, pluginID+"."+schema.Name)
		}
	}

	return names
}

// queryStepTypeNames lists step type names from a connected plugin via gRPC.
// Returns nil on failure (non-fatal — step types are optional metadata).
func (m *RPCPluginManager) queryStepTypeNames(ctx context.Context, pluginID string, conn *pluginConnection) []string {
	if conn.stepType == nil {
		return nil
	}

	stCtx, stCancel := context.WithTimeout(ctx, 5*time.Second)
	defer stCancel()

	resp, err := conn.stepType.ListStepTypes(stCtx, &pluginv1.ListStepTypesRequest{})
	if err != nil || resp == nil {
		return nil
	}

	names := make([]string, 0, len(resp.StepTypes))
	for _, st := range resp.StepTypes {
		if st != nil && st.Name != "" {
			names = append(names, pluginID+"."+st.Name)
		}
	}

	return names
}

// Shutdown stops a running plugin gracefully.
// Full implementation: gRPC Shutdown call, client.Kill(), connection cleanup from m.connections.
func (m *RPCPluginManager) Shutdown(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}

	if name == "" {
		return NewRPCManagerError("shutdown", "", "plugin name is required")
	}

	if m.loader == nil {
		return ErrNoPluginsConfigured
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	info, found := m.plugins[name]
	if !found {
		return nil
	}

	if info.Status == pluginmodel.StatusStopped || info.Status == pluginmodel.StatusDisabled {
		return nil
	}

	conn := m.connections[name]
	if conn != nil {
		if conn.plugin != nil {
			conn.plugin.Shutdown(ctx, &pluginv1.ShutdownRequest{}) //nolint:gosec,errcheck // Best effort shutdown, don't fail if RPC fails
		}
		if m.streamManager != nil {
			m.streamManager.UnregisterStream(name)
		}
		if conn.client != nil {
			conn.client.Kill()
		}
		if conn.processCancel != nil {
			conn.processCancel()
		}
		delete(m.connections, name)
	}

	info.Status = pluginmodel.StatusStopped

	return nil
}

// ShutdownAll stops all running plugins with a 5s per-plugin deadline.
// Errors are accumulated via errors.Join() so all plugins are attempted even on partial failure.
func (m *RPCPluginManager) ShutdownAll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("shutdown all: %w", err)
	}

	if m.loader == nil {
		return ErrNoPluginsConfigured
	}

	m.mu.Lock()
	names := make([]string, 0, len(m.plugins))
	for name, info := range m.plugins {
		if info.Status == pluginmodel.StatusRunning || info.Status == pluginmodel.StatusInitialized {
			names = append(names, name)
		}
	}
	m.mu.Unlock()

	var errs []error
	for _, name := range names {
		pluginCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := m.Shutdown(pluginCtx, name)
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// Get returns plugin info by name.
// Returns (nil, false) if plugin not found.
func (m *RPCPluginManager) Get(name string) (*pluginmodel.PluginInfo, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	info, ok := m.plugins[name]
	return info, ok
}

// List returns all known plugins.
func (m *RPCPluginManager) List() []*pluginmodel.PluginInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*pluginmodel.PluginInfo, 0, len(m.plugins))
	for _, info := range m.plugins {
		result = append(result, info)
	}
	return result
}

// connectionsSnapshot returns a shallow copy of m.connections under RLock.
// Callers must not hold the lock when making gRPC calls (which can block for seconds).
func (m *RPCPluginManager) connectionsSnapshot() map[string]*pluginConnection {
	m.mu.RLock()
	defer m.mu.RUnlock()
	conns := make(map[string]*pluginConnection, len(m.connections))
	maps.Copy(conns, m.connections)
	return conns
}

func (m *RPCPluginManager) pluginConnectionsSnapshot() (
	infos map[string]*pluginmodel.PluginInfo,
	connections map[string]*pluginConnection,
) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	infos = make(map[string]*pluginmodel.PluginInfo, len(m.plugins))
	maps.Copy(infos, m.plugins)
	connections = make(map[string]*pluginConnection, len(m.connections))
	maps.Copy(connections, m.connections)
	return infos, connections
}

// GetOperation returns an operation schema by name, searching all connected plugins.
// Name format is "pluginName.operationName" (consistent with built-in providers).
// Uses an internal 5s timeout per call because the port interface does not accept ctx.
func (m *RPCPluginManager) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	pluginID, opName := splitOperationName(name)
	infos, conns := m.pluginConnectionsSnapshot()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// If prefixed, route directly to the target plugin.
	if pluginID != "" {
		conn, found := conns[pluginID]
		if !found || conn.operation == nil {
			return nil, false
		}
		resp, err := conn.operation.GetOperation(ctx, &pluginv1.GetOperationRequest{Name: opName})
		if err != nil || resp == nil || resp.Operation == nil {
			return nil, false
		}
		domainSchema, conversionErr := convertOperationSchema(infos[pluginID], resp.Operation)
		if conversionErr != nil {
			return nil, false
		}
		return domainSchema, true
	}

	// Unprefixed: search all plugins (fallback).
	for pid, conn := range conns {
		if conn.operation == nil {
			continue
		}
		resp, err := conn.operation.GetOperation(ctx, &pluginv1.GetOperationRequest{Name: name})
		if err != nil || resp == nil || resp.Operation == nil {
			continue
		}
		domainSchema, conversionErr := convertOperationSchema(infos[pid], resp.Operation)
		if conversionErr != nil {
			continue
		}
		return domainSchema, true
	}
	return nil, false
}

// ListOperations returns all operation schemas from all connected plugins.
// Calls gRPC ListOperations on each connection; skips plugins that fail.
// Uses an internal 5s timeout per call because the port interface does not accept ctx.
func (m *RPCPluginManager) ListOperations() []*pluginmodel.OperationSchema {
	infos, conns := m.pluginConnectionsSnapshot()

	result := make([]*pluginmodel.OperationSchema, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for pluginID, conn := range conns {
		if conn.operation == nil {
			continue
		}
		resp, err := conn.operation.ListOperations(ctx, &pluginv1.ListOperationsRequest{})
		if err != nil || resp == nil {
			continue
		}
		for _, schema := range resp.Operations {
			if schema != nil {
				domainSchema, conversionErr := convertOperationSchema(infos[pluginID], schema)
				if conversionErr == nil {
					result = append(result, domainSchema)
				}
			}
		}
	}
	return result
}

func (m *RPCPluginManager) ListPluginSchemas(
	ctx context.Context,
) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	infos, connections := m.pluginConnectionsSnapshot()
	m.mu.RLock()
	hostVersion := m.hostVersion
	m.mu.RUnlock()

	pluginIDs := make([]string, 0, len(infos))
	for pluginID := range infos {
		pluginIDs = append(pluginIDs, pluginID)
	}
	slices.Sort(pluginIDs)

	providers := make([]schema.PluginSchema, 0, len(pluginIDs))
	var diagnostics []schema.Diagnostic
	for _, pluginID := range pluginIDs {
		inspection, err := inspectPluginSchema(ctx, hostVersion, infos[pluginID], connections[pluginID])
		if err != nil {
			var noProviders []schema.PluginSchema
			var noDiagnostics []schema.Diagnostic
			return noProviders, noDiagnostics, err
		}
		if !inspection.include {
			continue
		}
		providers = append(providers, inspection.provider)
		diagnostics = append(diagnostics, inspection.diagnostics...)
	}

	slices.SortFunc(providers, func(left, right schema.PluginSchema) int {
		if byName := strings.Compare(left.Provider, right.Provider); byName != 0 {
			return byName
		}
		return strings.Compare(left.PluginVersion, right.PluginVersion)
	})
	return providers, diagnostics, nil
}

type pluginSchemaInspection struct {
	provider    schema.PluginSchema
	diagnostics []schema.Diagnostic
	include     bool
}

func inspectPluginSchema(
	ctx context.Context,
	hostVersion string,
	info *pluginmodel.PluginInfo,
	connection *pluginConnection,
) (pluginSchemaInspection, error) {
	providerName, pluginVersion := pluginSchemaIdentity(info)
	inspection := pluginSchemaInspection{
		provider: schema.PluginSchema{Provider: providerName, PluginVersion: pluginVersion},
		include:  true,
	}
	if info == nil || info.Manifest == nil {
		diagnostic := missingPluginMetadataDiagnostic(providerName, pluginVersion)
		inspection.addDiagnostic(&diagnostic)
		return inspection, nil
	}
	if !info.Manifest.HasCapability(pluginmodel.CapabilityOperations) {
		inspection.include = false
		return inspection, nil
	}
	if diagnostic := pluginVersionDiagnostic(info.Manifest, hostVersion, providerName, pluginVersion); diagnostic != nil {
		inspection.addDiagnostic(diagnostic)
		return inspection, nil
	}
	if connection == nil || connection.operation == nil {
		diagnostic := missingPluginMetadataDiagnostic(providerName, pluginVersion)
		inspection.addDiagnostic(&diagnostic)
		return inspection, nil
	}

	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	response, err := connection.operation.ListOperations(probe, &pluginv1.ListOperationsRequest{}, grpc.MaxCallRecvMsgSize(1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return pluginSchemaInspection{}, fmt.Errorf("list operation schemas: %w", ctx.Err())
		}
		inspection.addDiagnostic(&schema.Diagnostic{Severity: schema.SeverityError, Code: "plugin_metadata_unavailable", Path: "plugins." + providerName + ".operations", Message: "Operation metadata request failed", ManualAction: "Check plugin health and retry discovery."})
		return inspection, nil
	}
	inspection.provider.MetadataAvailable = response != nil
	if response == nil {
		diagnostic := invalidPluginMetadataDiagnostic(providerName, pluginVersion, "operations")
		inspection.addDiagnostic(&diagnostic)
		return inspection, nil
	}

	missingMetadata := false
	for operationIndex, wire := range response.Operations {
		if wire == nil {
			path := fmt.Sprintf("operations[%d]", operationIndex)
			diagnostic := invalidPluginMetadataDiagnostic(providerName, pluginVersion, path)
			inspection.addDiagnostic(&diagnostic)
			continue
		}
		if !wire.MetadataAvailable {
			missingMetadata = true
			inspection.provider.MetadataAvailable = false
		}
		operation, conversionErr := convertOperationSchema(info, wire)
		if conversionErr != nil {
			path := pluginMetadataErrorPath(conversionErr)
			diagnostic := invalidPluginMetadataDiagnostic(providerName, pluginVersion, path)
			inspection.addDiagnostic(&diagnostic)
			continue
		}
		inspection.provider.Operations = append(inspection.provider.Operations, *operation)
	}
	if missingMetadata {
		diagnostic := missingPluginMetadataDiagnostic(providerName, pluginVersion)
		inspection.addDiagnostic(&diagnostic)
	}
	slices.SortFunc(inspection.provider.Operations, func(left, right pluginmodel.OperationSchema) int {
		return strings.Compare(left.Name, right.Name)
	})
	return inspection, nil
}

func (i *pluginSchemaInspection) addDiagnostic(diagnostic *schema.Diagnostic) {
	i.provider.MetadataAvailable = false
	i.provider.Diagnostics = append(i.provider.Diagnostics, *diagnostic)
	i.diagnostics = append(i.diagnostics, *diagnostic)
}

func pluginSchemaIdentity(info *pluginmodel.PluginInfo) (name, version string) {
	if info == nil || info.Manifest == nil {
		return "<unknown>", "<unknown>"
	}
	name = info.Manifest.Name
	if name == "" {
		name = "<unknown>"
	}
	version = info.Manifest.Version
	if version == "" {
		version = "<unknown>"
	}
	return name, version
}

func pluginVersionDiagnostic(manifest *pluginmodel.Manifest, hostVersion, providerName, pluginVersion string) *schema.Diagnostic {
	if manifest.AWFVersion == "" {
		return nil
	}
	constraint := normalizePluginVersionConstraint(manifest.AWFVersion)
	compatible, err := registry.CheckVersionConstraint(constraint, hostVersion)
	if err != nil {
		diagnostic := invalidPluginMetadataDiagnostic(providerName, pluginVersion, "manifest.awf_version")
		return &diagnostic
	}
	if compatible {
		return nil
	}
	diagnostic := incompatiblePluginMetadataDiagnostic(providerName, pluginVersion, hostVersion)
	return &diagnostic
}

func normalizePluginVersionConstraint(constraint string) string {
	replacer := strings.NewReplacer(
		">= ", ">=", "<= ", "<=", "== ", "==", "!= ", "!=", "> ", ">", "< ", "<", "~ ", "~", "^ ", "^",
	)
	return replacer.Replace(constraint)
}

func missingPluginMetadataDiagnostic(name, version string) schema.Diagnostic {
	return schema.Diagnostic{
		Severity: schema.SeverityError,
		Code:     schema.DiagnosticCode("plugin_metadata_missing"),
		Message:  fmt.Sprintf("plugin %s@%s does not publish operation metadata", name, version),
	}
}

func invalidPluginMetadataDiagnostic(name, version, path string) schema.Diagnostic {
	return schema.Diagnostic{
		Path:     path,
		Severity: schema.SeverityError,
		Code:     schema.DiagnosticCode("plugin_metadata_invalid"),
		Message:  fmt.Sprintf("plugin %s@%s publishes invalid metadata at %s", name, version, path),
	}
}

func incompatiblePluginMetadataDiagnostic(name, version, hostVersion string) schema.Diagnostic {
	return schema.Diagnostic{
		Severity: schema.SeverityError,
		Code:     schema.DiagnosticCode("plugin_metadata_incompatible"),
		Message:  fmt.Sprintf("plugin %s@%s metadata is incompatible with AWF %s", name, version, hostVersion),
	}
}

func pluginMetadataErrorPath(err error) string {
	message := err.Error()
	for _, sentinel := range []error{
		pluginmodel.ErrInvalidAuthoringConstraint,
		pluginmodel.ErrInvalidAuthoringExample,
		pluginmodel.ErrInvalidDeprecationReplacement,
		ErrNilOperationSchema,
		ErrNilInputSchema,
	} {
		if errors.Is(err, sentinel) {
			return strings.TrimSuffix(message, ": "+sentinel.Error())
		}
	}
	return "operation_metadata"
}

// Execute delegates an operation call to the correct connected plugin via gRPC.
// Name format is "pluginName.operationName" (consistent with built-in providers).
// If unprefixed, iterates all connections as fallback.
func (m *RPCPluginManager) Execute(ctx context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("execute: %w", err)
	}

	conns := m.connectionsSnapshot()

	if len(conns) == 0 {
		return nil, NewRPCManagerError("execute", name, "operation not found: no plugins connected")
	}

	pluginID, opName := splitOperationName(name)
	delegationScopeID, delegated := pluginmodel.DelegationScopeFromContext(ctx)

	encInputs := make(map[string][]byte, len(inputs))
	for key, val := range inputs {
		data, err := json.Marshal(val)
		if err != nil {
			return nil, WrapRPCManagerError("execute", name, fmt.Errorf("failed to encode input %q: %w", key, err))
		}
		encInputs[key] = data
	}
	operationName := name
	if pluginID != "" {
		operationName = opName
	}
	req := &pluginv1.ExecuteRequest{
		Operation:         operationName,
		Inputs:            encInputs,
		DelegationScopeId: string(delegationScopeID),
	}

	// If prefixed, route directly to the target plugin.
	if pluginID != "" {
		conn, found := conns[pluginID]
		if !found || conn.operation == nil {
			return nil, NewRPCManagerError("execute", name, "plugin not connected")
		}
		writers := ports.ExecutionOutputWritersFromContext(ctx)
		resp, err := sdk.ExecuteOperation(ctx, conn.operation, req, writers.Stdout, writers.Stderr)
		if err != nil {
			if delegated {
				return nil, domainerrors.NewExecutionError(
					domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable,
					delegationTargetUnavailableMessage,
					nil,
					err,
				)
			}
			return nil, WrapRPCManagerError("execute", name, err)
		}
		return convertExecuteResponse(pluginID, resp), nil
	}

	// Unprefixed: search all plugins (fallback).
	var lastErr error
	for pid, conn := range conns {
		if conn.operation == nil {
			continue
		}
		resp, err := conn.operation.Execute(ctx, req)
		if err != nil {
			lastErr = WrapRPCManagerError("execute", name, err)
			continue
		}
		// A plugin that does not implement OperationProvider returns a structured
		// success response (err==nil) with Success=false and the well-known marker
		// string (see pkg/plugin/sdk/grpc_plugin.go operationServiceServer.Execute).
		// This is not a real failure — treat it as "wrong plugin, try next".
		if resp != nil && !resp.Success && resp.Error == operationsNotImplementedMarker {
			continue
		}
		return convertExecuteResponse(pid, resp), nil
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, NewRPCManagerError("execute", name, "operation not found")
}

func (m *RPCPluginManager) HasOperation(
	ctx context.Context,
	op pluginmodel.QualifiedOperation,
) (bool, error) {
	m.mu.RLock()
	conn, found := m.connections[op.Plugin]
	var client pluginv1.OperationServiceClient
	if found && conn != nil {
		client = conn.operation
	}
	m.mu.RUnlock()

	if !found || conn == nil {
		return false, NewRPCManagerError("lookup", op.String(), "plugin not connected")
	}
	if client == nil {
		return false, NewRPCManagerError("lookup", op.String(), "operation client is unavailable")
	}

	response, err := client.ListOperations(ctx, &pluginv1.ListOperationsRequest{})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, fmt.Errorf("list delegated operation: %w: %w", ctxErr, err)
		}
		return false, WrapRPCManagerError("lookup", op.String(), err)
	}
	if response == nil {
		return false, NewRPCManagerError("lookup", op.String(), "operation list response is nil")
	}

	foundOperation := false
	for _, operation := range response.Operations {
		if operation == nil || strings.TrimSpace(operation.Name) == "" {
			return false, NewRPCManagerError("lookup", op.String(), "operation list contains a malformed entry")
		}
		if operation.Name == op.Operation {
			foundOperation = true
		}
	}

	return foundOperation, nil
}

// validatorClients returns validator adapters for all connected plugins that declare the validators capability.
// Intended for use by WorkflowService to run plugin-provided validation rules.
func (m *RPCPluginManager) validatorClients(timeout time.Duration) []*grpcValidatorAdapter {
	m.mu.RLock()
	defer m.mu.RUnlock()

	adapters := make([]*grpcValidatorAdapter, 0)

	for pluginName, conn := range m.connections {
		if conn.validator == nil {
			continue
		}

		info, found := m.plugins[pluginName]
		if !found || info.Manifest == nil {
			continue
		}

		// Check if plugin has validators capability
		if !slices.Contains(info.Manifest.Capabilities, pluginmodel.CapabilityValidators) {
			continue
		}

		adapter := newGRPCValidatorAdapter(conn.validator, pluginName, timeout)
		adapters = append(adapters, adapter)
	}

	return adapters
}

// stepTypeClient returns step type adapters for all connected plugins that declare the step_types capability.
// Intended for use by ExecutionService to dispatch unknown step type executions to plugins.
func (m *RPCPluginManager) stepTypeClient(logger ports.Logger) []*grpcStepTypeAdapter {
	m.mu.RLock()
	defer m.mu.RUnlock()

	adapters := make([]*grpcStepTypeAdapter, 0)

	for pluginName, conn := range m.connections {
		if conn.stepType == nil {
			continue
		}

		info, found := m.plugins[pluginName]
		if !found || info.Manifest == nil {
			continue
		}

		// Check if plugin has step_types capability
		if !slices.Contains(info.Manifest.Capabilities, pluginmodel.CapabilityStepTypes) {
			continue
		}

		// Init already queried these names under its bounded discovery context.
		// Copy the result into the execution adapter; a fresh empty cache would
		// hide every plugin type despite successful discovery.
		adapter := newGRPCStepTypeAdapter(conn.stepType, pluginName, 0, logger)
		for _, name := range info.StepTypes {
			adapter.cache[name] = true
		}
		adapters = append(adapters, adapter)
	}

	return adapters
}

// ValidatorProvider returns a WorkflowValidatorProvider wrapping all validator-capable plugins.
// Returns nil when no plugins have declared the validators capability.
func (m *RPCPluginManager) ValidatorProvider(timeout time.Duration) ports.WorkflowValidatorProvider {
	adapters := m.validatorClients(timeout)
	if len(adapters) == 0 {
		return nil
	}
	return &compositeValidatorProvider{adapters: adapters}
}

// StepTypeProvider returns a StepTypeProvider wrapping all step-type-capable plugins.
// Returns nil when no plugins have declared the step_types capability.
func (m *RPCPluginManager) StepTypeProvider(logger ports.Logger) ports.StepTypeProvider {
	adapters := m.stepTypeClient(logger)
	if len(adapters) == 0 {
		return nil
	}
	return &compositeStepTypeProvider{adapters: adapters}
}

// SetHostVersion overrides the default host version used for plugin compatibility checks.
func (m *RPCPluginManager) SetHostVersion(v string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hostVersion = v
}

// SetEventBus injects an EventBus for event subscription wiring after plugin Init.
// Must be called before any Init() calls to enable event routing.
func (m *RPCPluginManager) SetEventBus(bus *EventBus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventBus = bus
}

// SetStreamManager injects a StreamManager for stream-based event delivery.
// Must be called before any Init() calls to enable stream routing.
func (m *RPCPluginManager) SetStreamManager(sm *StreamManager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.streamManager = sm
}

// manifestLookup returns a thread-safe function for looking up plugin manifests.
func (m *RPCPluginManager) manifestLookup() manifestLookupFn {
	return func(name string) (*pluginmodel.PluginInfo, bool) {
		m.mu.RLock()
		defer m.mu.RUnlock()
		info, ok := m.plugins[name]
		return info, ok
	}
}

// startBrokerHostService serves the configured event and operation callbacks on
// the plugin's existing broker. Each callback remains independently optional.
func (m *RPCPluginManager) startBrokerHostService(caller string, conn *pluginConnection) {
	if conn == nil || conn.broker == nil {
		return
	}

	m.mu.RLock()
	eventBus := m.eventBus
	delegator := m.operationDelegator
	agentEvaluator := m.agentEvaluator
	evaluationVerifier := m.evaluationVerifier
	evaluationAllowed := m.evaluationAllowed
	zapLog := m.zapLogger
	m.mu.RUnlock()
	if eventBus == nil && delegator == nil && agentEvaluator == nil {
		return
	}
	if zapLog == nil {
		zapLog = zap.NewNop()
	}
	logger := zapToPortsLogger{zapLog}
	var eventService *hostEventService
	if eventBus != nil {
		eventService = newHostEventService(eventBus, m.manifestLookup(), logger)
	}
	var operationService *hostOperationService
	if delegator != nil {
		operationService = newHostOperationService(caller, delegator, logger)
	}
	var agentService pluginv1.HostAgentServiceServer
	if delegator != nil || (agentEvaluator != nil && evaluationVerifier != nil && evaluationAllowed != nil) {
		agentService = &dynamicHostAgentService{caller: caller, manager: m}
	}

	go conn.broker.AcceptAndServe(sdk.HostEventServiceID, func(opts []grpc.ServerOption) *grpc.Server {
		s := grpc.NewServer(opts...)
		if eventService != nil {
			pluginv1.RegisterHostEventServiceServer(s, eventService)
		}
		if operationService != nil {
			pluginv1.RegisterHostOperationServiceServer(s, operationService)
		}
		if agentService != nil {
			pluginv1.RegisterHostAgentServiceServer(s, agentService)
		}
		return s
	})
}

// wireEventSubscriptions registers the plugin's event subscriptions if the manifest declares the events capability.
func (m *RPCPluginManager) wireEventSubscriptions(pluginName string, conn *pluginConnection, info *pluginmodel.PluginInfo) {
	if m.eventBus == nil || conn.event == nil || info.Manifest == nil {
		return
	}

	if !slices.Contains(info.Manifest.Capabilities, pluginmodel.CapabilityEvents) {
		return
	}

	unaryAdapter := newGRPCEventAdapter(conn.event, pluginName)
	var deliverer EventDeliverer = unaryAdapter
	if m.streamManager != nil {
		deliverer = m.streamManager.GetDeliverer(pluginName, unaryAdapter)
	}
	m.eventBus.Subscribe(pluginName, info.Manifest.Events.Subscribe, deliverer)
}

// SetStateStore injects a JSONPluginStateStore for launch-time checksum verification.
// Must be called before any Init() calls to enable checksum enforcement.
func (m *RPCPluginManager) SetStateStore(store *JSONPluginStateStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateStore = store
}

// SetZapLogger injects a zap.Logger used for the hclog adapter and stdout/stderr capture.
// When not set, startPluginProcess falls back to zap.NewNop().
func (m *RPCPluginManager) SetZapLogger(zapLogger *zap.Logger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zapLogger = zapLogger
}

// verifyChecksum selects the expected digest for the discovered executable and
// passes verified bytes to go-plugin for its second check at process startup.
func (m *RPCPluginManager) verifyChecksum(pluginName, binaryPath string) ([]byte, error) {
	m.mu.RLock()
	store := m.stateStore
	m.mu.RUnlock()
	if store == nil {
		return nil, nil
	}

	// Install records use the distribution directory name. Older verify records
	// can be keyed by the manifest name, which can differ from the directory.
	installation := filepath.Base(filepath.Dir(binaryPath))
	expected, exists, err := store.GetInstallationChecksum(installation, binaryPath)
	if err == nil && !exists && installation != pluginName {
		expected, exists, err = store.GetInstallationChecksum(pluginName, binaryPath)
	}
	if errors.Is(err, ErrInstallationChecksumMissing) {
		return nil, domainerrors.NewStructuredError(
			domainerrors.ErrorCodeExecutionPluginChecksumMismatch,
			fmt.Sprintf("plugin %q has no checksum recorded for this installation", pluginName),
			map[string]any{"plugin": pluginName}, ErrInstallationChecksumMissing,
		)
	}
	if err != nil {
		return nil, WrapRPCManagerError("init", pluginName, fmt.Errorf("resolve installation checksum: %w", err))
	}
	if !exists {
		return nil, nil
	}

	actual, err := fileSHA256(binaryPath)
	if err != nil {
		return nil, WrapRPCManagerError("init", pluginName, fmt.Errorf("read plugin binary for checksum: %w", err))
	}
	if actual != expected {
		return nil, domainerrors.NewStructuredError(
			domainerrors.ErrorCodeExecutionPluginChecksumMismatch,
			fmt.Sprintf("plugin %q binary checksum mismatch", pluginName),
			map[string]any{"plugin": pluginName}, nil,
		)
	}
	decoded, err := hex.DecodeString(expected)
	if err != nil {
		return nil, WrapRPCManagerError("init", pluginName, fmt.Errorf("decode installation checksum: %w", err))
	}
	return decoded, nil
}

// zapToPortsLogger bridges *zap.Logger to ports.Logger for use in hostEventService.
type zapToPortsLogger struct {
	logger *zap.Logger
}

func (z zapToPortsLogger) Debug(msg string, fields ...any) { z.logger.Sugar().Debugw(msg, fields...) }

func (z zapToPortsLogger) Info(msg string, fields ...any) { z.logger.Sugar().Infow(msg, fields...) }

func (z zapToPortsLogger) Warn(msg string, fields ...any) { z.logger.Sugar().Warnw(msg, fields...) }

func (z zapToPortsLogger) Error(msg string, fields ...any) { z.logger.Sugar().Errorw(msg, fields...) }

func (z zapToPortsLogger) WithContext(ctx map[string]any) ports.Logger {
	fields := make([]zap.Field, 0, len(ctx))
	for k, v := range ctx {
		fields = append(fields, zap.Any(k, v))
	}
	return zapToPortsLogger{logger: z.logger.With(fields...)}
}

var _ ports.Logger = zapToPortsLogger{}

// splitOperationName splits "pluginName.opName" into (pluginName, opName).
// Returns ("", name) if no prefix is found.
func splitOperationName(name string) (pluginName, opName string) {
	before, after, found := strings.Cut(name, ".")
	if !found {
		return "", name
	}
	return before, after
}

// compile-time checks that RPCPluginManager implements PluginManager and OperationProvider
var (
	_ ports.PluginManager         = (*RPCPluginManager)(nil)
	_ ports.OperationProvider     = (*RPCPluginManager)(nil)
	_ ports.PluginOperationLookup = (*RPCPluginManager)(nil)
)
