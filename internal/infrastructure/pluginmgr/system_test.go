package pluginmgr

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
)

type nopLogger struct{}

func (l *nopLogger) Debug(string, ...any)                    {}
func (l *nopLogger) Info(string, ...any)                     {}
func (l *nopLogger) Warn(string, ...any)                     {}
func (l *nopLogger) Error(string, ...any)                    {}
func (l *nopLogger) WithContext(map[string]any) ports.Logger { return l }

func TestInitSystem_EmptyDirs(t *testing.T) {
	dir := t.TempDir()
	result, err := InitSystem(context.Background(), nil, filepath.Join(dir, "plugins"), "", &nopLogger{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer result.Cleanup()
	if result.Service == nil {
		t.Error("expected non-nil service even with empty dirs")
	}
	if result.RPCManager != nil {
		t.Error("expected nil RPCManager with no plugin dirs")
	}
}

func TestInitSystem_NonExistentDirs(t *testing.T) {
	dir := t.TempDir()
	result, err := InitSystem(context.Background(), []string{"/nonexistent/a", "/nonexistent/b"}, filepath.Join(dir, "plugins"), "", &nopLogger{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer result.Cleanup()
	if result.Service == nil {
		t.Error("expected non-nil service")
	}
}

func TestInitSystemWiresOperationDelegation(t *testing.T) {
	pluginDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")

	var startupManager *RPCPluginManager
	result, err := initSystem(
		context.Background(),
		[]string{pluginDir},
		stateDir,
		"",
		&nopLogger{},
		func(_ context.Context, _ *application.PluginService, manager *RPCPluginManager) error {
			startupManager = manager
			return nil
		},
	)
	if err != nil {
		t.Fatalf("InitSystem() error = %v", err)
	}
	defer result.Cleanup()
	if result.RPCManager == nil {
		t.Fatal("InitSystem() returned nil RPCManager for an existing plugin directory")
	}
	if startupManager != result.RPCManager {
		t.Fatal("InitSystem() did not invoke plugin startup with its live RPC manager")
	}
	if startupManager.operationDelegator == nil {
		t.Fatal("InitSystem() invoked plugin startup before installing the reverse-operation delegator")
	}
	if result.Manager == nil {
		t.Fatal("InitSystem() returned nil delegated operation manager")
	}
	if result.Manager == result.RPCManager {
		t.Error("InitSystem() returned the raw RPC manager instead of the application delegator")
	}
	if result.RPCManager.operationDelegator == nil {
		t.Fatal("InitSystem() started the plugin system without installing the reverse-operation delegator")
	}
	if any(result.Manager) != any(result.RPCManager.operationDelegator) {
		t.Error("InitSystem() returned a different delegator from the one installed on the live RPC manager")
	}
}
