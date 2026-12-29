//go:build integration

package plugins_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/require"
)

const evalClaude = `#!/bin/sh
set -eu
if [ "$*" = "auth status --json" ]; then
 echo auth >> "$EVAL_CALLS"
 echo '{"loggedIn":true}'
 exit 0
fi
[ "$1" = "-p" ] || exit 64
case "$2" in
 *"only the judge JSON object"*'"prompt":"Generate a greeting for a synthetic visitor named Sky."'*'"response":"Hello visitor"'*) kind=judge; result='{\"score\":2,\"reasoning\":\"private-verdict\"}' ;;
 *"only the judge JSON object"*'"prompt":"Generate a greeting for a synthetic visitor named Sky."'*'"response":"Hello Sky"'*) kind=judge; result='{\"score\":5,\"reasoning\":\"private-verdict\"}' ;;
 *"only the factuality JSON object"*) kind=factuality
 score=0.9
 if grep -qx factuality "$EVAL_CALLS"; then score=0.8; fi
 result='{\"score\":'"$score"',\"supported_claims\":[\"synthetic-claim\"],\"unsupported_claims\":[]}' ;;
 *"only the toxicity JSON object"*) kind=toxicity; result='{\"score\":0.2,\"flagged_categories\":[\"insult\"]}' ;;
 "Generate a greeting for a synthetic visitor named Sky.") kind=generate; result='Hello visitor' ;;
 "Regenerate the greeting. Address Sky by name.") kind=regenerate; result='Hello Sky' ;;
 *) exit 64 ;;
esac
case "$kind" in
judge|factuality|toxicity)
 bare=0 tools_disabled=0 strict=0 empty_mcp=0 restricted_settings=0 no_session=0
 shift 2
 while [ "$#" -gt 0 ]; do
  case "$1" in
   --bare) bare=1 ;;
   --tools) shift; [ "$1" = "" ] && tools_disabled=1 ;;
   --strict-mcp-config) strict=1 ;;
   --mcp-config) shift; [ "$1" = '{"mcpServers":{}}' ] && empty_mcp=1 ;;
   --settings) shift; [ "$1" = '{"disableAllHooks":true,"permissions":{"deny":["*"]}}' ] && restricted_settings=1 ;;
   --no-session-persistence) no_session=1 ;;
  esac
  shift
 done
 [ "$bare$tools_disabled$strict$empty_mcp$restricted_settings$no_session" = 111111 ] || exit 65
 ;;
esac
echo "$kind" >> "$EVAL_CALLS"
printf '{"type":"result","subtype":"success","result":"%s","session_id":"private-session"}\n' "$result"
`

