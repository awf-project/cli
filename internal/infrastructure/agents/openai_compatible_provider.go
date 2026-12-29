package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/httpx"
)

var _ ports.AgentProvider = (*OpenAICompatibleProvider)(nil)

// OpenAICompatibleProvider implements AgentProvider via the Chat Completions HTTP API.
// Compatible with OpenAI, Ollama, vLLM, Groq, and any OpenAI-compatible backend.
//
// MCP proxy integration — divergence from CLI providers:
//
// The CLI providers (Claude, Codex, Gemini, Opencode) wire MCP through a
// `mcpInjector` hook on baseCLIProvider, which appends provider-specific
// flags to the subprocess invocation (e.g. `--mcp-config <path>`). That path
// does not apply here: this provider speaks the Chat Completions HTTP API
// directly and has no child process to inject flags into.
//
// Instead, MCP integration is HTTP-native and lives entirely in this file:
//
//   - BindToolRouter attaches the execution router to a provider copy;
//   - buildToolList reads the MCPProxyConfig from options and advertises
//     tools (respecting cfg.InterceptBuiltins) in the `tools` request field;
//   - dispatchToolCall routes the model's tool_calls back through the
//     Router and feeds tool results into the next turn.
//
// This is the documented HTTP-native MCP path; the absence of an
// mcpInjector here is intentional, not a missing implementation.
type OpenAICompatibleProvider struct {
	httpClient *httpx.Client
	toolRouter ports.ToolRouter
}

// maxResponseBodyBytes limits response reading to prevent memory exhaustion.
const maxResponseBodyBytes = 10 * 1024 * 1024 // 10MB

// chatToolCall represents a tool call in an assistant message.
type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
}

type chatCompletionsRequest struct {
	Model               string           `json:"model"`
	Messages            []chatMessage    `json:"messages"`
	Temperature         *float64         `json:"temperature,omitempty"`
	MaxCompletionTokens *int             `json:"max_completion_tokens,omitempty"`
	TopP                *float64         `json:"top_p,omitempty"`
	Tools               []ToolDefinition `json:"tools,omitempty"`
	ToolChoice          string           `json:"tool_choice,omitempty"`
}

type chatChoice struct {
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
	Index        int         `json:"index"`
}

type chatUsage struct {
	PromptTokens        *int                     `json:"prompt_tokens"`
	CompletionTokens    *int                     `json:"completion_tokens"`
	TotalTokens         *int                     `json:"total_tokens"`
	PromptTokensDetails *chatPromptTokensDetails `json:"prompt_tokens_details"`
}

type chatPromptTokensDetails struct {
	CachedTokens *int `json:"cached_tokens"`
}

type chatCompletionsResponse struct {
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage"`
	Model   string       `json:"model"`
}

func (r *chatCompletionsResponse) tokenUsage() workflow.TokenUsage {
	if r.Usage == nil {
		return workflow.TokenUsage{}
	}

	usage := workflow.TokenUsage{
		Input:  r.Usage.PromptTokens,
		Output: r.Usage.CompletionTokens,
		Total:  r.Usage.TotalTokens,
	}
	if r.Usage.PromptTokensDetails != nil {
		usage.CachedInput = r.Usage.PromptTokensDetails.CachedTokens
	}
	return usage
}

type parsedOptions struct {
	toolFreeEvaluation  bool
	baseURL             string
	model               string
	apiKey              string
	systemPrompt        string
	temperature         *float64
	maxCompletionTokens *int
	topP                *float64
}

