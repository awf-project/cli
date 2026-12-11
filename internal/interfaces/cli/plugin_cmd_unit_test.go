package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/awf-project/cli/internal/interfaces/cli/ui"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/registry"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPluginInstallCommand_UsesSyntaxEquivalentToInstallOwnerRepoAtVersion(t *testing.T) {
	cmd := newPluginInstallCommand(&Config{})

	assert.Equal(t, "install <owner/repo[@version]>", cmd.Use)
	assert.Nil(t, cmd.Flags().Lookup("version"))
	assert.NotNil(t, cmd.Flags().Lookup("pre-release"))
	assert.NotNil(t, cmd.Flags().Lookup("force"))
}

func TestParsePluginInstallSource(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		wantRepo    string
		wantVersion bool
		wantTag     string
		wantErr     string
	}{
		{
			name:     "unversioned",
			source:   "owner/repo",
			wantRepo: "owner/repo",
		},
		{
			name:        "bare semver",
			source:      "owner/repo@1.2.3",
			wantRepo:    "owner/repo",
			wantVersion: true,
			wantTag:     "1.2.3",
		},
		{
			name:        "v-prefixed semver",
			source:      "owner/repo@v1.2.3",
			wantRepo:    "owner/repo",
			wantVersion: true,
			wantTag:     "1.2.3",
		},
		{
			name:    "colon version syntax",
			source:  "owner/repo:1.2.3",
			wantErr: "owner/repo:version syntax is not supported; use owner/repo@version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePluginInstallSource(tt.source)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantRepo, got.Repository)
			assert.Equal(t, tt.wantVersion, got.Target.HasVersion)
			assert.Equal(t, tt.wantTag, got.Target.Tag)
		})
	}
}

func TestPluginInstallCommand_VersionFlagFailsDuringCobraFlagParsing(t *testing.T) {
	var releaseHits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		releaseHits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := newPluginInstallCommand(&Config{StoragePath: t.TempDir()})
	cmd.SetArgs([]string{"owner/repo", "--version", "1.2.3"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag: --version")
	assert.Zero(t, releaseHits)
}

func TestPluginInstallCommand_RejectsInvalidVersionTargetsBeforeReleaseLookup(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		wantErr string
	}{
		{
			name:    "latest",
			source:  "owner/repo@latest",
			wantErr: `invalid release version "latest": version: invalid format "latest"`,
		},
		{
			name:    "range",
			source:  "owner/repo@>=1.0.0",
			wantErr: `invalid release version ">=1.0.0": version: invalid format ">=1.0.0"`,
		},
		{
			name:    "empty",
			source:  "owner/repo@",
			wantErr: `invalid release version "": version: empty string`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var releaseHits int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				releaseHits++
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			t.Setenv("GITHUB_API_URL", server.URL)

			cfg := &Config{StoragePath: t.TempDir()}
			cmd := newPluginInstallCommand(cfg)
			cmd.SetArgs([]string{tt.source})

			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Zero(t, releaseHits)
		})
	}
}

func TestPluginInstallCommand_ExistingOwnerRepoValidationRemainsInForce(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		wantErr string
	}{
		{
			name:    "missing slash separator",
			source:  "owneronly",
			wantErr: "invalid owner/repo format: missing slash separator",
		},
		{
			name:    "empty owner segment",
			source:  "/repo",
			wantErr: "invalid owner/repo format: empty owner segment",
		},
		{
			name:    "multiple slashes",
			source:  "owner/repo/extra",
			wantErr: "invalid owner/repo format: multiple slashes not allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var releaseHits int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				releaseHits++
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			t.Setenv("GITHUB_API_URL", server.URL)

			cmd := newPluginInstallCommand(&Config{StoragePath: t.TempDir()})
			cmd.SetArgs([]string{tt.source})

			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Zero(t, releaseHits)
		})
	}
}

func TestPluginInstallRejectsInvalidDerivedNamesBeforeIO(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected release lookup")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	t.Setenv("GITHUB_API_URL", server.URL)
	for _, repo := range []string{"awf-plugin-", ".", "..", "awf-plugin-..", `awf-plugin-a\b`} {
		t.Run(repo, func(t *testing.T) {
			root := t.TempDir()
			cfg := &Config{PluginsDir: filepath.Join(root, "plugins"), StoragePath: filepath.Join(root, "storage")}
			cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
			err := runPluginInstall(cmd, cfg, "testorg/"+repo, installOptions{force: true})
			requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeUserInputValidationFailed, 1)
			entries, readErr := os.ReadDir(root)
			require.NoError(t, readErr)
			assert.Empty(t, entries)
			assert.Empty(t, stdout.String()+stderr.String())
		})
	}
}

func TestPluginInstallCommand_ValidSemverAbsentFromReleaseListReturnsNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	t.Setenv("AWF_PLUGINS_PATH", pluginsDir)

	var releaseHits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		releaseHits++
		releases := []map[string]any{
			{"tag_name": "v2.0.0"},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(releases) //nolint:errcheck // test fixture response
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	cmd := newPluginInstallCommand(&Config{StoragePath: tmpDir})
	cmd.SetArgs([]string{"owner/repo@1.2.3"})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to resolve version for owner/repo: release version 1.2.3 not found")
	assert.Equal(t, 1, releaseHits)
}

func TestSelectRelease_NoConstraint_ReturnsFirstNonPrerelease(t *testing.T) {
	releases := []registry.Release{
		{TagName: "v1.0.0-alpha", Prerelease: true},
		{TagName: "v1.0.0", Prerelease: false},
		{TagName: "v1.1.0", Prerelease: false},
	}

	result, err := selectRelease(releases, false)

	require.NoError(t, err)
	assert.Equal(t, "v1.0.0", result.TagName)
}

func TestSelectRelease_IncludePrerelease_MatchesPrerelease(t *testing.T) {
	releases := []registry.Release{
		{TagName: "v1.0.0-alpha", Prerelease: true},
		{TagName: "v1.1.0", Prerelease: false},
	}

	result, err := selectRelease(releases, true)

	require.NoError(t, err)
	assert.Equal(t, "v1.0.0-alpha", result.TagName)
}

