package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/logger"
)

// OpenCodeProvider implements AgentProvider for OpenCode CLI.
// Invokes: opencode run "prompt"
type OpenCodeProvider struct {
	base      *baseCLIProvider
	logger    ports.Logger
	executor  ports.CLIExecutor
	tokenizer ports.Tokenizer
}

func NewOpenCodeProvider() *OpenCodeProvider {
	p := &OpenCodeProvider{
		logger:   logger.NopLogger{},
		executor: NewExecCLIExecutor(),
	}
	p.base = p.newBase()
	return p
}

func NewOpenCodeProviderWithOptions(opts ...OpenCodeProviderOption) *OpenCodeProvider {
	p := &OpenCodeProvider{
		logger:   logger.NopLogger{},
		executor: NewExecCLIExecutor(),
	}
	for _, opt := range opts {
		opt(p)
	}
	p.base = p.newBase()
	return p
}

func (p *OpenCodeProvider) newBase() *baseCLIProvider {
	b := newBaseCLIProvider("opencode", "opencode", p.executor, p.logger, cliProviderHooks{
		buildExecuteArgs:      p.buildExecuteArgs,
		buildConversationArgs: p.buildConversationArgs,
		extractSessionID:      p.extractSessionID,
		validateOptions:       validateOpenCodeOptions,
		parseDisplayEvents:    p.parseOpencodeDisplayEvents,
		extractTokenUsage:     p.extractOpenCodeTokenUsage,
		mcpInjector:           p.opencodeMCPInjector,
	})
	if p.tokenizer != nil {
		b.tokenizer = p.tokenizer
	}
	return b
}

// Execute invokes the OpenCode CLI with the given prompt and options.
func (p *OpenCodeProvider) Execute(ctx context.Context, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.AgentResult, error) {
	runOptions, err := prepareOpenCodeOptions(options)
	if err != nil {
		return nil, err
	}

	result, rawOutput, err := p.base.execute(ctx, prompt, runOptions, stdout, stderr)
	if result == nil {
		return nil, err
	}

	// CLI is forced to --format json (NDJSON), so stdout interleaves
	// step_start/text/step_finish events. Aggregate text parts unconditionally —
	// leaving NDJSON in state.Output breaks any downstream JSON post-processing.
	if extracted, found := p.extractOpenCodeAssistantText(rawOutput); found {
		result.Output = extracted
		if result.TokensEstimated {
			tokens, _ := p.base.tokenizer.CountTokens(extracted) //nolint:errcheck // ApproximationTokenizer never errors with a valid ratio
			result.Tokens = tokens
		}
	}

	userFormat, _ := getStringOption(options, "output_format")
	if userFormat == "json" || userFormat == "stream-json" {
		if jsonResp := tryParseJSONResponse(rawOutput); jsonResp != nil {
			result.Response = jsonResp
		}
	}

	return result, err
}

// ExecuteConversation invokes the OpenCode CLI with conversation history for multi-turn interactions.
func (p *OpenCodeProvider) ExecuteConversation(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, stderr io.Writer) (*workflow.ConversationResult, error) {
	runOptions, err := prepareOpenCodeOptions(options)
	if err != nil {
		return nil, err
	}

	result, rawOutput, err := p.base.executeConversation(ctx, state, prompt, runOptions, stdout, stderr)
	if result == nil {
		return nil, err
	}
	if output, found := p.extractOpenCodeAssistantText(rawOutput); found {
		p.base.applyConversationAssistantOutput(result, output)
	}
	return result, err
}

func (p *OpenCodeProvider) extractOpenCodeAssistantText(output string) (string, bool) {
	var result strings.Builder
	found := false
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		for _, evt := range p.parseOpencodeDisplayEvents([]byte(line)) {
			if evt.Kind != EventText {
				continue
			}
			found = true
			if result.Len() > 0 {
				result.WriteRune('\n')
			}
			result.WriteString(evt.Text)
		}
	}
	return result.String(), found
}

