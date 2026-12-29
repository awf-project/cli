//go:build integration

package cli_test

import (
	"context"
	"errors"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const canonicalUnsupportedMessage = `canonical capability "rich" is unsupported by the generated mock adapter; implement it in an adapter or omit "rich"`

type pluginInitRPCClient struct {
	goplugin.NetRPCUnsupportedPlugin
}

type pluginInitRPCBundle struct {
	plugin    pluginv1.PluginServiceClient
	operation pluginv1.OperationServiceClient
}

func (*pluginInitRPCClient) GRPCServer(*goplugin.GRPCBroker, *grpc.Server) error {
	return errors.New("host-side plugin cannot serve")
}

func (*pluginInitRPCClient) GRPCClient(
	_ context.Context,
	_ *goplugin.GRPCBroker,
	conn *grpc.ClientConn,
) (any, error) {
	return &pluginInitRPCBundle{
		plugin:    pluginv1.NewPluginServiceClient(conn),
		operation: pluginv1.NewOperationServiceClient(conn),
	}, nil
}

type pluginInitScaffold struct {
	kind             string
	distributionName string
	runtimeID        string
	operation        string
	wantOutput       string
}

var pluginInitScaffolds = []pluginInitScaffold{
	{kind: "operation", distributionName: "awf-plugin-example", runtimeID: "example", operation: "example.echo"},
	{
		kind: "canonical-port", distributionName: "awf-plugin-notifier", runtimeID: "notifier",
		operation: "notifier.send", wantOutput: "channel=general\noutput=message sent\nmessage_id=mock-message-id",
	},
}

func TestPluginInitIntegration_RunsGeneratedMakeTestAndMakeBuildWithoutManualEdits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, scaffold := range pluginInitScaffolds {
		t.Run(scaffold.kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			repoRoot := pluginInitIntegrationRepoRoot(t)
			goVersion := rootGoDirective(t, repoRoot)
			env, cleanKeys := pluginInitIntegrationEnv(t, goVersion)
			workspace := t.TempDir()
			outputDir := filepath.Join(workspace, scaffold.distributionName)
			awfBin := buildPluginInitIntegrationAWF(t, ctx)
			runPluginInitIntegrationCommand(t, ctx, workspace, env, awfBin,
				"plugin", "init", scaffold.distributionName, "--kind", scaffold.kind, "--output", outputDir)

			verifiedGo := verifyPluginInitGoVersion(t, ctx, outputDir, env, goVersion)
			t.Logf("generated lifecycle kind=%s root_go=%s verified_go=%q env_keys=%v workspace=%s GOPATH=%s GOMODCACHE=%s GOCACHE=%s",
				scaffold.kind, goVersion, verifiedGo, cleanKeys, workspace,
				envValue(env, "GOPATH"), envValue(env, "GOMODCACHE"), envValue(env, "GOCACHE"))

			testStarted := time.Now()
			runPluginInitIntegrationCommand(t, ctx, outputDir, env, "make", "test", "GO_TEST_FLAGS=-count=1")
			t.Logf("generated make test command=%q elapsed=%s", "make test GO_TEST_FLAGS=-count=1", time.Since(testStarted))
			if scaffold.kind == "canonical-port" {
				lintStarted := time.Now()
				runPluginInitIntegrationCommand(t, ctx, outputDir, env, "make", "lint")
				t.Logf("generated make lint command=%q elapsed=%s", "make lint", time.Since(lintStarted))
			}
			buildStarted := time.Now()
			runPluginInitIntegrationCommand(t, ctx, outputDir, env, "make", "build")
			t.Logf("generated make build command=%q elapsed=%s", "make build", time.Since(buildStarted))
		})
	}
}

