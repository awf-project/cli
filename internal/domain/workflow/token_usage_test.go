package workflow

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTokenUsagePreservesPresenceAndExplicitZero(t *testing.T) {
	tokenUsageType := reflect.TypeOf(TokenUsage{})
	expectedFields := []struct {
		name   string
		typeOf reflect.Type
	}{
		{name: "Input", typeOf: reflect.TypeFor[*int]()},
		{name: "Output", typeOf: reflect.TypeFor[*int]()},
		{name: "CachedInput", typeOf: reflect.TypeFor[*int]()},
		{name: "Total", typeOf: reflect.TypeFor[*int]()},
		{name: "Estimated", typeOf: reflect.TypeFor[bool]()},
	}
	if assert.Equal(t, len(expectedFields), tokenUsageType.NumField()) {
		for index, expected := range expectedFields {
			field := tokenUsageType.Field(index)
			assert.Equal(t, expected.name, field.Name)
			assert.Equal(t, expected.typeOf, field.Type)
		}
	}

	count := func(value int) *int { return &value }
	tests := []struct {
		name      string
		parts     []TokenUsage
		want      TokenUsage
		wantKnown bool
	}{
		{
			name:  "missing",
			parts: []TokenUsage{{Estimated: true}},
			want:  TokenUsage{},
		},
		{
			name: "explicit zero",
			parts: []TokenUsage{{
				Input:       count(0),
				Output:      count(0),
				CachedInput: count(0),
				Total:       count(0),
			}},
			want: TokenUsage{
				Input:       count(0),
				Output:      count(0),
				CachedInput: count(0),
				Total:       count(0),
			},
			wantKnown: true,
		},
		{
			name:      "output explicit zero is known",
			parts:     []TokenUsage{{Output: count(0)}},
			want:      TokenUsage{Output: count(0)},
			wantKnown: true,
		},
		{
			name:      "cached input explicit zero is known",
			parts:     []TokenUsage{{CachedInput: count(0)}},
			want:      TokenUsage{CachedInput: count(0)},
			wantKnown: true,
		},
		{
			name:      "total explicit zero is known",
			parts:     []TokenUsage{{Total: count(0)}},
			want:      TokenUsage{Total: count(0)},
			wantKnown: true,
		},
		{
			name: "positive",
			parts: []TokenUsage{
				{Input: count(2), Output: count(3), CachedInput: count(1), Total: count(6)},
				{Input: count(5), Output: count(7), CachedInput: count(4), Total: count(16)},
			},
			want: TokenUsage{
				Input:       count(7),
				Output:      count(10),
				CachedInput: count(5),
				Total:       count(22),
			},
			wantKnown: true,
		},
		{
			name: "mixed presence",
			parts: []TokenUsage{
				{Input: count(1), Output: count(2), CachedInput: count(3), Total: count(4)},
				{Input: count(5), CachedInput: count(0), Total: count(6)},
			},
			want: TokenUsage{
				Input:       count(6),
				CachedInput: count(3),
				Total:       count(10),
			},
			wantKnown: true,
		},
		{
			name: "missing input remains unknown",
			parts: []TokenUsage{
				{Input: count(1), Output: count(2), CachedInput: count(3), Total: count(4)},
				{Output: count(5), CachedInput: count(6), Total: count(7)},
			},
			want: TokenUsage{
				Output:      count(7),
				CachedInput: count(9),
				Total:       count(11),
			},
			wantKnown: true,
		},
		{
			name: "missing output remains unknown",
			parts: []TokenUsage{
				{Input: count(1), Output: count(2), CachedInput: count(3), Total: count(4)},
				{Input: count(5), CachedInput: count(6), Total: count(7)},
			},
			want: TokenUsage{
				Input:       count(6),
				CachedInput: count(9),
				Total:       count(11),
			},
			wantKnown: true,
		},
		{
			name: "missing cached input remains unknown",
			parts: []TokenUsage{
				{Input: count(1), Output: count(2), CachedInput: count(3), Total: count(4)},
				{Input: count(5), Output: count(6), Total: count(7)},
			},
			want: TokenUsage{
				Input:  count(6),
				Output: count(8),
				Total:  count(11),
			},
			wantKnown: true,
		},
		{
			name: "missing total remains unknown",
			parts: []TokenUsage{
				{Input: count(1), Output: count(2), CachedInput: count(3), Total: count(4)},
				{Input: count(5), Output: count(6), CachedInput: count(7)},
			},
			want: TokenUsage{
				Input:       count(6),
				Output:      count(8),
				CachedInput: count(10),
			},
			wantKnown: true,
		},
		{
			name: "inconsistent total",
			parts: []TokenUsage{
				{Input: count(2), Output: count(4), Total: count(100)},
				{Input: count(3), Output: count(5), Total: count(200)},
			},
			want: TokenUsage{
				Input:  count(5),
				Output: count(9),
				Total:  count(300),
			},
			wantKnown: true,
		},
		{
			name: "estimated",
			parts: []TokenUsage{
				{Input: count(4)},
				{Input: count(6), Estimated: true},
			},
			want:      TokenUsage{Input: count(10), Estimated: true},
			wantKnown: true,
		},
		{
			name: "empty merge",
			want: TokenUsage{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := MergeTokenUsage(test.parts...)

			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantKnown, got.HasKnownCounts())
		})
	}
}

