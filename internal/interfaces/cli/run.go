package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/application"
	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/audit"
	"github.com/awf-project/cli/internal/infrastructure/config"
	"github.com/awf-project/cli/internal/infrastructure/executor"
	infraexpression "github.com/awf-project/cli/internal/infrastructure/expression"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/awf-project/cli/internal/infrastructure/roles"
	"github.com/awf-project/cli/internal/infrastructure/store"
	infraTranscript "github.com/awf-project/cli/internal/infrastructure/transcript"
	"github.com/awf-project/cli/internal/infrastructure/xdg"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var newRunTracer = infraotel.NewTracerFromConfig

func resolveTelemetryProfile(cmd *cobra.Command, cfg *Config, projectCfg *config.ProjectConfig) (infraotel.TelemetryProfile, error) {
	profileValue := projectCfg.Telemetry.Profile
	if cmd.Flags().Changed("otel-profile") {
		profileValue = cfg.OtelProfile
	}

	profile, err := infraotel.ParseTelemetryProfile(profileValue)
	if err == nil {
		return profile, nil
	}

	var profileErr *infraotel.UnsupportedTelemetryProfileError
	if errors.As(err, &profileErr) {
		return infraotel.TelemetryProfileCurrent, domerrors.NewUserError(
			domerrors.ErrorCodeUserInputInvalidFormat,
			profileErr.Error(),
			nil,
			profileErr,
		)
	}
	return infraotel.TelemetryProfileCurrent, err
}

func newRunCommand(cfg *Config) *cobra.Command {
	var inputFlags []string
	var outputMode string
	var stepFlag string
	var mockFlags []string
	var dryRunFlag bool
	var interactiveFlag bool
	var breakpointFlags []string
	var skipPlugins bool
	var debugTranscriptMirror string

	cmd := &cobra.Command{
		Use:   "run <workflow>",
		Short: "Execute a workflow",
		Long: `Execute a workflow by name with optional input parameters.

Input parameters are passed as key=value pairs via the --input flag.
Output modes control how command output is displayed:
  - silent (default): No streaming, only final result
  - streaming: Real-time output with [OUT]/[ERR] prefixes
  - buffered: Show output after each step completes

Single step execution:
  Use --step to execute only a specific step from the workflow.
  Use --mock to inject state values for step dependencies.

Interactive mode:
  Use --interactive for step-by-step execution with prompts.
  Use --breakpoint to pause only at specific steps.

Examples:
  awf run analyze-code --input file=main.go
  awf run build-project --input target=linux --output=streaming
  awf run my-workflow --step=process --input data=test
  awf run my-workflow --step=analyze --mock states.fetch.Output="cached data"
  awf run my-workflow --dry-run
  awf run my-workflow --interactive
  awf run my-workflow --interactive --breakpoint validate,process`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if outputMode != "" {
				mode, err := ParseOutputMode(outputMode)
				if err != nil {
					return err
				}
				cfg.OutputMode = mode
			}
			if dryRunFlag {
				return runDryRun(cmd, cfg, args[0], inputFlags, skipPlugins)
			}
			if interactiveFlag {
				return runInteractive(cmd, cfg, args[0], inputFlags, breakpointFlags, skipPlugins)
			}
			if stepFlag != "" {
				return runSingleStep(cmd, cfg, args[0], stepFlag, inputFlags, mockFlags, skipPlugins)
			}
			return runWorkflow(cmd, cfg, args[0], inputFlags, skipPlugins, debugTranscriptMirror)
		},
	}

	cmd.Flags().StringArrayVarP(&inputFlags, "input", "i", nil, "Input parameter (key=value)")
	cmd.Flags().StringVarP(&outputMode, "output", "o", "silent",
		"Output mode: silent (default), streaming, buffered")
	cmd.Flags().StringVarP(&stepFlag, "step", "s", "", "Execute only this step (skips state machine)")
	cmd.Flags().StringArrayVarP(&mockFlags, "mock", "m", nil,
		"Mock state value for single step execution (states.step.Output=value)")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false,
		"Show execution plan without running commands")
	cmd.Flags().BoolVar(&interactiveFlag, "interactive", false,
		"Execute in interactive step-by-step mode with prompts")
	cmd.Flags().StringArrayVarP(&breakpointFlags, "breakpoint", "b", nil,
		"Pause only at specified steps in interactive mode (comma-separated)")
	cmd.Flags().BoolVar(&skipPlugins, "skip-plugins", false, "Skip plugin validators")
	cmd.Flags().StringVar(&cfg.OtelExporter, "otel-exporter", "", "OpenTelemetry OTLP gRPC exporter endpoint (e.g. localhost:4317); defaults to telemetry.exporter, then OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT")
	cmd.Flags().StringVar(&cfg.OtelServiceName, "otel-service-name", "awf", "OpenTelemetry service name; defaults to telemetry.service_name, then OTEL_SERVICE_NAME, then awf")
	cmd.Flags().StringVar(&cfg.OtelProfile, "otel-profile", "", "OpenTelemetry telemetry profile")
	cmd.Flags().StringVar(&debugTranscriptMirror, "debug-transcript-mirror", "",
		"[DEBUG] Write received transcript events to this path (subscription mirror)")

	// Wire custom help function for workflow-specific help (F035)
	cmd.SetHelpFunc(workflowHelpFunc(cfg))

	return cmd
}

