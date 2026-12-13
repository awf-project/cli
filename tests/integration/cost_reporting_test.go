//go:build integration

// Feature: 477
package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/transcript"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	costFixtureConfigEnv = "AWF_COST_FIXTURE_CONFIG"
	costFixtureTimeout   = 15 * time.Second
)

type costFixtureConfig struct {
	Ready       string                  `json:"ready"`
	Release     string                  `json:"release"`
	Invocations string                  `json:"invocations"`
	Runs        []costFixtureInvocation `json:"runs"`
}

type costFixtureInvocation struct {
	Args     []string `json:"args"`
	Lines    []string `json:"lines"`
	ExitCode int      `json:"exit_code"`
}

func init() { //nolint:gochecknoinits // self-hosted executable fixture must intercept before TestMain parses flags
	configPath := os.Getenv(costFixtureConfigEnv)
	if configPath == "" || filepath.Base(os.Args[0]) != "opencode" {
		return
	}
	runCostFixture(configPath, os.Args[1:])
}

func runCostFixture(configPath string, args []string) {
	data, err := os.ReadFile(filepath.Clean(configPath))
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "read fixture configuration")
		os.Exit(70)
	}
	var config costFixtureConfig
	if err := json.Unmarshal(data, &config); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "decode fixture configuration")
		os.Exit(70)
	}
	if err := recordCostFixtureInvocation(config.Invocations, args); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "record fixture invocation")
		os.Exit(70)
	}
	if slices.Equal(args, []string{"auth", "list", "--format", "json"}) {
		_, _ = fmt.Fprintln(os.Stdout, `[{"connections":[{}]}]`)
		os.Exit(0)
	}
	for i := range config.Runs {
		run := &config.Runs[i]
		if !slices.Equal(args, run.Args) {
			continue
		}
		if err := publishFixtureReady(config.Ready); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "publish provider readiness")
			os.Exit(70)
		}
		if err := waitForFixtureRelease(config.Release); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "wait for provider release")
			os.Exit(70)
		}
		for _, line := range run.Lines {
			_, _ = fmt.Fprintln(os.Stdout, line)
		}
		os.Exit(run.ExitCode)
	}
	_, _ = fmt.Fprintln(os.Stderr, "unexpected opencode fixture arguments")
	os.Exit(64)
}

func recordCostFixtureInvocation(dir string, args []string) error {
	file, err := os.CreateTemp(filepath.Clean(dir), "invocation-*.json")
	if err != nil {
		return err
	}
	encodeErr := json.NewEncoder(file).Encode(args)
	return errors.Join(encodeErr, file.Close())
}

