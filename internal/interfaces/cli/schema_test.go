package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type schemaCommandFacade struct {
	artifacts   []schema.Artifact
	plugins     []schema.PluginSchema
	diagnostics []schema.Diagnostic
	getErr      error
	pluginCalls int
}

func (f *schemaCommandFacade) ListSchemas(context.Context) ([]schema.Artifact, error) {
	return f.artifacts, nil
}

func (f *schemaCommandFacade) GetSchema(_ context.Context, ref schema.Reference) (schema.Artifact, error) {
	if f.getErr != nil {
		return schema.Artifact{}, f.getErr
	}
	for i := range f.artifacts {
		if f.artifacts[i].Reference == ref {
			return f.artifacts[i], nil
		}
	}
	return schema.Artifact{}, &schema.UnsupportedVersionError{Reference: ref}
}

func (f *schemaCommandFacade) ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	f.pluginCalls++
	return f.plugins, f.diagnostics, nil
}

func (*schemaCommandFacade) OpenWorkflow(context.Context, ports.SchemaOpenRequest) (ports.SchemaOpenResult, error) {
	return ports.SchemaOpenResult{}, nil
}

func (*schemaCommandFacade) PreviewMigration(context.Context, ports.MigrationPreviewRequest) (schema.MigrationPreview, error) {
	return schema.MigrationPreview{}, nil
}

func (*schemaCommandFacade) SaveMigration(context.Context, ports.MigrationSaveRequest) (ports.MigrationSaveResult, error) {
	return ports.MigrationSaveResult{}, nil
}

func TestSchemaCommandsRenderCoreAndPluginContracts(t *testing.T) {
	artifact100 := mustSchemaCommandArtifact(t, "1.0.0", `{"fields":[{"path":"name","required":true}]}`)
	artifact120 := mustSchemaCommandArtifact(t, "1.2.0", `{"fields":[{"path":"description","required":false}]}`)
	facade := &schemaCommandFacade{
		artifacts: []schema.Artifact{artifact120, artifact100},
		plugins: []schema.PluginSchema{{
			Provider: "publisher", PluginVersion: "2.3.4", MetadataAvailable: true,
			Operations: []pluginmodel.OperationSchema{{
				Name: "publisher.publish", PluginName: "publisher", Description: "Publish a document",
				Inputs: map[string]pluginmodel.InputSchema{
					"optional": {Type: pluginmodel.InputTypeString, Required: false, Description: "Optional label"},
				},
			}},
		}},
	}
	config := DefaultConfig()
	config.SchemaFacade = facade

	listOutput, listErr := executeSchemaCommand(config, "list")
	require.NoError(t, listErr)
	assert.Equal(t, 0, facade.pluginCalls, "core listing must not inspect or merge plugin contracts")
	assert.True(t, bytes.HasSuffix(listOutput, []byte("\n")))
	var listed []map[string]any
	require.NoError(t, json.Unmarshal(listOutput, &listed))
	require.Len(t, listed, 2)
	assert.Equal(t, []string{"1.0.0", "1.2.0"}, []string{listed[0]["version"].(string), listed[1]["version"].(string)})
	for i := range listed {
		assert.ElementsMatch(t, []string{"id", "version", "digest", "cli_version"}, mapKeys(listed[i]))
	}

	firstGet, getErr := executeSchemaCommand(config, "get", "1.2.0")
	require.NoError(t, getErr)
	secondGet, repeatedErr := executeSchemaCommand(config, "get", "1.2.0")
	require.NoError(t, repeatedErr)
	assert.Equal(t, firstGet, secondGet)
	assert.True(t, bytes.HasSuffix(firstGet, []byte("\n")))

	var rendered map[string]any
	require.NoError(t, json.Unmarshal(firstGet, &rendered))
	assert.ElementsMatch(t, []string{"core", "plugins", "diagnostics"}, mapKeys(rendered))
	core := rendered["core"].(map[string]any)
	assert.Equal(t, schema.WorkflowSchemaID, core["id"])
	assert.Equal(t, "1.2.0", core["version"])
	assert.Equal(t, artifact120.Digest, core["digest"])
	plugins := rendered["plugins"].([]any)
	require.Len(t, plugins, 1)
	plugin := plugins[0].(map[string]any)
	assert.Equal(t, "publisher", plugin["provider"])
	assert.Equal(t, "2.3.4", plugin["plugin_version"])
	assert.Equal(t, true, plugin["metadata_available"])
	operations := plugin["operations"].([]any)
	require.Len(t, operations, 1)
	assert.Equal(t, "publisher.publish", operations[0].(map[string]any)["name"])

	t.Run("root lifecycle and confidentiality", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			args      []string
			setupErr  error
			wantError string
		}{
			{name: "handler success", args: []string{"schema", "list"}},
			{name: "handler error", args: []string{"schema", "get", "latest"}, wantError: "invalid schema version latest"},
			{name: "pre-run failure", args: []string{"schema", "list"}, setupErr: errors.New("schema setup failed"), wantError: "schema setup failed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cleanupCalls := 0
				cfg := DefaultConfig()
				cfg.StoragePath = t.TempDir()
				cfg.pluginSystemInitializer = func(context.Context, *Config, ports.Logger) (*PluginSystemResult, error) {
					return &PluginSystemResult{
						Service: application.NewPluginService(nil, nil, ports.NopLogger{}),
						Cleanup: func() { cleanupCalls++ },
					}, tc.setupErr
				}
				command, cleanup := newRootCommandWithConfig(cfg, false)
				var stdout, stderr bytes.Buffer
				command.SetOut(&stdout)
				command.SetErr(&stderr)
				command.SetArgs(tc.args)

				err := command.Execute()
				if tc.wantError == "" {
					require.NoError(t, err)
					assert.NotEmpty(t, stdout.String())
				} else {
					require.ErrorContains(t, err, tc.wantError)
					assert.Empty(t, stdout.String())
				}
				assert.Empty(t, stderr.String())
				assert.Equal(t, 1, cleanupCalls, "resources must be released before Execute returns")
				cleanup()
				cleanup()
				assert.Equal(t, 1, cleanupCalls, "explicit cleanup must remain idempotent")
			})
		}

		confidentialValue := "schema-internal-default"
		artifactWithDefault := mustSchemaCommandArtifact(t, "1.2.0", fmt.Sprintf(`{"default":%q}`, confidentialValue))
		cfg := DefaultConfig()
		cfg.SchemaFacade = &schemaCommandFacade{artifacts: []schema.Artifact{artifactWithDefault}}
		command, cleanup := newRootCommandWithConfig(cfg, false)
		defer cleanup()
		var stdout, stderr bytes.Buffer
		command.SetOut(&stdout)
		command.SetErr(&stderr)
		command.SetArgs([]string{"schema", "get", "1.2.0"})
		require.NoError(t, command.Execute())
		assert.Contains(t, stdout.String(), confidentialValue)
		assert.NotContains(t, stderr.String(), confidentialValue)
		assert.Empty(t, stderr.String())
	})
}

