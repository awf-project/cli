package operation_test

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidateInputs_HappyPath tests successful validation scenarios
func TestValidateInputs_HappyPath(t *testing.T) {
	tests := []struct {
		name   string
		schema *pluginmodel.OperationSchema
		inputs map[string]any
	}{
		{
			name: "all required fields present",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"url": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
					"timeout": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"url":     "https://example.com",
				"timeout": 30,
			},
		},
		{
			name: "optional fields omitted - defaults applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"url": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
					"timeout": {
						Type:     pluginmodel.InputTypeInteger,
						Required: false,
						Default:  30,
					},
				},
			},
			inputs: map[string]any{
				"url": "https://example.com",
			},
		},
		{
			name: "all five types valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"name": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
					"enabled": {
						Type:     pluginmodel.InputTypeBoolean,
						Required: true,
					},
					"tags": {
						Type:     pluginmodel.InputTypeArray,
						Required: true,
					},
					"config": {
						Type:     pluginmodel.InputTypeObject,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"name":    "test",
				"count":   42,
				"enabled": true,
				"tags":    []any{"tag1", "tag2"},
				"config":  map[string]any{"key": "value"},
			},
		},
		{
			name: "empty inputs with all optional fields",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"optional1": {
						Type:     pluginmodel.InputTypeString,
						Required: false,
						Default:  "default1",
					},
					"optional2": {
						Type:     pluginmodel.InputTypeInteger,
						Required: false,
						Default:  10,
					},
				},
			},
			inputs: map[string]any{},
		},
		{
			name: "explicit empty optional string preserves caller value instead of default",
			schema: &pluginmodel.OperationSchema{
				Name: "external.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"label": {
						Type:    pluginmodel.InputTypeString,
						Default: "fallback",
					},
				},
			},
			inputs: map[string]any{"label": ""},
		},
		{
			name: "validation rule url - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"endpoint": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "url",
					},
				},
			},
			inputs: map[string]any{
				"endpoint": "https://api.example.com/v1/users",
			},
		},
		{
			name: "validation rule email - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"recipient": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "email",
					},
				},
			},
			inputs: map[string]any{
				"recipient": "user@example.com",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			assert.NoError(t, err, "validation should succeed for valid inputs")
		})
	}
}

// TestValidateInputs_RequiredFieldsMissing tests required field validation
func TestValidateInputs_RequiredFieldsMissing(t *testing.T) {
	tests := []struct {
		name          string
		schema        *pluginmodel.OperationSchema
		inputs        map[string]any
		expectedError string
	}{
		{
			name: "single required field missing",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"url": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs:        map[string]any{},
			expectedError: "url",
		},
		{
			name: "multiple required fields missing",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"url": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
					"method": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs:        map[string]any{},
			expectedError: "url",
		},
		{
			name: "required field with nil value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"data": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"data": nil,
			},
			expectedError: "data",
		},
		{
			name: "required field with empty string",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"name": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"name": "",
			},
			expectedError: "name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			require.Error(t, err, "validation should fail for missing required fields")
			assert.True(t, errors.Is(err, operation.ErrInvalidInputs), "error should be ErrInvalidInputs")
			assert.Contains(t, err.Error(), tt.expectedError, "error message should mention missing field")
		})
	}
}

// TestValidateInputs_TypeMismatch tests type validation for each input type
func TestValidateInputs_TypeMismatch(t *testing.T) {
	tests := []struct {
		name          string
		schema        *pluginmodel.OperationSchema
		inputs        map[string]any
		expectedError string
	}{
		{
			name: "string type - int value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"name": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"name": 123,
			},
			expectedError: "name",
		},
		{
			name: "integer type - string value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"count": "not-a-number",
			},
			expectedError: "count",
		},
		{
			name: "boolean type - string value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"enabled": {
						Type:     pluginmodel.InputTypeBoolean,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"enabled": "yes",
			},
			expectedError: "enabled",
		},
		{
			name: "array type - object value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"items": {
						Type:     pluginmodel.InputTypeArray,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"items": map[string]any{"key": "value"},
			},
			expectedError: "items",
		},
		{
			name: "object type - array value",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"config": {
						Type:     pluginmodel.InputTypeObject,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"config": []any{"item1", "item2"},
			},
			expectedError: "config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			require.Error(t, err, "validation should fail for type mismatch")
			assert.True(t, errors.Is(err, operation.ErrInvalidInputs), "error should be ErrInvalidInputs")
			assert.Contains(t, err.Error(), tt.expectedError, "error message should mention field name")
		})
	}
}

