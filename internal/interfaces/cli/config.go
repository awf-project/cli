package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/analyzer"
	"github.com/awf-project/cli/internal/infrastructure/expression"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/awf-project/cli/internal/infrastructure/skills"
	"github.com/awf-project/cli/internal/infrastructure/store"
	infraTranscript "github.com/awf-project/cli/internal/infrastructure/transcript"
	"github.com/awf-project/cli/internal/infrastructure/workflowpkg"
	"github.com/awf-project/cli/internal/infrastructure/xdg"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
)

// OutputMode defines how command output is displayed.
type OutputMode int

const (
	OutputSilent    OutputMode = iota // default: no streaming
	OutputStreaming                   // real-time prefixed output
	OutputBuffered                    // show after completion
)

func (m OutputMode) String() string {
	switch m {
	case OutputSilent:
		return "silent"
	case OutputStreaming:
		return "streaming"
	case OutputBuffered:
		return "buffered"
	default:
		return "unknown"
	}
}

// ParseOutputMode parses a string to OutputMode.
func ParseOutputMode(s string) (OutputMode, error) {
	switch s {
	case "silent":
		return OutputSilent, nil
	case "streaming":
		return OutputStreaming, nil
	case "buffered":
		return OutputBuffered, nil
	default:
		return OutputSilent, fmt.Errorf("invalid output mode: %s (valid: silent, streaming, buffered)", s)
	}
}

// Config holds CLI configuration.
type Config struct {
	ExecutionSetupOptions []application.SetupOption
	// ObserveHTTPRegistry receives the shared session registry before serve starts listening.
	ObserveHTTPRegistry     func(*application.SessionRegistry)
	CommandExecutor         ports.CommandExecutor
	DiscoveredOperations    ports.OperationProvider
	pluginSystemInitializer PluginSystemInitializer
	Verbose                 bool
	Quiet                   bool
	NoColor                 bool
	NoHints                 bool
	OutputMode              OutputMode
	OutputFormat            ui.OutputFormat
	LogLevel                string
	ConfigPath              string
	StoragePath             string
	PluginsDir              string // Override plugin discovery directory (empty = use BuildPluginPaths)
	OtelExporter            string
	OtelServiceName         string
	OtelProfile             string
	Facade                  ports.WorkflowFacade // nil until wired via NewRootCommandWithFacade or main.go
	SchemaFacade            ports.SchemaFacade
	commandCleanup          func()
}

type facadeBuilder func(*Config) (ports.WorkflowFacade, func())

type validationFacadeBuilder func(*Config) (ports.WorkflowFacade, func(), error)

// validationFacadeDependencies are per-construction resource boundaries. They
// make lifecycle verification deterministic without mutable package test hooks.
type validationFacadeDependencies struct {
	initPlugins func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error)
	openHistory func(string) (ports.HistoryStore, error)
}

type emptyPluginSchemaProvider struct{}

func (emptyPluginSchemaProvider) ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	return []schema.PluginSchema{}, []schema.Diagnostic{}, nil
}

// DefaultConfig returns default configuration.
func DefaultConfig() *Config {
	return &Config{
		Verbose:         false,
		Quiet:           false,
		NoColor:         false,
		NoHints:         false,
		OutputMode:      OutputSilent,
		OutputFormat:    ui.FormatText,
		LogLevel:        "info",
		ConfigPath:      "",
		StoragePath:     xdg.AWFDataDir(),
		OtelServiceName: "awf",
	}
}

// BuildWorkflowPaths returns the workflow paths in priority order:
// 1. AWF_WORKFLOWS_PATH env var
// 2. ./.awf/workflows/ (local project)
// 3. $XDG_CONFIG_HOME/awf/workflows/ (global)
func BuildWorkflowPaths() []repository.SourcedPath {
	var paths []repository.SourcedPath

	// 1. Environment variable (highest priority)
	if envPath := os.Getenv("AWF_WORKFLOWS_PATH"); envPath != "" {
		paths = append(paths, repository.SourcedPath{
			Path:   envPath,
			Source: repository.SourceEnv,
		})
	}

	// 2. Local project directory and 3. Global XDG directory (lowest priority)
	paths = append(
		paths,
		repository.SourcedPath{
			Path:   xdg.LocalWorkflowsDir(),
			Source: repository.SourceLocal,
		},
		repository.SourcedPath{
			Path:   xdg.AWFWorkflowsDir(),
			Source: repository.SourceGlobal,
		},
	)

	return paths
}

// NewWorkflowRepository creates a CompositeRepository with standard paths
func NewWorkflowRepository() *repository.CompositeRepository {
	return repository.NewCompositeRepository(BuildWorkflowPaths())
}

