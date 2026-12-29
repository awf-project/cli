package eval

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

func TestEvalPluginManifestDeclaresOperationsAndValidators(t *testing.T) {
	loader := pluginmgr.NewFileSystemLoader(pluginmgr.NewManifestParser())
	info, err := loader.LoadPlugin(t.Context(), ".")
	require.NoError(t, err)
	require.NotNil(t, info.Manifest)
	manifest := info.Manifest
	plugin := NewEvalPlugin()
	assert.Equal(t, "eval", manifest.Name)
	assert.Equal(t, "1.0.0", manifest.Version)
	assert.Equal(t, plugin.Name(), manifest.Name)
	assert.Equal(t, plugin.Version(), manifest.Version)
	assert.Equal(t, ">=0.14.0", manifest.AWFVersion)
	assert.ElementsMatch(t, []string{pluginmodel.CapabilityOperations, pluginmodel.CapabilityValidators}, manifest.Capabilities)

	require.Len(t, manifest.Config, 2)
	for _, key := range []string{"default_model", "default_threshold"} {
		field, found := manifest.Config[key]
		require.True(t, found, key)
		assert.Equal(t, pluginmodel.ConfigTypeString, field.Type, key)
		assert.False(t, field.Required, key)
		if field.Default != nil {
			require.IsType(t, "", field.Default, key)
			require.NoError(t, plugin.Init(t.Context(), map[string]any{key: field.Default}))
		}
	}

	for _, value := range []any{"0x1p-1", "0X1P-1", "0.5_0", 0.5, "1.0000000000000001", "-1e-400"} {
		err = plugin.Init(t.Context(), map[string]any{"default_threshold": value})
		assert.ErrorIs(t, err, sdk.ErrInvalidInput, "threshold %v", value)
	}
}
