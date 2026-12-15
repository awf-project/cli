package application

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/awf-project/cli/internal/application/tools"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/interpolation"
)

func cloneConversationState(state *workflow.ConversationState) *workflow.ConversationState {
	if state == nil {
		return nil
	}
	cloned := cloneContinuationState(state)
	cloned.StoppedBy = state.StoppedBy
	return cloned
}

func cloneContinuationState(prior *workflow.ConversationState) *workflow.ConversationState {
	if prior == nil {
		return nil
	}
	cloned := &workflow.ConversationState{
		SessionID:   prior.SessionID,
		Turns:       make([]workflow.Turn, len(prior.Turns)),
		TotalTurns:  prior.TotalTurns,
		TotalTokens: prior.TotalTokens,
	}
	copy(cloned.Turns, prior.Turns)
	return cloned
}

func accumulateConversationTurn(
	lastResult, result *workflow.ConversationResult,
	state *workflow.ConversationState,
	accumulatedCost *float64,
) (*workflow.ConversationResult, *workflow.ConversationState, *float64) {
	if result == nil {
		return lastResult, state, accumulatedCost
	}
	if result.CostUSD != nil {
		if accumulatedCost == nil {
			accumulatedCost = new(float64)
		}
		*accumulatedCost += *result.CostUSD
	}
	result.CostUSD = accumulatedCost
	if result.State != nil {
		state = result.State
	}
	return result, state, accumulatedCost
}

// ConversationManager orchestrates interactive user→agent→user conversations.
//
// Each turn: resolve initial prompt → send to provider → stream response →
// read user input → repeat until empty input or context cancellation.
type ConversationManager struct {
	logger          ports.Logger
	resolver        interpolation.Resolver
	agentRegistry   ports.AgentRegistry
	userInputReader ports.UserInputReader
	agentRoleRepo   ports.AgentRoleRepository
	toolProxy       *tools.ProxyService
	// emitTurn, when set, records each conversation turn as a transcript message event so
	// live event consumers (TUI monitoring, SSE) can display the agent's question and the
	// user's answers as the conversation unfolds. The multi-turn path owns no recorder;
	// ExecutionService wires this to route emission through the per-run recorder resolved
	// from ctx. nil => no-op (e.g. ACP, which streams via its own EventPublisher; tests).
	emitTurn func(ctx context.Context, ec *workflow.ExecutionContext, role workflow.TurnRole, provider, content string)
}

// SetTurnEmitter wires the optional per-turn transcript emitter (see emitTurn).
func (m *ConversationManager) SetTurnEmitter(fn func(ctx context.Context, ec *workflow.ExecutionContext, role workflow.TurnRole, provider, content string)) {
	m.emitTurn = fn
}

func NewConversationManager(
	logger ports.Logger,
	resolver interpolation.Resolver,
	agentRegistry ports.AgentRegistry,
) *ConversationManager {
	return &ConversationManager{
		logger:        logger,
		resolver:      resolver,
		agentRegistry: agentRegistry,
	}
}

// SetUserInputReader wires the optional user input reader for interactive conversations.
// When nil, conversations that require user input will return an error.
func (m *ConversationManager) SetUserInputReader(r ports.UserInputReader) {
	m.userInputReader = r
}

// SetAgentRoleRepository wires the optional agent role repository for role-based
// system prompt injection. When nil, steps that reference a role will return an error.
func (m *ConversationManager) SetAgentRoleRepository(repo ports.AgentRoleRepository) {
	m.agentRoleRepo = repo
}

// SetToolProxyService wires the optional F099 MCP tool proxy. When set and the step's
// MCPProxy is enabled, the proxy is started before the turn loop and torn down after.
// The temp config path is injected into options so provider injectors can reference it.
func (m *ConversationManager) SetToolProxyService(svc *tools.ProxyService) {
	m.toolProxy = svc
}

// validateConversationInputs validates step and agent config inputs.
// ConversationConfig is optional — a nil config is treated as an empty config
// (no ContinueFrom reference).
func (m *ConversationManager) validateConversationInputs(
	step *workflow.Step,
	_ *workflow.ConversationConfig,
) error {
	if step == nil || step.Agent == nil {
		return errors.New("step or agent config is nil")
	}
	return nil
}

