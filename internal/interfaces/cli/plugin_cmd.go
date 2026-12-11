package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/awf-project/cli/internal/infrastructure/xdg"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/awf-project/cli/pkg/httpx"
	registry "github.com/awf-project/cli/pkg/registry"
	"github.com/spf13/cobra"
)

func newPluginCommand(cfg *Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugin",
		Short: "Manage AWF plugins",
		Long: `Manage AWF plugins: list, enable, and disable plugins.

Plugins extend AWF functionality by providing custom operations,
commands, and validators.

Examples:
  awf plugin list
  awf plugin enable slack-notifier
  awf plugin disable slack-notifier`,
		Aliases: []string{"plugins"},
	}

	cmd.AddCommand(newPluginListCommand(cfg))
	cmd.AddCommand(newPluginEnableCommand(cfg))
	cmd.AddCommand(newPluginDisableCommand(cfg))
	cmd.AddCommand(newPluginInstallCommand(cfg))
	cmd.AddCommand(newPluginInitCommand())
	cmd.AddCommand(newPluginUpdateCommand(cfg))
	cmd.AddCommand(newPluginRemoveCommand(cfg))
	cmd.AddCommand(newPluginSearchCommand(cfg))
	cmd.AddCommand(newPluginVerifyCommand(cfg))

	return cmd
}

type pluginListFlags struct {
	operations bool
	details    bool
	stepTypes  bool
	validators bool
}

func newPluginListCommand(cfg *Config) *cobra.Command {
	var flags pluginListFlags

	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List all available plugins",
		Long:    "Display all discovered plugins with their status and capabilities.",
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginList(cmd, cfg, flags)
		},
	}

	cmd.Flags().BoolVar(&flags.operations, "operations", false, "List operations provided by each plugin")
	cmd.Flags().BoolVar(&flags.details, "details", false, "List all capabilities (operations, step types, validators)")
	cmd.Flags().BoolVar(&flags.stepTypes, "step-types", false, "List step types provided by each plugin")
	cmd.Flags().BoolVar(&flags.validators, "validators", false, "List validator plugins")

	return cmd
}

func newPluginEnableCommand(cfg *Config) *cobra.Command {
	return &cobra.Command{
		Use:   "enable <plugin-name>",
		Short: "Enable a plugin",
		Long: `Enable a plugin by name. The plugin will be loaded and initialized
on next workflow execution or application startup.

Examples:
  awf plugin enable slack-notifier`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginEnable(cmd, cfg, args[0])
		},
	}
}

func newPluginDisableCommand(cfg *Config) *cobra.Command {
	return &cobra.Command{
		Use:   "disable <plugin-name>",
		Short: "Disable a plugin",
		Long: `Disable a plugin by name. The plugin will be shut down if running
and will not be loaded on next startup.

Examples:
  awf plugin disable slack-notifier`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginDisable(cmd, cfg, args[0])
		},
	}
}

func runPluginList(cmd *cobra.Command, cfg *Config, flags pluginListFlags) error {
	// Validate mutual exclusivity
	setCount := 0
	for _, set := range []bool{flags.operations, flags.details, flags.stepTypes, flags.validators} {
		if set {
			setCount++
		}
	}
	if setCount > 1 {
		return fmt.Errorf("flags --operations, --details, --step-types, and --validators are mutually exclusive")
	}

	ctx := context.Background()
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)

	// --validators doesn't need gRPC; others with detail flags do
	needsGRPC := flags.operations || flags.details || flags.stepTypes

	var result *PluginSystemResult
	var err error
	if needsGRPC {
		result, err = initPluginSystem(ctx, cfg, nil)
		if result != nil {
			defer result.Cleanup()
		}
	} else {
		result, err = initPluginSystemReadOnly(ctx, cfg)
	}
	if err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitSystem)
		}
		return fmt.Errorf("failed to initialize plugin system: %w", err)
	}

	plugins := result.Service.ListPlugins()
	disabledNames := result.Service.ListDisabledPlugins()

	infos := make([]ui.PluginInfo, 0, len(plugins)+len(disabledNames))

	for _, p := range plugins {
		if p.Manifest == nil {
			continue
		}
		enabled := result.Service.IsPluginEnabled(p.Manifest.Name)
		var sourceStr string
		dirName := filepath.Base(p.Path)
		if sd := result.StateStore.GetSourceData(p.Manifest.Name); sd != nil {
			if repo, ok := sd["repository"].(string); ok {
				sourceStr = repo
			}
		} else if sd := result.StateStore.GetSourceData(dirName); sd != nil {
			if repo, ok := sd["repository"].(string); ok {
				sourceStr = repo
			}
		}

		infos = append(infos, ui.PluginInfo{
			Name:         p.Manifest.Name,
			Type:         string(p.Type),
			Version:      p.Manifest.Version,
			Description:  p.Manifest.Description,
			Status:       string(p.Status),
			Enabled:      enabled,
			Capabilities: p.Manifest.Capabilities,
			Operations:   p.Operations,
			StepTypes:    p.StepTypes,
			Source:       sourceStr,
		})
	}

	// Add disabled plugins that weren't discovered
	existingNames := make(map[string]struct{})
	for i := range infos {
		existingNames[infos[i].Name] = struct{}{}
	}
	for _, name := range disabledNames {
		if _, exists := existingNames[name]; !exists {
			infos = append(infos, ui.PluginInfo{
				Name:    name,
				Status:  "not_found",
				Enabled: false,
			})
		}
	}

	switch {
	case flags.operations:
		return writer.WriteOperations(buildNamedEntries(infos, func(p ui.PluginInfo) []string { return p.Operations }))
	case flags.stepTypes:
		return writer.WriteStepTypes(buildNamedEntries(infos, func(p ui.PluginInfo) []string { return p.StepTypes }))
	case flags.validators:
		return writer.WriteValidators(buildValidatorEntries(infos))
	case flags.details:
		return writer.WriteCapabilities(buildCapabilityEntries(infos))
	default:
		return writer.WritePlugins(infos)
	}
}

