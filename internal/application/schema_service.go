package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
)

// SchemaService owns the representation-neutral boundary between raw workflow
// documents, exact schema artifacts, and the shared semantic validator.
type SchemaService struct {
	catalog     ports.SchemaCatalogue
	interpreter ports.WorkflowSchemaInterpreter
	plugins     ports.PluginSchemaProvider
	raw         ports.RawWorkflowRepository
	workflows   *WorkflowService
}

func NewSchemaService(
	catalog ports.SchemaCatalogue,
	interpreter ports.WorkflowSchemaInterpreter,
	plugins ports.PluginSchemaProvider,
	raw ports.RawWorkflowRepository,
	workflows *WorkflowService,
) (*SchemaService, error) {
	for _, dependency := range []struct {
		missing bool
		message string
	}{
		//nolint:misspell // The frozen constructor contract requires the exact "catalogue" message.
		{catalog == nil, "schema service requires schema catalogue"},
		{interpreter == nil, "schema service requires workflow schema interpreter"},
		{plugins == nil, "schema service requires plugin schema provider"},
		{raw == nil, "schema service requires raw workflow repository"},
		{workflows == nil, "schema service requires workflow service"},
	} {
		if dependency.missing {
			return nil, domainerrors.NewUserError(
				domainerrors.ErrorCodeUserInputValidationFailed,
				dependency.message,
				nil,
				nil,
			)
		}
	}

	return &SchemaService{
		catalog: catalog, interpreter: interpreter, plugins: plugins, raw: raw, workflows: workflows,
	}, nil
}

func (s *SchemaService) ListSchemas(ctx context.Context) ([]schema.Artifact, error) {
	artifacts, err := s.catalog.ListSchemas(ctx)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", mapSchemaError(err, &schemaErrorContext{operation: "list"}))
	}
	return cloneSchemaArtifacts(artifacts), nil
}

func (s *SchemaService) GetSchema(ctx context.Context, ref schema.Reference) (schema.Artifact, error) {
	artifact, err := s.catalog.GetSchema(ctx, ref)
	if err != nil {
		return schema.Artifact{}, fmt.Errorf("get schema %s: %w", ref, mapSchemaError(err, &schemaErrorContext{reference: ref, operation: "get"}))
	}
	return cloneSchemaArtifact(&artifact), nil
}

func (s *SchemaService) ListPluginSchemas(ctx context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	plugins, diagnostics, err := s.plugins.ListPluginSchemas(ctx)
	if err != nil {
		return []schema.PluginSchema(nil), nil, fmt.Errorf(
			"list plugin schemas: %w",
			mapSchemaError(err, &schemaErrorContext{operation: "list_plugins"}),
		)
	}
	return clonePluginSchemas(plugins), slices.Clone(diagnostics), nil
}

// OpenWorkflow reads the source once and preserves that snapshot in the result,
// including when artifact lookup or interpretation fails.
func (s *SchemaService) OpenWorkflow(
	ctx context.Context,
	req ports.SchemaOpenRequest,
) (ports.SchemaOpenResult, error) {
	cleanedPath := filepath.Clean(req.Path)
	raw, err := s.raw.OpenRawWorkflow(ctx, req.Path)
	if err != nil {
		return ports.SchemaOpenResult{}, fmt.Errorf(
			"open workflow %s: %w", cleanedPath,
			mapSchemaError(err, &schemaErrorContext{path: cleanedPath, operation: "open"}),
		)
	}

	return s.resolveRawWorkflow(ctx, req, &raw)
}