func NewOpenAICompatibleProvider(opts ...OpenAICompatibleProviderOption) *OpenAICompatibleProvider {
	p := &OpenAICompatibleProvider{
		httpClient: httpx.NewClient(),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// BindToolRouter returns a provider for one execution. A nil router clears the binding.
func (p *OpenAICompatibleProvider) BindToolRouter(r ports.ToolRouter) ports.AgentProvider {
	bound := *p
	bound.toolRouter = r
	return &bound
}

func (p *OpenAICompatibleProvider) Name() string {
	return "openai_compatible"
}

func (p *OpenAICompatibleProvider) Validate() error {
	return nil
}

func (p *OpenAICompatibleProvider) Preflight(ctx context.Context, options map[string]any) error {
	if err := ctx.Err(); err != nil {
		return &ProviderPreflightError{
			Provider: "openai_compatible",
			Reason:   PreflightConfigurationInvalid,
			Cause:    fmt.Errorf("configuration validation interrupted: %w", err),
		}
	}
	if err := validateOpenAICompatiblePreflightOptions(options); err != nil {
		return &ProviderPreflightError{
			Provider: "openai_compatible",
			Reason:   PreflightConfigurationInvalid,
			Cause:    err,
		}
	}
	return nil
}

func validateOpenAICompatiblePreflightOptions(options map[string]any) error {
	_, _, _, err := resolveOpenAICompatibleConfiguration(options)
	return err
}

func resolveOpenAICompatibleConfiguration(options map[string]any) (baseURL, model, apiKey string, err error) {
	baseURL, err = resolveOpenAICompatibleString(options, "base_url", "OPENAI_BASE_URL", true)
	if err != nil {
		return "", "", "", err
	}
	parsedURL, parseErr := url.Parse(baseURL)
	if parseErr != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return "", "", "", errors.New("base_url configuration is invalid")
	}
	model, err = resolveOpenAICompatibleString(options, "model", "OPENAI_MODEL", true)
	if err != nil {
		return "", "", "", err
	}
	apiKey, err = resolveOpenAICompatibleString(options, "api_key", "OPENAI_API_KEY", false)
	if err != nil {
		return "", "", "", err
	}
	return strings.TrimSuffix(baseURL, "/"), model, apiKey, nil
}

func resolveOpenAICompatibleString(options map[string]any, key, environmentKey string, required bool) (string, error) {
	if raw, present := options[key]; present {
		value, ok := raw.(string)
		if !ok || (required && strings.TrimSpace(value) == "") {
			return "", fmt.Errorf("%s configuration is invalid", key)
		}
		return strings.TrimSpace(value), nil
	}
	value := strings.TrimSpace(os.Getenv(environmentKey))
	if required && value == "" {
		return "", fmt.Errorf("%s configuration is invalid", key)
	}
	return value, nil
}

// maxToolCallIterations is the hard cap on multi-turn tool-call loops.
// Prevents runaway loops even when the model continually returns valid tool_calls.
const maxToolCallIterations = 25

type openAIEvaluationMode struct{}

// ExecuteEvaluation exposes only model selection and never configures the tool router.
func (p *OpenAICompatibleProvider) ExecuteEvaluation(ctx context.Context, prompt, model string) (*workflow.AgentResult, error) {
	options := map[string]any{"evaluation_mode": openAIEvaluationMode{}}
	if model != "" {
		options["model"] = model
	}
	return p.Execute(ctx, prompt, options, nil, nil)
}

func (p *OpenAICompatibleProvider) Execute(ctx context.Context, prompt string, options map[string]any, stdout, _ io.Writer) (*workflow.AgentResult, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("prompt cannot be empty")
	}

	opts, err := p.parseAndValidateOptions(options)
	if err != nil {
		return nil, err
	}

	_, opts.toolFreeEvaluation = options["evaluation_mode"].(openAIEvaluationMode)

	messages := []chatMessage{
		{Role: "user", Content: prompt},
	}

	// When a system prompt is configured, prepend it.
	if opts.systemPrompt != "" {
		messages = append([]chatMessage{{Role: "system", Content: opts.systemPrompt}}, messages...)
	}

	result := workflow.NewAgentResult("openai_compatible")

	// Resolve MCP proxy config from options if present; nil cfg is safe (buildToolList skips proxy tools).
	cfg, _ := options[workflow.MCPProxyConfigKey].(*workflow.MCPProxyConfig) //nolint:errcheck // comma-ok type assertion; false ok means key absent or wrong type, cfg=nil is the correct fallback

	// Build tool list when MCP proxy is enabled.
	tools, toolChoice, toolErr := p.buildToolList(ctx, cfg)
	if toolErr != nil {
		return nil, toolErr
	}

	loopResult, loopErr := p.runToolCallLoop(ctx, &opts, messages, tools, toolChoice, stdout)
	if loopErr != nil {
		return nil, loopErr
	}

	result.Output = loopResult.output
	result.Usage = loopResult.usage
	result.Model = loopResult.model
	if loopResult.usage.Total != nil {
		result.Tokens = *loopResult.usage.Total
	}
	result.TokensEstimated = loopResult.usage.Estimated
	result.CompletedAt = time.Now()

	if outputFormat, ok := options["output_format"]; ok && outputFormat == "json" {
		parsed, parseErr := p.parseJSONResponse(loopResult.output)
		if parseErr != nil {
			return nil, parseErr
		}
		result.Response = parsed
	}
	return result, nil
}

