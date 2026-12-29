//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const linearTestURLEnv = "AWF_TEST_LINEAR_URL"

func TestMain(m *testing.M) {
	if os.Getenv("AWF_PLUGIN") == sdk.Handshake.MagicCookieValue {
		fixtureURL := os.Getenv(linearTestURLEnv)
		if fixtureURL == "" {
			return
		}
		sdk.Serve(newLinearPlugin(&linearRewritingDoer{fixtureURL: fixtureURL, base: http.DefaultClient}))
		return
	}
	os.Exit(m.Run())
}

type linearRewritingDoer struct {
	fixtureURL string
	base       *http.Client
}

func (d *linearRewritingDoer) Do(request *http.Request) (*http.Response, error) {
	if request.URL.String() != "https://api.linear.app/graphql" {
		return nil, errors.New("linear test endpoint mismatch")
	}
	target, err := url.Parse(d.fixtureURL)
	if err != nil {
		return nil, errors.New("linear test endpoint mismatch")
	}
	clone := request.Clone(request.Context())
	clone.Header.Set("X-Test-Plugin-Pid", strconv.Itoa(os.Getpid()))
	clone.URL = target
	clone.Host = target.Host
	return d.base.Do(clone) //nolint:gosec // the child rewrites only to the parent-owned httptest server
}

type linearIntegrationRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type linearIntegrationRecorder struct {
	mu       sync.Mutex
	requests []linearIntegrationRequest
	arrived  chan int
	canceled chan struct{}
	failure  bool
	block    bool
}

func newLinearIntegrationServer(t *testing.T, recorder *linearIntegrationRecorder) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer request.Body.Close()
		assert.Equal(t, http.MethodPost, request.Method)
		assert.True(t, request.Header.Get("Authorization") == "integration-api-key-canary", "unexpected Linear authorization header")
		assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, "request read failed", http.StatusBadRequest)
			return
		}
		var payload linearIntegrationRequest
		if json.Unmarshal(body, &payload) != nil {
			http.Error(writer, "request decode failed", http.StatusBadRequest)
			return
		}
		recorder.mu.Lock()
		recorder.requests = append(recorder.requests, payload)
		recorder.mu.Unlock()
		if recorder.arrived != nil {
			pid, parseErr := strconv.Atoi(request.Header.Get("X-Test-Plugin-Pid"))
			assert.NoError(t, parseErr)
			select {
			case recorder.arrived <- pid:
			default:
			}
		}
		if recorder.block {
			<-request.Context().Done()
			if recorder.canceled != nil {
				close(recorder.canceled)
			}
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		if recorder.failure {
			_, _ = io.WriteString(writer, `{"data":{"issue":{"id":"partial-response-canary"}},"errors":[{"message":"provider-diagnostic-canary"}]}`)
			return
		}
		_, _ = io.WriteString(writer, linearIntegrationResponse(payload.Query))
	}))
}

func linearIntegrationResponse(query string) string {
	switch {
	case strings.Contains(query, "searchIssues"):
		return `{"data":{"issues":{"nodes":[{"id":"issue-id","identifier":"ENG-1","title":"Public title","description":"","url":"https://linear.example/ENG-1","state":{"name":"Todo"},"assignee":null}],"pageInfo":{"hasNextPage":false,"endCursor":"cursor"}}}}`
	case strings.Contains(query, "teams("):
		return `{"data":{"teams":{"nodes":[{"id":"team-id","key":"ENG"}]}}}`
	case strings.Contains(query, "workflowStates"):
		return `{"data":{"workflowStates":{"nodes":[{"id":"state-id","name":"Done"}]}}}`
	case strings.Contains(query, "projectCreate"):
		return `{"data":{"projectCreate":{"success":true,"project":{"id":"project-id","name":"Roadmap"}}}}`
	case strings.Contains(query, "commentCreate"):
		return `{"data":{"commentCreate":{"success":true,"comment":{"id":"comment-id"}}}}`
	case strings.Contains(query, "issueCreate"):
		return `{"data":{"issueCreate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.example/ENG-1","state":{"name":"Todo"}}}}}`
	case strings.Contains(query, "issueUpdate"):
		return `{"data":{"issueUpdate":{"success":true,"issue":{"id":"issue-id","identifier":"ENG-1","url":"https://linear.example/ENG-1","state":{"name":"Done"}}}}}`
	default:
		return `{"data":{"issue":{"id":"issue-id","identifier":"ENG-1","title":"Public title","description":"","url":"https://linear.example/ENG-1","state":{"name":"Todo"},"assignee":null,"team":{"id":"team-id","key":"ENG"}}}}`
	}
}

