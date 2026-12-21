package main

import (
	"os"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDockerManifestDeclaresOperationAndStepTypeCapabilities(t *testing.T) {
	type field struct {
		Type     string `yaml:"type"`
		Required bool   `yaml:"required"`
		Default  any    `yaml:"default"`
	}
	type manifest struct {
		Name         string           `yaml:"name"`
		Version      string           `yaml:"version"`
		AWFVersion   string           `yaml:"awf_version"`
		Capabilities []string         `yaml:"capabilities"`
		Config       map[string]field `yaml:"config"`
	}

	contents, err := os.ReadFile("plugin.yaml")
	require.NoError(t, err)
	var got manifest
	require.NoError(t, yaml.Unmarshal(contents, &got))

	assert.Equal(t, "docker", got.Name)
	assert.Equal(t, "1.0.0", got.Version)
	assert.Equal(t, ">=0.13.0", got.AWFVersion)
	assert.ElementsMatch(t, []string{"operations", "step_types"}, got.Capabilities)
	assert.Len(t, got.Capabilities, 2)
	assert.Equal(t, map[string]field{
		"docker_host":        {Type: "string", Required: false},
		"default_registry":   {Type: "string", Required: false},
		"timeout":            {Type: "integer", Required: false},
		"default_timeout":    {Type: "integer", Required: false, Default: 300},
		"allowed_bind_roots": {Type: "string", Required: false, Default: "[]"},
	}, got.Config)

	plugin := newDockerPlugin(nil, nil)
	var runtimePlugin sdk.Plugin = plugin
	assert.Equal(t, got.Name, runtimePlugin.Name())
	assert.Equal(t, got.Version, runtimePlugin.Version())
	_, operationProvider := any(plugin).(sdk.OperationProvider)
	_, stepTypeHandler := any(plugin).(sdk.StepTypeHandler)
	assert.True(t, operationProvider)
	assert.True(t, stepTypeHandler)
}
