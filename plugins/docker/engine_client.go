package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	networktypes "github.com/moby/moby/api/types/network"
	registrytypes "github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const (
	defaultEngineHost      = "unix:///var/run/docker.sock"
	maxCredentialFileBytes = 1 << 20
	maxProgressRecordBytes = 1 << 20
	emptyString            = ""
)

type engineClient struct {
	client *client.Client
}

func newEngineClient(ctx context.Context, config DockerConfig) (EngineClient, error) {
	return newEngineClientWithDefaultHost(ctx, config, defaultEngineHost)
}

func newEngineClientWithDefaultHost(ctx context.Context, config DockerConfig, defaultHost string) (EngineClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, operationFailedError("initialize engine client", err)
	}
	host := config.DockerHost
	if host == "" {
		host = defaultHost
	}
	officialClient, err := client.New(client.WithHost(host))
	if err != nil {
		return nil, operationFailedError("initialize engine client", nil)
	}
	return &engineClient{client: officialClient}, nil
}

func (c *engineClient) Build(ctx context.Context, request BuildRequest) (BuildResult, error) {
	return c.build(ctx, request, nil)
}

func (c *engineClient) BuildWithOutput(ctx context.Context, request BuildRequest, write sdk.ExecutionOutputWriter) (BuildResult, error) {
	return c.build(ctx, request, write)
}

func (c *engineClient) build(ctx context.Context, request BuildRequest, write sdk.ExecutionOutputWriter) (BuildResult, error) {
	dockerfile := request.Dockerfile
	if filepath.IsAbs(dockerfile) {
		relative, err := filepath.Rel(request.Context, dockerfile)
		if err != nil {
			return BuildResult{}, operationFailedError("build image", contextCause(ctx, err))
		}
		dockerfile = relative
	}
	buildContext, err := tarDirectory(request.Context, dockerfile)
	if err != nil {
		return BuildResult{}, operationFailedError("build image", contextCause(ctx, err))
	}
	defer buildContext.Close()
	buildArgs := make(map[string]*string, len(request.BuildArgs))
	for key, value := range request.BuildArgs {
		valueCopy := value
		buildArgs[key] = &valueCopy
	}
	response, err := c.client.ImageBuild(ctx, buildContext, client.ImageBuildOptions{
		Tags: []string{request.Tag}, Dockerfile: filepath.ToSlash(dockerfile), Target: request.Target, BuildArgs: buildArgs,
	})
	if err != nil {
		return BuildResult{}, operationFailedError("build image", contextCause(ctx, err))
	}
	defer response.Body.Close()
	imageID, err := decodeProgressWithOutput(response.Body, "ID", write)
	if err != nil || imageID == "" {
		return BuildResult{}, operationFailedError("build image", contextCause(ctx, err))
	}
	image, err := c.client.ImageInspect(ctx, imageID)
	if err != nil {
		return BuildResult{}, operationFailedError("inspect built image", contextCause(ctx, err))
	}
	if image.ID != imageID || image.Size < 0 {
		return BuildResult{}, operationFailedError("inspect built image", nil)
	}
	return BuildResult{ImageID: imageID, Tag: request.Tag, Size: image.Size}, nil
}

func (c *engineClient) Push(ctx context.Context, request PushRequest) (PushResult, error) {
	auth, err := registryAuth(ctx, request.RegistryHost)
	if err != nil {
		return PushResult{}, operationFailedError("push image", contextCause(ctx, err))
	}
	if request.Source != request.Target {
		options := client.ImageTagOptions{Source: request.Source, Target: request.Target}
		if _, err = c.client.ImageTag(ctx, options); err != nil {
			return PushResult{}, operationFailedError("tag image", contextCause(ctx, err))
		}
	}
	response, err := c.client.ImagePush(ctx, request.Target, client.ImagePushOptions{RegistryAuth: auth})
	if err != nil {
		return PushResult{}, operationFailedError("push image", contextCause(ctx, err))
	}
	defer response.Close()
	digest, err := decodeProgress(response, "Digest")
	if err != nil || digest == "" {
		return PushResult{}, operationFailedError("push image", contextCause(ctx, err))
	}
	return PushResult{Digest: digest, Tag: request.Target}, nil
}

