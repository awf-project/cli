package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorkflowInstall_ValidRepoWithVersion installs workflow pack with pinned version.
func TestWorkflowInstall_ValidRepoWithVersion(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	// Mock GitHub API
	tarball := createTestWorkflowTarballForUnit(t, "speckit")
	checksumData := createTestWorkflowSHA256FileForUnit(t, tarball, "awf-workflow-speckit_1.2.0.tar.gz")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]any{
				{
					"tag_name": "v1.2.0",
					"assets": []map[string]any{
						{
							"name":                 "awf-workflow-speckit_1.2.0.tar.gz",
							"browser_download_url": "http://" + r.Host + "/downloads/awf-workflow-speckit_1.2.0.tar.gz",
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/awf-workflow-speckit") {
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tarball)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			_, _ = w.Write([]byte(checksumData))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cfg := &Config{}
	flags := workflowInstallFlags{global: false, force: false}

	err = runWorkflowInstall(&cobra.Command{}, cfg, "org/awf-workflow-speckit@1.2.0", flags)

	require.NoError(t, err, "should install workflow pack successfully")
}

// TestWorkflowInstall_GlobalFlag sets up conditions for global install.
func TestWorkflowInstall_GlobalFlag(t *testing.T) {
	tmpDir := t.TempDir()
	xdgDataHome := filepath.Join(tmpDir, "data")
	// Restore the package-owned XDG root after this scenario, including when
	// TestMain already isolated audit persistence before the tests started.
	t.Setenv("XDG_DATA_HOME", xdgDataHome)

	cfg := &Config{}
	flags := workflowInstallFlags{global: true, force: false}

	err := runWorkflowInstall(&cobra.Command{}, cfg, "org/awf-workflow-speckit@1.0.0", flags)

	// Global flag prevents .awf/ project check — error comes from GitHub client, not project validation.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), ".awf", "error should come from GitHub client, not project validation")
}

// TestWorkflowInstall_MissingProjectDir fails when .awf/ doesn't exist and not global.
func TestWorkflowInstall_MissingProjectDir(t *testing.T) {
	tmpDir := t.TempDir()

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(tmpDir))

	cfg := &Config{}
	flags := workflowInstallFlags{global: false, force: false}

	err = runWorkflowInstall(&cobra.Command{}, cfg, "org/awf-workflow-speckit@1.0.0", flags)

	require.Error(t, err, "should error when .awf/ missing and not global")
}

// TestWorkflowInstall_InvalidRepoFormat fails with malformed owner/repo.
func TestWorkflowInstall_InvalidRepoFormat(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}
	flags := workflowInstallFlags{global: false, force: false}

	err = runWorkflowInstall(&cobra.Command{}, cfg, "invalid-format", flags)

	require.Error(t, err, "should error for invalid repo format")
}

// TestWorkflowInstall_ForceReplaces verifies --force flag handling.
func TestWorkflowInstall_ForceReplaces(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	packDir := filepath.Join(projDir, ".awf", "workflow-packs", "speckit")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte("name: speckit\n"), 0o644))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}
	flags := workflowInstallFlags{global: false, force: true}

	err = runWorkflowInstall(&cobra.Command{}, cfg, "org/awf-workflow-speckit@1.0.0", flags)

	// With --force, the pack directory check is bypassed and the error comes from
	// the GitHub client (no mock server), not from the existing pack directory.
	require.Error(t, err, "expected network error from GitHub client")
}

// TestWorkflowRemove_DeletesPack removes workflow pack directory.
func TestWorkflowRemove_DeletesPack(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))

	packDir := filepath.Join(projDir, ".awf", "workflow-packs", "speckit")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte("name: speckit\n"), 0o644))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}

	err = runWorkflowRemove(&cobra.Command{}, cfg, "speckit")

	require.NoError(t, err, "should remove local pack directory successfully")
	assert.NoDirExists(t, packDir, "pack directory should be deleted after remove")
}

// Helper functions for unit tests

func createTestWorkflowTarballForUnit(t *testing.T, packName string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	manifestContent := fmt.Sprintf(`name: %s
version: "1.0.0"
description: Test workflow pack
author: test-author
license: MIT
awf_version: ">=0.5.0"
workflows:
  - specify
`, packName)

	header := &tar.Header{
		Name: "manifest.yaml",
		Size: int64(len(manifestContent)),
		Mode: 0o644,
	}
	require.NoError(t, tw.WriteHeader(header))
	_, _ = tw.Write([]byte(manifestContent))

	workflowsDir := "workflows/"
	header = &tar.Header{
		Name:     workflowsDir,
		Mode:     0o755,
		Typeflag: tar.TypeDir,
	}
	require.NoError(t, tw.WriteHeader(header))

	workflowContent := `steps:
  - name: step1
    config:
      provider: github
`
	header = &tar.Header{
		Name: workflowsDir + "specify.yaml",
		Size: int64(len(workflowContent)),
		Mode: 0o644,
	}
	require.NoError(t, tw.WriteHeader(header))
	_, _ = tw.Write([]byte(workflowContent))

	_ = tw.Close()
	_ = gz.Close()

	return buf.Bytes()
}

