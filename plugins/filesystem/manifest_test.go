package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
)

func TestFilesystemManifestAllowsExactTargets(t *testing.T) {
	manifest, err := pluginmgr.NewManifestParser().ParseFile("plugin.yaml")
	require.NoError(t, err)
	assert.Equal(t, "filesystem", manifest.Name)
	assert.Equal(t, "1.0.0", manifest.Version)
	assert.Equal(t, ">=0.13.0", manifest.AWFVersion)
	assert.Equal(t, pluginmodel.ConfigTypeString, manifest.Config["backend"].Type)
	assert.True(t, manifest.Config["backend"].Required)
	assert.Equal(t, pluginmodel.ConfigTypeString, manifest.Config["root"].Type)
	assert.False(t, manifest.Config["root"].Required)
	assert.True(t, manifest.HasCapability(pluginmodel.CapabilityOperations))
	assert.True(t, manifest.HasCapability(pluginmodel.CapabilityDelegation))

	require.Len(t, manifest.Delegation.Allow, 24)
	for _, adapter := range []string{"filesystem-local", "filesystem-s3", "filesystem-gcs", "filesystem-azure"} {
		for _, verb := range []string{"write", "read", "delete", "list", "presign", "copy"} {
			target := pluginmodel.QualifiedOperation{Plugin: adapter, Operation: verb}
			assert.True(t, manifest.AllowsDelegation(target), "%v", target)
		}
		assert.False(t, manifest.AllowsDelegation(pluginmodel.QualifiedOperation{Plugin: adapter, Operation: "move"}))
	}
	assert.False(t, manifest.AllowsDelegation(pluginmodel.QualifiedOperation{Plugin: "filesystem-other", Operation: "read"}))
}
