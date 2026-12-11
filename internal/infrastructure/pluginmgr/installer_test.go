package pluginmgr_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
)

func TestNewPluginInstaller(t *testing.T) {
	installer := pluginmgr.NewPluginInstaller()
	require.NotNil(t, installer)
}

func TestValidateManifest(t *testing.T) {
	t.Run("manifest exists", func(t *testing.T) {
		dir := t.TempDir()
		manifestPath := filepath.Join(dir, pluginmgr.ManifestFileName)
		require.NoError(t, os.WriteFile(manifestPath, []byte("name: test"), 0o644))

		installer := pluginmgr.NewPluginInstaller()
		err := installer.ValidateManifest(dir)
		assert.NoError(t, err)
	})

	t.Run("manifest missing", func(t *testing.T) {
		dir := t.TempDir()
		installer := pluginmgr.NewPluginInstaller()

		err := installer.ValidateManifest(dir)
		assert.Error(t, err)
	})
}

func TestAtomicInstall(t *testing.T) {
	t.Run("successful atomic install", func(t *testing.T) {
		tempDir := t.TempDir()
		manifestPath := filepath.Join(tempDir, pluginmgr.ManifestFileName)
		require.NoError(t, os.WriteFile(manifestPath, []byte("name: test"), 0o644))

		parentDir := t.TempDir()
		targetDir := filepath.Join(parentDir, "new-plugin")

		installer := pluginmgr.NewPluginInstaller()
		err := installer.AtomicInstall(tempDir, targetDir)
		assert.NoError(t, err)
		assert.DirExists(t, targetDir)
	})

	t.Run("target already exists without force", func(t *testing.T) {
		tempDir := t.TempDir()
		manifestPath := filepath.Join(tempDir, pluginmgr.ManifestFileName)
		require.NoError(t, os.WriteFile(manifestPath, []byte("name: test"), 0o644))

		targetDir := t.TempDir()
		existingManifest := filepath.Join(targetDir, pluginmgr.ManifestFileName)
		require.NoError(t, os.WriteFile(existingManifest, []byte("name: existing"), 0o644))

		installer := pluginmgr.NewPluginInstaller()
		err := installer.AtomicInstall(tempDir, targetDir)
		assert.Error(t, err)
	})
}

func TestInstall(t *testing.T) {
	t.Run("complete install workflow", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)

		binary := []byte("#!/bin/sh\necho test\n")
		header := &tar.Header{
			Name: "awf-plugin-test-plugin",
			Size: int64(len(binary)),
			Mode: 0o644,
		}
		require.NoError(t, tw.WriteHeader(header))
		_, err := tw.Write(binary)
		require.NoError(t, err)

		manifest := []byte("name: test-plugin\nversion: 1.0.0\n")
		header = &tar.Header{
			Name: pluginmgr.ManifestFileName,
			Size: int64(len(manifest)),
			Mode: 0o644,
		}
		require.NoError(t, tw.WriteHeader(header))
		_, err = tw.Write(manifest)
		require.NoError(t, err)

		require.NoError(t, tw.Close())
		require.NoError(t, gz.Close())

		tarData := buf.Bytes()
		checksum := fmt.Sprintf("%x", sha256.Sum256(tarData))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(tarData)
		}))
		defer server.Close()

		ctx := context.Background()
		targetDir := filepath.Join(t.TempDir(), "plugins", "test-plugin")

		installer := pluginmgr.NewPluginInstaller()
		err = installer.Install(ctx, server.URL+"/plugin.tar.gz", checksum, targetDir, false)
		assert.NoError(t, err)
		assert.DirExists(t, targetDir)

		info, statErr := os.Stat(filepath.Join(targetDir, "awf-plugin-test-plugin"))
		require.NoError(t, statErr)
		assert.NotZero(t, info.Mode()&0o111, "installed plugin binary should be executable")
	})

	t.Run("plugin already exists without force", func(t *testing.T) {
		targetDir := t.TempDir()
		manifestPath := filepath.Join(targetDir, pluginmgr.ManifestFileName)
		require.NoError(t, os.WriteFile(manifestPath, []byte("name: existing"), 0o644))

		ctx := context.Background()
		installer := pluginmgr.NewPluginInstaller()
		err := installer.Install(ctx, "https://example.com/plugin.tar.gz", "checksum", targetDir, false)
		assert.Error(t, err)
	})

	t.Run("plugin already exists with force", func(t *testing.T) {
		root := t.TempDir()
		targetDir := filepath.Join(root, "test-plugin")
		writeInstalledPlugin(t, targetDir, "old")
		tarData, checksum, _ := pluginArchive(t, filepath.Base(targetDir), "updated")

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(tarData)
		}))
		defer server.Close()

		ctx := context.Background()
		installer := pluginmgr.NewPluginInstaller()
		err := installer.Install(ctx, server.URL+"/plugin.tar.gz", checksum, targetDir, true)
		require.NoError(t, err)
		assert.Equal(t, "updated", readInstalledIdentity(t, targetDir))
	})

	t.Run("checksum mismatch aborts", func(t *testing.T) {
		ctx := context.Background()
		targetDir := filepath.Join(t.TempDir(), "plugins", "test-plugin")

		installer := pluginmgr.NewPluginInstaller()
		err := installer.Install(ctx, "https://example.com/plugin.tar.gz", "invalid-checksum", targetDir, false)
		assert.Error(t, err)
	})
}

