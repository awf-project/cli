package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type pluginEngineFake struct {
	buildRequests   []BuildRequest
	pushRequests    []PushRequest
	runRequests     []RunRequest
	stopRequests    []StopRequest
	inspectRequests []InspectRequest
	removed         []string
	events          *[]string
	buildErr        error
	createErr       error
	captureErr      error
	waitErr         error
	waitCode        int
	output          CapturedOutput
	closeErr        error
	start           func(context.Context, string) error
	streamOutput    sdk.ExecutionOutputWriter
}

func (f *pluginEngineFake) Build(_ context.Context, request BuildRequest) (BuildResult, error) {
	f.buildRequests = append(f.buildRequests, request)
	if f.buildErr != nil {
		return BuildResult{}, f.buildErr
	}
	return BuildResult{ImageID: "sha256:built", Tag: request.Tag, Size: 42}, nil
}

func (f *pluginEngineFake) BuildWithOutput(ctx context.Context, request BuildRequest, write sdk.ExecutionOutputWriter) (BuildResult, error) {
	if write != nil {
		write(sdk.ExecutionOutput{Stream: sdk.ExecutionOutputStreamStdout, Data: []byte("build progress")})
	}
	return f.Build(ctx, request)
}

func (f *pluginEngineFake) Push(_ context.Context, request PushRequest) (PushResult, error) {
	f.pushRequests = append(f.pushRequests, request)
	return PushResult{Digest: "sha256:pushed", Tag: request.Target}, nil
}