func buildNamedEntries(infos []ui.PluginInfo, getNames func(ui.PluginInfo) []string) []ui.OperationEntry {
	var entries []ui.OperationEntry
	for i := range infos {
		for _, name := range getNames(infos[i]) {
			entries = append(entries, ui.OperationEntry{Name: name, Plugin: infos[i].Name})
		}
	}
	return entries
}

func buildValidatorEntries(infos []ui.PluginInfo) []ui.ValidatorEntry {
	var entries []ui.ValidatorEntry
	for i := range infos {
		for _, cap := range infos[i].Capabilities {
			if cap == "validators" {
				entries = append(entries, ui.ValidatorEntry{
					Name:        infos[i].Name,
					Description: infos[i].Description,
				})
				break
			}
		}
	}
	return entries
}

func buildCapabilityEntries(infos []ui.PluginInfo) []ui.CapabilityEntry {
	var entries []ui.CapabilityEntry
	for i := range infos {
		for _, opName := range infos[i].Operations {
			entries = append(entries, ui.CapabilityEntry{Type: "operation", Name: opName, Plugin: infos[i].Name})
		}
		for _, stName := range infos[i].StepTypes {
			entries = append(entries, ui.CapabilityEntry{Type: "step_type", Name: stName, Plugin: infos[i].Name})
		}
		for _, cap := range infos[i].Capabilities {
			if cap == "validators" {
				entries = append(entries, ui.CapabilityEntry{Type: "validator", Name: infos[i].Name, Plugin: infos[i].Name})
				break
			}
		}
	}
	return entries
}

func runPluginEnable(cmd *cobra.Command, cfg *Config, name string) error {
	ctx := cmd.Context()
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	lock, lockErr := infrastructurePlugin.LockPluginInstallState(ctx, infrastructurePlugin.PluginStateDirectory(cfg.StoragePath))
	if lockErr != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(lockErr, ExitSystem)
		}
		return fmt.Errorf("lock plugin state: %w", lockErr)
	}
	defer func() { _ = lock.Close() }()

	result, err := initPluginSystemReadOnly(ctx, cfg)
	if err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitSystem)
		}
		return fmt.Errorf("failed to initialize plugin system: %w", err)
	}

	resolvedName := name
	if _, found := result.Service.GetPlugin(name); !found {
		if short := extractPluginName(name); short != name {
			if _, found := result.Service.GetPlugin(short); found {
				resolvedName = short
			}
		}
	}

	if err := result.Service.EnablePlugin(ctx, resolvedName); err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitUser)
		}
		return fmt.Errorf("failed to enable plugin %q: %w", resolvedName, err)
	}

	// Save state
	if err := result.Service.SaveState(ctx); err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitSystem)
		}
		return fmt.Errorf("failed to save plugin state: %w", err)
	}

	if writer.IsJSONFormat() {
		return writer.WriteJSON(map[string]any{
			"name":    resolvedName,
			"enabled": true,
		})
	}

	formatter.Success(fmt.Sprintf("Plugin %q enabled", resolvedName))
	return nil
}

func runPluginDisable(cmd *cobra.Command, cfg *Config, name string) error {
	ctx := cmd.Context()
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	lock, lockErr := infrastructurePlugin.LockPluginInstallState(ctx, infrastructurePlugin.PluginStateDirectory(cfg.StoragePath))
	if lockErr != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(lockErr, ExitSystem)
		}
		return fmt.Errorf("lock plugin state: %w", lockErr)
	}
	defer func() { _ = lock.Close() }()

	result, err := initPluginSystemReadOnly(ctx, cfg)
	if err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitSystem)
		}
		return fmt.Errorf("failed to initialize plugin system: %w", err)
	}

	// Disable the plugin
	if err := result.Service.DisablePlugin(ctx, name); err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitUser)
		}
		return fmt.Errorf("failed to disable plugin %q: %w", name, err)
	}

	// Save state
	if err := result.Service.SaveState(ctx); err != nil {
		if writer.IsJSONFormat() {
			return writer.WriteError(err, ExitSystem)
		}
		return fmt.Errorf("failed to save plugin state: %w", err)
	}

	if writer.IsJSONFormat() {
		return writer.WriteJSON(map[string]any{
			"plugin":  name,
			"enabled": false,
		})
	}

	formatter.Success(fmt.Sprintf("Plugin %q disabled", name))
	return nil
}

