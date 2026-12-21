package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const safeResolvedCompose = `{"services":{"api":{},"worker":{}}}`

type recordingComposeRunner struct {
	mu      sync.Mutex
	outputs []CapturedOutput
	errs    []error
	calls   [][]string
}

func (r *recordingComposeRunner) Run(_ context.Context, args []string) (CapturedOutput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), args...))
	index := len(r.calls) - 1
	if index >= len(r.outputs) {
		return CapturedOutput{}, r.errAt(index)
	}
	return r.outputs[index], r.errAt(index)
}

func (r *recordingComposeRunner) errAt(index int) error {
	if index < len(r.errs) {
		return r.errs[index]
	}
	return nil
}

func (*recordingComposeRunner) Close() error { return nil }

func TestDockerComposeStartsSelectedServices(t *testing.T) {
	expectedServices := []ComposeService{
		{Service: "api", Name: "stack-api-1", State: "running"},
		{Service: "worker", Name: "stack-worker-1", State: "running"},
	}
	tests := []struct {
		name     string
		output   string
		expected []ComposeService
	}{
		{name: "array", output: `[{"Service":"api","Name":"stack-api-1","State":"running"},{"Service":"worker","Name":"stack-worker-1","State":"running"}]`, expected: expectedServices},
		{name: "consecutive objects", output: "{\"Service\":\"api\",\"Name\":\"stack-api-1\",\"State\":\"running\"}\n{\"Service\":\"worker\",\"Name\":\"stack-worker-1\",\"State\":\"running\"}\n", expected: expectedServices},
		{name: "empty output", output: "", expected: []ComposeService{}},
		{name: "empty array", output: "[]", expected: []ComposeService{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &recordingComposeRunner{outputs: []CapturedOutput{{Stdout: safeResolvedCompose}, {}, {Stdout: test.output}}}
			result, err := newComposeAdapter(runner).ComposeUp(context.Background(), ComposeRequest{
				File: "/workspace/compose.yaml", Services: []string{"api", "worker"}, Detach: true,
			})
			require.NoError(t, err)
			assert.Equal(t, [][]string{
				{"docker", "compose", "-f", "/workspace/compose.yaml", "config", "--format", "json", "api", "worker"},
				{"docker", "compose", "-f", "/workspace/compose.yaml", "up", "--detach", "api", "worker"},
				{"docker", "compose", "-f", "/workspace/compose.yaml", "ps", "--all", "--format", "json", "api", "worker"},
			}, runner.calls)
			assert.Equal(t, test.expected, result.Services)
		})
	}
}

