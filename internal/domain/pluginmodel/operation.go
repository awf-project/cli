package pluginmodel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
)

const (
	InputTypeString  = "string"
	InputTypeInteger = "integer"
	InputTypeBoolean = "boolean"
	InputTypeArray   = "array"
	InputTypeObject  = "object"
	InputTypeNumber  = "number"
	OutputTypeNumber = InputTypeNumber
)

var ValidInputTypes = []string{
	InputTypeString,
	InputTypeInteger,
	InputTypeBoolean,
	InputTypeArray,
	InputTypeObject,
	InputTypeNumber,
}

var ValidOutputTypes = []string{
	InputTypeString,
	InputTypeInteger,
	InputTypeBoolean,
	InputTypeArray,
	InputTypeObject,
	OutputTypeNumber,
}

var ValidValidationRules = []string{
	"url",
	"email",
	"nonblank",
	"delegation-target",
}

var (
	ErrInvalidAuthoringConstraint    = errors.New("invalid authoring constraint")
	ErrInvalidAuthoringExample       = errors.New("invalid authoring example")
	ErrInvalidDeprecationReplacement = errors.New("invalid deprecation replacement")
)

type Constraint struct {
	Name  string
	Value any
}

type OutputSchema struct {
	Name        string
	Type        string
	Description string
	Constraints []Constraint
	Examples    []any
	Deprecated  bool
	Replacement string
}

type OperationSchema struct {
	Name          string
	Description   string
	Inputs        map[string]InputSchema
	Outputs       []string
	OutputSchemas []OutputSchema
	Examples      []map[string]any
	Deprecated    bool
	Replacement   string
	PluginName    string
}

func (o *OperationSchema) Validate() error {
	if err := o.validateIdentity(); err != nil {
		return err
	}

	if err := validateReplacement("operation replacement", o.Name, o.Deprecated, o.Replacement); err != nil {
		return err
	}
	if err := o.validateInputs(); err != nil {
		return err
	}
	if err := o.validateOutputs(); err != nil {
		return err
	}
	if err := canonicalSort(o.Examples); err != nil {
		return fmt.Errorf("operation examples: %w", ErrInvalidAuthoringExample)
	}

	return nil
}

func (o *OperationSchema) validateIdentity() error {
	if isBlank(o.Name) {
		return errors.New("operation name cannot be empty")
	}
	if isBlank(o.PluginName) {
		return errors.New("plugin name cannot be empty")
	}
	return nil
}

func (o *OperationSchema) validateInputs() error {
	inputNames := make([]string, 0, len(o.Inputs))
	for name := range o.Inputs {
		inputNames = append(inputNames, name)
	}
	slices.Sort(inputNames)
	for _, name := range inputNames {
		inputSchema := o.Inputs[name]
		if err := inputSchema.validate(name); err != nil {
			if isAuthoringError(err) {
				return fmt.Errorf("input %q %w", name, err)
			}
			return fmt.Errorf("invalid input schema for %q: %w", name, err)
		}
		o.Inputs[name] = inputSchema
	}
	return nil
}

func (o *OperationSchema) validateOutputs() error {
	if len(o.Outputs) > 0 {
		seen := make(map[string]bool)
		for _, output := range o.Outputs {
			if output == "" {
				return errors.New("output name cannot be empty")
			}
			if seen[output] {
				return fmt.Errorf("duplicate output name: %q", output)
			}
			seen[output] = true
		}
	}

	if o.OutputSchemas != nil {
		if err := o.validateOutputNamesMatch(); err != nil {
			return err
		}

		for index := range o.OutputSchemas {
			if err := o.OutputSchemas[index].validate(); err != nil {
				return err
			}
		}
		slices.SortFunc(o.OutputSchemas, func(left, right OutputSchema) int {
			return bytes.Compare([]byte(left.Name), []byte(right.Name))
		})
	}

	slices.Sort(o.Outputs)
	return nil
}

