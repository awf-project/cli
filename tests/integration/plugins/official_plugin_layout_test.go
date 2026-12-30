//go:build integration

// Feature: 498
package plugins_test

import (
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfficialPluginSourcesHaveOneAuthoritativeLocation(t *testing.T) {
	repoRoot := getRepoRoot(t)

	for _, path := range []string{"plugins/docker", "plugins/eval", "plugins/webhook", "plugins/github", "plugins/http", "plugins/notify", "plugins/notifier"} {
		info, err := os.Stat(filepath.Join(repoRoot, path))
		require.NoError(t, err)
		assert.True(t, info.IsDir(), path)
	}

	for _, path := range []string{"plugins/docker", "plugins/eval", "plugins/webhook", "plugins/github", "plugins/http", "plugins/notify"} {
		assertPackageSource(t, filepath.Join(repoRoot, path))
	}
	for _, path := range []string{
		"plugins/eval/cmd/main.go",
		"plugins/eval/plugin.go",
		"plugins/webhook/cmd/main.go",
		"plugins/webhook/plugin.go",
		"plugins/webhook/plugin.yaml",
		"plugins/notifier/main.go",
		"plugins/notifier/plugin.go",
		"plugins/notifier/plugin.yaml",
		"plugins/notifier/contract/contract.go",
		"plugins/notifier/contract/normalize.go",
	} {
		info, err := os.Stat(filepath.Join(repoRoot, path))
		require.NoError(t, err, "%s must exist", path)
		assert.False(t, info.IsDir(), "%s must be a file", path)
	}

	for _, path := range []string{"plugins/eval/main.go", "plugins/webhook/main.go", "internal/infrastructure/webhook", "internal/infrastructure/eval", "internal/infrastructure/github", "internal/infrastructure/http", "internal/infrastructure/notify", "internal/infrastructure/notifier"} {
		_, err := os.Stat(filepath.Join(repoRoot, path))
		assert.ErrorIs(t, err, os.ErrNotExist, path)
	}
	assertNoLegacyPluginSources(t, filepath.Join(repoRoot, "examples/plugins/awf-plugin-eval"))
	assertNoLegacyPluginSources(t, filepath.Join(repoRoot, "examples/plugins/awf-plugin-webhook"))
	assertNoLegacyPluginSources(t, filepath.Join(repoRoot, "examples/plugins/awf-plugin-notifier"))

	for _, name := range []string{"tracker-jira", "tracker-linear"} {
		dir := filepath.Join(repoRoot, "plugins", name)
		assertPackageSource(t, dir)
		assert.FileExists(t, filepath.Join(dir, "plugin.yaml"))
		assert.NoDirExists(t, filepath.Join(repoRoot, "internal", "infrastructure", name))
		assert.NoDirExists(t, filepath.Join(repoRoot, "examples", "plugins", "awf-plugin-"+name))
	}

	for _, root := range []string{"cmd", "internal", "pkg", "plugins"} {
		assertNoLegacyPluginImports(t, filepath.Join(repoRoot, root))
	}

	assertEvalPluginDiscovery(t, repoRoot)
	manager := discoverOfficialPlugin(t, repoRoot, "webhook")
	operation, found := manager.GetOperation("webhook.verify")
	require.True(t, found)
	assert.Contains(t, operation.Inputs, "signature")
}

func discoverOfficialPlugin(t *testing.T, repoRoot, name string) *pluginmgr.RPCPluginManager {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, name)
	require.NoError(t, os.Mkdir(dir, 0o700))
	build := exec.CommandContext(t.Context(), "go", "build", "-o", pluginmgr.PluginBinaryPath(dir), "./plugins/"+name+"/cmd")
	build.Dir = repoRoot
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	manifest, err := os.ReadFile(filepath.Join(repoRoot, "plugins", name, pluginmgr.ManifestFileName))
	require.NoError(t, err)
	//nolint:gosec // The destination is a fixed manifest filename under t.TempDir().
	require.NoError(t, os.WriteFile(filepath.Join(dir, pluginmgr.ManifestFileName), manifest, 0o600))

	manager := pluginmgr.NewRPCPluginManager(pluginmgr.NewFileSystemLoader(pluginmgr.NewManifestParser()))
	manager.SetPluginsDir(root)
	manager.SetHostVersion("0.14.0")
	t.Cleanup(func() { assert.NoError(t, manager.ShutdownAll(context.Background())) })
	plugins, err := manager.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, plugins, 1)
	require.NoError(t, manager.Init(t.Context(), name, nil))
	return manager
}