func publishFixtureReady(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	temporary := path + fmt.Sprintf(".%d.tmp", os.Getpid())
	if err := os.WriteFile(temporary, []byte("ready\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func waitForFixtureRelease(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), costFixtureTimeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type costSSEEvent struct {
	Kind    string         `json:"kind"`
	RunID   string         `json:"run_id"`
	Status  string         `json:"status"`
	Step    string         `json:"step"`
	Error   string         `json:"error"`
	CostUSD *float64       `json:"cost_usd"`
	Raw     map[string]any `json:"-"`
}

type costSSEResult struct {
	event costSSEEvent
	err   error
}

type costSSEStream struct {
	response *http.Response
	results  <-chan costSSEResult
	events   []costSSEEvent
}

type costEvidence struct {
	state      workflow.StepState
	stateRaw   map[string]any
	transcript transcript.StepPayload
	transRaw   map[string]any
	sse        costSSEEvent
	logs       string
}

type costTestEnvironment struct {
	root          string
	dataHome      string
	workflowDir   string
	auditPath     string
	readyPath     string
	releasePath   string
	invocationDir string
	output        *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestRunReportsAggregatedAgentStepCost(t *testing.T) {
	tests := []struct {
		name string
		cost []string
		want float64
	}{
		{name: "single finish", cost: []string{"0.001"}, want: 0.001},
		{name: "multiple finishes", cost: []string{"0.001", "0.002"}, want: 0.003},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCostTestEnvironment(t)
			prompt := "aggregate-cost-prompt"
			lines := successfulCostLines(tt.cost, "ignored-metadata-canary")
			env.installFixture(t, []costFixtureInvocation{{
				Args:  []string{"run", "--format", "json", "--", prompt},
				Lines: lines,
			}})
			env.writeWorkflow(t, "aggregate-cost", agentWorkflow("aggregate-cost", "priced", prompt, "", "", false))

			evidence := env.runAndCollect(t, "aggregate-cost", "priced", nil)
			assertCostEvidence(t, evidence, &tt.want, "completed", "step.completed")
			env.assertInvocations(t, [][]string{{"run", "--format", "json", "--", prompt}})
			env.assertConfidentiality(t, evidence, []string{prompt, "ignored-metadata-canary"})
		})
	}
}

func TestRunReportsConversationStepCost(t *testing.T) {
	tests := []struct {
		name        string
		workflow    string
		prompt      string
		interactive bool
		want        float64
	}{
		{name: "single tracked turn", workflow: "single-conversation-cost", prompt: "single-conversation-prompt", want: 0.001},
		{name: "two interactive turns", workflow: "interactive-conversation-cost", prompt: "interactive-conversation-prompt", interactive: true, want: 0.002},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCostTestEnvironment(t)
			const reply = "next question"
			runs := []costFixtureInvocation{{
				Args:  []string{"run", "--format", "json", "--", tt.prompt},
				Lines: successfulCostLines([]string{"0.001"}, "conversation-metadata-canary"),
			}}
			mode := ""
			if tt.interactive {
				mode = "conversation"
				runs = append(runs, costFixtureInvocation{
					Args:  []string{"run", "--format", "json", "-s", "ses_fixture", "--", reply},
					Lines: successfulCostLines([]string{"0.001"}, "conversation-metadata-canary"),
				})
			}
			env.installFixture(t, runs)
			env.writeWorkflow(t, tt.workflow, agentWorkflow(tt.workflow, "converse", tt.prompt, mode, "", true))

			responses := []string(nil)
			if tt.interactive {
				responses = []string{reply, ""}
			}
			evidence := env.runAndCollect(t, tt.workflow, "converse", responses)
			assertCostEvidence(t, evidence, &tt.want, "completed", "step.completed")
			wantArgs := [][]string{{"run", "--format", "json", "--", tt.prompt}}
			if tt.interactive {
				wantArgs = append(wantArgs, []string{"run", "--format", "json", "-s", "ses_fixture", "--", reply})
			}
			env.assertInvocations(t, wantArgs)
			env.assertConfidentiality(t, evidence, []string{tt.prompt, reply, "conversation-metadata-canary"})
		})
	}
}

func TestRunReportsOnlyNewContinuedConversationCost(t *testing.T) {
	env := newCostTestEnvironment(t)
	const (
		sourcePrompt    = "source-conversation-prompt"
		continuedPrompt = "continued-conversation-prompt"
	)
	env.installFixture(t, []costFixtureInvocation{
		{
			Args:  []string{"run", "--format", "json", "--", sourcePrompt},
			Lines: successfulCostLines([]string{"0.004"}, "continued-metadata-canary"),
		},
		{
			Args:  []string{"run", "--format", "json", "-s", "ses_fixture", "--", continuedPrompt},
			Lines: successfulCostLines([]string{"0.002"}, "continued-metadata-canary"),
		},
	})
	env.writeWorkflow(t, "continued-conversation-cost", continuedConversationWorkflow(sourcePrompt, continuedPrompt))

	evidence := env.runAndCollect(t, "continued-conversation-cost", "continued", nil)
	want := 0.002
	assertCostEvidence(t, evidence, &want, "completed", "step.completed")
	state := env.readState(t, evidence.sse.RunID)
	source := state.States["source"]
	continued := state.States["continued"]
	require.NotNil(t, source.Conversation)
	require.NotNil(t, continued.Conversation)
	assert.Equal(t, "ses_fixture", source.Conversation.SessionID)
	assert.Equal(t, "ses_fixture", continued.Conversation.SessionID)
	assert.NotEmpty(t, source.Conversation.Turns)
	assert.Greater(t, len(continued.Conversation.Turns), len(source.Conversation.Turns))
	require.NotNil(t, source.CostUSD)
	assert.InDelta(t, 0.004, *source.CostUSD, 1e-9)
	env.assertInvocations(t, [][]string{
		{"run", "--format", "json", "--", sourcePrompt},
		{"run", "--format", "json", "-s", "ses_fixture", "--", continuedPrompt},
	})
	env.assertConfidentiality(t, evidence, []string{sourcePrompt, continuedPrompt, "continued-metadata-canary"})
}

