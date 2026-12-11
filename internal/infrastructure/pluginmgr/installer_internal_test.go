package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallReturnsFinalizerAndRollbackErrors(t *testing.T) {
	errFinalizer := errors.New("finalizer failed")
	errCleanup := errors.New("cleanup-cause-canary")
	errRestore := errors.New("restore-cause-canary")

	t.Run("rollback retains its restorable backup", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		writeInternalInstalledPlugin(t, target, "original")
		archive, checksum := internalPluginArchive(t, "test-plugin", "replacement")
		server := internalArchiveServer(t, archive)
		prepared, err := NewPluginInstaller().PrepareInstall(t.Context(), server.URL, checksum, target)
		require.NoError(t, err)
		require.NotNil(t, prepared)

		var attempts []string
		failedPublishedRemoval := false
		prepared.removeAll = func(path string) error {
			attempts = append(attempts, path)
			if filepath.Clean(path) == filepath.Clean(target) && !failedPublishedRemoval {
				failedPublishedRemoval = true
				return errCleanup
			}
			return os.RemoveAll(path)
		}

		err = prepared.Commit(t.Context(), true, func(context.Context) error { return errFinalizer })

		require.Error(t, err)
		assert.ErrorIs(t, err, errFinalizer)
		assert.ErrorIs(t, err, errCleanup)
		assert.True(t, failedPublishedRemoval)
		require.NotEmpty(t, attempts)
		assert.Equal(t, filepath.Clean(target), filepath.Clean(attempts[0]),
			"rollback first removes the published replacement before attempting restoration")
		assert.Contains(t, attempts, target, "the failed published removal is recorded")
		assert.Equal(t, "replacement", readInternalIdentity(t, target))
		backupPath := findInternalIdentityOutsideTarget(t, root, target, "original")
		assert.NotEmpty(t, backupPath,
			"the only restorable backup must survive a failed restoration")
		recordPath := findInternalTransactionRecord(t, root, target)
		assert.FileExists(t, recordPath, "the recovery record must remain with the retained backup")
		assertInternalErrorDoesNotExpose(t, err, "cleanup-cause-canary")
	})

	t.Run("committed cleanup failure is retried without rollback", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		statePath := filepath.Join(root, "plugins.json")
		writeInternalInstalledPlugin(t, target, "original")
		archive, checksum := internalPluginArchive(t, "test-plugin", "committed")
		server := internalArchiveServer(t, archive)
		prepared, err := NewPluginInstaller().PrepareInstall(t.Context(), server.URL, checksum, target)
		require.NoError(t, err)
		require.NotNil(t, prepared)

		failedBackupRemoval := false
		var attempts []string
		prepared.removeAll = func(path string) error {
			attempts = append(attempts, path)
			manifest, readErr := os.ReadFile(filepath.Join(path, ManifestFileName)) //nolint:gosec // test-owned temporary path
			if readErr == nil && strings.Contains(string(manifest), "identity: original") && !failedBackupRemoval {
				failedBackupRemoval = true
				return errCleanup
			}
			return os.RemoveAll(path)
		}

		err = prepared.Commit(t.Context(), true, func(context.Context) error {
			return os.WriteFile(statePath, []byte("committed"), 0o600)
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, errCleanup)
		var cleanupErr *CommittedCleanupError
		require.ErrorAs(t, err, &cleanupErr)
		require.NotNil(t, cleanupErr)
		assert.True(t, failedBackupRemoval)
		assert.Equal(t, "committed", readInternalIdentity(t, target))
		assert.Equal(t, "committed", string(mustReadInternalFile(t, statePath)))
		backupPath := findInternalIdentityOutsideTarget(t, root, target, "original")
		require.NotEmpty(t, backupPath)
		require.NotEmpty(t, attempts)
		assert.Equal(t, backupPath, attempts[0], "committed cleanup removes the backup before stage residue")
		assert.Contains(t, attempts, backupPath, "committed cleanup attempts the independently removable backup")
		assert.NotContains(t, attempts, target, "committed cleanup must preserve the published target")
		recordPath := findInternalTransactionRecord(t, root, target)
		assert.FileExists(t, recordPath, "committed cleanup evidence must remain retryable")
		assertInternalErrorDoesNotExpose(t, err, "cleanup-cause-canary")

		nextArchive, nextChecksum := internalPluginArchive(t, "test-plugin", "next")
		nextServer := internalArchiveServer(t, nextArchive)
		nextPrepared, prepareErr := NewPluginInstaller().PrepareInstall(t.Context(), nextServer.URL, nextChecksum, target)
		require.NoError(t, prepareErr)
		require.NoError(t, nextPrepared.Commit(t.Context(), true, func(context.Context) error {
			return os.WriteFile(statePath, []byte("next"), 0o600)
		}))
		assert.Equal(t, "next", readInternalIdentity(t, target))
		assert.Equal(t, "next", string(mustReadInternalFile(t, statePath)))
		assert.Empty(t, findInternalIdentityOutsideTarget(t, root, target, "original"))
		assert.NoFileExists(t, recordPath, "the next commit retries committed cleanup")
	})

	t.Run("final workspace cleanup failure restores the committed record", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		statePath := filepath.Join(root, "plugins.json")
		writeInternalInstalledPlugin(t, target, "original")
		archive, checksum := internalPluginArchive(t, "test-plugin", "committed")
		server := internalArchiveServer(t, archive)
		prepared, err := NewPluginInstaller().PrepareInstall(t.Context(), server.URL, checksum, target)
		require.NoError(t, err)
		require.NotNil(t, prepared)

		prepared.remove = func(path string) error {
			if path == prepared.workspaceDir {
				return errCleanup
			}
			return os.Remove(path)
		}

		err = prepared.Commit(t.Context(), true, func(context.Context) error {
			return os.WriteFile(statePath, []byte("committed"), 0o600)
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, errCleanup)
		var cleanupErr *CommittedCleanupError
		require.ErrorAs(t, err, &cleanupErr)
		assert.Equal(t, "committed", readInternalIdentity(t, target))
		assert.Equal(t, "committed", string(mustReadInternalFile(t, statePath)))
		assert.FileExists(t, prepared.recordPath)
	})

	t.Run("recovery restoration failure preserves all evidence", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		writeInternalInstalledPlugin(t, target, "original")
		archive, checksum := internalPluginArchive(t, "test-plugin", "interrupted")
		server := internalArchiveServer(t, archive)
		stale, err := NewPluginInstaller().PrepareInstall(t.Context(), server.URL, checksum, target)
		require.NoError(t, err)
		require.NotNil(t, stale)

		record := installTransaction{
			Version:   transactionVersion,
			Target:    target,
			Stage:     stale.stagingDir,
			Backup:    stale.backupPath,
			Phase:     transactionPending,
			HadTarget: true,
		}
		require.NoError(t, writeTransactionRecord(stale.recordPath, &record))
		require.NoError(t, os.Rename(target, stale.backupPath))

		unrelated := filepath.Join(root, "unrelated")
		require.NoError(t, os.Mkdir(unrelated, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(unrelated, "keep"), []byte("untouched"), 0o600))
		liveArchive, liveChecksum := internalPluginArchive(t, "test-plugin", "live")
		liveServer := internalArchiveServer(t, liveArchive)
		live, err := NewPluginInstaller().PrepareInstall(t.Context(), liveServer.URL, liveChecksum, target)
		require.NoError(t, err)
		require.NotNil(t, live)
		before := snapshotInternalTree(t, root)

		requestArchive, requestChecksum := internalPluginArchive(t, "test-plugin", "request")
		requestServer := internalArchiveServer(t, requestArchive)
		prepared, err := NewPluginInstaller().PrepareInstall(t.Context(), requestServer.URL, requestChecksum, target)
		require.NoError(t, err)
		prepared.rename = func(oldPath, newPath string) error {
			if oldPath == stale.backupPath && newPath == target {
				return errRestore
			}
			return os.Rename(oldPath, newPath)
		}

		err = prepared.Commit(t.Context(), true, nil)

		require.Error(t, err)
		assert.ErrorIs(t, err, errRestore)
		assert.Equal(t, before, snapshotInternalTree(t, root))
		assertInternalErrorDoesNotExpose(t, err, "restore-cause-canary")
	})

	t.Run("pre-publication cleanup failure retains its recovery record", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "test-plugin")
		writeInternalInstalledPlugin(t, target, "original")
		archive, checksum := internalPluginArchive(t, "test-plugin", "replacement")
		server := internalArchiveServer(t, archive)
		prepared, err := NewPluginInstaller().PrepareInstall(t.Context(), server.URL, checksum, target)
		require.NoError(t, err)
		require.NotNil(t, prepared)

		errPreserve := errors.New("preserve failed")
		prepared.rename = func(oldPath, newPath string) error {
			if oldPath == target && newPath == prepared.backupPath {
				return errPreserve
			}
			return os.Rename(oldPath, newPath)
		}
		prepared.removeAll = func(path string) error {
			if path == prepared.stagingDir {
				return errCleanup
			}
			return os.RemoveAll(path)
		}

		err = prepared.Commit(t.Context(), true, nil)

		require.Error(t, err)
		assert.ErrorIs(t, err, errPreserve)
		assert.ErrorIs(t, err, errCleanup)
		assert.Equal(t, "original", readInternalIdentity(t, target))
		assert.DirExists(t, prepared.stagingDir)
		assert.FileExists(t, prepared.recordPath)
	})
}

