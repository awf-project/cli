package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These fixtures are the wire formats each real provider expects from its
// backing CLI (or HTTP endpoint), so every declared capability can be exercised
// through the provider implementation without a real binary or API key.
type providerConformanceFixture struct {
	output        string
	jsonOutput    string
	displayOutput string
	sessionID     string
	wantText      string
	wantDisplay   string
	wantTokens    int
	wantCost      float64
	validModel    string
}

func (f providerConformanceFixture) forJSON() string {
	if f.jsonOutput != "" {
		return f.jsonOutput
	}
	return f.output
}

func (f providerConformanceFixture) forDisplay() string {
	if f.displayOutput != "" {
		return f.displayOutput
	}
	return f.output
}

type conformanceProvider = ports.AgentProvider

type providerConformanceCase struct {
	fixture        providerConformanceFixture
	build          func(t *testing.T, output string, h *conformanceHarness) conformanceProvider
	defaultOptions func(server *conformanceOpenAIServer, fixture providerConformanceFixture) map[string]any
}

var providerConformanceCases = map[string]providerConformanceCase{}

func registerProviderConformance(name string, c providerConformanceCase) {
	providerConformanceCases[name] = c
}

func conformanceCaseFor(t *testing.T, spec providerCapabilitySpec) providerConformanceCase {
	t.Helper()
	c, ok := providerConformanceCases[spec.name]
	require.True(t, ok, "provider %q has no conformance case registered; register its builder and wire fixture", spec.name)
	return c
}

func conformanceFixtureFor(t *testing.T, spec providerCapabilitySpec) providerConformanceFixture {
	t.Helper()
	return conformanceCaseFor(t, spec).fixture
}

func sortedProviderCapabilitySpecs() []providerCapabilitySpec {
	names := make([]string, 0, len(providerCapabilitySpecs))
	for name := range providerCapabilitySpecs {
		names = append(names, name)
	}
	sort.Strings(names)
	specs := make([]providerCapabilitySpec, 0, len(names))
	for _, name := range names {
		specs = append(specs, providerCapabilitySpecs[name])
	}
	return specs
}

func providerSupportsOption(spec providerCapabilitySpec, option string) bool {
	return slices.Contains(spec.supportedOptions, option)
}

type conformanceCLICall struct {
	name       string
	args       []string
	workingDir string
	env        map[string]string
	dirEntries []string
}

type conformanceCLIExecutor struct {
	mu     sync.Mutex
	output []byte
	stderr []byte
	runErr error
	calls  []conformanceCLICall
}

func newConformanceCLIExecutor(output string) *conformanceCLIExecutor {
	return &conformanceCLIExecutor{output: []byte(output)}
}

func (e *conformanceCLIExecutor) clearCalls() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = nil
}

func (e *conformanceCLIExecutor) Run(ctx context.Context, name string, stdoutW, stderrW io.Writer, args ...string) ([]byte, []byte, error) {
	return e.RunWithEnv(ctx, name, "", nil, stdoutW, stderrW, args...)
}

func (e *conformanceCLIExecutor) RunWithEnv(_ context.Context, name, workingDir string, env map[string]string, _, _ io.Writer, args ...string) ([]byte, []byte, error) {
	e.mu.Lock()
	call := conformanceCLICall{
		name:       name,
		args:       slices.Clone(args),
		workingDir: workingDir,
		env:        maps.Clone(env),
	}
	if workingDir != "" {
		if entries, err := os.ReadDir(workingDir); err == nil {
			for _, entry := range entries {
				call.dirEntries = append(call.dirEntries, entry.Name())
			}
		}
	}
	e.calls = append(e.calls, call)
	output := slices.Clone(e.output)
	stderr := slices.Clone(e.stderr)
	runErr := e.runErr
	e.mu.Unlock()
	if runErr != nil {
		return nil, nil, runErr
	}
	return output, stderr, nil
}

func (e *conformanceCLIExecutor) Start(context.Context, string, ...string) (ports.CLIProcess, error) {
	return nil, errors.New("conformance executor does not implement Start")
}