func TestPrepareInstallRejectsAmbiguousTarget(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep"), []byte("untouched"), 0o600))
	errDownload := errors.New("download must not be attempted")

	for _, target := range []string{"", ".", filepath.Clean("./.")} {
		before := snapshotTree(t, root)
		prepared, err := pluginmgr.NewPluginInstaller(failingHTTPDoer{err: errDownload}).PrepareInstall(
			t.Context(), "https://example.invalid/plugin.tar.gz", "unused", target,
		)

		require.Nil(t, prepared)
		require.Error(t, err)
		assert.NotErrorIs(t, err, errDownload)
		assert.Contains(t, err.Error(), "invalid plugin target")
		assert.Equal(t, before, snapshotTree(t, root))
	}
}

func TestPrepareInstallFailureRemovesOwnedParentDirectories(t *testing.T) {
	root := t.TempDir()
	archive := archiveWithEntries(t, []tarArchiveEntry{
		{name: "awf-plugin-test-plugin", data: []byte("binary"), mode: 0o755},
	})
	server := archiveServer(t, archive)
	target := filepath.Join(root, "new", "nested", "test-plugin")
	before := snapshotTree(t, root)

	prepared, err := pluginmgr.NewPluginInstaller().PrepareInstall(
		t.Context(), server.URL+"/plugin.tar.gz", checksumHex(archive), target,
	)

	require.Nil(t, prepared)
	require.Error(t, err)
	assert.Equal(t, before, snapshotTree(t, root))
}

func TestInstallRollbackRemovesOwnedParentDirectories(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "new", "nested", "test-plugin")
	archive, checksum, _ := pluginArchive(t, "test-plugin", "replacement")
	server := archiveServer(t, archive)
	before := snapshotTree(t, root)
	prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, target)
	errFinalizer := errors.New("finalizer failed")

	err := prepared.Commit(t.Context(), true, func(context.Context) error { return errFinalizer })

	require.Error(t, err)
	assert.ErrorIs(t, err, errFinalizer)
	assert.Equal(t, before, snapshotTree(t, root))
}

func TestPrepareInstallRejectsSymlinkTransactionWorkspace(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(root, "test-plugin")
	targetDigest := sha256.Sum256([]byte(target))
	workspace := filepath.Join(root, fmt.Sprintf(".awf-plugin-transaction-%x", targetDigest[:]))
	require.NoError(t, os.Symlink(outside, workspace))
	archive, checksum, _ := pluginArchive(t, "test-plugin", "replacement")
	server := archiveServer(t, archive)
	rootBefore := snapshotTree(t, root)
	outsideBefore := snapshotTree(t, outside)

	prepared, err := pluginmgr.NewPluginInstaller().PrepareInstall(
		t.Context(), server.URL+"/plugin.tar.gz", checksum, target,
	)

	require.Nil(t, prepared)
	require.Error(t, err)
	assert.Equal(t, rootBefore, snapshotTree(t, root))
	assert.Equal(t, outsideBefore, snapshotTree(t, outside))
}

func TestSourceDataFromPluginSource(t *testing.T) {
	source := pluginmgr.PluginSource{
		Repository:  "owner/repo",
		Version:     "1.2.3",
		InstalledAt: time.Date(2024, 3, 15, 10, 30, 0, 0, time.UTC),
		UpdatedAt:   time.Date(2024, 3, 16, 14, 45, 0, 0, time.UTC),
	}

	data, err := pluginmgr.SourceDataFromPluginSource(source)
	assert.NoError(t, err)
	assert.NotNil(t, data)
	assert.Equal(t, "owner/repo", data["repository"])
	assert.Equal(t, "1.2.3", data["version"])
}

func TestPluginSourceFromSourceData(t *testing.T) {
	t.Run("valid source data", func(t *testing.T) {
		sourceData := map[string]any{
			"repository":   "owner/repo",
			"version":      "1.2.3",
			"installed_at": "2024-03-15T10:30:00Z",
			"updated_at":   "2024-03-16T14:45:00Z",
		}

		source, err := pluginmgr.PluginSourceFromSourceData(sourceData)
		assert.NoError(t, err)
		assert.Equal(t, "owner/repo", source.Repository)
		assert.Equal(t, "1.2.3", source.Version)
	})

	t.Run("nil source data", func(t *testing.T) {
		_, err := pluginmgr.PluginSourceFromSourceData(nil)
		assert.Error(t, err)
	})
}

func TestSourceDataRoundTrip(t *testing.T) {
	original := pluginmgr.PluginSource{
		Repository:  "myorg/awf-plugin-jira",
		Version:     "2.1.0",
		InstalledAt: time.Date(2024, 3, 15, 10, 30, 0, 0, time.UTC),
		UpdatedAt:   time.Date(2024, 3, 16, 14, 45, 0, 0, time.UTC),
	}

	data, err := pluginmgr.SourceDataFromPluginSource(original)
	require.NoError(t, err)

	restored, err := pluginmgr.PluginSourceFromSourceData(data)
	require.NoError(t, err)

	assert.Equal(t, original.Repository, restored.Repository)
	assert.Equal(t, original.Version, restored.Version)
	assert.Equal(t, original.InstalledAt.Format(time.RFC3339), restored.InstalledAt.Format(time.RFC3339))
	assert.Equal(t, original.UpdatedAt.Format(time.RFC3339), restored.UpdatedAt.Format(time.RFC3339))
}

