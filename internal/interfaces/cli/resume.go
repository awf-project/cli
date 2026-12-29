package cli

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/audit"
	"github.com/awf-project/cli/internal/infrastructure/config"
	"github.com/awf-project/cli/internal/infrastructure/executor"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	newResumeTracer      = infraotel.NewTracerFromConfig
	newResumeAuditWriter = audit.NewWriterFromEnv
	wireResumeTranscript = WireTranscript
)

func newResumeCommand(cfg *Config) *cobra.Command {
	var listFlag bool
	var inputFlags []string
	var outputMode string

	cmd := &cobra.Command{
		Use:   "resume [workflow-id]",
		Short: "Resume an interrupted workflow",
		Long: `Resume an interrupted workflow from a selected step.

The workflow-id is the unique identifier shown when running a workflow.
Use --list to see all resumable workflows.
Checkpoints retain inputs and step outputs; --input key=value overrides saved inputs.
Older metadata-only checkpoints require missing inputs to be supplied again.
Use --from <step-name> to replay selected steps when needed.
Replayed steps execute again, including any external side effects.

Examples:
  awf resume --list
  awf resume abc123-def456
  awf resume abc123-def456 --input max_tokens=5000
  awf resume abc123-def456 --from current
  awf resume abc123-def456 --from previous
  awf resume abc123-def456 --input project=my-project --from validate`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if listFlag {
				return runResumeList(cmd, cfg)
			}
			if len(args) == 0 {
				return fmt.Errorf("workflow-id required (use --list to see resumable workflows)")
			}
			if outputMode != "" {
				mode, err := ParseOutputMode(outputMode)
				if err != nil {
					return err
				}
				cfg.OutputMode = mode
			}
			return runResume(cmd, cfg, args[0], inputFlags)
		},
	}

	cmd.Flags().BoolVarP(&listFlag, "list", "l", false, "List resumable workflows")
	cmd.Flags().StringArrayVarP(&inputFlags, "input", "i", nil, "Override an input parameter (key=value)")
	cmd.Flags().StringVarP(&outputMode, "output", "o", "silent", "Output mode: silent, streaming, buffered")
	cmd.Flags().String("from", "current", "Step to resume from: current (default), previous, or <step-name>")
	cmd.Flags().StringVar(&cfg.OtelProfile, "otel-profile", "", "OpenTelemetry telemetry profile")

	return cmd
}

func runResumeList(cmd *cobra.Command, cfg *Config) error {
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)

	// Route through WorkflowFacade when wired (T069). resume-list has no dedicated
	// facade method (ports.WorkflowFacade is List/Validate/Status/History/Run/Resume),
	// so it is served by History + a resumable filter: any record whose status is not
	// "completed" is resumable.
	if cfg.Facade != nil {
		return runResumeListViaFacade(cmd, cfg, writer, cmd.Context())
	}

	// Facade not wired: return a meaningful error stub. Production always wires
	// the facade via NewRootCommandAutoFacade, so this branch is never reached in
	// normal usage.
	err := fmt.Errorf("resume --list requires facade wiring (use NewRootCommandAutoFacade)")
	return writeErrorAndExit(writer, err, ExitSystem)
}

// runResumeListViaFacade serves resume-list through ports.WorkflowFacade.History
// (T069). The facade exposes no ResumeList method, so resumable runs are derived
// by filtering History records to any run whose status is not "completed".
func runResumeListViaFacade(cmd *cobra.Command, cfg *Config, writer *ui.OutputWriter, ctx context.Context) error { //nolint:revive // context.Context not first param: writer is a pre-built dependency, not a new chain
	records, err := cfg.Facade.History(ctx, ports.HistoryFilter{Limit: math.MaxInt})
	if err != nil {
		return writeErrorAndExit(writer, fmt.Errorf("list history: %w", err), ExitSystem)
	}

	latestByWorkflow := make(map[string]*ports.RunRecord, len(records))
	for i := range records {
		rec := &records[i]
		workflowID := rec.WorkflowID
		if workflowID == "" {
			workflowID = rec.RunID
		}
		latest, found := latestByWorkflow[workflowID]
		if !found || resumeRecordIsLater(rec, latest) {
			latestByWorkflow[workflowID] = rec
		}
	}

	selected := make([]*ports.RunRecord, 0, len(latestByWorkflow))
	for _, rec := range latestByWorkflow {
		if rec.Status != ports.RunStateCompleted {
			selected = append(selected, rec)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if !selected[i].CompletedAt.Equal(selected[j].CompletedAt) {
			return selected[i].CompletedAt.After(selected[j].CompletedAt)
		}
		if selected[i].Attempt != selected[j].Attempt {
			return selected[i].Attempt > selected[j].Attempt
		}
		return resumeWorkflowID(selected[i]) < resumeWorkflowID(selected[j])
	})

	infos := make([]ui.ResumableInfo, 0, len(selected))
	for i := range selected {
		rec := selected[i]
		infos = append(infos, ui.ResumableInfo{
			WorkflowID:   resumeWorkflowID(rec),
			WorkflowName: rec.WorkflowName,
			Status:       string(rec.Status),
			UpdatedAt:    rec.CompletedAt.Format(time.RFC3339),
		})
	}

	if cfg.OutputFormat == ui.FormatJSON || cfg.OutputFormat == ui.FormatTable || cfg.OutputFormat == ui.FormatQuiet {
		return writer.WriteResumableList(infos)
	}

	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		NoColor: cfg.NoColor,
	})

	if len(infos) == 0 {
		formatter.Info("No resumable workflows found")
		return nil
	}

	formatter.Printf("Resumable workflows:\n\n")
	for _, info := range infos {
		formatter.Printf("  %s\n", info.WorkflowID)
		formatter.Printf("    Workflow: %s\n", info.WorkflowName)
		formatter.Printf("    Status:   %s\n", info.Status)
		formatter.Printf("    Current:  %s\n", info.CurrentStep)
		formatter.Printf("    Progress: %s\n", info.Progress)
		formatter.Printf("    Updated:  %s\n\n", info.UpdatedAt)
	}

	return nil
}

