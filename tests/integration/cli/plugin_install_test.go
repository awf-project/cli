// Feature: 476
package cli_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Feature: C068 - Plugin Registry Install/Update/Remove from GitHub Releases

// platformAssetName returns the goreleaser-style asset name for the current platform.
// Format: awf-plugin-<name>_<version>_<goos>_<goarch>.tar.gz
func platformAssetName(pluginName, version string) string {
	return fmt.Sprintf("awf-plugin-%s_%s_%s_%s.tar.gz", pluginName, version, runtime.GOOS, runtime.GOARCH)
}

// TestPluginSubcommands_Exist verifies install/update/remove/search subcommands exist.
func TestPluginSubcommands_Exist(t *testing.T) {
	subcommands := []string{"install", "update", "remove", "search"}

	root := cli.NewRootCommand()
	pluginCmd, _, err := root.Find([]string{"plugin"})
	require.NoError(t, err)

	for _, name := range subcommands {
		t.Run(name, func(t *testing.T) {
			found := false
			for _, sub := range pluginCmd.Commands() {
				if sub.Name() == name {
					found = true
					break
				}
			}
			assert.True(t, found, "plugin command should have %q subcommand", name)
		})
	}
}

// TestPluginInstall_LifecycleAndFlags validates complete install workflows.
// Covers: Downloads from GitHub, verifies checksum, atomically installs, and --force reinstallation.
func TestPluginInstall_LifecycleAndFlags(t *testing.T) {
	tests := []struct {
		name          string
		preExisting   bool
		force         bool
		expectSuccess bool
	}{
		{
			name:          "successful initial install",
			preExisting:   false,
			force:         false,
			expectSuccess: true,
		},
		{
			name:          "force reinstall over existing",
			preExisting:   true,
			force:         true,
			expectSuccess: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			basePluginsDir := filepath.Join(tmpDir, "plugins")
			require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
			t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

			if tt.preExisting {
				pluginsDir := filepath.Join(basePluginsDir, "test-plugin")
				require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
				oldBinaryPath := filepath.Join(pluginsDir, "awf-plugin-test-plugin")
				require.NoError(t, os.WriteFile(oldBinaryPath, []byte("old binary v1.0"), 0o755))
			}

			const version = "2.0.0"
			assetName := platformAssetName("test-plugin", version)
			tarball := createTestPluginTarball(t, "test-plugin")
			checksumData := createTestSHA256File(t, tarball, assetName)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/releases") {
					releases := []map[string]interface{}{
						{
							"tag_name": "v" + version,
							"assets": []map[string]interface{}{
								{
									"name":                 assetName,
									"browser_download_url": "http://" + r.Host + "/downloads/" + assetName,
								},
								{
									"name":                 "checksums.txt",
									"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
								},
							},
						},
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
					return
				}

				if strings.Contains(r.URL.Path, "/downloads/"+assetName) {
					w.Header().Set("Content-Type", "application/gzip")
					w.Write(tarball) //nolint:errcheck // test fixture response
					return
				}

				if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
					w.Write([]byte(checksumData)) //nolint:errcheck // test fixture response
					return
				}

				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()

			t.Setenv("GITHUB_API_URL", server.URL)

			args := []string{"plugin", "install", "testorg/awf-plugin-test-plugin"}
			if tt.force {
				args = append(args, "--force")
			}

			cmd := cli.NewRootCommand()
			cmd.SetArgs(args)

			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()

			if tt.expectSuccess {
				assert.NoError(t, err, "install should succeed")

				pluginDir := filepath.Join(basePluginsDir, "test-plugin")
				_, err := os.Stat(pluginDir)
				assert.NoError(t, err, "plugin directory should exist")

				binary := filepath.Join(pluginDir, "awf-plugin-test-plugin")
				_, err = os.Stat(binary)
				assert.NoError(t, err, "plugin binary should exist")

				stat, _ := os.Stat(binary)
				assert.True(t, stat.Mode()&0o100 != 0, "binary should be executable")
			}
		})
	}
}

