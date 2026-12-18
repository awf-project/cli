package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type repairSchemaCatalog struct {
	artifact  schema.Artifact
	artifacts map[schema.Reference]schema.Artifact
	err       error
}

func (catalog *repairSchemaCatalog) ListSchemas(context.Context) ([]schema.Artifact, error) {
	if catalog.err != nil {
		return nil, catalog.err
	}
	return []schema.Artifact{catalog.artifact}, nil
}

func (catalog *repairSchemaCatalog) GetSchema(
	_ context.Context,
	reference schema.Reference,
) (schema.Artifact, error) {
	if artifact, ok := catalog.artifacts[reference]; ok {
		return artifact, catalog.err
	}
	return catalog.artifact, catalog.err
}

type repairInterpreter func(
	context.Context,
	schema.Artifact,
	string,
	[]byte,
) (*workflow.Workflow, []schema.Diagnostic, error)

func (interpreter repairInterpreter) ValidateAndDecodeWorkflow(
	ctx context.Context,
	artifact schema.Artifact,
	path string,
	source []byte,
) (*workflow.Workflow, []schema.Diagnostic, error) {
	return interpreter(ctx, artifact, path, source)
}

type repairPluginProvider struct {
	plugins     []schema.PluginSchema
	diagnostics []schema.Diagnostic
	err         error
}

func (provider *repairPluginProvider) ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	return provider.plugins, provider.diagnostics, provider.err
}

type repairRawRepository struct {
	raw          schema.RawWorkflow
	openErr      error
	saveErr      error
	savedDraft   []byte
	saveRevision schema.Revision
	rendered     schema.MigrationPreview
	renderErr    error
	renderEdits  []schema.Edit
}

var _ ports.SchemaFacade = (*SchemaService)(nil)

func (repository *repairRawRepository) OpenRawWorkflow(context.Context, string) (schema.RawWorkflow, error) {
	return repository.raw, repository.openErr
}

func (repository *repairRawRepository) RenderMigration(
	_ context.Context,
	_ schema.RawWorkflow,
	edits []schema.Edit,
) (schema.MigrationPreview, error) {
	repository.renderEdits = append([]schema.Edit(nil), edits...)
	return repository.rendered, repository.renderErr
}

func (repository *repairRawRepository) CompareAndSave(
	_ context.Context,
	_ string,
	_ schema.Revision,
	draft []byte,
) (schema.Revision, error) {
	repository.savedDraft = append([]byte(nil), draft...)
	return repository.saveRevision, repository.saveErr
}

func TestSchemaServiceRepairInterpreterPipeline(t *testing.T) {
	reference := repairSchemaReference(t, "1.0.0")
	artifact, err := schema.NewArtifact(reference, "0.13.1", []byte(`{"type":"object"}`))
	require.NoError(t, err)
	path := filepath.Clean("fixtures/./workflow.yaml")
	source := []byte("name: demo\n")
	decoded := &workflow.Workflow{}
	diagnostics := []schema.Diagnostic{
		{Path: "schema.version", Severity: schema.SeverityWarning, Code: "deprecated", Message: "old"},
		{Path: "steps.deploy", Severity: schema.SeverityError, Code: "invalid_step", Message: "invalid"},
	}

	calls := 0
	interpreter := repairInterpreter(func(
		_ context.Context,
		gotArtifact schema.Artifact,
		gotPath string,
		gotSource []byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		calls++
		assert.Equal(t, artifact, gotArtifact)
		assert.Equal(t, path, gotPath)
		assert.Equal(t, source, gotSource)
		gotSource[0] = 'X'
		return decoded, diagnostics, nil
	})
	service := &SchemaService{
		interpreter: interpreter,
		workflows:   NewWorkflowService(nil, nil, nil, nil, repairExpressionValidator{}),
	}

	gotWorkflow, gotDiagnostics, err := service.interpretAndValidate(
		context.Background(), &artifact, path, source, ports.ValidateOptions{},
	)
	require.NoError(t, err)
	assert.Same(t, decoded, gotWorkflow)
	assert.Equal(t, diagnostics, gotDiagnostics)
	assert.Equal(t, []byte("name: demo\n"), source, "the interpreter must not own caller bytes")
	assert.Equal(t, 1, calls)

	parserErr := errors.New("parse artifact")
	service.interpreter = repairInterpreter(func(
		context.Context,
		schema.Artifact,
		string,
		[]byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		return nil, diagnostics[:1], parserErr
	})
	_, gotDiagnostics, err = service.interpretAndValidate(
		context.Background(), &artifact, path, source, ports.ValidateOptions{},
	)
	require.ErrorIs(t, err, parserErr)
	assert.Equal(t, diagnostics[:1], gotDiagnostics)

	service.interpreter = repairInterpreter(func(
		context.Context,
		schema.Artifact,
		string,
		[]byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		return decoded, diagnostics[:1], nil
	})
	_, _, err = service.interpretAndValidate(
		context.Background(), &artifact, path, source, ports.ValidateOptions{},
	)
	require.Error(t, err, "warning-only artifacts must reach shared semantic validation")
}