func TestPluginInitIntegration_WithIsolatedAWFPathsInstallsEnablesByDistributionNameListsOperationsAndRunsDemo(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, scaffold := range pluginInitScaffolds {
		t.Run(scaffold.kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			awfBin := buildPluginInitIntegrationAWF(t, ctx)
			env, _ := pluginInitIntegrationEnv(t, rootGoDirective(t, pluginInitIntegrationRepoRoot(t)))
			workspace := t.TempDir()
			outputDir := filepath.Join(workspace, scaffold.distributionName)
			storageDir := filepath.Join(workspace, "storage")
			runPluginInitIntegrationCommand(t, ctx, workspace, env, awfBin,
				"plugin", "init", scaffold.distributionName, "--kind", scaffold.kind,
				"--output", outputDir, "--storage", storageDir)
			runPluginInitIntegrationCommand(t, ctx, outputDir, env, "make", "install-local")
			enableOutput := runPluginInitIntegrationCommand(t, ctx, outputDir, env, awfBin,
				"plugin", "enable", scaffold.distributionName, "--storage", storageDir)
			assert.Contains(t, enableOutput, scaffold.runtimeID)
			operationsOutput := runPluginInitIntegrationCommand(t, ctx, outputDir, env, awfBin,
				"plugin", "list", "--operations", "--storage", storageDir)
			assert.Equal(t, 1, strings.Count(operationsOutput, scaffold.operation), operationsOutput)
			assert.NotContains(t, operationsOutput, scaffold.runtimeID+"."+scaffold.operation)
			runOutput := runPluginInitIntegrationCommand(t, ctx, outputDir, env, awfBin,
				"run", "examples/demo.yaml", "--storage", storageDir)
			assert.Contains(t, runOutput, "✓ Workflow completed successfully.")
			if scaffold.kind == "canonical-port" {
				execution := loadPluginInitExecution(t, storageDir, "notifier demo")
				assert.Equal(t, workflow.StatusCompleted, execution.Status)
				step := execution.States["send"]
				assert.Equal(t, workflow.StatusCompleted, step.Status)
				assert.ElementsMatch(t, strings.Split(scaffold.wantOutput, "\n"), strings.Split(step.Output, "\n"))
			}
		})
	}
}

func TestPluginInitIntegration_InstalledCanonicalPortReportsUnsupportedAdapterCapability(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	buildCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	awfBin := buildPluginInitIntegrationAWF(t, buildCtx)
	goVersion := rootGoDirective(t, pluginInitIntegrationRepoRoot(t))
	tests := []struct {
		distributionName string
		runtimeID        string
		operation        string
		suppressGuidance bool
	}{
		{distributionName: "awf-plugin-notifier", runtimeID: "notifier", operation: "notifier.send", suppressGuidance: true},
		{distributionName: "awf-plugin-alerts", runtimeID: "alerts", operation: "alerts.send"},
	}
	for _, tt := range tests {
		t.Run(tt.runtimeID, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			env, _ := pluginInitIntegrationEnv(t, goVersion)
			workspace := t.TempDir()
			outputDir := filepath.Join(workspace, tt.distributionName)
			storageDir := filepath.Join(workspace, "storage")
			runPluginInitIntegrationCommand(t, ctx, workspace, env, awfBin,
				"plugin", "init", tt.distributionName, "--kind", "canonical-port", "--output", outputDir, "--storage", storageDir)
			runPluginInitIntegrationCommand(t, ctx, outputDir, env, "make", "install-local")
			runPluginInitIntegrationCommand(t, ctx, outputDir, env, awfBin,
				"plugin", "enable", tt.distributionName, "--storage", storageDir)
			installedBinary := filepath.Join(envValue(env, "HOME"), ".local", "share", "awf", "plugins", tt.runtimeID, tt.distributionName)
			assertPluginInitOperationDiagnostic(t, ctx, installedBinary, canonicalUnsupportedMessage)

			workflowName := tt.runtimeID + " unsupported rich"
			workflowPath := filepath.Join(outputDir, "examples", "unsupported-rich.yaml")
			workflowSource := strings.TrimSpace(`name: `+workflowName+`
version: "1.0"
states:
  initial: send
  send:
    type: operation
    operation: `+tt.operation+`
    inputs:
      channel: general
      text: confidential-marker-text
      rich:
        secret_marker: must-not-leak
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
			`) + "\n"
			require.NoError(t, os.WriteFile(workflowPath, []byte(workflowSource), 0o600))

			output, runErr := runPluginInitIntegrationCommandExpectError(t, ctx, outputDir, env, awfBin,
				"run", workflowPath, "--storage", storageDir)
			exitErr, ok := runErr.(interface{ ExitCode() int })
			require.True(t, ok, "real process error must expose ExitCode: %T", runErr)
			assert.Equal(t, cli.ExitExecution, exitErr.ExitCode())
			if tt.suppressGuidance {
				assert.NotContains(t, output, canonicalUnsupportedMessage)
			}
			assert.Contains(t, output, "operation returned failure")
			execution := loadPluginInitExecution(t, storageDir, workflowName)
			assert.Equal(t, workflow.StatusFailed, execution.Status)
			step := execution.States["send"]
			assert.Equal(t, workflow.StatusFailed, step.Status)
			assert.Equal(t, "step execution failed", step.Error)
			assert.NotContains(t, step.Error, canonicalUnsupportedMessage)
			t.Logf("runtime_id=%s operation=%s exit=%d workflow_status=%s step_status=%s guidance_visible=%t step_error=%q",
				tt.runtimeID, tt.operation, exitErr.ExitCode(), execution.Status, step.Status,
				strings.Contains(output, canonicalUnsupportedMessage), step.Error)

			privateOrSensitiveValues := []string{
				"confidential-marker-text", "must-not-leak", `secret_marker`,
				"generated mock adapter does not support rich content", "errUnsupportedRich", "map[secret_marker:must-not-leak]",
			}
			privateOrSensitiveValues = append(privateOrSensitiveValues, pluginInitSensitivePaths(env, workspace)...)
			for _, value := range privateOrSensitiveValues {
				assert.NotContains(t, output, value)
				assert.NotContains(t, step.Error, value)
			}
		})
	}
}

