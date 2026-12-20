package application

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/pkg/registry"
)

type PluginRequirementKind string

const (
	PluginRequirementKindAWF   PluginRequirementKind = "awf"
	PluginRequirementKindAgent PluginRequirementKind = "agent"
)

type PluginRequirementState string

const (
	PluginRequirementStateSatisfied    PluginRequirementState = "satisfied"
	PluginRequirementStateAbsent       PluginRequirementState = "absent"
	PluginRequirementStateDisabled     PluginRequirementState = "disabled"
	PluginRequirementStateIncompatible PluginRequirementState = "incompatible"
	PluginRequirementStateUnverifiable PluginRequirementState = "unverifiable"
)

type PluginRequirementAction string

const (
	PluginRequirementActionNone                PluginRequirementAction = ""
	PluginRequirementActionInstall             PluginRequirementAction = "install"
	PluginRequirementActionEnable              PluginRequirementAction = "enable"
	PluginRequirementActionChangePluginVersion PluginRequirementAction = "change-plugin-version"
	PluginRequirementActionChangeAWFVersion    PluginRequirementAction = "change-awf-version"
)

type PluginRequirement struct {
	Kind                PluginRequirementKind
	Name                string
	Provider            string
	RequestedConstraint string
	Workflow            string
}

type PluginRequirementAssessment struct {
	PluginRequirement
	ResolvedVersion string
	State           PluginRequirementState
	Detail          string
	Action          PluginRequirementAction
}

func AssessPluginRequirements(
	ctx context.Context,
	requirements []PluginRequirement,
	pluginService *PluginService,
	agentRegistry ports.AgentPluginRegistry,
) []PluginRequirementAssessment {
	assessments := make([]PluginRequirementAssessment, 0, len(requirements))
	for _, requirement := range requirements {
		assessment := PluginRequirementAssessment{
			PluginRequirement: requirement,
			State:             PluginRequirementStateUnverifiable,
			Action:            PluginRequirementActionNone,
		}

		switch requirement.Kind {
		case PluginRequirementKindAWF:
			if requirement.Provider != "" {
				assessment.Detail = "awf plugin provider must be empty"
				break
			}
			assessAWFPluginRequirement(&assessment, pluginService)
		case PluginRequirementKindAgent:
			assessAgentPluginRequirement(ctx, &assessment, agentRegistry)
		default:
			assessment.Detail = "dependency kind cannot be checked"
		}
		assessments = append(assessments, assessment)
	}
	return assessments
}

func assessAWFPluginRequirement(assessment *PluginRequirementAssessment, pluginService *PluginService) {
	if pluginService == nil {
		assessment.Detail = "awf plugin status cannot be checked"
		return
	}

	plugin, found := pluginService.GetPlugin(assessment.Name)
	if !found {
		assessment.State = PluginRequirementStateAbsent
		assessment.Detail = "awf plugin is not installed"
		assessment.Action = PluginRequirementActionInstall
		return
	}
	if plugin == nil || plugin.Manifest == nil || plugin.Manifest.Version == "" {
		assessment.Detail = "installed awf plugin metadata cannot be checked"
		return
	}

	version, versionErr := registry.ParseVersion(plugin.Manifest.Version)
	if versionErr == nil {
		assessment.ResolvedVersion = plugin.Manifest.Version
	}
	var constraint registry.Constraints
	if assessment.RequestedConstraint != "" {
		parsed, parseErr := registry.ParseConstraints(assessment.RequestedConstraint)
		if parseErr != nil {
			assessment.Detail = "requested awf plugin version constraint cannot be checked"
			return
		}
		constraint = parsed
	}

	if !pluginService.IsPluginEnabled(assessment.Name) {
		assessment.State = PluginRequirementStateDisabled
		assessment.Detail = "awf plugin is installed but disabled"
		assessment.Action = PluginRequirementActionEnable
		return
	}
	if constraint != nil {
		if versionErr != nil {
			assessment.Detail = "version cannot be compared. Workflow validation accepts this version"
			return
		}
		if !constraint.Check(version) {
			assessment.State = PluginRequirementStateIncompatible
			assessment.Detail = "installed awf plugin version does not satisfy the requested constraint"
			assessment.Action = PluginRequirementActionChangePluginVersion
			if plugin.Type == pluginmodel.PluginTypeBuiltin {
				assessment.Action = PluginRequirementActionChangeAWFVersion
			}
			return
		}
	}
	assessment.State = PluginRequirementStateSatisfied
	assessment.Detail = "awf plugin requirement is satisfied"
}

