package pluginmgr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

var (
	ErrNilPluginInfo      = errors.New("nil plugin info")
	ErrNilPluginManifest  = errors.New("nil plugin manifest")
	ErrNilOperationSchema = errors.New("nil operation schema")
	ErrNilInputSchema     = errors.New("nil input schema")
)

var (
	_ func(*pluginmodel.PluginInfo, *pluginv1.OperationSchema) (*pluginmodel.OperationSchema, error) = convertOperationSchema
	_ func(*pluginv1.InputSchema) (string, pluginmodel.InputSchema, error)                           = convertInputSchema
)

// convertExecuteResponse converts a gRPC ExecuteResponse to a domain OperationResult.
// Maps Output to Outputs["output"]; Data entries are JSON-decoded and merged (Data wins on conflict).
func convertExecuteResponse(_ string, resp *pluginv1.ExecuteResponse) *pluginmodel.OperationResult {
	outputs := make(map[string]any)

	if resp.Output != "" {
		outputs["output"] = resp.Output
	}

	for key, raw := range resp.Data {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			// Preserve malformed data as raw string fallback.
			value = string(raw)
		}
		outputs[key] = value
	}

	return &pluginmodel.OperationResult{
		Success: resp.Success,
		Outputs: outputs,
		Error:   resp.Error,
	}
}

func convertOperationSchema(info *pluginmodel.PluginInfo, schema *pluginv1.OperationSchema) (*pluginmodel.OperationSchema, error) {
	if info == nil {
		return nil, ErrNilPluginInfo
	}
	if info.Manifest == nil {
		return nil, ErrNilPluginManifest
	}
	if schema == nil {
		return nil, ErrNilOperationSchema
	}
	pluginID := info.Manifest.Name
	inputs := make(map[string]pluginmodel.InputSchema)
	for _, protoInput := range schema.Inputs {
		name, domainInput, err := convertInputSchema(protoInput)
		if err != nil {
			return nil, fmt.Errorf("operation %q input: %w", schema.Name, err)
		}
		if name != "" {
			inputs[name] = domainInput
		}
	}

	outputs := make([]string, 0, len(schema.Outputs))
	var outputSchemas []pluginmodel.OutputSchema
	if schema.MetadataAvailable {
		outputSchemas = make([]pluginmodel.OutputSchema, 0, len(schema.Outputs))
	}
	for _, out := range schema.Outputs {
		if out == nil {
			continue
		}
		outputs = append(outputs, out.Name)
		if schema.MetadataAvailable {
			domainOutput, err := convertOutputSchema(out)
			if err != nil {
				return nil, fmt.Errorf("operation %q: %w", schema.Name, err)
			}
			outputSchemas = append(outputSchemas, domainOutput)
		}
	}

	examples, err := decodeExamples(
		fmt.Sprintf("operation %q examples", schema.Name),
		schema.ExamplesJson,
		schema.ExamplesAvailable,
	)
	if err != nil {
		return nil, err
	}
	operationExamples := make([]map[string]any, len(examples))
	for index := range examples {
		mapped, ok := examples[index].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("operation %q examples: %w", schema.Name, pluginmodel.ErrInvalidAuthoringExample)
		}
		operationExamples[index] = mapped
	}
	if !schema.ExamplesAvailable {
		operationExamples = nil
	}

	converted := &pluginmodel.OperationSchema{
		Name:          pluginID + "." + schema.Name,
		Description:   schema.Description,
		PluginName:    pluginID,
		Inputs:        inputs,
		Outputs:       outputs,
		OutputSchemas: outputSchemas,
		Examples:      operationExamples,
		Deprecated:    schema.Deprecated,
		Replacement:   schema.Replacement,
	}
	if err := converted.Validate(); err != nil {
		return nil, fmt.Errorf("operation %q: %w", schema.Name, err)
	}
	return converted, nil
}