func (c *engineClient) Create(ctx context.Context, request RunRequest) (string, error) { //nolint:gocritic // EngineClient's private port intentionally passes its request value.
	keys := make([]string, 0, len(request.Env))
	for key := range request.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(keys))
	for _, key := range keys {
		environment = append(environment, key+"="+request.Env[key])
	}
	binds := make([]string, 0, len(request.Binds))
	for _, bind := range request.Binds {
		value := bind.Source + ":" + bind.Destination
		if bind.ReadOnly {
			value += ":ro"
		}
		binds = append(binds, value)
	}
	ports := networktypes.PortMap{}
	exposed := networktypes.PortSet{}
	for _, binding := range request.Ports {
		protocol := binding.Protocol
		if protocol == "" {
			protocol = "tcp"
		}
		port, err := networktypes.ParsePort(strconv.Itoa(int(binding.ContainerPort)) + "/" + protocol)
		if err != nil {
			return emptyString, operationFailedError("create container", nil)
		}
		exposed[port] = struct{}{}
		ports[port] = append(ports[port], networktypes.PortBinding{HostPort: strconv.Itoa(int(binding.HostPort))})
	}
	result, err := c.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &containertypes.Config{Image: request.Image, Cmd: request.Command, Env: environment, ExposedPorts: exposed},
		HostConfig: &containertypes.HostConfig{Binds: binds, PortBindings: ports},
	})
	if err != nil || result.ID == "" {
		return emptyString, operationFailedError("create container", contextCause(ctx, err))
	}
	return result.ID, nil
}

func (c *engineClient) Start(ctx context.Context, id string) error {
	_, err := c.client.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if err != nil {
		return operationFailedError("start container", contextCause(ctx, err))
	}
	return nil
}

func (c *engineClient) Capture(ctx context.Context, id string) (CapturedOutput, error) {
	stream, err := c.client.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: true,
	})
	if err != nil {
		return CapturedOutput{}, operationFailedError("capture container output", contextCause(ctx, err))
	}
	defer stream.Close()
	output, err := decodeDockerMultiplex(stream, maxCapturedOutputBytes)
	if err != nil {
		return CapturedOutput{}, operationFailedError("capture container output", contextCause(ctx, err))
	}
	return output, nil
}

func (c *engineClient) CaptureWithOutput(ctx context.Context, id string, write sdk.ExecutionOutputWriter) (CapturedOutput, error) {
	stream, err := c.client.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: true})
	if err != nil {
		return CapturedOutput{}, operationFailedError("capture container output", contextCause(ctx, err))
	}
	defer stream.Close()
	output, err := decodeDockerMultiplexWithOutput(stream, maxCapturedOutputBytes, write)
	if err != nil {
		return CapturedOutput{}, operationFailedError("capture container output", contextCause(ctx, err))
	}
	return output, nil
}

func (c *engineClient) Wait(ctx context.Context, id string) (int, error) {
	wait := c.client.ContainerWait(ctx, id, client.ContainerWaitOptions{})
	select {
	case err := <-wait.Error:
		return 0, operationFailedError("wait for container", contextCause(ctx, err))
	case result := <-wait.Result:
		return int(result.StatusCode), nil
	case <-ctx.Done():
		return 0, operationFailedError("wait for container", ctx.Err())
	}
}

func (c *engineClient) Stop(ctx context.Context, request StopRequest) error {
	_, err := c.client.ContainerStop(ctx, request.ContainerID, client.ContainerStopOptions{Timeout: request.GraceSeconds})
	if err != nil {
		return operationFailedError("stop container", contextCause(ctx, err))
	}
	return nil
}

func (c *engineClient) Remove(ctx context.Context, id string) error {
	_, err := c.client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil && !errdefs.IsNotFound(err) {
		return operationFailedError("remove container", contextCause(ctx, err))
	}
	return nil
}

func (c *engineClient) Inspect(ctx context.Context, request InspectRequest) (InspectResult, error) {
	result, err := c.client.ContainerInspect(ctx, request.Target, client.ContainerInspectOptions{})
	raw := result.Raw
	if errdefs.IsNotFound(err) {
		var imageRaw bytes.Buffer
		_, err = c.client.ImageInspect(ctx, request.Target, client.ImageInspectWithRawResponse(&imageRaw))
		raw = imageRaw.Bytes()
	}
	if err != nil {
		return InspectResult{}, operationFailedError("inspect Docker object", contextCause(ctx, err))
	}
	var info map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &info) != nil || info["Id"] == nil {
		return InspectResult{}, operationFailedError("inspect Docker object", nil)
	}
	return InspectResult{Info: info}, nil
}

func (c *engineClient) Close() error {
	if err := c.client.Close(); err != nil {
		return fmt.Errorf("close Docker engine client: %w", err)
	}
	return nil
}

func contextCause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("docker request context: %w", ctx.Err())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func decodeProgress(reader io.Reader, field string) (string, error) {
	return decodeProgressWithOutput(reader, field, nil)
}