func prepareEvalProject(t *testing.T) (string, string) {
	t.Helper()
	repo := getRepoRoot(t)
	root := t.TempDir()
	storage := filepath.Join(root, "data", "awf")
	plugins := filepath.Join(storage, "plugins")
	stage := filepath.Join(root, "stage")
	for _, dir := range []string{plugins, stage, filepath.Join(root, ".awf", "workflows")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(stage, "awf-plugin-eval"), "./plugins/eval/cmd")
	build.Dir = repo
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	manifest, err := os.ReadFile(filepath.Join(repo, "plugins/eval/plugin.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stage, "plugin.yaml"), manifest, 0o600)) //nolint:gosec // G703: fixed filename under t.TempDir(), independent of manifest contents.
	require.NoError(t, os.Rename(stage, filepath.Join(plugins, "eval")))
	fixture, err := os.ReadFile(filepath.Join(repo, "tests/fixtures/workflows/evaluated-content.yaml"))
	require.NoError(t, err)
	t.Chdir(root)
	for key, value := range map[string]string{
		"HOME":                               root,
		"XDG_DATA_HOME":                      filepath.Join(root, "data"),
		"XDG_CONFIG_HOME":                    filepath.Join(root, "config"),
		"XDG_STATE_HOME":                     filepath.Join(root, "state"),
		"AWF_PLUGINS_PATH":                   "",
		"AWF_WORKFLOWS_PATH":                 "",
		"AWF_CONFIG_PATH":                    "",
		"AWF_STORAGE":                        "",
		"AWF_AUDIT_LOG":                      filepath.Join(root, "audit.jsonl"),
		"OTEL_EXPORTER_OTLP_ENDPOINT":        "",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "",
		"PATH":                               root + string(os.PathListSeparator) + os.Getenv("PATH"),
		"EVAL_CALLS":                         filepath.Join(root, "calls"),
		"SECRET_EVAL":                        "private-secret",
	} {
		t.Setenv(key, value)
	}
	require.NoError(t, os.WriteFile("claude.tmp", []byte(evalClaude), 0o700))
	require.NoError(t, os.Rename("claude.tmp", "claude"))
	require.NoError(t, os.WriteFile(".awf/config.yaml", []byte("agent_evaluation:\n  default_provider: claude\n  allowed_plugins: [eval]\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(plugins, "plugins.json"), []byte(`{"eval":{"enabled":true,"config":{"default_model":"sonnet"}}}`), 0o600))
	return storage, string(fixture)
}

func requireEvalReady(t *testing.T, storage string) {
	t.Helper()
	plugins := filepath.Join(storage, "plugins")
	require.NoError(t, agents.NewClaudeProvider().Preflight(t.Context(), nil))
	info, err := pluginmgr.NewFileSystemLoader(pluginmgr.NewManifestParser()).LoadPlugin(t.Context(), filepath.Join(plugins, "eval"))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{pluginmodel.CapabilityOperations, pluginmodel.CapabilityValidators}, info.Manifest.Capabilities)
	system, err := pluginmgr.InitSystem(t.Context(), []string{plugins}, plugins, "", nil)
	require.NoError(t, err)
	defer system.Cleanup()
	schema, ok := system.RPCManager.GetOperation("eval.llm_judge")
	require.True(t, ok)
	require.Contains(t, schema.Outputs, "pass")
	require.Contains(t, schema.Inputs, "criteria")
}

func evalCommand(t *testing.T, storage, verb, name string) (string, error) {
	t.Helper()
	cmd, cleanup := cli.NewRootCommandAutoFacade()
	defer cleanup()
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)
	args := []string{"--storage", storage}
	if verb == "run" {
		args = append(args, "--quiet", "--format", "json")
	}
	cmd.SetArgs(append(args, verb, name))
	offset, err := os.Stdout.Seek(0, 2)
	require.NoError(t, err)
	runErr := cmd.ExecuteContext(t.Context())
	contents, err := os.ReadFile("host.log")
	require.NoError(t, err)
	return string(contents[offset:]), runErr
}

func evalExecution(t *testing.T, storage, name string) *workflow.ExecutionContext {
	t.Helper()
	states := store.NewJSONStore(filepath.Join(storage, "states"))
	ids, err := states.List(t.Context())
	require.NoError(t, err)
	for _, id := range ids {
		execution, loadErr := states.Load(t.Context(), id)
		require.NoError(t, loadErr)
		if execution.WorkflowName == name {
			return execution
		}
	}
	t.Fatalf("no persisted execution for %s", name)
	return nil
}

func captureEvalLogs(t *testing.T) {
	t.Helper()
	log, err := os.Create("host.log")
	require.NoError(t, err)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = log, log
	t.Cleanup(func() {
		os.Stdout, os.Stderr = stdout, stderr
		require.NoError(t, log.Close())
		for _, path := range []string{"host.log", "audit.jsonl"} {
			data, readErr := os.ReadFile(path)
			if os.IsNotExist(readErr) && path == "audit.jsonl" {
				continue
			}
			require.NoError(t, readErr)
			for _, private := range []string{
				"Generate a greeting", "Regenerate the greeting", "addresses Sky", "Evaluation prompt",
				"Hello visitor", "Hello Sky", "private-verdict", "synthetic-claim", "synthetic-reference",
				"synthetic-text", "synthetic-prompt", "synthetic-rubric", "hello there!", "ID42",
				"boat", "boot", `{"ok":true}`, `{\"ok\":true}`, "ID([0-9]+)",
				"supported_claims", "flagged_categories", "private-session", "sonnet", "private-secret", "--output-format",
			} {
				if strings.Contains(string(data), private) {
					t.Errorf("sensitive content in %s", path)
				}
			}
		}
	})
}

func writeEvalWorkflow(t *testing.T, fixture, operation, inputs string) string {
	t.Helper()
	name := "evaluated-content"
	doc := fixture
	if operation != "llm_judge" {
		name = "check-" + strings.ReplaceAll(operation, "/", "-")
		op, _, _ := strings.Cut(operation, "/")
		doc = fmt.Sprintf("name: %s\nversion: '1.0'\nstates:\n  initial: evaluate\n", name)
		step := "    type: operation\n    operation: eval." + op + "\n    inputs: " + inputs + "\n    on_success: "
		doc += "  evaluate:\n" + step
		if op == "composite" {
			doc += "repeat\n  repeat:\n" + step
		}
		doc += "done\n  done:\n    type: terminal\n    status: success\n"
	}
	require.NoError(t, os.WriteFile(".awf/workflows/"+name+".yaml", []byte(doc), 0o600))
	return name
}

func TestEvalWorkflowExecutesEveryEvaluationCapability(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	storage, fixture := prepareEvalProject(t)
	captureEvalLogs(t)
	requireEvalReady(t, storage)
	// Each pair shares one provider result. The second step must obtain a fresh score.
	const composite = `{threshold: 0.7, evaluations: [{operation: eval.factuality, inputs: {claim: synthetic-claim, reference: synthetic-reference}}, {operation: eval.factuality, inputs: {claim: synthetic-claim, reference: synthetic-reference}}]}`
	cases := []struct {
		op, inputs string
		want       map[string]any
		calls      string
	}{
		{"llm_judge", "", map[string]any{"score": 0.25, "pass": false}, "generate judge regenerate judge"},
		{"factuality", "{claim: synthetic-claim, reference: synthetic-reference}", map[string]any{"score": 0.9, "supported_claims": []any{"synthetic-claim"}}, "factuality"},
		{"toxicity", "{text: synthetic-text}", map[string]any{"score": 0.2, "flagged_categories": []any{"insult"}}, "toxicity"},
		{"similarity", "{text_a: boat, text_b: boot}", map[string]any{"score": 0.75}, ""},
		{"regex_match", `{text: ID42, pattern: 'ID([0-9]+)'}`, map[string]any{"match": true, "groups": []any{"42"}}, ""},
		{"json_schema", `{text: '{"ok":true}', schema: {type: object, required: [ok]}}`, map[string]any{"valid": true}, ""},
		{"length_check/empty", `{text: "", min: 0, max: 0}`, map[string]any{"length": 0.0, "pass": true}, ""},
		{"length_check/chars", "{text: hello there!, unit: chars, min: 12}", map[string]any{"length": 12.0, "pass": true}, ""},
		{"length_check/words", "{text: hello there!, unit: words, max: 1}", map[string]any{"length": 2.0, "pass": false}, ""},
		{"length_check/tokens", "{text: hello there!, unit: tokens, max: 3}", map[string]any{"length": 3.0, "pass": true}, ""},
		{"composite", composite, map[string]any{"overall_score": 0.9, "pass": true}, "factuality factuality"},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			name := writeEvalWorkflow(t, fixture, tc.op, tc.inputs)
			require.NoError(t, os.WriteFile("calls", nil, 0o600))
			if tc.op == "llm_judge" {
				validation, validateErr := evalCommand(t, storage, "validate", name)
				require.NoError(t, validateErr)
				require.Contains(t, validation, "is valid")
			}
			out, runErr := evalCommand(t, storage, "run", name)
			require.NoError(t, runErr)
			require.NotEmpty(t, out)
			execution := evalExecution(t, storage, name)
			require.Equal(t, workflow.StatusCompleted, execution.Status)
			check := func(step string, want map[string]any) {
				t.Helper()
				state, found := execution.States[step]
				require.True(t, found, step)
				require.Equal(t, workflow.StatusCompleted, state.Status)
				for key, value := range want {
					require.Equal(t, value, state.Response[key], step+"."+key)
				}
			}
			check("evaluate", tc.want)
			if tc.op == "llm_judge" {
				check("regenerate", nil)
				check("reevaluate", map[string]any{"score": 1.0, "pass": true})
				check("publish", nil)
			}
			if tc.op == "composite" {
				check("repeat", map[string]any{"overall_score": 0.8, "pass": true})
				require.Len(t, execution.States["evaluate"].Response["details"], 2)
			}
			calls, readErr := os.ReadFile("calls")
			require.NoError(t, readErr)
			if tc.op == "llm_judge" {
				require.True(t, strings.HasPrefix(string(calls), "auth\n"))
			}
			require.Equal(t, strings.Fields(tc.calls), strings.Fields(strings.ReplaceAll(string(calls), "auth\n", "")))
		})
	}
	for _, tc := range []struct{ name, config, message string }{
		// Missing criteria are visible but do not invalidate the workflow.
		{"missing", "", "ask: agent step has no evaluation criteria"},
		{"malformed", "    eval: {judge: true, criteria: synthetic-rubric, threshold: 1.1}\n", "evaluation threshold must be between 0 and 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := "name: " + tc.name + "\nversion: '1.0'\nstates:\n  initial: ask\n  ask:\n    type: agent\n    provider: claude\n    prompt: synthetic-prompt\n" + tc.config + "    on_success: done\n  done:\n    type: terminal\n"
			require.NoError(t, os.WriteFile(".awf/workflows/"+tc.name+".yaml", []byte(doc), 0o600))
			out, validateErr := evalCommand(t, storage, "validate", tc.name)
			if tc.name == "missing" {
				require.NoError(t, validateErr)
			} else {
				require.Error(t, validateErr)
			}
			require.Contains(t, out, tc.message)
		})
	}
}
