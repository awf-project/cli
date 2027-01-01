package main

import (
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/sql/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLSchemasMatchContract(t *testing.T) {
	defaults := contract.Defaults{Backend: "postgres", DefaultLimit: 37}
	descriptors := contract.Contracts(defaults)
	names := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		name := strings.TrimPrefix(descriptor.Name, "sql.")
		names = append(names, name)
		t.Run(name, func(t *testing.T) {
			checkSQLSchema(t, name, defaults, descriptor)
			if descriptor.Name != contract.OperationQuery {
				return
			}
			fallback := contract.Defaults{Backend: "mysql"}
			for _, candidate := range contract.Contracts(fallback) {
				if candidate.Name == descriptor.Name {
					checkSQLSchema(t, name, fallback, candidate)
				}
			}
		})
	}
	assert.ElementsMatch(t, names, operationNames(defaults))

	t.Run("unknown_operation", func(t *testing.T) {
		meta, ok := operationSchema("show_create_table", defaults)
		assert.False(t, ok)
		assert.Equal(t, sdk.OperationMeta{}, meta)
	})
}

func checkSQLSchema(t *testing.T, name string, defaults contract.Defaults, descriptor contract.Contract) {
	t.Helper()
	meta, ok := operationSchema(name, defaults)
	require.True(t, ok, "missing schema for %s", name)

	inputs := make([]sdk.InputMeta, 0, len(descriptor.Inputs))
	for key, field := range descriptor.Inputs {
		input := sdk.InputMeta{Name: key, Type: field.Type, Required: field.Required, Validation: field.Validation}
		if key == "backend" {
			input.HasDefault = true
			input.Default = sqlJSON(t, field.Default)
		}
		inputs = append(inputs, input)
	}
	assert.ElementsMatch(t, inputs, meta.Inputs)

	outputs := make([]string, len(meta.Outputs))
	for i := range meta.Outputs {
		outputs[i] = meta.Outputs[i].Name
	}
	assert.ElementsMatch(t, descriptor.Outputs, outputs)
}

func TestSQLManifestGrantsExactOperations(t *testing.T) {
	manifest, err := pluginmgr.NewManifestParser().ParseFile("plugin.yaml")
	approved := make([]pluginmodel.QualifiedOperation, 0, 18)
	for _, target := range []string{"sql-postgres", "sql-mysql", "sql-mariadb"} {
		for _, verb := range []string{"query", "execute", "transaction", "schema", "tables", "explain"} {
			approved = append(approved, pluginmodel.QualifiedOperation{Plugin: target, Operation: verb})
		}
	}

	t.Run("approved_pairs", func(t *testing.T) {
		require.NoError(t, err)
		assert.Equal(t, "sql", manifest.Name)
		assert.Equal(t, "AWF Project", manifest.Author)
		assert.Equal(t, "MIT", manifest.License)
		assert.Equal(t, "1.0.0", manifest.Version)
		assert.Equal(t, ">=0.13.0", manifest.AWFVersion)
		assert.ElementsMatch(t, []string{"operations", "delegation"}, manifest.Capabilities)
		assert.Len(t, manifest.Config, 2)
		assert.Equal(t, "string", manifest.Config["backend"].Type)
		assert.True(t, manifest.Config["backend"].Required)
		assert.Equal(t, "integer", manifest.Config["default_limit"].Type)
		assert.False(t, manifest.Config["default_limit"].Required)
		assert.ElementsMatch(t, approved, manifest.Delegation.Allow)
	})

	t.Run("excludes_native_verbs", func(t *testing.T) {
		require.NoError(t, err)
		seen := make(map[pluginmodel.QualifiedOperation]bool)
		for _, grant := range manifest.Delegation.Allow {
			assert.NotContains(t, grant.Plugin+grant.Operation, "*")
			assert.False(t, seen[grant], "duplicate grant %v", grant)
			seen[grant] = true
			assert.Contains(t, approved, grant)
		}
		assert.False(t, manifest.AllowsDelegation(pluginmodel.QualifiedOperation{
			Plugin: "sql-mysql", Operation: "show_create_table",
		}))
	})
}