// seedConversationState builds the conversation state a step starts from.
//
// continue_from clones the referenced step's session and turns. session starts
// the step on an existing provider session id, resolved as a template; the new
// state has no turns or token counts, and the provider resumes from the id. An
// empty or empty-resolving session means a fresh state, today's behavior.
// Validation rejects setting both. A provider that resumes from turns alone
// rejects session, which would otherwise start a new conversation silently.
func seedConversationState(
	resolver interpolation.Resolver,
	cfg *workflow.ConversationConfig,
	stepName string,
	resolvedProvider string,
	execCtx *workflow.ExecutionContext,
	intCtx *interpolation.Context,
	systemPrompt string,
) (*workflow.ConversationState, error) {
	if cfg == nil || cfg.ContinueFrom == "" {
		if cfg == nil || cfg.Session == "" {
			return workflow.NewConversationState(systemPrompt), nil
		}
		sessionID, err := resolver.Resolve(cfg.Session, intCtx)
		if err != nil {
			return nil, fmt.Errorf("step %s: resolve session: %w", stepName, err)
		}
		if sessionID == "" {
			return workflow.NewConversationState(systemPrompt), nil
		}
		// openAICompatibleProviderName resumes from Turns, not SessionID: a
		// seeded id would be reported back while a new conversation starts.
		if resolvedProvider == openAICompatibleProviderName {
			return nil, fmt.Errorf("session: step %q cannot start on a session id with HTTP-based provider %q", stepName, resolvedProvider)
		}
		return &workflow.ConversationState{
			SessionID: sessionID,
			Turns:     make([]workflow.Turn, 0),
		}, nil
	}

	priorStepState, ok := execCtx.GetStepState(cfg.ContinueFrom)
	if !ok {
		return nil, fmt.Errorf("continue_from: step %q not found in execution context", cfg.ContinueFrom)
	}
	if priorStepState.Conversation == nil {
		return nil, fmt.Errorf("continue_from: step %q has no conversation state", cfg.ContinueFrom)
	}
	prior := priorStepState.Conversation
	if prior.SessionID == "" && len(prior.Turns) == 0 {
		return nil, fmt.Errorf("continue_from: step %q has no session ID or conversation history to resume", cfg.ContinueFrom)
	}
	// openAICompatibleProviderName uses Turns for session resume, not SessionID
	if resolvedProvider == openAICompatibleProviderName && len(prior.Turns) == 0 {
		return nil, fmt.Errorf("continue_from: step %q has no conversation turns for HTTP-based provider %q", cfg.ContinueFrom, resolvedProvider)
	}
	// Clone prior state for the new step
	return cloneContinuationState(prior), nil
}

// initializeConversationState initializes conversation state with system prompt
// and resolves initial prompt with interpolation. When config.ContinueFrom is set,
// loads prior conversation state from the referenced predecessor step. When
// config.Session is set instead, starts on that provider session id.
func (m *ConversationManager) initializeConversationState(
	step *workflow.Step,
	resolvedProvider string,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
	buildContext ContextBuilderFunc,
	composedSystemPrompt string,
) (*workflow.ConversationState, string, error) {
	intCtx := buildContext(execCtx)
	state, err := seedConversationState(m.resolver, config, step.Name, resolvedProvider, execCtx, intCtx, composedSystemPrompt)
	if err != nil {
		return nil, "", err
	}

	resolvedPrompt, err := m.resolver.Resolve(step.Agent.Prompt, intCtx)
	if err != nil {
		return nil, "", fmt.Errorf("step %s: resolve prompt: %w", step.Name, err)
	}

	return state, resolvedPrompt, nil
}

// executeTurn executes a single conversation turn with the provider.
func (m *ConversationManager) executeTurn(
	ctx context.Context,
	provider ports.AgentProvider,
	state *workflow.ConversationState,
	prompt string,
	options map[string]any,
	stdoutW, stderrW io.Writer,
) (*workflow.ConversationResult, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	return provider.ExecuteConversation(ctx, state, prompt, options, stdoutW, stderrW)
}

