package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type schemaServiceCatalogue struct {
	artifacts []schema.Artifact
	listErr   error
	getErr    error
}

func (catalog *schemaServiceCatalogue) ListSchemas(context.Context) ([]schema.Artifact, error) {
	return append([]schema.Artifact(nil), catalog.artifacts...), catalog.listErr
}

func (catalog *schemaServiceCatalogue) GetSchema(
	_ context.Context,
	reference schema.Reference,
) (schema.Artifact, error) {
	if catalog.getErr != nil {
		return schema.Artifact{}, catalog.getErr
	}
	for i := range catalog.artifacts {
		if catalog.artifacts[i].Reference == reference {
			return catalog.artifacts[i], nil
		}
	}
	return schema.Artifact{}, &schema.UnsupportedVersionError{Reference: reference}
}

type schemaServicePluginProvider struct {
	plugins      []schema.PluginSchema
	diagnostics  []schema.Diagnostic
	err          error
	executeCalls int
}

func (provider *schemaServicePluginProvider) ListPluginSchemas(
	context.Context,
) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	return provider.plugins, provider.diagnostics, provider.err
}

func (provider *schemaServicePluginProvider) GetOperation(string) (*pluginmodel.OperationSchema, bool) {
	return nil, false
}

func (provider *schemaServicePluginProvider) ListOperations() []*pluginmodel.OperationSchema {
	return nil
}

func (provider *schemaServicePluginProvider) Execute(
	context.Context,
	string,
	map[string]any,
) (*pluginmodel.OperationResult, error) {
	provider.executeCalls++
	return nil, errors.New("operation execution is forbidden during schema discovery")
}

type schemaServiceRawRepository struct {
	raw              schema.RawWorkflow
	openErr          error
	rendered         schema.MigrationPreview
	renderErr        error
	compareErr       error
	comparisonCalls  int
	savedDraft       []byte
	savedExpectedRev schema.Revision
}

func (raw *schemaServiceRawRepository) OpenRawWorkflow(context.Context, string) (schema.RawWorkflow, error) {
	return raw.raw, raw.openErr
}

func (raw *schemaServiceRawRepository) RenderMigration(
	context.Context,
	schema.RawWorkflow,
	[]schema.Edit,
) (schema.MigrationPreview, error) {
	return raw.rendered, raw.renderErr
}

func (raw *schemaServiceRawRepository) CompareAndSave(
	_ context.Context,
	_ string,
	expected schema.Revision,
	draft []byte,
) (schema.Revision, error) {
	raw.comparisonCalls++
	raw.savedExpectedRev = expected
	raw.savedDraft = append([]byte(nil), draft...)
	if raw.compareErr != nil {
		return "", raw.compareErr
	}
	return schema.NewRevision(draft), nil
}

type schemaServiceExpressionValidator struct {
	calls int
}

func (validator *schemaServiceExpressionValidator) Compile(string) error {
	validator.calls++
	return nil
}

func TestSchemaServiceListsAndGetsBundledArtifactsAndReportsFailures(t *testing.T) {
	catalog, err := repository.NewEmbeddedSchemaCatalogue("0.14.0")
	require.NoError(t, err)
	service := &SchemaService{catalog: catalog}

	artifacts, err := service.ListSchemas(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, artifacts)
	assert.True(t, sort.SliceIsSorted(artifacts, func(i, j int) bool {
		return artifacts[i].Reference.Version.Compare(artifacts[j].Reference.Version) < 0
	}))

	first := artifacts[0]
	originalContent := append([]byte(nil), first.Content...)
	originalDigest := first.Digest
	first.Content[0] ^= 0xff

	got, err := service.GetSchema(context.Background(), first.Reference)
	require.NoError(t, err)
	assert.Equal(t, originalContent, got.Content)
	assert.Equal(t, originalDigest, got.Digest)
	require.NoError(t, got.VerifyDigest())
	got.Content[0] ^= 0xff

	again, err := service.GetSchema(context.Background(), first.Reference)
	require.NoError(t, err)
	assert.Equal(t, originalContent, again.Content)
	assert.Equal(t, originalDigest, again.Digest)

	unknown := repairSchemaReference(t, "99.0.0")
	_, err = service.GetSchema(context.Background(), unknown)
	require.Error(t, err)
	var unsupported *schema.UnsupportedVersionError
	assert.ErrorAs(t, err, &unsupported)

	sentinel := errors.New("catalog unavailable")
	failing := &SchemaService{catalog: &schemaServiceCatalogue{listErr: sentinel, getErr: sentinel}}
	_, err = failing.ListSchemas(context.Background())
	assert.ErrorIs(t, err, sentinel)
	assert.ErrorContains(t, err, "list schemas")
	_, err = failing.GetSchema(context.Background(), first.Reference)
	assert.ErrorIs(t, err, sentinel)
	assert.ErrorContains(t, err, "get schema "+first.Reference.String())
}

