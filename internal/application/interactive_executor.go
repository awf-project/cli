package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
	"github.com/google/uuid"
)

// InteractiveExecutor executes workflows in step-by-step interactive mode.
// It pauses before each step, prompts for user action, and displays results.
type InteractiveExecutor struct {
	wfSvc               *WorkflowService
	executor            ports.CommandExecutor
	parallelExecutor    ports.ParallelExecutor
	store               ports.StateStore
	logger              ports.Logger
	resolver            interpolation.Resolver
	evaluator           ports.ExpressionEvaluator
	hookExecutor        *HookExecutor
	loopExecutor        *LoopExecutor
	templateSvc         *TemplateService
	prompt              ports.InteractivePrompt
	breakpoints         map[string]bool // steps to pause at (nil = pause at all steps)
	stdoutWriter        io.Writer
	stderrWriter        io.Writer
	awfPaths            map[string]string
	projectReference    string
	process             processSnapshot // environment, working dir, user and hostname, read once
	pluginLookupFactory func(context.Context) (ports.PluginVersionLookup, error)
	operationMu         sync.Mutex
	operationFactory    func(context.Context) (ports.OperationProvider, func(), error)
	operationExec       *ExecutionService
	operationCleanup    func()
}

// NewInteractiveExecutor creates a new interactive executor.
func NewInteractiveExecutor(
	wfSvc *WorkflowService,
	executor ports.CommandExecutor,
	parallelExecutor ports.ParallelExecutor,
	store ports.StateStore,
	logger ports.Logger,
	resolver interpolation.Resolver,
	evaluator ports.ExpressionEvaluator,
	prompt ports.InteractivePrompt,
) *InteractiveExecutor {
	interactive := &InteractiveExecutor{
		wfSvc:            wfSvc,
		executor:         executor,
		parallelExecutor: parallelExecutor,
		store:            store,
		logger:           logger,
		resolver:         resolver,
		evaluator:        evaluator,
		hookExecutor:     NewHookExecutor(executor, logger, resolver),
		loopExecutor:     NewLoopExecutor(logger, evaluator, resolver),
		prompt:           prompt,
	}
	interactive.operationExec = NewExecutionServiceWithEvaluator(
		wfSvc, executor, parallelExecutor, store, logger, resolver, nil, evaluator,
	)
	return interactive
}

// SetPluginVersionLookupFactory defers plugin startup until a workflow declares
// AWF prerequisites. A lookup supplied by the workflow service takes precedence.
func (e *InteractiveExecutor) SetPluginVersionLookupFactory(factory func(context.Context) (ports.PluginVersionLookup, error)) {
	e.pluginLookupFactory = factory
}

// SetOperationProviderFactory configures lazy operation infrastructure. The
// factory is called only after the user confirms an operation step.
func (e *InteractiveExecutor) SetOperationProviderFactory(
	factory func(context.Context) (ports.OperationProvider, func(), error),
) {
	e.operationMu.Lock()
	defer e.operationMu.Unlock()
	e.operationFactory = factory
}

// SetTemplateService configures the template service for workflow expansion.
func (e *InteractiveExecutor) SetTemplateService(svc *TemplateService) {
	e.templateSvc = svc
}

// SetAWFPaths configures the AWF XDG directory paths for template interpolation.
// Keys: prompts_dir, config_dir, data_dir, workflows_dir, plugins_dir, scripts_dir.
func (e *InteractiveExecutor) SetAWFPaths(paths map[string]string) {
	e.awfPaths = paths
}

// SetProjectReference configures the opaque project reference captured by new
// interactive executions. Call it during setup, before Run or RunWithOptions.
func (e *InteractiveExecutor) SetProjectReference(projectReference string) {
	e.projectReference = projectReference
}

// SetBreakpoints sets specific steps to pause at.
// If breakpoints is nil or empty, all steps will pause.
func (e *InteractiveExecutor) SetBreakpoints(breakpoints []string) {
	if len(breakpoints) == 0 {
		e.breakpoints = nil
		return
	}
	e.breakpoints = make(map[string]bool)
	for _, bp := range breakpoints {
		e.breakpoints[bp] = true
	}
}

