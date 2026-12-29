package cli

import (
	"context"
	"sync"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/config"
	"github.com/awf-project/cli/internal/infrastructure/roles"
)

type executionWiringParams struct {
	Repository          ports.WorkflowRepository
	StateStore          ports.StateStore
	CommandExecutor     ports.CommandExecutor
	Logger              ports.Logger
	AgentAliases        map[string]agents.Alias
	NotifyConfig        application.NotifyConfig
	ProjectReference    string
	AgentEvaluation     config.AgentEvaluationConfig
	HistoryStore        ports.HistoryStore
	TemplatePaths       []string
	AgentRoleRepository ports.AgentRoleRepository
	CLIExecutor         ports.CLIExecutor
	PackName            string
	PackWorkflowLoader  application.PackWorkflowLoader
	PluginProviders     application.PluginProviders
	PluginState         application.PluginStateChecker
	PluginService       *application.PluginService
	EventPublisher      ports.EventPublisher
	RecorderFactory     ports.RecorderFactory
	TranscriptDir       string
	// ModeOptions carry command-owned resources and behavior that are not shared wiring.
	ModeOptions []application.SetupOption
	// InjectedOptions are applied last so embedded callers retain explicit override control.
	InjectedOptions []application.SetupOption
}

//nolint:gocritic // hugeParam: the frozen CLI assembler contract requires this explicit DTO by value.
func assembleExecutionWiring(
	ctx context.Context,
	params executionWiringParams,
) (*application.SetupResult, error) {
	if params.AgentRoleRepository == nil {
		params.AgentRoleRepository = roles.NewFilesystemAgentRoleRepository(params.Logger)
	}
	if params.CLIExecutor == nil {
		params.CLIExecutor = agents.NewExecCLIExecutor()
	}

	options := []application.SetupOption{
		application.WithAgentRoleRepository(params.AgentRoleRepository),
		application.WithToolProxy(params.CLIExecutor),
		application.WithAgentAliases(params.AgentAliases),
		application.WithNotifyConfig(params.NotifyConfig),
		application.WithProjectReference(params.ProjectReference),
		application.WithAgentEvaluationSettings(params.AgentEvaluation.DefaultProvider, params.AgentEvaluation.AllowedPlugins),
	}

	if params.HistoryStore != nil {
		options = append(options, application.WithHistoryStore(params.HistoryStore))
	}
	if len(params.TemplatePaths) > 0 {
		options = append(options, application.WithTemplatePaths(params.TemplatePaths))
	}
	if params.PackName != "" || params.PackWorkflowLoader != nil {
		options = append(options, application.WithPackContext(params.PackName, params.PackWorkflowLoader))
	}
	if params.PluginProviders.Operations != nil ||
		params.PluginProviders.Validators != nil ||
		params.PluginProviders.StepTypes != nil ||
		params.PluginProviders.AgentEvaluationHost != nil {
		options = append(options, application.WithPluginProviders(params.PluginProviders))
	}
	if params.PluginState != nil {
		options = append(options, application.WithPluginState(params.PluginState))
	}
	if params.PluginService != nil {
		options = append(options, application.WithPluginService(params.PluginService))
	}
	if params.EventPublisher != nil {
		options = append(options, application.WithEventPublisher(params.EventPublisher))
	}
	if params.RecorderFactory != nil {
		options = append(options, application.WithRecorderFactory(params.RecorderFactory))
	}
	if params.TranscriptDir != "" {
		options = append(options, application.WithTranscriptDir(params.TranscriptDir))
	}

	options = append(options, params.ModeOptions...)
	options = append(options, params.InjectedOptions...)

	result, err := application.NewExecutionSetup(
		params.Repository,
		params.StateStore,
		params.CommandExecutor,
		params.Logger,
		options...,
	).Build(ctx)
	if err != nil {
		return result, err
	}

	cleanup := result.Cleanup
	var cleanupOnce sync.Once
	result.Cleanup = func() {
		cleanupOnce.Do(cleanup)
	}

	return result, nil
}
