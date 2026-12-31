package github

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllOperations_ReturnsEightOperations(t *testing.T) {
	ops := AllOperations()
	assert.Len(t, ops, 8)
	assertAllOperationNames(t, ops)
}

func TestAllOperations_AllOperationsHaveValidNames(t *testing.T) {
	assertAllOperationNames(t, AllOperations())
}

func assertAllOperationNames(t *testing.T, ops []pluginmodel.OperationSchema) {
	t.Helper()
	expectedNames := map[string]bool{
		"github.get_issue":     true,
		"github.get_pr":        true,
		"github.create_pr":     true,
		"github.create_issue":  true,
		"github.add_labels":    true,
		"github.list_comments": true,
		"github.add_comment":   true,
		"github.batch":         true,
	}

	for i := range ops {
		op := &ops[i]
		assert.True(t, expectedNames[op.Name], "operation name %q not in expected set", op.Name)
		delete(expectedNames, op.Name)
	}

	assert.Empty(t, expectedNames)
}

func TestAllOperations_AllOperationsHaveDescriptions(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		assert.NotEmpty(t, op.Description, "operation %q should have a description", op.Name)
	}
}

func TestAllOperations_AllOperationsHaveInputs(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		assert.NotEmpty(t, op.Inputs, "operation %q should have inputs", op.Name)
	}
}

func TestAllOperations_AllOperationsHaveOutputs(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		assert.NotEmpty(t, op.Outputs, "operation %q should have outputs", op.Name)
	}
}

// --- Individual Operation Schema Tests (Happy Path) ---

func TestGetIssueOperation_Schema(t *testing.T) {
	checkViewSchema(t, "github.get_issue", issueFields, map[string]string{
		"number": "integer", "title": "string", "body": "string", "state": "string", "labels": "array",
	})
}

func TestGetPROperation_Schema(t *testing.T) {
	outputs := checkViewSchema(t, "github.get_pr", prFields, map[string]string{
		"number": "integer", "title": "string", "body": "string", "state": "string", "labels": "array",
		"headRefName": "string", "baseRefName": "string", "mergeable": "string", "mergedAt": "string", "files": "array",
	})
	assert.Equal(t, true, outputs["mergedAt"]["nullable"])
	assert.Contains(t, []any{"date-time", "timestamp"}, outputs["mergedAt"]["format"])
	items := outputItems(t, outputs["files"])
	assert.Equal(t, "string", items.Properties["path"].Type)
	assert.Contains(t, items.Required, "path")
}

func checkViewSchema(t *testing.T, name string, defaults []string, types map[string]string) map[string]map[string]any {
	t.Helper()
	op := findOperation(t, AllOperations(), name)
	checkInputs(t, op, map[string]string{"number": "integer", "fields": "array"}, []string{"number"})
	fields := op.Inputs["fields"]
	assert.Equal(t, defaults, fields.Default)
	rules := constraintValues(t, fields.Constraints)
	assert.Equal(t, true, rules["non_empty"])
	assert.Equal(t, true, rules["nonblank_items"])
	allowed, err := json.Marshal(rules["allowed_values"])
	require.NoError(t, err)
	var selections []string
	require.NoError(t, json.Unmarshal(allowed, &selections))
	assert.ElementsMatch(t, slices.Collect(maps.Keys(types)), selections)
	outputs := checkOutputs(t, op, types)
	for key := range types {
		assert.Equal(t, false, outputs[key]["required"], key)
	}
	outputItems(t, outputs["labels"])
	return outputs
}

func TestCreatePROperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.create_pr")
	checkInputs(t, op, map[string]string{"title": "string", "head": "string", "base": "string", "body": "string", "draft": "boolean"}, []string{"title", "head", "base"})
	assert.Equal(t, "", op.Inputs["body"].Default)
	assert.Equal(t, false, op.Inputs["draft"].Default)
	checkOutputs(t, op, map[string]string{"number": "string", "url": "string", "already_exists": "string", "write_outcome_unknown": "boolean"})
}

func TestCreateIssueOperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.create_issue")
	checkInputs(t, op, map[string]string{"title": "string", "body": "string", "labels": "array", "assignees": "array"}, []string{"title"})
	assert.Equal(t, "", op.Inputs["body"].Default)
	checkOutputs(t, op, map[string]string{"number": "string", "url": "string", "write_outcome_unknown": "boolean"})
}

func TestAddLabelsOperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.add_labels")
	checkInputs(t, op, map[string]string{"number": "integer", "labels": "array"}, []string{"number", "labels"})
	assert.Equal(t, true, constraintValues(t, op.Inputs["labels"].Constraints)["non_empty"])
	checkOutputs(t, op, map[string]string{"labels": "string", "write_outcome_unknown": "boolean"})
}

func TestListCommentsOperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.list_comments")
	checkInputs(t, op, map[string]string{"number": "integer", "limit": "integer"}, []string{"number"})
	outputs := checkOutputs(t, op, map[string]string{"comments": "array", "total": "integer"})
	outputItems(t, outputs["comments"])
}

func TestAddCommentOperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.add_comment")
	checkInputs(t, op, map[string]string{"number": "integer", "body": "string"}, []string{"number", "body"})
	checkOutputs(t, op, map[string]string{"comment_id": "string", "url": "string", "write_outcome_unknown": "boolean"})
}

func TestBatchOperation_Schema(t *testing.T) {
	op := findOperation(t, AllOperations(), "github.batch")
	checkInputs(t, op, map[string]string{"operations": "array", "strategy": "string", "concurrency": "integer"}, []string{"operations"})
	assert.Equal(t, "best_effort", op.Inputs["strategy"].Default)
	assert.Equal(t, 3, op.Inputs["concurrency"].Default)
	assert.Equal(t, true, constraintValues(t, op.Inputs["operations"].Constraints)["non_empty"])
	outputs := checkOutputs(t, op, map[string]string{"total": "integer", "succeeded": "integer", "failed": "integer", "cancelled": "integer", "skipped": "integer", "results": "array"})
	items := outputItems(t, outputs["results"])
	types := map[string]string{"index": "integer", "name": "string", "status": "string", "Success": "boolean", "Outputs": "object", "Error": "string"}
	assert.Len(t, items.Properties, len(types))
	for key, typ := range types {
		assert.Equal(t, typ, items.Properties[key].Type, key)
	}
	child := items.Properties["Outputs"]
	assert.Equal(t, "boolean", child.Properties["write_outcome_unknown"].Type)
	assert.NotContains(t, child.Required, "write_outcome_unknown")
}

func constraintValues(t *testing.T, constraints []pluginmodel.Constraint) map[string]any {
	t.Helper()
	values := map[string]any{}
	for _, rule := range constraints {
		require.NotContains(t, values, rule.Name)
		values[rule.Name] = rule.Value
	}
	return values
}

func checkInputs(t *testing.T, op pluginmodel.OperationSchema, types map[string]string, required []string) {
	t.Helper()
	if op.Name != "github.batch" {
		types["repo"] = "string"
	}
	assert.Len(t, op.Inputs, len(types))
	for key, typ := range types {
		input, ok := op.Inputs[key]
		require.True(t, ok, key)
		assert.Equal(t, typ, input.Type, key)
		assert.Equal(t, slices.Contains(required, key), input.Required, key)
		assert.False(t, input.ExplicitNullDefault, key)
		if !slices.Contains([]string{"fields", "body", "draft", "strategy", "concurrency"}, key) || input.Required {
			assert.Nil(t, input.Default, key)
		}
		rules := constraintValues(t, input.Constraints)
		switch typ {
		case "integer":
			assert.Equal(t, true, rules["positive_integer"], key)
			assert.Equal(t, true, rules["decimal_string"], key)
		case "array":
			if key != "operations" {
				assert.Equal(t, true, rules["nonblank_items"], key)
			}
		case "string":
			if input.Required {
				assert.Equal(t, "nonblank", input.Validation, key)
			}
		}
	}
}

func checkOutputs(t *testing.T, op pluginmodel.OperationSchema, types map[string]string) map[string]map[string]any {
	t.Helper()
	assert.ElementsMatch(t, slices.Collect(maps.Keys(types)), op.Outputs)
	assert.Len(t, op.OutputSchemas, len(types))
	outputs := map[string]map[string]any{}
	for _, output := range op.OutputSchemas {
		require.NotContains(t, outputs, output.Name)
		assert.Equal(t, types[output.Name], output.Type, output.Name)
		outputs[output.Name] = constraintValues(t, output.Constraints)
		if output.Name == "write_outcome_unknown" {
			assert.Equal(t, false, outputs[output.Name]["required"])
			assert.Regexp(t, "(?i)\\b(only|solely)\\b[^.]*\\b(uncertain|unconfirmed|unknown)\\b", output.Description)
		}
	}
	return outputs
}

type githubItemSchema struct {
	Type       string
	Properties map[string]githubItemSchema
	Required   []string
}

func outputItems(t *testing.T, rules map[string]any) githubItemSchema {
	t.Helper()
	raw, err := json.Marshal(rules["items"])
	require.NoError(t, err)
	var items githubItemSchema
	require.NoError(t, json.Unmarshal(raw, &items))
	assert.Equal(t, "object", items.Type)
	return items
}

func TestAllOperations_ImmutabilityCheck(t *testing.T) {
	ops1 := AllOperations()
	ops2 := AllOperations()

	require.Len(t, ops1, len(ops2))
	for i := range ops1 {
		assert.Equal(t, ops1[i].Name, ops2[i].Name)
		assert.Equal(t, ops1[i].Description, ops2[i].Description)
		assert.Equal(t, len(ops1[i].Inputs), len(ops2[i].Inputs))
		assert.Equal(t, len(ops1[i].Outputs), len(ops2[i].Outputs))
	}
}