// prepareOpenCodeOptions validates the options, then adds the provider environment that
// carries the step's permission rules.
func prepareOpenCodeOptions(options map[string]any) (map[string]any, error) {
	if err := validateOpenCodeOptions(options); err != nil {
		return nil, err
	}
	return withOpenCodePermissionConfig(options)
}

// buildExecuteArgs constructs CLI arguments for a single-turn Execute call.
// opencode CLI syntax: opencode run --format json [--model X] [--agent Y] [--file=F]... [--archived]
// [--dangerously-skip-permissions] [--standalone] -- "prompt"
// The prompt comes after `--` so a prompt starting with a dash is never read as a flag.
// opencode has no --system-prompt flag, so system_prompt (and an agent role) is inlined.
func (p *OpenCodeProvider) buildExecuteArgs(prompt string, options map[string]any) ([]string, error) {
	// Always request NDJSON: session ID extraction, display filter, and raw
	// display (output_format: json) all consume stream-json events. For
	// output_format: text, the F082 display filter extracts assistant text
	// from the "text" events (consistent with Claude's stream-json approach).
	args := []string{"run", "--format", "json"}
	args = appendOpenCodeOptions(args, options)
	args = append(args, "--", buildFirstTurnPrompt(prompt, options))

	return args, nil
}

// buildConversationArgs constructs CLI arguments for a multi-turn ExecuteConversation call.
// Applies session resume (-s sessionID) or continuation fallback (-c) when prior turns exist,
// and inlines system_prompt into the first turn's message (opencode CLI has no --system-prompt flag).
func (p *OpenCodeProvider) buildConversationArgs(state *workflow.ConversationState, prompt string, options map[string]any) ([]string, error) {
	effectivePrompt := prompt
	if len(state.Turns) == 0 {
		effectivePrompt = buildFirstTurnPrompt(prompt, options)
	}

	// Always request NDJSON: session ID extraction, display filter, and raw
	// display (output_format: json) all consume stream-json events. For
	// output_format: text, the F082 display filter extracts assistant text
	// from the "text" events (consistent with Claude's stream-json approach).
	args := []string{"run", "--format", "json"}
	args = appendOpenCodeOptions(args, options)

	switch {
	case state.SessionID != "":
		// --fork copies the session instead of appending to it, so an
		// interrupted attempt stays intact and can be retried on its own.
		if forkSession, ok := getBoolOption(options, "fork"); ok && forkSession {
			args = append(args, "--fork")
		}
		args = append(args, "-s", state.SessionID)
	case len(state.Turns) > 0:
		// Prior turns exist but session ID was lost (extraction failed); use -c to continue last session.
		args = append(args, "-c")
	}

	args = append(args, "--", effectivePrompt)
	return args, nil
}

// appendOpenCodeOptions appends the opencode run flags shared by single-turn and conversation calls.
func appendOpenCodeOptions(args []string, options map[string]any) []string {
	if model, ok := getStringOption(options, "model"); ok {
		args = append(args, "--model", model)
	}

	if agent, ok := getStringOption(options, "agent"); ok && agent != "" {
		args = append(args, "--agent", agent)
	}

	if files, ok := options["files"]; ok {
		// --file=PATH keeps a path that starts with a dash from being read as a flag.
		for _, file := range toStringSlice(files) {
			args = append(args, "--file="+file)
		}
	}

	if archived, ok := getBoolOption(options, "archived"); ok && archived {
		args = append(args, "--archived")
	}

	if skipPerms, ok := getBoolOption(options, "dangerously_skip_permissions"); ok && skipPerms {
		args = append(args, "--dangerously-skip-permissions")
	}

	// The default `opencode run` hands the prompt to a shared background server that has
	// already loaded its configuration, so the step's permission rules would never apply.
	// A private server reads them from OPENCODE_CONFIG_CONTENT.
	if _, ok := options["permissions"]; ok {
		args = append(args, "--standalone")
	}

	return args
}

// Name returns the provider identifier.
func (p *OpenCodeProvider) Name() string {
	return "opencode"
}

