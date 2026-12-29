package application

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"

	"github.com/awf-project/cli/internal/application/tools"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/analyzer"
	infraexpression "github.com/awf-project/cli/internal/infrastructure/expression"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	infraskills "github.com/awf-project/cli/internal/infrastructure/skills"
	infratools "github.com/awf-project/cli/internal/infrastructure/tools"
	"github.com/awf-project/cli/internal/infrastructure/tools/builtins"
	"github.com/awf-project/cli/internal/infrastructure/xdg"
	"github.com/awf-project/cli/pkg/display"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/interpolation"
	githubPlugin "github.com/awf-project/cli/plugins/github"
	httpPlugin "github.com/awf-project/cli/plugins/http"
	notifyPlugin "github.com/awf-project/cli/plugins/notify"
)

// compositeOperationProvider delegates to multiple OperationProvider implementations.
// It mirrors pluginmgr.CompositeOperationProvider but lives here to avoid the import
// cycle caused by pluginmgr/system.go importing the application package.
type compositeOperationProvider struct {
	providers []ports.OperationProvider
}

func (c *compositeOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	for _, p := range c.providers {
		if p == nil {
			continue
		}
		if op, found := p.GetOperation(name); found {
			return op, true
		}
	}
	return nil, false
}

func (c *compositeOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	var result []*pluginmodel.OperationSchema
	for _, p := range c.providers {
		if p == nil {
			continue
		}
		result = append(result, p.ListOperations()...)
	}
	return result
}

func (c *compositeOperationProvider) Execute(ctx context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	for _, p := range c.providers {
		if p == nil {
			continue
		}
		if _, found := p.GetOperation(name); found {
			return p.Execute(ctx, name, inputs)
		}
	}
	return nil, fmt.Errorf("operation not found: %s", name)
}

// PluginStateChecker abstracts plugin enable/disable state lookup.
type PluginStateChecker interface {
	IsPluginEnabled(name string) bool
}

// PluginProviders groups optional plugin-provided capabilities.
type PluginProviders struct {
	Operations          ports.OperationProvider
	Validators          ports.WorkflowValidatorProvider
	StepTypes           ports.StepTypeProvider
	AgentEvaluationHost interface {
		SetAgentEvaluator(ports.AgentEvaluator, ports.PluginEvaluationScopeVerifier, func(string) bool)
	}
}

// NotifyConfig provides notification backend configuration.
type NotifyConfig struct {
	DefaultBackend string
}

// OutputWriterPair holds stdout/stderr writers for streaming mode.
type OutputWriterPair struct {
	Stdout io.Writer
	Stderr io.Writer
}

// SetupOption configures an ExecutionSetup.
type SetupOption func(*setupConfig)

type setupConfig struct {
	httpClientOptions       []httpx.Option
	notifyConfig            NotifyConfig
	pluginChecker           PluginStateChecker
	pluginProviders         PluginProviders
	tracer                  ports.Tracer
	auditWriter             ports.AuditTrailWriter
	recorder                ports.Recorder
	recorderFactory         ports.RecorderFactory
	transcriptDir           string
	projectReference        string
	agentEvaluation         AgentEvaluationSettings
	packName                string
	packResolver            PackWorkflowLoader
	outputWriters           *OutputWriterPair
	stepOutputFactory       StepOutputFactory
	userInputReader         ports.UserInputReader
	historyStore            ports.HistoryStore
	templatePaths           []string
	pluginService           *PluginService
	eventPublisher          ports.EventPublisher
	agentRoleRepo           ports.AgentRoleRepository
	toolProxyCLIExec        ports.CLIExecutor
	httpToolRouterDecorator tools.HTTPToolRouterDecorator
	agentAliases            map[string]agents.Alias
	displayRendererFactory  func(stepID string) display.EventRenderer
}

type AgentEvaluationSettings struct {
	DefaultProvider string
	AllowedPlugins  []string
}

// WithExecutionHTTPClientOptions configures the HTTP clients used by operations and agents.
func WithExecutionHTTPClientOptions(opts ...httpx.Option) SetupOption {
	return func(c *setupConfig) { c.httpClientOptions = append(c.httpClientOptions, opts...) }
}

