package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/moby/moby/api/pkg/authconfig"
)

type engineRequest struct {
	method string
	path   string
	query  string
	header http.Header
	body   []byte
}

type engineFixture struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []engineRequest
}

func dockerEngineTestHandler(handler http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/_ping" {
			writer.Header().Set("API-Version", "1.48")
			writer.WriteHeader(http.StatusOK)
			return
		}
		handler(writer, request)
	}
}

func newEngineFixture(t *testing.T, failure bool) *engineFixture {
	t.Helper()
	fixture := &engineFixture{}
	fixture.server = httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(io.LimitReader(request.Body, 2<<20))
		require.NoError(t, err)
		fixture.mu.Lock()
		fixture.requests = append(fixture.requests, engineRequest{method: request.Method, path: request.URL.Path, query: request.URL.RawQuery, header: request.Header.Clone(), body: body})
		fixture.mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		if failure {
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = writer.Write([]byte(`{"message":"daemon-secret response body"}`))
			return
		}
		switch {
		case strings.HasSuffix(request.URL.Path, "/build"):
			_, _ = writer.Write([]byte("{\"stream\":\"building\\n\"}\n{\"aux\":{\"ID\":\"sha256:image-id\"}}\n"))
		case strings.HasSuffix(request.URL.Path, "/images/sha256:image-id/json"):
			_, _ = writer.Write([]byte(`{"Id":"sha256:image-id","Size":1024}`))
		case strings.HasSuffix(request.URL.Path, "/containers/sha256:image-id/json"):
			writer.WriteHeader(http.StatusNotFound)
			_, _ = writer.Write([]byte(`{"message":"container not found"}`))
		case strings.Contains(request.URL.Path, "/images/") && strings.HasSuffix(request.URL.Path, "/tag"):
			writer.WriteHeader(http.StatusCreated)
		case strings.Contains(request.URL.Path, "/images/") && strings.HasSuffix(request.URL.Path, "/push"):
			_, _ = writer.Write([]byte("{\"status\":\"pushed\",\"aux\":{\"Digest\":\"sha256:digest\"}}\n"))
		case strings.HasSuffix(request.URL.Path, "/containers/create"):
			writer.WriteHeader(http.StatusCreated)
			_, _ = writer.Write([]byte(`{"Id":"container-id","Warnings":[]}`))
		case strings.HasSuffix(request.URL.Path, "/start"), strings.HasSuffix(request.URL.Path, "/stop"), request.Method == http.MethodDelete:
			writer.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(request.URL.Path, "/wait"):
			_, _ = writer.Write([]byte(`{"StatusCode":17}`))
		case strings.HasSuffix(request.URL.Path, "/logs"):
			_, _ = writer.Write(dockerMultiplexFrame(1, []byte("complete stdout")))
			_, _ = writer.Write(dockerMultiplexFrame(2, []byte("complete stderr")))
		case strings.HasSuffix(request.URL.Path, "/json"):
			_, _ = writer.Write([]byte(`{"Id":"container-id","Name":"fixture","State":{"Status":"exited","ExitCode":17}}`))
		default:
			writer.WriteHeader(http.StatusNotFound)
			_, _ = writer.Write([]byte(`{"message":"missing fixture"}`))
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func TestDockerEngineClientMapsRequestsAndResponses(t *testing.T) {
	for _, config := range []DockerConfig{{}, {DockerHost: "unix:///tmp/awf-docker.sock"}} {
		client, err := newEngineClient(context.Background(), config)
		require.NoError(t, err)
		require.NoError(t, client.Close())
	}

	fixture := newEngineFixture(t, false)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: fixture.server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	contextDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
	require.NoError(t, os.Symlink("Dockerfile", filepath.Join(contextDir, "Dockerfile.link")))
	build, err := client.Build(context.Background(), BuildRequest{Context: contextDir, Dockerfile: "Dockerfile", Tag: "example/app:test", Target: "release", BuildArgs: map[string]string{"MODE": "test"}})
	require.NoError(t, err)
	assert.Equal(t, BuildResult{ImageID: "sha256:image-id", Tag: "example/app:test", Size: 1024}, build)

	push, err := client.Push(context.Background(), PushRequest{Source: "example/app:test", Target: "registry.example/app:test", RegistryHost: "registry.example"})
	require.NoError(t, err)
	assert.Equal(t, PushResult{Digest: "sha256:digest", Tag: "registry.example/app:test"}, push)

	containerID, err := client.Create(context.Background(), RunRequest{Image: "example/app:test", Command: []string{"printf", "ok"}, Env: map[string]string{"MODE": "test"}, Binds: []BindMount{{Source: contextDir, Destination: "/workspace", ReadOnly: true}}, Ports: []PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}, {HostPort: 8081, ContainerPort: 80, Protocol: "tcp"}}})
	require.NoError(t, err)
	assert.Equal(t, "container-id", containerID)
	require.NoError(t, client.Start(context.Background(), containerID))
	exitCode, err := client.Wait(context.Background(), containerID)
	require.NoError(t, err)
	assert.Equal(t, 17, exitCode)
	grace := 4
	require.NoError(t, client.Stop(context.Background(), StopRequest{ContainerID: containerID, GraceSeconds: &grace}))
	require.NoError(t, client.Remove(context.Background(), containerID))
	inspect, err := client.Inspect(context.Background(), InspectRequest{Target: containerID})
	require.NoError(t, err)
	assert.Equal(t, "container-id", inspect.Info["Id"])
	image, err := client.Inspect(context.Background(), InspectRequest{Target: "sha256:image-id"})
	require.NoError(t, err)
	assert.Equal(t, "sha256:image-id", image.Info["Id"])

	fixture.mu.Lock()
	requests := append([]engineRequest(nil), fixture.requests...)
	fixture.mu.Unlock()
	require.Len(t, requests, 12)
	assert.Equal(t, "/v1.48/build", requests[0].path)
	archive := tar.NewReader(bytes.NewReader(requests[0].body))
	_, err = archive.Next()
	require.NoError(t, err)
	link, err := archive.Next()
	require.NoError(t, err)
	assert.Equal(t, "Dockerfile.link", link.Name)
	assert.EqualValues(t, tar.TypeSymlink, link.Typeflag)
	assert.Equal(t, "Dockerfile", link.Linkname)
	assert.Contains(t, requests[0].query, "dockerfile=Dockerfile")
	assert.Contains(t, requests[0].query, "t=example%2Fapp%3Atest")
	assert.Contains(t, requests[0].query, "target=release")
	assert.Contains(t, requests[0].query, "buildargs=%7B%22MODE%22%3A%22test%22%7D")
	assert.True(t, strings.HasSuffix(requests[1].path, "/images/sha256:image-id/json"))
	assert.True(t, strings.HasSuffix(requests[2].path, "/images/example/app:test/tag"))
	assert.Equal(t, "repo=registry.example%2Fapp&tag=test", requests[2].query)
	assert.Empty(t, requests[2].header.Get("X-Registry-Auth"))
	assert.True(t, strings.HasSuffix(requests[10].path, "/containers/sha256:image-id/json"))
	assert.True(t, strings.HasSuffix(requests[11].path, "/images/sha256:image-id/json"))
	requests = requests[2:10]
	assert.Contains(t, requests[1].path, "/images/registry.example/app/push")
	assert.Contains(t, requests[1].query, "tag=test")
	assert.NotEmpty(t, requests[1].header.Get("X-Registry-Auth"))
	var createBody map[string]any
	require.NoError(t, json.Unmarshal(requests[2].body, &createBody))
	assert.Equal(t, "example/app:test", createBody["Image"])
	assert.Equal(t, []any{"printf", "ok"}, createBody["Cmd"])
	assert.Contains(t, createBody["Env"], "MODE=test")
	hostConfig := createBody["HostConfig"].(map[string]any)
	assert.Contains(t, hostConfig["Binds"], contextDir+":/workspace:ro")
	assert.Equal(t, []any{map[string]any{"HostIp": "", "HostPort": "8080"}, map[string]any{"HostIp": "", "HostPort": "8081"}}, hostConfig["PortBindings"].(map[string]any)["80/tcp"])
	assert.True(t, strings.HasSuffix(requests[3].path, "/containers/container-id/start"))
	assert.True(t, strings.HasSuffix(requests[4].path, "/containers/container-id/wait"))
	assert.True(t, strings.HasSuffix(requests[5].path, "/containers/container-id/stop"))
	assert.Contains(t, requests[5].query, "t=4")
	assert.Equal(t, "DELETE", requests[6].method)
	assert.True(t, strings.HasSuffix(requests[6].path, "/containers/container-id"))
	assert.Contains(t, requests[6].query, "force=1")
	assert.Contains(t, requests[6].query, "v=1")
	assert.True(t, strings.HasSuffix(requests[7].path, "/containers/container-id/json"))

	output, err := client.Capture(context.Background(), containerID)
	require.NoError(t, err)
	assert.Equal(t, CapturedOutput{Stdout: "complete stdout", Stderr: "complete stderr"}, output)
	fixture.mu.Lock()
	captureRequest := fixture.requests[len(fixture.requests)-1]
	fixture.mu.Unlock()
	assert.True(t, strings.HasSuffix(captureRequest.path, "/containers/container-id/logs"))
	assert.Contains(t, captureRequest.query, "follow=1")

	assertEngineEndpointSelection(t)
	assertDockerBuildDrainsProgress(t)
	assertDockerMalformedResponses(t)

	t.Run("malformed responses", func(t *testing.T) {
		malformed := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"unexpected":true}`))
		}))
		t.Cleanup(malformed.Close)
		malformedClient, createErr := newEngineClient(context.Background(), DockerConfig{DockerHost: malformed.URL})
		require.NoError(t, createErr)
		id, createErr := malformedClient.Create(context.Background(), RunRequest{Image: "example/app:test"})
		assert.Empty(t, id)
		assert.ErrorIs(t, createErr, sdk.ErrOperationFailed)
	})

	assertDockerRegistryCredentialMapping(t)
}

func TestDockerBuildArchiveHonorsIgnoreRulesAndNegations(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"Dockerfile":       "FROM scratch",
		".dockerignore":    "Dockerfile\n.secret\nignored/\n!ignored/keep.txt\n",
		".secret":          "not for the daemon",
		"ignored/drop.txt": "exclude",
		"ignored/keep.txt": "include",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	archive, err := tarDirectory(root, "Dockerfile")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	reader := tar.NewReader(archive)
	var entries []string
	for {
		header, readErr := reader.Next()
		if errors.Is(readErr, io.EOF) {
			break
		}
		require.NoError(t, readErr)
		entries = append(entries, header.Name)
	}
	assert.ElementsMatch(t, []string{".dockerignore", "Dockerfile", "ignored/keep.txt"}, entries)
}

func assertEngineEndpointSelection(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	// Unix socket addresses have a much smaller limit than filesystem paths.
	socketDir, err := os.MkdirTemp("/tmp", "awf-docker-socket-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(socketDir)) })
	unixPath := filepath.Join(socketDir, "docker.sock")
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "unix", unixPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	unixServer := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: dockerEngineTestHandler(func(writer http.ResponseWriter, request *http.Request) {
			assert.True(t, strings.HasSuffix(request.URL.Path, "/containers/container-id/json"))
			_, _ = writer.Write([]byte(`{"Id":"unix"}`))
		}),
	}
	go func() { _ = unixServer.Serve(listener) }()
	t.Cleanup(func() { _ = unixServer.Close() })

	for _, createClient := range []func() (EngineClient, error){
		func() (EngineClient, error) {
			return newEngineClientWithDefaultHost(context.Background(), DockerConfig{}, "unix://"+unixPath)
		},
		func() (EngineClient, error) {
			return newEngineClient(context.Background(), DockerConfig{DockerHost: "unix://" + unixPath})
		},
	} {
		client, createErr := createClient()
		require.NoError(t, createErr)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		result, inspectErr := client.Inspect(context.Background(), InspectRequest{Target: "container-id"})
		require.NoError(t, inspectErr)
		assert.Equal(t, "unix", result.Info["Id"])
	}

	tcpFixture := newEngineFixture(t, false)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: tcpFixture.server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	result, err := client.Inspect(context.Background(), InspectRequest{Target: "container-id"})
	require.NoError(t, err)
	assert.Equal(t, "container-id", result.Info["Id"])
	tcpFixture.mu.Lock()
	defer tcpFixture.mu.Unlock()
	require.Len(t, tcpFixture.requests, 1)
}

func assertDockerBuildDrainsProgress(t *testing.T) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/images/sha256:image-id/json") {
			_, _ = writer.Write([]byte(`{"Id":"sha256:image-id"}`))
			return
		}
		require.True(t, strings.HasSuffix(request.URL.Path, "/build"))
		_, _ = writer.Write([]byte(`{"aux":{"ID":"sha256:image-id"}}` + "\n"))
		writer.(http.Flusher).Flush()
		close(started)
		<-release
		_, _ = writer.Write([]byte(`{"stream":"discarded trailing progress"}` + "\n"))
	}))
	t.Cleanup(server.Close)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	completed := make(chan struct {
		result BuildResult
		err    error
	}, 1)
	go func() {
		result, buildErr := client.Build(context.Background(), BuildRequest{Context: t.TempDir(), Tag: "example/app:test"})
		completed <- struct {
			result BuildResult
			err    error
		}{result, buildErr}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("build did not start reading the progress response")
	}
	select {
	case <-completed:
		t.Fatal("build returned before trailing progress was drained")
	default:
	}
	close(release)
	outcome := <-completed
	require.NoError(t, outcome.err)
	assert.Equal(t, BuildResult{ImageID: "sha256:image-id", Tag: "example/app:test"}, outcome.result)
}

func TestDockerEngineBuildForwardsProgressIncrementallyAndPreservesResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	releaseBuild := sync.OnceFunc(func() { close(release) })
	defer releaseBuild()
	server := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/images/sha256:image-id/json") {
			_, _ = writer.Write([]byte(`{"Id":"sha256:image-id","Size":42}`))
			return
		}
		require.True(t, strings.HasSuffix(request.URL.Path, "/build"))
		_, _ = writer.Write([]byte(`{"stream":"Step 1/1 : FROM scratch\n","status":"private-status","progressDetail":{"credential":"secret"}}` + "\n"))
		writer.(http.Flusher).Flush()
		close(started)
		<-release
		_, _ = writer.Write([]byte(`{"aux":{"ID":"sha256:image-id","credential":"secret"}}` + "\n"))
	}))
	t.Cleanup(server.Close)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	streaming := client.(streamingEngineClient)
	outputs := make(chan sdk.ExecutionOutput, 2)
	completed := make(chan struct {
		result BuildResult
		err    error
	}, 1)
	go func() {
		result, buildErr := streaming.BuildWithOutput(context.Background(), BuildRequest{Context: t.TempDir(), Tag: "example/app:test"}, func(output sdk.ExecutionOutput) {
			outputs <- output
		})
		completed <- struct {
			result BuildResult
			err    error
		}{result: result, err: buildErr}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("build response did not begin")
	}
	select {
	case output := <-outputs:
		assert.Equal(t, sdk.ExecutionOutputStreamStdout, output.Stream)
		assert.Equal(t, []byte("Step 1/1 : FROM scratch\n"), output.Data)
		assert.NotContains(t, string(output.Data), "private-status")
		assert.NotContains(t, string(output.Data), "credential")
	case <-time.After(time.Second):
		t.Fatal("build progress was not forwarded before response completion")
	}
	releaseBuild()
	outcome := <-completed
	require.NoError(t, outcome.err)
	assert.Equal(t, BuildResult{ImageID: "sha256:image-id", Tag: "example/app:test", Size: 42}, outcome.result)
	select {
	case output := <-outputs:
		t.Fatalf("diagnostic or aux metadata was forwarded: %q", output.Data)
	default:
	}
}

func TestDockerEngineBuildRejectsOversizedProgressRecordWithoutForwardingIt(t *testing.T) {
	const recordSize = maxProgressRecordBytes + (32 << 10)
	const chunkSize = 32 << 10

	serverStopped := make(chan struct{})
	server := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, request *http.Request) {
		defer close(serverStopped)
		require.True(t, strings.HasSuffix(request.URL.Path, "/build"))
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"stream":"credential-bearing-progress-`))
		writer.(http.Flusher).Flush()
		chunk := bytes.Repeat([]byte("x"), chunkSize)
		for remaining := recordSize; remaining > 0; remaining -= len(chunk) {
			if _, err := writer.Write(chunk); err != nil {
				return
			}
			writer.(http.Flusher).Flush()
			select {
			case <-request.Context().Done():
				return
			default:
			}
		}
		// Hold the record open past the size limit without sending a newline or EOF.
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: server.URL})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var forwarded []sdk.ExecutionOutput
	result, buildErr := client.(streamingEngineClient).BuildWithOutput(ctx, BuildRequest{Context: t.TempDir(), Tag: "example/app:test"}, func(output sdk.ExecutionOutput) {
		forwarded = append(forwarded, output)
	})

	require.NoError(t, ctx.Err(), "oversized progress must be rejected before the deadline")
	assert.Equal(t, BuildResult{}, result)
	require.ErrorIs(t, buildErr, sdk.ErrOperationFailed)
	assert.Empty(t, forwarded, "oversized progress must not be forwarded raw")
	select {
	case <-serverStopped:
	case <-time.After(time.Second):
		t.Fatal("build response was not closed after rejecting oversized progress")
	}
}

