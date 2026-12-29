package eval

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

const maxCompositeChildren = 32

func evaluateComposite(
	ctx context.Context,
	children []compositeChild,
	weights []float64,
	threshold float64,
	dispatch compositeChildDispatcher,
) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(errors.New("composite evaluation canceled"), err)
	}
	if len(children) == 0 || len(children) > maxCompositeChildren || dispatch == nil {
		return nil, invalidInput("invalid composite children")
	}
	normalized, err := normalizeWeights(len(children), weights)
	if err != nil {
		return nil, err
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1 {
		return nil, invalidInput("threshold must be between zero and one")
	}

	details := make([]map[string]any, 0, len(children))
	overall := 0.0
	totalWeight := 0.0
	for i, child := range children {
		if !isCompositeChildOperation(child.Operation) {
			return nil, invalidInput("invalid composite child operation")
		}
		data, dispatchErr := dispatch(ctx, child.Operation, child.Inputs)
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		score, scoreErr := compositeScore(child.Operation, child.Inputs, data)
		if scoreErr != nil {
			return nil, scoreErr
		}
		overall += score * normalized[i]
		totalWeight += normalized[i]
		details = append(details, map[string]any{"operation": child.Operation, "score": score, "weight": normalized[i]})
	}
	overall /= totalWeight
	return map[string]any{"overall_score": overall, "pass": overall >= threshold, "details": details}, nil
}

func normalizeComposite(inputs map[string]any) (children []compositeChild, weights []float64, threshold float64, err error) {
	encoded, err := json.Marshal(inputs)
	if err != nil || len(encoded) > maxEvaluationInputBytes {
		err = invalidInput("composite input exceeds limit")
		return
	}
	rawChildren, ok := inputs["evaluations"].([]any)
	if !ok || len(rawChildren) == 0 || len(rawChildren) > maxCompositeChildren {
		err = invalidInput("evaluations must contain one to 32 entries")
		return
	}
	children = make([]compositeChild, len(rawChildren))
	inlineWeights := make([]float64, len(rawChildren))
	inlineCount := 0
	for i, rawChild := range rawChildren {
		childMap, valid := rawChild.(map[string]any)
		if !valid {
			err = invalidInput("evaluation child must be an object")
			return
		}
		operation, operationOK := stringInput(childMap, "operation")
		childInputs, inputsOK := childMap["inputs"].(map[string]any)
		if !operationOK || !inputsOK || !isCompositeChildOperation(operation) {
			err = invalidInput("invalid evaluation child")
			return
		}
		children[i] = compositeChild{Operation: operation, Inputs: childInputs}
		if rawWeight, exists := childMap["weight"]; exists {
			weight, weightOK := numericValue(rawWeight)
			if !weightOK {
				err = invalidInput("inline weight must be numeric")
				return
			}
			inlineWeights[i] = weight
			inlineCount++
		}
	}

	weights, positionalPresent, err := positionalWeights(inputs)
	if err != nil || inlineCount > 0 && (positionalPresent || inlineCount != len(children)) {
		err = invalidInput("composite weight forms are inconsistent")
		return
	}
	if inlineCount == len(children) {
		weights = inlineWeights
	} else if positionalPresent && len(weights) != len(children) {
		err = invalidInput("weights length must match evaluations")
		return
	}
	if rawThreshold, exists := inputs["threshold"]; exists {
		var thresholdOK bool
		threshold, thresholdOK = numericValue(rawThreshold)
		if text, isString := rawThreshold.(string); isString {
			threshold, err = strconv.ParseFloat(strings.TrimSpace(text), 64)
			thresholdOK = err == nil
		}
		if !thresholdOK {
			err = invalidInput("threshold must be numeric")
			return
		}
	}
	return children, weights, threshold, nil
}

func positionalWeights(inputs map[string]any) (weights []float64, present bool, err error) {
	raw, exists := inputs["weights"]
	if !exists {
		return nil, false, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, true, invalidInput("weights must be an array")
	}
	weights = make([]float64, len(items))
	for i, item := range items {
		weight, valid := numericValue(item)
		if !valid {
			return nil, true, invalidInput("weight must be numeric")
		}
		weights[i] = weight
	}
	return weights, true, nil
}

func normalizeWeights(count int, weights []float64) ([]float64, error) {
	if len(weights) == 0 {
		equal := 1 / float64(count)
		result := make([]float64, count)
		for i := range result {
			result[i] = equal
		}
		return result, nil
	}
	if len(weights) != count {
		return nil, invalidInput("weights length must match children")
	}
	total := 0.0
	for _, weight := range weights {
		if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
			return nil, invalidInput("weights must be finite and nonnegative")
		}
		total += weight
	}
	if total <= 0 || math.IsInf(total, 0) {
		return nil, invalidInput("weights must have a positive finite total")
	}
	result := make([]float64, len(weights))
	for i, weight := range weights {
		result[i] = weight / total
	}
	return result, nil
}

func compositeScore(operation string, inputs, data map[string]any) (float64, error) {
	var score float64
	switch operation {
	case "eval.llm_judge", "eval.similarity", "eval.factuality", "eval.toxicity":
		var ok bool
		score, ok = numericValue(data["score"])
		if !ok {
			return 0, invalidInput("child score is missing")
		}
		if operation == "eval.toxicity" {
			score = 1 - score
		}
	case "eval.regex_match":
		matched, ok := data["match"].(bool)
		if !ok {
			return 0, invalidInput("child match is missing")
		}
		expected, explicit := inputs["expect_match"].(bool)
		return boolScore(matched == (!explicit || expected))
	case "eval.json_schema":
		return boolScore(data["valid"])
	case "eval.length_check":
		return boolScore(data["pass"])
	default:
		return 0, invalidInput("unsupported composite child")
	}
	if math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 1 {
		return 0, invalidInput("child score must be between zero and one")
	}
	return score, nil
}

func boolScore(value any) (float64, error) {
	result, ok := value.(bool)
	if !ok {
		return 0, invalidInput("child boolean result is missing")
	}
	if result {
		return 1, nil
	}
	return 0, nil
}

func isCompositeChildOperation(operation string) bool {
	switch operation {
	case "eval.llm_judge", "eval.similarity", "eval.factuality", "eval.toxicity", "eval.regex_match", "eval.json_schema", "eval.length_check":
		return true
	default:
		return false
	}
}
