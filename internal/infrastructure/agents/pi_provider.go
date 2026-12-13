package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/logger"
)

var _ ports.AgentProvider = (*PiProvider)(nil)

var _ ports.AgentPreflighter = (*PiProvider)(nil)

// PiProvider implements AgentProvider for the Pi coding agent CLI.
// Invokes: pi --mode json [flags] -- "prompt"
//
// Output format assumptions (pi 1.8 --mode json, JSONL on stdout):
//   - The first record is the session header: {"type":"session","id":"<uuid>",...}
//   - Completed messages arrive as {"type":"message_end","message":{"role":"assistant",
//     "content":[{"type":"text","text":"..."},...],"usage":{...},"stopReason":"stop"}}
//   - Tool runs arrive as {"type":"tool_execution_start","toolName":"bash","args":{...}}
//   - The run ends with {"type":"agent_settled","aborted":false}
//   - A failed, aborted or truncated response does NOT produce a nonzero exit status;
//     it is reported through the final assistant stopReason and agent_settled.aborted.
//
// MCP proxy: no mcpInjector hook is wired. Pi loads MCP servers from its own
// configuration and has no per-run flag to add one. Without a hook the base layer
// would run the step without the proxy, so validatePiOptions rejects mcp_proxy instead.
type PiProvider struct {
	base      *baseCLIProvider
	logger    ports.Logger
	executor  ports.CLIExecutor
	tokenizer ports.Tokenizer
}

// piThinkingLevels lists the values accepted by pi --thinking.
var piThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

func NewPiProvider() *PiProvider {
	return NewPiProviderWithOptions()
}

func NewPiProviderWithOptions(opts ...PiProviderOption) *PiProvider {
	p := &PiProvider{
		logger:   logger.NopLogger{},
		executor: NewExecCLIExecutor(),
	}
	for _, opt := range opts {
		opt(p)
	}
	p.base = p.newBase()
	return p
}

func (p *PiProvider) newBase() *baseCLIProvider {
	b := newBaseCLIProvider("pi", "pi", p.executor, p.logger, cliProviderHooks{
		buildExecuteArgs:      p.buildPiExecuteArgs,
		buildConversationArgs: p.buildPiConversationArgs,
		extractSessionID:      p.extractPiSessionID,
		extractTextContent:    p.extractPiTextContent,
		validateOptions:       validatePiOptions,
		parseDisplayEvents:    p.parsePiDisplayEvents,
		extractTokenUsage:     p.extractPiTokenUsage,
	})
	if p.tokenizer != nil {
		b.tokenizer = p.tokenizer
	}
	return b
}

// Execute invokes the Pi CLI with the given prompt and options.
func (p *PiProvider) Execute(ctx context.Context, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.AgentResult, error) {
	result, rawOutput, err := p.base.execute(ctx, prompt, options, stdout, stderr)
	if result == nil {
		return nil, err
	}
	run := parsePiRun(rawOutput)
	if runErr := run.err(); runErr != nil && err == nil {
		return nil, runErr
	}

	// stdout is always JSONL; replace it with the final answer so downstream
	// output_format processing sees the response, not the event envelope.
	if output, ok := run.output(); ok {
		result.Output = output
		if result.TokensEstimated {
			tokens, _ := p.base.tokenizer.CountTokens(output) //nolint:errcheck // ApproximationTokenizer never errors with a valid ratio
			result.Tokens = tokens
		}
	}

	userFormat, _ := getStringOption(options, "output_format")
	if userFormat == "json" || userFormat == "stream-json" {
		result.Response = tryParseJSONResponse(result.Output)
	}
	return result, err
}

// ExecuteConversation invokes the Pi CLI with session resume for multi-turn interactions.
func (p *PiProvider) ExecuteConversation(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
	result, rawOutput, err := p.base.executeConversation(ctx, state, prompt, options, stdout, stderr)
	if result == nil {
		return nil, err
	}
	run := parsePiRun(rawOutput)
	if runErr := run.err(); runErr != nil && err == nil {
		return nil, runErr
	}
	return result, err
}

// Name returns the provider identifier.
func (p *PiProvider) Name() string {
	return "pi"
}