func assertDockerMalformedResponses(t *testing.T) {
	t.Helper()
	tests := []struct {
		name string
		body string
		call func(EngineClient) (any, error)
		zero any
	}{
		{name: "build malformed JSON", body: `{`, call: func(client EngineClient) (any, error) {
			return client.Build(context.Background(), BuildRequest{Context: t.TempDir(), Tag: "example/app:test"})
		}, zero: BuildResult{}},
		{name: "build missing image ID", body: `{"aux":{}}`, call: func(client EngineClient) (any, error) {
			return client.Build(context.Background(), BuildRequest{Context: t.TempDir(), Tag: "example/app:test"})
		}, zero: BuildResult{}},
		{name: "push malformed JSON", body: `{`, call: func(client EngineClient) (any, error) {
			return client.Push(context.Background(), PushRequest{Source: "example/app:test", Target: "example/app:test"})
		}, zero: PushResult{}},
		{name: "push missing digest", body: `{"aux":{}}`, call: func(client EngineClient) (any, error) {
			return client.Push(context.Background(), PushRequest{Source: "example/app:test", Target: "example/app:test"})
		}, zero: PushResult{}},
		{name: "create missing ID", body: `{"Warnings":[]}`, call: func(client EngineClient) (any, error) {
			return client.Create(context.Background(), RunRequest{Image: "example/app:test"})
		}, zero: ""},
		{name: "wait malformed JSON", body: `{`, call: func(client EngineClient) (any, error) { return client.Wait(context.Background(), "container-id") }, zero: 0},
		{name: "inspect malformed JSON", body: `{`, call: func(client EngineClient) (any, error) {
			return client.Inspect(context.Background(), InspectRequest{Target: "container-id"})
		}, zero: InspectResult{}},
		{name: "inspect missing ID", body: `{"Name":"fixture"}`, call: func(client EngineClient) (any, error) {
			return client.Inspect(context.Background(), InspectRequest{Target: "container-id"})
		}, zero: InspectResult{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write([]byte(test.body)) }))
			t.Cleanup(server.Close)
			client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: server.URL})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			result, callErr := test.call(client)
			assert.Equal(t, test.zero, result)
			assert.ErrorIs(t, callErr, sdk.ErrOperationFailed)
		})
	}
}

