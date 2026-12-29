package eval

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

func TestEvalPlugin_PublishesStableOperationContracts(t *testing.T) {
	plugin := NewEvalPlugin()
	require.Equal(t, []string{
		"llm_judge", "similarity", "factuality", "toxicity",
		"regex_match", "json_schema", "length_check", "composite",
	}, plugin.Operations())

	expected := evalOperationContracts()

	for _, name := range plugin.Operations() {
		meta, ok := plugin.GetOperationSchema(name)
		require.True(t, ok, name)
		assert.True(t, meta.MetadataAvailable, name)
		assert.NotEmpty(t, meta.Description, name)
		assert.NotEmpty(t, meta.Examples, name)
		assert.Equal(t, expected[name].inputs, inputContracts(meta.Inputs), name)
		assert.Equal(t, expected[name].outputs, outputContracts(meta.Outputs), name)
		assert.Contains(t, meta.Examples, expected[name].example, name)
		for _, example := range meta.Examples {
			assertSyntheticExample(t, name, expected[name].inputs, example)
			result, err := plugin.HandleOperation(t.Context(), name, example)
			if name == "llm_judge" || name == "factuality" || name == "toxicity" {
				assert.NoError(t, err, name)
				assert.Equal(t, sdk.NewErrorResult("evaluation provider unavailable"), result, name)
				continue
			}
			require.NoError(t, err, name)
			require.NotNil(t, result, name)
			assert.True(t, result.Success, name)
		}
	}

	_, ok := plugin.GetOperationSchema("missing")
	assert.False(t, ok)
}

func TestEvalPlugin_RejectsUnknownOperation(t *testing.T) {
	result, err := NewEvalPlugin().HandleOperation(t.Context(), "private-name", map[string]any{"prompt": "must-not-leak"})
	assert.Nil(t, result)
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrInvalidInput)
	assert.Equal(t, "invalid input: private-name", err.Error())
}

func TestEvalPlugin_PreservesCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		result, err := NewEvalPlugin().HandleOperation(ctx, "similarity", map[string]any{"text_a": "a", "text_b": "a"})
		assert.Nil(t, result)
		require.Error(t, err)
		assert.True(t, errors.Is(err, cause), "expected %v to preserve %v", err, cause)
	}
}

type inputContract struct {
	Type        string
	Required    bool
	HasDefault  bool
	Default     string
	Constraints map[string]any
}

type outputContract struct {
	Type        string
	Constraints map[string]any
}

type operationContract struct {
	inputs  map[string]inputContract
	outputs map[string]outputContract
	example map[string]any
}

