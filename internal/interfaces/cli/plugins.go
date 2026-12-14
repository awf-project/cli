package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
)

// PluginSystemResult contains the initialized plugin system components.
type PluginSystemResult struct {
	Service        *application.PluginService
	Manager        ports.OperationProvider
	RPCManager     *infrastructurePlugin.RPCPluginManager // for validator/step-type providers (C069)
	StateStore     *infrastructurePlugin.JSONPluginStateStore
	EventPublisher ports.EventPublisher
	Cleanup        func()
}

// PluginSystemInitializer constructs the command-scoped plugin system. The
// default is initPluginSystem; embedded hosts and focused lifecycle tests can
// provide their own initializer without changing the command constructors.
type PluginSystemInitializer func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error)

func initializePluginSystem(ctx context.Context, cfg *Config, logger ports.Logger) (*PluginSystemResult, error) {
	if cfg.pluginSystemInitializer != nil {
		return cfg.pluginSystemInitializer(ctx, cfg, logger)
	}
	return initPluginSystem(ctx, cfg, logger)
}

// initPluginSystem initializes the plugin infrastructure for workflow execution.
// Returns a PluginSystemResult containing the PluginService and a cleanup function.
// The cleanup function must be deferred to ensure proper plugin shutdown.
//
// If plugin directories don't exist or contain no plugins, the function succeeds
// with an empty plugin service (graceful degradation).
func initPluginSystem(ctx context.Context, cfg *Config, logger ports.Logger) (*PluginSystemResult, error) {
	pluginDirs := getPluginSearchPaths(cfg)
	stateStorePath := infrastructurePlugin.PluginStateDirectory(cfg.StoragePath)

	sysResult, err := infrastructurePlugin.InitSystem(ctx, pluginDirs, stateStorePath, effectiveCLIVersion(), logger)
	if err != nil {
		return nil, err
	}

	registerBuiltins(sysResult.Service, Version)

	result := &PluginSystemResult{
		Service:    sysResult.Service,
		Manager:    sysResult.Manager,
		RPCManager: sysResult.RPCManager,
		StateStore: sysResult.StateStore,
		Cleanup:    sysResult.Cleanup,
	}
	if sysResult.EventBus != nil {
		result.EventPublisher = sysResult.EventBus
	}
	return result, nil
}

func discoveredOperationProvider(cfg *Config, result *PluginSystemResult) ports.OperationProvider {
	if cfg.DiscoveredOperations != nil {
		return cfg.DiscoveredOperations
	}
	return result.Manager
}

// getPluginSearchPaths returns the plugin directories to search.
// If cfg.PluginsDir is set, it takes priority over BuildPluginPaths.
func getPluginSearchPaths(cfg *Config) []string {
	if cfg.PluginsDir != "" {
		return []string{cfg.PluginsDir}
	}

	sourcedPaths := BuildPluginPaths()
	paths := make([]string, 0, len(sourcedPaths))
	for _, sp := range sourcedPaths {
		paths = append(paths, sp.Path)
	}
	return paths
}

// findExistingDirs returns all directories that exist from the given paths.
func findExistingDirs(paths []string) []string {
	var dirs []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err == nil && info.IsDir() {
			dirs = append(dirs, path)
		}
	}
	return dirs
}

// findFirstExistingDir returns the first directory that exists, or empty string if none.
func findFirstExistingDir(paths []string) string {
	dirs := findExistingDirs(paths)
	if len(dirs) > 0 {
		return dirs[0]
	}
	return ""
}

func validPluginDirectoryName(name string) bool {
	return filepath.IsLocal(name) && name != "." && !strings.ContainsAny(name, "/\\\x00")
}

// findPluginDir locates an installed plugin by name across all search paths.
// Tries the exact name first, then the short name (without "awf-plugin-" prefix)
// to handle the mismatch between manifest names and install directory names.
// Returns the full path to the plugin directory, or empty string if not found.
func findPluginDir(paths []string, name string) string {
	candidates := []string{name}
	if short := extractPluginName(name); short != name {
		candidates = append(candidates, short)
	}

	for _, dir := range findExistingDirs(paths) {
		for _, candidate := range candidates {
			if !validPluginDirectoryName(candidate) {
				continue
			}
			pluginDir := filepath.Join(dir, candidate)
			if info, err := os.Stat(pluginDir); err == nil && info.IsDir() {
				return pluginDir
			}
		}
	}
	return ""
}

// resolvePluginStateName returns the name used in the state store for a plugin.
// Tries the exact name first, then the short name (without "awf-plugin-" prefix).
func resolvePluginStateName(getName func(string) map[string]any, name string) string {
	if data := getName(name); data != nil {
		return name
	}
	if short := extractPluginName(name); short != name {
		if data := getName(short); data != nil {
			return short
		}
	}
	return name
}

// registerBuiltins registers the built-in operation providers into the plugin service.
// Uses version as the synthesized manifest version for each built-in entry.
func registerBuiltins(svc *application.PluginService, version string) {
	svc.RegisterBuiltin("github", "GitHub operation provider", version, []string{
		"github.get_issue",
		"github.get_pr",
		"github.create_pr",
		"github.create_issue",
		"github.add_labels",
		"github.list_comments",
		"github.add_comment",
		"github.batch",
	})
	svc.RegisterBuiltin("notify", "Notification operation provider", version, []string{
		"notify.send",
	})
	svc.RegisterBuiltin("http", "HTTP operation provider", version, []string{
		"http.request",
	})
}
