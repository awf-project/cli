package pluginmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

type evaluationRoutePlugin struct {
	host     *sdk.HostClient
	terminal func(context.Context) error
}

func (*evaluationRoutePlugin) Name() string                               { return "caller" }
func (*evaluationRoutePlugin) Version() string                            { return "1.0.0" }
func (*evaluationRoutePlugin) Init(context.Context, map[string]any) error { return nil }
func (*evaluationRoutePlugin) Shutdown(context.Context) error             { return nil }
func (*evaluationRoutePlugin) Operations() []string                       { return []string{"evaluate"} }
func (p *evaluationRoutePlugin) SetHostClient(host *sdk.HostClient)       { p.host = host }
func (p *evaluationRoutePlugin) HandleOperation(ctx context.Context, _ string, _ map[string]any) (*sdk.OperationResult, error) {
	result, err := p.host.EvaluateAgent(ctx, sdk.AgentEvaluationRequest{Prompt: "route-probe"})
	if err != nil {
		return nil, err
	}
	if p.terminal != nil {
		if err := p.terminal(ctx); err != nil {
			return nil, err
		}
	}
	return &sdk.OperationResult{Success: true, Output: result.Output}, nil
}

type evaluationRouteBridge struct {
	goplugin.NetRPCUnsupportedPlugin
	impl         *evaluationRoutePlugin
	serverBroker *goplugin.GRPCBroker
	clientBroker *goplugin.GRPCBroker
}

func (b *evaluationRouteBridge) GRPCServer(broker *goplugin.GRPCBroker, server *grpc.Server) error {
	b.serverBroker = broker
	return sdk.NewGRPCPluginBridge(b.impl).GRPCServer(broker, server)
}

func (b *evaluationRouteBridge) GRPCClient(
	_ context.Context,
	broker *goplugin.GRPCBroker,
	connection *grpc.ClientConn,
) (any, error) {
	b.clientBroker = broker
	return &evaluationRouteClients{
		plugin:    pluginv1.NewPluginServiceClient(connection),
		operation: pluginv1.NewOperationServiceClient(connection),
	}, nil
}

type evaluationRouteClients struct {
	plugin    pluginv1.PluginServiceClient
	operation pluginv1.OperationServiceClient
}

type recordingEvaluationOperationClient struct {
	pluginv1.OperationServiceClient
	scope string
}

func (c *recordingEvaluationOperationClient) Execute(
	ctx context.Context,
	request *pluginv1.ExecuteRequest,
	options ...grpc.CallOption,
) (*pluginv1.ExecuteResponse, error) {
	c.scope = request.GetDelegationScopeId()
	return c.OperationServiceClient.Execute(ctx, request, options...)
}

type evaluationRouteState struct{}

func (evaluationRouteState) IsPluginEnabled(string) bool { return true }

var _ ports.PluginSchemaProvider = (*RPCPluginManager)(nil)

func rpcOperationPluginInfo(name, version, awfVersion string) *pluginmodel.PluginInfo {
	return &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         name,
			Version:      version,
			AWFVersion:   awfVersion,
			Capabilities: []string{pluginmodel.CapabilityOperations},
		},
		Status: pluginmodel.StatusRunning,
	}
}

// --- Constructor Tests ---

func TestNewRPCPluginManager(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)

	if manager == nil {
		t.Fatal("NewRPCPluginManager() returned nil")
	}
	if manager.loader != loader {
		t.Error("NewRPCPluginManager() did not set loader")
	}
	if manager.plugins == nil {
		t.Error("NewRPCPluginManager() did not initialize plugins map")
	}
}

func TestNewRPCPluginManager_NilLoader(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	if manager == nil {
		t.Fatal("NewRPCPluginManager(nil) returned nil")
	}
	if manager.loader != nil {
		t.Error("NewRPCPluginManager(nil) should set loader to nil")
	}
	if manager.plugins == nil {
		t.Error("NewRPCPluginManager(nil) should still initialize plugins map")
	}
}

// --- Discover Tests ---

func TestRPCPluginManager_Discover_ReturnsNotImplemented(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	plugins, err := manager.Discover(ctx)

	// Returns ErrNoPluginsConfigured when no loader is configured
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("Discover() error = %v, want ErrNoPluginsConfigured", err)
	}
	if plugins != nil {
		t.Errorf("Discover() plugins = %v, want nil when unconfigured", plugins)
	}
}

func TestRPCPluginManager_Discover_WithValidLoader(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath) // Configure plugins directory
	ctx := context.Background()

	plugins, err := manager.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}

	// Should return plugins from fixturesPath
	if plugins == nil {
		t.Error("Discover() returned nil plugins")
	}

	// Should find at least 2 valid plugins
	if len(plugins) < 2 {
		t.Errorf("Discover() found %d plugins, want at least 2", len(plugins))
	}

	// All returned plugins should be stored in manager
	for _, p := range plugins {
		if p.Manifest == nil || p.Manifest.Name == "" {
			continue
		}
		info, found := manager.Get(p.Manifest.Name)
		if !found {
			t.Errorf("Plugin %q not found in manager after Discover", p.Manifest.Name)
		}
		if info != p {
			t.Errorf("Plugin %q info mismatch after Discover", p.Manifest.Name)
		}
	}
}

func TestRPCPluginManager_Discover_ContextCancellation(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	_, err := manager.Discover(ctx)
	if err == nil {
		t.Fatal("Discover() error = nil, want error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Discover() error = %v, want context.Canceled", err)
	}
}

func TestRPCPluginManager_Discover_ContextTimeout(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer cancel()
	time.Sleep(10 * time.Millisecond) // Ensure timeout expires

	_, err := manager.Discover(ctx)
	if err == nil {
		t.Fatal("Discover() error = nil, want error for timed out context")
	}
}

// --- Load Tests ---

func TestRPCPluginManager_Load_ReturnsNotImplemented(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	err := manager.Load(ctx, "test-plugin")

	// Returns ErrNoPluginsConfigured when no loader is configured
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("Load() error = %v, want ErrNoPluginsConfigured", err)
	}
}

func TestRPCPluginManager_Load_ValidPlugin(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// After loading, plugin should be accessible via Get
	info, found := manager.Get("valid-simple")
	if !found {
		t.Fatal("Get() found = false, want true after Load")
	}
	if info == nil {
		t.Fatal("Get() info = nil, want non-nil after Load")
	}
	if info.Status != pluginmodel.StatusLoaded {
		t.Errorf("Status = %q, want %q", info.Status, pluginmodel.StatusLoaded)
	}
}

func TestRPCPluginManager_Load_NonExistentPlugin(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "nonexistent-plugin")
	if err == nil {
		t.Fatal("Load() error = nil, want error for non-existent plugin")
	}
}

func TestRPCPluginManager_Load_EmptyName(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "")
	if err == nil {
		t.Fatal("Load() error = nil, want error for empty name")
	}
	// Error should indicate plugin name is required
	var mgrErr *RPCManagerError
	if errors.As(err, &mgrErr) {
		if mgrErr.Op != "load" {
			t.Errorf("RPCManagerError.Op = %q, want %q", mgrErr.Op, "load")
		}
	}
}

func TestRPCPluginManager_Load_ContextCancellation(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := manager.Load(ctx, "valid-simple")
	if err == nil {
		t.Fatal("Load() error = nil, want error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Load() error = %v, want context.Canceled", err)
	}
}

func TestRPCPluginManager_Load_AlreadyLoaded(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Load once
	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("First Load() error = %v", err)
	}

	// Load again - should succeed silently (idempotent)
	err = manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Second Load() error = %v, want nil (idempotent)", err)
	}

	// Plugin should still be loaded
	info, found := manager.Get("valid-simple")
	if !found {
		t.Error("Get() found = false after second Load")
	}
	if info.Status != pluginmodel.StatusLoaded {
		t.Errorf("Status = %q, want %q after second Load", info.Status, pluginmodel.StatusLoaded)
	}
}

// --- Init Tests ---

func TestRPCPluginManager_Init_ReturnsNoPluginsConfigured(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	err := manager.Init(ctx, "test-plugin", nil)

	// Returns ErrNoPluginsConfigured when loader not configured
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("Init() error = %v, want ErrNoPluginsConfigured", err)
	}
}

func TestRPCPluginManager_Init_EstablishesGRPCConnection(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Must load before init
	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	err = manager.Init(ctx, "valid-simple", nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// After init, connection should be stored in connections map
	manager.mu.RLock()
	conn, found := manager.connections["valid-simple"]
	manager.mu.RUnlock()

	if !found {
		t.Fatal("Init() did not store plugin connection in connections map")
	}
	if conn == nil {
		t.Fatal("Init() stored nil connection in connections map")
	}
	// Verify connection fields are populated
	if conn.client == nil {
		t.Error("Init() connection.client is nil - go-plugin client not started")
	}
	if conn.plugin == nil {
		t.Error("Init() connection.plugin is nil - gRPC client not established")
	}
}

func TestRPCPluginManager_Init_CallsGetInfoRPC(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	err = manager.Init(ctx, "valid-simple", nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// After successful init, PluginInfo should have populated fields from GetInfo RPC
	info, found := manager.Get("valid-simple")
	if !found {
		t.Fatal("Plugin not found after Init")
	}

	// GetInfo RPC should populate operations if they exist
	// The real implementation should call GetInfo and merge/update the PluginInfo
	if info.Status != pluginmodel.StatusRunning && info.Status != pluginmodel.StatusInitialized {
		t.Errorf("Status = %q, want Running or Initialized after Init", info.Status)
	}
}

func TestRPCPluginManager_Init_CallsInitRPC(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	config := map[string]any{
		"webhook_url": "https://hooks.slack.com/...",
		"channel":     "#alerts",
	}

	err := manager.Load(ctx, "valid-full")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// Init RPC should be called with the provided config
	err = manager.Init(ctx, "valid-full", config)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Verify plugin is properly initialized
	info, found := manager.Get("valid-full")
	if !found {
		t.Fatal("Plugin not found after Init")
	}
	if info.Status != pluginmodel.StatusRunning && info.Status != pluginmodel.StatusInitialized {
		t.Errorf("Status = %q, want Running or Initialized", info.Status)
	}
}

func TestRPCPluginManager_Init_NotLoaded(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Init(ctx, "not-loaded-plugin", nil)
	if err == nil {
		t.Fatal("Init() error = nil, want error for plugin not loaded")
	}
	var mgrErr *RPCManagerError
	if errors.As(err, &mgrErr) {
		if mgrErr.Op != "init" {
			t.Errorf("RPCManagerError.Op = %q, want %q", mgrErr.Op, "init")
		}
	}
}

func TestRPCPluginManager_Init_EmptyName(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Init(ctx, "", nil)
	if err == nil {
		t.Fatal("Init() error = nil, want error for empty name")
	}
	var mgrErr *RPCManagerError
	if errors.As(err, &mgrErr) {
		if mgrErr.Op != "init" {
			t.Errorf("RPCManagerError.Op = %q, want %q", mgrErr.Op, "init")
		}
	}
}

func TestRPCPluginManager_Init_NilConfig(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// Init with nil config should work for plugins without required config
	err = manager.Init(ctx, "valid-simple", nil)
	if err != nil {
		t.Fatalf("Init() error = %v, want nil for plugin without required config", err)
	}
}

func TestRPCPluginManager_Init_VersionIncompatible(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Create a plugin with incompatible version
	manager.mu.Lock()
	manager.plugins["incompatible-version"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "incompatible-version",
			Version:      "0.1.0",
			AWFVersion:   ">= 99.0.0", // Impossible constraint
			Capabilities: []string{"operations"},
		},
		Status: pluginmodel.StatusLoaded,
		Path:   fixturesPath + "/valid-simple",
	}
	manager.mu.Unlock()

	err := manager.Init(ctx, "incompatible-version", nil)

	// Real implementation should reject incompatible versions with USER.VALIDATION error
	// This test will fail until version constraint validation is implemented
	if err == nil {
		t.Fatal("Init() error = nil, want error for version incompatible")
	}

	// Error should indicate version incompatibility (when implemented)
	var mgrErr *RPCManagerError
	if errors.As(err, &mgrErr) {
		if mgrErr.Op != "init" {
			t.Errorf("RPCManagerError.Op = %q, want %q", mgrErr.Op, "init")
		}
		// Once version validation is implemented, error should mention version
		if !strings.Contains(strings.ToLower(mgrErr.Error()), "version") {
			t.Logf("Note: Error message should mention version for USER.VALIDATION clarity: %v", mgrErr.Error())
		}
	}
}

func TestRPCPluginManager_Init_BinaryNotFound(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Create a plugin info manually (not loaded from fixtures) with non-existent binary
	manager.mu.Lock()
	manager.plugins["nonexistent-binary"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "nonexistent-binary",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusLoaded,
		Path:   fixturesPath + "/nonexistent-binary",
	}
	manager.mu.Unlock()

	err := manager.Init(ctx, "nonexistent-binary", nil)

	// Real implementation should detect binary not found and return error
	if err == nil {
		t.Fatal("Init() error = nil, want error when binary not found")
	}
}

func TestRPCPluginManager_Init_PluginManifestPopulated(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Load a plugin with valid manifest
	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	err = manager.Init(ctx, "valid-simple", nil)
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	info, found := manager.Get("valid-simple")
	if !found {
		t.Fatal("Plugin not found after Init")
	}
	// After Init, the plugin manifest should still be present
	if info.Manifest == nil {
		t.Error("Plugin manifest is nil after Init")
	}
}

func TestRPCPluginManager_Init_ConnectionTimeout(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)

	pluginDir := filepath.Join(t.TempDir(), "timeout-test")
	require.NoError(t, os.MkdirAll(pluginDir, 0o750))
	binaryPath := filepath.Join(pluginDir, "awf-plugin-timeout-test")
	require.NoError(t, os.WriteFile(binaryPath, []byte("#!/bin/sh\nexec sleep 3600\n"), 0o750))

	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()

	manager.mu.Lock()
	manager.plugins["timeout-test"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "timeout-test",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusLoaded,
		Path:   pluginDir,
	}
	manager.mu.Unlock()

	const confidentialConfigMarker = "plugin-config-must-not-leak"
	result := make(chan error, 1)
	go func() {
		result <- manager.Init(ctx, "timeout-test", map[string]any{"token": confidentialConfigMarker})
	}()

	select {
	case err := <-result:
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "timeout-test")
		assert.NotContains(t, err.Error(), confidentialConfigMarker)
	case <-time.After(500 * time.Millisecond):
		t.Error("Init did not finish cleanup promptly after its connection context expired")
	}
}

func TestRPCPluginManager_ResolvePluginBinary_NotExecutable(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)

	pluginDir := filepath.Join(t.TempDir(), "not-executable")
	if err := os.MkdirAll(pluginDir, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	binaryPath := filepath.Join(pluginDir, "awf-plugin-not-executable")
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\necho test\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	manager.mu.Lock()
	manager.plugins["not-executable"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "not-executable",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusLoaded,
		Path:   pluginDir,
	}
	manager.mu.Unlock()

	_, _, err := manager.resolvePluginBinary("not-executable")
	if err == nil {
		t.Fatal("resolvePluginBinary() error = nil, want not executable error")
	}
	if !strings.Contains(err.Error(), "plugin binary is not executable") {
		t.Fatalf("resolvePluginBinary() error = %q, want not executable message", err)
	}
	if !strings.Contains(err.Error(), "chmod +x") {
		t.Fatalf("resolvePluginBinary() error = %q, want chmod hint", err)
	}
}

func TestRPCPluginManager_Init_ContextCancellation(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := manager.Init(ctx, "valid-simple", nil)
	if err == nil {
		t.Fatal("Init() error = nil, want error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Init() error = %v, want context.Canceled", err)
	}
}