func TestDockerEngineClientReturnsRedactedTransportFailures(t *testing.T) {
	fixture := newEngineFixture(t, true)
	host := strings.Replace(fixture.server.URL, "://", "://host-user:host-password@", 1) + "?token=host-query-secret"
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	registryUser := "registry-user"
	registryPassword := "registry-password"
	staticAuth := base64.StdEncoding.EncodeToString([]byte(registryUser + ":" + registryPassword))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"auths":{"registry.example":{"auth":"`+staticAuth+`"}}}`), 0o600))
	client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: host})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	t.Run("daemon failure redacts registry credentials", func(t *testing.T) {
		result, pushErr := client.Push(context.Background(), PushRequest{Source: "registry.example/private:latest", Target: "registry.example/private:latest", RegistryHost: "registry.example"})
		assert.Equal(t, PushResult{}, result)
		require.Error(t, pushErr)
		assert.ErrorIs(t, pushErr, sdk.ErrOperationFailed)
		for _, secret := range []string{registryUser, registryPassword, "host-user", "host-password", "host-query-secret", "daemon-secret"} {
			assert.NotContains(t, pushErr.Error(), secret)
		}
	})

	secretEnv := "PASSWORD=environment-secret"
	secretMount := filepath.Join(t.TempDir(), "private-mount")
	stderr := captureStderr(t, func() {
		result, createErr := client.Create(context.Background(), RunRequest{Image: "registry.example/private:latest", Env: map[string]string{"PASSWORD": "environment-secret"}, Binds: []BindMount{{Source: secretMount, Destination: "/private"}}})
		assert.Empty(t, result)
		require.Error(t, createErr)
		assert.ErrorIs(t, createErr, sdk.ErrOperationFailed)
		for _, secret := range []string{"host-user", "host-password", "host-query-secret", registryUser, registryPassword, "daemon-secret", secretEnv, "environment-secret", secretMount, "/private"} {
			assert.NotContains(t, createErr.Error(), secret)
		}
	})
	for _, secret := range []string{"host-user", "host-password", "host-query-secret", registryUser, registryPassword, "daemon-secret", secretEnv, "environment-secret", secretMount, "/private"} {
		assert.NotContains(t, stderr, secret)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := client.Create(canceled, RunRequest{Image: "example/app:test"})
	assert.Empty(t, result)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.ErrorIs(t, err, context.Canceled)

	t.Run("malformed protocol redacts raw response", func(t *testing.T) {
		malformed := httptest.NewServer(dockerEngineTestHandler(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(`{not-json registry-password`))
		}))
		t.Cleanup(malformed.Close)
		malformedClient, createErr := newEngineClient(context.Background(), DockerConfig{DockerHost: malformed.URL})
		require.NoError(t, createErr)
		t.Cleanup(func() { require.NoError(t, malformedClient.Close()) })
		result, pushErr := malformedClient.Push(context.Background(), PushRequest{Source: "registry.example/private:latest", Target: "registry.example/private:latest", RegistryHost: "registry.example"})
		assert.Equal(t, PushResult{}, result)
		assert.ErrorIs(t, pushErr, sdk.ErrOperationFailed)
		assert.NotContains(t, pushErr.Error(), "registry-password")
	})
}

func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	previous := os.Stderr
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = writer
	run()
	require.NoError(t, writer.Close())
	os.Stderr = previous
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return string(output)
}

func assertDockerRegistryCredentialMapping(t *testing.T) {
	t.Helper()
	staticAuth := base64.StdEncoding.EncodeToString([]byte("static-user:static-password"))
	tests := []struct {
		name             string
		registry         string
		config           string
		helpers          map[string]string
		expectedHelper   string
		expectedInput    string
		expectedUsername string
		expectedPassword string
		expectedToken    string
	}{
		{name: "Docker Hub normalized static auth", registry: "docker.io", config: `{"auths":{"https://index.docker.io/v1/":{"auth":"` + staticAuth + `"}}}`, expectedUsername: "static-user", expectedPassword: "static-password"},
		{name: "Docker Hub normalized registry helper precedes global store", registry: "docker.io", config: `{"credHelpers":{"docker.io":"hub"},"credsStore":"global"}`, helpers: map[string]string{"hub": `{"Username":"hub-user","Secret":"hub-password"}`, "global": `{"Username":"wrong-user","Secret":"wrong-password"}`}, expectedHelper: "hub", expectedInput: "https://index.docker.io/v1/", expectedUsername: "hub-user", expectedPassword: "hub-password"},
		{name: "registry helper precedes global store", registry: "registry.example", config: `{"credHelpers":{"registry.example":"specific"},"credsStore":"global"}`, helpers: map[string]string{"specific": `{"Username":"specific-user","Secret":"specific-password"}`, "global": `{"Username":"wrong-user","Secret":"wrong-password"}`}, expectedHelper: "specific", expectedInput: "registry.example", expectedUsername: "specific-user", expectedPassword: "specific-password"},
		{name: "global store fallback", registry: "fallback.example", config: `{"credsStore":"global"}`, helpers: map[string]string{"global": `{"Username":"global-user","Secret":"global-password"}`}, expectedHelper: "global", expectedInput: "fallback.example", expectedUsername: "global-user", expectedPassword: "global-password"},
		{name: "token sentinel", registry: "token.example", config: `{"credHelpers":{"token.example":"token"}}`, helpers: map[string]string{"token": `{"Username":"<token>","Secret":"identity-token"}`}, expectedHelper: "token", expectedInput: "token.example", expectedToken: "identity-token"},
		//nolint:gosec // Controlled credential-helper fixture verifies that ECR tokens stay opaque.
		{name: "ECR helper credentials remain opaque", registry: "123456789012.dkr.ecr.eu-west-1.amazonaws.com", config: `{"credHelpers":{"123456789012.dkr.ecr.eu-west-1.amazonaws.com":"ecr-login"}}`, helpers: map[string]string{"ecr-login": `{"Username":"AWS","Secret":"opaque-ecr-token"}`}, expectedHelper: "ecr-login", expectedInput: "123456789012.dkr.ecr.eu-west-1.amazonaws.com", expectedUsername: "AWS", expectedPassword: "opaque-ecr-token"},
	}
	for index := range tests {
		test := &tests[index]
		t.Run(test.name, func(t *testing.T) {
			fixture := newEngineFixture(t, false)
			configDir := t.TempDir()
			helperDir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", configDir)
			t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(test.config), 0o600))
			for name, output := range test.helpers {
				inputPath := filepath.Join(helperDir, name+".input")
				script := "#!/bin/sh\nread value\nprintf '%s' \"$value\" > '" + inputPath + "'\nprintf '%s' '" + output + "'\n"
				require.NoError(t, os.WriteFile(filepath.Join(helperDir, "docker-credential-"+name), []byte(script), 0o700))
			}
			client, err := newEngineClient(context.Background(), DockerConfig{DockerHost: fixture.server.URL})
			require.NoError(t, err)
			_, err = client.Push(context.Background(), PushRequest{Source: "example/app:latest", Target: test.registry + "/example/app:latest", RegistryHost: test.registry})
			require.NoError(t, err)

			fixture.mu.Lock()
			requests := append([]engineRequest(nil), fixture.requests...)
			fixture.mu.Unlock()
			require.Len(t, requests, 2)
			assert.Empty(t, requests[0].header.Get("X-Registry-Auth"))
			auth := decodeRegistryAuth(t, requests[1].header.Get("X-Registry-Auth"))
			assert.Equal(t, test.expectedUsername, auth["username"])
			assert.Equal(t, test.expectedPassword, auth["password"])
			assert.Equal(t, test.expectedToken, auth["identitytoken"])
			if test.expectedHelper != "" {
				input, readErr := os.ReadFile(filepath.Join(helperDir, test.expectedHelper+".input"))
				require.NoError(t, readErr)
				assert.Equal(t, test.expectedInput, string(input))
			}
		})
	}

	t.Run("credential helper output is bounded and drained", func(t *testing.T) {
		configDir := t.TempDir()
		helperDir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", configDir)
		t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"credHelpers":{"oversized.example":"oversized"}}`), 0o600))
		script := "#!/bin/sh\nread value\nprintf '%s' '{\"Username\":\"user\",\"Secret\":\"secret\"}'\ndd if=/dev/zero bs=1048576 count=2 2>/dev/null\n"
		require.NoError(t, os.WriteFile(filepath.Join(helperDir, "docker-credential-oversized"), []byte(script), 0o700))

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		completed := make(chan error, 1)
		go func() {
			_, authErr := registryAuth(ctx, "oversized.example")
			completed <- authErr
		}()
		select {
		case authErr := <-completed:
			require.EqualError(t, authErr, "credential helper failed")
		case <-time.After(time.Second):
			cancel()
			<-completed
			t.Fatal("credential helper output was not drained before waiting for the process")
		}
	})
}

