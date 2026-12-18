package cli

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/spf13/cobra"
)

const annotationSchemaDiscovery = "awf.schema-discovery"

type schemaListRecord struct {
	ID         string `json:"id"`
	Version    string `json:"version"`
	Digest     string `json:"digest"`
	CLIVersion string `json:"cli_version"`
}

type schemaGetResponse struct {
	Core        schemaCoreRecord         `json:"core"`
	Plugins     []schemaPluginRecord     `json:"plugins"`
	Diagnostics []schemaDiagnosticRecord `json:"diagnostics"`
}

type schemaCoreRecord struct {
	ID         string          `json:"id"`
	Version    string          `json:"version"`
	Digest     string          `json:"digest"`
	CLIVersion string          `json:"cli_version"`
	Schema     json.RawMessage `json:"schema"`
}

type schemaPluginRecord struct {
	Provider          string                  `json:"provider"`
	PluginVersion     string                  `json:"plugin_version"`
	MetadataAvailable bool                    `json:"metadata_available"`
	Operations        []schemaOperationRecord `json:"operations"`
}

type schemaOperationRecord struct {
	Name        string                       `json:"name"`
	Description string                       `json:"description"`
	Inputs      map[string]schemaInputRecord `json:"inputs"`
	Outputs     []schemaOutputRecord         `json:"outputs"`
	Examples    []map[string]any             `json:"examples"`
	Deprecated  bool                         `json:"deprecated"`
	Replacement string                       `json:"replacement"`
}

type schemaInputRecord struct {
	HasDefault  *bool                    `json:"has_default,omitempty"`
	Type        string                   `json:"type"`
	Required    bool                     `json:"required"`
	Default     any                      `json:"default"`
	Description string                   `json:"description"`
	Validation  string                   `json:"validation"`
	Constraints []schemaConstraintRecord `json:"constraints"`
	Examples    []any                    `json:"examples"`
	Deprecated  bool                     `json:"deprecated"`
	Replacement string                   `json:"replacement"`
}

type schemaOutputRecord struct {
	Name        string                   `json:"name"`
	Type        string                   `json:"type"`
	Description string                   `json:"description"`
	Constraints []schemaConstraintRecord `json:"constraints"`
	Examples    []any                    `json:"examples"`
	Deprecated  bool                     `json:"deprecated"`
	Replacement string                   `json:"replacement"`
}

type schemaConstraintRecord struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

type schemaDiagnosticRecord struct {
	Path         string `json:"path"`
	Severity     string `json:"severity"`
	Code         string `json:"code"`
	Message      string `json:"message"`
	ManualAction string `json:"manual_action"`
}

func newSchemaCommand(config *Config) *cobra.Command {
	command := &cobra.Command{
		Use: "schema", Short: "Discover workflow schemas and step catalogs",
		SilenceUsage: true,
	}
	command.AddCommand(newSchemaListCommand(config))
	command.AddCommand(newSchemaGetCommand(config), newCatalogCommand(config))
	return command
}

func newSchemaListCommand(config *Config) *cobra.Command {
	return &cobra.Command{
		Use:         "list",
		Annotations: map[string]string{annotationSchemaDiscovery: "true"},
		RunE: func(command *cobra.Command, args []string) error {
			if config.commandCleanup != nil {
				defer config.commandCleanup()
			}
			if len(args) != 0 {
				return schemaCommandInputError("schema list accepts no arguments", nil)
			}
			return runSchemaList(command, config)
		},
	}
}

func newSchemaGetCommand(config *Config) *cobra.Command {
	return &cobra.Command{
		Use:         "get <version>",
		Annotations: map[string]string{annotationSchemaDiscovery: "true"},
		RunE: func(command *cobra.Command, args []string) error {
			if config.commandCleanup != nil {
				defer config.commandCleanup()
			}
			if len(args) != 1 {
				return schemaCommandInputError("schema get requires exactly one version argument", nil)
			}
			return runSchemaGet(command, config, args[0])
		},
	}
}

func runSchemaList(command *cobra.Command, config *Config) error {
	if config.SchemaFacade == nil {
		return schemaCommandInputError("schema service is unavailable", nil)
	}
	artifacts, err := config.SchemaFacade.ListSchemas(command.Context())
	if err != nil {
		return schemaCommandError(err)
	}
	slices.SortFunc(artifacts, func(left, right schema.Artifact) int {
		if byID := strings.Compare(left.Reference.ID, right.Reference.ID); byID != 0 {
			return byID
		}
		return left.Reference.Version.Compare(right.Reference.Version)
	})
	records := make([]schemaListRecord, len(artifacts))
	for i := range artifacts {
		records[i] = schemaListRecord{
			ID: artifacts[i].Reference.ID, Version: artifacts[i].Reference.Version.String(),
			Digest: artifacts[i].Digest, CLIVersion: artifacts[i].CLIVersion,
		}
	}
	return json.NewEncoder(command.OutOrStdout()).Encode(records)
}

