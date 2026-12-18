package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/spf13/cobra"
)

const annotationStepCatalog = "awf.step-catalog"

type catalogResponse struct {
	Inventory      *pluginInventory         `json:"inventory,omitempty"`
	CatalogVersion string                   `json:"catalog_version"`
	SchemaID       string                   `json:"schema_id"`
	SchemaVersion  string                   `json:"schema_version"`
	SchemaDigest   string                   `json:"schema_digest"`
	CLIVersion     string                   `json:"cli_version"`
	Core           *catalogCore             `json:"core"`
	Environment    *catalogEnvironment      `json:"environment,omitempty"`
	Diagnostics    []schemaDiagnosticRecord `json:"diagnostics"`
}

type catalogCore struct {
	Fields           map[string]json.RawMessage `json:"fields"`
	MinimumTerminals int                        `json:"minimum_terminals"`

	Steps       []catalogStep             `json:"steps"`
	Internal    []catalogStep             `json:"internal"`
	Refinements map[string]map[string]any `json:"refinements"`
	Operations  []schemaOperationRecord   `json:"operations"`
}

type catalogEnvironment struct {
	BuiltinAvailability map[string]bool `json:"builtin_availability"`

	Providers   []catalogProvider        `json:"providers"`
	Plugins     []catalogOperationPlugin `json:"plugins"`
	StepPlugins []catalogStepPlugin      `json:"step_plugins"`
	Diagnostics []schemaDiagnosticRecord `json:"diagnostics"`
}

type catalogOperationPlugin struct {
	schemaPluginRecord
	Available      bool     `json:"available"`
	OperationNames []string `json:"operation_names"`
}

type catalogProvider struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

type catalogStepPlugin struct {
	Provider  string        `json:"provider"`
	Version   string        `json:"plugin_version"`
	Available bool          `json:"available"`
	Steps     []catalogStep `json:"steps"`
}

