package application

import (
	"encoding/json"
	"testing"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPluginValidatorProjectionIncludesAgentEvaluationCriteria(t *testing.T) {
	judge := false
	threshold := 0.0

	t.Run("populated agent evaluation and common fields", func(t *testing.T) {
		stepConfig := map[string]any{"existing": "value"}
		definition := workflowDefinitionForValidation(&workflow.Workflow{
			Name:        "review",
			Description: "Review generated output",
			Version:     "1.2.3",
			Author:      "AWF",
			Tags:        []string{"agent", "validation"},
			Initial:     "evaluate",
			Steps: map[string]*workflow.Step{
				"evaluate": {
					Type:        workflow.StepTypeAgent,
					Description: "Evaluate the response",
					Command:     "preserved-command",
					Operation:   "preserved.operation",
					Timeout:     45,
					OnSuccess:   "done",
					OnFailure:   "failed",
					Config:      stepConfig,
					Agent: &workflow.AgentConfig{Eval: &workflow.AgentEvaluationCriteria{
						Criteria:  "The response is correct and concise.",
						Judge:     &judge,
						Threshold: &threshold,
					}},
				},
			},
		})

		assert.Equal(t, "review", definition.Name)
		assert.Equal(t, "Review generated output", definition.Description)
		assert.Equal(t, "1.2.3", definition.Version)
		assert.Equal(t, "AWF", definition.Author)
		assert.Equal(t, []string{"agent", "validation"}, definition.Tags)
		assert.Equal(t, "evaluate", definition.Initial)

		projected := definition.Steps["evaluate"]
		require.NotNil(t, projected.Config)
		assert.Equal(t, workflow.StepTypeAgent, projected.Type)
		require.NotNil(t, projected.Agent)
		wire, err := json.Marshal(definition)
		require.NoError(t, err)
		assert.Contains(t, string(wire), `"OperationInputs":`)
		assert.Contains(t, string(wire), `"Inputs":`)
		assert.Equal(t, "Evaluate the response", projected.Description)
		assert.Equal(t, "preserved-command", projected.Command)
		assert.Equal(t, "preserved.operation", projected.Operation)
		assert.Equal(t, 45, projected.Timeout)
		assert.Equal(t, "done", projected.OnSuccess)
		assert.Equal(t, "failed", projected.OnFailure)
		assert.Equal(t, "value", projected.Config["existing"])
		assert.Equal(t, map[string]any{
			"criteria":  "The response is correct and concise.",
			"judge":     false,
			"threshold": 0.0,
		}, projected.Config["eval"])

		projected.Config["existing"] = "changed"
		assert.Equal(t, "value", stepConfig["existing"])
	})

	t.Run("agent without evaluation", func(t *testing.T) {
		definition := workflowDefinitionForValidation(&workflow.Workflow{
			Steps: map[string]*workflow.Step{
				"agent": {
					Type:   workflow.StepTypeAgent,
					Config: map[string]any{"existing": true},
					Agent:  &workflow.AgentConfig{},
				},
			},
		})

		projected := definition.Steps["agent"]
		require.NotNil(t, projected.Config)
		assert.Equal(t, true, projected.Config["existing"])
		assert.NotContains(t, projected.Config, "eval")
	})

	t.Run("criteria-only evaluation omits optional fields", func(t *testing.T) {
		definition := workflowDefinitionForValidation(&workflow.Workflow{
			Steps: map[string]*workflow.Step{
				"agent": {
					Type: workflow.StepTypeAgent,
					Agent: &workflow.AgentConfig{Eval: &workflow.AgentEvaluationCriteria{
						Criteria: "Assess factual accuracy.",
					}},
				},
			},
		})

		projected := definition.Steps["agent"]
		require.NotNil(t, projected.Config)
		eval, ok := projected.Config["eval"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "Assess factual accuracy.", eval["criteria"])
		assert.NotContains(t, eval, "judge")
		assert.NotContains(t, eval, "threshold")
	})

	t.Run("non-agent step", func(t *testing.T) {
		definition := workflowDefinitionForValidation(&workflow.Workflow{
			Steps: map[string]*workflow.Step{
				"command": {
					Type:   workflow.StepTypeCommand,
					Config: map[string]any{"eval": "user-defined"},
					Agent: &workflow.AgentConfig{Eval: &workflow.AgentEvaluationCriteria{
						Criteria: "must not be projected",
					}},
				},
			},
		})

		projected := definition.Steps["command"]
		assert.Equal(t, "user-defined", projected.Config["eval"])
	})
}
