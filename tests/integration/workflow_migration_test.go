//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationCLIResult struct {
	stdout string
	stderr string
	err    error
}

type migrationPreviewJSON struct {
	Source         string   `json:"source"`
	Target         string   `json:"target"`
	MigrationPath  []string `json:"migration_path"`
	SourceRevision string   `json:"source_revision"`
	Draft          string   `json:"draft"`
	Diff           string   `json:"diff"`
	Diagnostics    []struct {
		Path         string `json:"path"`
		Severity     string `json:"severity"`
		Code         string `json:"code"`
		Message      string `json:"message"`
		ManualAction string `json:"manual_action"`
	} `json:"diagnostics"`
}

func TestHistoricalWorkflowMigratesAndReopensWithoutBehaviorLoss(t *testing.T) {
	root := prepareMigrationEnvironment(t)
	path := copyMigrationFixture(t, root, "historical-defaults.yaml")
	source := strings.Replace(
		string(readMigrationFile(t, path)),
		"    initial_prompt: 'historical prompt sentinel'\n",
		"    initial_prompt: |-\n      historical prompt sentinel\n      {{workflow.Name}}\n",
		1,
	)
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))

	previewSnapshot := snapshotMigrationNonMutation(t, root, path)
	previewResult := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
	require.NoError(t, previewResult.err, "stderr=%s", previewResult.stderr)
	assertMigrationNonMutation(t, previewSnapshot)
	assert.Empty(t, previewResult.stderr)
	preview := decodeMigrationPreview(t, previewResult.stdout)
	assert.Equal(t, "1.0.0", preview.Source)
	assert.Equal(t, "1.2.0", preview.Target)
	assert.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, preview.MigrationPath)
	assert.Contains(t, preview.Draft, "timeout: 300")
	assert.Contains(t, preview.Draft, "prompt: |-\n      historical prompt sentinel\n      {{workflow.Name}}")
	assert.Contains(t, preview.Draft, "# presentation sentinel")
	assert.Contains(t, preview.Draft, "plugins:")
	assert.Contains(t, preview.Draft, "custom_option: keep-this-node")
	assert.NotEmpty(t, preview.Diff)

	draftPath := filepath.Join(root, "rendered-draft.yaml")
	require.NoError(t, os.WriteFile(draftPath, []byte(preview.Draft), 0o600))
	draftSnapshot := snapshotMigrationNonMutation(t, root, draftPath)
	draftValidation := executeMigrationRoot(t, context.Background(), root, "migrate", draftPath, "--to", "1.2.0")
	require.NoError(t, draftValidation.err, "stderr=%s", draftValidation.stderr)
	assertMigrationNonMutation(t, draftSnapshot)

	saved := executeMigrationRoot(
		t, context.Background(), root, "migrate", path, "--to", "1.2.0", "--write", "--source-revision", preview.SourceRevision,
	)
	require.NoError(t, saved.err, "stderr=%s", saved.stderr)
	persisted, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, preview.Draft, string(persisted))

	reopenedSnapshot := snapshotMigrationNonMutation(t, root, path)
	reopened := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
	require.NoError(t, reopened.err, "stderr=%s", reopened.stderr)
	assertMigrationNonMutation(t, reopenedSnapshot)
	targetOnlyPath := filepath.Join(root, "target-with-requires.yaml")
	targetOnly := strings.Replace(preview.Draft, "states:\n", "requires:\n  plugins: {}\nstates:\n", 1)
	require.NoError(t, os.WriteFile(targetOnlyPath, []byte(targetOnly), 0o600))
	targetSnapshot := snapshotMigrationNonMutation(t, root, targetOnlyPath)
	targetValidation := executeMigrationRoot(t, context.Background(), root, "migrate", targetOnlyPath, "--to", "1.2.0")
	require.NoError(t, targetValidation.err, "stderr=%s", targetValidation.stderr)
	assertMigrationNonMutation(t, targetSnapshot)

	repeatedSnapshot := snapshotMigrationNonMutation(t, root, path)
	repeatedResult := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
	require.NoError(t, repeatedResult.err, "stderr=%s", repeatedResult.stderr)
	assertMigrationNonMutation(t, repeatedSnapshot)
	repeated := decodeMigrationPreview(t, repeatedResult.stdout)
	assert.Empty(t, repeated.Diff)
}