func assessAgentPluginRequirement(
	ctx context.Context,
	assessment *PluginRequirementAssessment,
	agentRegistry ports.AgentPluginRegistry,
) {
	if agentRegistry == nil {
		assessment.Detail = "agent plugin status cannot be checked"
		return
	}
	if !agentRegistry.Supports(assessment.Provider) {
		assessment.Detail = "agent plugin provider is unsupported"
		return
	}
	installed, err := agentRegistry.Installed(ctx, assessment.Provider, assessment.Name)
	if err != nil {
		assessment.Detail = "agent plugin registry cannot be read"
		return
	}
	if !installed {
		assessment.State = PluginRequirementStateAbsent
		assessment.Detail = "agent plugin is not installed"
		assessment.Action = PluginRequirementActionInstall
		return
	}
	assessment.State = PluginRequirementStateSatisfied
	assessment.Detail = "agent plugin requirement is satisfied"
}

// SetPluginVersionLookup configures the lookup that checks the `requires.plugins` of a workflow.
// Without it, the plugin requirements are not checked.
func (s *WorkflowService) SetPluginVersionLookup(lookup ports.PluginVersionLookup) {
	s.pluginVersions = lookup
}

// SetAgentPluginRegistry configures the registry that checks the `requires.agent_plugins` of a workflow.
// Without it, the agent plugin requirements are not checked.
func (s *WorkflowService) SetAgentPluginRegistry(agentPluginRegistry ports.AgentPluginRegistry) {
	s.agentPlugins = agentPluginRegistry
}

// validateRequirements checks the `requires:` block of a workflow before its steps, so that a missing plugin is named
// with the command that installs it rather than reported as an unknown operation. With SkipPlugins, the awf and agent
// plugins are not checked.
func (s *WorkflowService) validateRequirements(ctx context.Context, wf *workflow.Workflow, opts ports.ValidateOptions) error {
	if opts.SkipPlugins {
		return nil
	}

	var errs []error
	if s.pluginVersions != nil {
		for _, name := range sortedKeys(wf.Requires.Plugins) {
			if err := s.checkPluginRequirement(name, wf.Requires.Plugins[name]); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if s.agentPlugins != nil {
		for _, provider := range sortedKeys(wf.Requires.AgentPlugins) {
			for _, plugin := range wf.Requires.AgentPlugins[provider] {
				if err := s.checkAgentPluginRequirement(ctx, provider, plugin); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func (s *WorkflowService) checkPluginRequirement(name, constraint string) error {
	path := "requires.plugins." + name
	version, ok := s.pluginVersions.EnabledPluginVersion(name)
	if !ok {
		return requirementError(path, fmt.Sprintf("the workflow requires the awf plugin %q, which is not installed or not enabled: install it with `awf plugin install <owner>/<repository>`, then run `awf plugin enable %s`", name, name))
	}
	if constraint == "" {
		return nil
	}
	constraints, err := registry.ParseConstraints(constraint)
	if err != nil {
		return requirementError(path, fmt.Sprintf("the version constraint %q of the awf plugin %q is not valid: %v", constraint, name, err))
	}
	installed, err := registry.ParseVersion(version)
	if err != nil {
		// A plugin without a semantic version (a built-in of a development build reports "dev") cannot be compared:
		// its presence is enough.
		return nil
	}
	if !constraints.Check(installed) {
		return requirementError(path, fmt.Sprintf("the workflow requires the awf plugin %q %s, and version %s is installed: run `awf plugin update %s`", name, constraint, version, name))
	}
	return nil
}

func (s *WorkflowService) checkAgentPluginRequirement(ctx context.Context, provider, plugin string) error {
	path := "requires.agent_plugins." + provider
	if !s.agentPlugins.Supports(provider) {
		return requirementError(path, fmt.Sprintf("awf cannot check the plugins of the agent provider %q; the supported provider is claude", provider))
	}
	installed, err := s.agentPlugins.Installed(ctx, provider, plugin)
	if err != nil {
		return requirementError(path, fmt.Sprintf("the plugins of the agent provider %q cannot be read: %v", provider, err))
	}
	if !installed {
		return requirementError(path, fmt.Sprintf("the workflow requires the %s plugin %q, which is not installed: install it with `claude plugin install %s`", provider, plugin, plugin))
	}
	return nil
}

func requirementError(path, message string) error {
	return workflow.ValidationError{Level: workflow.ValidationLevelError, Code: workflow.ErrRequirementNotMet, Message: message, Path: path}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
