package pluginmgr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanMetadataLimits(t *testing.T) {
	root := t.TempDir()
	storage := t.TempDir()
	for name, content := range map[string]string{
		"large":   strings.Repeat("x", maxManifestBytes+1),
		"invalid": "name: [private-fixture",
		"empty":   "",
	} {
		dir := filepath.Join(root, name)
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ManifestFileName), []byte(content), 0o600))
	}
	scan, err := ScanMetadata(context.Background(), []string{root}, storage, "1.0.0")
	require.NoError(t, err)
	require.Empty(t, scan.Plugins)
	require.ElementsMatch(t, []string{"manifest_invalid", "manifest_invalid", "manifest_unavailable"}, scan.Issues)

	require.NoError(t, os.WriteFile(filepath.Join(storage, "plugins.json"), []byte("private-fixture"), 0o600))
	scan, err = ScanMetadata(context.Background(), []string{root}, storage, "1.0.0")
	require.NoError(t, err)
	require.Equal(t, []string{"state_unavailable"}, scan.Issues)
	require.Empty(t, scan.Plugins)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	_, err = ScanMetadata(ctx, []string{root}, storage, "1.0.0")
	require.ErrorIs(t, err, context.Canceled)
}