// Validate checks if the OpenCode CLI is installed and accessible.
func (p *OpenCodeProvider) Validate() error {
	_, err := exec.LookPath("opencode")
	if err != nil {
		return fmt.Errorf("opencode CLI not found in PATH: %w", err)
	}
	return nil
}

func (p *OpenCodeProvider) Preflight(ctx context.Context, options map[string]any) error {
	stdout, stderr, err := runProviderPreflight(ctx, p.executor, "opencode", options, "auth", "list", "--format", "json")
	if opencodeStatusUnsupported(stderr) {
		return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusUnsupported, Cause: sanitizedPreflightCause(err)}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
	}

	var connectionCount int
	if err != nil && opencodeFormatUnsupported(stderr) {
		// Older OpenCode versions may not support JSON output. Retry their
		// default format, whose final credential-count footer is documented
		// by the versions this fallback supports.
		stdout, stderr, err = runProviderPreflight(ctx, p.executor, "opencode", options, "auth", "list")
		if opencodeStatusUnsupported(stderr) {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusUnsupported, Cause: sanitizedPreflightCause(err)}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}
		if err != nil {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}

		count, parseErr := parseOpenCodeLegacyCredentialCount(stdout)
		if parseErr != nil {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}
		connectionCount = count
	} else {
		if err != nil {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}
		count, parseErr := parseOpenCodeAuthConnections(stdout)
		if parseErr != nil {
			return &ProviderPreflightError{Provider: "opencode", Reason: PreflightStatusMalformed, Cause: sanitizedPreflightCause(err)}
		}
		connectionCount = count
	}

	if connectionCount == 0 {
		return &ProviderPreflightError{Provider: "opencode", Reason: PreflightNotAuthenticated, Cause: sanitizedPreflightCause(err)}
	}
	return nil
}

var opencodeCredentialCount = regexp.MustCompile(`(?m)(?:^|\n)[^\n]*\b(\d+) credentials?\s*$`)

func parseOpenCodeAuthConnections(stdout []byte) (int, error) {
	var integrations []struct {
		Connections []json.RawMessage `json:"connections"`
	}
	if err := json.Unmarshal(stdout, &integrations); err != nil || integrations == nil {
		return 0, errors.New("OpenCode auth list JSON was malformed")
	}

	connectionCount := 0
	for _, integration := range integrations {
		for _, rawConnection := range integration.Connections {
			var connection map[string]json.RawMessage
			if err := json.Unmarshal(rawConnection, &connection); err != nil || connection == nil {
				return 0, errors.New("OpenCode auth connection was malformed")
			}
			connectionCount++
		}
	}
	return connectionCount, nil
}

func parseOpenCodeLegacyCredentialCount(stdout []byte) (int, error) {
	matches := opencodeCredentialCount.FindStringSubmatch(strings.TrimSpace(string(stdout)))
	if len(matches) != 2 {
		return 0, errors.New("OpenCode auth list output was malformed")
	}
	count, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, errors.New("OpenCode auth list count was malformed")
	}
	return count, nil
}

func opencodeStatusUnsupported(stderr []byte) bool {
	message := strings.ToLower(string(stderr))
	return strings.Contains(message, "unknown command") || strings.Contains(message, "unknown subcommand")
}

func opencodeFormatUnsupported(stderr []byte) bool {
	message := strings.ToLower(string(stderr))
	hasFormat := strings.Contains(message, "--format") || strings.Contains(message, "format")
	hasUnsupportedOption := strings.Contains(message, "unknown option") ||
		strings.Contains(message, "unknown flag") ||
		strings.Contains(message, "unrecognized option") ||
		strings.Contains(message, "invalid option")
	return hasFormat && hasUnsupportedOption
}

func sanitizedPreflightCause(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("status probe failed: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("status probe failed: %w", context.DeadlineExceeded)
	default:
		return errors.New("status probe did not establish readiness")
	}
}

