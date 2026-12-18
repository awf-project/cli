package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/spf13/cobra"
)

type migrateOptions struct {
	structured     bool
	targetVersion  string
	write          bool
	sourceRevision string
}

type migrationPreviewResponse struct {
	Source         string                   `json:"source"`
	Target         string                   `json:"target"`
	MigrationPath  []string                 `json:"migration_path"`
	SourceRevision string                   `json:"source_revision"`
	Draft          string                   `json:"draft"`
	Diff           string                   `json:"diff"`
	Diagnostics    []schemaDiagnosticRecord `json:"diagnostics"`
}

type migrationSaveResponse struct {
	Schema         string `json:"schema"`
	SourceRevision string `json:"source_revision"`
}

func newMigrateCommand(config *Config) *cobra.Command {
	opts := migrateOptions{}
	command := &cobra.Command{
		Use:          "migrate <workflow>",
		Annotations:  map[string]string{annotationSchemaDiscovery: "true"},
		SilenceUsage: true,
		RunE: func(command *cobra.Command, args []string) error {
			if config.commandCleanup != nil {
				defer config.commandCleanup()
			}
			if len(args) != 1 {
				return schemaCommandInputError("migrate requires exactly one workflow path", nil)
			}
			return runMigrate(command, config, args[0], opts)
		},
	}
	command.Flags().StringVar(&opts.targetVersion, "to", "", "Target workflow schema version")
	command.Flags().BoolVar(&opts.write, "write", false, "Replace the workflow after conflict checks")
	command.Flags().StringVar(
		&opts.sourceRevision,
		"source-revision",
		"",
		"SHA-256 revision returned by a migration preview",
	)
	command.Flags().BoolVar(&opts.structured, "diagnostics-json", false, "Emit source candidates and manual diagnostics on preview errors (preserves exit codes)")
	return command
}

func runMigrate(cmd *cobra.Command, config *Config, workflowPath string, opts migrateOptions) error {
	expectedRevision, err := opts.expectedRevision()
	if err != nil {
		return err
	}
	if config.SchemaFacade == nil {
		return schemaCommandInputError("schema service is unavailable", nil)
	}

	target, err := resolveMigrationTarget(cmd.Context(), config.SchemaFacade, opts.targetVersion)
	if err != nil {
		return err
	}
	cleanedPath := filepath.Clean(workflowPath)
	preview, err := config.SchemaFacade.PreviewMigration(cmd.Context(), ports.MigrationPreviewRequest{
		Path:   cleanedPath,
		Target: target,
	})
	if err != nil {
		if opts.structured && !opts.write {
			if encodeErr := writeMigrationDiagnostics(cmd, err, preview.Diagnostics); encodeErr != nil {
				return encodeErr
			}
		}
		return migrationPreviewError(cleanedPath, err)
	}
	if !opts.write {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(renderMigrationPreview(&preview))
	}
	if writeErr := validateMigrationWrite(cleanedPath, &preview, expectedRevision); writeErr != nil {
		return writeErr
	}

	saved, err := config.SchemaFacade.SaveMigration(cmd.Context(), ports.MigrationSaveRequest{
		Path: cleanedPath, Target: target, ExpectedRevision: expectedRevision, Draft: preview.Draft,
	})
	if err != nil {
		return schemaCommandError(err)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(migrationSaveResponse{
		Schema: saved.Reference.Version.String(), SourceRevision: string(saved.Revision),
	})
}

func (opts migrateOptions) expectedRevision() (schema.Revision, error) {
	if !opts.write && opts.sourceRevision != "" {
		return "", schemaCommandInputError("--source-revision requires --write", nil)
	}
	if !opts.write {
		return "", nil
	}
	if opts.sourceRevision == "" {
		return "", schemaCommandInputError("--write requires --source-revision", nil)
	}
	revision, err := schema.ParseRevision(opts.sourceRevision)
	if err != nil {
		return "", schemaCommandInputError(err.Error(), err)
	}
	return revision, nil
}

func resolveMigrationTarget(ctx context.Context, facade ports.SchemaFacade, version string) (schema.Reference, error) {
	if version != "" {
		target, err := schema.ParseReference(schema.WorkflowSchemaID, version)
		if err != nil {
			return schema.Reference{}, schemaCommandInputError("invalid schema version "+version, err)
		}
		return target, nil
	}

	artifacts, err := facade.ListSchemas(ctx)
	if err != nil {
		return schema.Reference{}, schemaCommandError(err)
	}
	var target schema.Reference
	for i := range artifacts {
		candidate := artifacts[i].Reference
		if candidate.ID != schema.WorkflowSchemaID {
			continue
		}
		if target.ID == "" || candidate.Version.Compare(target.Version) > 0 {
			target = candidate
		}
	}
	if target.ID == "" {
		return schema.Reference{}, schemaCommandInputError("no workflow schema versions are available", nil)
	}
	return target, nil
}

func renderMigrationPreview(preview *schema.MigrationPreview) migrationPreviewResponse {
	path := make([]string, len(preview.Path))
	for i := range preview.Path {
		path[i] = preview.Path[i].Version.String()
	}
	return migrationPreviewResponse{
		Source: preview.Source.Version.String(), Target: preview.Target.Version.String(),
		MigrationPath: path, SourceRevision: string(preview.Revision), Draft: string(preview.Draft),
		Diff: preview.Diff, Diagnostics: schemaDiagnosticRecords(preview.Diagnostics),
	}
}

func validateMigrationWrite(cleanedPath string, preview *schema.MigrationPreview, expectedRevision schema.Revision) error {
	for i := range preview.Diagnostics {
		diagnostic := preview.Diagnostics[i]
		if diagnostic.Code != schema.DiagnosticCode(workflow.ErrSchemaManualResolutionRequired) {
			continue
		}
		cause := &schema.ManualResolutionError{Diagnostic: diagnostic}
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaManualResolutionRequired,
			cause.Error(),
			map[string]any{"path": cleanedPath, "diagnostic_code": string(diagnostic.Code), "diagnostic_path": diagnostic.Path},
			cause,
		)
	}
	if preview.Revision != expectedRevision {
		cause := &schema.StaleRevisionError{Expected: expectedRevision, Actual: preview.Revision}
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaStaleRevision,
			cause.Error(),
			map[string]any{"path": cleanedPath, "revision": string(expectedRevision)},
			cause,
		)
	}

	return nil
}

