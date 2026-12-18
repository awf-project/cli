package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationCommandFacade struct {
	artifacts    []schema.Artifact
	preview      schema.MigrationPreview
	previewErr   error
	saveResult   ports.MigrationSaveResult
	saveErr      error
	previewCalls []ports.MigrationPreviewRequest
	saveCalls    []ports.MigrationSaveRequest
}

func (f *migrationCommandFacade) ListSchemas(context.Context) ([]schema.Artifact, error) {
	return f.artifacts, nil
}

func (f *migrationCommandFacade) GetSchema(context.Context, schema.Reference) (schema.Artifact, error) {
	return schema.Artifact{}, nil
}

func (f *migrationCommandFacade) ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	return []schema.PluginSchema{}, []schema.Diagnostic{}, nil
}

func (f *migrationCommandFacade) OpenWorkflow(context.Context, ports.SchemaOpenRequest) (ports.SchemaOpenResult, error) {
	return ports.SchemaOpenResult{}, nil
}

func (f *migrationCommandFacade) PreviewMigration(
	_ context.Context,
	req ports.MigrationPreviewRequest,
) (schema.MigrationPreview, error) {
	f.previewCalls = append(f.previewCalls, req)
	return f.preview, f.previewErr
}

func (f *migrationCommandFacade) SaveMigration(
	_ context.Context,
	req ports.MigrationSaveRequest,
) (ports.MigrationSaveResult, error) {
	f.saveCalls = append(f.saveCalls, req)
	return f.saveResult, f.saveErr
}

func TestMigrationCommandRequiresExplicitWriteAndSourceRevision(t *testing.T) {
	source := mustMigrationReference(t, "1.0.0")
	target := mustMigrationReference(t, "1.2.0")
	revision := schema.NewRevision([]byte("historical source"))
	draft := []byte("schema:\n  id: awf.workflow\n  version: 1.2.0\n")
	facade := &migrationCommandFacade{
		artifacts: []schema.Artifact{
			mustSchemaCommandArtifact(t, "1.0.0", `{}`),
			mustSchemaCommandArtifact(t, "1.2.0", `{}`),
		},
		preview: schema.NewMigrationPreview(
			source, target, []schema.Reference{source, mustMigrationReference(t, "1.1.0"), target},
			revision, draft, "--- source\n+++ draft\n", nil,
		),
		saveResult: ports.MigrationSaveResult{Reference: target, Revision: schema.NewRevision(draft)},
	}
	cleanupCalls := 0
	config := &Config{
		SchemaFacade: facade,
		commandCleanup: func() {
			cleanupCalls++
		},
	}

	stdout, stderr, err := executeMigrationCommand(t, config, "workflow.yaml")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.JSONEq(t, `{
		"source":"1.0.0",
		"target":"1.2.0",
		"migration_path":["1.0.0","1.1.0","1.2.0"],
		"source_revision":"`+string(revision)+`",
		"draft":"schema:\n  id: awf.workflow\n  version: 1.2.0\n",
		"diff":"--- source\n+++ draft\n",
		"diagnostics":[]
	}`, stdout)
	require.Len(t, facade.previewCalls, 1)
	assert.Equal(t, "workflow.yaml", facade.previewCalls[0].Path)
	// Omitting --to selects the latest catalog artifact, rather than making
	// the target optional all the way through to the facade.
	assert.Equal(t, target, facade.previewCalls[0].Target)
	assert.Empty(t, facade.saveCalls)
	assert.Equal(t, 1, cleanupCalls)

	stdout, stderr, err = executeMigrationCommand(
		t, config, "workflow.yaml", "--to", "1.2.0", "--write", "--source-revision", string(revision),
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.JSONEq(t, `{"schema":"1.2.0","source_revision":"`+string(schema.NewRevision(draft))+`"}`, stdout)
	require.Len(t, facade.previewCalls, 2)
	require.Len(t, facade.saveCalls, 1)
	assert.Equal(t, "workflow.yaml", facade.saveCalls[0].Path)
	assert.Equal(t, revision, facade.saveCalls[0].ExpectedRevision)
	assert.Equal(t, draft, facade.saveCalls[0].Draft)
	assert.Equal(t, target, facade.saveCalls[0].Target)
	assert.Equal(t, 2, cleanupCalls)
}

func TestMigrationCommandResolvesOnlyWorkflowTargets(t *testing.T) {
	other := mustSchemaCommandArtifact(t, "9.0.0", "{}")
	other.Reference.ID = "other.schema"
	facade := &migrationCommandFacade{artifacts: []schema.Artifact{other}}
	config := &Config{SchemaFacade: facade}

	stdout, _, err := executeMigrationCommand(t, config, "workflow.yaml")
	require.EqualError(t, err, "no workflow schema versions are available")
	assert.Empty(t, stdout)
	assert.Empty(t, facade.previewCalls)

	facade.artifacts = append(facade.artifacts,
		mustSchemaCommandArtifact(t, "1.2.0", "{}"),
		mustSchemaCommandArtifact(t, "1.0.0", "{}"),
	)
	facade.preview = migrationCommandPreview(t, "draft", "diff")
	_, _, err = executeMigrationCommand(t, config, "workflow.yaml")
	require.NoError(t, err)
	require.Len(t, facade.previewCalls, 1)
	assert.Equal(t, mustMigrationReference(t, "1.2.0"), facade.previewCalls[0].Target)
	assert.Empty(t, facade.saveCalls)
}

func TestMigrationCommandRejectsInvalidArgumentsAndRevision(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing path", want: "migrate requires exactly one workflow path"},
		{name: "extra path", args: []string{"one.yaml", "two.yaml"}, want: "migrate requires exactly one workflow path"},
		{name: "malformed target", args: []string{"workflow.yaml", "--to", "latest"}, want: "invalid schema version latest"},
		{name: "malformed revision", args: []string{"workflow.yaml", "--write", "--source-revision", "ABC123"}, want: "invalid source revision: expected 64 lowercase hexadecimal characters"},
		{name: "revision without write", args: []string{"workflow.yaml", "--source-revision", string(schema.NewRevision([]byte("source")))}, want: "--source-revision requires --write"},
		{name: "write without revision", args: []string{"workflow.yaml", "--write"}, want: "--write requires --source-revision"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			facade := &migrationCommandFacade{}
			cleanupCalls := 0
			stdout, _, err := executeMigrationCommand(t, &Config{SchemaFacade: facade, commandCleanup: func() { cleanupCalls++ }}, tt.args...)
			require.Error(t, err)
			assert.Empty(t, stdout)
			assert.Equal(t, tt.want, err.Error())
			assertMigrationCommandError(t, err, domainerrors.ErrorCodeUserInputValidationFailed, 1)
			assert.Empty(t, facade.previewCalls)
			assert.Empty(t, facade.saveCalls)
			assert.Equal(t, 1, cleanupCalls)
		})
	}
}