func assertPluginInitOperationDiagnostic(t *testing.T, ctx context.Context, binary, wantError string) {
	t.Helper()
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  sdk.Handshake,
		Plugins:          goplugin.PluginSet{"awf-plugin": &pluginInitRPCClient{}},
		Cmd:              exec.CommandContext(ctx, binary), //nolint:gosec // Test executes the generated binary installed in its private temporary HOME.
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
	})
	t.Cleanup(client.Kill)
	rpcClient, err := client.Client()
	require.NoError(t, err)
	dispensed, err := rpcClient.Dispense("awf-plugin")
	require.NoError(t, err)
	bundle, ok := dispensed.(*pluginInitRPCBundle)
	require.True(t, ok)
	_, err = bundle.plugin.Init(ctx, &pluginv1.InitRequest{})
	require.NoError(t, err)
	response, err := bundle.operation.Execute(ctx, &pluginv1.ExecuteRequest{
		Operation: "send",
		Inputs: map[string][]byte{
			"channel": []byte(`"general"`),
			"text":    []byte(`"confidential-marker-text"`),
			"rich":    []byte(`{"secret_marker":"must-not-leak"}`),
		},
	})
	require.NoError(t, err)
	assert.False(t, response.Success)
	assert.Empty(t, response.Output)
	assert.Empty(t, response.Data)
	assert.Equal(t, wantError, response.Error)
	_, err = bundle.plugin.Shutdown(ctx, &pluginv1.ShutdownRequest{})
	require.NoError(t, err)
	require.NoError(t, rpcClient.Close())
}

func TestPluginInitIntegration_UnsupportedKindFailsWithoutCreatingOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	awfBin := buildPluginInitIntegrationAWF(t, ctx)
	env, _ := pluginInitIntegrationEnv(t, rootGoDirective(t, pluginInitIntegrationRepoRoot(t)))
	workspace := t.TempDir()
	outputDir := filepath.Join(workspace, "awf-plugin-validator")
	output, _ := runPluginInitIntegrationCommandExpectError(t, ctx, workspace, env, awfBin,
		"plugin", "init", "awf-plugin-validator", "--kind", "validator", "--output", outputDir)
	assert.Contains(t, output, `unsupported plugin init kind "validator"; supported kinds are "operation" and "canonical-port"`)
	assert.NoDirExists(t, outputDir)
}

func buildPluginInitIntegrationAWF(t *testing.T, ctx context.Context) string {
	t.Helper()
	repoRoot := pluginInitIntegrationRepoRoot(t)
	binPath := filepath.Join(t.TempDir(), "awf")
	runPluginInitIntegrationCommand(t, ctx, repoRoot, os.Environ(), "go", "build", "-buildvcs=false", "-o", binPath, "./cmd/awf")
	return binPath
}