func (o *OperationSchema) validateOutputNamesMatch() error {
	if o.Outputs == nil {
		return nil
	}
	if len(o.Outputs) != len(o.OutputSchemas) {
		return fmt.Errorf("outputs: %w: output metadata names do not match", ErrInvalidAuthoringConstraint)
	}
	for index := range o.Outputs {
		if o.Outputs[index] != o.OutputSchemas[index].Name {
			return fmt.Errorf("outputs: %w: output metadata names do not match", ErrInvalidAuthoringConstraint)
		}
	}
	return nil
}

func isBlank(value string) bool {
	if value == "" {
		return true
	}
	for _, character := range value {
		if character != ' ' && character != '\t' && character != '\n' && character != '\r' {
			return false
		}
	}
	return true
}

func (o *OperationSchema) GetRequiredInputs() []string {
	result := []string{}

	for name := range o.Inputs {
		schema := o.Inputs[name]
		if schema.Required {
			result = append(result, name)
		}
	}
	slices.Sort(result)

	return result
}

type InputSchema struct {
	// ExplicitNullDefault preserves gRPC presence without changing frozen artifact JSON.
	ExplicitNullDefault bool `json:"-" yaml:"-"`
	Type                string
	Required            bool
	Default             any
	Description         string
	Validation          string
	Constraints         []Constraint
	Examples            []any
	Deprecated          bool
	Replacement         string
}

func (i *InputSchema) Validate() error {
	return i.validate("")
}

func (i *InputSchema) validate(name string) error {
	if i.Type == "" {
		return errors.New("input schema type cannot be empty")
	}

	if !i.IsValidType() {
		return fmt.Errorf("invalid input schema type %q: must be one of %v", i.Type, ValidInputTypes)
	}

	if i.Validation != "" && !slices.Contains(ValidValidationRules, i.Validation) {
		return fmt.Errorf("invalid validation rule %q: must be one of %v", i.Validation, ValidValidationRules)
	}

	if i.Default != nil {
		if err := i.validateDefaultType(); err != nil {
			return err
		}
		if _, err := json.Marshal(i.Default); err != nil {
			return fmt.Errorf("default: %w", ErrInvalidAuthoringExample)
		}
	}

	if err := canonicalizeConstraints(i.Constraints); err != nil {
		return fmt.Errorf("constraints: %w", err)
	}
	if err := canonicalSort(i.Examples); err != nil {
		return fmt.Errorf("examples: %w", ErrInvalidAuthoringExample)
	}
	return validateReplacement("replacement", name, i.Deprecated, i.Replacement)
}

func (o *OutputSchema) validate() error {
	if o.Name == "" {
		return errors.New("output name cannot be empty")
	}
	if !slices.Contains(ValidOutputTypes, o.Type) {
		return fmt.Errorf("output %q type must be one of %v", o.Name, ValidOutputTypes)
	}
	if err := canonicalizeConstraints(o.Constraints); err != nil {
		return fmt.Errorf("output %q constraints: %w", o.Name, err)
	}
	if err := canonicalSort(o.Examples); err != nil {
		return fmt.Errorf("output %q examples: %w", o.Name, ErrInvalidAuthoringExample)
	}
	return validateReplacement(fmt.Sprintf("output %q replacement", o.Name), o.Name, o.Deprecated, o.Replacement)
}

func canonicalizeConstraints(constraints []Constraint) error {
	type keyedConstraint struct {
		constraint Constraint
		canonical  []byte
	}

	keyed := make([]keyedConstraint, len(constraints))
	seen := make(map[string]struct{}, len(constraints))
	for index := range constraints {
		constraint := constraints[index]
		if constraint.Name == "" {
			return fmt.Errorf("%w: name cannot be empty", ErrInvalidAuthoringConstraint)
		}
		if _, exists := seen[constraint.Name]; exists {
			return fmt.Errorf("%w: duplicate %q", ErrInvalidAuthoringConstraint, constraint.Name)
		}
		seen[constraint.Name] = struct{}{}

		canonical, err := json.Marshal(constraint.Value)
		if err != nil {
			return fmt.Errorf("%w: value cannot be represented as canonical JSON", ErrInvalidAuthoringConstraint)
		}
		keyed[index] = keyedConstraint{constraint: constraint, canonical: canonical}
	}

	slices.SortFunc(keyed, func(left, right keyedConstraint) int {
		if result := bytes.Compare([]byte(left.constraint.Name), []byte(right.constraint.Name)); result != 0 {
			return result
		}
		return bytes.Compare(left.canonical, right.canonical)
	})
	for index := range keyed {
		constraints[index] = keyed[index].constraint
	}
	return nil
}

