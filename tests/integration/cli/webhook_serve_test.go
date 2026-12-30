//go:build integration

// Feature: 38
package cli_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // GitHub legacy delivery fixture
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	handlerName     = "github-webhook-handler"
	operatorName    = "register-github-webhook"
	handlerPath     = "/api/workflows/local/" + handlerName + "/run"
	hookRecordEnv   = "AWF_TEST_HOOK_RECORD"
	tokenEnv        = "AWF_WEBHOOK_GITHUB_TOKEN" //nolint:gosec // Environment variable name only.
	operatorToken   = "private-operator-token"
	storedKey       = "private-stored-key"
	overrideKey     = "fixture-key"
	storedBase      = "https://stored.example.com/relay"
	explicitBase    = "https://operator.example.com/relay"
	providerMarker  = "private-provider-response"
	transportMarker = "private-transport-error"
	hookRepo        = "example/widget"
)

type hookProject struct {
	root, repo string
	output     synchronizedBuffer
	states     *store.JSONStore
	private    []string
}

func (p *hookProject) check(t *testing.T, data string) {
	t.Helper()
	for _, marker := range p.private {
		if strings.Contains(data, marker) {
			t.Error("webhook diagnostics exposed private data")
			return
		}
	}
}

func newHookProject(t *testing.T, operator bool) *hookProject {
	t.Helper()
	repo, err := findRepoRoot()
	require.NoError(t, err)
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0o700))
	storage := filepath.Join(root, "data", "awf")
	p := &hookProject{
		root: root, repo: repo, states: store.NewJSONStore(filepath.Join(storage, "states")),
		private: []string{storedKey, overrideKey, operatorToken, providerMarker, transportMarker, "private-header", "private-body", "X-Hub-Signature", "X-GitHub-Event", "a%2Bb", "two words"},
	}
	pluginDir := filepath.Join(root, ".awf", "plugins", "webhook")
	for _, dir := range []string{pluginDir, filepath.Join(root, ".awf", "workflows"), filepath.Join(storage, "plugins")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	binary := filepath.Join(pluginDir, "awf-plugin-webhook")
	if operator {
		exe, exeErr := os.Executable()
		require.NoError(t, exeErr)
		copyFile(t, exe, binary+".tmp", 0o700)
	} else {
		build := exec.CommandContext(t.Context(), "go", "build", "-o", binary+".tmp", "./plugins/webhook/cmd")
		build.Dir = repo
		require.NoError(t, build.Run())
	}
	require.NoError(t, os.Rename(binary+".tmp", binary))
	copyFile(t, filepath.Join(repo, "plugins/webhook/plugin.yaml"), filepath.Join(pluginDir, "plugin.yaml"), 0o600)
	t.Chdir(root)
	for _, key := range []string{tokenEnv, "AWF_BASE_URL", "GH_TOKEN", "GITHUB_TOKEN", "AWF_STORAGE", "AWF_CONFIG_PATH", "AWF_PLUGINS_PATH", "AWF_WORKFLOWS_PATH", hookRecordEnv, "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AWF_AUDIT_LOG", filepath.Join(root, "audit.jsonl"))
	t.Setenv("GITHUB_WEBHOOK_SECRET", overrideKey)
	config := fmt.Sprintf(`{"webhook":{"enabled":true,"config":{"secret":%q,"awf_base_url":%q}}}`, storedKey, storedBase)
	require.NoError(t, os.WriteFile(filepath.Join(storage, "plugins", "plugins.json"), []byte(config), 0o600))
	require.NoError(t, os.WriteFile(".awf/config.yaml", []byte("{}\n"), 0o600))

	capture, err := os.OpenFile("host.log", os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	stdout, stderr, previous := os.Stdout, os.Stderr, chiMiddleware.DefaultLogger
	os.Stdout, os.Stderr = capture, capture
	chiMiddleware.DefaultLogger = chiMiddleware.RequestLogger(&chiMiddleware.DefaultLogFormatter{Logger: log.New(&p.output, "", 0), NoColor: true})
	t.Cleanup(func() {
		os.Stdout, os.Stderr, chiMiddleware.DefaultLogger = stdout, stderr, previous
		require.NoError(t, capture.Close())
		p.check(t, p.output.String())
		diagnostics, readErr := readSignalDiagnosticArtifacts(root)
		require.NoError(t, readErr)
		p.check(t, diagnostics)
	})
	return p
}

type hookDocument map[string]any

func (d hookDocument) step(t *testing.T, name string) map[string]any {
	t.Helper()
	states, ok := d["states"].(map[string]any)
	require.True(t, ok)
	step, ok := states[name].(map[string]any)
	require.Truef(t, ok, "missing workflow step %s", name)
	return step
}

func (d hookDocument) operation(t *testing.T, name, operation string) map[string]any {
	t.Helper()
	step := d.step(t, name)
	require.Equal(t, "operation", step["type"])
	require.Equal(t, "webhook."+operation, step["operation"])
	failure, ok := step["on_failure"].(string)
	require.True(t, ok)
	require.Equal(t, "failure", d.step(t, failure)["status"])
	inputs, ok := step["inputs"].(map[string]any)
	require.True(t, ok)
	return inputs
}

func (p *hookProject) install(t *testing.T, name, variant string) hookDocument {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(p.repo, "tests/fixtures/workflows", name+".yaml"))
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, yaml.Unmarshal(data, &document))
	d := hookDocument(document)
	require.Equal(t, name, d["name"])
	require.Equal(t, "1.0.0", d["version"])
	fields := []string{"repository"}
	if name == handlerName {
		fields = []string{"payload", "signature", "event"}
	}
	var inputs []struct {
		Name, Type string
		Required   bool
	}
	raw, err := yaml.Marshal(d["inputs"])
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &inputs))
	names := make([]string, 0, len(inputs))
	for _, field := range inputs {
		require.Equal(t, "string", field.Type)
		require.True(t, field.Required)
		names = append(names, field.Name)
	}
	require.ElementsMatch(t, fields, names)
	if variant != "" {
		d["name"] = variant
		switch variant {
		case storedHandler:
			delete(d.operation(t, "verify", "verify"), "secret")
		case formHandler:
			verify := d.operation(t, "verify", "verify")
			verify["algorithm"], verify["prefix"] = "sha1", "sha1="
			d.operation(t, "parse", "parse")["content_type"] = formType
		case storedOperator:
			delete(d.operation(t, "build_url", "build_awf_url"), "base_url")
		default:
			t.Fatal("unknown webhook variant")
		}
		data, err = yaml.Marshal(d)
		require.NoError(t, err)
		name = variant
	}
	require.NoError(t, os.WriteFile(filepath.Join(".awf", "workflows", name+".yaml"), data, 0o600)) //nolint:gosec // Only test constants select names under the isolated project.
	return d
}