// WithNotifyConfig configures notification backend defaults.
func WithNotifyConfig(cfg NotifyConfig) SetupOption {
	return func(c *setupConfig) { c.notifyConfig = cfg }
}

// WithPluginState configures a checker that gates individual built-in providers.
func WithPluginState(checker PluginStateChecker) SetupOption {
	return func(c *setupConfig) { c.pluginChecker = checker }
}

// WithPluginProviders injects plugin-provided operation, validator, and step-type extensions.
func WithPluginProviders(p PluginProviders) SetupOption {
	return func(c *setupConfig) { c.pluginProviders = p }
}

// WithTracer configures a distributed tracing implementation.
func WithTracer(t ports.Tracer) SetupOption {
	return func(c *setupConfig) { c.tracer = t }
}

// WithAuditWriter configures an audit trail writer for execution events.
func WithAuditWriter(w ports.AuditTrailWriter) SetupOption {
	return func(c *setupConfig) { c.auditWriter = w }
}

// WithRecorder configures a transcript recorder for F106 canonical exchange format.
func WithRecorder(r ports.Recorder) SetupOption {
	return func(c *setupConfig) { c.recorder = r }
}

// WithRecorderFactory configures the factory used to create per-sub-run child
// recorders for F106 sub-workflow transcript linkage. The execution service needs
// this factory to open and link child transcript files.
func WithRecorderFactory(f ports.RecorderFactory) SetupOption {
	return func(c *setupConfig) { c.recorderFactory = f }
}

// WithTranscriptDir configures the directory where child transcript files are written
// for F106 sub-workflow linkage. Paired with WithRecorderFactory.
func WithTranscriptDir(dir string) SetupOption {
	return func(c *setupConfig) { c.transcriptDir = dir }
}

func WithProjectReference(projectReference string) SetupOption {
	return func(c *setupConfig) { c.projectReference = projectReference }
}

func WithAgentEvaluationSettings(defaultProvider string, allowedPlugins []string) SetupOption {
	return func(c *setupConfig) {
		c.agentEvaluation = AgentEvaluationSettings{
			DefaultProvider: defaultProvider,
			AllowedPlugins:  allowedPlugins,
		}
	}
}

// WithPackContext sets the pack name and its associated workflow loader.
// When packName is non-empty, pack-scoped XDG paths are used instead of the global paths.
func WithPackContext(name string, resolver PackWorkflowLoader) SetupOption {
	return func(c *setupConfig) {
		c.packName = name
		c.packResolver = resolver
	}
}

// WithOutputWriters configures streaming output writers for step execution.
func WithOutputWriters(stdout, stderr io.Writer) SetupOption {
	return func(c *setupConfig) {
		c.outputWriters = &OutputWriterPair{Stdout: stdout, Stderr: stderr}
	}
}

// WithStepOutputFactory configures per-step output destinations and finalization.
func WithStepOutputFactory(factory StepOutputFactory) SetupOption {
	return func(c *setupConfig) { c.stepOutputFactory = factory }
}

// WithDisplayRendererFactory installs a per-step display renderer factory on the
// ExecutionService (used by the ACP entry point to stream typed display events).
func WithDisplayRendererFactory(f func(stepID string) display.EventRenderer) SetupOption {
	return func(c *setupConfig) { c.displayRendererFactory = f }
}

// WithUserInputReader configures the source for interactive user input in conversations.
func WithUserInputReader(r ports.UserInputReader) SetupOption {
	return func(c *setupConfig) { c.userInputReader = r }
}

// WithHistoryStore enables execution history recording.
// If the store also implements io.Closer, it will be closed by SetupResult.Cleanup.
func WithHistoryStore(s ports.HistoryStore) SetupOption {
	return func(c *setupConfig) { c.historyStore = s }
}

// WithTemplatePaths registers additional YAML template search paths.
func WithTemplatePaths(paths []string) SetupOption {
	return func(c *setupConfig) { c.templatePaths = paths }
}

// WithPluginService injects the plugin lifecycle manager into the execution service.
func WithPluginService(svc *PluginService) SetupOption {
	return func(c *setupConfig) { c.pluginService = svc }
}