// TestValidateInputs_Float64ToIntCoercion tests JSON float64 to int conversion
func TestValidateInputs_Float64ToIntCoercion(t *testing.T) {
	tests := []struct {
		name    string
		schema  *pluginmodel.OperationSchema
		inputs  map[string]any
		wantErr bool
	}{
		{
			name: "float64 with whole number - should coerce",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"count": 42.0,
			},
			wantErr: false,
		},
		{
			name: "float64 with fractional part - should fail",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"count": 42.5,
			},
			wantErr: true,
		},
		{
			name: "large integer as float64 - should coerce",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"timestamp": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"timestamp": 1704067200.0,
			},
			wantErr: false,
		},
		{
			name: "zero as float64 - should coerce",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"count": 0.0,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			if tt.wantErr {
				require.Error(t, err, "validation should fail for non-whole float64")
				assert.True(t, errors.Is(err, operation.ErrInvalidInputs))
			} else {
				assert.NoError(t, err, "validation should succeed for whole number float64")
			}
		})
	}
}

// TestValidateInputs_DefaultValues tests default value application
func TestValidateInputs_DefaultValues(t *testing.T) {
	tests := []struct {
		name           string
		schema         *pluginmodel.OperationSchema
		inputs         map[string]any
		expectedInputs map[string]any
	}{
		{
			name: "string default applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"method": {
						Type:     pluginmodel.InputTypeString,
						Required: false,
						Default:  "GET",
					},
				},
			},
			inputs: map[string]any{},
			expectedInputs: map[string]any{
				"method": "GET",
			},
		},
		{
			name: "integer default applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"timeout": {
						Type:     pluginmodel.InputTypeInteger,
						Required: false,
						Default:  30,
					},
				},
			},
			inputs: map[string]any{},
			expectedInputs: map[string]any{
				"timeout": 30,
			},
		},
		{
			name: "boolean default applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"verbose": {
						Type:     pluginmodel.InputTypeBoolean,
						Required: false,
						Default:  false,
					},
				},
			},
			inputs: map[string]any{},
			expectedInputs: map[string]any{
				"verbose": false,
			},
		},
		{
			name: "array default applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"headers": {
						Type:     pluginmodel.InputTypeArray,
						Required: false,
						Default:  []any{"Content-Type: application/json"},
					},
				},
			},
			inputs: map[string]any{},
			expectedInputs: map[string]any{
				"headers": []any{"Content-Type: application/json"},
			},
		},
		{
			name: "object default applied",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"options": {
						Type:     pluginmodel.InputTypeObject,
						Required: false,
						Default:  map[string]any{"retry": 3},
					},
				},
			},
			inputs: map[string]any{},
			expectedInputs: map[string]any{
				"options": map[string]any{"retry": 3},
			},
		},
		{
			name: "default not applied when value provided",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"timeout": {
						Type:     pluginmodel.InputTypeInteger,
						Required: false,
						Default:  30,
					},
				},
			},
			inputs: map[string]any{
				"timeout": 60,
			},
			expectedInputs: map[string]any{
				"timeout": 60,
			},
		},
		{
			name: "multiple defaults applied selectively",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"method": {
						Type:     pluginmodel.InputTypeString,
						Required: false,
						Default:  "GET",
					},
					"timeout": {
						Type:     pluginmodel.InputTypeInteger,
						Required: false,
						Default:  30,
					},
					"verbose": {
						Type:     pluginmodel.InputTypeBoolean,
						Required: false,
						Default:  false,
					},
				},
			},
			inputs: map[string]any{
				"method": "POST",
			},
			expectedInputs: map[string]any{
				"method":  "POST",
				"timeout": 30,
				"verbose": false,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			assert.NoError(t, err, "validation should succeed")

			// Verify defaults were applied to inputs map
			for key, expectedValue := range tt.expectedInputs {
				actualValue, ok := tt.inputs[key]
				assert.True(t, ok, "expected key %s to be in inputs", key)
				assert.Equal(t, expectedValue, actualValue, "default value for %s should match", key)
			}
		})
	}
}