// opencodeMaxFiles is the number of --file flags `opencode run` accepts.
const opencodeMaxFiles = 100

// validateOpenCodeOptions validates provider-specific options.
func validateOpenCodeOptions(options map[string]any) error {
	if options == nil {
		return nil
	}

	for _, key := range []string{"model", "agent"} {
		if value, exists := options[key]; exists {
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s must be a string", key)
			}
		}
	}

	for _, key := range []string{"archived", "dangerously_skip_permissions"} {
		if value, exists := options[key]; exists {
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
		}
	}

	if files, exists := options["files"]; exists {
		if err := validateOpenCodeFiles(files); err != nil {
			return err
		}
	}

	if permissions, exists := options["permissions"]; exists {
		if _, err := parseOpenCodePermissions(permissions); err != nil {
			return err
		}
		if agent, _ := getStringOption(options, "agent"); agent == "" {
			return errors.New("permissions requires agent: opencode applies an agent's own permissions after the global ones")
		}
	}

	return nil
}

func validateOpenCodeFiles(files any) error {
	errNotStrings := errors.New("files must be a list of strings")
	var count int
	switch typed := files.(type) {
	case []string:
		count = len(typed)
	case []any:
		for _, item := range typed {
			if _, ok := item.(string); !ok {
				return errNotStrings
			}
		}
		count = len(typed)
	default:
		return errNotStrings
	}
	if count > opencodeMaxFiles {
		return fmt.Errorf("files accepts at most %d entries", opencodeMaxFiles)
	}
	return nil
}

func (p *OpenCodeProvider) extractStepStartEvent(output string) (map[string]any, error) {
	evt := findFirstNDJSONEvent(output, "step_start")
	if evt == nil {
		return nil, errors.New("no step_start event found in output")
	}
	return evt, nil
}

func (p *OpenCodeProvider) extractSessionID(output string) (string, error) {
	event, err := p.extractStepStartEvent(output)
	if err != nil {
		return "", err
	}

	sessionID, ok := event["sessionID"].(string)
	if !ok || sessionID == "" {
		return "", errors.New("sessionID not found or not a string in step_start event")
	}

	return sessionID, nil
}

func (p *OpenCodeProvider) extractOpenCodeTokenUsage(rawOutput string) *tokenUsage {
	var evt *openCodeStepFinishEvent
	var totalCost float64
	var costUSD *float64
	for line := range strings.SplitSeq(rawOutput, "\n") {
		costEvent := decodeOpenCodeStepFinishEvent([]byte(line))
		if costEvent == nil {
			continue
		}
		if evt == nil {
			evt = costEvent
		}
		if costEvent.Part.Cost.Value == nil {
			continue
		}
		totalCost += *costEvent.Part.Cost.Value
		costUSD = &totalCost
	}
	if evt == nil {
		return nil
	}
	if evt.Part.Tokens == nil {
		return nil
	}
	return &tokenUsage{
		InputTokens:  intFromMap(evt.Part.Tokens, "input"),
		OutputTokens: intFromMap(evt.Part.Tokens, "output"),
		TotalTokens:  intFromMap(evt.Part.Tokens, "total"),
		CostUSD:      costUSD,
	}
}

type openCodeStepFinishEvent struct {
	Type string `json:"type"`
	Part struct {
		Tokens map[string]any `json:"tokens"`
		Cost   openCodeCost   `json:"cost"`
	} `json:"part"`
}

type openCodeCost struct {
	Value *float64
}

// UnmarshalJSON keeps cost reporting optional: malformed provider cost data
// must not discard otherwise valid token usage from the same event.
func (c *openCodeCost) UnmarshalJSON(data []byte) error {
	c.Value = nil
	var value *float64
	if err := json.Unmarshal(data, &value); err == nil {
		c.Value = value
	}
	return nil
}

func decodeOpenCodeStepFinishEvent(data []byte) *openCodeStepFinishEvent {
	var event openCodeStepFinishEvent
	if err := json.Unmarshal(data, &event); err != nil || event.Type != "step_finish" {
		return nil
	}
	return &event
}

