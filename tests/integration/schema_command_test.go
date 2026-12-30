//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaCommandDescribesCoreAndInstalledPluginOperations(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	manifest, err := filepath.Abs("../fixtures/plugins/schema-metadata/plugin.yaml")
	require.NoError(t, err)
	fixture := prepareDelegationFixture(t, []delegationManifest{{
		role: delegationFixtureRoleSchema, binaryPath: executable, manifestPath: manifest,
	}})
	storage := fixture.newStorage("schema-list")
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleSchema: {Enabled: true, Config: map[string]any{}},
	})

	list := fixture.executeCommand(context.Background(), storage, "schema", "list")
	require.NoError(t, list.Err, "stderr=%s", list.Stderr)
	assert.Empty(t, list.Stderr)
	var entries []map[string]any
	require.NoError(t, json.Unmarshal([]byte(list.Stdout), &entries))
	require.Len(t, entries, 3)
	assert.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, []string{
		entries[0]["version"].(string), entries[1]["version"].(string), entries[2]["version"].(string),
	})
	for i := range entries {
		assert.Equal(t, "awf.workflow", entries[i]["id"])
		assert.NotEmpty(t, entries[i]["digest"])
		assert.NotEmpty(t, entries[i]["cli_version"])
		assert.ElementsMatch(t, []string{"id", "version", "digest", "cli_version"}, integrationMapKeys(entries[i]))
	}
	assert.NotContains(t, list.Stdout, "plugins")
	assert.NotContains(t, list.Stdout, "diagnostics")

	firstGet := fixture.executeCommand(context.Background(), fixture.newStorage("schema-get-first"), "schema", "get", "1.2.0", "-f", "json")
	require.NoError(t, firstGet.Err, "stderr=%s", firstGet.Stderr)
	secondGet := fixture.executeCommand(context.Background(), fixture.newStorage("schema-get-second"), "schema", "get", "1.2.0", "-f", "json")
	require.NoError(t, secondGet.Err, "stderr=%s", secondGet.Stderr)
	assert.Equal(t, firstGet.Stdout, secondGet.Stdout)
	require.NotEmpty(t, firstGet.Stdout)
	assert.Equal(t, byte('\n'), firstGet.Stdout[len(firstGet.Stdout)-1])

	var response map[string]any
	require.NoError(t, json.Unmarshal([]byte(firstGet.Stdout), &response))
	assert.ElementsMatch(t, []string{"core", "plugins", "diagnostics"}, integrationMapKeys(response))
	core := response["core"].(map[string]any)
	assert.Equal(t, entries[2]["id"], core["id"])
	assert.Equal(t, entries[2]["version"], core["version"])
	assert.Equal(t, entries[2]["digest"], core["digest"])
	assert.Equal(t, entries[2]["cli_version"], core["cli_version"])
	coreSchema := core["schema"].(map[string]any)
	fields := coreSchema["fields"].([]any)
	optionalDescription := findJSONRecord(t, fields, "path", "description")
	assert.ElementsMatch(t, []string{
		"constraints", "deprecated", "description", "enum", "examples", "excludes", "path", "required", "type",
	}, integrationMapKeys(optionalDescription))
	assert.Equal(t, "Workflow field description.", optionalDescription["description"])
	assert.Equal(t, false, optionalDescription["required"])
	assert.Equal(t, "string", optionalDescription["type"])
	assert.Empty(t, optionalDescription["constraints"])
	assert.Empty(t, optionalDescription["enum"])
	assert.Empty(t, optionalDescription["examples"])
	assert.Empty(t, optionalDescription["excludes"])
	assert.Equal(t, false, optionalDescription["deprecated"])

	plugins := response["plugins"].([]any)
	require.Len(t, plugins, 1)
	plugin := plugins[0].(map[string]any)
	assert.Equal(t, "schema-metadata", plugin["provider"])
	assert.Equal(t, "1.0.0", plugin["plugin_version"])
	assert.Equal(t, true, plugin["metadata_available"])
	operations := plugin["operations"].([]any)
	require.Len(t, operations, 1)
	operation := operations[0].(map[string]any)
	assert.Equal(t, "schema-metadata.publish", operation["name"])
	assert.Equal(t, "Publish a document", operation["description"])
	inputs := operation["inputs"].(map[string]any)
	title := inputs["title"].(map[string]any)
	assert.Equal(t, "string", title["type"])
	assert.Equal(t, true, title["required"])
	assert.Equal(t, "Document title", title["description"])
	channel := inputs["channel"].(map[string]any)
	assert.ElementsMatch(t, []string{
		"constraints", "default", "deprecated", "description", "examples", "replacement", "required", "type", "validation",
	}, integrationMapKeys(channel))
	assert.Equal(t, "string", channel["type"])
	assert.Equal(t, false, channel["required"])
	assert.Equal(t, "general", channel["default"])
	assert.Equal(t, "Optional destination", channel["description"])
	assert.Empty(t, channel["validation"])
	assert.Empty(t, channel["constraints"])
	assert.Equal(t, []any{"general", "releases"}, channel["examples"])
	assert.Equal(t, false, channel["deprecated"])
	assert.Empty(t, channel["replacement"])
	outputs := operation["outputs"].([]any)
	require.Len(t, outputs, 1)
	output := outputs[0].(map[string]any)
	assert.Equal(t, "document_id", output["name"])
	assert.Equal(t, "string", output["type"])
	assert.Equal(t, "Published document identity", output["description"])
	assert.Empty(t, response["diagnostics"])

	assertOrderedSchemaLifecycle(t, firstGet.Records, delegationFixtureRoleSchema)

	catalog := fixture.executeCommand(context.Background(), fixture.newStorage("schema-catalog"), "schema", "catalog", "1.2.0", "-f", "json")
	require.NoError(t, catalog.Err, "stderr=%s", catalog.Stderr)
	var catalogResponse map[string]any
	require.NoError(t, json.Unmarshal([]byte(catalog.Stdout), &catalogResponse))
	require.Equal(t, core["digest"], catalogResponse["schema_digest"])
	getOps, getInputs := githubPublishedOperations(t, coreSchema)
	catalogOps, catalogInputs := githubPublishedOperations(t, catalogResponse["core"].(map[string]any))
	assert.Equal(t, getInputs, catalogInputs)
	assert.Equal(t, getOps, catalogOps)
	for _, name := range []string{"github.get_issue", "github.get_pr", "github.list_comments", "github.create_issue", "github.create_pr", "github.add_labels", "github.add_comment", "github.batch"} {
		require.Contains(t, getOps, name)
	}
	t.Run("get", func(t *testing.T) { assertPublishedGitHubOutputs(t, getOps) })
	t.Run("catalog", func(t *testing.T) { assertPublishedGitHubOutputs(t, catalogOps) })
}