func assertEvalPluginDiscovery(t *testing.T, repoRoot string) {
	t.Helper()

	manager := discoverOfficialPlugin(t, repoRoot, "eval")

	operation, found := manager.GetOperation("eval.similarity")
	require.True(t, found)
	assert.Contains(t, operation.Inputs, "text_a")
	assert.NotEmpty(t, operation.Examples)

	validator := manager.ValidatorProvider(5 * time.Second)
	require.NotNil(t, validator)
	issues, err := validator.ValidateWorkflow(t.Context(), []byte(`{"steps":{"review":{"type":"agent"}}}`))
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, "review", issues[0].Step)
	assert.Equal(t, "config.eval", issues[0].Field)
}

func TestIsLegacyPluginImport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		importPath string
		want       bool
	}{
		{
			name:       "legacy internal notifier subpackage",
			importPath: "github.com/awf-project/cli/internal/infrastructure/notifier/contract",
			want:       true,
		},
		{
			name:       "authoritative notifier contract",
			importPath: "github.com/awf-project/cli/plugins/notifier/contract",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, isLegacyPluginImport(tt.importPath))
		})
	}
}

func assertNoLegacyPluginSources(t *testing.T, path string) {
	t.Helper()

	err := filepath.WalkDir(path, func(filePath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if filePath == path && os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") || entry.Name() == "plugin.yaml" {
			t.Errorf("legacy plugin source or manifest must be absent: %s", filePath)
		}
		return nil
	})
	require.NoError(t, err)
}

func assertPackageSource(t *testing.T, path string) {
	t.Helper()

	entries, err := os.ReadDir(path)
	require.NoError(t, err)

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}

		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(path, entry.Name()), nil, parser.PackageClauseOnly)
		require.NoError(t, err)
		assert.NotEmpty(t, file.Name.Name, "%s must declare a package", entry.Name())
		return
	}

	t.Fatalf("%s must contain a non-test Go package source file", path)
}

func assertNoLegacyPluginImports(t *testing.T, root string) {
	t.Helper()

	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && (entry.Name() == "testdata" || entry.Name() == "fixtures") {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") || strings.HasSuffix(entry.Name(), ".gen.go") {
			return nil
		}
		generated, err := isGeneratedGoFile(path)
		if err != nil {
			return err
		}
		if generated {
			return nil
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imported := range file.Imports {
			importPath := strings.Trim(imported.Path.Value, "\"")
			assert.False(t, isLegacyPluginImport(importPath), "legacy plugin import: %s", importPath)
		}
		return nil
	})
	require.NoError(t, err)
}

func isLegacyPluginImport(importPath string) bool {
	for _, prefix := range []string{
		"github.com/awf-project/cli/internal/infrastructure/eval",
		"github.com/awf-project/cli/examples/plugins/awf-plugin-eval",
		"github.com/awf-project/cli/internal/infrastructure/webhook",
		"github.com/awf-project/cli/examples/plugins/awf-plugin-webhook",
		"github.com/awf-project/cli/internal/infrastructure/github",
		"github.com/awf-project/cli/internal/infrastructure/http",
		"github.com/awf-project/cli/internal/infrastructure/notify",
		"github.com/awf-project/cli/internal/infrastructure/notifier",
		"github.com/awf-project/cli/examples/plugins/awf-plugin-notifier",
	} {
		if importPath == prefix || strings.HasPrefix(importPath, prefix+"/") {
			return true
		}
	}

	return false
}

func isGeneratedGoFile(path string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}

	return bytes.Contains(content, []byte("Code generated ")) && bytes.Contains(content, []byte("DO NOT EDIT.")), nil
}