func TestHistoricalWorkflowReportsAmbiguousAndUnsupportedSchemas(t *testing.T) {
	root := prepareMigrationEnvironment(t)

	t.Run("unique historical inference", func(t *testing.T) {
		path := copyMigrationFixture(t, root, "presentation-preservation.yaml")
		result := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
		require.NoError(t, result.err, "stderr=%s", result.stderr)
		assert.Equal(t, "1.0.0", decodeMigrationPreview(t, result.stdout).Source)
	})

	for _, tc := range []struct {
		name           string
		fixture        string
		mutate         func(string) string
		code           domainerrors.ErrorCode
		diagnosticPath string
		contains       []string
	}{
		{
			name: "ambiguous inference lists every candidate", fixture: "ambiguous-schema.yaml", code: domainerrors.ErrorCodeUserSchemaAmbiguousVersion,
			contains: []string{"1.0.0", "1.1.0", "1.2.0"},
		},
		{
			name: "empty schema reports both fields", diagnosticPath: "schema.id",
			fixture: "future-schema.yaml", code: domainerrors.ErrorCodeUserSchemaInvalidReference,
			mutate:   func(source string) string { return "schema: {}\n" + source[strings.Index(source, "name:"):] },
			contains: []string{"schema.id: schema ID is empty", "schema.version: schema version is empty"},
		},
		{
			name: "missing ID", diagnosticPath: "schema.id",
			fixture: "future-schema.yaml", code: domainerrors.ErrorCodeUserSchemaInvalidReference,
			mutate:   func(source string) string { return strings.Replace(source, "  id: awf.workflow\n", "", 1) },
			contains: []string{"schema.id: schema ID is empty"},
		},
		{
			name: "empty ID", diagnosticPath: "schema.id",
			fixture: "future-schema.yaml", code: domainerrors.ErrorCodeUserSchemaInvalidReference,
			mutate:   func(source string) string { return strings.Replace(source, "id: awf.workflow", "id: ''", 1) },
			contains: []string{"schema.id: schema ID is empty"},
		},
		{
			name: "malformed schema reference is path specific", diagnosticPath: "schema.version",
			fixture: "future-schema.yaml", code: domainerrors.ErrorCodeUserSchemaInvalidReference,
			mutate:   func(source string) string { return strings.Replace(source, "version: 9.0.0", "version: latest", 1) },
			contains: []string{"schema.version", "schema version is not valid semantic version syntax"},
		},
		{
			name: "future schema does not fall back", fixture: "future-schema.yaml", code: domainerrors.ErrorCodeUserSchemaUnsupportedVersion,
			contains: []string{"schema.version", "9.0.0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := copyMigrationFixture(t, root, tc.fixture)
			if tc.mutate != nil {
				require.NoError(t, os.WriteFile(path, []byte(tc.mutate(string(readMigrationFile(t, path)))), 0o600))
			}
			before := readMigrationFile(t, path)
			result := executeMigrationRoot(t, context.Background(), root, "migrate", path)
			require.Error(t, result.err)
			requireMigrationError(t, result.err, tc.code, 1)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, result.err, &structured)
			assert.Equal(t, filepath.Clean(path), structured.Details["path"])
			if tc.code == domainerrors.ErrorCodeUserSchemaInvalidReference {
				assert.Equal(t, tc.diagnosticPath, structured.Details["diagnostic_path"])
				if tc.diagnosticPath == "schema.version" {
					assert.Equal(t, "latest", structured.Details["schema_version"])
					assert.Equal(t, "awf.workflow", structured.Details["schema_id"])
				} else {
					assert.Equal(t, "", structured.Details["schema_id"])
				}
			}
			if tc.code == domainerrors.ErrorCodeUserSchemaAmbiguousVersion {
				var ambiguous *schema.AmbiguousVersionError
				require.ErrorAs(t, result.err, &ambiguous)
				assert.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, migrationReferenceVersions(ambiguous.Candidates))
			}
			for _, value := range tc.contains {
				assert.Contains(t, result.err.Error(), value)
			}
			assert.Empty(t, result.stdout)
			assert.Equal(t, before, readMigrationFile(t, path))
		})
	}
}