func (s *SchemaService) resolveRawWorkflow(
	ctx context.Context,
	req ports.SchemaOpenRequest,
	raw *schema.RawWorkflow,
) (ports.SchemaOpenResult, error) {
	cleanedPath := filepath.Clean(req.Path)
	result := ports.SchemaOpenResult{Raw: cloneRawWorkflow(raw)}
	if raw.Reference == nil {
		return s.openInferredWorkflow(ctx, req, &result)
	}

	result.Resolution = schema.Resolution{Reference: *raw.Reference}
	artifact, err := s.catalog.GetSchema(ctx, *raw.Reference)
	if err != nil {
		return result, fmt.Errorf(
			"get schema %s: %w", raw.Reference,
			mapSchemaError(err, &schemaErrorContext{reference: *raw.Reference, path: cleanedPath, operation: "get"}),
		)
	}
	result.Artifact = cloneSchemaArtifact(&artifact)

	_, diagnostics, err := s.interpretAndValidate(ctx, &artifact, raw.Path, raw.Bytes, req.ValidationOptions)
	result.Resolution.Diagnostics = slices.Clone(diagnostics)
	if err != nil || schemaDiagnosticsHaveErrors(diagnostics) {
		errorContext := &schemaErrorContext{
			reference: artifact.Reference, path: cleanedPath, operation: "interpret",
		}
		mapped := mapSchemaError(err, errorContext)
		if err == nil {
			mapped = mapInvalidTargetError(nil, diagnostics, errorContext)
		}
		return cloneSchemaOpenResult(&result), fmt.Errorf(
			"interpret workflow %s with %s: %w", cleanedPath, artifact.Reference,
			mapped,
		)
	}
	return cloneSchemaOpenResult(&result), nil
}

func (s *SchemaService) openInferredWorkflow(
	ctx context.Context,
	req ports.SchemaOpenRequest,
	result *ports.SchemaOpenResult,
) (ports.SchemaOpenResult, error) {
	artifacts, err := s.catalog.ListSchemas(ctx)
	if err != nil {
		return cloneSchemaOpenResult(result), fmt.Errorf("list schemas: %w", mapSchemaError(err, &schemaErrorContext{operation: "list"}))
	}

	var matches []schema.Artifact
	var allDiagnostics []schema.Diagnostic
	for i := range artifacts {
		artifact := cloneSchemaArtifact(&artifacts[i])
		_, diagnostics, candidateErr := s.interpretAndValidate(
			ctx, &artifact, result.Raw.Path, result.Raw.Bytes, req.ValidationOptions,
		)
		allDiagnostics = slices.Concat(allDiagnostics, diagnostics)
		if candidateErr == nil && !schemaDiagnosticsHaveErrors(diagnostics) {
			matches = append(matches, artifact)
		}
	}

	result.Resolution.Diagnostics = slices.Clone(allDiagnostics)
	if len(matches) != 1 {
		candidates := make([]schema.Reference, len(matches))
		for i := range matches {
			candidates[i] = matches[i].Reference
		}
		ambiguous := &schema.AmbiguousVersionError{Candidates: candidates, Diagnostics: slices.Clone(allDiagnostics)}
		return cloneSchemaOpenResult(result), mapSchemaError(ambiguous, &schemaErrorContext{
			path: filepath.Clean(req.Path), operation: "infer",
		})
	}

	result.Artifact = cloneSchemaArtifact(&matches[0])
	result.Resolution = schema.Resolution{
		Reference: matches[0].Reference, Inferred: true,
		Candidates: []schema.Reference{matches[0].Reference}, Diagnostics: slices.Clone(allDiagnostics),
	}
	return cloneSchemaOpenResult(result), nil
}

// PreviewMigration plans and renders a migration without mutating the source.
// Both the opened source and rendered draft cross the exact-artifact interpreter
// boundary before the preview is returned.
//
//nolint:gocritic // The frozen SchemaFacade contract requires the request value parameter.
func (s *SchemaService) PreviewMigration(
	ctx context.Context,
	req ports.MigrationPreviewRequest,
) (schema.MigrationPreview, error) {
	cleanedPath := filepath.Clean(req.Path)
	raw, err := s.raw.OpenRawWorkflow(ctx, req.Path)
	if err != nil {
		return schema.MigrationPreview{}, fmt.Errorf(
			"open workflow %s: %w", cleanedPath,
			mapSchemaError(err, &schemaErrorContext{path: cleanedPath, operation: "open"}),
		)
	}

	opened, err := s.resolveRawWorkflow(ctx, ports.SchemaOpenRequest{
		Path: req.Path, ValidationOptions: req.ValidationOptions,
	}, &raw)
	if err != nil {
		return schema.MigrationPreview{}, err
	}

	plan, path, err := planRawMigration(&opened.Raw, opened.Resolution.Reference, req.Target)
	if err != nil {
		return schema.MigrationPreview{}, mapSchemaError(err, &schemaErrorContext{
			reference: req.Target, path: cleanedPath, operation: "plan",
		})
	}

	rendered, err := s.raw.RenderMigration(ctx, opened.Raw, plan.Edits)
	if err != nil {
		var manual *schema.ManualResolutionError
		if !errors.As(err, &manual) {
			return schema.MigrationPreview{}, fmt.Errorf(
				"render migration for %s: %w", cleanedPath,
				mapSchemaError(err, &schemaErrorContext{path: cleanedPath, operation: "write"}),
			)
		}
		rendered = schema.NewMigrationPreview(
			plan.Source, plan.Target, path, opened.Raw.Revision, opened.Raw.Bytes, "", []schema.Diagnostic{manual.Diagnostic},
		)
	}

	diagnostics := slices.Concat(plan.Diagnostics, rendered.Diagnostics)
	preview := schema.NewMigrationPreview(
		plan.Source, plan.Target, path, opened.Raw.Revision, rendered.Draft, rendered.Diff, diagnostics,
	)

	targetDiagnostics, err := s.validateMigrationDraft(ctx, req.Path, req.Target, preview.Draft, req.ValidationOptions, draftPreview)
	preview.Diagnostics = slices.Concat(preview.Diagnostics, targetDiagnostics)
	return cloneMigrationPreview(&preview), err
}