func (p *hookProject) load(t *testing.T, id, name, status string) *workflow.ExecutionContext {
	t.Helper()
	state, err := p.states.Load(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, id, state.WorkflowID)
	require.Equal(t, name, state.WorkflowName)
	require.Equal(t, status, string(state.Status))
	events, err := readSignalAuditEvents(filepath.Join(p.root, "audit.jsonl"))
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(events, func(e workflow.AuditEvent) bool { return e.ExecutionID == id || e.WorkflowID == id }), "no audit events for execution")
	for key := range state.States {
		step := state.States[key]
		p.check(t, step.Stderr+step.Error)
		if step.Status == workflow.StatusFailed {
			p.check(t, step.Output)
			encoded, encodeErr := json.Marshal(step.Response)
			require.NoError(t, encodeErr)
			p.check(t, string(encoded))
		}
	}
	return state
}

const (
	storedHandler  = "stored-github-handler"
	formHandler    = "form-github-handler"
	formType       = "application/x-www-form-urlencoded"
	storedOperator = "stored-github-registration"
	hookLimit      = 1 << 20
)

type hookInputs struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
	Event     string `json:"event"`
}

func signHook(body, key string, legacy bool) string {
	newHash := sha256.New
	prefix := "sha256="
	if legacy {
		newHash = sha1.New
		prefix = "sha1="
	}
	mac := hmac.New(newHash, []byte(key))
	mac.Write([]byte(body))
	return prefix + hex.EncodeToString(mac.Sum(nil))
}