// WithEventPublisher injects an event publisher into the execution service.
func WithEventPublisher(p ports.EventPublisher) SetupOption {
	return func(c *setupConfig) { c.eventPublisher = p }
}

// WithAgentRoleRepository injects an agent role repository for F098 role resolution.
func WithAgentRoleRepository(repo ports.AgentRoleRepository) SetupOption {
	return func(c *setupConfig) { c.agentRoleRepo = repo }
}

// WithAgentAliases sets the agent aliases a step's provider may name, resolved before the provider names.
func WithAgentAliases(aliases map[string]agents.Alias) SetupOption {
	return func(c *setupConfig) { c.agentAliases = aliases }
}

// WithToolProxy injects the CLIExecutor used to construct the MCP ToolProxyService (F099).
// The ProviderFactory is built internally so it can capture the composite OperationProvider
// constructed during Build (required to expose plugin tools alongside built-ins).
// When cliExec is nil, the proxy is not wired and existing flows are unaffected.
func WithToolProxy(cliExec ports.CLIExecutor) SetupOption {
	return func(c *setupConfig) {
		c.toolProxyCLIExec = cliExec
	}
}

// WithHTTPToolRouterDecorator wraps each bound HTTP router and its cleanup for this setup.
func WithHTTPToolRouterDecorator(decorator func(runID string, router ports.ToolRouter, cleanup func() error) (ports.ToolRouter, func() error)) SetupOption {
	return func(c *setupConfig) { c.httpToolRouterDecorator = decorator }
}

// ExecutionSetup centralizes ExecutionService wiring.
// It is the single authoritative place where all Set*() calls on ExecutionService
// are performed, so both CLI runWorkflow and TUI buildBridge share an identical
// service configuration.
//
// Architecture note: this type lives in the application layer but imports concrete
// infrastructure packages. This is an accepted pragmatic trade-off: pushing all
// provider construction into callers would replicate the buildProviders logic
// across every entry point, defeating the purpose of this centralized builder.
type ExecutionSetup struct {
	repo          ports.WorkflowRepository
	stateStore    ports.StateStore
	shellExecutor ports.CommandExecutor
	logger        ports.Logger
	opts          []SetupOption
}

// NewExecutionSetup creates an ExecutionSetup with the required core dependencies.
// Optional behavior is configured through SetupOption functional options.
func NewExecutionSetup(
	repo ports.WorkflowRepository,
	stateStore ports.StateStore,
	shellExecutor ports.CommandExecutor,
	logger ports.Logger,
	opts ...SetupOption,
) *ExecutionSetup {
	return &ExecutionSetup{
		repo:          repo,
		stateStore:    stateStore,
		shellExecutor: shellExecutor,
		logger:        logger,
		opts:          opts,
	}
}

// SetupResult is returned by Build and bundles the fully wired services together
// with a Cleanup function that releases any resources acquired during construction.
type SetupResult struct {
	ExecService *ExecutionService
	WorkflowSvc *WorkflowService
	HistorySvc  *HistoryService
	// Cleanup releases resources allocated during Build (e.g. closes HistoryStore).
	// It is safe to call multiple times.
	Cleanup func()
}

