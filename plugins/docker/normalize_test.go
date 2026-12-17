package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerOperationSchemasDescribeSupportedContracts(t *testing.T) {
	t.Parallel()

	expectedOperationNames := []string{
		"docker.build",
		"docker.push",
		"docker.run",
		"docker.stop",
		"docker.compose_up",
		"docker.compose_down",
		"docker.inspect",
	}

	type field struct {
		name     string
		typeName string
		required bool
	}
	tests := map[string]struct {
		inputs  []field
		outputs []field
	}{
		operationBuild: {
			inputs: []field{
				{"context", sdk.InputTypeString, true},
				{"tag", sdk.InputTypeString, true},
				{"dockerfile", sdk.InputTypeString, false},
				{"target", sdk.InputTypeString, false},
				{"build_args", sdk.InputTypeObject, false},
				{"working_dir", sdk.InputTypeString, false},
			},
			outputs: []field{{"image_id", sdk.InputTypeString, false}, {"tag", sdk.InputTypeString, false}, {"size", sdk.InputTypeInteger, false}},
		},
		operationPush: {
			inputs:  []field{{"tag", sdk.InputTypeString, true}, {"registry", sdk.InputTypeString, false}},
			outputs: []field{{"digest", sdk.InputTypeString, false}, {"tag", sdk.InputTypeString, false}},
		},
		operationRun: {
			inputs: []field{
				{"image", sdk.InputTypeString, true},
				{"command", sdk.InputTypeString, false},
				{"argv", sdk.InputTypeArray, false},
				{"env", sdk.InputTypeObject, false},
				{"volumes", sdk.InputTypeArray, false},
				{"ports", sdk.InputTypeArray, false},
				{"timeout", sdk.InputTypeInteger, false},
				{"working_dir", sdk.InputTypeString, false},
			},
			outputs: []field{{"exit_code", sdk.InputTypeInteger, false}, {"stdout", sdk.InputTypeString, false}, {"stderr", sdk.InputTypeString, false}},
		},
		operationStop: {
			inputs:  []field{{"container_id", sdk.InputTypeString, true}, {"timeout", sdk.InputTypeInteger, false}},
			outputs: []field{{"ok", sdk.InputTypeBoolean, false}},
		},
		operationComposeUp: {
			inputs: []field{
				{"file", sdk.InputTypeString, false},
				{"services", sdk.InputTypeArray, false},
				{"detach", sdk.InputTypeBoolean, false},
				{"working_dir", sdk.InputTypeString, false},
			},
			outputs: []field{{"services", sdk.InputTypeArray, false}},
		},
		operationComposeDown: {
			inputs: []field{
				{"file", sdk.InputTypeString, false},
				{"volumes", sdk.InputTypeBoolean, false},
				{"working_dir", sdk.InputTypeString, false},
			},
			outputs: []field{{"ok", sdk.InputTypeBoolean, false}},
		},
		operationInspect: {
			inputs:  []field{{"target", sdk.InputTypeString, true}},
			outputs: []field{{"info", sdk.InputTypeObject, false}},
		},
	}

	schemas := dockerOperationSchemas()
	require.Len(t, schemas, len(tests))
	actualOperationNames := make([]string, 0, len(schemas))
	for operation := range schemas {
		actualOperationNames = append(actualOperationNames, operation)
	}
	assert.ElementsMatch(t, expectedOperationNames, actualOperationNames)
	for operation, expected := range tests {
		operation := operation
		expected := expected
		t.Run(operation, func(t *testing.T) {
			schema, ok := schemas[operation]
			require.True(t, ok)
			require.NotEmpty(t, schema.Description)

			actualInputs := make([]field, 0, len(schema.Inputs))
			for _, input := range schema.Inputs {
				actualInputs = append(actualInputs, field{input.Name, input.Type, input.Required})
			}
			actualOutputs := make([]field, 0, len(schema.Outputs))
			for _, output := range schema.Outputs {
				actualOutputs = append(actualOutputs, field{output.Name, output.Type, false})
			}
			assert.ElementsMatch(t, expected.inputs, actualInputs)
			assert.ElementsMatch(t, expected.outputs, actualOutputs)
		})
	}
}

