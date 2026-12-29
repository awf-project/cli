package eval

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateSimilarity_NormalizesRuneAwareDistance(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.similarity", map[string]any{
		"text_a": "café",
		"text_b": "cafe",
	})
	require.NoError(t, err)
	assert.InDelta(t, 0.75, got["score"], 0.000001)
}

func TestEvaluateSimilarity_RejectsExcessiveComparisons(t *testing.T) {
	t.Parallel()
	_, err := evaluateDeterministic(t.Context(), "eval.similarity", map[string]any{
		"text_a": strings.Repeat("a", 30_000),
		"text_b": strings.Repeat("b", 30_000),
	})
	require.ErrorIs(t, err, errInvalidEvaluationInput)
}

func TestEvaluateSimilarity_HandlesTwoEmptyTexts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		inputs  map[string]any
		wantErr bool
		want    float64
	}{
		{name: "two empty texts", inputs: map[string]any{"text_a": "", "text_b": ""}, want: 1},
		{name: "malformed input", inputs: map[string]any{"text_a": "only one text"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.similarity", tt.inputs)
			if tt.wantErr {
				assert.Nil(t, got)
				assert.ErrorIs(t, err, errInvalidEvaluationInput)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got["score"])
		})
	}
}

func TestEvaluateRegex_ReportsMatchAndCaptureGroups(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		inputs     map[string]any
		wantMatch  bool
		wantGroups []string
	}{
		{
			name: "matching input",
			inputs: map[string]any{
				"text":         "release-42",
				"pattern":      `release-(\d+)`,
				"expect_match": true,
			},
			wantMatch:  true,
			wantGroups: []string{"42"},
		},
		{
			name: "non-match remains false when expected",
			inputs: map[string]any{
				"text":         "x",
				"pattern":      "y",
				"expect_match": false,
			},
			wantMatch:  false,
			wantGroups: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.regex_match", tt.inputs)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMatch, got["match"])
			assert.Equal(t, tt.wantGroups, got["groups"])
		})
	}
}

func TestEvaluateRegex_RejectsInvalidPattern(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.regex_match", map[string]any{"text": "anything", "pattern": "["})
	assert.Nil(t, got)
	assert.ErrorIs(t, err, errInvalidEvaluationInput)
}

func TestEvaluateJSONSchema_ReportsStructuralErrors(t *testing.T) {
	t.Parallel()

	secret := "schema-secret-must-not-leak" //nolint:gosec // Controlled sentinel verifies schema content is not disclosed.
	got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{
		"schema": `{"type":"object","required":["name","age"],"properties":{"name":{"type":"string"},"age":{"type":"integer"}},"description":"` + secret + `"}`,
		"text":   `{"name":7}`,
	})
	require.NoError(t, err)
	assert.Equal(t, false, got["valid"])
	errors, ok := got["errors"].([]string)
	require.True(t, ok)
	require.NotEmpty(t, errors)
	assert.True(t, strings.HasPrefix(errors[0], "/:"), "root failures must use the root JSON pointer")
	for i, message := range errors {
		if i > 0 {
			assert.LessOrEqual(t, schemaErrorSortKey(errors[i-1]), schemaErrorSortKey(message))
		}
		assert.NotContains(t, message, secret)
		assert.NotContains(t, message, "file:")
		assert.NotContains(t, message, "http")
	}
}

func TestEvaluateJSONSchema_UsesDraftSevenSemantics(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{
		"schema": `{"$schema":"http://json-schema.org/draft-07/schema#","type":"number","exclusiveMinimum":5}`,
		"text":   `5`,
	})
	require.NoError(t, err)
	assert.Equal(t, false, got["valid"])
}

func TestEvaluateJSONSchema_RejectsIncompatibleDeclaredDraft(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{
		"schema": `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"string"}`,
		"text":   `"value"`,
	})
	assert.Nil(t, got)
	assert.ErrorIs(t, err, errInvalidEvaluationInput)
}

func TestEvaluateJSONSchema_RejectsRemoteReferences(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{
		"schema": `{"$ref":"https://example.invalid/schema.json"}`,
		"text":   `{}`,
	})
	assert.Nil(t, got)
	assert.ErrorIs(t, err, errInvalidEvaluationInput)
}

func TestEvaluateJSONSchema_RejectsMalformedSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		schema string
		text   string
	}{
		{name: "malformed schema", schema: "{", text: "{}"},
		{name: "oversized schema", schema: strings.Repeat("x", 1<<20+1), text: "{}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{"schema": tt.schema, "text": tt.text})
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errInvalidEvaluationInput)
		})
	}
}

func TestEvaluateJSONSchema_RejectsMalformedInstance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
	}{
		{name: "malformed instance", text: "{"},
		{name: "oversized instance", text: strings.Repeat("x", 1<<20+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateDeterministic(t.Context(), "eval.json_schema", map[string]any{"schema": "{}", "text": tt.text})
			assert.Nil(t, got)
			assert.ErrorIs(t, err, errInvalidEvaluationInput)
		})
	}
}

func TestEvaluateLengthAppliesInclusiveBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		min  any
		max  any
		pass bool
	}{
		{name: "minimum boundary", text: "one two", min: 2, pass: true},
		{name: "maximum boundary", text: "one two", max: 2, pass: true},
		{name: "outside maximum", text: "one two three", max: 2, pass: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputs := map[string]any{"text": tt.text, "unit": "words"}
			if tt.min != nil {
				inputs["min"] = tt.min
			}
			if tt.max != nil {
				inputs["max"] = tt.max
			}
			got, err := evaluateDeterministic(t.Context(), "eval.length_check", inputs)
			require.NoError(t, err)
			assert.Equal(t, tt.pass, got["pass"])
		})
	}
}

func TestEvaluateLengthCountsUnicodeCharacters(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.length_check", map[string]any{"text": "aé🙂", "unit": "chars"})
	require.NoError(t, err)
	assert.Equal(t, 3, got["length"])
}

func TestEvaluateLengthCountsApproximateTokens(t *testing.T) {
	t.Parallel()

	got, err := evaluateDeterministic(t.Context(), "eval.length_check", map[string]any{"text": "eight888", "unit": "tokens"})
	require.NoError(t, err)
	assert.Equal(t, 2, got["length"])
}

func schemaErrorSortKey(message string) string {
	pointer, detail, found := strings.Cut(message, ": ")
	if !found {
		return message
	}
	return pointer + "\x00" + detail
}