func newCatalogCommand(config *Config) *cobra.Command {
	var environment, installed bool
	cmd := &cobra.Command{
		Use: "catalog <version>", Short: "Describe authorable steps, fields and routes for a workflow schema (JSON)",
		Example:     "  awf schema catalog 1.2.0 -f json\n  awf schema catalog 1.2.0 --installed -f json\n  awf schema catalog 1.2.0 --environment -f json",
		Annotations: map[string]string{annotationStepCatalog: "true"}, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := loadCatalog(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if installed || environment {
				response.Inventory, err = loadPluginInventory(cmd.Context(), config, response)
				if err != nil {
					return err
				}
			}
			if environment && response.Core != nil {
				response.Environment, err = discoverCatalogEnvironment(cmd.Context(), config, response.Core)
				if err != nil {
					return err
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(response)
		},
	}
	cmd.Flags().BoolVar(&installed, "installed", false, "Inspect installed plugin manifests without starting plugins")
	cmd.Flags().BoolVar(&environment, "environment", false, "Probe local providers and initialize installed plugins for metadata")
	return cmd
}

func loadCatalog(ctx context.Context, version string) (*catalogResponse, error) {
	ref, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	if err != nil {
		return nil, schemaCommandInputError("invalid schema version "+version, err)
	}
	catalog, err := repository.NewEmbeddedSchemaCatalogue(schemaHostVersion())
	if err != nil {
		return nil, err
	}
	artifact, err := catalog.GetSchema(ctx, ref)
	if err != nil {
		return nil, err
	}
	response := &catalogResponse{CatalogVersion: "1.1.0", SchemaID: ref.ID, SchemaVersion: ref.Version.String(), SchemaDigest: artifact.Digest, CLIVersion: Version, Diagnostics: []schemaDiagnosticRecord{}}
	if response.SchemaVersion != "1.2.0" {
		response.Diagnostics = append(response.Diagnostics, schemaDiagnosticRecord{Path: "schema.version", Severity: "warning", Code: "catalog_unavailable", Message: "No step metadata for this workflow schema", ManualAction: "Use schema get and retain the original YAML."})
		return response, nil
	}
	// Core schemas use Go field names for nested inputs and outputs.
	// Decode them into the same domain types used by live plugin discovery.
	var doc struct {
		Fields     []json.RawMessage
		Operations []struct {
			Name        string
			Description string
			Inputs      map[string]pluginmodel.InputSchema
			Outputs     []pluginmodel.OutputSchema
		}
	}
	if err = json.Unmarshal(artifact.Content, &doc); err != nil {
		return nil, fmt.Errorf("read catalog operations: %w", err)
	}
	operations := make([]pluginmodel.OperationSchema, len(doc.Operations))
	for i, op := range doc.Operations {
		operations[i] = pluginmodel.OperationSchema{Name: op.Name, Description: op.Description, Inputs: op.Inputs, OutputSchemas: op.Outputs}
	}
	fields := make(map[string]json.RawMessage)
	for _, raw := range doc.Fields {
		var field struct{ Path string }
		if err = json.Unmarshal(raw, &field); err != nil {
			return nil, fmt.Errorf("read catalog field: %w", err)
		}
		if path, ok := strings.CutPrefix(field.Path, "states.*."); ok {
			fields[path] = raw
		}
	}
	response.Core = &catalogCore{
		Fields: fields, MinimumTerminals: 1,
		Steps: builtinCatalogSteps(), Refinements: catalogRefinements(), Operations: renderOperationSchemas(operations, true),
		Internal: []catalogStep{{Type: "terminal", Label: "Inline failure", Group: "Internal", Description: "Synthesized from on_failure under __inline_error_<state>.", Terminal: true, Fields: []string{"message"}, Routes: []catalogRoute{}, Templates: []string{}}},
	}
	return response, nil
}

func discoverCatalogEnvironment(ctx context.Context, config *Config, core *catalogCore) (*catalogEnvironment, error) {
	providers, err := catalogProviders()
	if err != nil {
		return nil, err
	}
	env := &catalogEnvironment{Providers: providers, BuiltinAvailability: map[string]bool{}, Plugins: []catalogOperationPlugin{}, StepPlugins: []catalogStepPlugin{}, Diagnostics: []schemaDiagnosticRecord{}}
	plugins, err := initSchemaPluginSystem(ctx, config, &cliLogger{silent: true})
	if plugins != nil && plugins.Cleanup != nil {
		defer plugins.Cleanup()
	}
	if err != nil {
		return nil, fmt.Errorf("initialize catalog plugins: %w", err)
	}
	for i := range core.Operations {
		name := core.Operations[i].Name
		owner, _, _ := strings.Cut(name, ".")
		env.BuiltinAvailability[name] = plugins.Service == nil || plugins.Service.IsPluginEnabled(owner)
	}
	if plugins.RPCManager == nil {
		return env, nil
	}
	schemas, diagnostics, err := plugins.RPCManager.ListPluginSchemas(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// RPC errors may include private plugin configuration. Preserve other discovery results.
		env.Diagnostics = append(env.Diagnostics, schemaDiagnosticRecord{Code: "operation_discovery_failed", Severity: "error", Path: "plugins", Message: "Plugin operation metadata request failed", ManualAction: "Check plugin health and retry discovery."})
		env.addStepPlugins(plugins.RPCManager.List())
		return env, nil
	}
	infos := plugins.RPCManager.List()
	env.Plugins = catalogOperationPlugins(schemas, infos)
	env.Diagnostics = renderSchemaDiagnostics(diagnostics)
	for i := range env.Diagnostics {
		if env.Diagnostics[i].ManualAction == "" {
			env.Diagnostics[i].ManualAction = "Check plugin compatibility and install a version publishing operation schemas."
		}
	}
	env.addStepPlugins(infos)
	return env, nil
}

func catalogOperationPlugins(schemas []schema.PluginSchema, infos []*pluginmodel.PluginInfo) []catalogOperationPlugin {
	byName := make(map[string]*pluginmodel.PluginInfo, len(infos))
	for _, info := range infos {
		if info != nil && info.Manifest != nil {
			byName[info.Manifest.Name] = info
		}
	}
	records := renderPluginSchemas(schemas, true)
	plugins := make([]catalogOperationPlugin, len(records))
	for i := range records {
		plugin := &plugins[i]
		plugin.schemaPluginRecord = records[i]
		plugin.OperationNames = []string{}
		if info := byName[plugin.Provider]; info != nil {
			plugin.Available = info.IsActive()
			plugin.OperationNames = append(plugin.OperationNames, info.Operations...)
		}
		for j := range plugin.Operations {
			plugin.OperationNames = append(plugin.OperationNames, plugin.Operations[j].Name)
		}
		slices.Sort(plugin.OperationNames)
		plugin.OperationNames = slices.Compact(plugin.OperationNames)
	}
	return plugins
}

func (env *catalogEnvironment) addStepPlugins(infos []*pluginmodel.PluginInfo) {
	for _, info := range infos {
		if info == nil || info.Manifest == nil || !info.Manifest.HasCapability(pluginmodel.CapabilityStepTypes) {
			continue
		}
		plugin := catalogStepPlugin{Provider: info.Manifest.Name, Version: info.Manifest.Version, Available: info.IsActive(), Steps: []catalogStep{}}
		names := slices.Clone(info.StepTypes)
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			if !workflow.IsQualifiedStepType(name) {
				continue
			}
			step := pluginCatalogStep(name, plugin.Available)
			plugin.Steps = append(plugin.Steps, step)
		}
		env.StepPlugins = append(env.StepPlugins, plugin)
	}
	slices.SortFunc(env.StepPlugins, func(a, b catalogStepPlugin) int { return strings.Compare(a.Provider, b.Provider) })
	for _, plugin := range env.StepPlugins {
		d := schemaDiagnosticRecord{Path: "plugins." + plugin.Provider + ".config", Severity: "warning", Code: "plugin_config_unavailable", Message: "Step discovery supplies no config schema", ManualAction: "Edit config as a mapping using the plugin documentation."}
		if !plugin.Available || len(plugin.Steps) == 0 {
			d.Code = "plugin_steps_unavailable"
			d.Message = "No usable step types reported"
			d.ManualAction = "Check plugin installation, compatibility and step_types support."
		}
		env.Diagnostics = append(env.Diagnostics, d)
	}
}

func catalogProviders() ([]catalogProvider, error) {
	registry := agents.NewAgentRegistry()
	if err := registry.RegisterDefaults(nil); err != nil {
		return nil, fmt.Errorf("register catalog providers: %w", err)
	}
	project, err := loadProjectConfig(&cliLogger{silent: true})
	if err != nil {
		return nil, schemaCommandInputError("check project configuration for provider discovery", nil)
	}
	aliases, err := agents.LoadAliases(project)
	if err != nil {
		return nil, schemaCommandInputError("check agent alias configuration", nil)
	}
	registry.SetAliases(aliases)
	names := append(registry.List(), registry.AliasNames()...)
	slices.Sort(names)
	providers := make([]catalogProvider, 0, len(names))
	for _, name := range slices.Compact(names) {
		target, _ := registry.ResolveAlias(name)
		provider, lookupErr := registry.Get(target)
		providers = append(providers, catalogProvider{name, lookupErr == nil && provider.Validate() == nil})
	}
	return providers, nil
}

func pluginCatalogStep(name string, available bool) catalogStep {
	step := actionStep(workflow.StepType(name), name, "Run a plugin step with plugin-defined configuration.", "type: "+name+"\nconfig: {}")
	step.Group = "Plugins"
	step.Authorable = available
	step.Fields = append(step.Fields, "config")
	step.Routes = actionRoutes("success_or_nonzero_exit")
	return step
}
