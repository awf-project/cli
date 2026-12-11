//go:build integration

// Feature: 476
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/workflow"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	globalPluginName       = "validation-test"
	globalPluginBinaryName = "awf-plugin-validation-test"
	globalPluginOperation  = "validation-test.echo"
	globalPluginStep       = "invoke"
)

type globalPluginCommandResult struct {
	stdout string
	stderr string
	err    error
}

type globalPluginFileHashes struct {
	binary   string
	manifest string
}

type globalPluginCleanupController struct {
	cleanup         func()
	lifecyclePath   string
	gracefulTimeout time.Duration
	forceTimeout    time.Duration
	killProcess     func(int) error
	processRunning  func(int) bool
	shutdownOnce    sync.Once
	shutdownErr     error
}

func newGlobalPluginCleanupController(
	cleanup func(),
	lifecyclePath string,
	gracefulTimeout, forceTimeout time.Duration,
) *globalPluginCleanupController {
	return &globalPluginCleanupController{
		cleanup:         cleanup,
		lifecyclePath:   lifecyclePath,
		gracefulTimeout: gracefulTimeout,
		forceTimeout:    forceTimeout,
		killProcess: func(pid int) error {
			err := syscall.Kill(pid, syscall.SIGKILL)
			if errorsIsProcessMissing(err) {
				return nil
			}
			return err
		},
		processRunning: func(pid int) bool {
			err := syscall.Kill(pid, 0)
			return err == nil || !errorsIsProcessMissing(err)
		},
	}
}

func (c *globalPluginCleanupController) Shutdown() error {
	c.shutdownOnce.Do(func() {
		c.shutdownErr = c.shutdown()
	})
	return c.shutdownErr
}

func (c *globalPluginCleanupController) shutdown() error {
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		c.cleanup()
	}()

	gracefulTimer := time.NewTimer(c.gracefulTimeout)
	defer gracefulTimer.Stop()
	select {
	case <-cleanupDone:
		return nil
	case <-gracefulTimer.C:
	}

	pids, err := activeGlobalPluginLifecyclePIDs(c.lifecyclePath)
	if err != nil {
		return fmt.Errorf("plugin shutdown exceeded %s and lifecycle evidence is unavailable: %w", c.gracefulTimeout, err)
	}

	killFailures := make([]string, 0)
	for _, pid := range pids {
		if !c.processRunning(pid) {
			continue
		}
		if killErr := c.killProcess(pid); killErr != nil {
			killFailures = append(killFailures, fmt.Sprintf("pid %d: %v", pid, killErr))
		}
	}

	forceTimer := time.NewTimer(c.forceTimeout)
	defer forceTimer.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	cleanupFinished := false
	waitForCleanup := cleanupDone
	for {
		allProcessesStopped := true
		for _, pid := range pids {
			if c.processRunning(pid) {
				allProcessesStopped = false
				break
			}
		}
		if cleanupFinished && allProcessesStopped {
			return fmt.Errorf(
				"plugin shutdown exceeded %s; force-stopped lifecycle processes %v",
				c.gracefulTimeout,
				pids,
			)
		}

		select {
		case <-waitForCleanup:
			cleanupFinished = true
			waitForCleanup = nil
		case <-poll.C:
		case <-forceTimer.C:
			return fmt.Errorf(
				"plugin shutdown exceeded %s and force-stop did not complete within %s (pids=%v, cleanup_finished=%t, kill_failures=%v)",
				c.gracefulTimeout,
				c.forceTimeout,
				pids,
				cleanupFinished,
				killFailures,
			)
		}
	}
}

func activeGlobalPluginLifecyclePIDs(path string) ([]int, error) {
	contents, err := os.ReadFile(path) //nolint:gosec // test-owned lifecycle path
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	starts := make(map[int]int)
	exits := make(map[int]int)
	orderedPIDs := make([]int, 0)
	seen := make(map[int]struct{})
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		if line == "" {
			continue
		}
		event, rawPID, found := strings.Cut(line, ":")
		if !found {
			return nil, fmt.Errorf("invalid lifecycle record %q", line)
		}
		pid, parseErr := strconv.Atoi(rawPID)
		if parseErr != nil || pid <= 0 {
			return nil, fmt.Errorf("invalid lifecycle process ID %q", rawPID)
		}
		switch event {
		case "start":
			starts[pid]++
			if _, ok := seen[pid]; !ok {
				seen[pid] = struct{}{}
				orderedPIDs = append(orderedPIDs, pid)
			}
		case "exit":
			exits[pid]++
		default:
			return nil, fmt.Errorf("invalid lifecycle event %q", event)
		}
	}

	activePIDs := make([]int, 0, len(orderedPIDs))
	for _, pid := range orderedPIDs {
		if starts[pid] > exits[pid] {
			activePIDs = append(activePIDs, pid)
		}
	}
	return activePIDs, nil
}