// workflowHelpFunc returns a custom help function that displays workflow-specific help
// when a workflow argument is provided, or falls back to default Cobra help otherwise.
// This enables `awf run <workflow> --help` to show dynamic workflow input parameters.
func workflowHelpFunc(cfg *Config) func(*cobra.Command, []string) {
	// Default help rendering fallback
	defaultHelp := func(cmd *cobra.Command) {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), cmd.Long)
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		if err := cmd.UsageFunc()(cmd); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error displaying usage: %v\n", err)
		}
	}

	return func(cmd *cobra.Command, _ []string) {
		// Get positional arguments (workflow name) from parsed flags
		positionalArgs := cmd.Flags().Args()

		// If no workflow argument, show default help
		if len(positionalArgs) == 0 {
			defaultHelp(cmd)
			return
		}

		workflowName := positionalArgs[0]

		// Load workflow from repository (supports pack/workflow namespace)
		packName, baseName := parseWorkflowNamespace(workflowName)
		var repo *repository.CompositeRepository
		if packName != "" {
			packDir := findPackDir(packName)
			if packDir != "" {
				workflowsDir := filepath.Join(packDir, "workflows")
				repo = repository.NewCompositeRepository([]repository.SourcedPath{
					{Path: workflowsDir, Source: repository.SourceLocal},
				})
			}
		}
		if repo == nil {
			repo = NewWorkflowRepository()
			baseName = workflowName
		}
		wf, err := repo.Load(context.Background(), baseName)
		if err != nil {
			// Error loading workflow - show error and default help
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: workflow '%s' not found: %v\n\n", workflowName, err)
			defaultHelp(cmd)
			return
		}

		// Render workflow-specific help
		noColor := cfg != nil && cfg.NoColor
		if err := RenderWorkflowHelp(cmd, wf, cmd.OutOrStdout(), noColor); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error rendering help: %v\n", err)
			return
		}

		// Also show standard command flags
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		if err := cmd.UsageFunc()(cmd); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error displaying usage: %v\n", err)
		}
	}
}

var errUserInterrupt = errors.New("interrupted by user")

func runWorkflow(cmd *cobra.Command, cfg *Config, workflowName string, inputFlags []string, skipPlugins bool, debugTranscriptMirror string) error {
	// Parse inputs
	inputs, err := parseInputFlags(inputFlags)
	if err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}

	// The facade executes the workflow on a background goroutine while this goroutine
	// drains and renders the session's events. Every writer below (OutputWriter,
	// Formatter→logger, per-step PrefixedWriters) and the event projector in
	// runWorkflowViaFacade share stdout/stderr, so concurrent writes would data-race.
	// Wrap each sink ONCE in a SyncWriter and thread that single instance through the
	// whole run path so all writes serialize through one mutex.
	syncOut := ui.NewSyncWriter(cmd.OutOrStdout())
	syncErr := ui.NewSyncWriter(cmd.ErrOrStderr())

	// Create output writer for JSON/quiet formats
	writer := ui.NewOutputWriter(syncOut, syncErr, cfg.OutputFormat, cfg.NoColor, cfg.NoHints)

	// Create formatter for text output
	formatter := ui.NewFormatter(syncOut, ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	// Setup output writers based on mode (only for non-JSON formats). Both OutputStreaming
	// ("real-time") and OutputBuffered ("show after completion") must surface a step
	// command's stdout/stderr — only OutputSilent suppresses it. The facade migration had
	// restricted this to OutputStreaming, which silently dropped command output in buffered
	// mode (regression: `awf run --output buffered` showed step status but no command output).
	var stdoutWriter, stderrWriter *ui.PrefixedWriter
	if !cfg.Quiet && (cfg.OutputMode == OutputStreaming || cfg.OutputMode == OutputBuffered) && !writer.IsJSONFormat() {
		colorizer := ui.NewColorizer(!cfg.NoColor)
		stdoutWriter = ui.NewPrefixedWriter(syncOut, ui.PrefixStdout, "", colorizer)
		stderrWriter = ui.NewPrefixedWriter(syncErr, ui.PrefixStderr, "", colorizer)
	}

	// Setup context with signal handling
	ctx, cancel := context.WithCancelCause(cmd.Context())
	defer cancel(nil)
	cleanup := watchRunSignals(ctx, func(sig os.Signal) {
		if sig == os.Interrupt {
			cancel(errUserInterrupt)
			return
		}
		cancel(context.Canceled)
	})
	defer cleanup()

	// Initialize dependencies
	repo, workflowName := newWorkflowRepositoryForIdentifier(workflowName)
	stateStore := store.NewJSONStore(cfg.StoragePath + "/states")
	var shellExecutor ports.CommandExecutor = executor.NewShellExecutor()
	if cfg.CommandExecutor != nil {
		shellExecutor = cfg.CommandExecutor
	}
	// Table and JSON formats should be silent (structured output only)
	silentOutput := cfg.OutputFormat == ui.FormatJSON || cfg.OutputFormat == ui.FormatTable
	logger := &cliLogger{
		formatter: formatter,
		verbose:   cfg.Verbose && !silentOutput,
		silent:    silentOutput,
	}

	// Purge orphan MCP registrations left by crashed prior runs before any
	// workflow logic runs. Failures are non-fatal and logged at debug level.
	if purgeErr := agents.PurgeOrphanMCPRegistrations(ctx, shellExecutor, logger); purgeErr != nil {
		logger.Debug("orphan MCP purge returned unexpected error", "error", purgeErr)
	}

	// Load project config from .awf/config.yaml
	projectCfg, err := loadProjectConfig(logger)
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}

	// Apply telemetry defaults from project config (CLI flags win)
	if !cmd.Flags().Changed("otel-exporter") && projectCfg.Telemetry.Exporter != "" {
		cfg.OtelExporter = projectCfg.Telemetry.Exporter
	}
	// An unset service name stays empty so the tracer can fall back to OTEL_SERVICE_NAME.
	otelServiceName := projectCfg.Telemetry.ServiceName
	if cmd.Flags().Changed("otel-service-name") {
		otelServiceName = cfg.OtelServiceName
	}
	profile, err := resolveTelemetryProfile(cmd, cfg, projectCfg)
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}

	tracer, tracerShutdown, tracerInitErr := newRunTracer(ctx, infraotel.TracerConfig{
		Endpoint:    cfg.OtelExporter,
		ServiceName: otelServiceName,
		Profile:     profile,
	})
	if tracerInitErr != nil {
		logger.Warn("failed to initialize tracer, tracing disabled", "error", tracerInitErr)
		tracer = ports.NopTracer{}
		tracerShutdown = func() {}
	}
	defer tracerShutdown()

	// Merge config inputs with CLI inputs (CLI wins)
	inputs = application.MergeInputs(projectCfg.Inputs, inputs)

	// Parse namespace to check if this is a pack workflow
	packName, workflowBase := parseWorkflowNamespace(workflowName)
	var wf *workflow.Workflow

	// Load workflow once for input collection check and later execution
	if packName != "" {
		// Pack workflow: resolve from installed pack
		wf, err = newPackDiscoverer().LoadWorkflow(ctx, packName, workflowBase)
	} else {
		// Local workflow: use regular repository
		wf, err = repo.Load(ctx, workflowName)
	}
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}

	// Collect missing inputs interactively if needed (F046)
	inputs, err = collectMissingInputsIfNeeded(ctx, cmd, wf, inputs, cfg, logger)
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}

	// NOTE: a read-only AutoFacade may already be wired into cfg.Facade (config.go
	// buildFacade, used by list/validate/status/history). It carries a ZERO
	// ExecutionService and therefore cannot execute, so we do NOT dispatch through it
	// here. Instead, after the full execution stack is built below, we construct a
	// run-capable Adapter over the real ExecutionService and dispatch through that
	// (see the run-capable facade wiring after setupResult.Build).

	setup, err := openRunSetup(ctx, cfg, logger, !skipPlugins)
	if err != nil {
		return err
	}
	defer setup.cleanup()

	// Setup audit trail writer (F071)
	var auditWriter ports.AuditTrailWriter
	if aw, auditCleanup, auditErr := audit.NewWriterFromEnv(); auditErr != nil {
		logger.Warn("failed to initialize audit writer, audit trail disabled", "error", auditErr)
	} else {
		defer auditCleanup()
		auditWriter = aw
	}

	// Setup transcript recorder (F106)
	runID := uuid.New().String()
	var recorder ports.Recorder
	var mirrorCancel func()
	if rec, recCleanup, recErr := WireTranscript(runID, cfg.StoragePath); recErr != nil {
		logger.Warn("failed to initialize transcript recorder, transcripts disabled", "error", recErr)
	} else {
		defer recCleanup() //nolint:errcheck // best-effort transcript flush on exit
		recorder = rec
		mirrorCancel = AttachMirrorSubscriber(rec, debugTranscriptMirror)
		defer mirrorCancel()
	}

	setupOpts := []application.SetupOption{application.WithTracer(tracer)}

	if auditWriter != nil {
		setupOpts = append(setupOpts, application.WithAuditWriter(auditWriter))
	}

	if recorder != nil {
		setupOpts = append(setupOpts, application.WithRecorder(recorder))
	}

	if stdoutWriter != nil {
		setupOpts = append(setupOpts, application.WithOutputWriters(stdoutWriter, stderrWriter), application.WithStepOutputFactory(func() (ports.ExecutionOutputWriters, func()) {
			stdout, finishStdout := stdoutWriter.NewStepOutput(cfg.OutputMode == OutputBuffered)
			stderr, finishStderr := stderrWriter.NewStepOutput(cfg.OutputMode == OutputBuffered)
			return ports.ExecutionOutputWriters{Stdout: stdout, Stderr: stderr}, func() {
				finishStdout()
				finishStderr()
			}
		}))
	}

	setupResult, err := setup.build(ctx, projectCfg, packName, repo, stateStore, shellExecutor, setupOpts...)
	if err != nil {
		return err
	}
	defer setupResult.Cleanup()

	execSvc := setupResult.ExecService

	// Run-capable facade wiring (F108 T070): build an application.Adapter over the REAL
	// ExecutionService just built, a Resolver over the same repo+discoverer the read-only
	// facade uses, and the SAME transcript recorder wired above so transcript events stream
	// into the session. Dispatch through the already-tested driver runWorkflowViaFacade. When
	// the recorder is nil (transcript init failed), buildRunCapableFacade substitutes a
	// NopRecorder so the Adapter's sole Subscribe still has a (closed) channel to drain.
	runFacade := buildRunCapableFacade(execSvc, setupResult.WorkflowSvc, setup.historyStore, repo, recorder, logger)
	if runFacade == nil {
		return fmt.Errorf("failed to initialize execution facade")
	}
	cfg.Facade = runFacade
	return runWorkflowViaFacade(ctx, cmd, cfg, writer, formatter, workflowName, inputs)
}