func evalOperationContracts() map[string]operationContract {
	required := func(kind string) inputContract { return inputContract{Type: kind, Required: true} }
	requiredText := inputContract{Type: "string", Required: true, Constraints: map[string]any{"allow_empty": true}}
	optional := func(kind string) inputContract { return inputContract{Type: kind} }
	withDefault := func(kind, value string, constraints map[string]any) inputContract {
		return inputContract{Type: kind, HasDefault: true, Default: value, Constraints: constraints}
	}
	score := outputContract{Type: "number", Constraints: map[string]any{"min": 0, "max": 1}}
	return map[string]operationContract{
		"llm_judge":    {map[string]inputContract{"prompt": required("string"), "response": required("string"), "criteria": required("string"), "model": optional("string"), "scale": withDefault("integer", "5", map[string]any{"min": 2, "max": 100})}, map[string]outputContract{"score": score, "reasoning": {Type: "string"}, "pass": {Type: "boolean"}}, map[string]any{"prompt": "Write hello", "response": "hello", "criteria": "greeting"}},
		"similarity":   {map[string]inputContract{"text_a": requiredText, "text_b": requiredText, "method": withDefault("string", `"levenshtein"`, nil)}, map[string]outputContract{"score": score}, map[string]any{"text_a": "a", "text_b": "a"}},
		"factuality":   {map[string]inputContract{"claim": required("string"), "reference": required("string"), "model": optional("string")}, map[string]outputContract{"score": score, "supported_claims": {Type: "array"}, "unsupported_claims": {Type: "array"}}, map[string]any{"claim": "Earth orbits the Sun", "reference": "Earth orbits the Sun"}},
		"toxicity":     {map[string]inputContract{"text": required("string"), "categories": optional("array")}, map[string]outputContract{"score": score, "flagged_categories": {Type: "array"}}, map[string]any{"text": "hello"}},
		"regex_match":  {map[string]inputContract{"text": requiredText, "pattern": required("string"), "expect_match": withDefault("boolean", "true", nil)}, map[string]outputContract{"match": {Type: "boolean"}, "groups": {Type: "array"}}, map[string]any{"text": "abc", "pattern": "(a)"}},
		"json_schema":  {map[string]inputContract{"text": required("string"), "schema": required("object")}, map[string]outputContract{"valid": {Type: "boolean"}, "errors": {Type: "array"}}, map[string]any{"text": "{}", "schema": map[string]any{"type": "object"}}},
		"length_check": {map[string]inputContract{"text": requiredText, "min": optional("integer"), "max": optional("integer"), "unit": withDefault("string", `"chars"`, map[string]any{"enum": []any{"chars", "words", "tokens"}})}, map[string]outputContract{"length": {Type: "integer"}, "pass": {Type: "boolean"}}, map[string]any{"text": "two words", "unit": "words"}},
		"composite":    {map[string]inputContract{"evaluations": required("array"), "weights": {Type: "array", Constraints: map[string]any{"exclusive_with": "evaluations[].weight"}}, "threshold": {Type: "number", Constraints: map[string]any{"min": 0, "max": 1}}}, map[string]outputContract{"overall_score": score, "details": {Type: "array"}, "pass": {Type: "boolean"}}, map[string]any{"evaluations": []any{map[string]any{"operation": "eval.length_check", "inputs": map[string]any{"text": "two words", "unit": "words"}}}}},
	}
}

func inputContracts(inputs []sdk.InputMeta) map[string]inputContract {
	result := make(map[string]inputContract, len(inputs))
	for index := range inputs {
		input := &inputs[index]
		result[input.Name] = inputContract{Type: input.Type, Required: input.Required, HasDefault: input.HasDefault, Default: input.Default, Constraints: constraints(input.Constraints)}
	}
	return result
}

func outputContracts(outputs []sdk.OutputMeta) map[string]outputContract {
	result := make(map[string]outputContract, len(outputs))
	for index := range outputs {
		output := &outputs[index]
		result[output.Name] = outputContract{Type: output.Type, Constraints: constraints(output.Constraints)}
	}
	return result
}

func constraints(items []sdk.ConstraintMeta) map[string]any {
	if len(items) == 0 {
		return nil
	}
	result := make(map[string]any, len(items))
	for _, item := range items {
		result[item.Name] = item.Value
	}
	return result
}

func assertSyntheticExample(t *testing.T, operation string, inputs map[string]inputContract, example map[string]any) {
	t.Helper()
	for key, value := range example {
		_, declared := inputs[key]
		assert.True(t, declared, "%s example field %q is not part of the operation contract", operation, key)
		assert.NotContains(t, []string{"provider", "api_key", "token", "credential", "password", "secret"}, strings.ToLower(key), "%s example field", operation)
		assertSyntheticValue(t, operation, inputs, value)
	}
}

func assertSyntheticValue(t *testing.T, operation string, inputs map[string]inputContract, value any) {
	t.Helper()
	switch typed := value.(type) {
	case string:
		lower := strings.ToLower(typed)
		for _, forbidden := range []string{"api_key", "token", "credential", "password", "secret", "provider"} {
			assert.NotContains(t, lower, forbidden, "%s example must remain synthetic", operation)
		}
	case map[string]any:
		for key, nested := range typed {
			assert.NotContains(t, []string{"provider", "api_key", "token", "credential", "password", "secret"}, strings.ToLower(key), "%s example nested field", operation)
			assertSyntheticValue(t, operation, inputs, nested)
		}
	case []any:
		for _, item := range typed {
			assertSyntheticValue(t, operation, inputs, item)
		}
	}
}