func TestRunReportsCostAnnouncedBeforeAgentFailure(t *testing.T) {
	zero := 0.0
	positive := 0.001
	tests := []struct {
		name     string
		costJSON string
		want     *float64
	}{
		{name: "positive cost", costJSON: "0.001", want: &positive},
		{name: "reported zero", costJSON: "0", want: &zero},
		{name: "missing cost"},
		{name: "malformed cost", costJSON: `"not-a-number"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCostTestEnvironment(t)
			prompt := "failing-agent-prompt"
			env.installFixture(t, []costFixtureInvocation{{
				Args:     []string{"run", "--format", "json", "--", prompt},
				Lines:    failingCostLines(tt.costJSON, "failure-metadata-canary"),
				ExitCode: 17,
			}})
			env.writeWorkflow(t, "failing-agent-cost", agentWorkflow("failing-agent-cost", "priced", prompt, "", "", false))

			evidence := env.runAndCollect(t, "failing-agent-cost", "priced", nil)
			assertCostEvidence(t, evidence, tt.want, "failed", "step.failed")
			const (
				expectedStateError  = "step execution failed"
				expectedPublicError = "opencode execution failed: CLI execution failed for 'opencode': exit status 17"
			)
			assert.Equal(t, expectedStateError, evidence.state.Error)
			assert.Equal(t, expectedPublicError, evidence.transcript.Error)
			assert.Equal(t, expectedPublicError, evidence.sse.Error)
			assert.Equal(t, "failed", evidence.transcript.Status)
			assert.Equal(t, "failed", evidence.sse.Status)
			if tt.want == nil {
				assert.NotContains(t, evidence.logs, "parse cost")
				assert.NotContains(t, evidence.logs, "cost_usd")
			}
			env.assertInvocations(t, [][]string{{"run", "--format", "json", "--", prompt}})
			env.assertConfidentiality(t, evidence, []string{prompt, "failure-metadata-canary"})
		})
	}
}

func newCostTestEnvironment(t *testing.T) *costTestEnvironment {
	t.Helper()
	root := t.TempDir()
	workflowDir := filepath.Join(root, ".awf", "workflows")
	invocationDir := filepath.Join(root, "provider-invocations")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	require.NoError(t, os.MkdirAll(invocationDir, 0o700))

	env := &costTestEnvironment{
		root:          root,
		dataHome:      filepath.Join(root, "xdg-data"),
		workflowDir:   workflowDir,
		auditPath:     filepath.Join(root, "audit", "events.jsonl"),
		readyPath:     filepath.Join(root, "provider-ready"),
		releasePath:   filepath.Join(root, "provider-release"),
		invocationDir: invocationDir,
		output:        &lockedBuffer{},
	}
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", env.dataHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Setenv("AWF_CONFIG_HOME", filepath.Join(root, "awf-config"))
	t.Setenv("AWF_AUDIT_LOG", env.auditPath)
	t.Setenv("AWF_WORKFLOWS_PATH", workflowDir)
	return env
}

func (e *costTestEnvironment) installFixture(t *testing.T, runs []costFixtureInvocation) {
	t.Helper()
	fixtureDir := filepath.Join(e.root, "fixture-bin")
	require.NoError(t, os.MkdirAll(fixtureDir, 0o700))
	executable, err := os.Executable()
	require.NoError(t, err)
	source, err := os.Open(filepath.Clean(executable))
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	temporary := filepath.Join(fixtureDir, "opencode.tmp")
	destination := filepath.Join(fixtureDir, "opencode")
	target, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700) //nolint:gosec // test-owned executable fixture
	require.NoError(t, err)
	_, copyErr := io.Copy(target, source)
	require.NoError(t, errors.Join(copyErr, target.Close()))
	require.NoError(t, os.Rename(temporary, destination))

	config := costFixtureConfig{
		Ready: e.readyPath, Release: e.releasePath, Invocations: e.invocationDir, Runs: runs,
	}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	configPath := filepath.Join(e.root, "provider-config.json")
	require.NoError(t, os.WriteFile(configPath, data, 0o600))
	t.Setenv(costFixtureConfigEnv, configPath)
	t.Setenv("PATH", fixtureDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (e *costTestEnvironment) writeWorkflow(t *testing.T, name, source string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(e.workflowDir, name+".yaml"), []byte(source), 0o600))
}

func (e *costTestEnvironment) runAndCollect(
	t *testing.T,
	workflowName string,
	stepName string,
	responses []string,
) costEvidence {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	baseURL := e.startServer(t, ctx)
	runID := postCostRun(t, ctx, baseURL, workflowName)
	waitForPath(t, ctx, e.readyPath)
	stream := openCostSSE(t, ctx, baseURL, runID)
	t.Cleanup(func() { _ = stream.response.Body.Close() })
	waitForLiveStart(t, ctx, stream)
	publishRelease(t, e.releasePath)

	responseIndex := 0
	var terminalStep costSSEEvent
	for {
		event := nextCostSSE(t, ctx, stream)
		switch {
		case event.Kind == "input.required":
			require.Less(t, responseIndex, len(responses), "unexpected extra conversation prompt")
			postCostResponse(t, ctx, baseURL, runID, responses[responseIndex])
			responseIndex++
		case (event.Kind == "step.completed" || event.Kind == "step.failed") && event.Step == stepName:
			terminalStep = event
		case event.Kind == "workflow.completed" || event.Kind == "workflow.failed":
			require.Equal(t, len(responses), responseIndex, "not all conversation responses were requested")
			require.NotEmpty(t, terminalStep.Kind, "terminal step frame was not observed")
			state, stateRaw := e.readStepState(t, runID, stepName)
			payload, transRaw := e.readTranscriptStep(t, runID, stepName)
			return costEvidence{
				state: state, stateRaw: stateRaw, transcript: payload, transRaw: transRaw,
				sse: terminalStep, logs: e.readLogs(t),
			}
		}
	}
}

func (e *costTestEnvironment) startServer(t *testing.T, ctx context.Context) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	serverCtx, cancel := context.WithCancel(ctx)
	command := cli.NewRootCommand()
	command.SetOut(e.output)
	command.SetErr(e.output)
	command.SetArgs([]string{"serve", "--host", "127.0.0.1", "--port", fmt.Sprint(port)})
	done := make(chan error, 1)
	go func() { done <- command.ExecuteContext(serverCtx) }()
	t.Cleanup(func() {
		http.DefaultClient.CloseIdleConnections()
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("serve command failed: %v", err)
			}
		case <-shutdownCtx.Done():
			t.Error("serve command did not stop")
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTPReady(t, ctx, baseURL+"/openapi.json")
	return baseURL
}

func waitForHTTPReady(t *testing.T, ctx context.Context, route string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, route, http.NoBody)
		require.NoError(t, err)
		resp, requestErr := http.DefaultClient.Do(req)
		if requestErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("serve did not become ready: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func postCostRun(t *testing.T, ctx context.Context, baseURL, name string) string {
	t.Helper()
	route := fmt.Sprintf("%s/api/workflows/local/%s/run", baseURL, name)
	status, body := doCostRequest(t, ctx, http.MethodPost, route, []byte(`{"inputs":{}}`))
	require.Equal(t, http.StatusAccepted, status, "run rejected: %s", body)
	var output struct {
		Body struct {
			ExecutionID string `json:"execution_id"`
			Status      string `json:"status"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &output))
	require.Equal(t, "accepted", output.Body.Status)
	require.NotEmpty(t, output.Body.ExecutionID)
	return output.Body.ExecutionID
}

