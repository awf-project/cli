//go:build integration

package plugins_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

const (
	realDockerCleanupTimeout = 15 * time.Second
	realDockerTestImageLabel = "io.awf.test.image"
)

func TestDockerWorkflowBuildsAndRunsImageWithRealDaemon(t *testing.T) {
	if os.Getenv("AWF_TEST_REAL_DOCKER") != "1" {
		t.Skip("requires AWF_TEST_REAL_DOCKER=1")
	}

	engine, err := client.New(client.FromEnv)
	if err != nil {
		t.Skip("real Docker daemon client is unavailable")
	}
	t.Cleanup(func() { _ = engine.Close() })
	pingContext, cancelPing := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelPing()
	if _, err = engine.Ping(pingContext, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skip("real Docker daemon is unavailable")
	}

	info, err := engine.Info(t.Context(), client.InfoOptions{})
	require.NoError(t, err, "read Docker daemon architecture")
	imageTag := "awf-real-daemon-test:" + rand.Text()
	secretValue := fmt.Sprintf("awf-real-daemon-secret-%d", time.Now().UnixNano())
	t.Setenv("AWF_TEST_SECRET_VALUE", secretValue)
	registerRealDockerImageCleanup(t, engine, imageTag)
	repoRoot := getRepoRoot(t)

	buildHarness := newDockerWorkflowHarness(t, engine.DaemonHost())
	copyRealDockerFixture(t, repoRoot, buildHarness.workspace, imageTag)
	buildRealDockerFixtureProgram(t, buildHarness.workspace, info.Info.Architecture)
	buildOutput, err := buildHarness.Run(t.Context(), dockerOperationWorkflow("build", fmt.Sprintf(`
      context: %q
      working_dir: %q
      tag: %q`, buildHarness.workspace, buildHarness.workspace, imageTag)))
	require.NoError(t, err, "build fixture through root command")
	require.Contains(t, buildOutput, "status=completed")
	require.Equal(t, workflow.StatusCompleted, buildHarness.State("execute").Status)

	image, err := engine.ImageInspect(t.Context(), imageTag)
	require.NoError(t, err, "resolve test-owned image identity")
	require.NotEmpty(t, image.ID)
	require.NotNil(t, image.Config)
	require.Equal(t, imageTag, image.Config.Labels[realDockerTestImageLabel])
	baseline := listRealDockerContainerIDs(t, engine, image.ID)
	registerRealDockerContainerCleanup(t, engine, imageTag, image.ID, baseline)

	t.Chdir(repoRoot)
	runHarness := newDockerWorkflowHarness(t, engine.DaemonHost())
	runOutput, err := runHarness.Run(t.Context(), dockerOperationWorkflow("run", fmt.Sprintf(`
      image: %q
      working_dir: %q`, imageTag, runHarness.workspace)))
	require.NoError(t, err, "run fixture through root command")
	require.Contains(t, runOutput, "status=completed")
	runState := runHarness.State("execute")
	require.Equal(t, workflow.StatusCompleted, runState.Status)
	require.EqualValues(t, 0, runState.ExitCode)
	require.Equal(t, "awf-docker-stdout\n", runState.Response["stdout"])
	require.Equal(t, "awf-docker-stderr\n", runState.Response["stderr"])

	observed := buildOutput + runOutput + buildHarness.capturedLogs() + runHarness.capturedLogs()
	for _, secret := range []string{
		engine.DaemonHost(), "docker-registry-credential-canary", "docker-environment-canary",
		secretValue,
	} {
		require.NotContains(t, observed, secret)
	}
}

func copyRealDockerFixture(t *testing.T, repoRoot, buildContext, imageTag string) {
	t.Helper()
	source := filepath.Join(repoRoot, "tests", "fixtures", "docker", "basic", "Dockerfile")
	fixture, err := os.ReadFile(source)
	require.NoError(t, err)
	fixture = fmt.Appendf(fixture, "\nLABEL %s=%q\n", realDockerTestImageLabel, imageTag)
	require.NoError(t, os.WriteFile(filepath.Join(buildContext, "Dockerfile"), fixture, 0o600))
}