func (e *conformanceCLIExecutor) lastCall(t *testing.T) conformanceCLICall {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.NotEmpty(t, e.calls, "expected the provider to invoke the CLI executor")
	return e.calls[len(e.calls)-1]
}

type conformanceOpenAIServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	content  string
	requests []chatCompletionsRequest
}

func newConformanceOpenAIServer(t *testing.T, content string) *conformanceOpenAIServer {
	t.Helper()
	s := &conformanceOpenAIServer{content: content}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.requests = append(s.requests, req)
		reply := s.content
		s.mu.Unlock()

		resp := map[string]any{
			"id":     "chatcmpl-conformance",
			"object": "chat.completion",
			"model":  "conformance-model",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": reply,
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     12,
				"completion_tokens": 8,
				"total_tokens":      20,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *conformanceOpenAIServer) clearRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func (s *conformanceOpenAIServer) lastRequest(t *testing.T) chatCompletionsRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.requests, "expected the provider to call the HTTP API")
	return s.requests[len(s.requests)-1]
}

type conformanceHarness struct {
	spec        providerCapabilitySpec
	conformance providerConformanceCase
	exec        *conformanceCLIExecutor
	cmdExec     *mocks.MockCommandExecutor
	provider    ports.AgentProvider
	openAI      *conformanceOpenAIServer
}

func newConformanceHarness(t *testing.T, spec providerCapabilitySpec, output string) *conformanceHarness {
	t.Helper()
	c := conformanceCaseFor(t, spec)
	h := &conformanceHarness{
		spec:        spec,
		conformance: c,
		exec:        newConformanceCLIExecutor(output),
		cmdExec:     mocks.NewMockCommandExecutor(),
	}
	h.cmdExec.SetCommandResult("", &ports.CommandResult{})
	h.provider = c.build(t, output, h)
	require.NotNil(t, h.provider, "conformance builder for %q returned nil", spec.name)
	return h
}

func (h *conformanceHarness) resetCalls() {
	h.exec.clearCalls()
	if h.openAI != nil {
		h.openAI.clearRequests()
	}
}

func (h *conformanceHarness) options(extra map[string]any) map[string]any {
	opts := maps.Clone(extra)
	if opts == nil {
		opts = map[string]any{}
	}
	if h.conformance.defaultOptions != nil {
		for key, value := range h.conformance.defaultOptions(h.openAI, h.conformance.fixture) {
			if _, ok := opts[key]; !ok {
				opts[key] = value
			}
		}
	}
	return opts
}

func (h *conformanceHarness) execute(t *testing.T, prompt string, options map[string]any, stdout io.Writer) (*workflow.AgentResult, error) {
	t.Helper()
	if stdout == nil {
		stdout = io.Discard
	}
	return h.provider.Execute(context.Background(), prompt, h.options(options), stdout, io.Discard)
}

func (h *conformanceHarness) executeConversation(t *testing.T, state *workflow.ConversationState, prompt string, options map[string]any) (*workflow.ConversationResult, error) {
	t.Helper()
	return h.provider.ExecuteConversation(context.Background(), state, prompt, h.options(options), io.Discard, io.Discard)
}

func suiteMessageContents(messages []chatMessage) string {
	var builder strings.Builder
	for _, message := range messages {
		builder.WriteString(message.Role)
		builder.WriteString(": ")
		builder.WriteString(message.Content)
		builder.WriteString("\n")
	}
	return builder.String()
}

func TestProviderConformance_Execute(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		t.Run(spec.name, func(t *testing.T) {
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.output)

			result, err := h.execute(t, "conformance prompt", nil, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, spec.name, result.Provider)
			assert.Equal(t, fixture.wantText, result.Output)
			if spec.tokenUsage {
				assert.Equal(t, fixture.wantTokens, result.Tokens)
				assert.False(t, result.TokensEstimated)
			}
			if spec.costReporting {
				require.NotNil(t, result.CostUSD)
				assert.InDelta(t, fixture.wantCost, *result.CostUSD, 0.0001)
			}
			if spec.cliHooks {
				call := h.exec.lastCall(t)
				assert.Equal(t, spec.binary, call.name)
				assert.Contains(t, strings.Join(call.args, "\n"), "conformance prompt")
			} else {
				request := h.openAI.lastRequest(t)
				assert.Contains(t, suiteMessageContents(request.Messages), "conformance prompt")
			}
		})
	}
}

