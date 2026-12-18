package repository

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
)

const rawWorkflowPresentationFixture = "# workflow comment\r\n" +
	"schema:\r\n" +
	"  id: awf.workflow\r\n" +
	"  version: 1.0.0\r\n" +
	"name: presentation\r\n" +
	"defaults: &defaults\r\n" +
	"  description: |\r\n" +
	"    first line\r\n" +
	"    second line\r\n" +
	"states:\r\n" +
	"  initial: build\r\n" +
	"  build:\r\n" +
	"    <<: *defaults\r\n" +
	"    type: step\r\n" +
	"    initial_prompt: \"{{inputs.prompt}}\" # expression comment\r\n" +
	"    command: echo \"{{inputs.prompt}}\"\r\n" +
	"    transition: done\r\n" +
	"    obsolete: remove-me # removable comment\r\n" +
	"  done:\r\n" +
	"    type: terminal\r\n" +
	"plugin_settings:\r\n" +
	"  api_token: raw-workflow-secret-value\r\n" +
	"  steps:\r\n" +
	"    - original-step\r\n" +
	"  unknown_key: keep-me\r\n"

const rawWorkflowEditedFixture = "# workflow comment\r\n" +
	"schema:\r\n" +
	"  id: awf.workflow\r\n" +
	"  version: 1.0.0\r\n" +
	"name: presentation\r\n" +
	"defaults: &defaults\r\n" +
	"  description: |\r\n" +
	"    first line\r\n" +
	"    second line\r\n" +
	"states:\r\n" +
	"  initial: build\r\n" +
	"  build:\r\n" +
	"    <<: *defaults\r\n" +
	"    type: step\r\n" +
	"    prompt: \"{{inputs.prompt}}\" # expression comment\r\n" +
	"    command: echo \"{{inputs.prompt}}\"\r\n" +
	"    transition: done\r\n" +
	"    timeout: 300\r\n" +
	"  done:\r\n" +
	"    type: terminal\r\n" +
	"plugin_settings:\r\n" +
	"  api_token: raw-workflow-secret-value\r\n" +
	"  steps:\r\n" +
	"    - original-step\r\n" +
	"  unknown_key: keep-me\r\n"

type rawWorkflowOperationHookSetter interface {
	setRawWorkflowOperationHook(func(operation, path string) error)
}

type rawWorkflowOperation struct {
	name string
	path string
}