type linearIntegrationFixture struct {
	root, storage, workflows, plugins string
}

func prepareLinearIntegration(t *testing.T, serverURL string, withTracker bool) *linearIntegrationFixture {
	t.Helper()
	root := t.TempDir()
	files, err := os.OpenRoot(root)
	require.NoError(t, err)
	defer files.Close()
	fixture := &linearIntegrationFixture{root: root, storage: filepath.Join(root, "storage"), workflows: filepath.Join(root, "workflows"), plugins: filepath.Join(root, "plugins")}
	for _, path := range []string{fixture.storage, fixture.workflows, fixture.plugins, filepath.Join(root, "data"), filepath.Join(root, "config"), filepath.Join(root, "state")} {
		require.NoError(t, os.MkdirAll(path, 0o700))
	}
	pluginDir := filepath.Join(fixture.plugins, "tracker-linear")
	require.NoError(t, os.MkdirAll(pluginDir, 0o700))
	executable, err := os.Executable()
	require.NoError(t, err)
	copyLinearExecutable(t, executable, filepath.Join(pluginDir, "awf-plugin-tracker-linear"))
	manifest, err := os.ReadFile("plugin.yaml")
	require.NoError(t, err)
	require.NoError(t, files.WriteFile("plugins/tracker-linear/plugin.yaml", manifest, 0o600))
	if withTracker {
		tracker := filepath.Join(fixture.plugins, "tracker")
		require.NoError(t, os.MkdirAll(tracker, 0o700))
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(tracker, "awf-plugin-tracker"), "../tracker")
		output, buildErr := cmd.CombinedOutput()
		require.NoError(t, buildErr, "%s", output)
		data, readErr := os.ReadFile("../tracker/plugin.yaml")
		require.NoError(t, readErr)
		require.NoError(t, files.WriteFile("plugins/tracker/plugin.yaml", data, 0o600))
	}
	stateDir := filepath.Join(fixture.storage, "plugins")
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "plugins.json"), []byte(`{"tracker":{"enabled":true,"config":{"backend":"linear"}},"tracker-linear":{"enabled":true,"config":{"api_key":"integration-api-key-canary","default_team":"ENG"}}}`), 0o600))
	t.Setenv(linearTestURLEnv, serverURL)
	t.Setenv("AWF_WORKFLOWS_PATH", fixture.workflows)
	t.Setenv("AWF_PLUGINS_PATH", fixture.plugins)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AWF_AUDIT_LOG", "off")
	t.Setenv("AWF_CONFIG_PATH", "")
	t.Chdir(root)
	return fixture
}

func copyLinearExecutable(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(filepath.Clean(source)) //nolint:gosec // source is the current test executable
	require.NoError(t, err)
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".linear-test-*")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	require.NoError(t, tmp.Chmod(0o700))
	_, err = io.Copy(tmp, in)
	require.NoError(t, err)
	require.NoError(t, tmp.Close())
	require.NoError(t, os.Rename(tmp.Name(), destination))
}

func (f *linearIntegrationFixture) run(ctx context.Context, t *testing.T, name, workflow string) (string, error) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.workflows, name+".yaml"), []byte(workflow), 0o600))
	command := cli.NewRootCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--storage", f.storage, "--no-color", "run", name})
	err := command.ExecuteContext(ctx)
	return stdout.String() + "\n" + stderr.String(), err
}

func assertLinearIntegrationRedacted(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{"integration-api-key-canary", "markdown-input-canary", "provider-diagnostic-canary", "partial-response-canary", linearEndpoint, os.Getenv(linearTestURLEnv), "query Issue", "variables"} {
		assert.NotContains(t, output, secret)
	}
}

