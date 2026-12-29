package eval

import (
	"context"
	"encoding/json"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

func TestEvaluationCache_ReusesEquivalentEffectiveRequest(t *testing.T) {
	var calls atomic.Int32
	harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		calls.Add(1)
		return &pluginv1.EvaluateAgentResponse{Output: `{"score":3,"reasoning":"ok"}`}, nil
	})
	inputs := map[string]any{"prompt": "p", "response": "r", "criteria": "c", "scale": 5}
	first, err := harness.evaluate(t, context.Background(), "eval.llm_judge", cloneTestMap(t, inputs))
	require.NoError(t, err)
	require.True(t, first.GetSuccess(), first.GetError())
	second, err := harness.evaluate(t, context.Background(), "eval.llm_judge", cloneTestMap(t, inputs))
	require.NoError(t, err)
	require.True(t, second.GetSuccess(), second.GetError())
	assert.Equal(t, int32(1), calls.Load())
}

func TestEvaluationCache_SeparatesPromptAndModelRevisions(t *testing.T) {
	baseInputs := map[string]any{"prompt": "a|b", "response": "c", "criteria": "d", "scale": 5}
	baseKey := newEvaluationCacheKey("eval.llm_judge", baseInputs, "provider-a", "model-v1", "v1")
	assert.Regexp(t, regexp.MustCompile(`^[a-f0-9]{64}$`), string(baseKey))
	for _, sensitive := range []string{"a|b", "credential-secret", "provider-a", "model-v1"} {
		assert.NotContains(t, string(baseKey), sensitive)
	}

	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		provider  string
		model     string
		revision  string
	}{
		{
			name:      "naive delimiter collision tuple",
			operation: "eval.llm_judge",
			inputs:    map[string]any{"prompt": "a", "response": "b|c", "criteria": "d", "scale": 5},
			provider:  "provider-a",
			model:     "model-v1",
			revision:  "v1",
		},
		{name: "different model", operation: "eval.llm_judge", inputs: baseInputs, provider: "provider-a", model: "model-v2", revision: "v1"},
		{name: "different provider", operation: "eval.llm_judge", inputs: baseInputs, provider: "provider-b", model: "model-v1", revision: "v1"},
		{name: "different operation", operation: "eval.factuality", inputs: baseInputs, provider: "provider-a", model: "model-v1", revision: "v1"},
		{name: "different prompt revision", operation: "eval.llm_judge", inputs: baseInputs, provider: "provider-a", model: "model-v1", revision: "v2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := newEvaluationCacheKey(tt.operation, tt.inputs, tt.provider, tt.model, tt.revision)
			assert.NotEqual(t, baseKey, key)
		})
	}

	var calls atomic.Int32
	harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		call := calls.Add(1)
		return &pluginv1.EvaluateAgentResponse{Output: []string{
			`{"score":1,"reasoning":"first"}`,
			`{"score":2,"reasoning":"second"}`,
			`{"score":3,"reasoning":"third"}`,
		}[call-1]}, nil
	})
	requests := []map[string]any{
		{"prompt": "a|b", "response": "c", "criteria": "d", "scale": 5, "model": "model-v1"},
		{"prompt": "a", "response": "b|c", "criteria": "d", "scale": 5, "model": "model-v1"},
		{"prompt": "a|b", "response": "c", "criteria": "d", "scale": 5, "model": "model-v2"},
	}
	for _, inputs := range requests {
		response, err := harness.evaluate(t, context.Background(), "eval.llm_judge", inputs)
		require.NoError(t, err)
		require.True(t, response.GetSuccess(), response.GetError())
	}
	assert.Equal(t, int32(len(requests)), calls.Load()) //nolint:gosec // Fixed test fixture length is safely representable as int32.
}

func TestEvaluationCache_DoesNotStoreFailures(t *testing.T) {
	var calls atomic.Int32
	harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		if calls.Add(1) == 1 {
			return &pluginv1.EvaluateAgentResponse{Output: `{"score":"invalid","reasoning":"bad"}`}, nil
		}
		return &pluginv1.EvaluateAgentResponse{Output: `{"score":5,"reasoning":"recovered"}`}, nil
	})
	inputs := map[string]any{"prompt": "p", "response": "r", "criteria": "c", "scale": 5}
	failed, err := harness.evaluate(t, context.Background(), "eval.llm_judge", cloneTestMap(t, inputs))
	require.NoError(t, err)
	assert.False(t, failed.GetSuccess())
	recovered, err := harness.evaluate(t, context.Background(), "eval.llm_judge", cloneTestMap(t, inputs))
	require.NoError(t, err)
	require.True(t, recovered.GetSuccess(), recovered.GetError())
	assert.Equal(t, int32(2), calls.Load())
}

func TestEvaluationCache_ReturnsMutationIsolatedResults(t *testing.T) {
	memo := newEvaluationMemo()
	key := evaluationCacheKey("opaque-digest")
	original := map[string]any{
		"score":  0.5,
		"nested": map[string]any{"reason": "original"},
		"flags":  []any{"insult"},
	}
	memo.Put(key, original)
	original["score"] = 1.0
	original["nested"].(map[string]any)["reason"] = "caller mutation"
	original["flags"].([]any)[0] = "threat"

	first, ok := memo.Get(key)
	require.True(t, ok)
	assert.Equal(t, float64(0.5), first["score"])
	assert.Equal(t, "original", first["nested"].(map[string]any)["reason"])
	assert.Equal(t, "insult", first["flags"].([]any)[0])
	first["nested"].(map[string]any)["reason"] = "returned mutation"

	second, ok := memo.Get(key)
	require.True(t, ok)
	assert.Equal(t, "original", second["nested"].(map[string]any)["reason"])
}

func cloneTestMap(t *testing.T, input map[string]any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(input)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal(encoded, &result))
	return result
}

func TestScalarEvaluationCache_ReusesSuccessWithoutSharingResultMap(t *testing.T) {
	plugin := NewEvalPlugin()
	inputs := map[string]any{"text": "two words", "unit": "words"}
	first, err := plugin.HandleOperation(t.Context(), "length_check", inputs)
	require.NoError(t, err)
	require.Len(t, plugin.scalarCache.entries, 1)
	first.Data["length"] = 99
	second, err := plugin.HandleOperation(t.Context(), "length_check", inputs)
	require.NoError(t, err)
	assert.Equal(t, 2, second.Data["length"])
	assert.Len(t, plugin.scalarCache.entries, 1)
}