func TestRegistryAuthenticationDecodesAcrossCredentialLengths(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	for extra := range 3 {
		password := "fixture-" + strings.Repeat("x", extra)
		staticAuth := base64.StdEncoding.EncodeToString([]byte("user:" + password))
		config := `{"auths":{"registry.example":{"auth":"` + staticAuth + `"}}}`
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.json"), []byte(config), 0o600))
		encoded, err := registryAuth(t.Context(), "registry.example")
		require.NoError(t, err)
		auth := decodeRegistryAuth(t, encoded)
		require.Equal(t, "user", auth["username"])
		require.Equal(t, password, auth["password"])
	}
}

func decodeRegistryAuth(t *testing.T, encodedAuth string) map[string]any {
	t.Helper()
	require.NotEmpty(t, encodedAuth)
	auth, err := authconfig.Decode(encodedAuth)
	require.NoError(t, err)
	return map[string]any{"username": auth.Username, "password": auth.Password, "identitytoken": auth.IdentityToken}
}

type engineServiceFake struct {
	buildRequest   BuildRequest
	pushRequest    PushRequest
	createRequests []RunRequest
	stopRequests   []StopRequest
	inspectRequest InspectRequest
	started        []string
	captured       []string
	waited         []string
	removed        []string
	stopContexts   []context.Context
	removeContexts []context.Context
	buildResult    BuildResult
	pushResult     PushResult
	inspectResult  InspectResult
	output         CapturedOutput
	exitCode       int
	buildErr       error
	pushErr        error
	createErr      error
	startErr       error
	captureErr     error
	waitErr        error
	stopErr        error
	removeErr      error
	inspectErr     error
	wait           func(context.Context) (int, error)
	stop           func(context.Context) error
	remove         func(context.Context) error
}