func TestRawWorkflowPreservesPresentationWithoutWriting(t *testing.T) {
	repository := NewRawYAMLWorkflowRepository()
	path := writeRawWorkflowFixture(t, []byte(rawWorkflowPresentationFixture), 0o640)

	raw, err := repository.OpenRawWorkflow(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, path, raw.Path)
	assert.Equal(t, []byte(rawWorkflowPresentationFixture), raw.Bytes)
	assert.Equal(t, schema.NewRevision([]byte(rawWorkflowPresentationFixture)), raw.Revision)
	require.NotNil(t, raw.View)
	assertRawWorkflowViewIsDefensive(t, raw.View)

	preview, err := repository.RenderMigration(context.Background(), raw, nil)
	require.NoError(t, err)
	assert.Equal(t, []byte(rawWorkflowPresentationFixture), preview.Draft)
	assert.Empty(t, preview.Diff)
	assert.Empty(t, preview.Diagnostics)
	assert.Equal(t, raw.Revision, preview.Revision)
	assert.Equal(t, []byte(rawWorkflowPresentationFixture), mustReadRawWorkflow(t, path))

	edited, err := repository.RenderMigration(context.Background(), raw, []schema.Edit{
		{Path: "states.build.initial_prompt", Operation: schema.EditRename, Value: "states.build.prompt"},
		{Path: "states.build.timeout", Operation: schema.EditSet, Value: 300},
		{Path: "states.build.obsolete", Operation: schema.EditRemove},
	})
	require.NoError(t, err)
	assert.Equal(t, []byte(rawWorkflowEditedFixture), edited.Draft)
	assert.Contains(t, edited.Diff, "-    initial_prompt: \"{{inputs.prompt}}\" # expression comment")
	assert.Contains(t, edited.Diff, "+    prompt: \"{{inputs.prompt}}\" # expression comment")
	assert.Contains(t, edited.Diff, "+    timeout: 300")
	assert.Contains(t, edited.Diff, "-    obsolete: remove-me # removable comment")
	assert.Equal(t, []byte(rawWorkflowPresentationFixture), mustReadRawWorkflow(t, path))

	t.Run("multiline insertion preserves CRLF", func(t *testing.T) {
		const source = "name: historical\r\nstates:\r\n  done:\r\n    type: terminal\r\n"
		const expected = source + "schema:\r\n  id: awf.workflow\r\n  version: 1.2.0\r\n"
		crlfPath := writeRawWorkflowFixture(t, []byte(source), 0o640)
		crlfRaw, openErr := repository.OpenRawWorkflow(context.Background(), crlfPath)
		require.NoError(t, openErr)

		crlfPreview, renderErr := repository.RenderMigration(context.Background(), crlfRaw, []schema.Edit{{
			Path:      "schema",
			Operation: schema.EditSet,
			Value:     map[string]any{"id": schema.WorkflowSchemaID, "version": "1.2.0"},
		}})
		require.NoError(t, renderErr)
		assert.Equal(t, []byte(expected), crlfPreview.Draft)
		assert.NotContains(t, string(crlfPreview.Draft), "\nversion:")
		assert.Equal(t, []byte(source), mustReadRawWorkflow(t, crlfPath))
	})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = repository.RenderMigration(cancelled, raw, []schema.Edit{{
		Path: "states.build.timeout", Operation: schema.EditSet, Value: 30,
	}})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []byte(rawWorkflowPresentationFixture), mustReadRawWorkflow(t, path))
	assert.Equal(t, os.FileMode(0o640), mustRawWorkflowMode(t, path))
	assertDirectoryContainsOnly(t, filepath.Dir(path), filepath.Base(path))

	malformed := []byte("secret: raw-workflow-secret-value\nstates: [\n")
	malformedPath := writeRawWorkflowFixture(t, malformed, 0o600)
	malformedRaw, malformedErr := repository.OpenRawWorkflow(context.Background(), malformedPath)
	require.Error(t, malformedErr)
	assertErrorDoesNotExposeRawWorkflow(t, malformedErr, "raw-workflow-secret-value")
	assert.Equal(t, malformed, malformedRaw.Bytes)
	assert.Equal(t, schema.NewRevision(malformed), malformedRaw.Revision)
}

func TestRawWorkflowCompareAndSaveRejectsChangedRevision(t *testing.T) {
	repository := NewRawYAMLWorkflowRepository()
	path := writeRawWorkflowFixture(t, []byte("name: original\n"), 0o640)
	raw, err := repository.OpenRawWorkflow(context.Background(), path)
	require.NoError(t, err)

	newer := []byte("name: newer\n")
	require.NoError(t, os.WriteFile(path, newer, 0o640))
	operations := installRawWorkflowOperationHook(t, repository, nil)

	_, err = repository.CompareAndSave(context.Background(), path, raw.Revision, []byte("name: draft\n"))
	require.Error(t, err)
	var stale *schema.StaleRevisionError
	require.ErrorAs(t, err, &stale)
	assert.Equal(t, raw.Revision, stale.Expected)
	assert.Equal(t, schema.NewRevision(newer), stale.Actual)
	assert.Equal(t, "source revision changed: expected "+string(raw.Revision)+", got "+string(stale.Actual), err.Error())
	assertStructuredError(t, err, domainerrors.ErrorCodeUserSchemaStaleRevision)
	assert.Equal(t, newer, mustReadRawWorkflow(t, path))
	assert.NotContains(t, operationNames(*operations), "create")
	assertDirectoryContainsOnly(t, filepath.Dir(path), filepath.Base(path))
}

