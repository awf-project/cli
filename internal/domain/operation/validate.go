package operation

import (
	"fmt"
	"maps"
	"math"
	"net/mail"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

type InputValidationFinding struct {
	Field   string
	Message string
	// Correction is fixed public guidance for an opted-in constraint.
	Correction string
}

func ValidateInputsDetailed(schema *pluginmodel.OperationSchema, inputs map[string]any) ([]InputValidationFinding, error) {
	working := cloneInputs(inputs)
	return validateInputs(schema, working, true)
}

// ValidateInputs checks runtime inputs and applies defaults and coercions in place.
func ValidateInputs(schema *pluginmodel.OperationSchema, inputs map[string]any) error {
	_, err := validateInputs(schema, inputs, false)
	return err
}

func validateInputs(schema *pluginmodel.OperationSchema, inputs map[string]any, redact bool) ([]InputValidationFinding, error) {
	if schema == nil {
		message := "schema cannot be nil"
		return []InputValidationFinding{{Message: message}}, fmt.Errorf("%w: %s", ErrInvalidInputs, message)
	}

	if inputs == nil {
		message := "inputs map cannot be nil"
		return []InputValidationFinding{{Message: message}}, fmt.Errorf("%w: %s", ErrInvalidInputs, message)
	}

	var findings []InputValidationFinding
	var messages []string

	for _, inputName := range getSortedInputNames(schema.Inputs) {
		inputSchema := schema.Inputs[inputName]
		value, exists := inputs[inputName]

		issues := validateInput(inputName, &inputSchema, value, exists, inputs, schema.PluginName)
		for _, issue := range issues {
			message := issue.message
			if redact {
				message = issue.redacted
			}
			findings = append(findings, InputValidationFinding{Field: inputName, Message: message, Correction: issue.correction})
			messages = append(messages, message)
		}
	}

	return findings, formatValidationErrors(messages)
}

func cloneInputs(inputs map[string]any) map[string]any {
	if inputs == nil {
		return nil
	}
	cloned := make(map[string]any, len(inputs))
	for key, value := range inputs {
		cloned[key] = cloneInputValue(value)
	}
	return cloned
}

func cloneInputValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneInputs(value)
	case []any:
		cloned := make([]any, len(value))
		for i := range value {
			cloned[i] = cloneInputValue(value[i])
		}
		return cloned
	default:
		return value
	}
}

type inputValidationIssue struct {
	message    string
	redacted   string
	correction string
}

func getSortedInputNames(inputs map[string]pluginmodel.InputSchema) []string {
	return slices.Sorted(maps.Keys(inputs))
}

// validateInput validates a single input field and returns any errors
func validateInput(name string, schema *pluginmodel.InputSchema, value any, exists bool, inputs map[string]any, pluginName string) []inputValidationIssue {
	var issues []inputValidationIssue
	constraints := declaredConstraints(schema)

	emptyString := value == "" && schema.Type == pluginmodel.InputTypeString && !slices.ContainsFunc(schema.Constraints, allowsEmptyString)
	if schema.Required && (!exists || value == nil || emptyString) {
		message := fmt.Sprintf("required field %q is missing or empty", name)
		return []inputValidationIssue{{message: message, redacted: message, correction: constraints.guidance()}}
	}

	if correction := constraints.guidance(); exists && value == nil && correction != noCorrection {
		return invalidConstraint(name, correction)
	}

	if schema.Validation == "delegation-target" && exists && value == nil {
		message := fmt.Sprintf("field %q: expected a plugin name, got null", name)
		return []inputValidationIssue{{message: message, redacted: message}}
	}

	if !exists || value == nil {
		if schema.Default == nil {
			return nil
		}
		value = schema.Default
		inputs[name] = value
	}
	if text, ok := value.(string); ok {
		value = coerceInput(text, schema.Type, constraints.decimal)
		if value != text {
			inputs[name] = value
		}
	}

	if constraints.positive && !positiveInteger(value) {
		return invalidConstraint(name, constraints.guidance())
	}
	if err := validateType(name, value, schema.Type); err != nil {
		if correction := constraints.guidance(); correction != noCorrection {
			return invalidConstraint(name, correction)
		}
		redacted := err.Error()
		if schema.Type == pluginmodel.InputTypeInteger {
			redacted = fmt.Sprintf("field %q: expected integer, got %T", name, value)
		}
		return []inputValidationIssue{{message: err.Error(), redacted: redacted}}
	}
	if schema.Type == pluginmodel.InputTypeArray {
		if correction := constraints.checkArray(value); correction != noCorrection {
			return invalidConstraint(name, correction)
		}
	}

	if schema.Validation != "" {
		if err := validateRule(name, value, schema.Validation, pluginName); err != nil {
			issues = append(issues, inputValidationIssue{
				message:  err.Error(),
				redacted: fmt.Sprintf("field %q: invalid %s", name, schema.Validation),
			})
		}
	}

	return issues
}

