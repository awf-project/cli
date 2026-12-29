//go:build integration && !windows

package tui_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/stretchr/testify/require"
)

const tuiEvalWorkflow = `name: eval-tui-canary
version: "1.0.0"
states:
  initial: evaluate
  evaluate:
    type: operation
    operation: eval.llm_judge
    inputs: {prompt: "Calculate 2 + 2", response: "4", criteria: "Correct arithmetic"}
    on_success: done
  done:
    type: terminal
    status: success
`

const tuiEvalClaude = `#!/bin/sh
set -eu
printf '%s\n' called >> "$AWF_EVAL_TEST_CALLS"
[ "$1" = "-p" ]
case "$2" in
  *"only the judge JSON object"*) ;;
  *) exit 64 ;;
esac
shift 2
case " $* " in
  *" --bare --tools  --strict-mcp-config "*) ;;
  *) exit 65 ;;
esac
printf '%s\n' '{"type":"result","subtype":"success","result":"{\"score\":5,\"reasoning\":\"Correct arithmetic\"}"}'
`

func TestTUICommand_EvalUsesConfiguredModelOnlyWhenAuthorized(t *testing.T) {
	root := t.TempDir()
	repo := tuiRepositoryRoot(t)
	awf := filepath.Join(root, "awf")
	plugin := filepath.Join(root, "awf-plugin-eval")
	for output, target := range map[string]string{awf: "./cmd/awf", plugin: "./plugins/eval/cmd"} {
		build := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", output, target)
		build.Dir = repo
		log, err := build.CombinedOutput()
		require.NoError(t, err, string(log))
	}
	manifest, err := os.ReadFile(filepath.Join(repo, "plugins/eval/plugin.yaml"))
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, os.WriteFile("claude", []byte(tuiEvalClaude), 0o700))

	for _, tc := range []struct {
		name, allowed string
		want          workflow.ExecutionStatus
	}{
		{name: "authorized", allowed: "[eval]", want: workflow.StatusCompleted},
		{name: "denied", allowed: "[]", want: workflow.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := t.TempDir()
			data := filepath.Join(run, "data")
			storage := filepath.Join(data, "awf")
			plugins := filepath.Join(storage, "plugins")
			pluginDir := filepath.Join(plugins, "eval")
			workflows := filepath.Join(run, "workflows")
			for _, dir := range []string{pluginDir, workflows} {
				require.NoError(t, os.MkdirAll(dir, 0o700))
			}
			require.NoError(t, os.Symlink(plugin, filepath.Join(pluginDir, "awf-plugin-eval")))
			require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), manifest, 0o600)) //nolint:gosec // G703: fixed filename under t.TempDir(), independent of manifest contents.
			require.NoError(t, os.WriteFile(filepath.Join(plugins, "plugins.json"), []byte(`{"eval":{"enabled":true}}`), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(workflows, "eval-tui-canary.yaml"), []byte(tuiEvalWorkflow), 0o600))
			config := filepath.Join(run, "config.yaml")
			require.NoError(t, os.WriteFile(config, []byte("agent_evaluation:\n  default_provider: claude\n  allowed_plugins: "+tc.allowed+"\n"), 0o600))
			calls := filepath.Join(run, "calls")
			process := startTUIUnderPTY(t, awf, []string{"tui"}, []string{
				"TERM=xterm-256color",
				"HOME=" + run,
				"XDG_DATA_HOME=" + data,
				"XDG_CONFIG_HOME=" + filepath.Join(run, "config"),
				"XDG_STATE_HOME=" + filepath.Join(run, "state"),
				"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
				"AWF_PLUGINS_PATH=",
				"AWF_WORKFLOWS_PATH=" + workflows,
				"AWF_CONFIG_PATH=" + config,
				"AWF_STORAGE=",
				"AWF_AUDIT_LOG=off",
				"AWF_EVAL_TEST_CALLS=" + calls,
				"OTEL_EXPORTER_OTLP_ENDPOINT=",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=",
			})
			require.True(t, process.waitFor(10*time.Second, "eval-tui-canary"), process.output.text())
			require.NoError(t, process.send("/eval-tui-canary\r\r"))
			states := store.NewJSONStore(filepath.Join(storage, "states"))
			var execution *workflow.ExecutionContext
			require.Eventually(t, func() bool {
				ids, err := states.List(t.Context())
				if err != nil || len(ids) != 1 {
					return false
				}
				execution, err = states.Load(t.Context(), ids[0])
				return err == nil && (execution.Status == workflow.StatusCompleted || execution.Status == workflow.StatusFailed)
			}, 10*time.Second, 25*time.Millisecond)
			require.Equal(t, tc.want, execution.Status, process.output.text())
			if tc.want == workflow.StatusCompleted {
				require.Equal(t, 1.0, execution.States["evaluate"].Response["score"])
				require.Equal(t, true, execution.States["evaluate"].Response["pass"])
				log, err := os.ReadFile(calls)
				require.NoError(t, err)
				require.Equal(t, "called\n", string(log))
			} else {
				require.Equal(t, workflow.StatusFailed, execution.States["evaluate"].Status)
				require.NoFileExists(t, calls)
			}
			require.NoError(t, process.send("q"))
			require.NoError(t, process.wait(8*time.Second))
		})
	}
}