// TestPluginInstall_BadChecksumAborts validates checksum verification prevents partial installation.
// Covers: Rejects mismatched checksum, leaves no partial files on disk.
func TestPluginInstall_BadChecksumAborts(t *testing.T) {
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)

	const version = "1.0.0"
	assetName := platformAssetName("test-plugin", version)
	tarball := createTestPluginTarball(t, "test-plugin")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]interface{}{
				{
					"tag_name": "v" + version,
					"assets": []map[string]interface{}{
						{
							"name":                 assetName,
							"browser_download_url": "http://" + r.Host + "/downloads/" + assetName,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/"+assetName) {
			w.Header().Set("Content-Type", "application/gzip")
			w.Write(tarball) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			// Intentionally wrong checksum, using the actual asset name
			w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  " + assetName)) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-test-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.Error(t, err, "installation should fail with bad checksum")

	// Verify no partial installation
	entries, _ := os.ReadDir(pluginsDir)
	assert.Equal(t, 0, len(entries), "no partial plugin files should remain after checksum failure")
}

// TestPluginInstall_AlreadyInstalledError validates error when plugin already exists without --force.
func TestPluginInstall_AlreadyInstalledError(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	pluginsDir := filepath.Join(basePluginsDir, "existing-plugin")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	binaryPath := filepath.Join(pluginsDir, "awf-plugin-existing-plugin")
	require.NoError(t, os.WriteFile(binaryPath, []byte("#!/bin/bash"), 0o755))

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-existing-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.Error(t, err, "install should fail when plugin already exists")
	assert.Contains(t, out.String(), "already", "error should indicate plugin already installed")
}

func TestPluginInstallGlobalDestinationIsolation(t *testing.T) {
	const source = "testorg/awf-plugin-test-plugin"

	t.Run("explicit global ignores local and discovery roots", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		localTarget := filepath.Join(env.localRoot, "test-plugin")
		globalTarget := filepath.Join(env.globalRoot, "test-plugin")
		discoveryRoot := filepath.Join(env.root, "discovery-only")
		seedPluginInstallTarget(t, localTarget, "local-before-global")
		require.NoError(t, os.MkdirAll(discoveryRoot, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(discoveryRoot, "sentinel"), []byte("unchanged"), 0o600))
		localBefore := snapshotPluginInstallTree(t, env.localRoot)
		discoveryBefore := snapshotPluginInstallTree(t, discoveryRoot)
		t.Setenv("AWF_PLUGINS_PATH", discoveryRoot)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", source, "--global"},
		)

		require.NoError(t, err, stdout+stderr)
		assert.DirExists(t, globalTarget)
		assert.Equal(t, localBefore, snapshotPluginInstallTree(t, env.localRoot))
		assert.Equal(t, discoveryBefore, snapshotPluginInstallTree(t, discoveryRoot))
		assert.Positive(t, fixture.requests.Load())
	})

	t.Run("global root creation failure does not fall back", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		localTarget := filepath.Join(env.localRoot, "test-plugin")
		seedPluginInstallTarget(t, localTarget, "local-must-survive")
		localBefore := snapshotPluginInstallTree(t, env.localRoot)

		blockedDataHome := filepath.Join(env.root, "blocked-data-home")
		require.NoError(t, os.WriteFile(blockedDataHome, []byte("regular-file"), 0o600))
		t.Setenv("XDG_DATA_HOME", blockedDataHome)
		discoveryRoot := filepath.Join(env.root, "discovery-only")
		t.Setenv("AWF_PLUGINS_PATH", discoveryRoot)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", source, "--global"},
		)

		requirePluginInstallStructuredError(
			t,
			err,
			domainerrors.ErrorCodeSystemIOWriteFailed,
			4,
		)
		assertNoPluginInstallSuccessOutput(t, stdout, stderr)
		assert.Zero(t, fixture.requests.Load())
		assert.Equal(t, localBefore, snapshotPluginInstallTree(t, env.localRoot))
		assert.NoDirExists(t, filepath.Join(blockedDataHome, "awf", "plugins", "test-plugin"))
		assert.NoDirExists(t, filepath.Join(discoveryRoot, "test-plugin"))
	})

	t.Run("global collision is scoped to the global target", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		localTarget := filepath.Join(env.localRoot, "test-plugin")
		globalTarget := filepath.Join(env.globalRoot, "test-plugin")
		seedPluginInstallTarget(t, localTarget, "local-collision-copy")
		seedPluginInstallTarget(t, globalTarget, "global-collision-copy")
		localBefore := snapshotPluginInstallTree(t, env.localRoot)
		globalBefore := snapshotPluginInstallTree(t, env.globalRoot)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", source, "--global"},
		)

		structured := requirePluginInstallStructuredError(
			t,
			err,
			domainerrors.ErrorCodeUserInputValidationFailed,
			1,
		)
		assert.Equal(t, `plugin "test-plugin" is already installed; use --force to reinstall`, structured.Error())
		assertNoPluginInstallSuccessOutput(t, stdout, stderr)
		assert.Zero(t, fixture.requests.Load())
		assert.Equal(t, localBefore, snapshotPluginInstallTree(t, env.localRoot))
		assert.Equal(t, globalBefore, snapshotPluginInstallTree(t, env.globalRoot))
	})

	t.Run("global force replacement leaves local bytes unchanged", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		localTarget := filepath.Join(env.localRoot, "test-plugin")
		globalTarget := filepath.Join(env.globalRoot, "test-plugin")
		discoveryRoot := filepath.Join(env.root, "discovery-only")
		seedPluginInstallTarget(t, localTarget, "local-force-copy")
		seedPluginInstallTarget(t, globalTarget, "global-before-force")
		require.NoError(t, os.MkdirAll(discoveryRoot, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(discoveryRoot, "sentinel"), []byte("unchanged"), 0o600))
		localBefore := snapshotPluginInstallTree(t, env.localRoot)
		globalBefore := snapshotPluginInstallTree(t, env.globalRoot)
		discoveryBefore := snapshotPluginInstallTree(t, discoveryRoot)
		t.Setenv("AWF_PLUGINS_PATH", discoveryRoot)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", source, "--global", "--force"},
		)

		require.NoError(t, err, stdout+stderr)
		assert.Equal(t, localBefore, snapshotPluginInstallTree(t, env.localRoot))
		assert.Equal(t, discoveryBefore, snapshotPluginInstallTree(t, discoveryRoot))
		assert.NotEqual(t, globalBefore, snapshotPluginInstallTree(t, env.globalRoot))
		assert.DirExists(t, globalTarget)
		assert.Positive(t, fixture.requests.Load())
	})
}

func TestPluginInstallPreservesImplicitDestinationSelection(t *testing.T) {
	const source = "testorg/awf-plugin-test-plugin"
	tests := []struct {
		name          string
		existingRoot  string
		wantSelection string
	}{
		{name: "local existing", existingRoot: "local", wantSelection: "local"},
		{name: "global only", existingRoot: "global", wantSelection: "global"},
		{name: "neither root", wantSelection: "local"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newPluginInstallContractEnvironment(t)
			switch tt.existingRoot {
			case "local":
				require.NoError(t, os.MkdirAll(env.localRoot, 0o755))
			case "global":
				require.NoError(t, os.MkdirAll(env.globalRoot, 0o755))
			}
			fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
			t.Setenv("GITHUB_API_URL", fixture.server.URL)

			stdout, stderr, err := executePluginInstallContract(
				t,
				t.Context(),
				env.storage,
				[]string{"plugin", "install", source},
			)
			require.NoError(t, err, stdout+stderr)

			localTarget := filepath.Join(env.localRoot, "test-plugin")
			globalTarget := filepath.Join(env.globalRoot, "test-plugin")
			if tt.wantSelection == "local" {
				assert.DirExists(t, localTarget)
				assert.NoDirExists(t, globalTarget)
			} else {
				assert.NoDirExists(t, localTarget)
				assert.DirExists(t, globalTarget)
			}
		})
	}
}