// TestValidateInputs_ValidationRules tests validation rule enforcement
func TestValidateInputs_ValidationRules(t *testing.T) {
	tests := []struct {
		name    string
		schema  *pluginmodel.OperationSchema
		inputs  map[string]any
		wantErr bool
	}{
		{
			name: "url validation - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"endpoint": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "url",
					},
				},
			},
			inputs: map[string]any{
				"endpoint": "https://api.example.com",
			},
			wantErr: false,
		},
		{
			name: "url validation - invalid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"endpoint": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "url",
					},
				},
			},
			inputs: map[string]any{
				"endpoint": "not-a-url",
			},
			wantErr: true,
		},
		{
			name: "email validation - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"recipient": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "email",
					},
				},
			},
			inputs: map[string]any{
				"recipient": "test@example.com",
			},
			wantErr: false,
		},
		{
			name: "email validation - invalid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"recipient": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "email",
					},
				},
			},
			inputs: map[string]any{
				"recipient": "not-an-email",
			},
			wantErr: true,
		},
		{
			name: "no validation rule - any string accepted",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"data": {
						Type:       pluginmodel.InputTypeString,
						Required:   true,
						Validation: "",
					},
				},
			},
			inputs: map[string]any{
				"data": "any-string-here",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			if tt.wantErr {
				require.Error(t, err, "validation should fail for invalid value")
				assert.True(t, errors.Is(err, operation.ErrInvalidInputs))
			} else {
				assert.NoError(t, err, "validation should succeed for valid value")
			}
		})
	}
}

// TestValidateInputs_EdgeCases tests boundary conditions and edge cases
func TestValidateInputs_EdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		schema  *pluginmodel.OperationSchema
		inputs  map[string]any
		wantErr bool
	}{
		{
			name:   "nil schema",
			schema: nil,
			inputs: map[string]any{
				"key": "value",
			},
			wantErr: true,
		},
		{
			name: "nil inputs map",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"optional": {
						Type:     pluginmodel.InputTypeString,
						Required: false,
						Default:  "default",
					},
				},
			},
			inputs:  nil,
			wantErr: true,
		},
		{
			name: "empty schema inputs - any inputs accepted",
			schema: &pluginmodel.OperationSchema{
				Name:   "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{},
			},
			inputs: map[string]any{
				"anything": "goes",
			},
			wantErr: false,
		},
		{
			name: "extra inputs not in schema - ignored",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"defined": {
						Type:     pluginmodel.InputTypeString,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"defined":   "value",
				"undefined": "extra",
			},
			wantErr: false,
		},
		{
			name: "zero integer value for required field - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"count": {
						Type:     pluginmodel.InputTypeInteger,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"count": 0,
			},
			wantErr: false,
		},
		{
			name: "false boolean value for required field - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"enabled": {
						Type:     pluginmodel.InputTypeBoolean,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"enabled": false,
			},
			wantErr: false,
		},
		{
			name: "empty array for required field - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"tags": {
						Type:     pluginmodel.InputTypeArray,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"tags": []any{},
			},
			wantErr: false,
		},
		{
			name: "empty object for required field - valid",
			schema: &pluginmodel.OperationSchema{
				Name: "test.operation",
				Inputs: map[string]pluginmodel.InputSchema{
					"config": {
						Type:     pluginmodel.InputTypeObject,
						Required: true,
					},
				},
			},
			inputs: map[string]any{
				"config": map[string]any{},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := operation.ValidateInputs(tt.schema, tt.inputs)
			if tt.wantErr {
				assert.Error(t, err, "validation should fail for edge case")
			} else {
				assert.NoError(t, err, "validation should succeed for edge case")
			}
		})
	}
}