// Build constructs and wires all services according to the configured options.
// The returned SetupResult.Cleanup must be deferred by the caller.
func (s *ExecutionSetup) Build(_ context.Context) (*SetupResult, error) {
	cfg := &setupConfig{}
	for _, opt := range s.opts {
		opt(cfg)
	}

	var cleanups []func()

	exprValidator := infraexpression.NewExprValidator()
	wfSvc := NewWorkflowService(s.repo, s.stateStore, s.shellExecutor, s.logger, exprValidator)

	var historySvc *HistoryService
	if cfg.historyStore != nil {
		historySvc = NewHistoryService(cfg.historyStore, s.logger)
		if closer, ok := cfg.historyStore.(io.Closer); ok {
			cleanups = append(cleanups, func() { _ = closer.Close() })
		}
	}

	resolver := interpolation.NewTemplateResolver()
	parallelExec := NewParallelExecutor(s.logger)
	exprEvaluator := infraexpression.NewExprEvaluator()
	execSvc := NewExecutionServiceWithEvaluator(
		wfSvc, s.shellExecutor, parallelExec, s.stateStore, s.logger, resolver, historySvc, exprEvaluator,
	)
	execSvc.SetProjectReference(cfg.projectReference)

	// Inject XDG paths: use pack-scoped paths when a pack is active.
	if cfg.packName != "" {
		execSvc.SetAWFPaths(xdg.PackAWFPaths(cfg.packName))
	} else {
		execSvc.SetAWFPaths(xdg.AWFPaths())
	}

	// Build the composite operation provider early so the F099 tool-proxy factory can
	// capture it. The same provider is later passed to SetOperationProvider below.
	compositeProvider := s.buildProviders(cfg)
	wfSvc.SetPluginOperationProvider(compositeProvider)
	wfSvc.SetTemplateAnalyzer(analyzer.NewInterpolationAnalyzer())

	// Wire agent registry, tool proxy, and conversation manager when at least one agent is available.
	// Order is mandatory per Architecture Rules: SetAgentRegistry → SetToolProxyService → SetConversationManager.
	agentRegistry := agents.NewAgentRegistry()
	agentRegistry.SetAliases(cfg.agentAliases)
	wfSvc.SetAgentRegistry(agentRegistry)
	wireAgentEvaluationHost(cfg, agentRegistry)
	wfSvc.SetUserInputReader(cfg.userInputReader)
	if err := agentRegistry.RegisterDefaults(s.shellExecutor, agents.WithHTTPClient(httpx.NewClient(cfg.httpClientOptions...))); err == nil {
		execSvc.SetAgentRegistry(agentRegistry)

		// Wire F099 MCP tool proxy when CLIExecutor is provided. The factory is built here
		// so it can close over compositeProvider and expose plugin tools alongside builtins.
		// proxySvc is also handed to ConversationManager below so multi-turn conversations
		// start the same proxy.
		var proxySvc *tools.ProxyService
		if cfg.toolProxyCLIExec != nil {
			proxyFactory := buildToolProxyFactory(s.shellExecutor, compositeProvider)
			proxySvc = tools.NewProxyService(cfg.toolProxyCLIExec, cfg.tracer, s.logger, proxyFactory)
			proxySvc.SetHTTPToolRouterDecorator(cfg.httpToolRouterDecorator)
			execSvc.SetToolProxyService(proxySvc)
		}

		convMgr := NewConversationManager(s.logger, resolver, agentRegistry)
		if cfg.userInputReader != nil {
			convMgr.SetUserInputReader(cfg.userInputReader)
		}
		if cfg.agentRoleRepo != nil {
			convMgr.SetAgentRoleRepository(cfg.agentRoleRepo)
		}
		if proxySvc != nil {
			convMgr.SetToolProxyService(proxySvc)
		}
		execSvc.SetConversationManager(convMgr)
	}

	if cfg.packResolver != nil {
		execSvc.SetPackWorkflowLoader(cfg.packResolver)
	}

	if cfg.auditWriter != nil {
		execSvc.SetAuditTrailWriter(cfg.auditWriter)
	}

	// F106 US2: normalize provider agent output into transcript message.assistant blocks.
	execSvc.SetAgentOutputNormalizer(agents.NewContentBlockNormalizer())

	wireTranscriptRecording(execSvc, cfg)

	if cfg.tracer != nil {
		execSvc.SetTracer(cfg.tracer)
	}

	if cfg.eventPublisher != nil {
		execSvc.SetEventPublisher(cfg.eventPublisher)
	}

	skillRepo := infraskills.NewFilesystemSkillRepository(s.logger)
	wfSvc.SetSkillRepository(skillRepo)
	wfSvc.SetAgentPluginRegistry(agents.NewClaudePluginRegistry())
	if cfg.pluginService != nil {
		wfSvc.SetPluginVersionLookup(cfg.pluginService)
	}
	execSvc.SetSkillRepository(skillRepo)

	if cfg.agentRoleRepo != nil {
		execSvc.SetAgentRoleRepository(cfg.agentRoleRepo)
	}

	execSvc.SetOperationProvider(compositeProvider)

	if cfg.pluginProviders.Validators != nil {
		wfSvc.SetValidatorProvider(cfg.pluginProviders.Validators)
	}
	if cfg.pluginProviders.StepTypes != nil {
		wfSvc.SetStepTypeProvider(cfg.pluginProviders.StepTypes)
		execSvc.SetStepTypeProvider(cfg.pluginProviders.StepTypes)
	}

	if len(cfg.templatePaths) > 0 {
		templateRepo := repository.NewYAMLTemplateRepository(cfg.templatePaths)
		templateSvc := NewTemplateService(templateRepo, s.logger)
		execSvc.SetTemplateService(templateSvc)
	}

	execSvc.stepOutputFactory = cfg.stepOutputFactory
	if cfg.outputWriters != nil {
		execSvc.SetOutputWriters(cfg.outputWriters.Stdout, cfg.outputWriters.Stderr)
	}

	if cfg.displayRendererFactory != nil {
		execSvc.SetDisplayRendererFactory(cfg.displayRendererFactory)
	}

	if cfg.pluginService != nil {
		execSvc.SetPluginService(cfg.pluginService)
	}

	// Build cleanup function that runs registered closers in LIFO order.
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	return &SetupResult{
		ExecService: execSvc,
		WorkflowSvc: wfSvc,
		HistorySvc:  historySvc,
		Cleanup:     cleanup,
	}, nil
}