func TestRawWorkflowCompareAndSaveAcrossProcesses(t *testing.T) {
	const childFlag = "AWF_TEST_CONCURRENT_WORKFLOW"
	source := []byte("name: original\n")
	winner := []byte("name: winner\n")
	expected := schema.NewRevision(source)
	repo := NewRawYAMLWorkflowRepository()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	if os.Getenv(childFlag) == "1" {
		const path = "workflow.yaml"
		repo.setRawWorkflowOperationHook(func(operation, _ string) error {
			if operation == rawOperationClose {
				// Both writers have read the original and prepared their drafts.
				lock, err := os.Open(filepath.Dir(path))
				require.NoError(t, err)
				defer lock.Close()
				err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // File descriptors fit int on supported platforms.
				require.ErrorIs(t, err, syscall.EWOULDBLOCK)
				fmt.Println("ready")
			}
			return nil
		})
		_, err := repo.CompareAndSave(ctx, path, expected, []byte("name: loser\n"))
		var stale *schema.StaleRevisionError
		require.ErrorAs(t, err, &stale)
		assert.Equal(t, expected, stale.Expected)
		assert.Equal(t, schema.NewRevision(winner), stale.Actual)
		return
	}

	path := writeRawWorkflowFixture(t, source, 0o600)
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestRawWorkflowCompareAndSaveAcrossProcesses$") //nolint:gosec // Re-execute only this test binary.
	child.Dir = filepath.Dir(path)
	child.Env = append(os.Environ(), childFlag+"=1")
	var stderr bytes.Buffer
	child.Stderr = &stderr
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	reader := bufio.NewReader(stdout)
	repo.setRawWorkflowOperationHook(func(operation, _ string) error {
		if operation == rawOperationRename {
			require.NoError(t, child.Start())
			line, readErr := reader.ReadString('\n')
			require.NoError(t, readErr)
			assert.Equal(t, "ready\n", line)
		}
		return nil
	})
	_, err = repo.CompareAndSave(ctx, path, expected, winner)
	require.NoError(t, err)
	var output bytes.Buffer
	_, err = output.ReadFrom(reader)
	require.NoError(t, err)
	require.NoError(t, child.Wait(), "%s%s", output.String(), stderr.String())
	assert.Equal(t, winner, mustReadRawWorkflow(t, path))
}

func TestRawWorkflowCompareAndSaveCommitsAtomically(t *testing.T) {
	repository := NewRawYAMLWorkflowRepository()
	path := writeRawWorkflowFixture(t, []byte("name: original\n"), 0o640)
	raw, err := repository.OpenRawWorkflow(context.Background(), path)
	require.NoError(t, err)
	operations := installRawWorkflowOperationHook(t, repository, nil)
	draft := []byte("name: replacement\n")

	revision, err := repository.CompareAndSave(context.Background(), path, raw.Revision, draft)
	require.NoError(t, err)
	assert.Equal(t, schema.NewRevision(draft), revision)
	assert.Equal(t, draft, mustReadRawWorkflow(t, path))
	assert.Equal(t, os.FileMode(0o640), mustRawWorkflowMode(t, path))
	assertDirectoryContainsOnly(t, filepath.Dir(path), filepath.Base(path))

	names := operationNames(*operations)
	assertOrderedOperations(t, names, "read", "create", "write", "file_sync", "close", "rename", "parent_directory_sync")
	for _, operation := range *operations {
		switch operation.name {
		case "create", "write", "file_sync", "close", "rename":
			assert.Equal(t, filepath.Dir(path), filepath.Dir(operation.path))
		case "parent_directory_sync":
			assert.Equal(t, filepath.Dir(path), operation.path)
		}
	}

	t.Run("cancelled save does not publish", func(t *testing.T) {
		cancelRepository := NewRawYAMLWorkflowRepository()
		cancelPath := writeRawWorkflowFixture(t, []byte("name: original\n"), 0o640)
		cancelRaw, openErr := cancelRepository.OpenRawWorkflow(context.Background(), cancelPath)
		require.NoError(t, openErr)
		cancelOperations := installRawWorkflowOperationHook(t, cancelRepository, nil)
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()

		_, saveErr := cancelRepository.CompareAndSave(cancelled, cancelPath, cancelRaw.Revision, []byte("name: replacement\n"))
		require.ErrorIs(t, saveErr, context.Canceled)
		assert.Equal(t, []byte("name: original\n"), mustReadRawWorkflow(t, cancelPath))
		assert.Equal(t, os.FileMode(0o640), mustRawWorkflowMode(t, cancelPath))
		assertDirectoryContainsOnly(t, filepath.Dir(cancelPath), filepath.Base(cancelPath))
		assert.NotContains(t, operationNames(*cancelOperations), "create")
	})
}