// runSetup owns the plugins for one command. History ownership passes to
// SetupResult only after Build succeeds, so early failures must close it here.
type runSetup struct {
	cfg                *Config
	logger             ports.Logger
	historyStore       ports.HistoryStore
	historyTransferred bool
	cleanupOnce        sync.Once
	plugins            *PluginSystemResult
	templatePaths      []string
}

var newRunRecorderFactory = NewRecorderFactory

func openRunSetup(ctx context.Context, cfg *Config, logger ports.Logger, startPlugins bool) (*runSetup, error) {
	return openRunSetupWithHistoryStore(ctx, cfg, logger, startPlugins, func(path string) (ports.HistoryStore, error) {
		return store.NewSQLiteHistoryStore(path)
	})
}

// openRunSetupWithHistoryStore keeps the external history boundary injectable
// for lifecycle tests while openRunSetup preserves production defaults.
func openRunSetupWithHistoryStore(
	ctx context.Context,
	cfg *Config,
	logger ports.Logger,
	startPlugins bool,
	openHistory func(string) (ports.HistoryStore, error),
) (*runSetup, error) {
	historyStore, err := openHistory(filepath.Join(cfg.StoragePath, "history.db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open history store: %w", err)
	}

	setup := &runSetup{
		cfg:           cfg,
		logger:        logger,
		historyStore:  historyStore,
		templatePaths: []string{".awf/templates", filepath.Join(cfg.StoragePath, "templates")},
	}
	if !startPlugins {
		return setup, nil
	}
	if err := setup.ensurePlugins(ctx); err != nil {
		_ = historyStore.Close()
		return nil, err
	}
	return setup, nil
}

func (s *runSetup) ensurePlugins(ctx context.Context) error {
	if s.plugins != nil {
		return nil
	}
	plugins, err := initializePluginSystem(ctx, s.cfg, s.logger)
	if err != nil {
		return fmt.Errorf("failed to initialize plugins: %w", err)
	}
	s.plugins = plugins
	return nil
}

func (s *runSetup) cleanup() {
	s.cleanupOnce.Do(func() {
		if s.plugins != nil && s.plugins.Cleanup != nil {
			s.plugins.Cleanup()
		}
		if !s.historyTransferred {
			_ = s.historyStore.Close()
		}
	})
}