// toolCallLoopResult holds the outcome of a runToolCallLoop execution.
type toolCallLoopResult struct {
	output       string
	inputTokens  int // merged prompt tokens for the logical call
	outputTokens int // merged completion tokens for the logical call
	usage        workflow.TokenUsage
	model        string
}

// runToolCallLoop executes the multi-turn POST → tool_calls → POST loop until
// finish_reason is "stop" (or equivalent), or the hard cap of maxToolCallIterations
// is reached. It returns the final assistant text output and accumulated token counts.
//
// Both Execute and ExecuteConversation delegate their tool-call handling here so the
// loop semantics are always identical regardless of entry point.
func (p *OpenAICompatibleProvider) runToolCallLoop(
	ctx context.Context,
	opts *parsedOptions,
	messages []chatMessage,
	tools []ToolDefinition,
	toolChoice string,
	stdout io.Writer,
) (toolCallLoopResult, error) {
	res := toolCallLoopResult{model: opts.model}
	var usageParts []workflow.TokenUsage

	// Multi-turn loop: POST → handle tool_calls → POST again, up to maxToolCallIterations.
	for iter := range maxToolCallIterations {
		resp, callErr := p.callChatCompletionsWithTools(ctx, opts, messages, tools, toolChoice)
		if callErr != nil {
			return res, callErr
		}

		if len(resp.Choices) == 0 {
			return res, fmt.Errorf("openai_compatible: API returned no choices")
		}

		choice := resp.Choices[0]
		usageParts = append(usageParts, resp.tokenUsage())
		res.usage = workflow.MergeTokenUsage(usageParts...)
		if resp.Model != "" {
			res.model = resp.Model
		}
		if res.usage.Input != nil {
			res.inputTokens = *res.usage.Input
		}
		if res.usage.Output != nil {
			res.outputTokens = *res.usage.Output
		}

		if choice.FinishReason != "tool_calls" {
			res.output = choice.Message.Content
			p.writeDisplayOutput(stdout, res.output)
			return res, nil
		}

		if opts.toolFreeEvaluation {
			return res, errors.New("openai_compatible: tool calls are disabled")
		}

		if len(choice.Message.ToolCalls) == 0 {
			return res, domerrors.NewUserError(
				domerrors.ErrorCodeUserMCPProxyInfiniteLoopGuard,
				"openai_compatible: finish_reason=tool_calls but no tool_calls in response (infinite loop guard)",
				map[string]any{"iteration": iter},
				nil,
			)
		}

		messages = append(messages, choice.Message)
		for _, tc := range choice.Message.ToolCalls {
			toolResult, callToolErr := p.dispatchToolCall(ctx, tc)
			messages = append(messages, chatMessage{
				Role:       "tool",
				Content:    toolResult,
				ToolCallID: tc.ID,
			})
			if callToolErr != nil {
				_ = callToolErr //nolint:errcheck // tool error is surfaced to the model via the tool result message
			}
		}
	}

	// Hard cap reached — 25 iterations with tool_calls each time.
	return res, domerrors.NewUserError(
		domerrors.ErrorCodeUserMCPProxyInfiniteLoopGuard,
		fmt.Sprintf("openai_compatible: tool-call loop exceeded %d iterations (hard cap)", maxToolCallIterations),
		map[string]any{"iterations": maxToolCallIterations},
		nil,
	)
}