func internalPluginArchive(t *testing.T, pluginName, identity string) ([]byte, string) {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	binary := []byte("#!/bin/sh\n# " + identity + "\n")
	manifest := []byte("name: " + pluginName + "\nidentity: " + identity + "\n")
	for _, entry := range []struct {
		name string
		data []byte
		mode int64
	}{
		{name: "awf-plugin-" + pluginName, data: binary, mode: 0o755},
		{name: ManifestFileName, data: manifest, mode: 0o644},
	} {
		require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: entry.name, Size: int64(len(entry.data)), Mode: entry.mode}))
		_, err := tarWriter.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	archive := buffer.Bytes()
	return archive, fmt.Sprintf("%x", sha256.Sum256(archive))
}

func internalArchiveServer(t *testing.T, archive []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	return server
}

func writeInternalInstalledPlugin(t *testing.T, target, identity string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(target, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(target, ManifestFileName),
		[]byte("name: test-plugin\nidentity: "+identity+"\n"),
		0o600,
	))
}

func readInternalIdentity(t *testing.T, target string) string {
	t.Helper()
	var identity string
	manifest := string(mustReadInternalFile(t, filepath.Join(target, ManifestFileName)))
	for _, line := range strings.Split(manifest, "\n") {
		if value, ok := strings.CutPrefix(line, "identity: "); ok {
			return value
		}
	}
	t.Fatalf("manifest at %s has no identity", target)
	return identity
}