func TestSelectRelease_NoEligibleRelease_ReturnsError(t *testing.T) {
	releases := []registry.Release{
		{TagName: "v1.0.0-alpha", Prerelease: true},
	}

	_, err := selectRelease(releases, false)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no eligible releases found")
}

func TestFindChecksumURL_ChecksumsFileExists(t *testing.T) {
	assets := []registry.Asset{
		{Name: "plugin-linux", DownloadURL: "https://example.com/plugin-linux"},
		{Name: "checksums.txt", DownloadURL: "https://example.com/checksums.txt"},
		{Name: "plugin-darwin", DownloadURL: "https://example.com/plugin-darwin"},
	}

	url := findChecksumURL(assets)

	assert.Equal(t, "https://example.com/checksums.txt", url)
}

func TestFindChecksumURL_SHA256SUMSFileExists(t *testing.T) {
	assets := []registry.Asset{
		{Name: "plugin-linux", DownloadURL: "https://example.com/plugin-linux"},
		{Name: "SHA256SUMS", DownloadURL: "https://example.com/SHA256SUMS"},
	}

	url := findChecksumURL(assets)

	assert.Equal(t, "https://example.com/SHA256SUMS", url)
}

func TestFindChecksumURL_NoChecksumFile_ReturnsEmpty(t *testing.T) {
	assets := []registry.Asset{
		{Name: "plugin-linux", DownloadURL: "https://example.com/plugin-linux"},
		{Name: "plugin-darwin", DownloadURL: "https://example.com/plugin-darwin"},
	}

	url := findChecksumURL(assets)

	assert.Empty(t, url)
}

func TestFindChecksumURL_EmptyAssetList_ReturnsEmpty(t *testing.T) {
	assets := []registry.Asset{}

	url := findChecksumURL(assets)

	assert.Empty(t, url)
}

func TestExtractChecksumForAsset_ExactMatch(t *testing.T) {
	content := `abc123def456  plugin-linux
def789ghi012  plugin-darwin`

	checksum := registry.ExtractChecksumForAsset(content, "plugin-linux")

	assert.Equal(t, "abc123def456", checksum)
}

func TestExtractChecksumForAsset_NotFound_ReturnsEmpty(t *testing.T) {
	content := `abc123def456  plugin-linux
def789ghi012  plugin-darwin`

	checksum := registry.ExtractChecksumForAsset(content, "plugin-windows")

	assert.Empty(t, checksum)
}

func TestExtractChecksumForAsset_MalformedLine_Skipped(t *testing.T) {
	content := `malformed line without two parts
abc123def456  plugin-linux`

	checksum := registry.ExtractChecksumForAsset(content, "plugin-linux")

	assert.Equal(t, "abc123def456", checksum)
}

func TestExtractPluginName_WithAWFPrefix(t *testing.T) {
	repo := "awf-plugin-github"

	name := extractPluginName(repo)

	assert.Equal(t, "github", name)
}

func TestExtractPluginName_WithoutAWFPrefix(t *testing.T) {
	repo := "custom-plugin-name"

	name := extractPluginName(repo)

	assert.Equal(t, "custom-plugin-name", name)
}

func TestAPIBaseURLDoer_RewritesGitHubURL(t *testing.T) {
	doer := registry.NewGitHubAPIDoer("http://localhost:9999", &http.Client{Timeout: 1 * time.Second})

	req, err := http.NewRequestWithContext(t.Context(), "GET", "https://api.github.com/repos/owner/repo", http.NoBody)
	require.NoError(t, err)

	_, err = doer.Do(req)

	assert.Error(t, err, "expected connection error when calling non-existent server")
}

func TestAPIBaseURLDoer_PassthroughNonGitHubURL(t *testing.T) {
	doer := registry.NewGitHubAPIDoer("http://localhost:9999", &http.Client{Timeout: 1 * time.Second})

	// Use a non-routable address to guarantee connection failure without hitting a real server.
	req, err := http.NewRequestWithContext(t.Context(), "GET", "http://192.0.2.1/some/path", http.NoBody)
	require.NoError(t, err)

	_, err = doer.Do(req)

	assert.Error(t, err, "expected connection error for non-GitHub URL")
}

func TestAPIBaseURLDoer_InvalidAPIBase_ReturnsError(t *testing.T) {
	doer := registry.NewGitHubAPIDoer("://invalid", &http.Client{})

	req, err := http.NewRequestWithContext(t.Context(), "GET", "https://api.github.com/repos/owner/repo", http.NoBody)
	require.NoError(t, err)

	_, err = doer.Do(req)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid GITHUB_API_URL")
}

func TestSelectPluginInstallDestination(t *testing.T) {
	tests := []struct {
		name              string
		global            bool
		configured        bool
		createLocal       bool
		createGlobal      bool
		setEnvironment    bool
		wantSource        repository.Source
		wantPath          func(root string) string
		wantLocalCreated  bool
		wantGlobalCreated bool
	}{
		{
			name:           "explicit global ignores local and environment overrides",
			global:         true,
			configured:     true,
			createLocal:    true,
			createGlobal:   true,
			setEnvironment: true,
			wantSource:     repository.SourceGlobal,
			wantPath:       func(root string) string { return filepath.Join(root, "data", "awf", "plugins") },
		},
		{
			name:         "implicit selection prefers an existing local root",
			createLocal:  true,
			createGlobal: true,
			wantSource:   repository.SourceLocal,
			wantPath:     func(root string) string { return filepath.Join(root, ".awf", "plugins") },
		},
		{
			name:         "implicit selection falls back to an existing global root",
			createGlobal: true,
			wantSource:   repository.SourceGlobal,
			wantPath:     func(root string) string { return filepath.Join(root, "data", "awf", "plugins") },
		},
		{
			name:             "implicit selection returns the local root without creating it",
			wantSource:       repository.SourceLocal,
			wantPath:         func(root string) string { return filepath.Join(root, ".awf", "plugins") },
			wantLocalCreated: false,
		},
		{
			name:       "configured plugins directory remains the implicit override",
			configured: true,
			wantSource: repository.SourceEnv,
			wantPath:   func(root string) string { return filepath.Join(root, "configured-plugins") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("AWF_PLUGINS_PATH", "")

			localPath := filepath.Join(root, ".awf", "plugins")
			globalPath := filepath.Join(root, "data", "awf", "plugins")
			if tt.createLocal {
				require.NoError(t, os.MkdirAll(localPath, 0o750))
			}
			if tt.createGlobal {
				require.NoError(t, os.MkdirAll(globalPath, 0o750))
			}
			if tt.setEnvironment {
				t.Setenv("AWF_PLUGINS_PATH", filepath.Join(root, "environment-plugins"))
			}

			cfg := &Config{}
			if tt.configured {
				cfg.PluginsDir = filepath.Join(root, "configured-plugins")
			}

			got := selectPluginInstallDestination(cfg, tt.global)

			assert.Equal(t, tt.wantSource, got.Source)
			assert.Equal(t, tt.wantPath(root), absoluteTestPath(root, got.Path))
			if !tt.createLocal && !tt.wantLocalCreated {
				assert.NoDirExists(t, localPath)
			}
			if !tt.createGlobal && !tt.wantGlobalCreated {
				assert.NoDirExists(t, globalPath)
			}
		})
	}
}