// SaveMigration validates caller-owned draft bytes against the exact target
// artifact before attempting the repository's compare-and-save operation.
//
//nolint:gocritic // The frozen SchemaFacade contract requires the request value parameter.
func (s *SchemaService) SaveMigration(
	ctx context.Context,
	req ports.MigrationSaveRequest,
) (ports.MigrationSaveResult, error) {
	cleanedPath := filepath.Clean(req.Path)
	raw, err := s.raw.OpenRawWorkflow(ctx, req.Path)
	if err != nil {
		return ports.MigrationSaveResult{}, fmt.Errorf(
			"open workflow %s: %w", cleanedPath,
			mapSchemaError(err, &schemaErrorContext{path: cleanedPath, operation: "open"}),
		)
	}
	if raw.Revision != req.ExpectedRevision {
		stale := &schema.StaleRevisionError{Expected: req.ExpectedRevision, Actual: raw.Revision}
		return ports.MigrationSaveResult{}, mapSchemaError(stale, &schemaErrorContext{
			path: cleanedPath, revision: req.ExpectedRevision, operation: "compare_and_save",
		})
	}

	opened, err := s.resolveRawWorkflow(ctx, ports.SchemaOpenRequest{
		Path: req.Path, ValidationOptions: req.ValidationOptions,
	}, &raw)
	if err != nil {
		return ports.MigrationSaveResult{}, err
	}
	plan, _, err := planRawMigration(&opened.Raw, opened.Resolution.Reference, req.Target)
	if err != nil {
		return ports.MigrationSaveResult{}, mapSchemaError(err, &schemaErrorContext{
			reference: req.Target, path: cleanedPath, operation: "plan",
		})
	}
	if manual, ok := firstManualResolutionDiagnostic(plan.Diagnostics); ok {
		return ports.MigrationSaveResult{}, mapSchemaError(
			&schema.ManualResolutionError{Diagnostic: manual},
			&schemaErrorContext{reference: req.Target, path: cleanedPath, operation: "plan"},
		)
	}
	if _, err = s.raw.RenderMigration(ctx, opened.Raw, plan.Edits); err != nil {
		return ports.MigrationSaveResult{}, fmt.Errorf(
			"render migration for %s: %w", cleanedPath,
			mapSchemaError(err, &schemaErrorContext{path: cleanedPath, operation: "write"}),
		)
	}

	draft := slices.Clone(req.Draft)
	if _, err = s.validateMigrationDraft(ctx, req.Path, req.Target, draft, req.ValidationOptions, draftSave); err != nil {
		return ports.MigrationSaveResult{}, err
	}

	revision, err := s.raw.CompareAndSave(ctx, req.Path, req.ExpectedRevision, draft)
	if err != nil {
		return ports.MigrationSaveResult{}, fmt.Errorf(
			"save migration for %s: %w", cleanedPath,
			mapSchemaError(err, &schemaErrorContext{
				reference: req.Target, path: cleanedPath,
				revision: req.ExpectedRevision, operation: "compare_and_save",
			}),
		)
	}
	return ports.MigrationSaveResult{Reference: req.Target, Revision: revision}, nil
}

