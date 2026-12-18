package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func installCatalogFixture(t *testing.T, cfg *Config, dir, manifest string, binary bool) {
	t.Helper()
	path := filepath.Join(cfg.PluginsDir, dir)
	require.NoError(t, os.MkdirAll(path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "plugin.yaml"), []byte(manifest), 0o600)) //nolint:gosec // G703: controlled fixture name under t.TempDir().
	if binary {
		require.NoError(t, os.WriteFile(infrastructurePlugin.PluginBinaryPath(path), []byte("#!/bin/sh\ntouch '"+filepath.Join(cfg.PluginsDir, "started")+"'\n"), 0o700))
	}
}

func readInventory(t *testing.T, cfg *Config, version string) *catalogResponse {
	t.Helper()
	data, err := executeSchemaCommand(cfg, "catalog", version, "--installed")
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-fixture")
	var response catalogResponse
	require.NoError(t, json.Unmarshal(data, &response))
	require.NotNil(t, response.Inventory)
	return &response
}

func TestCatalogInstalledForms(t *testing.T) {
	cfg := &Config{PluginsDir: t.TempDir(), StoragePath: t.TempDir()}
	for _, id := range []string{"database", "echo", "security-validator"} {
		dir := "awf-plugin-" + id
		data, err := os.ReadFile(filepath.Join("../../../examples/plugins", dir, "plugin.yaml"))
		require.NoError(t, err)
		installCatalogFixture(t, cfg, dir, string(data), true)
	}
	catalog := readInventory(t, cfg, "1.2.0")
	require.Empty(t, catalog.Inventory.Diagnostics)
	require.Len(t, catalog.Inventory.Providers, 6)
	var operationStep *catalogStep
	for i := range catalog.Core.Steps {
		step := &catalog.Core.Steps[i]
		if step.Selector == "operation" {
			operationStep = step
		}
	}
	require.NotNil(t, operationStep)
	count := 0
	for _, provider := range catalog.Inventory.Providers {
		for key, capability := range provider.Capabilities {
			for i := range capability.Forms {
				form := &capability.Forms[i]
				if key == "validators" {
					require.Nil(t, form.Step)
					require.ElementsMatch(t, []string{"workflow", "step"}, form.Scope)
					continue
				}
				count++
				step := form.Step
				if step == nil {
					step = operationStep
				}
				require.NotEmpty(t, step.Routes)
				state := map[string]any{"type": step.Type, step.InputField: form.Examples[0], "on_success": "done"}
				if step.Selector != "" {
					state[step.Selector] = form.Name
				}
				checkCatalogState(t, form, state)
			}
		}
	}
	require.Equal(t, 3, count)
	require.NoFileExists(t, filepath.Join(cfg.PluginsDir, "started"))
	for _, version := range []string{"1.0.0", "1.1.0"} {
		old := readInventory(t, cfg, version)
		require.Nil(t, old.Core)
		require.Len(t, old.Inventory.Providers, 3)
		for _, p := range old.Inventory.Providers {
			for _, capability := range p.Capabilities {
				require.Equal(t, "schema_incompatible", capability.Status)
				require.Empty(t, capability.Forms)
			}
		}
	}
}

func checkCatalogState(t *testing.T, form *inventoryForm, state map[string]any) {
	t.Helper()
	data, err := yaml.Marshal(map[string]any{"name": "generated", "states": map[string]any{"initial": "start", "start": state, "done": map[string]any{"type": "terminal", "status": "success"}}})
	require.NoError(t, err)
	artifact, _, err := repository.GenerateCurrentWorkflowSchema()
	require.NoError(t, err)
	wf, ds, err := repository.NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(context.Background(), artifact, "generated.yaml", data)
	require.NoError(t, err)
	require.Empty(t, ds, string(data))
	require.NoError(t, wf.Validate(nil, func(name string) bool { return name == form.Name }))
	parsed := wf.Steps["start"]
	inputs := parsed.Config
	if form.Step == nil {
		inputs = parsed.OperationInputs
		require.Equal(t, form.Name, parsed.Operation)
	}
	require.Equal(t, form.Examples[0], inputs)
	schema := &pluginmodel.OperationSchema{Name: form.Name, Inputs: map[string]pluginmodel.InputSchema{}}
	for key := range form.Inputs {
		field := form.Inputs[key]
		schema.Inputs[key] = pluginmodel.InputSchema{Type: field.Type, Required: field.Required}
	}
	require.NoError(t, operation.ValidateInputs(schema, inputs))
	require.Error(t, operation.ValidateInputs(schema, map[string]any{}))
}