func TestGlobalPluginCleanupControllerBoundsStalledCleanup(t *testing.T) {
	const stalledPID = 4242

	lifecyclePath := filepath.Join(t.TempDir(), "lifecycle.log")
	require.NoError(t, os.WriteFile(lifecyclePath, []byte("start:4242\n"), 0o600))

	releaseCleanup := make(chan struct{})
	cleanupReturned := make(chan struct{})
	controller := newGlobalPluginCleanupController(
		func() {
			<-releaseCleanup
			close(cleanupReturned)
		},
		lifecyclePath,
		20*time.Millisecond,
		100*time.Millisecond,
	)
	killed := make(chan int, 1)
	controller.killProcess = func(pid int) error {
		killed <- pid
		close(releaseCleanup)
		return nil
	}
	controller.processRunning = func(int) bool {
		select {
		case <-cleanupReturned:
			return false
		default:
			return true
		}
	}

	startedAt := time.Now()
	shutdownErr := controller.Shutdown()
	require.Error(t, shutdownErr)
	assert.Less(t, time.Since(startedAt), time.Second)
	assert.Equal(t, stalledPID, <-killed)
	assert.Contains(t, shutdownErr.Error(), "force-stopped")

	select {
	case <-cleanupReturned:
	case <-time.After(time.Second):
		t.Fatal("forced cleanup did not return")
	}

	reentryStartedAt := time.Now()
	assert.EqualError(t, controller.Shutdown(), shutdownErr.Error())
	assert.Less(t, time.Since(reentryStartedAt), 50*time.Millisecond)
}