type draftValidationMode uint8

const (
	draftPreview draftValidationMode = iota
	draftSave
)

// Preview collects actionable diagnostics. Save rejects invalid drafts before
// checking plugin metadata or handing the caller's bytes to the repository.
func (s *SchemaService) validateMigrationDraft(
	ctx context.Context,
	path string,
	target schema.Reference,
	draft []byte,
	opts ports.ValidateOptions,
	mode draftValidationMode,
) ([]schema.Diagnostic, error) {
	errorContext := schemaErrorContext{reference: target, path: filepath.Clean(path), operation: "get"}
	artifact, err := s.catalog.GetSchema(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("get schema %s: %w", target, mapSchemaError(err, &errorContext))
	}

	errorContext.operation = "interpret"
	interpretError := func(cause error, diagnostics []schema.Diagnostic) error {
		var mapped error
		if mode == draftSave {
			mapped = mapInvalidTargetError(cause, diagnostics, &errorContext)
		} else {
			mapped = mapSchemaError(cause, &errorContext)
		}
		return fmt.Errorf("interpret workflow %s with %s: %w", errorContext.path, target, mapped)
	}

	decoded, diagnostics, err := s.interpreter.ValidateAndDecodeWorkflow(
		ctx, cloneSchemaArtifact(&artifact), path, slices.Clone(draft),
	)
	diagnostics = slices.Clone(diagnostics)
	if err != nil {
		return diagnostics, interpretError(err, diagnostics)
	}
	invalid := schemaDiagnosticsHaveErrors(diagnostics)
	if !invalid && !workflowDeclaresReference(decoded, target) {
		invalid = true
		diagnostics = append(diagnostics, schema.Diagnostic{
			Path: "schema.version", Severity: schema.SeverityError,
			Code:    schema.DiagnosticCode(workflow.ErrSchemaUnsupportedVersion),
			Message: "migrated draft does not declare the target schema",
		})
	}
	if invalid {
		if mode == draftSave {
			return diagnostics, interpretError(nil, diagnostics)
		}
		return diagnostics, nil
	}
	if validationErr := s.workflows.ValidateLoadedWorkflow(ctx, decoded, path, opts); validationErr != nil {
		if mode == draftSave {
			return diagnostics, interpretError(validationErr, nil)
		}
		diagnostics = slices.Concat(diagnostics, workflowDiagnostics(validationErr))
	}
	return diagnostics, s.validateRequiredPluginMetadata(ctx, decoded, opts)
}

func planRawMigration(
	raw *schema.RawWorkflow,
	source schema.Reference,
	target schema.Reference,
) (schema.MigrationPlan, []schema.Reference, error) {
	graph, err := schema.NewMigrationGraph(schema.NewCompatibilityPolicy().MigrationRules())
	if err != nil {
		return schema.MigrationPlan{}, nil, err
	}
	plan, err := graph.Plan(source, target, raw.View)
	if err != nil {
		return schema.MigrationPlan{}, nil, err
	}
	if raw.Reference == nil {
		plan.Edits = append(plan.Edits, schema.Edit{
			Path: "schema", Operation: schema.EditSet,
			Value: map[string]any{"id": target.ID, "version": target.Version.String()},
		})
	} else if *raw.Reference != target {
		plan.Edits = append(plan.Edits, schema.Edit{
			Path: "schema.version", Operation: schema.EditSet, Value: target.Version.String(),
		})
	}
	path := []schema.Reference{source}
	for i := range plan.Rules {
		path = append(path, plan.Rules[i].Target)
	}
	return plan, path, nil
}

func firstManualResolutionDiagnostic(diagnostics []schema.Diagnostic) (schema.Diagnostic, bool) {
	for i := range diagnostics {
		if diagnostics[i].Code == schema.DiagnosticCode(workflow.ErrSchemaManualResolutionRequired) {
			return diagnostics[i], true
		}
	}
	return schema.Diagnostic{}, false
}

func workflowDeclaresReference(decoded *workflow.Workflow, target schema.Reference) bool {
	return decoded != nil && decoded.Schema != nil && *decoded.Schema == target
}