//nolint:funlen // One table preserves the frozen path/I/O error matrix under its required behavioral name.
func TestRawWorkflowRepositoryReportsPathAndIOFailures(t *testing.T) {
	repository := NewRawYAMLWorkflowRepository()
	root := t.TempDir()
	validPath := filepath.Join(root, "workflow.yaml")
	require.NoError(t, os.WriteFile(validPath, []byte("name: valid\n"), 0o600))

	invalidPaths := []string{
		"",
		root + string(filepath.Separator) + "." + string(filepath.Separator) + "workflow.yaml",
		filepath.Join("..", "workflow.yaml"),
	}
	for _, path := range invalidPaths {
		t.Run("invalid_"+filepath.Base(path), func(t *testing.T) {
			_, err := repository.OpenRawWorkflow(context.Background(), path)
			require.EqualError(t, err, "invalid workflow path "+path)
			assertStructuredError(t, err, domainerrors.ErrorCodeUserInputInvalidFormat)
		})
	}

	t.Run("not found", func(t *testing.T) {
		missing := filepath.Join(root, "missing.yaml")
		_, err := repository.OpenRawWorkflow(context.Background(), missing)
		require.Error(t, err)
		assertStructuredError(t, err, domainerrors.ErrorCodeSystemIOReadFailed)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	tests := []struct {
		name      string
		operation string
		cause     error
		wantCode  domainerrors.ErrorCode
		write     bool
	}{
		{
			name: "read permission", operation: "read",
			cause:    &os.PathError{Op: "open", Path: validPath, Err: os.ErrPermission},
			wantCode: domainerrors.ErrorCodeSystemIOPermissionDenied,
		},
		{
			name: "read timeout", operation: "read",
			cause:    &os.PathError{Op: "read", Path: validPath, Err: context.DeadlineExceeded},
			wantCode: domainerrors.ErrorCodeSystemIOReadFailed,
		},
		{
			name: "write permission", operation: "write",
			cause:    &os.PathError{Op: "write", Path: validPath, Err: os.ErrPermission},
			wantCode: domainerrors.ErrorCodeSystemIOPermissionDenied, write: true,
		},
		{
			name: "write timeout", operation: "write",
			cause:    &os.PathError{Op: "write", Path: validPath, Err: context.DeadlineExceeded},
			wantCode: domainerrors.ErrorCodeSystemIOWriteFailed, write: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := NewRawYAMLWorkflowRepository()
			raw, openErr := repo.OpenRawWorkflow(context.Background(), validPath)
			require.NoError(t, openErr)
			installRawWorkflowOperationHook(t, repo, func(operation, _ string) error {
				if operation == tt.operation {
					return tt.cause
				}
				return nil
			})

			var err error
			if tt.write {
				_, err = repo.CompareAndSave(context.Background(), validPath, raw.Revision, []byte("name: changed\n"))
			} else {
				_, err = repo.OpenRawWorkflow(context.Background(), validPath)
			}
			require.Error(t, err)
			assertStructuredError(t, err, tt.wantCode)
			assert.ErrorIs(t, err, errors.Unwrap(tt.cause))
			assert.Equal(t, []byte("name: valid\n"), mustReadRawWorkflow(t, validPath))
		})
	}
}

func TestRawWorkflowRenderMigrationRejectsUnappliableEdits(t *testing.T) {
	repository := NewRawYAMLWorkflowRepository()
	source := []byte("name: render\nsecret: raw-workflow-secret-value\nstates:\n  initial: done\n  done:\n    type: terminal\n")
	path := writeRawWorkflowFixture(t, source, 0o640)
	raw, err := repository.OpenRawWorkflow(context.Background(), path)
	require.NoError(t, err)

	tests := []struct {
		name       string
		edit       schema.Edit
		manualPath string
		wantCode   domainerrors.ErrorCode
	}{
		{
			name: "missing path", edit: schema.Edit{Path: "states.missing.timeout", Operation: schema.EditSet, Value: 30},
			manualPath: "states.missing.timeout",
		},
		{
			name: "invalid operation", edit: schema.Edit{Path: "states.done.type", Operation: schema.EditOperation("copy")},
			manualPath: "states.done.type",
		},
		{
			name: "serialization failure", edit: schema.Edit{Path: "states.done.timeout", Operation: schema.EditSet, Value: make(chan int)},
			wantCode: domainerrors.ErrorCodeSystemIOWriteFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := repository.RenderMigration(context.Background(), raw, []schema.Edit{tt.edit})
			require.Error(t, err)
			if tt.manualPath != "" {
				var manual *schema.ManualResolutionError
				require.ErrorAs(t, err, &manual)
				assert.Equal(t, tt.manualPath, manual.Diagnostic.Path)
				assert.Equal(t, schema.DiagnosticCode("schema_manual_resolution_required"), manual.Diagnostic.Code)
			} else {
				assertStructuredError(t, err, tt.wantCode)
			}
			assertErrorDoesNotExposeRawWorkflow(t, err, "raw-workflow-secret-value")
			assert.Equal(t, source, mustReadRawWorkflow(t, path))
		})
	}
}