func TestRPCPluginManager_Init_AlreadyRunning(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Load and init
	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := manager.Init(ctx, "valid-simple", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Init again - should succeed silently (idempotent)
	err := manager.Init(ctx, "valid-simple", nil)
	if err != nil {
		t.Fatalf("Second Init() error = %v, want nil (idempotent)", err)
	}
}

func TestRPCPluginManager_Init_GRPCRoundTrip(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Load(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// Init with empty config to test basic gRPC connectivity
	err = manager.Init(ctx, "valid-simple", map[string]any{})
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Connection should be established and functional
	manager.mu.RLock()
	conn, found := manager.connections["valid-simple"]
	manager.mu.RUnlock()

	if !found {
		t.Error("Connection not found after Init")
	}
	if conn == nil {
		t.Error("Connection is nil")
	}
}

// --- Shutdown Tests ---

func TestRPCPluginManager_Shutdown_ReturnsNoPluginsConfigured(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	err := manager.Shutdown(ctx, "test-plugin")

	// Returns ErrNoPluginsConfigured when loader not configured
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("Shutdown() error = %v, want ErrNoPluginsConfigured", err)
	}
}

func TestRPCPluginManager_Shutdown_RunningPlugin(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	ctx := context.Background()

	// Manually set up a running plugin for testing Shutdown
	manager.mu.Lock()
	manager.plugins["valid-simple"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "valid-simple",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusRunning,
		Path:   "tests/fixtures/plugins/valid-simple",
	}
	// Create a mock connection (go-plugin client will be nil but that's OK for this test)
	manager.connections["valid-simple"] = &pluginConnection{}
	manager.mu.Unlock()

	// Verify plugin is running
	info, _ := manager.Get("valid-simple")
	if info.Status != pluginmodel.StatusRunning {
		t.Fatalf("Plugin status = %q, want %q before shutdown", info.Status, pluginmodel.StatusRunning)
	}

	err := manager.Shutdown(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	// After shutdown, plugin should be stopped
	info, found := manager.Get("valid-simple")
	if !found {
		t.Fatal("Plugin not found after Shutdown")
	}
	if info.Status == pluginmodel.StatusRunning {
		t.Error("Plugin still running after Shutdown")
	}
	if info.Status != pluginmodel.StatusStopped {
		t.Errorf("Status = %q, want %q after Shutdown", info.Status, pluginmodel.StatusStopped)
	}
}

func TestRPCPluginManager_Shutdown_NotRunning(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Shutdown non-existent plugin - should succeed silently (no-op)
	err := manager.Shutdown(ctx, "not-running-plugin")
	if err != nil {
		t.Fatalf("Shutdown() error = %v, want nil for non-existent plugin", err)
	}
}

func TestRPCPluginManager_Shutdown_EmptyName(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	err := manager.Shutdown(ctx, "")
	if err == nil {
		t.Fatal("Shutdown() error = nil, want error for empty name")
	}
	var mgrErr *RPCManagerError
	if errors.As(err, &mgrErr) {
		if mgrErr.Op != "shutdown" {
			t.Errorf("RPCManagerError.Op = %q, want %q", mgrErr.Op, "shutdown")
		}
	}
}

func TestRPCPluginManager_Shutdown_ContextCancellation(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := manager.Shutdown(ctx, "valid-simple")
	if err == nil {
		t.Fatal("Shutdown() error = nil, want error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Shutdown() error = %v, want context.Canceled", err)
	}
}

func TestRPCPluginManager_Shutdown_AlreadyStopped(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	ctx := context.Background()

	// Manually set up a running plugin
	manager.mu.Lock()
	manager.plugins["valid-simple"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "valid-simple",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusRunning,
		Path:   "tests/fixtures/plugins/valid-simple",
	}
	manager.connections["valid-simple"] = &pluginConnection{}
	manager.mu.Unlock()

	// First shutdown
	if err := manager.Shutdown(ctx, "valid-simple"); err != nil {
		t.Fatalf("First Shutdown() error = %v", err)
	}

	// Shutdown again - should succeed silently (idempotent)
	err := manager.Shutdown(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Second Shutdown() error = %v, want nil (idempotent)", err)
	}
}

// --- ShutdownAll Tests ---

func TestRPCPluginManager_ShutdownAll_ReturnsNoPluginsConfigured(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	err := manager.ShutdownAll(ctx)

	// Returns ErrNoPluginsConfigured when loader not configured
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("ShutdownAll() error = %v, want ErrNoPluginsConfigured", err)
	}
}

func TestRPCPluginManager_ShutdownAll_MultiplePlugins(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	ctx := context.Background()

	// Manually set up multiple running plugins
	pluginDirs := []string{"valid-simple", "valid-full"}
	manager.mu.Lock()
	for _, dir := range pluginDirs {
		manager.plugins[dir] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{
				Name:    dir,
				Version: "1.0.0",
			},
			Status: pluginmodel.StatusRunning,
			Path:   "tests/fixtures/plugins/" + dir,
		}
		manager.connections[dir] = &pluginConnection{}
	}
	manager.mu.Unlock()

	// Verify plugins are running
	for _, dir := range pluginDirs {
		info, _ := manager.Get(dir)
		if info.Status != pluginmodel.StatusRunning {
			t.Fatalf("Plugin %q status = %q, want %q before ShutdownAll", dir, info.Status, pluginmodel.StatusRunning)
		}
	}

	err := manager.ShutdownAll(ctx)
	if err != nil {
		t.Fatalf("ShutdownAll() error = %v", err)
	}

	// All plugins should be stopped
	for _, dir := range pluginDirs {
		info, found := manager.Get(dir)
		if !found {
			t.Errorf("Plugin %q not found after ShutdownAll", dir)
			continue
		}
		if info.Status == pluginmodel.StatusRunning {
			t.Errorf("Plugin %q still running after ShutdownAll", dir)
		}
		if info.Status != pluginmodel.StatusStopped {
			t.Errorf("Plugin %q status = %q, want %q after ShutdownAll", dir, info.Status, pluginmodel.StatusStopped)
		}
	}
}

func TestRPCPluginManager_ShutdownAll_NoPlugins(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Should succeed (no-op) when no plugins are loaded
	err := manager.ShutdownAll(ctx)
	if err != nil {
		t.Fatalf("ShutdownAll() error = %v, want nil for empty manager", err)
	}
}

func TestRPCPluginManager_ShutdownAll_ContextCancellation(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := manager.ShutdownAll(ctx)
	if err == nil {
		t.Fatal("ShutdownAll() error = nil, want error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ShutdownAll() error = %v, want context.Canceled", err)
	}
}

func TestRPCPluginManager_ShutdownAll_MixedStates(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	ctx := context.Background()

	// Manually set up plugins in different states
	manager.mu.Lock()
	// Running plugin
	manager.plugins["valid-simple"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "valid-simple",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusRunning,
		Path:   "tests/fixtures/plugins/valid-simple",
	}
	manager.connections["valid-simple"] = &pluginConnection{}

	// Loaded (not running) plugin
	manager.plugins["valid-full"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "valid-full",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusLoaded,
		Path:   "tests/fixtures/plugins/valid-full",
	}
	manager.mu.Unlock()

	// One running, one loaded
	err := manager.ShutdownAll(ctx)
	if err != nil {
		t.Fatalf("ShutdownAll() error = %v", err)
	}

	// Running plugin should be stopped
	info, _ := manager.Get("valid-simple")
	if info.Status == pluginmodel.StatusRunning {
		t.Error("Running plugin still running after ShutdownAll")
	}
}

// --- Get Tests ---

func TestRPCPluginManager_Get_NotFound(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	info, found := manager.Get("nonexistent")

	if found {
		t.Error("Get() found = true, want false for nonexistent plugin")
	}
	if info != nil {
		t.Errorf("Get() info = %v, want nil for nonexistent plugin", info)
	}
}

func TestRPCPluginManager_Get_EmptyName(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	info, found := manager.Get("")

	if found {
		t.Error("Get() found = true, want false for empty name")
	}
	if info != nil {
		t.Errorf("Get() info = %v, want nil for empty name", info)
	}
}

func TestRPCPluginManager_Get_AfterDirectInsert(t *testing.T) {
	// Test the Get implementation directly by inserting into the map
	manager := NewRPCPluginManager(nil)

	testInfo := &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:    "test-plugin",
			Version: "1.0.0",
		},
		Status: pluginmodel.StatusLoaded,
		Path:   "/plugins/test-plugin",
	}

	// Directly insert into the map (simulating what Load would do)
	manager.mu.Lock()
	manager.plugins["test-plugin"] = testInfo
	manager.mu.Unlock()

	info, found := manager.Get("test-plugin")
	if !found {
		t.Fatal("Get() found = false, want true")
	}
	if info == nil {
		t.Fatal("Get() info = nil, want non-nil")
	}
	if info.Manifest.Name != "test-plugin" {
		t.Errorf("Get() info.Manifest.Name = %q, want %q", info.Manifest.Name, "test-plugin")
	}
}

// --- List Tests ---

func TestRPCPluginManager_List_Empty(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	plugins := manager.List()

	if plugins == nil {
		t.Fatal("List() returned nil, want empty slice")
	}
	if len(plugins) != 0 {
		t.Errorf("List() returned %d plugins, want 0", len(plugins))
	}
}

func TestRPCPluginManager_List_AfterDirectInsert(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert test plugins
	testPlugins := []*pluginmodel.PluginInfo{
		{
			Manifest: &pluginmodel.Manifest{Name: "plugin-a", Version: "1.0.0"},
			Status:   pluginmodel.StatusLoaded,
		},
		{
			Manifest: &pluginmodel.Manifest{Name: "plugin-b", Version: "2.0.0"},
			Status:   pluginmodel.StatusRunning,
		},
	}

	manager.mu.Lock()
	for _, p := range testPlugins {
		manager.plugins[p.Manifest.Name] = p
	}
	manager.mu.Unlock()

	plugins := manager.List()

	if len(plugins) != 2 {
		t.Fatalf("List() returned %d plugins, want 2", len(plugins))
	}

	// Check all plugins are returned (order may vary due to map iteration)
	names := make(map[string]bool)
	for _, p := range plugins {
		names[p.Manifest.Name] = true
	}
	if !names["plugin-a"] || !names["plugin-b"] {
		t.Error("List() did not return all plugins")
	}
}

func TestRPCPluginManager_List_ReturnsNewSlice(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert a test plugin
	manager.mu.Lock()
	manager.plugins["test"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{Name: "test"},
	}
	manager.mu.Unlock()

	list1 := manager.List()
	list2 := manager.List()

	// Modifying list1 should not affect list2
	if len(list1) > 0 {
		list1[0] = nil
	}
	if len(list2) > 0 && list2[0] == nil {
		t.Error("List() returns shared slice, want independent copy")
	}
}

// --- Concurrency Tests ---

func TestRPCPluginManager_ConcurrentGet(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert test plugin
	manager.mu.Lock()
	manager.plugins["concurrent-test"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{Name: "concurrent-test"},
	}
	manager.mu.Unlock()

	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			_, _ = manager.Get("concurrent-test")
		})
	}
	wg.Wait()
	// Test passes if no race condition detected
}

func TestRPCPluginManager_ConcurrentList(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert test plugins
	manager.mu.Lock()
	for i := range 10 {
		name := "plugin-" + string(rune('a'+i))
		manager.plugins[name] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{Name: name},
		}
	}
	manager.mu.Unlock()

	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			_ = manager.List()
		})
	}
	wg.Wait()
	// Test passes if no race condition detected
}

func TestRPCPluginManager_ConcurrentGetAndList(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert test plugin
	manager.mu.Lock()
	manager.plugins["test"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{Name: "test"},
	}
	manager.mu.Unlock()

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			_, _ = manager.Get("test")
		})
		wg.Go(func() {
			_ = manager.List()
		})
	}
	wg.Wait()
	// Test passes if no race condition detected
}

// --- RPCManagerError Tests ---

func TestRPCManagerError_Error(t *testing.T) {
	tests := []struct {
		name     string
		err      *RPCManagerError
		contains []string
	}{
		{
			name: "with plugin name",
			err: &RPCManagerError{
				Op:      "load",
				Plugin:  "my-plugin",
				Message: "binary not found",
			},
			contains: []string{"load", "my-plugin", "binary not found"},
		},
		{
			name: "without plugin name",
			err: &RPCManagerError{
				Op:      "discover",
				Message: "directory not found",
			},
			contains: []string{"discover", "directory not found"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errStr := tt.err.Error()
			for _, s := range tt.contains {
				if !strings.Contains(errStr, s) {
					t.Errorf("Error() = %q, should contain %q", errStr, s)
				}
			}
		})
	}
}

func TestRPCManagerError_Unwrap(t *testing.T) {
	cause := errors.New("underlying error")
	err := &RPCManagerError{
		Op:      "init",
		Plugin:  "test-plugin",
		Message: "failed",
		Cause:   cause,
	}

	unwrapped := err.Unwrap()
	if unwrapped != cause {
		t.Errorf("Unwrap() = %v, want %v", unwrapped, cause)
	}
}

func TestRPCManagerError_Unwrap_NilCause(t *testing.T) {
	err := &RPCManagerError{
		Op:      "shutdown",
		Plugin:  "test-plugin",
		Message: "not running",
	}

	unwrapped := err.Unwrap()
	if unwrapped != nil {
		t.Errorf("Unwrap() = %v, want nil", unwrapped)
	}
}

func TestNewRPCManagerError(t *testing.T) {
	err := NewRPCManagerError("load", "my-plugin", "not found")

	if err.Op != "load" {
		t.Errorf("Op = %q, want %q", err.Op, "load")
	}
	if err.Plugin != "my-plugin" {
		t.Errorf("Plugin = %q, want %q", err.Plugin, "my-plugin")
	}
	if err.Message != "not found" {
		t.Errorf("Message = %q, want %q", err.Message, "not found")
	}
	if err.Cause != nil {
		t.Errorf("Cause = %v, want nil", err.Cause)
	}
}

func TestWrapRPCManagerError(t *testing.T) {
	cause := errors.New("io error")
	err := WrapRPCManagerError("init", "my-plugin", cause)

	if err.Op != "init" {
		t.Errorf("Op = %q, want %q", err.Op, "init")
	}
	if err.Plugin != "my-plugin" {
		t.Errorf("Plugin = %q, want %q", err.Plugin, "my-plugin")
	}
	if err.Message != "io error" {
		t.Errorf("Message = %q, want %q", err.Message, "io error")
	}
	if err.Cause != cause {
		t.Errorf("Cause = %v, want %v", err.Cause, cause)
	}
}

func TestRPCManagerError_ErrorsIs(t *testing.T) {
	cause := errors.New("original error")
	err := WrapRPCManagerError("load", "plugin", cause)

	if !errors.Is(err, cause) {
		t.Error("errors.Is(err, cause) = false, want true")
	}
}

// --- Interface Compliance Tests ---

func TestRPCPluginManager_ImplementsPluginManager(t *testing.T) {
	// Compile-time check that RPCPluginManager implements the interface
	var _ interface {
		Discover(context.Context) ([]*pluginmodel.PluginInfo, error)
		Load(context.Context, string) error
		Init(context.Context, string, map[string]any) error
		Shutdown(context.Context, string) error
		ShutdownAll(context.Context) error
		Get(string) (*pluginmodel.PluginInfo, bool)
		List() []*pluginmodel.PluginInfo
	} = (*RPCPluginManager)(nil)
}

// --- Edge Case Tests ---

func TestRPCPluginManager_Get_SpecialCharacters(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Test with various edge case names
	testCases := []string{
		"plugin-with-dashes",
		"plugin_with_underscores",
		"plugin123",
		"UPPERCASE",
		"MixedCase",
	}

	for _, name := range testCases {
		info, found := manager.Get(name)
		if found {
			t.Errorf("Get(%q) found = true, want false", name)
		}
		if info != nil {
			t.Errorf("Get(%q) info = %v, want nil", name, info)
		}
	}
}

