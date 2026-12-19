package ports

import (
	"context"
	"io"
)

type ExecutionOutputWriters struct {
	Stdout io.Writer
	Stderr io.Writer
}

type executionOutputWritersKey struct{}

func WithExecutionOutputWriters(ctx context.Context, writers ExecutionOutputWriters) context.Context {
	return context.WithValue(ctx, executionOutputWritersKey{}, writers)
}

func ExecutionOutputWritersFromContext(ctx context.Context) ExecutionOutputWriters {
	if ctx == nil {
		return ExecutionOutputWriters{}
	}
	writers, ok := ctx.Value(executionOutputWritersKey{}).(ExecutionOutputWriters)
	if !ok {
		return ExecutionOutputWriters{}
	}
	return writers
}