func createTestWorkflowSHA256FileForUnit(t *testing.T, tarballContent []byte, assetName string) string {
	t.Helper()

	hash := sha256.Sum256(tarballContent)
	hexHash := hex.EncodeToString(hash[:])
	return fmt.Sprintf("%s  %s", hexHash, assetName)
}

// TestWorkflowRemove_PackNotFound fails when pack doesn't exist.
func TestWorkflowRemove_PackNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}

	err = runWorkflowRemove(&cobra.Command{}, cfg, "nonexistent")

	require.Error(t, err, "should error when pack not found in local or global")
}

// TestWorkflowRemove_SearchesGlobal finds pack in global dir if not in local.
func TestWorkflowRemove_SearchesGlobal(t *testing.T) {
	tmpDir := t.TempDir()
	xdgDataHome := filepath.Join(tmpDir, "data")

	globalPackDir := filepath.Join(xdgDataHome, "awf", "workflow-packs", "speckit")
	require.NoError(t, os.MkdirAll(globalPackDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalPackDir, "manifest.yaml"), []byte("name: speckit\n"), 0o644))

	// Restore the package-owned XDG root after this scenario, including when
	// TestMain already isolated audit persistence before the tests started.
	t.Setenv("XDG_DATA_HOME", xdgDataHome)

	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}

	err = runWorkflowRemove(&cobra.Command{}, cfg, "speckit")

	// Pack exists only in global dir; remove should find and delete it.
	require.NoError(t, err, "should remove global pack directory successfully")
	assert.NoDirExists(t, globalPackDir, "global pack directory should be deleted after remove")
}