func TestHistoricalWorkflowReportsMissingPluginWithoutMutation(t *testing.T) {
	root := prepareMigrationEnvironment(t)
	path := copyMigrationFixture(t, root, "historical-missing-plugin.yaml")
	marker := filepath.Join(root, "workflow-executed-marker")
	source := string(readMigrationFile(t, path))
	source = strings.Replace(source, "  initial: done\n  done:\n    type: terminal\n    status: success\n", "  initial: marker\n  marker:\n    type: step\n    command: "+strconv.Quote("printf executed > "+marker)+"\n    on_success: done\n  done:\n    type: terminal\n    status: success\n", 1)
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	snapshot := snapshotMigrationNonMutation(t, root, path)

	result := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
	require.Error(t, result.err)
	requireMigrationError(t, result.err, domainerrors.ErrorCodeUserSchemaPluginMetadataMissing, 1)
	assert.Contains(t, result.err.Error(), "plugin missing-publisher required by workflow is not installed")
	assert.Empty(t, result.stdout)
	assertMigrationNonMutation(t, snapshot)
	_, err := os.Stat(marker)
	assert.True(t, os.IsNotExist(err), "migration must not execute workflow operations")
}

func TestMigrationPreviewAndFailurePreserveOriginalBytes(t *testing.T) {
	root := prepareMigrationEnvironment(t)
	tests := []struct {
		name    string
		args    func(string, string) []string
		context func() context.Context
		wantErr bool
	}{
		{name: "preview", args: func(path, _ string) []string { return []string{"migrate", path, "--to", "1.2.0"} }},
		{name: "cancellation", args: func(path, _ string) []string { return []string{"migrate", path, "--to", "1.2.0"} }, context: canceledMigrationContext, wantErr: true},
		{name: "invalid target", args: func(path, _ string) []string { return []string{"migrate", path, "--to", "9.9.9"} }, wantErr: true},
		{name: "unavailable path", args: func(path, _ string) []string { return []string{"migrate", path, "--to", "1.0.0"} }, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := copyMigrationFixture(t, filepath.Join(root, strings.ReplaceAll(tt.name, " ", "-")), "historical-defaults.yaml")
			if tt.name == "unavailable path" {
				source := string(readMigrationFile(t, path))
				source = strings.Replace(source, "version: 1.0.0", "version: 1.2.0", 1)
				source = strings.Replace(source, "initial_prompt:", "prompt:", 1)
				source = strings.Replace(source, "    on_success: done", "    timeout: 300\n    on_success: done", 1)
				require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
			}
			snapshot := snapshotMigrationNonMutation(t, root, path)
			revision := migrationDigest(snapshot.contents)
			ctx := context.Background()
			if tt.context != nil {
				ctx = tt.context()
			}
			result := executeMigrationRoot(t, ctx, root, tt.args(path, revision)...)
			if tt.wantErr {
				require.Error(t, result.err)
				if tt.name == "unavailable path" {
					requireMigrationError(t, result.err, domainerrors.ErrorCodeUserSchemaMigrationUnavailable, 1)
					var unavailable *schema.MigrationUnavailableError
					require.ErrorAs(t, result.err, &unavailable)
					assert.Equal(t, "1.2.0", unavailable.Source.Version.String())
					assert.Equal(t, "1.0.0", unavailable.Target.Version.String())
					assert.Contains(t, string(readMigrationFile(t, path)), "historical prompt sentinel")
				}
			} else {
				require.NoError(t, result.err, "stderr=%s", result.stderr)
			}
			assertMigrationNonMutation(t, snapshot)
		})
	}

	t.Run("lossy conversation fields require manual resolution", func(t *testing.T) {
		path := copyMigrationFixture(t, filepath.Join(root, "lossy"), "historical-defaults.yaml")
		source := string(readMigrationFile(t, path))
		source = strings.Replace(source, "initial: draft", "initial: chat", 1)
		source = strings.Replace(source, "  draft:\n", "  chat:\n", 1)
		source = strings.Replace(
			source,
			"    initial_prompt: 'historical prompt sentinel'\n",
			"    initial_prompt: 'historical prompt sentinel'\n    prompt: 'current prompt sentinel'\n    conversation:\n      max_turns: 3\n",
			1,
		)
		require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
		snapshot := snapshotMigrationNonMutation(t, root, path)
		before := snapshot.contents
		revision := migrationDigest(before)

		previewResult := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
		require.NoError(t, previewResult.err, "stderr=%s", previewResult.stderr)
		assertMigrationNonMutation(t, snapshot)
		preview := decodeMigrationPreview(t, previewResult.stdout)
		assert.Equal(t, revision, preview.SourceRevision)
		assertMigrationDiagnostics(t, preview, []string{"states.chat.initial_prompt", "states.chat.conversation.max_turns"})
		assert.Contains(t, preview.Draft, "historical prompt sentinel")
		assert.Contains(t, preview.Draft, "current prompt sentinel")
		assert.Contains(t, preview.Draft, "max_turns: 3")
		assertMigrationNonMutation(t, snapshot)

		writeResult := executeMigrationRoot(
			t, context.Background(), root, "migrate", path, "--to", "1.2.0", "--write", "--source-revision", revision,
		)
		require.Error(t, writeResult.err)
		requireMigrationError(t, writeResult.err, domainerrors.ErrorCodeUserSchemaManualResolutionRequired, 1)
		assert.Empty(t, writeResult.stdout)
		assert.Contains(t, writeResult.err.Error(), "states.chat.")
		assert.NotContains(t, writeResult.err.Error(), "historical prompt sentinel")
		assert.NotContains(t, writeResult.err.Error(), "current prompt sentinel")
		assertMigrationNonMutation(t, snapshot)
	})
}

