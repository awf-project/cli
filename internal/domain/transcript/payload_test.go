package transcript_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/transcript"
)

func TestStepPayloadCostPresenceJSON(t *testing.T) {
	zero := 0.0
	positive := 0.0123
	legacy := 0.0042
	tests := []struct {
		name    string
		payload transcript.StepPayload
		legacy  string
		want    *float64
	}{
		{
			name: "unreported cost is omitted",
			payload: transcript.StepPayload{
				Status: "completed",
				Name:   "unreported-step",
				Kind:   "agent",
			},
		},
		{
			name: "reported zero is preserved",
			payload: transcript.StepPayload{
				Status:  "completed",
				Name:    "free-step",
				Kind:    "agent",
				CostUSD: &zero,
			},
			want: &zero,
		},
		{
			name: "reported positive cost is preserved",
			payload: transcript.StepPayload{
				Status:  "failed",
				Name:    "priced-step",
				Kind:    "conversation",
				CostUSD: &positive,
			},
			want: &positive,
		},
		{
			name:   "legacy numeric cost round trips",
			legacy: `{"status":"completed","name":"legacy-step","kind":"agent","cost_usd":0.0042}`,
			want:   &legacy,
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			original := tt.payload
			if tt.legacy != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.legacy), &original))
			}

			encoded, err := json.Marshal(original)
			require.NoError(t, err)

			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &fields))
			_, present := fields["cost_usd"]
			assert.Equal(t, tt.want != nil, present)
			assert.NotContains(t, fields, "CostUSD")
			assert.Contains(t, fields, "status")
			assert.Contains(t, fields, "name")
			assert.Contains(t, fields, "kind")

			var decoded transcript.StepPayload
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			assert.Equal(t, original.Status, decoded.Status)
			assert.Equal(t, original.Name, decoded.Name)
			assert.Equal(t, original.Kind, decoded.Kind)

			enriched := ports.EnrichedStepPayload{CostUSD: decoded.CostUSD}
			if tt.want == nil {
				assert.Nil(t, decoded.CostUSD)
				assert.Nil(t, enriched.CostUSD)
				return
			}

			require.NotNil(t, decoded.CostUSD)
			require.NotNil(t, enriched.CostUSD)
			assert.InDelta(t, *tt.want, *decoded.CostUSD, 1e-9)
			assert.InDelta(t, *tt.want, *enriched.CostUSD, 1e-9)
		})
	}
}