// initPluginSystemReadOnly initializes the plugin system without starting plugins.
// Used by CLI commands that only need to query plugin state.
func initPluginSystemReadOnly(ctx context.Context, cfg *Config) (*PluginSystemResult, error) {
	// Get plugin paths
	pluginPaths := getPluginSearchPaths(cfg)

	// Find all existing plugin directories
	pluginsDirs := findExistingDirs(pluginPaths)

	// Create state store for plugin enable/disable persistence
	stateStorePath := infrastructurePlugin.PluginStateDirectory(cfg.StoragePath)
	stateStore := infrastructurePlugin.NewJSONPluginStateStore(stateStorePath)

	if err := stateStore.LoadForRuntime(ctx); err != nil {
		return nil, fmt.Errorf("load plugin state: %w", err)
	}

	// If no plugins directory exists, return a stub service
	if len(pluginsDirs) == 0 {
		service := application.NewPluginService(nil, stateStore, nil)
		registerBuiltins(service, Version)
		return &PluginSystemResult{
			Service:    service,
			StateStore: stateStore,
			Cleanup:    func() {},
		}, nil
	}

	// Initialize plugin infrastructure (discovery only, no startup)
	parser := infrastructurePlugin.NewManifestParser()
	loader := infrastructurePlugin.NewFileSystemLoader(parser)
	manager := infrastructurePlugin.NewRPCPluginManager(loader)
	manager.SetPluginsDirs(pluginsDirs)

	// Discover plugins without loading/initializing them (non-fatal: we can still show state store info)
	//nolint:errcheck,gosec // Non-fatal error: can still show state store info
	manager.Discover(ctx)

	// Create the plugin service
	service := application.NewPluginService(manager, stateStore, nil)
	registerBuiltins(service, Version)

	return &PluginSystemResult{
		Service:    service,
		StateStore: stateStore,
		Cleanup:    func() {},
	}, nil
}

type installOptions struct {
	preRelease bool
	force      bool
	global     bool
}

type installState interface {
	LoadForRuntime(context.Context) error
	SetSourceData(context.Context, string, map[string]any) error
	SetInstallationChecksum(string, string, string) error
	IsEnabled(string) bool
	Save(context.Context) error
}

type pluginInstallDeps struct {
	newInstaller func(httpx.HTTPDoer) *infrastructurePlugin.PluginInstaller
	newState     func(string) installState
	writeResult  func(ui.PluginInstallResult) error
}

type pluginInstallSource struct {
	Repository string
	Target     exactReleaseTarget
}

func newPluginInstallCommand(cfg *Config) *cobra.Command {
	var opts installOptions

	cmd := &cobra.Command{
		Use:   "install <owner/repo[@version]>",
		Short: "Install a plugin from GitHub releases",
		Long: `Install a plugin from a GitHub repository using the owner/repo format.

The plugin binary is downloaded, checksum-verified, extracted, and installed
atomically. The plugin is enabled automatically after installation.

AWF_PLUGINS_PATH controls runtime discovery and can exclude a global installation from loading.

Examples:
  awf plugin install myorg/awf-plugin-jira
  awf plugin install myorg/awf-plugin-jira@1.2.3
  awf plugin install myorg/awf-plugin-jira --pre-release
  awf plugin install myorg/awf-plugin-jira --force
  awf plugin install myorg/awf-plugin-jira --global`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runPluginInstall(cmd, cfg, args[0], opts); err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)
				return writeErrorAndExit(writer, err, categorizeError(err))
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&opts.preRelease, "pre-release", false, "include pre-release versions")
	cmd.Flags().BoolVar(&opts.force, "force", false, "overwrite existing installation")
	cmd.Flags().BoolVar(&opts.global, "global", false, "install to the global XDG plugin directory")

	return cmd
}

func parsePluginInstallSource(source string) (pluginInstallSource, error) {
	repositoryName, target, err := parseInstallReleaseTarget(source)
	if err != nil {
		return pluginInstallSource{}, err
	}

	return pluginInstallSource{Repository: repositoryName, Target: target}, nil
}

func selectPluginInstallDestination(cfg *Config, global bool) repository.SourcedPath {
	if global {
		return repository.SourcedPath{Path: xdg.AWFPluginsDir(), Source: repository.SourceGlobal}
	}
	if cfg.PluginsDir != "" {
		return repository.SourcedPath{Path: cfg.PluginsDir, Source: repository.SourceEnv}
	}

	paths := BuildPluginPaths()
	for _, path := range paths {
		if info, err := os.Stat(path.Path); err == nil && info.IsDir() {
			return path
		}
	}
	return paths[0]
}

