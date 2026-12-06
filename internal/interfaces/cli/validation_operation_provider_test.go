package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/interfaces/notifierwiring"
)

var errUnexpectedExternalExecution = errors.New("external operation execution is not part of validation composition")

type validationExternalOperationProvider struct {
	operation  *pluginmodel.OperationSchema
	executions int
}

func (p *validationExternalOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	if p.operation != nil && p.operation.Name == name {
		return p.operation, true
	}

	return nil, false
}

func (p *validationExternalOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	if p.operation == nil {
		return nil
	}

	return []*pluginmodel.OperationSchema{p.operation}
}

func (p *validationExternalOperationProvider) Execute(
	context.Context,
	string,
	map[string]any,
) (*pluginmodel.OperationResult, error) {
	p.executions++
	return nil, errUnexpectedExternalExecution
}

func TestValidationProviderComposesNotifierWithDiscoveredAdapters(t *testing.T) {
	external := &validationExternalOperationProvider{operation: &pluginmodel.OperationSchema{
		Name:       "recording.send",
		PluginName: "recording",
	}}
	pluginService := application.NewPluginService(nil, nil, ports.NopLogger{})

	provider := buildValidationOperationProvider(pluginService, external, ports.NopLogger{}, notifierwiring.Settings{})

	for _, name := range []string{
		"notifier.send",
		"notifier.update",
		"notifier.react",
		"notifier.upload",
		"recording.send",
	} {
		operation, found := provider.GetOperation(name)
		require.True(t, found, "operation %q should be available during validation", name)
		require.NotNil(t, operation)
		assert.Equal(t, name, operation.Name)
	}
	assert.Zero(t, external.executions)
}

func TestRootCommandValidatesNotifierWithoutStartingPlugins(t *testing.T) {
	root := t.TempDir()
	workflows := filepath.Join(root, "workflows")
	plugins := filepath.Join(root, "plugins")
	require.NoError(t, os.MkdirAll(workflows, 0o700))
	require.NoError(t, os.MkdirAll(plugins, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".awf"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(plugins, "must-not-start"), []byte("not a plugin executable"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".awf", "config.yaml"), []byte(
		"notifier:\n  backend: missing-during-skip\n  default_channel: alerts\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workflows, "notifier-skip.yaml"), []byte(`name: notifier-skip
version: "1.0"
states:
  initial: send
  send:
    type: operation
    operation: notifier.send
    inputs:
      text: payload
    on_success: done
  done:
    type: terminal
    status: success
`), 0o600))

	t.Setenv("AWF_WORKFLOWS_PATH", workflows)
	t.Setenv("AWF_PLUGINS_PATH", plugins)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
	t.Chdir(root)

	cmd, cleanup := NewRootCommandAutoFacade()
	t.Cleanup(cleanup)
	output := new(bytes.Buffer)
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetArgs([]string{"--storage", filepath.Join(root, "storage"), "validate", "notifier-skip", "--skip-plugins"})

	require.NoError(t, cmd.Execute())
	assert.Contains(t, output.String(), "Workflow 'notifier-skip' is valid")
}

func TestValidationProviderRejectsNotifierExecution(t *testing.T) {
	external := &validationExternalOperationProvider{operation: &pluginmodel.OperationSchema{
		Name:       "notify.send",
		PluginName: "notify",
	}}
	pluginService := application.NewPluginService(nil, nil, ports.NopLogger{})
	provider := buildValidationOperationProvider(pluginService, external, ports.NopLogger{}, notifierwiring.Settings{})

	result, err := provider.Execute(context.Background(), "notifier.send", map[string]any{
		"backend": "notify",
		"channel": "alerts",
		"text":    "routing-canary",
	})

	require.ErrorIs(t, err, pluginmodel.ErrNotImplemented)
	assert.Nil(t, result)
	assert.Zero(t, external.executions)
}

func TestBuildValidationOperationProvider_IncludesEnabledBuiltins(t *testing.T) {
	pluginService := application.NewPluginService(nil, nil, ports.NopLogger{})
	provider := buildValidationOperationProvider(pluginService, nil, ports.NopLogger{}, notifierwiring.Settings{})
	require.NotNil(t, provider, "validation composition should return an operation provider")

	expectedOwners := map[string]string{
		"github.get_issue":     "github",
		"github.get_pr":        "github",
		"github.create_pr":     "github",
		"github.create_issue":  "github",
		"github.add_labels":    "github",
		"github.list_comments": "github",
		"github.add_comment":   "github",
		"github.batch":         "github",
		"notify.send":          "notify",
		"http.request":         "http",
		"notifier.send":        "notifier",
		"notifier.update":      "notifier",
		"notifier.react":       "notifier",
		"notifier.upload":      "notifier",
	}

	listed := provider.ListOperations()
	require.Len(t, listed, len(expectedOwners))
	for _, operation := range listed {
		require.NotNil(t, operation)
		expectedOwner, found := expectedOwners[operation.Name]
		require.True(t, found, "unexpected operation %q", operation.Name)
		assert.Equal(t, expectedOwner, operation.PluginName, "operation %q owner", operation.Name)
	}

	for name, owner := range expectedOwners {
		operation, found := provider.GetOperation(name)
		require.True(t, found, "operation %q should be available by lookup", name)
		require.NotNil(t, operation)
		assert.Equal(t, name, operation.Name)
		assert.Equal(t, owner, operation.PluginName, "operation %q owner", name)
	}
}

func TestBuildValidationOperationProvider_IncludesDiscoveredExternalProvider(t *testing.T) {
	externalOperation := &pluginmodel.OperationSchema{
		Name:       "example.inspect",
		PluginName: "example",
	}
	external := &validationExternalOperationProvider{operation: externalOperation}
	pluginService := application.NewPluginService(nil, nil, ports.NopLogger{})

	provider := buildValidationOperationProvider(pluginService, external, ports.NopLogger{}, notifierwiring.Settings{})
	require.NotNil(t, provider, "validation composition should return an operation provider")

	assert.Contains(t, provider.ListOperations(), externalOperation)
	operation, found := provider.GetOperation(externalOperation.Name)
	require.True(t, found)
	assert.Same(t, externalOperation, operation)
}

func TestBuildValidationOperationProvider_ExcludesDisabledBuiltin(t *testing.T) {
	stateStore := pluginmgr.NewJSONPluginStateStore(t.TempDir())
	require.NoError(t, stateStore.SetEnabled(context.Background(), "github", false))
	pluginService := application.NewPluginService(nil, stateStore, ports.NopLogger{})

	provider := buildValidationOperationProvider(pluginService, nil, ports.NopLogger{}, notifierwiring.Settings{})
	require.NotNil(t, provider, "validation composition should return an operation provider")

	for _, operation := range provider.ListOperations() {
		require.NotNil(t, operation)
		assert.NotEqual(t, "github", operation.PluginName)
		assert.NotContains(t, operation.Name, "github.")
	}
	for _, name := range []string{
		"github.get_issue",
		"github.get_pr",
		"github.create_pr",
		"github.create_issue",
		"github.add_labels",
		"github.list_comments",
		"github.add_comment",
		"github.batch",
	} {
		operation, found := provider.GetOperation(name)
		assert.False(t, found, "disabled operation %q should not be available", name)
		assert.Nil(t, operation)
	}
}
