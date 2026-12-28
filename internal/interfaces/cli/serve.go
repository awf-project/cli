package cli

import (
	"context"
	"fmt"
	"net"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/audit"
	"github.com/awf-project/cli/internal/infrastructure/config"
	"github.com/awf-project/cli/internal/infrastructure/executor"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/roles"
	"github.com/awf-project/cli/internal/infrastructure/store"
	infraTranscript "github.com/awf-project/cli/internal/infrastructure/transcript"
	"github.com/awf-project/cli/internal/infrastructure/workflowpkg"
	"github.com/awf-project/cli/internal/interfaces/api"
	"github.com/spf13/cobra"
)

// NewServeCommand returns the cobra.Command for `awf serve`.
func NewServeCommand() *cobra.Command {
	return newServeCommand(DefaultConfig())
}

func newServeCommand(cfg *Config) *cobra.Command {
	return newServeCommandWithRunner(cfg, runServe)
}

type serveDependencies struct {
	initPlugins func(context.Context, []string, string, string, ports.Logger) (*pluginmgr.SystemResult, error)
	newTracer   func(context.Context, infraotel.TracerConfig) (ports.Tracer, func(), error)
	newAudit    func() (ports.AuditTrailWriter, func(), error)
	openHistory func(string) (ports.HistoryStore, error)
}

func defaultServeDependencies() serveDependencies {
	return serveDependencies{
		initPlugins: serveInitPluginSystem,
		newTracer:   infraotel.NewTracerFromConfig,
		newAudit:    audit.NewWriterFromEnv,
		openHistory: func(path string) (ports.HistoryStore, error) {
			return store.NewSQLiteHistoryStore(path)
		},
	}
}

func newServeCommandWithDependencies(cfg *Config, deps serveDependencies) *cobra.Command {
	return newServeCommandWithRunner(cfg, func(cmd *cobra.Command, cfg *Config, host string, port int) error {
		return runServeWithDependencies(cmd, cfg, host, port, deps)
	})
}

type serveRunner func(*cobra.Command, *Config, string, int) error