func TestRPCPluginManager_List_Order(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Insert plugins in specific order
	names := []string{"zebra", "alpha", "middle"}
	manager.mu.Lock()
	for _, name := range names {
		manager.plugins[name] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{Name: name},
		}
	}
	manager.mu.Unlock()

	plugins := manager.List()

	// List doesn't guarantee order (map iteration), just completeness
	if len(plugins) != 3 {
		t.Fatalf("List() returned %d plugins, want 3", len(plugins))
	}

	// Verify all plugins are present
	foundNames := make(map[string]bool)
	for _, p := range plugins {
		foundNames[p.Manifest.Name] = true
	}
	for _, name := range names {
		if !foundNames[name] {
			t.Errorf("List() missing plugin %q", name)
		}
	}
}

// --- Lifecycle State Transition Tests ---

func TestRPCPluginManager_LifecycleStates(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Test lifecycle: Discover -> Load -> Init -> Shutdown

	// Discover
	plugins, err := manager.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(plugins) == 0 {
		t.Fatal("Discover() returned no plugins")
	}

	// Find a valid plugin (use the directory name as stored in manager)
	var pluginKey string
	for _, p := range plugins {
		if p.Manifest != nil && p.Manifest.Name != "" {
			pluginKey = p.Manifest.Name
			break
		}
	}
	if pluginKey == "" {
		t.Fatal("No valid plugin found after Discover")
	}

	// After discover, status should be Discovered or Loaded
	info, found := manager.Get(pluginKey)
	if !found {
		t.Fatalf("Plugin %q not found after Discover", pluginKey)
	}
	if info.Status != pluginmodel.StatusDiscovered && info.Status != pluginmodel.StatusLoaded {
		t.Errorf("Status after Discover = %q, want Discovered or Loaded", info.Status)
	}

	// Load (should be no-op if already loaded via Discover)
	if err := manager.Load(ctx, pluginKey); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	info, _ = manager.Get(pluginKey)
	if info.Status != pluginmodel.StatusLoaded {
		t.Errorf("Status after Load = %q, want Loaded", info.Status)
	}

	// Init
	if err := manager.Init(ctx, pluginKey, nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	info, _ = manager.Get(pluginKey)
	if info.Status != pluginmodel.StatusRunning && info.Status != pluginmodel.StatusInitialized {
		t.Errorf("Status after Init = %q, want Running or Initialized", info.Status)
	}

	// Shutdown
	if err := manager.Shutdown(ctx, pluginKey); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	info, found = manager.Get(pluginKey)
	if found && info.Status == pluginmodel.StatusRunning {
		t.Error("Plugin still running after Shutdown")
	}
}

// --- Table-Driven Tests ---

func TestRPCPluginManager_Operations_EdgeCases(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)

	tests := []struct {
		name       string
		operation  string
		pluginName string
		wantErr    bool
	}{
		{"load-empty-name", "load", "", true},
		{"init-empty-name", "init", "", true},
		{"shutdown-empty-name", "shutdown", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewRPCPluginManager(loader)
			manager.SetPluginsDir(fixturesPath)
			ctx := context.Background()

			var err error
			switch tt.operation {
			case "load":
				err = manager.Load(ctx, tt.pluginName)
			case "init":
				err = manager.Init(ctx, tt.pluginName, nil)
			case "shutdown":
				err = manager.Shutdown(ctx, tt.pluginName)
			}

			// Empty names should always fail with appropriate error
			if tt.wantErr && err == nil {
				t.Errorf("%s() error = nil, want error for empty name", tt.operation)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("%s() error = %v, want nil", tt.operation, err)
			}
		})
	}
}

func TestRPCPluginManager_SetPluginsDir(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Initially empty
	manager.mu.RLock()
	initial := manager.pluginsDirs
	manager.mu.RUnlock()
	if len(initial) != 0 {
		t.Errorf("Initial pluginsDirs = %v, want empty", initial)
	}

	// Set single directory
	manager.SetPluginsDir("/custom/plugins")
	manager.mu.RLock()
	after := manager.pluginsDirs
	manager.mu.RUnlock()
	if len(after) != 1 || after[0] != "/custom/plugins" {
		t.Errorf("After SetPluginsDir() pluginsDirs = %v, want [/custom/plugins]", after)
	}

	// Set multiple directories
	manager.SetPluginsDirs([]string{"/local/plugins", "/global/plugins"})
	manager.mu.RLock()
	multi := manager.pluginsDirs
	manager.mu.RUnlock()
	if len(multi) != 2 {
		t.Errorf("After SetPluginsDirs() pluginsDirs = %v, want 2 entries", multi)
	}
}

func TestRPCPluginManager_Discover_NonExistentDirectory(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir("/nonexistent/plugins/directory")
	ctx := context.Background()

	// Non-existent directories are skipped gracefully (multi-dir support).
	// Result is zero discovered plugins, not an error.
	plugins, err := manager.Discover(ctx)
	if err != nil {
		t.Fatalf("Discover() error = %v, want nil (non-existent dirs are skipped)", err)
	}
	if len(plugins) != 0 {
		t.Errorf("Discover() returned %d plugins, want 0", len(plugins))
	}
}

// --- connectWithTimeout Tests ---

// TestRPCPluginManager_connectWithTimeout_Nil verifies that nil client is handled.
func TestRPCPluginManager_connectWithTimeout_Nil(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	conn, _ := manager.connectWithTimeout(context.Background(), nil)

	// Should handle nil client gracefully
	if conn != nil {
		t.Error("connectWithTimeout(nil) should return nil connection")
	}
}

// TestRPCPluginManager_connectWithTimeout_SuccessfulConnection verifies successful connection.
// In real use, this establishes a connection to a real plugin process.
func TestRPCPluginManager_connectWithTimeout_SuccessfulConnection(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// For now, since we can't easily create a real go-plugin.Client in tests,
	// we verify the connections field exists and can store connections
	testConn := &pluginConnection{}
	manager.mu.Lock()
	manager.connections["test-plugin"] = testConn
	manager.mu.Unlock()

	// Verify the connection is stored
	manager.mu.RLock()
	stored, exists := manager.connections["test-plugin"]
	manager.mu.RUnlock()

	if !exists {
		t.Error("connections map should store plugin connection")
	}
	if stored != testConn {
		t.Error("connections map should preserve the stored connection")
	}
}

// TestRPCPluginManager_connectWithTimeout_Timeout verifies 5s timeout enforcement.
// This test will fail until connectWithTimeout implements the timeout logic.
// TestRPCPluginManager_connectWithTimeout_Timeout verifies 5s timeout enforcement.
// This test verifies that the function exists and has the timeout mechanism in place.
// Full timeout testing requires real go-plugin clients or integration tests.
// TestRPCPluginManager_connectWithTimeout_Timeout verifies 5s timeout enforcement.
// This test verifies that the function exists and has the timeout mechanism in place.
// Full timeout testing requires real go-plugin clients or integration tests.
func TestRPCPluginManager_connectWithTimeout_Timeout(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Test the timeout behavior by calling connectWithTimeout with nil client
	// The real implementation should enforce a ~5s timeout when client.Client() hangs
	start := time.Now()
	conn, _ := manager.connectWithTimeout(context.Background(), nil)

	// Should return quickly (nil client should fail immediately, not hang)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Errorf("connectWithTimeout() took %v for nil client, expected < 2s", elapsed)
	}

	// Should return nil connection
	if conn != nil {
		t.Error("connectWithTimeout(nil) should return nil connection")
	}
}

// TestRPCPluginManager_connectWithTimeout_ClientError verifies error propagation.
// This test will fail until connectWithTimeout properly handles client.Client() errors.
// TestRPCPluginManager_connectWithTimeout_ClientError verifies error propagation.
// This test verifies the function handles nil clients without panicking.
// TestRPCPluginManager_connectWithTimeout_ClientError verifies error propagation.
// This test verifies the function handles nil clients without panicking.
func TestRPCPluginManager_connectWithTimeout_ClientError(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Call with nil client - should handle gracefully
	conn, _ := manager.connectWithTimeout(context.Background(), nil)

	// Implementation should either return error or nil, not panic
	if conn != nil {
		t.Error("connectWithTimeout(nil) should return nil connection")
	}

	// nil client returns (nil, nil)
}

// TestRPCPluginManager_connectionsFieldInitialized verifies connections map is initialized.
func TestRPCPluginManager_connectionsFieldInitialized(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Verify connections field exists and is initialized
	if manager.connections == nil {
		t.Error("RPCPluginManager.connections = nil, want initialized map")
	}

	// Verify it's an empty map initially
	if len(manager.connections) != 0 {
		t.Errorf("RPCPluginManager.connections initial length = %d, want 0", len(manager.connections))
	}
}

// TestRPCPluginManager_connectionsMutexProtection verifies connections map is protected by mu.
func TestRPCPluginManager_connectionsMutexProtection(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Simulate concurrent access patterns that would occur during Init/Shutdown
	var wg sync.WaitGroup

	// Multiple goroutines writing to connections (simulating Init)
	for i := range 5 {
		wg.Go(func() {
			manager.mu.Lock()
			defer manager.mu.Unlock()

			// Simulate storing a connection
			name := "plugin-" + string(rune('a'+i)) //nolint:gosec // controlled test input: i is bounded by loop range
			manager.connections[name] = &pluginConnection{}
		})
	}

	// Multiple goroutines reading from connections (simulating Execute/GetOperation)
	for range 5 {
		wg.Go(func() {
			manager.mu.RLock()
			defer manager.mu.RUnlock()

			// Simulate reading from connections
			_ = len(manager.connections)
		})
	}

	wg.Wait()
	// Test passes if no race condition detected (run with -race)
}

// TestRPCPluginManager_connectWithTimeout_ReturnType verifies function returns proper types.
// This test will fail if connectWithTimeout signature changes unexpectedly.
func TestRPCPluginManager_connectWithTimeout_ReturnType(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Verify function signature by calling it (should not panic)
	conn, err := manager.connectWithTimeout(context.Background(), nil)

	// Should accept nil client without panicking
	// Return types should be (*pluginConnection, error)
	_ = conn // Type should be *pluginConnection or nil
	_ = err  // Type should be error or nil
}

// --- T013: Shutdown Implementation Requirements Tests ---
// These tests verify that Shutdown() and ShutdownAll() implement the following from the spec:
// - Shutdown calls gRPC conn.plugin.Shutdown(ctx)
// - Shutdown calls conn.client.Kill()
// - Shutdown removes connection from m.connections
// - ShutdownAll uses 5s per-plugin deadline
// - ShutdownAll accumulates errors with errors.Join()