func (f *pluginEngineFake) Create(ctx context.Context, request RunRequest) (string, error) {
	f.runRequests = append(f.runRequests, request)
	var empty string
	if f.createErr != nil {
		return empty, f.createErr
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return fmt.Sprintf("container-%d", len(f.runRequests)), nil
}

func (f *pluginEngineFake) Start(ctx context.Context, containerID string) error {
	if f.start != nil {
		return f.start(ctx, containerID)
	}
	return ctx.Err()
}

func (f *pluginEngineFake) Capture(ctx context.Context, _ string) (CapturedOutput, error) {
	if f.captureErr != nil {
		return CapturedOutput{}, f.captureErr
	}
	if err := ctx.Err(); err != nil {
		return CapturedOutput{}, err
	}
	return f.output, nil
}

func (f *pluginEngineFake) CaptureWithOutput(ctx context.Context, id string, write sdk.ExecutionOutputWriter) (CapturedOutput, error) {
	f.streamOutput = write
	if write != nil {
		write(sdk.ExecutionOutput{Stream: sdk.ExecutionOutputStreamStdout, Data: []byte("run stdout")})
		write(sdk.ExecutionOutput{Stream: sdk.ExecutionOutputStreamStderr, Data: []byte("run stderr")})
	}
	return f.Capture(ctx, id)
}

func (f *pluginEngineFake) Wait(ctx context.Context, _ string) (int, error) {
	if f.waitErr != nil {
		return 0, f.waitErr
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return f.waitCode, nil
}

func (f *pluginEngineFake) Stop(_ context.Context, request StopRequest) error {
	f.stopRequests = append(f.stopRequests, request)
	return nil
}

func (f *pluginEngineFake) Remove(_ context.Context, id string) error {
	f.removed = append(f.removed, id)
	return nil
}

func (f *pluginEngineFake) Inspect(_ context.Context, request InspectRequest) (InspectResult, error) {
	f.inspectRequests = append(f.inspectRequests, request)
	return InspectResult{Info: map[string]any{"target": request.Target}}, nil
}

func (f *pluginEngineFake) Close() error {
	if f.events != nil {
		*f.events = append(*f.events, "engine.close")
	}
	return f.closeErr
}

type pluginComposeFake struct {
	calls     [][]string
	events    *[]string
	runErr    error
	closeErr  error
	stderr    string
	malformed bool
}

func (f *pluginComposeFake) Run(ctx context.Context, args []string) (CapturedOutput, error) {
	f.calls = append(f.calls, slices.Clone(args))
	if err := ctx.Err(); err != nil {
		return CapturedOutput{Stderr: f.stderr}, err
	}
	if f.runErr != nil {
		return CapturedOutput{Stderr: f.stderr}, f.runErr
	}
	if f.malformed {
		return CapturedOutput{Stdout: "{"}, nil
	}
	if slices.Contains(args, "config") {
		return CapturedOutput{Stdout: safeResolvedCompose}, nil
	}
	if slicesContainSequence(args, "--format", "json") {
		return CapturedOutput{Stdout: `[{"Service":"web","Name":"fixture-web-1","State":"running"}]`}, nil
	}
	return CapturedOutput{}, nil
}

func slicesContainSequence(values []string, first, second string) bool {
	for index := 0; index+1 < len(values); index++ {
		if values[index] == first && values[index+1] == second {
			return true
		}
	}
	return false
}

func (f *pluginComposeFake) Close() error {
	if f.events != nil {
		*f.events = append(*f.events, "compose.close")
	}
	return f.closeErr
}

func newInitializedPlugin(t *testing.T, engine *pluginEngineFake, compose *pluginComposeFake, config map[string]any) *DockerPlugin {
	t.Helper()
	plugin := newDockerPlugin(
		func(_ context.Context, _ DockerConfig) (EngineClient, error) { return engine, nil },
		func(_ DockerConfig) (ComposeRunner, error) { return compose, nil },
	)
	require.NoError(t, plugin.Init(context.Background(), config))
	t.Cleanup(func() { _ = plugin.Shutdown(context.Background()) })
	return plugin
}

func dockerPluginFixture(t *testing.T) (string, map[string]any) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services: {}\n"), 0o600))
	roots, err := json.Marshal([]string{t.TempDir()})
	require.NoError(t, err)
	return root, map[string]any{
		"docker_host":        "unix:///run/docker-test.sock",
		"default_registry":   "registry.example.test",
		"allowed_bind_roots": string(roots),
		"default_timeout":    30,
	}
}

func TestDockerPluginAdvertisesOperationsAndSchemas(t *testing.T) {
	plugin := newDockerPlugin(nil, nil)
	want := []string{"build", "push", "run", "stop", "compose_up", "compose_down", "inspect"}
	assert.Equal(t, want, plugin.Operations())

	centralized := dockerOperationSchemas()
	for _, name := range want {
		metadata, ok := plugin.GetOperationSchema(name)
		require.True(t, ok, name)
		assert.Equal(t, centralized["docker."+name], metadata, name)
	}
	metadata, ok := plugin.GetOperationSchema("docker.run")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, metadata)
}

func TestDockerPluginDispatchesEveryOperation(t *testing.T) {
	root, config := dockerPluginFixture(t)
	engine := &pluginEngineFake{output: CapturedOutput{Stdout: "run stdout", Stderr: "run stderr"}}
	compose := &pluginComposeFake{}
	plugin := newInitializedPlugin(t, engine, compose, config)

	tests := []struct {
		name   string
		inputs map[string]any
		check  func(*testing.T, *sdk.OperationResult)
	}{
		{name: "build", inputs: map[string]any{"context": ".", "tag": "demo:latest", "working_dir": root}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, "sha256:built", result.Data["image_id"])
		}},
		{name: "push", inputs: map[string]any{"tag": "demo:latest"}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, "sha256:pushed", result.Data["digest"])
		}},
		{name: "run", inputs: map[string]any{"image": "demo:latest", "working_dir": root}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, "run stdout", result.Output)
			assert.EqualValues(t, 0, result.Data["exit_code"])
		}},
		{name: "stop", inputs: map[string]any{"container_id": "container-1"}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, true, result.Data["ok"])
		}},
		{name: "compose_up", inputs: map[string]any{"working_dir": root, "services": []string{"web"}, "detach": true}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.NotEmpty(t, result.Data["services"])
		}},
		{name: "compose_down", inputs: map[string]any{"working_dir": root, "volumes": true}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, true, result.Data["ok"])
		}},
		{name: "inspect", inputs: map[string]any{"target": "container-1"}, check: func(t *testing.T, result *sdk.OperationResult) {
			assert.Equal(t, "container-1", result.Data["info"].(map[string]any)["target"])
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := plugin.HandleOperation(context.Background(), test.name, test.inputs)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			test.check(t, result)
		})
	}
	require.Len(t, engine.buildRequests, 1)
	require.Len(t, engine.pushRequests, 1)
	require.Len(t, engine.runRequests, 1)
	require.Len(t, engine.stopRequests, 1)
	require.Len(t, engine.inspectRequests, 1)
	require.Len(t, compose.calls, 4)
}