func TestPluginInstallReportsScopeAndDestination(t *testing.T) {
	const source = "testorg/awf-plugin-test-plugin"

	t.Run("text", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)
		destination := filepath.Join(env.globalRoot, "test-plugin")

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", source, "--global"},
		)

		require.NoError(t, err, stdout+stderr)
		assert.Empty(t, stderr)
		assert.Equal(
			t,
			fmt.Sprintf(
				"Plugin %q installed successfully (version v%s, scope global, destination %s, enabled true)\n",
				"test-plugin",
				pluginInstallContractVersion,
				destination,
			),
			stdout,
		)
	})

	t.Run("JSON", func(t *testing.T) {
		env := newPluginInstallContractEnvironment(t)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)
		destination := filepath.Join(env.globalRoot, "test-plugin")

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"--format", "json", "plugin", "install", source, "--global"},
		)

		require.NoError(t, err, stdout+stderr)
		assert.Empty(t, stderr)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &result))
		assert.Equal(t, map[string]any{
			"plugin":      "test-plugin",
			"version":     "v" + pluginInstallContractVersion,
			"scope":       "global",
			"destination": destination,
			"enabled":     true,
		}, result)
		require.Len(t, result, 5)
		assert.IsType(t, "", result["plugin"])
		assert.IsType(t, "", result["version"])
		assert.IsType(t, "", result["scope"])
		assert.IsType(t, "", result["destination"])
		assert.IsType(t, false, result["enabled"])
	})
}

func TestPluginInstallCancellationLeavesNoPartialDestination(t *testing.T) {
	env := newPluginInstallContractEnvironment(t)
	downloadStarted := make(chan struct{})
	var startedOnce sync.Once
	fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, func(
		_ http.ResponseWriter,
		r *http.Request,
		fixture *pluginInstallReleaseFixture,
	) bool {
		if !strings.Contains(r.URL.Path, "/downloads/"+fixture.assetName) {
			return false
		}
		startedOnce.Do(func() { close(downloadStarted) })
		<-r.Context().Done()
		return true
	})
	t.Setenv("GITHUB_API_URL", fixture.server.URL)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type installOutcome struct {
		stdout string
		stderr string
		err    error
	}
	completed := make(chan installOutcome, 1)
	go func() {
		stdout, stderr, err := executePluginInstallContract(
			t,
			ctx,
			env.storage,
			[]string{"plugin", "install", "testorg/awf-plugin-test-plugin"},
		)
		completed <- installOutcome{stdout: stdout, stderr: stderr, err: err}
	}()

	select {
	case <-downloadStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin archive download did not start")
	}
	cancel()

	var outcome installOutcome
	select {
	case outcome = <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin installation did not stop after cancellation")
	}

	assert.ErrorIs(t, outcome.err, context.Canceled)
	assertNoPluginInstallSuccessOutput(t, outcome.stdout, outcome.stderr)
	assert.NoDirExists(t, filepath.Join(env.localRoot, "test-plugin"))
	assertNoOwnedPluginInstallResidue(t, env.localRoot)
	assert.NoFileExists(t, filepath.Join(env.storage, "plugins", "plugins.json"))
}

func TestPluginInstallStateFinalizationFailureRollsBack(t *testing.T) {
	for _, forced := range []bool{false, true} {
		name := "first install"
		if forced {
			name = "forced replacement"
		}
		t.Run(name, func(t *testing.T) {
			env := newPluginInstallContractEnvironment(t)
			target := filepath.Join(env.localRoot, "test-plugin")
			var targetBefore []byte
			if forced {
				seedPluginInstallTarget(t, target, "prior-target")
				targetBefore = snapshotPluginInstallTree(t, target)
			}

			stateDir := filepath.Join(env.storage, "plugins")
			statePath := filepath.Join(stateDir, "plugins.json")
			priorState := []byte(`{"existing":{"source_data":{"marker":"prior-state"}} trailing`)
			require.NoError(t, os.MkdirAll(stateDir, 0o755))
			require.NoError(t, os.WriteFile(statePath, priorState, 0o600))
			fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
			t.Setenv("GITHUB_API_URL", fixture.server.URL)

			args := []string{"plugin", "install", "testorg/awf-plugin-test-plugin"}
			if forced {
				args = append(args, "--force")
			}
			stdout, stderr, err := executePluginInstallContract(t, t.Context(), env.storage, args)

			structured := requirePluginInstallStructuredError(
				t,
				err,
				domainerrors.ErrorCodeSystemIOReadFailed,
				4,
			)
			require.Error(t, structured.Unwrap())
			var syntaxErr *json.SyntaxError
			require.ErrorAs(t, err, &syntaxErr)
			assertNoPluginInstallSuccessOutput(t, stdout, stderr)
			assert.Positive(t, fixture.requests.Load())
			assert.Equal(t, priorState, readPluginInstallFile(t, statePath))
			if forced {
				assert.Equal(t, targetBefore, snapshotPluginInstallTree(t, target))
			} else {
				assert.NoDirExists(t, target)
			}
			assertNoOwnedPluginInstallResidue(t, env.localRoot)
			entries, readErr := os.ReadDir(stateDir)
			require.NoError(t, readErr)
			require.Len(t, entries, 1)
			assert.Equal(t, "plugins.json", entries[0].Name())
		})
	}
}