func (s *runSetup) build(
	ctx context.Context,
	projectCfg *config.ProjectConfig,
	packName string,
	repo ports.WorkflowRepository,
	stateStore ports.StateStore,
	shellExecutor ports.CommandExecutor,
	modeOptions ...application.SetupOption,
) (*application.SetupResult, error) {
	agentAliases, err := agents.LoadAliases(projectCfg)
	if err != nil {
		return nil, fmt.Errorf("config error: %w", err)
	}

	params := executionWiringParams{
		Repository:          repo,
		StateStore:          stateStore,
		CommandExecutor:     shellExecutor,
		Logger:              s.logger,
		AgentAliases:        agentAliases,
		NotifyConfig:        application.NotifyConfig{DefaultBackend: projectCfg.Notify.DefaultBackend},
		ProjectReference:    projectCfg.ProjectReference,
		HistoryStore:        s.historyStore,
		TemplatePaths:       s.templatePaths,
		AgentRoleRepository: roles.NewFilesystemAgentRoleRepository(s.logger),
		CLIExecutor:         agents.NewExecCLIExecutor(),
		PackName:            packName,
		PackWorkflowLoader:  newPackResolver(newPackDiscoverer()),
		RecorderFactory:     newRunRecorderFactory(),
		TranscriptDir:       filepath.Join(s.cfg.StoragePath, "transcripts"),
		ModeOptions: append(
			[]application.SetupOption{application.WithUserInputReader(ui.NewStdinInputReader(os.Stdin, os.Stdout))},
			modeOptions...,
		),
		InjectedOptions: s.cfg.ExecutionSetupOptions,
	}
	if plugins := s.plugins; plugins != nil {
		params.PluginProviders = terminalPluginProviders(s.cfg, plugins, s.logger)
		params.PluginState = plugins.Service
		params.PluginService = plugins.Service
		params.EventPublisher = plugins.EventPublisher
	}

	result, err := assembleExecutionWiring(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize execution: %w", err)
	}
	s.historyTransferred = true
	return result, nil
}

func terminalPluginProviders(cfg *Config, plugins *PluginSystemResult, logger ports.Logger) application.PluginProviders {
	providers := application.PluginProviders{Operations: discoveredOperationProvider(cfg, plugins)}
	if plugins.RPCManager != nil {
		providers.Validators = plugins.RPCManager.ValidatorProvider(0)
		providers.StepTypes = plugins.RPCManager.StepTypeProvider(logger)
	}
	return providers
}

// runDryRun executes a dry-run of the workflow, showing the execution plan without running commands.
func runDryRun(cmd *cobra.Command, cfg *Config, workflowName string, inputFlags []string, _ bool) error {
	// Parse inputs
	inputs, err := parseInputFlags(inputFlags)
	if err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}

	// Create output writer for JSON/quiet formats
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)

	// Create formatter for text output
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	// Initialize dependencies
	repo, workflowName := newWorkflowRepositoryForIdentifier(workflowName)
	stateStore := store.NewJSONStore(cfg.StoragePath + "/states")
	shellExecutor := executor.NewShellExecutor()
	logger := &cliLogger{
		formatter: formatter,
		verbose:   cfg.Verbose,
		silent:    cfg.OutputFormat == ui.FormatJSON || cfg.OutputFormat == ui.FormatTable,
	}
	resolver := interpolation.NewTemplateResolver()
	exprEvaluator := infraexpression.NewExprEvaluator()

	// Load project config from .awf/config.yaml
	projectCfg, err := loadProjectConfig(logger)
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}

	// Merge config inputs with CLI inputs (CLI wins)
	inputs = application.MergeInputs(projectCfg.Inputs, inputs)

	// Create services
	exprValidator := infraexpression.NewExprValidator()
	wfSvc := application.NewWorkflowService(repo, stateStore, shellExecutor, logger, exprValidator)
	dryRunExec := application.NewDryRunExecutor(wfSvc, resolver, exprEvaluator, logger)
	dryRunExec.SetAWFPaths(xdg.AWFPaths())

	// Setup template service for workflow template expansion
	templatePaths := []string{
		".awf/templates",
		filepath.Join(cfg.StoragePath, "templates"),
	}
	templateRepo := repository.NewYAMLTemplateRepository(templatePaths)
	templateSvc := application.NewTemplateService(templateRepo, logger)
	dryRunExec.SetTemplateService(templateSvc)

	// Execute dry-run
	plan, err := dryRunExec.Execute(cmd.Context(), workflowName, inputs)
	if err != nil {
		return writeErrorAndExit(writer, fmt.Errorf("dry-run failed: %w", err), categorizeError(err))
	}

	// Output the plan
	dryRunFormatter := ui.NewDryRunFormatter(cmd.OutOrStdout(), !cfg.NoColor)
	return writer.WriteDryRun(plan, dryRunFormatter)
}