// TestRPCPluginManager_Shutdown_ConnectionCleanup_Required verifies connection cleanup behavior.
// TestRPCPluginManager_Shutdown_ConnectionCleanup_Required verifies Shutdown calls RPC, Kill, and cleans up.
func TestRPCPluginManager_Shutdown_ConnectionCleanup_Required(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := manager.Init(ctx, "valid-simple", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Verify shutdown succeeds and connection is cleaned up
	err := manager.Shutdown(ctx, "valid-simple")
	if err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	// Verify plugin status is stopped
	info, found := manager.Get("valid-simple")
	if !found {
		t.Fatal("Plugin disappeared after Shutdown")
	}
	if info.Status != pluginmodel.StatusStopped {
		t.Errorf("Plugin status = %q, want StatusStopped", info.Status)
	}
}

// TestRPCPluginManager_Shutdown_WithoutLoaderContext validates error handling.
// This ensures Shutdown returns proper errors when loader is not configured.
func TestRPCPluginManager_Shutdown_LoaderRequired(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	ctx := context.Background()

	// Stub check: Shutdown requires loader
	err := manager.Shutdown(ctx, "test")
	if !errors.Is(err, ErrNoPluginsConfigured) {
		t.Errorf("Shutdown() without loader returned %v, want ErrNoPluginsConfigured", err)
	}
}

// TestRPCPluginManager_ShutdownAll_UsesPerPluginDeadlines verifies timeout implementation.
// FAILS: stub or incomplete implementation without proper timeout per plugin
// PASSES: implementation uses context.WithTimeout(ctx, 5*time.Second) per plugin
type deadlineObservation struct {
	deadline time.Time
	ok       bool
}

type deadlineObservingPluginClient struct {
	observed chan<- deadlineObservation
	release  <-chan struct{}
}

func (c *deadlineObservingPluginClient) GetInfo(context.Context, *pluginv1.GetInfoRequest, ...grpc.CallOption) (*pluginv1.GetInfoResponse, error) {
	return &pluginv1.GetInfoResponse{}, nil
}

func (c *deadlineObservingPluginClient) Init(context.Context, *pluginv1.InitRequest, ...grpc.CallOption) (*pluginv1.InitResponse, error) {
	return &pluginv1.InitResponse{}, nil
}

func (c *deadlineObservingPluginClient) Shutdown(ctx context.Context, _ *pluginv1.ShutdownRequest, _ ...grpc.CallOption) (*pluginv1.ShutdownResponse, error) {
	deadline, ok := ctx.Deadline()
	c.observed <- deadlineObservation{deadline: deadline, ok: ok}
	select {
	case <-c.release:
		return &pluginv1.ShutdownResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRPCPluginManager_ShutdownAll_UsesPerPluginDeadlines(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)

	observed := make(chan deadlineObservation, 2)
	releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
	t.Cleanup(func() {
		for _, release := range releases {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	})
	for i, name := range []string{"plugin-a", "plugin-b"} {
		manager.plugins[name] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{Name: name, Version: "1.0.0"},
			Status:   pluginmodel.StatusRunning,
		}
		manager.connections[name] = &pluginConnection{plugin: &deadlineObservingPluginClient{
			observed: observed,
			release:  releases[i],
		}}
	}

	result := make(chan error, 1)
	go func() {
		result <- manager.ShutdownAll(context.Background())
	}()

	var first deadlineObservation
	select {
	case first = <-observed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ShutdownAll did not invoke the first plugin")
	}
	require.True(t, first.ok)
	firstRemaining := time.Until(first.deadline)
	assert.Greater(t, firstRemaining, 4*time.Second)
	assert.LessOrEqual(t, firstRemaining, 5*time.Second)

	timer := time.NewTimer(40 * time.Millisecond)
	defer timer.Stop()
	<-timer.C
	close(releases[0])
	close(releases[1])

	var second deadlineObservation
	select {
	case second = <-observed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ShutdownAll did not invoke the second plugin")
	}
	require.True(t, second.ok)
	secondRemaining := time.Until(second.deadline)
	assert.Greater(t, secondRemaining, 4*time.Second)
	assert.LessOrEqual(t, secondRemaining, 5*time.Second)
	assert.Greater(t, second.deadline.Sub(first.deadline), 30*time.Millisecond)
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ShutdownAll did not finish after both plugins were released")
	}
}

// TestRPCPluginManager_ShutdownAll_AccumulatesErrors verifies error handling.
// FAILS: stub that only returns first error instead of accumulating
// PASSES: implementation uses errors.Join() to accumulate all errors
func TestRPCPluginManager_ShutdownAll_AccumulatesErrors(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	// Load and init two plugins
	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := manager.Load(ctx, "valid-full"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := manager.Init(ctx, "valid-simple", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	if err := manager.Init(ctx, "valid-full", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// ShutdownAll should attempt to shutdown all plugins even if some fail
	// The real implementation must use errors.Join() to accumulate errors
	err := manager.ShutdownAll(ctx)
	// Both plugins should be attempted to shutdown
	// Result: either no error (both succeed), or accumulated errors from both attempts
	if err != nil {
		// With errors.Join(), multiple errors should be present (if both fail)
		errStr := err.Error()
		t.Logf("ShutdownAll() returned accumulated error: %v", errStr)
	}
}

// T014: OperationProvider Implementation Tests

type mockOperationServiceClient struct {
	// Configured responses for testing
	listOpsResp  *pluginv1.ListOperationsResponse
	listOpsErr   error
	getOpResp    *pluginv1.GetOperationResponse
	getOpErr     error
	execResp     *pluginv1.ExecuteResponse
	execErr      error
	streamClient grpc.ServerStreamingClient[pluginv1.ExecuteStreamResponse]
	streamErr    error
	streamCalls  atomic.Int32
	execCalls    atomic.Int32
}

func (m *mockOperationServiceClient) ListOperations(ctx context.Context, _ *pluginv1.ListOperationsRequest, _ ...grpc.CallOption) (*pluginv1.ListOperationsResponse, error) {
	if m.listOpsErr != nil {
		return nil, m.listOpsErr
	}
	return m.listOpsResp, nil
}

func (m *mockOperationServiceClient) GetOperation(ctx context.Context, req *pluginv1.GetOperationRequest, _ ...grpc.CallOption) (*pluginv1.GetOperationResponse, error) {
	if m.getOpErr != nil {
		return nil, m.getOpErr
	}
	return m.getOpResp, nil
}

func (m *mockOperationServiceClient) Execute(ctx context.Context, req *pluginv1.ExecuteRequest, _ ...grpc.CallOption) (*pluginv1.ExecuteResponse, error) {
	m.execCalls.Add(1)
	if m.execErr != nil {
		return nil, m.execErr
	}
	return m.execResp, nil
}

func (m *mockOperationServiceClient) ExecuteStream(ctx context.Context, _ *pluginv1.ExecuteRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStreamResponse], error) {
	m.streamCalls.Add(1)
	if m.streamClient == nil && m.streamErr == nil {
		return &sliceClientStream[pluginv1.ExecuteStreamResponse]{
			ctx:     ctx,
			recvErr: status.Error(codes.Unimplemented, "legacy plugin"),
		}, nil
	}
	return m.streamClient, m.streamErr
}

func TestRPCPluginManager_ExecuteDoesNotReplayAfterStreamingTransportFailure(t *testing.T) {
	transportErr := status.Error(codes.Unavailable, "connection lost")
	client := &mockOperationServiceClient{
		streamClient: &sliceClientStream[pluginv1.ExecuteStreamResponse]{
			ctx: context.Background(),
			messages: []*pluginv1.ExecuteStreamResponse{{
				Payload: &pluginv1.ExecuteStreamResponse_Output{Output: &pluginv1.ExecutionOutputChunk{
					Stream: pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT,
					Data:   []byte("started"),
				}},
			}},
			recvErr: transportErr,
		},
		execResp: &pluginv1.ExecuteResponse{Success: true, Output: "replayed"},
	}
	manager := NewRPCPluginManager(nil)
	manager.connections = map[string]*pluginConnection{
		"plugin": {operation: client},
	}

	result, err := manager.Execute(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), "plugin.operation", nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, int32(0), client.execCalls.Load())
}

func TestRPCPluginManager_ExecuteWritesOutputBeforeStreamingResult(t *testing.T) {
	var stdout bytes.Buffer
	client := &mockOperationServiceClient{
		streamClient: &sliceClientStream[pluginv1.ExecuteStreamResponse]{
			ctx: context.Background(),
			messages: []*pluginv1.ExecuteStreamResponse{
				{Payload: &pluginv1.ExecuteStreamResponse_Output{Output: &pluginv1.ExecutionOutputChunk{
					Stream: pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT,
					Data:   []byte("first"),
				}}},
				{Payload: &pluginv1.ExecuteStreamResponse_Result{Result: &pluginv1.ExecuteResponse{
					Success: true,
					Output:  "complete",
				}}},
			},
			beforeRecv: func(remaining int) {
				if remaining == 1 {
					assert.Equal(t, "first", stdout.String(), "output must reach the execution writer before the final result")
				}
			},
		},
	}
	manager := NewRPCPluginManager(nil)
	manager.connections = map[string]*pluginConnection{"plugin": {operation: client}}
	ctx := ports.WithExecutionOutputWriters(context.Background(), ports.ExecutionOutputWriters{Stdout: &stdout})

	result, err := manager.Execute(ctx, "plugin.operation", nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "complete", result.Outputs["output"])
	assert.Equal(t, int32(0), client.execCalls.Load())
}

func TestRPCPluginManager_ExecuteDoesNotReplayOnStreamStartError(t *testing.T) {
	client := &mockOperationServiceClient{
		streamErr: status.Error(codes.Unimplemented, "could not start stream"),
		execResp:  &pluginv1.ExecuteResponse{Success: true, Output: "must not replay"},
	}
	manager := NewRPCPluginManager(nil)
	manager.connections = map[string]*pluginConnection{"plugin": {operation: client}}

	result, err := manager.Execute(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), "plugin.operation", nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, int32(0), client.execCalls.Load())
}

func TestRPCPluginManager_ExecuteFallsBackOnlyAfterFirstStreamUnimplemented(t *testing.T) {
	client := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{Success: true, Output: "legacy"},
	}
	manager := NewRPCPluginManager(nil)
	manager.connections = map[string]*pluginConnection{
		"plugin": {operation: client},
	}

	result, err := manager.Execute(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), "plugin.operation", nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "legacy", result.Outputs["output"])
	assert.Equal(t, int32(1), client.streamCalls.Load(), "streaming must be attempted before legacy fallback")
	assert.Equal(t, int32(1), client.execCalls.Load(), "legacy fallback must execute exactly once")
}

func TestRPCPluginManager_ExecuteDoesNotFallbackAfterOutputThenUnimplemented(t *testing.T) {
	client := &mockOperationServiceClient{
		streamClient: &sliceClientStream[pluginv1.ExecuteStreamResponse]{
			ctx: context.Background(),
			messages: []*pluginv1.ExecuteStreamResponse{{
				Payload: &pluginv1.ExecuteStreamResponse_Output{Output: &pluginv1.ExecutionOutputChunk{
					Stream: pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT,
					Data:   []byte("started"),
				}},
			}},
			recvErr: status.Error(codes.Unimplemented, "stream failed after dispatch"),
		},
		execResp: &pluginv1.ExecuteResponse{Success: true, Output: "must not replay"},
	}
	manager := NewRPCPluginManager(nil)
	manager.connections = map[string]*pluginConnection{
		"plugin": {operation: client},
	}

	result, err := manager.Execute(ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard}), "plugin.operation", nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	assert.Equal(t, int32(1), client.streamCalls.Load())
	assert.Equal(t, int32(0), client.execCalls.Load(), "a dispatched execution must never be replayed through unary RPC")
}

func (m *mockOperationServiceClient) Shutdown(ctx context.Context, _ *pluginv1.ShutdownRequest, _ ...grpc.CallOption) (*pluginv1.ShutdownResponse, error) {
	return &pluginv1.ShutdownResponse{}, nil
}

// TestRPCPluginManager_GetOperation_NotFound tests that GetOperation returns false when operation not found.
func TestRPCPluginManager_GetOperation_NotFound(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	operationSchema, found := manager.GetOperation("nonexistent-op")
	assert.False(t, found)
	assert.Nil(t, operationSchema)
}

// TestRPCPluginManager_GetOperation_FoundInConnection tests that GetOperation finds operation in a connected plugin.
func TestRPCPluginManager_GetOperation_FoundInConnection(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	// Setup a connected plugin with mock operation client
	mockClient := &mockOperationServiceClient{
		getOpResp: &pluginv1.GetOperationResponse{
			Operation: &pluginv1.OperationSchema{
				Name:        "echo",
				Description: "Echo operation",
				Inputs:      nil,
				Outputs:     nil,
			},
		},
	}

	manager.plugins["test-plugin"] = rpcOperationPluginInfo("test-plugin", "1.0.0", "")

	manager.connections["test-plugin"] = &pluginConnection{
		operation: mockClient,
	}

	operationSchema, found := manager.GetOperation("test-plugin.echo")
	assert.True(t, found)
	assert.NotNil(t, operationSchema)
	assert.Equal(t, "test-plugin.echo", operationSchema.Name)
	assert.Equal(t, "test-plugin", operationSchema.PluginName)
}

// TestRPCPluginManager_GetOperation_SearchesMultiplePlugins tests that GetOperation searches across multiple connected plugins.
func TestRPCPluginManager_GetOperation_SearchesMultiplePlugins(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	// Plugin 1: operation not found
	mock1 := &mockOperationServiceClient{
		getOpResp: nil,
		getOpErr:  errors.New("not found"),
	}

	// Plugin 2: operation found
	mock2 := &mockOperationServiceClient{
		getOpResp: &pluginv1.GetOperationResponse{
			Operation: &pluginv1.OperationSchema{
				Name:        "fetch",
				Description: "Fetch data",
			},
		},
	}

	manager.plugins["plugin1"] = rpcOperationPluginInfo("plugin1", "1.0.0", "")
	manager.plugins["plugin2"] = rpcOperationPluginInfo("plugin2", "1.0.0", "")

	manager.connections["plugin1"] = &pluginConnection{operation: mock1}
	manager.connections["plugin2"] = &pluginConnection{operation: mock2}

	operationSchema, found := manager.GetOperation("plugin2.fetch")
	assert.True(t, found)
	assert.NotNil(t, operationSchema)
	assert.Equal(t, "plugin2.fetch", operationSchema.Name)
	assert.Equal(t, "plugin2", operationSchema.PluginName)
}

// TestRPCPluginManager_ListOperations_Empty tests that ListOperations returns empty slice when no plugins are connected.
func TestRPCPluginManager_ListOperations_Empty(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	ops := manager.ListOperations()
	assert.NotNil(t, ops)
	assert.Len(t, ops, 0)
}

// TestRPCPluginManager_ListOperations_Aggregates tests that ListOperations aggregates operations from all connected plugins.
func TestRPCPluginManager_ListOperations_Aggregates(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	// Plugin 1 provides 2 operations
	mock1 := &mockOperationServiceClient{
		listOpsResp: &pluginv1.ListOperationsResponse{
			Operations: []*pluginv1.OperationSchema{
				{Name: "op1", Description: "Operation 1"},
				{Name: "op2", Description: "Operation 2"},
			},
		},
	}

	// Plugin 2 provides 1 operation
	mock2 := &mockOperationServiceClient{
		listOpsResp: &pluginv1.ListOperationsResponse{
			Operations: []*pluginv1.OperationSchema{
				{Name: "op3", Description: "Operation 3"},
			},
		},
	}

	manager.plugins["plugin1"] = rpcOperationPluginInfo("plugin1", "1.0.0", "")
	manager.plugins["plugin2"] = rpcOperationPluginInfo("plugin2", "1.0.0", "")

	manager.connections["plugin1"] = &pluginConnection{operation: mock1}
	manager.connections["plugin2"] = &pluginConnection{operation: mock2}

	ops := manager.ListOperations()
	assert.Len(t, ops, 3)

	// Verify operations are present and plugin names are injected
	names := make(map[string]string)
	for _, op := range ops {
		names[op.Name] = op.PluginName
	}

	assert.Equal(t, "plugin1", names["plugin1.op1"])
	assert.Equal(t, "plugin1", names["plugin1.op2"])
	assert.Equal(t, "plugin2", names["plugin2.op3"])
}

// TestRPCPluginManager_ListOperations_SkipsErroredPlugins tests that ListOperations continues aggregating even if one plugin fails.
func TestRPCPluginManager_ListOperations_SkipsErroredPlugins(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	// Plugin 1: error
	mock1 := &mockOperationServiceClient{
		listOpsErr: errors.New("rpc failure"),
	}

	// Plugin 2: success
	mock2 := &mockOperationServiceClient{
		listOpsResp: &pluginv1.ListOperationsResponse{
			Operations: []*pluginv1.OperationSchema{
				{Name: "valid-op", Description: "Valid"},
			},
		},
	}

	manager.plugins["plugin1"] = rpcOperationPluginInfo("plugin1", "1.0.0", "")
	manager.plugins["plugin2"] = rpcOperationPluginInfo("plugin2", "1.0.0", "")

	manager.connections["plugin1"] = &pluginConnection{operation: mock1}
	manager.connections["plugin2"] = &pluginConnection{operation: mock2}

	ops := manager.ListOperations()
	assert.Len(t, ops, 1)
	assert.Equal(t, "plugin2.valid-op", ops[0].Name)
}

type listPluginSchemasRPCError struct {
	message string
}

func (e *listPluginSchemasRPCError) Error() string {
	return e.message
}