func workflowDiagnostics(err error) []schema.Diagnostic {
	var validation workflow.ValidationError
	if !errors.As(err, &validation) {
		return []schema.Diagnostic{{
			Path: "workflow", Severity: schema.SeverityError,
			Code: "workflow_validation_failed", Message: "workflow semantic validation failed",
		}}
	}
	return []schema.Diagnostic{safeWorkflowValidationDiagnostic(&validation)}
}

func safeWorkflowValidationDiagnostic(validation *workflow.ValidationError) schema.Diagnostic {
	path := validation.Path
	if path == "" {
		path = "workflow"
	}
	code := schema.DiagnosticCode(validation.Code)
	if code == "" {
		code = "workflow_validation_failed"
	}
	return schema.Diagnostic{
		Path: path, Severity: schema.SeverityError, Code: code,
		Message: "workflow semantic validation failed at " + path,
	}
}

func (s *SchemaService) interpretAndValidate(
	ctx context.Context,
	artifact *schema.Artifact,
	path string,
	source []byte,
	opts ports.ValidateOptions,
) (*workflow.Workflow, []schema.Diagnostic, error) {
	decoded, diagnostics, err := s.interpreter.ValidateAndDecodeWorkflow(
		ctx, cloneSchemaArtifact(artifact), path, slices.Clone(source),
	)
	diagnostics = slices.Clone(diagnostics)
	if err != nil || schemaDiagnosticsHaveErrors(diagnostics) {
		return decoded, diagnostics, err
	}
	if err := s.workflows.ValidateLoadedWorkflow(ctx, decoded, path, opts); err != nil {
		return decoded, diagnostics, err
	}
	if err := s.validateRequiredPluginMetadata(ctx, decoded, opts); err != nil {
		return decoded, diagnostics, err
	}
	return decoded, diagnostics, nil
}

func (s *SchemaService) validateRequiredPluginMetadata(
	ctx context.Context,
	wf *workflow.Workflow,
	opts ports.ValidateOptions,
) error {
	if opts.SkipPlugins || wf == nil || len(wf.Requires.Plugins) == 0 {
		return nil
	}

	plugins, _, err := s.ListPluginSchemas(ctx)
	if err != nil {
		return err
	}
	pluginsByName := make(map[string]schema.PluginSchema, len(plugins))
	for i := range plugins {
		pluginsByName[plugins[i].Provider] = plugins[i]
	}

	for _, name := range sortedKeys(wf.Requires.Plugins) {
		plugin, ok := pluginsByName[name]
		if !ok {
			continue
		}
		for i := range plugin.Diagnostics {
			if mapped := mapPluginMetadataDiagnostic(&plugin, &plugin.Diagnostics[i]); mapped != nil {
				return mapped
			}
		}
	}
	return nil
}

func mapPluginMetadataDiagnostic(plugin *schema.PluginSchema, diagnostic *schema.Diagnostic) error {
	var code domainerrors.ErrorCode
	switch diagnostic.Code {
	case schema.DiagnosticCode(workflow.ErrPluginMetadataMissing):
		code = domainerrors.ErrorCodeUserSchemaPluginMetadataMissing
	case schema.DiagnosticCode(workflow.ErrPluginMetadataInvalid):
		code = domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid
	case schema.DiagnosticCode(workflow.ErrPluginMetadataIncompatible):
		code = domainerrors.ErrorCodeUserSchemaPluginMetadataIncompatible
	default:
		return nil
	}

	details := map[string]any{
		"plugin":          plugin.Provider,
		"plugin_version":  plugin.PluginVersion,
		"diagnostic_code": string(diagnostic.Code),
	}
	if diagnostic.Path != "" {
		details["diagnostic_path"] = diagnostic.Path
	}
	cause := errors.New(diagnostic.Message)
	return domainerrors.NewUserError(code, diagnostic.Message, details, cause)
}

type schemaErrorContext struct {
	reference schema.Reference
	path      string
	revision  schema.Revision
	operation string
}