// runInteractive executes the workflow in interactive step-by-step mode (F020).
//
// F108 routed every interface through the single-core facade and severed the legacy
// InteractiveExecutor wiring, which silently removed the entire interactive feature
// (step preview, per-step continue/skip/abort/inspect/edit/retry prompts, breakpoints,
// "Type: command/parallel" details). F110 G3 restores it.
//
// The facade's Run surface streams a workflow to completion with no per-step parking for
// the legacy interactive action set, and RunStep executes a single step in isolation with
// a fresh interpolation context (no transition resolution or cross-step state threading) —
// neither can drive the documented stepping UX without re-architecting the facade event
// model. The application-layer InteractiveExecutor (still present and the behavioral spec
// mined by interactive_test.go) already owns that loop: step traversal, breakpoint gating,
// the prompt action set, inspect/edit parking, retry, and state checkpointing. We re-wire
// it here from the interface layer (an arch-permitted interfaces-cli -> application edge,
// matching the pre-F108 design) so interactive runs regain full parity. Non-interactive
// run/resume/run-step paths remain facade-routed.
func runInteractive(cmd *cobra.Command, cfg *Config, workflowName string, inputFlags, breakpointFlags []string, skipPlugins bool) error {
	// Parse inputs
	inputs, err := parseInputFlags(inputFlags)
	if err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}

	// Parse breakpoints (flatten comma-separated values). An empty/nil breakpoint set means
	// pause at every step; a non-empty set pauses only at the named steps.
	var breakpoints []string
	for _, bp := range breakpointFlags {
		for b := range strings.SplitSeq(bp, ",") {
			b = strings.TrimSpace(b)
			if b != "" {
				breakpoints = append(breakpoints, b)
			}
		}
	}

	// Create formatter for text output
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)

	// Setup context with signal handling so Ctrl+C aborts a parked prompt gracefully.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	signalCleanup := setupSignalHandler(ctx, cancel, nil)
	defer signalCleanup()

	// Initialize dependencies
	repo, workflowName := newWorkflowRepositoryForIdentifier(workflowName)
	stateStore := store.NewJSONStore(cfg.StoragePath + "/states")
	var shellExecutor ports.CommandExecutor = executor.NewShellExecutor()
	if cfg.CommandExecutor != nil {
		shellExecutor = cfg.CommandExecutor
	}
	logger := &cliLogger{
		formatter: formatter,
		verbose:   cfg.Verbose,
		silent:    false,
	}
	resolver := interpolation.NewTemplateResolver()
	exprEvaluator := infraexpression.NewExprEvaluator()

	// Merge config inputs with CLI inputs (CLI wins) so config-provided required inputs
	// are honored without prompting, matching the standard run path (B007).
	projectCfg, cfgErr := loadProjectConfig(logger)
	if cfgErr != nil {
		return writeErrorAndExit(writer, fmt.Errorf("config error: %w", cfgErr), categorizeError(cfgErr))
	}
	inputs = application.MergeInputs(projectCfg.Inputs, inputs)

	setup, err := openRunSetup(ctx, cfg, logger, false)
	if err != nil {
		return err
	}
	defer setup.cleanup()

	packName, _ := parseWorkflowNamespace(workflowName)
	setupResult, err := setup.build(ctx, projectCfg, packName, repo, stateStore, shellExecutor)
	if err != nil {
		return err
	}
	defer setupResult.Cleanup()

	parallelExecutor := application.NewParallelExecutor(logger)

	// Create interactive prompt bound to the command's I/O streams (tests inject stdin).
	prompt := ui.NewCLIPrompt(cmd.InOrStdin(), cmd.OutOrStdout(), !cfg.NoColor)

	// Create interactive executor
	interactiveExec := application.NewInteractiveExecutor(
		setupResult.WorkflowSvc, shellExecutor, parallelExecutor, stateStore,
		logger, resolver, exprEvaluator, prompt,
	)

	// Setup template service for workflow template expansion
	templateRepo := repository.NewYAMLTemplateRepository(setup.templatePaths)
	templateSvc := application.NewTemplateService(templateRepo, logger)
	interactiveExec.SetTemplateService(templateSvc)
	interactiveExec.SetAWFPaths(xdg.AWFPaths())
	interactiveExec.SetProjectReference(projectCfg.ProjectReference)
	if !skipPlugins {
		// Share the command lifecycle between prerequisite checks and confirmed
		// operations. Previewing a workflow without prerequisites starts nothing.
		interactiveExec.SetPluginVersionLookupFactory(func(ctx context.Context) (ports.PluginVersionLookup, error) {
			if err := setup.ensurePlugins(ctx); err != nil {
				return nil, err
			}
			return setup.plugins.Service, nil
		})
		interactiveExec.SetOperationProviderFactory(func(ctx context.Context) (ports.OperationProvider, func(), error) {
			if err := setup.ensurePlugins(ctx); err != nil {
				var cleanup func()
				return nil, cleanup, err
			}
			return discoveredOperationProvider(cfg, setup.plugins), nil, nil
		})
	}

	// Set breakpoints if specified (nil/empty => pause at every step).
	if len(breakpoints) > 0 {
		interactiveExec.SetBreakpoints(breakpoints)
	}

	// Execute interactive workflow
	_, execErr := interactiveExec.RunWithOptions(ctx, workflowName, inputs, ports.ValidateOptions{SkipPlugins: skipPlugins})
	if execErr != nil {
		// Context cancellation is a graceful interactive abort, not an error.
		if errors.Is(execErr, context.Canceled) {
			return nil
		}
		return writeErrorAndExit(writer, execErr, categorizeError(execErr))
	}

	return nil
}

func parseInputFlags(flags []string) (map[string]any, error) {
	inputs := make(map[string]any)

	for _, flag := range flags {
		parts := strings.SplitN(flag, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid input format '%s', expected key=value", flag)
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" {
			return nil, errors.New("input key cannot be empty")
		}

		// Resolve @prompts/ prefix to file content
		resolved, err := resolvePromptInput(value)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve prompt for '%s': %w", key, err)
		}
		inputs[key] = resolved
	}

	return inputs, nil
}

// promptPrefix is the prefix for referencing prompt files.
const promptPrefix = "@prompts/"

// resolvePromptInput resolves a value that may reference a prompt file.
// If the value starts with @prompts/, the file content is loaded by searching
// multiple paths in priority order (local first, then global).
// Otherwise, the value is returned as-is.
func resolvePromptInput(value string) (string, error) {
	if !strings.HasPrefix(value, promptPrefix) {
		return value, nil
	}

	// Extract relative path after @prompts/
	relativePath := strings.TrimPrefix(value, promptPrefix)

	// Security: block path traversal and absolute paths
	if strings.Contains(relativePath, "..") || filepath.IsAbs(relativePath) || strings.HasPrefix(relativePath, "/") {
		return "", fmt.Errorf("invalid prompt path: path traversal not allowed")
	}

	// Search multiple paths in priority order
	return resolvePromptFromPaths(relativePath, BuildPromptPaths())
}

// resolvePromptFromPaths searches for a prompt file across multiple paths in priority order.
// Returns the content of the first found prompt file.
func resolvePromptFromPaths(relativePath string, paths []repository.SourcedPath) (string, error) {
	// Preallocate for all search paths
	searchedPaths := make([]string, 0, len(paths))

	for _, sp := range paths {
		fullPath := filepath.Join(sp.Path, relativePath)
		searchedPaths = append(searchedPaths, fullPath)

		// Check if file exists and is a regular file (not a directory)
		info, err := os.Stat(fullPath)
		if err != nil {
			// File doesn't exist in this path, continue to next
			continue
		}
		if info.IsDir() {
			// Path exists but is a directory, not a file - this is an error
			return "", fmt.Errorf("prompt path is a directory, not a file: %s", fullPath)
		}

		// File found - read and return content
		content, err := os.ReadFile(fullPath)
		if err != nil {
			return "", fmt.Errorf("failed to read prompt file %s: %w", fullPath, err)
		}

		return strings.TrimSpace(string(content)), nil
	}

	// File not found in any path
	if len(searchedPaths) == 0 {
		return "", fmt.Errorf("prompt '%s' not found: no search paths configured", relativePath)
	}
	return "", fmt.Errorf("prompt '%s' not found in any of the search paths: %s",
		relativePath, strings.Join(searchedPaths, ", "))
}