func newServeCommandWithRunner(cfg *Config, run serveRunner) *cobra.Command {
	var port int
	var host string

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the AWF REST API HTTP server",
		Long: `Start the AWF REST API server for programmatic workflow management.

The server exposes workflow discovery, async execution, SSE streaming, and
execution history endpoints. By default it binds to 127.0.0.1:2511 to
prevent inadvertent network exposure; use --host to opt in to wider binding.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(cmd, cfg, host, port)
		},
	}

	cmd.Flags().IntVar(&port, "port", 2511, "TCP port to listen on (default 2511)")
	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "Interface address to bind (default 127.0.0.1)")

	return cmd
}

func runServe(cmd *cobra.Command, cfg *Config, host string, port int) error {
	return runServeWithDependencies(cmd, cfg, host, port, defaultServeDependencies())
}

func runServeWithDependencies(cmd *cobra.Command, cfg *Config, host string, port int, deps serveDependencies) error {
	if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
		cmd.PrintErrf("warning: binding to non-loopback address %s — ensure access control is in place\n", host)
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	storagePath := cfg.StoragePath
	logger := &cliLogger{silent: true}

	projectCfg, err := loadProjectConfig(logger)
	if err != nil {
		projectCfg = nil
	}

	plugins, tracer, auditWriter, cleanup := deps.acquire(ctx, storagePath, projectCfg, logger)
	defer cleanup()

	historyStore, histErr := deps.openHistory(filepath.Join(storagePath, "history.db"))
	historyTransferred := false
	defer func() {
		if historyStore != nil && !historyTransferred {
			if closeErr := historyStore.Close(); closeErr != nil {
				logger.Warn("failed to close history store", "error", closeErr)
			}
		}
	}()
	if histErr != nil {
		return fmt.Errorf("serve: failed to open history store: %w", histErr)
	}

	repo := NewWorkflowRepository()
	stateStore := store.NewJSONStore(filepath.Join(storagePath, "states"))
	var shellExecutor ports.CommandExecutor = executor.NewShellExecutor()
	if cfg.CommandExecutor != nil {
		shellExecutor = cfg.CommandExecutor
	}
	agentAliases, aliasErr := agents.LoadAliases(projectCfg)
	if aliasErr != nil {
		return fmt.Errorf("config error: %w", aliasErr)
	}
	// The server serves every installed pack from one shared execution service, so the pack
	// loader is fixed here and the pack name travels per run (see Adapter.Run). Without it,
	// call_workflow inside a pack fails with "pack workflow loader not configured".
	packDiscoverer := newPackDiscoverer()
	params := executionWiringParams{
		Repository:          repo,
		StateStore:          stateStore,
		CommandExecutor:     shellExecutor,
		Logger:              logger,
		AgentAliases:        agentAliases,
		HistoryStore:        historyStore,
		TemplatePaths:       []string{".awf/templates", filepath.Join(storagePath, "templates")},
		AgentRoleRepository: roles.NewFilesystemAgentRoleRepository(logger),
		CLIExecutor:         agents.NewExecCLIExecutor(),
		PackName:            "",
		PackWorkflowLoader:  newPackResolver(packDiscoverer),
		RecorderFactory:     NewRecorderFactory(),
		TranscriptDir:       filepath.Join(storagePath, "transcripts"),
		ModeOptions:         []application.SetupOption{application.WithTracer(tracer)},
		InjectedOptions:     cfg.ExecutionSetupOptions,
	}
	if projectCfg != nil {
		params.NotifyConfig = application.NotifyConfig{DefaultBackend: projectCfg.Notify.DefaultBackend}
		params.ProjectReference = projectCfg.ProjectReference
	}
	if plugins != nil {
		params.PluginProviders = terminalPluginProviders(cfg, plugins, logger)
		params.PluginState = plugins.Service
		params.PluginService = plugins.Service
		params.EventPublisher = plugins.EventPublisher
	}
	if auditWriter != nil {
		params.ModeOptions = append(params.ModeOptions, application.WithAuditWriter(auditWriter))
	}

	result, buildErr := assembleExecutionWiring(ctx, params)
	if buildErr != nil {
		return fmt.Errorf("serve: failed to initialize services: %w", buildErr)
	}
	historyTransferred = true

	result.WorkflowSvc.SetPackDiscoverer(packDiscoverer)

	// F108: the Bridge holds no read or execution port — workflow list/get/validate and
	// history queries route through ports.WorkflowFacade / ports.WorkflowReader (wired below
	// via WithFacade / WithWorkflowReader), and execution routes through Run/Resume. The
	// Bridge only tracks metadata (List/Get/Cancel) for sessions started by the facade.
	bridge := api.NewBridge()

	// Build a single shared session registry for the HTTP interface. The same registry
	// is used by both the Adapter (which adds/removes sessions via onClose) and the
	// execution handler (which resolves sessions for SSE). A single shared registry is
	// the source of truth — there must be no private registry inside buildHTTPFacade
	// (B2: split-registry memory leak and ErrSessionExists on resume).
	httpRegistry := application.NewSessionRegistry()

	// Build a run-capable facade for the HTTP interface so all workflow execution
	// routes through ports.WorkflowFacade (Run and Resume). A per-run transcript recorder
	// is wired so SSE/GET receive LIVE step and message events (not just the terminal one).
	httpFacade := buildHTTPFacade(result, repo, historyStore, storagePath, httpRegistry, packDiscoverer)

	addr := fmt.Sprintf("%s:%d", host, port)
	srv := api.NewServer(
		bridge, addr,
		api.WithFacade(httpFacade),
		api.WithWorkflowReader(httpFacade),
		api.WithRegistryImpl(httpRegistry),
	)

	cmd.Printf("AWF API server listening on http://%s\n", addr)
	cmd.Printf("Swagger UI: http://%s/docs\n", addr)

	return serveUntilShutdown(ctx, cmd, srv, bridge, func() {
		recordInterruptedExecutions(cmd, httpFacade, bridge, historyStore, stateStore, logger)
	}, result.Cleanup)
}

func (deps serveDependencies) acquire(ctx context.Context, storagePath string, projectCfg *config.ProjectConfig, logger ports.Logger) (*PluginSystemResult, ports.Tracer, ports.AuditTrailWriter, func()) {
	pluginPaths := BuildPluginPaths()
	pluginDirs := make([]string, 0, len(pluginPaths))
	for _, pluginPath := range pluginPaths {
		pluginDirs = append(pluginDirs, pluginPath.Path)
	}
	pluginResult, pluginErr := deps.initPlugins(
		ctx,
		pluginDirs,
		pluginmgr.PluginStateDirectory(storagePath),
		effectiveCLIVersion(),
		logger,
	)
	plugins := normalizeServePluginResult(pluginResult, pluginErr)

	otelEndpoint := ""
	otelServiceName := ""
	if projectCfg != nil {
		otelEndpoint = projectCfg.Telemetry.Exporter
		otelServiceName = projectCfg.Telemetry.ServiceName
	}
	tracer, tracerShutdown, tracerErr := deps.newTracer(ctx, infraotel.TracerConfig{
		Endpoint:    otelEndpoint,
		ServiceName: otelServiceName,
	})
	if tracerErr != nil {
		tracer = ports.NopTracer{}
		tracerShutdown = func() {}
	}

	auditWriter, auditCleanup, auditErr := deps.newAudit()
	if auditErr != nil {
		auditWriter = nil
		auditCleanup = func() {}
	}

	return plugins, tracer, auditWriter, func() {
		tracerShutdown()
		auditCleanup()
		if plugins != nil && plugins.Cleanup != nil {
			plugins.Cleanup()
		}
	}
}

func serveUntilShutdown(ctx context.Context, cmd *cobra.Command, srv *api.Server, bridge *api.Bridge, recordInterrupted, cleanup func()) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(ctx)
	}()

	select {
	case serveErr := <-errCh:
		// Server exited before a signal (e.g. listen error). Clean up execution
		// resources on the way out; no in-flight runs to drain.
		cleanup()
		return serveErr
	case <-ctx.Done():
		cmd.Println("Shutting down server...")
		// Shutdown ordering (must be preserved):
		//  1. srv.Shutdown — stops accepting new HTTP requests and waits for
		//     in-flight HTTP handlers to return (SSE streams included via sseWG).
		//  2. bridge.Shutdown — cancels every active execution context.
		//  3. recordInterruptedExecutions — persists any run still marked active.
		//  4. result.Cleanup — closes the history store and other shared stores.
		// The bridge has no execution join; a timed-out drain can leave handlers
		// or streams outstanding, but cleanup ordering remains deterministic.
		shutdownErr := srv.Shutdown(context.Background())
		bridge.Shutdown()
		// Let the cancelled executions record their own outcome, then record the
		// ones still running: a restart must not look like a run that vanished.
		recordInterrupted()
		cleanup()
		cmd.Println("Server stopped.")
		return shutdownErr
	}
}

var serveInitPluginSystem = pluginmgr.InitSystem

func normalizeServePluginResult(result *pluginmgr.SystemResult, err error) *PluginSystemResult {
	if err != nil || result == nil {
		return nil
	}

	plugins := &PluginSystemResult{
		Service:    result.Service,
		Manager:    result.Manager,
		RPCManager: result.RPCManager,
		StateStore: result.StateStore,
		Cleanup:    result.Cleanup,
	}
	if result.EventBus != nil {
		plugins.EventPublisher = result.EventBus
	}
	return plugins
}

// buildHTTPFacade constructs a run-capable ports.WorkflowFacade for the HTTP serve path
// (F108). It mirrors buildRunCapableFacade from run.go and wires a PER-RUN transcript
// recorder factory so each async run owns its recorder: live step/message events flow to
// the right session's stream (SSE, GET) with no cross-run contamination, and each run also
// gets a transcript file at storage/transcripts/{runID}.jsonl (parity with CLI). The
// constructor recorder stays a NopRecorder as a safe fallback when the factory fails.
//
// registry MUST be the same *application.SessionRegistry wired into WithRegistryImpl so that
// the Adapter's onClose hook (which calls registry.Remove) and the execution handler (which
// calls registry.Get) operate on the same map. Passing two different registries caused a
// memory leak (B2): sessions added to httpRegistry were never removed because onClose only
// removed from the private registry inside the Adapter, and ErrSessionExists was triggered
// on resume because both registries held the same ID after a run.
// buildHTTPFacade returns the concrete *application.Adapter (not the ports.WorkflowFacade
// interface) so the caller can wire it as BOTH the execution facade (WithFacade) and the
// read-only port (WithWorkflowReader) — the Adapter implements both.
func buildHTTPFacade(result *application.SetupResult, repo ports.WorkflowRepository, historyStore ports.HistoryStore, storagePath string, registry *application.SessionRegistry, discoverer *workflowpkg.PackDiscovererAdapter) *application.Adapter {
	resolver := application.NewResolver(discoverer, repo)
	historySvc := application.NewHistoryService(historyStore, &cliLogger{silent: true})
	adapter := application.NewAdapter(
		result.WorkflowSvc,
		result.ExecService,
		historySvc,
		resolver,
		infraTranscript.NewNopRecorder(),
		registry,
	)
	adapter.SetUserInputReader(&httpSessionInputCapability{})
	adapter.SetRunRecorderFactory(func(runID string) (ports.Recorder, error) {
		rec, _, err := WireTranscript(runID, storagePath)
		return rec, err
	})
	return adapter
}