func findInternalIdentityOutsideTarget(t *testing.T, root, target, identity string) string {
	t.Helper()
	var found string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == target {
			return filepath.SkipDir
		}
		if entry.IsDir() || entry.Name() != ManifestFileName {
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned temporary directory
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "identity: "+identity) {
			found = filepath.Dir(path)
		}
		return nil
	})
	require.NoError(t, err)
	return found
}

func findInternalTransactionRecord(t *testing.T, root, target string) string {
	t.Helper()
	var recordPath string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || strings.HasPrefix(path, target+string(os.PathSeparator)) {
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned temporary directory
		if err != nil {
			return err
		}
		if strings.Contains(string(data), `"phase"`) {
			recordPath = path
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, recordPath, "transaction cleanup did not retain recovery evidence")
	return recordPath
}

func assertInternalErrorDoesNotExpose(t *testing.T, err error, canaries ...string) {
	t.Helper()
	for _, format := range []string{"%s", "%v", "%+v", "%#v"} {
		formatted := fmt.Sprintf(format, err)
		for _, canary := range canaries {
			assert.NotContains(t, formatted, canary, "format %s disclosed a canary", format)
		}
	}
}

func mustReadInternalFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // callers pass test-owned temporary paths
	require.NoError(t, err)
	return data
}

func snapshotInternalTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := make(map[string]string)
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
		if entry.IsDir() {
			snapshot[relative] = "directory"
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is rooted in a test-owned temporary directory
		if err != nil {
			return err
		}
		snapshot[relative] = string(data)
		return nil
	})
	require.NoError(t, err)
	return snapshot
}