// categorizeError maps errors to exit codes using a two-phase approach:
//  1. Check for StructuredError via errors.As() and use its ExitCode()
//  2. Fall back to legacy string matching for unconverted errors
//
// This enables incremental migration from string-based to structured errors
// while preserving backward compatibility (ADR-003).
//
// Exit code mapping:
//   - 1 (ExitUser): User input errors
//   - 2 (ExitWorkflow): Workflow definition errors
//   - 3 (ExitExecution): Runtime execution errors (default)
//   - 4 (ExitSystem): System/infrastructure errors
func categorizeError(err error) int {
	if err == nil {
		return ExitExecution
	}

	// Phase 1 - Check for StructuredError first
	var structuredErr *domerrors.StructuredError
	if errors.As(err, &structuredErr) {
		return structuredErr.ExitCode()
	}

	// Phase 2 - Fall back to legacy string matching
	errStr := err.Error()

	switch {
	case strings.Contains(errStr, "EXECUTION.PLUGIN."):
		return ExitExecution
	case strings.Contains(errStr, "not found"):
		return ExitUser
	case strings.Contains(errStr, "invalid"):
		return ExitWorkflow
	case strings.Contains(errStr, "timeout"):
		return ExitExecution
	case strings.Contains(errStr, "exit code"):
		return ExitExecution
	case strings.Contains(errStr, "permission"):
		return ExitSystem
	default:
		return ExitExecution
	}
}

// exitError wraps an error with an exit code.
type exitError struct {
	code    int
	err     error
	handled bool // error message was already written to output
}

func (e *exitError) Error() string {
	return e.err.Error()
}

func (e *exitError) Unwrap() error {
	return e.err
}

func (e *exitError) ExitCode() int {
	return e.code
}

func (e *exitError) Handled() bool {
	return e.handled
}

// writeErrorAndExit writes the error through WriteError and returns an exitError
// marked as handled so main.go won't double-print.
func writeErrorAndExit(writer *ui.OutputWriter, err error, exitCode int) error {
	if writeErr := writer.WriteError(err, exitCode); writeErr != nil {
		return writeErr
	}
	return &exitError{code: exitCode, err: err, handled: true}
}

// cliLogger implements ports.Logger for CLI output.
type cliLogger struct {
	formatter *ui.Formatter
	verbose   bool
	silent    bool // Suppress all output (for JSON format)
	context   map[string]any
}

func (l *cliLogger) Debug(msg string, keysAndValues ...any) {
	if l.silent {
		return
	}
	if l.verbose {
		l.formatter.Debug(formatLog(msg, l.mergeContext(keysAndValues)...))
	}
}

func (l *cliLogger) Info(msg string, keysAndValues ...any) {
	if l.silent {
		return
	}
	l.formatter.Info(formatLog(msg, l.mergeContext(keysAndValues)...))
}

func (l *cliLogger) Warn(msg string, keysAndValues ...any) {
	if l.silent {
		return
	}
	l.formatter.Warning(formatLog(msg, l.mergeContext(keysAndValues)...))
}

func (l *cliLogger) Error(msg string, keysAndValues ...any) {
	if l.silent {
		return
	}
	l.formatter.Error(formatLog(msg, l.mergeContext(keysAndValues)...))
}

func (l *cliLogger) WithContext(ctx map[string]any) ports.Logger {
	merged := make(map[string]any)
	maps.Copy(merged, l.context)
	maps.Copy(merged, ctx)
	return &cliLogger{
		formatter: l.formatter,
		verbose:   l.verbose,
		silent:    l.silent,
		context:   merged,
	}
}

func (l *cliLogger) mergeContext(keysAndValues []any) []any {
	if len(l.context) == 0 {
		return keysAndValues
	}
	result := make([]any, 0, len(keysAndValues)+len(l.context)*2)
	for k, v := range l.context {
		result = append(result, k, v)
	}
	result = append(result, keysAndValues...)
	return result
}

func formatLog(msg string, keysAndValues ...any) string {
	if len(keysAndValues) == 0 {
		return msg
	}

	parts := []string{msg}
	for i := 0; i < len(keysAndValues); i += 2 {
		if i+1 < len(keysAndValues) {
			parts = append(parts, fmt.Sprintf("%v=%v", keysAndValues[i], keysAndValues[i+1]))
		}
	}
	return strings.Join(parts, " ")
}