func TestAgentResultsCarryPresenceAwareTokenUsage(t *testing.T) {
	count := func(value int) *int { return &value }
	tests := []struct {
		name  string
		usage TokenUsage
	}{
		{name: "absent", usage: TokenUsage{}},
		{
			name: "explicit zero",
			usage: TokenUsage{
				Input:       count(0),
				Output:      count(0),
				CachedInput: count(0),
				Total:       count(0),
			},
		},
		{
			name: "positive",
			usage: TokenUsage{
				Input:       count(8),
				Output:      count(5),
				CachedInput: count(3),
				Total:       count(13),
			},
		},
		{
			name: "estimated",
			usage: TokenUsage{
				Input:     count(8),
				Output:    count(5),
				Total:     count(13),
				Estimated: true,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			agentResult := NewAgentResult("agent-provider")
			conversationResult := NewConversationResult("conversation-provider")

			assert.Equal(t, "agent-provider", agentResult.Provider)
			assert.NotNil(t, agentResult.Response)
			assert.False(t, agentResult.StartedAt.IsZero())
			assert.NoError(t, agentResult.Error)
			assert.Zero(t, agentResult.Tokens)
			assert.False(t, agentResult.TokensEstimated)
			assert.Equal(t, TokenUsage{}, agentResult.Usage)

			assert.Equal(t, "conversation-provider", conversationResult.Provider)
			assert.NotNil(t, conversationResult.State)
			assert.NotNil(t, conversationResult.Response)
			assert.False(t, conversationResult.StartedAt.IsZero())
			assert.True(t, conversationResult.CompletedAt.IsZero())
			assert.NoError(t, conversationResult.Error)
			assert.Zero(t, conversationResult.TokensInput)
			assert.Zero(t, conversationResult.TokensOutput)
			assert.Zero(t, conversationResult.TokensTotal)
			assert.False(t, conversationResult.TokensEstimated)
			assert.Equal(t, TokenUsage{}, conversationResult.Usage)

			usage := test.usage
			agentResult.Usage = usage
			conversationResult.Usage = usage
			usage.Estimated = !usage.Estimated

			assert.Equal(t, test.usage, agentResult.Usage)
			assert.Equal(t, test.usage, conversationResult.Usage)
			assert.NotEqual(t, usage.Estimated, agentResult.Usage.Estimated)
			assert.NotEqual(t, usage.Estimated, conversationResult.Usage.Estimated)
		})
	}
}