// TestWorkflowUpdate_SinglePack updates a single pack without --all flag.
func TestWorkflowUpdate_SinglePack(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	// Create local pack directory with state
	packDir := filepath.Join(projDir, ".awf", "workflow-packs", "speckit")
	require.NoError(t, os.MkdirAll(packDir, 0o755))

	// Create state.json with source data pointing to org/repo
	stateContent := `{
		"name": "speckit",
		"enabled": true,
		"source_data": {
			"repository": "org/awf-workflow-speckit",
			"version": "1.0.0",
			"installed_at": "2025-01-01T00:00:00Z",
			"updated_at": "2025-01-01T00:00:00Z"
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "state.json"), []byte(stateContent), 0o644))

	// Create manifest.yaml
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte("name: speckit\nversion: 1.0.0\n"), 0o644))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	// Mock GitHub API
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repos/org/awf-workflow-speckit/releases") {
			releases := []map[string]any{
				{
					"tag_name": "v1.1.0",
					"assets": []map[string]any{
						{
							"name":                 "awf-workflow-speckit_1.1.0.tar.gz",
							"browser_download_url": "http://" + r.Host + "/downloads/pack.tar.gz",
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/pack.tar.gz") {
			tarball := createTestWorkflowTarballForUnit(t, "speckit")
			_, _ = w.Write(tarball)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			tarball := createTestWorkflowTarballForUnit(t, "speckit")
			checksum := createTestWorkflowSHA256FileForUnit(t, tarball, "awf-workflow-speckit_1.1.0.tar.gz")
			_, _ = w.Write([]byte(checksum))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cfg := &Config{}
	flags := workflowUpdateFlags{all: false}

	cmd := &cobra.Command{}
	cmd.SetOut(bytes.NewBuffer(nil))
	cmd.SetErr(bytes.NewBuffer(nil))

	err = runWorkflowUpdate(cmd, cfg, "speckit", flags)

	require.NoError(t, err, "should update single pack successfully")
}

// TestWorkflowUpdate_AllPacks updates all installed packs with --all flag.
func TestWorkflowUpdate_AllPacks(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	// Create two packs: speckit and other-pack
	for _, packName := range []string{"speckit", "other-pack"} {
		packDir := filepath.Join(projDir, ".awf", "workflow-packs", packName)
		require.NoError(t, os.MkdirAll(packDir, 0o755))

		stateContent := fmt.Sprintf(`{
			"name": "%s",
			"enabled": true,
			"source_data": {
				"repository": "org/awf-workflow-%s",
				"version": "1.0.0",
				"installed_at": "2025-01-01T00:00:00Z",
				"updated_at": "2025-01-01T00:00:00Z"
			}
		}`, packName, packName)
		require.NoError(t, os.WriteFile(filepath.Join(packDir, "state.json"), []byte(stateContent), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), fmt.Appendf(nil, "name: %s\nversion: 1.0.0\n", packName), 0o644))
	}

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	// Mock GitHub API
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repos/org/awf-workflow-") && strings.Contains(r.URL.Path, "/releases") {
			releases := []map[string]any{
				{
					"tag_name": "v1.1.0",
					"assets": []map[string]any{
						{"name": "pack.tar.gz", "browser_download_url": "http://" + r.Host + "/downloads/pack.tar.gz"},
						{"name": "checksums.txt", "browser_download_url": "http://" + r.Host + "/downloads/checksums.txt"},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/pack.tar.gz") {
			tarball := createTestWorkflowTarballForUnit(t, "test-pack")
			_, _ = w.Write(tarball)
			return
		}
		if strings.Contains(r.URL.Path, "/downloads/checksums.txt") {
			tarball := createTestWorkflowTarballForUnit(t, "test-pack")
			checksum := createTestWorkflowSHA256FileForUnit(t, tarball, "pack.tar.gz")
			_, _ = w.Write([]byte(checksum))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cfg := &Config{}
	flags := workflowUpdateFlags{all: true}

	cmd := &cobra.Command{}
	cmd.SetOut(bytes.NewBuffer(nil))
	cmd.SetErr(bytes.NewBuffer(nil))

	err = runWorkflowUpdate(cmd, cfg, "", flags)

	require.NoError(t, err, "should update all packs successfully")
}

// TestWorkflowUpdate_PackNotFound returns error when pack doesn't exist.
func TestWorkflowUpdate_PackNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}
	flags := workflowUpdateFlags{all: false}

	cmd := &cobra.Command{}
	cmd.SetOut(bytes.NewBuffer(nil))
	cmd.SetErr(bytes.NewBuffer(nil))

	err = runWorkflowUpdate(cmd, cfg, "nonexistent", flags)

	require.Error(t, err, "should error when pack not found")
	require.Contains(t, err.Error(), "not found", "error should mention pack not found")
}

// TestWorkflowUpdate_NoPacksToUpdate returns success with message when --all used but no packs installed.
func TestWorkflowUpdate_NoPacksToUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	cfg := &Config{}
	flags := workflowUpdateFlags{all: true}

	cmd := &cobra.Command{}
	cmd.SetOut(bytes.NewBuffer(nil))
	cmd.SetErr(bytes.NewBuffer(nil))

	err = runWorkflowUpdate(cmd, cfg, "", flags)

	require.NoError(t, err, "should succeed when no packs to update")
}

// TestWorkflowUpdate_GitHubAPIError returns error when API call fails.
func TestWorkflowUpdate_GitHubAPIError(t *testing.T) {
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(projDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(projDir, ".awf"), 0o755))

	// Create pack directory with state pointing to invalid repo
	packDir := filepath.Join(projDir, ".awf", "workflow-packs", "speckit")
	require.NoError(t, os.MkdirAll(packDir, 0o755))

	stateContent := `{
		"name": "speckit",
		"enabled": true,
		"source_data": {
			"repository": "org/awf-workflow-speckit",
			"version": "1.0.0",
			"installed_at": "2025-01-01T00:00:00Z",
			"updated_at": "2025-01-01T00:00:00Z"
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "state.json"), []byte(stateContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte("name: speckit\nversion: 1.0.0\n"), 0o644))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	// Mock GitHub API that always returns 500 error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	cfg := &Config{}
	flags := workflowUpdateFlags{all: false}

	cmd := &cobra.Command{}
	cmd.SetOut(bytes.NewBuffer(nil))
	cmd.SetErr(bytes.NewBuffer(nil))

	err = runWorkflowUpdate(cmd, cfg, "speckit", flags)

	require.Error(t, err, "should error when GitHub API call fails")
}

func TestWorkflowDependencyReport_CollectsMergedAndWorkflowLocalRequirements(t *testing.T) {
	projectDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", projectDir)
	packDir := filepath.Join(projectDir, ".awf", "workflow-packs", "dependency-pack")
	require.NoError(t, os.MkdirAll(filepath.Join(packDir, "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(`name: dependency-pack
version: "1.0.0"
plugins:
  shared: ">=1.0.0"
requires:
  plugins:
    shared: ">=2.0.0"
  agent_plugins:
    claude: [pack-agent@market]
workflows: [build]
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "workflows", "build.yaml"), []byte(`name: build
version: "1.0.0"
requires:
  plugins:
    workflow-tool: ">=3.0.0"
states:
  initial: done
  done:
    type: terminal
`), 0o644))

	service := application.NewPluginService(nil, nil, nil)
	service.RegisterBuiltin("shared", "", "2.1.0", nil)
	cfg := dependencyReportTestConfig(service)
	cmd, outBuf := newTestCommand(t)
	cmd.SetOut(outBuf)
	require.NoError(t, runWorkflowInfo(cmd, cfg, "dependency-pack"))
	output := outBuf.String()

	assert.Equal(t, 1, strings.Count(output, "shared"))
	assert.Contains(t, output, ">=2.0.0")
	assert.Contains(t, output, "pack-agent@market")
	assert.Contains(t, output, "workflow-tool")
	assert.Contains(t, output, "workflow: build")
	sharedIndex := strings.Index(output, "shared")
	workflowIndex := strings.Index(output, "workflow-tool")
	if assert.NotEqual(t, -1, sharedIndex) && assert.NotEqual(t, -1, workflowIndex) {
		assert.Less(t, sharedIndex, workflowIndex)
	}
}