func BenchmarkSelectPluginInstallDestination(b *testing.B) {
	root := b.TempDir()
	b.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	b.Setenv("AWF_PLUGINS_PATH", filepath.Join(root, "environment-plugins"))
	cfg := &Config{PluginsDir: filepath.Join(root, "configured-plugins")}
	want := repository.SourcedPath{
		Path:   filepath.Join(root, "data", "awf", "plugins"),
		Source: repository.SourceGlobal,
	}

	b.ResetTimer()
	for range b.N {
		got := selectPluginInstallDestination(cfg, true)
		if got != want {
			b.Fatalf("selectPluginInstallDestination() = %#v, want %#v", got, want)
		}
	}
	b.StopTimer()

	if average := b.Elapsed() / time.Duration(b.N); average >= 100*time.Millisecond {
		b.Fatalf("explicit global selection averaged %s; want <100ms", average)
	}
}

func TestRunPluginInstallUsesCommandContext(t *testing.T) {
	t.Run("install command preserves untyped cancellation for the main fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		t.Setenv("GITHUB_API_URL", server.URL)

		root := t.TempDir()
		pluginsDir := filepath.Join(root, "plugins")
		storageDir := filepath.Join(root, "storage")
		cmd := newPluginInstallCommand(&Config{PluginsDir: pluginsDir, StoragePath: storageDir})
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		stdout := new(bytes.Buffer)
		stderr := new(bytes.Buffer)
		cmd.SetOut(stdout)
		cmd.SetErr(stderr)
		cmd.SetArgs([]string{"testorg/awf-plugin-test-plugin"})

		err := cmd.ExecuteContext(ctx)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		_, handledExit := err.(interface{ ExitCode() int })
		assert.False(t, handledExit, "cancellation must reach cmd/awf/main.go's untyped exit-1 fallback")
		assert.NoDirExists(t, filepath.Join(pluginsDir, "test-plugin"))
		assert.NoFileExists(t, filepath.Join(storageDir, "plugins", "plugins.json"))
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("release resolution observes command cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
				w.WriteHeader(http.StatusGatewayTimeout)
			}
		}))
		t.Cleanup(server.Close)
		t.Setenv("GITHUB_API_URL", server.URL)
		assertPluginInstallCancellationRollback(t, ctx, "testorg/awf-plugin-test-plugin", newPluginInstallTestDeps(nil, nil))
	})

	t.Run("download observes command cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		fixture := newPluginInstallTestFixtureWithHandler(t, "test-plugin", nil, func(w http.ResponseWriter, r *http.Request, assetName string) bool {
			if strings.HasSuffix(r.URL.Path, "/"+assetName) {
				cancel()
				select {
				case <-r.Context().Done():
				case <-time.After(200 * time.Millisecond):
					w.WriteHeader(http.StatusGatewayTimeout)
				}
				return true
			}
			return false
		})
		assertPluginInstallCancellationRollback(t, ctx, fixture.source, newPluginInstallTestDeps(nil, nil))
	})

	t.Run("state finalization observes command cancellation and rolls back", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
		assertPluginInstallCancellationRollback(t, ctx, fixture.source, newPluginInstallTestDeps(func(path string) installState {
			return &hookedInstallState{
				installState: infrastructurePlugin.NewJSONPluginStateStore(path),
				afterLoad:    func(error) { cancel() },
			}
		}, nil))
	})
}

func TestRunPluginInstallFinalizesFreshPluginState(t *testing.T) {
	fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	storageDir := filepath.Join(root, "storage")
	statePath := filepath.Join(storageDir, "plugins")
	target := filepath.Join(pluginsDir, fixture.pluginName)
	cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())

	var events []string
	var results []ui.PluginInstallResult
	deps := newPluginInstallTestDeps(func(path string) installState {
		// The target exists only after Commit publishes the staged directory. This
		// proves state construction happens in Commit's locked finalizer, rather
		// than before the transaction begins.
		assert.DirExists(t, target)
		concurrentStore := infrastructurePlugin.NewJSONPluginStateStore(path)
		require.NoError(t, concurrentStore.Load(t.Context()))
		require.NoError(t, concurrentStore.SetEnabled(t.Context(), "unrelated-plugin", false))
		require.NoError(t, concurrentStore.SetSourceData(t.Context(), "unrelated-plugin", map[string]any{
			"repository": "other/unrelated-plugin",
			"version":    "9.9.9",
		}))
		require.NoError(t, concurrentStore.Save(t.Context()))

		return &hookedInstallState{
			installState: infrastructurePlugin.NewJSONPluginStateStore(path),
			afterLoad: func(error) {
				assert.DirExists(t, target)
				events = append(events, "load")
			},
			afterSave: func(error) error {
				assert.DirExists(t, target)
				events = append(events, "save")
				return nil
			},
		}
	}, func(result ui.PluginInstallResult) error {
		events = append(events, "write")
		results = append(results, result)
		return nil
	})

	err := runPluginInstallWithDeps(
		cmd,
		&Config{PluginsDir: pluginsDir, StoragePath: storageDir},
		fixture.source,
		installOptions{},
		deps,
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"load", "save", "write"}, events)
	require.Len(t, results, 1)
	assert.Equal(t, ui.PluginInstallResult{
		Plugin:      fixture.pluginName,
		Version:     fixture.version,
		Scope:       repository.SourceEnv,
		Destination: filepath.Join(pluginsDir, fixture.pluginName),
		Enabled:     true,
	}, results[0])
	assert.Empty(t, stdout.String())
	assert.Empty(t, stderr.String())

	stored := infrastructurePlugin.NewJSONPluginStateStore(statePath)
	require.NoError(t, stored.Load(t.Context()))
	assert.False(t, stored.IsEnabled("unrelated-plugin"))
	assert.Equal(t, "other/unrelated-plugin", stored.GetSourceData("unrelated-plugin")["repository"])

	source, sourceErr := infrastructurePlugin.PluginSourceFromSourceData(stored.GetSourceData(fixture.pluginName))
	require.NoError(t, sourceErr)
	assert.Equal(t, "testorg/awf-plugin-test-plugin", source.Repository)
	assert.Equal(t, fixture.version, source.Version)
	checksum, _, exists := stored.GetChecksum(fixture.pluginName)
	assert.True(t, exists)
	assert.Equal(t, fixture.binaryChecksum, checksum)
}