func pluginInitIntegrationEnv(t *testing.T, goVersion string) ([]string, []string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	pluginsDir := filepath.Join(home, ".local", "share", "awf", "plugins")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	goPath, err := exec.LookPath("go")
	require.NoError(t, err)
	makePath, err := exec.LookPath("make")
	require.NoError(t, err)
	env := []string{
		"PATH=" + strings.Join([]string{filepath.Dir(goPath), filepath.Dir(makePath)}, string(os.PathListSeparator)),
		"GOTOOLCHAIN=local",
		"GOPATH=" + filepath.Join(root, "gopath"),
		"GOMODCACHE=" + filepath.Join(root, "gomodcache"),
		"GOCACHE=" + filepath.Join(root, "gocache"),
		"GOFLAGS=-mod=mod -buildvcs=false",
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"AWF_PLUGINS_PATH=" + pluginsDir,
		"AWF_CONFIG_PATH=",
		"AWF_AUDIT_LOG=off",
	}
	verifyPluginInitGoVersion(t, t.Context(), root, env, goVersion)
	keys := make([]string, 0, len(env))
	for _, item := range env {
		keys = append(keys, strings.SplitN(item, "=", 2)[0])
	}
	t.Cleanup(func() {
		_ = filepath.Walk(envValue(env, "GOMODCACHE"), func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			return os.Chmod(path, info.Mode()|0o700)
		})
	})
	return env, keys
}

func verifyPluginInitGoVersion(t *testing.T, ctx context.Context, dir string, env []string, goVersion string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "go", "env", "GOVERSION")
	cmd.Dir, cmd.Env = dir, env
	output, err := cmd.Output()
	require.NoError(t, err)
	actual, minimum := strings.TrimSpace(string(output)), "go"+goVersion
	require.True(t, pluginInitGoVersionAtLeast(actual, minimum), "got Go version %q, require at least %q", actual, minimum)
	return actual
}

func pluginInitGoVersionAtLeast(actual, minimum string) bool {
	return version.IsValid(actual) && version.IsValid(minimum) && version.Compare(actual, minimum) >= 0
}

func TestPluginInitGoVersionAtLeast(t *testing.T) {
	for _, tt := range []struct {
		actual string
		want   bool
	}{
		{"go1.26.10", true},
		{"go1.26.11", true},
		{"go1.27.4", true},
		{"go1.26.9", false},
		{"invalid", false},
		{"", false},
	} {
		assert.Equal(t, tt.want, pluginInitGoVersionAtLeast(tt.actual, "go1.26.10"), "actual=%q", tt.actual)
	}
	assert.False(t, pluginInitGoVersionAtLeast("go1.26.10", "invalid"))
}

func rootGoDirective(t *testing.T, repoRoot string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	require.NoError(t, err)
	match := regexp.MustCompile(`(?m)^go\s+([^\s]+)\s*$`).FindSubmatch(data)
	require.Len(t, match, 2)
	return string(match[1])
}

func pluginInitIntegrationRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Clean(filepath.Join(wd, "..", "..", ".."))
}

func runPluginInitIntegrationCommand(t *testing.T, ctx context.Context, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %v failed in %s:\n%s", name, args, dir, output)
	return string(output)
}

func runPluginInitIntegrationCommandExpectError(t *testing.T, ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	output, err := cmd.CombinedOutput()
	require.Error(t, err, "%s %v unexpectedly succeeded in %s:\n%s", name, args, dir, output)
	return string(output), err
}

func loadPluginInitExecution(t *testing.T, storageDir, workflowName string) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storageDir, "states"))
	ids, err := stateStore.List(context.Background())
	require.NoError(t, err)
	for _, id := range ids {
		execution, loadErr := stateStore.Load(context.Background(), id)
		require.NoError(t, loadErr)
		if execution.WorkflowName == workflowName {
			return execution
		}
	}
	t.Fatalf("persisted execution for workflow %q not found", workflowName)
	return nil
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}

func pluginInitSensitivePaths(env []string, workspace string) []string {
	paths := []string{workspace}
	for _, key := range []string{"HOME", "GOPATH", "GOMODCACHE", "GOCACHE", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		paths = append(paths, envValue(env, key))
	}
	return paths
}
