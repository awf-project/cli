package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const maxCapturedOutputBytes = 1 << 20

type DockerConfig struct {
	DockerHost       string
	DefaultRegistry  string
	AllowedBindRoots []string
	DefaultTimeout   TimeoutOption
}

type TimeoutOption struct {
	Set      bool
	Duration time.Duration
}

type BuildRequest struct {
	Context    string
	Dockerfile string
	Tag        string
	Target     string
	BuildArgs  map[string]string
}

type BuildResult struct {
	ImageID string
	Tag     string
	Size    int64
}

type PushRequest struct {
	Source       string
	Target       string
	RegistryHost string
}

type PushResult struct {
	Digest string
	Tag    string
}

type RunRequest struct {
	Image   string
	Command []string
	Env     map[string]string
	Binds   []BindMount
	Ports   []PortBinding
	Timeout TimeoutOption
}

type BindMount struct {
	Source      string
	Destination string
	ReadOnly    bool
}

type PortBinding struct {
	HostPort      uint16
	ContainerPort uint16
	Protocol      string
}

type ComposeRequest struct {
	BindRoots []string
	File      string
	Services  []string
	Detach    bool
	Volumes   bool
}

type StopRequest struct {
	ContainerID  string
	GraceSeconds *int
}

type InspectRequest struct {
	Target string
}

type InspectResult struct {
	Info map[string]any
}

type CapturedOutput struct {
	Stdout string
	Stderr string
}

type RunResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

type StopResult struct {
	OK bool
}

type dockerBoundaryError struct {
	message string
	causes  []error
}

func (e *dockerBoundaryError) Error() string   { return e.message }
func (e *dockerBoundaryError) Unwrap() []error { return e.causes }

func invalidInputError(field, reason string) error {
	return &dockerBoundaryError{message: fmt.Sprintf("docker: invalid input: %s: %s", field, reason), causes: []error{sdk.ErrInvalidInput}}
}

func operationFailedError(operation string, cause error) error {
	causes := []error{sdk.ErrOperationFailed}
	if cause != nil {
		causes = append(causes, cause)
	}
	return &dockerBoundaryError{message: "docker: operation failed: " + operation, causes: causes}
}

func contextFailureError(operation string, ctx context.Context, cause error) error { //nolint:revive // Operation-first matches the shared Docker boundary-error constructor convention.
	contextCause := ctx.Err()
	if contextCause == nil && (errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded)) {
		contextCause = cause
	}
	if errors.Is(contextCause, context.DeadlineExceeded) {
		operation += ": " + context.DeadlineExceeded.Error()
	}
	return operationFailedError(operation, contextCause)
}