func runPluginInstallWithDeps(
	cmd *cobra.Command,
	cfg *Config,
	source string,
	opts installOptions,
	deps pluginInstallDeps,
) error {
	parsedSource, parseErr := parsePluginInstallSource(source)
	if parseErr != nil {
		return parseErr
	}
	if validateErr := registry.ValidateOwnerRepo(parsedSource.Repository); validateErr != nil {
		return validateErr
	}

	owner, repo, _ := strings.Cut(parsedSource.Repository, "/")
	ownerRepo := owner + "/" + repo
	pluginName := extractPluginName(repo)
	if !validPluginDirectoryName(pluginName) {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			fmt.Sprintf("plugin %q does not derive a valid installation name", pluginName),
			nil,
			nil,
		)
	}
	destination := selectPluginInstallDestination(cfg, opts.global)
	pluginDir := filepath.Join(destination.Path, pluginName)

	if !opts.force {
		if _, statErr := os.Stat(pluginDir); statErr == nil {
			return domainerrors.NewUserError(
				domainerrors.ErrorCodeUserInputValidationFailed,
				fmt.Sprintf("plugin %q is already installed; use --force to reinstall", pluginName),
				nil,
				nil,
			)
		}
	}

	if mkdirErr := os.MkdirAll(destination.Path, 0o750); mkdirErr != nil { //nolint:gosec // G301: plugin roots are intentionally owner-writable.
		code := domainerrors.ErrorCodeSystemIOWriteFailed
		if os.IsPermission(mkdirErr) {
			code = domainerrors.ErrorCodeSystemIOPermissionDenied
		}
		return projectPluginInstallError(domainerrors.NewSystemError(
			code,
			"failed to prepare plugin installation directory",
			nil,
			httpx.RedactError(mkdirErr),
		))
	}

	ctx := cmd.Context()
	doer := registry.NewGitHubAPIDoer(os.Getenv("GITHUB_API_URL"), http.DefaultClient)
	githubClient := registry.NewGitHubReleaseClient(doer)
	releases, err := githubClient.ListReleases(ctx, ownerRepo)
	if err != nil {
		return projectPluginInstallError(domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOReadFailed,
			"failed to fetch plugin releases",
			nil,
			httpx.RedactError(err),
		))
	}
	if len(releases) == 0 {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			"no plugin releases found",
			nil,
			nil,
		)
	}

	release, err := selectExactRelease(releases, parsedSource.Target, opts.preRelease)
	if err != nil {
		return projectPluginInstallError(domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			pluginReleaseResolutionMessage(ownerRepo, parsedSource.Target),
			nil,
			httpx.RedactError(err),
		))
	}
	asset, err := registry.FindPlatformAsset(release.Assets, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return projectPluginInstallError(domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			"plugin release does not contain a compatible asset",
			nil,
			httpx.RedactError(err),
		))
	}
	checksumURL := findChecksumURL(release.Assets)
	if checksumURL == "" {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			"plugin release does not contain a checksum file",
			nil,
			nil,
		)
	}
	checksumData, err := registry.Download(ctx, doer, checksumURL)
	if err != nil {
		return projectPluginInstallError(domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOReadFailed,
			"failed to download plugin checksum file",
			nil,
			httpx.RedactError(err),
		))
	}
	checksum := registry.ExtractChecksumForAsset(string(checksumData), asset.Name)
	if checksum == "" {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserInputValidationFailed,
			"plugin checksum is missing from the release checksum file",
			nil,
			nil,
		)
	}

	installer := deps.newInstaller(doer)
	prepared, err := installer.PrepareInstall(ctx, asset.DownloadURL, checksum, pluginDir)
	if err != nil {
		code := domainerrors.ErrorCodeSystemIOWriteFailed
		if os.IsPermission(err) {
			code = domainerrors.ErrorCodeSystemIOPermissionDenied
		}
		return projectPluginInstallError(domainerrors.NewSystemError(
			code,
			"failed to prepare plugin installation",
			nil,
			httpx.RedactError(err),
		))
	}

	now := time.Now().UTC()
	sourceData, err := infrastructurePlugin.SourceDataFromPluginSource(infrastructurePlugin.PluginSource{
		Repository:  ownerRepo,
		Version:     release.TagName,
		InstalledAt: now,
		UpdatedAt:   now,
	})
	if err != nil {
		return projectPluginInstallError(domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"failed to prepare plugin source metadata",
			nil,
			httpx.RedactError(err),
		))
	}

	enabled := true
	commitErr := prepared.Commit(ctx, opts.force, func(finalizeCtx context.Context) error {
		stateEnabled, stateErr := finalizePluginInstallState(
			finalizeCtx,
			infrastructurePlugin.PluginStateDirectory(cfg.StoragePath),
			pluginName,
			infrastructurePlugin.PluginBinaryPath(pluginDir),
			sourceData,
			prepared.BinaryChecksum(),
			deps.newState,
		)
		if stateErr != nil {
			return stateErr
		}
		enabled = stateEnabled
		return nil
	})
	if commitErr != nil {
		return projectPluginInstallError(commitErr)
	}

	if err := deps.writeResult(ui.PluginInstallResult{
		Plugin:      pluginName,
		Version:     release.TagName,
		Scope:       destination.Source,
		Destination: pluginDir,
		Enabled:     enabled,
	}); err != nil {
		return projectPluginInstallError(domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"plugin installed but the result could not be written",
			nil,
			httpx.RedactError(err),
		))
	}
	return nil
}