func runSchemaGet(command *cobra.Command, config *Config, version string) error {
	reference, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	if err != nil {
		return schemaCommandInputError("invalid schema version "+version, err)
	}
	if config.SchemaFacade == nil {
		return schemaCommandInputError("schema service is unavailable", nil)
	}
	artifact, err := config.SchemaFacade.GetSchema(command.Context(), reference)
	if err != nil {
		return schemaCommandError(err)
	}
	plugins, diagnostics, err := config.SchemaFacade.ListPluginSchemas(command.Context())
	if err != nil {
		return schemaCommandError(err)
	}
	response := schemaGetResponse{
		Core: schemaCoreRecord{
			ID: artifact.Reference.ID, Version: artifact.Reference.Version.String(),
			Digest: artifact.Digest, CLIVersion: artifact.CLIVersion,
			Schema: json.RawMessage(artifact.Content),
		},
		Plugins:     renderPluginSchemas(plugins, false),
		Diagnostics: renderSchemaDiagnostics(diagnostics),
	}
	return json.NewEncoder(command.OutOrStdout()).Encode(response)
}

func schemaCommandInputError(message string, cause error) error {
	return domainerrors.NewUserError(
		domainerrors.ErrorCodeUserInputValidationFailed,
		message,
		nil,
		cause,
	)
}

func schemaCommandError(err error) error {
	var structured *domainerrors.StructuredError
	if errors.As(err, &structured) {
		return structured
	}
	return err
}

func renderPluginSchemas(plugins []schema.PluginSchema, catalog bool) []schemaPluginRecord {
	slices.SortFunc(plugins, func(left, right schema.PluginSchema) int {
		if byProvider := strings.Compare(left.Provider, right.Provider); byProvider != 0 {
			return byProvider
		}
		return strings.Compare(left.PluginVersion, right.PluginVersion)
	})
	records := make([]schemaPluginRecord, len(plugins))
	for i := range plugins {
		operations := []pluginmodel.OperationSchema{}
		if plugins[i].MetadataAvailable {
			operations = slices.Clone(plugins[i].Operations)
		}
		slices.SortFunc(operations, func(left, right pluginmodel.OperationSchema) int {
			return strings.Compare(left.Name, right.Name)
		})
		records[i] = schemaPluginRecord{
			Provider: plugins[i].Provider, PluginVersion: plugins[i].PluginVersion,
			MetadataAvailable: plugins[i].MetadataAvailable,
			Operations:        renderOperationSchemas(operations, catalog),
		}
	}
	return records
}

func renderOperationSchemas(operations []pluginmodel.OperationSchema, catalog bool) []schemaOperationRecord {
	records := make([]schemaOperationRecord, len(operations))
	for i := range operations {
		op := &operations[i]
		inputs := make(map[string]schemaInputRecord, len(op.Inputs))
		for name := range op.Inputs {
			input := op.Inputs[name]
			var hasDefault *bool
			if catalog {
				present := input.Default != nil || input.ExplicitNullDefault
				hasDefault = &present
			}
			inputs[name] = schemaInputRecord{
				HasDefault: hasDefault,
				Type:       input.Type, Required: input.Required, Default: input.Default,
				Description: input.Description, Validation: input.Validation,
				Constraints: renderConstraints(input.Constraints), Examples: input.Examples,
				Deprecated: input.Deprecated, Replacement: input.Replacement,
			}
		}
		outputs := make([]schemaOutputRecord, len(op.OutputSchemas))
		for outputIndex := range op.OutputSchemas {
			output := op.OutputSchemas[outputIndex]
			outputs[outputIndex] = schemaOutputRecord{
				Name: output.Name, Type: output.Type, Description: output.Description,
				Constraints: renderConstraints(output.Constraints), Examples: output.Examples,
				Deprecated: output.Deprecated, Replacement: output.Replacement,
			}
		}
		records[i] = schemaOperationRecord{
			Name: op.Name, Description: op.Description,
			Inputs: inputs, Outputs: outputs, Examples: op.Examples,
			Deprecated: op.Deprecated, Replacement: op.Replacement,
		}
	}
	return records
}

func renderConstraints(constraints []pluginmodel.Constraint) []schemaConstraintRecord {
	records := make([]schemaConstraintRecord, len(constraints))
	for i := range constraints {
		records[i] = schemaConstraintRecord{Name: constraints[i].Name, Value: constraints[i].Value}
	}
	slices.SortFunc(records, func(left, right schemaConstraintRecord) int {
		return strings.Compare(left.Name, right.Name)
	})
	return records
}

func renderSchemaDiagnostics(diagnostics []schema.Diagnostic) []schemaDiagnosticRecord {
	slices.SortFunc(diagnostics, func(left, right schema.Diagnostic) int {
		leftKey := left.Path + "\x00" + string(left.Code) + "\x00" + string(left.Severity) + "\x00" + left.Message
		rightKey := right.Path + "\x00" + string(right.Code) + "\x00" + string(right.Severity) + "\x00" + right.Message
		return strings.Compare(leftKey, rightKey)
	})
	return schemaDiagnosticRecords(diagnostics)
}

func schemaDiagnosticRecords(diagnostics []schema.Diagnostic) []schemaDiagnosticRecord {
	records := make([]schemaDiagnosticRecord, len(diagnostics))
	for i := range diagnostics {
		records[i] = schemaDiagnosticRecord{
			Path: diagnostics[i].Path, Severity: string(diagnostics[i].Severity),
			Code: string(diagnostics[i].Code), Message: diagnostics[i].Message,
			ManualAction: diagnostics[i].ManualAction,
		}
	}
	return records
}
