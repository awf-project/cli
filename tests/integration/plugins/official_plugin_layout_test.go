//go:build integration

// Feature: 498
package plugins_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfficialPluginSourcesHaveOneAuthoritativeLocation(t *testing.T) {
	repoRoot := getRepoRoot(t)

	for _, path := range []string{"plugins/docker", "plugins/github", "plugins/http", "plugins/notify", "plugins/notifier"} {
		info, err := os.Stat(filepath.Join(repoRoot, path))
		require.NoError(t, err)
		assert.True(t, info.IsDir(), path)
	}

	for _, path := range []string{"plugins/docker", "plugins/github", "plugins/http", "plugins/notify"} {
		assertPackageSource(t, filepath.Join(repoRoot, path))
	}
	for _, path := range []string{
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

	for _, path := range []string{"internal/infrastructure/github", "internal/infrastructure/http", "internal/infrastructure/notify", "internal/infrastructure/notifier"} {
		_, err := os.Stat(filepath.Join(repoRoot, path))
		assert.ErrorIs(t, err, os.ErrNotExist, path)
	}
	assertNoLegacyNotifierSources(t, filepath.Join(repoRoot, "examples/plugins/awf-plugin-notifier"))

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

func assertNoLegacyNotifierSources(t *testing.T, path string) {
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
			t.Errorf("legacy Notifier source or manifest must be absent: %s", filePath)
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