func TestRunPluginInstallSerializesSharedStateAcrossProcesses(t *testing.T) {
	if identity := os.Getenv("AWF_PLUGIN_STATE_CHILD_IDENTITY"); identity != "" {
		runPluginInstallStateChild(t, identity)
		return
	}

	const version = "v1.2.3"
	type artifact struct {
		archive      []byte
		assetName    string
		checksumLine string
	}
	artifacts := make(map[string]artifact, 2)
	for _, identity := range []string{"first", "second"} {
		binary := []byte("#!/bin/sh\necho " + identity + "\n")
		archive := makePluginInstallTestArchive(t, identity, binary)
		assetName := pluginInstallPlatformAssetName(identity, strings.TrimPrefix(version, "v"))
		archiveHash := sha256.Sum256(archive)
		artifacts[identity] = artifact{
			archive:      archive,
			assetName:    assetName,
			checksumLine: fmt.Sprintf("%s  %s", hex.EncodeToString(archiveHash[:]), assetName),
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity := ""
		for candidate := range artifacts {
			if strings.Contains(r.URL.Path, candidate) {
				identity = candidate
				break
			}
		}
		if identity == "" {
			http.NotFound(w, r)
			return
		}

		fixture := artifacts[identity]
		switch {
		case strings.Contains(r.URL.Path, "/releases"):
			serverURL := "http://" + r.Host
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode([]map[string]any{{
				"tag_name": version,
				"assets": []map[string]any{
					{"name": fixture.assetName, "browser_download_url": serverURL + "/downloads/" + identity + "/" + fixture.assetName},
					{"name": "checksums.txt", "browser_download_url": serverURL + "/downloads/" + identity + "/checksums.txt"},
				},
			}}); err != nil {
				t.Errorf("encode release fixture: %v", err)
			}
		case strings.HasSuffix(r.URL.Path, "/"+fixture.assetName):
			_, _ = w.Write(fixture.archive)
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(fixture.checksumLine))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	storageDir := filepath.Join(root, "storage")
	gateDir := filepath.Join(root, "gates")
	require.NoError(t, os.Mkdir(gateDir, 0o700))

	stateDir := filepath.Join(storageDir, "plugins")
	seedPluginInstallState(t, stateDir, "unrelated", false)
	aliasStorage := filepath.Join(root, "alias-storage")
	aliasDir := filepath.Join(aliasStorage, "plugins")
	require.NoError(t, os.MkdirAll(aliasDir, 0o700))
	aliasFile := filepath.Join(aliasDir, "plugins.json")
	require.NoError(t, os.Symlink(filepath.Join(stateDir, "plugins.json"), aliasFile))

	firstRelease := filepath.Join(gateDir, "first.release")
	firstCmd, firstOutput := startPluginInstallStateChild(t, map[string]string{
		"AWF_PLUGIN_STATE_CHILD_IDENTITY": "first",
		"AWF_PLUGIN_STATE_CHILD_API":      server.URL,
		"AWF_PLUGIN_STATE_CHILD_PLUGINS":  pluginsDir,
		"AWF_PLUGIN_STATE_CHILD_STORAGE":  storageDir,
		"AWF_PLUGIN_STATE_CHILD_GATES":    gateDir,
		"AWF_PLUGIN_STATE_CHILD_RELEASE":  firstRelease,
	})
	require.NoError(t, firstCmd.Start())
	waitForPluginInstallStateFile(t, filepath.Join(gateDir, "first.entered"), 10*time.Second)

	secondRelease := filepath.Join(gateDir, "second.release")
	secondCmd, secondOutput := startPluginInstallStateChild(t, map[string]string{
		"AWF_PLUGIN_STATE_CHILD_IDENTITY": "second",
		"AWF_PLUGIN_STATE_CHILD_API":      server.URL,
		"AWF_PLUGIN_STATE_CHILD_PLUGINS":  pluginsDir,
		"AWF_PLUGIN_STATE_CHILD_STORAGE":  aliasStorage,
		"AWF_PLUGIN_STATE_CHILD_GATES":    gateDir,
		"AWF_PLUGIN_STATE_CHILD_RELEASE":  secondRelease,
	})
	require.NoError(t, secondCmd.Start())

	// The second target publishes independently while the first finalizer holds
	// the shared state lock. Only the state transaction should have to wait.
	waitForPluginInstallStateFile(t, filepath.Join(pluginsDir, "second", "plugin.yaml"), 10*time.Second)
	secondEntered := filepath.Join(gateDir, "second.entered")
	time.Sleep(500 * time.Millisecond)
	_, secondStatErr := os.Stat(secondEntered)
	overlappedStateTransactions := secondStatErr == nil

	require.NoError(t, os.WriteFile(firstRelease, []byte("release"), 0o600))
	require.NoError(t, firstCmd.Wait(), firstOutput.String())
	if !overlappedStateTransactions {
		waitForPluginInstallStateFile(t, secondEntered, 10*time.Second)
	}
	require.NoError(t, os.WriteFile(secondRelease, []byte("release"), 0o600))
	require.NoError(t, secondCmd.Wait(), secondOutput.String())

	assert.False(t, overlappedStateTransactions, "different plugin targets must serialize their shared state transaction")
	stored := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(storageDir, "plugins"))
	require.NoError(t, stored.Load(t.Context()))
	assert.False(t, stored.IsEnabled("unrelated"))
	_, linkErr := os.Readlink(aliasFile)
	require.NoError(t, linkErr)
	for _, identity := range []string{"first", "second"} {
		assert.Equal(t, "testorg/awf-plugin-"+identity, stored.GetSourceData(identity)["repository"])
		checksum, _, exists := stored.GetChecksum(identity)
		assert.True(t, exists)
		assert.NotEmpty(t, checksum)
	}
}

func TestRunPluginInstallReturnsStateSaveFailureWithoutSuccessOutput(t *testing.T) {
	t.Run("state save failure rolls back target and state", func(t *testing.T) {
		fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
		root := t.TempDir()
		pluginsDir := filepath.Join(root, "plugins")
		storageDir := filepath.Join(root, "storage")
		statePath := filepath.Join(storageDir, "plugins")
		seedPluginInstallState(t, statePath, "unrelated-plugin", false)
		before, readErr := os.ReadFile(filepath.Join(statePath, "plugins.json"))
		require.NoError(t, readErr)

		saveErr := errors.New("state save sentinel")
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
		var results []ui.PluginInstallResult
		deps := newPluginInstallTestDeps(func(path string) installState {
			return &hookedInstallState{
				installState: infrastructurePlugin.NewJSONPluginStateStore(path),
				saveErr:      saveErr,
			}
		}, func(result ui.PluginInstallResult) error {
			results = append(results, result)
			return nil
		})

		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: pluginsDir, StoragePath: storageDir},
			fixture.source,
			installOptions{},
			deps,
		)

		requirePluginInstallStructuredError(
			t,
			err,
			domainerrors.ErrorCodeSystemIOWriteFailed,
			4,
		)
		assert.ErrorIs(t, err, saveErr)
		assert.NoDirExists(t, filepath.Join(pluginsDir, fixture.pluginName))
		after, afterErr := os.ReadFile(filepath.Join(statePath, "plugins.json"))
		require.NoError(t, afterErr)
		assert.Equal(t, before, after)
		assert.Empty(t, results)
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("committed cleanup error is projected without replaying durable state", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "plugins", "test-plugin")
		statePath := filepath.Join(root, "storage", "plugins")
		require.NoError(t, os.MkdirAll(target, 0o750))
		seedPluginInstallState(t, statePath, "test-plugin", true)
		before, readErr := os.ReadFile(filepath.Join(statePath, "plugins.json"))
		require.NoError(t, readErr)

		cleanupCause := errors.New("committed-cleanup-sentinel")
		err := projectPluginInstallError(errors.Join(
			&infrastructurePlugin.CommittedCleanupError{},
			cleanupCause,
		))

		structured := requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOWriteFailed, 4)
		assert.Equal(t, "plugin installed; post-install cleanup requires attention", structured.Message)
		assert.ErrorIs(t, err, cleanupCause)
		var cleanupErr *infrastructurePlugin.CommittedCleanupError
		assert.ErrorAs(t, err, &cleanupErr)
		assert.DirExists(t, target)
		after, afterErr := os.ReadFile(filepath.Join(statePath, "plugins.json"))
		require.NoError(t, afterErr)
		assert.Equal(t, before, after)
		assertPluginInstallDiagnosticsOmit(t, err, new(bytes.Buffer), new(bytes.Buffer), []string{"committed-cleanup-sentinel"})
	})

	t.Run("committed cleanup failure preserves target and state without success output", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission-based committed cleanup failure requires a non-root test process")
		}

		fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
		root := t.TempDir()
		pluginsDir := filepath.Join(root, "plugins")
		storageDir := filepath.Join(root, "storage")
		target := filepath.Join(pluginsDir, fixture.pluginName)
		workspace := pluginInstallTransactionWorkspace(t, target)
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
		var results []ui.PluginInstallResult
		deps := newPluginInstallTestDeps(func(path string) installState {
			return &hookedInstallState{
				installState: infrastructurePlugin.NewJSONPluginStateStore(path),
				afterSave: func(saveErr error) error {
					if saveErr != nil {
						return saveErr
					}
					if chmodErr := os.Chmod(workspace, 0o500); chmodErr != nil {
						return chmodErr
					}
					t.Cleanup(func() { _ = os.Chmod(workspace, 0o700) })
					return nil
				},
			}
		}, func(result ui.PluginInstallResult) error {
			results = append(results, result)
			return nil
		})

		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: pluginsDir, StoragePath: storageDir},
			fixture.source,
			installOptions{},
			deps,
		)

		structured := requirePluginInstallStructuredError(
			t,
			err,
			domainerrors.ErrorCodeSystemIOWriteFailed,
			4,
		)
		assert.Equal(t, "plugin installed; post-install cleanup requires attention", structured.Message)
		var cleanupErr *infrastructurePlugin.CommittedCleanupError
		assert.ErrorAs(t, err, &cleanupErr)
		assert.ErrorIs(t, err, os.ErrPermission)
		assert.DirExists(t, target)
		stored := infrastructurePlugin.NewJSONPluginStateStore(filepath.Join(storageDir, "plugins"))
		require.NoError(t, stored.Load(t.Context()))
		assert.NotNil(t, stored.GetSourceData(fixture.pluginName))
		assert.Empty(t, results)
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
	})
}