func coerceInput(value, inputType string, decimal bool) any {
	if decimal {
		// Reserve the sign bit so the parsed value always fits a native int.
		if parsed, err := strconv.ParseUint(value, 10, strconv.IntSize-1); err == nil {
			return int(parsed)
		}
	}
	// Interpolation resolves input references to strings in validation and execution.
	if inputType == pluginmodel.InputTypeNumber {
		text := strings.TrimSpace(value)
		if strings.Trim(text, "0123456789.eE+-") == "" {
			if parsed, err := strconv.ParseFloat(text, 64); err == nil && pluginmodel.IsFiniteNumber(parsed) {
				return parsed
			}
		}
	}
	return value
}

const noCorrection = ""

type inputConstraints struct {
	positive bool
	decimal  bool
	nonEmpty bool
	nonblank bool
	allowed  any
}

func declaredConstraints(schema *pluginmodel.InputSchema) inputConstraints {
	var rules inputConstraints
	for _, constraint := range schema.Constraints {
		switch schema.Type {
		case pluginmodel.InputTypeInteger:
			switch constraint.Name {
			case "positive_integer":
				rules.positive = constraint.Value == true
			case "decimal_string":
				rules.decimal = constraint.Value == true
			}
		case pluginmodel.InputTypeArray:
			switch constraint.Name {
			case "non_empty":
				rules.nonEmpty = constraint.Value == true
			case "nonblank_items":
				rules.nonblank = constraint.Value == true
			case "allowed_values":
				rules.allowed = constraint.Value
			}
		}
	}
	return rules
}

func (rules inputConstraints) guidance() string {
	switch {
	case rules.positive:
		return "provide a positive integer in range"
	case rules.decimal:
		return "provide an integer or decimal digits in range"
	case rules.allowed != nil && rules.nonEmpty:
		return "provide a nonempty array of supported nonblank string names for this operation or omit the field for defaults"
	case rules.allowed != nil:
		return "provide an array of supported nonblank string names for this operation or omit the field for defaults"
	case rules.nonblank && rules.nonEmpty:
		return "provide a nonempty array of nonblank strings"
	case rules.nonblank:
		return "provide an array of nonblank strings"
	case rules.nonEmpty:
		return "provide a nonempty array"
	default:
		return noCorrection
	}
}

func invalidConstraint(name, correction string) []inputValidationIssue {
	message := fmt.Sprintf("field %q: %s", name, correction)
	return []inputValidationIssue{{message: message, redacted: message, correction: correction}}
}

// Type validation has already limited values to the declared integer or slice types.
func (rules inputConstraints) checkArray(value any) string {
	items := reflect.ValueOf(value)
	if rules.nonEmpty && items.Len() == 0 {
		if rules.allowed != nil {
			return "select at least one field or omit fields for defaults"
		}
		return rules.guidance()
	}
	if !rules.nonblank && rules.allowed == nil {
		return noCorrection
	}
	for i := range items.Len() {
		item, ok := items.Index(i).Interface().(string)
		if !ok || strings.TrimSpace(item) == "" || !rules.permits(item) {
			return rules.guidance()
		}
	}
	return noCorrection
}