//nolint:funlen // One table verifies every frozen commit boundary without duplicating setup and invariants.
func TestRawWorkflowCompareAndSavePreservesSourceOnCommitFailures(t *testing.T) {
	stages := []string{"create", "write", "file_sync", "close", "rename", "parent_directory_sync"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			repository := NewRawYAMLWorkflowRepository()
			source := []byte("name: original\n")
			draft := []byte("name: replacement\n")
			path := writeRawWorkflowFixture(t, source, 0o640)
			raw, err := repository.OpenRawWorkflow(context.Background(), path)
			require.NoError(t, err)
			sentinel := errors.New("injected " + stage + " failure")
			installRawWorkflowOperationHook(t, repository, func(operation, _ string) error {
				if operation == stage {
					return sentinel
				}
				return nil
			})

			_, err = repository.CompareAndSave(context.Background(), path, raw.Revision, draft)
			require.Error(t, err)
			assertStructuredError(t, err, domainerrors.ErrorCodeSystemIOWriteFailed)
			assert.ErrorIs(t, err, sentinel)
			assert.Equal(t, os.FileMode(0o640), mustRawWorkflowMode(t, path))
			assertDirectoryContainsOnly(t, filepath.Dir(path), filepath.Base(path))
			if stage == "parent_directory_sync" {
				assert.Equal(t, draft, mustReadRawWorkflow(t, path))
				return
			}
			assert.Equal(t, source, mustReadRawWorkflow(t, path))
		})
	}
}