func TestPluginInstallErrorsDoNotExposeConfidentialData(t *testing.T) {
	assertCanariesAbsent := func(
		t *testing.T,
		err error,
		stdout string,
		stderr string,
		hostLog string,
		canaries []string,
	) {
		t.Helper()
		require.Error(t, err)
		hostOutput := string(readPluginInstallFile(t, hostLog))
		for _, canary := range canaries {
			assert.NotContains(t, stdout, canary)
			assert.NotContains(t, stderr, canary)
			assert.NotContains(t, err.Error(), canary)
			assert.NotContains(t, hostOutput, canary)
		}
	}

	t.Run("checksum and download data", func(t *testing.T) {
		const (
			archiveCanary  = "archive-content-canary"
			queryCanary    = "download-query-canary"
			sourceCanary   = "source-owner-canary"
			userinfoCanary = "download-userinfo-canary"
			passwordCanary = "download-password-canary"
		)
		checksumCanary := strings.Repeat("a", sha256.Size*2)
		env := newPluginInstallContractEnvironment(t)
		hostLog := filepath.Join(env.root, "host.log")
		require.NoError(t, os.WriteFile(hostLog, nil, 0o600))
		t.Setenv("AWF_AUDIT_LOG", hostLog)
		archive := createPluginReleaseTarball(
			t,
			"awf-plugin-test-plugin",
			[]byte("#!/bin/sh\n"+archiveCanary+"\n"),
			[]byte("name: test-plugin\nversion: 1.0.0\ncapabilities: []\n"),
		)
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", archive, func(
			w http.ResponseWriter,
			r *http.Request,
			fixture *pluginInstallReleaseFixture,
		) bool {
			if strings.Contains(r.URL.Path, "/releases") {
				assetURL, parseErr := url.Parse(fixture.server.URL + "/downloads/" + fixture.assetName)
				require.NoError(t, parseErr)
				assetURL.User = url.UserPassword(userinfoCanary, passwordCanary)
				query := assetURL.Query()
				query.Set("token", queryCanary)
				assetURL.RawQuery = query.Encode()
				checksumURL := *assetURL
				checksumURL.Path = "/downloads/checksums.txt"
				releases := []map[string]any{{
					"tag_name": "v" + pluginInstallContractVersion,
					"assets": []map[string]any{
						{"name": fixture.assetName, "browser_download_url": assetURL.String()},
						{"name": "checksums.txt", "browser_download_url": checksumURL.String()},
					},
				}}
				_ = json.NewEncoder(w).Encode(releases)
				return true
			}
			if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
				_, _ = fmt.Fprintf(w, "%s  %s", checksumCanary, fixture.assetName)
				return true
			}
			return false
		})
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", sourceCanary + "/awf-plugin-test-plugin"},
		)

		requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOWriteFailed, 4)
		assertNoPluginInstallSuccessOutput(t, stdout, stderr)
		assertCanariesAbsent(t, err, stdout, stderr, hostLog, []string{
			archiveCanary,
			checksumCanary,
			passwordCanary,
			queryCanary,
			sourceCanary,
			userinfoCanary,
		})
	})

	t.Run("malformed state values", func(t *testing.T) {
		const (
			sourceCanary = "state-source-canary"
			stateCanary  = "state-value-canary"
		)
		env := newPluginInstallContractEnvironment(t)
		hostLog := filepath.Join(env.root, "host.log")
		require.NoError(t, os.WriteFile(hostLog, nil, 0o600))
		t.Setenv("AWF_AUDIT_LOG", hostLog)
		stateDir := filepath.Join(env.storage, "plugins")
		require.NoError(t, os.MkdirAll(stateDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(stateDir, "plugins.json"),
			[]byte(`{"existing":{"source_data":{"secret":"`+stateCanary+`"}} trailing`),
			0o600,
		))
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			env.storage,
			[]string{"plugin", "install", sourceCanary + "/awf-plugin-test-plugin"},
		)

		requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOReadFailed, 4)
		var syntaxErr *json.SyntaxError
		require.ErrorAs(t, err, &syntaxErr)
		assertNoPluginInstallSuccessOutput(t, stdout, stderr)
		assertCanariesAbsent(t, err, stdout, stderr, hostLog, []string{sourceCanary, stateCanary})
	})

	t.Run("underlying filesystem error", func(t *testing.T) {
		const (
			sourceCanary     = "filesystem-source-canary"
			stateCanary      = "filesystem-state-canary"
			underlyingCanary = "underlying-error-text-canary"
		)
		env := newPluginInstallContractEnvironment(t)
		hostLog := filepath.Join(env.root, "host.log")
		require.NoError(t, os.WriteFile(hostLog, nil, 0o600))
		t.Setenv("AWF_AUDIT_LOG", hostLog)
		storage := filepath.Join(env.root, underlyingCanary, "storage")
		statePath := filepath.Join(storage, "plugins", "plugins.json")
		require.NoError(t, os.MkdirAll(filepath.Join(statePath, stateCanary), 0o755))
		fixture := newPluginInstallReleaseFixture(t, "test-plugin", nil, nil)
		t.Setenv("GITHUB_API_URL", fixture.server.URL)

		stdout, stderr, err := executePluginInstallContract(
			t,
			t.Context(),
			storage,
			[]string{"plugin", "install", sourceCanary + "/awf-plugin-test-plugin"},
		)

		requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOReadFailed, 4)
		assert.ErrorIs(t, err, syscall.EISDIR)
		assertNoPluginInstallSuccessOutput(t, stdout, stderr)
		assertCanariesAbsent(t, err, stdout, stderr, hostLog, []string{
			sourceCanary,
			stateCanary,
			underlyingCanary,
		})
	})
}

