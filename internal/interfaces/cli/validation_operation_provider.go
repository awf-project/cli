package cli

import (
	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	githubPlugin "github.com/awf-project/cli/plugins/github"
	httpPlugin "github.com/awf-project/cli/plugins/http"
	notifyPlugin "github.com/awf-project/cli/plugins/notify"
)

func buildValidationOperationProvider(
	pluginService *application.PluginService,
	external ports.OperationProvider,
	logger ports.Logger,
) ports.OperationProvider {
	var githubProvider ports.OperationProvider
	if pluginService.IsPluginEnabled("github") {
		githubProvider = githubPlugin.NewGitHubOperationProvider(nil, logger)
	}

	var notifyProvider ports.OperationProvider
	if pluginService.IsPluginEnabled("notify") {
		notifyProvider = notifyPlugin.NewNotifyOperationProvider(logger)
	}

	var httpProvider ports.OperationProvider
	if pluginService.IsPluginEnabled("http") {
		httpProvider = httpPlugin.NewHTTPOperationProvider(nil, logger)
	}

	return pluginmgr.NewCompositeOperationProvider(githubProvider, notifyProvider, httpProvider, external)
}