func TestPluginSchemaReportsMissingMetadata(t *testing.T) {
	reference := repairSchemaReference(t, "1.0.0")
	artifact, err := schema.NewArtifact(reference, "0.14.0", []byte(`{"type":"object"}`))
	require.NoError(t, err)
	raw := schema.NewRawWorkflow(
		"workflow.yaml", []byte("name: demo\n"), schema.NewRevision([]byte("source")), &reference, repairDocumentView{},
	)

	tests := []struct {
		name     string
		code     schema.DiagnosticCode
		wantCode domainerrors.ErrorCode
	}{
		{"absent", schema.DiagnosticCode(workflow.ErrPluginMetadataMissing), domainerrors.ErrorCodeUserSchemaPluginMetadataMissing},
		{"malformed", schema.DiagnosticCode(workflow.ErrPluginMetadataInvalid), domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid},
		{"incompatible", schema.DiagnosticCode(workflow.ErrPluginMetadataIncompatible), domainerrors.ErrorCodeUserSchemaPluginMetadataIncompatible},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			diagnostic := schema.Diagnostic{
				Path: "operations", Severity: schema.SeverityError, Code: test.code, Message: "safe metadata failure",
			}
			provider := &schemaServicePluginProvider{
				plugins: []schema.PluginSchema{{
					Provider: "release", PluginVersion: "1.2.3", Diagnostics: []schema.Diagnostic{diagnostic},
				}},
				diagnostics: []schema.Diagnostic{diagnostic},
			}
			workflows := NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{})
			workflows.SetPluginOperationProvider(provider)
			service, serviceErr := NewSchemaService(
				&schemaServiceCatalogue{artifacts: []schema.Artifact{artifact}},
				repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
					return schemaServiceWorkflow(reference, ""), nil, nil
				}),
				provider,
				&schemaServiceRawRepository{raw: raw},
				workflows,
			)
			require.NoError(t, serviceErr)

			plugins, diagnostics, discoveryErr := service.ListPluginSchemas(context.Background())
			require.NoError(t, discoveryErr)
			require.Len(t, plugins, 1)
			assert.Equal(t, []schema.Diagnostic{diagnostic}, diagnostics)

			_, openErr := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: raw.Path})
			require.Error(t, openErr)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, openErr, &structured)
			assert.Equal(t, test.wantCode, structured.Code)
			assert.Equal(t, 1, structured.ExitCode())
			assert.Zero(t, provider.executeCalls)
		})
	}
}