func TestRealDockerGoBuildEnvironment(t *testing.T) {
	tests := []struct {
		name         string
		architecture string
		want         []string
		wantErr      string
	}{
		{name: "Docker x86 alias", architecture: "x86_64", want: []string{"GOARCH=amd64"}},
		{name: "Docker ARM64 alias", architecture: "aarch64", want: []string{"GOARCH=arm64"}},
		{name: "Docker ARMv7 alias", architecture: "armv7l", want: []string{"GOARCH=arm", "GOARM=7"}},
		{name: "native Go architecture", architecture: "riscv64", want: []string{"GOARCH=riscv64"}},
		{name: "unsupported architecture", architecture: "mystery-cpu", wantErr: "unsupported Docker daemon architecture"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := realDockerGoBuildEnvironment(test.architecture)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func buildRealDockerFixtureProgram(t *testing.T, buildContext, architecture string) {
	t.Helper()
	buildEnvironment, err := realDockerGoBuildEnvironment(architecture)
	require.NoError(t, err)
	program := []byte("package main\nimport (\"fmt\"; \"os\")\nfunc main() { fmt.Print(\"awf-docker-stdout\\n\"); fmt.Fprint(os.Stderr, \"awf-docker-stderr\\n\") }\n")
	source := filepath.Join(buildContext, "main.go")
	require.NoError(t, os.WriteFile(source, program, 0o600))
	binaryPath := filepath.Join(buildContext, "awf-docker-fixture.tmp")
	command := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", binaryPath, source)
	command.Env = append(os.Environ(), append([]string{"CGO_ENABLED=0", "GOOS=linux"}, buildEnvironment...)...)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "build fixture program: %s", output)
	require.NoError(t, os.Rename(binaryPath, filepath.Join(buildContext, "awf-docker-fixture")))
}

func realDockerGoBuildEnvironment(architecture string) ([]string, error) {
	switch architecture {
	case "x86_64", "amd64":
		return []string{"GOARCH=amd64"}, nil
	case "aarch64", "arm64":
		return []string{"GOARCH=arm64"}, nil
	case "armv7l", "armv7", "arm/v7":
		return []string{"GOARCH=arm", "GOARM=7"}, nil
	case "armv6l", "armv6", "arm/v6":
		return []string{"GOARCH=arm", "GOARM=6"}, nil
	case "386", "ppc64le", "riscv64", "s390x":
		return []string{"GOARCH=" + architecture}, nil
	default:
		return nil, fmt.Errorf("unsupported Docker daemon architecture %q", architecture)
	}
}

func listRealDockerContainerIDs(t *testing.T, engine *client.Client, imageID string) map[string]struct{} {
	t.Helper()
	containers, err := engine.ContainerList(t.Context(), client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("ancestor", imageID),
	})
	require.NoError(t, err, "list containers for test-owned image")
	ids := make(map[string]struct{}, len(containers.Items))
	for _, container := range containers.Items {
		if container.ImageID == imageID {
			ids[container.ID] = struct{}{}
		}
	}
	return ids
}

func registerRealDockerContainerCleanup(t *testing.T, engine *client.Client, imageTag, imageID string, baseline map[string]struct{}) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), realDockerCleanupTimeout)
		defer cancel()
		containers, err := engine.ContainerList(cleanupContext, client.ContainerListOptions{
			All: true, Filters: make(client.Filters).Add("ancestor", imageID),
		})
		if err != nil {
			t.Errorf("cleanup containers for test-owned image %s failed", imageTag)
			return
		}
		for _, container := range containers.Items {
			if container.ImageID != imageID {
				continue
			}
			if _, existed := baseline[container.ID]; existed {
				continue
			}
			if _, err = engine.ContainerRemove(cleanupContext, container.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Errorf("cleanup container for test-owned image %s failed", imageTag)
			}
		}
		remaining, err := engine.ContainerList(cleanupContext, client.ContainerListOptions{
			All: true, Filters: make(client.Filters).Add("ancestor", imageID),
		})
		if err != nil {
			t.Errorf("verify container cleanup for test-owned image %s failed", imageTag)
			return
		}
		for _, container := range remaining.Items {
			_, existed := baseline[container.ID]
			if container.ImageID == imageID && !existed {
				t.Errorf("test-owned container for image %s remains", imageTag)
			}
		}
	})
}

func registerRealDockerImageCleanup(t *testing.T, engine *client.Client, imageTag string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), realDockerCleanupTimeout)
		defer cancel()
		image, err := engine.ImageInspect(cleanupContext, imageTag)
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				return
			}
			t.Errorf("inspect test-owned image %s during cleanup failed", imageTag)
			return
		}
		if image.Config == nil || image.Config.Labels[realDockerTestImageLabel] != imageTag {
			t.Errorf("image %s lacks the test ownership label", imageTag)
			return
		}
		if _, err = engine.ImageRemove(cleanupContext, imageTag, client.ImageRemoveOptions{}); err != nil {
			t.Errorf("cleanup test-owned image %s failed", imageTag)
		}
		if _, err = engine.ImageInspect(cleanupContext, image.ID); !cerrdefs.IsNotFound(err) {
			t.Errorf("could not verify removal of test-owned image %s", imageTag)
		}
	})
}