func canonicalSort[T any](values []T) error {
	type keyedValue struct {
		value     T
		canonical []byte
	}

	keyed := make([]keyedValue, len(values))
	for index := range values {
		canonical, err := json.Marshal(values[index])
		if err != nil {
			return fmt.Errorf("marshal canonical JSON: %w", err)
		}
		keyed[index] = keyedValue{value: values[index], canonical: canonical}
	}
	slices.SortFunc(keyed, func(left, right keyedValue) int {
		return bytes.Compare(left.canonical, right.canonical)
	})
	for index := range keyed {
		values[index] = keyed[index].value
	}
	return nil
}

func validateReplacement(path, name string, deprecated bool, replacement string) error {
	if replacement == "" {
		return nil
	}
	if !deprecated {
		return fmt.Errorf("%s: %w: replacement requires deprecation", path, ErrInvalidDeprecationReplacement)
	}
	if name != "" && replacement == name {
		return fmt.Errorf("%s: %w: replacement must identify a different field", path, ErrInvalidDeprecationReplacement)
	}
	return nil
}

func isAuthoringError(err error) bool {
	return errors.Is(err, ErrInvalidAuthoringConstraint) ||
		errors.Is(err, ErrInvalidAuthoringExample) ||
		errors.Is(err, ErrInvalidDeprecationReplacement)
}

func (i *InputSchema) validateDefaultType() error {
	switch i.Type {
	case InputTypeString:
		if _, ok := i.Default.(string); !ok {
			return fmt.Errorf("default value type mismatch: expected string, got %T", i.Default)
		}
	case InputTypeNumber:
		if !IsFiniteNumber(i.Default) {
			return fmt.Errorf("default value type mismatch: expected finite number, got %T", i.Default)
		}
	case InputTypeInteger:
		switch i.Default.(type) {
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float64:
		default:
			return fmt.Errorf("default value type mismatch: expected integer or float64, got %T", i.Default)
		}
	case InputTypeBoolean:
		if _, ok := i.Default.(bool); !ok {
			return fmt.Errorf("default value type mismatch: expected bool, got %T", i.Default)
		}
	case InputTypeArray:
		switch i.Default.(type) {
		case []any, []string, []int, []bool:
		default:
			return fmt.Errorf("default value type mismatch: expected slice, got %T", i.Default)
		}
	case InputTypeObject:
		switch i.Default.(type) {
		case map[string]any, map[string]string:
		default:
			return fmt.Errorf("default value type mismatch: expected map, got %T", i.Default)
		}
	}
	return nil
}

func (i *InputSchema) IsValidType() bool {
	return slices.Contains(ValidInputTypes, i.Type)
}

type OperationResult struct {
	Success bool
	Outputs map[string]any
	Error   string
}

func (r *OperationResult) IsSuccess() bool {
	return r.Success
}

func (r *OperationResult) HasError() bool {
	return r.Error != ""
}

func (r *OperationResult) GetOutput(key string) (any, bool) {
	if r.Outputs == nil {
		return nil, false
	}
	val, ok := r.Outputs[key]
	return val, ok
}

// IsFiniteNumber reports whether a decoded operation value is a finite number.
func IsFiniteNumber(value any) bool {
	switch number := value.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float32:
		return !math.IsNaN(float64(number)) && !math.IsInf(float64(number), 0)
	case float64:
		return !math.IsNaN(number) && !math.IsInf(number, 0)
	default:
		return false
	}
}