func (f *engineServiceFake) Build(_ context.Context, request BuildRequest) (BuildResult, error) {
	f.buildRequest = request
	return f.buildResult, f.buildErr
}

func (f *engineServiceFake) Push(_ context.Context, request PushRequest) (PushResult, error) {
	f.pushRequest = request
	return f.pushResult, f.pushErr
}

func (f *engineServiceFake) Create(_ context.Context, request RunRequest) (string, error) {
	f.createRequests = append(f.createRequests, request)
	return "owned-container", f.createErr
}

func (f *engineServiceFake) Start(_ context.Context, id string) error {
	f.started = append(f.started, id)
	return f.startErr
}

func (f *engineServiceFake) Capture(_ context.Context, id string) (CapturedOutput, error) {
	f.captured = append(f.captured, id)
	return f.output, f.captureErr
}

func (f *engineServiceFake) Wait(ctx context.Context, id string) (int, error) {
	f.waited = append(f.waited, id)
	if f.wait != nil {
		return f.wait(ctx)
	}
	return f.exitCode, f.waitErr
}

func (f *engineServiceFake) Stop(ctx context.Context, request StopRequest) error {
	f.stopContexts = append(f.stopContexts, ctx)
	f.stopRequests = append(f.stopRequests, request)
	if f.stop != nil {
		return f.stop(ctx)
	}
	return f.stopErr
}