func TestDockerPluginRegistersDockerRunStep(t *testing.T) {
	root, config := dockerPluginFixture(t)
	plugin := newInitializedPlugin(t, &pluginEngineFake{}, &pluginComposeFake{}, config)
	assert.Equal(t, []sdk.StepTypeInfo{{Name: "run", Description: "Run a Docker container"}, {Name: "docker_run", Description: "Run a Docker container (legacy alias)"}}, plugin.StepTypes())

	result, err := plugin.ExecuteStep(context.Background(), sdk.StepExecuteRequest{
		StepName: "ambiguous", StepType: "docker.run", Inputs: map[string]any{"image": "demo:latest", "working_dir": root},
	})
	assert.Equal(t, sdk.StepExecuteResult{}, result)
	assert.ErrorIs(t, err, sdk.ErrInvalidInput)
}

func TestDockerPluginDockerRunStepUsesSharedRunBehavior(t *testing.T) {
	root, config := dockerPluginFixture(t)
	engine := &pluginEngineFake{waitCode: 23, output: CapturedOutput{Stdout: "bounded stdout", Stderr: "bounded stderr"}}
	plugin := newInitializedPlugin(t, engine, &pluginComposeFake{}, config)
	inputs := map[string]any{
		"image": "demo:latest", "command": []string{"printf", "ok"},
		"env": map[string]any{"MODE": "test"}, "volumes": []string{root + ":/workspace:ro"},
		"ports": []string{"8080:80/tcp"}, "timeout": 0, "working_dir": root,
	}

	operationResult, err := plugin.HandleOperation(context.Background(), "run", inputs)
	require.NoError(t, err)
	require.NotNil(t, operationResult)
	assert.False(t, operationResult.Success)
	assert.Equal(t, "bounded stdout", operationResult.Output)
	assert.Equal(t, "docker run exited non-zero", operationResult.Error)
	assert.EqualValues(t, 23, operationResult.Data["exit_code"])

	stepResult, err := plugin.ExecuteStep(context.Background(), sdk.StepExecuteRequest{StepName: "run", StepType: "docker_run", Inputs: inputs})
	require.NoError(t, err)
	assert.Equal(t, "bounded stdout", stepResult.Output)
	assert.Equal(t, int32(23), stepResult.ExitCode)
	assert.EqualValues(t, 23, stepResult.Data["exit_code"])
	assert.Equal(t, "bounded stdout", stepResult.Data["stdout"])
	assert.Equal(t, "bounded stderr", stepResult.Data["stderr"])
	require.Len(t, engine.runRequests, 2)
	assert.True(t, reflect.DeepEqual(engine.runRequests[0], engine.runRequests[1]))
	assert.Equal(t, TimeoutOption{Set: true}, engine.runRequests[0].Timeout)
	assert.Equal(t, map[string]string{"MODE": "test"}, engine.runRequests[0].Env)
	assert.Equal(t, []BindMount{{Source: root, Destination: "/workspace", ReadOnly: true}}, engine.runRequests[0].Binds)
	assert.Equal(t, []PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}, engine.runRequests[0].Ports)
	assert.Equal(t, []string{"container-1", "container-2"}, engine.removed)

	canceled, cancel := context.WithCancel(context.Background())
	engine.start = func(ctx context.Context, _ string) error {
		cancel()
		return ctx.Err()
	}
	zero, err := plugin.ExecuteStep(canceled, sdk.StepExecuteRequest{StepType: "docker_run", Inputs: map[string]any{"image": "demo:latest", "working_dir": root}})
	assert.Equal(t, sdk.StepExecuteResult{}, zero)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "container-3", engine.removed[len(engine.removed)-1])
}

