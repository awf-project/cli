package eval

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

func (p *EvalPlugin) Operations() []string {
	return []string{
		"llm_judge",
		"similarity",
		"factuality",
		"toxicity",
		"regex_match",
		"json_schema",
		"length_check",
		"composite",
	}
}

func (p *EvalPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	meta, ok := evalOperationSchemas()[name]
	return meta, ok
}

func (p *EvalPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if !slices.Contains(p.Operations(), name) {
		return nil, fmt.Errorf("%w: %s", sdk.ErrInvalidInput, name)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("dispatch evaluation: %w", context.Cause(ctx))
	}

	p.mu.RLock()
	config := p.config
	host := p.hostClient
	p.mu.RUnlock()
	normalized, err := normalizeOperationInputs(name, inputs, config.DefaultThreshold)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", sdk.ErrInvalidInput, name)
	}
	memo := newEvaluationMemo()
	evaluator := &modelEvaluator{host: host, config: config}
	data, err := p.dispatch(ctx, name, normalized, memo, evaluator)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, err
		case errors.Is(err, errInvalidEvaluationInput):
			return nil, fmt.Errorf("%w: %s", sdk.ErrInvalidInput, name)
		default:
			return sdk.NewErrorResult("evaluation provider unavailable"), nil
		}
	}
	return sdk.NewSuccessResult("evaluation completed", data), nil
}

func (p *EvalPlugin) dispatch(ctx context.Context, name string, inputs map[string]any, memo *evaluationMemo, evaluator *modelEvaluator) (map[string]any, error) {
	qualified := "eval." + name
	switch name {
	case "llm_judge", "factuality", "toxicity":
		data, err := evaluator.Evaluate(ctx, qualified, inputs, memo)
		if err == nil && name == "llm_judge" {
			score, ok := data["score"].(float64)
			if !ok {
				return nil, errEvaluationProvider
			}
			data["pass"] = score >= evaluator.config.DefaultThreshold
		}
		return data, err
	case "similarity", "length_check":
		// Only scalar results are shared between invocations. Regex captures and
		// schema errors may contain evaluated data.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("dispatch evaluation: %w", err)
		}
		key := newEvaluationCacheKey(qualified, inputs, "", "", "")
		if data, ok := p.scalarCache.Get(key); ok {
			return data, nil
		}
		data, err := evaluateDeterministic(ctx, qualified, inputs)
		if err == nil {
			p.scalarCache.Put(key, data)
		}
		return data, err
	case "composite":
		children, weights, threshold, err := normalizeComposite(inputs)
		if err != nil {
			return nil, err
		}
		dispatch := func(childCtx context.Context, operation string, childInputs map[string]any) (map[string]any, error) {
			local := strings.TrimPrefix(operation, "eval.")
			normalized, normalizeErr := normalizeOperationInputs(local, childInputs, evaluator.config.DefaultThreshold)
			if normalizeErr != nil {
				return nil, normalizeErr
			}
			return p.dispatch(childCtx, local, normalized, memo, evaluator)
		}
		return evaluateComposite(ctx, children, weights, threshold, dispatch)
	default:
		return evaluateDeterministic(ctx, qualified, inputs)
	}
}

