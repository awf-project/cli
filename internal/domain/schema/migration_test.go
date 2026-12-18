package schema_test

import (
	"errors"
	"testing"

	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationPreservesChangedDefaultsAndReportsRemovedFields(t *testing.T) {
	v100 := mustReference(t, "1.0.0")
	v110 := mustReference(t, "1.1.0")
	v120 := mustReference(t, "1.2.0")
	legacyValue := "do-not-log --token workflow-secret"
	document := mapDocumentView{
		"steps[0].legacy_command": legacyValue,
	}
	rules := []schema.MigrationRule{
		{
			Source: v110,
			Target: v120,
			Apply: func(view schema.DocumentView) ([]schema.Edit, []schema.Diagnostic) {
				if !view.Has("steps[0].legacy_command") {
					return noMigrationChanges()
				}
				return nil, []schema.Diagnostic{{
					Path:         "steps[0].legacy_command",
					Severity:     schema.SeverityError,
					Code:         schema.DiagnosticCode("schema_manual_resolution_required"),
					Message:      "field was removed from the target schema",
					ManualAction: "replace the legacy command with a supported operation",
				}}
			},
		},
		{
			Source: v100,
			Target: v110,
			Apply: func(view schema.DocumentView) ([]schema.Edit, []schema.Diagnostic) {
				if view.Has("steps[0].timeout") {
					return noMigrationChanges()
				}
				return []schema.Edit{{
					Path:      "steps[0].timeout",
					Operation: schema.EditSet,
					Value:     30,
				}}, nil
			},
		},
	}
	graph, err := schema.NewMigrationGraph(rules)
	require.NoError(t, err)

	t.Run("orders adjacent rules and produces representation neutral edits", func(t *testing.T) {
		path, pathErr := graph.Path(v100, v120)
		require.NoError(t, pathErr)
		require.Len(t, path, 2)
		assert.Equal(t, []schema.Reference{v100, v110}, []schema.Reference{path[0].Source, path[1].Source})
		assert.Equal(t, []schema.Reference{v110, v120}, []schema.Reference{path[0].Target, path[1].Target})
		path[0].Source = v120
		freshPath, pathErr := graph.Path(v100, v120)
		require.NoError(t, pathErr)
		assert.Equal(t, v100, freshPath[0].Source)

		plan, planErr := graph.Plan(v100, v120, document)
		require.NoError(t, planErr)
		assert.Equal(t, v100, plan.Source)
		assert.Equal(t, v120, plan.Target)
		require.Len(t, plan.Rules, 2)
		assert.Equal(t, []schema.Reference{v100, v110}, []schema.Reference{plan.Rules[0].Source, plan.Rules[1].Source})
		assert.Equal(t, []schema.Reference{v110, v120}, []schema.Reference{plan.Rules[0].Target, plan.Rules[1].Target})
		assert.Equal(t, []schema.Edit{{Path: "steps[0].timeout", Operation: schema.EditSet, Value: 30}}, plan.Edits)
		require.Len(t, plan.Diagnostics, 1)
		assert.Equal(t, "steps[0].legacy_command", plan.Diagnostics[0].Path)
		assert.Equal(t, schema.DiagnosticCode("schema_manual_resolution_required"), plan.Diagnostics[0].Code)
		assertDiagnosticIsSafe(t, plan.Diagnostics[0], []string{legacyValue, "workflow-secret", "30"})
	})

	t.Run("returns an empty edit plan when source already equals target", func(t *testing.T) {
		plan, planErr := graph.Plan(v120, v120, document)
		require.NoError(t, planErr)
		assert.Equal(t, v120, plan.Source)
		assert.Equal(t, v120, plan.Target)
		assert.Empty(t, plan.Rules)
		assert.Empty(t, plan.Edits)
		assert.Empty(t, plan.Diagnostics)
	})

	t.Run("reports a missing adjacent migration edge", func(t *testing.T) {
		v200 := mustReference(t, "2.0.0")
		_, pathErr := graph.Path(v100, v200)

		var unavailable *schema.MigrationUnavailableError
		require.ErrorAs(t, pathErr, &unavailable)
		assert.Equal(t, v100, unavailable.Source)
		assert.Equal(t, v200, unavailable.Target)
		assert.Equal(t, "no migration path from awf.workflow@1.0.0 to awf.workflow@2.0.0", unavailable.Error())
		assertErrorDiagnostic(t, pathErr, "schema.version", "schema_migration_unavailable")
	})

	t.Run("rejects a migration that skips a registered intermediate version", func(t *testing.T) {
		directRule := schema.MigrationRule{
			Source: v100,
			Target: v120,
			Apply:  func(schema.DocumentView) ([]schema.Edit, []schema.Diagnostic) { return noMigrationChanges() },
		}

		_, graphErr := schema.NewMigrationGraph(append(rules, directRule))

		require.EqualError(t, graphErr,
			"invalid migration rule from awf.workflow@1.0.0 to awf.workflow@1.2.0: registered intermediate version awf.workflow@1.1.0 must be migrated through explicitly")
	})

	t.Run("exposes manual resolution as a typed error", func(t *testing.T) {
		diagnostic := schema.Diagnostic{
			Path:         "steps[0].legacy_command",
			Severity:     schema.SeverityError,
			Code:         schema.DiagnosticCode("schema_manual_resolution_required"),
			Message:      "field was removed from the target schema",
			ManualAction: "replace the legacy command with a supported operation",
		}
		manualErr := error(&schema.ManualResolutionError{Diagnostic: diagnostic})

		var manual *schema.ManualResolutionError
		require.True(t, errors.As(manualErr, &manual))
		assert.Equal(t, diagnostic, manual.Diagnostic)
		assert.Equal(t, "migration requires manual resolution at steps[0].legacy_command", manual.Error())
		assertDiagnosticIsSafe(t, manual.Diagnostic, []string{legacyValue, "workflow-secret"})
	})
}

func noMigrationChanges() ([]schema.Edit, []schema.Diagnostic) {
	var edits []schema.Edit
	var diagnostics []schema.Diagnostic
	return edits, diagnostics
}

type mapDocumentView map[string]any

func (v mapDocumentView) Lookup(path string) (any, bool) {
	value, ok := v[path]
	return value, ok
}

func (v mapDocumentView) Has(path string) bool {
	_, ok := v[path]
	return ok
}