func resumeRecordIsLater(candidate, current *ports.RunRecord) bool {
	if candidate.Attempt > 0 || current.Attempt > 0 {
		if candidate.Attempt != current.Attempt {
			return candidate.Attempt > current.Attempt
		}
	}
	if !candidate.CompletedAt.Equal(current.CompletedAt) {
		return candidate.CompletedAt.After(current.CompletedAt)
	}
	return candidate.RunID > current.RunID
}

func resumeWorkflowID(rec *ports.RunRecord) string {
	if rec.WorkflowID != "" {
		return rec.WorkflowID
	}
	return rec.RunID
}

func runResume(cmd *cobra.Command, cfg *Config, workflowID string, inputFlags []string) error {
	// Parse input overrides (validated here so a bad key=value fails before any I/O).
	inputOverrides, err := parseInputFlags(inputFlags)
	if err != nil {
		return fmt.Errorf("invalid input: %w", err)
	}

	// Read --from flag; default is "current" (empty string means "resume from last persisted step").
	fromStep, err := cmd.Flags().GetString("from")
	if err != nil {
		fromStep = ""
	}
	// Normalize "current" (the flag default) to an empty string so the facade
	// receives the canonical "no override" value and can apply its own default.
	if fromStep == "current" {
		fromStep = ""
	}

	// Create output components
	writer := ui.NewOutputWriter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputFormat, cfg.NoColor, cfg.NoHints)
	formatter := ui.NewFormatter(cmd.OutOrStdout(), ui.FormatOptions{
		Verbose: cfg.Verbose,
		Quiet:   cfg.Quiet,
		NoColor: cfg.NoColor,
	})

	// Resume requires a RUN-CAPABLE facade (T069). The read-only AutoFacade in
	// cfg.Facade carries a zero ExecutionService, so it cannot re-drive a run. Build
	// the real execution stack here (mirroring the `run` path) and overwrite cfg.Facade
	// with a run-capable Adapter, then dispatch strictly through cfg.Facade.Resume — no
	// direct ExecutionService/ResumeService call remains in this file.
	runFacade, cleanup, err := buildResumeFacade(cmd, cfg, formatter)
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}
	defer cleanup()
	cfg.Facade = runFacade

	return runResumeViaFacade(cmd, cfg, writer, formatter, workflowID, inputOverrides, fromStep)
}

// buildResumeFacade returns a run-capable facade and its idempotent cleanup.
// On setup failure it releases any resources acquired before the error.
func buildResumeFacade(cmd *cobra.Command, cfg *Config, formatter *ui.Formatter) (ports.WorkflowFacade, func(), error) {
	return buildResumeFacadeWithHistoryStore(cmd, cfg, formatter, func(path string) (ports.HistoryStore, error) {
		return store.NewSQLiteHistoryStore(path)
	})
}