// SetOutputWriters configures streaming output writers.
func (e *InteractiveExecutor) SetOutputWriters(stdout, stderr io.Writer) {
	e.stdoutWriter = stdout
	e.stderrWriter = stderr
}

// Run executes the workflow in interactive mode with prerequisite validation enabled.
func (e *InteractiveExecutor) Run(ctx context.Context, workflowName string, inputs map[string]any) (*workflow.ExecutionContext, error) {
	return e.RunWithOptions(ctx, workflowName, inputs, ports.ValidateOptions{})
}

// RunWithOptions executes the workflow in interactive mode using the supplied validation options.
//
//nolint:gocognit // Complexity 40: interactive execution loop handles user prompts, breakpoints, step inspection, state persistence. Interactive debugging requires this complexity.
func (e *InteractiveExecutor) RunWithOptions(
	ctx context.Context,
	workflowName string,
	inputs map[string]any,
	opts ports.ValidateOptions,
) (*workflow.ExecutionContext, error) {
	defer e.cleanupOperationProvider()
	// Check for context cancellation
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("interactive execution cancelled: %w", ctx.Err())
	default:
	}

	// Load workflow
	wf, err := e.wfSvc.GetWorkflow(ctx, workflowName)
	if err != nil {
		return nil, fmt.Errorf("failed to load workflow: %w", err)
	}

	// Expand templates if template service is available
	if e.templateSvc != nil {
		if err := e.templateSvc.ExpandWorkflow(ctx, wf); err != nil {
			return nil, fmt.Errorf("failed to expand templates: %w", err)
		}
	}

	if !opts.SkipPlugins && len(wf.Requires.Plugins) > 0 && e.wfSvc.pluginVersions == nil && e.pluginLookupFactory != nil {
		lookup, lookupErr := e.pluginLookupFactory(ctx)
		if lookupErr != nil {
			return nil, lookupErr
		}
		e.wfSvc.SetPluginVersionLookup(lookup)
	}
	if err := e.wfSvc.validateRequirements(ctx, wf, opts); err != nil {
		return nil, err
	}

	// Initialize execution context
	execCtx := workflow.NewExecutionContext(uuid.New().String(), wf.Name)
	execCtx.ProjectReference = e.projectReference
	execCtx.Status = workflow.StatusRunning

	// Apply default values for inputs not provided
	for _, inp := range wf.Inputs {
		if _, provided := inputs[inp.Name]; !provided && inp.Default != nil {
			execCtx.SetInput(inp.Name, inp.Default)
		}
	}
	// Then apply user-provided inputs (overriding defaults)
	for k, v := range inputs {
		execCtx.SetInput(k, v)
	}

	// Count steps for progress display
	totalSteps := len(wf.Steps)

	// Show interactive mode header
	e.prompt.ShowHeader(wf.Name)

	// Track execution state
	currentStep := wf.Initial
	stepIndex := 0
	var lastExecutedStep string
	hasRetry := false

	// Execution loop
	for {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			return execCtx, fmt.Errorf("interactive execution cancelled: %w", ctx.Err())
		default:
		}

		step, ok := wf.Steps[currentStep]
		if !ok {
			execCtx.Status = workflow.StatusFailed
			return execCtx, fmt.Errorf("step not found: %s", currentStep)
		}

		execCtx.CurrentStep = currentStep
		stepIndex++

		// Terminal state - workflow complete
		if step.Type == workflow.StepTypeTerminal {
			var terminalErr error
			if step.Status == workflow.TerminalFailure {
				execCtx.Status = workflow.StatusFailed
				if msg := e.interpolateTerminalMessage(step.Message, e.buildInterpolationContext(execCtx)); msg != "" {
					terminalErr = errors.New(msg)
				} else {
					terminalErr = fmt.Errorf("workflow reached terminal failure state: %s", currentStep)
				}
			} else {
				execCtx.Status = workflow.StatusCompleted
			}
			execCtx.CompletedAt = time.Now()
			e.checkpoint(ctx, execCtx)
			e.prompt.ShowCompleted(execCtx.Status)
			return execCtx, terminalErr
		}

		// Build interpolation context for display
		interpCtx := e.buildInterpolationContext(execCtx)

		// Should we pause at this step?
		if e.shouldPause(currentStep) {
			// Show step details
			info := e.buildStepInfo(step, stepIndex, totalSteps, interpCtx)
			e.prompt.ShowStepDetails(info)

			// Prompt for action
			hasRetry = lastExecutedStep != ""
			action, err := e.handleInteractivePrompt(ctx, execCtx, interpCtx, hasRetry)
			if err != nil {
				return execCtx, err
			}

			// Handle action
			switch action {
			case workflow.ActionAbort:
				e.prompt.ShowAborted()
				execCtx.Status = workflow.StatusCancelled
				e.checkpoint(ctx, execCtx)
				return execCtx, nil

			case workflow.ActionSkip:
				e.prompt.ShowSkipped(step.Name, step.OnSuccess)
				currentStep = step.OnSuccess
				continue

			case workflow.ActionRetry:
				if lastExecutedStep != "" {
					// Re-execute the last step
					currentStep = lastExecutedStep
					stepIndex-- // Adjust index since we're repeating
					continue
				}

			case workflow.ActionContinue:
				// Fall through to execute

			case workflow.ActionInspect, workflow.ActionEdit:
				// Handled in handleInteractivePrompt loop; defensive fallback to execute
			}
		}

		// Execute step
		e.prompt.ShowExecuting(step.Name)
		var nextStep string
		var execErr error

		switch step.Type {
		case workflow.StepTypeParallel:
			nextStep, execErr = e.executeParallelStep(ctx, wf, step, execCtx)
		case workflow.StepTypeForEach, workflow.StepTypeWhile:
			nextStep, execErr = e.executeLoopStep(ctx, wf, step, execCtx)
		default:
			nextStep, execErr = e.executeStep(ctx, wf, step, execCtx)
		}

		// Get step state for display
		if state, exists := execCtx.GetStepState(step.Name); exists {
			e.prompt.ShowStepResult(&state, nextStep)
		}

		if execErr != nil {
			// Check for context cancellation
			if errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded) {
				execCtx.Status = workflow.StatusCancelled
				e.prompt.ShowAborted()
				e.checkpoint(ctx, execCtx)
				return execCtx, execErr
			}

			execCtx.Status = workflow.StatusFailed
			e.prompt.ShowError(execErr)
			e.checkpoint(ctx, execCtx)
			return execCtx, execErr
		}

		lastExecutedStep = step.Name
		e.checkpoint(ctx, execCtx)
		currentStep = nextStep
	}
}