func TestSchemaCommandReportsMissingPluginMetadataWithoutExecution(t *testing.T) {
	fixture := prepareDelegationFixture(t, []delegationManifest{{role: delegationFixtureRoleTarget}})
	storage := fixture.newStorage("schema-missing-metadata")
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleTarget: {Enabled: true, Config: map[string]any{"mode": "unchanged"}},
	})
	statePath := filepath.Join(storage, "plugins", "plugins.json")
	before, err := os.ReadFile(statePath)
	require.NoError(t, err)

	result := fixture.executeCommand(context.Background(), storage, "schema", "get", "1.2.0", "-f", "json")
	require.NoError(t, result.Err, "stderr=%s", result.Stderr)
	var response map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Stdout), &response))
	plugins := response["plugins"].([]any)
	require.Len(t, plugins, 1)
	plugin := plugins[0].(map[string]any)
	assert.Equal(t, "target", plugin["provider"])
	assert.Equal(t, false, plugin["metadata_available"])
	assert.Empty(t, plugin["operations"])
	diagnostics := response["diagnostics"].([]any)
	require.Len(t, diagnostics, 1)
	assert.Equal(t, "plugin_metadata_missing", diagnostics[0].(map[string]any)["code"])
	assert.Zero(t, countDelegationRecords(result.Records, func(record delegationFixtureRecord) bool {
		return record.Role == delegationFixtureRoleTarget && record.Event == delegationEventExecute
	}))
	after, err := os.ReadFile(statePath)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assertOrderedSchemaLifecycle(t, result.Records, delegationFixtureRoleTarget)
}