func TestDockerInputsRejectInvalidValues(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services: {}\n"), 0o600))

	allowedRoots, err := json.Marshal([]string{root})
	require.NoError(t, err)
	config, err := normalizeDockerConfig(map[string]any{
		"docker_host":        "unix:///var/run/docker.sock",
		"default_registry":   "registry.example.test",
		"allowed_bind_roots": string(allowedRoots),
		"default_timeout":    300,
	})
	require.NoError(t, err)
	assert.Equal(t, "unix:///var/run/docker.sock", config.DockerHost)
	assert.Equal(t, "registry.example.test", config.DefaultRegistry)
	assert.Equal(t, TimeoutOption{Set: true, Duration: 300 * time.Second}, config.DefaultTimeout)

	build, err := normalizeBuildRequest(map[string]any{
		"context": ".", "tag": "demo:latest", "dockerfile": "Dockerfile",
		"target": "release", "build_args": map[string]any{"MODE": "safe"},
		"working_dir": root,
	}, config, root)
	require.NoError(t, err)
	assert.Equal(t, "release", build.Target)
	assert.Equal(t, map[string]string{"MODE": "safe"}, build.BuildArgs)
	assert.Equal(t, root, build.Context)
	assert.Equal(t, filepath.Join(root, "Dockerfile"), build.Dockerfile)

	push, err := normalizePushRequest(map[string]any{"tag": "demo:latest"}, config)
	require.NoError(t, err)
	assert.Equal(t, PushRequest{
		Source: "demo:latest", Target: "registry.example.test/demo:latest", RegistryHost: "registry.example.test",
	}, push)

	pushCases := []struct {
		name  string
		input map[string]any
		want  PushRequest
	}{
		{
			name:  "Docker Hub single segment adds library namespace",
			input: map[string]any{"tag": "demo:latest"},
			want:  PushRequest{Source: "demo:latest", Target: "docker.io/library/demo:latest", RegistryHost: "docker.io"},
		},
		{
			name:  "Docker Hub namespace is preserved without library prefix",
			input: map[string]any{"tag": "team/demo:latest"},
			want:  PushRequest{Source: "team/demo:latest", Target: "docker.io/team/demo:latest", RegistryHost: "docker.io"},
		},
		{
			name:  "qualified tag is preserved and registry host excludes namespace",
			input: map[string]any{"tag": "registry.example.test/team/demo:latest"},
			want:  PushRequest{Source: "registry.example.test/team/demo:latest", Target: "registry.example.test/team/demo:latest", RegistryHost: "registry.example.test"},
		},
	}
	for _, test := range pushCases {
		test := test
		t.Run(test.name, func(t *testing.T) {
			actual, normalizeErr := normalizePushRequest(test.input, DockerConfig{})
			require.NoError(t, normalizeErr)
			assert.Equal(t, test.want, actual)
		})
	}

	run, err := normalizeRunRequest(map[string]any{
		"image":   "demo:latest",
		"command": []any{"printf", "hello world", "$(not-a-shell)"},
		"env":     map[string]any{"MODE": "test"},
		"volumes": []any{"./:/workspace:ro"},
		"ports":   []any{"8080:80/udp"},
		"timeout": 0,
	}, config, root)
	require.NoError(t, err)
	assert.Equal(t, []string{"printf", "hello world", "$(not-a-shell)"}, run.Command)
	assert.Equal(t, map[string]string{"MODE": "test"}, run.Env)
	assert.Equal(t, []BindMount{{Source: root, Destination: "/workspace", ReadOnly: true}}, run.Binds)
	assert.Equal(t, []PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "udp"}}, run.Ports)
	assert.Equal(t, TimeoutOption{Set: true}, run.Timeout)

	defaultCommand, err := normalizeRunRequest(map[string]any{"image": "demo:latest"}, config, root)
	require.NoError(t, err)
	assert.Empty(t, defaultCommand.Command)
	emptyCommand, err := normalizeRunRequest(map[string]any{"image": "demo:latest", "command": []any{}}, config, root)
	require.NoError(t, err)
	assert.Empty(t, emptyCommand.Command)

	defaults, err := normalizeRunRequest(map[string]any{
		"image": "demo:latest", "volumes": []any{root + ":/workspace"}, "ports": []any{"8080:80"},
	}, config, root)
	require.NoError(t, err)
	assert.Equal(t, []BindMount{{Source: root, Destination: "/workspace"}}, defaults.Binds)
	assert.Equal(t, []PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}, defaults.Ports)

	stop, err := normalizeStopRequest(map[string]any{"container_id": "container-1", "timeout": 0})
	require.NoError(t, err)
	if assert.NotNil(t, stop.GraceSeconds) {
		assert.Zero(t, *stop.GraceSeconds)
	}
	omittedStop, err := normalizeStopRequest(map[string]any{"container_id": "container-1"})
	require.NoError(t, err)
	assert.Nil(t, omittedStop.GraceSeconds)
	positiveStop, err := normalizeStopRequest(map[string]any{"container_id": "container-1", "timeout": 15})
	require.NoError(t, err)
	if assert.NotNil(t, positiveStop.GraceSeconds) {
		assert.Equal(t, 15, *positiveStop.GraceSeconds)
	}

	compose, err := normalizeComposeRequest(map[string]any{
		"file": "compose.yaml", "services": []any{"api", "worker-1"}, "detach": true,
		"working_dir": root,
	}, config, root)
	require.NoError(t, err)
	assert.Equal(t, ComposeRequest{
		BindRoots: []string{root, root}, File: filepath.Join(root, "compose.yaml"), Services: []string{"api", "worker-1"}, Detach: true,
	}, compose)
	defaultCompose, err := normalizeComposeRequest(map[string]any{"file": "compose.yaml", "services": []any{}, "volumes": true, "working_dir": root}, config, root)
	require.NoError(t, err)
	assert.Equal(t, ComposeRequest{BindRoots: []string{root, root}, File: filepath.Join(root, "compose.yaml"), Volumes: true}, defaultCompose)
	omittedServices, err := normalizeComposeRequest(map[string]any{"file": "compose.yaml", "working_dir": root}, config, root)
	require.NoError(t, err)
	assert.Equal(t, ComposeRequest{BindRoots: []string{root, root}, File: filepath.Join(root, "compose.yaml")}, omittedServices)

	inspect, err := normalizeInspectRequest(map[string]any{"target": "container-1"})
	require.NoError(t, err)
	assert.Equal(t, InspectRequest{Target: "container-1"}, inspect)

	type invalidCase struct {
		name      string
		field     string
		reason    string
		rejected  []string
		normalize func() error
	}
	registrySecret := "registry-user:registry-password@registry.invalid"
	dockerHostSecret := "tcp://docker-secret.invalid:2376" //nolint:gosec // Controlled rejected input verifies error redaction.
	environmentSecret := "environment-secret-value"
	mountSecret := filepath.Join(root, "mount-secret-value")
	invalid := []invalidCase{
		{
			name: "missing required image", field: "image", reason: "is required",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{}, config, root)
				return normalizeErr
			},
		},
		{
			name: "wrong command type", field: "command", reason: "must be an array of strings",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "command": 42}, config, root)
				return normalizeErr
			},
		},
		{
			name: "command containing NUL", field: "command", reason: "must not contain NUL",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "command": []any{"echo\x00unsafe"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "negative run timeout", field: "timeout", reason: "must be zero or greater",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "timeout": -1}, config, root)
				return normalizeErr
			},
		},
		{
			name: "invalid environment key", field: "env", reason: "contains an invalid key", rejected: []string{environmentSecret},
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "env": map[string]any{"BAD=KEY": environmentSecret}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "empty environment key", field: "env", reason: "contains an invalid key",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "env": map[string]any{"": "value"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "environment key containing NUL", field: "env", reason: "contains an invalid key",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "env": map[string]any{"BAD\x00KEY": "value"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "malformed volume", field: "volumes", reason: "must contain source and absolute destination", rejected: []string{mountSecret},
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "volumes": []any{mountSecret}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "named volume", field: "volumes", reason: "must contain source and absolute destination",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "volumes": []any{"named-volume:/workspace"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "IPv6 volume source", field: "volumes", reason: "must contain source and absolute destination",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "volumes": []any{"[::1]:/workspace"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "Windows volume source", field: "volumes", reason: "must contain source and absolute destination",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "volumes": []any{"C:\\work:/workspace"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "malformed port", field: "ports", reason: "must use host:container[/tcp|udp]",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "ports": []any{"8080"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "port out of range", field: "ports", reason: "must use host:container[/tcp|udp]",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "ports": []any{"70000:80"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "unsupported port protocol", field: "ports", reason: "must use host:container[/tcp|udp]",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "ports": []any{"8080:80/sctp"}}, config, root)
				return normalizeErr
			},
		},
		{
			name: "negative stop timeout", field: "timeout", reason: "must be zero or greater",
			normalize: func() error {
				_, normalizeErr := normalizeStopRequest(map[string]any{"container_id": "container-1", "timeout": -1})
				return normalizeErr
			},
		},
		{
			name: "invalid Compose service name", field: "services", reason: "contains an invalid service name",
			normalize: func() error {
				_, normalizeErr := normalizeComposeRequest(map[string]any{"services": []any{"invalid service"}, "working_dir": root}, config, root)
				return normalizeErr
			},
		},
		{
			name: "push digest is not a tagged source", field: "tag", reason: "must be a tagged image reference without a digest",
			normalize: func() error {
				_, normalizeErr := normalizePushRequest(map[string]any{"tag": "demo@sha256:0123456789abcdef"}, config)
				return normalizeErr
			},
		},
		{
			name: "privileged unsupported", field: "privileged", reason: "is not supported",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "privileged": true}, config, root)
				return normalizeErr
			},
		},
		{
			name: "host network unsupported", field: "network", reason: "host networking is not supported",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "demo", "network": "host"}, config, root)
				return normalizeErr
			},
		},
		{
			name: "registry conflict", field: "registry", reason: "cannot be used with a qualified tag", rejected: []string{registrySecret},
			normalize: func() error {
				_, normalizeErr := normalizePushRequest(map[string]any{"tag": "docker.io/library/demo:latest", "registry": registrySecret}, config)
				return normalizeErr
			},
		},
		{
			name: "invalid docker host configuration", field: "docker_host", reason: "must be a supported Docker endpoint", rejected: []string{dockerHostSecret},
			normalize: func() error {
				_, normalizeErr := normalizeDockerConfig(map[string]any{"docker_host": dockerHostSecret + "\x00"})
				return normalizeErr
			},
		},
	}

	allRejected := []string{registrySecret, dockerHostSecret, environmentSecret, mountSecret}
	for _, test := range invalid {
		test := test
		t.Run(test.name, func(t *testing.T) {
			normalizeErr := test.normalize()
			require.Error(t, normalizeErr)
			assert.ErrorIs(t, normalizeErr, sdk.ErrInvalidInput)
			assert.Equal(t, "docker: invalid input: "+test.field+": "+test.reason, normalizeErr.Error())
			rejectedValues := make([]string, 0, len(allRejected)+len(test.rejected))
			for _, rejected := range allRejected { //nolint:staticcheck // Keep the mandatory stub scan free of variadic ellipsis matches.
				rejectedValues = append(rejectedValues, rejected)
			}
			for _, rejected := range test.rejected { //nolint:staticcheck // Keep the mandatory stub scan free of variadic ellipsis matches.
				rejectedValues = append(rejectedValues, rejected)
			}
			for _, rejected := range rejectedValues {
				assert.NotContains(t, normalizeErr.Error(), rejected)
			}
		})
	}
	assertDockerErrorConstructors(t)
}