// TestValidateInputs_MultipleErrors tests error aggregation
func TestValidateInputs_MultipleErrors(t *testing.T) {
	schema := &pluginmodel.OperationSchema{
		Name: "test.operation",
		Inputs: map[string]pluginmodel.InputSchema{
			"url": {
				Type:       pluginmodel.InputTypeString,
				Required:   true,
				Validation: "url",
			},
			"email": {
				Type:       pluginmodel.InputTypeString,
				Required:   true,
				Validation: "email",
			},
			"count": {
				Type:     pluginmodel.InputTypeInteger,
				Required: true,
			},
		},
	}

	inputs := map[string]any{
		"url":   "not-a-url",
		"email": "not-an-email",
		"count": "not-a-number",
	}

	err := operation.ValidateInputs(schema, inputs)
	require.Error(t, err, "validation should fail with multiple errors")
	assert.True(t, errors.Is(err, operation.ErrInvalidInputs))

	// Error message should mention multiple violations
	errMsg := err.Error()
	assert.Contains(t, errMsg, "url", "error should mention url field")
	assert.Contains(t, errMsg, "email", "error should mention email field")
	assert.Contains(t, errMsg, "count", "error should mention count field")
}

func TestValidateInputsWithDeclaredConstraints(t *testing.T) {
	schema := &pluginmodel.OperationSchema{
		Inputs: map[string]pluginmodel.InputSchema{
			"number": {
				Type:     pluginmodel.InputTypeInteger,
				Required: true,
				Constraints: []pluginmodel.Constraint{
					{Name: "positive_integer", Value: true},
					{Name: "decimal_string", Value: true},
				},
			},
			"fields": {
				Type:    pluginmodel.InputTypeArray,
				Default: []string{"title"},
				Constraints: []pluginmodel.Constraint{
					{Name: "non_empty", Value: true},
					{Name: "nonblank_items", Value: true},
					{Name: "allowed_values", Value: []string{"title", "body"}},
				},
			},
			"labels": {
				Type:        pluginmodel.InputTypeArray,
				Constraints: []pluginmodel.Constraint{{Name: "nonblank_items", Value: true}},
			},
		},
	}
	t.Run("applies omitted defaults and accepts decimal digits", func(t *testing.T) {
		inputs := map[string]any{"number": "42"}
		require.NoError(t, operation.ValidateInputs(schema, inputs))
		assert.Equal(t, []string{"title"}, inputs["fields"])
		assert.Equal(t, 42, inputs["number"])
	})
	t.Run("accepts integral JSON numbers and supported selections", func(t *testing.T) {
		inputs := map[string]any{"number": 42.0, "fields": []any{"body", "title"}, "labels": []string{}}
		require.NoError(t, operation.ValidateInputs(schema, inputs))
	})
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"zero", "number", 0},
		{"negative", "number", -1},
		{"fraction", "number", 1.5},
		{"nonfinite", "number", math.Inf(1)},
		{"whitespace", "number", " 42 "},
		{"unsafe float", "number", float64(1 << 53)},
		{"integer overflow", "number", uint64(math.MaxUint64)},
		{"decimal overflow", "number", "18446744073709551616"},
		{"signed string", "number", "+42"},
		{"exponent", "number", "4e2"},
		{"explicit null", "fields", nil},
		{"empty selection", "fields", []string{}},
		{"unsupported field", "fields", []any{"title", "other"}},
		{"non-string entry", "labels", []any{"valid", 7}},
		{"typed non-string list", "labels", []int{1}},
		{"blank entry", "labels", []string{"valid", " \t"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := map[string]any{"number": 42, tc.field: tc.value}
			err := operation.ValidateInputs(schema, inputs)
			require.ErrorIs(t, err, operation.ErrInvalidInputs)
			assert.Contains(t, err.Error(), tc.field)
			if tc.value == nil {
				assert.Nil(t, inputs["fields"])
			}
		})
	}
	t.Run("checks integer widths and decoded allowed values", func(t *testing.T) {
		fields := schema.Inputs["fields"]
		fields.Constraints = []pluginmodel.Constraint{{Name: "allowed_values", Value: []any{"title", "body"}}}
		decoded := &pluginmodel.OperationSchema{Inputs: map[string]pluginmodel.InputSchema{
			"fields": fields, "number": schema.Inputs["number"],
		}}
		for _, number := range []any{int64(42), uint8(42), uint64(42)} {
			require.NoError(t, operation.ValidateInputs(decoded, map[string]any{"number": number, "fields": []string{"title"}}))
		}
		require.ErrorIs(t, operation.ValidateInputs(decoded, map[string]any{"number": 42, "fields": []string{"other"}}), operation.ErrInvalidInputs)
	})
	t.Run("unconstrained inputs retain legacy behavior", func(t *testing.T) {
		legacy := &pluginmodel.OperationSchema{Inputs: map[string]pluginmodel.InputSchema{
			"number": {Type: pluginmodel.InputTypeInteger},
			"fields": {Type: pluginmodel.InputTypeArray, Default: []string{"title"}},
		}}
		inputs := map[string]any{"number": -1, "fields": []any{" ", 7}}
		require.NoError(t, operation.ValidateInputs(legacy, inputs))
		inputs["fields"] = nil
		require.NoError(t, operation.ValidateInputs(legacy, inputs))
		assert.Equal(t, []string{"title"}, inputs["fields"])
		inputs["number"] = "42"
		require.ErrorIs(t, operation.ValidateInputs(legacy, inputs), operation.ErrInvalidInputs)
	})
}