func assertOrderedSchemaLifecycle(t *testing.T, records []delegationFixtureRecord, role delegationFixtureRole) {
	t.Helper()
	init, found := findDelegationRecord(records, func(record delegationFixtureRecord) bool {
		return record.Role == role && record.Event == delegationEventInit
	})
	require.True(t, found)
	listed, found := findDelegationRecord(records, func(record delegationFixtureRecord) bool {
		return record.Role == role && record.PID == init.PID && record.Event == delegationEventListOperations
	})
	require.True(t, found)
	shutdown, found := findDelegationRecord(records, func(record delegationFixtureRecord) bool {
		return record.Role == role && record.PID == init.PID && record.Event == delegationEventShutdown
	})
	require.True(t, found)
	assert.Less(t, init.Sequence, listed.Sequence)
	assert.Less(t, listed.Sequence, shutdown.Sequence)
}

func findJSONRecord(t *testing.T, records []any, field, value string) map[string]any {
	t.Helper()
	for i := range records {
		record := records[i].(map[string]any)
		if record[field] == value {
			return record
		}
	}
	t.Fatalf("record with %s=%q not found", field, value)
	return nil
}

func integrationMapKeys(value map[string]any) []string {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	return keys
}

func TestCatalogPluginOperation(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	manifest, err := filepath.Abs("../fixtures/plugins/schema-metadata/plugin.yaml")
	require.NoError(t, err)
	fixture := prepareDelegationFixture(t, []delegationManifest{{role: delegationFixtureRoleSchema, binaryPath: executable, manifestPath: manifest}})
	storage := fixture.newStorage("catalog")
	fixture.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
		delegationFixtureRoleSchema: {Enabled: true, Config: map[string]any{}},
	})
	offline := fixture.executeCommand(context.Background(), storage, "schema", "catalog", "1.2.0")
	require.NoError(t, offline.Err)
	require.Empty(t, offline.Records)
	live := fixture.executeCommand(context.Background(), storage, "schema", "catalog", "1.2.0", "--environment")
	require.NoError(t, live.Err)
	assertOrderedSchemaLifecycle(t, live.Records, delegationFixtureRoleSchema)
	var first, second map[string]any
	require.NoError(t, json.Unmarshal([]byte(offline.Stdout), &first))
	require.NoError(t, json.Unmarshal([]byte(live.Stdout), &second))
	require.Equal(t, first["core"], second["core"])
	env := second["environment"].(map[string]any)
	plugin := findJSONRecord(t, env["plugins"].([]any), "provider", "schema-metadata")
	require.Equal(t, true, plugin["metadata_available"])
	require.Equal(t, true, plugin["available"])
	require.Contains(t, plugin["operation_names"], "schema-metadata.publish")
	op := findJSONRecord(t, plugin["operations"].([]any), "name", "schema-metadata.publish")
	channel := op["inputs"].(map[string]any)["channel"].(map[string]any)
	require.Equal(t, true, channel["has_default"])
	require.Equal(t, "general", channel["default"])
}

type publishedGitHubOutput struct {
	Type        string
	Description string
	Constraints []publishedConstraintRecord
}
type publishedGitHubInput struct {
	Type        string
	Description string
	Required    bool
	Default     any
	Validation  string
	Constraints []publishedConstraintRecord
}

type publishedConstraintRecord struct {
	Name  string
	Value any
}

type publishedGitHubProperty struct {
	Type       string
	Properties map[string]publishedGitHubProperty
	Required   []string
}

func githubPublishedOperations(t *testing.T, core map[string]any) (map[string]map[string]publishedGitHubOutput, map[string]map[string]publishedGitHubInput) {
	t.Helper()
	raw, err := json.Marshal(core["operations"])
	require.NoError(t, err)
	var records []struct {
		Inputs  map[string]publishedGitHubInput
		Name    string
		Outputs []struct {
			Name string
			publishedGitHubOutput
		}
	}
	require.NoError(t, json.Unmarshal(raw, &records))
	ops := map[string]map[string]publishedGitHubOutput{}
	inputs := map[string]map[string]publishedGitHubInput{}
	for _, record := range records {
		require.NotContains(t, ops, record.Name)
		outputs := map[string]publishedGitHubOutput{}
		for _, output := range record.Outputs {
			require.NotContains(t, outputs, output.Name)
			output.Constraints = normalizedPublishedConstraints(output.Constraints)
			outputs[output.Name] = output.publishedGitHubOutput
		}
		ops[record.Name] = outputs
		for key, input := range record.Inputs {
			input.Constraints = normalizedPublishedConstraints(input.Constraints)
			record.Inputs[key] = input
		}
		inputs[record.Name] = record.Inputs
	}
	return ops, inputs
}

