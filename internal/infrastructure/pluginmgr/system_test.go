package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/require"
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

func TestInitSystemUsesPersistedInstallationChecksumBeforeStartup(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const distribution = "distribution"
	const manifestName = "runtime-id"
	pluginDir := filepath.Join(root, distribution)
	require.NoError(t, os.Mkdir(pluginDir, 0o700))
	binary := PluginBinaryPath(pluginDir)
	contents := []byte("controlled non-executable fixture")
	require.NoError(t, os.WriteFile(binary, contents, 0o600))
	digest := sha256.Sum256(contents)
	stateDir := t.TempDir()
	seed := NewJSONPluginStateStore(stateDir)
	require.NoError(t, seed.SetEnabled(ctx, distribution, true))
	require.NoError(t, seed.SetInstallationChecksum(distribution, binary, hex.EncodeToString(digest[:])))
	require.NoError(t, seed.Save(ctx))

	var verified []byte
	var verifyErr error
	result, err := initSystem(ctx, []string{root}, stateDir, "", nil,
		func(_ context.Context, _ *application.PluginService, manager *RPCPluginManager) error {
			verified, verifyErr = manager.verifyChecksum(manifestName, binary)
			return verifyErr
		})
	require.NoError(t, err)
	t.Cleanup(result.Cleanup)
	require.NoError(t, verifyErr)
	require.Equal(t, digest[:], verified)

	otherDir := filepath.Join(t.TempDir(), distribution)
	require.NoError(t, os.Mkdir(otherDir, 0o700))
	otherBinary := PluginBinaryPath(otherDir)
	require.NoError(t, os.WriteFile(otherBinary, contents, 0o600))
	_, err = result.RPCManager.verifyChecksum(manifestName, otherBinary)
	require.ErrorIs(t, err, ErrInstallationChecksumMissing)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	require.Equal(t, domainerrors.ErrorCodeExecutionPluginChecksumMismatch, structured.Code)
}

func TestInitSystemRejectsUnreadableStateBeforeStartup(t *testing.T) {
	stateDir := t.TempDir()
	path := filepath.Join(stateDir, pluginsFileName)
	contents := []byte("{")
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	result, err := initSystem(t.Context(), []string{t.TempDir()}, stateDir, "", nil,
		func(context.Context, *application.PluginService, *RPCPluginManager) error {
			t.Fatal("plugin startup called with an unreadable integrity state")
			return nil
		})
	require.ErrorContains(t, err, "load plugin state before startup")
	require.Nil(t, result)
	preserved, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(t, contents, preserved)
}

func TestInitSystemCleanupPreservesConcurrentStateUpdate(t *testing.T) {
	ctx := t.Context()
	stateDir := t.TempDir()
	result, err := InitSystem(ctx, []string{t.TempDir()}, stateDir, "", nil)
	require.NoError(t, err)
	// A separate installer saves new state while this runtime is active.
	installerState := NewJSONPluginStateStore(stateDir)
	require.NoError(t, installerState.SetEnabled(ctx, "installed", true))
	binary := PluginBinaryPath(filepath.Join(t.TempDir(), "installed"))
	digest := sha256.Sum256([]byte("new installation"))
	require.NoError(t, installerState.SetInstallationChecksum("installed", binary, hex.EncodeToString(digest[:])))
	require.NoError(t, installerState.Save(ctx))

	result.Cleanup()
	reloaded := NewJSONPluginStateStore(stateDir)
	require.NoError(t, reloaded.Load(ctx))
	preserved, found, checksumErr := reloaded.GetInstallationChecksum("installed", binary)
	require.NoError(t, checksumErr)
	require.True(t, found)
	require.Equal(t, hex.EncodeToString(digest[:]), preserved)
}