func TestWorkflowDependencyReport_RendersCommandSpecificStatuses(t *testing.T) {
	projectDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", projectDir)
	packDir := filepath.Join(projectDir, ".awf", "workflow-packs", "dependency-pack")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(`name: dependency-pack
version: "1.0.0"
requires:
  plugins:
    missing: ">=1.0.0"
    compatible: ">=1.0.0"
    disabled: ""
    incompatible: ">=2.0.0"
    devtool: ">=1.0.0"
  agent_plugins:
    gemini: [unknown]
`), 0o644))

	state := mocks.NewMockPluginStateStore()
	require.NoError(t, state.SetEnabled(context.Background(), "disabled", false))
	service := application.NewPluginService(nil, state, nil)
	service.RegisterBuiltin("compatible", "", "1.1.0", nil)
	service.RegisterBuiltin("devtool", "", "dev", nil)
	service.RegisterBuiltin("disabled", "", "1.0.0", nil)
	service.RegisterBuiltin("incompatible", "", "1.0.0", nil)
	cfg := dependencyReportTestConfig(service)
	cmd, outBuf := newTestCommand(t)
	cmd.SetOut(outBuf)
	require.NoError(t, runWorkflowInfo(cmd, cfg, "dependency-pack"))
	output := outBuf.String()

	assert.Contains(t, output, "compatible")
	assert.Contains(t, output, "satisfied")
	assert.Contains(t, output, "missing")
	assert.Contains(t, output, "absent")
	assert.Contains(t, output, "awf plugin install <owner>/missing")
	assert.Contains(t, output, "gemini")
	assert.Contains(t, output, "unverifiable")
	assert.NotContains(t, output, "claude plugin install unknown")
	assert.Contains(t, output, "disabled")
	assert.Contains(t, output, "awf plugin enable disabled")
	assert.Contains(t, output, "Workflow validation accepts this version")
	assert.Contains(t, output, "incompatible")
	assert.Contains(t, output, "use a compatible version of AWF")
	assert.NotContains(t, output, "awf plugin update incompatible")

	assert.Contains(t, output, "Warning: Dependency missing")

	for _, format := range []string{"json", "quiet"} {
		t.Run(format, func(t *testing.T) {
			cfg := dependencyReportTestConfig(service)
			if format == "json" {
				cfg.OutputFormat = ui.FormatJSON
			} else {
				cfg.Quiet = true
			}
			cmd, stderr := newTestCommand(t)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			require.NoError(t, runWorkflowInfo(cmd, cfg, "dependency-pack"))
			assert.NotContains(t, stdout.String(), "Dependency ")
			assert.NotContains(t, stderr.String(), "Dependency compatible")
			assert.Contains(t, stderr.String(), "Warning: Dependency missing")
		})
	}
	for _, command := range []string{"install", "update"} {
		t.Run(command, func(t *testing.T) {
			commandOutput := runDependencyReportCommand(t, command, cfg, []byte(`name: dependency-pack
version: "1.1.0"
awf_version: ">=0.1.0"
requires:
  plugins:
    missing: ">=1.0.0"
    compatible: ">=1.0.0"
workflows: [report-workflow]
`))
			if command == "install" {
				assert.Contains(t, commandOutput, "compatible")
				assert.Contains(t, commandOutput, "satisfied")
				assert.Contains(t, commandOutput, "Warning: Dependency missing")
			} else {
				assert.NotContains(t, commandOutput, "Dependency compatible")
				assert.Contains(t, commandOutput, "Warning: Dependency missing")
			}
		})
	}
}

func dependencyReportTestConfig(service *application.PluginService) *Config {
	return &Config{pluginSystemInitializer: func(
		_ context.Context,
		_ *Config,
		_ ports.Logger,
	) (*PluginSystemResult, error) {
		return &PluginSystemResult{Service: service, Cleanup: func() {}}, nil
	}}
}

