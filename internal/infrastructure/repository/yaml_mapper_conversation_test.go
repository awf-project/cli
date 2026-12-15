package repository

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// A conversation step can start on a session id stored outside the run, so the
// YAML key must reach the domain config and not be dropped as an unknown key.
func TestMapConversationConfig_Session(t *testing.T) {
	var raw yamlConversationConfig
	require.NoError(t, yaml.Unmarshal([]byte("session: ses_seeded\n"), &raw))

	cfg := mapConversationConfig(&raw)

	require.NotNil(t, cfg)
	assert.Equal(t, "ses_seeded", cfg.Session)
	assert.Empty(t, cfg.ContinueFrom)
}