func TestSchemaServiceRepairCopiesAndRawOnError(t *testing.T) {
	reference := repairSchemaReference(t, "1.0.0")
	artifact, err := schema.NewArtifact(reference, "0.13.1", []byte(`{"type":"object"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("original"))
	raw := schema.NewRawWorkflow(
		"workflow.yaml", []byte("original"), revision, &reference, repairDocumentView{},
	)
	interpretErr := &schema.UnsupportedVersionError{Reference: reference}
	repository := &repairRawRepository{raw: raw, saveRevision: schema.NewRevision([]byte("saved"))}
	service, err := NewSchemaService(
		&repairSchemaCatalog{artifact: artifact},
		repairInterpreter(func(
			context.Context,
			schema.Artifact,
			string,
			[]byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			return nil, nil, interpretErr
		}),
		&repairPluginProvider{},
		repository,
		NewWorkflowService(nil, nil, nil, nil, nil),
	)
	require.NoError(t, err)

	opened, err := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: "workflow.yaml"})
	require.ErrorIs(t, err, interpretErr)
	assert.Equal(t, revision, opened.Raw.Revision)
	assert.Equal(t, []byte("original"), opened.Raw.Bytes)
	opened.Raw.Bytes[0] = 'X'
	assert.Equal(t, []byte("original"), repository.raw.Bytes)

	service.interpreter = repairInterpreter(func(
		_ context.Context,
		_ schema.Artifact,
		_ string,
		draft []byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		draft[0] = 'X'
		return &workflow.Workflow{}, []schema.Diagnostic{{
			Path: "schema.version", Severity: schema.SeverityError, Code: "invalid_target", Message: "invalid",
		}}, nil
	})
	draft := []byte("edited")
	_, err = service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
		Path: "workflow.yaml", Target: reference, ExpectedRevision: revision, Draft: draft,
	})
	require.Error(t, err)
	assert.Equal(t, []byte("edited"), draft)
	assert.Nil(t, repository.savedDraft, "artifact-invalid drafts must not be persisted")

	service.interpreter = repairInterpreter(func(
		_ context.Context,
		_ schema.Artifact,
		_ string,
		draft []byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		draft[0] = 'X'
		return &workflow.Workflow{Schema: &reference}, nil, nil
	})
	_, err = service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
		Path: "workflow.yaml", Target: reference, ExpectedRevision: revision, Draft: draft,
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("edited"), draft)
	assert.Equal(t, []byte("edited"), repository.savedDraft)
}

func TestSchemaServiceSaveMigrationRejectsInvalidOrConflictingSource(t *testing.T) {
	sourceReference := repairSchemaReference(t, "1.0.0")
	targetReference := repairSchemaReference(t, "1.1.0")
	sourceArtifact, err := schema.NewArtifact(sourceReference, "0.6.0", []byte(`{"type":"object"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("source"))

	tests := []struct {
		name              string
		view              schema.DocumentView
		sourceDiagnostics []schema.Diagnostic
		wantCode          domainerrors.ErrorCode
	}{
		{
			name: "artifact-invalid source",
			view: repairDocumentView{},
			sourceDiagnostics: []schema.Diagnostic{{
				Path: "states.deploy.type", Severity: schema.SeverityError,
				Code: "source_schema_invalid", Message: "source does not match its declared artifact",
			}},
			wantCode: domainerrors.ErrorCodeWorkflowValidationInvalidSchema,
		},
		{
			name: "manual source conflict",
			view: repairMapDocumentView{"states": map[string]any{
				"deploy": map[string]any{"initial_prompt": "legacy", "prompt": "current"},
			}},
			wantCode: domainerrors.ErrorCodeUserSchemaManualResolutionRequired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := schema.NewRawWorkflow(
				"workflow.yaml", []byte("source"), revision, &sourceReference, tt.view,
			)
			repository := &repairRawRepository{raw: raw}
			var interpreted []schema.Reference
			service, serviceErr := NewSchemaService(
				&repairSchemaCatalog{artifact: sourceArtifact},
				repairInterpreter(func(
					_ context.Context,
					artifact schema.Artifact,
					_ string,
					_ []byte,
				) (*workflow.Workflow, []schema.Diagnostic, error) {
					interpreted = append(interpreted, artifact.Reference)
					return &workflow.Workflow{Schema: &sourceReference}, tt.sourceDiagnostics, nil
				}),
				&repairPluginProvider{},
				repository,
				NewWorkflowService(nil, nil, nil, nil, nil),
			)
			require.NoError(t, serviceErr)

			_, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
				Path: "workflow.yaml", Target: targetReference, ExpectedRevision: revision,
				Draft: []byte("valid target draft"),
			})

			require.Error(t, saveErr)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, saveErr, &structured)
			assert.Equal(t, tt.wantCode, structured.Code)
			assert.Equal(t, []schema.Reference{sourceReference}, interpreted,
				"the exact source artifact must be interpreted before any target draft")
			assert.Nil(t, repository.savedDraft, "an invalid or conflicting source must never be persisted")
		})
	}
}