func postCostResponse(t *testing.T, ctx context.Context, baseURL, runID, value string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"response": map[string]string{"PromptID": "", "Value": value},
	})
	require.NoError(t, err)
	route := fmt.Sprintf("%s/api/executions/%s/respond", baseURL, runID)
	status, body := doCostRequest(t, ctx, http.MethodPost, route, payload)
	require.Equal(t, http.StatusNoContent, status, "respond rejected: %s", body)
}

func doCostRequest(t *testing.T, ctx context.Context, method, route string, payload []byte) (int, []byte) {
	t.Helper()
	var body io.Reader = http.NoBody
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, route, body)
	require.NoError(t, err)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	return resp.StatusCode, data
}

func openCostSSE(t *testing.T, ctx context.Context, baseURL, runID string) *costSSEStream {
	t.Helper()
	route := fmt.Sprintf("%s/api/executions/%s/events", baseURL, runID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, route, http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	results := make(chan costSSEResult, 32)
	go func() {
		defer close(results)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := []byte(strings.TrimPrefix(line, "data: "))
			var event costSSEEvent
			if err := json.Unmarshal(data, &event); err != nil {
				results <- costSSEResult{err: fmt.Errorf("decode SSE event: %w", err)}
				return
			}
			if err := json.Unmarshal(data, &event.Raw); err != nil {
				results <- costSSEResult{err: fmt.Errorf("decode raw SSE event: %w", err)}
				return
			}
			select {
			case results <- costSSEResult{event: event}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
			select {
			case results <- costSSEResult{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return &costSSEStream{response: resp, results: results}
}

func waitForLiveStart(t *testing.T, ctx context.Context, stream *costSSEStream) {
	t.Helper()
	for {
		event := nextCostSSE(t, ctx, stream)
		require.NotContains(t, []string{"step.completed", "step.failed", "workflow.completed", "workflow.failed"}, event.Kind,
			"provider reached a terminal event before release")
		if event.Kind == "run.started" || event.Kind == "step.started" {
			return
		}
	}
}

func nextCostSSE(t *testing.T, ctx context.Context, stream *costSSEStream) costSSEEvent {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("timed out waiting for SSE event: %v", ctx.Err())
	case result, ok := <-stream.results:
		require.True(t, ok, "SSE stream closed before terminal event")
		require.NoError(t, result.err)
		stream.events = append(stream.events, result.event)
		return result.event
	}
	return costSSEEvent{}
}

func publishRelease(t *testing.T, path string) {
	t.Helper()
	temporary := path + ".tmp"
	require.NoError(t, os.WriteFile(temporary, []byte("release\n"), 0o600))
	require.NoError(t, os.Rename(temporary, path))
}

func waitForPath(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s: %v", filepath.Base(path), ctx.Err())
		case <-ticker.C:
		}
	}
}

func (e *costTestEnvironment) readState(t *testing.T, runID string) workflow.ExecutionContext {
	t.Helper()
	path := filepath.Join(e.dataHome, "awf", "states", runID+".json")
	data, err := os.ReadFile(path) //nolint:gosec // test-owned isolated storage and server-issued run ID
	require.NoError(t, err)
	var state workflow.ExecutionContext
	require.NoError(t, json.Unmarshal(data, &state))
	return state
}

func (e *costTestEnvironment) readStepState(t *testing.T, runID, stepName string) (workflow.StepState, map[string]any) {
	t.Helper()
	path := filepath.Join(e.dataHome, "awf", "states", runID+".json")
	data, err := os.ReadFile(path) //nolint:gosec // test-owned isolated storage and server-issued run ID
	require.NoError(t, err)
	var state workflow.ExecutionContext
	require.NoError(t, json.Unmarshal(data, &state))
	step, ok := state.States[stepName]
	require.True(t, ok, "persisted state does not contain step %q", stepName)
	var raw struct {
		States map[string]map[string]any `json:"States"`
	}
	require.NoError(t, json.Unmarshal(data, &raw))
	return step, raw.States[stepName]
}

func (e *costTestEnvironment) readTranscriptStep(
	t *testing.T,
	runID string,
	stepName string,
) (transcript.StepPayload, map[string]any) {
	t.Helper()
	path := filepath.Join(e.dataHome, "awf", "transcripts", runID+".jsonl")
	file, err := os.Open(path) //nolint:gosec // test-owned isolated storage and server-issued run ID
	require.NoError(t, err)
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &event))
		if event.Type != "step.completed" {
			continue
		}
		var payload transcript.StepPayload
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		if payload.Name != stepName {
			continue
		}
		var raw map[string]any
		require.NoError(t, json.Unmarshal(event.Payload, &raw))
		return payload, raw
	}
	require.NoError(t, scanner.Err())
	t.Fatalf("transcript does not contain step.completed for %q", stepName)
	return transcript.StepPayload{}, nil
}