func finalizePluginInstallState(
	ctx context.Context,
	stateDir string,
	pluginName, binaryPath string,
	sourceData map[string]any,
	checksum string,
	newState func(string) installState,
) (bool, error) {
	lockFile, lockErr := infrastructurePlugin.LockPluginInstallState(ctx, stateDir)
	if lockErr != nil {
		code := domainerrors.ErrorCodeSystemIOWriteFailed
		if os.IsPermission(lockErr) {
			code = domainerrors.ErrorCodeSystemIOPermissionDenied
		}
		return false, domainerrors.NewSystemError(
			code,
			"failed to lock plugin state",
			nil,
			httpx.RedactError(lockErr),
		)
	}
	defer func() { _ = lockFile.Close() }() // Save is the commit point.

	state := newState(stateDir)
	if loadErr := state.LoadForRuntime(ctx); loadErr != nil {
		return false, domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOReadFailed,
			"failed to reload plugin state",
			nil,
			httpx.RedactError(loadErr),
		)
	}
	if setErr := state.SetSourceData(ctx, pluginName, sourceData); setErr != nil {
		return false, domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"failed to update plugin source state",
			nil,
			httpx.RedactError(setErr),
		)
	}
	if setErr := state.SetInstallationChecksum(pluginName, binaryPath, checksum); setErr != nil {
		return false, domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"failed to update plugin checksum state",
			nil,
			httpx.RedactError(setErr),
		)
	}
	enabled := state.IsEnabled(pluginName)
	if saveErr := state.Save(ctx); saveErr != nil {
		return false, domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"failed to save plugin state",
			nil,
			httpx.RedactError(saveErr),
		)
	}
	return enabled, nil
}

func pluginReleaseResolutionMessage(ownerRepo string, target exactReleaseTarget) string {
	if !target.HasVersion {
		return "failed to resolve plugin release version"
	}
	return fmt.Sprintf(
		"failed to resolve version for %s: release version %s not found",
		ownerRepo,
		target.Tag,
	)
}

func projectPluginInstallError(err error) error {
	if err == nil {
		return nil
	}

	var cleanupErr *infrastructurePlugin.CommittedCleanupError
	if errors.As(err, &cleanupErr) {
		return domainerrors.NewSystemError(
			domainerrors.ErrorCodeSystemIOWriteFailed,
			"plugin installed; post-install cleanup requires attention",
			nil,
			httpx.RedactError(err),
		)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return httpx.RedactError(err)
	}

	var structured *domainerrors.StructuredError
	if errors.As(err, &structured) {
		return domainerrors.NewStructuredError(
			structured.Code,
			structured.Message,
			nil,
			httpx.RedactError(err),
		)
	}

	code := domainerrors.ErrorCodeSystemIOWriteFailed
	if os.IsPermission(err) {
		code = domainerrors.ErrorCodeSystemIOPermissionDenied
	}
	return domainerrors.NewSystemError(
		code,
		"plugin installation failed",
		nil,
		httpx.RedactError(err),
	)
}

func newPluginInstallState(path string) installState {
	return infrastructurePlugin.NewJSONPluginStateStore(path)
}

func runPluginInstall(cmd *cobra.Command, cfg *Config, source string, opts installOptions) error {
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)
	return runPluginInstallWithDeps(cmd, cfg, source, opts, pluginInstallDeps{
		newInstaller: func(doer httpx.HTTPDoer) *infrastructurePlugin.PluginInstaller {
			return infrastructurePlugin.NewPluginInstaller(doer)
		},
		newState:    newPluginInstallState,
		writeResult: writer.WritePluginInstallResult,
	})
}

func selectRelease(releases []registry.Release, includePrerelease bool) (registry.Release, error) {
	for _, r := range releases {
		if r.Prerelease && !includePrerelease {
			continue
		}
		return r, nil
	}
	return registry.Release{}, fmt.Errorf("no eligible releases found (includePrerelease=%v)", includePrerelease)
}

// findChecksumURL locates the checksum file URL among release assets.
// Looks for assets named *checksums.txt or SHA256SUMS.
func findChecksumURL(assets []registry.Asset) string {
	for _, a := range assets {
		name := strings.ToLower(a.Name)
		if strings.HasSuffix(name, "checksums.txt") || name == "sha256sums" || strings.HasSuffix(name, "sha256sums.txt") {
			return a.DownloadURL
		}
	}
	return ""
}

func extractPluginName(repo string) string {
	if strings.HasPrefix(repo, "awf-plugin-") {
		return strings.TrimPrefix(repo, "awf-plugin-")
	}
	return repo
}

type updateOptions struct {
	all bool
}

func newPluginUpdateCommand(cfg *Config) *cobra.Command {
	var opts updateOptions

	cmd := &cobra.Command{
		Use:   "update [plugin-name]",
		Short: "Update an installed plugin to the latest version",
		Long: `Update an installed plugin to the latest compatible version.

Use --all to update all externally installed plugins at once.

Examples:
  awf plugin update jira
  awf plugin update jira --pre-release
  awf plugin update --all`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !opts.all {
				return fmt.Errorf("requires a plugin name or --all flag\n\n%s", cmd.UsageString())
			}
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			return runPluginUpdate(cmd, cfg, name, opts)
		},
	}

	cmd.Flags().BoolVar(&opts.all, "all", false, "update all externally installed plugins")

	return cmd
}