func TestMigrationCommandMapsMigrationAndPersistenceErrors(t *testing.T) {
	manualCause := &schema.ManualResolutionError{Diagnostic: schema.Diagnostic{
		Path: "states.chat.initial_prompt", Severity: schema.SeverityError,
		Code:    schema.DiagnosticCode(workflow.ErrSchemaManualResolutionRequired),
		Message: "legacy and current prompt fields conflict", ManualAction: "reconcile the prompts manually",
	}}
	readCause := &os.PathError{Op: "open", Path: "workflow.yaml", Err: os.ErrNotExist}
	diskFull := errors.New("disk full")
	writeCause := &os.PathError{Op: "write", Path: "workflow.yaml", Err: diskFull}
	permissionCause := &os.PathError{Op: "write", Path: "workflow.yaml", Err: os.ErrPermission}
	tests := []struct {
		name       string
		args       []string
		code       domainerrors.ErrorCode
		isTarget   error
		preview    schema.MigrationPreview
		previewErr error
		saveErr    error
		secrets    []string
		wantSaves  int
	}{
		{
			name: "manual resolution blocks publication", args: []string{"workflow.yaml", "--write", "--source-revision", string(schema.NewRevision([]byte("source")))},
			code: domainerrors.ErrorCodeUserSchemaManualResolutionRequired,
			preview: schema.NewMigrationPreview(
				mustMigrationReference(t, "1.0.0"), mustMigrationReference(t, "1.2.0"), nil,
				schema.NewRevision([]byte("source")), []byte("manual draft sentinel"), "manual diff sentinel", []schema.Diagnostic{manualCause.Diagnostic},
			),
			secrets: []string{"manual draft sentinel", "manual diff sentinel"},
		},
		{
			name: "read failure", args: []string{"workflow.yaml"}, code: domainerrors.ErrorCodeSystemIOReadFailed, isTarget: os.ErrNotExist,
			previewErr: domainerrors.NewSystemError(domainerrors.ErrorCodeSystemIOReadFailed, "read workflow failed", map[string]any{"path": "workflow.yaml"}, readCause),
		},
		{
			name: "write failure", args: []string{"workflow.yaml", "--write", "--source-revision", string(schema.NewRevision([]byte("source")))}, code: domainerrors.ErrorCodeSystemIOWriteFailed, isTarget: diskFull,
			preview: migrationCommandPreview(t, "write draft sentinel", "write diff sentinel"), saveErr: domainerrors.NewSystemError(domainerrors.ErrorCodeSystemIOWriteFailed, "write workflow failed", map[string]any{"path": "workflow.yaml"}, writeCause),
			secrets: []string{"write draft sentinel", "write diff sentinel"}, wantSaves: 1,
		},
		{
			name: "permission failure", args: []string{"workflow.yaml", "--write", "--source-revision", string(schema.NewRevision([]byte("source")))}, code: domainerrors.ErrorCodeSystemIOPermissionDenied, isTarget: os.ErrPermission,
			preview: migrationCommandPreview(t, "permission draft sentinel", "permission diff sentinel"), saveErr: domainerrors.NewSystemError(domainerrors.ErrorCodeSystemIOPermissionDenied, "workflow permission denied", map[string]any{"path": "workflow.yaml"}, permissionCause),
			secrets: []string{"permission draft sentinel", "permission diff sentinel"}, wantSaves: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			facade := &migrationCommandFacade{
				artifacts:  []schema.Artifact{mustSchemaCommandArtifact(t, "1.2.0", `{}`)},
				preview:    tt.preview,
				previewErr: tt.previewErr,
				saveErr:    tt.saveErr,
			}
			cleanupCalls := 0
			stdout, stderr, err := executeMigrationCommand(t, &Config{SchemaFacade: facade, commandCleanup: func() { cleanupCalls++ }}, tt.args...)
			require.Error(t, err)
			assert.Empty(t, stdout)
			assertMigrationCommandError(t, err, tt.code, tt.code.ExitCode())
			if tt.isTarget != nil {
				assert.ErrorIs(t, err, tt.isTarget)
			} else {
				var manual *schema.ManualResolutionError
				require.ErrorAs(t, err, &manual)
				assert.Equal(t, manualCause.Diagnostic.Path, manual.Diagnostic.Path)
			}
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, err, &structured)
			assert.Len(t, facade.saveCalls, tt.wantSaves)
			for _, save := range facade.saveCalls {
				assert.Equal(t, "workflow.yaml", save.Path)
			}
			assert.Equal(t, 1, cleanupCalls)
			for _, secret := range tt.secrets {
				assert.NotContains(t, err.Error(), secret)
				assert.NotContains(t, structured.Message, secret)
				assert.NotContains(t, stderr, secret)
				for _, detail := range structured.Details {
					assert.NotContains(t, fmt.Sprint(detail), secret)
				}
			}
		})
	}
}

func executeMigrationCommand(t *testing.T, config *Config, args ...string) (string, string, error) {
	t.Helper()
	command := newMigrateCommand(config)
	if command == nil {
		t.Fatalf("newMigrateCommand returned nil")
	}
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

func migrationCommandPreview(t *testing.T, draft, diff string) schema.MigrationPreview {
	t.Helper()
	source := mustMigrationReference(t, "1.0.0")
	target := mustMigrationReference(t, "1.2.0")
	return schema.NewMigrationPreview(
		source, target, []schema.Reference{source, target}, schema.NewRevision([]byte("source")), []byte(draft), diff, nil,
	)
}

func mustMigrationReference(t *testing.T, version string) schema.Reference {
	t.Helper()
	reference, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	return reference
}

func assertMigrationCommandError(t *testing.T, err error, code domainerrors.ErrorCode, exitCode int) {
	t.Helper()
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	var exit interface{ ExitCode() int }
	require.True(t, errors.As(err, &exit))
	assert.Equal(t, exitCode, exit.ExitCode())
}