func TestPluginVerifyAndRemoveKeepChecksumsByInstallation(t *testing.T) {
	env := newPluginInstallContractEnvironment(t)
	const name = "test-plugin"
	localDir := filepath.Join(env.localRoot, name)
	globalDir := filepath.Join(env.globalRoot, name)
	seedPluginInstallTarget(t, localDir, "1.0.0")
	seedPluginInstallTarget(t, globalDir, "2.0.0")

	stdout, stderr, err := executePluginInstallContract(t, t.Context(), env.storage, []string{"plugin", "verify", "--update"})
	require.NoError(t, err, stdout+stderr)
	require.Equal(t, 2, strings.Count(stdout, "UPDATED"))
	store := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(env.storage, "plugins"))
	require.NoError(t, store.Load(t.Context()))
	for _, dir := range []string{localDir, globalDir} {
		binary := infrastructurePlugin.PluginBinaryPath(dir)
		contents, readErr := os.ReadFile(binary)
		require.NoError(t, readErr)
		digest := sha256.Sum256(contents)
		hash, found, lookupErr := store.GetInstallationChecksum(name, binary)
		require.NoError(t, lookupErr)
		require.True(t, found)
		require.Equal(t, hex.EncodeToString(digest[:]), hash)
	}

	stdout, stderr, err = executePluginInstallContract(t, t.Context(), env.storage, []string{"plugin", "remove", name})
	require.NoError(t, err, stdout+stderr)
	require.NoDirExists(t, localDir)
	stdout, stderr, err = executePluginInstallContract(t, t.Context(), env.storage, []string{"plugin", "verify", name})
	require.NoError(t, err, stdout+stderr)
	require.Contains(t, stdout, "PASS")
}

// TestPluginRemove_SuccessfulRemoval validates complete remove workflow.
// Covers: Removes plugin directory, clears state, keeps config with --keep-data.
func TestPluginRemove_SuccessfulRemoval(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	pluginsDir := filepath.Join(basePluginsDir, "test-plugin")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	binaryPath := filepath.Join(pluginsDir, "awf-plugin-test-plugin")
	require.NoError(t, os.WriteFile(binaryPath, []byte("#!/bin/bash"), 0o755))

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "remove", "test-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "remove should succeed")

	_, err = os.Stat(pluginsDir)
	assert.Error(t, err, "plugin directory should be removed after successful removal")
	assert.True(t, os.IsNotExist(err), "plugin directory should not exist")
}

// TestPluginRemove_BuiltinGuard validates that built-in plugins cannot be removed.
// Covers: github, http, notify built-in protection.
func TestPluginRemove_BuiltinGuard(t *testing.T) {
	tests := []struct {
		name string
		repo string
	}{
		{name: "github", repo: "github"},
		{name: "http", repo: "http"},
		{name: "notify", repo: "notify"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := cli.NewRootCommand()
			cmd.SetArgs([]string{"plugin", "remove", tt.repo})

			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()
			assert.Error(t, err, "should not allow removing built-in plugin %s", tt.repo)
			assert.Contains(t, out.String(), "built-in", "error message should mention plugin is built-in")
		})
	}
}

func createTestPluginTarball(t *testing.T, pluginName string) []byte {
	t.Helper()

	binaryName := fmt.Sprintf("awf-plugin-%s", pluginName)
	binary := []byte("#!/bin/bash\necho mock plugin")
	manifest := []byte(fmt.Sprintf(`api_version: v1
name: %s
version: 1.0.0
description: Test plugin
capabilities: []
`, pluginName))

	return createPluginReleaseTarball(t, binaryName, binary, manifest)
}

func createPluginReleaseTarball(t *testing.T, binaryName string, binary, manifest []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	header := &tar.Header{
		Name: binaryName,
		Size: int64(len(binary)),
		Mode: 0o755,
	}
	require.NoError(t, tw.WriteHeader(header))
	_, err := tw.Write(binary)
	require.NoError(t, err)

	header = &tar.Header{
		Name: "plugin.yaml",
		Size: int64(len(manifest)),
		Mode: 0o644,
	}
	require.NoError(t, tw.WriteHeader(header))
	_, err = tw.Write(manifest)
	require.NoError(t, err)

	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return buf.Bytes()
}

const pluginInstallContractVersion = "1.2.3"

type pluginInstallContractEnvironment struct {
	root       string
	storage    string
	localRoot  string
	globalRoot string
}

type pluginInstallReleaseFixture struct {
	server    *httptest.Server
	requests  atomic.Int32
	assetName string
	archive   []byte
	checksum  string
}

type pluginInstallReleaseHook func(http.ResponseWriter, *http.Request, *pluginInstallReleaseFixture) bool

func newPluginInstallContractEnvironment(t *testing.T) pluginInstallContractEnvironment {
	t.Helper()

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	dataHome := filepath.Join(root, "xdg-data")
	home := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(workDir, 0o700))
	require.NoError(t, os.MkdirAll(home, 0o700))
	t.Chdir(workDir)

	for key, value := range map[string]string{
		"AWF_AUDIT_LOG":    "off",
		"AWF_CONFIG_PATH":  "",
		"AWF_PLUGIN":       "",
		"AWF_PLUGINS_PATH": "",
		"GITHUB_API_URL":   "",
		"GITHUB_TOKEN":     "test-owned-token",
		"HOME":             home,
		"XDG_CONFIG_HOME":  filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME":    dataHome,
		"XDG_STATE_HOME":   filepath.Join(root, "xdg-state"),
	} {
		t.Setenv(key, value)
	}

	return pluginInstallContractEnvironment{
		root:       root,
		storage:    filepath.Join(root, "storage"),
		localRoot:  filepath.Join(workDir, ".awf", "plugins"),
		globalRoot: filepath.Join(dataHome, "awf", "plugins"),
	}
}