func TestProviderConformance_Conversation(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		t.Run(spec.name, func(t *testing.T) {
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.output)

			result, err := h.executeConversation(t, workflow.NewConversationState(""), "conformance prompt", nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			if spec.sessionResume {
				assert.Equal(t, fixture.sessionID, result.State.SessionID)
			}
			if spec.cliHooks {
				call := h.exec.lastCall(t)
				assert.Contains(t, strings.Join(call.args, "\n"), "conformance prompt")
			} else {
				request := h.openAI.lastRequest(t)
				assert.Contains(t, suiteMessageContents(request.Messages), "conformance prompt")
			}
			if !spec.sessionResume {
				return
			}

			h.resetCalls()
			resumed := &workflow.ConversationState{SessionID: "resume-session"}
			_, err = h.executeConversation(t, resumed, "resume prompt", nil)
			require.NoError(t, err)
			assert.Contains(t, strings.Join(h.exec.lastCall(t).args, "\n"), "resume-session")
		})
	}
}

func TestProviderConformance_OutputFormatJSON(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		if !providerSupportsOption(spec, "output_format") {
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.forJSON())

			result, err := h.execute(t, "conformance prompt", map[string]any{"output_format": "json"}, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.Response)
			assert.IsType(t, map[string]any{}, result.Response)
		})
	}
}

func TestProviderConformance_DisplayEvents(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		if !spec.displayEvents {
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.forDisplay())

			if spec.cliHooks {
				result, err := h.execute(t, "conformance prompt", nil, nil)
				require.NoError(t, err)
				assert.Equal(t, fixture.wantDisplay, result.DisplayOutput)
				return
			}

			var stdout bytes.Buffer
			_, err := h.execute(t, "conformance prompt", nil, &stdout)
			require.NoError(t, err)
			assert.Equal(t, fixture.wantDisplay, stdout.String())
		})
	}
}

func TestProviderConformance_MCPProxy(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		t.Run(spec.name, func(t *testing.T) {
			t.Setenv("VIBE_HOME", t.TempDir())
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.output)

			_, err := h.execute(t, "conformance prompt", nil, nil)
			require.NoError(t, err)
			baselineArgs := []string(nil)
			baselineTools := 0
			if spec.cliHooks {
				baselineArgs = h.exec.lastCall(t).args
			} else {
				baselineTools = len(h.openAI.lastRequest(t).Tools)
			}

			cfg := &workflow.MCPProxyConfig{Enable: true, InterceptBuiltins: true}
			options := map[string]any{
				workflow.MCPProxyConfigKey:     cfg,
				workflow.MCPProxyConfigPathKey: filepath.Join(t.TempDir(), "mcp-config.json"),
			}

			if spec.mcpProxy == mcpProxyNone {
				h.resetCalls()
				_, err = h.execute(t, "conformance prompt", options, nil)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "mcp_proxy is not supported")
				if spec.cliHooks {
					assert.Empty(t, h.exec.calls)
				}
				return
			}

			h.resetCalls()
			if spec.mcpProxy == mcpProxyHTTPNative {
				router := &stubToolRouter{
					tools: []ports.ToolDefinition{
						{Name: "conformance_tool", Description: "tool", Source: "builtin"},
					},
				}
				provider := h.provider.(*OpenAICompatibleProvider)
				provider.SetToolRouter(router)

				_, err = h.execute(t, "conformance prompt", options, nil)
				require.NoError(t, err)
				assert.Empty(t, baselineTools)
				request := h.openAI.lastRequest(t)
				require.NotEmpty(t, request.Tools)
				assert.Equal(t, "auto", request.ToolChoice)
				return
			}

			workDir := t.TempDir()
			options[workflow.WorkingDirKey] = workDir
			_, err = h.execute(t, "conformance prompt", options, nil)
			require.NoError(t, err)
			call := h.exec.lastCall(t)
			if spec.mcpProxy == mcpProxyWorkspaceConfig {
				assert.Contains(t, call.dirEntries, "opencode.json")
				_, statErr := os.Stat(filepath.Join(workDir, "opencode.json"))
				assert.True(t, os.IsNotExist(statErr), "workspace MCP config must be cleaned up after Execute")
				return
			}
			assert.NotEqual(t, baselineArgs, call.args, "enabled MCP proxy must change the CLI invocation")
		})
	}
}