func mapSchemaError(err error, ctx *schemaErrorContext) error {
	if err == nil {
		return nil
	}
	var structured *domainerrors.StructuredError
	if errors.As(err, &structured) {
		return err
	}

	details := schemaErrorDetails(ctx)
	if code := schemaDomainErrorCode(err, details); code != "" {
		return domainerrors.NewStructuredError(code, err.Error(), details, err)
	}

	var validation workflow.ValidationError
	if errors.As(err, &validation) {
		diagnostic := safeWorkflowValidationDiagnostic(&validation)
		details["diagnostic_code"] = string(diagnostic.Code)
		details["diagnostic_path"] = diagnostic.Path
		return domainerrors.NewWorkflowError(domainerrors.ErrorCodeWorkflowValidationInvalidSchema, diagnostic.Message, details, err)
	}
	if ctx.operation == "list_plugins" {
		return domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid, "plugin schema metadata inspection failed", details, err,
		)
	}
	return mapSchemaIOError(err, ctx.operation, details)
}

func schemaDomainErrorCode(err error, details map[string]any) domainerrors.ErrorCode {
	var invalid *schema.InvalidReferenceError
	var unsupported *schema.UnsupportedVersionError
	var ambiguous *schema.AmbiguousVersionError
	var unavailable *schema.MigrationUnavailableError
	var manual *schema.ManualResolutionError
	var stale *schema.StaleRevisionError

	switch {
	case errors.As(err, &invalid):
		details["schema_id"] = invalid.ID
		details["schema_version"] = invalid.Version
		return domainerrors.ErrorCodeUserSchemaInvalidReference
	case errors.As(err, &unsupported):
		details["schema_id"] = unsupported.Reference.ID
		details["schema_version"] = unsupported.Reference.Version.String()
		return domainerrors.ErrorCodeUserSchemaUnsupportedVersion
	case errors.As(err, &ambiguous):
		details["schema_id"] = schema.WorkflowSchemaID
		return domainerrors.ErrorCodeUserSchemaAmbiguousVersion
	case errors.As(err, &unavailable):
		details["schema_id"] = unavailable.Target.ID
		details["schema_version"] = unavailable.Target.Version.String()
		return domainerrors.ErrorCodeUserSchemaMigrationUnavailable
	case errors.As(err, &manual):
		details["diagnostic_code"] = string(manual.Diagnostic.Code)
		details["diagnostic_path"] = manual.Diagnostic.Path
		return domainerrors.ErrorCodeUserSchemaManualResolutionRequired
	case errors.As(err, &stale):
		details["revision"] = string(stale.Expected)
		return domainerrors.ErrorCodeUserSchemaStaleRevision
	default:
		return ""
	}
}

func mapSchemaIOError(err error, operation string, details map[string]any) error {
	var pathError *os.PathError
	var code domainerrors.ErrorCode
	switch {
	case errors.Is(err, os.ErrPermission):
		code = domainerrors.ErrorCodeSystemIOPermissionDenied
	case !errors.As(err, &pathError):
		return err
	case isWriteOperation(operation):
		code = domainerrors.ErrorCodeSystemIOWriteFailed
	default:
		code = domainerrors.ErrorCodeSystemIOReadFailed
	}
	return domainerrors.NewSystemError(code, err.Error(), details, err)
}

func mapInvalidTargetError(err error, diagnostics []schema.Diagnostic, ctx *schemaErrorContext) error {
	details := schemaErrorDetails(ctx)
	if diagnostic, ok := firstSchemaErrorDiagnostic(diagnostics); ok {
		details["diagnostic_code"] = string(diagnostic.Code)
		details["diagnostic_path"] = diagnostic.Path
		if diagnostic.Code == schema.DiagnosticCode(workflow.ErrSchemaManualResolutionRequired) {
			cause := &schema.ManualResolutionError{Diagnostic: diagnostic}
			return domainerrors.NewUserError(
				domainerrors.ErrorCodeUserSchemaManualResolutionRequired, cause.Error(), details, cause,
			)
		}
	}
	if err != nil {
		mapped := mapSchemaError(err, ctx)
		var structured *domainerrors.StructuredError
		if errors.As(mapped, &structured) && preservesInvalidTargetCode(structured.Code) {
			return mapped
		}
	}
	if err == nil {
		err = errors.New("migrated draft does not match the target schema")
	}
	return domainerrors.NewWorkflowError(
		domainerrors.ErrorCodeWorkflowValidationInvalidSchema,
		"migrated draft does not match the target schema",
		details,
		err,
	)
}