// runSingleStep executes a single step from a workflow.
func runSingleStep(
	cmd *cobra.Command,
	cfg *Config,
	workflowName string,
	stepName string,
	inputFlags []string,
	mockFlags []string,
	skipPlugins bool,
) error {
	// Parse inputs
	inputs, err := parseInputFlags(inputFlags)
	if err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}

	// Parse mocks
	mocks, err := ParseMockFlags(mockFlags)
	if err != nil {
		return fmt.Errorf("invalid mock: %w", err)
	}

	// Create formatter for text output
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	// Setup context with signal handling
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	cleanup := setupSignalHandler(ctx, cancel, func() {
		formatter.Warning("\nReceived interrupt signal, cancelling...")
	})
	defer cleanup()

	// Initialize dependencies
	repo, workflowName := newWorkflowRepositoryForIdentifier(workflowName)
	stateStore := store.NewJSONStore(cfg.StoragePath + "/states")
	var shellExecutor ports.CommandExecutor = executor.NewShellExecutor()
	if cfg.CommandExecutor != nil {
		shellExecutor = cfg.CommandExecutor
	}
	logger := &cliLogger{
		formatter: formatter,
		verbose:   cfg.Verbose,
		silent:    cfg.Quiet,
	}

	// Load project config from .awf/config.yaml
	projectCfg, err := loadProjectConfig(logger)
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}

	setup, err := openRunSetup(ctx, cfg, logger, !skipPlugins)
	if err != nil {
		return err
	}
	defer setup.cleanup()

	packName, _ := parseWorkflowNamespace(workflowName)
	stepSetupResult, err := setup.build(ctx, projectCfg, packName, repo, stateStore, shellExecutor)
	if err != nil {
		return err
	}
	defer stepSetupResult.Cleanup()

	execSvc := stepSetupResult.ExecService

	// Route through the facade so the single-step path is no longer a direct
	// ExecutionService caller (F108 last non-facade execution path).
	// RunStep is a CLI-only operation on ports.SingleStepRunner (M1); the
	// production Adapter implements both WorkflowFacade and SingleStepRunner.
	runFacade := buildRunCapableFacade(execSvc, stepSetupResult.WorkflowSvc, setup.historyStore, repo, infraTranscript.NewNopRecorder(), logger)
	if runFacade == nil {
		return fmt.Errorf("failed to initialize execution facade for step")
	}
	configureFacadeInput(runFacade, cmd.InOrStdin(), cmd.OutOrStdout())
	stepRunner, ok := runFacade.(ports.SingleStepRunner)
	if !ok {
		return fmt.Errorf("execution facade does not support single-step execution")
	}

	// Show start message
	if !cfg.Quiet {
		formatter.Info(fmt.Sprintf("Running single step: %s from workflow: %s", stepName, workflowName))
	}
	startTime := time.Now()

	// Execute single step via SingleStepRunner
	stepRes, execErr := stepRunner.RunStep(ctx, ports.RunStepRequest{
		Identifier: workflowName,
		StepName:   stepName,
		Inputs:     inputs,
		Mocks:      mocks,
		ValidateOpts: ports.ValidateOptions{
			SkipPlugins: skipPlugins,
		},
	})

	// Calculate duration
	duration := time.Since(startTime).Round(time.Millisecond)

	if execErr != nil {
		// Create writer for error routing
		writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), ui.FormatText, cfg.NoColor, cfg.NoHints)
		return writeErrorAndExit(writer, execErr, categorizeError(execErr))
	}

	// Display result
	if stepRes.Output != "" && !cfg.Quiet {
		formatter.Printf("\n--- [%s] stdout ---\n", stepRes.StepName)
		formatter.Printf("%s", stepRes.Output)
	}
	if stepRes.Stderr != "" && !cfg.Quiet {
		formatter.Printf("\n--- [%s] stderr ---\n", stepRes.StepName)
		formatter.Printf("%s", stepRes.Stderr)
	}

	if stepRes.Status == ports.RunStateCompleted {
		formatter.Success(fmt.Sprintf("Step '%s' completed successfully in %s", stepName, duration))
	} else {
		formatter.Error(fmt.Sprintf("Step '%s' failed (exit code: %d)", stepName, stepRes.ExitCode))
	}

	return nil
}

// ParseMockFlags parses --mock flags into a map.
// Format: states.step_name.Output=value
func ParseMockFlags(flags []string) (map[string]string, error) {
	mocks := make(map[string]string)

	for _, flag := range flags {
		parts := strings.SplitN(flag, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid mock format '%s', expected key=value", flag)
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" {
			return nil, errors.New("mock key cannot be empty")
		}
		mocks[key] = value
	}

	return mocks, nil
}

// loadProjectConfig loads the project configuration from .awf/config.yaml.
// Returns empty config if the file doesn't exist.
func loadProjectConfig(_ ports.Logger) (*config.ProjectConfig, error) {
	configPath := xdg.LocalConfigPath()
	return config.NewYAMLConfigLoader(configPath).Load()
}

// hasMissingRequiredInputs reports whether any required workflow input is absent from inputs.
func hasMissingRequiredInputs(wf *workflow.Workflow, inputs map[string]any) bool {
	if wf == nil {
		return false
	}
	for _, input := range wf.Inputs {
		if input.Required {
			if _, exists := inputs[input.Name]; !exists {
				return true
			}
		}
	}
	return false
}

// collectMissingInputsIfNeeded checks if required inputs are missing and
// prompts the user interactively if stdin is a terminal.
//
// Returns:
//   - Updated inputs map with collected values
//   - Error if stdin is not a terminal and inputs are missing
func collectMissingInputsIfNeeded(
	ctx context.Context,
	cmd *cobra.Command,
	wf *workflow.Workflow,
	inputs map[string]any,
	cfg *Config,
	logger ports.Logger,
) (map[string]any, error) {
	// Check if any required inputs are missing
	if !hasMissingRequiredInputs(wf, inputs) {
		return inputs, nil
	}

	// Check if stdin is a terminal
	if !isTerminal(cmd.InOrStdin()) {
		// Build lists for MissingInputHintGenerator
		var missingInputs, requiredInputs []string
		for _, input := range wf.Inputs {
			if input.Required {
				requiredInputs = append(requiredInputs, input.Name)
				if _, exists := inputs[input.Name]; !exists {
					missingInputs = append(missingInputs, input.Name)
				}
			}
		}
		return nil, domerrors.NewUserError(
			domerrors.ErrorCodeUserInputValidationFailed,
			"missing required inputs and stdin is not a terminal; provide inputs via --input flags",
			map[string]any{
				"missing_inputs":  missingInputs,
				"required_inputs": requiredInputs,
			},
			nil,
		)
	}

	// Create collector and service
	colorizer := ui.NewColorizer(!cfg.NoColor)
	promptOut := cmd.OutOrStdout()
	if cfg.OutputFormat == ui.FormatJSON {
		promptOut = cmd.ErrOrStderr()
	}
	collector := ui.NewCLIInputCollector(cmd.InOrStdin(), promptOut, colorizer)
	service := application.NewInputCollectionService(collector, logger)

	// Collect missing inputs
	return service.CollectMissingInputs(ctx, wf, inputs)
}