// buildToolList constructs the Tools slice and ToolChoice value for a chat completions request
// based on the active MCPProxyConfig. Returns empty slice and empty choice when proxy is disabled.
func (p *OpenAICompatibleProvider) buildToolList(ctx context.Context, cfg *workflow.MCPProxyConfig) ([]ToolDefinition, string, error) {
	if cfg == nil || !cfg.Enable || p.toolRouter == nil {
		return nil, "", nil
	}

	portTools, err := p.toolRouter.ListTools(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("openai_compatible: list tools: %w", err)
	}

	var tools []ToolDefinition
	for _, t := range portTools {
		// When intercept_builtins=false, only expose plugin-sourced tools (source != "builtin").
		if !cfg.InterceptBuiltins && t.Source == "builtin" {
			continue
		}
		td := ToolDefinition{
			Type: "function",
			Function: toolFunctionSchema{
				Name:        t.Name,
				Description: t.Description,
			},
		}
		if t.InputSchema != nil {
			td.Function.Parameters = t.InputSchema
		}
		tools = append(tools, td)
	}

	if len(tools) == 0 {
		return nil, "", nil
	}
	return tools, "auto", nil
}

// dispatchToolCall invokes the ToolRouter for a single tool call and returns the result content.
// On error, returns an error message string so the model can see the failure.
// Tool names and sources are logged; arguments are not (may contain secrets per NFR-002).
func (p *OpenAICompatibleProvider) dispatchToolCall(ctx context.Context, tc chatToolCall) (string, error) {
	if p.toolRouter == nil {
		return "error: no tool router configured", fmt.Errorf("no tool router")
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return fmt.Sprintf("error: invalid tool arguments for %s", tc.Function.Name), err
	}

	result, err := p.toolRouter.CallTool(ctx, tc.Function.Name, args)
	if err != nil {
		return fmt.Sprintf("error calling tool %s: %s", tc.Function.Name, err.Error()), err
	}

	// Assemble tool result content.
	var parts []string
	for _, c := range result.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	if result.IsError {
		return "error: " + strings.Join(parts, "\n"), nil
	}
	return strings.Join(parts, "\n"), nil
}

// callChatCompletionsWithTools posts a chat completions request with optional tools.
func (p *OpenAICompatibleProvider) callChatCompletionsWithTools(ctx context.Context, opts *parsedOptions, messages []chatMessage, tools []ToolDefinition, toolChoice string) (*chatCompletionsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("openai_compatible: %w", err)
	}

	endpoint := opts.baseURL + "/chat/completions"

	reqBody := chatCompletionsRequest{
		Model:               opts.model,
		Messages:            messages,
		Temperature:         opts.temperature,
		MaxCompletionTokens: opts.maxCompletionTokens,
		TopP:                opts.topP,
		Tools:               tools,
		ToolChoice:          toolChoice,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("openai_compatible: failed to serialize request: %w", err)
	}

	headers := map[string]string{
		"Content-Type": "application/json",
	}
	if opts.apiKey != "" {
		// API key sent as Bearer token; never included in error messages (NFR-002).
		headers["Authorization"] = "Bearer " + opts.apiKey
	}

	httpResp, err := p.httpClient.Post(ctx, endpoint, headers, string(bodyBytes), maxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("openai_compatible: %w", err)
	}

	if err := mapHTTPError(httpResp); err != nil {
		return nil, err
	}

	var resp chatCompletionsResponse
	if err := json.Unmarshal([]byte(httpResp.Body), &resp); err != nil {
		return nil, fmt.Errorf("openai_compatible: failed to parse response: %w", err)
	}

	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("openai_compatible: API returned no choices")
	}

	return &resp, nil
}

func (p *OpenAICompatibleProvider) parseJSONResponse(output string) (map[string]any, error) {
	if strings.TrimSpace(output) == "" {
		return nil, fmt.Errorf("openai_compatible: response is empty, cannot parse as json")
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return nil, fmt.Errorf("openai_compatible: failed to parse response as json: %w", err)
	}

	return parsed, nil
}