func migrationPreviewError(cleanedPath string, err error) error {
	var invalid *schema.InvalidReferenceError
	if errors.As(err, &invalid) {
		diagnostic, _ := schema.DiagnosticForError(invalid)
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaInvalidReference,
			migrationReferenceMessage(err, invalid),
			map[string]any{
				"path": cleanedPath, "diagnostic_path": diagnostic.Path,
				"schema_id": invalid.ID, "schema_version": invalid.Version,
			},
			err,
		)
	}
	var unsupported *schema.UnsupportedVersionError
	if errors.As(err, &unsupported) {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaUnsupportedVersion,
			"schema.version "+unsupported.Reference.Version.String()+": "+unsupported.Error(),
			map[string]any{
				"path": cleanedPath, "diagnostic_path": "schema.version",
				"schema_id": unsupported.Reference.ID, "schema_version": unsupported.Reference.Version.String(),
			},
			err,
		)
	}
	var validation workflow.ValidationError
	if errors.As(err, &validation) && validation.Code == workflow.ErrRequirementNotMet &&
		strings.HasPrefix(validation.Path, "requires.plugins.") {
		plugin := strings.TrimPrefix(validation.Path, "requires.plugins.")
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaPluginMetadataMissing,
			"plugin "+plugin+" required by workflow is not installed",
			map[string]any{"path": cleanedPath, "diagnostic_path": validation.Path, "plugin": plugin},
			err,
		)
	}
	return schemaCommandError(err)
}

// A present but empty schema produces one typed error per missing field.
// Render only the schema diagnostics, even if other causes are joined.
func migrationReferenceMessage(err error, first *schema.InvalidReferenceError) string {
	format := func(invalid *schema.InvalidReferenceError) string {
		diagnostic, _ := schema.DiagnosticForError(invalid)
		return "invalid schema reference at " + diagnostic.Path + ": " + invalid.Reason
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var messages []string
		for _, cause := range joined.Unwrap() {
			var invalid *schema.InvalidReferenceError
			if errors.As(cause, &invalid) {
				messages = append(messages, format(invalid))
			}
		}
		return strings.Join(messages, "\n")
	}
	return format(first)
}

// Keep the existing error and exit status, even when stdout contains a report.
func writeMigrationDiagnostics(cmd *cobra.Command, cause error, diagnostics []schema.Diagnostic) error {
	versions := []string{}
	var ambiguous *schema.AmbiguousVersionError
	var manual *schema.ManualResolutionError
	switch {
	case errors.As(cause, &ambiguous):
		for _, ref := range ambiguous.Candidates {
			versions = append(versions, ref.Version.String())
		}
		diagnostics = append(slices.Clone(ambiguous.Diagnostics), schema.Diagnostic{
			Path: "schema.version", Severity: "error", Code: schema.DiagnosticCode(workflow.ErrSchemaAmbiguousVersion),
			Message: "Cannot infer a unique source version", ManualAction: "Check the workflow and declare schema.id and schema.version explicitly before retrying.",
		})
	case errors.As(cause, &manual):
		if len(diagnostics) == 0 {
			diagnostics = []schema.Diagnostic{manual.Diagnostic}
		}
	default:
		if diagnostic, ok := schema.DiagnosticForError(cause); ok {
			diagnostics = append(diagnostics, diagnostic)
		}
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
		Candidates  []string                 `json:"candidate_versions"`
		Diagnostics []schemaDiagnosticRecord `json:"diagnostics"`
	}{versions, renderSchemaDiagnostics(diagnostics)})
}
