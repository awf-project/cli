package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateComposite_ComputesWeightedScoreInInputOrder(t *testing.T) {
	t.Parallel()

	children := []compositeChild{
		{Operation: "eval.llm_judge", Inputs: map[string]any{"id": "judge"}},
		{Operation: "eval.similarity", Inputs: map[string]any{"id": "similarity"}},
		{Operation: "eval.factuality", Inputs: map[string]any{"id": "factuality"}},
		{Operation: "eval.toxicity", Inputs: map[string]any{"id": "toxicity"}},
		{Operation: "eval.regex_match", Inputs: map[string]any{"id": "regex"}},
		{Operation: "eval.json_schema", Inputs: map[string]any{"id": "schema"}},
		{Operation: "eval.length_check", Inputs: map[string]any{"id": "length"}},
	}
	called := make([]string, 0, len(children))
	dispatch := func(_ context.Context, operation string, inputs map[string]any) (map[string]any, error) {
		called = append(called, inputs["id"].(string))
		switch operation {
		case "eval.llm_judge":
			return map[string]any{"score": 0.8}, nil
		case "eval.similarity":
			return map[string]any{"score": 0.6}, nil
		case "eval.factuality":
			return map[string]any{"score": 0.4}, nil
		case "eval.toxicity":
			return map[string]any{"score": 0.25}, nil
		case "eval.regex_match":
			return map[string]any{"match": true}, nil
		case "eval.json_schema":
			return map[string]any{"valid": false}, nil
		case "eval.length_check":
			return map[string]any{"pass": true}, nil
		default:
			return nil, fmt.Errorf("unexpected operation %q", operation)
		}
	}

	got, err := evaluateComposite(t.Context(), children, []float64{2, 2, 2, 2, 2, 2, 2}, 0.6, dispatch)
	require.NoError(t, err)
	assert.Equal(t, []string{"judge", "similarity", "factuality", "toxicity", "regex", "schema", "length"}, called)
	assert.InDelta(t, 0.65, got["overall_score"], 0.000001)
	assert.Equal(t, true, got["pass"])
	assert.Equal(t, []map[string]any{
		{"operation": "eval.llm_judge", "score": 0.8, "weight": 1.0 / 7},
		{"operation": "eval.similarity", "score": 0.6, "weight": 1.0 / 7},
		{"operation": "eval.factuality", "score": 0.4, "weight": 1.0 / 7},
		{"operation": "eval.toxicity", "score": 0.75, "weight": 1.0 / 7},
		{"operation": "eval.regex_match", "score": 1.0, "weight": 1.0 / 7},
		{"operation": "eval.json_schema", "score": 0.0, "weight": 1.0 / 7},
		{"operation": "eval.length_check", "score": 1.0, "weight": 1.0 / 7},
	}, got["details"])

	t.Run("omitted weights are equal", func(t *testing.T) {
		got, err := evaluateComposite(t.Context(), children[:2], nil, 0.5, dispatch)
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{
			{"operation": "eval.llm_judge", "score": 0.8, "weight": 0.5},
			{"operation": "eval.similarity", "score": 0.6, "weight": 0.5},
		}, got["details"])
	})

	t.Run("deterministic entry point accepts each weight form", func(t *testing.T) {
		tests := []struct {
			name   string
			inputs map[string]any
			weight float64
		}{
			{
				name: "positional weights",
				inputs: map[string]any{
					"evaluations": []any{validEvaluationChild()},
					"weights":     []any{2},
				},
				weight: 1,
			},
			{
				name: "inline weights",
				inputs: map[string]any{
					"evaluations": []any{map[string]any{
						"operation": "eval.similarity",
						"inputs":    map[string]any{"text_a": "a", "text_b": "a"},
						"weight":    2,
					}},
				},
				weight: 1,
			},
			{
				name: "omitted weights",
				inputs: map[string]any{
					"evaluations": []any{validEvaluationChild(), validEvaluationChild()},
				},
				weight: 0.5,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := evaluateDeterministic(t.Context(), "eval.composite", tt.inputs)
				require.NoError(t, err)
				details, ok := got["details"].([]map[string]any)
				require.True(t, ok)
				require.NotEmpty(t, details)
				for _, detail := range details {
					assert.Equal(t, tt.weight, detail["weight"])
				}
			})
		}
	})

	t.Run("child failure aborts without partial data and preserves classification", func(t *testing.T) {
		tests := []struct {
			name string
			err  error
		}{
			{name: "provider failure", err: errors.New("provider failed")},
			{name: "invalid input", err: errInvalidEvaluationInput},
			{name: "canceled", err: context.Canceled},
			{name: "deadline exceeded", err: context.DeadlineExceeded},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := evaluateComposite(t.Context(), children[:2], []float64{0.5, 0.5}, 0.5, func(_ context.Context, _ string, inputs map[string]any) (map[string]any, error) {
					if inputs["id"] == "similarity" {
						return nil, tt.err
					}
					return map[string]any{"score": 1.0}, nil
				})
				assert.Nil(t, got)
				assert.ErrorIs(t, err, tt.err)
			})
		}
	})
}