// Validate checks if the Pi CLI is installed and accessible.
func (p *PiProvider) Validate() error {
	_, err := exec.LookPath("pi")
	if err != nil {
		return fmt.Errorf("pi CLI not found in PATH: %w", err)
	}
	return nil
}

// Preflight checks that Pi has usable credentials for the model or provider the step
// selects, with `pi auth check --json` (pi 1.8). It prints {"status":"ready"|"not_ready"|
// "invalid","reason":...} and exits 0, 1 or 2; credentials are never requested.
// The check needs a target: without a model or provider option, Pi would use its
// configured default, which AWF cannot resolve, so the readiness is reported as unsupported.
func (p *PiProvider) Preflight(ctx context.Context, options map[string]any) error {
	provider, _ := getStringOption(options, "provider")
	model, _ := getStringOption(options, "model")
	if provider == "" && model == "" {
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusUnsupported, Cause: piPreflightNoTargetCause(ctx)}
	}

	args := []string{"auth", "check"}
	if provider != "" {
		args = append(args, "--provider", provider)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--json")

	stdout, stderr, err := runProviderPreflight(ctx, p.executor, "pi", options, args...)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
	}
	if piStatusUnsupported(stderr) {
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusUnsupported, Cause: sanitizedPreflightCause(err)}
	}

	var status struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &status) != nil {
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
	}
	switch status.Status {
	case "ready":
		if err != nil {
			return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}
		return nil
	case "not_ready":
		if status.Reason == "provider_not_found" {
			return &ProviderPreflightError{Provider: "pi", Reason: PreflightConfigurationInvalid, Cause: sanitizedPreflightCause(err)}
		}
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightNotAuthenticated, Cause: sanitizedPreflightCause(err)}
	case "invalid":
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightConfigurationInvalid, Cause: sanitizedPreflightCause(err)}
	default:
		return &ProviderPreflightError{Provider: "pi", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
	}
}

func piPreflightNoTargetCause(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("readiness probe unavailable: %w", err)
	}
	return errors.New("readiness probe needs the model or provider option")
}

// piStatusUnsupported reports a Pi version without `pi auth check`.
func piStatusUnsupported(stderr []byte) bool {
	message := strings.ToLower(string(stderr))
	return strings.Contains(message, "unknown auth command") || strings.Contains(message, "unknown command")
}

// buildPiExecuteArgs constructs CLI arguments for a single-turn Execute call.
func (p *PiProvider) buildPiExecuteArgs(prompt string, options map[string]any) ([]string, error) {
	args := []string{"--mode", "json"}
	args = p.appendPiOptions(args, options)
	return append(args, "--", piPromptArg(buildFirstTurnPrompt(prompt, options))), nil
}

// buildPiConversationArgs constructs CLI arguments for a multi-turn ExecuteConversation call.
// A known session ID is resumed with --session <id>. Without one, a new Pi session starts:
// --continue is never used, because it would pick the most recent session of the working
// directory, which may belong to another workflow or to an interactive user.
// system_prompt is inlined whenever a new session starts, and carried by the session after.
func (p *PiProvider) buildPiConversationArgs(state *workflow.ConversationState, prompt string, options map[string]any) ([]string, error) {
	args := []string{"--mode", "json"}
	effectivePrompt := prompt
	if state.SessionID != "" {
		args = append(args, "--session", state.SessionID)
	} else {
		if len(state.Turns) > 0 {
			p.logger.Debug("pi session ID unavailable; starting a new session without prior turns")
		}
		effectivePrompt = buildFirstTurnPrompt(prompt, options)
	}
	args = p.appendPiOptions(args, options)
	return append(args, "--", piPromptArg(effectivePrompt)), nil
}

// piPromptArg keeps the prompt literal. Pi reads every positional argument starting
// with "@" as a file to attach, even after "--"; a leading space stops that.
// Arguments starting with "-" are already protected by the "--" separator.
func piPromptArg(prompt string) string {
	if strings.HasPrefix(prompt, "@") {
		return " " + prompt
	}
	return prompt
}