func runPluginUpdate(cmd *cobra.Command, cfg *Config, name string, opts updateOptions) error {
	ctx := context.Background()

	if opts.all {
		result, err := initPluginSystemReadOnly(ctx, cfg)
		if err != nil {
			return fmt.Errorf("failed to initialize plugin system: %w", err)
		}

		plugins := result.Service.ListPlugins()
		for _, p := range plugins {
			if p.Type == pluginmodel.PluginTypeBuiltin {
				continue
			}
			if p.Manifest != nil {
				if err := updatePlugin(cmd, cfg, p.Manifest.Name); err != nil {
					return err
				}
			}
		}
		return nil
	}

	return updatePlugin(cmd, cfg, name)
}

func updatePlugin(cmd *cobra.Command, cfg *Config, name string) error {
	ctx := cmd.Context()

	pluginPaths := getPluginSearchPaths(cfg)
	pluginDir := findPluginDir(pluginPaths, name)
	if pluginDir == "" {
		return fmt.Errorf("plugin %q is not installed", name)
	}

	// Load plugin state to retrieve installation source metadata.
	stateStorePath := infrastructurePlugin.PluginStateDirectory(cfg.StoragePath)
	stateStore := infrastructurePlugin.NewJSONPluginStateStore(stateStorePath)
	if err := stateStore.LoadForRuntime(ctx); err != nil {
		return fmt.Errorf("load plugin state: %w", err)
	}

	stateName := resolvePluginStateName(stateStore.GetSourceData, name)
	sourceData := stateStore.GetSourceData(stateName)
	if sourceData == nil {
		return fmt.Errorf("plugin %q was not installed from a remote source and cannot be updated automatically", name)
	}

	source, err := infrastructurePlugin.PluginSourceFromSourceData(sourceData)
	if err != nil {
		return fmt.Errorf("failed to read source metadata for plugin %q: %w", name, err)
	}

	// Fetch latest release from GitHub.
	doer := registry.NewGitHubAPIDoer(os.Getenv("GITHUB_API_URL"), http.DefaultClient)
	githubClient := registry.NewGitHubReleaseClient(doer)

	releases, err := githubClient.ListReleases(ctx, source.Repository)
	if err != nil {
		return fmt.Errorf("failed to fetch releases for %s: %w", source.Repository, err)
	}
	if len(releases) == 0 {
		return fmt.Errorf("no releases found for %s", source.Repository)
	}

	// Select latest stable release (no version constraint, no pre-release).
	release, err := selectRelease(releases, false)
	if err != nil {
		return fmt.Errorf("failed to resolve latest version for %s: %w", source.Repository, err)
	}

	// Compare current installed version against the latest release.
	currentNorm := registry.NormalizeTag(source.Version)
	latestNorm := registry.NormalizeTag(release.TagName)
	if currentNorm == latestNorm {
		fmt.Fprintf(cmd.OutOrStdout(), "Plugin %q is already up to date (version %s)\n", name, release.TagName)
		return nil
	}

	// Locate the platform-specific asset and checksum file.
	asset, err := registry.FindPlatformAsset(release.Assets, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return fmt.Errorf("failed to find platform asset: %w", err)
	}

	checksumURL := findChecksumURL(release.Assets)
	if checksumURL == "" {
		return fmt.Errorf("no checksum file found in release %s", release.TagName)
	}

	checksumData, err := registry.Download(ctx, http.DefaultClient, checksumURL)
	if err != nil {
		return fmt.Errorf("failed to download checksum file: %w", err)
	}

	checksum := registry.ExtractChecksumForAsset(string(checksumData), asset.Name)
	if checksum == "" {
		return fmt.Errorf("checksum for %q not found in checksum file", asset.Name)
	}

	// Shut down gRPC connection before replacing the binary (prevents "text file busy" on Linux).
	// Best-effort: the plugin might not be running, so we only warn on failure.
	result, resultErr := initPluginSystemReadOnly(ctx, cfg)
	if resultErr == nil {
		if shutdownErr := result.Service.ShutdownPlugin(ctx, name); shutdownErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to shutdown plugin %q before update: %v\n", name, shutdownErr)
		}
	}

	previousVersion := source.Version
	source.Version = release.TagName
	source.UpdatedAt = time.Now().UTC()
	updatedSourceData, err := infrastructurePlugin.SourceDataFromPluginSource(source)
	if err != nil {
		return fmt.Errorf("failed to build updated source metadata: %w", err)
	}
	installer := infrastructurePlugin.NewPluginInstaller(doer)
	prepared, err := installer.PrepareInstall(ctx, asset.DownloadURL, checksum, pluginDir)
	if err != nil {
		return projectPluginInstallError(err)
	}
	err = prepared.Commit(ctx, true, func(commitCtx context.Context) error {
		_, stateErr := finalizePluginInstallState(commitCtx, stateStorePath, stateName,
			infrastructurePlugin.PluginBinaryPath(pluginDir), updatedSourceData, prepared.BinaryChecksum(), newPluginInstallState)
		return stateErr
	})
	if err != nil {
		return projectPluginInstallError(err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Updated plugin %q from %s to %s\n", name, previousVersion, release.TagName)
	return nil
}

type removeOptions struct {
	keepData bool
}

func newPluginRemoveCommand(cfg *Config) *cobra.Command {
	var opts removeOptions

	cmd := &cobra.Command{
		Use:   "remove <plugin-name>",
		Short: "Remove an installed plugin",
		Long: `Remove an installed plugin by name. The plugin binary and manifest
are deleted from the plugins directory. Plugin state is also removed.

Use --keep-data to preserve plugin configuration and state.

Examples:
  awf plugin remove jira
  awf plugin remove jira --keep-data`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginRemove(cmd, cfg, args[0], opts)
		},
	}

	cmd.Flags().BoolVar(&opts.keepData, "keep-data", false, "preserve plugin configuration and state")

	return cmd
}