func (f *engineServiceFake) Remove(ctx context.Context, id string) error {
	f.removeContexts = append(f.removeContexts, ctx)
	f.removed = append(f.removed, id)
	if f.remove != nil {
		return f.remove(ctx)
	}
	return f.removeErr
}

func (f *engineServiceFake) Inspect(_ context.Context, request InspectRequest) (InspectResult, error) {
	f.inspectRequest = request
	return f.inspectResult, f.inspectErr
}

func (f *engineServiceFake) Close() error { return nil }

func TestDockerEngineBuildsMultiStageImage(t *testing.T) {
	request := BuildRequest{Context: "/workspace/context", Dockerfile: "/workspace/context/Containerfile", Tag: "example/app:test", Target: "release", BuildArgs: map[string]string{"MODE": "production"}}
	want := BuildResult{ImageID: "sha256:image", Tag: request.Tag, Size: 4096}
	client := &engineServiceFake{buildResult: want}

	got, err := newEngineService(client).Build(context.Background(), request)

	require.NoError(t, err)
	assert.Equal(t, request, client.buildRequest)
	assert.Equal(t, want, got)
}

func TestDockerEnginePushesTaggedImage(t *testing.T) {
	request := PushRequest{Source: "example/app:test", Target: "registry.example/team/app:test", RegistryHost: "registry.example"}
	want := PushResult{Digest: "sha256:digest", Tag: request.Target}
	client := &engineServiceFake{pushResult: want}

	got, err := newEngineService(client).Push(context.Background(), request)

	require.NoError(t, err)
	assert.Equal(t, request, client.pushRequest)
	assert.Equal(t, want, got)
}