func TestWorkflowDependencyReport_RemainsNonblockingWhenDiscoveryOrWorkflowInspectionFails(t *testing.T) {
	for _, command := range []string{"info", "install", "update"} {
		t.Run(command, func(t *testing.T) {
			claudeDir := filepath.Join(t.TempDir(), "claude")
			require.NoError(t, os.MkdirAll(filepath.Join(claudeDir, "plugins"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "plugins", "installed_plugins.json"), []byte(`{"version":2,"plugins":{"installed@market":[{"scope":"user"}]}}`), 0o600))
			t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
			initializations, cleanups := 0, 0
			cfg := &Config{pluginSystemInitializer: func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
				initializations++
				return &PluginSystemResult{Cleanup: func() { cleanups++ }}, fmt.Errorf("discovery secret /private/plugins")
			}}
			manifest := []byte(`name: dependency-pack
version: "1.1.0"
awf_version: ">=0.1.0"
requires:
  plugins:
    valid: ""
  agent_plugins:
    claude: [installed@market]
workflows: [missing-workflow]
`)
			output := runDependencyReportCommand(t, command, cfg, manifest)

			assert.Equal(t, 1, initializations)
			assert.Equal(t, 1, cleanups)
			assert.Contains(t, output, "unverifiable")
			if command == "info" {
				assert.Contains(t, output, "missing-workflow")
			}
			assert.Contains(t, output, "valid")
			if command != "update" {
				assert.Contains(t, output, "Dependency claude/installed@market")
				assert.Contains(t, output, "satisfied")
			}
			assert.NotContains(t, output, "discovery secret")
			assert.NotContains(t, output, "/private/plugins")
		})
	}
}

func runDependencyReportCommand(t *testing.T, command string, cfg *Config, manifest []byte) string {
	t.Helper()
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	require.NoError(t, os.MkdirAll(".awf", 0o755))
	t.Setenv("XDG_CONFIG_HOME", projectDir)
	cmd := &cobra.Command{}
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	if command == "info" {
		require.NoError(t, os.MkdirAll(filepath.Join(".awf", "workflow-packs", "dependency-pack"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(".awf", "workflow-packs", "dependency-pack", "manifest.yaml"), manifest, 0o644))
		require.NoError(t, runWorkflowInfo(cmd, cfg, "dependency-pack"))
		return output.String()
	}

	tarball := createDependencyReportTarball(t, manifest)
	assetName := "awf-workflow-dependency-pack_1.1.0.tar.gz"
	checksum := createTestWorkflowSHA256FileForUnit(t, tarball, assetName)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/releases"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"tag_name": "v1.1.0", "assets": []map[string]any{
				{"name": assetName, "browser_download_url": "http://" + r.Host + "/pack.tar.gz"},
				{"name": "checksums.txt", "browser_download_url": "http://" + r.Host + "/checksums.txt"},
			}}})
		case strings.HasSuffix(r.URL.Path, "/pack.tar.gz"):
			_, _ = w.Write(tarball)
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(checksum))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("GITHUB_API_URL", server.URL)

	if command == "install" {
		require.NoError(t, runWorkflowInstall(cmd, cfg, "org/awf-workflow-dependency-pack", workflowInstallFlags{}))
	} else {
		packDir := filepath.Join(".awf", "workflow-packs", "dependency-pack")
		require.NoError(t, os.MkdirAll(packDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), manifest, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(packDir, "state.json"), []byte(`{"name":"dependency-pack","enabled":true,"source_data":{"repository":"org/awf-workflow-dependency-pack","version":"1.1.0","installed_at":"2025-01-01T00:00:00Z","updated_at":"2025-01-01T00:00:00Z"}}`), 0o644))
		require.NoError(t, runWorkflowUpdate(cmd, cfg, "dependency-pack", workflowUpdateFlags{}))
	}
	return output.String()
}

func createDependencyReportTarball(t *testing.T, manifest []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: "manifest.yaml", Size: int64(len(manifest)), Mode: 0o644}))
	_, err := tarWriter.Write(manifest)
	require.NoError(t, err)
	require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: "workflows", Mode: 0o755, Typeflag: tar.TypeDir}))
	workflow := []byte("name: report-workflow\nversion: \"1.0.0\"\nstates:\n  initial: done\n  done:\n    type: terminal\n")
	for _, name := range []string{"report-workflow", "missing-workflow"} {
		require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: "workflows/" + name + ".yaml", Size: int64(len(workflow)), Mode: 0o644}))
		_, err = tarWriter.Write(workflow)
		require.NoError(t, err)
	}
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return buffer.Bytes()
}

// newTestCommand creates a cobra.Command with a custom error stream for testing.
func newTestCommand(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&out)
	return cmd, &out
}

// TestFindPackDir_ShortAndLongName verifies findPackDir resolves both the exact name
// and the short name (strips awf-workflow- prefix) from a local project pack directory.
func TestFindPackDir_ShortAndLongName(t *testing.T) {
	projDir := t.TempDir()
	localPacksDir := filepath.Join(projDir, ".awf", "workflow-packs", "hello")
	require.NoError(t, os.MkdirAll(localPacksDir, 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	// Short name should find the directory.
	assert.NotEmpty(t, findPackDir("hello"), "short name should resolve to pack directory")

	// Long name (awf-workflow-hello) should also find it via prefix stripping.
	assert.NotEmpty(t, findPackDir("awf-workflow-hello"), "long name should resolve via prefix stripping")

	// Non-existent pack should return empty string.
	assert.Empty(t, findPackDir("nonexistent"), "unknown pack should return empty string")
}

// TestEffectiveCLIVersion_DevPrefix verifies effectiveCLIVersion returns "999.0.0"
// for dev/dirty builds and the verbatim version otherwise.
func TestEffectiveCLIVersion_DevPrefix(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"exact dev", "dev", "999.0.0"},
		{"dev with hash", "dev-abc123", "999.0.0"},
		{"dev dirty", "dev-abc123-dirty", "999.0.0"},
		{"real version", "1.2.3", "1.2.3"},
		{"pre-release", "1.0.0-rc1", "1.0.0-rc1"},
		{"v-prefixed version", "v0.8.1", "v0.8.1"},
		{"v-prefixed dirty", "v0.8.1-dirty", "999.0.0"},
		{"git describe with commits", "v0.8.1-3-gabcdef", "999.0.0"},
		{"git describe dirty with commits", "v0.8.1-3-gabcdef-dirty", "999.0.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origVersion := Version
			Version = tt.version
			t.Cleanup(func() { Version = origVersion })

			assert.Equal(t, tt.want, effectiveCLIVersion())
		})
	}
}