// buildRunCapableFacade constructs an execution-capable ports.WorkflowFacade for the CLI
// `run` path (F108 T070 enabler). Unlike the read-only AutoFacade in config.go (zero
// ExecutionService), this Adapter wraps the REAL ExecutionService built by ExecutionSetup,
// a Resolver over the same repo + pack discoverer, and the SAME transcript recorder used by
// the run so transcript events stream into the RunSession. Returns nil when no execution
// service is available so callers can fall back to the legacy direct-execution path.
func buildRunCapableFacade(
	execSvc *application.ExecutionService,
	workflowSvc *application.WorkflowService,
	historyStore ports.HistoryStore,
	repo ports.WorkflowRepository,
	recorder ports.Recorder,
	logger ports.Logger,
) ports.WorkflowFacade {
	if execSvc == nil {
		return nil
	}
	// The Adapter is the sole Recorder.Subscribe caller (SC-001). If transcript wiring
	// failed (nil recorder), give it a NopRecorder whose Subscribe yields an already-closed
	// channel — the Adapter tolerates this and still emits the terminal event.
	facadeRecorder := recorder
	if facadeRecorder == nil {
		facadeRecorder = infraTranscript.NewNopRecorder()
	}
	discoverer := newPackDiscoverer()
	resolver := application.NewResolver(discoverer, repo)
	historySvc := application.NewHistoryService(historyStore, logger)
	adapter := application.NewAdapter(
		workflowSvc,
		execSvc,
		historySvc,
		resolver,
		facadeRecorder,
		application.NewSessionRegistry(),
	)
	// Wire the user-input edge so interactive conversation turns route through the
	// RunSession parking mechanism (EventInputRequired -> RunSession.Respond) instead
	// of a process-global stdin read that EOFs before the agent runs (F110 G4). The
	// CLI run driver (runWorkflowViaFacade) answers these parks from stdin. The reader
	// passed here is a non-nil signal that the CLI owns input; the Adapter binds a
	// session-scoped bridge per run.
	adapter.SetUserInputReader(ui.NewStdinInputReader(os.Stdin, os.Stdout))
	return adapter
}

// runWorkflowViaFacade streams text progress or emits a single JSON result once
// the session has finished. Dispatch errors have no session or workflow ID.
func runWorkflowViaFacade(
	ctx context.Context,
	cmd *cobra.Command,
	cfg *Config,
	writer *ui.OutputWriter,
	formatter *ui.Formatter,
	workflowName string,
	inputs map[string]any,
) error {
	promptOut := writer.Out()
	if writer.IsJSONFormat() {
		promptOut = cmd.ErrOrStderr()
	}
	configureFacadeInput(cfg.Facade, cmd.InOrStdin(), promptOut)
	start := time.Now()
	session, err := cfg.Facade.Run(ctx, ports.RunRequest{
		Identifier: workflowName,
		Inputs:     inputs,
	})
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}
	defer func() { _ = session.Close() }()

	var activeStep string
	var failure *ports.Event
	render := func(ev ports.Event) {
		if writer.IsJSONFormat() {
			return
		}
		// The facade uses the same terminal event for failures and cancellations.
		// Wait for the typed session error before displaying either outcome.
		if ev.Kind == ports.EventWorkflowFailed {
			failure = &ev
			return
		}
		if step, ok := ev.Payload.(*ports.EnrichedStepPayload); ok && step != nil {
			if ev.Kind == ports.EventStepStarted {
				activeStep = step.StepName
			} else if ev.Kind == ports.EventStepCompleted && activeStep == step.StepName {
				activeStep = ""
			}
		}
		renderFacadeEvent(formatter, &ev)
	}
	// The production facade has no run.started transcript event.
	render(ports.Event{Kind: ports.EventRunStarted, RunID: session.ID()})
	input := ui.NewStdinInputReader(cmd.InOrStdin(), promptOut)
	runErr := drainRunSession(ctx, session, input, render)
	if writer.IsJSONFormat() {
		return writeStructuredRunResult(writer, session.ID(), time.Since(start).Milliseconds(), runErr)
	}
	if errors.Is(runErr, context.Canceled) {
		renderCancellation(formatter, activeStep, errors.Is(context.Cause(ctx), errUserInterrupt))
		formatter.Debug(runErr.Error())
		return &exitError{code: ExitExecution, err: runErr, handled: true}
	}
	if runErr != nil {
		if failure != nil {
			renderFacadeEvent(formatter, failure)
		}
		return writeErrorAndExit(writer, runErr, categorizeError(runErr))
	}
	return nil
}

// Even in JSON mode the CLI must answer parked conversation turns before
// the session can complete. The session error takes priority over event text.
func drainRunSession(ctx context.Context, session ports.RunSession, input ports.UserInputReader, render func(ports.Event)) error {
	var terminalErr error
	for ev := range session.Events() {
		if ev.Kind == ports.EventInputRequired {
			value, readErr := input.ReadInput(ctx)
			if readErr != nil {
				// An empty response ends the conversation on EOF or cancellation.
				value = ""
			}
			_ = session.Respond(ports.InputResponse{Value: value}) //nolint:errcheck // a closed/duplicate respond is non-fatal; the run terminates via its own events
			continue
		}
		if ev.Kind == ports.EventWorkflowFailed {
			terminalErr = terminalRunError(ev.Payload)
		}
		render(ev)
	}
	if err := session.Err(); err != nil {
		return err
	}
	return terminalErr
}

func terminalRunError(payload any) error {
	if terminal, ok := payload.(*ports.EnrichedTerminal); ok {
		if terminal != nil && terminal.Error != "" {
			return fmt.Errorf("workflow failed: %s", terminal.Error)
		}
	} else if payload != nil {
		return fmt.Errorf("workflow failed: %v", payload)
	}
	return errors.New("workflow failed")
}

func writeStructuredRunResult(writer *ui.OutputWriter, workflowID string, durationMs int64, runErr error) error {
	result := ui.RunResult{WorkflowID: workflowID, Status: "completed", DurationMs: durationMs}
	if runErr != nil {
		result.Status = "failed"
		result.Error = runErr.Error()
	}
	if err := writer.WriteRunResult(&result); err != nil {
		return err
	}
	if runErr != nil {
		return &exitError{code: categorizeError(runErr), err: runErr, handled: writer.IsJSONFormat()}
	}
	return nil
}

// isTerminal checks if the given reader is connected to a terminal.
func isTerminal(r io.Reader) bool {
	if f, ok := r.(*os.File); ok {
		return term.IsTerminal(int(f.Fd())) //nolint:gosec // G115: file descriptor values are within int range on all supported platforms
	}
	return false
}

// configureFacadeInput preserves command-owned input for both preflight and the
// session input bridge; embedded callers may provide scripted in-memory input.
func configureFacadeInput(facade ports.WorkflowFacade, input io.Reader, output io.Writer) {
	if configurable, ok := facade.(interface{ SetUserInputReader(ports.UserInputReader) }); ok {
		configurable.SetUserInputReader(ui.NewStdinInputReader(input, output))
	}
}