func TestDockerPluginStreamsRunThroughOperationAndStepEntryPoints(t *testing.T) {
	root, config := dockerPluginFixture(t)
	engine := &pluginEngineFake{waitCode: 23, output: CapturedOutput{Stdout: "run stdout", Stderr: "run stderr"}}
	plugin := newInitializedPlugin(t, engine, &pluginComposeFake{}, config)
	buildInputs := map[string]any{"context": ".", "tag": "demo:latest", "working_dir": root}

	var buildOutput []sdk.ExecutionOutput
	buildResult, err := plugin.HandleOperationStream(context.Background(), "build", buildInputs, func(output sdk.ExecutionOutput) {
		buildOutput = append(buildOutput, output)
	})
	require.NoError(t, err)
	require.NotNil(t, buildResult)
	assert.True(t, buildResult.Success)
	assert.Equal(t, map[string]any{"image_id": "sha256:built", "tag": "demo:latest", "size": int64(42)}, buildResult.Data)
	require.Equal(t, []sdk.ExecutionOutput{{Stream: sdk.ExecutionOutputStreamStdout, Data: []byte("build progress")}}, buildOutput)
	require.Len(t, engine.buildRequests, 1)
	assert.Equal(t, filepath.Join(root, "."), engine.buildRequests[0].Context)
	assert.Equal(t, "demo:latest", engine.buildRequests[0].Tag)

	inputs := map[string]any{"image": "demo:latest", "working_dir": root}

	var operationOutput []sdk.ExecutionOutput
	operationResult, err := plugin.HandleOperationStream(context.Background(), "run", inputs, func(output sdk.ExecutionOutput) {
		operationOutput = append(operationOutput, output)
	})
	require.NoError(t, err)
	require.NotNil(t, operationResult)
	assert.False(t, operationResult.Success)
	assert.Equal(t, "run stdout", operationResult.Output)
	assert.EqualValues(t, 23, operationResult.Data["exit_code"])

	var stepOutput []sdk.ExecutionOutput
	stepResult, err := plugin.ExecuteStepStream(context.Background(), sdk.StepExecuteRequest{StepType: "docker_run", Inputs: inputs}, func(output sdk.ExecutionOutput) {
		stepOutput = append(stepOutput, output)
	})
	require.NoError(t, err)
	assert.Equal(t, int32(23), stepResult.ExitCode)
	assert.Equal(t, "run stdout", stepResult.Output)
	assert.Equal(t, operationOutput, stepOutput)
	require.Len(t, operationOutput, 2)
	assert.Equal(t, sdk.ExecutionOutputStreamStdout, operationOutput[0].Stream)
	assert.Equal(t, sdk.ExecutionOutputStreamStderr, operationOutput[1].Stream)
	assert.Equal(t, []string{"container-1", "container-2"}, engine.removed)
}

func TestDockerPluginStreamingRunCancellationCleansUpOwnedContainer(t *testing.T) {
	root, config := dockerPluginFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	engine := &pluginEngineFake{}
	engine.start = func(startCtx context.Context, _ string) error {
		cancel()
		return startCtx.Err()
	}
	plugin := newInitializedPlugin(t, engine, &pluginComposeFake{}, config)

	result, err := plugin.HandleOperationStream(ctx, "run", map[string]any{"image": "demo:latest", "working_dir": root}, func(sdk.ExecutionOutput) {})

	assert.Nil(t, result)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"container-1"}, engine.removed)
}