// TestRunWorkflowList_TableOutput verifies runWorkflowList prints table headers and
// pack entries when at least one pack is installed in the local project directory.
func TestRunWorkflowList_TableOutput(t *testing.T) {
	projDir := t.TempDir()

	// Isolate XDG directories so the real user environment does not bleed into results.
	xdgIsolated := filepath.Join(projDir, "xdg")
	require.NoError(t, os.MkdirAll(xdgIsolated, 0o755))
	t.Setenv("XDG_CONFIG_HOME", xdgIsolated)
	t.Setenv("XDG_DATA_HOME", xdgIsolated)

	packDir := filepath.Join(projDir, ".awf", "workflow-packs", "testpack")
	require.NoError(t, os.MkdirAll(packDir, 0o755))

	manifestContent := `name: testpack
version: "2.0.0"
description: Test pack
author: test
license: MIT
awf_version: ">=0.5.0"
workflows:
  - myworkflow
`
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte(manifestContent), 0o644))

	// Manifest validation requires the declared workflow file to exist inside workflows/.
	workflowsDir := filepath.Join(packDir, "workflows")
	require.NoError(t, os.MkdirAll(workflowsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workflowsDir, "myworkflow.yaml"), []byte("name: myworkflow\n"), 0o644))

	stateContent := `{
  "name": "testpack",
  "enabled": true,
  "source_data": {
    "repository": "org/awf-workflow-testpack",
    "version": "2.0.0",
    "installed_at": "2025-01-01T00:00:00Z",
    "updated_at": "2025-01-01T00:00:00Z"
  }
}`
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "state.json"), []byte(stateContent), 0o644))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	var outBuf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&outBuf)
	cmd.SetErr(&bytes.Buffer{})

	cfg := &Config{}

	err = runWorkflowList(cmd, cfg)

	require.NoError(t, err)
	output := outBuf.String()
	assert.Contains(t, output, "NAME", "output should include NAME column header")
	assert.Contains(t, output, "VERSION", "output should include VERSION column header")
	assert.Contains(t, output, "ENABLED", "output should include ENABLED column header")
	assert.Contains(t, output, "testpack", "output should include installed pack name")
	assert.Contains(t, output, "2.0.0", "output should include pack version")
}

// TestRunWorkflowRemove_ShortAndLongName verifies runWorkflowRemove succeeds for
// a pack installed under the short name when called with both the short and long form.
func TestRunWorkflowRemove_ShortAndLongName(t *testing.T) {
	tests := []struct {
		name string
		arg  string // argument passed to runWorkflowRemove
	}{
		{"short name", "hello"},
		{"long name", "awf-workflow-hello"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projDir := t.TempDir()
			packDir := filepath.Join(projDir, ".awf", "workflow-packs", "hello")
			require.NoError(t, os.MkdirAll(packDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(packDir, "manifest.yaml"), []byte("name: hello\n"), 0o644))

			origWd, err := os.Getwd()
			require.NoError(t, err)
			t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

			require.NoError(t, os.Chdir(projDir))

			var outBuf bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&outBuf)
			cmd.SetErr(&bytes.Buffer{})
			cfg := &Config{}

			err = runWorkflowRemove(cmd, cfg, tt.arg)

			require.NoError(t, err, "remove should succeed for %q", tt.arg)
			assert.NoDirExists(t, packDir, "pack directory should be deleted after remove")
		})
	}
}