func decodeProgressWithOutput(reader io.Reader, field string, write sdk.ExecutionOutputWriter) (string, error) {
	buffered := bufio.NewReaderSize(reader, maxProgressRecordBytes)
	value := ""
	for {
		record, readErr := buffered.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			return emptyString, errors.New("docker progress record exceeds limit")
		}
		if errors.Is(readErr, io.EOF) && len(record) == 0 {
			return value, nil
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return emptyString, errors.New("invalid Docker progress response")
		}
		var message struct {
			Stream string
			Aux    map[string]json.RawMessage
			Error  string
		}
		if err := json.Unmarshal(record, &message); err != nil || message.Error != "" {
			return emptyString, errors.New("invalid Docker progress response")
		}
		if write != nil && message.Stream != "" {
			write(sdk.ExecutionOutput{Stream: sdk.ExecutionOutputStreamStdout, Data: []byte(message.Stream)})
		}
		if raw := message.Aux[field]; raw != nil {
			if err := json.Unmarshal(raw, &value); err != nil {
				return emptyString, errors.New("invalid Docker progress metadata")
			}
		}
		if errors.Is(readErr, io.EOF) {
			return value, nil
		}
	}
}

func tarDirectory(root, dockerfile string) (io.ReadCloser, error) {
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	dockerfile = filepath.ToSlash(filepath.Clean(dockerfile))
	ignoreFile, matcher, err := dockerIgnoreMatcher(root, dockerfile)
	if err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	go func() {
		tarWriter := tar.NewWriter(writer)
		walkErr := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			name, err := filepath.Rel(root, path)
			if err != nil || name == "." {
				return err
			}
			name = filepath.ToSlash(name)
			if matcher != nil && name != dockerfile && name != ignoreFile {
				ignored, err := matcher.MatchesOrParentMatches(name)
				if err != nil {
					return fmt.Errorf("match Docker ignore rules: %w", err)
				}
				if ignored {
					return nil
				}
			}
			return writeBuildContextEntry(tarWriter, name, path, info)
		})
		if closeErr := tarWriter.Close(); walkErr == nil {
			walkErr = closeErr
		}
		_ = writer.CloseWithError(walkErr)
	}()
	return reader, nil
}

func writeBuildContextEntry(writer *tar.Writer, name, path string, info os.FileInfo) error {
	header, err := buildContextTarHeader(path, info)
	if err != nil {
		return fmt.Errorf("create build-context tar header: %w", err)
	}
	header.Name = name
	if writeErr := writer.WriteHeader(header); writeErr != nil {
		return fmt.Errorf("write build-context tar header: %w", writeErr)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path) //nolint:gosec // The validated build context is intentionally traversed and streamed as a Docker build archive.
	if err != nil {
		return fmt.Errorf("open build-context file: %w", err)
	}
	_, copyErr := io.Copy(writer, file)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return fmt.Errorf("stream build-context file: %w", err)
	}
	return nil
}

func dockerIgnoreMatcher(root, dockerfile string) (ignoreName string, matcher *patternmatcher.PatternMatcher, resultErr error) {
	for _, name := range []string{dockerfile + ".dockerignore", ".dockerignore"} {
		path := filepath.Join(root, name)
		resolved, err := filepath.EvalSymlinks(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !pathWithin(root, resolved) {
			return "", nil, errors.New("invalid Docker ignore file")
		}
		file, err := os.Open(resolved) //nolint:gosec // The resolved path has been checked against the build root.
		if err != nil {
			return "", nil, err
		}
		patterns, readErr := ignorefile.ReadAll(file)
		closeErr := file.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return "", nil, err
		}
		parsed, parseErr := patternmatcher.New(patterns)
		if parseErr != nil {
			return "", nil, fmt.Errorf("parse Docker ignore rules: %w", parseErr)
		}
		return name, parsed, nil
	}
	return "", nil, nil
}

func buildContextTarHeader(path string, info os.FileInfo) (*tar.Header, error) {
	var linkTarget string
	if info.Mode()&os.ModeSymlink != 0 {
		var err error
		linkTarget, err = os.Readlink(path)
		if err != nil {
			return nil, err
		}
	}
	header, err := tar.FileInfoHeader(info, linkTarget)
	if err != nil {
		return nil, fmt.Errorf("create build-context tar header: %w", err)
	}
	return header, nil
}

type authEntry struct {
	Auth string
}

type dockerAuthConfig struct {
	Auths             map[string]authEntry
	CredentialHelpers map[string]string
	CredentialStore   string
}