func TestDockerPluginReturnsStableFailures(t *testing.T) {
	root, config := dockerPluginFixture(t)
	config["default_registry"] = "registry-config-secret"
	daemonSecret := "daemon-secret-response"
	composeSecret := "compose-secret-stderr"
	engine := &pluginEngineFake{buildErr: errors.New(daemonSecret), captureErr: errors.New(daemonSecret)}
	compose := &pluginComposeFake{runErr: errors.New(composeSecret), stderr: composeSecret}
	plugin := newInitializedPlugin(t, engine, compose, config)
	var bindRoots []string
	require.NoError(t, json.Unmarshal([]byte(config["allowed_bind_roots"].(string)), &bindRoots))
	secretInputs := map[string]any{
		"image": "demo:latest", "env": map[string]any{"TOKEN": "environment-secret-value"},
		"volumes": []string{root + ":/private/mount/path"}, "working_dir": root,
	}

	tests := []struct {
		name        string
		call        func() (any, error)
		want        error
		wantContext error
	}{
		{name: "unknown operation", call: func() (any, error) { return plugin.HandleOperation(context.Background(), "missing", nil) }, want: sdk.ErrInvalidInput},
		{name: "invalid input", call: func() (any, error) { return plugin.HandleOperation(context.Background(), "run", map[string]any{}) }, want: sdk.ErrInvalidInput},
		{name: "bind root does not authorize a build directory", call: func() (any, error) {
			return plugin.HandleOperation(context.Background(), "build", map[string]any{"context": ".", "tag": "demo:latest", "working_dir": bindRoots[0]})
		}, want: sdk.ErrInvalidInput},
		{name: "host address is not silently discarded", call: func() (any, error) {
			return plugin.HandleOperation(context.Background(), "run", map[string]any{"image": "demo:latest", "ports": []string{"127.0.0.1:8080:80"}})
		}, want: sdk.ErrInvalidInput},
		{name: "adapter failure", call: func() (any, error) {
			return plugin.HandleOperation(context.Background(), "build", map[string]any{"context": ".", "tag": "demo:latest", "working_dir": root})
		}, want: sdk.ErrOperationFailed},
		{name: "run failure", call: func() (any, error) { return plugin.HandleOperation(context.Background(), "run", secretInputs) }, want: sdk.ErrOperationFailed},
		{name: "compose failure", call: func() (any, error) {
			return plugin.HandleOperation(context.Background(), "compose_down", map[string]any{"working_dir": root})
		}, want: sdk.ErrOperationFailed},
		{name: "malformed compose result", call: func() (any, error) {
			compose.runErr = nil
			compose.malformed = true
			defer func() {
				compose.runErr = errors.New(composeSecret)
				compose.malformed = false
			}()
			return plugin.HandleOperation(context.Background(), "compose_up", map[string]any{"working_dir": root})
		}, want: sdk.ErrOperationFailed},
		{name: "cancellation", call: func() (any, error) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return plugin.HandleOperation(ctx, "run", map[string]any{"image": "demo:latest", "working_dir": root})
		}, want: sdk.ErrOperationFailed, wantContext: context.Canceled},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value, err := test.call()
			assert.Nil(t, value)
			assert.ErrorIs(t, err, test.want)
			if test.wantContext != nil {
				assert.ErrorIs(t, err, test.wantContext)
			}
			serialized := fmt.Sprintf("%v %#v", err, value)
			for _, secret := range []string{"registry-config-secret", "environment-secret-value", "unix:///run/docker-test.sock", "/private/mount/path", daemonSecret, composeSecret} {
				assert.NotContains(t, serialized, secret)
			}
		})
	}

	t.Run("lifecycle ownership", func(t *testing.T) {
		var events []string
		ownedEngine := &pluginEngineFake{events: &events, closeErr: errors.New("engine close")}
		ownedCompose := &pluginComposeFake{events: &events, closeErr: errors.New("compose close")}
		opens := 0
		lifecycle := newDockerPlugin(
			func(_ context.Context, got DockerConfig) (EngineClient, error) {
				opens++
				assert.Equal(t, "registry-config-secret", got.DefaultRegistry)
				return ownedEngine, nil
			},
			func(_ DockerConfig) (ComposeRunner, error) { opens++; return ownedCompose, nil },
		)
		require.NoError(t, lifecycle.Init(context.Background(), config))
		assert.Equal(t, 2, opens)
		shutdownErr := lifecycle.Shutdown(context.Background())
		assert.ErrorContains(t, shutdownErr, "compose close")
		assert.ErrorContains(t, shutdownErr, "engine close")
		assert.Equal(t, []string{"compose.close", "engine.close"}, events)
		assert.NoError(t, lifecycle.Shutdown(context.Background()))
		assert.Equal(t, []string{"compose.close", "engine.close"}, events)
	})

	t.Run("failed initialization", func(t *testing.T) {
		var events []string
		candidate := &pluginEngineFake{events: &events}
		rejectedRunner := &pluginComposeFake{events: &events}
		lifecycle := newDockerPlugin(
			func(_ context.Context, _ DockerConfig) (EngineClient, error) { return candidate, nil },
			func(_ DockerConfig) (ComposeRunner, error) { return rejectedRunner, errors.New("runner unavailable") },
		)
		err := lifecycle.Init(context.Background(), config)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.Equal(t, []string{"engine.close"}, events)
		assert.NoError(t, lifecycle.Shutdown(context.Background()))
		assert.Equal(t, []string{"engine.close"}, events)
	})

	t.Run("configuration validates before opening resources", func(t *testing.T) {
		opens := 0
		lifecycle := newDockerPlugin(
			func(_ context.Context, _ DockerConfig) (EngineClient, error) {
				opens++
				return &pluginEngineFake{}, nil
			},
			func(_ DockerConfig) (ComposeRunner, error) { opens++; return &pluginComposeFake{}, nil },
		)
		err := lifecycle.Init(context.Background(), map[string]any{"default_timeout": -1})
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.Equal(t, 0, opens)
	})

	t.Run("initialization serializes publication and ownership", func(t *testing.T) {
		var mu sync.Mutex
		engineOpens := 0
		composeOpens := 0
		engineOpened := make(chan struct{})
		releaseEngine := make(chan struct{})
		defer func() {
			select {
			case <-releaseEngine:
			default:
				close(releaseEngine)
			}
		}()
		candidate := &pluginEngineFake{}
		lifecycle := newDockerPlugin(
			func(_ context.Context, _ DockerConfig) (EngineClient, error) {
				mu.Lock()
				engineOpens++
				mu.Unlock()
				close(engineOpened)
				<-releaseEngine
				return candidate, nil
			},
			func(_ DockerConfig) (ComposeRunner, error) {
				mu.Lock()
				composeOpens++
				mu.Unlock()
				return &pluginComposeFake{}, nil
			},
		)
		initDone := make(chan error, 2)
		go func() { initDone <- lifecycle.Init(context.Background(), config) }()
		select {
		case <-engineOpened:
		case <-time.After(time.Second):
			t.Fatal("engine factory was not called")
		}

		result, err := lifecycle.HandleOperation(context.Background(), "build", map[string]any{"context": ".", "tag": "demo:latest", "working_dir": root})
		assert.Nil(t, result)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)

		go func() { initDone <- lifecycle.Init(context.Background(), config) }()
		close(releaseEngine)
		assert.NoError(t, <-initDone)
		assert.NoError(t, <-initDone)
		mu.Lock()
		assert.Equal(t, 1, engineOpens)
		assert.Equal(t, 1, composeOpens)
		mu.Unlock()
		assert.NoError(t, lifecycle.Shutdown(context.Background()))

		var failedEvents []string
		unowned := &pluginEngineFake{events: &failedEvents}
		composeCalled := 0
		failedOpen := newDockerPlugin(
			func(_ context.Context, _ DockerConfig) (EngineClient, error) {
				return unowned, errors.New("engine unavailable")
			},
			func(_ DockerConfig) (ComposeRunner, error) { composeCalled++; return &pluginComposeFake{}, nil },
		)
		err = failedOpen.Init(context.Background(), config)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.Equal(t, 0, composeCalled)
		assert.Empty(t, failedEvents)
		assert.NoError(t, failedOpen.Shutdown(context.Background()))
		assert.Empty(t, failedEvents)
	})

	assert.NotContains(t, fmt.Sprintf("%v %v", engine.buildRequests, compose.calls), daemonSecret)
}

