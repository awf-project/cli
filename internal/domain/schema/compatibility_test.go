package schema_test

import (
	"fmt"
	"testing"

	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/pkg/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	_ func() *schema.CompatibilityPolicy                                            = schema.NewCompatibilityPolicy
	_ func(*schema.CompatibilityPolicy, registry.Version) (schema.Reference, error) = (*schema.CompatibilityPolicy).SchemaForRelease
	_ func(*schema.CompatibilityPolicy) []schema.CompatibilityEpoch                 = (*schema.CompatibilityPolicy).Epochs
	_ func(*schema.CompatibilityPolicy) []schema.MigrationRule                      = (*schema.CompatibilityPolicy).MigrationRules
)

func TestCompatibilityWindowMapsReleasedContractsToSchemaVersions(t *testing.T) {
	policy := schema.NewCompatibilityPolicy()
	tests := []struct {
		release string
		schema  string
	}{
		{release: "0.4.0", schema: "1.0.0"},
		{release: "0.6.0", schema: "1.0.0"},
		{release: "0.7.0", schema: "1.1.0"},
		{release: "0.11.6", schema: "1.1.0"},
		{release: "0.11.7", schema: "1.2.0"},
		{release: "0.14.0", schema: "1.2.0"},
	}
	for _, tt := range tests {
		t.Run(tt.release, func(t *testing.T) {
			got, err := policy.SchemaForRelease(mustRegistryVersion(t, tt.release))
			require.NoError(t, err)
			assert.Equal(t, mustReference(t, tt.schema), got)
		})
	}

	epochs := policy.Epochs()
	require.Equal(t, []schema.CompatibilityEpoch{
		{MinCLI: mustRegistryVersion(t, "0.4.0"), MaxCLI: mustRegistryVersion(t, "0.6.0"), Schema: mustReference(t, "1.0.0")},
		{MinCLI: mustRegistryVersion(t, "0.7.0"), MaxCLI: mustRegistryVersion(t, "0.11.6"), Schema: mustReference(t, "1.1.0")},
		{MinCLI: mustRegistryVersion(t, "0.11.7"), MaxCLI: mustRegistryVersion(t, "0.14.0"), Schema: mustReference(t, "1.2.0")},
	}, epochs)
	epochs[0].Schema = mustReference(t, "9.9.9")
	assert.Equal(t, mustReference(t, "1.0.0"), policy.Epochs()[0].Schema)

	rules := policy.MigrationRules()
	require.Len(t, rules, 2)
	assert.Equal(t, []schema.Reference{mustReference(t, "1.0.0"), mustReference(t, "1.1.0")}, []schema.Reference{rules[0].Source, rules[1].Source})
	assert.Equal(t, []schema.Reference{mustReference(t, "1.1.0"), mustReference(t, "1.2.0")}, []schema.Reference{rules[0].Target, rules[1].Target})
	rules[0].Source = mustReference(t, "9.9.9")
	assert.Equal(t, mustReference(t, "1.0.0"), policy.MigrationRules()[0].Source)

	for _, release := range []string{"0.3.9", "0.14.1"} {
		t.Run("unsupported_"+release, func(t *testing.T) {
			version := mustRegistryVersion(t, release)
			_, err := policy.SchemaForRelease(version)
			var unsupported *schema.UnsupportedReleaseError
			require.ErrorAs(t, err, &unsupported)
			assert.Equal(t, version, unsupported.Release)
			assert.Equal(t, "CLI release "+release+" is outside the supported schema compatibility window", unsupported.Error())

			diagnostic := unsupported.Diagnostic()
			assert.Equal(t, "schema.version", diagnostic.Path)
			assert.Equal(t, schema.SeverityError, diagnostic.Severity)
			assert.Equal(t, schema.DiagnosticCode("schema_unsupported_version"), diagnostic.Code)
			assert.Equal(t, "open the workflow as raw YAML or use a supported AWF release", diagnostic.ManualAction)
		})
	}
}