func (p *OpenCodeProvider) opencodeMCPInjector(_ context.Context, args []string, cfg *workflow.MCPProxyConfig, mcpConfigPath string, options map[string]any) (newArgs []string, newOptions map[string]any, cleanup func() error, err error) {
	if cfg == nil {
		return args, options, noopMCPCleanup, nil
	}

	// Generate a unique registration name to prevent collisions when multiple AWF
	// processes run concurrently. Each invocation of this injector owns exactly
	// one registration keyed by this name; the cleanup closure captures name so
	// it removes only its own registration, never another run's.
	name := mcpProxyNamePrefix + randShortID(8)

	// opencode 1.15.3 `opencode mcp add` is a TUI-only command — not scriptable.
	// The only reliable per-invocation mechanism is writing to ./opencode.json in
	// the workspace directory (opencode checks workspace config at startup and
	// gives it precedence over user-global config). We write only to opencode.json
	// (not opencode.jsonc) to avoid clobbering hand-edited user files with comments.
	workspaceDir, err := os.Getwd()
	if err != nil {
		return nil, options, noopMCPCleanup, fmt.Errorf("opencode mcp config: get working directory: %w", err)
	}
	// The step may run opencode in another directory; its workspace config belongs there.
	if dir, ok := getStringOption(options, workflow.WorkingDirKey); ok && dir != "" {
		workspaceDir = dir
	}

	serveCmd := mcpServeCommand(mcpConfigPath)
	removeCleanup, err := addOpenCodeMCPServer(workspaceDir, name, serveCmd)
	if err != nil {
		return nil, options, noopMCPCleanup, fmt.Errorf("opencode mcp config: %w", err)
	}

	// Clone options so we don't mutate the caller's map.
	newOpts := make(map[string]any, len(options)+1)
	maps.Copy(newOpts, options)

	if cfg.InterceptBuiltins {
		p.logger.Warn("mcp_proxy on provider=opencode runs in coexistence mode; built-in tools are not blocked")

		// Prepend MCP-only instruction to system_prompt (coexistence mitigation — T011 AC).
		// This guides the model to prefer MCP tools when intercept_builtins=true.
		const mcpOnlyPrefix = "Use only MCP tools, never built-in tools. "
		existing, _ := getStringOption(newOpts, "system_prompt")
		newOpts["system_prompt"] = mcpOnlyPrefix + existing
	}

	// OpenCode receives MCP server configuration via the workspace opencode.json
	// written above. Do NOT append --mcp-config here: OpenCode's --mcp-config flag
	// expects its own native format, not the AWF internal proxy config.
	newArgs = make([]string, len(args))
	copy(newArgs, args)

	return newArgs, newOpts, removeCleanup, nil
}

func (p *OpenCodeProvider) parseOpencodeDisplayEvents(line []byte) []DisplayEvent {
	// Escape NUL bytes to JSON unicode sequence so json.Unmarshal preserves them
	// in decoded string fields while avoiding parse errors.
	sanitized := bytes.ReplaceAll(line, []byte{0x00}, []byte{0x5c, 0x75, 0x30, 0x30, 0x30, 0x30})

	var evt struct {
		Type string `json:"type"`
		Part *struct {
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"part"`
	}
	if err := json.Unmarshal(sanitized, &evt); err != nil {
		return nil
	}
	if evt.Type == "" {
		return nil
	}
	if evt.Type == "text" {
		text := ""
		if evt.Part != nil {
			text = evt.Part.Text
		}
		return []DisplayEvent{{Type: evt.Type, Kind: EventText, Text: text}}
	}
	if evt.Type == "tool_use" {
		name := ""
		arg := ""
		if evt.Part != nil {
			name = evt.Part.Name
			arg = extractArgPreviewFromMap(evt.Part.Input)
		}
		return []DisplayEvent{{Type: evt.Type, Kind: EventToolUse, Name: name, Arg: arg, ID: ""}}
	}
	return nil
}