func positiveInteger(value any) bool {
	switch number := value.(type) {
	case float64:
		// JSON integers must be exactly representable and within the safe range.
		return number > 0 && number < 1<<53 && number <= math.MaxInt && math.Trunc(number) == number
	case uint, uint8, uint16, uint32, uint64:
		unsigned := reflect.ValueOf(number).Uint()
		return unsigned > 0 && unsigned <= math.MaxInt
	case int, int8, int16, int32, int64:
		signed := reflect.ValueOf(number).Int()
		return signed > 0 && signed <= math.MaxInt
	default:
		return false
	}
}

func (rules inputConstraints) permits(item string) bool {
	switch allowed := rules.allowed.(type) {
	case nil:
		return true
	case []string:
		return slices.Contains(allowed, item)
	case []any:
		return slices.Contains(allowed, any(item))
	default:
		return false
	}
}

func formatValidationErrors(errors []string) error {
	if len(errors) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidInputs, strings.Join(errors, "; "))
}

// validateType checks if the value matches the expected type, handling JSON float64-to-int coercion
func validateType(name string, value any, expectedType string) error {
	switch expectedType {
	case pluginmodel.InputTypeString:
		if _, ok := value.(string); !ok {
			return fmt.Errorf("field %q: expected string, got %T", name, value)
		}

	case pluginmodel.InputTypeNumber:
		if !pluginmodel.IsFiniteNumber(value) {
			return fmt.Errorf("field %q: expected finite number, got %T", name, value)
		}

	case pluginmodel.InputTypeInteger:
		switch v := value.(type) {
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			// Valid integer types
		case float64:
			// JSON unmarshaling produces float64 for all numbers
			// Allow float64 if it represents a whole number
			if v != float64(int64(v)) {
				return fmt.Errorf("field %q: float64 value %v has fractional part, cannot coerce to integer", name, v)
			}
		default:
			return fmt.Errorf("field %q: expected integer, got %T", name, value)
		}

	case pluginmodel.InputTypeBoolean:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("field %q: expected boolean, got %T", name, value)
		}

	case pluginmodel.InputTypeArray:
		// Check if value is a slice type
		switch value.(type) {
		case []any, []string, []int, []bool:
			// Valid array types
		default:
			return fmt.Errorf("field %q: expected array, got %T", name, value)
		}

	case pluginmodel.InputTypeObject:
		// Check if value is a map type
		switch value.(type) {
		case map[string]any, map[string]string:
			// Valid object types
		default:
			return fmt.Errorf("field %q: expected object, got %T", name, value)
		}

	default:
		return fmt.Errorf("field %q: unknown type %q", name, expectedType)
	}

	return nil
}

// validateRule applies validation rules like "url" and "email"
func validateRule(name string, value any, rule, pluginName string) error {
	// Validation rules only apply to string values
	strValue, ok := value.(string)
	if !ok {
		// Skip validation for non-string types
		return nil
	}

	switch rule {
	case "url":
		if _, err := url.ParseRequestURI(strValue); err != nil {
			return fmt.Errorf("field %q: invalid URL %q", name, strValue)
		}
		// Also check that it has a valid scheme
		u, err := url.Parse(strValue)
		if err != nil {
			return fmt.Errorf("field %q: invalid URL %q", name, strValue)
		}
		if u.Scheme == "" {
			return fmt.Errorf("field %q: URL %q missing scheme", name, strValue)
		}

	case "email":
		if _, err := mail.ParseAddress(strValue); err != nil {
			return fmt.Errorf("field %q: invalid email %q", name, strValue)
		}
	case "delegation-target":
		if strings.TrimSpace(strValue) == "" || strings.Contains(strValue, ".") || strValue == pluginName {
			return fmt.Errorf("field %q: must name another plugin without dots", name)
		}
	case "nonblank":
		if strings.TrimSpace(strValue) == "" {
			return fmt.Errorf("field %q: must not be blank", name)
		}

	default:
		// Unknown validation rules are ignored (schema validation should catch this earlier)
		return nil
	}

	return nil
}

func allowsEmptyString(constraint pluginmodel.Constraint) bool {
	return constraint.Name == "allow_empty" && constraint.Value == true
}