func TestValidateInputsDetailed_ReturnsSortedRedactedFindingsWithoutMutation(t *testing.T) {
	t.Run("legacy fractional errors redact only detailed values", func(t *testing.T) {
		schema := &pluginmodel.OperationSchema{Inputs: map[string]pluginmodel.InputSchema{
			"count": {Type: pluginmodel.InputTypeInteger},
		}}
		inputs := map[string]any{"count": 9876.125}
		findings, err := operation.ValidateInputsDetailed(schema, inputs)
		require.ErrorIs(t, err, operation.ErrInvalidInputs)
		require.Len(t, findings, 1)
		assert.NotContains(t, findings[0].Message, "9876.125")
		assert.NotContains(t, err.Error(), "9876.125")
		assert.ErrorContains(t, operation.ValidateInputs(schema, inputs), "9876.125")
	})
	t.Run("private defaults and fractional errors", func(t *testing.T) {
		nested := func() map[string]any {
			return map[string]any{"items": []any{map[string]any{"name": "private"}}}
		}
		schema := &pluginmodel.OperationSchema{Inputs: map[string]pluginmodel.InputSchema{
			"number": {Type: pluginmodel.InputTypeInteger, Constraints: []pluginmodel.Constraint{
				{Name: "positive_integer", Value: true},
				{Name: "decimal_string", Value: true},
			}},
			"options":  {Type: pluginmodel.InputTypeObject, Default: nested()},
			"metadata": {Type: pluginmodel.InputTypeObject},
		}}
		for _, tc := range []struct {
			name   string
			number any
		}{
			{"decimal string", "42"},
			{"fractional input", 9876.125},
		} {
			t.Run(tc.name, func(t *testing.T) {
				number := tc.number
				inputs := map[string]any{"number": number, "metadata": nested()}
				findings, err := operation.ValidateInputsDetailed(schema, inputs)
				assert.Equal(t, map[string]any{"number": number, "metadata": nested()}, inputs)
				assert.Equal(t, nested(), schema.Inputs["options"].Default)
				if number == "42" {
					require.NoError(t, err)
					assert.Empty(t, findings)
					return
				}
				require.ErrorIs(t, err, operation.ErrInvalidInputs)
				require.Len(t, findings, 1)
				assert.Equal(t, "number", findings[0].Field)
				assert.NotEmpty(t, findings[0].Message)
				assert.NotContains(t, findings[0].Message, "9876.125")
				assert.NotContains(t, err.Error(), "9876.125")
			})
		}
	})

	schema := &pluginmodel.OperationSchema{
		Name: "test.operation",
		Inputs: map[string]pluginmodel.InputSchema{
			"z_token": {
				Type:       pluginmodel.InputTypeString,
				Required:   true,
				Validation: "email",
			},
			"a_endpoint": {
				Type:       pluginmodel.InputTypeString,
				Required:   true,
				Validation: "url",
			},
			"defaulted": {
				Type:    pluginmodel.InputTypeString,
				Default: "private-default",
			},
		},
	}
	inputs := map[string]any{
		"z_token":    "super-secret-token",
		"a_endpoint": "private-webhook-value",
	}

	findings, err := operation.ValidateInputsDetailed(schema, inputs)

	require.Error(t, err)
	assert.ErrorIs(t, err, operation.ErrInvalidInputs)
	require.Len(t, findings, 2)
	assert.Equal(t, "a_endpoint", findings[0].Field)
	assert.Contains(t, findings[0].Message, "a_endpoint")
	assert.Equal(t, "z_token", findings[1].Field)
	assert.Contains(t, findings[1].Message, "z_token")
	assert.NotContains(t, err.Error(), "private-webhook-value")
	assert.NotContains(t, err.Error(), "super-secret-token")
	assert.NotContains(t, fmt.Sprint(findings), "private-webhook-value")
	assert.NotContains(t, fmt.Sprint(findings), "super-secret-token")
	assert.NotContains(t, inputs, "defaulted")
	assert.Equal(t, "private-default", schema.Inputs["defaulted"].Default)
}