func (f *linearIntegrationFixture) assertResponses(t *testing.T, expected map[string]map[string]any) {
	t.Helper()
	states := store.NewJSONStore(filepath.Join(f.storage, "states"))
	ids, err := states.List(t.Context())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	run, err := states.Load(t.Context(), ids[0])
	require.NoError(t, err)
	for name, want := range expected {
		step, ok := run.GetStepState(name)
		require.True(t, ok, name)
		assert.NotEmpty(t, step.Response["output"])
		delete(step.Response, "output")
		assert.Equal(t, want, step.Response, name)
	}
}

func TestWorkflowLinearAdapterExecutesCommonOperations(t *testing.T) {
	recorder := &linearIntegrationRecorder{}
	server := newLinearIntegrationServer(t, recorder)
	defer server.Close()
	fixture := prepareLinearIntegration(t, server.URL, true)
	output, err := fixture.run(t.Context(), t, "linear-common", linearCommonWorkflow())
	require.NoError(t, err, output)
	recorder.mu.Lock()
	requests := append([]linearIntegrationRequest(nil), recorder.requests...)
	recorder.mu.Unlock()
	issue := map[string]any{"id": "issue-id", "key": "ENG-1", "title": "Public title", "description": "", "url": "https://linear.example/ENG-1", "status": "Todo", "assignee": ""}
	fixture.assertResponses(t, map[string]map[string]any{
		"get": issue, "create": {"id": "issue-id", "key": "ENG-1", "url": "https://linear.example/ENG-1"},
		"update": {"id": "issue-id", "key": "ENG-1"}, "transition": {"id": "issue-id", "key": "ENG-1", "status": "Done"},
		"comment": {"comment_id": "comment-id"}, "search": {"issues": []any{issue}, "total": float64(1)},
	})
	require.GreaterOrEqual(t, len(requests), 9)
	joined := ""
	for _, request := range requests {
		joined += request.Query
	}
	for _, operation := range []string{"issue(id", "issueCreate", "issueUpdate", "workflowStates", "commentCreate", "searchIssues"} {
		assert.Contains(t, joined, operation)
	}
	assertLinearIntegrationRedacted(t, output)
}

func TestWorkflowLinearAdapterExecutesProviderOperations(t *testing.T) {
	recorder := &linearIntegrationRecorder{}
	server := newLinearIntegrationServer(t, recorder)
	defer server.Close()
	fixture := prepareLinearIntegration(t, server.URL, false)
	output, err := fixture.run(t.Context(), t, "linear-provider", linearProviderWorkflow())
	require.NoError(t, err, output)
	recorder.mu.Lock()
	requests := append([]linearIntegrationRequest(nil), recorder.requests...)
	recorder.mu.Unlock()
	fixture.assertResponses(t, map[string]map[string]any{
		"create": {"id": "project-id", "name": "Roadmap"}, "move": {"id": "issue-id", "key": "ENG-1"},
	})
	require.Len(t, requests, 3)
	assert.Equal(t, "ENG", requests[0].Variables["key"])
	createInput := requests[1].Variables["input"].(map[string]any)
	assert.Equal(t, "Roadmap", createInput["name"])
	moveInput := requests[2].Variables["input"].(map[string]any)
	assert.Equal(t, "project-id", moveInput["projectId"])
	assertLinearIntegrationRedacted(t, output)
}

func TestLinearSubprocessTargetsFixedGraphQLEndpoint(t *testing.T) {
	recorder := &linearIntegrationRecorder{}
	server := newLinearIntegrationServer(t, recorder)
	defer server.Close()
	fixture := prepareLinearIntegration(t, server.URL, false)
	output, err := fixture.run(t.Context(), t, "linear-fixed", linearSingleWorkflow("get_issue", "      key: ENG-1"))
	require.NoError(t, err, output)
	recorder.mu.Lock()
	requests := append([]linearIntegrationRequest(nil), recorder.requests...)
	recorder.mu.Unlock()
	require.Len(t, requests, 1)
	assert.Equal(t, "ENG-1", requests[0].Variables["id"])
	assert.Contains(t, requests[0].Query, "query Issue")
	assertLinearIntegrationRedacted(t, output)
}