// appendPiOptions maps workflow options to Pi CLI flags (--flag value syntax).
// Options are validated by validatePiOptions first; unknown keys are ignored.
func (p *PiProvider) appendPiOptions(args []string, options map[string]any) []string {
	if provider, ok := getStringOption(options, "provider"); ok && provider != "" {
		args = append(args, "--provider", provider)
	}
	if model, ok := getStringOption(options, "model"); ok && model != "" {
		args = append(args, "--model", model)
	}
	if thinking, ok := getStringOption(options, "thinking"); ok && thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	args = appendPiToolOptions(args, options)
	if skip, ok := getBoolOption(options, "dangerously_skip_permissions"); ok && skip {
		// Pi asks no permission in non-interactive mode; there is nothing to bypass.
		p.logger.Debug("dangerously_skip_permissions is not supported by pi and will be ignored")
	}
	return args
}

// appendPiToolOptions maps allowed_tools and denied_tools.
//
//   - allowed_tools: [] disables every tool (--no-tools).
//   - A plain allowlist (--tools a,b) leaves MCP tools enabled in Pi unless an entry starts
//     with mcp__, so --no-mcp is added in that case to keep the list exhaustive.
//   - A list of only +name/-name entries edits Pi's default selection and is passed as is.
//
// validatePiOptions rejects malformed lists before args are built; a list that still
// fails to parse here is skipped rather than passed to Pi half-read.
func appendPiToolOptions(args []string, options map[string]any) []string {
	if allowed, set, err := piToolList(options, "allowed_tools"); err == nil && set {
		if len(allowed) == 0 {
			args = append(args, "--no-tools")
		} else {
			args = append(args, "--tools", strings.Join(allowed, ","))
			if piIsAllowlist(allowed) && !slices.ContainsFunc(allowed, isPiMCPEntry) {
				args = append(args, "--no-mcp")
			}
		}
	}
	if denied, set, err := piToolList(options, "denied_tools"); err == nil && set && len(denied) > 0 {
		args = append(args, "--exclude-tools", strings.Join(denied, ","))
	}
	return args
}

// piToolList reads a tool list option given as a YAML list of strings or a
// comma-separated string. set is false when the option is absent or an empty string.
func piToolList(options map[string]any, key string) (tools []string, set bool, err error) {
	raw, exists := options[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	var items []string
	switch typed := raw.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil, false, nil
		}
		items = strings.Split(typed, ",")
	case []string:
		items = typed
	case []any:
		items = make([]string, 0, len(typed))
		for _, item := range typed {
			s, ok := item.(string)
			if !ok {
				return nil, true, fmt.Errorf("%s must be a list of strings", key)
			}
			items = append(items, s)
		}
	default:
		return nil, true, fmt.Errorf("%s must be a list of strings or a comma-separated string", key)
	}
	tools = make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, true, fmt.Errorf("%s must not contain empty entries", key)
		}
		tools = append(tools, item)
	}
	return tools, true, nil
}

func isPiToolModifier(entry string) bool {
	return strings.HasPrefix(entry, "+") || strings.HasPrefix(entry, "-")
}

func isPiPlainTool(entry string) bool {
	return !isPiToolModifier(entry)
}

// piIsAllowlist reports whether the entries replace Pi's default selection
// (plain names) rather than edit it (+name/-name only).
func piIsAllowlist(tools []string) bool {
	return !slices.ContainsFunc(tools, isPiToolModifier)
}

func isPiMCPEntry(entry string) bool {
	return strings.HasPrefix(entry, "mcp__")
}