// TestRunWorkflowInstall_ProgressMessages verifies that runWorkflowInstall emits
// expected progress messages ("Fetching releases...", "Resolved version:", "Downloading...",
// "Installed workflow pack...") to stdout when the install succeeds.
func TestRunWorkflowInstall_ProgressMessages(t *testing.T) {
	projDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, ".awf"), 0o755))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	tarball := createTestWorkflowTarballForUnit(t, "msgpack")
	checksumData := createTestWorkflowSHA256FileForUnit(t, tarball, "awf-workflow-msgpack_1.0.0.tar.gz")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/releases"):
			releases := []map[string]any{
				{
					"tag_name": "v1.0.0",
					"assets": []map[string]any{
						{
							"name":                 "awf-workflow-msgpack_1.0.0.tar.gz",
							"browser_download_url": "http://" + r.Host + "/downloads/awf-workflow-msgpack_1.0.0.tar.gz",
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "http://" + r.Host + "/downloads/checksums.txt",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		case strings.Contains(r.URL.Path, "/downloads/awf-workflow-msgpack"):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tarball)
		case strings.Contains(r.URL.Path, "/downloads/checksums.txt"):
			_, _ = w.Write([]byte(checksumData))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	t.Setenv("GITHUB_API_URL", server.URL)

	var outBuf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&outBuf)
	cmd.SetErr(&bytes.Buffer{})

	cfg := &Config{}
	flags := workflowInstallFlags{global: false, force: false}

	err = runWorkflowInstall(cmd, cfg, "org/awf-workflow-msgpack@1.0.0", flags)

	require.NoError(t, err)
	output := outBuf.String()
	assert.Contains(t, output, "Fetching releases", "should output fetching releases message")
	assert.Contains(t, output, "Resolved version:", "should output resolved version message")
	assert.Contains(t, output, "Downloading", "should output downloading message")
	assert.Contains(t, output, "Installed workflow pack", "should output installed message")
}

// TestRunWorkflowList_EmptyShowsNoMessage verifies that runWorkflowList outputs
// "No workflow packs installed." when no packs exist and no loose workflows exist.
func TestRunWorkflowList_EmptyShowsNoMessage(t *testing.T) {
	projDir := t.TempDir()

	// Create .awf directory without workflow-packs or workflows subdirs.
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, ".awf"), 0o755))

	// Isolate both XDG directories so no real user workflows or packs appear in results.
	xdgIsolated := filepath.Join(projDir, "xdg")
	require.NoError(t, os.MkdirAll(xdgIsolated, 0o755))
	t.Setenv("XDG_CONFIG_HOME", xdgIsolated)
	t.Setenv("XDG_DATA_HOME", xdgIsolated)
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(projDir, "empty-env-workflows"))

	origWd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { os.Chdir(origWd) }) //nolint:errcheck // restore working directory in cleanup

	require.NoError(t, os.Chdir(projDir))

	var outBuf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&outBuf)
	cmd.SetErr(&bytes.Buffer{})

	cfg := &Config{}

	err = runWorkflowList(cmd, cfg)

	require.NoError(t, err)
	assert.Contains(t, outBuf.String(), "No workflow packs installed.", "empty state should show 'No workflow packs installed.'")
}

func TestLoadPackWorkflowMetadata_RejectsInvalidWorkflowName(t *testing.T) {
	// Layout:
	//   root/
	//     sensitive/
	//       secret.yaml       ← must never be read
	//     pack/
	//       workflows/        ← packDir is root/pack
	root := t.TempDir()
	packDir := filepath.Join(root, "pack")
	require.NoError(t, os.MkdirAll(filepath.Join(packDir, "workflows"), 0o755))

	sensitiveDir := filepath.Join(root, "sensitive")
	require.NoError(t, os.MkdirAll(sensitiveDir, 0o755))
	// Place a file that "../../../sensitive/secret" would reach from pack/workflows/.
	require.NoError(t, os.WriteFile(
		filepath.Join(sensitiveDir, "secret.yaml"),
		[]byte("description: leaked"),
		0o644,
	))

	invalidNames := []struct {
		name  string
		input string
	}{
		{"dot-dot traversal", "../../sensitive/secret"},
		{"slash separator", "sub/workflow"},
		{"uppercase", "MyWorkflow"},
		{"starts with digit", "1workflow"},
		{"empty string", ""},
	}
	for _, tt := range invalidNames {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadPackWorkflowMetadata(packDir, tt.input)
			assert.Error(t, err)
		})
	}
}

// TestFindPackDir_RejectsPathTraversal verifies that findPackDir returns an empty
// string (not-found) for pack names that contain path-traversal patterns or other
// characters rejected by the shared ValidateName rule.
//
// This is the S3 security fix: the guard is now inside findPackDir so every call
// site in validate.go, run.go, and workflow_cmd.go benefits automatically.
func TestFindPackDir_RejectsPathTraversal(t *testing.T) {
	traversalAttempts := []struct {
		name  string
		input string
	}{
		{"dot-dot segments", "../../etc"},
		{"absolute path", "/etc/passwd"},
		{"slash in name", "pack/sub"},
		{"uppercase", "MyPack"},
		{"starts with digit", "1pack"},
		{"dot-dot alone", ".."},
		{"empty string", ""},
	}
	for _, tt := range traversalAttempts {
		t.Run(tt.name, func(t *testing.T) {
			result := findPackDir(tt.input)
			assert.Empty(t, result,
				"findPackDir(%q) must return empty string for invalid pack name", tt.input)
		})
	}
}