func newWorkflowRepositoryForIdentifier(identifier string) (repo *repository.CompositeRepository, workflowName string) {
	if !isExistingWorkflowFile(identifier) {
		return NewWorkflowRepository(), identifier
	}

	cleaned := filepath.Clean(identifier)
	return repository.NewCompositeRepository([]repository.SourcedPath{
		{Path: filepath.Dir(cleaned), Source: repository.SourceLocal},
	}), filepath.Base(cleaned)
}

// The resolver and service must use the same search paths. Only schema commands
// supply a service logger; read commands still log through their dependencies.
func newFacadeWorkflowService(
	serviceLogger, logger ports.Logger,
	operations ports.OperationProvider,
	plugins *PluginSystemResult,
) (*application.WorkflowService, *application.Resolver) {
	repo := NewWorkflowRepository()
	discoverer := workflowpkg.NewPackDiscovererAdapter(workflowPackSearchDirs())
	service := application.NewWorkflowService(repo, nil, nil, serviceLogger, expression.NewExprValidator())
	service.SetPackDiscoverer(discoverer)
	service.SetTemplateAnalyzer(analyzer.NewInterpolationAnalyzer())
	service.SetPluginOperationProvider(operations)
	if plugins != nil && plugins.RPCManager != nil {
		service.SetValidatorProvider(plugins.RPCManager.ValidatorProvider(0))
		service.SetStepTypeProvider(plugins.RPCManager.StepTypeProvider(logger))
	}
	service.SetSkillRepository(skills.NewFilesystemSkillRepository(logger))
	service.SetAgentPluginRegistry(agents.NewClaudePluginRegistry())
	if plugins != nil && plugins.Service != nil {
		service.SetPluginVersionLookup(plugins.Service)
	}
	return service, application.NewResolver(discoverer, repo)
}

func newReadAdapter(
	history ports.HistoryStore,
	logger ports.Logger,
	operations ports.OperationProvider,
	plugins *PluginSystemResult,
) *application.Adapter {
	service, resolver := newFacadeWorkflowService(nil, logger, operations, plugins)
	return application.NewAdapter(
		service,
		&application.ExecutionService{},
		application.NewHistoryService(history, logger),
		resolver,
		infraTranscript.NewNopRecorder(),
		application.NewSessionRegistry(),
	)
}

// buildFacade constructs the plugin-free facade used by ordinary read commands and
// validate --skip-plugins. Execution paths build their own run-capable facade.
func buildFacade(cfg *Config) (facade ports.WorkflowFacade, cleanup func()) {
	noop := func() {}

	// Validate builtins against the same schemas and notification defaults used by execution.
	logger := ports.NopLogger{}
	projectCfg, configErr := loadProjectConfig(logger)
	if configErr != nil {
		return nil, noop
	}
	builtins := application.NewBuiltinOperationProvider(
		logger, application.NotifyConfig{DefaultBackend: projectCfg.Notify.DefaultBackend},
	)
	historyStore, err := store.NewSQLiteHistoryStore(filepath.Join(cfg.StoragePath, "history.db"))
	if err != nil {
		return nil, noop
	}
	adapter := newReadAdapter(historyStore, &cliLogger{silent: cfg.Quiet}, builtins, nil)
	return adapter, func() { _ = historyStore.Close() }
}

func buildValidationFacade(cfg *Config) (ports.WorkflowFacade, func(), error) {
	return buildValidationFacadeWithDependencies(cfg, validationFacadeDependencies{
		initPlugins: initPluginSystem,
		openHistory: func(path string) (ports.HistoryStore, error) {
			return store.NewSQLiteHistoryStore(path)
		},
	})
}

func buildValidationFacadeWithDependencies(cfg *Config, deps validationFacadeDependencies) (ports.WorkflowFacade, func(), error) {
	noop := func() {}
	logger := &cliLogger{
		formatter: ui.NewFormatter(os.Stderr, ui.FormatOptions{
			Verbose: cfg.Verbose,
			Quiet:   cfg.Quiet,
			NoColor: cfg.NoColor,
		}),
		verbose: cfg.Verbose,
		silent:  cfg.Quiet,
	}
	plugins, err := deps.initPlugins(context.Background(), cfg, logger)
	if err != nil {
		return nil, noop, err
	}

	pluginCleanup := plugins.Cleanup
	if pluginCleanup == nil {
		pluginCleanup = noop
	}
	if _, configErr := loadProjectConfig(logger); configErr != nil {
		pluginCleanup()
		return nil, noop, configErr
	}
	historyStore, err := deps.openHistory(filepath.Join(cfg.StoragePath, "history.db"))
	if err != nil {
		pluginCleanup()
		return nil, noop, err
	}

	operations := buildValidationOperationProvider(plugins.Service, plugins.Manager, logger)
	adapter := newReadAdapter(historyStore, logger, operations, plugins)
	cleanup := sync.OnceFunc(func() {
		pluginCleanup()
		_ = historyStore.Close()
	})
	return adapter, cleanup, nil
}

