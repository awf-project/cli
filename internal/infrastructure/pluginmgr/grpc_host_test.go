package pluginmgr

import (
	"errors"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	_ func(*pluginmodel.PluginInfo, *pluginv1.OperationSchema) (*pluginmodel.OperationSchema, error) = convertOperationSchema
	_ func(*pluginv1.InputSchema) (string, pluginmodel.InputSchema, error)                           = convertInputSchema
)

func operationSchemaPluginInfo(name, version string) *pluginmodel.PluginInfo {
	return &pluginmodel.PluginInfo{Manifest: &pluginmodel.Manifest{Name: name, Version: version}}
}

// TestConvertExecuteResponse_HappyPath tests successful conversion of ExecuteResponse.
// Output field is mapped to Outputs["output"], Data entries are JSON-decoded and merged.
func TestConvertExecuteResponse_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		pluginID string
		resp     *pluginv1.ExecuteResponse
		want     *pluginmodel.OperationResult
	}{
		{
			name:     "output only",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "hello world",
				Data:    map[string][]byte{},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{
					"output": "hello world",
				},
				Error: "",
			},
		},
		{
			name:     "output with data",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "ok",
				Data: map[string][]byte{
					"result": []byte(`"value1"`),
					"count":  []byte(`42`),
				},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{
					"output": "ok",
					"result": "value1",
					"count":  float64(42),
				},
				Error: "",
			},
		},
		{
			name:     "data wins on conflict",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "original",
				Data: map[string][]byte{
					"output": []byte(`"overwritten"`),
				},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{
					"output": "overwritten",
				},
				Error: "",
			},
		},
		{
			name:     "error response",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: false,
				Output:  "",
				Error:   "operation failed",
				Data:    map[string][]byte{},
			},
			want: &pluginmodel.OperationResult{
				Success: false,
				Outputs: map[string]any{},
				Error:   "operation failed",
			},
		},
		{
			name:     "empty output and data",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "",
				Data:    map[string][]byte{},
			},
			want: &pluginmodel.OperationResult{
				Success: true,
				Outputs: map[string]any{},
				Error:   "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convertExecuteResponse(tt.pluginID, tt.resp)

			require.NotNil(t, got)
			assert.Equal(t, tt.want.Success, got.Success)
			assert.Equal(t, tt.want.Error, got.Error)
			assert.Equal(t, tt.want.Outputs, got.Outputs)
		})
	}
}

// TestConvertExecuteResponse_InvalidJSON tests handling of malformed JSON in Data field.
// Invalid JSON is preserved as a raw string in Outputs.
func TestConvertExecuteResponse_InvalidJSON(t *testing.T) {
	tests := []struct {
		name         string
		pluginID     string
		resp         *pluginv1.ExecuteResponse
		wantKeyInOut string
		wantValueStr string
	}{
		{
			name:     "invalid json in data",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: true,
				Output:  "test",
				Data: map[string][]byte{
					"bad": []byte(`{invalid json}`),
				},
			},
			wantKeyInOut: "bad",
			wantValueStr: "{invalid json}",
		},
		{
			name:     "malformed json number",
			pluginID: "test-plugin",
			resp: &pluginv1.ExecuteResponse{
				Success: false,
				Data: map[string][]byte{
					"count": []byte(`not-a-number`),
				},
			},
			wantKeyInOut: "count",
			wantValueStr: "not-a-number",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convertExecuteResponse(tt.pluginID, tt.resp)

			require.NotNil(t, got)
			// Malformed JSON should be preserved as raw string
			val, exists := got.GetOutput(tt.wantKeyInOut)
			require.True(t, exists, "key %q should exist in Outputs", tt.wantKeyInOut)
			assert.Equal(t, tt.wantValueStr, val)
		})
	}
}