func runPluginRemove(cmd *cobra.Command, cfg *Config, name string, opts removeOptions) error {
	ctx := cmd.Context()

	result, err := initPluginSystemReadOnly(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize plugin system: %w", err)
	}

	// Resolve the plugin name: try exact name, then short name (without "awf-plugin-" prefix).
	// This handles the mismatch between manifest names shown in "plugin list" and internal names.
	resolvedName := name
	if _, found := result.Service.GetPlugin(name); !found {
		if short := extractPluginName(name); short != name {
			if _, found := result.Service.GetPlugin(short); found {
				resolvedName = short
			}
		}
	}

	// Check if plugin is built-in by checking in discovered plugins
	info, found := result.Service.GetPlugin(resolvedName)
	if found && info.Type == pluginmodel.PluginTypeBuiltin {
		errMsg := fmt.Sprintf("error: plugin %q is a built-in provider and cannot be removed; use 'awf plugin disable %s' to disable it\n", resolvedName, resolvedName)
		fmt.Fprint(cmd.ErrOrStderr(), errMsg)
		return fmt.Errorf("cannot remove built-in plugin")
	}

	pluginPaths := getPluginSearchPaths(cfg)
	pluginDir := findPluginDir(pluginPaths, name)
	if pluginDir == "" {
		return fmt.Errorf("plugin %q is not installed", name)
	}

	// Shut down gRPC connection before removing the binary (prevents "text file busy" on Linux).
	// Best-effort: the plugin might not be running, so we only warn on failure.
	if shutdownErr := result.Service.ShutdownPlugin(ctx, resolvedName); shutdownErr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to shutdown plugin %q before removal: %v\n", resolvedName, shutdownErr)
	}

	if !opts.keepData {
		lock, lockErr := infrastructurePlugin.LockPluginInstallState(ctx, result.StateStore.BasePath())
		if lockErr != nil {
			return fmt.Errorf("lock plugin state: %w", lockErr)
		}
		defer func() { _ = lock.Close() }()
		if loadErr := result.StateStore.LoadForRuntime(ctx); loadErr != nil {
			return fmt.Errorf("load plugin state: %w", loadErr)
		}
		stateName := filepath.Base(pluginDir)
		if removeErr := result.StateStore.RemoveInstallationState(ctx, stateName, infrastructurePlugin.PluginBinaryPath(pluginDir)); removeErr != nil {
			return fmt.Errorf("update plugin state: %w", removeErr)
		}
	}

	// Save the in-memory removal only after the directory has been removed.
	if err := os.RemoveAll(pluginDir); err != nil {
		return fmt.Errorf("failed to remove plugin directory: %w", err)
	}

	if !opts.keepData {
		if err := result.StateStore.Save(ctx); err != nil {
			return fmt.Errorf("failed to save plugin state: %w", err)
		}
	}

	return nil
}

type verifyOptions struct {
	update bool
}

func newPluginVerifyCommand(cfg *Config) *cobra.Command {
	var opts verifyOptions

	cmd := &cobra.Command{
		Use:   "verify [plugin-names" + strings.Repeat(".", 3) + "]",
		Short: "Verify checksums of installed plugins",
		Long: `Verify the SHA-256 checksum of installed plugin binaries.

Without arguments: verify all installed plugins.
With arguments: verify the first discovered installation of each named plugin.

Reports PASS, FAIL, or MISSING per plugin. Use --update to recompute
and approve the current binary at each selected installation path. Installations
with the same plugin name can have different trusted checksums.

Examples:
  awf plugin verify
  awf plugin verify jira slack
  awf plugin verify --update`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginVerify(cmd, cfg, args, opts)
		},
	}

	cmd.Flags().BoolVar(&opts.update, "update", false, "recompute and persist checksums from disk")

	return cmd
}

type pluginVerificationTarget struct {
	name string
	dir  string
}

func pluginVerificationTargets(pluginPaths, names []string) []pluginVerificationTarget {
	var targets []pluginVerificationTarget
	if len(names) > 0 {
		for _, name := range names {
			targets = append(targets, pluginVerificationTarget{name: name, dir: findPluginDir(pluginPaths, name)})
		}
		return targets
	}
	for _, dir := range findExistingDirs(pluginPaths) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			binary := infrastructurePlugin.PluginBinaryPath(filepath.Join(dir, e.Name()))
			if _, err := os.Stat(binary); err == nil {
				targets = append(targets, pluginVerificationTarget{name: e.Name(), dir: filepath.Dir(binary)})
			}
		}
	}
	return targets
}

