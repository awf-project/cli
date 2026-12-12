package cli

import (
	"context"
	"errors"

	"github.com/awf-project/cli/internal/domain/ports"
)

var errHTTPSessionInputUnbound = errors.New("HTTP session input is unbound")

type httpSessionInputCapability struct{}

var (
	_ ports.UserInputReader      = (*httpSessionInputCapability)(nil)
	_ ports.UserInputPreflighter = (*httpSessionInputCapability)(nil)
)

func (*httpSessionInputCapability) ReadInput(context.Context) (string, error) {
	return "", errHTTPSessionInputUnbound
}

func (*httpSessionInputCapability) PreflightInput(ctx context.Context) error {
	return ctx.Err()
}