func TestHistoricalWorkflowValidationUsesDeclaredSchema(t *testing.T) {
	references := []schema.Reference{
		repairSchemaReference(t, "1.0.0"),
		repairSchemaReference(t, "1.1.0"),
		repairSchemaReference(t, "1.2.0"),
	}
	artifacts := make([]schema.Artifact, len(references))
	for i := range references {
		var err error
		artifacts[i], err = schema.NewArtifact(references[i], "0.14.0", []byte(fmt.Sprintf(`{"epoch":%d}`, i)))
		require.NoError(t, err)
	}

	t.Run("declared historical artifact applies defaults before shared validation", func(t *testing.T) {
		validator := &schemaServiceExpressionValidator{}
		raw := schema.NewRawWorkflow(
			"historical.yaml", []byte("legacy source"), schema.NewRevision([]byte("legacy source")),
			&references[0], repairDocumentView{},
		)
		var interpreted schema.Reference
		service, err := NewSchemaService(
			&schemaServiceCatalogue{artifacts: artifacts},
			repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				interpreted = artifact.Reference
				return schemaServiceWorkflow(artifact.Reference, "inputs.ready == true"), nil, nil
			}),
			&schemaServicePluginProvider{},
			&schemaServiceRawRepository{raw: raw},
			NewWorkflowService(nil, nil, nil, nil, validator),
		)
		require.NoError(t, err)

		opened, err := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: raw.Path})
		require.NoError(t, err)
		assert.Equal(t, references[0], interpreted)
		assert.Equal(t, references[0], opened.Resolution.Reference)
		assert.False(t, opened.Resolution.Inferred)
		assert.Positive(t, validator.calls, "the decoded aggregate must reach shared semantic validation")
	})

	t.Run("inference evaluates every exact artifact and selects only a full success", func(t *testing.T) {
		validator := &schemaServiceExpressionValidator{}
		raw := schema.NewRawWorkflow(
			"unversioned.yaml", []byte("legacy source"), schema.NewRevision([]byte("legacy source")), nil, repairDocumentView{},
		)
		var interpreted []schema.Reference
		service, err := NewSchemaService(
			&schemaServiceCatalogue{artifacts: artifacts},
			repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				interpreted = append(interpreted, artifact.Reference)
				switch artifact.Reference {
				case references[0]:
					return schemaServiceWorkflow(artifact.Reference, ""), []schema.Diagnostic{{
						Path: "legacy", Severity: schema.SeverityError, Code: "artifact_invalid", Message: "candidate rejected",
					}}, nil
				case references[1]:
					return &workflow.Workflow{Schema: &artifact.Reference, Name: "invalid", Initial: "missing"}, nil, nil
				default:
					return schemaServiceWorkflow(artifact.Reference, "inputs.ready == true"), nil, nil
				}
			}),
			&schemaServicePluginProvider{},
			&schemaServiceRawRepository{raw: raw},
			NewWorkflowService(nil, nil, nil, nil, validator),
		)
		require.NoError(t, err)

		opened, err := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: raw.Path})
		require.NoError(t, err)
		assert.Equal(t, references, interpreted)
		assert.Equal(t, references[2], opened.Resolution.Reference)
		assert.True(t, opened.Resolution.Inferred)
		assert.Equal(t, []schema.Reference{references[2]}, opened.Resolution.Candidates)
		assert.Contains(t, opened.Resolution.Diagnostics, schema.Diagnostic{
			Path: "legacy", Severity: schema.SeverityError, Code: "artifact_invalid", Message: "candidate rejected",
		})
		assert.Positive(t, validator.calls)
	})

	for _, test := range []struct {
		name        string
		successful  []schema.Reference
		wantMatches []schema.Reference
	}{
		{name: "zero full successes retain candidate diagnostics", successful: nil, wantMatches: []schema.Reference{}},
		{name: "multiple full successes remain ambiguous", successful: []schema.Reference{references[0], references[2]}, wantMatches: []schema.Reference{references[0], references[2]}},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := schema.NewRawWorkflow(
				"unversioned.yaml", []byte("legacy source"), schema.NewRevision([]byte("legacy source")), nil, repairDocumentView{},
			)
			var interpreted []schema.Reference
			service, err := NewSchemaService(
				&schemaServiceCatalogue{artifacts: artifacts},
				repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
					interpreted = append(interpreted, artifact.Reference)
					for _, success := range test.successful {
						if artifact.Reference == success {
							return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
						}
					}
					return nil, []schema.Diagnostic{{
						Path: "schema.version", Severity: schema.SeverityError, Code: "artifact_invalid", Message: "candidate rejected",
					}}, nil
				}),
				&schemaServicePluginProvider{},
				&schemaServiceRawRepository{raw: raw},
				NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
			)
			require.NoError(t, err)

			opened, openErr := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: raw.Path})
			require.Error(t, openErr)
			var ambiguous *schema.AmbiguousVersionError
			require.ErrorAs(t, openErr, &ambiguous)
			assert.Equal(t, test.wantMatches, ambiguous.Candidates)
			assert.Equal(t, references, interpreted, "every candidate must use its own artifact")
			assert.Len(t, opened.Resolution.Diagnostics, len(references)-len(test.successful))
			for _, diagnostic := range opened.Resolution.Diagnostics {
				assert.Equal(t, schema.DiagnosticCode("artifact_invalid"), diagnostic.Code)
			}
		})
	}
}

