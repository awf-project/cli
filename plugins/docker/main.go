package main

import "github.com/awf-project/cli/pkg/plugin/sdk"

func main() {
	sdk.Serve(newDockerPlugin(
		newEngineClient,
		func(config DockerConfig) (ComposeRunner, error) {
			return &subprocessComposeRunner{dockerHost: config.DockerHost}, nil
		},
	))
}