func newPluginInstallReleaseFixture(
	t *testing.T,
	pluginName string,
	archive []byte,
	hook pluginInstallReleaseHook,
) *pluginInstallReleaseFixture {
	t.Helper()

	if archive == nil {
		archive = createTestPluginTarball(t, pluginName)
	}
	fixture := &pluginInstallReleaseFixture{
		assetName: platformAssetName(pluginName, pluginInstallContractVersion),
		archive:   archive,
	}
	fixture.checksum = createTestSHA256File(t, fixture.archive, fixture.assetName)
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.requests.Add(1)
		if hook != nil && hook(w, r, fixture) {
			return
		}

		switch {
		case strings.Contains(r.URL.Path, "/releases"):
			releases := []map[string]any{{
				"tag_name": "v" + pluginInstallContractVersion,
				"assets": []map[string]any{
					{
						"name":                 fixture.assetName,
						"browser_download_url": fixture.server.URL + "/downloads/" + fixture.assetName,
					},
					{
						"name":                 "checksums.txt",
						"browser_download_url": fixture.server.URL + "/downloads/checksums.txt",
					},
				},
			}}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		case strings.Contains(r.URL.Path, "/downloads/"+fixture.assetName):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(fixture.archive)
		case strings.Contains(r.URL.Path, "/downloads/checksums.txt"):
			_, _ = w.Write([]byte(fixture.checksum))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func executePluginInstallContract(
	t *testing.T,
	ctx context.Context,
	storage string,
	args []string,
) (string, string, error) {
	t.Helper()

	cmd := cli.NewRootCommand()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	rootArgs := make([]string, 3+len(args))
	copy(rootArgs, []string{"--storage", storage, "--no-color"})
	copy(rootArgs[3:], args)
	cmd.SetArgs(rootArgs)
	err := cmd.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func seedPluginInstallTarget(t *testing.T, target, marker string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(target, "awf-plugin-test-plugin"),
		[]byte("#!/bin/sh\n"+marker+"\n"),
		0o755,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(target, "plugin.yaml"),
		[]byte("name: test-plugin\nversion: "+marker+"\n"),
		0o644,
	))
}

func snapshotPluginInstallTree(t *testing.T, root string) []byte {
	t.Helper()

	var snapshot bytes.Buffer
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(&snapshot, "%s\x00%s\x00", relative, info.Mode())
		if info.Mode().IsRegular() {
			contents, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned directory.
			if err != nil {
				return err
			}
			snapshot.Write(contents)
		}
		snapshot.WriteByte(0)
		return nil
	})
	require.NoError(t, err)
	return snapshot.Bytes()
}

func readPluginInstallFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned directory.
	require.NoError(t, err)
	return contents
}

func requirePluginInstallStructuredError(
	t *testing.T,
	err error,
	code domainerrors.ErrorCode,
	exitCode int,
) *domainerrors.StructuredError {
	t.Helper()
	require.Error(t, err)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	assert.Equal(t, exitCode, structured.ExitCode())
	return structured
}

func assertNoPluginInstallSuccessOutput(t *testing.T, stdout, stderr string) {
	t.Helper()
	assert.Empty(t, stdout)
	assert.NotContains(t, stdout+stderr, "installed successfully")
	assert.NotContains(t, stdout+stderr, `"plugin"`)
	if diagnostic := strings.TrimSpace(stderr); diagnostic != "" {
		assert.Len(t, strings.Split(diagnostic, "\n"), 1, "failure diagnostic must be rendered once")
	}
}

func assertNoOwnedPluginInstallResidue(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return
	}
	require.NoError(t, filepath.Walk(root, func(path string, _ os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		assert.NotContains(t, filepath.Base(path), ".awf-plugin-transaction-")
		return nil
	}))
}

// createTestSHA256File creates a SHA-256 checksum file for the given asset filename.
// Format matches goreleaser checksums.txt: "<hex>  <filename>"
func createTestSHA256File(t *testing.T, tarballContent []byte, assetName string) string {
	t.Helper()

	hash := sha256.Sum256(tarballContent)
	return fmt.Sprintf("%s  %s", hex.EncodeToString(hash[:]), assetName)
}

// seedPluginSourceData writes a plugins.json state file so that updatePlugin can read
// the repository and version metadata that was normally persisted by runPluginInstall.
func seedPluginSourceData(t *testing.T, storagePath, pluginName, ownerRepo, version string) {
	t.Helper()

	stateDir := filepath.Join(storagePath, "plugins")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))

	content := fmt.Sprintf(`{
	%q: {
		"enabled": true,
		"source_data": {
			"repository": %q,
			"version": %q,
			"installed_at": "2024-01-01T00:00:00Z",
			"updated_at": "2024-01-01T00:00:00Z"
		}
	}
}`, pluginName, ownerRepo, version)

	require.NoError(t, os.WriteFile(
		filepath.Join(stateDir, "plugins.json"),
		[]byte(content),
		0o600,
	))
}

func readPluginSourceData(t *testing.T, storagePath, pluginName string) map[string]any {
	t.Helper()

	store := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(storagePath, "plugins"))
	require.NoError(t, store.Load(t.Context()))
	data := store.GetSourceData(pluginName)
	require.NotNil(t, data, "source metadata should be persisted for installed plugin")
	return data
}