func migrationReferenceVersions(references []schema.Reference) []string {
	versions := make([]string, len(references))
	for i := range references {
		versions[i] = references[i].Version.String()
	}
	return versions
}

func TestMigratedWorkflowRejectsConflictingSave(t *testing.T) {
	root := prepareMigrationEnvironment(t)
	path := copyMigrationFixture(t, root, "historical-defaults.yaml")
	previewResult := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0")
	require.NoError(t, previewResult.err, "stderr=%s", previewResult.stderr)
	preview := decodeMigrationPreview(t, previewResult.stdout)

	external := append(readMigrationFile(t, path), []byte("\n# external closed write\n")...)
	require.NoError(t, os.WriteFile(path, external, 0o600))
	snapshot := snapshotMigrationNonMutation(t, root, path)
	result := executeMigrationRoot(
		t, context.Background(), root, "migrate", path, "--to", "1.2.0", "--write", "--source-revision", preview.SourceRevision,
	)
	require.Error(t, result.err)
	requireMigrationError(t, result.err, domainerrors.ErrorCodeUserSchemaStaleRevision, 1)
	assert.Empty(t, result.stdout)
	assertMigrationNonMutation(t, snapshot)
}

func prepareMigrationEnvironment(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	pluginRoot := filepath.Join(root, "plugins")
	require.NoError(t, os.MkdirAll(pluginRoot, 0o700))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("AWF_CONFIG_PATH", "")
	t.Setenv("AWF_AUDIT_LOG", "off")
	t.Setenv("AWF_PLUGINS_PATH", pluginRoot)
	return root
}

func copyMigrationFixture(t *testing.T, root, name string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0o700))
	source := filepath.Join("..", "fixtures", "workflows", name)
	contents, err := os.ReadFile(source)
	require.NoError(t, err)
	destination := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(destination, contents, 0o600))
	return destination
}

func executeMigrationRoot(t *testing.T, ctx context.Context, storageRoot string, args ...string) migrationCLIResult {
	t.Helper()
	command := cli.NewRootCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	rootArgs := []string{"--storage", filepath.Join(storageRoot, "storage"), "--no-color"}
	command.SetArgs(append(rootArgs, args...))
	err := command.ExecuteContext(ctx)
	return migrationCLIResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func decodeMigrationPreview(t *testing.T, output string) migrationPreviewJSON {
	t.Helper()
	var preview migrationPreviewJSON
	require.NoError(t, json.Unmarshal([]byte(output), &preview), "output=%s", output)
	return preview
}

func readMigrationFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	return contents
}

func migrationDigest(contents []byte) string {
	digest := sha256.Sum256(contents)
	return hex.EncodeToString(digest[:])
}

type migrationNonMutationSnapshot struct {
	root           string
	path           string
	contents       []byte
	mode           os.FileMode
	modification   time.Time
	sourceEntries  []string
	pluginEntries  []string
	storageExisted bool
	storageEntries []string
}

func snapshotMigrationNonMutation(t *testing.T, root, path string) migrationNonMutationSnapshot {
	t.Helper()
	stableTime := time.Unix(1_700_000_000, 0)
	require.NoError(t, os.Chtimes(path, stableTime, stableTime))
	info, err := os.Stat(path)
	require.NoError(t, err)
	contents := readMigrationFile(t, path)
	storage := filepath.Join(root, "storage")
	storageEntries, storageExisted := migrationDirectoryEntries(t, storage)
	return migrationNonMutationSnapshot{
		root: root, path: path, contents: contents, mode: info.Mode(), modification: info.ModTime(),
		sourceEntries:  migrationDirectoryEntriesRequired(t, filepath.Dir(path)),
		pluginEntries:  migrationDirectoryEntriesRequired(t, filepath.Join(root, "plugins")),
		storageExisted: storageExisted, storageEntries: storageEntries,
	}
}