func TestDockerComposeRejectsRestrictedResolvedConfigBeforeUp(t *testing.T) {
	for name, resolved := range map[string]string{
		"privileged":     `{"services":{"api":{"privileged":true}}}`,
		"host network":   `{"services":{"api":{"network_mode":"host"}}}`,
		"external bind":  `{"services":{"api":{"volumes":[{"type":"bind","source":"/"}]}}}`,
		"volume options": `{"services":{"api":{}},"volumes":{"test":{"driver_opts":{"device":"/"}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			runner := &recordingComposeRunner{outputs: []CapturedOutput{{Stdout: resolved}}}
			_, err := newComposeAdapter(runner).ComposeUp(t.Context(), ComposeRequest{File: filepath.Join(root, "compose.yaml"), BindRoots: []string{root}})
			require.ErrorIs(t, err, sdk.ErrInvalidInput)
			require.Len(t, runner.calls, 1)
			assert.Equal(t, "config", runner.calls[0][4])
		})
	}
}

func TestDockerComposeAllowsMissingBindUnderAllowedRoot(t *testing.T) {
	root := t.TempDir()
	request := ComposeRequest{File: filepath.Join(root, "compose.yaml"), BindRoots: []string{root}}
	assert.True(t, composeBindAllowed(filepath.Join(root, "new", "nested"), request))
	assert.False(t, composeBindAllowed(filepath.Join(t.TempDir(), "missing"), request))
	if runtime.GOOS != "windows" {
		link := filepath.Join(root, "dangling")
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), link))
		assert.False(t, composeBindAllowed(filepath.Join(link, "nested"), request))
	}
}

func TestComposeRunnerKeepsConfigLargerThanLogCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture uses a POSIX script")
	}
	installDockerFixture(t, `[ "${2-}" = version ] && exit 0
printf '{"services":{"api":{"x-padding":"'
head -c 1100000 /dev/zero | tr '\000' x
printf '"}}}'`)
	runner := &subprocessComposeRunner{}
	request := ComposeRequest{File: "compose.yaml"}
	output, err := runner.Run(t.Context(), append(composeBaseArgs(request.File), "config", "--format", "json"))
	require.NoError(t, err)
	require.Greater(t, len(output.Stdout), maxCapturedOutputBytes)
	require.NoError(t, validateResolvedCompose(output.Stdout, request))
}

func TestDockerComposeStopsServicesAndVolumes(t *testing.T) {
	runner := &recordingComposeRunner{outputs: []CapturedOutput{{}}}

	result, err := newComposeAdapter(runner).ComposeDown(context.Background(), ComposeRequest{
		File: "/workspace/compose.yaml", Volumes: true,
	})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"docker", "compose", "-f", "/workspace/compose.yaml", "down", "--volumes"}}, runner.calls)
	assert.True(t, result.OK)
}

func TestDockerComposeRejectsUnsafeArguments(t *testing.T) {
	tests := []ComposeRequest{
		{File: "-f", Services: []string{"api"}},
		{File: "compose.yaml; touch /tmp/escaped", Services: []string{"api"}},
		{File: "compose.yaml", Services: []string{"--profile"}},
		{File: "compose.yaml", Services: []string{"api; touch /tmp/escaped"}},
		{File: "", Services: []string{"api"}},
		{File: "compose.yaml", Services: []string{""}},
	}
	for _, request := range tests {
		request := request
		t.Run(request.File+strings.Join(request.Services, "_"), func(t *testing.T) {
			runner := &recordingComposeRunner{}
			result, err := newComposeAdapter(runner).ComposeUp(context.Background(), request)
			assert.Equal(t, ComposeUpResult{}, result)
			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrInvalidInput)
			assert.Empty(t, runner.calls)
		})
	}
}

func TestDockerComposeAttachedUpLetsComposeStopServicesOnCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture uses Unix signals")
	}
	root := t.TempDir()
	ready := filepath.Join(root, "ready")
	stopped := filepath.Join(root, "stopped")
	t.Setenv("COMPOSE_TEST_READY", ready)
	t.Setenv("COMPOSE_TEST_STOPPED", stopped)
	installDockerFixture(t, `[ "${2-}" = version ] && exit 0
case "${4-}" in
config) printf '{"services":{"api":{}}}';;
up)
  trap 'touch "$COMPOSE_TEST_STOPPED"; exit 0' TERM
  touch "$COMPOSE_TEST_READY"
  while :; do sleep 0.1; done;;
*) exit 1;;
esac`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	completed := make(chan error, 1)
	go func() {
		_, err := newComposeAdapter(&subprocessComposeRunner{}).ComposeUp(ctx, ComposeRequest{
			File: filepath.Join(root, "compose.yaml"),
		})
		completed <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 3*time.Second, 5*time.Millisecond)
	cancel()

	select {
	case err := <-completed:
		require.ErrorIs(t, err, context.Canceled)
		require.FileExists(t, stopped)
	case <-time.After(5 * time.Second):
		t.Fatal("attached Compose did not finish its shutdown")
	}
}

func TestDockerComposePreservesCallerCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture uses a POSIX script")
	}
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("AWF_DOCKER_TEST_READY", ready)
	installDockerFixture(t, `sleep 30 & printf '%s' "$!" > "$AWF_DOCKER_TEST_READY"; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	type composeDownOutcome struct {
		result ComposeDownResult
		err    error
	}
	completed := make(chan composeDownOutcome, 1)
	go func() {
		result, err := newComposeAdapter(&subprocessComposeRunner{}).ComposeDown(ctx, ComposeRequest{File: "compose.yaml"})
		completed <- composeDownOutcome{result: result, err: err}
	}()

	var outcome composeDownOutcome
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(ready)
		return err == nil && len(data) > 0
	}, time.Second, 5*time.Millisecond, "Compose fixture did not start its child")
	cancel()

	select {
	case outcome = <-completed:
	case <-time.After(2 * time.Second):
		t.Fatal("ComposeDown did not return promptly after caller cancellation")
	}

	assert.Equal(t, ComposeDownResult{}, outcome.result)
	require.Error(t, outcome.err)
	assert.ErrorIs(t, outcome.err, sdk.ErrOperationFailed)
	assert.ErrorIs(t, outcome.err, context.Canceled)
}

