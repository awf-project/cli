package webhook

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
)

func TestWebhookManifestMatchesProvider(t *testing.T) {
	data, err := os.ReadFile(pluginmgr.ManifestFileName)
	require.NoError(t, err)
	manifest, err := pluginmgr.NewManifestParser().Parse(bytes.NewReader(data))
	require.NoError(t, err)

	provider := NewWebhookPlugin()
	assert.Equal(t, "webhook", manifest.Name)
	assert.Equal(t, "1.0.0", manifest.Version)
	assert.Equal(t, provider.Name(), manifest.Name)
	assert.Equal(t, provider.Version(), manifest.Version)
	assert.Equal(t, ">=0.7.0", manifest.AWFVersion)
	assert.Equal(t, "AWF Project", manifest.Author)
	assert.Equal(t, "MIT", manifest.License)
	description := strings.ToLower(manifest.Description)
	assert.Contains(t, description, "operation")
	assert.Contains(t, description, "permanent")
	assert.Contains(t, description, "awf serve")
	assert.Equal(t, []string{"operations"}, manifest.Capabilities)
	assert.Empty(t, manifest.Delegation)
	assert.Empty(t, manifest.Events)
	assert.ElementsMatch(t, []string{"verify", "parse", "event_type", "build_awf_url", "register"}, provider.Operations())

	// The host model loses the distinction between omitted fields and explicit false or null.
	var raw struct {
		Config map[string]map[string]any `yaml:"config"`
	}
	require.NoError(t, yaml.Unmarshal(data, &raw))
	require.Len(t, raw.Config, 2)
	require.Len(t, manifest.Config, 2)
	for _, key := range []string{"secret", "awf_base_url"} {
		field, found := manifest.Config[key]
		require.True(t, found, key)
		assert.Equal(t, "string", field.Type, key)
		assert.False(t, field.Required, key)
		assert.NotEmpty(t, strings.TrimSpace(field.Description), key)
		assert.Equal(t, false, raw.Config[key]["required"], key)
		assert.NotContains(t, raw.Config[key], "default", key)
		assert.Len(t, raw.Config[key], 3, key)
	}
}