func TestRunPluginInstallReportsEffectiveEnabledState(t *testing.T) {
	tests := []struct {
		name        string
		seed        bool
		seedEnabled bool
		wantEnabled bool
	}{
		{
			name:        "existing disabled plugin remains disabled",
			seed:        true,
			seedEnabled: false,
			wantEnabled: false,
		},
		{
			name:        "unknown plugin uses the enabled default",
			wantEnabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
			root := t.TempDir()
			pluginsDir := filepath.Join(root, "plugins")
			storageDir := filepath.Join(root, "storage")
			if tt.seed {
				seedPluginInstallState(t, filepath.Join(storageDir, "plugins"), fixture.pluginName, tt.seedEnabled)
			}

			cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
			var results []ui.PluginInstallResult
			err := runPluginInstallWithDeps(
				cmd,
				&Config{PluginsDir: pluginsDir, StoragePath: storageDir},
				fixture.source,
				installOptions{},
				newPluginInstallTestDeps(nil, func(result ui.PluginInstallResult) error {
					results = append(results, result)
					return nil
				}),
			)

			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, ui.PluginInstallResult{
				Plugin:      fixture.pluginName,
				Version:     fixture.version,
				Scope:       repository.SourceEnv,
				Destination: filepath.Join(pluginsDir, fixture.pluginName),
				Enabled:     tt.wantEnabled,
			}, results[0])
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())
		})
	}
}

