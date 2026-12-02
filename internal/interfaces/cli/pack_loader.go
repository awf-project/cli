package cli

import (
	"context"
	"fmt"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/workflowpkg"
)

// newPackDiscoverer returns the pack discoverer every CLI entry point shares. Pinning the
// search directories once keeps discovery and loading on the same rule: when two
// installations carry the same pack name, both use the first one in priority order.
func newPackDiscoverer() *workflowpkg.PackDiscovererAdapter {
	return workflowpkg.NewPackDiscovererAdapter(workflowPackSearchDirs())
}

// newPackResolver returns the pack workflow loader wired into an execution service, so a
// call_workflow inside a pack loads from the installation the run came from.
func newPackResolver(discoverer *workflowpkg.PackDiscovererAdapter) application.PackWorkflowLoader {
	return func(ctx context.Context, packName, workflowName string) (*workflow.Workflow, string, error) {
		// A run pinned to an installation loads its bare children from that same copy,
		// so two installs sharing a pack name never mix.
		if dir := application.PackDirFromContext(ctx); dir != "" {
			wf, err := discoverer.LoadWorkflowFromDir(ctx, dir, workflowName)
			if err != nil {
				return nil, "", err
			}
			return wf, dir, nil
		}
		plan, err := discoverer.ResolveLoadPlan(ctx, packName, workflowName)
		if err != nil {
			return nil, "", err
		}
		if plan.PackDir == "" {
			return nil, "", fmt.Errorf("workflow %q not found in pack %q", workflowName, packName)
		}
		if refusal, refused := plan.Refusals[workflowName]; refused && refusal != nil {
			return nil, "", refusal
		}
		wf, err := discoverer.LoadWorkflow(ctx, packName, workflowName)
		if err != nil {
			return nil, "", err
		}
		return wf, plan.PackDir, nil
	}
}
