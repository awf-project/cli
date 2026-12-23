package main

import (
	"os"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestLinearManifest(t *testing.T) {
	type field struct {
		Type     string `yaml:"type"`
		Required bool   `yaml:"required"`
	}
	type manifest struct {
		Name         string           `yaml:"name"`
		Version      string           `yaml:"version"`
		Description  string           `yaml:"description"`
		AWFVersion   string           `yaml:"awf_version"`
		Author       string           `yaml:"author"`
		License      string           `yaml:"license"`
		Capabilities []string         `yaml:"capabilities"`
		Config       map[string]field `yaml:"config"`
	}
	contents, err := os.ReadFile("plugin.yaml")
	require.NoError(t, err)
	var got manifest
	require.NoError(t, yaml.Unmarshal(contents, &got))
	assert.Equal(t, "tracker-linear", got.Name)
	assert.Equal(t, "1.0.0", got.Version)
	assert.Equal(t, "Linear adapter for the AWF tracker port", got.Description)
	assert.Equal(t, ">=0.7.0", got.AWFVersion)
	assert.Equal(t, "AWF Project", got.Author)
	assert.Equal(t, "MIT", got.License)
	assert.Equal(t, []string{"operations"}, got.Capabilities)
	assert.Equal(t, map[string]field{"api_key": {Type: "string", Required: true}, "default_team": {Type: "string"}}, got.Config)
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal(contents, &raw))
	assert.Equal(t, []string{"author", "awf_version", "capabilities", "config", "description", "license", "name", "version"}, sortedLinearManifestKeys(raw))
	assert.Equal(t, []string{"api_key", "default_team"}, sortedLinearManifestKeys(raw["config"].(map[string]any)))
}

func sortedLinearManifestKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
