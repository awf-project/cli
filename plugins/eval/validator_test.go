package eval

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const thresholdMessage = "evaluation threshold must be between 0 and 1"

func TestEvalPlugin_ValidatesAgentEvaluationCriteria(t *testing.T) {
	var validator sdk.Validator = NewEvalPlugin()
	invalid := sdk.ValidationIssue{Severity: sdk.SeverityError, Step: "review", Field: "config.eval", Message: "invalid evaluation criteria"}
	outOfRange := sdk.ValidationIssue{Severity: sdk.SeverityError, Step: "review", Field: "config.eval.threshold", Message: thresholdMessage}
	warning := sdk.ValidationIssue{Severity: sdk.SeverityWarning, Step: "review", Field: "config.eval", Message: "agent step has no evaluation criteria"}
	blank := sdk.ValidationIssue{Severity: sdk.SeverityError, Step: "review", Field: "config.eval.criteria", Message: "evaluation criteria must not be empty"}
	disabled := sdk.ValidationIssue{Severity: sdk.SeverityError, Step: "review", Field: "config.eval.judge", Message: "evaluation criteria require judge to be enabled"}

	tests := []struct {
		name string
		eval any
		want *sdk.ValidationIssue
	}{
		{"missing eval", nil, &warning},
		{"valid", map[string]any{"judge": true, "criteria": "private rubric", "threshold": 0.7}, nil},
		{"omitted judge", map[string]any{"criteria": "private rubric"}, nil},
		{"zero threshold", map[string]any{"criteria": "private rubric", "threshold": 0.0}, nil},
		{"maximum threshold", map[string]any{"criteria": "private rubric", "threshold": 1.0}, nil},
		{"non-object", "private block", &invalid},
		{"wrong judge type", map[string]any{"judge": "true", "criteria": "private rubric"}, &invalid},
		{"wrong criteria type", map[string]any{"criteria": false}, &invalid},
		{"wrong threshold type", map[string]any{"criteria": "private rubric", "threshold": "0.5"}, &invalid},
		{"malformed before semantic checks", map[string]any{"criteria": " ", "threshold": false, "judge": "no"}, &invalid},
		{"negative threshold", map[string]any{"criteria": "private rubric", "threshold": -0.1}, &outOfRange},
		{"excessive threshold", map[string]any{"judge": true, "criteria": "private rubric", "threshold": 1.1}, &outOfRange},
		{"blank criteria", map[string]any{"criteria": " \t\n "}, &blank},
		{"disabled judge with criteria", map[string]any{"judge": false, "criteria": "private rubric"}, &disabled},
		{"disabled judge with zero threshold", map[string]any{"judge": false, "criteria": "private rubric", "threshold": 0.0}, &disabled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"prompt": "private prompt", "provider": "private provider", "api_key": "private credential"}
			if tc.eval != nil {
				config["eval"] = tc.eval
			}
			wf := sdk.WorkflowDefinition{Steps: map[string]sdk.StepDefinition{
				"review":  {Type: "agent", Config: config},
				"publish": {Type: "step", Config: map[string]any{"eval": "ignored"}},
			}}
			var want []sdk.ValidationIssue
			if tc.want != nil {
				want = append(want, *tc.want)
			}
			issues, err := validator.ValidateWorkflow(t.Context(), wf)
			require.NoError(t, err)
			assert.Equal(t, want, slices.Concat(issues))

			wf.Steps["other"] = sdk.StepDefinition{Type: "agent"}
			issues, err = validator.ValidateStep(t.Context(), wf, "review")
			require.NoError(t, err)
			assert.Equal(t, want, slices.Concat(issues))
		})
	}

	wf := sdk.WorkflowDefinition{Steps: map[string]sdk.StepDefinition{
		"zulu":    {Type: "agent"},
		"publish": {Type: "step", Config: map[string]any{"eval": "ignored"}},
		"alpha":   {Type: "agent", Config: map[string]any{"eval": "private block"}},
		"review":  {Type: "agent", Config: map[string]any{"eval": map[string]any{"criteria": " "}}},
	}}
	t.Run("sorted findings by canonical step name", func(t *testing.T) {
		first, last := invalid, warning
		first.Step, last.Step = "alpha", "zulu"
		issues, err := validator.ValidateWorkflow(t.Context(), wf)
		require.NoError(t, err)
		assert.Equal(t, []sdk.ValidationIssue{first, blank, last}, issues)
	})

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer stop()
	for _, tc := range []struct {
		name, step string
		ctx        context.Context
	}{
		{"absent step", "absent", t.Context()},
		{"non-agent step", "publish", t.Context()},
		{"already canceled", "review", canceled},
		{"deadline exceeded", "review", expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := validator.ValidateStep(tc.ctx, wf, tc.step)
			assert.Empty(t, issues)
			if err != tc.ctx.Err() {
				t.Fatalf("ValidateStep returned %v, want unchanged %v", err, tc.ctx.Err())
			}
		})
	}
	t.Run("validate blocks excessive threshold", validateExcessiveThreshold)
}

// Observe the actual SDK payload so a missing plugin cannot masquerade as a silent validator.
type observedEvalPlugin struct{ *EvalPlugin }

func (p *observedEvalPlugin) ValidateWorkflow(ctx context.Context, wf sdk.WorkflowDefinition) ([]sdk.ValidationIssue, error) {
	block, _ := wf.Steps["review"].Config["eval"].(map[string]any)
	if err := os.WriteFile("received-threshold", []byte(fmt.Sprintf("%T:%v", block["threshold"], block["threshold"])), 0o600); err != nil {
		return nil, err
	}
	return p.EvalPlugin.ValidateWorkflow(ctx, wf)
}

func TestMain(m *testing.M) {
	if os.Getenv(sdk.Handshake.MagicCookieKey) == sdk.Handshake.MagicCookieValue {
		sdk.Serve(&observedEvalPlugin{NewEvalPlugin()})
		return
	}
	os.Exit(m.Run())
}

func validateExcessiveThreshold(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, key := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "AWF_PLUGINS_PATH", "AWF_WORKFLOWS_PATH"} {
		dir := filepath.Join(root, key)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		t.Setenv(key, dir)
	}
	t.Setenv("AWF_CONFIG_PATH", "")
	dir := filepath.Join(root, "AWF_PLUGINS_PATH", "eval")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	executable, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(executable, filepath.Join(dir, "awf-plugin-eval")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(`name: eval
version: 1.0.0
awf_version: ">=0.1.0"
description: Agent evaluation
capabilities: [operations, validators]
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "AWF_WORKFLOWS_PATH", "evaluation.yaml"), []byte(`name: evaluation
version: "1"
states:
  initial: review
  review:
    type: agent
    provider: claude
    prompt: Private prompt
    eval:
      judge: true
      criteria: Private rubric
      threshold: 1.1
    on_success: done
  done:
    type: terminal
`), 0o600))

	cmd, cleanup := cli.NewRootCommandAutoFacade()
	defer cleanup()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--storage", filepath.Join(root, "storage"), "--no-color", "validate", "evaluation"})
	runErr := cmd.ExecuteContext(t.Context())
	received, err := os.ReadFile("received-threshold")
	require.NoError(t, err, "CLI returned %v with output %s", runErr, output.String())
	require.Equal(t, "float64:1.1", string(received))
	assert.Error(t, runErr)
	assert.Contains(t, output.String(), thresholdMessage)
}
