package main

import (
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/eval"
)

func main() {
	sdk.Serve(eval.NewEvalPlugin())
}