// shouldPause returns true if execution should pause at the given step.
func (e *InteractiveExecutor) shouldPause(stepName string) bool {
	if e.breakpoints == nil {
		return true // pause at all steps when no breakpoints set
	}
	return e.breakpoints[stepName]
}

// buildStepInfo creates step information for display.
func (e *InteractiveExecutor) buildStepInfo(
	step *workflow.Step,
	index int,
	total int,
	interpCtx *interpolation.Context,
) *workflow.InteractiveStepInfo {
	return &workflow.InteractiveStepInfo{
		Name:        step.Name,
		Index:       index,
		Total:       total,
		Step:        step,
		Command:     e.resolveCommand(step.Command, interpCtx),
		Transitions: e.formatTransitions(step),
	}
}

// resolveCommand resolves template variables in a command string.
func (e *InteractiveExecutor) resolveCommand(cmd string, interpCtx *interpolation.Context) string {
	if e.resolver == nil {
		return cmd
	}
	resolved, err := e.resolver.Resolve(cmd, interpCtx)
	if err != nil {
		return cmd
	}
	return resolved
}

// formatTransitions creates human-readable transition descriptions.
func (e *InteractiveExecutor) formatTransitions(step *workflow.Step) []string {
	// Preallocate: conditional transitions + legacy transitions (success/error)
	transitions := make([]string, 0, len(step.Transitions)+2)

	// Add conditional transitions first
	for _, tr := range step.Transitions {
		desc := fmt.Sprintf("→ when '%s': %s", tr.When, tr.Goto)
		if tr.When == "" {
			desc = fmt.Sprintf("→ default: %s", tr.Goto)
		}
		transitions = append(transitions, desc)
	}

	// Add legacy transitions if no conditional ones
	if len(step.Transitions) == 0 {
		if step.OnSuccess != "" {
			transitions = append(transitions, fmt.Sprintf("→ on_success: %s", step.OnSuccess))
		}
		if step.OnFailure != "" {
			transitions = append(transitions, fmt.Sprintf("→ on_failure: %s", step.OnFailure))
		}
	}

	// Loop completion
	if step.Loop != nil && step.Loop.OnComplete != "" {
		transitions = append(transitions, fmt.Sprintf("→ on_complete: %s", step.Loop.OnComplete))
	}

	return transitions
}