func hookPath(path, prefix string) string {
	if strings.HasPrefix(path, prefix+"/") {
		return strings.TrimPrefix(path, prefix)
	}
	return path
}

func forwardHook(t *testing.T, body string, headers http.Header, signatureHeader string, send func([]byte)) string {
	t.Helper()
	if len(body) > hookLimit {
		return "payload"
	}
	data, err := json.Marshal(struct {
		Inputs hookInputs `json:"inputs"`
	}{hookInputs{body, headers.Get(signatureHeader), headers.Get("X-GitHub-Event")}})
	require.NoError(t, err)
	if len(data) > hookLimit {
		return "envelope"
	}
	send(data)
	return ""
}

func checkRelay(t *testing.T) {
	require.Equal(t, handlerPath, hookPath("/relay"+handlerPath, "/relay"))
	require.Equal(t, "/relay"+handlerPath, hookPath("/relay"+handlerPath, ""))
	require.Equal(t, "/relayx"+handlerPath, hookPath("/relayx"+handlerPath, "/relay"))
	require.Equal(t, "/relay"+handlerPath, hookPath("/relay/relay"+handlerPath, "/relay"))
	headers := http.Header{}
	headers.Set("X-GitHub-Event", "issues")
	headers.Set("X-Hub-Signature-256", signHook("", overrideKey, false))
	overhead := 0
	require.Empty(t, forwardHook(t, "", headers, "X-Hub-Signature-256", func(data []byte) { overhead = len(data) }))
	fit := strings.Repeat("x", hookLimit-overhead)
	for _, tc := range []struct{ body, reason string }{
		{fit, ""}, {fit + "x", "envelope"}, {strings.Repeat("\"", hookLimit/2), "envelope"}, {strings.Repeat("x", hookLimit+1), "payload"},
	} {
		calls := 0
		reason := forwardHook(t, tc.body, headers, "X-Hub-Signature-256", func(data []byte) { calls++; require.Len(t, data, hookLimit) })
		require.Equal(t, tc.reason, reason)
		if reason == "" {
			require.Equal(t, 1, calls)
		} else {
			require.Zero(t, calls)
		}
	}
}

func checkHandler(t *testing.T, d hookDocument, name string) {
	t.Helper()
	states, ok := d["states"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "verify", states["initial"], "verification must be the initial operation")
	algorithm, media := "sha256", "application/json"
	if name == formHandler {
		algorithm, media = "sha1", formType
	}
	verify := map[string]any{"payload": "{{.inputs.payload}}", "signature": "{{.inputs.signature}}", "algorithm": algorithm, "prefix": algorithm + "="}
	if name != storedHandler {
		verify["secret"] = "{{.env.GITHUB_WEBHOOK_SECRET}}"
	}
	require.True(t, reflect.DeepEqual(verify, d.operation(t, "verify", "verify")), "unexpected verification inputs")
	require.Equal(t, map[string]any{"payload": "{{.inputs.payload}}", "content_type": media}, d.operation(t, "parse", "parse"))
	require.Equal(t, "parse", d.destination(t, "verify", `^\s*states\.verify\.Response\.valid\s*==\s*true\s*$`))
	require.Equal(t, "event_type", d.step(t, "parse")["on_success"])
	require.Equal(t, map[string]any{"provider": "github", "headers": map[string]any{"X-GitHub-Event": "{{.inputs.event}}"}}, d.operation(t, "event_type", "event_type"))
}

func (d hookDocument) destination(t *testing.T, step, condition string) string {
	t.Helper()
	transitions, ok := d.step(t, step)["transitions"].([]any)
	require.True(t, ok)
	match := regexp.MustCompile(condition)
	var target string
	for _, raw := range transitions {
		transition, valid := raw.(map[string]any)
		require.True(t, valid)
		when, _ := transition["when"].(string)
		if match.MatchString(when) {
			target, _ = transition["goto"].(string)
			break
		}
	}
	require.NotEmptyf(t, target, "missing required transition from %s", step)
	return target
}