func TestMigrationSaveRequiresValidTargetAndCurrentRevision(t *testing.T) {
	source := repairSchemaReference(t, "1.0.0")
	target := repairSchemaReference(t, "1.1.0")
	unavailable := repairSchemaReference(t, "9.0.0")
	sourceArtifact, err := schema.NewArtifact(source, "0.6.0", []byte(`{"title":"source"}`))
	require.NoError(t, err)
	targetArtifact, err := schema.NewArtifact(target, "0.7.0", []byte(`{"title":"target"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("source"))
	baseRaw := schema.NewRawWorkflow("workflow.yaml", []byte("source"), revision, &source, repairDocumentView{})
	catalog := &schemaServiceCatalogue{artifacts: []schema.Artifact{sourceArtifact, targetArtifact}}

	newService := func(
		t *testing.T,
		raw schema.RawWorkflow,
		repository *schemaServiceRawRepository,
		interpreter repairInterpreter,
	) *SchemaService {
		t.Helper()
		repository.raw = raw
		service, serviceErr := NewSchemaService(
			catalog, interpreter, &schemaServicePluginProvider{}, repository,
			NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
		)
		require.NoError(t, serviceErr)
		return service
	}

	t.Run("real adapters open preview and save a workflow migration", func(t *testing.T) {
		workflowPath := filepath.Join(t.TempDir(), "workflow.yaml")
		sourceBytes := []byte(`schema:
  id: awf.workflow
  version: 1.1.0
name: real-adapter-migration
states:
  initial: done
  done:
    type: terminal
    status: success
`)
		require.NoError(t, os.WriteFile(workflowPath, sourceBytes, 0o600))

		realCatalogue, catalogueErr := repository.NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, catalogueErr)
		realService, serviceErr := NewSchemaService(
			realCatalogue,
			repository.NewYAMLWorkflowSchemaInterpreter(),
			&schemaServicePluginProvider{},
			repository.NewRawYAMLWorkflowRepository(),
			NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
		)
		require.NoError(t, serviceErr)

		realSource := repairSchemaReference(t, "1.1.0")
		realTarget := repairSchemaReference(t, "1.2.0")
		opened, openErr := realService.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: workflowPath})
		require.NoError(t, openErr)
		assert.Equal(t, realSource, opened.Resolution.Reference)
		assert.Equal(t, schema.NewRevision(sourceBytes), opened.Raw.Revision)

		preview, previewErr := realService.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{
			Path: workflowPath, Target: realTarget,
		})
		require.NoError(t, previewErr)
		assert.Equal(t, []schema.Reference{realSource, realTarget}, preview.Path)
		assert.Equal(t, opened.Raw.Revision, preview.Revision)
		assert.NotEmpty(t, preview.Diff)
		assert.Contains(t, string(preview.Draft), "version: 1.2.0")

		saved, saveErr := realService.SaveMigration(context.Background(), ports.MigrationSaveRequest{
			Path: workflowPath, Target: realTarget, ExpectedRevision: opened.Raw.Revision, Draft: preview.Draft,
		})
		require.NoError(t, saveErr)
		assert.Equal(t, realTarget, saved.Reference)
		assert.Equal(t, schema.NewRevision(preview.Draft), saved.Revision)
		persisted, readErr := os.ReadFile(workflowPath)
		require.NoError(t, readErr)
		assert.Equal(t, preview.Draft, persisted)
	})

	t.Run("valid caller edit adding requires is saved after exact target validation", func(t *testing.T) {
		rawRepository := &schemaServiceRawRepository{
			rendered: schema.NewMigrationPreview(source, target, []schema.Reference{source, target}, revision, []byte("rendered"), "diff", nil),
		}
		var interpreted []schema.Reference
		service := newService(t, baseRaw, rawRepository, repairInterpreter(func(
			_ context.Context, artifact schema.Artifact, _ string, draft []byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			interpreted = append(interpreted, artifact.Reference)
			decoded := schemaServiceWorkflow(artifact.Reference, "")
			if string(draft) == "edited with requires" {
				decoded.Requires.Plugins = map[string]string{"release": ">=1.0.0"}
			}
			return decoded, nil, nil
		}))

		preview, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{
			Path: baseRaw.Path, Target: target,
		})
		require.NoError(t, previewErr)
		assert.Equal(t, []byte("rendered"), preview.Draft)
		assert.Equal(t, []schema.Reference{source, target}, preview.Path)
		assert.Zero(t, rawRepository.comparisonCalls)

		result, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
			Path: baseRaw.Path, Target: target, ExpectedRevision: revision, Draft: []byte("edited with requires"),
		})
		require.NoError(t, saveErr)
		assert.Equal(t, target, result.Reference)
		assert.Equal(t, []byte("edited with requires"), rawRepository.savedDraft)
		assert.Equal(t, revision, rawRepository.savedExpectedRev)
		assert.Contains(t, interpreted, source)
		assert.Contains(t, interpreted, target)
	})

	t.Run("preview returns artifact diagnostics without persistence", func(t *testing.T) {
		renderDiagnostic := schema.Diagnostic{Path: "steps.old", Severity: schema.SeverityWarning, Code: "deprecated", Message: "retained"}
		artifactDiagnostic := schema.Diagnostic{Path: "requires", Severity: schema.SeverityError, Code: "invalid", Message: "invalid target"}
		rawRepository := &schemaServiceRawRepository{
			rendered: schema.NewMigrationPreview(source, target, []schema.Reference{source, target}, revision, []byte("rendered"), "diff", []schema.Diagnostic{renderDiagnostic}),
		}
		service := newService(t, baseRaw, rawRepository, repairInterpreter(func(
			_ context.Context, artifact schema.Artifact, _ string, _ []byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			if artifact.Reference == target {
				return nil, []schema.Diagnostic{artifactDiagnostic}, nil
			}
			return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
		}))

		preview, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{Path: baseRaw.Path, Target: target})
		require.NoError(t, previewErr)
		assert.Equal(t, []byte("rendered"), preview.Draft)
		assert.Equal(t, "diff", preview.Diff)
		assert.Contains(t, preview.Diagnostics, renderDiagnostic)
		assert.Contains(t, preview.Diagnostics, artifactDiagnostic)
		assert.Zero(t, rawRepository.comparisonCalls)
	})

	t.Run("preview preserves manual conflict source and identity path", func(t *testing.T) {
		manualDiagnostic := schema.Diagnostic{
			Path: "steps.deploy", Severity: schema.SeverityError,
			Code: schema.DiagnosticCode(workflow.ErrSchemaManualResolutionRequired), Message: "manual resolution required",
		}
		rawRepository := &schemaServiceRawRepository{renderErr: &schema.ManualResolutionError{Diagnostic: manualDiagnostic}}
		service := newService(t, baseRaw, rawRepository, repairInterpreter(func(
			_ context.Context, artifact schema.Artifact, _ string, _ []byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
		}))

		preview, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{Path: baseRaw.Path, Target: source})
		require.NoError(t, previewErr)
		assert.Equal(t, baseRaw.Bytes, preview.Draft)
		assert.Empty(t, preview.Diff)
		assert.Equal(t, []schema.Reference{source}, preview.Path)
		assert.Contains(t, preview.Diagnostics, manualDiagnostic)
		assert.Zero(t, rawRepository.comparisonCalls)
	})

	for _, test := range []struct {
		name     string
		raw      schema.RawWorkflow
		target   schema.Reference
		catalog  *schemaServiceCatalogue
		wantCode domainerrors.ErrorCode
	}{
		{
			name: "unresolved source", target: target,
			raw:     schema.NewRawWorkflow(baseRaw.Path, baseRaw.Bytes, revision, &unavailable, repairDocumentView{}),
			catalog: catalog, wantCode: domainerrors.ErrorCodeUserSchemaUnsupportedVersion,
		},
		{name: "unavailable path", raw: baseRaw, target: unavailable, catalog: catalog, wantCode: domainerrors.ErrorCodeUserSchemaMigrationUnavailable},
		{
			name: "catalog failure", raw: baseRaw, target: target,
			catalog:  &schemaServiceCatalogue{artifacts: []schema.Artifact{sourceArtifact, targetArtifact}, getErr: &schema.UnsupportedVersionError{Reference: source}},
			wantCode: domainerrors.ErrorCodeUserSchemaUnsupportedVersion,
		},
	} {
		t.Run("preview fails when no preview can be produced: "+test.name, func(t *testing.T) {
			rawRepository := &schemaServiceRawRepository{raw: test.raw}
			service, serviceErr := NewSchemaService(
				test.catalog,
				repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
					return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
				}),
				&schemaServicePluginProvider{}, rawRepository,
				NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
			)
			require.NoError(t, serviceErr)

			_, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{Path: test.raw.Path, Target: test.target})
			require.Error(t, previewErr)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, previewErr, &structured)
			assert.Equal(t, test.wantCode, structured.Code)
			assert.Zero(t, rawRepository.comparisonCalls)
			assert.Nil(t, rawRepository.savedDraft)
		})
	}

	tests := []struct {
		name        string
		raw         schema.RawWorkflow
		target      schema.Reference
		expected    schema.Revision
		interpreter repairInterpreter
		wantCode    domainerrors.ErrorCode
	}{
		{
			name: "artifact-invalid edited draft", raw: baseRaw, target: target, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, draft []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				if artifact.Reference == target && string(draft) == "edited" {
					return nil, []schema.Diagnostic{{Path: "requires", Severity: schema.SeverityError, Code: "invalid", Message: "invalid edit"}}, nil
				}
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeWorkflowValidationInvalidSchema,
		},
		{
			name: "shared-validator-invalid edited draft", raw: baseRaw, target: target, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, draft []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				if artifact.Reference == target && string(draft) == "edited" {
					return &workflow.Workflow{Schema: &target, Name: "invalid", Initial: "missing"}, nil, nil
				}
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeWorkflowValidationInvalidSchema,
		},
		{
			name: "target interpreter permission failure", raw: baseRaw, target: target, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, path string, draft []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				if artifact.Reference == target && string(draft) == "edited" {
					return nil, nil, &os.PathError{Op: "read", Path: path, Err: os.ErrPermission}
				}
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeSystemIOPermissionDenied,
		},
		{
			name: "unavailable migration path", raw: baseRaw, target: unavailable, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeUserSchemaMigrationUnavailable,
		},
		{
			name: "stale before planning", raw: baseRaw, target: target, expected: schema.NewRevision([]byte("stale")),
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeUserSchemaStaleRevision,
		},
		{
			name: "manual conflict remains blocking despite edited draft",
			raw: schema.NewRawWorkflow(
				baseRaw.Path, baseRaw.Bytes, revision, &source,
				repairMapDocumentView{"states": map[string]any{"agent": map[string]any{"initial_prompt": "old", "prompt": "new"}}},
			),
			target: target, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeUserSchemaManualResolutionRequired,
		},
		{
			name: "target draft declaring another schema", raw: baseRaw, target: target, expected: revision,
			interpreter: repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
				if artifact.Reference == target {
					return schemaServiceWorkflow(source, ""), nil, nil
				}
				return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
			}),
			wantCode: domainerrors.ErrorCodeWorkflowValidationInvalidSchema,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawRepository := &schemaServiceRawRepository{}
			service := newService(t, test.raw, rawRepository, test.interpreter)
			_, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
				Path: test.raw.Path, Target: test.target, ExpectedRevision: test.expected, Draft: []byte("edited"),
			})
			require.Error(t, saveErr)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, saveErr, &structured)
			assert.Equal(t, test.wantCode, structured.Code)
			assert.Zero(t, rawRepository.comparisonCalls)
			assert.Nil(t, rawRepository.savedDraft)
		})
	}

	t.Run("final comparison detects a stale change", func(t *testing.T) {
		stale := &schema.StaleRevisionError{Expected: revision, Actual: schema.NewRevision([]byte("changed"))}
		rawRepository := &schemaServiceRawRepository{compareErr: stale}
		service := newService(t, baseRaw, rawRepository, repairInterpreter(func(
			_ context.Context, artifact schema.Artifact, _ string, _ []byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
		}))

		_, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
			Path: baseRaw.Path, Target: target, ExpectedRevision: revision, Draft: []byte("edited"),
		})
		require.ErrorIs(t, saveErr, stale)
		var structured *domainerrors.StructuredError
		require.ErrorAs(t, saveErr, &structured)
		assert.Equal(t, domainerrors.ErrorCodeUserSchemaStaleRevision, structured.Code)
		assert.Equal(t, 1, rawRepository.comparisonCalls)
	})
}

func TestNewSchemaServiceRejectsNilDependencies(t *testing.T) {
	validCatalogue := &schemaServiceCatalogue{}
	validInterpreter := repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
		return &workflow.Workflow{}, nil, nil
	})
	validPlugins := &schemaServicePluginProvider{}
	validRaw := &schemaServiceRawRepository{}
	validWorkflows := NewWorkflowService(nil, nil, nil, nil, nil)

	tests := []struct {
		name        string
		catalog     ports.SchemaCatalogue
		interpreter ports.WorkflowSchemaInterpreter
		plugins     ports.PluginSchemaProvider
		raw         ports.RawWorkflowRepository
		workflows   *WorkflowService
		message     string
	}{
		//nolint:misspell // The frozen constructor contract requires the exact user-facing message.
		{"nil_catalogue", nil, validInterpreter, validPlugins, validRaw, validWorkflows, "schema service requires schema catalogue"},
		{"nil_interpreter", validCatalogue, nil, validPlugins, validRaw, validWorkflows, "schema service requires workflow schema interpreter"},
		{"nil_plugin_provider", validCatalogue, validInterpreter, nil, validRaw, validWorkflows, "schema service requires plugin schema provider"},
		{"nil_raw_repository", validCatalogue, validInterpreter, validPlugins, nil, validWorkflows, "schema service requires raw workflow repository"},
		{"nil_workflow_service", validCatalogue, validInterpreter, validPlugins, validRaw, nil, "schema service requires workflow service"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, err := NewSchemaService(
				test.catalog, test.interpreter, test.plugins, test.raw, test.workflows,
			)
			assert.Nil(t, service)
			require.Error(t, err)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, err, &structured)
			assert.Equal(t, domainerrors.ErrorCodeUserInputValidationFailed, structured.Code)
			assert.Equal(t, 1, structured.ExitCode())
			assert.Equal(t, test.message, structured.Message)
		})
	}
}

func TestSchemaServicePreservesPortErrorIdentity(t *testing.T) {
	source := repairSchemaReference(t, "1.0.0")
	target := repairSchemaReference(t, "1.1.0")
	sourceArtifact, err := schema.NewArtifact(source, "0.6.0", []byte(`{"title":"source"}`))
	require.NoError(t, err)
	targetArtifact, err := schema.NewArtifact(target, "0.7.0", []byte(`{"title":"target"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("source"))
	rawWorkflow := schema.NewRawWorkflow("fixtures/./workflow.yaml", []byte("source"), revision, &source, repairDocumentView{})

	type portFailure struct {
		name    string
		context string
		invoke  func(error) error
	}
	newBaseline := func() (*schemaServiceCatalogue, *schemaServicePluginProvider, *schemaServiceRawRepository, repairInterpreter) {
		catalog := &schemaServiceCatalogue{artifacts: []schema.Artifact{sourceArtifact, targetArtifact}}
		plugins := &schemaServicePluginProvider{}
		raw := &schemaServiceRawRepository{raw: rawWorkflow}
		interpreter := repairInterpreter(func(_ context.Context, artifact schema.Artifact, _ string, _ []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
			return schemaServiceWorkflow(artifact.Reference, ""), nil, nil
		})
		return catalog, plugins, raw, interpreter
	}
	newService := func(
		catalog ports.SchemaCatalogue,
		interpreter ports.WorkflowSchemaInterpreter,
		plugins ports.PluginSchemaProvider,
		raw ports.RawWorkflowRepository,
	) *SchemaService {
		service, serviceErr := NewSchemaService(
			catalog, interpreter, plugins, raw,
			NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
		)
		require.NoError(t, serviceErr)
		return service
	}

	failures := []portFailure{
		{
			name: "catalog list", context: "list schemas",
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				catalog.listErr = sentinel
				_, callErr := newService(catalog, interpreter, plugins, raw).ListSchemas(context.Background())
				return callErr
			},
		},
		{
			name: "catalog get", context: "get schema " + source.String(),
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				catalog.getErr = sentinel
				_, callErr := newService(catalog, interpreter, plugins, raw).GetSchema(context.Background(), source)
				return callErr
			},
		},
		{
			name: "interpreter", context: "interpret workflow " + filepath.Clean(rawWorkflow.Path) + " with " + source.String(),
			invoke: func(sentinel error) error {
				catalog, plugins, raw, _ := newBaseline()
				interpreter := repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
					return nil, nil, sentinel
				})
				_, callErr := newService(catalog, interpreter, plugins, raw).OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: rawWorkflow.Path})
				return callErr
			},
		},
		{
			name: "plugin provider", context: "list plugin schemas",
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				plugins.err = sentinel
				_, _, callErr := newService(catalog, interpreter, plugins, raw).ListPluginSchemas(context.Background())
				return callErr
			},
		},
		{
			name: "raw open", context: "open workflow " + filepath.Clean(rawWorkflow.Path),
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				raw.openErr = sentinel
				_, callErr := newService(catalog, interpreter, plugins, raw).OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: rawWorkflow.Path})
				return callErr
			},
		},
		{
			name: "render", context: "render migration for " + filepath.Clean(rawWorkflow.Path),
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				raw.renderErr = sentinel
				_, callErr := newService(catalog, interpreter, plugins, raw).PreviewMigration(context.Background(), ports.MigrationPreviewRequest{Path: rawWorkflow.Path, Target: target})
				return callErr
			},
		},
		{
			name: "compare and save", context: "save migration for " + filepath.Clean(rawWorkflow.Path),
			invoke: func(sentinel error) error {
				catalog, plugins, raw, interpreter := newBaseline()
				raw.compareErr = sentinel
				_, callErr := newService(catalog, interpreter, plugins, raw).SaveMigration(context.Background(), ports.MigrationSaveRequest{
					Path: rawWorkflow.Path, Target: target, ExpectedRevision: revision, Draft: []byte("edited"),
				})
				return callErr
			},
		},
	}

	for _, failure := range failures {
		t.Run(failure.name, func(t *testing.T) {
			const confidential = "fixture-secret-raw-draft-default-example-plugin-config"
			sentinel := &typedSentinel{value: confidential}
			callErr := failure.invoke(sentinel)
			require.Error(t, callErr)
			assert.ErrorIs(t, callErr, sentinel)
			var typed *typedSentinel
			assert.ErrorAs(t, callErr, &typed)
			assert.ErrorContains(t, callErr, failure.context)
			assert.Equal(t, 1, strings.Count(callErr.Error(), failure.context), "the operation context must wrap the port failure exactly once")
			var structured *domainerrors.StructuredError
			if errors.As(callErr, &structured) {
				assert.NotContains(t, fmt.Sprint(structured.Details), confidential)
				for _, forbidden := range []string{"raw", "bytes", "draft", "examples", "defaults", "plugin_configuration"} {
					assert.NotContains(t, structured.Details, forbidden)
				}
			}
		})
	}

	t.Run("declared source preserves structured plugin provider code", func(t *testing.T) {
		catalog, plugins, raw, interpreter := newBaseline()
		permissionErr := domainerrors.NewStructuredError(
			domainerrors.ErrorCodeSystemIOPermissionDenied,
			"plugin schema metadata is unavailable",
			nil,
			os.ErrPermission,
		)
		plugins.err = permissionErr

		_, callErr := newService(catalog, interpreter, plugins, raw).OpenWorkflow(
			context.Background(),
			ports.SchemaOpenRequest{Path: rawWorkflow.Path},
		)

		require.Error(t, callErr)
		assert.ErrorIs(t, callErr, permissionErr)
		var structured *domainerrors.StructuredError
		require.ErrorAs(t, callErr, &structured)
		assert.Equal(t, domainerrors.ErrorCodeSystemIOPermissionDenied, structured.Code)
	})

	t.Run("declared source classifies raw interpreter permission error", func(t *testing.T) {
		catalog, plugins, raw, _ := newBaseline()
		permissionErr := &os.PathError{Op: "read", Path: rawWorkflow.Path, Err: os.ErrPermission}
		interpreter := repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
			return nil, nil, permissionErr
		})

		_, callErr := newService(catalog, interpreter, plugins, raw).OpenWorkflow(
			context.Background(),
			ports.SchemaOpenRequest{Path: rawWorkflow.Path},
		)

		require.Error(t, callErr)
		assert.ErrorIs(t, callErr, permissionErr)
		var structured *domainerrors.StructuredError
		require.ErrorAs(t, callErr, &structured)
		assert.Equal(t, domainerrors.ErrorCodeSystemIOPermissionDenied, structured.Code)
	})
}