// handleInteractivePrompt handles the interactive prompt loop, including inspect and edit.
func (e *InteractiveExecutor) handleInteractivePrompt(
	ctx context.Context,
	execCtx *workflow.ExecutionContext,
	interpCtx *interpolation.Context,
	hasRetry bool,
) (workflow.InteractiveAction, error) {
	for {
		action, err := e.prompt.PromptAction(ctx, hasRetry)
		if err != nil {
			return workflow.ActionAbort, err
		}

		switch action {
		case workflow.ActionInspect:
			e.prompt.ShowContext(toRuntimeContext(interpCtx))
			continue

		case workflow.ActionEdit:
			if err := e.handleEditInput(ctx, execCtx, interpCtx); err != nil {
				e.prompt.ShowError(err)
			}
			continue

		default:
			return action, nil
		}
	}
}

// handleEditInput prompts for input name and edits it.
func (e *InteractiveExecutor) handleEditInput(
	ctx context.Context,
	execCtx *workflow.ExecutionContext,
	interpCtx *interpolation.Context,
) error {
	// For simplicity, prompt for the first available input
	if len(execCtx.Inputs) == 0 {
		return fmt.Errorf("no inputs available to edit")
	}

	// Get the first input key (in real implementation, would prompt for which input)
	for name, current := range execCtx.Inputs {
		newValue, err := e.prompt.EditInput(ctx, name, current)
		if err != nil {
			return fmt.Errorf("edit input %s: %w", name, err)
		}
		execCtx.SetInput(name, newValue)
		interpCtx.Inputs[name] = newValue
		break
	}

	return nil
}

// checkpoint saves the current execution state.
func (e *InteractiveExecutor) checkpoint(ctx context.Context, execCtx *workflow.ExecutionContext) {
	if err := e.store.Save(ctx, execCtx.PersistenceSnapshot()); err != nil {
		e.logger.Warn("checkpoint failed", "workflow_id", execCtx.WorkflowID, "error", err)
	}
}

// interpolateTerminalMessage interpolates a terminal step message template.
// Falls back to the raw message on interpolation error so the message is never silently lost.
// Delegates to the package-level helper; see interpolation_helpers.go.
func (e *InteractiveExecutor) interpolateTerminalMessage(message string, intCtx *interpolation.Context) string {
	return interpolateTerminalMessage(e.resolver, e.logger, message, intCtx)
}

// buildInterpolationContext converts ExecutionContext to interpolation.Context.
// Delegates to the package-level helper; see interpolation_helpers.go.
func (e *InteractiveExecutor) buildInterpolationContext(
	execCtx *workflow.ExecutionContext,
) *interpolation.Context {
	return buildInterpolationContext(execCtx, e.awfPaths, &e.process)
}