func TestDockerComposeReturnsMissingExecutableFailure(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	result, err := newComposeAdapter(&subprocessComposeRunner{}).ComposeDown(context.Background(), ComposeRequest{File: "compose.yaml"})

	assert.Equal(t, ComposeDownResult{}, result)
	assertComposeFailure(t, err, "docker compose: executable unavailable", t.TempDir(), "compose.yaml", os.Environ()[0])
}

func TestDockerComposeUsesConfiguredEndpoint(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "ambient-context")
	t.Setenv("DOCKER_HOST", "unix:///ambient.sock")
	installDockerFixture(t, `[ "${2-}" = version ] && exit 0
[ "$#" -eq 1 ] && [ "$1" = compose ] && [ "$DOCKER_HOST" = unix:///configured.sock ] && [ -z "$DOCKER_CONTEXT" ]`)
	runner := &subprocessComposeRunner{dockerHost: "unix:///configured.sock"}
	_, err := runner.Run(context.Background(), []string{"docker", "compose"})
	require.NoError(t, err)
}

func TestDockerComposeReturnsNonzeroExitFailure(t *testing.T) {
	runner := &recordingComposeRunner{errs: []error{errors.New("exit status 23: password=secret")}}
	result, err := newComposeAdapter(runner).ComposeDown(context.Background(), ComposeRequest{File: "/secret/project.yaml"})

	assert.Equal(t, ComposeDownResult{}, result)
	assertComposeFailure(t, err, "docker compose: command failed", "/secret/project.yaml", "password=secret", "exit status 23")
}

func TestDockerComposeReturnsMalformedOutputFailure(t *testing.T) {
	tests := []string{
		`{"Service":"api","Name":"stack-api-1"}`,
		`not-json password=secret`,
	}
	for _, output := range tests {
		runner := &recordingComposeRunner{outputs: []CapturedOutput{{Stdout: safeResolvedCompose}, {}, {Stdout: output}}}
		result, err := newComposeAdapter(runner).ComposeUp(context.Background(), ComposeRequest{File: "compose.yaml"})
		assert.Equal(t, ComposeUpResult{}, result)
		assertComposeFailure(t, err, "docker compose: invalid response", output, "compose.yaml", "password=secret")
	}
}

func TestComposeRunnerBoundsCapturedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture uses a POSIX script")
	}
	marker := "[output truncated]"
	capture := newBoundedCapture(maxCapturedOutputBytes, marker)
	atLimit := strings.Repeat("x", maxCapturedOutputBytes)
	written, err := capture.Write([]byte(atLimit))
	require.NoError(t, err)
	assert.Equal(t, len(atLimit), written)
	assert.Equal(t, atLimit, capture.String())
	tests := []struct {
		name   string
		script string
		stream func(CapturedOutput) (string, string)
	}{
		{name: "stdout", script: `head -c 1100000 /dev/zero | tr '\000' x; printf FINAL_STDOUT`, stream: func(output CapturedOutput) (string, string) { return output.Stdout, output.Stderr }},
		{name: "stderr", script: `head -c 1100000 /dev/zero | tr '\000' y >&2; printf FINAL_STDERR >&2`, stream: func(output CapturedOutput) (string, string) { return output.Stderr, output.Stdout }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installDockerFixture(t, test.script)
			output, err := (&subprocessComposeRunner{}).Run(context.Background(), []string{"docker", "compose", "version"})
			require.NoError(t, err)
			bounded, other := test.stream(output)
			assert.LessOrEqual(t, len(bounded), maxCapturedOutputBytes)
			assert.True(t, strings.HasSuffix(bounded, marker))
			assert.Empty(t, other)
		})
	}
}

func assertComposeFailure(t *testing.T, err error, message string, rejected ...string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.Equal(t, message, err.Error())
	for _, value := range rejected {
		assert.NotContains(t, err.Error(), value)
	}
}

func installDockerFixture(t *testing.T, body string) {
	t.Helper()
	directory := t.TempDir()
	temporary := filepath.Join(directory, "docker.tmp")
	executable := filepath.Join(directory, "docker")
	require.NoError(t, os.WriteFile(temporary, []byte("#!/bin/sh\n"+body+"\n"), 0o700))
	require.NoError(t, os.Rename(temporary, executable))
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.CommandContext(context.Background(), executable, "compose", "version") //nolint:gosec // Controlled test fixture verifies that publication produced an executable.
	if strings.Contains(body, "sleep 30") {
		return
	}
	require.NoError(t, cmd.Run())
}