func TestSchemaServiceRedactsPluginSchemaProviderFailures(t *testing.T) {
	const confidential = "transport detail containing plugin configuration"
	cause := &typedSentinel{value: confidential}
	plugins := &schemaServicePluginProvider{err: cause}
	service, err := NewSchemaService(
		&schemaServiceCatalogue{},
		repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
			return nil, nil, nil
		}),
		plugins,
		&schemaServiceRawRepository{},
		NewWorkflowService(nil, nil, nil, nil, &schemaServiceExpressionValidator{}),
	)
	require.NoError(t, err)

	_, _, err = service.ListPluginSchemas(context.Background())

	require.EqualError(t, err, "list plugin schemas: plugin schema metadata inspection failed")
	assert.NotContains(t, err.Error(), confidential)
	assert.ErrorIs(t, err, cause)
	var typed *typedSentinel
	assert.ErrorAs(t, err, &typed)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid, structured.Code)
	assert.Equal(t, map[string]any{"operation": "list_plugins"}, structured.Details)
}

type typedSentinel struct{ value string }

func (sentinel *typedSentinel) Error() string { return sentinel.value }

func schemaServiceWorkflow(reference schema.Reference, expression string) *workflow.Workflow {
	transitions := workflow.Transitions(nil)
	if expression != "" {
		transitions = workflow.Transitions{{When: expression, Goto: "done"}, {Goto: "done"}}
	}
	return &workflow.Workflow{
		Name: "demo", Schema: &reference, Initial: "start",
		Requires: workflow.Requirements{Plugins: map[string]string{"release": ">=1.0.0"}},
		Steps: map[string]*workflow.Step{
			"start": {
				Name: "start", Type: workflow.StepTypeCommand, Command: "true", OnSuccess: "done", Transitions: transitions,
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
		},
	}
}