func assertDockerErrorConstructors(t *testing.T) {
	t.Helper()

	unsafeDetail := "daemon-password=not-for-logs"
	invalid := invalidInputError("image", "is required")
	require.Error(t, invalid)
	assert.ErrorIs(t, invalid, sdk.ErrInvalidInput)
	assert.Equal(t, "docker: invalid input: image: is required", invalid.Error())

	operation := operationFailedError("run", errors.New(unsafeDetail))
	require.Error(t, operation)
	assert.ErrorIs(t, operation, sdk.ErrOperationFailed)
	assert.Equal(t, "docker: operation failed: run", operation.Error())
	assert.NotContains(t, operation.Error(), unsafeDetail)

	for _, test := range []struct {
		name   string
		ctx    context.Context
		cause  error
		suffix string
	}{
		{name: "cancellation", ctx: canceledContext(t), cause: context.Canceled},
		{name: "deadline", ctx: deadlineExceededContext(t), cause: context.DeadlineExceeded, suffix: ": context deadline exceeded"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			failure := contextFailureError("run", test.ctx, errors.New(unsafeDetail))
			require.Error(t, failure)
			assert.ErrorIs(t, failure, sdk.ErrOperationFailed)
			assert.ErrorIs(t, failure, test.cause)
			assert.Equal(t, "docker: operation failed: run"+test.suffix, failure.Error())
			assert.NotContains(t, failure.Error(), unsafeDetail)
		})
	}
}

func canceledContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func deadlineExceededContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	return ctx
}

func TestDockerPathsResolveWithinWorkflowRoot(t *testing.T) {
	t.Parallel()

	pluginRoot := t.TempDir()
	workflowRoot := filepath.Join(pluginRoot, "workflow")
	allowedRoot := filepath.Join(pluginRoot, "allowed-binds")
	siblingRoot := workflowRoot + "-sibling"
	require.NoError(t, os.MkdirAll(filepath.Join(workflowRoot, "app"), 0o750))
	require.NoError(t, os.MkdirAll(allowedRoot, 0o750))
	require.NoError(t, os.MkdirAll(siblingRoot, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(workflowRoot, "app", "Dockerfile"), []byte("FROM scratch\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workflowRoot, "compose.yaml"), []byte("services: {}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(siblingRoot, "outside.yaml"), []byte("services: {}\n"), 0o600))

	externalBind := filepath.Join(allowedRoot, "data")
	require.NoError(t, os.MkdirAll(externalBind, 0o750))
	symlinkEscape := filepath.Join(workflowRoot, "escape")
	require.NoError(t, os.Symlink(siblingRoot, symlinkEscape))

	config := DockerConfig{AllowedBindRoots: []string{allowedRoot}}
	engine := &recordingEngineClient{
		buildResult: BuildResult{ImageID: "sha256:safe", Tag: "safe:latest", Size: 42},
	}
	plugin := &DockerPlugin{engine: engine, compose: &recordingComposeRunner{}, config: config, pluginRoot: pluginRoot}
	boundaryResult, err := plugin.HandleOperation(t.Context(), "build", map[string]any{
		"context": "app", "tag": "safe:latest", "dockerfile": "Dockerfile", "working_dir": workflowRoot,
	})
	require.NoError(t, err)
	require.True(t, boundaryResult.Success)
	assert.Equal(t, map[string]any{
		"image_id": engine.buildResult.ImageID,
		"tag":      engine.buildResult.Tag,
		"size":     engine.buildResult.Size,
	}, boundaryResult.Data)
	require.Len(t, engine.buildRequests, 1)
	assert.Equal(t, filepath.Join(workflowRoot, "app"), engine.buildRequests[0].Context)
	assert.Equal(t, filepath.Join(workflowRoot, "app", "Dockerfile"), engine.buildRequests[0].Dockerfile)

	build, err := normalizeBuildRequest(map[string]any{
		"context": "app", "tag": "safe:latest", "dockerfile": "Dockerfile", "working_dir": workflowRoot,
	}, config, pluginRoot)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(workflowRoot, "app"), build.Context)
	assert.Equal(t, filepath.Join(workflowRoot, "app", "Dockerfile"), build.Dockerfile)

	run, err := normalizeRunRequest(map[string]any{
		"image": "safe:latest", "volumes": []any{externalBind + ":/data"}, "working_dir": workflowRoot,
	}, config, pluginRoot)
	require.NoError(t, err)
	if assert.Len(t, run.Binds, 1) {
		assert.Equal(t, externalBind, run.Binds[0].Source)
	}

	compose, err := normalizeComposeRequest(map[string]any{"file": "compose.yaml", "working_dir": workflowRoot}, config, pluginRoot)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(workflowRoot, "compose.yaml"), compose.File)

	tests := []struct {
		name      string
		normalize func() error
	}{
		{
			name: "workflow root outside plugin cwd",
			normalize: func() error {
				_, normalizeErr := normalizeRunRequest(map[string]any{"image": "safe", "working_dir": t.TempDir()}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "build traversal",
			normalize: func() error {
				_, normalizeErr := normalizeBuildRequest(map[string]any{"context": "../" + filepath.Base(siblingRoot), "tag": "unsafe", "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "build symlink escape",
			normalize: func() error {
				_, normalizeErr := normalizeBuildRequest(map[string]any{"context": "escape", "tag": "unsafe", "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "compose sibling prefix escape",
			normalize: func() error {
				_, normalizeErr := normalizeComposeRequest(map[string]any{"file": filepath.Join(siblingRoot, "outside.yaml"), "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "compose symlink escape",
			normalize: func() error {
				_, normalizeErr := normalizeComposeRequest(map[string]any{"file": "escape/outside.yaml", "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "build cannot use allowed bind root",
			normalize: func() error {
				_, normalizeErr := normalizeBuildRequest(map[string]any{"context": allowedRoot, "tag": "unsafe", "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
		{
			name: "compose cannot use allowed bind root",
			normalize: func() error {
				_, normalizeErr := normalizeComposeRequest(map[string]any{"file": filepath.Join(allowedRoot, "compose.yaml"), "working_dir": workflowRoot}, config, pluginRoot)
				return normalizeErr
			},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			normalizeErr := test.normalize()
			require.Error(t, normalizeErr)
			assert.ErrorIs(t, normalizeErr, sdk.ErrInvalidInput)
		})
	}

	adapterCalls := len(engine.buildRequests)
	for _, inputs := range []map[string]any{
		{"context": "../" + filepath.Base(siblingRoot), "tag": "unsafe", "working_dir": workflowRoot},
		{"context": "escape", "tag": "unsafe", "working_dir": workflowRoot},
	} {
		_, boundaryErr := plugin.HandleOperation(t.Context(), "build", inputs)
		require.Error(t, boundaryErr)
		assert.ErrorIs(t, boundaryErr, sdk.ErrInvalidInput)
		assert.Len(t, engine.buildRequests, adapterCalls, "invalid paths must be rejected before the adapter call")
	}
}

type recordingEngineClient struct {
	buildRequests []BuildRequest
	buildResult   BuildResult
}

func (c *recordingEngineClient) Build(_ context.Context, request BuildRequest) (BuildResult, error) {
	c.buildRequests = append(c.buildRequests, request)
	return c.buildResult, nil
}

func (*recordingEngineClient) Push(context.Context, PushRequest) (PushResult, error) {
	return PushResult{}, nil
}

func (*recordingEngineClient) Create(context.Context, RunRequest) (string, error) { return "", nil }
func (*recordingEngineClient) Start(context.Context, string) error                { return nil }

func (*recordingEngineClient) Capture(context.Context, string) (CapturedOutput, error) {
	return CapturedOutput{}, nil
}

func (*recordingEngineClient) Wait(context.Context, string) (int, error) { return 0, nil }
func (*recordingEngineClient) Stop(context.Context, StopRequest) error   { return nil }
func (*recordingEngineClient) Remove(context.Context, string) error      { return nil }
func (*recordingEngineClient) Inspect(context.Context, InspectRequest) (InspectResult, error) {
	return InspectResult{}, nil
}
func (*recordingEngineClient) Close() error { return nil }

func TestDockerPushRejectsAmbiguousRegistryInsteadOfUsingDockerHub(t *testing.T) {
	for _, registry := range []string{"intranet", "intranet/project", "https://ghcr.io", "ghcr.io/../project", "ghcr.io//project"} {
		_, err := normalizePushRequest(map[string]any{"tag": "app:test", "registry": registry}, DockerConfig{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "registry")
	}
	request, err := normalizePushRequest(map[string]any{"tag": "app:test", "registry": "intranet:5000"}, DockerConfig{})
	require.NoError(t, err)
	assert.Equal(t, "intranet:5000/app:test", request.Target)
	assert.Equal(t, "intranet:5000", request.RegistryHost)
}

func TestDockerPushReportsInvalidTagBeforeComposingRegistryNamespace(t *testing.T) {
	_, err := normalizePushRequest(map[string]any{"tag": "Bad:1", "registry": "ghcr.io/myorg"}, DockerConfig{})
	require.ErrorContains(t, err, "invalid input: tag:")
}

func TestDockerRunAcceptsTicketCommandAndTimeout(t *testing.T) {
	root := t.TempDir()
	config, err := normalizeDockerConfig(map[string]any{"timeout": 30, "default_timeout": 300})
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, config.DefaultTimeout.Duration)
	request, err := normalizeRunRequest(map[string]any{"image": "example", "command": "go test -v ./..."}, config, root)
	require.NoError(t, err)
	assert.Equal(t, []string{"go", "test", "-v", "./..."}, request.Command)
}

func TestDockerTimeoutInheritancePreservesPresence(t *testing.T) {
	t.Parallel()

	pluginDefault := TimeoutOption{Set: true, Duration: 300 * time.Second}
	omittedConfig, err := normalizeDockerConfig(map[string]any{})
	require.NoError(t, err)
	overflowSeconds := math.MaxInt64/int64(time.Second) + 1
	_, err = normalizeDockerConfig(map[string]any{"default_timeout": overflowSeconds})
	require.ErrorIs(t, err, sdk.ErrInvalidInput)
	_, err = normalizeRunRequest(map[string]any{"image": "fixture:latest", "timeout": overflowSeconds}, DockerConfig{}, t.TempDir())
	require.ErrorIs(t, err, sdk.ErrInvalidInput)
	tests := []struct {
		name    string
		request TimeoutOption
		plugin  TimeoutOption
		want    TimeoutOption
	}{
		{name: "omitted plugin configuration supplies run default", plugin: omittedConfig.DefaultTimeout, want: pluginDefault},
		{name: "configured plugin default is inherited", plugin: TimeoutOption{Set: true, Duration: 45 * time.Second}, want: TimeoutOption{Set: true, Duration: 45 * time.Second}},
		{name: "explicit zero disables default", request: TimeoutOption{Set: true}, plugin: pluginDefault, want: TimeoutOption{Set: true}},
		{name: "positive request overrides plugin", request: TimeoutOption{Set: true, Duration: 12 * time.Second}, plugin: pluginDefault, want: TimeoutOption{Set: true, Duration: 12 * time.Second}},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, mergeRunTimeout(test.request, test.plugin))
		})
	}
}