func assertRawWorkflowViewIsDefensive(t *testing.T, view schema.DocumentView) {
	t.Helper()
	value, ok := view.Lookup("plugin_settings")
	require.True(t, ok)
	settings, ok := value.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "keep-me", settings["unknown_key"])
	settings["unknown_key"] = "mutated"

	again, ok := view.Lookup("plugin_settings")
	require.True(t, ok)
	againSettings, ok := again.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "keep-me", againSettings["unknown_key"])

	sequence, ok := view.Lookup("plugin_settings.steps")
	require.True(t, ok)
	steps, ok := sequence.([]any)
	require.True(t, ok)
	require.Equal(t, []any{"original-step"}, steps)
	steps[0] = "mutated-step"

	againSequence, ok := view.Lookup("plugin_settings.steps")
	require.True(t, ok)
	againSteps, ok := againSequence.([]any)
	require.True(t, ok)
	assert.Equal(t, []any{"original-step"}, againSteps)

	name, ok := view.Lookup("name")
	require.True(t, ok)
	assert.Equal(t, "presentation", name)
	assert.True(t, view.Has("defaults.description"))
	assert.False(t, view.Has("states.build.description"), "YAML merge defaults must not be materialized in the raw view")
	assert.False(t, view.Has("states.missing"))
}

func installRawWorkflowOperationHook(
	t *testing.T,
	repository *RawYAMLWorkflowRepository,
	failure func(operation, path string) error,
) *[]rawWorkflowOperation {
	t.Helper()
	controller, ok := any(repository).(rawWorkflowOperationHookSetter)
	require.True(t, ok, "GREEN_REQUIRED: RawYAMLWorkflowRepository needs a private operation hook for deterministic durability tests")
	operations := make([]rawWorkflowOperation, 0, 8)
	controller.setRawWorkflowOperationHook(func(operation, path string) error {
		operations = append(operations, rawWorkflowOperation{name: operation, path: path})
		if failure != nil {
			return failure(operation, path)
		}
		return nil
	})
	t.Cleanup(func() { controller.setRawWorkflowOperationHook(nil) })
	return &operations
}

func assertStructuredError(t *testing.T, err error, code domainerrors.ErrorCode) {
	t.Helper()
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	assert.Equal(t, code.ExitCode(), structured.ExitCode())
	for _, forbidden := range []string{"raw", "bytes", "draft", "diff", "plugin_settings", "keep-me"} {
		assert.NotContains(t, structured.Details, forbidden)
	}
}

func assertErrorDoesNotExposeRawWorkflow(t *testing.T, err error, sensitive string) {
	t.Helper()
	for current := err; current != nil; current = errors.Unwrap(current) {
		assert.NotContains(t, current.Error(), sensitive)
		assert.NotContains(t, fmt.Sprintf("%+v", current), sensitive)
		var structured *domainerrors.StructuredError
		if errors.As(current, &structured) {
			assert.NotContains(t, structured.Message, sensitive)
			assert.NotContains(t, fmt.Sprint(structured.Details), sensitive)
		}
	}
}

func writeRawWorkflowFixture(t testing.TB, source []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workflow.yaml")
	require.NoError(t, os.WriteFile(path, source, mode))
	return path
}

func mustReadRawWorkflow(t testing.TB, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	return contents
}

func mustRawWorkflowMode(t testing.TB, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func assertDirectoryContainsOnly(t *testing.T, directory string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	actual := make([]string, len(entries))
	for i := range entries {
		actual[i] = entries[i].Name()
	}
	assert.ElementsMatch(t, names, actual)
}

func operationNames(operations []rawWorkflowOperation) []string {
	names := make([]string, len(operations))
	for i := range operations {
		names[i] = operations[i].name
	}
	return names
}

func assertOrderedOperations(t *testing.T, actual []string, expected ...string) {
	t.Helper()
	position := 0
	for _, operation := range actual {
		if position < len(expected) && operation == expected[position] {
			position++
		}
	}
	assert.Equal(t, len(expected), position, "operations %v do not contain ordered durability sequence %v", actual, expected)
}

var _ ports.RawWorkflowRepository = NewRawYAMLWorkflowRepository()