func (p *OpenAICompatibleProvider) ExecuteConversation(ctx context.Context, state *workflow.ConversationState, prompt string, options map[string]any, stdout, _ io.Writer) (*workflow.ConversationResult, error) {
	if state == nil {
		return nil, fmt.Errorf("openai_compatible: conversation state cannot be nil")
	}

	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("prompt cannot be empty")
	}

	opts, err := p.parseAndValidateOptions(options)
	if err != nil {
		return nil, err
	}

	// Clone state before modification to preserve caller's original.
	newState := cloneState(state)

	messages := make([]chatMessage, 0, len(newState.Turns)+2)
	if opts.systemPrompt != "" {
		messages = append(messages, chatMessage{
			Role:    "system",
			Content: opts.systemPrompt,
		})
	}
	for _, turn := range newState.Turns {
		messages = append(messages, chatMessage{
			Role:    string(turn.Role),
			Content: turn.Content,
		})
	}
	messages = append(messages, chatMessage{Role: "user", Content: prompt})

	result := workflow.NewConversationResult("openai_compatible")
	result.StartedAt = time.Now()

	// Resolve MCP proxy config from options if present; nil cfg is safe (buildToolList skips proxy tools).
	cfg, _ := options[workflow.MCPProxyConfigKey].(*workflow.MCPProxyConfig) //nolint:errcheck // comma-ok type assertion; false ok means key absent or wrong type, cfg=nil is the correct fallback
	tools, toolChoice, toolErr := p.buildToolList(ctx, cfg)
	if toolErr != nil {
		return nil, toolErr
	}

	// Use the shared tool-call loop so MCP tool_calls are dispatched in conversation
	// mode just as they are in Execute. Without this, MCP is silently inactive when
	// the model returns finish_reason=tool_calls during a conversation turn.
	loopResult, loopErr := p.runToolCallLoop(ctx, &opts, messages, tools, toolChoice, stdout)
	if loopErr != nil {
		return nil, loopErr
	}

	userTurn := workflow.NewTurn(workflow.TurnRoleUser, prompt)
	userTurn.Tokens = loopResult.inputTokens
	if err := newState.AddTurn(userTurn); err != nil {
		return nil, fmt.Errorf("openai_compatible: %w", err)
	}

	assistantTurn := workflow.NewTurn(workflow.TurnRoleAssistant, loopResult.output)
	assistantTurn.Tokens = loopResult.outputTokens
	if err := newState.AddTurn(assistantTurn); err != nil {
		return nil, fmt.Errorf("openai_compatible: %w", err)
	}

	result.Output = loopResult.output
	result.State = newState
	result.Usage = loopResult.usage
	result.Model = loopResult.model
	if loopResult.usage.Input != nil {
		result.TokensInput = *loopResult.usage.Input
	}
	if loopResult.usage.Output != nil {
		result.TokensOutput = *loopResult.usage.Output
	}
	if loopResult.usage.Total != nil {
		result.TokensTotal = *loopResult.usage.Total
	}
	result.TokensEstimated = loopResult.usage.Estimated
	result.CompletedAt = time.Now()

	return result, nil
}

func (p *OpenAICompatibleProvider) writeDisplayOutput(w io.Writer, output string) {
	if w == nil {
		return
	}
	if displayText := extractDisplayTextFromEvents(output, p.translateOpenAICompatibleDisplayEvents); displayText != "" {
		_, _ = io.WriteString(w, displayText) //nolint:gosec,errcheck // best-effort display output to stdout
	}
}

func (p *OpenAICompatibleProvider) parseAndValidateOptions(options map[string]any) (parsedOptions, error) {
	var opts parsedOptions

	baseURL, model, apiKey, err := resolveOpenAICompatibleConfiguration(options)
	if err != nil {
		if _, present := options["base_url"]; !present && strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")) == "" {
			return opts, fmt.Errorf("openai_compatible: base_url is required")
		}
		if _, present := options["model"]; !present && strings.TrimSpace(os.Getenv("OPENAI_MODEL")) == "" {
			return opts, fmt.Errorf("openai_compatible: model is required")
		}
		return opts, fmt.Errorf("openai_compatible: invalid configuration: %w", err)
	}
	opts.baseURL = baseURL
	opts.model = model
	opts.apiKey = apiKey

	if rawSP, ok := options["system_prompt"]; ok {
		opts.systemPrompt = fmt.Sprintf("%v", rawSP)
	}

	temp, err := parseTemperatureOption(options)
	if err != nil {
		return opts, err
	}
	opts.temperature = temp

	maxTok, err := parseMaxCompletionTokensOption(options)
	if err != nil {
		return opts, err
	}
	opts.maxCompletionTokens = maxTok

	topP, err := parseTopPOption(options)
	if err != nil {
		return opts, err
	}
	opts.topP = topP

	return opts, nil
}