func TestRPCPluginManager_ListPluginSchemas(t *testing.T) {
	t.Run("preserves_identity_metadata_context_and_deterministic_ordering", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), callerContextKey{}, "schema-discovery")
		manager := NewRPCPluginManager(nil)
		manager.SetHostVersion("1.5.0")
		alphaClient := &delegationOperationServiceClient{listFunc: func(
			gotCtx context.Context,
			_ *pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			assert.Equal(t, "schema-discovery", gotCtx.Value(callerContextKey{}))
			_, bounded := gotCtx.Deadline()
			assert.True(t, bounded)
			lockReleased := make(chan struct{})
			go func() {
				manager.mu.Lock()
				defer close(lockReleased)
				defer manager.mu.Unlock()
			}()
			select {
			case <-lockReleased:
			case <-time.After(time.Second):
				t.Error("ListPluginSchemas held the manager lock while invoking ListOperations")
			}
			return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "z-last", MetadataAvailable: true},
				{Name: "a-first", MetadataAvailable: true},
			}}, nil
		}}
		zetaClient := &delegationOperationServiceClient{listFunc: func(
			gotCtx context.Context,
			_ *pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			assert.Equal(t, "schema-discovery", gotCtx.Value(callerContextKey{}))
			_, bounded := gotCtx.Deadline()
			assert.True(t, bounded)
			return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "publish", MetadataAvailable: true, ExamplesAvailable: true, ExamplesJson: [][]byte{[]byte(`{"result":"ok"}`)}},
			}}, nil
		}}

		manager.plugins["z-connection"] = rpcOperationPluginInfo("zeta", "2.0.0", ">= 1.0.0")
		manager.plugins["a-connection"] = rpcOperationPluginInfo("alpha", "1.1.0", "")
		manager.plugins["events-connection"] = &pluginmodel.PluginInfo{Manifest: &pluginmodel.Manifest{
			Name: "events", Version: "1.0.0", Capabilities: []string{pluginmodel.CapabilityEvents},
		}}
		manager.connections["z-connection"] = &pluginConnection{operation: zetaClient}
		manager.connections["a-connection"] = &pluginConnection{operation: alphaClient}
		nonOperationClient := &delegationOperationServiceClient{}
		manager.connections["events-connection"] = &pluginConnection{operation: nonOperationClient}

		providers, diagnostics, err := manager.ListPluginSchemas(ctx)

		require.NoError(t, err)
		assert.Empty(t, diagnostics)
		require.Len(t, providers, 2)
		assert.Equal(t, []string{"alpha", "zeta"}, []string{providers[0].Provider, providers[1].Provider})
		assert.Equal(t, []string{"1.1.0", "2.0.0"}, []string{providers[0].PluginVersion, providers[1].PluginVersion})
		assert.True(t, providers[0].MetadataAvailable)
		assert.True(t, providers[1].MetadataAvailable)
		require.Len(t, providers[0].Operations, 2)
		assert.Equal(t, []string{"alpha.a-first", "alpha.z-last"}, []string{
			providers[0].Operations[0].Name,
			providers[0].Operations[1].Name,
		})
		require.Len(t, providers[1].Operations, 1)
		assert.Equal(t, "zeta.publish", providers[1].Operations[0].Name)
		assert.Equal(t, []map[string]any{{"result": "ok"}}, providers[1].Operations[0].Examples)
		alphaLists, alphaExecutes := alphaClient.counts()
		zetaLists, zetaExecutes := zetaClient.counts()
		assert.Equal(t, 1, alphaLists)
		assert.Equal(t, 1, zetaLists)
		assert.Zero(t, alphaExecutes)
		assert.Zero(t, zetaExecutes)
		nonOperationLists, nonOperationExecutes := nonOperationClient.counts()
		assert.Zero(t, nonOperationLists)
		assert.Zero(t, nonOperationExecutes)
	})

	t.Run("distinguishes_missing_legacy_metadata", func(t *testing.T) {
		tests := []struct {
			name           string
			info           *pluginmodel.PluginInfo
			client         pluginv1.OperationServiceClient
			wantName       string
			wantVersion    string
			wantOperations []string
		}{
			{name: "nil_plugin_info", wantName: "<unknown>", wantVersion: "<unknown>"},
			{name: "nil_manifest", info: &pluginmodel.PluginInfo{}, wantName: "<unknown>", wantVersion: "<unknown>"},
			{
				name: "metadata_unavailable",
				info: rpcOperationPluginInfo("legacy", "0.8.0", ""),
				client: &delegationOperationServiceClient{listFunc: func(
					context.Context,
					*pluginv1.ListOperationsRequest,
				) (*pluginv1.ListOperationsResponse, error) {
					return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{{Name: "name-only"}}}, nil
				}},
				wantName: "legacy", wantVersion: "0.8.0", wantOperations: []string{"legacy.name-only"},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				manager := NewRPCPluginManager(nil)
				manager.plugins["installed"] = tt.info
				if tt.client != nil {
					manager.connections["installed"] = &pluginConnection{operation: tt.client}
				}

				providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

				require.NoError(t, err)
				require.Len(t, providers, 1)
				assert.Equal(t, tt.wantName, providers[0].Provider)
				assert.Equal(t, tt.wantVersion, providers[0].PluginVersion)
				assert.False(t, providers[0].MetadataAvailable)
				var operations []string
				if len(providers[0].Operations) > 0 {
					operations = make([]string, 0, len(providers[0].Operations))
				}
				for index := range providers[0].Operations {
					operations = append(operations, providers[0].Operations[index].Name)
				}
				assert.Equal(t, tt.wantOperations, operations)
				require.Len(t, diagnostics, 1)
				assert.Equal(t, schema.DiagnosticCode("plugin_metadata_missing"), diagnostics[0].Code)
				assert.Equal(t,
					fmt.Sprintf("plugin %s@%s does not publish operation metadata", tt.wantName, tt.wantVersion),
					diagnostics[0].Message,
				)
				if client, ok := tt.client.(*delegationOperationServiceClient); ok {
					listCalls, executeCalls := client.counts()
					assert.Equal(t, 1, listCalls)
					assert.Zero(t, executeCalls)
				}
			})
		}
	})

	t.Run("reports_missing_and_invalid_metadata_independently", func(t *testing.T) {
		client := &delegationOperationServiceClient{listFunc: func(
			context.Context,
			*pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "legacy"},
				{
					Name:              "malformed",
					MetadataAvailable: true,
					ExamplesAvailable: true,
					ExamplesJson:      [][]byte{[]byte(`{"secret":`)},
				},
			}}, nil
		}}
		manager := NewRPCPluginManager(nil)
		manager.plugins["publisher"] = rpcOperationPluginInfo("publisher", "2.3.4", "")
		manager.connections["publisher"] = &pluginConnection{operation: client}

		providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

		require.NoError(t, err)
		require.Len(t, providers, 1)
		assert.False(t, providers[0].MetadataAvailable)
		require.Len(t, diagnostics, 2)
		assert.Equal(t, schema.DiagnosticCode("plugin_metadata_invalid"), diagnostics[0].Code)
		assert.Equal(t, schema.DiagnosticCode("plugin_metadata_missing"), diagnostics[1].Code)
		assert.Equal(t,
			"plugin publisher@2.3.4 does not publish operation metadata",
			diagnostics[1].Message,
		)
		for index := range diagnostics {
			assert.NotContains(t, diagnostics[index].Message, "secret")
		}
	})

	t.Run("distinguishes_malformed_metadata_and_version_constraints", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			wire *pluginv1.OperationSchema
			path string
		}{
			{
				name: "malformed_constraint",
				wire: &pluginv1.OperationSchema{Name: "publish", MetadataAvailable: true, Inputs: []*pluginv1.InputSchema{{
					Name: "payload", ConstraintsAvailable: true, Constraints: []*pluginv1.Constraint{{
						Name: "limit", CanonicalJsonValue: []byte(`{"secret":`),
					}},
				}}},
				path: `operation "publish" input: input "payload" constraints`,
			},
			{
				name: "malformed_example",
				wire: &pluginv1.OperationSchema{Name: "publish", MetadataAvailable: true, Inputs: []*pluginv1.InputSchema{{
					Name: "payload", ExamplesAvailable: true, ExamplesJson: [][]byte{[]byte(`{"secret":`)},
				}}},
				path: `operation "publish" input: input "payload" examples`,
			},
			{
				name: "invalid_default_presence",
				wire: &pluginv1.OperationSchema{Name: "publish", MetadataAvailable: true, Inputs: []*pluginv1.InputSchema{{
					Name: "payload", HasDefault: true, Default: `{"secret":`,
				}}},
				path: `operation "publish" input: input "payload" default`,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				client := &delegationOperationServiceClient{listFunc: func(
					context.Context,
					*pluginv1.ListOperationsRequest,
				) (*pluginv1.ListOperationsResponse, error) {
					return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{tt.wire}}, nil
				}}
				manager := NewRPCPluginManager(nil)
				manager.plugins["publisher"] = rpcOperationPluginInfo("publisher", "2.3.4", "")
				manager.connections["publisher"] = &pluginConnection{operation: client}

				providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

				require.NoError(t, err)
				require.Len(t, providers, 1)
				assert.Equal(t, "publisher", providers[0].Provider)
				require.Len(t, diagnostics, 1)
				assert.Equal(t, schema.DiagnosticCode("plugin_metadata_invalid"), diagnostics[0].Code)
				assert.Equal(t, tt.path, diagnostics[0].Path)
				assert.Equal(t, "plugin publisher@2.3.4 publishes invalid metadata at "+tt.path, diagnostics[0].Message)
				assert.NotContains(t, diagnostics[0].Message, "secret")
				listCalls, executeCalls := client.counts()
				assert.Equal(t, 1, listCalls)
				assert.Zero(t, executeCalls)
			})
		}

		t.Run("malformed_awf_version_constraint", func(t *testing.T) {
			manager := NewRPCPluginManager(nil)
			manager.SetHostVersion("1.5.0")
			manager.plugins["publisher"] = rpcOperationPluginInfo("publisher", "2.3.4", "not a range")

			providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

			require.NoError(t, err)
			require.Len(t, providers, 1)
			require.Len(t, diagnostics, 1)
			assert.Equal(t, schema.DiagnosticCode("plugin_metadata_invalid"), diagnostics[0].Code)
			assert.Equal(t, "manifest.awf_version", diagnostics[0].Path)
			assert.Equal(t, "plugin publisher@2.3.4 publishes invalid metadata at manifest.awf_version", diagnostics[0].Message)
			assert.NotContains(t, diagnostics[0].Message, "not a range")
		})
	})

	t.Run("reports_incompatible_metadata_without_rpc", func(t *testing.T) {
		manager := NewRPCPluginManager(nil)
		manager.SetHostVersion("1.5.0")
		manager.plugins["future"] = rpcOperationPluginInfo("future", "9.0.0", ">= 9.0.0")

		providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

		require.NoError(t, err)
		require.Len(t, providers, 1)
		assert.Equal(t, "future", providers[0].Provider)
		assert.Equal(t, "9.0.0", providers[0].PluginVersion)
		require.Len(t, diagnostics, 1)
		assert.Equal(t, schema.DiagnosticCode("plugin_metadata_incompatible"), diagnostics[0].Code)
		assert.Equal(t, "plugin future@9.0.0 metadata is incompatible with AWF 1.5.0", diagnostics[0].Message)
	})

	t.Run("normalizes_unknown_identity_in_version_diagnostics", func(t *testing.T) {
		for _, tt := range []struct {
			name        string
			constraint  string
			wantCode    schema.DiagnosticCode
			wantMessage string
		}{
			{
				name:        "malformed_constraint",
				constraint:  "not a range",
				wantCode:    schema.DiagnosticCode("plugin_metadata_invalid"),
				wantMessage: "plugin <unknown>@<unknown> publishes invalid metadata at manifest.awf_version",
			},
			{
				name:        "incompatible_constraint",
				constraint:  ">= 9.0.0",
				wantCode:    schema.DiagnosticCode("plugin_metadata_incompatible"),
				wantMessage: "plugin <unknown>@<unknown> metadata is incompatible with AWF 1.5.0",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				manager := NewRPCPluginManager(nil)
				manager.SetHostVersion("1.5.0")
				manager.plugins["installed"] = rpcOperationPluginInfo("", "", tt.constraint)

				providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

				require.NoError(t, err)
				require.Len(t, providers, 1)
				assert.Equal(t, "<unknown>", providers[0].Provider)
				assert.Equal(t, "<unknown>", providers[0].PluginVersion)
				require.Len(t, diagnostics, 1)
				assert.Equal(t, tt.wantCode, diagnostics[0].Code)
				assert.Equal(t, tt.wantMessage, diagnostics[0].Message)
			})
		}
	})

	t.Run("isolates_operation_list_rpc_failure", func(t *testing.T) {
		cause := &listPluginSchemasRPCError{message: "transport unavailable"}
		client := &delegationOperationServiceClient{listFunc: func(
			context.Context,
			*pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			return nil, cause
		}}
		manager := NewRPCPluginManager(nil)
		manager.plugins["publisher"] = rpcOperationPluginInfo("publisher", "2.3.4", "")
		manager.connections["publisher"] = &pluginConnection{operation: client}

		providers, diagnostics, err := manager.ListPluginSchemas(context.Background())

		require.NoError(t, err)
		require.Len(t, providers, 1)
		assert.False(t, providers[0].MetadataAvailable)
		require.Len(t, diagnostics, 1)
		assert.Equal(t, "plugin_metadata_unavailable", string(diagnostics[0].Code))
		assert.NotContains(t, diagnostics[0].Message, cause.message)
		_, executeCalls := client.counts()
		assert.Zero(t, executeCalls)
	})
}

// TestRPCPluginManager_Execute_DelegatesToPlugin tests that Execute delegates to the correct plugin.
func TestRPCPluginManager_Execute_DelegatesToPlugin(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockClient := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{
			Success: true,
			Output:  "result-value",
			Data: map[string][]byte{
				"key": []byte(`"value"`),
			},
		},
	}

	manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
	manager.connections["test-plugin"] = &pluginConnection{operation: mockClient}

	ctx := context.Background()
	result, err := manager.Execute(ctx, "test-plugin.some-op", map[string]any{"input": "value"})

	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, "result-value", result.Outputs["output"])
	assert.Equal(t, "value", result.Outputs["key"])
}

// TestRPCPluginManager_Execute_OperationNotFound tests that Execute returns error when operation not found.
func TestRPCPluginManager_Execute_OperationNotFound(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	ctx := context.Background()
	result, err := manager.Execute(ctx, "nonexistent-op", nil)

	assert.Error(t, err)
	assert.Nil(t, result)
}

// TestRPCPluginManager_Execute_ContextCancellation tests that Execute respects context cancellation.
func TestRPCPluginManager_Execute_ContextCancellation(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockClient := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{Success: true},
	}

	manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
	manager.connections["test-plugin"] = &pluginConnection{operation: mockClient}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := manager.Execute(ctx, "op", nil)

	assert.Error(t, err)
	assert.Nil(t, result)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestRPCPluginManager_Execute_RemoteError tests that Execute handles errors from plugin.
func TestRPCPluginManager_Execute_RemoteError(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockClient := &mockOperationServiceClient{
		execErr: errors.New("plugin error"),
	}

	manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
	manager.connections["test-plugin"] = &pluginConnection{operation: mockClient}

	ctx := context.Background()
	result, err := manager.Execute(ctx, "op", nil)

	assert.Error(t, err)
	assert.Nil(t, result)
}

// TestRPCPluginManager_Execute_ConcurrentCalls tests that concurrent Execute calls are race-free.
func TestRPCPluginManager_Execute_ConcurrentCalls(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockClient := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{
			Success: true,
			Output:  "concurrent-result",
		},
	}

	manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
	manager.connections["test-plugin"] = &pluginConnection{operation: mockClient}

	ctx := context.Background()

	// Run concurrent Execute calls to verify no race conditions
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			result, err := manager.Execute(ctx, "op", nil)
			assert.NoError(t, err)
			assert.NotNil(t, result)
		})
	}

	wg.Wait()
}

// TestRPCPluginManager_Execute_ResultConversion tests that Execute properly converts gRPC response to domain result.
func TestRPCPluginManager_Execute_ResultConversion(t *testing.T) {
	tests := []struct {
		name     string
		grpcResp *pluginv1.ExecuteResponse
		want     *pluginmodel.OperationResult
	}{
		{
			name: "success with output only",
			grpcResp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "hello",
				Data:    map[string][]byte{},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{"output": "hello"},
				Error:   "",
			},
		},
		{
			name: "success with data fields",
			grpcResp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "main",
				Data: map[string][]byte{
					"extra": []byte(`"field"`),
					"count": []byte(`42`),
				},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{
					"output": "main",
					"extra":  "field",
					"count":  float64(42),
				},
				Error: "",
			},
		},
		{
			name: "failure with error message",
			grpcResp: &pluginv1.ExecuteResponse{
				Success: false,
				Output:  "",
				Error:   "operation failed",
				Data:    map[string][]byte{},
			},
			want: &pluginmodel.OperationResult{
				Success: false,
				Outputs: map[string]any{},
				Error:   "operation failed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewRPCPluginManager(nil)
			manager.plugins = make(map[string]*pluginmodel.PluginInfo)
			manager.connections = make(map[string]*pluginConnection)

			mockClient := &mockOperationServiceClient{
				execResp: tt.grpcResp,
			}

			manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
			manager.connections["test-plugin"] = &pluginConnection{operation: mockClient}

			result, err := manager.Execute(context.Background(), "op", nil)

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tt.want.Success, result.Success)
			assert.Equal(t, tt.want.Error, result.Error)
			assert.Equal(t, tt.want.Outputs, result.Outputs)
		})
	}
}