func preservesInvalidTargetCode(code domainerrors.ErrorCode) bool {
	return code == domainerrors.ErrorCodeUserSchemaManualResolutionRequired ||
		code == domainerrors.ErrorCodeUserSchemaPluginMetadataMissing ||
		code == domainerrors.ErrorCodeUserSchemaPluginMetadataInvalid ||
		code == domainerrors.ErrorCodeUserSchemaPluginMetadataIncompatible ||
		code == domainerrors.ErrorCodeWorkflowValidationInvalidSchema ||
		code == domainerrors.ErrorCodeSystemIOReadFailed ||
		code == domainerrors.ErrorCodeSystemIOWriteFailed ||
		code == domainerrors.ErrorCodeSystemIOPermissionDenied
}

func schemaErrorDetails(ctx *schemaErrorContext) map[string]any {
	details := make(map[string]any, 5)
	if ctx.reference.ID != "" {
		details["schema_id"] = ctx.reference.ID
		details["schema_version"] = ctx.reference.Version.String()
	}
	if ctx.path != "" {
		details["path"] = filepath.Clean(ctx.path)
	}
	if ctx.revision != "" {
		details["revision"] = string(ctx.revision)
	}
	if ctx.operation != "" {
		details["operation"] = ctx.operation
	}
	return details
}

func isWriteOperation(operation string) bool {
	return operation == "write" || operation == "compare_and_save"
}

func schemaDiagnosticsHaveErrors(diagnostics []schema.Diagnostic) bool {
	_, ok := firstSchemaErrorDiagnostic(diagnostics)
	return ok
}

func firstSchemaErrorDiagnostic(diagnostics []schema.Diagnostic) (schema.Diagnostic, bool) {
	for i := range diagnostics {
		if diagnostics[i].Severity == schema.SeverityError {
			return diagnostics[i], true
		}
	}
	return schema.Diagnostic{}, false
}

func cloneSchemaArtifact(artifact *schema.Artifact) schema.Artifact {
	cloned := *artifact
	cloned.Content = slices.Clone(artifact.Content)
	return cloned
}

func cloneSchemaArtifacts(artifacts []schema.Artifact) []schema.Artifact {
	cloned := make([]schema.Artifact, len(artifacts))
	for i := range artifacts {
		cloned[i] = cloneSchemaArtifact(&artifacts[i])
	}
	return cloned
}

func cloneRawWorkflow(raw *schema.RawWorkflow) schema.RawWorkflow {
	cloned := *raw
	cloned.Bytes = slices.Clone(raw.Bytes)
	if raw.Reference != nil {
		reference := *raw.Reference
		cloned.Reference = &reference
	}
	return cloned
}

func cloneSchemaOpenResult(result *ports.SchemaOpenResult) ports.SchemaOpenResult {
	cloned := *result
	cloned.Raw = cloneRawWorkflow(&result.Raw)
	cloned.Artifact = cloneSchemaArtifact(&result.Artifact)
	cloned.Resolution.Candidates = slices.Clone(result.Resolution.Candidates)
	cloned.Resolution.Diagnostics = slices.Clone(result.Resolution.Diagnostics)
	return cloned
}

func cloneMigrationPreview(preview *schema.MigrationPreview) schema.MigrationPreview {
	return schema.NewMigrationPreview(
		preview.Source,
		preview.Target,
		preview.Path,
		preview.Revision,
		preview.Draft,
		preview.Diff,
		preview.Diagnostics,
	)
}

func clonePluginSchemas(values []schema.PluginSchema) []schema.PluginSchema {
	cloned := make([]schema.PluginSchema, len(values))
	for i := range values {
		cloned[i] = values[i]
		cloned[i].Diagnostics = slices.Clone(values[i].Diagnostics)
		cloned[i].Operations = make([]pluginmodel.OperationSchema, len(values[i].Operations))
		for operationIndex := range values[i].Operations {
			operation := values[i].Operations[operationIndex]
			operation.Outputs = slices.Clone(operation.Outputs)
			operation.Inputs = make(map[string]pluginmodel.InputSchema, len(operation.Inputs))
			for name := range values[i].Operations[operationIndex].Inputs {
				input := values[i].Operations[operationIndex].Inputs[name]
				input.Default = cloneValidationValue(input.Default)
				operation.Inputs[name] = input
			}
			cloned[i].Operations[operationIndex] = operation
		}
	}
	return cloned
}