func (e *costTestEnvironment) readLogs(t *testing.T) string {
	t.Helper()
	var audit []byte
	data, err := os.ReadFile(e.auditPath)
	if err == nil {
		audit = data
	} else {
		require.True(t, os.IsNotExist(err), "read audit log: %v", err)
	}
	return e.output.String() + string(audit)
}

func (e *costTestEnvironment) assertInvocations(t *testing.T, wantRuns [][]string) {
	t.Helper()
	entries, err := os.ReadDir(e.invocationDir)
	require.NoError(t, err)
	counts := make(map[string]int)
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(e.invocationDir, entry.Name())) //nolint:gosec // test-owned fixture directory
		require.NoError(t, err)
		var args []string
		require.NoError(t, json.Unmarshal(data, &args))
		if slices.Equal(args, []string{"auth", "list", "--format", "json"}) {
			counts["auth"]++
			continue
		}
		matched := false
		for _, want := range wantRuns {
			if slices.Equal(args, want) {
				counts[strings.Join(want, "\x00")]++
				matched = true
				break
			}
		}
		require.True(t, matched, "unexpected recorded provider arguments: %#v", args)
	}
	assert.Positive(t, counts["auth"], "provider preflight was not observed")
	for _, want := range wantRuns {
		assert.Equal(t, 1, counts[strings.Join(want, "\x00")], "provider arguments %#v", want)
	}
}

