package application

import (
	"context"

	"github.com/awf-project/cli/internal/domain/ports"
)

// StepOutputFactory supplies two output destinations and a completion callback.
type StepOutputFactory func() (ports.ExecutionOutputWriters, func())

func (s *ExecutionService) stepOutputContext(ctx context.Context) (stepContext context.Context, publish func()) {
	if s.stepOutputFactory != nil {
		writers, finish := s.stepOutputFactory()
		return ports.WithExecutionOutputWriters(ctx, writers), finish
	}
	writers := ports.ExecutionOutputWriters{Stdout: s.stdoutWriter, Stderr: s.stderrWriter}
	return ports.WithExecutionOutputWriters(ctx, writers), func() {}
}