//nolint:gocognit // Keeping the eight public schemas beside their normalization prevents schema/dispatch drift.
func normalizeOperationInputs(name string, inputs map[string]any, defaultThreshold float64) (map[string]any, error) {
	normalized := make(map[string]any, len(inputs)+2)
	maps.Copy(normalized, inputs)
	requireStrings := func(allowEmpty bool, names ...string) error {
		for _, field := range names {
			value, ok := normalized[field].(string)
			if !ok || !allowEmpty && value == "" {
				return invalidInput("missing string input")
			}
		}
		return nil
	}
	switch name {
	case "llm_judge":
		if err := requireStrings(false, "prompt", "response", "criteria"); err != nil {
			return nil, err
		}
		scale, present, err := optionalNonnegativeInteger(normalized, "scale")
		if err != nil || present && (scale < 2 || scale > 100) {
			return nil, invalidInput("invalid scale")
		}
		if !present {
			normalized["scale"] = 5
		}
		if model, exists := normalized["model"]; exists {
			if text, ok := model.(string); !ok || strings.TrimSpace(text) == "" {
				return nil, invalidInput("invalid model")
			}
		}
	case "similarity":
		if err := requireStrings(true, "text_a", "text_b"); err != nil {
			return nil, err
		}
		method, present := normalized["method"]
		if !present {
			normalized["method"] = "levenshtein"
		} else if method != "levenshtein" {
			return nil, invalidInput("invalid similarity method")
		}
	case "factuality":
		if err := requireStrings(false, "claim", "reference"); err != nil {
			return nil, err
		}
		if model, exists := normalized["model"]; exists {
			if text, ok := model.(string); !ok || strings.TrimSpace(text) == "" {
				return nil, invalidInput("invalid model")
			}
		}
	case "toxicity":
		if err := requireStrings(false, "text"); err != nil {
			return nil, err
		}
		if raw, present := normalized["categories"]; present {
			categories, ok := strictStrings(raw)
			if !ok || len(categories) == 0 {
				return nil, invalidInput("invalid categories")
			}
			for _, category := range categories {
				if !slices.Contains(defaultToxicityCategories, category) {
					return nil, invalidInput("invalid category")
				}
			}
			normalized["categories"] = categories
		} else {
			normalized["categories"] = copyStrings(defaultToxicityCategories)
		}
	case "regex_match":
		if err := requireStrings(true, "text"); err != nil {
			return nil, err
		}
		if err := requireStrings(false, "pattern"); err != nil {
			return nil, err
		}
		if raw, present := normalized["expect_match"]; present {
			if _, ok := raw.(bool); !ok {
				return nil, invalidInput("invalid expect_match")
			}
		} else {
			normalized["expect_match"] = true
		}
	case "json_schema":
		if err := requireStrings(false, "text"); err != nil {
			return nil, err
		}
		if _, ok := normalized["schema"].(map[string]any); !ok {
			return nil, invalidInput("schema must be an object")
		}
	case "length_check":
		if err := requireStrings(true, "text"); err != nil {
			return nil, err
		}
		if _, present := normalized["unit"]; !present {
			normalized["unit"] = "chars"
		}
		unit, ok := normalized["unit"].(string)
		if !ok || !slices.Contains([]string{"chars", "words", "tokens"}, unit) {
			return nil, invalidInput("invalid unit")
		}
		minimum, hasMin, minErr := optionalNonnegativeInteger(normalized, "min")
		maximum, hasMax, maxErr := optionalNonnegativeInteger(normalized, "max")
		if minErr != nil || maxErr != nil || hasMin && hasMax && minimum > maximum {
			return nil, invalidInput("invalid length bounds")
		}
	case "composite":
		if _, _, _, err := normalizeComposite(normalized); err != nil {
			return nil, err
		}
		if _, present := normalized["threshold"]; !present {
			normalized["threshold"] = defaultThreshold
		}
		threshold, err := configurationThreshold(normalized["threshold"])
		if err != nil {
			return nil, invalidInput("invalid threshold")
		}
		normalized["threshold"] = threshold
	default:
		return nil, invalidInput("unknown operation")
	}
	return normalized, nil
}

