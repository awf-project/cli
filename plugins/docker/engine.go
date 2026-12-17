package main

import (
	"context"
	"errors"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const defaultCleanupTimeout = 2250 * time.Millisecond

type EngineService struct {
	client         EngineClient
	cleanupTimeout time.Duration
}

func newEngineService(client EngineClient) *EngineService {
	return &EngineService{client: client, cleanupTimeout: defaultCleanupTimeout}
}

func (s *EngineService) Build(ctx context.Context, request BuildRequest) (BuildResult, error) {
	result, err := s.client.Build(ctx, request)
	if err != nil {
		return BuildResult{}, contextFailureError("build image", ctx, err)
	}
	return result, nil
}

func (s *EngineService) BuildWithOutput(ctx context.Context, request BuildRequest, write sdk.ExecutionOutputWriter) (BuildResult, error) {
	streaming, ok := s.client.(streamingEngineClient)
	if !ok {
		return s.Build(ctx, request)
	}
	result, err := streaming.BuildWithOutput(ctx, request, write)
	if err != nil {
		return BuildResult{}, contextFailureError("build image", ctx, err)
	}
	return result, nil
}

func (s *EngineService) Push(ctx context.Context, request PushRequest) (PushResult, error) {
	result, err := s.client.Push(ctx, request)
	if err != nil {
		return PushResult{}, contextFailureError("push image", ctx, err)
	}
	return result, nil
}

func (s *EngineService) Run(ctx context.Context, request RunRequest) (RunResult, error) { //nolint:gocritic // The frozen service contract accepts the normalized request by value.
	return s.run(ctx, request, nil)
}

func (s *EngineService) RunWithOutput(ctx context.Context, request RunRequest, write sdk.ExecutionOutputWriter) (RunResult, error) { //nolint:gocritic // The streaming counterpart preserves the established request-by-value service contract.
	return s.run(ctx, request, write)
}

func (s *EngineService) run(ctx context.Context, request RunRequest, write sdk.ExecutionOutputWriter) (result RunResult, resultErr error) { //nolint:gocritic // The frozen service contract accepts the normalized request by value.
	runCtx := ctx
	cancel := func() {}
	if request.Timeout.Set && request.Timeout.Duration > 0 {
		runCtx, cancel = context.WithTimeout(ctx, request.Timeout.Duration)
	}
	defer cancel()

	containerID, err := s.client.Create(runCtx, request)
	if err != nil {
		return RunResult{}, contextFailureError("create container", runCtx, err)
	}
	defer func() {
		cleanupErr := s.cleanupRun(containerID, runCtx.Err() != nil)
		if cleanupErr != nil {
			result = RunResult{}
			resultErr = errors.Join(resultErr, cleanupErr)
		}
	}()

	if err = s.client.Start(runCtx, containerID); err != nil {
		return RunResult{}, contextFailureError("start container", runCtx, err)
	}
	var output CapturedOutput
	if streaming, ok := s.client.(streamingEngineClient); ok && write != nil {
		output, err = streaming.CaptureWithOutput(runCtx, containerID, write)
	} else {
		output, err = s.client.Capture(runCtx, containerID)
	}
	if err != nil {
		return RunResult{}, contextFailureError("capture container output", runCtx, err)
	}
	exitCode, err := s.client.Wait(runCtx, containerID)
	if err != nil {
		return RunResult{}, contextFailureError("wait for container", runCtx, err)
	}
	return RunResult{ExitCode: exitCode, Stdout: output.Stdout, Stderr: output.Stderr}, nil
}

func (s *EngineService) Stop(ctx context.Context, request StopRequest) (StopResult, error) {
	if err := s.client.Stop(ctx, request); err != nil {
		return StopResult{}, contextFailureError("stop container", ctx, err)
	}
	return StopResult{OK: true}, nil
}

func (s *EngineService) Inspect(ctx context.Context, request InspectRequest) (InspectResult, error) {
	result, err := s.client.Inspect(ctx, request)
	if err != nil {
		return InspectResult{}, contextFailureError("inspect Docker object", ctx, err)
	}
	return result, nil
}

func (s *EngineService) cleanupRun(containerID string, stop bool) error {
	var cleanupErr error
	if stop {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), s.cleanupTimeout)
		defer cancelStop()
		if err := s.client.Stop(stopCtx, StopRequest{ContainerID: containerID, GraceSeconds: new(1)}); err != nil {
			cleanupErr = errors.Join(cleanupErr, operationFailedError("stop owned container", nil))
		}
	}
	removeCtx, cancelRemove := context.WithTimeout(context.Background(), s.cleanupTimeout)
	defer cancelRemove()
	if err := s.client.Remove(removeCtx, containerID); err != nil {
		cleanupErr = errors.Join(cleanupErr, operationFailedError("remove owned container", nil))
	}
	return cleanupErr
}