func verifyOnePlugin(cmd *cobra.Command, stateStore *infrastructurePlugin.JSONPluginStateStore, target pluginVerificationTarget, update bool) (updated, failed bool) {
	name, pluginDir := target.name, target.dir
	if pluginDir == "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "error: plugin %q not found\n", name)
		return false, true
	}

	binaryPath := infrastructurePlugin.PluginBinaryPath(pluginDir)
	stateName := filepath.Base(pluginDir)
	binData, err := os.ReadFile(binaryPath) //nolint:gosec // G304: path derived from validated plugin name and controlled pluginDir
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "error: failed to read binary for plugin %q: %v\n", name, err)
		return false, true
	}

	sum := sha256.Sum256(binData)
	actualHash := hex.EncodeToString(sum[:])

	if update {
		if setErr := stateStore.SetInstallationChecksum(stateName, binaryPath, actualHash); setErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "error: failed to update checksum for plugin %q: %v\n", name, setErr)
			return false, true
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%-30s  UPDATED  %s\n", name, actualHash)
		return true, false
	}

	storedHash, exists, lookupErr := stateStore.GetInstallationChecksum(stateName, binaryPath)
	if lookupErr != nil && !errors.Is(lookupErr, infrastructurePlugin.ErrInstallationChecksumMissing) {
		fmt.Fprintf(cmd.ErrOrStderr(), "error: failed to load checksum for plugin %q: %v\n", name, lookupErr)
		return false, true
	}
	if !exists {
		fmt.Fprintf(cmd.OutOrStdout(), "%-30s  MISSING\n", name)
		return false, true
	}
	if actualHash == storedHash {
		fmt.Fprintf(cmd.OutOrStdout(), "%-30s  PASS  %s\n", name, storedHash)
		return false, false
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%-30s  FAIL  expected=%s actual=%s\n", name, storedHash, actualHash)
	return false, true
}

func runPluginVerify(cmd *cobra.Command, cfg *Config, args []string, opts verifyOptions) error {
	ctx := cmd.Context()
	stateDir := infrastructurePlugin.PluginStateDirectory(cfg.StoragePath)
	if opts.update {
		lock, err := infrastructurePlugin.LockPluginInstallState(ctx, stateDir)
		if err != nil {
			return fmt.Errorf("lock plugin state: %w", err)
		}
		defer func() { _ = lock.Close() }()
	}
	stateStore := infrastructurePlugin.NewJSONPluginStateStore(stateDir)
	if err := stateStore.LoadForRuntime(ctx); err != nil {
		return fmt.Errorf("load plugin state: %w", err)
	}

	pluginPaths := getPluginSearchPaths(cfg)

	anyFailed := false
	anyUpdated := false

	for _, target := range pluginVerificationTargets(pluginPaths, args) {
		updated, failed := verifyOnePlugin(cmd, stateStore, target, opts.update)
		if updated {
			anyUpdated = true
		}
		if failed {
			anyFailed = true
		}
	}

	if anyUpdated {
		if saveErr := stateStore.Save(ctx); saveErr != nil {
			return fmt.Errorf("failed to save updated checksums: %w", saveErr)
		}
	}

	if anyFailed {
		return fmt.Errorf("one or more plugins failed verification")
	}
	return nil
}

func newPluginSearchCommand(cfg *Config) *cobra.Command {
	return &cobra.Command{
		Use:   "search [query]",
		Short: "Search for available plugins on GitHub",
		Long: `Search GitHub for AWF plugins by topic or keyword.

Results are repositories tagged with the "awf-plugin" topic.
Use --output=json to get machine-readable output.

Examples:
  awf plugin search
  awf plugin search jira
  awf plugin search --output=json`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := ""
			if len(args) > 0 {
				query = args[0]
			}
			return runPluginSearch(cmd, cfg, query)
		},
	}
}

func runPluginSearch(cmd *cobra.Command, cfg *Config, query string) error {
	ctx := context.Background()

	baseURL := os.Getenv("GITHUB_API_URL")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}

	searchQuery := "topic:awf-plugin"
	if query != "" {
		searchQuery += "+" + url.QueryEscape(query)
	}

	apiURL := fmt.Sprintf("%s/search/repositories?q=%s&sort=stars&order=desc", baseURL, searchQuery)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, http.NoBody) //nolint:gosec // G107: URL from validated env var or hardcoded base
	if err != nil {
		return fmt.Errorf("failed to search plugins: %w", err)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: URL constructed from safe base + escaped query
	if err != nil {
		return fmt.Errorf("failed to search plugins: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		if resp.Header.Get("X-Ratelimit-Remaining") == "0" {
			return fmt.Errorf("GitHub API rate limit exceeded. Set GITHUB_TOKEN for higher limits")
		}
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub search API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return fmt.Errorf("failed to read search results: %w", err)
	}

	var searchResult struct {
		Items []struct {
			FullName    string `json:"full_name"`
			Description string `json:"description"`
			Stars       int    `json:"stargazers_count"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &searchResult); err != nil {
		return fmt.Errorf("failed to parse search results: %w", err)
	}

	if cfg.OutputFormat == ui.FormatJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(searchResult.Items)
	}

	if len(searchResult.Items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No plugins found")
		return nil
	}

	fmt.Fprintf(cmd.OutOrStdout(), "%-40s  %-6s  %s\n", "NAME", "STARS", "DESCRIPTION")
	for _, item := range searchResult.Items {
		desc := item.Description
		if len(desc) > 60 {
			desc = desc[:57] + strings.Repeat(".", 3)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%-40s  %-6d  %s\n", item.FullName, item.Stars, desc)
	}

	return nil
}