// executeStep executes a single command step.
func (e *InteractiveExecutor) executeStep(
	ctx context.Context,
	wf *workflow.Workflow,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
) (string, error) {
	if step.Type == workflow.StepTypeOperation {
		_, err := e.operationProvider(ctx)
		if err != nil {
			return "", err
		}
		return e.operationExec.executePluginOperation(ctx, step, execCtx)
	}

	startTime := time.Now()

	stepCtx, cancel, _ := deriveExecutionContext(ctx, step.Timeout)
	defer cancel()

	// Build interpolation context
	intCtx := e.buildInterpolationContext(execCtx)

	// Execute pre-hooks
	if err := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Pre, intCtx, false); err != nil {
		e.logger.Warn("pre-hook failed", "step", step.Name, "error", err)
	}

	// Resolve command variables
	resolvedCmd, err := e.resolver.Resolve(step.Command, intCtx)
	if err != nil {
		return "", fmt.Errorf("interpolate command: %w", err)
	}
	resolvedCmd = resolveCommandAWFPaths(resolvedCmd, wf.SourceDir, e.awfPaths)

	// Resolve dir if specified
	resolvedDir := ""
	if step.Dir != "" {
		resolvedDir, err = e.resolver.Resolve(step.Dir, intCtx)
		if err != nil {
			return "", fmt.Errorf("interpolate dir: %w", err)
		}
		resolvedDir = resolveCommandAWFPaths(resolvedDir, wf.SourceDir, e.awfPaths)
	}

	// Build command
	cmd := &ports.Command{
		Program: resolvedCmd,
		Dir:     resolvedDir,
		Stdout:  e.stdoutWriter,
		Stderr:  e.stderrWriter,
	}

	// Execute command
	result, execErr := e.executor.Execute(stepCtx, cmd)
	execErr = classifyExecutionContextError(ctx, stepCtx, step.Timeout, execErr)

	// Record step state
	state := workflow.StepState{
		Name:        step.Name,
		StartedAt:   startTime,
		CompletedAt: time.Now(),
		Attempt:     1,
	}

	if result != nil {
		state.Output = result.Stdout
		state.Stderr = result.Stderr
		state.ExitCode = result.ExitCode
	}

	// Determine outcome and delegate to appropriate handler
	if execErr != nil {
		state.Status = workflow.StatusFailed
		state.Error = execErr.Error()
		execCtx.SetStepState(step.Name, state)

		// Rebuild interpolation context after state update
		intCtx = e.buildInterpolationContext(execCtx)
		return e.HandleExecutionError(stepCtx, step, &state, execErr, intCtx)
	}

	if result.ExitCode != 0 {
		state.Status = workflow.StatusFailed
		execCtx.SetStepState(step.Name, state)

		// Rebuild interpolation context after state update
		intCtx = e.buildInterpolationContext(execCtx)
		return e.HandleNonZeroExit(stepCtx, step, &state, result, intCtx)
	}

	state.Status = workflow.StatusCompleted
	execCtx.SetStepState(step.Name, state)

	// Rebuild interpolation context after state update
	intCtx = e.buildInterpolationContext(execCtx)
	return e.HandleSuccess(stepCtx, step, &state, intCtx)
}

func (e *InteractiveExecutor) operationProvider(ctx context.Context) (ports.OperationProvider, error) {
	e.operationMu.Lock()
	defer e.operationMu.Unlock()

	if e.operationExec.operationProvider != nil {
		return e.operationExec.operationProvider, nil
	}
	if e.operationFactory == nil {
		return nil, ErrNoOperationProvider
	}
	provider, cleanup, err := e.operationFactory(ctx)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, ErrNoOperationProvider
	}
	e.operationCleanup = cleanup
	e.operationExec.SetOperationProvider(provider)
	return provider, nil
}

func (e *InteractiveExecutor) cleanupOperationProvider() {
	e.operationMu.Lock()
	cleanup := e.operationCleanup
	e.operationCleanup = nil
	e.operationMu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}

// resolveNextStep determines the next step using transitions or legacy OnSuccess/OnFailure.
func (e *InteractiveExecutor) resolveNextStep(
	step *workflow.Step,
	intCtx *interpolation.Context,
	success bool,
) (string, error) {
	return resolveNextStep(step, intCtx, success, e.evaluator, e.logger)
}