func TestCatalogInventoryIsolation(t *testing.T) {
	cfg := &Config{PluginsDir: t.TempDir(), StoragePath: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(cfg.StoragePath, "plugins.json"), []byte(`{"off":{"enabled":false,"config":{"api":"private-fixture"}}}`), 0o600))
	manifest := func(name string) string {
		return fmt.Sprintf("name: %s\nversion: 1.0.0\nawf_version: '>=0.1.0'\ncapabilities: [operations]\nconfig: {token: {type: string, default: private-fixture}}\n", name)
	}
	descriptor := `authoring: |
  {"protocol":1,"workflow_versions":["1.2.0"],"capabilities":{"operations":[],"validators":[{"name":"bad","inputs":{}}]}}
`
	installCatalogFixture(t, cfg, "legacy", manifest("legacy"), true)
	installCatalogFixture(t, cfg, "off", manifest("off"), true)
	installCatalogFixture(t, cfg, "unavailable", manifest("broken"), false)
	installCatalogFixture(t, cfg, "future", strings.Replace(manifest("future"), "0.1.0", "9900.0.0", 1), true)
	installCatalogFixture(t, cfg, "collision", manifest("github"), true)
	installCatalogFixture(t, cfg, "unknown", strings.Replace(manifest("unknown"), "operations", "other", 1), true)
	installCatalogFixture(t, cfg, "zduplicate", manifest("legacy"), true)
	installCatalogFixture(t, cfg, "bad", manifest("bad")+"authoring: 'private-fixture'\n", true)
	installCatalogFixture(t, cfg, "partial", strings.Replace(manifest("partial"), "operations", "operations, validators", 1)+descriptor, true)
	installCatalogFixture(t, cfg, "unsupported", manifest("unsupported")+strings.Replace(descriptor, `"protocol":1`, `"protocol":9`, 1), true)
	first := readInventory(t, cfg, "1.2.0")
	second := readInventory(t, cfg, "1.2.0")
	require.Equal(t, first.Inventory, second.Inventory)
	got := map[string]string{}
	last := ""
	for _, p := range first.Inventory.Providers {
		require.Greater(t, p.Provider, last)
		last = p.Provider
		got[p.Provider] = p.Capabilities["operations"].Status
		if p.Provider == "partial" {
			require.Equal(t, "metadata_invalid", p.Capabilities["validators"].Status)
		}
	}
	require.Equal(t, map[string]string{"github": "core", "http": "core", "notify": "core", "off": "disabled", "future": "incompatible", "legacy": "metadata_missing", "broken": "unavailable", "partial": "empty", "unsupported": "unsupported_protocol", "bad": "metadata_invalid"}, got)
	codes := make([]string, 0, len(first.Inventory.Diagnostics))
	for _, d := range first.Inventory.Diagnostics {
		codes = append(codes, d.Code)
		require.NotEmpty(t, d.ManualAction)
	}
	require.Contains(t, codes, "plugin_duplicate_provider")
	require.Contains(t, codes, "plugin_unknown_capability")
	installCatalogFixture(t, cfg, "legacy", manifest("legacy")+descriptor, true)
	changed := readInventory(t, cfg, "1.2.0")
	require.NotEqual(t, first.Inventory.Fingerprint, changed.Inventory.Fingerprint)
	require.Equal(t, first.SchemaDigest, changed.SchemaDigest)
	require.NoFileExists(t, filepath.Join(cfg.PluginsDir, "started"))
}

func TestCatalogGeneratorPublishesEchoContract(t *testing.T) {
	cfg := &Config{PluginsDir: t.TempDir(), StoragePath: t.TempDir()}
	generated := strings.ReplaceAll(pluginYAMLTemplate, "{{.RuntimeID}}", "scaffold")
	installCatalogFixture(t, cfg, "scaffold", generated, true)
	data, err := os.ReadFile("../../../examples/plugins/awf-plugin-echo/plugin.yaml")
	require.NoError(t, err)
	installCatalogFixture(t, cfg, "echo", string(data), true)
	catalog := readInventory(t, cfg, "1.2.0")
	require.Empty(t, catalog.Inventory.Diagnostics)
	forms := map[string]inventoryForm{}
	for _, provider := range catalog.Inventory.Providers {
		if provider.Status == "builtin" {
			continue
		}
		ops := provider.Capabilities["operations"]
		require.Equal(t, "available", ops.Status)
		require.Len(t, ops.Forms, 1)
		form := ops.Forms[0]
		require.Equal(t, provider.Provider+".echo", form.Name)
		form.Name = "echo"
		forms[provider.Provider] = form
	}
	require.Len(t, forms, 2)
	require.Equal(t, forms["echo"], forms["scaffold"])
}