func TestSchemaCommandRejectsMalformedAndUnsupportedVersions(t *testing.T) {
	t.Run("argument validation", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{name: "list extra", args: []string{"list", "extra"}, want: "schema list accepts no arguments"},
			{name: "get missing", args: []string{"get"}, want: "schema get requires exactly one version argument"},
			{name: "get extra", args: []string{"get", "1.0.0", "extra"}, want: "schema get requires exactly one version argument"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stdout, err := executeSchemaCommand(&Config{SchemaFacade: &schemaCommandFacade{}}, tc.args...)
				require.Error(t, err)
				assert.Empty(t, stdout)
				assert.Equal(t, tc.want, err.Error())
				assertSchemaCommandError(t, err, domainerrors.ErrorCodeUserInputValidationFailed, 1)
			})
		}
	})

	t.Run("malformed semantic version", func(t *testing.T) {
		stdout, err := executeSchemaCommand(&Config{SchemaFacade: &schemaCommandFacade{}}, "get", "latest")
		require.Error(t, err)
		assert.Empty(t, stdout)
		assert.Equal(t, "invalid schema version latest", err.Error())
		assertSchemaCommandError(t, err, domainerrors.ErrorCodeUserInputValidationFailed, 1)
	})

	t.Run("unsupported exact version", func(t *testing.T) {
		ref, err := schema.ParseReference(schema.WorkflowSchemaID, "9.9.9")
		require.NoError(t, err)
		unsupported := &schema.UnsupportedVersionError{Reference: ref}
		structured := domainerrors.NewUserError(
			domainerrors.ErrorCodeUserSchemaUnsupportedVersion,
			"schema awf.workflow@9.9.9 is not supported locally",
			map[string]any{"schema_id": schema.WorkflowSchemaID, "schema_version": "9.9.9"},
			unsupported,
		)
		stdout, commandErr := executeSchemaCommand(
			&Config{SchemaFacade: &schemaCommandFacade{getErr: structured}},
			"get", "9.9.9",
		)
		require.Error(t, commandErr)
		assert.Empty(t, stdout)
		assert.Equal(t, unsupported.Error(), commandErr.Error())
		assertSchemaCommandError(t, commandErr, domainerrors.ErrorCodeUserSchemaUnsupportedVersion, 1)
		var gotUnsupported *schema.UnsupportedVersionError
		require.ErrorAs(t, commandErr, &gotUnsupported)
		assert.Same(t, unsupported, gotUnsupported)
	})
}

func executeSchemaCommand(config *Config, args ...string) ([]byte, error) {
	command := newSchemaCommand(config)
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.Bytes(), err
}

func mustSchemaCommandArtifact(t *testing.T, version, content string) schema.Artifact {
	t.Helper()
	ref, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	artifact, err := schema.NewArtifact(ref, "0.14.0", []byte(content))
	require.NoError(t, err)
	return artifact
}

func assertSchemaCommandError(t *testing.T, err error, code domainerrors.ErrorCode, exitCode int) {
	t.Helper()
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, code, structured.Code)
	var exit interface{ ExitCode() int }
	require.True(t, errors.As(err, &exit))
	assert.Equal(t, exitCode, exit.ExitCode())
}

func mapKeys(value map[string]any) []string {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	return keys
}
