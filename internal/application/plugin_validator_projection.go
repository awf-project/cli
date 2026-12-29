package application

import (
	"maps"

	"github.com/awf-project/cli/internal/domain/workflow"
)

func workflowDefinitionForValidation(wf *workflow.Workflow) *workflow.Workflow {
	if wf == nil {
		return nil
	}
	projected := *wf
	projected.Steps = maps.Clone(wf.Steps)
	for name, step := range wf.Steps {
		if step == nil || step.Type != workflow.StepTypeAgent || step.Agent == nil || step.Agent.Eval == nil {
			continue
		}
		copyStep := *step
		copyStep.Config = maps.Clone(step.Config)
		if copyStep.Config == nil {
			copyStep.Config = make(map[string]any)
		}
		criteria := step.Agent.Eval
		eval := map[string]any{"criteria": criteria.Criteria}
		if criteria.Judge != nil {
			eval["judge"] = *criteria.Judge
		}
		if criteria.Threshold != nil {
			eval["threshold"] = *criteria.Threshold
		}
		copyStep.Config["eval"] = eval
		projected.Steps[name] = &copyStep
	}
	return &projected
}