func pluginEvaluationScopeVerifier(provider ports.OperationProvider) ports.PluginEvaluationScopeVerifier {
	if verifier, ok := provider.(ports.PluginEvaluationScopeVerifier); ok {
		return verifier
	}
	return nil
}

func wireAgentEvaluationHost(cfg *setupConfig, registry ports.AgentRegistry) {
	host := cfg.pluginProviders.AgentEvaluationHost
	if host == nil {
		return
	}
	allowedPlugins := make(map[string]struct{}, len(cfg.agentEvaluation.AllowedPlugins))
	for _, plugin := range cfg.agentEvaluation.AllowedPlugins {
		allowedPlugins[plugin] = struct{}{}
	}
	host.SetAgentEvaluator(
		NewAgentEvaluator(registry, cfg.agentEvaluation.DefaultProvider),
		pluginEvaluationScopeVerifier(cfg.pluginProviders.Operations),
		func(plugin string) bool {
			_, configured := allowedPlugins[plugin]
			return configured && cfg.pluginChecker != nil && cfg.pluginChecker.IsPluginEnabled(plugin)
		},
	)
}

// wireTranscriptRecording attaches the F106 transcript recorder, the per-sub-run
// recorder factory, and the transcript directory to the execution service when
// each is configured. The execution service creates linked child transcripts only
// when both the factory and directory are available.
func wireTranscriptRecording(execSvc *ExecutionService, cfg *setupConfig) {
	if cfg.recorder != nil {
		execSvc.SetRecorder(cfg.recorder)
	}
	if cfg.recorderFactory != nil {
		execSvc.SetRecorderFactory(cfg.recorderFactory)
	}
	if cfg.transcriptDir != "" {
		execSvc.SetTranscriptDir(cfg.transcriptDir)
	}
}

// NewBuiltinOperationProvider exposes the same builtin schemas and configured
// notification defaults used during execution, without constructing execution,
// audit, history, or agent services. Construction performs no operation calls.
func NewBuiltinOperationProvider(logger ports.Logger, notifyConfig NotifyConfig) ports.OperationProvider {
	setup := &ExecutionSetup{logger: logger}
	return setup.buildProviders(&setupConfig{notifyConfig: notifyConfig})
}

