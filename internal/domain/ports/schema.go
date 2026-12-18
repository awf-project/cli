package ports

import (
	"context"

	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
)

type SchemaCatalogue interface {
	ListSchemas(context.Context) ([]schema.Artifact, error)
	GetSchema(context.Context, schema.Reference) (schema.Artifact, error)
}

type WorkflowSchemaInterpreter interface {
	ValidateAndDecodeWorkflow(context.Context, schema.Artifact, string, []byte) (*workflow.Workflow, []schema.Diagnostic, error)
}

type PluginSchemaProvider interface {
	ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error)
}

type RawWorkflowRepository interface {
	OpenRawWorkflow(context.Context, string) (schema.RawWorkflow, error)
	RenderMigration(context.Context, schema.RawWorkflow, []schema.Edit) (schema.MigrationPreview, error)
	CompareAndSave(context.Context, string, schema.Revision, []byte) (schema.Revision, error)
}

type SchemaOpenRequest struct {
	Path              string
	ValidationOptions ValidateOptions
}

type SchemaOpenResult struct {
	Raw        schema.RawWorkflow
	Resolution schema.Resolution
	Artifact   schema.Artifact
}

type MigrationPreviewRequest struct {
	Path              string
	Target            schema.Reference
	ValidationOptions ValidateOptions
}

type MigrationSaveRequest struct {
	Path              string
	Target            schema.Reference
	ExpectedRevision  schema.Revision
	Draft             []byte
	ValidationOptions ValidateOptions
}

type MigrationSaveResult struct {
	Reference schema.Reference
	Revision  schema.Revision
}

type SchemaFacade interface {
	ListSchemas(context.Context) ([]schema.Artifact, error)
	GetSchema(context.Context, schema.Reference) (schema.Artifact, error)
	ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error)
	OpenWorkflow(context.Context, SchemaOpenRequest) (SchemaOpenResult, error)
	PreviewMigration(context.Context, MigrationPreviewRequest) (schema.MigrationPreview, error)
	SaveMigration(context.Context, MigrationSaveRequest) (MigrationSaveResult, error)
}