func TestEvaluateComposite_AppliesInclusiveThreshold(t *testing.T) {
	t.Parallel()

	dispatch := func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"score": 0.7}, nil
	}
	got, err := evaluateComposite(t.Context(), []compositeChild{{Operation: "eval.similarity"}}, []float64{1}, 0.7, dispatch)
	require.NoError(t, err)
	assert.Equal(t, true, got["pass"])
}

func TestEvaluateComposite_ScoresExpectedNonMatchesAtPerfectThreshold(t *testing.T) {
	t.Parallel()
	children := make([]compositeChild, 10)
	for i := range children {
		children[i] = compositeChild{Operation: "eval.regex_match", Inputs: map[string]any{
			"text": "safe", "pattern": "forbidden", "expect_match": false,
		}}
	}
	result, err := evaluateComposite(t.Context(), children, nil, 1, evaluateDeterministic)
	require.NoError(t, err)
	assert.Equal(t, 1.0, result["overall_score"])
	assert.Equal(t, true, result["pass"])
}

func TestEvaluateComposite_RejectsMismatchedWeights(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		inputs map[string]any
	}{
		{name: "positional length mismatch", inputs: map[string]any{"evaluations": []any{validEvaluationChild(), validEvaluationChild()}, "weights": []any{1}}},
		{name: "both weight forms", inputs: map[string]any{"evaluations": []any{map[string]any{"operation": "eval.similarity", "inputs": map[string]any{"text_a": "a", "text_b": "a"}, "weight": 1}}, "weights": []any{1}}},
		{name: "partial inline weights", inputs: map[string]any{"evaluations": []any{map[string]any{"operation": "eval.similarity", "inputs": map[string]any{"text_a": "a", "text_b": "a"}, "weight": 1}, validEvaluationChild()}}},
		{name: "unknown operation", inputs: map[string]any{"evaluations": []any{map[string]any{"operation": "not.eval", "inputs": map[string]any{}}}}},
		{name: "negative weight", inputs: map[string]any{"evaluations": []any{validEvaluationChild()}, "weights": []any{-1}}},
		{name: "non finite weight", inputs: map[string]any{"evaluations": []any{validEvaluationChild()}, "weights": []any{math.Inf(1)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.composite", tt.inputs)
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errInvalidEvaluationInput)
		})
	}
}

func TestEvaluateComposite_RejectsZeroTotalWeight(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.composite", map[string]any{
		"evaluations": []any{validEvaluationChild()},
		"weights":     []any{0},
	})
	assert.Nil(t, got)
	assert.ErrorIs(t, err, errInvalidEvaluationInput)
}

func TestEvaluateComposite_RejectsRecursiveComposite(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		inputs map[string]any
	}{
		{name: "nested composite", inputs: map[string]any{"evaluations": []any{map[string]any{"operation": "eval.composite", "inputs": map[string]any{}}}}},
		{name: "bounded dispatch", inputs: map[string]any{"evaluations": repeatedEvaluationInputs(101)}},
		{name: "aggregate input too large", inputs: map[string]any{"evaluations": []any{map[string]any{"operation": "eval.similarity", "inputs": map[string]any{"text_a": strings.Repeat("x", 1<<20+1), "text_b": ""}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.composite", tt.inputs)
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errInvalidEvaluationInput)
		})
	}
}

func validEvaluationChild() map[string]any {
	return map[string]any{"operation": "eval.similarity", "inputs": map[string]any{"text_a": "a", "text_b": "a"}}
}

func repeatedEvaluationInputs(count int) []any {
	children := make([]any, count)
	for i := range children {
		children[i] = validEvaluationChild()
	}
	return children
}