func registryAuth(ctx context.Context, registry string) (string, error) {
	config, err := readDockerAuthConfig()
	if err != nil {
		return emptyString, err
	}
	key := normalizedRegistryKey(registry)
	helper := findCredentialHelper(config.CredentialHelpers, key)
	if helper == "" {
		helper = config.CredentialStore
	}
	auth := registrytypes.AuthConfig{}
	if helper != "" {
		auth, err = credentialHelperAuth(ctx, helper, key)
		if err != nil {
			return emptyString, err
		}
	} else if entry, ok := findStaticAuth(config.Auths, key); ok && entry.Auth != "" {
		auth, err = staticRegistryAuth(entry)
		if err != nil {
			return emptyString, err
		}
	}
	payload, err := json.Marshal(map[string]string{
		"username": auth.Username, "password": auth.Password, "identitytoken": auth.IdentityToken,
	})
	if err != nil {
		return emptyString, fmt.Errorf("encode registry authentication: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func credentialHelperAuth(ctx context.Context, helper, key string) (registrytypes.AuthConfig, error) {
	command := exec.CommandContext(ctx, "docker-credential-"+helper, "get")
	command.Stdin = strings.NewReader(key + "\n")
	output, err := command.StdoutPipe()
	if err != nil {
		return registrytypes.AuthConfig{}, fmt.Errorf("open credential helper output: %w", err)
	}
	if err = command.Start(); err != nil {
		return registrytypes.AuthConfig{}, fmt.Errorf("start credential helper: %w", err)
	}
	var bounded bytes.Buffer
	_, readErr := io.Copy(&bounded, io.LimitReader(output, maxCredentialFileBytes+1))
	_, drainErr := io.Copy(io.Discard, output)
	waitErr := command.Wait()
	if readErr != nil || drainErr != nil || waitErr != nil || bounded.Len() > maxCredentialFileBytes {
		return registrytypes.AuthConfig{}, errors.New("credential helper failed")
	}
	var credentials struct {
		Username string
		Secret   string
	}
	decoder := json.NewDecoder(bytes.NewReader(bounded.Bytes()))
	decodeErr := decoder.Decode(&credentials)
	var trailing any
	trailingErr := decoder.Decode(&trailing)
	if decodeErr != nil || !errors.Is(trailingErr, io.EOF) {
		return registrytypes.AuthConfig{}, errors.New("credential helper failed")
	}
	if credentials.Username == "<token>" {
		return registrytypes.AuthConfig{IdentityToken: credentials.Secret}, nil
	}
	return registrytypes.AuthConfig{Username: credentials.Username, Password: credentials.Secret}, nil
}

func staticRegistryAuth(entry authEntry) (registrytypes.AuthConfig, error) {
	decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
	if err != nil {
		return registrytypes.AuthConfig{}, errors.New("invalid registry credentials")
	}
	username, password, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return registrytypes.AuthConfig{}, errors.New("invalid registry credentials")
	}
	return registrytypes.AuthConfig{Username: username, Password: password}, nil
}

func readDockerAuthConfig() (dockerAuthConfig, error) {
	directory := os.Getenv("DOCKER_CONFIG")
	if directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return dockerAuthConfig{}, err
		}
		directory = filepath.Join(home, ".docker")
	}
	configPath := filepath.Join(filepath.Clean(directory), "config.json")
	file, err := os.Open(configPath) //nolint:gosec // DOCKER_CONFIG is the Docker-defined user configuration root.
	if os.IsNotExist(err) {
		return dockerAuthConfig{}, nil
	}
	if err != nil {
		return dockerAuthConfig{}, err
	}
	defer file.Close()
	var raw struct {
		Auths       map[string]authEntry
		CredHelpers map[string]string
		CredsStore  string
	}
	if err := json.NewDecoder(io.LimitReader(file, maxCredentialFileBytes+1)).Decode(&raw); err != nil {
		return dockerAuthConfig{}, fmt.Errorf("decode Docker credential configuration: %w", err)
	}
	return dockerAuthConfig{Auths: raw.Auths, CredentialHelpers: raw.CredHelpers, CredentialStore: raw.CredsStore}, nil
}

func normalizedRegistryKey(registry string) string {
	registry = strings.TrimSuffix(strings.TrimSpace(registry), "/")
	if registry == "" || registry == "docker.io" || registry == "index.docker.io" || registry == "registry-1.docker.io" {
		return "https://index.docker.io/v1/"
	}
	return registry
}

func findCredentialHelper(helpers map[string]string, key string) string {
	if helper := helpers[key]; helper != "" {
		return helper
	}
	for candidate, helper := range helpers {
		if helper != "" && normalizedRegistryKey(candidate) == key {
			return helper
		}
	}
	return emptyString
}

func findStaticAuth(auths map[string]authEntry, key string) (authEntry, bool) {
	entry, ok := auths[key]
	if ok {
		return entry, true
	}
	for candidate, value := range auths {
		if normalizedRegistryKey(candidate) == key {
			return value, true
		}
	}
	return authEntry{}, false
}