// ExecuteConversation orchestrates an interactive user→agent→user conversation.
//
// Flow:
//  1. Initialize conversation state with system prompt (if provided)
//  2. Execute initial user prompt to start conversation
//  3. Read user input; empty input ends the conversation (StopReasonUserExit)
//  4. Repeat until empty input or context cancellation
//
// Parameters:
// - ctx: context for cancellation and timeout
// - step: agent step configuration with conversation settings
// - config: conversation configuration (continue_from)
// - execCtx: execution context with state and inputs
// - buildContext: function to build interpolation context for template resolution
//
// Returns:
// - ConversationResult with final state, output, and stop reason
// - error if conversation execution fails
func (m *ConversationManager) ExecuteConversation(
	ctx context.Context,
	step *workflow.Step,
	config *workflow.ConversationConfig,
	execCtx *workflow.ExecutionContext,
	buildContext ContextBuilderFunc,
	workflowDir string,
	stdoutW, stderrW io.Writer,
) (*workflow.ConversationResult, error) {
	if err := m.validateConversationInputs(step, config); err != nil {
		return nil, err
	}

	intCtx := buildContext(execCtx)
	resolvedProvider, err := m.resolver.Resolve(step.Agent.Provider, intCtx)
	if err != nil {
		return nil, fmt.Errorf("step %s: resolve provider: %w", step.Name, err)
	}

	resolvedProvider, aliasOptions := resolveAgentAlias(m.agentRegistry, resolvedProvider)
	provider, err := m.agentRegistry.Get(resolvedProvider)
	if err != nil {
		return nil, fmt.Errorf("step %s: %w", step.Name, err)
	}

	composedPrompt, roleErr := BuildRoleSystemPrompt(ctx, m.agentRoleRepo, m.resolver, step, workflowDir, intCtx)
	if roleErr != nil {
		return nil, fmt.Errorf("step %s: resolve role: %w", step.Name, roleErr)
	}

	state, resolvedPrompt, err := m.initializeConversationState(step, resolvedProvider, config, execCtx, buildContext, composedPrompt)
	if err != nil {
		return nil, err
	}

	// Clone options to preserve immutability of step.Agent.Options,
	// and inject output_format so baseCLIProvider can route display filtering
	// identically between executeAgentStep and conversation mode (F082).
	resolvedOptions, err := resolveAgentOptions(m.resolver, mergeAliasOptions(aliasOptions, step.Agent.Options), intCtx)
	if err != nil {
		return nil, fmt.Errorf("step %s: resolve agent options: %w", step.Name, err)
	}
	options := cloneAndInjectOutputFormat(resolvedOptions, step.Agent.OutputFormat)
	// Same rule as a single-turn agent step: `dir` is where the agent works.
	if dirErr := m.setWorkingDir(step, intCtx, workflowDir, options); dirErr != nil {
		return nil, dirErr
	}
	m.applySystemPrompt(step, composedPrompt, options)

	// F099: Start MCP tool proxy for the conversation if configured. The proxy lives for
	// the full lifetime of the multi-turn loop; cleanup runs after the loop exits.
	// F106: the ConversationManager does not own a transcript recorder, so router-fidelity
	// tool capture is not wired on this multi-turn path (single-turn agent steps cover the
	// primary US3 case); pass a nil recorder so capture is a graceful no-op here.
	proxyCleanup, proxyErr := startConversationToolProxy(ctx, m.toolProxy, m.logger, step, options, resolvedProvider, provider, nil, "")
	if proxyErr != nil {
		return nil, fmt.Errorf("step %s: %w", step.Name, proxyErr)
	}
	defer func() {
		if cleanupErr := proxyCleanup(); cleanupErr != nil {
			m.logger.Warn("tool proxy cleanup failed", "step", step.Name, "error", cleanupErr)
		}
	}()

	// Prefer a per-run, session-bound reader injected by the facade (context-scoped)
	// over the static setup-time reader. The session reader routes interactive turns
	// through the RunSession parking mechanism (EventInputRequired -> Respond), keeping
	// conversation input wiring consistent across every facade-driven interface.
	inputReader := m.userInputReader
	if ctxReader := userInputReaderFrom(ctx); ctxReader != nil {
		inputReader = ctxReader
	}
	if inputReader == nil {
		return nil, errors.New("conversation mode requires a UserInputReader; none configured")
	}

	var lastResult *workflow.ConversationResult
	var accumulatedCost *float64

	for {
		// Push user turn immediately so the TUI poll sees it before the
		// provider responds (gives instant visual feedback).
		previewState := cloneConversationState(state)
		if err := previewState.AddTurn(workflow.NewTurn(workflow.TurnRoleUser, resolvedPrompt)); err != nil {
			return nil, fmt.Errorf("preview turn: %w", err)
		}
		execCtx.SetStepState(step.Name, workflow.StepState{
			Name:         step.Name,
			Status:       workflow.StatusRunning,
			Conversation: previewState,
		})
		// Emit the outgoing turn as a transcript message event so event-only consumers
		// (TUI monitoring, SSE) see the prompt/answer before the provider responds.
		if m.emitTurn != nil {
			m.emitTurn(ctx, execCtx, workflow.TurnRoleUser, resolvedProvider, resolvedPrompt)
		}

		result, err := m.executeTurn(ctx, provider, state, resolvedPrompt, options, stdoutW, stderrW)
		lastResult, state, accumulatedCost = accumulateConversationTurn(lastResult, result, state, accumulatedCost)
		if err != nil {
			if lastResult != nil {
				lastResult.State = state
				lastResult.Error = err
			}
			return lastResult, err
		}

		// Push complete state with both user and assistant turns.
		execCtx.SetStepState(step.Name, workflow.StepState{
			Name:         step.Name,
			Status:       workflow.StatusRunning,
			Conversation: state,
			Output:       result.Output,
		})
		// Emit the agent's response (the question the user is about to answer) so it is
		// visible before ReadInput parks the conversation waiting for input.
		if m.emitTurn != nil {
			m.emitTurn(ctx, execCtx, workflow.TurnRoleAssistant, resolvedProvider, result.Output)
		}

		userInput, err := inputReader.ReadInput(ctx)
		if err != nil {
			state.StoppedBy = workflow.StopReasonError
			lastResult.State = state
			return lastResult, fmt.Errorf("reading user input: %w", err)
		}

		if strings.TrimSpace(userInput) == "" {
			state.StoppedBy = workflow.StopReasonUserExit
			break
		}

		resolvedPrompt = userInput
	}

	if lastResult != nil {
		lastResult.State = state
		return lastResult, nil
	}

	result := workflow.NewConversationResult(provider.Name())
	result.State = state
	return result, nil
}

// setWorkingDir records the step's resolved `dir` as the directory the agent
// works in, the same rule a single-turn agent step applies.
func (m *ConversationManager) setWorkingDir(
	step *workflow.Step,
	intCtx *interpolation.Context,
	workflowDir string,
	options map[string]any,
) error {
	if step.Dir == "" {
		return nil
	}
	workingDir, err := m.resolver.Resolve(step.Dir, intCtx)
	if err != nil {
		return fmt.Errorf("step %s: resolve dir: %w", step.Name, err)
	}
	options[workflow.WorkingDirKey] = resolveCommandAWFPaths(workingDir, workflowDir, intCtx.AWF)
	return nil
}

// applySystemPrompt sets the composed role+system_prompt on the agent options,
// warning when the step already set one that this override discards.
func (m *ConversationManager) applySystemPrompt(
	step *workflow.Step,
	composedPrompt string,
	options map[string]any,
) {
	if composedPrompt == "" {
		return
	}
	if _, exists := options["system_prompt"]; exists {
		m.logger.Warn("options.system_prompt overridden by composed role+system_prompt", "step", step.Name)
	}
	options["system_prompt"] = composedPrompt
}