func (e *costTestEnvironment) assertConfidentiality(t *testing.T, evidence costEvidence, values []string) {
	t.Helper()
	values = append(values, e.readyPath, e.releasePath, e.invocationDir)
	for _, value := range values {
		if value == "" {
			continue
		}
		assert.NotContains(t, fmt.Sprint(evidence.stateRaw["CostUSD"]), value)
		assert.NotContains(t, fmt.Sprint(evidence.transRaw["cost_usd"]), value)
		assert.NotContains(t, fmt.Sprint(evidence.sse.Raw["cost_usd"]), value)
		assert.NotContains(t, evidence.logs, value, "server diagnostics exposed fixture control or conversation data")
	}
}

func assertCostEvidence(
	t *testing.T,
	evidence costEvidence,
	want *float64,
	wantStatus string,
	wantSSEKind string,
) {
	t.Helper()
	assert.Equal(t, workflow.ExecutionStatus(wantStatus), evidence.state.Status)
	assert.Equal(t, wantStatus, evidence.transcript.Status)
	assert.Equal(t, wantSSEKind, evidence.sse.Kind)
	assert.Equal(t, wantStatus, evidence.sse.Status)
	assertCostValue(t, evidence.state.CostUSD, want)
	assertCostValue(t, evidence.transcript.CostUSD, want)
	assertCostValue(t, evidence.sse.CostUSD, want)
	assertRawCost(t, evidence.stateRaw, "CostUSD", want != nil)
	assertRawCost(t, evidence.transRaw, "cost_usd", want != nil)
	assertRawCost(t, evidence.sse.Raw, "cost_usd", want != nil)
}

func assertCostValue(t *testing.T, got, want *float64) {
	t.Helper()
	if want == nil {
		assert.Nil(t, got)
		return
	}
	require.NotNil(t, got)
	assert.InDelta(t, *want, *got, 1e-9)
}

func assertRawCost(t *testing.T, fields map[string]any, key string, wantPresent bool) {
	t.Helper()
	value, present := fields[key]
	assert.Equal(t, wantPresent, present, "cost presence for %s", key)
	if wantPresent {
		_, numeric := value.(float64)
		assert.True(t, numeric, "%s must be numeric, got %T", key, value)
	}
}

func successfulCostLines(costs []string, metadataCanary string) []string {
	lines := []string{
		`{"type":"step_start","sessionID":"ses_fixture","part":{}}`,
		`{"type":"text","part":{"text":"answer"}}`,
	}
	for _, cost := range costs {
		lines = append(lines, fmt.Sprintf(
			`{"type":"step_finish","sessionID":"ses_fixture","part":{"tokens":{"input":6,"output":4,"total":10},"cost":%s,"ignored_metadata":%q}}`,
			cost, metadataCanary,
		))
	}
	return lines
}

func failingCostLines(costJSON, metadataCanary string) []string {
	costField := ""
	if costJSON != "" {
		costField = `,"cost":` + costJSON
	}
	return []string{
		`{"type":"step_start","sessionID":"ses_fixture","part":{}}`,
		`{"type":"text","part":{"text":"partial answer"}}`,
		fmt.Sprintf(
			`{"type":"step_finish","sessionID":"ses_fixture","part":{"tokens":{"input":6,"output":4,"total":10}%s,"ignored_metadata":%q}}`,
			costField, metadataCanary,
		),
	}
}

func agentWorkflow(name, step, prompt, mode, continueFrom string, tracked bool) string {
	modeLine := ""
	if mode != "" {
		modeLine = "    mode: " + mode + "\n"
	}
	conversationLines := ""
	if tracked {
		conversationLines = "    conversation: {}\n"
	}
	if continueFrom != "" {
		conversationLines = "    conversation:\n      continue_from: " + continueFrom + "\n"
	}
	return fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
  %s:
    type: agent
    provider: opencode
%s    prompt: %q
%s    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
`, name, step, step, modeLine, prompt, conversationLines)
}

func continuedConversationWorkflow(sourcePrompt, continuedPrompt string) string {
	return fmt.Sprintf(`name: continued-conversation-cost
version: "1.0.0"
states:
  initial: source
  source:
    type: agent
    provider: opencode
    prompt: %q
    conversation: {}
    on_success: continued
    on_failure: failed
  continued:
    type: agent
    provider: opencode
    prompt: %q
    conversation:
      continue_from: source
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
`, sourcePrompt, continuedPrompt)
}