func assertMigrationNonMutation(t *testing.T, snapshot migrationNonMutationSnapshot) {
	t.Helper()
	info, err := os.Stat(snapshot.path)
	require.NoError(t, err)
	assert.Equal(t, snapshot.contents, readMigrationFile(t, snapshot.path))
	assert.Equal(t, snapshot.mode, info.Mode())
	assert.Equal(t, snapshot.modification, info.ModTime())
	assert.Equal(t, snapshot.sourceEntries, migrationDirectoryEntriesRequired(t, filepath.Dir(snapshot.path)))
	assert.Equal(t, snapshot.pluginEntries, migrationDirectoryEntriesRequired(t, filepath.Join(snapshot.root, "plugins")))
	storage := filepath.Join(snapshot.root, "storage")
	entries, exists := migrationDirectoryEntries(t, storage)
	assert.Equal(t, snapshot.storageExisted, exists)
	assert.Equal(t, snapshot.storageEntries, entries)
}

func migrationDirectoryEntriesRequired(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	require.NoError(t, err)
	return migrationDirectoryEntryNames(entries)
}

func migrationDirectoryEntries(t *testing.T, path string) ([]string, bool) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return nil, false
	}
	require.NoError(t, err)
	return migrationDirectoryEntryNames(entries), true
}

func migrationDirectoryEntryNames(entries []os.DirEntry) []string {
	names := make([]string, len(entries))
	for index := range entries {
		names[index] = entries[index].Name()
	}
	return names
}

func canceledMigrationContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func requireMigrationError(t *testing.T, err error, code domainerrors.ErrorCode, exitCode int) {
	t.Helper()
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	var exit interface{ ExitCode() int }
	require.True(t, errors.As(err, &exit))
	assert.Equal(t, exitCode, exit.ExitCode())
}

func assertMigrationDiagnostics(t *testing.T, preview migrationPreviewJSON, paths []string) {
	t.Helper()
	for _, path := range paths {
		found := false
		for _, diagnostic := range preview.Diagnostics {
			if diagnostic.Path != path {
				continue
			}
			found = true
			assert.Equal(t, "error", diagnostic.Severity)
			assert.Equal(t, "schema_manual_resolution_required", diagnostic.Code)
			assert.NotEmpty(t, diagnostic.ManualAction)
		}
		assert.True(t, found, "missing diagnostic for %s", path)
	}
}

func TestCatalogMigrationDiagnostics(t *testing.T) {
	root := prepareMigrationEnvironment(t)
	path := copyMigrationFixture(t, root, "ambiguous-schema.yaml")
	preview := func() migrationCLIResult {
		before := snapshotMigrationNonMutation(t, root, path)
		result := executeMigrationRoot(t, context.Background(), root, "migrate", path, "--to", "1.2.0", "--diagnostics-json", "-f", "json")
		assertMigrationNonMutation(t, before)
		return result
	}
	ambiguous := preview()
	require.Error(t, ambiguous.err)
	var report struct {
		Candidates  []string `json:"candidate_versions"`
		Diagnostics []struct{ Code, Path string }
	}
	require.NoError(t, json.Unmarshal([]byte(ambiguous.stdout), &report))
	require.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, report.Candidates)
	require.Equal(t, "schema_ambiguous_version", report.Diagnostics[0].Code)
	require.Equal(t, "schema.version", report.Diagnostics[0].Path)

	const source = `schema: {id: awf.workflow, version: 1.1.0}
name: timeout
states:
  initial: ask
  ask: {type: agent, provider: codex, prompt: hi, timeout: 120s, on_success: done}
  done: {type: terminal, status: success}
`
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	result := preview()
	require.NoError(t, result.err)
	manual := decodeMigrationPreview(t, result.stdout)
	require.Contains(t, manual.Draft, "timeout: 120s")
	require.Len(t, manual.Diagnostics, 1)
	require.Equal(t, "schema_manual_resolution_required", manual.Diagnostics[0].Code)
	require.Equal(t, "states.ask.timeout", manual.Diagnostics[0].Path)
	require.Contains(t, manual.Diagnostics[0].ManualAction, "120s = 120")
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(source, "120s", "120", 1)), 0o600))
	resolved := preview()
	require.NoError(t, resolved.err)
	require.Empty(t, decodeMigrationPreview(t, resolved.stdout).Diagnostics)
}