func TestPluginInstallErrorsDoNotExposeConfidentialData(t *testing.T) {
	t.Run("selected scope collision is typed before release work", func(t *testing.T) {
		root := t.TempDir()
		pluginsDir := filepath.Join(root, "plugins")
		target := filepath.Join(pluginsDir, "test-plugin")
		require.NoError(t, os.MkdirAll(target, 0o750))

		var releaseHits int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			releaseHits++
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(server.Close)
		t.Setenv("GITHUB_API_URL", server.URL)
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())

		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: pluginsDir, StoragePath: filepath.Join(root, "storage")},
			"testorg/awf-plugin-test-plugin",
			installOptions{},
			newPluginInstallTestDeps(nil, nil),
		)

		structured := requirePluginInstallStructuredError(
			t,
			err,
			domainerrors.ErrorCodeUserInputValidationFailed,
			1,
		)
		assert.Equal(t, `plugin "test-plugin" is already installed; use --force to reinstall`, structured.Message)
		assert.Zero(t, releaseHits)
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("global root errors are typed and never fall back locally", func(t *testing.T) {
		tests := []struct {
			name     string
			prepare  func(t *testing.T, dataHome string)
			wantCode domainerrors.ErrorCode
		}{
			{
				name: "permission denied",
				prepare: func(t *testing.T, dataHome string) {
					if os.Geteuid() == 0 {
						t.Skip("permission classification requires a non-root test process")
					}
					awfDir := filepath.Join(dataHome, "awf")
					require.NoError(t, os.MkdirAll(awfDir, 0o750))
					require.NoError(t, os.Chmod(awfDir, 0o500))
					t.Cleanup(func() { _ = os.Chmod(awfDir, 0o700) })
				},
				wantCode: domainerrors.ErrorCodeSystemIOPermissionDenied,
			},
			{
				name: "other write failure",
				prepare: func(t *testing.T, dataHome string) {
					awfDir := filepath.Join(dataHome, "awf")
					require.NoError(t, os.MkdirAll(awfDir, 0o750))
					require.NoError(t, os.WriteFile(filepath.Join(awfDir, "plugins"), []byte("not a directory"), 0o600))
				},
				wantCode: domainerrors.ErrorCodeSystemIOWriteFailed,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root := t.TempDir()
				t.Chdir(root)
				dataHome := filepath.Join(root, "data")
				t.Setenv("XDG_DATA_HOME", dataHome)
				t.Setenv("AWF_PLUGINS_PATH", filepath.Join(root, "environment-plugins"))
				tt.prepare(t, dataHome)
				cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())

				err := runPluginInstallWithDeps(
					cmd,
					&Config{PluginsDir: filepath.Join(root, "configured-plugins"), StoragePath: filepath.Join(root, "storage")},
					"testorg/awf-plugin-test-plugin",
					installOptions{global: true},
					newPluginInstallTestDeps(nil, nil),
				)

				requirePluginInstallStructuredError(t, err, tt.wantCode, 4)
				assert.NoDirExists(t, filepath.Join(root, ".awf", "plugins"))
				assert.NoDirExists(t, filepath.Join(root, "configured-plugins"))
				assert.NoDirExists(t, filepath.Join(root, "environment-plugins"))
				assert.Empty(t, stdout.String())
				assert.Empty(t, stderr.String())
			})
		}
	})

	t.Run("URL userinfo and query are redacted", func(t *testing.T) {
		//nolint:gosec // Controlled test canaries intentionally resemble URL credentials.
		const (
			userCanary  = "url-user-canary"
			passCanary  = "credential-canary"
			queryCanary = "query-canary"
		)

		assetName := pluginInstallPlatformAssetName("test-plugin", "1.2.3")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/releases") {
				releases := []map[string]any{{
					"tag_name": "v1.2.3",
					"assets": []map[string]any{
						{"name": assetName, "browser_download_url": "http://127.0.0.1:1/plugin.tar.gz"},
						{
							"name": "checksums.txt",
							"browser_download_url": fmt.Sprintf(
								"http://%s:%s@127.0.0.1:1/checksums.txt?token=%s",
								userCanary,
								passCanary,
								queryCanary,
							),
						},
					},
				}}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(releases)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(server.Close)
		t.Setenv("GITHUB_API_URL", server.URL)

		root := t.TempDir()
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: filepath.Join(root, "plugins"), StoragePath: filepath.Join(root, "storage")},
			"testorg/awf-plugin-test-plugin",
			installOptions{},
			newPluginInstallTestDeps(nil, nil),
		)

		assertPluginInstallDiagnosticsOmit(t, err, stdout, stderr, []string{userCanary, passCanary, queryCanary})
	})

	t.Run("state read cause and transaction path canaries are redacted", func(t *testing.T) {
		const (
			stateCanary   = "state-error-canary"
			stagingCanary = "staging-name-canary"
			backupCanary  = "backup-name-canary"
		)

		fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
		root := t.TempDir()
		pluginsDir := filepath.Join(root, stagingCanary, backupCanary)
		stateErr := errors.New(stateCanary)
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: pluginsDir, StoragePath: filepath.Join(root, "storage")},
			fixture.source,
			installOptions{},
			newPluginInstallTestDeps(func(path string) installState {
				return &hookedInstallState{
					installState: infrastructurePlugin.NewJSONPluginStateStore(path),
					loadErr:      stateErr,
				}
			}, nil),
		)

		requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOReadFailed, 4)
		assert.ErrorIs(t, err, stateErr)
		assertPluginInstallDiagnosticsOmit(t, err, stdout, stderr, []string{stateCanary, stagingCanary, backupCanary})
	})

	t.Run("source and checksum state causes are redacted and roll back", func(t *testing.T) {
		const (
			sourceCanary   = "source-data-canary"
			checksumCanary = "checksum-canary"
		)

		for _, tt := range []struct {
			name     string
			canary   string
			newState func(string, error) installState
		}{
			{
				name:   "source data",
				canary: sourceCanary,
				newState: func(path string, stateErr error) installState {
					return &hookedInstallState{installState: infrastructurePlugin.NewJSONPluginStateStore(path), setSourceDataErr: stateErr}
				},
			},
			{
				name:   "checksum",
				canary: checksumCanary,
				newState: func(path string, stateErr error) installState {
					return &hookedInstallState{installState: infrastructurePlugin.NewJSONPluginStateStore(path), setChecksumErr: stateErr}
				},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				fixture := newPluginInstallTestFixture(t, "test-plugin", nil)
				root := t.TempDir()
				stateErr := errors.New(tt.canary)
				cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
				resultCalls := 0
				err := runPluginInstallWithDeps(
					cmd,
					&Config{PluginsDir: filepath.Join(root, "plugins"), StoragePath: filepath.Join(root, "storage")},
					fixture.source,
					installOptions{},
					newPluginInstallTestDeps(func(path string) installState { return tt.newState(path, stateErr) }, func(ui.PluginInstallResult) error {
						resultCalls++
						return errors.New("unexpected plugin installation result after state failure")
					}),
				)

				requirePluginInstallStructuredError(t, err, domainerrors.ErrorCodeSystemIOWriteFailed, 4)
				assert.ErrorIs(t, err, stateErr)
				assert.NoDirExists(t, filepath.Join(root, "plugins", fixture.pluginName))
				assert.NoFileExists(t, filepath.Join(root, "storage", "plugins", "plugins.json"))
				assert.Zero(t, resultCalls)
				assertPluginInstallDiagnosticsOmit(t, err, stdout, stderr, []string{sourceCanary, checksumCanary})
			})
		}
	})

	t.Run("archive content is redacted", func(t *testing.T) {
		const archiveCanary = "archive-content-canary"
		fixture := newPluginInstallTestFixture(t, "test-plugin", []byte(archiveCanary))
		root := t.TempDir()
		cmd, stdout, stderr := newPluginInstallTestCommand(t.Context())
		err := runPluginInstallWithDeps(
			cmd,
			&Config{PluginsDir: filepath.Join(root, "plugins"), StoragePath: filepath.Join(root, "storage")},
			fixture.source,
			installOptions{},
			newPluginInstallTestDeps(nil, nil),
		)

		assertPluginInstallDiagnosticsOmit(t, err, stdout, stderr, []string{archiveCanary})
	})
}