func TestForcedInstallPreservesExistingPluginWhenPreparationFails(t *testing.T) {
	validArchive, validChecksum, _ := pluginArchive(t, "test-plugin", "replacement")
	extractionArchive := pathTraversalArchive(t, "preparation-archive-canary")
	binaryOnly := archiveWithEntries(t, []tarArchiveEntry{
		{name: "awf-plugin-test-plugin", data: []byte("#!/bin/sh\n"), mode: 0o755},
	})
	manifestOnly := archiveWithEntries(t, []tarArchiveEntry{
		{name: pluginmgr.ManifestFileName, data: []byte("name: test-plugin\n"), mode: 0o644},
	})
	binaryDirectory := archiveWithEntries(t, []tarArchiveEntry{
		{name: "awf-plugin-test-plugin", mode: 0o755, typeflag: tar.TypeDir},
		{name: pluginmgr.ManifestFileName, data: []byte("name: test-plugin\n"), mode: 0o644},
	})

	tests := []struct {
		name       string
		archive    []byte
		checksum   string
		requestURL string
	}{
		{
			name:       "download failure",
			archive:    validArchive,
			checksum:   validChecksum,
			requestURL: "/missing",
		},
		{
			name:       "checksum failure",
			archive:    validArchive,
			checksum:   strings.Repeat("a", sha256.Size*2),
			requestURL: "/plugin.tar.gz",
		},
		{
			name:       "extraction failure",
			archive:    extractionArchive,
			checksum:   checksumHex(extractionArchive),
			requestURL: "/plugin.tar.gz",
		},
		{
			name:       "missing manifest",
			archive:    binaryOnly,
			checksum:   checksumHex(binaryOnly),
			requestURL: "/plugin.tar.gz",
		},
		{
			name:       "missing executable",
			archive:    manifestOnly,
			checksum:   checksumHex(manifestOnly),
			requestURL: "/plugin.tar.gz",
		},
		{
			name:       "invalid executable",
			archive:    binaryDirectory,
			checksum:   checksumHex(binaryDirectory),
			requestURL: "/plugin.tar.gz",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "test-plugin")
			writeInstalledPlugin(t, target, "original")
			before := snapshotTree(t, root)
			server := archiveServer(t, tt.archive)

			err := pluginmgr.NewPluginInstaller().Install(t.Context(), server.URL+tt.requestURL, tt.checksum, target, true)

			require.Error(t, err)
			assert.Equal(t, before, snapshotTree(t, root))
		})
	}
}

func TestInstallRollsBackPublishedPluginWhenStateCommitFails(t *testing.T) {
	errFinalizer := errors.New("state commit failed")
	archive, archiveChecksum, binaryChecksum := pluginArchive(t, "test-plugin", "replacement")
	server := archiveServer(t, archive)

	for _, existing := range []bool{false, true} {
		name := "first install"
		if existing {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "test-plugin")
			statePath := filepath.Join(root, "plugins.json")
			require.NoError(t, os.WriteFile(statePath, []byte("old-state"), 0o600))
			if existing {
				writeInstalledPlugin(t, target, "original")
			}
			before := snapshotTree(t, root)

			prepared, err := pluginmgr.NewPluginInstaller().PrepareInstall(
				t.Context(), server.URL+"/plugin.tar.gz", archiveChecksum, target,
			)
			require.NoError(t, err)
			require.NotNil(t, prepared)
			assert.Equal(t, binaryChecksum, prepared.BinaryChecksum())

			err = prepared.Commit(t.Context(), existing, func(context.Context) error {
				assert.Equal(t, binaryChecksum, prepared.BinaryChecksum())
				return errFinalizer
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, errFinalizer)
			assert.Equal(t, before, snapshotTree(t, root))

			errSecond := prepared.Commit(t.Context(), true, nil)
			errThird := prepared.Commit(t.Context(), true, nil)
			require.Error(t, errSecond)
			require.Error(t, errThird)
			assert.Equal(t, errSecond.Error(), errThird.Error())
			assert.Equal(t, before, snapshotTree(t, root))
		})
	}

	t.Run("collision is rejected before publication", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		writeInstalledPlugin(t, target, "original")
		before := snapshotTree(t, root)
		prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", archiveChecksum, target)
		finalizerCalled := false

		err := prepared.Commit(t.Context(), false, func(context.Context) error {
			finalizerCalled = true
			return nil
		})

		require.Error(t, err)
		assert.False(t, finalizerCalled)
		assert.Equal(t, before, snapshotTree(t, root))
	})

	t.Run("pre-commit cancellation retains cancellation identity", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		before := snapshotTree(t, root)
		prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", archiveChecksum, target)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		finalizerCalled := false

		err := prepared.Commit(ctx, false, func(context.Context) error {
			finalizerCalled = true
			return nil
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.False(t, finalizerCalled)
		assert.Equal(t, before, snapshotTree(t, root))
	})
}

func TestInstallRollsBackPublishedPluginWhenContextIsCancelledDuringStateCommit(t *testing.T) {
	archive, archiveChecksum, _ := pluginArchive(t, "test-plugin", "replacement")
	server := archiveServer(t, archive)

	for _, existing := range []bool{false, true} {
		name := "first install"
		if existing {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "test-plugin")
			statePath := filepath.Join(root, "plugins.json")
			require.NoError(t, os.WriteFile(statePath, []byte("old-state"), 0o600))
			if existing {
				writeInstalledPlugin(t, target, "original")
			}
			before := snapshotTree(t, root)
			prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", archiveChecksum, target)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			err := prepared.Commit(ctx, existing, func(finalizerCtx context.Context) error {
				cancel()
				return finalizerCtx.Err()
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, before, snapshotTree(t, root))
		})
	}
}