func TestDockerEngineRunsContainerWithConfiguredEnvironmentVolumesAndPorts(t *testing.T) {
	base := RunRequest{
		Image:   "example/app:test",
		Env:     map[string]string{"MODE": "test"},
		Binds:   []BindMount{{Source: "/workspace", Destination: "/app", ReadOnly: true}},
		Ports:   []PortBinding{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}},
		Timeout: TimeoutOption{Set: true, Duration: time.Second},
	}
	commands := []struct {
		name    string
		command []string
	}{
		{name: "omitted command", command: nil},
		{name: "empty command", command: []string{}},
		{name: "literal argv", command: []string{"printf", "two words", "$(touch /tmp/not-run)", "; echo no"}},
	}
	for _, test := range commands {
		t.Run(test.name, func(t *testing.T) {
			request := base
			request.Command = test.command
			client := &engineServiceFake{output: CapturedOutput{Stdout: "out", Stderr: "err"}, wait: func(waitCtx context.Context) (int, error) {
				_, hasDeadline := waitCtx.Deadline()
				assert.True(t, hasDeadline)
				return 0, nil
			}}

			got, err := newEngineService(client).Run(context.Background(), request)

			require.NoError(t, err)
			require.Len(t, client.createRequests, 1)
			assert.Equal(t, request, client.createRequests[0])
			assert.Equal(t, []string{"owned-container"}, client.started)
			assert.Equal(t, RunResult{ExitCode: 0, Stdout: "out", Stderr: "err"}, got)
			assert.Equal(t, []string{"owned-container"}, client.removed)
		})
	}
}

func TestDockerEngineStopsContainer(t *testing.T) {
	grace := 7
	request := StopRequest{ContainerID: "container-id", GraceSeconds: &grace}
	client := &engineServiceFake{}

	got, err := newEngineService(client).Stop(context.Background(), request)

	require.NoError(t, err)
	require.Len(t, client.stopRequests, 1)
	assert.Equal(t, request, client.stopRequests[0])
	assert.Equal(t, StopResult{OK: true}, got)
}

func TestDockerEngineInspectsTarget(t *testing.T) {
	request := InspectRequest{Target: "container-or-image"}
	want := InspectResult{Info: map[string]any{"Id": "sha256:target", "State": "running"}}
	client := &engineServiceFake{inspectResult: want}

	got, err := newEngineService(client).Inspect(context.Background(), request)

	require.NoError(t, err)
	assert.Equal(t, request, client.inspectRequest)
	assert.Equal(t, want, got)
}