// validatePiOptions validates Pi-specific options. Models are not validated:
// Pi resolves arbitrary patterns and provider/id pairs against its own catalog.
func validatePiOptions(options map[string]any) error {
	if options == nil {
		return nil
	}
	var errs []string

	if cfg, ok := options[workflow.MCPProxyConfigKey].(*workflow.MCPProxyConfig); ok && cfg != nil && cfg.Enable {
		errs = append(errs, "mcp_proxy is not supported by the pi provider")
	}

	for _, key := range []string{"model", "provider", "thinking"} {
		if raw, exists := options[key]; exists {
			if _, ok := raw.(string); !ok {
				errs = append(errs, key+" must be a string")
			}
		}
	}
	if thinking, ok := getStringOption(options, "thinking"); ok && thinking != "" && !slices.Contains(piThinkingLevels, thinking) {
		errs = append(errs, fmt.Sprintf("invalid thinking %q: must be one of %s", thinking, strings.Join(piThinkingLevels, ", ")))
	}
	if provider, _ := getStringOption(options, "provider"); provider != "" {
		if model, _ := getStringOption(options, "model"); model == "" {
			errs = append(errs, "provider requires model: pi uses provider only to resolve model")
		}
	}

	allowed, _, err := piToolList(options, "allowed_tools")
	switch {
	case err != nil:
		errs = append(errs, err.Error())
	case !piIsAllowlist(allowed) && slices.ContainsFunc(allowed, isPiPlainTool):
		errs = append(errs, "allowed_tools cannot mix plain names with +name/-name entries")
	}
	if _, _, deniedErr := piToolList(options, "denied_tools"); deniedErr != nil {
		errs = append(errs, deniedErr.Error())
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// piMessage is the subset of a Pi AssistantMessage used by AWF.
type piMessage struct {
	Role         string `json:"role"`
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage"`
	Content      []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage *struct {
		Input       int     `json:"input"`
		Output      int     `json:"output"`
		CacheRead   int     `json:"cacheRead"`
		CacheWrite  int     `json:"cacheWrite"`
		TotalTokens int     `json:"totalTokens"`
		Cost        *piCost `json:"cost"`
	} `json:"usage"`
}

type piCost struct {
	Total *float64 `json:"total"`
}

// UnmarshalJSON keeps cost reporting optional: malformed provider cost data
// must not discard an otherwise valid assistant message, usage, or output.
func (c *piCost) UnmarshalJSON(data []byte) error {
	c.Total = nil
	var raw struct {
		Total json.RawMessage `json:"total"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	var total *float64
	if err := json.Unmarshal(raw.Total, &total); err == nil {
		c.Total = total
	}
	return nil
}

// text concatenates the text blocks the way Pi does for its own final answer.
func (m *piMessage) text() string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

// piEvent is the envelope shared by every Pi JSONL record. Message stays raw so
// it is decoded only for message_end records.
type piEvent struct {
	Type     string          `json:"type"`
	Message  json.RawMessage `json:"message"`
	ToolName string          `json:"toolName"`
	ID       string          `json:"toolCallId"`
	Args     map[string]any  `json:"args"`
	Aborted  bool            `json:"aborted"`
}

// assistantMessage returns the completed assistant message carried by a
// message_end record, or nil for any other record.
func (e *piEvent) assistantMessage() *piMessage {
	if e.Type != "message_end" || len(e.Message) == 0 {
		return nil
	}
	var msg piMessage
	if err := json.Unmarshal(e.Message, &msg); err != nil || msg.Role != "assistant" {
		return nil
	}
	return &msg
}

// decodePiEvent parses one JSONL record, escaping NUL bytes first so they cannot
// break json.Unmarshal. ok is false for blank, malformed or untyped lines.
func decodePiEvent(line []byte) (evt piEvent, ok bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return evt, false
	}
	sanitized := bytes.ReplaceAll(line, []byte{0x00}, []byte(`\u0000`))
	if err := json.Unmarshal(sanitized, &evt); err != nil || evt.Type == "" {
		return evt, false
	}
	return evt, true
}

// piRun is what AWF needs from one Pi invocation's JSONL output.
type piRun struct {
	messages []*piMessage // completed assistant messages, in order
	aborted  bool         // the last agent_settled record reported an abort
	events   bool         // at least one Pi record was parsed
}

func parsePiRun(output string) piRun {
	var run piRun
	for line := range strings.SplitSeq(output, "\n") {
		evt, ok := decodePiEvent([]byte(line))
		if !ok {
			continue
		}
		run.events = true
		switch evt.Type {
		case "message_end":
			if msg := evt.assistantMessage(); msg != nil {
				run.messages = append(run.messages, msg)
			}
		case "agent_settled":
			run.aborted = evt.Aborted
		}
	}
	return run
}

// err turns a failed run into an error, since pi --mode json exits 0 when the
// final response fails, is aborted, or hits the output token limit. Only the last
// assistant message counts, so an automatic retry that succeeded is not an error.
func (r *piRun) err() error {
	if n := len(r.messages); n > 0 {
		last := r.messages[n-1]
		switch last.StopReason {
		case "error", "aborted":
			if last.ErrorMessage != "" {
				return fmt.Errorf("pi execution failed: response %s: %s", last.StopReason, last.ErrorMessage)
			}
			return fmt.Errorf("pi execution failed: response %s", last.StopReason)
		case "length":
			return errors.New("pi execution failed: response reached the output token limit")
		}
	}
	if r.aborted {
		return errors.New("pi execution failed: run aborted")
	}
	return nil
}

// finalText returns the run's answer with Pi's own rule (AgentSession.getLastAssistantText):
// the last assistant message that ended normally or carries text. A normal ending
// without text is an empty answer, not a reason to fall back to an earlier message.
func (r *piRun) finalText() string {
	for i := len(r.messages) - 1; i >= 0; i-- {
		msg := r.messages[i]
		text := msg.text()
		if msg.StopReason != "stop" && text == "" {
			continue
		}
		return text
	}
	return ""
}

// output returns the step output. ok is false when the output holds no Pi record
// at all, so callers keep the raw output for diagnosis. A run without an answer
// yields a single space, the base layer's empty-output convention.
func (r *piRun) output() (string, bool) {
	if !r.events {
		return "", false
	}
	if text := r.finalText(); text != "" {
		return text, true
	}
	return " ", true
}

// extractPiSessionID reads the session ID from the leading session header record.
func (p *PiProvider) extractPiSessionID(output string) (string, error) {
	evt := findFirstNDJSONEvent(output, "session")
	if evt == nil {
		return "", errors.New("no session header found in output")
	}
	id, ok := evt["id"].(string)
	if !ok || id == "" {
		return "", errors.New("id not found or not a string in session header")
	}
	return id, nil
}

// extractPiTextContent returns the final answer for the conversation path; an empty
// string makes the base layer keep the raw output when it holds no Pi record.
func (p *PiProvider) extractPiTextContent(output string) string {
	run := parsePiRun(output)
	text, _ := run.output()
	return text
}

// extractPiTokenUsage sums usage across every assistant message of the run:
// each tool-calling step is a separate billed model call.
func (p *PiProvider) extractPiTokenUsage(rawOutput string) *tokenUsage {
	var usage tokenUsage
	found := false
	for _, msg := range parsePiRun(rawOutput).messages {
		if msg.Usage == nil {
			continue
		}
		found = true
		usage.InputTokens += msg.Usage.Input + msg.Usage.CacheRead + msg.Usage.CacheWrite
		usage.OutputTokens += msg.Usage.Output
		usage.TotalTokens += msg.Usage.TotalTokens
		if msg.Usage.Cost != nil && msg.Usage.Cost.Total != nil {
			if usage.CostUSD == nil {
				cost := 0.0
				usage.CostUSD = &cost
			}
			*usage.CostUSD += *msg.Usage.Cost.Total
		}
	}
	if !found {
		return nil
	}
	return &usage
}

// parsePiDisplayEvents maps one JSONL line to display events.
// Text comes from completed assistant messages (message_end), not from
// streamed deltas, so each response renders once as a whole block.
func (p *PiProvider) parsePiDisplayEvents(line []byte) []DisplayEvent {
	evt, ok := decodePiEvent(line)
	if !ok {
		return nil
	}
	switch evt.Type {
	case "message_end":
		if msg := evt.assistantMessage(); msg != nil {
			if text := msg.text(); text != "" {
				return []DisplayEvent{{Type: evt.Type, Kind: EventText, Text: text}}
			}
		}
	case "tool_execution_start":
		arg := extractArgPreviewFromMap(evt.Args)
		if arg == "" {
			// Pi's file tools (read, write, edit) name their target "path".
			if path, isString := evt.Args["path"].(string); isString {
				arg = truncateArg(path)
			}
		}
		return []DisplayEvent{{Type: evt.Type, Kind: EventToolUse, Name: evt.ToolName, Arg: arg, ID: evt.ID}}
	}
	return nil
}