func TestConcurrentInstallsLeaveOneCompletePlugin(t *testing.T) {
	if identity := os.Getenv("AWF_INSTALL_CHILD_IDENTITY"); identity != "" {
		runConcurrentInstallChild(t, identity)
		return
	}

	firstArchive, firstChecksum, _ := pluginArchive(t, "shared", "first")
	secondArchive, secondChecksum, _ := pluginArchive(t, "shared", "second")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			_, _ = w.Write(firstArchive)
		case "/second":
			_, _ = w.Write(secondArchive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	target := filepath.Join(root, "shared")
	statePath := filepath.Join(root, "plugins.json")
	gateDir := filepath.Join(root, "gates")
	require.NoError(t, os.Mkdir(gateDir, 0o700))
	releasePath := filepath.Join(root, "release-first")

	firstCmd, firstOutput := startInstallerChild(t, map[string]string{
		"AWF_INSTALL_CHILD_IDENTITY": "first",
		"AWF_INSTALL_CHILD_URL":      server.URL + "/first",
		"AWF_INSTALL_CHILD_CHECKSUM": firstChecksum,
		"AWF_INSTALL_CHILD_TARGET":   target,
		"AWF_INSTALL_CHILD_STATE":    statePath,
		"AWF_INSTALL_CHILD_GATE_DIR": gateDir,
		"AWF_INSTALL_CHILD_RELEASE":  releasePath,
	})
	require.NoError(t, firstCmd.Start())
	waitForFile(t, filepath.Join(gateDir, "first.entered"), 10*time.Second)

	secondCmd, secondOutput := startInstallerChild(t, map[string]string{
		"AWF_INSTALL_CHILD_IDENTITY": "second",
		"AWF_INSTALL_CHILD_URL":      server.URL + "/second",
		"AWF_INSTALL_CHILD_CHECKSUM": secondChecksum,
		"AWF_INSTALL_CHILD_TARGET":   target,
		"AWF_INSTALL_CHILD_STATE":    statePath,
		"AWF_INSTALL_CHILD_GATE_DIR": gateDir,
	})
	require.NoError(t, secondCmd.Start())

	time.Sleep(750 * time.Millisecond)
	assert.NoFileExists(t, filepath.Join(gateDir, "second.entered"),
		"the second process must remain outside its finalizer while the first holds the destination lock")
	require.NoError(t, os.WriteFile(releasePath, []byte("release"), 0o600))

	require.NoError(t, firstCmd.Wait(), firstOutput.String())
	require.NoError(t, secondCmd.Wait(), secondOutput.String())
	assert.Equal(t, "second", readInstalledIdentity(t, target))
	state, err := os.ReadFile(statePath)
	require.NoError(t, err)
	assert.Equal(t, "second", string(state))
	assertNoInstallerResidue(t, root, filepath.Base(target), filepath.Base(statePath), filepath.Base(gateDir), filepath.Base(releasePath))
}

func TestConcurrentInstallsSerializeSymlinkAliases(t *testing.T) {
	firstArchive, firstChecksum, _ := pluginArchive(t, "shared", "first")
	secondArchive, secondChecksum, _ := pluginArchive(t, "shared", "second")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			_, _ = w.Write(firstArchive)
		case "/second":
			_, _ = w.Write(secondArchive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	realParent := filepath.Join(root, "real")
	aliasParent := filepath.Join(root, "alias")
	require.NoError(t, os.Mkdir(realParent, 0o700))
	require.NoError(t, os.Symlink(realParent, aliasParent))
	// The first preparation creates the missing parent through the alias.
	realTarget := filepath.Join(realParent, "plugins", "shared")
	aliasTarget := filepath.Join(aliasParent, "plugins", "shared")
	statePath := filepath.Join(root, "plugins.json")
	gateDir := filepath.Join(root, "gates")
	require.NoError(t, os.Mkdir(gateDir, 0o700))
	releasePath := filepath.Join(root, "release-first")

	firstCmd, firstOutput := startInstallerChild(t, map[string]string{
		"AWF_INSTALL_CHILD_IDENTITY": "first",
		"AWF_INSTALL_CHILD_URL":      server.URL + "/first",
		"AWF_INSTALL_CHILD_CHECKSUM": firstChecksum,
		"AWF_INSTALL_CHILD_TARGET":   aliasTarget,
		"AWF_INSTALL_CHILD_STATE":    statePath,
		"AWF_INSTALL_CHILD_GATE_DIR": gateDir,
		"AWF_INSTALL_CHILD_RELEASE":  releasePath,
	})
	require.NoError(t, firstCmd.Start())
	waitForFile(t, filepath.Join(gateDir, "first.entered"), 10*time.Second)

	secondCmd, secondOutput := startInstallerChild(t, map[string]string{
		"AWF_INSTALL_CHILD_IDENTITY": "second",
		"AWF_INSTALL_CHILD_URL":      server.URL + "/second",
		"AWF_INSTALL_CHILD_CHECKSUM": secondChecksum,
		"AWF_INSTALL_CHILD_TARGET":   realTarget,
		"AWF_INSTALL_CHILD_STATE":    statePath,
		"AWF_INSTALL_CHILD_GATE_DIR": gateDir,
	})
	require.NoError(t, secondCmd.Start())

	time.Sleep(750 * time.Millisecond)
	assert.NoFileExists(t, filepath.Join(gateDir, "second.entered"),
		"symlink aliases of one destination must share the same OS lock")
	require.NoError(t, os.WriteFile(releasePath, []byte("release"), 0o600))

	require.NoError(t, firstCmd.Wait(), firstOutput.String())
	require.NoError(t, secondCmd.Wait(), secondOutput.String())
	assert.Equal(t, "second", readInstalledIdentity(t, realTarget))
	assert.Equal(t, "second", string(mustReadFile(t, statePath)))
}

//nolint:gocognit // This acceptance test intentionally exercises every recovery-table branch under one required top-level name.
func TestInstallRecoversStaleOwnedArtifactsBeforeCommit(t *testing.T) {
	if os.Getenv("AWF_INSTALL_RECOVERY_CHILD") != "" {
		runRecoveryInstallChild(t)
		return
	}

	t.Run("pending stage is recovered for interrupted first installs and replacements", func(t *testing.T) {
		tests := []struct {
			name          string
			existing      bool
			restoreTarget bool
		}{
			{name: "first install with target missing"},
			{name: "replacement with target missing", existing: true},
			{name: "replacement with undisplaced target present", existing: true, restoreTarget: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "test-plugin")
				statePath := filepath.Join(root, "plugins.json")
				unrelated := filepath.Join(root, "unrelated")
				require.NoError(t, os.Mkdir(unrelated, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(unrelated, "keep"), []byte("untouched"), 0o600))
				if tt.existing {
					writeInstalledPlugin(t, target, "original")
					require.NoError(t, os.WriteFile(statePath, []byte("original"), 0o600))
				}

				runRecoveryCrash(t, root, target, statePath, "interrupted")
				recordPath := findTransactionRecord(t, root, target, statePath)
				record := readTransactionFixture(t, recordPath)
				require.NoError(t, os.Rename(target, record.Stage))
				if tt.restoreTarget {
					require.NoError(t, os.Rename(record.Backup, target))
				}
				if tt.existing {
					require.NoError(t, os.WriteFile(statePath, []byte("original"), 0o600))
				} else {
					require.NoError(t, os.Remove(statePath))
				}

				archive, checksum, _ := pluginArchive(t, "test-plugin", "recovered")
				server := archiveServer(t, archive)
				prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, target)
				err := prepared.Commit(t.Context(), true, func(context.Context) error {
					return os.WriteFile(statePath, []byte("recovered"), 0o600)
				})

				require.NoError(t, err)
				assert.Equal(t, "recovered", readInstalledIdentity(t, target))
				assert.Equal(t, "recovered", string(mustReadFile(t, statePath)))
				assert.Equal(t, "untouched", string(mustReadFile(t, filepath.Join(unrelated, "keep"))))
				assertNoInstallerResidue(t, root, filepath.Base(target), filepath.Base(statePath), filepath.Base(unrelated))
			})
		}
	})

	t.Run("committed cleanup is retried before a new request", func(t *testing.T) {
		for _, existing := range []bool{false, true} {
			name := "first install"
			if existing {
				name = "replacement"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "test-plugin")
				statePath := filepath.Join(root, "plugins.json")
				if existing {
					writeInstalledPlugin(t, target, "original")
				}
				runRecoveryCrash(t, root, target, statePath, "committed")
				recordPath := findTransactionRecord(t, root, target, statePath)
				setTransactionPhase(t, recordPath, "committed")

				archive, checksum, _ := pluginArchive(t, "test-plugin", "next")
				server := archiveServer(t, archive)
				prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, target)
				err := prepared.Commit(t.Context(), true, func(context.Context) error {
					return os.WriteFile(statePath, []byte("next"), 0o600)
				})

				require.NoError(t, err)
				assert.Equal(t, "next", readInstalledIdentity(t, target))
				assert.Equal(t, "next", string(mustReadFile(t, statePath)))
				assertNoInstallerResidue(t, root, filepath.Base(target), filepath.Base(statePath))
			})
		}
	})

	t.Run("ambiguous interrupted publication is retained for reconciliation", func(t *testing.T) {
		for _, existing := range []bool{false, true} {
			name := "interrupted first install"
			if existing {
				name = "interrupted replacement"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "test-plugin")
				statePath := filepath.Join(root, "plugins.json")
				if existing {
					writeInstalledPlugin(t, target, "original")
					require.NoError(t, os.WriteFile(statePath, []byte("original"), 0o600))
				}
				runRecoveryCrash(t, root, target, statePath, "interrupted")
				postCrash := snapshotTree(t, root)

				archive, checksum, _ := pluginArchive(t, "test-plugin", "new-request")
				server := archiveServer(t, archive)
				prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, target)
				err := prepared.Commit(t.Context(), true, nil)

				require.Error(t, err)
				assert.NotContains(t, fmt.Sprintf("%+v", err), "interrupted")
				assert.NotContains(t, fmt.Sprintf("%+v", err), "new-request")
				assert.Equal(t, postCrash, snapshotTree(t, root))
			})
		}
	})

	t.Run("unreadable transaction evidence stops without mutation", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		statePath := filepath.Join(root, "plugins.json")
		runRecoveryCrash(t, root, target, statePath, "interrupted")
		recordPath := findTransactionRecord(t, root, target, statePath)
		require.NoError(t, os.WriteFile(recordPath, []byte("{malformed"), 0o600))
		unrelated := filepath.Join(root, "unrelated")
		require.NoError(t, os.Mkdir(unrelated, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(unrelated, "keep"), []byte("untouched"), 0o600))
		liveArchive, liveChecksum, _ := pluginArchive(t, "test-plugin", "live-preparation")
		liveServer := archiveServer(t, liveArchive)
		livePrepared := preparePlugin(t, liveServer.URL+"/plugin.tar.gz", liveChecksum, target)
		require.NotNil(t, livePrepared)
		before := snapshotTree(t, root)

		archive, checksum, _ := pluginArchive(t, "test-plugin", "new-request")
		server := archiveServer(t, archive)
		prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, target)
		err := prepared.Commit(t.Context(), true, nil)

		require.Error(t, err)
		assert.Equal(t, before, snapshotTree(t, root))
	})

	t.Run("live preparation and unrelated siblings are preserved", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		unrelated := filepath.Join(root, "unrelated")
		require.NoError(t, os.Mkdir(unrelated, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(unrelated, "keep"), []byte("untouched"), 0o600))
		base := snapshotTree(t, root)

		liveArchive, liveChecksum, _ := pluginArchive(t, "test-plugin", "live-preparation")
		liveServer := archiveServer(t, liveArchive)
		livePrepared := preparePlugin(t, liveServer.URL+"/plugin.tar.gz", liveChecksum, target)
		require.NotNil(t, livePrepared)
		withLivePreparation := snapshotTree(t, root)
		livePaths := changedPaths(base, withLivePreparation)
		require.NotEmpty(t, livePaths)

		requestArchive, requestChecksum, _ := pluginArchive(t, "test-plugin", "committed-request")
		requestServer := archiveServer(t, requestArchive)
		requestPrepared := preparePlugin(t, requestServer.URL+"/plugin.tar.gz", requestChecksum, target)
		require.NoError(t, requestPrepared.Commit(t.Context(), false, nil))

		after := snapshotTree(t, root)
		for _, path := range livePaths {
			assert.Equal(t, withLivePreparation[path], after[path], "live preparation path %s changed", path)
		}
		assert.Equal(t, "untouched", string(mustReadFile(t, filepath.Join(unrelated, "keep"))))
		assert.Equal(t, "committed-request", readInstalledIdentity(t, target))
	})
}