func parseTemperatureOption(options map[string]any) (value *float64, err error) {
	raw, ok := options["temperature"]
	if !ok {
		return
	}
	var v float64
	switch t := raw.(type) {
	case float64:
		v = t
	case int:
		v = float64(t)
	default:
		return nil, fmt.Errorf("openai_compatible: temperature must be a number, got %T", raw)
	}
	if v < 0 || v > 2 {
		return nil, fmt.Errorf("openai_compatible: temperature must be between 0 and 2, got %v", v)
	}
	return &v, nil
}

func parseMaxCompletionTokensOption(options map[string]any) (value *int, err error) {
	// Prefer max_completion_tokens, fall back to max_tokens for legacy support.
	raw, ok := options["max_completion_tokens"]
	if !ok {
		raw, ok = options["max_tokens"]
		if !ok {
			return
		}
	}

	switch v := raw.(type) {
	case int:
		if v < 0 {
			return nil, fmt.Errorf("openai_compatible: max_completion_tokens must be non-negative, got %d", v)
		}
		return &v, nil
	case float64:
		iv := int(v)
		if iv < 0 {
			return nil, fmt.Errorf("openai_compatible: max_completion_tokens must be non-negative, got %d", iv)
		}
		return &iv, nil
	}
	return nil, fmt.Errorf("openai_compatible: max_completion_tokens must be a number, got %T", raw)
}

func parseTopPOption(options map[string]any) (value *float64, err error) {
	raw, ok := options["top_p"]
	if !ok {
		return
	}
	var v float64
	switch t := raw.(type) {
	case float64:
		v = t
	case int:
		v = float64(t)
	default:
		return nil, fmt.Errorf("openai_compatible: top_p must be a number, got %T", raw)
	}
	if v < 0 || v > 1 {
		return nil, fmt.Errorf("openai_compatible: top_p must be between 0 and 1, got %v", v)
	}
	return &v, nil
}

func mapHTTPError(resp *httpx.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("openai_compatible: authentication failed (HTTP 401)")
	case resp.StatusCode == http.StatusTooManyRequests:
		if retryAfter := resp.Headers["Retry-After"]; retryAfter != "" {
			return fmt.Errorf("openai_compatible: rate limited, retry after %s (HTTP 429)", retryAfter)
		}
		return fmt.Errorf("openai_compatible: rate limited (HTTP 429)")
	case resp.StatusCode >= 500:
		return fmt.Errorf("openai_compatible: server error (HTTP %d)", resp.StatusCode)
	case resp.StatusCode >= 400 && resp.StatusCode != http.StatusTeapot:
		return fmt.Errorf("openai_compatible: bad request (HTTP %d)", resp.StatusCode)
	default:
		return fmt.Errorf("openai_compatible: unexpected status (HTTP %d)", resp.StatusCode)
	}
}

func (p *OpenAICompatibleProvider) translateOpenAICompatibleDisplayEvents(line []byte) []DisplayEvent {
	type toolCall struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	type deltaOrMessage struct {
		Content   string     `json:"content"`
		ToolCalls []toolCall `json:"tool_calls"`
	}
	var chunk struct {
		Object  string `json:"object"`
		Choices []struct {
			Delta   deltaOrMessage `json:"delta"`
			Message deltaOrMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(line, &chunk); err != nil {
		return nil
	}
	if chunk.Object == "" {
		return nil
	}
	if len(chunk.Choices) == 0 {
		return nil
	}

	// Prefer delta (streaming SSE) over message (complete response).
	source := chunk.Choices[0].Delta
	if source.Content == "" && len(source.ToolCalls) == 0 {
		source = chunk.Choices[0].Message
	}

	var events []DisplayEvent

	if source.Content != "" {
		events = append(events, DisplayEvent{Type: chunk.Object, Kind: EventText, Text: source.Content})
	}

	for _, tc := range source.ToolCalls {
		events = append(events, DisplayEvent{
			Type: chunk.Object,
			Kind: EventToolUse,
			Name: tc.Function.Name,
			Arg:  extractArgPreview(tc.Function.Arguments),
			ID:   tc.ID,
		})
	}

	if len(events) == 0 {
		return nil
	}
	return events
}