type pluginInstallTestFixture struct {
	source         string
	pluginName     string
	version        string
	binaryChecksum string
}

type hookedInstallState struct {
	installState
	loadErr          error
	setSourceDataErr error
	setChecksumErr   error
	saveErr          error
	afterLoad        func(error)
	afterSave        func(error) error
}

type blockingPluginInstallState struct {
	installState
	identity    string
	gateDir     string
	releasePath string
}

func (s *blockingPluginInstallState) LoadForRuntime(ctx context.Context) error {
	if err := s.installState.LoadForRuntime(ctx); err != nil {
		return err
	}
	enteredPath := filepath.Join(s.gateDir, s.identity+".entered")
	if err := os.WriteFile(enteredPath, []byte(s.identity), 0o600); err != nil { //nolint:gosec // parent test supplies a test-owned gate path
		return err
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(s.releasePath); err == nil { //nolint:gosec // parent test supplies a test-owned release path
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *hookedInstallState) LoadForRuntime(ctx context.Context) error {
	err := s.loadErr
	if err == nil {
		err = s.installState.LoadForRuntime(ctx)
	}
	if s.afterLoad != nil {
		s.afterLoad(err)
	}
	return err
}

func (s *hookedInstallState) SetSourceData(ctx context.Context, name string, sourceData map[string]any) error {
	if s.setSourceDataErr != nil {
		return s.setSourceDataErr
	}
	return s.installState.SetSourceData(ctx, name, sourceData)
}

func (s *hookedInstallState) SetInstallationChecksum(name, binaryPath, checksum string) error {
	if s.setChecksumErr != nil {
		return s.setChecksumErr
	}
	return s.installState.SetInstallationChecksum(name, binaryPath, checksum)
}

func (s *hookedInstallState) Save(ctx context.Context) error {
	err := s.saveErr
	if err == nil {
		err = s.installState.Save(ctx)
	}
	if s.afterSave != nil {
		if hookErr := s.afterSave(err); hookErr != nil {
			return hookErr
		}
	}
	return err
}

func newPluginInstallTestFixture(t *testing.T, pluginName string, archiveOverride []byte) pluginInstallTestFixture {
	return newPluginInstallTestFixtureWithHandler(t, pluginName, archiveOverride, nil)
}

func newPluginInstallTestFixtureWithHandler(
	t *testing.T,
	pluginName string,
	archiveOverride []byte,
	handle func(http.ResponseWriter, *http.Request, string) bool,
) pluginInstallTestFixture {
	t.Helper()

	const version = "v1.2.3"
	binary := []byte("#!/bin/sh\necho test-plugin\n")
	archive := archiveOverride
	if archive == nil {
		archive = makePluginInstallTestArchive(t, pluginName, binary)
	}
	assetName := pluginInstallPlatformAssetName(pluginName, strings.TrimPrefix(version, "v"))
	archiveHash := sha256.Sum256(archive)
	checksumLine := fmt.Sprintf("%s  %s", hex.EncodeToString(archiveHash[:]), assetName)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handle != nil && handle(w, r, assetName) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/releases"):
			releases := []map[string]any{{
				"tag_name": version,
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": server.URL + "/downloads/" + assetName},
					{"name": "checksums.txt", "browser_download_url": server.URL + "/downloads/checksums.txt"},
				},
			}}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		case strings.HasSuffix(r.URL.Path, "/"+assetName):
			_, _ = w.Write(archive)
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(checksumLine))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("GITHUB_API_URL", server.URL)

	binaryHash := sha256.Sum256(binary)
	return pluginInstallTestFixture{
		source:         "testorg/awf-plugin-" + pluginName,
		pluginName:     pluginName,
		version:        version,
		binaryChecksum: hex.EncodeToString(binaryHash[:]),
	}
}

