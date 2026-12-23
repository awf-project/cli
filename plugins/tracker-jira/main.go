package main

import "github.com/awf-project/cli/pkg/plugin/sdk"

func main() {
	sdk.Serve(&jiraPlugin{BasePlugin: sdk.BasePlugin{
		PluginName:    "tracker-jira",
		PluginVersion: "1.0.0",
	}})
}