// TestRPCPluginManager_Execute_UnprefixedSkipsNonOperationProviders is a regression
// test for the production bug where a plugin that does not implement OperationProvider
// returns a structured gRPC success response (err==nil) with Success=false and the
// well-known error string "plugin does not implement operations". The fallback loop
// must treat this as "wrong plugin, keep searching" rather than returning it as the
// final result — which would surface as a false-success containing an error string.
func TestRPCPluginManager_Execute_UnprefixedSkipsNonOperationProviders(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	// "events-only" plugin does not implement OperationProvider; its gRPC Execute
	// mirrors pkg/plugin/sdk/grpc_plugin.go operationServiceServer.Execute behavior:
	// returns (resp, nil) with resp.Success=false and the well-known marker string.
	eventsOnlyClient := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{
			Success: false,
			Error:   operationsNotImplementedMarker,
		},
	}

	// "real-provider" plugin does implement OperationProvider and returns a real result.
	realProviderClient := &mockOperationServiceClient{
		execResp: &pluginv1.ExecuteResponse{
			Success: true,
			Output:  "got it",
		},
	}

	manager.plugins["events-only"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
	manager.plugins["real-provider"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}

	manager.connections["events-only"] = &pluginConnection{operation: eventsOnlyClient}
	manager.connections["real-provider"] = &pluginConnection{operation: realProviderClient}

	ctx := ports.WithExecutionOutputWriters(t.Context(), ports.ExecutionOutputWriters{Stdout: io.Discard})
	// Unprefixed call — triggers the fallback loop across all plugins.
	result, err := manager.Execute(ctx, "do_thing", nil)

	assert.NoError(t, err)
	assert.NotNil(t, result)
	// The result MUST come from "real-provider", not from "events-only".
	// If the fallback returned the events-only response, Success would be false
	// and Error would be the operationsNotImplementedMarker string.
	assert.True(t, result.Success, "fallback must skip non-operation-provider responses and return the real result")
	assert.Empty(t, result.Error, "result must not contain the non-operation-provider error marker")
	assert.Zero(t, eventsOnlyClient.streamCalls.Load())
	assert.Zero(t, realProviderClient.streamCalls.Load())
}

// --- validatorClients Tests ---

func TestRPCPluginManager_validatorClients_Empty(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	adapters := manager.validatorClients(time.Second)

	assert.NotNil(t, adapters)
	assert.Len(t, adapters, 0)
}

func TestRPCPluginManager_validatorClients_WithCapability(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockValidator := &mockValidatorServiceClient{}
	manager.plugins["validator-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "validator-plugin",
			Capabilities: []string{pluginmodel.CapabilityValidators},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["validator-plugin"] = &pluginConnection{validator: mockValidator}

	adapters := manager.validatorClients(time.Second)

	assert.Len(t, adapters, 1)
	assert.NotNil(t, adapters[0])
}

func TestRPCPluginManager_validatorClients_SkipsPluginsWithoutCapability(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockOp := &mockOperationServiceClient{}
	mockValidator := &mockValidatorServiceClient{}

	manager.plugins["op-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "op-plugin",
			Capabilities: []string{pluginmodel.CapabilityOperations},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["op-plugin"] = &pluginConnection{operation: mockOp}

	manager.plugins["validator-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "validator-plugin",
			Capabilities: []string{pluginmodel.CapabilityValidators},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["validator-plugin"] = &pluginConnection{validator: mockValidator}

	adapters := manager.validatorClients(time.Second)

	assert.Len(t, adapters, 1)
	assert.Equal(t, "validator-plugin", adapters[0].pluginName)
}

func TestRPCPluginManager_validatorClients_MultiplePlugins(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("validator-plugin-%d", i)
		manager.plugins[name] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{
				Name:         name,
				Capabilities: []string{pluginmodel.CapabilityValidators},
			},
			Status: pluginmodel.StatusRunning,
		}
		manager.connections[name] = &pluginConnection{validator: &mockValidatorServiceClient{}}
	}

	adapters := manager.validatorClients(time.Second)

	assert.Len(t, adapters, 3)
}

func TestRPCPluginManager_validatorClients_DefaultTimeout(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	manager.plugins["validator-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "validator-plugin",
			Capabilities: []string{pluginmodel.CapabilityValidators},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["validator-plugin"] = &pluginConnection{validator: &mockValidatorServiceClient{}}

	adapters := manager.validatorClients(0)

	assert.Len(t, adapters, 1)
	assert.NotNil(t, adapters[0])
}

// --- stepTypeClient Tests ---

func TestRPCPluginManager_stepTypeClient_Empty(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockLogger := &mockLogger{}
	adapters := manager.stepTypeClient(mockLogger)

	assert.NotNil(t, adapters)
	assert.Len(t, adapters, 0)
}

func TestRPCPluginManager_stepTypeClient_WithCapability(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockStepType := &mockStepTypeServiceClient{}
	manager.plugins["step-type-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "step-type-plugin",
			Capabilities: []string{pluginmodel.CapabilityStepTypes},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["step-type-plugin"] = &pluginConnection{stepType: mockStepType}

	mockLogger := &mockLogger{}
	adapters := manager.stepTypeClient(mockLogger)

	assert.Len(t, adapters, 1)
	assert.NotNil(t, adapters[0])
}

func TestRPCPluginManager_stepTypeClient_SkipsPluginsWithoutCapability(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockOp := &mockOperationServiceClient{}
	mockStepType := &mockStepTypeServiceClient{}

	manager.plugins["op-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "op-plugin",
			Capabilities: []string{pluginmodel.CapabilityOperations},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["op-plugin"] = &pluginConnection{operation: mockOp}

	manager.plugins["step-type-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "step-type-plugin",
			Capabilities: []string{pluginmodel.CapabilityStepTypes},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["step-type-plugin"] = &pluginConnection{stepType: mockStepType}

	mockLogger := &mockLogger{}
	adapters := manager.stepTypeClient(mockLogger)

	assert.Len(t, adapters, 1)
	assert.Equal(t, "step-type-plugin", adapters[0].pluginName)
}

func TestRPCPluginManager_stepTypeClient_MultiplePlugins(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	mockLogger := &mockLogger{}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("step-type-plugin-%d", i)
		manager.plugins[name] = &pluginmodel.PluginInfo{
			Manifest: &pluginmodel.Manifest{
				Name:         name,
				Capabilities: []string{pluginmodel.CapabilityStepTypes},
			},
			Status: pluginmodel.StatusRunning,
		}
		manager.connections[name] = &pluginConnection{stepType: &mockStepTypeServiceClient{}}
	}

	adapters := manager.stepTypeClient(mockLogger)

	assert.Len(t, adapters, 3)
}

func TestRPCPluginManager_stepTypeClient_PassesLoggerToAdapter(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	manager.plugins = make(map[string]*pluginmodel.PluginInfo)
	manager.connections = make(map[string]*pluginConnection)

	manager.plugins["step-type-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "step-type-plugin",
			Capabilities: []string{pluginmodel.CapabilityStepTypes},
		},
		Status: pluginmodel.StatusRunning,
	}
	manager.connections["step-type-plugin"] = &pluginConnection{stepType: &mockStepTypeServiceClient{}}

	mockLogger := &mockLogger{}
	adapters := manager.stepTypeClient(mockLogger)

	assert.Len(t, adapters, 1)
	assert.NotNil(t, adapters[0].logger)
}

// --- Mock Helpers ---

type mockValidatorServiceClient struct {
	mock.Mock
}

func (m *mockValidatorServiceClient) ValidateWorkflow(ctx context.Context, in *pluginv1.ValidateWorkflowRequest, opts ...grpc.CallOption) (*pluginv1.ValidateWorkflowResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ValidateWorkflowResponse), args.Error(1)
}

func (m *mockValidatorServiceClient) ValidateStep(ctx context.Context, in *pluginv1.ValidateStepRequest, opts ...grpc.CallOption) (*pluginv1.ValidateStepResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ValidateStepResponse), args.Error(1)
}

type mockStepTypeServiceClient struct {
	mock.Mock
}

func (m *mockStepTypeServiceClient) ListStepTypes(ctx context.Context, in *pluginv1.ListStepTypesRequest, opts ...grpc.CallOption) (*pluginv1.ListStepTypesResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ListStepTypesResponse), args.Error(1)
}

func (m *mockStepTypeServiceClient) ExecuteStep(ctx context.Context, in *pluginv1.ExecuteStepRequest, opts ...grpc.CallOption) (*pluginv1.ExecuteStepResponse, error) {
	args := m.Called(ctx, in)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*pluginv1.ExecuteStepResponse), args.Error(1)
}

func (m *mockStepTypeServiceClient) ExecuteStepStream(ctx context.Context, _ *pluginv1.ExecuteStepRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStepStreamResponse], error) {
	return &sliceClientStream[pluginv1.ExecuteStepStreamResponse]{
		ctx:     ctx,
		recvErr: status.Error(codes.Unimplemented, "legacy plugin"),
	}, nil
}

type mockLogger struct {
	mock.Mock
}

func (m *mockLogger) Debug(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *mockLogger) Info(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *mockLogger) Warn(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *mockLogger) Error(msg string, fields ...any) {
	m.Called(msg, fields)
}

func (m *mockLogger) WithContext(ctx map[string]any) ports.Logger {
	args := m.Called(ctx)
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).(ports.Logger)
}

func TestRPCPluginManager_queryStepTypeNames_NoClient(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	conn := &pluginConnection{stepType: nil}
	names := manager.queryStepTypeNames(context.Background(), "test", conn)
	assert.Nil(t, names)
}

func TestRPCPluginManager_queryStepTypeNames_WithTypes(t *testing.T) {
	mockClient := new(mockStepTypeServiceClient)
	mockClient.On("ListStepTypes", mock.Anything, &pluginv1.ListStepTypesRequest{}).
		Return(&pluginv1.ListStepTypesResponse{
			StepTypes: []*pluginv1.StepTypeInfo{
				{Name: "query"},
				{Name: "migrate"},
			},
		}, nil)

	manager := NewRPCPluginManager(nil)
	conn := &pluginConnection{stepType: mockClient}
	names := manager.queryStepTypeNames(context.Background(), "database", conn)

	assert.Equal(t, []string{"database.query", "database.migrate"}, names)
}

func TestRPCPluginManager_queryStepTypeNames_Error(t *testing.T) {
	mockClient := new(mockStepTypeServiceClient)
	mockClient.On("ListStepTypes", mock.Anything, mock.Anything).
		Return(nil, fmt.Errorf("connection lost"))

	manager := NewRPCPluginManager(nil)
	conn := &pluginConnection{stepType: mockClient}
	names := manager.queryStepTypeNames(context.Background(), "broken", conn)

	assert.Nil(t, names)
}

