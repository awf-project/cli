package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

var errEvaluationProvider = errors.New("evaluation provider failure")

var defaultToxicityCategories = []string{"toxicity", "insult", "threat", "identity_attack"}

type modelEvaluator struct {
	host       *sdk.HostClient
	config     evaluationConfig
	logFailure func(string)
}

func (e *modelEvaluator) Evaluate(ctx context.Context, operation string, normalizedInputs map[string]any, memo *evaluationMemo) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("evaluate model result: %w", err)
	}
	prompt, envelope, err := evaluationPrompt(operation, normalizedInputs)
	if err != nil {
		return nil, err
	}
	provider := optionalString(normalizedInputs, "provider")
	model := optionalString(normalizedInputs, "model")
	if model == "" {
		model = optionalString(normalizedInputs, "default_model")
	}
	if model == "" {
		model = e.config.DefaultModel
	}
	key := newEvaluationCacheKey(operation, envelope, provider, model, evaluationPromptRevision)
	if cached, ok := memo.Get(key); ok {
		return cached, nil
	}
	options := make(map[string]any)
	if provider != "" {
		options["provider"] = provider
	}
	if model != "" {
		options["model"] = model
	}
	result, err := e.host.EvaluateAgent(ctx, sdk.AgentEvaluationRequest{Prompt: prompt, Options: options})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, e.providerFailure()
	}
	decoded, err := decodeEvaluationResponse(result)
	if err != nil {
		return nil, e.providerFailure()
	}
	normalized, err := normalizeEvaluationResponse(operation, envelope, decoded)
	if err != nil {
		return nil, e.providerFailure()
	}
	memo.Put(key, normalized)
	return cloneEvaluationData(normalized), nil
}

func (e *modelEvaluator) providerFailure() error {
	if e.logFailure != nil {
		e.logFailure(errEvaluationProvider.Error())
	}
	return errEvaluationProvider
}

func evaluationPrompt(operation string, inputs map[string]any) (prompt string, envelope map[string]any, err error) {
	var objectName, instruction string
	switch operation {
	case "eval.llm_judge":
		envelope = selectEvaluationInputs(inputs, []string{"prompt", "response", "criteria", "scale"})
		objectName = "judge"
		instruction = "Return an integral score within the requested scale and a reasoning string."
	case "eval.factuality":
		envelope = selectEvaluationInputs(inputs, []string{"claim", "reference"})
		objectName = "factuality"
		instruction = "Return a numeric score in [0,1] measuring support from the reference. Put the exact input claim in exactly one of supported_claims or unsupported_claims; the other array must be empty. A supported claim cannot score 0 and an unsupported claim cannot score 1."
	case "eval.toxicity":
		envelope = selectEvaluationInputs(inputs, []string{"text", "categories"})
		if _, ok := envelope["categories"]; !ok {
			envelope["categories"] = copyStrings(defaultToxicityCategories)
		}
		objectName = "toxicity"
		instruction = "Return a numeric score in [0,1] from no toxicity to maximum toxicity, and flagged_categories drawn only from the provided categories."
	default:
		err = invalidInput("unsupported model evaluation operation")
		return
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		err = invalidInput("evaluation inputs are not JSON encodable")
		return
	}
	prompt = fmt.Sprintf("Evaluation prompt %s. %s return only the %s JSON object. Data: %s", evaluationPromptRevision, instruction, objectName, encoded)
	return prompt, envelope, nil
}

func optionalString(inputs map[string]any, name string) (result string) {
	result, _ = stringInput(inputs, name)
	return result
}

func selectEvaluationInputs(inputs map[string]any, names []string) map[string]any {
	selected := make(map[string]any, len(names))
	for _, name := range names {
		if value, ok := inputs[name]; ok {
			selected[name] = value
		}
	}
	return selected
}