// HandleExecutionError handles the case where command execution returns an error.
// It records the failure state, executes post-hooks, and determines the next step
// based on ContinueOnError or OnFailure configuration.
func (e *InteractiveExecutor) HandleExecutionError(
	ctx context.Context,
	step *workflow.Step,
	state *workflow.StepState,
	execErr error,
	intCtx *interpolation.Context,
) (string, error) {
	if step == nil {
		return "", fmt.Errorf("HandleExecutionError: step cannot be nil")
	}
	// Execute post-hooks even on failure
	if err := e.hookExecutor.ExecuteHooks(ctx, step.Hooks.Post, intCtx, false); err != nil {
		e.logger.Warn("post-hook failed", "step", step.Name, "error", err)
	}
	if isContextTermination(execErr) {
		return "", execErr
	}

	// Transitions take priority over ContinueOnError/OnFailure (ADR-001).
	// Pass ContinueOnError as success so the legacy fallback selects OnSuccess vs OnFailure correctly.
	nextStep, err := e.resolveNextStep(step, intCtx, step.ContinueOnError)
	if err != nil {
		return "", err
	}
	if nextStep != "" || step.ContinueOnError {
		return nextStep, nil
	}

	if step.OnFailure != "" {
		return step.OnFailure, nil
	}
	return "", fmt.Errorf("step %s: %w", step.Name, execErr)
}

// HandleNonZeroExit handles the case where command execution succeeds but returns non-zero exit code.
// It records the failure state, executes post-hooks, and determines the next step
// based on ContinueOnError or OnFailure configuration.
func (e *InteractiveExecutor) HandleNonZeroExit(
	ctx context.Context,
	step *workflow.Step,
	state *workflow.StepState,
	result *ports.CommandResult,
	intCtx *interpolation.Context,
) (string, error) {
	if step == nil {
		return "", fmt.Errorf("HandleNonZeroExit: step cannot be nil")
	}
	if result == nil {
		return "", fmt.Errorf("HandleNonZeroExit: result cannot be nil")
	}
	// Execute post-hooks
	if err := e.hookExecutor.ExecuteHooks(ctx, step.Hooks.Post, intCtx, false); err != nil {
		e.logger.Warn("post-hook failed", "step", step.Name, "error", err)
	}

	sessionID := ""
	if state.Conversation != nil {
		sessionID = state.Conversation.SessionID
	}
	intCtx.States[step.Name] = interpolation.StepStateData{
		Output:    state.Output,
		Stderr:    state.Stderr,
		ExitCode:  state.ExitCode,
		Status:    state.Status.String(),
		SessionID: sessionID,
	}

	// Evaluate transitions first (success=false for non-zero exit), then fall back to legacy routing
	nextStep, err := e.resolveNextStep(step, intCtx, step.ContinueOnError)
	if err != nil {
		return "", err
	}
	if nextStep != "" || step.ContinueOnError {
		return nextStep, nil
	}

	// Fall back to legacy OnFailure
	if step.OnFailure != "" {
		return step.OnFailure, nil
	}
	return "", fmt.Errorf("step %s: exit code %d", step.Name, result.ExitCode)
}

// HandleSuccess handles the case where command execution succeeds with zero exit code.
// It records the success state, executes post-hooks, and determines the next step
// based on transitions or legacy OnSuccess configuration.
func (e *InteractiveExecutor) HandleSuccess(
	ctx context.Context,
	step *workflow.Step,
	state *workflow.StepState,
	intCtx *interpolation.Context,
) (string, error) {
	// Execute post-hooks
	if err := e.hookExecutor.ExecuteHooks(ctx, step.Hooks.Post, intCtx, false); err != nil {
		e.logger.Warn("post-hook failed", "step", step.Name, "error", err)
	}

	return e.resolveNextStep(step, intCtx, true)
}