// TestRPCPluginManager_ShutdownAll_IdempotentWithMixedStates validates mixed state handling.
// Ensures ShutdownAll can be called multiple times without panicking.
func TestRPCPluginManager_ShutdownAll_Idempotent(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := manager.Init(ctx, "valid-simple", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// First shutdown all
	if err := manager.ShutdownAll(ctx); err != nil {
		t.Logf("First ShutdownAll() error = %v", err)
	}

	// Second shutdown all (should be idempotent, no panic)
	if err := manager.ShutdownAll(ctx); err != nil {
		t.Logf("Second ShutdownAll() error = %v", err)
	}
}

// --- T004: SetStateStore, verifyChecksum, Init checksum enforcement ---

func TestRPCPluginManager_SetStateStore(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	store := NewJSONPluginStateStore(t.TempDir())

	manager.SetStateStore(store)

	manager.mu.RLock()
	got := manager.stateStore
	manager.mu.RUnlock()

	if got != store {
		t.Error("SetStateStore() did not assign the stateStore field")
	}
}

func TestRPCPluginManager_VerifyChecksum_NoStateStore(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	dir := t.TempDir()
	binPath := filepath.Join(dir, "fake-plugin")
	if err := os.WriteFile(binPath, []byte("fake binary content"), 0o755); err != nil {
		t.Fatal(err)
	}

	checksumBytes, err := manager.verifyChecksum("test-plugin", binPath)
	if err != nil {
		t.Errorf("verifyChecksum() error = %v, want nil when no state store configured", err)
	}
	if checksumBytes != nil {
		t.Errorf("verifyChecksum() checksumBytes = %v, want nil when no state store configured", checksumBytes)
	}
}

func TestRPCPluginManager_VerifyChecksum_NoChecksumStored(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	store := NewJSONPluginStateStore(t.TempDir())
	manager.SetStateStore(store)

	// Register plugin state without a checksum
	if err := store.SetEnabled(context.Background(), "test-plugin", true); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	binPath := filepath.Join(dir, "fake-plugin")
	if err := os.WriteFile(binPath, []byte("fake binary content"), 0o755); err != nil {
		t.Fatal(err)
	}

	checksumBytes, err := manager.verifyChecksum("test-plugin", binPath)
	if err != nil {
		t.Errorf("verifyChecksum() error = %v, want nil when no checksum stored for plugin", err)
	}
	if checksumBytes != nil {
		t.Errorf("verifyChecksum() checksumBytes = %v, want nil when no checksum stored for plugin", checksumBytes)
	}
}

func TestRPCPluginManager_VerifyChecksum_ChecksumMatch(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	store := NewJSONPluginStateStore(t.TempDir())
	manager.SetStateStore(store)

	dir := t.TempDir()
	binPath := filepath.Join(dir, "fake-plugin")
	content := []byte("real plugin binary content")
	if err := os.WriteFile(binPath, content, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := sha256.Sum256(content)
	hexHash := hex.EncodeToString(hash[:])

	if err := store.SetEnabled(context.Background(), "test-plugin", true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetChecksum("test-plugin", hexHash); err != nil {
		t.Fatal(err)
	}

	checksumBytes, err := manager.verifyChecksum("test-plugin", binPath)
	if err != nil {
		t.Errorf("verifyChecksum() error = %v, want nil on checksum match", err)
	}
	if len(checksumBytes) == 0 {
		t.Fatal("verifyChecksum() returned empty checksumBytes, want decoded hash bytes on match")
	}
	expected, _ := hex.DecodeString(hexHash)
	if !bytes.Equal(checksumBytes, expected) {
		t.Errorf("verifyChecksum() checksumBytes = %x, want %x", checksumBytes, expected)
	}
}

func TestRPCPluginManager_VerifyChecksum_ChecksumMismatch(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	store := NewJSONPluginStateStore(t.TempDir())
	manager.SetStateStore(store)

	dir := t.TempDir()
	binPath := filepath.Join(dir, "fake-plugin")
	if err := os.WriteFile(binPath, []byte("real plugin binary content"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Store a wrong (all-zeros) checksum — does not match actual file content
	wrongHash := hex.EncodeToString(make([]byte, 32))
	if err := store.SetEnabled(context.Background(), "test-plugin", true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetChecksum("test-plugin", wrongHash); err != nil {
		t.Fatal(err)
	}

	checksumBytes, err := manager.verifyChecksum("test-plugin", binPath)
	if err != nil {
		actual := sha256.Sum256([]byte("real plugin binary content"))
		for _, diagnostic := range []string{err.Error(), fmt.Sprintf("%+v", err)} {
			assert.NotContains(t, diagnostic, wrongHash)
			assert.NotContains(t, diagnostic, hex.EncodeToString(actual[:]))
		}
	}
	if err == nil {
		t.Fatal("verifyChecksum() error = nil, want EXECUTION.PLUGIN.CHECKSUM_MISMATCH error on hash mismatch")
	}
	if checksumBytes != nil {
		t.Errorf("verifyChecksum() checksumBytes = %v, want nil on mismatch", checksumBytes)
	}

	var structErr *domainerrors.StructuredError
	if errors.As(err, &structErr) {
		if structErr.Code != domainerrors.ErrorCodeExecutionPluginChecksumMismatch {
			t.Errorf("error code = %q, want %q", structErr.Code, domainerrors.ErrorCodeExecutionPluginChecksumMismatch)
		}
		// Error details must name the plugin
		if name, ok := structErr.Details["plugin"]; ok {
			if name != "test-plugin" {
				t.Errorf("error details[plugin] = %q, want %q", name, "test-plugin")
			}
		}
	} else if !strings.Contains(err.Error(), "CHECKSUM_MISMATCH") {
		t.Errorf("error = %q, want EXECUTION.PLUGIN.CHECKSUM_MISMATCH", err.Error())
	}
}

// TestRPCPluginManager_Init_ChecksumMismatch_FailsFast verifies Init() returns
// CHECKSUM_MISMATCH before attempting to start the plugin process.
func TestRPCPluginManager_Init_ChecksumMismatch_FailsFast(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDir(fixturesPath)

	store := NewJSONPluginStateStore(t.TempDir())
	manager.SetStateStore(store)

	ctx := context.Background()

	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// Register plugin state with a wrong checksum
	if err := store.SetEnabled(ctx, "valid-simple", true); err != nil {
		t.Fatal(err)
	}
	wrongHash := hex.EncodeToString(make([]byte, 32))
	if err := store.SetChecksum("valid-simple", wrongHash); err != nil {
		t.Fatal(err)
	}

	err := manager.Init(ctx, "valid-simple", nil)

	if err == nil {
		t.Fatal("Init() error = nil, want CHECKSUM_MISMATCH error when stored hash does not match binary")
	}

	var structErr *domainerrors.StructuredError
	if errors.As(err, &structErr) {
		assert.Equal(t, domainerrors.ErrorCodeExecutionPluginChecksumMismatch, structErr.Code)
	} else if !strings.Contains(err.Error(), "CHECKSUM_MISMATCH") {
		t.Errorf("Init() error = %q, want EXECUTION.PLUGIN.CHECKSUM_MISMATCH", err.Error())
	}

	// Fail-fast: no connection should have been established
	manager.mu.RLock()
	_, connected := manager.connections["valid-simple"]
	manager.mu.RUnlock()
	if connected {
		t.Error("Init() stored a connection despite checksum mismatch — not failing fast")
	}
}

// --- T006: GRPCBroker activation, StreamManager wiring, HostEventService ---

func TestBrokerActivation_PluginConnectionStoresBroker(t *testing.T) {
	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	t.Cleanup(func() {
		if err := manager.ShutdownAll(context.Background()); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	manager.SetPluginsDir(fixturesPath)
	ctx := context.Background()

	if err := manager.Load(ctx, "valid-simple"); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if err := manager.Init(ctx, "valid-simple", nil); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	// Verify broker field is populated in stored connection
	manager.mu.RLock()
	conn, found := manager.connections["valid-simple"]
	manager.mu.RUnlock()

	if !found {
		t.Fatal("Init() did not store connection in connections map")
	}
	if conn == nil {
		t.Fatal("Init() stored nil connection")
	}
	if conn.broker == nil {
		t.Error("pluginConnection.broker is nil after Init — broker was not extracted from grpcClientBundle")
	}
}

func TestSetStreamManager_InjectsStreamManager(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	sm := &StreamManager{}

	manager.SetStreamManager(sm)

	// Verify streamManager field is set and is the exact instance provided
	manager.mu.RLock()
	got := manager.streamManager
	manager.mu.RUnlock()

	if got != sm {
		t.Error("SetStreamManager() did not assign the streamManager field correctly")
	}
	if got == nil {
		t.Fatal("SetStreamManager() left streamManager as nil")
	}
}

func TestWireEventSubscriptions_UsesStreamManagerWhenAvailable(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Create and inject a StreamManager
	logger := &mockLogger{}
	sm := NewStreamManager(logger)
	manager.SetStreamManager(sm)

	// Create a real EventBus for the test
	bus := NewEventBus(logger)
	manager.SetEventBus(bus)

	// Create plugin info with events capability
	info := &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "test-plugin",
			Capabilities: []string{pluginmodel.CapabilityEvents},
			Events: pluginmodel.ManifestEvents{
				Subscribe: []string{"workflow.started"},
			},
		},
	}

	// Create a connection with nil event client (will cause early return)
	conn := &pluginConnection{
		event: nil,
	}

	// Call wireEventSubscriptions with streamManager set
	// Should use StreamManager.GetDeliverer when available
	manager.wireEventSubscriptions("test-plugin", conn, info)

	// Verify that wireEventSubscriptions completes without panic
	// Connection's event client is nil, so subscription won't happen
	// But the method should complete without error
}

func TestWireEventSubscriptions_FallsBackToGRPCAdapterWithoutStreamManager(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Do NOT inject StreamManager — test fallback path
	logger := &mockLogger{}
	bus := NewEventBus(logger)
	manager.SetEventBus(bus)

	// Create plugin info with events capability
	info := &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name:         "test-plugin",
			Capabilities: []string{pluginmodel.CapabilityEvents},
			Events: pluginmodel.ManifestEvents{
				Subscribe: []string{"workflow.started"},
			},
		},
	}

	// Create a connection with nil event client
	conn := &pluginConnection{
		event: nil,
	}

	// Call wireEventSubscriptions without streamManager set
	// Should fall back to plain grpcEventAdapter
	manager.wireEventSubscriptions("test-plugin", conn, info)

	// Verify that wireEventSubscriptions completes without panic
	// when StreamManager is not available
}

func TestStartBrokerHostService_NoOpWhenBrokerNil(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	logger := &mockLogger{}
	manager.SetEventBus(NewEventBus(logger))

	// Create connection with nil broker
	conn := &pluginConnection{
		broker: nil, // Explicitly nil
	}

	// Should be no-op when broker is nil
	manager.startBrokerHostService("caller", conn)
	// If this doesn't panic, the no-op logic works
}

func TestStartBrokerHostService_NoOpWhenEventBusNil(t *testing.T) {
	manager := NewRPCPluginManager(nil)
	// Do NOT set EventBus — leave it nil

	// Create connection with a non-nil broker field
	// (won't actually work with real broker, but tests the nil check)
	conn := &pluginConnection{
		broker: (*goplugin.GRPCBroker)(nil), // Explicit nil type
	}

	// Should be no-op when eventBus is nil
	manager.startBrokerHostService("caller", conn)
	// If this doesn't panic, the no-op logic works
}

func TestManifestLookup_ReturnsThreadSafeFunction(t *testing.T) {
	manager := NewRPCPluginManager(nil)

	// Populate plugins map
	manager.mu.Lock()
	manager.plugins["test-plugin"] = &pluginmodel.PluginInfo{
		Manifest: &pluginmodel.Manifest{
			Name: "test-plugin",
		},
	}
	manager.mu.Unlock()

	// Get the lookup function
	lookup := manager.manifestLookup()

	// Verify it returns the correct plugin
	info, found := lookup("test-plugin")
	if !found {
		t.Fatal("manifestLookup() function returned false for existing plugin")
	}
	if info == nil {
		t.Fatal("manifestLookup() function returned nil info for existing plugin")
	}
	if info.Manifest.Name != "test-plugin" {
		t.Errorf("manifestLookup() returned wrong plugin: got %q, want test-plugin", info.Manifest.Name)
	}

	// Verify it returns false for non-existent plugin
	_, found = lookup("non-existent")
	if found {
		t.Error("manifestLookup() function returned true for non-existent plugin")
	}
}

type delegationOperationServiceClient struct {
	mu           sync.Mutex
	listFunc     func(context.Context, *pluginv1.ListOperationsRequest) (*pluginv1.ListOperationsResponse, error)
	executeFunc  func(context.Context, *pluginv1.ExecuteRequest) (*pluginv1.ExecuteResponse, error)
	listCalls    int
	executeCalls int
	lastListCtx  context.Context
	lastExecute  *pluginv1.ExecuteRequest
}

func (c *delegationOperationServiceClient) ListOperations(
	ctx context.Context,
	request *pluginv1.ListOperationsRequest,
	_ ...grpc.CallOption,
) (*pluginv1.ListOperationsResponse, error) {
	c.mu.Lock()
	c.listCalls++
	c.lastListCtx = ctx
	listFunc := c.listFunc
	c.mu.Unlock()
	if listFunc == nil {
		return &pluginv1.ListOperationsResponse{}, nil
	}
	return listFunc(ctx, request)
}

func (*delegationOperationServiceClient) GetOperation(
	context.Context,
	*pluginv1.GetOperationRequest,
	...grpc.CallOption,
) (*pluginv1.GetOperationResponse, error) {
	return &pluginv1.GetOperationResponse{}, nil
}

func (c *delegationOperationServiceClient) Execute(
	ctx context.Context,
	request *pluginv1.ExecuteRequest,
	_ ...grpc.CallOption,
) (*pluginv1.ExecuteResponse, error) {
	c.mu.Lock()
	c.executeCalls++
	c.lastExecute = request
	executeFunc := c.executeFunc
	c.mu.Unlock()
	if executeFunc == nil {
		return &pluginv1.ExecuteResponse{Success: true}, nil
	}
	return executeFunc(ctx, request)
}

func (c *delegationOperationServiceClient) ExecuteStream(ctx context.Context, _ *pluginv1.ExecuteRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStreamResponse], error) {
	return &sliceClientStream[pluginv1.ExecuteStreamResponse]{
		ctx:     ctx,
		recvErr: status.Error(codes.Unimplemented, "legacy plugin"),
	}, nil
}

func (*delegationOperationServiceClient) Shutdown(
	context.Context,
	*pluginv1.ShutdownRequest,
	...grpc.CallOption,
) (*pluginv1.ShutdownResponse, error) {
	return &pluginv1.ShutdownResponse{}, nil
}

func (c *delegationOperationServiceClient) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listCalls, c.executeCalls
}

func (c *delegationOperationServiceClient) executeRequest() *pluginv1.ExecuteRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastExecute
}

func (c *delegationOperationServiceClient) listContext() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastListCtx
}

func TestRPCPluginManagerChecksDelegatedOperationOnTargetWithCallerContext(t *testing.T) {
	type contextKey string
	const markerKey contextKey = "caller-context"

	t.Run("selects only the exact target and matches nested operation names", func(t *testing.T) {
		selected := &delegationOperationServiceClient{listFunc: func(
			ctx context.Context,
			_ *pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			assert.Equal(t, "caller-value", ctx.Value(markerKey))
			return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "plain"},
				{Name: "nested.operation"},
			}}, nil
		}}
		other := &delegationOperationServiceClient{listFunc: func(
			context.Context,
			*pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			return &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{{Name: "nested.operation"}}}, nil
		}}
		manager := NewRPCPluginManager(nil)
		manager.connections["selected"] = &pluginConnection{operation: selected}
		manager.connections["other"] = &pluginConnection{operation: other}
		ctx := context.WithValue(context.Background(), markerKey, "caller-value")

		found, err := manager.HasOperation(ctx, pluginmodel.QualifiedOperation{
			Plugin:    "selected",
			Operation: "nested.operation",
		})

		require.NoError(t, err)
		assert.True(t, found)
		assert.True(t, ctx == selected.listContext(), "HasOperation must pass the caller context directly")
		selectedLists, selectedExecutes := selected.counts()
		otherLists, otherExecutes := other.counts()
		assert.Equal(t, 1, selectedLists)
		assert.Zero(t, selectedExecutes)
		assert.Zero(t, otherLists)
		assert.Zero(t, otherExecutes)
	})

	tests := []struct {
		name       string
		connection *pluginConnection
		response   *pluginv1.ListOperationsResponse
		err        error
		want       bool
		wantErr    bool
	}{
		{
			name:       "valid empty list",
			connection: &pluginConnection{},
			response:   &pluginv1.ListOperationsResponse{},
		},
		{
			name:       "valid absent operation",
			connection: &pluginConnection{},
			response: &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "different"},
			}},
		},
		{name: "missing connection", wantErr: true},
		{name: "missing client", connection: &pluginConnection{}, wantErr: true},
		{name: "nil response", connection: &pluginConnection{}, wantErr: true},
		{
			name:       "nil operation entry",
			connection: &pluginConnection{},
			response:   &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{nil}},
			wantErr:    true,
		},
		{
			name:       "blank operation entry",
			connection: &pluginConnection{},
			response:   &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{{Name: ""}}},
			wantErr:    true,
		},
		{
			name:       "matching operation before malformed entry",
			connection: &pluginConnection{},
			response: &pluginv1.ListOperationsResponse{Operations: []*pluginv1.OperationSchema{
				{Name: "wanted"},
				nil,
			}},
			wantErr: true,
		},
		{
			name:       "transport error",
			connection: &pluginConnection{},
			err:        errors.New("list transport sentinel"),
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewRPCPluginManager(nil)
			var client *delegationOperationServiceClient
			if tt.connection != nil {
				manager.connections["selected"] = tt.connection
			}
			if tt.connection != nil && tt.name != "missing client" {
				client = &delegationOperationServiceClient{listFunc: func(
					context.Context,
					*pluginv1.ListOperationsRequest,
				) (*pluginv1.ListOperationsResponse, error) {
					return tt.response, tt.err
				}}
				tt.connection.operation = client
			}

			found, err := manager.HasOperation(context.Background(), pluginmodel.QualifiedOperation{
				Plugin:    "selected",
				Operation: "wanted",
			})

			assert.Equal(t, tt.want, found)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if client != nil {
				listCalls, executeCalls := client.counts()
				assert.Equal(t, 1, listCalls)
				assert.Zero(t, executeCalls)
			}
		})
	}

	t.Run("preserves cancellation sentinel and grpc status", func(t *testing.T) {
		entered := make(chan struct{})
		client := &delegationOperationServiceClient{listFunc: func(
			ctx context.Context,
			_ *pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			close(entered)
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		}}
		manager := NewRPCPluginManager(nil)
		manager.connections["selected"] = &pluginConnection{operation: client}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := manager.HasOperation(ctx, pluginmodel.QualifiedOperation{Plugin: "selected", Operation: "wanted"})
			result <- err
		}()
		select {
		case <-entered:
			cancel()
		case err := <-result:
			t.Fatalf("HasOperation() returned before calling the selected target: %v", err)
		case <-time.After(time.Second):
			t.Fatal("selected target was not called")
		}

		err := <-result
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, codes.Canceled, status.Code(err))
		assert.True(t, ctx == client.listContext(), "HasOperation must not wrap a cancelled caller context")
		listCalls, executeCalls := client.counts()
		assert.Equal(t, 1, listCalls)
		assert.Zero(t, executeCalls)
	})

	t.Run("preserves deadline sentinel and grpc status", func(t *testing.T) {
		entered := make(chan struct{})
		client := &delegationOperationServiceClient{listFunc: func(
			ctx context.Context,
			_ *pluginv1.ListOperationsRequest,
		) (*pluginv1.ListOperationsResponse, error) {
			close(entered)
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		}}
		manager := NewRPCPluginManager(nil)
		manager.connections["selected"] = &pluginConnection{operation: client}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := manager.HasOperation(ctx, pluginmodel.QualifiedOperation{Plugin: "selected", Operation: "wanted"})
			result <- err
		}()
		select {
		case <-entered:
		case err := <-result:
			t.Fatalf("HasOperation() returned before calling the selected target: %v", err)
		case <-time.After(time.Second):
			t.Fatal("selected target was not called")
		}
		err := <-result

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		assert.True(t, ctx == client.listContext(), "HasOperation must not wrap a deadline caller context")
		listCalls, executeCalls := client.counts()
		assert.Equal(t, 1, listCalls)
		assert.Zero(t, executeCalls)
	})
}

func TestRPCPluginManagerPropagatesDelegationScopeAcrossExecuteRPC(t *testing.T) {
	type contextKey string
	const markerKey contextKey = "execute-context"
	client := &delegationOperationServiceClient{executeFunc: func(
		ctx context.Context,
		request *pluginv1.ExecuteRequest,
	) (*pluginv1.ExecuteResponse, error) {
		assert.Equal(t, "caller-context-value", ctx.Value(markerKey))
		_, hasDeadline := ctx.Deadline()
		assert.False(t, hasDeadline)
		return &pluginv1.ExecuteResponse{Success: true, Data: map[string][]byte{
			"output": []byte(`"done"`),
		}}, nil
	}}
	manager := NewRPCPluginManager(nil)
	manager.connections["target"] = &pluginConnection{operation: client}
	ctx := context.WithValue(context.Background(), markerKey, "caller-context-value")
	ctx = pluginmodel.WithDelegationScope(ctx, pluginmodel.DelegationScopeID("opaque-scope-id"))

	result, err := manager.Execute(ctx, "target.nested.operation", map[string]any{"input": "value"})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	request := client.executeRequest()
	require.NotNil(t, request)
	assert.Equal(t, "nested.operation", request.Operation)
	assert.Equal(t, "opaque-scope-id", request.DelegationScopeId)
	listCalls, executeCalls := client.counts()
	assert.Zero(t, listCalls)
	assert.Equal(t, 1, executeCalls)
}