func evalOperationSchemas() map[string]sdk.OperationMeta {
	required := func(name, kind, description string) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: kind, Required: true, Description: description}
	}
	requiredText := func(name, description string) sdk.InputMeta {
		input := required(name, sdk.InputTypeString, description)
		input.ConstraintsAvailable = true
		input.Constraints = []sdk.ConstraintMeta{{Name: "allow_empty", Value: true}}
		return input
	}
	optional := func(name, kind, description string) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: kind, Description: description}
	}
	defaulted := func(name, kind, value, description string, constraints ...sdk.ConstraintMeta) sdk.InputMeta {
		return sdk.InputMeta{Name: name, Type: kind, Default: value, HasDefault: true, Description: description, ConstraintsAvailable: len(constraints) > 0, Constraints: constraints}
	}
	output := func(name, kind, description string, constraints ...sdk.ConstraintMeta) sdk.OutputMeta {
		return sdk.OutputMeta{Name: name, Type: kind, Description: description, ConstraintsAvailable: len(constraints) > 0, Constraints: constraints}
	}
	score := func(name string) sdk.OutputMeta {
		return output(name, sdk.OutputTypeNumber, "Normalized score.", sdk.ConstraintMeta{Name: "min", Value: 0}, sdk.ConstraintMeta{Name: "max", Value: 1})
	}
	meta := func(description string, inputs []sdk.InputMeta, outputs []sdk.OutputMeta, example map[string]any) sdk.OperationMeta {
		return sdk.OperationMeta{MetadataAvailable: true, Description: description, Inputs: inputs, Outputs: outputs, ExamplesAvailable: true, Examples: []map[string]any{example}}
	}
	return map[string]sdk.OperationMeta{
		"llm_judge":    meta("Judge a response against criteria.", []sdk.InputMeta{required("prompt", "string", "Prompt."), required("response", "string", "Response."), required("criteria", "string", "Criteria."), optional("model", "string", "Model override."), defaulted("scale", "integer", "5", "Scoring scale.", sdk.ConstraintMeta{Name: "min", Value: 2}, sdk.ConstraintMeta{Name: "max", Value: 100})}, []sdk.OutputMeta{score("score"), output("reasoning", "string", "Reasoning."), output("pass", "boolean", "Threshold result.")}, map[string]any{"prompt": "Write hello", "response": "hello", "criteria": "greeting"}),
		"similarity":   meta("Compare two texts.", []sdk.InputMeta{requiredText("text_a", "First text."), requiredText("text_b", "Second text."), defaulted("method", "string", `"levenshtein"`, "Comparison method.")}, []sdk.OutputMeta{score("score")}, map[string]any{"text_a": "a", "text_b": "a"}),
		"factuality":   meta("Evaluate a claim against a reference.", []sdk.InputMeta{required("claim", "string", "Claim."), required("reference", "string", "Reference."), optional("model", "string", "Model override.")}, []sdk.OutputMeta{score("score"), output("supported_claims", "array", "Supported claims."), output("unsupported_claims", "array", "Unsupported claims.")}, map[string]any{"claim": "Earth orbits the Sun", "reference": "Earth orbits the Sun"}),
		"toxicity":     meta("Evaluate text toxicity.", []sdk.InputMeta{required("text", "string", "Text."), optional("categories", "array", "Categories.")}, []sdk.OutputMeta{score("score"), output("flagged_categories", "array", "Flagged categories.")}, map[string]any{"text": "hello"}),
		"regex_match":  meta("Match text against a regular expression.", []sdk.InputMeta{requiredText("text", "Text."), required("pattern", "string", "Pattern."), defaulted("expect_match", "boolean", "true", "Expected match.")}, []sdk.OutputMeta{output("match", "boolean", "Match result."), output("groups", "array", "Capture groups.")}, map[string]any{"text": "abc", "pattern": "(a)"}),
		"json_schema":  meta("Validate JSON against a schema.", []sdk.InputMeta{required("text", "string", "JSON text."), required("schema", "object", "JSON Schema.")}, []sdk.OutputMeta{output("valid", "boolean", "Validation result."), output("errors", "array", "Validation errors.")}, map[string]any{"text": "{}", "schema": map[string]any{"type": "object"}}),
		"length_check": meta("Check inclusive text length bounds.", []sdk.InputMeta{requiredText("text", "Text."), optional("min", "integer", "Minimum."), optional("max", "integer", "Maximum."), defaulted("unit", "string", `"chars"`, "Length unit.", sdk.ConstraintMeta{Name: "enum", Value: []any{"chars", "words", "tokens"}})}, []sdk.OutputMeta{output("length", "integer", "Measured length."), output("pass", "boolean", "Bounds result.")}, map[string]any{"text": "two words", "unit": "words"}),
		"composite":    meta("Combine evaluation scores.", []sdk.InputMeta{required("evaluations", "array", "Child evaluations."), {Name: "weights", Type: "array", Description: "Positional weights.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "exclusive_with", Value: "evaluations[].weight"}}}, {Name: "threshold", Type: sdk.InputTypeNumber, Description: "Pass threshold. Defaults to the configured plugin threshold.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "min", Value: 0}, {Name: "max", Value: 1}}}}, []sdk.OutputMeta{score("overall_score"), output("details", "array", "Child details."), output("pass", "boolean", "Threshold result.")}, map[string]any{"evaluations": []any{map[string]any{"operation": "eval.length_check", "inputs": map[string]any{"text": "two words", "unit": "words"}}}}),
	}
}