// executeParallelStep executes a parallel step.
func (e *InteractiveExecutor) executeParallelStep(
	ctx context.Context,
	wf *workflow.Workflow,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
) (string, error) {
	startTime := time.Now()

	stepCtx, cancel, _ := deriveExecutionContext(ctx, step.Timeout)
	defer cancel()

	// Build interpolation context
	intCtx := e.buildInterpolationContext(execCtx)

	// Execute pre-hooks
	if err := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Pre, intCtx, false); err != nil {
		e.logger.Warn("pre-hook failed", "step", step.Name, "error", err)
	}

	// Build parallel config
	config := workflow.ParallelConfig{
		Strategy:      workflow.ParseParallelStrategy(step.Strategy),
		MaxConcurrent: step.MaxConcurrent,
	}

	// Create step executor adapter
	adapter := &interactiveStepExecutorAdapter{
		execSvc: e,
	}

	// Execute parallel branches
	result, err := e.parallelExecutor.Execute(stepCtx, wf, step.Branches, config, execCtx, adapter)
	err = classifyExecutionContextError(ctx, stepCtx, step.Timeout, err)

	// Copy branch results to execCtx.States
	if result != nil {
		for branchName, branchResult := range result.Results {
			state := workflow.StepState{
				Name:        branchName,
				StartedAt:   branchResult.StartedAt,
				CompletedAt: branchResult.CompletedAt,
				Output:      branchResult.Output,
				Stderr:      branchResult.Stderr,
				ExitCode:    branchResult.ExitCode,
			}
			switch {
			case branchResult.Error != nil:
				state.Status = workflow.StatusFailed
				state.Error = branchResult.Error.Error()
			case branchResult.ExitCode != 0:
				state.Status = workflow.StatusFailed
			default:
				state.Status = workflow.StatusCompleted
			}
			execCtx.SetStepState(branchName, state)
		}
	}

	// Record parallel step state
	parallelState := workflow.StepState{
		Name:        step.Name,
		StartedAt:   startTime,
		CompletedAt: time.Now(),
	}

	if err != nil {
		parallelState.Status = workflow.StatusFailed
		parallelState.Error = err.Error()
		execCtx.SetStepState(step.Name, parallelState)

		// Execute post-hooks
		intCtx = e.buildInterpolationContext(execCtx)
		if hookErr := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
			e.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
		}
		if isContextTermination(err) {
			return "", err
		}

		if step.OnFailure != "" {
			return step.OnFailure, nil
		}
		return "", fmt.Errorf("parallel step %s: %w", step.Name, err)
	}

	parallelState.Status = workflow.StatusCompleted
	execCtx.SetStepState(step.Name, parallelState)

	// Execute post-hooks
	intCtx = e.buildInterpolationContext(execCtx)
	if hookErr := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
		e.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
	}

	return e.resolveNextStep(step, intCtx, true)
}

// executeLoopStep executes a for_each or while loop step.
func (e *InteractiveExecutor) executeLoopStep(
	ctx context.Context,
	wf *workflow.Workflow,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
) (string, error) {
	startTime := time.Now()

	stepCtx, cancel, _ := deriveExecutionContext(ctx, step.Timeout)
	defer cancel()

	// Execute pre-hooks
	intCtx := e.buildInterpolationContext(execCtx)
	if err := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Pre, intCtx, false); err != nil {
		e.logger.Warn("pre-hook failed", "step", step.Name, "error", err)
	}

	// Create step executor callback
	// F048: Updated to return (nextStep, error) to support transitions within loop body
	stepExecutor := func(ctx context.Context, stepName string, loopIntCtx *interpolation.Context) (string, error) {
		bodyStep, ok := wf.Steps[stepName]
		if !ok {
			return "", fmt.Errorf("body step not found: %s", stepName)
		}
		var nextStep string
		var err error
		switch bodyStep.Type {
		case workflow.StepTypeForEach, workflow.StepTypeWhile:
			nextStep, err = e.executeLoopStep(ctx, wf, bodyStep, execCtx)
		case workflow.StepTypeParallel:
			nextStep, err = e.executeParallelStep(ctx, wf, bodyStep, execCtx)
		default:
			nextStep, err = e.executeStep(ctx, wf, bodyStep, execCtx)
		}
		// F048: Return nextStep to enable transition handling in loop executor
		return nextStep, err
	}

	// Execute loop
	var result *workflow.LoopResult
	var err error

	if step.Type == workflow.StepTypeForEach {
		result, err = e.loopExecutor.ExecuteForEach(
			stepCtx, wf, step, execCtx, stepExecutor, e.buildInterpolationContext,
		)
	} else {
		result, err = e.loopExecutor.ExecuteWhile(
			stepCtx, wf, step, execCtx, stepExecutor, e.buildInterpolationContext,
		)
	}
	err = classifyExecutionContextError(ctx, stepCtx, step.Timeout, err)

	// Record loop step state
	loopState := workflow.StepState{
		Name:        step.Name,
		StartedAt:   startTime,
		CompletedAt: time.Now(),
	}

	if err != nil {
		loopState.Status = workflow.StatusFailed
		loopState.Error = err.Error()
		execCtx.SetStepState(step.Name, loopState)

		// Execute post-hooks
		intCtx = e.buildInterpolationContext(execCtx)
		if hookErr := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
			e.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
		}
		if isContextTermination(err) {
			return "", err
		}

		if step.OnFailure != "" {
			return step.OnFailure, nil
		}
		return "", err
	}

	loopState.Status = workflow.StatusCompleted
	if result != nil {
		loopState.Output = fmt.Sprintf("completed %d iterations", result.TotalCount)
	}
	execCtx.SetStepState(step.Name, loopState)

	// Execute post-hooks
	intCtx = e.buildInterpolationContext(execCtx)
	if hookErr := e.hookExecutor.ExecuteHooks(stepCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
		e.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
	}

	return step.Loop.OnComplete, nil
}

