package main

import (
	"net/http"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifierdiscord "github.com/awf-project/cli/plugins/notifier-discord"
)

func main() {
	sdk.Serve(notifierdiscord.NewPlugin(http.DefaultClient, nil))
}