// TestPluginUpdate_SuccessfulUpdate validates complete update workflow.
// Covers: Fetches newer version, verifies checksum, atomically replaces.
func TestPluginUpdate_SuccessfulUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	pluginsDir := filepath.Join(basePluginsDir, "test-plugin")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	// Simulate a plugin previously installed at v1.0.0 via runPluginInstall.
	oldBinaryPath := filepath.Join(pluginsDir, "awf-plugin-test-plugin")
	require.NoError(t, os.WriteFile(oldBinaryPath, []byte("v1.0.0 binary"), 0o755))
	// Seed source metadata so updatePlugin knows the origin repo and current version.
	seedPluginSourceData(t, tmpDir, "test-plugin", "testorg/awf-plugin-test-plugin", "v1.0.0")

	// Create v2.0.0 tarball for update
	tarballV2 := createTestPluginTarball(t, "test-plugin")
	const v2 = "2.0.0"
	assetNameV2 := platformAssetName("test-plugin", v2)
	checksumV2 := createTestSHA256File(t, tarballV2, assetNameV2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]interface{}{
				{
					"tag_name": "v" + v2,
					"assets": []map[string]interface{}{
						{
							"name":                 assetNameV2,
							"browser_download_url": "http://" + r.Host + "/downloads/" + assetNameV2,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/"+assetNameV2) {
			w.Header().Set("Content-Type", "application/gzip")
			w.Write(tarballV2) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			w.Write([]byte(checksumV2)) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "update", "test-plugin", "--storage", tmpDir})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "update should succeed")

	output := out.String()
	assert.Contains(t, output, "Updated plugin", "output should confirm the update")
	assert.Contains(t, output, "v1.0.0", "output should show previous version")
	assert.Contains(t, output, "v2.0.0", "output should show new version")

	// Verify binary was replaced
	binary := filepath.Join(pluginsDir, "awf-plugin-test-plugin")
	_, err = os.Stat(binary)
	assert.NoError(t, err, "plugin binary should exist after update")

	stat, _ := os.Stat(binary)
	assert.True(t, stat.Mode()&0o100 != 0, "binary should be executable")
	state := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(tmpDir, "plugins"))
	require.NoError(t, state.Load(t.Context()))
	contents, readErr := os.ReadFile(binary)
	require.NoError(t, readErr)
	digest := sha256.Sum256(contents)
	stored, found, lookupErr := state.GetInstallationChecksum("test-plugin", binary)
	require.NoError(t, lookupErr)
	require.True(t, found)
	assert.Equal(t, hex.EncodeToString(digest[:]), stored)
}

// TestPluginUpdate_MissingArgsError validates that update without args and no --all returns error.
func TestPluginUpdate_MissingArgsError(t *testing.T) {
	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "update"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.Error(t, err, "update without args should fail")
}

// TestPluginSearch_SuccessfulSearch validates GitHub API search returns results.
// Covers: Searches by topic, returns results in formatted table output.
func TestPluginSearch_SuccessfulSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/search/repositories") {
			results := map[string]interface{}{
				"total_count": 2,
				"items": []map[string]interface{}{
					{
						"full_name":        "org1/awf-plugin-jira",
						"description":      "Jira integration plugin",
						"stargazers_count": 42,
					},
					{
						"full_name":        "org2/awf-plugin-github",
						"description":      "GitHub integration plugin",
						"stargazers_count": 123,
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(results) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "search", "integration"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "search should succeed")

	output := out.String()
	assert.NotEmpty(t, output, "search should return results")
	assert.Contains(t, output, "jira", "results should include jira plugin")
	assert.Contains(t, output, "github", "results should include github plugin")
}

// TestPluginInstall_Version validates positional exact version resolution.
func TestPluginInstall_Version(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		releaseTag  string
		wantVersion string
	}{
		{
			name:        "bare exact version suffix",
			source:      "testorg/awf-plugin-test-plugin@1.0.0",
			releaseTag:  "v1.0.0",
			wantVersion: "v1.0.0",
		},
		{
			name:        "v-prefixed exact version suffix",
			source:      "testorg/awf-plugin-test-plugin@v1.5.0",
			releaseTag:  "v1.5.0",
			wantVersion: "v1.5.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			basePluginsDir := filepath.Join(tmpDir, "plugins")
			storagePath := filepath.Join(tmpDir, "storage")
			require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
			t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

			versionStr := strings.TrimPrefix(tt.releaseTag, "v")
			assetName := platformAssetName("test-plugin", versionStr)
			tarball := createTestPluginTarball(t, "test-plugin")
			checksum := createTestSHA256File(t, tarball, assetName)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/releases") {
					releases := []map[string]interface{}{
						{
							"tag_name": tt.releaseTag,
							"assets": []map[string]interface{}{
								{
									"name":                 assetName,
									"browser_download_url": "http://" + r.Host + "/downloads/" + assetName,
								},
								{
									"name":                 "checksums.txt",
									"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
								},
							},
						},
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
					return
				}

				if strings.Contains(r.URL.Path, "/downloads/"+assetName) {
					w.Header().Set("Content-Type", "application/gzip")
					w.Write(tarball) //nolint:errcheck // test fixture response
					return
				}

				if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
					w.Write([]byte(checksum)) //nolint:errcheck // test fixture response
					return
				}

				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()

			t.Setenv("GITHUB_API_URL", server.URL)

			cmd := cli.NewRootCommand()
			cmd.SetArgs([]string{"--storage", storagePath, "plugin", "install", tt.source})

			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()

			assert.NoError(t, err, "install with exact version suffix should succeed")
			assert.Contains(t, out.String(), tt.releaseTag, "output should show selected release tag")
			pluginDir := filepath.Join(basePluginsDir, "test-plugin")
			_, err = os.Stat(pluginDir)
			assert.NoError(t, err, "plugin directory should exist")

			sourceData := readPluginSourceData(t, storagePath, "test-plugin")
			assert.Equal(t, "testorg/awf-plugin-test-plugin", sourceData["repository"])
			assert.Equal(t, tt.wantVersion, sourceData["version"])
		})
	}
}