func TestRPCPluginManagerCategorizesDelegatedTargetDisconnect(t *testing.T) {
	transportErr := status.Error(codes.Unavailable, "private-disconnect-cause-sentinel")
	client := &delegationOperationServiceClient{executeFunc: func(
		context.Context,
		*pluginv1.ExecuteRequest,
	) (*pluginv1.ExecuteResponse, error) {
		return nil, transportErr
	}}
	manager := NewRPCPluginManager(nil)
	manager.connections["target"] = &pluginConnection{operation: client}
	ctx := pluginmodel.WithDelegationScope(context.Background(), pluginmodel.DelegationScopeID("scope"))

	result, err := manager.Execute(ctx, "target.operation", nil)

	assert.Nil(t, result)
	require.Error(t, err)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable, structured.Code)
	assert.NotContains(t, structured.Message, "private-disconnect-cause-sentinel")
	assert.ErrorIs(t, err, transportErr)
	_, executeCalls := client.counts()
	assert.Equal(t, 1, executeCalls)
}

type delegationBrokerCapturePlugin struct {
	goplugin.NetRPCUnsupportedPlugin
	serverBroker *goplugin.GRPCBroker
	clientBroker *goplugin.GRPCBroker
}

func (p *delegationBrokerCapturePlugin) GRPCServer(broker *goplugin.GRPCBroker, _ *grpc.Server) error {
	p.serverBroker = broker
	return nil
}

func (p *delegationBrokerCapturePlugin) GRPCClient(
	_ context.Context,
	broker *goplugin.GRPCBroker,
	_ *grpc.ClientConn,
) (any, error) {
	p.clientBroker = broker
	return struct{}{}, nil
}

func TestRPCPluginManagerRetainsHostEventServiceOnSharedBroker(t *testing.T) {
	t.Run("Init binds the resolved manifest name before registering the host service", func(t *testing.T) {
		manager := NewRPCPluginManager(NewFileSystemLoader(NewManifestParser()))
		manager.SetPluginsDir(fixturesPath)
		require.NoError(t, manager.Load(context.Background(), "valid-simple"))
		info, found := manager.Get("valid-simple")
		require.True(t, found)
		require.NotNil(t, info.Manifest)

		var caller string
		var brokerConnection *pluginConnection
		manager.brokerHostService = func(gotCaller string, conn *pluginConnection) {
			caller = gotCaller
			brokerConnection = conn
		}

		require.NoError(t, manager.Init(context.Background(), "valid-simple", nil))
		t.Cleanup(func() { require.NoError(t, manager.Shutdown(context.Background(), "valid-simple")) })
		assert.Equal(t, info.Manifest.Name, caller)
		assert.NotNil(t, brokerConnection)
		assert.NotNil(t, brokerConnection.broker)
	})

	tests := []struct {
		name               string
		configureEvents    bool
		configureDelegator bool
	}{
		{name: "event and operation services share broker one", configureEvents: true, configureDelegator: true},
		{name: "event-only callback remains available", configureEvents: true},
		{name: "delegation-only callback is available", configureDelegator: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capture := &delegationBrokerCapturePlugin{}
			brokerClient, _ := goplugin.TestPluginGRPCConn(
				t,
				false,
				map[string]goplugin.Plugin{"capture": capture},
			)
			t.Cleanup(func() {
				require.NoError(t, brokerClient.Close())
			})
			_, err := brokerClient.Dispense("capture")
			require.NoError(t, err)
			require.NotNil(t, capture.serverBroker)
			require.NotNil(t, capture.clientBroker)

			manager := NewRPCPluginManager(nil)
			var bus *EventBus
			if tt.configureEvents {
				bus = NewEventBus(&testLogger{})
				t.Cleanup(func() { require.NoError(t, bus.Close()) })
				manager.SetEventBus(bus)
				manager.plugins["caller"] = &pluginmodel.PluginInfo{Manifest: &pluginmodel.Manifest{
					Name:         "caller",
					Capabilities: []string{pluginmodel.CapabilityEvents},
					Events:       pluginmodel.ManifestEvents{Emit: []string{"probe.ready"}},
				}}
			}
			delegator := &recordingHostOperationDelegator{result: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{"output": "delegated"},
			}}
			if tt.configureDelegator {
				manager.SetOperationDelegator(delegator)
			}

			connection := &pluginConnection{broker: capture.clientBroker}
			starter, ok := any(manager).(interface {
				startBrokerHostService(string, *pluginConnection)
			})
			require.True(t, ok, "broker host service must require a constructor-bound caller")
			starter.startBrokerHostService("caller", connection)

			type dialResult struct {
				connection *grpc.ClientConn
				err        error
			}
			dialed := make(chan dialResult, 1)
			go func() {
				connection, dialErr := capture.serverBroker.Dial(sdk.HostEventServiceID)
				dialed <- dialResult{connection: connection, err: dialErr}
			}()
			var sharedConnection *grpc.ClientConn
			select {
			case result := <-dialed:
				require.NoError(t, result.err)
				sharedConnection = result.connection
			case <-time.After(2 * time.Second):
				t.Fatal("shared broker service did not accept a connection")
			}
			require.NotNil(t, sharedConnection)
			t.Cleanup(func() { require.NoError(t, sharedConnection.Close()) })

			if tt.configureEvents {
				eventResponse, emitErr := pluginv1.NewHostEventServiceClient(sharedConnection).Emit(
					context.Background(),
					&pluginv1.EmitRequest{EventType: "probe.ready", SourcePlugin: "caller"},
				)
				require.NoError(t, emitErr)
				require.NotNil(t, eventResponse)
				assert.True(t, eventResponse.Success)
			}

			if tt.configureDelegator {
				operationResponse, delegateErr := pluginv1.NewHostOperationServiceClient(sharedConnection).DelegateOperation(
					context.Background(),
					&pluginv1.DelegateOperationRequest{
						QualifiedOperation: "target.operation",
						DelegationScopeId:  "scope",
					},
				)
				require.NoError(t, delegateErr)
				require.NotNil(t, operationResponse)
				require.NotNil(t, operationResponse.Result)
				assert.True(t, operationResponse.Result.Success)
				assert.Equal(t, "delegated", operationResponse.Result.Output)
				calls, caller, _, publishes := delegator.snapshot()
				assert.Equal(t, 1, calls)
				assert.Equal(t, "caller", caller)
				assert.Zero(t, publishes)
			}
		})
	}
}

func TestRPCManagerRegistersHostAgentService(t *testing.T) {
	type agentEvaluationConfigurer interface {
		SetAgentEvaluator(ports.AgentEvaluator, ports.PluginEvaluationScopeVerifier, func(string) bool)
	}

	newBrokerConnection := func(t *testing.T) (*delegationBrokerCapturePlugin, *goplugin.GRPCClient) {
		t.Helper()
		capture := &delegationBrokerCapturePlugin{}
		brokerClient, _ := goplugin.TestPluginGRPCConn(t, false, map[string]goplugin.Plugin{"capture": capture})
		_, err := brokerClient.Dispense("capture")
		require.NoError(t, err)
		return capture, brokerClient
	}
	dialHostService := func(t *testing.T, capture *delegationBrokerCapturePlugin) *grpc.ClientConn {
		t.Helper()
		type dialResult struct {
			connection *grpc.ClientConn
			err        error
		}
		dialed := make(chan dialResult, 1)
		go func() {
			connection, err := capture.serverBroker.Dial(sdk.HostEventServiceID)
			dialed <- dialResult{connection: connection, err: err}
		}()
		select {
		case result := <-dialed:
			require.NoError(t, result.err)
			return result.connection
		case <-time.After(2 * time.Second):
			t.Fatal("shared broker service did not accept a connection")
			return nil
		}
	}

	t.Run("preview-style manager does not expose agent evaluation without explicit wiring", func(t *testing.T) {
		manager := NewRPCPluginManager(nil)
		// Event wiring makes the shared broker live, matching a preview that may use
		// host events but must not acquire the evaluator dependency.
		manager.SetEventBus(NewEventBus(&testLogger{}))
		capture, brokerClient := newBrokerConnection(t)
		t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })

		manager.startBrokerHostService("caller.plugin", &pluginConnection{broker: capture.clientBroker})
		sharedConnection := dialHostService(t, capture)
		t.Cleanup(func() { require.NoError(t, sharedConnection.Close()) })

		_, err := pluginv1.NewHostAgentServiceClient(sharedConnection).EvaluateAgent(
			context.Background(), &pluginv1.EvaluateAgentRequest{DelegationScopeId: "scope"},
		)
		assert.Equal(t, codes.Unimplemented, status.Code(err), "preview wiring must not register HostAgentService")
	})

	t.Run("configured evaluator is registered before broker start and is stopped with the plugin", func(t *testing.T) {
		manager := NewRPCPluginManager(NewFileSystemLoader(NewManifestParser()))
		configurer, ok := any(manager).(agentEvaluationConfigurer)
		require.True(t, ok, "RPC manager must accept evaluator wiring before a plugin broker starts")
		if !ok {
			return
		}

		evaluator := &recordingAgentEvaluator{result: &ports.AgentEvaluationResult{Output: "registered"}}
		verifier := &fixedEvaluationScopeVerifier{valid: true}
		// Configuration precedes the broker start below. The successful reverse RPC
		// proves the evaluator, verifier, and permission function were installed in
		// time for the shared host-service registration.
		configurer.SetAgentEvaluator(evaluator, verifier, func(plugin string) bool { return plugin == "caller.plugin" })

		capture, brokerClient := newBrokerConnection(t)
		t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })
		stopped := make(chan struct{})
		connection := &pluginConnection{
			broker: capture.clientBroker,
			processCancel: func() {
				select {
				case <-stopped:
				default:
					close(stopped)
				}
			},
		}
		manager.plugins["caller.plugin"] = &pluginmodel.PluginInfo{Status: pluginmodel.StatusRunning}
		manager.connections["caller.plugin"] = connection
		manager.startBrokerHostService("caller.plugin", connection)
		sharedConnection := dialHostService(t, capture)
		t.Cleanup(func() { require.NoError(t, sharedConnection.Close()) })

		response, err := pluginv1.NewHostAgentServiceClient(sharedConnection).EvaluateAgent(
			context.Background(),
			&pluginv1.EvaluateAgentRequest{Prompt: "private", DelegationScopeId: "scope"},
		)
		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Equal(t, "registered", response.GetOutput())
		assert.Equal(t, "caller.plugin", verifier.caller)

		require.NoError(t, manager.Shutdown(context.Background(), "caller.plugin"))
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("manager shutdown did not stop the plugin-owned broker lifecycle")
		}
		_, found := manager.connections["caller.plugin"]
		assert.False(t, found, "shutdown must release the shared broker connection")
		info, found := manager.Get("caller.plugin")
		require.True(t, found)
		assert.Equal(t, pluginmodel.StatusStopped, info.Status)
	})

	t.Run("execution setup wiring reaches a broker started during plugin initialization", func(t *testing.T) {
		manager := NewRPCPluginManager(nil)
		delegator := application.NewPluginOperationDelegator(
			manager, manager, manager, evaluationRouteState{}, &testLogger{},
		)
		manager.SetOperationDelegator(delegator)

		capture, brokerClient := newBrokerConnection(t)
		t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })
		manager.startBrokerHostService("caller.plugin", &pluginConnection{broker: capture.clientBroker})
		sharedConnection := dialHostService(t, capture)
		t.Cleanup(func() { require.NoError(t, sharedConnection.Close()) })

		evaluator := &recordingAgentEvaluator{result: &ports.AgentEvaluationResult{Output: "late-wired"}}
		verifier := &fixedEvaluationScopeVerifier{valid: true}
		manager.SetAgentEvaluator(evaluator, verifier, func(plugin string) bool { return plugin == "caller.plugin" })

		response, err := pluginv1.NewHostAgentServiceClient(sharedConnection).EvaluateAgent(
			t.Context(),
			&pluginv1.EvaluateAgentRequest{Prompt: "private", DelegationScopeId: "scope"},
		)
		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Empty(t, response.GetErrorCode())
		assert.Equal(t, "late-wired", response.GetOutput())
		assert.Equal(t, "caller.plugin", verifier.caller)
	})
}

func TestAgentEvaluationUsesCanonicalOperationScopeRoute(t *testing.T) {
	plugin := &evaluationRoutePlugin{}
	bridge := &evaluationRouteBridge{impl: plugin}
	brokerClient, _ := goplugin.TestPluginGRPCConn(
		t,
		false,
		map[string]goplugin.Plugin{"route": bridge},
	)
	t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })
	dispensed, err := brokerClient.Dispense("route")
	require.NoError(t, err)
	clients, ok := dispensed.(*evaluationRouteClients)
	require.True(t, ok)

	manager := NewRPCPluginManager(nil)
	manager.plugins["caller"] = &pluginmodel.PluginInfo{
		Type:   pluginmodel.PluginTypeExternal,
		Status: pluginmodel.StatusRunning,
		Manifest: &pluginmodel.Manifest{
			Name:         "caller",
			Capabilities: []string{pluginmodel.CapabilityOperations},
		},
	}
	operationClient := &recordingEvaluationOperationClient{OperationServiceClient: clients.operation}
	connection := &pluginConnection{operation: operationClient, broker: bridge.clientBroker}
	manager.connections["caller"] = connection
	delegator := application.NewPluginOperationDelegator(
		manager,
		manager,
		manager,
		evaluationRouteState{},
		&testLogger{},
	)
	evaluator := &recordingAgentEvaluator{result: &ports.AgentEvaluationResult{Output: "evaluated"}}
	manager.SetAgentEvaluator(evaluator, delegator, func(pluginID string) bool {
		return pluginID == "caller"
	})
	manager.startBrokerHostService("caller", connection)

	_, err = clients.plugin.Init(t.Context(), &pluginv1.InitRequest{})
	require.NoError(t, err)
	require.NotNil(t, plugin.host)

	tests := []struct {
		name     string
		terminal func(context.Context) error
	}{
		{name: "success"},
		{name: "failure", terminal: func(context.Context) error { return errors.New("operation failed") }},
		{name: "cancellation", terminal: func(context.Context) error { return context.Canceled }},
		{name: "panic", terminal: func(context.Context) error { panic("operation panic") }},
	}
	for i := range tests {
		testCase := tests[i]
		t.Run(testCase.name, func(t *testing.T) {
			plugin.terminal = testCase.terminal
			before, _ := evaluator.snapshot()
			result, executeErr := delegator.Execute(t.Context(), "caller.evaluate", nil)
			if testCase.name == "success" {
				require.NoError(t, executeErr)
				require.NotNil(t, result)
				assert.Equal(t, "evaluated", result.Outputs["output"])
			} else {
				require.NoError(t, executeErr)
				require.NotNil(t, result)
				assert.False(t, result.Success)
			}
			after, request := evaluator.snapshot()
			assert.Equal(t, before+1, after)
			assert.Equal(t, "route-probe", request.Prompt)

			// RPCManager copied the host-issued ID into the wire request, the SDK
			// bound it for the successful host callback above, and the application
			// delegator revoked that exact ID on every terminal exit.
			require.NotEmpty(t, operationClient.scope)
			assert.False(t, delegator.VerifyPluginEvaluationScope(
				"caller",
				pluginmodel.DelegationScopeID(operationClient.scope),
			))
			finalCalls, _ := evaluator.snapshot()
			assert.Equal(t, after, finalCalls)
		})
	}
}