func TestDockerPluginInitializesAndShutsDownResources(t *testing.T) {
	_, validConfig := dockerPluginFixture(t)
	var events []string
	engine := &pluginEngineFake{events: &events}
	compose := &pluginComposeFake{events: &events}
	plugin := newDockerPlugin(
		func(_ context.Context, _ DockerConfig) (EngineClient, error) { return engine, nil },
		func(_ DockerConfig) (ComposeRunner, error) { return compose, nil },
	)

	require.NoError(t, plugin.Init(context.Background(), validConfig))
	result, err := plugin.HandleOperation(context.Background(), "inspect", map[string]any{"target": "container-1"})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "container-1", result.Data["info"].(map[string]any)["target"])
	require.NoError(t, plugin.Shutdown(context.Background()))
	require.NoError(t, plugin.Shutdown(context.Background()))
	assert.Equal(t, []string{"compose.close", "engine.close"}, events)

	for _, test := range []struct {
		name   string
		config map[string]any
	}{
		{name: "docker host", config: map[string]any{"docker_host": 7}},
		{name: "default registry", config: map[string]any{"default_registry": true}},
		{name: "timeout", config: map[string]any{"default_timeout": -1}},
		{name: "allowed bind roots wrong type", config: map[string]any{"allowed_bind_roots": 7}},
		{name: "allowed bind roots unsafe", config: map[string]any{"allowed_bind_roots": `["relative"]`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			opens := 0
			candidate := newDockerPlugin(
				func(_ context.Context, _ DockerConfig) (EngineClient, error) {
					opens++
					return &pluginEngineFake{}, nil
				},
				func(_ DockerConfig) (ComposeRunner, error) { opens++; return &pluginComposeFake{}, nil },
			)
			err := candidate.Init(context.Background(), test.config)
			assert.ErrorIs(t, err, sdk.ErrInvalidInput)
			assert.Equal(t, 0, opens)
			_, _, _, _, initialized := candidate.dependencies()
			assert.False(t, initialized)
		})
	}

	rollbackEvents := []string{}
	rollback := newDockerPlugin(
		func(_ context.Context, _ DockerConfig) (EngineClient, error) {
			return &pluginEngineFake{events: &rollbackEvents}, nil
		},
		func(_ DockerConfig) (ComposeRunner, error) { return nil, errors.New("private compose transport") },
	)
	err = rollback.Init(context.Background(), validConfig)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.NotContains(t, err.Error(), "private compose transport")
	assert.Equal(t, []string{"engine.close"}, rollbackEvents)
	_, _, _, _, initialized := rollback.dependencies()
	assert.False(t, initialized)

	closeEvents := []string{}
	closeFailure := newDockerPlugin(
		func(_ context.Context, _ DockerConfig) (EngineClient, error) {
			return &pluginEngineFake{events: &closeEvents, closeErr: errors.New("private engine endpoint")}, nil
		},
		func(_ DockerConfig) (ComposeRunner, error) {
			return &pluginComposeFake{events: &closeEvents, closeErr: errors.New("private compose endpoint")}, nil
		},
	)
	require.NoError(t, closeFailure.Init(context.Background(), validConfig))
	err = closeFailure.Shutdown(context.Background())
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.NotContains(t, err.Error(), "private engine endpoint")
	assert.NotContains(t, err.Error(), "private compose endpoint")
	assert.Equal(t, []string{"compose.close", "engine.close"}, closeEvents)
	require.NoError(t, closeFailure.Shutdown(context.Background()))
	assert.Equal(t, []string{"compose.close", "engine.close"}, closeEvents)
}