func TestSchemaServiceMigrationInterpretsExactSourceAndTargetArtifacts(t *testing.T) {
	sourceReference := repairSchemaReference(t, "1.0.0")
	targetReference := repairSchemaReference(t, "1.1.0")
	sourceArtifact, err := schema.NewArtifact(sourceReference, "0.6.0", []byte(`{"title":"source"}`))
	require.NoError(t, err)
	targetArtifact, err := schema.NewArtifact(targetReference, "0.7.0", []byte(`{"title":"target"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("source"))
	raw := schema.NewRawWorkflow(
		"workflow.yaml", []byte("source"), revision, &sourceReference, repairDocumentView{},
	)
	catalog := &repairSchemaCatalog{artifacts: map[schema.Reference]schema.Artifact{
		sourceReference: sourceArtifact,
		targetReference: targetArtifact,
	}}

	t.Run("preview interprets the opened source and rendered draft", func(t *testing.T) {
		repository := &repairRawRepository{
			raw: raw,
			rendered: schema.NewMigrationPreview(
				sourceReference, targetReference, nil, revision, []byte("rendered"), "diff", nil,
			),
		}
		var interpreted []schema.Reference
		var interpretedBytes [][]byte
		service, serviceErr := NewSchemaService(
			catalog,
			repairInterpreter(func(
				_ context.Context,
				artifact schema.Artifact,
				_ string,
				source []byte,
			) (*workflow.Workflow, []schema.Diagnostic, error) {
				interpreted = append(interpreted, artifact.Reference)
				interpretedBytes = append(interpretedBytes, append([]byte(nil), source...))
				reference := artifact.Reference
				return &workflow.Workflow{Schema: &reference}, nil, nil
			}),
			&repairPluginProvider{},
			repository,
			NewWorkflowService(nil, nil, nil, nil, nil),
		)
		require.NoError(t, serviceErr)

		preview, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{
			Path: raw.Path, Target: targetReference,
		})

		require.NoError(t, previewErr)
		assert.Equal(t, []schema.Reference{sourceReference, targetReference}, interpreted)
		assert.Equal(t, [][]byte{[]byte("source"), []byte("rendered")}, interpretedBytes)
		assert.Equal(t, []schema.Reference{sourceReference, targetReference}, preview.Path)
		assert.Equal(t, []byte("rendered"), preview.Draft)
		assert.Equal(t, "diff", preview.Diff)
		assert.Nil(t, repository.savedDraft, "preview must not persist")
		require.NotEmpty(t, repository.renderEdits)
		assert.Equal(t, "schema.version", repository.renderEdits[len(repository.renderEdits)-1].Path)
	})

	t.Run("save interprets source before the caller-edited target draft", func(t *testing.T) {
		repository := &repairRawRepository{
			raw: raw, saveRevision: schema.NewRevision([]byte("caller-edited")),
		}
		var interpreted []schema.Reference
		var interpretedBytes [][]byte
		service, serviceErr := NewSchemaService(
			catalog,
			repairInterpreter(func(
				_ context.Context,
				artifact schema.Artifact,
				_ string,
				source []byte,
			) (*workflow.Workflow, []schema.Diagnostic, error) {
				interpreted = append(interpreted, artifact.Reference)
				interpretedBytes = append(interpretedBytes, append([]byte(nil), source...))
				reference := artifact.Reference
				return &workflow.Workflow{Schema: &reference}, nil, nil
			}),
			&repairPluginProvider{},
			repository,
			NewWorkflowService(nil, nil, nil, nil, nil),
		)
		require.NoError(t, serviceErr)

		_, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
			Path: raw.Path, Target: targetReference, ExpectedRevision: revision, Draft: []byte("caller-edited"),
		})

		require.NoError(t, saveErr)
		assert.Equal(t, []schema.Reference{sourceReference, targetReference}, interpreted)
		assert.Equal(t, [][]byte{[]byte("source"), []byte("caller-edited")}, interpretedBytes)
		assert.Equal(t, []byte("caller-edited"), repository.savedDraft)
	})
}

func TestSchemaServiceMigrationRedactsSemanticValidationValues(t *testing.T) {
	sourceReference := repairSchemaReference(t, "1.0.0")
	targetReference := repairSchemaReference(t, "1.1.0")
	sourceArtifact, err := schema.NewArtifact(sourceReference, "0.6.0", []byte(`{"title":"source"}`))
	require.NoError(t, err)
	targetArtifact, err := schema.NewArtifact(targetReference, "0.7.0", []byte(`{"title":"target"}`))
	require.NoError(t, err)
	revision := schema.NewRevision([]byte("source"))
	raw := schema.NewRawWorkflow(
		"workflow.yaml", []byte("source"), revision, &sourceReference, repairDocumentView{},
	)
	const confidentialRole = "../../confidential-role"
	catalog := &repairSchemaCatalog{artifacts: map[schema.Reference]schema.Artifact{
		sourceReference: sourceArtifact,
		targetReference: targetArtifact,
	}}
	repository := &repairRawRepository{
		raw: raw,
		rendered: schema.NewMigrationPreview(
			sourceReference, targetReference, nil, revision, []byte("rendered"), "diff", nil,
		),
	}
	interpreter := repairInterpreter(func(
		_ context.Context,
		artifact schema.Artifact,
		_ string,
		_ []byte,
	) (*workflow.Workflow, []schema.Diagnostic, error) {
		role := ""
		if artifact.Reference == targetReference {
			role = confidentialRole
		}
		return repairAgentWorkflow(artifact.Reference, role), nil, nil
	})
	service, err := NewSchemaService(
		catalog,
		interpreter,
		&repairPluginProvider{},
		repository,
		NewWorkflowService(nil, nil, nil, nil, repairExpressionValidator{}),
	)
	require.NoError(t, err)

	preview, previewErr := service.PreviewMigration(context.Background(), ports.MigrationPreviewRequest{
		Path: raw.Path, Target: targetReference,
	})
	require.NoError(t, previewErr)
	require.NotEmpty(t, preview.Diagnostics)
	for i := range preview.Diagnostics {
		assert.NotContains(t, preview.Diagnostics[i].Message, confidentialRole)
		assert.NotContains(t, preview.Diagnostics[i].ManualAction, confidentialRole)
	}

	_, saveErr := service.SaveMigration(context.Background(), ports.MigrationSaveRequest{
		Path: raw.Path, Target: targetReference, ExpectedRevision: revision, Draft: []byte("rendered"),
	})
	require.Error(t, saveErr)
	assert.NotContains(t, saveErr.Error(), confidentialRole)
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, saveErr, &structured)
	assert.NotContains(t, structured.Message, confidentialRole)
	assert.NotContains(t, fmt.Sprint(structured.Details), confidentialRole)
	assert.Nil(t, repository.savedDraft, "a semantically invalid draft must never be persisted")
}

func TestSchemaServiceMapsRequiredPluginMetadataDiagnostics(t *testing.T) {
	reference := repairSchemaReference(t, "1.0.0")
	artifact, err := schema.NewArtifact(reference, "0.13.1", []byte(`{"type":"object"}`))
	require.NoError(t, err)
	raw := schema.NewRawWorkflow(
		"workflow.yaml", []byte("name: demo\n"), schema.NewRevision([]byte("source")), &reference, repairDocumentView{},
	)

	tests := []struct {
		name       string
		diagnostic schema.Diagnostic
		wantCode   domainerrors.ErrorCode
	}{
		{
			name: "missing",
			diagnostic: schema.Diagnostic{
				Severity: schema.SeverityError, Code: schema.DiagnosticCode(workflow.ErrPluginMetadataMissing),
				Message: "plugin release@1.2.3 does not publish operation metadata",
			},
			wantCode: domainerrors.ErrorCodeUserSchemaPluginMetadataMissing,
		},
		{
			name: "invalid",
			diagnostic: schema.Diagnostic{
				Path: "operations[0].inputs.payload.default", Severity: schema.SeverityError,
				Code:    schema.DiagnosticCode(workflow.ErrPluginMetadataInvalid),
				Message: "plugin release@1.2.3 publishes invalid metadata at operations[0].inputs.payload.default",
			},
			wantCode: domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid,
		},
		{
			name: "incompatible",
			diagnostic: schema.Diagnostic{
				Severity: schema.SeverityError, Code: schema.DiagnosticCode(workflow.ErrPluginMetadataIncompatible),
				Message: "plugin release@1.2.3 metadata is incompatible with AWF 0.13.1",
			},
			wantCode: domainerrors.ErrorCodeUserSchemaPluginMetadataIncompatible,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &repairPluginProvider{
				plugins: []schema.PluginSchema{{
					Provider: "release", PluginVersion: "1.2.3", Diagnostics: []schema.Diagnostic{tt.diagnostic},
					Operations: []pluginmodel.OperationSchema{{
						Name: "release.publish",
						Inputs: map[string]pluginmodel.InputSchema{
							"payload": {
								Type:     pluginmodel.InputTypeString,
								Default:  "confidential-default",
								Examples: []any{"confidential-example"},
							},
						},
					}},
				}},
				diagnostics: []schema.Diagnostic{tt.diagnostic},
			}
			service, serviceErr := NewSchemaService(
				&repairSchemaCatalog{artifact: artifact},
				repairInterpreter(func(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error) {
					return &workflow.Workflow{
						Name: "demo", Requires: workflow.Requirements{Plugins: map[string]string{"release": ">=1.0.0"}},
					}, nil, nil
				}),
				provider,
				&repairRawRepository{raw: raw},
				NewWorkflowService(nil, nil, nil, nil, nil),
			)
			require.NoError(t, serviceErr)

			plugins, diagnostics, discoveryErr := service.ListPluginSchemas(context.Background())
			require.NoError(t, discoveryErr, "discovery must return metadata diagnostics as data")
			require.Len(t, plugins, 1)
			assert.Equal(t, []schema.Diagnostic{tt.diagnostic}, diagnostics)

			_, openErr := service.OpenWorkflow(context.Background(), ports.SchemaOpenRequest{Path: raw.Path})
			require.Error(t, openErr)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, openErr, &structured)
			assert.Equal(t, tt.wantCode, structured.Code)
			assert.Equal(t, 1, structured.ExitCode())
			assert.Equal(t, "release", structured.Details["plugin"])
			assert.Equal(t, "1.2.3", structured.Details["plugin_version"])
			assert.Equal(t, string(tt.diagnostic.Code), structured.Details["diagnostic_code"])
			assert.NotContains(t, openErr.Error(), "confidential-default")
			assert.NotContains(t, openErr.Error(), "confidential-example")
		})
	}
}

func TestSchemaServiceRepairMapsFailures(t *testing.T) {
	current := repairSchemaReference(t, "1.0.0")
	target := repairSchemaReference(t, "2.0.0")
	revision := schema.NewRevision([]byte("source"))
	path := filepath.Clean("fixtures/./workflow.yaml")

	tests := []struct {
		name string
		err  error
		ctx  schemaErrorContext
		code domainerrors.ErrorCode
	}{
		{"invalid reference", &schema.InvalidReferenceError{ID: schema.WorkflowSchemaID, Version: "latest", Reason: "exact required"}, schemaErrorContext{}, domainerrors.ErrorCodeUserSchemaInvalidReference},
		{"unsupported", &schema.UnsupportedVersionError{Reference: target}, schemaErrorContext{}, domainerrors.ErrorCodeUserSchemaUnsupportedVersion},
		{"ambiguous", &schema.AmbiguousVersionError{Candidates: []schema.Reference{current, target}}, schemaErrorContext{}, domainerrors.ErrorCodeUserSchemaAmbiguousVersion},
		{"unavailable", &schema.MigrationUnavailableError{Source: current, Target: target}, schemaErrorContext{}, domainerrors.ErrorCodeUserSchemaMigrationUnavailable},
		{"manual", &schema.ManualResolutionError{Diagnostic: schema.Diagnostic{Path: "steps.deploy", Code: "schema_manual_resolution_required"}}, schemaErrorContext{}, domainerrors.ErrorCodeUserSchemaManualResolutionRequired},
		{"stale", &schema.StaleRevisionError{Expected: revision, Actual: schema.NewRevision([]byte("changed"))}, schemaErrorContext{path: path, revision: revision, operation: "compare_and_save"}, domainerrors.ErrorCodeUserSchemaStaleRevision},
		{"invalid target", workflow.ValidationError{Code: workflow.ErrSchemaUnsupportedVersion, Path: "schema.version", Message: "invalid"}, schemaErrorContext{reference: target, path: path, operation: "interpret"}, domainerrors.ErrorCodeWorkflowValidationInvalidSchema},
		{"read", &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}, schemaErrorContext{path: path, operation: "open"}, domainerrors.ErrorCodeSystemIOReadFailed},
		{"write", &os.PathError{Op: "write", Path: path, Err: os.ErrInvalid}, schemaErrorContext{path: path, operation: "compare_and_save"}, domainerrors.ErrorCodeSystemIOWriteFailed},
		{"permission", &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}, schemaErrorContext{path: path, operation: "open"}, domainerrors.ErrorCodeSystemIOPermissionDenied},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapped := mapSchemaError(test.err, &test.ctx)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, mapped, &structured)
			assert.Equal(t, test.code, structured.Code)
			assert.Equal(t, test.code.ExitCode(), structured.ExitCode())
			assert.ErrorIs(t, mapped, test.err)
			for _, forbidden := range []string{
				"raw", "source", "bytes", "draft", "diff", "defaults", "examples", "plugin_configuration",
			} {
				assert.NotContains(t, structured.Details, forbidden)
			}
		})
	}
}

type repairExpressionValidator struct{}

func (repairExpressionValidator) Compile(string) error { return nil }

type repairDocumentView struct{}

func (repairDocumentView) Lookup(string) (any, bool) { return nil, false }
func (repairDocumentView) Has(string) bool           { return false }

type repairMapDocumentView map[string]any

func (view repairMapDocumentView) Lookup(path string) (any, bool) {
	value, ok := view[path]
	return value, ok
}

func (view repairMapDocumentView) Has(path string) bool {
	_, ok := view.Lookup(path)
	return ok
}

func repairSchemaReference(t *testing.T, version string) schema.Reference {
	t.Helper()
	reference, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	return reference
}

func repairAgentWorkflow(reference schema.Reference, role string) *workflow.Workflow {
	return &workflow.Workflow{
		Name: "demo", Schema: &reference, Initial: "agent",
		Steps: map[string]*workflow.Step{
			"agent": {
				Name: "agent", Type: workflow.StepTypeAgent, OnSuccess: "done",
				Agent: &workflow.AgentConfig{Provider: "claude", Prompt: "hello", Role: role},
			},
			"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
		},
	}
}