// TestConvertOperationSchema_HappyPath tests successful conversion with PluginName injection.
func TestConvertOperationSchema_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		pluginID string
		schema   *pluginv1.OperationSchema
		want     *pluginmodel.OperationSchema
	}{
		{
			name:     "simple schema",
			pluginID: "my-plugin",
			schema: &pluginv1.OperationSchema{
				Name:        "echo",
				Description: "Echo operation",
				Inputs: []*pluginv1.InputSchema{
					{
						Name:        "message",
						Type:        "string",
						Required:    true,
						Description: "Message to echo",
					},
				},
				Outputs: []*pluginv1.OutputSchema{
					{
						Name:        "result",
						Type:        "string",
						Description: "Echoed message",
					},
				},
			},
			want: &pluginmodel.OperationSchema{
				Name:        "my-plugin.echo",
				Description: "Echo operation",
				PluginName:  "my-plugin",
				Inputs: map[string]pluginmodel.InputSchema{
					"message": {
						Type:        "string",
						Required:    true,
						Description: "Message to echo",
					},
				},
				Outputs: []string{"result"},
			},
		},
		{
			name:     "schema without inputs",
			pluginID: "other-plugin",
			schema: &pluginv1.OperationSchema{
				Name:        "get-time",
				Description: "Get current time",
				Inputs:      []*pluginv1.InputSchema{},
				Outputs: []*pluginv1.OutputSchema{
					{Name: "timestamp", Type: "int64"},
				},
			},
			want: &pluginmodel.OperationSchema{
				Name:        "other-plugin.get-time",
				Description: "Get current time",
				PluginName:  "other-plugin",
				Inputs:      map[string]pluginmodel.InputSchema{},
				Outputs:     []string{"timestamp"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertOperationSchema(operationSchemaPluginInfo(tt.pluginID, "1.0.0"), tt.schema)

			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.want.Name, got.Name)
			assert.Equal(t, tt.want.Description, got.Description)
			assert.Equal(t, tt.pluginID, got.PluginName, "PluginName should be injected from pluginID parameter")
			assert.Equal(t, tt.want.Inputs, got.Inputs)
			assert.Equal(t, tt.want.Outputs, got.Outputs)
		})
	}
}

// TestConvertOperationSchema_PluginNameInjection ensures pluginID is correctly injected as PluginName.
func TestConvertOperationSchema_PluginNameInjection(t *testing.T) {
	pluginID := "github-plugin"
	schema := &pluginv1.OperationSchema{
		Name: "create-issue",
	}

	result, err := convertOperationSchema(operationSchemaPluginInfo(pluginID, "1.0.0"), schema)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, pluginID, result.PluginName, "PluginName must be set to pluginID from context")
}