func (p *hookProject) checkEvents(t *testing.T, base, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/executions/"+id+"/events", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	stream, err := io.ReadAll(io.LimitReader(resp.Body, hookLimit+1))
	require.NoError(t, err)
	require.True(t, len(stream) <= hookLimit && bytes.Contains(stream, []byte("data:")))
	p.check(t, string(stream))
}

func (p *hookProject) post(t *testing.T, url string, data []byte) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, hookLimit+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(reply), hookLimit)
	p.check(t, string(reply))
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	var result struct {
		Body struct {
			Status string
			ID     string `json:"execution_id"`
		}
	}
	require.NoError(t, json.Unmarshal(reply, &result))
	require.True(t, result.Body.Status == "accepted" && result.Body.ID != "")
	return result.Body.ID
}

func (p *hookProject) installHandlers(t *testing.T) map[string]hookDocument {
	t.Helper()
	docs := map[string]hookDocument{}
	for _, name := range []string{handlerName, storedHandler, formHandler} {
		variant := name
		if name == handlerName {
			variant = ""
		}
		docs[name] = p.install(t, handlerName, variant)
		checkHandler(t, docs[name], name)
	}
	return docs
}

func TestServeRoutesSignedGitHubDeliveries(t *testing.T) {
	t.Run("relay boundaries", checkRelay)
	p := newHookProject(t, false)
	docs := p.installHandlers(t)
	_, present := os.LookupEnv(tokenEnv)
	require.False(t, present)
	base := startServeWithOutput(t, &p.output)
	const opened = "{\"action\":\"opened\"}\n"
	const conflict = `{"action":"edited","event":"pull_request","event_type":"pull_request","note":"private-body 日本語 \"$();&|<>\""}` + "\n"
	const form = "label=a%2Bb&label=two+words&empty="
	require.True(t, signHook(opened, overrideKey, false) == "sha256=0e73c90f7e08878422a06cb54e8ebce01af80f952ea55a1fa5caebf5344b7fdf")
	routes := map[string]string{}
	cases := []struct {
		name, handler, event, body, key, failure string
		tamper                                   bool
	}{
		{"pull request", handlerName, "pull_request", opened, overrideKey, "", false},
		{"header wins", handlerName, "issues", conflict, overrideKey, "", false},
		{"ignored", handlerName, "push", conflict, overrideKey, "", false},
		{"tampered", handlerName, "issues", conflict, overrideKey, "verify", true},
		{"malformed", handlerName, "issues", `{"private-body":`, overrideKey, "parse", false},
		{"stored secret", storedHandler, "issues", conflict, storedKey, "", false},
		{"override rejected", storedHandler, "issues", conflict, overrideKey, "verify", false},
		{"legacy form", formHandler, "issues", form, overrideKey, "", false},
		{"tampered form", formHandler, "issues", form, overrideKey, "verify", true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			legacy := tc.handler == formHandler
			algorithm, signatureHeader := "sha256", "X-Hub-Signature-256"
			if legacy {
				algorithm, signatureHeader = "sha1", "X-Hub-Signature"
			}
			signature := signHook(tc.body, tc.key, legacy)
			body := tc.body
			if tc.tamper {
				body = "X" + body[1:]
			}
			escaped, err := json.Marshal(body)
			require.NoError(t, err)
			p.private = append(p.private, body, signature, string(escaped[1:len(escaped)-1]))
			headers := http.Header{}
			headers.Set(signatureHeader, signature)
			headers.Set("X-GitHub-Event", tc.event)
			headers.Set("X-GitHub-Delivery", "private-header")
			path := "/api/workflows/local/" + tc.handler + "/run"
			if tc.failure == "" {
				path = hookPath("/relay"+path, "/relay")
			}
			var id string
			require.Empty(t, forwardHook(t, body, headers, signatureHeader, func(data []byte) { id = p.post(t, base+path, data) }))
			status := "completed"
			if tc.failure != "" {
				status = "failed"
			}
			require.Equal(t, status, waitForTerminalStatus(t, base, id))
			p.checkEvents(t, base, id)
			state := p.load(t, id, tc.handler, status)
			require.True(t, reflect.DeepEqual(state.Inputs, map[string]any{"payload": body, "signature": signature, "event": tc.event}))
			verify := state.States["verify"]
			require.Equal(t, workflow.StatusCompleted, verify.Status)
			require.True(t, verify.Response["valid"] == (tc.failure != "verify") && verify.Response["algorithm"] == algorithm)
			parse, parsed := state.States["parse"]
			event, routed := state.States["event_type"]
			require.Equal(t, tc.failure != "verify", parsed)
			require.Equal(t, tc.failure == "", routed)
			if !parsed {
				return
			}
			require.False(t, parse.StartedAt.Before(verify.CompletedAt))
			if tc.failure == "parse" {
				require.Equal(t, workflow.StatusFailed, parse.Status)
				return
			}
			require.Equal(t, workflow.StatusCompleted, parse.Status)
			require.Equal(t, workflow.StatusCompleted, event.Status)
			require.False(t, event.StartedAt.Before(parse.CompletedAt))
			require.True(t, event.Response["event_type"] == tc.event)
			_, delivery := event.Response["delivery_id"]
			require.False(t, delivery)
			var expected any
			if legacy {
				require.True(t, parse.Response["content_type"] == formType)
				expected = map[string]any{"label": []any{"a+b", "two words"}, "empty": []any{""}}
			} else {
				require.True(t, parse.Response["content_type"] == "application/json")
				require.NoError(t, json.Unmarshal([]byte(body), &expected))
			}
			require.True(t, reflect.DeepEqual(expected, parse.Response["body"]), "unexpected parsed body")
			require.True(t, len(state.States) == 3, "unexpected operations in delivery state")
			terminal := state.CurrentStep
			if tc.event != "push" {
				target := docs[tc.handler].destination(t, "event_type", `^\s*states\.event_type\.Response\.event_type\s*==\s*['"]`+tc.event+`['"]\s*$`)
				require.Equal(t, target, terminal)
			}
			require.Equal(t, "success", docs[tc.handler].step(t, terminal)["status"])
			if previous, ok := routes[tc.event]; ok {
				require.Equal(t, previous, terminal)
			}
			routes[tc.event] = terminal
		})
	}
	require.Len(t, routes, 3)
	require.NotEqual(t, routes["issues"], routes["pull_request"])
	require.NotEqual(t, routes["push"], routes["issues"])
	require.NotEqual(t, routes["push"], routes["pull_request"])
}

