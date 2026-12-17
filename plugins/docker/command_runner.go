package main

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"time"
)

const outputTruncatedMarker = dockerStreamTruncationMarker

const maxResolvedComposeBytes = 16 << 20

type ComposeRunner interface {
	Run(context.Context, []string) (CapturedOutput, error)
	Close() error
}

type subprocessComposeRunner struct {
	dockerHost string
}

func (runner *subprocessComposeRunner) Run(ctx context.Context, args []string) (CapturedOutput, error) {
	if len(args) == 0 {
		return CapturedOutput{}, exec.ErrNotFound
	}
	stdoutLimit := maxCapturedOutputBytes
	isConfig := len(args) > 4 && args[4] == "config"
	if isConfig {
		stdoutLimit = maxResolvedComposeBytes
	}
	stdout := newBoundedCapture(stdoutLimit, outputTruncatedMarker)
	stderr := newBoundedCapture(maxCapturedOutputBytes, outputTruncatedMarker)
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	if runner.dockerHost != "" {
		command.Env = append(command.Environ(), "DOCKER_HOST="+runner.dockerHost, "DOCKER_CONTEXT=")
	}
	command.WaitDelay = 100 * time.Millisecond
	attachedUp := len(args) > 4 && args[4] == "up" && !slices.Contains(args[5:], "--detach")
	configureComposeCancellation(command, attachedUp)
	command.Stdout = stdout
	command.Stderr = stderr
	err := command.Run()
	if err == nil && isConfig && stdout.stream.truncated {
		return CapturedOutput{}, fmt.Errorf("resolved Compose configuration exceeds %d bytes", maxResolvedComposeBytes)
	}
	if err != nil {
		err = fmt.Errorf("run docker compose: %w", err)
	}
	return CapturedOutput{Stdout: stdout.String(), Stderr: stderr.String()}, err
}

func (*subprocessComposeRunner) Close() error {
	return nil
}

type boundedCapture struct {
	stream boundedStream
}

func newBoundedCapture(limit int, marker string) *boundedCapture {
	return &boundedCapture{stream: boundedStream{
		data:   make([]byte, 0, min(limit, 32<<10)),
		limit:  limit,
		marker: marker,
	}}
}

func (capture *boundedCapture) Write(chunk []byte) (int, error) {
	capture.stream.write(chunk)
	return len(chunk), nil
}

func (capture *boundedCapture) String() string {
	return capture.stream.String()
}