func assertPluginInstallCancellationRollback(
	t *testing.T,
	ctx context.Context,
	source string,
	deps pluginInstallDeps,
) {
	t.Helper()

	root := t.TempDir()
	pluginsDir := filepath.Join(root, "plugins")
	storageDir := filepath.Join(root, "storage")
	cmd, stdout, stderr := newPluginInstallTestCommand(ctx)
	resultCalls := 0
	deps.writeResult = func(ui.PluginInstallResult) error {
		resultCalls++
		return errors.New("unexpected plugin installation result after cancellation")
	}

	err := runPluginInstallWithDeps(
		cmd,
		&Config{PluginsDir: pluginsDir, StoragePath: storageDir},
		source,
		installOptions{},
		deps,
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NoDirExists(t, filepath.Join(pluginsDir, "test-plugin"))
	assert.NoFileExists(t, filepath.Join(storageDir, "plugins", "plugins.json"))
	assert.Zero(t, resultCalls)
	assert.Empty(t, stdout.String())
	assert.Empty(t, stderr.String())
}

func makePluginInstallTestArchive(t *testing.T, pluginName string, binary []byte) []byte {
	t.Helper()

	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	writeEntry := func(name string, mode int64, contents []byte) {
		t.Helper()
		require.NoError(t, tarWriter.WriteHeader(&tar.Header{
			Name: name,
			Mode: mode,
			Size: int64(len(contents)),
		}))
		_, err := tarWriter.Write(contents)
		require.NoError(t, err)
	}

	writeEntry("awf-plugin-"+pluginName, 0o755, binary)
	writeEntry("plugin.yaml", 0o644, []byte(fmt.Sprintf(
		"api_version: v1\nname: %s\nversion: 1.2.3\ndescription: test plugin\ncapabilities: []\n",
		pluginName,
	)))
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return archive.Bytes()
}

func pluginInstallPlatformAssetName(pluginName, version string) string {
	return fmt.Sprintf("awf-plugin-%s_%s_%s_%s.tar.gz", pluginName, version, runtime.GOOS, runtime.GOARCH)
}

func newPluginInstallTestDeps(
	newState func(string) installState,
	writeResult func(ui.PluginInstallResult) error,
) pluginInstallDeps {
	if newState == nil {
		newState = func(path string) installState {
			return infrastructurePlugin.NewJSONPluginStateStore(path)
		}
	}
	if writeResult == nil {
		// Error-path tests intentionally omit a result observer. Make an
		// accidental success render fail the test instead of silently accepting
		// it, while success-path tests provide an explicit DTO recorder.
		writeResult = func(ui.PluginInstallResult) error {
			return errors.New("unexpected plugin installation result on failure path")
		}
	}
	return pluginInstallDeps{
		newInstaller: func(doer httpx.HTTPDoer) *infrastructurePlugin.PluginInstaller {
			return infrastructurePlugin.NewPluginInstaller(doer)
		},
		newState:    newState,
		writeResult: writeResult,
	}
}

func runPluginInstallStateChild(t *testing.T, identity string) {
	t.Helper()
	t.Setenv("GITHUB_API_URL", os.Getenv("AWF_PLUGIN_STATE_CHILD_API"))
	cmd, _, _ := newPluginInstallTestCommand(t.Context())
	err := runPluginInstallWithDeps(
		cmd,
		&Config{
			PluginsDir:  os.Getenv("AWF_PLUGIN_STATE_CHILD_PLUGINS"),
			StoragePath: os.Getenv("AWF_PLUGIN_STATE_CHILD_STORAGE"),
		},
		"testorg/awf-plugin-"+identity,
		installOptions{},
		newPluginInstallTestDeps(func(path string) installState {
			return &blockingPluginInstallState{
				installState: infrastructurePlugin.NewJSONPluginStateStore(path),
				identity:     identity,
				gateDir:      os.Getenv("AWF_PLUGIN_STATE_CHILD_GATES"),
				releasePath:  os.Getenv("AWF_PLUGIN_STATE_CHILD_RELEASE"),
			}
		}, func(ui.PluginInstallResult) error {
			return nil
		}),
	)
	require.NoError(t, err)
}

func startPluginInstallStateChild(t *testing.T, environment map[string]string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	command := exec.CommandContext( //nolint:gosec // executes the current test binary with controlled arguments
		t.Context(),
		os.Args[0],
		"-test.run=^TestRunPluginInstallSerializesSharedStateAcrossProcesses$",
		"-test.count=1",
		"-test.v",
	)
	command.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	for key, value := range environment {
		command.Env = append(command.Env, key+"="+value)
	}
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	return command, &output
}

func waitForPluginInstallStateFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, timeout, 10*time.Millisecond, "waiting for %s", path)
}

func newPluginInstallTestCommand(ctx context.Context) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd, stdout, stderr
}

func seedPluginInstallState(t *testing.T, statePath, pluginName string, enabled bool) {
	t.Helper()

	store := infrastructurePlugin.NewJSONPluginStateStore(statePath)
	require.NoError(t, store.Load(t.Context()))
	require.NoError(t, store.SetEnabled(t.Context(), pluginName, enabled))
	require.NoError(t, store.Save(t.Context()))
}

func pluginInstallTransactionWorkspace(t *testing.T, target string) string {
	t.Helper()

	absoluteTarget, err := filepath.Abs(filepath.Clean(target))
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(absoluteTarget))
	return filepath.Join(filepath.Dir(absoluteTarget), ".awf-plugin-transaction-"+hex.EncodeToString(digest[:]))
}

func requirePluginInstallStructuredError(
	t *testing.T,
	err error,
	wantCode domainerrors.ErrorCode,
	wantExit int,
) *domainerrors.StructuredError {
	t.Helper()

	require.Error(t, err)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, wantCode, structured.Code)
	assert.Equal(t, wantExit, structured.ExitCode())
	return structured
}

func assertPluginInstallDiagnosticsOmit(
	t *testing.T,
	err error,
	stdout, stderr *bytes.Buffer,
	canaries []string,
) {
	t.Helper()

	require.Error(t, err)
	diagnostics := stdout.String() + stderr.String() + err.Error() + fmt.Sprintf("%+v", err)
	for _, canary := range canaries {
		assert.NotContains(t, diagnostics, canary)
	}
}

func absoluteTestPath(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}