func TestWorkflowLinearAdapterTranslatesGraphQLFailure(t *testing.T) {
	recorder := &linearIntegrationRecorder{failure: true}
	server := newLinearIntegrationServer(t, recorder)
	defer server.Close()
	fixture := prepareLinearIntegration(t, server.URL, false)
	output, err := fixture.run(t.Context(), t, "linear-failure", linearSingleWorkflow("get_issue", "      key: ENG-1"))
	require.Error(t, err)
	diagnostic := err.Error() + "\n" + output
	assert.Contains(t, diagnostic, "linear operation failed")
	assert.NotContains(t, diagnostic, "linear operation rejected")
	assertLinearIntegrationRedacted(t, diagnostic)
}

func TestWorkflowLinearAdapterPropagatesCancellation(t *testing.T) {
	recorder := &linearIntegrationRecorder{arrived: make(chan int, 1), canceled: make(chan struct{}), block: true}
	server := newLinearIntegrationServer(t, recorder)
	defer server.Close()
	fixture := prepareLinearIntegration(t, server.URL, false)
	wait, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(wait)
	defer cancel()
	defer server.CloseClientConnections()
	done := make(chan struct{})
	var output string
	var runErr error
	go func() {
		defer close(done)
		output, runErr = fixture.run(ctx, t, "linear-cancel", linearSingleWorkflow("get_issue", "      key: ENG-1"))
	}()
	select {
	case pid := <-recorder.arrived:
		require.Positive(t, pid)
		child, err := os.FindProcess(pid)
		require.NoError(t, err)
		defer child.Release()
		require.NoError(t, child.Signal(syscall.Signal(0)))
		cancel()
		require.Eventually(t, func() bool {
			err := child.Signal(syscall.Signal(0))
			return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
		}, 10*time.Second, 20*time.Millisecond, "Linear plugin process did not exit")
	case <-done:
		t.Fatal("workflow ended before the Linear request")
	case <-wait.Done():
		t.Fatal("Linear request did not start")
	}
	for _, signal := range []<-chan struct{}{recorder.canceled, done} {
		select {
		case <-signal:
		case <-wait.Done():
			t.Fatal("Linear request or workflow did not stop after cancellation")
		}
	}
	require.Error(t, runErr)
	assert.Contains(t, runErr.Error()+output, "cancel")
	assertLinearIntegrationRedacted(t, runErr.Error()+output)
}

func linearSingleWorkflow(operation, inputs string) string {
	return fmt.Sprintf("name: linear-test\nversion: \"1.0.0\"\nstates:\n  initial: call\n  call:\n    type: operation\n    operation: tracker-linear.%s\n    inputs:\n%s\n    on_success: done\n  done:\n    type: terminal\n    status: success\n", operation, inputs)
}

func linearCommonWorkflow() string {
	return `name: linear-common
version: "1.0.0"
states:
  initial: get
  get: {type: operation, operation: tracker.get_issue, inputs: {key: ENG-1}, on_success: create}
  create: {type: operation, operation: tracker.create_issue, inputs: {title: "markdown-input-canary"}, on_success: update}
  update: {type: operation, operation: tracker.update_issue, inputs: {key: ENG-1, title: Updated}, on_success: transition}
  transition: {type: operation, operation: tracker.transition, inputs: {key: ENG-1, transition: Done}, on_success: comment}
  comment: {type: operation, operation: tracker.add_comment, inputs: {key: ENG-1, body: "markdown-input-canary"}, on_success: search}
  search: {type: operation, operation: tracker.search, inputs: {query: public}, on_success: done}
  done: {type: terminal, status: success}
`
}

func linearProviderWorkflow() string {
	return `name: linear-provider
version: "1.0.0"
states:
  initial: create
  create: {type: operation, operation: tracker-linear.create_project, inputs: {name: Roadmap}, on_success: move}
  move: {type: operation, operation: tracker-linear.move_to_project, inputs: {key: ENG-1, project_id: project-id}, on_success: done}
  done: {type: terminal, status: success}
`
}