func TestProviderConformance_WorkingDirectory(t *testing.T) {
	for _, spec := range sortedProviderCapabilitySpecs() {
		if !spec.cliHooks {
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			fixture := conformanceFixtureFor(t, spec)
			h := newConformanceHarness(t, spec, fixture.output)
			workDir := t.TempDir()

			_, err := h.execute(t, "conformance prompt", map[string]any{workflow.WorkingDirKey: workDir}, nil)

			require.NoError(t, err)
			assert.Equal(t, workDir, h.exec.lastCall(t).workingDir)
		})
	}
}

func TestProviderConformance_CrossProviderOptions(t *testing.T) {
	options := []string{"model", "system_prompt", "dangerously_skip_permissions", "output_format"}
	for _, spec := range sortedProviderCapabilitySpecs() {
		for _, option := range options {
			if !providerSupportsOption(spec, option) {
				continue
			}
			t.Run(spec.name+"/"+option, func(t *testing.T) {
				fixture := conformanceFixtureFor(t, spec)
				switch option {
				case "model":
					h := newConformanceHarness(t, spec, fixture.output)
					_, err := h.execute(t, "conformance prompt", map[string]any{"model": fixture.validModel}, nil)
					require.NoError(t, err)
					if spec.cliHooks {
						assert.Contains(t, strings.Join(h.exec.lastCall(t).args, "\n"), fixture.validModel)
					} else {
						assert.Equal(t, fixture.validModel, h.openAI.lastRequest(t).Model)
					}
				case "system_prompt":
					h := newConformanceHarness(t, spec, fixture.output)
					_, err := h.executeConversation(t, workflow.NewConversationState(""), "conformance prompt", map[string]any{"system_prompt": "conformance system prompt"})
					require.NoError(t, err)
					if spec.cliHooks {
						assert.Contains(t, strings.Join(h.exec.lastCall(t).args, "\n"), "conformance system prompt")
					} else {
						request := h.openAI.lastRequest(t)
						assert.Contains(t, suiteMessageContents(request.Messages), "system: conformance system prompt")
					}
				case "dangerously_skip_permissions":
					h := newConformanceHarness(t, spec, fixture.output)
					_, err := h.execute(t, "conformance prompt", nil, nil)
					require.NoError(t, err)
					baselineArgs := h.exec.lastCall(t).args
					h.resetCalls()
					_, err = h.execute(t, "conformance prompt", map[string]any{"dangerously_skip_permissions": true}, nil)
					require.NoError(t, err)
					assert.NotEqual(t, baselineArgs, h.exec.lastCall(t).args,
						"declared dangerously_skip_permissions must change the CLI invocation")
				case "output_format":
					h := newConformanceHarness(t, spec, fixture.forJSON())
					result, err := h.execute(t, "conformance prompt", map[string]any{"output_format": "json"}, nil)
					require.NoError(t, err)
					require.NotNil(t, result.Response)
					assert.IsType(t, map[string]any{}, result.Response)
				}
			})
		}
	}
}

func TestProviderConformance_CasesMatchCapabilitySpecs(t *testing.T) {
	for name := range providerConformanceCases {
		_, ok := providerCapabilitySpecs[name]
		assert.True(t, ok, "conformance case %q has no capability spec", name)
	}
	for name := range providerCapabilitySpecs {
		_, ok := providerConformanceCases[name]
		assert.True(t, ok, "capability spec %q has no conformance case", name)
	}
}
