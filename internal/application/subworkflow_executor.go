package application

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
)

// Sub-workflow execution errors.
var (
	// ErrCircularWorkflowCall is returned when a circular sub-workflow call is detected.
	ErrCircularWorkflowCall = errors.New("circular workflow call detected")

	// ErrMaxNestingExceeded is returned when sub-workflow nesting depth exceeds the maximum allowed.
	ErrMaxNestingExceeded = errors.New("maximum sub-workflow nesting depth exceeded")

	// ErrSubWorkflowNotFound is returned when a referenced sub-workflow does not exist.
	ErrSubWorkflowNotFound = errors.New("sub-workflow not found")
)

// SplitCallWorkflowName splits a call_workflow target into pack and workflow components.
// Returns ("", name) for unnamespaced references, (pack, workflow) for namespaced ones.
// Note: duplicates parseWorkflowNamespace in internal/interfaces/cli/pack_resolver.go
// — cross-layer import (application→interfaces) is forbidden by go-arch-lint.
func SplitCallWorkflowName(name string) (packName, workflowName string) {
	parts := strings.SplitN(name, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "", name
}

func (s *ExecutionService) recordFailedCall(
	parentCtx context.Context,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
	state *workflow.StepState,
) {
	state.Status = workflow.StatusFailed
	execCtx.SetStepState(step.Name, *state)
	s.emitTranscriptStep(parentCtx, execCtx, step, transcript.EventTypeStepCompleted)
}

func (s *ExecutionService) finalizeFailedCall(
	parentCtx, hookCtx context.Context,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
	state *workflow.StepState,
	failureErr error,
) (string, error) {
	s.recordFailedCall(parentCtx, step, execCtx, state)

	intCtx := s.buildInterpolationContext(execCtx)
	if hookErr := s.hookExecutor.ExecuteHooks(hookCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
		s.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
	}

	nextStep, transitionErr := s.resolveNextStep(step, intCtx, step.ContinueOnError)
	if transitionErr != nil {
		return "", transitionErr
	}
	if nextStep != "" || step.ContinueOnError {
		return nextStep, nil
	}
	return "", failureErr
}

// executeCallWorkflowStep executes a call_workflow step that invokes another workflow as a sub-workflow.
//
//nolint:gocognit // Complexity 43: subworkflow execution handles input mapping, nested workflow loading, execution, output capture, error propagation. Subworkflow orchestration requires this.
func (s *ExecutionService) executeCallWorkflowStep(
	ctx context.Context,
	wf *workflow.Workflow,
	step *workflow.Step,
	execCtx *workflow.ExecutionContext,
) (string, error) {
	startTime := time.Now()

	if step.CallWorkflow == nil {
		return "", fmt.Errorf("step %s: call_workflow configuration is required", step.Name)
	}

	config := step.CallWorkflow
	callStack := execCtx.PersistenceSnapshot().CallStack

	if len(callStack) >= workflow.MaxCallStackDepth {
		return "", fmt.Errorf("step %s: %w (depth: %d, max: %d)",
			step.Name, ErrMaxNestingExceeded, len(callStack), workflow.MaxCallStackDepth)
	}

	if slices.Contains(callStack, config.Workflow) {
		return "", fmt.Errorf("step %s: %w: workflow %q is already in call stack %v",
			step.Name, ErrCircularWorkflowCall, config.Workflow, callStack)
	}

	// Route namespaced references through the pack workflow loader.
	packName, workflowTarget := SplitCallWorkflowName(config.Workflow)
	// Bare and same-pack calls stay in the parent's installation, including after resume.
	// A different explicit pack resolves against its own installations.
	var pinnedDir string
	if packName == "" || packName == execCtx.PackName {
		pinnedDir = execCtx.PackDir
	}
	loadCtx := WithPackDir(ctx, pinnedDir)
	var effectivePack string
	var effectivePackDir string
	// Execute the loaded workflow directly; reloading it by name would miss pack workflows.
	var subWf *workflow.Workflow
	var loadErr error
	switch {
	case packName != "":
		// Namespaced (e.g. "other-pack/helper"): must use pack loader.
		if s.packWorkflowLoader == nil {
			return "", fmt.Errorf("step %s: pack workflow loader not configured for namespaced call %q", step.Name, config.Workflow)
		}
		if subWf, effectivePackDir, loadErr = s.packWorkflowLoader(loadCtx, packName, workflowTarget); loadErr != nil {
			return "", fmt.Errorf("step %s: load sub-workflow %q: %w", step.Name, config.Workflow, loadErr)
		}
		effectivePack = packName
	case execCtx.PackName != "" && s.packWorkflowLoader != nil:
		// A missing bare child falls back to the repository.
		if subWf, effectivePackDir, loadErr = s.packWorkflowLoader(loadCtx, execCtx.PackName, workflowTarget); loadErr != nil {
			if subWf, loadErr = s.workflowSvc.GetWorkflow(ctx, config.Workflow); loadErr != nil {
				return "", fmt.Errorf("step %s: load sub-workflow %q: %w", step.Name, config.Workflow, loadErr)
			}
			effectivePackDir = ""
		} else {
			effectivePack = execCtx.PackName
		}
	default:
		if subWf, loadErr = s.workflowSvc.GetWorkflow(ctx, config.Workflow); loadErr != nil {
			return "", fmt.Errorf("step %s: load sub-workflow %q: %w", step.Name, config.Workflow, loadErr)
		}
	}

	// The child has not gone through the validation of `awf run`, which only sees the top-level workflow: check its
	// `requires:` block here, before its hooks and its steps run.
	if s.workflowSvc != nil {
		if err := s.workflowSvc.validateRequirements(ctx, subWf, ports.ValidateOptions{}); err != nil {
			failureErr := fmt.Errorf("step %s: sub-workflow %q: %w", step.Name, config.Workflow, err)
			state := workflow.StepState{
				Name:        step.Name,
				Error:       failureErr.Error(),
				StartedAt:   startTime,
				CompletedAt: time.Now(),
				Attempt:     1,
			}
			return s.finalizeFailedCall(ctx, ctx, step, execCtx, &state, failureErr)
		}
	}

	// T050: construct child recorder for transcript linkage (one Recorder per sub-run)
	childRunID := uuid.New().String()
	var childRecorder ports.Recorder
	if s.recorderFactory != nil {
		var recErr error
		childRecorder, recErr = s.recorderFactory(
			filepath.Join(s.transcriptBaseDir(), childRunID+".jsonl"),
		)
		if recErr != nil && s.logger != nil {
			s.logger.Warn("child recorder creation failed", "error", recErr, "run_id", childRunID)
		}
	}
	if childRecorder != nil {
		defer func() {
			// Close flushes the child transcript's final buffered line; surface a failure
			// as a warning rather than silently dropping the tail of the sub-run's file.
			if cerr := childRecorder.Close(); cerr != nil && s.logger != nil {
				s.logger.Warn("child recorder close failed", "error", cerr, "run_id", childRunID)
			}
		}()
	}

	// Extend a branch-local call stack. Parallel branches share execCtx, so
	// mutating its stack here would mix lineage and race with sibling calls.
	callStack = append(callStack, wf.Name)

	intCtx := s.buildInterpolationContext(execCtx)
	subInputs := make(map[string]any)
	for key, template := range config.Inputs {
		resolved, err := s.resolver.Resolve(template, intCtx)
		if err != nil {
			return "", fmt.Errorf("step %s: resolve input %q: %w", step.Name, key, err)
		}
		subInputs[key] = resolved
	}

	// Prefer step-level timeout (from YAML timeout: field) over config.Timeout.
	timeout := step.Timeout
	if timeout <= 0 {
		timeout = config.Timeout
	}
	subCtx, cancel, _ := deriveExecutionContext(ctx, timeout)
	defer cancel()

	// Execute pre-hooks
	if err := s.hookExecutor.ExecuteHooks(subCtx, step.Hooks.Pre, intCtx, false); err != nil {
		s.logger.Warn("pre-hook failed", "step", step.Name, "error", err)
	}

	// Route the child run's transcript emission to its own Recorder (one file per
	// sub-run, F106 US5) via the context, and thread the child/parent run identity so
	// the child's events carry RunID=childRunID and ParentRunID=parent's WorkflowID.
	s.logger.Info("executing sub-workflow", "step", step.Name, "workflow", config.Workflow)
	s.emitTranscriptCallWorkflowStarted(ctx, execCtx, step, childRunID)
	subCtx = withRecorder(subCtx, childRecorder)
	subResult, execErr := s.runWithCallStackAndWorkflow(WithPackDir(subCtx, effectivePackDir), config.Workflow, subWf, subInputs, callStack, childRunID, execCtx.WorkflowID, effectivePack)
	s.emitTranscriptCallWorkflowCompleted(ctx, execCtx, step, childRunID, execErr)

	// Create sub-workflow result for tracking
	result := workflow.NewSubWorkflowResult(config.Workflow)
	result.CompletedAt = time.Now()

	// Record step state
	state := workflow.StepState{
		Name:        step.Name,
		StartedAt:   startTime,
		CompletedAt: time.Now(),
		Attempt:     1,
	}

	if subResult != nil && execErr == nil {
		for subOutputName, parentVarName := range config.Outputs {
			if subState, ok := subResult.States[subOutputName]; ok {
				result.Outputs[parentVarName] = subState.Output
			}
		}
		// Store output summary in step state
		if len(result.Outputs) > 0 {
			state.Output = fmt.Sprintf("sub-workflow %s completed successfully", config.Workflow)
		}
	}

	var failureErr error

	// Handle execution error
	if execErr != nil {
		result.Error = execErr
		state.Error = execErr.Error()

		// Check if parent context was cancelled (workflow-level cancellation)
		if ctx.Err() != nil && (errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded)) {
			state.Status = workflow.StatusFailed
			execCtx.SetStepState(step.Name, state)
			return "", fmt.Errorf("step %s: %w", step.Name, execErr)
		}

		// Circular and max nesting errors are fatal - they must propagate immediately
		// without going to on_failure, as they indicate a structural problem
		if errors.Is(execErr, ErrCircularWorkflowCall) || errors.Is(execErr, ErrMaxNestingExceeded) {
			s.recordFailedCall(ctx, step, execCtx, &state)
			return "", execErr
		}

		failureErr = fmt.Errorf("step %s: sub-workflow %s failed: %w", step.Name, config.Workflow, execErr)
	}

	// Handle sub-workflow failure (completed but with failed status)
	if execErr == nil && subResult != nil && subResult.Status == workflow.StatusFailed {
		state.Error = "sub-workflow completed with failed status"
		failureErr = fmt.Errorf("step %s: sub-workflow %s failed", step.Name, config.Workflow)
	}

	if failureErr != nil {
		return s.finalizeFailedCall(ctx, subCtx, step, execCtx, &state, failureErr)
	}

	// Success
	state.Status = workflow.StatusCompleted
	execCtx.SetStepState(step.Name, state)

	// Execute post-hooks on success
	intCtx = s.buildInterpolationContext(execCtx)
	if hookErr := s.hookExecutor.ExecuteHooks(subCtx, step.Hooks.Post, intCtx, false); hookErr != nil {
		s.logger.Warn("post-hook failed", "step", step.Name, "error", hookErr)
	}

	// Resolve next step using transitions or OnSuccess
	return s.resolveNextStep(step, intCtx, true)
}