func TestAllOperations_NoEmptyNames(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		assert.NotEmpty(t, op.Name, "operation name should not be empty")
	}
}

func TestAllOperations_AllInputsHaveDescriptions(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		for inputName, inputSchema := range op.Inputs {
			assert.NotEmpty(t, inputSchema.Description,
				"input %q of operation %q should have a description",
				inputName, op.Name)
		}
	}
}

func TestAllOperations_AllInputsHaveValidTypes(t *testing.T) {
	ops := AllOperations()

	validTypes := map[string]bool{
		pluginmodel.InputTypeString:  true,
		pluginmodel.InputTypeInteger: true,
		pluginmodel.InputTypeBoolean: true,
		pluginmodel.InputTypeArray:   true,
	}

	for _, op := range ops {
		for inputName, inputSchema := range op.Inputs {
			assert.True(t, validTypes[inputSchema.Type],
				"input %q of operation %q has invalid type %v",
				inputName, op.Name, inputSchema.Type)
		}
	}
}

func TestAllOperations_RepoInputIsConsistent(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		if repoInput, hasRepo := op.Inputs["repo"]; hasRepo {
			assert.False(t, repoInput.Required,
				"operation %q should have optional repo input", op.Name)
			assert.Equal(t, pluginmodel.InputTypeString, repoInput.Type,
				"operation %q repo input should be string type", op.Name)
			assert.Contains(t, repoInput.Description, "auto-detected",
				"operation %q repo description should mention auto-detection", op.Name)
		}
	}
}

func TestAllOperations_NumberInputIsConsistent(t *testing.T) {
	ops := AllOperations()

	// Operations that should have a 'number' input
	numberOps := []string{
		"github.get_issue",
		"github.get_pr",
		"github.add_labels",
		"github.list_comments",
		"github.add_comment",
	}

	for _, opName := range numberOps {
		op := findOperation(t, ops, opName)
		numberInput, hasNumber := op.Inputs["number"]
		require.True(t, hasNumber, "operation %q should have a number input", opName)
		assert.True(t, numberInput.Required, "operation %q number should be required", opName)
		assert.Equal(t, pluginmodel.InputTypeInteger, numberInput.Type,
			"operation %q number should be integer type", opName)
	}
}

// --- Error Handling Tests ---

func TestAllOperations_NoDuplicateNames(t *testing.T) {
	ops := AllOperations()

	seen := make(map[string]bool)
	for _, op := range ops {
		assert.False(t, seen[op.Name], "duplicate operation name: %q", op.Name)
		seen[op.Name] = true
	}
}

func TestAllOperations_NoDuplicateOutputFields(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		seen := make(map[string]bool)
		for _, outputField := range op.Outputs {
			assert.False(t, seen[outputField],
				"operation %q has duplicate output field: %q", op.Name, outputField)
			seen[outputField] = true
		}
	}
}

func TestAllOperations_NoEmptyOutputFields(t *testing.T) {
	ops := AllOperations()

	for _, op := range ops {
		for _, outputField := range op.Outputs {
			assert.NotEmpty(t, outputField,
				"operation %q has an empty output field", op.Name)
		}
	}
}

func TestAllOperations_ValidInputCombinations(t *testing.T) {
	// Table-driven test for input validation rules
	tests := []struct {
		name           string
		operationName  string
		requiredInputs []string
		optionalInputs []string
	}{
		{
			name:           "get_issue has number required, repo and fields optional",
			operationName:  "github.get_issue",
			requiredInputs: []string{"number"},
			optionalInputs: []string{"repo", "fields"},
		},
		{
			name:           "create_pr has title/head/base required",
			operationName:  "github.create_pr",
			requiredInputs: []string{"title", "head", "base"},
			optionalInputs: []string{"body", "repo", "draft"},
		},
		{
			name:           "batch has operations required, strategy and concurrency optional",
			operationName:  "github.batch",
			requiredInputs: []string{"operations"},
			optionalInputs: []string{"strategy", "concurrency"},
		},
	}

	ops := AllOperations()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := findOperation(t, ops, tt.operationName)

			for _, inputName := range tt.requiredInputs {
				inputSchema, exists := op.Inputs[inputName]
				require.True(t, exists, "required input %q not found", inputName)
				assert.True(t, inputSchema.Required, "input %q should be required", inputName)
			}

			for _, inputName := range tt.optionalInputs {
				inputSchema, exists := op.Inputs[inputName]
				require.True(t, exists, "optional input %q not found", inputName)
				assert.False(t, inputSchema.Required, "input %q should be optional", inputName)
			}
		})
	}
}

// findOperation finds an operation by name in the slice
func findOperation(t *testing.T, ops []pluginmodel.OperationSchema, name string) pluginmodel.OperationSchema {
	t.Helper()
	for i := range ops {
		if ops[i].Name == name {
			return ops[i]
		}
	}
	require.Fail(t, "operation not found", "operation %q not found in slice", name)
	return pluginmodel.OperationSchema{}
}
