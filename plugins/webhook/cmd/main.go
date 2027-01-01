package main

import (
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/webhook"
)

func main() {
	sdk.Serve(webhook.NewWebhookPlugin())
}