// TestConvertInputSchema_HappyPath tests conversion of InputSchema messages.
func TestConvertInputSchema_HappyPath(t *testing.T) {
	tests := []struct {
		name   string
		input  *pluginv1.InputSchema
		wantID string
		want   pluginmodel.InputSchema
	}{
		{
			name: "required string input",
			input: &pluginv1.InputSchema{
				Name:        "username",
				Type:        "string",
				Required:    true,
				Description: "User name",
			},
			wantID: "username",
			want: pluginmodel.InputSchema{
				Type:        "string",
				Required:    true,
				Description: "User name",
			},
		},
		{
			name: "optional number with default",
			input: &pluginv1.InputSchema{
				Name:        "timeout",
				Type:        "integer",
				Required:    false,
				Default:     "30",
				Description: "Timeout in seconds",
			},
			wantID: "timeout",
			want: pluginmodel.InputSchema{
				Type:        "integer",
				Required:    false,
				Default:     "30",
				Description: "Timeout in seconds",
			},
		},
		{
			name: "with validation",
			input: &pluginv1.InputSchema{
				Name:        "email",
				Type:        "string",
				Required:    true,
				Validation:  `^[^@]+@[^@]+\.[^@]+$`,
				Description: "Email address",
			},
			wantID: "email",
			want: pluginmodel.InputSchema{
				Type:        "string",
				Required:    true,
				Validation:  `^[^@]+@[^@]+\.[^@]+$`,
				Description: "Email address",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, got, err := convertInputSchema(tt.input)

			require.NoError(t, err)
			assert.Equal(t, tt.wantID, id, "returned ID should match InputSchema.Name")
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestConvertInputSchema_NilInput tests handling of nil InputSchema.
func TestConvertInputSchema_NilInput(t *testing.T) {
	id, schema, err := convertInputSchema(nil)

	require.ErrorIs(t, err, ErrNilInputSchema)
	assert.Equal(t, "", id)
	assert.Equal(t, pluginmodel.InputSchema{}, schema)
}

// TestConvertInputSchema_AllTypes tests conversion of all 5 input types (string, integer, boolean, array, object).
func TestConvertInputSchema_AllTypes(t *testing.T) {
	tests := []struct {
		name   string
		input  *pluginv1.InputSchema
		wantID string
		want   pluginmodel.InputSchema
	}{
		{
			name: "integer type",
			input: &pluginv1.InputSchema{
				Name:        "count",
				Type:        "integer",
				Required:    false,
				Default:     "10",
				Description: "Number of items",
			},
			wantID: "count",
			want: pluginmodel.InputSchema{
				Type:        "integer",
				Required:    false,
				Default:     "10",
				Description: "Number of items",
			},
		},
		{
			name: "boolean type",
			input: &pluginv1.InputSchema{
				Name:        "enabled",
				Type:        "boolean",
				Required:    false,
				Default:     "true",
				Description: "Enable feature",
			},
			wantID: "enabled",
			want: pluginmodel.InputSchema{
				Type:        "boolean",
				Required:    false,
				Default:     "true",
				Description: "Enable feature",
			},
		},
		{
			name: "array type",
			input: &pluginv1.InputSchema{
				Name:        "tags",
				Type:        "array",
				Required:    false,
				Default:     "[\"prod\",\"api\"]",
				Description: "List of tags",
			},
			wantID: "tags",
			want: pluginmodel.InputSchema{
				Type:        "array",
				Required:    false,
				Default:     "[\"prod\",\"api\"]",
				Description: "List of tags",
			},
		},
		{
			name: "object type",
			input: &pluginv1.InputSchema{
				Name:        "config",
				Type:        "object",
				Required:    false,
				Default:     "{\"key\":\"value\"}",
				Description: "Configuration object",
			},
			wantID: "config",
			want: pluginmodel.InputSchema{
				Type:        "object",
				Required:    false,
				Default:     "{\"key\":\"value\"}",
				Description: "Configuration object",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, got, err := convertInputSchema(tt.input)

			require.NoError(t, err)
			assert.Equal(t, tt.wantID, id)
			assert.Equal(t, tt.want.Type, got.Type)
			assert.Equal(t, tt.want.Required, got.Required)
			assert.Equal(t, tt.want.Default, got.Default)
			assert.Equal(t, tt.want.Description, got.Description)
		})
	}
}

// TestConvertExecuteResponse_ComplexDataMerge tests complex Data field with nested JSON.
func TestConvertExecuteResponse_ComplexDataMerge(t *testing.T) {
	pluginID := "test-plugin"
	resp := &pluginv1.ExecuteResponse{
		Success: true,
		Output:  "processed",
		Data: map[string][]byte{
			"metadata": []byte(`{"version":"1.0","author":"test"}`),
			"items":    []byte(`[1,2,3]`),
			"status":   []byte(`"completed"`),
		},
	}

	result := convertExecuteResponse(pluginID, resp)

	require.NotNil(t, result)
	assert.Equal(t, true, result.Success)
	assert.Equal(t, "processed", result.Outputs["output"])

	// Data entries should be JSON-decoded and available in Outputs
	assert.NotNil(t, result.Outputs["metadata"])
	assert.NotNil(t, result.Outputs["items"])
	assert.NotNil(t, result.Outputs["status"])
}

// TestConvertOperationSchema_MultipleInputsOutputs tests schema with multiple inputs and outputs.
func TestConvertOperationSchema_MultipleInputsOutputs(t *testing.T) {
	pluginID := "github-plugin"
	schema := &pluginv1.OperationSchema{
		Name:        "create-issue",
		Description: "Create a GitHub issue",
		Inputs: []*pluginv1.InputSchema{
			{
				Name:     "title",
				Type:     "string",
				Required: true,
			},
			{
				Name:     "body",
				Type:     "string",
				Required: false,
			},
			{
				Name:     "labels",
				Type:     "array",
				Required: false,
			},
		},
		Outputs: []*pluginv1.OutputSchema{
			{Name: "issue_id", Type: "integer"},
			{Name: "issue_url", Type: "string"},
			{Name: "created_at", Type: "string"},
		},
	}

	result, err := convertOperationSchema(operationSchemaPluginInfo(pluginID, "1.0.0"), schema)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "github-plugin.create-issue", result.Name)
	assert.Equal(t, "Create a GitHub issue", result.Description)
	assert.Equal(t, pluginID, result.PluginName)
	assert.Len(t, result.Inputs, 3, "should have 3 inputs")
	assert.Len(t, result.Outputs, 3, "should have 3 outputs")

	// Verify inputs are present
	assert.Contains(t, result.Inputs, "title")
	assert.Contains(t, result.Inputs, "body")
	assert.Contains(t, result.Inputs, "labels")

	// Verify outputs are present
	assert.Contains(t, result.Outputs, "issue_id")
	assert.Contains(t, result.Outputs, "issue_url")
	assert.Contains(t, result.Outputs, "created_at")
}

func TestConvertOperationSchemaAuthoringMetadata(t *testing.T) {
	t.Run("preserves_every_authoring_field_and_presence", func(t *testing.T) {
		wire := &pluginv1.OperationSchema{
			Name:              "publish",
			Description:       "Published operation",
			MetadataAvailable: true,
			ExamplesAvailable: true,
			ExamplesJson: [][]byte{
				[]byte(`{"result":"zulu"}`),
				[]byte(`{"result":"alpha"}`),
			},
			Deprecated:  true,
			Replacement: "publish-v2",
			Inputs: []*pluginv1.InputSchema{{
				Name:                 "payload",
				Type:                 pluginmodel.InputTypeObject,
				Required:             true,
				Default:              `{"enabled":true}`,
				HasDefault:           true,
				Description:          "Payload",
				Validation:           "nonblank",
				ConstraintsAvailable: true,
				Constraints: []*pluginv1.Constraint{
					{Name: "pattern", CanonicalJsonValue: []byte(`"enabled"`)},
					{Name: "maxItems", CanonicalJsonValue: []byte("3")},
				},
				ExamplesAvailable: true,
				ExamplesJson: [][]byte{
					[]byte(`{"enabled":true}`),
					[]byte(`{"enabled":false}`),
				},
				Deprecated:  true,
				Replacement: "request",
			}},
			Outputs: []*pluginv1.OutputSchema{
				{
					Name:                 "zeta",
					Type:                 pluginmodel.InputTypeString,
					Description:          "Result",
					ConstraintsAvailable: true,
					Constraints: []*pluginv1.Constraint{
						{Name: "pattern", CanonicalJsonValue: []byte(`"z+"`)},
						{Name: "minLength", CanonicalJsonValue: []byte("1")},
					},
					ExamplesAvailable: true,
					ExamplesJson:      [][]byte{[]byte(`"zulu"`), []byte(`"alpha"`)},
					Deprecated:        true,
					Replacement:       "alpha",
				},
				{Name: "alpha", Type: pluginmodel.InputTypeString},
			},
		}

		got, err := convertOperationSchema(operationSchemaPluginInfo("publisher", "2.3.4"), wire)

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "publisher.publish", got.Name)
		assert.Equal(t, "publisher", got.PluginName)
		assert.Equal(t, []map[string]any{{"result": "alpha"}, {"result": "zulu"}}, got.Examples)
		assert.True(t, got.Deprecated)
		assert.Equal(t, "publish-v2", got.Replacement)
		input := got.Inputs["payload"]
		assert.Equal(t, map[string]any{"enabled": true}, input.Default)
		assert.Equal(t, []pluginmodel.Constraint{
			{Name: "maxItems", Value: float64(3)},
			{Name: "pattern", Value: "enabled"},
		}, input.Constraints)
		assert.Equal(t, []any{map[string]any{"enabled": false}, map[string]any{"enabled": true}}, input.Examples)
		assert.True(t, input.Deprecated)
		assert.Equal(t, "request", input.Replacement)
		assert.Equal(t, []string{"alpha", "zeta"}, got.Outputs)
		require.Len(t, got.OutputSchemas, 2)
		assert.Equal(t, []pluginmodel.OutputSchema{
			{Name: "alpha", Type: pluginmodel.InputTypeString},
			{
				Name:        "zeta",
				Type:        pluginmodel.InputTypeString,
				Description: "Result",
				Constraints: []pluginmodel.Constraint{
					{Name: "minLength", Value: float64(1)},
					{Name: "pattern", Value: "z+"},
				},
				Examples:    []any{"alpha", "zulu"},
				Deprecated:  true,
				Replacement: "alpha",
			},
		}, got.OutputSchemas)
	})

	t.Run("nil_plugin_info", func(t *testing.T) {
		got, err := convertOperationSchema(nil, &pluginv1.OperationSchema{Name: "publish"})

		assert.Nil(t, got)
		require.ErrorIs(t, err, ErrNilPluginInfo)
	})

	t.Run("nil_manifest", func(t *testing.T) {
		got, err := convertOperationSchema(&pluginmodel.PluginInfo{}, &pluginv1.OperationSchema{Name: "publish"})

		assert.Nil(t, got)
		require.ErrorIs(t, err, ErrNilPluginManifest)
	})

	t.Run("nil_operation_schema", func(t *testing.T) {
		got, err := convertOperationSchema(operationSchemaPluginInfo("publisher", "2.3.4"), nil)

		assert.Nil(t, got)
		require.ErrorIs(t, err, ErrNilOperationSchema)
	})

	t.Run("nil_input_schema", func(t *testing.T) {
		got, err := convertOperationSchema(
			operationSchemaPluginInfo("publisher", "2.3.4"),
			&pluginv1.OperationSchema{Name: "publish", Inputs: []*pluginv1.InputSchema{nil}},
		)

		assert.Nil(t, got)
		require.ErrorIs(t, err, ErrNilInputSchema)
		assert.Contains(t, err.Error(), `operation "publish" input`)
	})

	t.Run("preserves_absent_and_explicit_empty_collections", func(t *testing.T) {
		absent, err := convertOperationSchema(operationSchemaPluginInfo("legacy", "0.9.0"), &pluginv1.OperationSchema{
			Name: "name-only",
			Inputs: []*pluginv1.InputSchema{{
				Name: "value", Type: pluginmodel.InputTypeString,
			}},
		})
		require.NoError(t, err)
		assert.Nil(t, absent.OutputSchemas)
		assert.Nil(t, absent.Examples)
		assert.Nil(t, absent.Inputs["value"].Constraints)
		assert.Nil(t, absent.Inputs["value"].Examples)

		explicit, err := convertOperationSchema(operationSchemaPluginInfo("publisher", "2.3.4"), &pluginv1.OperationSchema{
			Name:              "empty",
			MetadataAvailable: true,
			ExamplesAvailable: true,
			Inputs: []*pluginv1.InputSchema{{
				Name: "value", Type: pluginmodel.InputTypeString,
				ConstraintsAvailable: true, ExamplesAvailable: true,
			}},
			Outputs: []*pluginv1.OutputSchema{},
		})
		require.NoError(t, err)
		assert.NotNil(t, explicit.OutputSchemas)
		assert.NotNil(t, explicit.Examples)
		assert.NotNil(t, explicit.Inputs["value"].Constraints)
		assert.NotNil(t, explicit.Inputs["value"].Examples)
	})

	tests := []struct {
		name     string
		wire     *pluginv1.OperationSchema
		sentinel error
		path     string
		rejected string
	}{
		{
			name: "rejects_malformed_constraint",
			wire: &pluginv1.OperationSchema{Name: "publish", Inputs: []*pluginv1.InputSchema{{
				Name: "payload", ConstraintsAvailable: true, Constraints: []*pluginv1.Constraint{{
					Name: "limit", CanonicalJsonValue: []byte(`{"redaction-marker":`),
				}},
			}}},
			sentinel: pluginmodel.ErrInvalidAuthoringConstraint,
			path:     `operation "publish" input: input "payload" constraints`,
			rejected: "redaction-marker",
		},
		{
			name: "rejects_noncanonical_constraint",
			wire: &pluginv1.OperationSchema{Name: "publish", Inputs: []*pluginv1.InputSchema{{
				Name: "payload", ConstraintsAvailable: true, Constraints: []*pluginv1.Constraint{{
					Name: "limit", CanonicalJsonValue: []byte(`{ "redaction-marker": 1 }`),
				}},
			}}},
			sentinel: pluginmodel.ErrInvalidAuthoringConstraint,
			path:     `operation "publish" input: input "payload" constraints`,
			rejected: "redaction-marker",
		},
		{
			name: "rejects_malformed_input_example",
			wire: &pluginv1.OperationSchema{Name: "publish", Inputs: []*pluginv1.InputSchema{{
				Name: "payload", ExamplesAvailable: true, ExamplesJson: [][]byte{[]byte(`{"input-secret":`)},
			}}},
			sentinel: pluginmodel.ErrInvalidAuthoringExample,
			path:     `operation "publish" input: input "payload" examples`,
			rejected: "input-secret",
		},
		{
			name: "rejects_malformed_output_example",
			wire: &pluginv1.OperationSchema{Name: "publish", MetadataAvailable: true, Outputs: []*pluginv1.OutputSchema{{
				Name: "result", ExamplesAvailable: true, ExamplesJson: [][]byte{[]byte(`{"output-secret":`)},
			}}},
			sentinel: pluginmodel.ErrInvalidAuthoringExample,
			path:     `operation "publish": output "result" examples`,
			rejected: "output-secret",
		},
		{
			name: "rejects_malformed_operation_example",
			wire: &pluginv1.OperationSchema{
				Name: "publish", ExamplesAvailable: true,
				ExamplesJson: [][]byte{[]byte(`{"operation-secret":`)},
			},
			sentinel: pluginmodel.ErrInvalidAuthoringExample,
			path:     `operation "publish" examples`,
			rejected: "operation-secret",
		},
		{
			name: "rejects_invalid_default_presence",
			wire: &pluginv1.OperationSchema{Name: "publish", Inputs: []*pluginv1.InputSchema{{
				Name: "payload", HasDefault: true, Default: `{"default-secret":`,
			}}},
			sentinel: pluginmodel.ErrInvalidAuthoringExample,
			path:     `operation "publish" input: input "payload" default`,
			rejected: "default-secret",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertOperationSchema(operationSchemaPluginInfo("publisher", "2.3.4"), tt.wire)

			assert.Nil(t, got)
			require.Error(t, err)
			assert.True(t, errors.Is(err, tt.sentinel))
			assert.Contains(t, err.Error(), tt.path)
			assert.NotContains(t, err.Error(), tt.rejected)
			assert.NotContains(t, err.Error(), "{")
		})
	}
}

func TestConvertInputSchemaNullDefault(t *testing.T) {
	_, input, err := convertInputSchema(&pluginv1.InputSchema{Name: "optional", Type: "string", HasDefault: true, Default: "null"})
	require.NoError(t, err)
	require.Nil(t, input.Default)
	require.True(t, input.ExplicitNullDefault)
}