func buildSchemaFacade(
	ctx context.Context,
	cfg *Config,
	logger ports.Logger,
) (ports.SchemaFacade, func(), error) {
	noop := func() {}
	plugins, err := initSchemaPluginSystem(ctx, cfg, logger)
	cleanup := noop
	if plugins != nil && plugins.Cleanup != nil {
		cleanup = sync.OnceFunc(plugins.Cleanup)
	}
	if err != nil {
		cleanup()
		return nil, cleanup, err
	}

	service, err := newCLISchemaService(cfg, logger, plugins)
	if err != nil {
		cleanup()
		return nil, noop, err
	}
	return service, cleanup, nil
}

func newCLISchemaService(cfg *Config, logger ports.Logger, plugins *PluginSystemResult) (*application.SchemaService, error) {
	catalog, err := repository.NewEmbeddedSchemaCatalogue(schemaHostVersion())
	if err != nil {
		return nil, err
	}
	operations := buildValidationOperationProvider(plugins.Service, discoveredOperationProvider(cfg, plugins), logger)
	workflowService, _ := newFacadeWorkflowService(logger, logger, operations, plugins)
	var pluginSchemas ports.PluginSchemaProvider = emptyPluginSchemaProvider{}
	if plugins.RPCManager != nil {
		pluginSchemas = plugins.RPCManager
	}
	return application.NewSchemaService(
		catalog,
		repository.NewYAMLWorkflowSchemaInterpreter(),
		pluginSchemas,
		repository.NewRawYAMLWorkflowRepository(),
		workflowService,
	)
}

func initSchemaPluginSystem(
	ctx context.Context,
	cfg *Config,
	logger ports.Logger,
) (*PluginSystemResult, error) {
	if cfg.pluginSystemInitializer != nil {
		return cfg.pluginSystemInitializer(ctx, cfg, logger)
	}
	result, err := infrastructurePlugin.InitSystem(
		ctx,
		getPluginSearchPaths(cfg),
		infrastructurePlugin.PluginStateDirectory(cfg.StoragePath),
		schemaHostVersion(),
		logger,
	)
	if err != nil {
		return nil, err
	}
	registerBuiltins(result.Service, Version)
	plugins := &PluginSystemResult{
		Service: result.Service, Manager: result.Manager, RPCManager: result.RPCManager,
		StateStore: result.StateStore, Cleanup: result.Cleanup,
	}
	if result.EventBus != nil {
		plugins.EventPublisher = result.EventBus
	}
	return plugins, nil
}

func schemaHostVersion() string {
	if strings.HasPrefix(Version, "dev") || strings.Contains(Version, "dirty") {
		return "0.14.0"
	}
	if strings.HasPrefix(effectiveCLIVersion(), "999.") {
		return "0.14.0"
	}
	return Version
}

// BuildPromptPaths returns the prompt paths in priority order:
// 1. ./.awf/prompts/ (local project)
// 2. $XDG_CONFIG_HOME/awf/prompts/ (global)
func BuildPromptPaths() []repository.SourcedPath {
	var paths []repository.SourcedPath

	// 1. Environment variable (highest priority)
	if envPath := os.Getenv("AWF_PROMPTS_PATH"); envPath != "" {
		paths = append(paths, repository.SourcedPath{
			Path:   envPath,
			Source: repository.SourceEnv,
		})
	}

	// 2. Local project directory and 3. Global XDG directory (lowest priority)
	paths = append(
		paths,
		repository.SourcedPath{
			Path:   xdg.LocalPromptsDir(),
			Source: repository.SourceLocal,
		},
		repository.SourcedPath{
			Path:   xdg.AWFPromptsDir(),
			Source: repository.SourceGlobal,
		},
	)

	return paths
}

// BuildPluginPaths returns plugin paths in priority order:
// 1. AWF_PLUGINS_PATH env var
// 2. ./.awf/plugins/ (local project)
// 3. $XDG_DATA_HOME/awf/plugins/ (global)
func BuildPluginPaths() []repository.SourcedPath {
	// Environment variable is exclusive — overrides local + global paths
	if envPath := os.Getenv("AWF_PLUGINS_PATH"); envPath != "" {
		return []repository.SourcedPath{
			{Path: envPath, Source: repository.SourceEnv},
		}
	}

	// Local project directory (highest priority) + Global XDG data directory
	return []repository.SourcedPath{
		{Path: xdg.LocalPluginsDir(), Source: repository.SourceLocal},
		{Path: xdg.AWFPluginsDir(), Source: repository.SourceGlobal},
	}
}
