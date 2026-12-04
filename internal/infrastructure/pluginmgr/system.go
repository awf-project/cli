package pluginmgr

import (
	"context"
	"os"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
)

// SystemResult contains the initialized plugin system components.
type SystemResult struct {
	Service    *application.PluginService
	Manager    ports.OperationProvider
	RPCManager *RPCPluginManager
	StateStore *JSONPluginStateStore
	EventBus   *EventBus
	Cleanup    func()
}

// systemStartup preserves the public initialization path while allowing the
// composition-root ordering to be observed without mutable package test hooks.
type systemStartup func(context.Context, *application.PluginService, *RPCPluginManager) error

// InitSystem initializes the plugin infrastructure from the given directories.
// pluginDirs may be nil or empty — returns a stub service with graceful degradation.
// stateStorePath: directory for persisting plugin enable/disable state.
// hostVersion: AWF CLI version for plugin compatibility checks (e.g. "0.8.0").
// logger may be nil; log calls are skipped when it is nil.
func InitSystem(ctx context.Context, pluginDirs []string, stateStorePath, hostVersion string, logger ports.Logger) (*SystemResult, error) {
	return initSystem(ctx, pluginDirs, stateStorePath, hostVersion, logger, func(
		startupCtx context.Context,
		service *application.PluginService,
		_ *RPCPluginManager,
	) error {
		return service.StartupEnabledPlugins(startupCtx)
	})
}

func initSystem(
	ctx context.Context,
	pluginDirs []string,
	stateStorePath, hostVersion string,
	logger ports.Logger,
	startup systemStartup,
) (*SystemResult, error) {
	stateStore := NewJSONPluginStateStore(stateStorePath)
	if err := stateStore.Load(ctx); err != nil {
		if logger != nil {
			logger.Warn("failed to load plugin states, using defaults", "error", err)
		}
	}

	existingDirs := findExistingPluginDirs(pluginDirs)

	if len(existingDirs) == 0 {
		service := application.NewPluginService(nil, stateStore, logger)
		return &SystemResult{
			Service:    service,
			StateStore: stateStore,
			Cleanup:    func() {},
		}, nil
	}

	parser := NewManifestParser()
	loader := NewFileSystemLoader(parser)
	manager := NewRPCPluginManager(loader)
	manager.SetPluginsDirs(existingDirs)
	if hostVersion != "" {
		manager.SetHostVersion(hostVersion)
	}
	eventBus := NewEventBus(logger)
	manager.SetEventBus(eventBus)

	service := application.NewPluginService(manager, stateStore, logger)
	delegator := application.NewPluginOperationDelegator(
		manager,
		manager,
		manager,
		service,
		logger,
	)
	manager.SetOperationDelegator(delegator)

	if err := startup(ctx, service, manager); err != nil {
		if logger != nil {
			logger.Warn("some plugins failed to start", "error", err)
		}
	}

	cleanup := func() {
		_ = eventBus.Close()
		shutdownCtx := context.Background()
		if err := service.ShutdownAll(shutdownCtx); err != nil {
			if logger != nil {
				logger.Error("failed to shutdown plugins", "error", err)
			}
		}
		if err := service.SaveState(shutdownCtx); err != nil {
			if logger != nil {
				logger.Error("failed to save plugin state", "error", err)
			}
		}
	}

	return &SystemResult{
		Service:    service,
		Manager:    delegator,
		RPCManager: manager,
		StateStore: stateStore,
		EventBus:   eventBus,
		Cleanup:    cleanup,
	}, nil
}

// findExistingPluginDirs returns all paths that exist and are directories.
func findExistingPluginDirs(paths []string) []string {
	var dirs []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err == nil && info.IsDir() {
			dirs = append(dirs, path)
		}
	}
	return dirs
}