func TestDockerPluginRejectsUseOutsideLifecycle(t *testing.T) {
	plugin := newDockerPlugin(
		func(_ context.Context, _ DockerConfig) (EngineClient, error) { return &pluginEngineFake{}, nil },
		func(_ DockerConfig) (ComposeRunner, error) { return &pluginComposeFake{}, nil },
	)
	assertUnavailable := func(t *testing.T) {
		t.Helper()
		operationResult, err := plugin.HandleOperation(context.Background(), "inspect", map[string]any{"target": "container-1"})
		assert.Nil(t, operationResult)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)

		stepResult, err := plugin.ExecuteStep(context.Background(), sdk.StepExecuteRequest{
			StepType: "docker_run",
			Inputs:   map[string]any{"image": "demo:latest"},
		})
		assert.Equal(t, sdk.StepExecuteResult{}, stepResult)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	}

	assertUnavailable(t)
	require.NoError(t, plugin.Init(context.Background(), nil))
	require.NoError(t, plugin.Shutdown(context.Background()))
	assertUnavailable(t)
}

type dockerPluginClient struct {
	goplugin.NetRPCUnsupportedPlugin
}

type dockerPluginClientBundle struct {
	plugin pluginv1.PluginServiceClient
}

func (*dockerPluginClient) GRPCServer(*goplugin.GRPCBroker, *grpc.Server) error {
	return errors.New("host-side plugin cannot serve")
}

