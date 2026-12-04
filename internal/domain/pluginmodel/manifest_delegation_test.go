package pluginmodel_test

import (
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifestDelegationDeniesByDefault(t *testing.T) {
	target := pluginmodel.QualifiedOperation{Plugin: "target", Operation: "document.render"}
	omitted := validDelegationManifest()
	require.NoError(t, omitted.Validate())
	assert.False(t, omitted.AllowsDelegation(target))

	empty := validDelegationManifest()
	empty.Capabilities = []string{pluginmodel.CapabilityDelegation}
	empty.Delegation = pluginmodel.ManifestDelegation{Allow: []pluginmodel.QualifiedOperation{}}
	require.NoError(t, empty.Validate())
	assert.False(t, empty.AllowsDelegation(target))
}

func TestManifestDelegationAllowsExactQualifiedOperation(t *testing.T) {
	allowed := pluginmodel.QualifiedOperation{Plugin: "target", Operation: "document.render"}
	manifest := validDelegationManifest()
	manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
	manifest.Delegation = pluginmodel.ManifestDelegation{
		Allow: []pluginmodel.QualifiedOperation{allowed},
	}

	require.NoError(t, manifest.Validate())
	assert.True(t, manifest.AllowsDelegation(allowed))
	assert.False(t, manifest.AllowsDelegation(pluginmodel.QualifiedOperation{
		Plugin:    "other-target",
		Operation: allowed.Operation,
	}))
	assert.False(t, manifest.AllowsDelegation(pluginmodel.QualifiedOperation{
		Plugin:    allowed.Plugin,
		Operation: "document.preview",
	}))
}

func TestManifestDelegationRejectsInvalidCapabilityAndRules(t *testing.T) {
	tests := []struct {
		name                         string
		requiresDelegationCapability bool
		mutate                       func(*pluginmodel.Manifest)
	}{
		{
			name: "unknown capability",
			mutate: func(manifest *pluginmodel.Manifest) {
				manifest.Capabilities = []string{"delegate"}
			},
		},
		{
			name: "allow rule without delegation capability",
			mutate: func(manifest *pluginmodel.Manifest) {
				manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
					Plugin:    "target",
					Operation: "render",
				}}
			},
		},
		{
			name:                         "invalid plugin in allow rule",
			requiresDelegationCapability: true,
			mutate: func(manifest *pluginmodel.Manifest) {
				manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
				manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
					Plugin:    "Invalid-Target",
					Operation: "render",
				}}
			},
		},
		{
			name:                         "blank operation in allow rule",
			requiresDelegationCapability: true,
			mutate: func(manifest *pluginmodel.Manifest) {
				manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
				manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{{
					Plugin:    "target",
					Operation: " ",
				}}
			},
		},
		{
			name:                         "invalid rule after valid allow rule",
			requiresDelegationCapability: true,
			mutate: func(manifest *pluginmodel.Manifest) {
				manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
				manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{
					{Plugin: "target", Operation: "render"},
					{Plugin: "Invalid-Target", Operation: "render"},
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.requiresDelegationCapability {
				baseline := validDelegationManifest()
				baseline.Capabilities = []string{pluginmodel.CapabilityDelegation}
				require.NoError(t, baseline.Validate())
			}

			manifest := validDelegationManifest()
			tt.mutate(&manifest)
			assert.Error(t, manifest.Validate())
		})
	}
}

func validDelegationManifest() pluginmodel.Manifest {
	return pluginmodel.Manifest{
		Name:       "delegating-plugin",
		Version:    "1.0.0",
		AWFVersion: ">=0.4.0",
	}
}