func normalizedPublishedConstraints(rules []publishedConstraintRecord) []publishedConstraintRecord {
	if len(rules) == 0 {
		return nil
	}
	slices.SortFunc(rules, func(left, right publishedConstraintRecord) int { return strings.Compare(left.Name, right.Name) })
	return rules
}

func publishedConstraint(t *testing.T, output publishedGitHubOutput, key string) any {
	t.Helper()
	for _, rule := range output.Constraints {
		if rule.Name == key {
			return rule.Value
		}
	}
	t.Errorf("missing %s constraint on %s", key, output.Description)
	return nil
}

func publishedItems(t *testing.T, output publishedGitHubOutput) publishedGitHubProperty {
	t.Helper()
	raw, err := json.Marshal(publishedConstraint(t, output, "items"))
	require.NoError(t, err)
	var items publishedGitHubProperty
	require.NoError(t, json.Unmarshal(raw, &items))
	assert.Equal(t, "object", items.Type)
	return items
}

func assertPublishedGitHubOutputs(t *testing.T, ops map[string]map[string]publishedGitHubOutput) {
	t.Helper()
	types := map[string]map[string]string{
		"github.get_issue":     {"number": "integer", "title": "string", "state": "string", "body": "string", "labels": "array"},
		"github.get_pr":        {"number": "integer", "title": "string", "state": "string", "body": "string", "labels": "array", "headRefName": "string", "baseRefName": "string", "mergeable": "string", "mergedAt": "string", "files": "array"},
		"github.list_comments": {"comments": "array", "total": "integer"},
		"github.batch":         {"total": "integer", "succeeded": "integer", "failed": "integer", "cancelled": "integer", "skipped": "integer", "results": "array"},
		"github.create_issue":  {"number": "string", "url": "string", "write_outcome_unknown": "boolean"},
		"github.create_pr":     {"number": "string", "url": "string", "already_exists": "string", "write_outcome_unknown": "boolean"},
		"github.add_labels":    {"labels": "string", "write_outcome_unknown": "boolean"},
		"github.add_comment":   {"url": "string", "comment_id": "string", "write_outcome_unknown": "boolean"},
	}
	for name, expected := range types {
		outputs := ops[name]
		assert.Len(t, outputs, len(expected), name)
		for key, typ := range expected {
			output := outputs[key]
			assert.Equal(t, typ, output.Type, "%s.%s", name, key)
			if strings.HasPrefix(name, "github.get_") || key == "write_outcome_unknown" {
				assert.Equal(t, false, publishedConstraint(t, output, "required"), "%s.%s", name, key)
			}
			if key == "write_outcome_unknown" {
				assert.Regexp(t, "(?i)\\b(only|solely)\\b[^.]*\\b(uncertain|unconfirmed|unknown)\\b", output.Description)
			}
		}
	}
	for _, name := range []string{"github.get_issue", "github.get_pr"} {
		publishedItems(t, ops[name]["labels"])
	}
	publishedItems(t, ops["github.list_comments"]["comments"])
	pr := ops["github.get_pr"]
	assert.Equal(t, true, publishedConstraint(t, pr["mergedAt"], "nullable"))
	assert.Contains(t, []any{"date-time", "timestamp"}, publishedConstraint(t, pr["mergedAt"], "format"))
	files := publishedItems(t, pr["files"])
	assert.Equal(t, "string", files.Properties["path"].Type)
	assert.Contains(t, files.Required, "path")
	results := publishedItems(t, ops["github.batch"]["results"])
	childTypes := map[string]string{"index": "integer", "name": "string", "status": "string", "Success": "boolean", "Outputs": "object", "Error": "string"}
	assert.Len(t, results.Properties, len(childTypes))
	for key, typ := range childTypes {
		assert.Equal(t, typ, results.Properties[key].Type, key)
	}
	child := results.Properties["Outputs"]
	assert.Equal(t, "boolean", child.Properties["write_outcome_unknown"].Type)
	assert.NotContains(t, child.Required, "write_outcome_unknown")
}