// buildResumeFacadeWithHistoryStore keeps lifecycle observability local to the
// CLI composition boundary while buildResumeFacade retains production defaults.
func buildResumeFacadeWithHistoryStore(
	cmd *cobra.Command,
	cfg *Config,
	formatter *ui.Formatter,
	openHistory func(string) (ports.HistoryStore, error),
) (facade ports.WorkflowFacade, cleanup func(), err error) {
	ctx := cmd.Context()
	if contextErr := ctx.Err(); contextErr != nil {
		return facade, cleanup, contextErr
	}

	silentOutput := cfg.OutputFormat == ui.FormatJSON || cfg.OutputFormat == ui.FormatTable
	logger := &cliLogger{
		formatter: formatter,
		verbose:   cfg.Verbose && !silentOutput,
		silent:    silentOutput,
	}
	projectCfg, err := loadProjectConfig(logger)
	if err != nil {
		return facade, cleanup, fmt.Errorf("config error: %w", err)
	}
	profile, err := resolveTelemetryProfile(cmd, cfg, projectCfg)
	if err != nil {
		return facade, cleanup, err
	}

	resources := &resumeResources{}
	cleanup = sync.OnceFunc(resources.close)
	tracer := resources.initTracer(ctx, logger, infraotel.TracerConfig{
		Endpoint:    projectCfg.Telemetry.Exporter,
		ServiceName: projectCfg.Telemetry.ServiceName,
		Profile:     profile,
	})
	agentAliases, err := agents.LoadAliases(projectCfg)
	if err != nil {
		cleanup()
		return nil, cleanup, fmt.Errorf("config error: %w", err)
	}

	facade, err = resources.build(
		ctx,
		cfg,
		logger,
		tracer,
		agentAliases,
		application.NotifyConfig{DefaultBackend: projectCfg.Notify.DefaultBackend},
		projectCfg.ProjectReference,
		projectCfg.AgentEvaluation,
		openHistory,
	)
	if err != nil {
		cleanup()
	}
	return facade, cleanup, err
}

type resumeResources struct {
	executionCleanup  func()
	pluginCleanup     func()
	auditCleanup      func()
	transcriptCleanup func() error
	tracerShutdown    func()
}

func (r *resumeResources) close() {
	if r.executionCleanup != nil {
		r.executionCleanup()
	}
	if r.pluginCleanup != nil {
		r.pluginCleanup()
	}
	if r.auditCleanup != nil {
		r.auditCleanup()
	}
	if r.transcriptCleanup != nil {
		_ = r.transcriptCleanup() //nolint:errcheck // best-effort transcript flush on cleanup
	}
	// Flush only after every producer has finished.
	if r.tracerShutdown != nil {
		r.tracerShutdown()
	}
}

func (r *resumeResources) initTracer(ctx context.Context, logger ports.Logger, cfg infraotel.TracerConfig) ports.Tracer {
	tracer, shutdown, err := newResumeTracer(ctx, cfg)
	if err != nil {
		logger.Warn("failed to initialize tracer, tracing disabled", "error", err)
		return ports.NopTracer{}
	}
	r.tracerShutdown = shutdown
	return tracer
}