func (*dockerPluginClient) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return &dockerPluginClientBundle{plugin: pluginv1.NewPluginServiceClient(conn)}, nil
}

func TestDockerPluginMainServesSDKProcess(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "awf-plugin-docker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	build.Dir = "."
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoError(t, os.Chmod(binary, 0o755)) //nolint:gosec // Test fixture must be executable before the go-plugin host starts it.

	processContext, cancelProcess := context.WithCancel(t.Context())
	defer cancelProcess()
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  sdk.Handshake,
		Plugins:          goplugin.PluginSet{"awf-plugin": &dockerPluginClient{}},
		Cmd:              exec.CommandContext(processContext, binary), //nolint:gosec // Test executes the binary built into its private temporary directory.
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
	})
	t.Cleanup(client.Kill)

	rpcClient, err := client.Client()
	require.NoError(t, err)
	dispensed, err := rpcClient.Dispense("awf-plugin")
	require.NoError(t, err)
	bundle, ok := dispensed.(*dockerPluginClientBundle)
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	info, err := bundle.plugin.GetInfo(ctx, &pluginv1.GetInfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, "docker", info.Name)
	assert.Equal(t, "1.0.0", info.Version)
	_, err = bundle.plugin.Init(ctx, &pluginv1.InitRequest{Config: map[string][]byte{"default_timeout": []byte(`30`)}})
	require.NoError(t, err)
	_, err = bundle.plugin.Shutdown(ctx, &pluginv1.ShutdownRequest{})
	require.NoError(t, err)

	require.NoError(t, rpcClient.Close())
	require.Eventually(t, client.Exited, 5*time.Second, 10*time.Millisecond)
}
