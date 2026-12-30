package github

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

type preparedOperation struct {
	Name   string
	Inputs map[string]any
}

type preparedBatch struct {
	Operations []preparedOperation
	Config     BatchConfig
	Rejection  *pluginmodel.OperationResult
	rejected   *BatchResult
}

func invalidInput(field, correction string) error {
	return fmt.Errorf("%w: field %q: %s", operation.ErrInvalidInputs, field, correction)
}

// Undeclared keys can contain private data. Only echo names from the public schemas.
func undeclaredInput(field, correction string) error {
	schemas := AllOperations()
	for i := range schemas {
		if _, known := schemas[i].Inputs[field]; known {
			return invalidInput(field, correction)
		}
	}
	return invalidInput("inputs", correction)
}

func prepareStandalone(name string, inputs map[string]any) (preparedOperation, error) {
	schemas := AllOperations()
	index := slices.IndexFunc(schemas, func(schema pluginmodel.OperationSchema) bool {
		return schema.Name == name
	})
	if index < 0 || name == batchName {
		return preparedOperation{}, invalidInput("name", "choose a registered, fully qualified standalone GitHub operation")
	}
	schema := &schemas[index]
	working := make(map[string]any, len(inputs))
	maps.Copy(working, inputs)
	for _, field := range slices.Sorted(maps.Keys(working)) {
		input, declared := schema.Inputs[field]
		if !declared {
			return preparedOperation{}, undeclaredInput(field, "remove undeclared inputs")
		}
		if working[field] == nil && !input.Required && len(input.Constraints) == 0 {
			return preparedOperation{}, invalidInput(field, "omit the field or provide a "+input.Type+" value")
		}
	}
	if draft, ok := working["draft"].(string); ok {
		switch draft {
		case "true", "draft":
			working["draft"] = true
		case "false", "open":
			working["draft"] = false
		}
	}
	if err := operation.ValidateInputs(schema, working); err != nil {
		return preparedOperation{}, err
	}
	for field, value := range working {
		switch schema.Inputs[field].Type {
		case "integer":
			working[field] = normalizedInteger(value)
		case "array":
			list := normalizedStrings(value, field == "fields")
			if list == nil {
				return preparedOperation{}, invalidInput(field, "provide an array of nonblank strings")
			}
			working[field] = list
		}
	}
	return preparedOperation{Name: name, Inputs: working}, nil
}

// ValidateInputs has already checked the sign, exactness and native integer range.
func normalizedInteger(value any) int {
	return int(reflect.ValueOf(value).Convert(reflect.TypeFor[int]()).Int())
}

func normalizedStrings(value any, unique bool) []string {
	items := reflect.ValueOf(value)
	values := make([]string, 0, items.Len())
	for i := range items.Len() {
		item, ok := items.Index(i).Interface().(string)
		if !ok {
			return nil
		}
		if !unique || !slices.Contains(values, item) {
			values = append(values, item)
		}
	}
	return values
}

func prepareBatch(inputs map[string]any) (preparedBatch, error) {
	var children []any
	switch list := inputs["operations"].(type) {
	case []any:
		children = list
	case []map[string]any:
		children = make([]any, len(list))
		for i := range list {
			children[i] = list[i]
		}
	default:
		return preparedBatch{}, invalidInput("operations", "provide a required array of operation objects")
	}

	config, err := prepareBatchConfig(inputs, children)
	prepared := make([]preparedOperation, len(children))
	var report *BatchResult
	for i, child := range children {
		entry, _ := child.(map[string]any) //nolint:errcheck // prepareChild rejects nil entries.
		op, childErr := prepareChild(entry)
		if childErr != nil {
			indexed := fmt.Errorf("operations[%d]: %w", i, childErr)
			err = errors.Join(err, indexed)
			if report == nil {
				report = newSkippedBatch(len(children))
			}
			report.Children[i].Error = indexed.Error()
			op.Name, _ = entry["name"].(string) //nolint:errcheck // Invalid names leave the skipped slot unnamed.
		}
		prepared[i] = op
	}
	if err != nil {
		if report == nil {
			// A configuration error can reject a batch with no invalid children.
			report = newSkippedBatch(len(children))
		}
		for i, op := range prepared {
			report.Children[i].Name = op.Name
		}
		report.collect()
		return preparedBatch{Rejection: report.publicResult(config.Strategy, err), rejected: report}, err
	}
	return preparedBatch{Operations: prepared, Config: config}, nil
}

func prepareBatchConfig(inputs map[string]any, children []any) (BatchConfig, error) {
	schema := batchOperation()
	working := maps.Clone(inputs)
	working["operations"] = children
	for _, field := range slices.Sorted(maps.Keys(working)) {
		if _, declared := schema.Inputs[field]; !declared {
			return BatchConfig{}, undeclaredInput(field, "remove the option and use declared child inputs")
		}
	}
	if strategy, present := working["strategy"]; present {
		switch strategy {
		case "all_succeed", "any_succeed", "best_effort":
		default:
			return BatchConfig{}, invalidInput("strategy", "choose all_succeed, any_succeed or best_effort")
		}
	}
	if err := operation.ValidateInputs(&schema, working); err != nil {
		return BatchConfig{}, err
	}
	strategy, ok := working["strategy"].(string)
	if !ok {
		return BatchConfig{}, invalidInput("strategy", "choose all_succeed, any_succeed or best_effort")
	}
	return BatchConfig{Strategy: strategy, MaxConcurrent: normalizedInteger(working["concurrency"])}, nil
}

func prepareChild(entry map[string]any) (preparedOperation, error) {
	if entry == nil {
		return preparedOperation{}, invalidInput("operations", "provide an object with name and inputs")
	}
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if field != "name" && field != "inputs" {
			return preparedOperation{}, undeclaredInput(field, "remove flat keys and use nested inputs")
		}
	}
	name, ok := entry["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return preparedOperation{}, invalidInput("name", "provide a fully qualified GitHub operation name")
	}
	inputs, ok := entry["inputs"].(map[string]any)
	if !ok || inputs == nil {
		return preparedOperation{}, invalidInput("inputs", "provide a nested input object")
	}
	return prepareStandalone(name, inputs)
}