func isContextTermination(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// interactiveStepExecutorAdapter adapts InteractiveExecutor to the ports.StepExecutor interface.
type interactiveStepExecutorAdapter struct {
	execSvc *InteractiveExecutor
}

// ExecuteStep implements ports.StepExecutor.
func (a *interactiveStepExecutorAdapter) ExecuteStep(
	ctx context.Context,
	wf *workflow.Workflow,
	stepName string,
	execCtx *workflow.ExecutionContext,
) (*workflow.BranchResult, error) {
	step, ok := wf.Steps[stepName]
	if !ok {
		return nil, fmt.Errorf("step not found: %s", stepName)
	}

	startTime := time.Now()
	result := &workflow.BranchResult{
		Name:      stepName,
		StartedAt: startTime,
	}

	_, err := a.execSvc.executeStep(ctx, wf, step, execCtx)
	result.CompletedAt = time.Now()

	if state, exists := execCtx.GetStepState(stepName); exists {
		result.Output = state.Output
		result.Stderr = state.Stderr
		result.ExitCode = state.ExitCode
		if state.Error != "" {
			result.Error = errors.New(state.Error)
		}
	}

	if err != nil {
		result.Error = err
	}

	return result, err
}

// toRuntimeContext converts an interpolation.Context to a domain RuntimeContext.
func toRuntimeContext(ctx *interpolation.Context) *workflow.RuntimeContext {
	rc := &workflow.RuntimeContext{
		Inputs: ctx.Inputs,
		States: make(map[string]workflow.RuntimeStepState, len(ctx.States)),
		Workflow: workflow.RuntimeWorkflowData{
			ID:           ctx.Workflow.ID,
			Name:         ctx.Workflow.Name,
			CurrentState: ctx.Workflow.CurrentState,
			StartedAt:    ctx.Workflow.StartedAt,
		},
		Env: ctx.Env,
		Context: workflow.RuntimeContextData{
			WorkingDir: ctx.Context.WorkingDir,
			User:       ctx.Context.User,
			Hostname:   ctx.Context.Hostname,
		},
	}

	// Index the map instead of ranging over its values: StepStateData is larger
	// than gocritic's copy threshold, and the copy buys nothing here.
	for k := range ctx.States {
		rc.States[k] = workflow.RuntimeStepState{
			Output:   ctx.States[k].Output,
			Stderr:   ctx.States[k].Stderr,
			ExitCode: ctx.States[k].ExitCode,
			Status:   ctx.States[k].Status,
		}
	}

	if ctx.Error != nil {
		rc.Error = &workflow.RuntimeErrorData{
			Message:  ctx.Error.Message,
			State:    ctx.Error.State,
			ExitCode: ctx.Error.ExitCode,
			Type:     ctx.Error.Type,
		}
	}

	if ctx.Loop != nil {
		rc.Loop = convertLoopData(ctx.Loop)
	}

	return rc
}

// convertLoopData recursively converts interpolation.LoopData to domain RuntimeLoopData.
func convertLoopData(ld *interpolation.LoopData) *workflow.RuntimeLoopData {
	if ld == nil {
		return nil
	}
	return &workflow.RuntimeLoopData{
		Item:   ld.Item,
		Index:  ld.Index,
		First:  ld.First,
		Last:   ld.Last,
		Length: ld.Length,
		Parent: convertLoopData(ld.Parent),
	}
}