func TestGloballyInstalledPluginIsUsableAcrossProjects(t *testing.T) {
	const (
		configCanary      = "plugin-configuration-output-canary"
		environmentCanary = "plugin-environment-output-canary"
		passwordCanary    = "release-password-output-canary"
		queryCanary       = "release-query-output-canary"
		sourceDataCanary  = "plugin-source-data-output-canary"
		tokenCanary       = "github-token-output-canary"
		userinfoCanary    = "release-userinfo-output-canary"
	)

	root := t.TempDir()
	projectA := filepath.Join(root, "project-a")
	projectB := filepath.Join(root, "project-b")
	storageDir := filepath.Join(root, "storage")
	dataHome := filepath.Join(root, "xdg-data")
	excludedPluginsDir := filepath.Join(root, "excluded-plugins")
	dispatchRecord := filepath.Join(root, "dispatch.log")
	lifecycleRecord := filepath.Join(root, "lifecycle.log")
	for _, dir := range []string{projectA, projectB, excludedPluginsDir, filepath.Join(root, "home")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	for key, value := range map[string]string{
		"AWF_AUDIT_LOG":                   "off",
		"AWF_CONFIG_PATH":                 "",
		"AWF_PLUGIN":                      "",
		"AWF_PLUGINS_PATH":                "",
		"AWF_VALIDATION_DISPATCH_RECORD":  dispatchRecord,
		"AWF_VALIDATION_ENV_CANARY":       environmentCanary,
		"AWF_VALIDATION_LIFECYCLE_RECORD": lifecycleRecord,
		"GITHUB_TOKEN":                    tokenCanary,
		"HOME":                            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME":                 filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME":                   dataHome,
		"XDG_STATE_HOME":                  filepath.Join(root, "xdg-state"),
	} {
		t.Setenv(key, value)
	}

	hostLog, err := os.Create(filepath.Join(root, "host.log"))
	require.NoError(t, err)
	previousStderr := os.Stderr
	os.Stderr = hostLog
	t.Cleanup(func() {
		os.Stderr = previousStderr
		require.NoError(t, hostLog.Close())
	})

	testExecutable, err := os.Executable()
	require.NoError(t, err)
	testExecutableBytes, err := os.ReadFile(testExecutable)
	require.NoError(t, err)
	manifest := []byte("name: validation-test\nversion: 1.0.0\nawf_version: \">=0.1.0\"\ncapabilities:\n  - operations\n")
	archive := createPluginReleaseTarball(t, globalPluginBinaryName, testExecutableBytes, manifest)
	fixture := newPluginInstallReleaseFixture(t, globalPluginName, archive, func(
		w http.ResponseWriter,
		r *http.Request,
		fixture *pluginInstallReleaseFixture,
	) bool {
		if !strings.Contains(r.URL.Path, "/releases") {
			return false
		}
		assetURL, parseErr := url.Parse(fixture.server.URL + "/downloads/" + fixture.assetName)
		require.NoError(t, parseErr)
		assetURL.User = url.UserPassword(userinfoCanary, passwordCanary)
		query := assetURL.Query()
		query.Set("token", queryCanary)
		assetURL.RawQuery = query.Encode()
		checksumURL := *assetURL
		checksumURL.Path = "/downloads/checksums.txt"
		releases := []map[string]any{{
			"tag_name": "v1.0.0",
			"assets": []map[string]any{
				{"name": fixture.assetName, "browser_download_url": assetURL.String()},
				{"name": "checksums.txt", "browser_download_url": checksumURL.String()},
			},
		}}
		require.NoError(t, json.NewEncoder(w).Encode(releases))
		return true
	})
	t.Setenv("GITHUB_API_URL", fixture.server.URL)

	t.Chdir(projectA)
	installCtx, cancelInstall := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelInstall()
	installStdout, installStderr, installErr := executePluginInstallContract(
		t,
		installCtx,
		storageDir,
		[]string{"plugin", "install", "testorg/awf-plugin-validation-test", "--global"},
	)
	require.NoError(t, installErr, installStdout+installStderr)
	results := []globalPluginCommandResult{{stdout: installStdout, stderr: installStderr, err: installErr}}

	globalPluginDir := filepath.Join(dataHome, "awf", "plugins", globalPluginName)
	globalBinary := filepath.Join(globalPluginDir, globalPluginBinaryName)
	globalManifest := filepath.Join(globalPluginDir, "plugin.yaml")
	require.FileExists(t, globalBinary)
	require.FileExists(t, globalManifest)
	installedHashes := hashGlobalPluginFiles(t, globalBinary, globalManifest)

	stateStore := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(storageDir, "plugins"))
	stateCtx, cancelState := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelState()
	require.NoError(t, stateStore.Load(stateCtx))
	sourceData := stateStore.GetSourceData(globalPluginName)
	require.NotNil(t, sourceData)
	sourceData = cloneGlobalPluginValues(sourceData)
	sourceData["redaction_canary"] = sourceDataCanary
	require.NoError(t, stateStore.SetSourceData(stateCtx, globalPluginName, sourceData))
	require.NoError(t, stateStore.SetConfig(stateCtx, globalPluginName, map[string]any{
		"credential": configCanary,
	}))
	require.NoError(t, stateStore.Save(stateCtx))

	writeGlobalPluginWorkflow(t, projectA, "global-plugin-project-a")
	writeGlobalPluginWorkflow(t, projectB, "global-plugin-project-b")
	runA := executeGlobalPluginWorkflow(t, projectA, storageDir, "global-plugin-project-a")
	require.NoError(t, runA.err, runA.stdout+runA.stderr)
	results = append(results, runA)
	assertGlobalPluginResult(t, storageDir, "global-plugin-project-a")
	assert.Equal(t, 1, countGlobalPluginDispatches(t, dispatchRecord))
	assert.Equal(t, installedHashes, hashGlobalPluginFiles(t, globalBinary, globalManifest))
	requireGlobalPluginProcessesStopped(t, lifecycleRecord)

	runB := executeGlobalPluginWorkflow(t, projectB, storageDir, "global-plugin-project-b")
	require.NoError(t, runB.err, runB.stdout+runB.stderr)
	results = append(results, runB)
	assertGlobalPluginResult(t, storageDir, "global-plugin-project-b")
	assert.Equal(t, 2, countGlobalPluginDispatches(t, dispatchRecord))
	assert.Equal(t, installedHashes, hashGlobalPluginFiles(t, globalBinary, globalManifest))
	requireGlobalPluginProcessesStopped(t, lifecycleRecord)

	globalTreeBeforeExclusion := snapshotPluginInstallTree(t, globalPluginDir)
	statePath := filepath.Join(storageDir, "plugins", "plugins.json")
	stateBeforeExclusion := requireReadFile(t, statePath)
	lifecycleBeforeExclusion := readOptionalGlobalPluginFile(t, lifecycleRecord)
	t.Setenv("AWF_PLUGINS_PATH", excludedPluginsDir)
	writeGlobalPluginWorkflow(t, projectA, "excluded-global-plugin")
	excluded := executeGlobalPluginWorkflow(t, projectA, storageDir, "excluded-global-plugin")
	require.Error(t, excluded.err)
	results = append(results, excluded)
	var exitCoder interface{ ExitCode() int }
	require.ErrorAs(t, excluded.err, &exitCoder)
	assert.Equal(t, cli.ExitUser, exitCoder.ExitCode())
	var structuredErr *domainerrors.StructuredError
	require.ErrorAs(t, excluded.err, &structuredErr)
	assert.Equal(t, domainerrors.ErrorCodeUserInputValidationFailed, structuredErr.Code)
	exclusionDiagnostic := excluded.stdout + excluded.stderr + excluded.err.Error()
	assert.Contains(t, exclusionDiagnostic, fmt.Sprintf(
		"operation %q not found in step %q",
		globalPluginOperation,
		globalPluginStep,
	))
	assert.Contains(t, exclusionDiagnostic, string(domainerrors.ErrorCodeUserInputValidationFailed))
	assert.Equal(t, 2, countGlobalPluginDispatches(t, dispatchRecord))
	assert.Equal(t, lifecycleBeforeExclusion, readOptionalGlobalPluginFile(t, lifecycleRecord))
	assert.Equal(t, globalTreeBeforeExclusion, snapshotPluginInstallTree(t, globalPluginDir))
	assert.Equal(t, stateBeforeExclusion, requireReadFile(t, statePath))
	requireGlobalPluginProcessesStopped(t, lifecycleRecord)

	t.Setenv("AWF_PLUGINS_PATH", "")
	writeLocalGlobalPluginFixture(t, projectB, testExecutableBytes, manifest)
	localBinary := filepath.Join(projectB, ".awf", "plugins", globalPluginName, globalPluginBinaryName)
	localHash := computeFileChecksum(t, localBinary)
	require.NotEqual(t, installedHashes.binary, localHash)
	require.NoError(t, stateStore.Load(t.Context()))
	_, localEnrolled, missingErr := stateStore.GetInstallationChecksum(globalPluginName, localBinary)
	require.ErrorIs(t, missingErr, infrastructurePlugin.ErrInstallationChecksumMissing)
	require.False(t, localEnrolled)

	// Enroll the local fixture through the same public command a project owner uses.
	t.Chdir(projectB)
	enrollCtx, cancelEnroll := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelEnroll()
	stdout, stderr, verifyErr := executePluginInstallContract(t, enrollCtx, storageDir, []string{
		"plugin", "verify", "--update", globalPluginName,
	})
	require.NoError(t, verifyErr, stdout+stderr)
	require.NoError(t, stateStore.Load(t.Context()))
	for path, expected := range map[string]string{globalBinary: installedHashes.binary, localBinary: localHash} {
		hash, enrolled, lookupErr := stateStore.GetInstallationChecksum(globalPluginName, path)
		require.NoError(t, lookupErr)
		require.True(t, enrolled, "installation at %s", path)
		require.Equal(t, expected, hash)
	}
	require.Equal(t, sourceData, stateStore.GetSourceData(globalPluginName))
	stateAfterEnrollment := requireReadFile(t, statePath)

	writeGlobalPluginWorkflow(t, projectB, "local-plugin-precedence")
	localRun := executeGlobalPluginWorkflow(t, projectB, storageDir, "local-plugin-precedence")
	require.NoError(t, localRun.err, localRun.stdout+localRun.stderr)
	results = append(results, localRun)
	assertGlobalPluginResult(t, storageDir, "local-plugin-precedence")
	assert.Equal(t, 2, countGlobalPluginDispatches(t, dispatchRecord))
	assert.Equal(t, 1, countGlobalPluginDispatches(t, dispatchRecord+".local"))

	// Project A still selects the global executable after project B enrolls its own.
	writeGlobalPluginWorkflow(t, projectA, "global-plugin-after-local")
	globalRun := executeGlobalPluginWorkflow(t, projectA, storageDir, "global-plugin-after-local")
	require.NoError(t, globalRun.err, globalRun.stdout+globalRun.stderr)
	results = append(results, globalRun)
	assertGlobalPluginResult(t, storageDir, "global-plugin-after-local")
	assert.Equal(t, 3, countGlobalPluginDispatches(t, dispatchRecord))
	assert.Equal(t, 1, countGlobalPluginDispatches(t, dispatchRecord+".local"))
	assert.Equal(t, installedHashes, hashGlobalPluginFiles(t, globalBinary, globalManifest))
	assert.Equal(t, globalTreeBeforeExclusion, snapshotPluginInstallTree(t, globalPluginDir))
	assert.Equal(t, stateAfterEnrollment, requireReadFile(t, statePath))
	requireGlobalPluginProcessesStopped(t, lifecycleRecord)

	require.NoError(t, hostLog.Sync())
	hostLogBytes, err := os.ReadFile(hostLog.Name()) //nolint:gosec // test-owned host-log path
	require.NoError(t, err)
	checksumCanary := strings.Fields(fixture.checksum)[0]
	canaries := []string{
		configCanary,
		environmentCanary,
		passwordCanary,
		queryCanary,
		sourceDataCanary,
		tokenCanary,
		userinfoCanary,
		checksumCanary,
		installedHashes.binary,
		localHash,
		"awf-plugin-v1",
	}
	for _, result := range results {
		assertGlobalPluginConfidentiality(t, result, canaries)
	}
	for _, canary := range canaries {
		assert.NotContains(t, string(hostLogBytes), canary)
	}
}