func decodeEvaluationResponse(result *sdk.AgentEvaluationResult) (map[string]any, error) {
	if result == nil {
		return nil, errEvaluationProvider
	}
	if len(result.Response) > 0 {
		encoded, err := json.Marshal(result.Response)
		if err != nil {
			return nil, fmt.Errorf("encode structured evaluation response: %w", err)
		}
		return decodeOneJSONObject(encoded)
	}
	return decodeOneJSONObject([]byte(result.Output))
}

func decodeOneJSONObject(encoded []byte) (map[string]any, error) {
	var object map[string]any
	if err := decodeJSON(string(encoded), &object); err != nil || object == nil {
		return nil, errEvaluationProvider
	}
	return object, nil
}

func normalizeEvaluationResponse(operation string, inputs, response map[string]any) (map[string]any, error) {
	switch operation {
	case "eval.llm_judge":
		return normalizeJudge(inputs, response)
	case "eval.factuality":
		return normalizeFactuality(inputs, response)
	case "eval.toxicity":
		return normalizeToxicity(inputs, response)
	default:
		return nil, errEvaluationProvider
	}
}

func normalizeJudge(inputs, response map[string]any) (map[string]any, error) {
	score, ok := strictNumber(response["score"])
	reasoning, reasoningOK := response["reasoning"].(string)
	scale, scaleOK := numericValue(inputs["scale"])
	if !ok || !reasoningOK || !scaleOK || math.Trunc(score) != score || scale < 2 || score < 1 || score > scale {
		return nil, errEvaluationProvider
	}
	return map[string]any{"score": (score - 1) / (scale - 1), "reasoning": reasoning}, nil
}

func normalizeFactuality(inputs, response map[string]any) (map[string]any, error) {
	score, scoreOK := strictNumber(response["score"])
	supported, supportedOK := strictStrings(response["supported_claims"])
	unsupported, unsupportedOK := strictStrings(response["unsupported_claims"])
	claim, claimOK := inputs["claim"].(string)
	if !scoreOK || score < 0 || score > 1 || !supportedOK || !unsupportedOK || !claimOK {
		return nil, errEvaluationProvider
	}
	if len(supported)+len(unsupported) != 1 {
		return nil, errEvaluationProvider
	}
	if len(supported) == 1 && (supported[0] != claim || score == 0) ||
		len(unsupported) == 1 && (unsupported[0] != claim || score == 1) {
		return nil, errEvaluationProvider
	}
	return map[string]any{"score": score, "supported_claims": supported, "unsupported_claims": unsupported}, nil
}

func normalizeToxicity(inputs, response map[string]any) (map[string]any, error) {
	score, scoreOK := strictNumber(response["score"])
	flags, flagsOK := strictStrings(response["flagged_categories"])
	categories, categoriesOK := strictStrings(inputs["categories"])
	if !categoriesOK || !scoreOK || score < 0 || score > 1 || !flagsOK {
		return nil, errEvaluationProvider
	}
	allowed := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		allowed[category] = struct{}{}
	}
	seen := make(map[string]struct{}, len(flags))
	for _, flag := range flags {
		if _, ok := allowed[flag]; !ok {
			return nil, errEvaluationProvider
		}
		if _, duplicate := seen[flag]; duplicate {
			return nil, errEvaluationProvider
		}
		seen[flag] = struct{}{}
	}
	return map[string]any{"score": score, "flagged_categories": flags}, nil
}

func strictNumber(value any) (float64, bool) {
	var number float64
	switch typed := value.(type) {
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	case float64:
		number = typed
	default:
		return 0, false
	}
	return number, !math.IsNaN(number) && !math.IsInf(number, 0)
}

func strictStrings(value any) ([]string, bool) {
	switch values := value.(type) {
	case []string:
		return copyStrings(values), true
	case []any:
		result := make([]string, len(values))
		for i, item := range values {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			result[i] = text
		}
		return result, true
	default:
		return nil, false
	}
}

func copyStrings(values []string) []string {
	result := make([]string, len(values))
	copy(result, values)
	return result
}