func TestConversationMigrationRenamesSafeInputAndReportsRemovedFields(t *testing.T) {
	rule := migrationRule(t, "1.0.0", "1.1.0")
	secretPrompt := "conflicting prompt --token workflow-secret"
	states := map[string]any{
		"safe": map[string]any{
			"type":           "agent",
			"initial_prompt": "safe prompt",
		},
		"equal": map[string]any{
			"type":           "agent",
			"initial_prompt": "same prompt",
			"prompt":         "same prompt",
		},
		"plan.md": map[string]any{
			"type":           "agent",
			"initial_prompt": secretPrompt,
			"prompt":         "current prompt",
			"conversation": map[string]any{
				"max_turns":          0,
				"max_context_tokens": 4096,
				"strategy":           "sliding_window-secret",
				"stop_condition":     "contains(workflow-secret)",
				"inject_context":     "workflow-secret context",
			},
		},
	}
	view := mapDocumentView{"states": states}

	edits, diagnostics := rule.Apply(view)
	assert.ElementsMatch(t, []schema.Edit{
		{Path: "states.safe.initial_prompt", Operation: schema.EditRename, Value: "states.safe.prompt"},
		{Path: "states.equal.initial_prompt", Operation: schema.EditRemove},
	}, edits)
	require.Len(t, diagnostics, 6)
	assert.ElementsMatch(t, []string{
		"states.plan.md.initial_prompt",
		"states.plan.md.conversation.max_turns",
		"states.plan.md.conversation.max_context_tokens",
		"states.plan.md.conversation.strategy",
		"states.plan.md.conversation.stop_condition",
		"states.plan.md.conversation.inject_context",
	}, diagnosticPaths(diagnostics))
	for i := range diagnostics {
		diagnostic := diagnostics[i]
		assert.Equal(t, schema.SeverityError, diagnostic.Severity)
		assert.Equal(t, schema.DiagnosticCode("schema_manual_resolution_required"), diagnostic.Code)
		if diagnostic.Path == "states.plan.md.initial_prompt" {
			assert.Contains(t, diagnostic.ManualAction, "reconcile")
		} else {
			assert.Contains(t, diagnostic.ManualAction, "automated")
		}
		assertDiagnosticIsSafe(t, diagnostic, []string{
			secretPrompt,
			"sliding_window-secret",
			"contains(workflow-secret)",
			"workflow-secret context",
			"workflow-secret",
		})
	}

	assert.Equal(t, secretPrompt, states["plan.md"].(map[string]any)["initial_prompt"])
	conversation := states["plan.md"].(map[string]any)["conversation"].(map[string]any)
	assert.Len(t, conversation, 5)

	idempotentView := mapDocumentView{"states": map[string]any{
		"safe":  map[string]any{"type": "agent", "prompt": "safe prompt"},
		"equal": map[string]any{"type": "agent", "prompt": "same prompt"},
	}}
	secondEdits, secondDiagnostics := rule.Apply(idempotentView)
	assert.Empty(t, secondEdits)
	assert.Empty(t, secondDiagnostics)
}

func TestTimeoutMigrationMaterializesHistoricalDefaultAndPreservesExplicitValues(t *testing.T) {
	rule := migrationRule(t, "1.1.0", "1.2.0")
	malformed := "five-minutes-workflow-secret"
	states := map[string]any{
		"agent_omitted":          map[string]any{"type": "agent"},
		"workflow_omitted":       map[string]any{"type": "call_workflow"},
		"command_omitted":        map[string]any{"type": "command"},
		"agent_zero":             map[string]any{"type": "agent", "timeout": 0},
		"workflow_positive":      map[string]any{"type": "call_workflow", "timeout": 45},
		"agent_malformed":        map[string]any{"type": "agent", "timeout": malformed},
		"unrelated_with_timeout": map[string]any{"type": "terminal", "timeout": 12},
	}

	edits, diagnostics := rule.Apply(mapDocumentView{"states": states})
	assert.ElementsMatch(t, []schema.Edit{
		{Path: "states.agent_omitted.timeout", Operation: schema.EditSet, Value: 300},
		{Path: "states.workflow_omitted.timeout", Operation: schema.EditSet, Value: 300},
	}, edits)
	require.Len(t, diagnostics, 1)
	assert.Equal(t, "states.agent_malformed.timeout", diagnostics[0].Path)
	for i := range diagnostics {
		assert.Equal(t, schema.DiagnosticCode("schema_manual_resolution_required"), diagnostics[i].Code)
		assert.Equal(t, schema.SeverityError, diagnostics[i].Severity)
		assertDiagnosticIsSafe(t, diagnostics[i], []string{malformed, "workflow-secret"})
	}

	assert.Equal(t, 0, states["agent_zero"].(map[string]any)["timeout"])
	assert.Equal(t, 45, states["workflow_positive"].(map[string]any)["timeout"])
	assert.Equal(t, malformed, states["agent_malformed"].(map[string]any)["timeout"])
}

func mustRegistryVersion(t *testing.T, value string) registry.Version {
	t.Helper()
	version, err := registry.ParseVersion(value)
	require.NoError(t, err)
	return version
}

func migrationRule(t *testing.T, source, target string) schema.MigrationRule {
	t.Helper()
	wantSource := mustReference(t, source)
	wantTarget := mustReference(t, target)
	for _, rule := range schema.NewCompatibilityPolicy().MigrationRules() {
		if rule.Source == wantSource && rule.Target == wantTarget {
			require.NotNil(t, rule.Apply)
			return rule
		}
	}
	require.FailNow(t, "migration rule not found", fmt.Sprintf("%s -> %s", source, target))
	return schema.MigrationRule{}
}

func diagnosticPaths(diagnostics []schema.Diagnostic) []string {
	paths := make([]string, len(diagnostics))
	for i := range diagnostics {
		paths[i] = diagnostics[i].Path
	}
	return paths
}
