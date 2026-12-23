package main

import (
	"net/http"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifierslack "github.com/awf-project/cli/plugins/notifier-slack"
)

func main() {
	sdk.Serve(notifierslack.NewPlugin(http.DefaultClient, nil))
}