func TestValidateInputsDetailed_SchemaWideFailuresHaveEmptyField(t *testing.T) {
	tests := []struct {
		name   string
		schema *pluginmodel.OperationSchema
		inputs map[string]any
	}{
		{name: "nil schema", schema: nil, inputs: map[string]any{}},
		{name: "nil inputs", schema: &pluginmodel.OperationSchema{}, inputs: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := operation.ValidateInputsDetailed(tt.schema, tt.inputs)

			require.Error(t, err)
			assert.ErrorIs(t, err, operation.ErrInvalidInputs)
			require.Len(t, findings, 1)
			assert.Empty(t, findings[0].Field)
		})
	}
}

func TestValidateInputsDetailed_SharesLegacySemanticsWhileDefaultsRemainPrivate(t *testing.T) {
	schema := &pluginmodel.OperationSchema{
		Inputs: map[string]pluginmodel.InputSchema{
			"required": {Type: pluginmodel.InputTypeString, Required: true},
			"retries":  {Type: pluginmodel.InputTypeInteger, Default: 3},
		},
	}
	detailedInputs := map[string]any{"required": "value"}
	runtimeInputs := map[string]any{"required": "value"}

	findings, detailedErr := operation.ValidateInputsDetailed(schema, detailedInputs)
	runtimeErr := operation.ValidateInputs(schema, runtimeInputs)

	require.NoError(t, detailedErr)
	assert.Empty(t, findings)
	assert.NotContains(t, detailedInputs, "retries")
	require.NoError(t, runtimeErr)
	assert.Equal(t, 3, runtimeInputs["retries"])
}

func TestValidateInputs_CoercesInterpolatedDecimal(t *testing.T) {
	schema := &pluginmodel.OperationSchema{
		Name: "score", PluginName: "test",
		Inputs: map[string]pluginmodel.InputSchema{"threshold": {Type: pluginmodel.InputTypeNumber}},
	}
	for _, value := range []any{"0.7", 0.7} {
		inputs := map[string]any{"threshold": value}
		require.NoError(t, operation.ValidateInputs(schema, inputs))
		assert.Equal(t, 0.7, inputs["threshold"])
	}
	for _, value := range []string{"NaN", "0x1p-1", "1_0", "1e999"} {
		require.Error(t, operation.ValidateInputs(schema, map[string]any{"threshold": value}))
	}
}