type transactionFixture struct {
	Stage  string `json:"stage"`
	Backup string `json:"backup"`
	Phase  string `json:"phase"`
}

func readTransactionFixture(t *testing.T, path string) transactionFixture {
	t.Helper()
	var record transactionFixture
	require.NoError(t, json.Unmarshal(mustReadFile(t, path), &record))
	require.NotEmpty(t, record.Stage)
	return record
}

func setTransactionPhase(t *testing.T, path, phase string) {
	t.Helper()
	var record map[string]any
	require.NoError(t, json.Unmarshal(mustReadFile(t, path), &record))
	record["phase"] = phase
	data, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestInstallErrorsDoNotExposeSensitivePreparationData(t *testing.T) {
	const (
		userinfoCanary      = "user-info-canary"
		queryCanary         = "query-canary"
		archiveCanary       = "archive-content-canary"
		finalizerCanary     = "state-source-canary"
		filesystemPathLabel = "filesystem-boundary"
	)
	expectedChecksumCanary := strings.Repeat("d", sha256.Size*2)
	errTransport := errors.New("transport sentinel")
	installer := pluginmgr.NewPluginInstaller(failingHTTPDoer{err: fmt.Errorf(
		"%w: https://%s:password@example.invalid/plugin?token=%s", errTransport, userinfoCanary, queryCanary,
	)})

	var err error
	transportOutput := captureInstallerOutput(t, func() {
		_, err = installer.PrepareInstall(
			t.Context(),
			"https://"+userinfoCanary+":password@example.invalid/plugin?token="+queryCanary,
			expectedChecksumCanary,
			filepath.Join(t.TempDir(), "test-plugin"),
		)
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, errTransport)
	assertRedactedError(t, err, userinfoCanary, queryCanary, expectedChecksumCanary)
	assert.Empty(t, transportOutput)

	archive, checksum, _ := pluginArchive(t, "test-plugin", "safe")
	server := archiveServer(t, archive)
	verificationOutput := captureInstallerOutput(t, func() {
		_, err = pluginmgr.NewPluginInstaller().PrepareInstall(
			t.Context(), server.URL+"/plugin.tar.gz", expectedChecksumCanary, filepath.Join(t.TempDir(), "test-plugin"),
		)
	})
	require.Error(t, err)
	assertRedactedError(t, err, expectedChecksumCanary, checksum)
	assert.Empty(t, verificationOutput)

	maliciousArchive := pathTraversalArchive(t, archiveCanary)
	server = archiveServer(t, maliciousArchive)
	extractionOutput := captureInstallerOutput(t, func() {
		_, err = pluginmgr.NewPluginInstaller().PrepareInstall(
			t.Context(), server.URL+"/plugin.tar.gz", checksumHex(maliciousArchive), filepath.Join(t.TempDir(), "test-plugin"),
		)
	})
	require.Error(t, err)
	assertRedactedError(t, err, archiveCanary, checksumHex(maliciousArchive))
	assert.Empty(t, extractionOutput)

	filesystemRoot := t.TempDir()
	filesystemBoundary := filepath.Join(filesystemRoot, filesystemPathLabel)
	require.NoError(t, os.WriteFile(filesystemBoundary, []byte("not a directory"), 0o600))
	filesystemOutput := captureInstallerOutput(t, func() {
		_, err = pluginmgr.NewPluginInstaller().PrepareInstall(
			t.Context(), server.URL+"/plugin.tar.gz", checksumHex(maliciousArchive), filepath.Join(filesystemBoundary, "test-plugin"),
		)
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, syscall.ENOTDIR)
	assert.Empty(t, filesystemOutput)

	server = archiveServer(t, archive)
	finalizerRoot := t.TempDir()
	finalizerTarget := filepath.Join(finalizerRoot, "test-plugin")
	writeInstalledPlugin(t, finalizerTarget, "original")
	prepared := preparePlugin(t, server.URL+"/plugin.tar.gz", checksum, finalizerTarget)
	temporaryNames := installerOwnedNames(t, finalizerRoot, finalizerTarget)
	targetDigest := sha256.Sum256([]byte(finalizerTarget))
	temporaryNames = append(temporaryNames, fmt.Sprintf("awf-plugin-install-%x.lock", targetDigest[:]))
	errFinalizer := errors.New(finalizerCanary)
	finalizerOutput := captureInstallerOutput(t, func() {
		err = prepared.Commit(t.Context(), true, func(context.Context) error {
			temporaryNames = append(temporaryNames, installerOwnedNames(t, finalizerRoot, finalizerTarget)...)
			return errFinalizer
		})
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, errFinalizer)
	assertRedactedError(t, err, finalizerCanary, checksum)
	assertRedactedError(t, err, temporaryNames...)
	assert.Empty(t, finalizerOutput)
	assert.Equal(t, "original", readInstalledIdentity(t, finalizerTarget))
}

type treeEntry struct {
	mode os.FileMode
	data string
}

type failingHTTPDoer struct {
	err error
}

func (d failingHTTPDoer) Do(*http.Request) (*http.Response, error) {
	return nil, d.err
}

func captureInstallerOutput(t *testing.T, action func()) string {
	t.Helper()
	stdoutReader, stdoutWriter, err := os.Pipe()
	require.NoError(t, err)
	stderrReader, stderrWriter, err := os.Pipe()
	require.NoError(t, err)

	originalStdout, originalStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdoutWriter, stderrWriter
	t.Cleanup(func() {
		os.Stdout, os.Stderr = originalStdout, originalStderr
	})

	stdoutDone := make(chan []byte, 1)
	stderrDone := make(chan []byte, 1)
	go func() { stdoutDone <- mustReadPipe(stdoutReader) }()
	go func() { stderrDone <- mustReadPipe(stderrReader) }()

	action()
	os.Stdout, os.Stderr = originalStdout, originalStderr
	require.NoError(t, stdoutWriter.Close())
	require.NoError(t, stderrWriter.Close())
	return string(append(<-stdoutDone, <-stderrDone...))
}

func mustReadPipe(reader *os.File) []byte {
	data, err := io.ReadAll(reader)
	if err != nil {
		return []byte(err.Error())
	}
	return data
}

type tarArchiveEntry struct {
	name     string
	data     []byte
	mode     int64
	typeflag byte
}

func archiveWithEntries(t *testing.T, entries []tarArchiveEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, entry := range entries {
		writeTarEntryWithType(t, tarWriter, entry)
	}
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return buffer.Bytes()
}

func pluginArchive(t *testing.T, pluginName, identity string) ([]byte, string, string) {
	t.Helper()
	binary := []byte("#!/bin/sh\n# " + identity + "\n")
	manifest := []byte("name: " + pluginName + "\nversion: 1.0.0\nidentity: " + identity + "\n")
	archive := archiveWithEntries(t, []tarArchiveEntry{
		{name: "awf-plugin-" + pluginName, data: binary, mode: 0o755},
		{name: pluginmgr.ManifestFileName, data: manifest, mode: 0o644},
	})
	return archive, checksumHex(archive), checksumHex(binary)
}

func pathTraversalArchive(t *testing.T, canary string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	writeTarEntry(t, tarWriter, "../"+canary, []byte(canary), 0o600)
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return buffer.Bytes()
}

func writeTarEntry(t *testing.T, writer *tar.Writer, name string, data []byte, mode int64) {
	t.Helper()
	writeTarEntryWithType(t, writer, tarArchiveEntry{name: name, data: data, mode: mode})
}

func writeTarEntryWithType(t *testing.T, writer *tar.Writer, entry tarArchiveEntry) {
	t.Helper()
	require.NoError(t, writer.WriteHeader(&tar.Header{
		Name:     entry.name,
		Size:     int64(len(entry.data)),
		Mode:     entry.mode,
		Typeflag: entry.typeflag,
	}))
	_, err := writer.Write(entry.data)
	require.NoError(t, err)
}

func checksumHex(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func archiveServer(t *testing.T, archive []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plugin.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	return server
}

func preparePlugin(t *testing.T, url, checksum, target string) *pluginmgr.PreparedInstall {
	t.Helper()
	prepared, err := pluginmgr.NewPluginInstaller().PrepareInstall(t.Context(), url, checksum, target)
	require.NoError(t, err)
	require.NotNil(t, prepared)
	return prepared
}

func writeInstalledPlugin(t *testing.T, target, identity string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(target, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(target, pluginmgr.ManifestFileName),
		[]byte("name: "+filepath.Base(target)+"\nidentity: "+identity+"\n"),
		0o600,
	))
	require.NoError(t, os.WriteFile(filepath.Join(target, "awf-plugin-"+filepath.Base(target)), []byte(identity), 0o700))
}

func readInstalledIdentity(t *testing.T, target string) string {
	t.Helper()
	var identity string
	manifest := string(mustReadFile(t, filepath.Join(target, pluginmgr.ManifestFileName)))
	for _, line := range strings.Split(manifest, "\n") {
		if value, found := strings.CutPrefix(line, "identity: "); found {
			return value
		}
	}
	t.Fatalf("manifest at %s has no identity", target)
	return identity
}

func snapshotTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	snapshot := make(map[string]treeEntry)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		item := treeEntry{mode: info.Mode()}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned temporary directory
			if err != nil {
				return err
			}
			item.data = string(data)
		}
		snapshot[relative] = item
		return nil
	})
	require.NoError(t, err)
	return snapshot
}