func TestWorkflowDependencyReport_HandlesUnavailableOrEmptyManifest(t *testing.T) {
	for _, tc := range []struct{ name, manifest, warning string }{
		{"missing", "", "pack manifest cannot be read"},
		{"invalid", "plugins: [", "pack manifest cannot be parsed"},
		{"no dependencies", "name: demo\nversion: 1.0.0\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.manifest != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(tc.manifest), 0o600))
			}
			cmd, stderr := newTestCommand(t)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			reporter := newWorkflowDependencyReporter(cmd, &Config{})
			defer reporter.close()
			reporter.reportInstalledPack(dir, dependencyReportFull)
			assert.Empty(t, stdout.String())
			if tc.warning == "" {
				assert.Empty(t, stderr.String())
			} else {
				assert.Contains(t, stderr.String(), tc.warning)
				assert.NotContains(t, stderr.String(), "plugin install")
			}
		})
	}
}

func TestWorkflowDependencyReport_PreservesDescriptionsAndSeparatesWarnings(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(".awf", "workflow-packs", "probe")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(`name: probe
version: 1.0.0
workflows: [review]
plugins: {github: "", broken: "", damaged: "", extra: "<2.0.0", missing: ""}
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "review.yaml"), []byte("description: Review code\nrequires: {plugins: [bad]}\n"), 0o600))
	plugins := filepath.Join(root, "plugins")
	for name, data := range map[string]string{
		"broken":             "name: [",
		"awf-plugin-damaged": "name: [",
		"missing":            "name: extra\nversion: 3.0.0\nawf_version: '>=0.1.0'\ncapabilities: [operations]\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(plugins, name), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(plugins, name, "plugin.yaml"), []byte(data), 0o600))
	}
	t.Setenv("XDG_CONFIG_HOME", root)
	cmd, stderr := newTestCommand(t)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	require.NoError(t, runWorkflowInfo(cmd, &Config{PluginsDir: plugins}, "probe"))
	assert.Contains(t, stdout.String(), "review: Review code")
	assert.Contains(t, stdout.String(), "Dependency github (pack)")
	assert.NotContains(t, stdout.String(), "Dependency missing")
	warnings := stderr.String()
	assert.NotContains(t, warnings, "Dependency github")
	assert.Contains(t, warnings, "cannot read dependencies for workflow \"review\"")
	assert.Contains(t, warnings, "Dependency broken (pack): unverifiable")
	assert.Contains(t, warnings, "Dependency damaged (pack): unverifiable")
	assert.Contains(t, warnings, "use a compatible version of extra")
	assert.NotContains(t, warnings, "awf plugin update")
	assert.Contains(t, warnings, "awf plugin install <owner>/missing")
	assert.Equal(t, 1, strings.Count(warnings, "awf plugin install"))
}

func TestWorkflowDependencyReport_UpdateAllIdentifiesEachPack(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("XDG_DATA_HOME", root)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"tag_name":"v1.0.0"}]`)
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)
	packs := []string{"alpha", "beta"}
	for _, name := range packs {
		dir := filepath.Join(".awf", "workflow-packs", name)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "workflows"), 0o755))
		manifest := fmt.Sprintf("name: %s\nversion: 1.0.0\nawf_version: '>=0.1.0'\nworkflows: [review]\n", name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "workflows", "review.yaml"), []byte("requires: {plugins: {missing: ''}}\n"), 0o600))
		state := fmt.Sprintf(`{"name":%q,"enabled":true,"source_data":{"repository":"org/awf-workflow-%s","version":"1.0.0","installed_at":"2025-01-01T00:00:00Z","updated_at":"2025-01-01T00:00:00Z"}}`, name, name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0o600))
	}
	cmd, stderr := newTestCommand(t)
	cmd.SetOut(io.Discard)
	cfg := dependencyReportTestConfig(application.NewPluginService(nil, nil, nil))
	require.NoError(t, runWorkflowUpdate(cmd, cfg, "", workflowUpdateFlags{all: true}))
	for _, name := range packs {
		assert.Contains(t, stderr.String(), fmt.Sprintf("Warning: pack %q: Dependency missing (workflow: review)", name))
	}
}

func TestWorkflowDependencyReport_QuotesControlCharactersAndOmitsInvalidCommands(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfg := dependencyReportTestConfig(application.NewPluginService(nil, nil, nil))
	output := runDependencyReportCommand(t, "info", cfg, []byte(`name: dependency-pack
version: 1.0.0
requires:
  plugins:
    "bad name": ">=1.0.0\ntext"
  agent_plugins:
    claude: ["helper\ntext", "--invalid", "real@market"]
    "other\ntext": [unknown]
`))
	assert.NotContains(t, output, "\ntext")
	assert.NotContains(t, output, "awf plugin install")
	assert.Equal(t, 1, strings.Count(output, "claude plugin install"))
	assert.Contains(t, output, "claude plugin install real@market")
}