type (
	hookRecorder struct{ path string }
	hookRecord   struct {
		POST, Repository, Events, Secret, Auth bool
		URL                                    string
	}
)

func (r hookRecorder) Do(req *http.Request) (*http.Response, error) {
	f, err := os.OpenFile(filepath.Clean(r.path), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer req.Body.Close()
	var payload struct {
		Config struct{ URL, Secret string }
		Events []string
	}
	if decodeErr := json.NewDecoder(req.Body).Decode(&payload); decodeErr != nil {
		return nil, errors.Join(decodeErr, f.Close())
	}
	slices.Sort(payload.Events)
	record := hookRecord{
		POST:       req.Method == http.MethodPost,
		Repository: req.URL.String() == "https://api.github.com/repos/"+hookRepo+"/hooks",
		Events:     slices.Equal(payload.Events, []string{"issues", "pull_request"}),
		Secret:     payload.Config.Secret == overrideKey,
		Auth:       req.Header.Get("Authorization") == "Bearer "+operatorToken,
	}
	switch payload.Config.URL {
	case storedBase + handlerPath, explicitBase + handlerPath:
		record.URL = payload.Config.URL
	}

	if writeErr := errors.Join(json.NewEncoder(f).Encode(record), f.Close()); writeErr != nil {
		return nil, writeErr
	}
	code := http.StatusCreated
	body := fmt.Sprintf(`{"id":9007199254740993,"config":{"url":%q}}`, record.URL)
	switch os.Getenv("AWF_TEST_HOOK_FAILURE") {
	case "transport":
		return nil, errors.New(transportMarker)
	case "provider":
		code, body = http.StatusForbidden, providerMarker
	}
	return &http.Response{StatusCode: code, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestWorkflowRegistersGitHubWebhook(t *testing.T) {
	for _, tc := range []struct{ name, base, failure string }{
		{"stored callback", storedBase, ""},
		{"explicit callback", explicitBase, ""},
		{"missing token", explicitBase, "token"},
		{"provider rejected", explicitBase, "provider"},
		{"transport failed", explicitBase, "transport"},
		{"invalid callback", "https://operator.example.com/../invalid", "build_url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newHookProject(t, true)
			name, variant := operatorName, ""
			if tc.base == storedBase {
				name, variant = storedOperator, storedOperator
				_, present := os.LookupEnv("AWF_BASE_URL")
				require.False(t, present)
			} else {
				t.Setenv("AWF_BASE_URL", tc.base)
			}
			d := p.install(t, operatorName, variant)
			build := map[string]any{"scope": "local", "workflow": handlerName}
			if variant == "" {
				build["base_url"] = "{{.env.AWF_BASE_URL}}"
			}
			require.True(t, reflect.DeepEqual(build, d.operation(t, "build_url", "build_awf_url")), "unexpected callback inputs")
			register := d.operation(t, "register", "register")
			require.ElementsMatch(t, []any{"pull_request", "issues"}, register["events"])
			require.True(t, register["provider"] == "github" && register["repository"] == "{{.inputs.repository}}" && register["secret"] == "{{.env.GITHUB_WEBHOOK_SECRET}}" && register["target_url"] == "{{.states.build_url.Response.url}}")
			path := filepath.Join(p.root, "requests.jsonl")
			t.Setenv(hookRecordEnv, path)
			t.Setenv("AWF_TEST_HOOK_FAILURE", tc.failure)
			if tc.failure != "token" {
				t.Setenv(tokenEnv, operatorToken)
			}
			cmd := cli.NewRootCommand()
			cmd.SetOut(&p.output)
			cmd.SetErr(&p.output)
			cmd.SetArgs([]string{"run", name, "--input=repository=" + hookRepo})
			runErr := cmd.ExecuteContext(t.Context())
			if runErr != nil {
				p.check(t, runErr.Error())
			}
			require.Equal(t, tc.failure != "", runErr != nil)
			ids, err := p.states.List(t.Context())
			require.NoError(t, err)
			require.Len(t, ids, 1)
			status := "completed"
			if tc.failure != "" {
				status = "failed"
			}
			state := p.load(t, ids[0], name, status)
			data, err := os.ReadFile(path)
			if tc.failure == "token" || tc.failure == "build_url" {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.NoError(t, err)
				p.check(t, string(data))
				var got hookRecord
				require.NoError(t, json.Unmarshal(data, &got))
				require.True(t, got.POST && got.Repository && got.Events && got.Secret && got.Auth)
				require.True(t, got.URL == tc.base+handlerPath, "unexpected recorded callback")
			}
			built := state.States["build_url"]
			registered, ran := state.States["register"]
			if tc.failure == "build_url" {
				require.Equal(t, workflow.StatusFailed, built.Status)
				require.False(t, ran)
				return
			}
			require.Equal(t, workflow.StatusCompleted, built.Status)
			require.True(t, built.Response["url"] == tc.base+handlerPath)
			require.True(t, ran)
			if tc.failure != "" {
				require.Equal(t, workflow.StatusFailed, registered.Status)
				require.NotEmpty(t, registered.Error)
				return
			}
			require.Equal(t, workflow.StatusCompleted, registered.Status)
			require.True(t, registered.Response["url"] == tc.base+handlerPath)
			require.True(t, registered.Response["webhook_id"] == "9007199254740993")
		})
	}
}