func (r *resumeResources) build(
	ctx context.Context,
	cfg *Config,
	logger ports.Logger,
	tracer ports.Tracer,
	aliases map[string]agents.Alias,
	notifyConfig application.NotifyConfig,
	projectReference string,
	agentEvaluation config.AgentEvaluationConfig,
	openHistory func(string) (ports.HistoryStore, error),
) (ports.WorkflowFacade, error) {
	historyStore, err := openHistory(filepath.Join(cfg.StoragePath, "history.db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open history store: %w", err)
	}
	// ExecutionSetup takes ownership of history only after Build succeeds.
	r.executionCleanup = func() { _ = historyStore.Close() }

	plugins, err := initializePluginSystem(ctx, cfg, logger)
	if plugins != nil {
		r.pluginCleanup = plugins.Cleanup
	}
	if err != nil {
		return nil, fmt.Errorf("failed to initialize plugins: %w", err)
	}
	if plugins == nil {
		return nil, fmt.Errorf("failed to initialize plugins: missing plugin system")
	}

	opts := []application.SetupOption{
		application.WithUserInputReader(ui.NewStdinInputReader(os.Stdin, os.Stdout)),
		application.WithTracer(tracer),
	}
	opts = r.withAudit(opts, logger)
	opts, recorder := r.withTranscript(opts, logger, cfg.StoragePath)

	repo := NewWorkflowRepository()
	stateStore := store.NewJSONStore(cfg.StoragePath + "/states")
	shellExecutor := cfg.CommandExecutor
	if shellExecutor == nil {
		shellExecutor = executor.NewShellExecutor()
	}
	result, err := assembleExecutionWiring(ctx, executionWiringParams{
		Repository:       repo,
		StateStore:       stateStore,
		CommandExecutor:  shellExecutor,
		Logger:           logger,
		AgentAliases:     aliases,
		NotifyConfig:     notifyConfig,
		ProjectReference: projectReference,
		AgentEvaluation:  agentEvaluation,
		HistoryStore:     historyStore,
		TemplatePaths:    []string{".awf/templates", filepath.Join(cfg.StoragePath, "templates")},
		// Resume restores the authoritative pack name from persisted state.
		PackWorkflowLoader: newPackResolver(newPackDiscoverer()),
		PluginProviders:    terminalPluginProviders(cfg, plugins, logger),
		PluginState:        plugins.Service,
		PluginService:      plugins.Service,
		EventPublisher:     plugins.EventPublisher,
		RecorderFactory:    NewRecorderFactory(),
		TranscriptDir:      filepath.Join(cfg.StoragePath, "transcripts"),
		ModeOptions:        opts,
		InjectedOptions:    cfg.ExecutionSetupOptions,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize execution: %w", err)
	}
	r.executionCleanup = result.Cleanup

	facade := buildRunCapableFacade(result.ExecService, result.WorkflowSvc, historyStore, repo, recorder, logger)
	if facade == nil {
		return nil, fmt.Errorf("resume: failed to construct run-capable facade")
	}
	return facade, nil
}

func (r *resumeResources) withAudit(opts []application.SetupOption, logger ports.Logger) []application.SetupOption {
	writer, cleanup, err := newResumeAuditWriter()
	if err != nil {
		logger.Warn("failed to initialize audit writer, audit trail disabled", "error", err)
		return opts
	}
	if writer == nil {
		return opts
	}
	r.auditCleanup = cleanup
	return append(opts, application.WithAuditWriter(writer))
}

func (r *resumeResources) withTranscript(
	opts []application.SetupOption,
	logger ports.Logger,
	storagePath string,
) ([]application.SetupOption, ports.Recorder) {
	recorder, cleanup, err := wireResumeTranscript(uuid.NewString(), storagePath)
	if err != nil {
		logger.Warn("failed to initialize transcript recorder, transcripts disabled", "error", err)
		return opts, nil
	}
	r.transcriptCleanup = cleanup
	return append(opts, application.WithRecorder(recorder)), recorder
}

// runResumeViaFacade resumes a run through ports.WorkflowFacade.Resume (T069).
// The facade owns the resume lifecycle and returns a RunSession; this consumes the
// session's event stream to completion, then maps the terminal outcome to an exit
// code via categorizeError, mirroring the legacy path's result handling.
//
// inputOverrides and fromStep come from the --input and --from CLI flags respectively.
// A nil inputOverrides map reuses saved inputs. Older metadata-only checkpoints
// require missing required inputs to be supplied again.
// An empty fromStep means "resume from the current/last persisted step" (the facade default).
func runResumeViaFacade(cmd *cobra.Command, cfg *Config, writer *ui.OutputWriter, formatter *ui.Formatter, workflowID string, inputOverrides map[string]any, fromStep string) error {
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	silentOutput := cfg.OutputFormat == ui.FormatJSON || cfg.OutputFormat == ui.FormatTable
	if !silentOutput && cfg.OutputFormat != ui.FormatQuiet {
		formatter.Info(fmt.Sprintf("Resuming workflow: %s", workflowID))
	}
	startTime := time.Now()

	promptOut := writer.Out()
	if writer.IsJSONFormat() {
		promptOut = cmd.ErrOrStderr()
	}
	configureFacadeInput(cfg.Facade, cmd.InOrStdin(), promptOut)
	session, err := cfg.Facade.Resume(ctx, ports.ResumeRequest{
		RunID:          workflowID,
		InputOverrides: inputOverrides,
		FromStep:       fromStep,
	})
	if err != nil {
		return writeErrorAndExit(writer, err, categorizeError(err))
	}
	defer func() { _ = session.Close() }()

	// Resume uses the same parked conversation input as run, with summary-only output.
	input := ui.NewStdinInputReader(cmd.InOrStdin(), promptOut)
	execErr := drainRunSession(ctx, session, input, func(ports.Event) {})
	if silentOutput || cfg.OutputFormat == ui.FormatQuiet {
		return writeStructuredRunResult(writer, session.ID(), time.Since(startTime).Milliseconds(), execErr)
	}

	if execErr != nil {
		formatter.Info(fmt.Sprintf("Workflow ID: %s", session.ID()))
		return writeErrorAndExit(writer, execErr, categorizeError(execErr))
	}

	duration := time.Since(startTime).Round(time.Millisecond)
	formatter.Success(fmt.Sprintf("Workflow resumed and completed in %s", duration))
	formatter.Info(fmt.Sprintf("Workflow ID: %s", session.ID()))
	return nil
}
