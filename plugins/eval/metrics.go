package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/awf-project/cli/pkg/stringutil"
	"github.com/awf-project/cli/pkg/tokenizer"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const maxEvaluationInputBytes = 1 << 20

func evaluateDeterministic(ctx context.Context, operation string, inputs map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("deterministic evaluation canceled: %w", err)
	}
	switch operation {
	case "eval.similarity":
		return evaluateSimilarity(inputs)
	case "eval.regex_match":
		return evaluateRegex(inputs)
	case "eval.json_schema":
		return evaluateJSONSchema(inputs)
	case "eval.length_check":
		return evaluateLength(inputs)
	case "eval.composite":
		children, weights, threshold, err := normalizeComposite(inputs)
		if err != nil {
			return nil, err
		}
		return evaluateComposite(ctx, children, weights, threshold, evaluateDeterministic)
	default:
		return nil, invalidInput("unsupported deterministic operation")
	}
}

func evaluateSimilarity(inputs map[string]any) (map[string]any, error) {
	a, okA := stringInput(inputs, "text_a")
	b, okB := stringInput(inputs, "text_b")
	if !okA || !okB {
		return nil, invalidInput("similarity requires text_a and text_b")
	}
	aLen, bLen := utf8.RuneCountInString(a), utf8.RuneCountInString(b)
	maxLen := max(aLen, bLen)
	if a == b || maxLen == 0 {
		return map[string]any{"score": 1.0}, nil
	}
	const maxDistanceCells = 4_000_000
	if shorter := min(aLen, bLen); shorter > 0 && maxLen > maxDistanceCells/shorter {
		return nil, invalidInput("similarity comparison exceeds the computation limit")
	}
	score := 1 - float64(stringutil.LevenshteinDistance(a, b))/float64(maxLen)
	return map[string]any{"score": score}, nil
}

func evaluateRegex(inputs map[string]any) (map[string]any, error) {
	text, okText := stringInput(inputs, "text")
	pattern, okPattern := stringInput(inputs, "pattern")
	if !okText || !okPattern {
		return nil, invalidInput("regex requires text and pattern")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, invalidInput("invalid regex pattern")
	}
	match := re.FindStringSubmatch(text)
	matched := match != nil
	if expected, exists := inputs["expect_match"]; exists {
		_, ok := expected.(bool)
		if !ok {
			return nil, invalidInput("expect_match must be boolean")
		}
	}
	groups := []string{}
	if matched {
		groups = copyStrings(match[1:])
	}
	return map[string]any{"match": matched, "groups": groups}, nil
}

func evaluateJSONSchema(inputs map[string]any) (map[string]any, error) {
	rawSchema, okSchema := inputs["schema"]
	instanceText, okInstance := stringInput(inputs, "text")
	if !okSchema || !okInstance || len(instanceText) > maxEvaluationInputBytes {
		return nil, invalidInput("schema and instance must be bounded strings")
	}

	var schemaDoc any
	switch schemaValue := rawSchema.(type) {
	case string:
		if len(schemaValue) > maxEvaluationInputBytes || decodeJSON(schemaValue, &schemaDoc) != nil {
			return nil, invalidInput("malformed schema")
		}
	case map[string]any, bool:
		encoded, err := json.Marshal(schemaValue)
		if err != nil || len(encoded) > maxEvaluationInputBytes {
			return nil, invalidInput("malformed schema")
		}
		schemaDoc = schemaValue
	default:
		return nil, invalidInput("schema must be an object or boolean")
	}
	if obj, ok := schemaDoc.(map[string]any); ok {
		if draft, exists := obj["$schema"]; exists {
			draftName, valid := draft.(string)
			if !valid || !isDraftSeven(draftName) {
				return nil, invalidInput("incompatible schema draft")
			}
		}
	}

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft7)
	compiler.UseLoader(rejectingSchemaLoader{})
	const schemaURL = "mem://evaluation/schema.json"
	if err := compiler.AddResource(schemaURL, schemaDoc); err != nil {
		return nil, invalidInput("malformed schema")
	}
	compiled, err := compiler.Compile(schemaURL)
	if err != nil {
		return nil, invalidInput("schema compilation failed")
	}

	var instance any
	if err := decodeJSON(instanceText, &instance); err != nil {
		return nil, invalidInput("malformed instance")
	}
	if err := compiled.Validate(instance); err != nil {
		var validationErr *jsonschema.ValidationError
		if !errors.As(err, &validationErr) {
			return nil, invalidInput("schema validation failed")
		}
		return map[string]any{"valid": false, "errors": flattenSchemaErrors(validationErr)}, nil
	}
	return map[string]any{"valid": true, "errors": []string{}}, nil
}