func convertInputSchema(input *pluginv1.InputSchema) (string, pluginmodel.InputSchema, error) {
	if input == nil {
		return "", pluginmodel.InputSchema{}, ErrNilInputSchema
	}
	path := fmt.Sprintf("input %q", input.Name)
	constraints, err := decodeConstraints(path+" constraints", input.Constraints, input.ConstraintsAvailable)
	if err != nil {
		return "", pluginmodel.InputSchema{}, err
	}
	examples, err := decodeExamples(path+" examples", input.ExamplesJson, input.ExamplesAvailable)
	if err != nil {
		return "", pluginmodel.InputSchema{}, err
	}

	schema := pluginmodel.InputSchema{
		Type:        input.Type,
		Required:    input.Required,
		Description: input.Description,
		Validation:  input.Validation,
		Constraints: constraints,
		Examples:    examples,
		Deprecated:  input.Deprecated,
		Replacement: input.Replacement,
	}

	if input.HasDefault {
		value, err := decodeCanonicalJSON(path+" default", []byte(input.Default), pluginmodel.ErrInvalidAuthoringExample)
		if err != nil {
			return "", pluginmodel.InputSchema{}, err
		}
		schema.Default = value
		schema.ExplicitNullDefault = value == nil
	} else if input.Default != "" {
		// Legacy schemas predate has_default and store defaults as plain strings.
		schema.Default = input.Default
	}

	return input.Name, schema, nil
}

func convertOutputSchema(output *pluginv1.OutputSchema) (pluginmodel.OutputSchema, error) {
	path := fmt.Sprintf("output %q", output.Name)
	constraints, err := decodeConstraints(path+" constraints", output.Constraints, output.ConstraintsAvailable)
	if err != nil {
		return pluginmodel.OutputSchema{}, err
	}
	examples, err := decodeExamples(path+" examples", output.ExamplesJson, output.ExamplesAvailable)
	if err != nil {
		return pluginmodel.OutputSchema{}, err
	}
	return pluginmodel.OutputSchema{
		Name:        output.Name,
		Type:        output.Type,
		Description: output.Description,
		Constraints: constraints,
		Examples:    examples,
		Deprecated:  output.Deprecated,
		Replacement: output.Replacement,
	}, nil
}

func decodeConstraints(path string, constraints []*pluginv1.Constraint, available bool) ([]pluginmodel.Constraint, error) {
	if !available {
		var unavailable []pluginmodel.Constraint
		return unavailable, nil
	}
	result := make([]pluginmodel.Constraint, len(constraints))
	seen := make(map[string]struct{}, len(constraints))
	for index := range constraints {
		constraint := constraints[index]
		if constraint == nil || constraint.Name == "" {
			return nil, fmt.Errorf("%s: %w", path, pluginmodel.ErrInvalidAuthoringConstraint)
		}
		if _, exists := seen[constraint.Name]; exists {
			return nil, fmt.Errorf("%s: %w", path, pluginmodel.ErrInvalidAuthoringConstraint)
		}
		seen[constraint.Name] = struct{}{}
		value, err := decodeCanonicalJSON(path, constraint.CanonicalJsonValue, pluginmodel.ErrInvalidAuthoringConstraint)
		if err != nil {
			return nil, err
		}
		result[index] = pluginmodel.Constraint{Name: constraint.Name, Value: value}
	}
	return result, nil
}

func decodeExamples(path string, encoded [][]byte, available bool) ([]any, error) {
	if !available {
		var unavailable []any
		return unavailable, nil
	}
	result := make([]any, len(encoded))
	for index := range encoded {
		value, err := decodeCanonicalJSON(path, encoded[index], pluginmodel.ErrInvalidAuthoringExample)
		if err != nil {
			return nil, err
		}
		result[index] = value
	}
	return result, nil
}

func decodeCanonicalJSON(path string, encoded []byte, sentinel error) (any, error) {
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, fmt.Errorf("%s: %w", path, sentinel)
	}
	canonical, err := json.Marshal(value)
	if err != nil || !bytes.Equal(canonical, encoded) {
		return nil, fmt.Errorf("%s: %w", path, sentinel)
	}
	return value, nil
}