func TestDockerEngineCleansUpRunAfterCancellation(t *testing.T) {
	t.Run("caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &engineServiceFake{wait: func(waitCtx context.Context) (int, error) {
			cancel()
			<-waitCtx.Done()
			return 0, waitCtx.Err()
		}}

		got, err := newEngineService(client).Run(ctx, RunRequest{Image: "example/app:test"})

		assert.Equal(t, RunResult{}, got)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []StopRequest{{ContainerID: "owned-container", GraceSeconds: new(1)}}, client.stopRequests)
		assert.Equal(t, []string{"owned-container"}, client.removed)
		assertUsableCleanupContexts(t, client.stopContexts, client.removeContexts)
	})

	t.Run("configured timeout", func(t *testing.T) {
		client := &engineServiceFake{wait: func(waitCtx context.Context) (int, error) {
			<-waitCtx.Done()
			return 0, waitCtx.Err()
		}}

		got, runErr := newEngineService(client).Run(context.Background(), RunRequest{
			Image:   "example/app:test",
			Timeout: TimeoutOption{Set: true, Duration: 10 * time.Millisecond},
		})

		assert.Equal(t, RunResult{}, got)
		require.Error(t, runErr)
		assert.ErrorIs(t, runErr, sdk.ErrOperationFailed)
		assert.ErrorIs(t, runErr, context.DeadlineExceeded)
		assert.Equal(t, []StopRequest{{ContainerID: "owned-container", GraceSeconds: new(1)}}, client.stopRequests)
		assert.Equal(t, []string{"owned-container"}, client.removed)
		assertUsableCleanupContexts(t, client.stopContexts, client.removeContexts)
	})

	t.Run("hung stop is bounded and removal is still attempted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &engineServiceFake{
			wait: func(waitCtx context.Context) (int, error) {
				cancel()
				<-waitCtx.Done()
				return 0, waitCtx.Err()
			},
			stop: func(stopCtx context.Context) error {
				if _, ok := stopCtx.Deadline(); !ok {
					return errors.New("cleanup stop context has no deadline")
				}
				<-stopCtx.Done()
				return stopCtx.Err()
			},
			remove: func(removeCtx context.Context) error {
				assert.NoError(t, removeCtx.Err(), "remove must get a fresh cleanup budget after stop times out")
				return nil
			},
		}
		service := newEngineService(client)
		service.cleanupTimeout = 10 * time.Millisecond

		got, err := service.Run(ctx, RunRequest{Image: "example/app:test"})

		assert.Equal(t, RunResult{}, got)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrOperationFailed)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []StopRequest{{ContainerID: "owned-container", GraceSeconds: new(1)}}, client.stopRequests)
		assert.Equal(t, []string{"owned-container"}, client.removed)
		require.Len(t, client.removeContexts, 1)
	})
}

func assertUsableCleanupContexts(t *testing.T, stopContexts, removeContexts []context.Context) {
	t.Helper()
	for name, contexts := range map[string][]context.Context{
		"stop":   stopContexts,
		"remove": removeContexts,
	} {
		require.Len(t, contexts, 1, "%s cleanup context count", name)
		require.NotNil(t, contexts[0], "%s cleanup context", name)
		_, hasDeadline := contexts[0].Deadline()
		assert.True(t, hasDeadline, "%s cleanup must have an independent deadline", name)
	}
}

func TestDockerEngineReturnsRedactedDaemonFailure(t *testing.T) {
	client := &engineServiceFake{buildErr: errors.New("daemon-secret at tcp://host-secret")}
	result, err := newEngineService(client).Build(context.Background(), BuildRequest{Tag: "example/app:test"})
	assertEngineServiceFailure(t, result, err, "daemon-secret", "host-secret")
}

func TestDockerEngineReturnsRedactedProtocolFailure(t *testing.T) {
	client := &engineServiceFake{startErr: errors.New("protocol-secret credential-secret")}
	result, err := newEngineService(client).Run(context.Background(), RunRequest{Image: "example/app:test"})
	assertEngineServiceFailure(t, result, err, "protocol-secret", "credential-secret")
}

func TestDockerEngineReturnsRedactedMalformedResponse(t *testing.T) {
	client := &engineServiceFake{waitErr: errors.New("malformed response: raw-secret")}
	result, err := newEngineService(client).Run(context.Background(), RunRequest{Image: "example/app:test"})
	assertEngineServiceFailure(t, result, err, "malformed", "raw-secret")
}

func TestDockerEngineReportsCleanupFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &engineServiceFake{
		wait: func(waitCtx context.Context) (int, error) {
			cancel()
			<-waitCtx.Done()
			return 0, waitCtx.Err()
		},
		removeErr: errors.New("cleanup host-secret"),
	}

	result, err := newEngineService(client).Run(ctx, RunRequest{Image: "example/app:test"})

	assert.Equal(t, RunResult{}, result)
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "host-secret")
	assert.Equal(t, []string{"owned-container"}, client.removed)
}

func TestDockerEngineReturnsNonzeroExitResult(t *testing.T) {
	client := &engineServiceFake{exitCode: 23, output: CapturedOutput{Stdout: "bounded stdout", Stderr: "bounded stderr"}}

	got, err := newEngineService(client).Run(context.Background(), RunRequest{Image: "example/app:test"})

	require.NoError(t, err)
	assert.Equal(t, RunResult{ExitCode: 23, Stdout: "bounded stdout", Stderr: "bounded stderr"}, got)
	assert.Equal(t, []string{"owned-container"}, client.removed)
}

func assertEngineServiceFailure[T any](t *testing.T, result T, err error, secrets ...string) {
	t.Helper()
	assert.Equal(t, *new(T), result)
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	for _, secret := range secrets {
		assert.NotContains(t, err.Error(), secret)
	}
}