func evaluateLength(inputs map[string]any) (map[string]any, error) {
	text, okText := stringInput(inputs, "text")
	unit, okUnit := stringInput(inputs, "unit")
	if !okText {
		return nil, invalidInput("length requires text")
	}
	if !okUnit {
		unit = "chars"
	}
	var length int
	switch unit {
	case "chars", "characters":
		length = utf8.RuneCountInString(text)
	case "words":
		length = len(strings.Fields(text))
	case "tokens":
		length = tokenizer.CountApproximateTokens(text)
	default:
		return nil, invalidInput("unsupported length unit")
	}
	minimum, hasMin, err := optionalNonnegativeInteger(inputs, "min")
	if err != nil {
		return nil, err
	}
	maximum, hasMax, err := optionalNonnegativeInteger(inputs, "max")
	if err != nil || hasMin && hasMax && minimum > maximum {
		return nil, invalidInput("invalid length bounds")
	}
	pass := (!hasMin || length >= minimum) && (!hasMax || length <= maximum)
	return map[string]any{"pass": pass, "length": length}, nil
}

type rejectingSchemaLoader struct{}

func (rejectingSchemaLoader) Load(string) (any, error) {
	return nil, errors.New("external schema loading is disabled")
}

func decodeJSON(value string, target any) error {
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("decode JSON value: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("multiple JSON values")
	}
	return nil
}

func isDraftSeven(value string) bool {
	trimmed := strings.TrimSuffix(value, "#")
	return trimmed == "http://json-schema.org/draft-07/schema" || trimmed == "https://json-schema.org/draft-07/schema"
}

func flattenSchemaErrors(root *jsonschema.ValidationError) []string {
	errorsList := make([]string, 0)
	var visit func(*jsonschema.ValidationError)
	visit = func(current *jsonschema.ValidationError) {
		if len(current.Causes) != 0 {
			for _, cause := range current.Causes {
				visit(cause)
			}
			return
		}
		pointer := jsonPointer(current.InstanceLocation)
		messageText := current.BasicOutput().Error.String()
		errorsList = append(errorsList, pointer+": "+messageText)
	}
	visit(root)
	sort.Slice(errorsList, func(i, j int) bool { return schemaErrorKey(errorsList[i]) < schemaErrorKey(errorsList[j]) })
	return errorsList
}

func jsonPointer(parts []string) string {
	if len(parts) == 0 {
		return "/"
	}
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~", "~0"), "/", "~1")
	}
	return "/" + strings.Join(escaped, "/")
}

func schemaErrorKey(value string) string {
	pointer, detail, found := strings.Cut(value, ": ")
	if !found {
		return value
	}
	return pointer + "\x00" + detail
}

func stringInput(inputs map[string]any, name string) (result string, valid bool) {
	result, valid = inputs[name].(string)
	return
}

func optionalNonnegativeInteger(inputs map[string]any, name string) (result int, present bool, err error) {
	value, exists := inputs[name]
	if !exists {
		return 0, false, nil
	}
	number, ok := numericValue(value)
	if !ok || number < 0 || math.Trunc(number) != number || number >= -float64(math.MinInt) {
		return 0, false, invalidInput(fmt.Sprintf("%s must be a nonnegative integer", name))
	}
	return int(number), true, nil
}

func numericValue(value any) (float64, bool) {
	switch number := value.(type) {
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case float64:
		return number, true
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func invalidInput(detail string) error {
	return fmt.Errorf("%w: %s", errInvalidEvaluationInput, detail)
}