// buildProviders assembles the composite operation provider from built-in and plugin-supplied
// providers, honoring the PluginStateChecker gate for each built-in.
//
// Note: pluginmgr.CompositeOperationProvider cannot be used here because pluginmgr/system.go
// imports the application package, creating an import cycle. The local compositeOperationProvider
// type mirrors its behavior.
func (s *ExecutionSetup) buildProviders(cfg *setupConfig) ports.OperationProvider {
	isEnabled := func(name string) bool {
		if cfg.pluginChecker == nil {
			return true
		}
		return cfg.pluginChecker.IsPluginEnabled(name)
	}

	var providers []ports.OperationProvider

	if isEnabled("github") {
		githubClient := githubPlugin.NewClient(s.logger)
		providers = append(providers, githubPlugin.NewGitHubOperationProvider(githubClient, s.logger))
	}

	if isEnabled("notify") {
		notifyProvider := notifyPlugin.NewNotifyOperationProvider(s.logger)
		desktopBackend := notifyPlugin.NewDesktopBackend()
		_ = notifyProvider.RegisterBackend("desktop", desktopBackend) //nolint:errcheck // registration of built-in backends cannot fail
		webhookBackend := notifyPlugin.NewWebhookBackend()
		_ = notifyProvider.RegisterBackend("webhook", webhookBackend) //nolint:errcheck // registration of built-in backends cannot fail
		if cfg.notifyConfig.DefaultBackend != "" {
			notifyProvider.SetDefaultBackend(cfg.notifyConfig.DefaultBackend)
			// Keep the validation schema aligned with the configured runtime fallback.
			// InputSchema is a map value, so update and assign the copy explicitly.
			if schema, found := notifyProvider.GetOperation("notify.send"); found {
				backend := schema.Inputs["backend"]
				backend.Required = false
				backend.Default = cfg.notifyConfig.DefaultBackend
				schema.Inputs["backend"] = backend
			}
		}
		providers = append(providers, notifyProvider)
	}

	if isEnabled("http") {
		httpClient := httpx.NewClient(cfg.httpClientOptions...)
		providers = append(providers, httpPlugin.NewHTTPOperationProvider(httpClient, s.logger))
	}

	if cfg.pluginProviders.Operations != nil {
		providers = append(providers, cfg.pluginProviders.Operations)
	}

	return &compositeOperationProvider{providers: providers}
}

// buildToolProxyFactory returns the F099 MCP tool ProviderFactory used by ProxyService.
//
// Builds a BuiltinToolProvider when cfg.InterceptBuiltins is true, then iterates
// cfg.PluginTools and constructs one PluginToolAdapter per spec, sourced from
// the shared OperationProvider. The factory closes over operationProvider so the
// same composite provider that powers the agent runtime is exposed to MCP clients.
//
// Returns wrapped USER.MCP_PROXY.UNKNOWN_OPERATION / USER.MCP_PROXY.UNKNOWN_PLUGIN
// when a referenced operation cannot be resolved (the adapter wraps these via
// ErrUnknownOperation / ErrUnsupportedSchema).
func buildToolProxyFactory(shellExec ports.CommandExecutor, operationProvider ports.OperationProvider) tools.ProviderFactory {
	return func(cfg tools.ProxyConfig) ([]ports.ToolProvider, error) {
		var providers []ports.ToolProvider

		if cfg.InterceptBuiltins {
			rootDir, err := os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("tool proxy: cannot determine working directory for builtin sandboxing: %w", err)
			}
			providers = append(providers, builtins.NewProvider(
				builtins.WithExecutor(shellExec),
				builtins.WithRootDir(rootDir),
			))
		}

		if len(cfg.PluginTools) > 0 {
			if operationProvider == nil {
				return nil, fmt.Errorf("tool proxy: plugin_tools requested but no operation provider is configured")
			}
			for _, spec := range cfg.PluginTools {
				adapter, err := infratools.NewPluginToolAdapter(spec.Plugin, operationProvider, spec.Expose)
				if err != nil {
					return nil, fmt.Errorf("tool proxy: plugin %q: %w", spec.Plugin, err)
				}
				providers = append(providers, adapter)
			}
		}

		return providers, nil
	}
}

// MergeInputs returns configInputs merged with cliInputs. CLI wins on conflict.
// Neither input map is mutated.
func MergeInputs(configInputs, cliInputs map[string]any) map[string]any {
	result := make(map[string]any)
	maps.Copy(result, configInputs)
	maps.Copy(result, cliInputs)
	return result
}