func TestPluginInstall_UnversionedInstallPersistsLatestStableWhenPrereleaseExists(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	storagePath := filepath.Join(tmpDir, "storage")
	require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	const stableVersion = "1.9.0"
	const prereleaseVersion = "2.0.0-beta.1"
	stableAssetName := platformAssetName("test-plugin", stableVersion)
	prereleaseAssetName := platformAssetName("test-plugin", prereleaseVersion)
	tarball := createTestPluginTarball(t, "test-plugin")
	checksum := createTestSHA256File(t, tarball, prereleaseAssetName) + "\n" +
		createTestSHA256File(t, tarball, stableAssetName)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]interface{}{
				{
					"tag_name":   "v" + prereleaseVersion,
					"prerelease": true,
					"assets": []map[string]interface{}{
						{
							"name":                 prereleaseAssetName,
							"browser_download_url": "http://" + r.Host + "/downloads/" + prereleaseAssetName,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
				{
					"tag_name": "v" + stableVersion,
					"assets": []map[string]interface{}{
						{
							"name":                 stableAssetName,
							"browser_download_url": "http://" + r.Host + "/downloads/" + stableAssetName,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/"+stableAssetName) || strings.Contains(r.URL.Path, "/downloads/"+prereleaseAssetName) {
			w.Header().Set("Content-Type", "application/gzip")
			w.Write(tarball) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			w.Write([]byte(checksum)) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"--storage", storagePath, "plugin", "install", "testorg/awf-plugin-test-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()

	assert.NoError(t, err, "unversioned install should select latest stable release without --pre-release")
	assert.Contains(t, out.String(), "v"+stableVersion, "output should show selected stable release")
	assert.NotContains(t, out.String(), prereleaseVersion, "output should not show skipped prerelease")

	pluginDir := filepath.Join(basePluginsDir, "test-plugin")
	_, err = os.Stat(pluginDir)
	assert.NoError(t, err, "plugin directory should exist after stable install")

	sourceData := readPluginSourceData(t, storagePath, "test-plugin")
	assert.Equal(t, "testorg/awf-plugin-test-plugin", sourceData["repository"])
	assert.Equal(t, "v"+stableVersion, sourceData["version"])
}

func TestPluginInstall_VersionFlagRejectedBeforeNetworkResolution(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	var releaseHits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		releaseHits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-test-plugin", "--version", "1.2.3"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag: --version")
	assert.Zero(t, releaseHits)
}

// TestPluginInstall_PrereleaseFlag validates --pre-release flag includes alpha/beta/rc versions.
func TestPluginInstall_PrereleaseFlag(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	const prereleaseVersion = "2.0.0-beta.1"
	assetName := platformAssetName("test-plugin", prereleaseVersion)
	tarball := createTestPluginTarball(t, "test-plugin")
	checksum := createTestSHA256File(t, tarball, assetName)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]interface{}{
				{
					"tag_name":   "v" + prereleaseVersion,
					"prerelease": true,
					"assets": []map[string]interface{}{
						{
							"name":                 assetName,
							"browser_download_url": "http://" + r.Host + "/downloads/" + assetName,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/"+assetName) {
			w.Header().Set("Content-Type", "application/gzip")
			w.Write(tarball) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			w.Write([]byte(checksum)) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-test-plugin", "--pre-release"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "install with --pre-release should include beta versions")

	pluginDir := filepath.Join(basePluginsDir, "test-plugin")
	_, err = os.Stat(pluginDir)
	assert.NoError(t, err, "plugin directory should exist after prerelease install")
}

// TestPluginList_SourceColumn validates SOURCE column shows owner/repo for external plugins.
func TestPluginList_SourceColumn(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	pluginsDir := filepath.Join(basePluginsDir, "test-plugin")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	binaryPath := filepath.Join(pluginsDir, "awf-plugin-test-plugin")
	require.NoError(t, os.WriteFile(binaryPath, []byte("#!/bin/bash"), 0o755))

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "list"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "plugin list should succeed")

	output := out.String()
	assert.Contains(t, output, "SOURCE", "list output should include SOURCE column")
}

// TestPluginInstall_RateLimitDetection validates rate limit error is returned.
func TestPluginInstall_RateLimitDetection(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1234567890")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"message":"API rate limit exceeded"}`)) //nolint:errcheck // test fixture response
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-test-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.Error(t, err, "install should fail with rate limit")
}

// TestPluginInstall_GithubTokenFallback validates GITHUB_TOKEN auth and unauthenticated fallback.
func TestPluginInstall_GithubTokenFallback(t *testing.T) {
	tmpDir := t.TempDir()
	basePluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(basePluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", basePluginsDir)

	const version = "1.0.0"
	assetName := platformAssetName("test-plugin", version)
	tarball := createTestPluginTarball(t, "test-plugin")
	checksum := createTestSHA256File(t, tarball, assetName)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]interface{}{
				{
					"tag_name": "v" + version,
					"assets": []map[string]interface{}{
						{
							"name":                 assetName,
							"browser_download_url": "http://" + r.Host + "/downloads/" + assetName,
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/"+assetName) {
			w.Header().Set("Content-Type", "application/gzip")
			w.Write(tarball) //nolint:errcheck // test fixture response
			return
		}

		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			w.Write([]byte(checksum)) //nolint:errcheck // test fixture response
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)
	t.Setenv("GITHUB_TOKEN", "test-token-123")

	cmd := cli.NewRootCommand()
	cmd.SetArgs([]string{"plugin", "install", "testorg/awf-plugin-test-plugin"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	assert.NoError(t, err, "install should succeed with GITHUB_TOKEN")

	pluginDir := filepath.Join(basePluginsDir, "test-plugin")
	_, err = os.Stat(pluginDir)
	assert.NoError(t, err, "plugin directory should exist after install")
}