func executeGlobalPluginWorkflow(
	t *testing.T,
	projectDir, storageDir, workflowName string,
) globalPluginCommandResult {
	t.Helper()
	require.NoError(t, os.Chdir(projectDir))
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(projectDir, ".awf", "workflows"))

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd, cleanup := cli.NewRootCommandAutoFacade()
	cleanupController := newGlobalPluginCleanupController(
		cleanup,
		os.Getenv("AWF_VALIDATION_LIFECYCLE_RECORD"),
		5*time.Second,
		5*time.Second,
	)
	t.Cleanup(func() {
		if cleanupErr := cleanupController.Shutdown(); cleanupErr != nil && !t.Failed() {
			t.Errorf("plugin cleanup: %v", cleanupErr)
		}
	})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--storage", storageDir, "--no-color", "run", workflowName})
	err := cmd.ExecuteContext(ctx)

	if cleanupErr := cleanupController.Shutdown(); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}

	return globalPluginCommandResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func writeGlobalPluginWorkflow(t *testing.T, projectDir, workflowName string) {
	t.Helper()
	workflowDir := filepath.Join(projectDir, ".awf", "workflows")
	require.NoError(t, os.MkdirAll(workflowDir, 0o700))
	definition := fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: %s
  %s:
    type: operation
    operation: %s
    inputs: {}
    on_success: done
  done:
    type: terminal
    status: success
`, workflowName, globalPluginStep, globalPluginStep, globalPluginOperation)
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, workflowName+".yaml"), []byte(definition), 0o600))
}

func writeLocalGlobalPluginFixture(t *testing.T, projectDir string, executable, manifest []byte) {
	t.Helper()
	pluginDir := filepath.Join(projectDir, ".awf", "plugins", globalPluginName)
	require.NoError(t, os.MkdirAll(pluginDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), manifest, 0o600))

	sdkBinary := filepath.Join(pluginDir, globalPluginBinaryName+".sdk")
	writeGlobalPluginExecutable(t, sdkBinary, executable)
	wrapper := []byte("#!/bin/sh\n" +
		"record_path=\"${AWF_VALIDATION_DISPATCH_RECORD}.local\"\n" +
		"export AWF_VALIDATION_DISPATCH_RECORD=\"$record_path\"\n" +
		"exec \"$(dirname \"$0\")/" + globalPluginBinaryName + ".sdk\" \"$@\"\n")
	writeGlobalPluginExecutable(t, filepath.Join(pluginDir, globalPluginBinaryName), wrapper)
}

func writeGlobalPluginExecutable(t *testing.T, path string, contents []byte) {
	t.Helper()
	temporary := path + ".tmp"
	require.NoError(t, os.WriteFile(temporary, contents, 0o700))
	require.NoError(t, os.Rename(temporary, path))
}

func assertGlobalPluginResult(t *testing.T, storageDir, workflowName string) {
	t.Helper()
	execution := loadGlobalPluginExecution(t, storageDir, workflowName)
	state, found := execution.States[globalPluginStep]
	require.True(t, found)
	assert.Equal(t, workflow.StatusCompleted, state.Status)
	assert.Equal(t, "echo", state.Response["output"])
}

func loadGlobalPluginExecution(t *testing.T, storageDir, workflowName string) *workflow.ExecutionContext {
	t.Helper()
	stateStore := store.NewJSONStore(filepath.Join(storageDir, "states"))
	ids, err := stateStore.List(t.Context())
	require.NoError(t, err)
	for _, id := range ids {
		execution, loadErr := stateStore.Load(t.Context(), id)
		require.NoError(t, loadErr)
		if execution.WorkflowName == workflowName {
			return execution
		}
	}
	t.Fatalf("persisted execution for workflow %q not found", workflowName)
	return nil
}

func hashGlobalPluginFiles(t *testing.T, binaryPath, manifestPath string) globalPluginFileHashes {
	t.Helper()
	return globalPluginFileHashes{
		binary:   computeFileChecksum(t, binaryPath),
		manifest: computeFileChecksum(t, manifestPath),
	}
}

func countGlobalPluginDispatches(t *testing.T, path string) int {
	t.Helper()
	contents := readOptionalGlobalPluginFile(t, path)
	return strings.Count(string(contents), "dispatch\n")
}

func readOptionalGlobalPluginFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path) //nolint:gosec // test-owned path
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return contents
}

func requireGlobalPluginProcessesStopped(t *testing.T, lifecyclePath string) {
	t.Helper()
	var lastStarts map[int]int
	var lastExits map[int]int
	require.Eventually(t, func() bool {
		lastStarts, lastExits = globalPluginLifecycleCounts(t, lifecyclePath)
		if len(lastStarts) == 0 || !equalGlobalPluginProcessCounts(lastStarts, lastExits) {
			return false
		}
		for pid := range lastStarts {
			if killErr := syscall.Kill(pid, 0); killErr == nil || !errorsIsProcessMissing(killErr) {
				return false
			}
		}
		return true
	}, 5*time.Second, 25*time.Millisecond, "plugin processes still running: starts=%v exits=%v", lastStarts, lastExits)
}

func globalPluginLifecycleCounts(t *testing.T, lifecyclePath string) (map[int]int, map[int]int) {
	t.Helper()
	starts := make(map[int]int)
	exits := make(map[int]int)
	for _, line := range strings.Split(strings.TrimSpace(string(readOptionalGlobalPluginFile(t, lifecyclePath))), "\n") {
		if line == "" {
			continue
		}
		event, rawPID, found := strings.Cut(line, ":")
		if !found {
			return starts, exits
		}
		pid, err := strconv.Atoi(rawPID)
		if err != nil {
			return starts, exits
		}
		switch event {
		case "start":
			starts[pid]++
		case "exit":
			exits[pid]++
		}
	}
	return starts, exits
}

func equalGlobalPluginProcessCounts(starts, exits map[int]int) bool {
	if len(starts) != len(exits) {
		return false
	}
	for pid, count := range starts {
		if exits[pid] != count {
			return false
		}
	}
	return true
}

func errorsIsProcessMissing(err error) bool {
	return err == syscall.ESRCH
}

func cloneGlobalPluginValues(values map[string]any) map[string]any {
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func assertGlobalPluginConfidentiality(
	t *testing.T,
	result globalPluginCommandResult,
	canaries []string,
) {
	t.Helper()
	diagnostic := result.stdout + result.stderr
	if result.err != nil {
		diagnostic += result.err.Error()
	}
	for _, canary := range canaries {
		assert.NotContains(t, diagnostic, canary)
	}
}