func changedPaths(before, after map[string]treeEntry) []string {
	paths := make([]string, 0)
	for path, afterEntry := range after {
		if beforeEntry, exists := before[path]; !exists || beforeEntry != afterEntry {
			paths = append(paths, path)
		}
	}
	return paths
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // callers pass test-owned temporary paths
	require.NoError(t, err)
	return data
}

func startInstallerChild(t *testing.T, environment map[string]string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConcurrentInstallsLeaveOneCompletePlugin$", "-test.count=1", "-test.v") //nolint:gosec // executes the current test binary with controlled arguments
	command.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	for key, value := range environment {
		command.Env = append(command.Env, key+"="+value)
	}
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	return command, &output
}

func runConcurrentInstallChild(t *testing.T, identity string) {
	t.Helper()
	prepared := preparePlugin(
		t,
		os.Getenv("AWF_INSTALL_CHILD_URL"),
		os.Getenv("AWF_INSTALL_CHILD_CHECKSUM"),
		os.Getenv("AWF_INSTALL_CHILD_TARGET"),
	)
	err := prepared.Commit(t.Context(), true, func(ctx context.Context) error {
		gatePath := filepath.Join(os.Getenv("AWF_INSTALL_CHILD_GATE_DIR"), identity+".entered")
		if err := os.WriteFile(gatePath, []byte(identity), 0o600); err != nil { //nolint:gosec // parent test supplies a test-owned gate path
			return err
		}
		if releasePath := os.Getenv("AWF_INSTALL_CHILD_RELEASE"); releasePath != "" {
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(releasePath); err == nil { //nolint:gosec // parent test supplies a test-owned release path
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if time.Now().After(deadline) {
					return errors.New("timed out waiting for release")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		return os.WriteFile(os.Getenv("AWF_INSTALL_CHILD_STATE"), []byte(identity), 0o600) //nolint:gosec // parent test supplies a test-owned state path
	})
	require.NoError(t, err)
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, timeout, 10*time.Millisecond, "waiting for %s", path)
}

func assertNoInstallerResidue(t *testing.T, root string, allowed ...string) {
	t.Helper()
	allowedNames := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowedNames[name] = struct{}{}
	}
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	for _, entry := range entries {
		if _, ok := allowedNames[entry.Name()]; ok {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		t.Errorf("unexpected installer residue %s", filepath.Join(root, entry.Name()))
	}
}

func runRecoveryCrash(t *testing.T, root, target, statePath, identity string) {
	t.Helper()
	archive, checksum, _ := pluginArchive(t, filepath.Base(target), identity)
	server := archiveServer(t, archive)
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInstallRecoversStaleOwnedArtifactsBeforeCommit$", "-test.count=1", "-test.v") //nolint:gosec // executes the current test binary with controlled arguments
	command.Env = append(os.Environ(),
		"AWF_INSTALL_RECOVERY_CHILD=1",
		"AWF_INSTALL_RECOVERY_URL="+server.URL+"/plugin.tar.gz",
		"AWF_INSTALL_RECOVERY_CHECKSUM="+checksum,
		"AWF_INSTALL_RECOVERY_TARGET="+target,
		"AWF_INSTALL_RECOVERY_STATE="+statePath,
		"AWF_INSTALL_RECOVERY_IDENTITY="+identity,
		"AWF_INSTALL_RECOVERY_ROOT="+root,
	)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	err := command.Run()
	require.Error(t, err, "recovery child unexpectedly completed: %s", output.String())
}

func runRecoveryInstallChild(t *testing.T) {
	t.Helper()
	prepared := preparePlugin(
		t,
		os.Getenv("AWF_INSTALL_RECOVERY_URL"),
		os.Getenv("AWF_INSTALL_RECOVERY_CHECKSUM"),
		os.Getenv("AWF_INSTALL_RECOVERY_TARGET"),
	)
	_ = prepared.Commit(t.Context(), true, func(context.Context) error {
		if err := os.WriteFile( //nolint:gosec // parent test supplies a test-owned state path
			os.Getenv("AWF_INSTALL_RECOVERY_STATE"),
			[]byte(os.Getenv("AWF_INSTALL_RECOVERY_IDENTITY")),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
		os.Exit(91)
		return nil
	})
	t.Fatal("commit returned without invoking the recovery finalizer")
}

func findTransactionRecord(t *testing.T, root, target, statePath string) string {
	t.Helper()
	var recordPath string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || path == statePath || strings.HasPrefix(path, target+string(os.PathSeparator)) {
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned temporary directory
		if err != nil {
			return err
		}
		if json.Valid(data) && bytes.Contains(data, []byte(`"phase"`)) {
			recordPath = path
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, recordPath, "interrupted commit did not leave a transaction record")
	return recordPath
}

func assertRedactedError(t *testing.T, err error, canaries ...string) {
	t.Helper()
	for _, format := range []string{"%s", "%v", "%+v", "%#v"} {
		formatted := fmt.Sprintf(format, err)
		for _, canary := range canaries {
			assert.NotContains(t, formatted, canary, "format %s disclosed a canary", format)
		}
	}
}

func installerOwnedNames(t *testing.T, root, target string) []string {
	t.Helper()
	names := make([]string, 0)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		if path == target {
			return filepath.SkipDir
		}
		names = append(names, entry.Name())
		return nil
	})
	require.NoError(t, err)
	return names
}
