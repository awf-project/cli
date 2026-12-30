package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/operation"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/stretchr/testify/require"
)

func TestCatalogVersions(t *testing.T) {
	for version, digest := range map[string]string{
		"1.0.0": "8e333b65ab33d86d6c02947eb5e1f14e21433cf7d29eaf389e3e01c0e578a2aa",
		"1.1.0": "3a98731dd58d8c690164cc0dbaa256074c4eca3b6d10104b0aa65d4955db348f",
		"1.2.0": "da62dc889cd9c5123d812801a206e8469ec3214bb6574f273805020507f61931",
	} {
		first, err := executeSchemaCommand(&Config{}, "catalog", version)
		require.NoError(t, err)
		second, err := executeSchemaCommand(&Config{}, "catalog", version)
		require.NoError(t, err)
		require.Equal(t, first, second)
		var got catalogResponse
		require.NoError(t, json.Unmarshal(first, &got))
		require.Equal(t, digest, got.SchemaDigest)
		require.Equal(t, version, got.SchemaVersion)
		require.Nil(t, got.Environment)
		if version != "1.2.0" {
			require.Nil(t, got.Core)
			require.Equal(t, "catalog_unavailable", got.Diagnostics[0].Code)
		} else {
			require.NotNil(t, got.Core)
		}
	}
	for _, version := range []string{"9.0.0", "invalid"} {
		_, err := executeSchemaCommand(&Config{}, "catalog", version)
		require.Error(t, err)
	}
}

func decodeCatalogStep(t *testing.T, step string) (*workflow.Workflow, error) {
	t.Helper()
	artifact, _, err := repository.GenerateCurrentWorkflowSchema()
	require.NoError(t, err)
	source := "name: catalog\nstates:\n  initial: start\n  start:\n    " + strings.ReplaceAll(step, "\n", "\n    ") + "\n  worker: {type: command, command: echo, on_success: done}\n  done: {type: terminal, status: success}\n"
	wf, ds, err := repository.NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(context.Background(), artifact, "catalog.yaml", []byte(source))
	if err != nil {
		return nil, err
	}
	if len(ds) > 0 {
		return nil, fmt.Errorf("validation: %v", ds)
	}
	err = wf.Validate(nil, func(name string) bool { return name == "synthetic.inspect" })
	return wf, err
}

func TestCatalogRegistryParity(t *testing.T) {
	got, err := loadCatalog(context.Background(), "1.2.0")
	require.NoError(t, err)
	core := got.Core
	accepted := map[string]workflow.StepType{}
	for i := range core.Steps {
		step := &core.Steps[i]
		for _, name := range slices.Concat([]string{step.Type}, step.Aliases) {
			accepted[name] = workflow.StepType(step.Type)
			for _, template := range step.Templates {
				wf, decodeErr := decodeCatalogStep(t, strings.Replace(template, "type: "+step.Type, "type: "+name, 1))
				require.NoError(t, decodeErr, template)
				require.Equal(t, accepted[name], wf.Steps["start"].Type)
			}
		}
		for _, field := range step.Fields {
			require.Contains(t, core.Fields, field)
		}
		for _, route := range step.Routes {
			require.Contains(t, core.Fields, route.Field)
		}
	}
	require.Equal(t, repository.BuiltinStepTypes(), accepted)
	for key := range core.Refinements {
		require.Contains(t, core.Fields, key)
	}
	builtins := application.NewBuiltinOperationProvider(ports.NopLogger{}, application.NotifyConfig{})
	require.Len(t, core.Operations, len(builtins.ListOperations()))
	github := make(map[string]schemaOperationRecord)
	for _, op := range builtins.ListOperations() {
		if strings.HasPrefix(op.Name, "github.") {
			require.NotContains(t, github, op.Name)
			github[op.Name] = renderOperationSchemas([]pluginmodel.OperationSchema{*op}, true)[0]
		}
	}
	require.Len(t, github, 8)
	for i := range core.Operations {
		op := &core.Operations[i]
		actual, found := builtins.GetOperation(op.Name)
		require.True(t, found, op.Name)
		if strings.HasPrefix(op.Name, "github.") {
			require.Contains(t, github, op.Name)
			expected, marshalErr := json.Marshal(github[op.Name])
			require.NoError(t, marshalErr)
			published, marshalErr := json.Marshal(op)
			require.NoError(t, marshalErr)
			require.JSONEq(t, string(expected), string(published), op.Name)
			delete(github, op.Name)
		}
		require.Len(t, op.Inputs, len(actual.Inputs))
		for key, input := range actual.Inputs {
			require.Equal(t, input.Type, op.Inputs[key].Type)
			require.Equal(t, input.Required, op.Inputs[key].Required)
		}
	}
	require.Empty(t, github)
}

func TestCatalogValidation(t *testing.T) {
	for _, invalid := range []string{
		"type: command\ncommand: echo", "type: step\non_success: done",
		"type: command\ncommand: echo\nscript_file: task.sh\non_success: done",
		"type: agent\nprompt: hello", "type: agent\nprovider: codex\nmode: conversation\nprompt_file: task.md",
		"type: agent\nprovider: codex\nprompt: hi\nprompt_file: task.md",
		"type: for_each\nitems: [1]", "type: while\nbody: [worker]",
		"type: parallel\nparallel: []", "type: terminal\nstatus: bad", "type: operation",
		"type: command\ncommand: echo\non_failure: {status: failure}",
		"type: command\ncommand: echo\ntransitions: [{when: 'true'}]",
	} {
		_, err := decodeCatalogStep(t, invalid)
		require.Error(t, err, invalid)
	}
	for _, timeout := range []string{"120", "120s"} {
		wf, err := decodeCatalogStep(t, "type: agent\nprovider: codex\nprompt: hi\ntimeout: "+timeout)
		require.NoError(t, err)
		require.Equal(t, 120, wf.Steps["start"].Agent.Timeout)
		require.Equal(t, "single", wf.Steps["start"].Agent.Mode)
	}
	wf, err := decodeCatalogStep(t, "type: operation\noperation: http.request\ninputs: {url: 'https://example.org', method: GET, headers: {Accept: text/plain}, retryable_status_codes: [503]}")
	require.NoError(t, err)
	inputs := wf.Steps["start"].OperationInputs
	op, ok := application.NewBuiltinOperationProvider(ports.NopLogger{}, application.NotifyConfig{}).GetOperation("http.request")
	require.True(t, ok)
	require.NoError(t, operation.ValidateInputs(op, inputs))
	inputs["headers"] = "wrong"
	require.Error(t, operation.ValidateInputs(op, inputs))
}

func TestCatalogPluginDiscovery(t *testing.T) {
	info := &pluginmodel.PluginInfo{Manifest: &pluginmodel.Manifest{Name: "synthetic", Version: "1.2.3", Capabilities: []string{pluginmodel.CapabilityStepTypes}}, Status: pluginmodel.StatusRunning, StepTypes: []string{"synthetic.inspect", "synthetic.inspect"}}
	var env catalogEnvironment
	env.addStepPlugins([]*pluginmodel.PluginInfo{info})
	require.Len(t, env.StepPlugins, 1)
	require.Len(t, env.StepPlugins[0].Steps, 1)
	step := &env.StepPlugins[0].Steps[0]
	require.True(t, step.Authorable)
	require.Contains(t, step.Fields, "config")
	_, err := decodeCatalogStep(t, step.Templates[0])
	require.NoError(t, err)
	require.Equal(t, "plugin_config_unavailable", env.Diagnostics[0].Code)
	info.Status = pluginmodel.StatusDisabled
	env = catalogEnvironment{}
	env.addStepPlugins([]*pluginmodel.PluginInfo{info})
	require.False(t, env.StepPlugins[0].Steps[0].Authorable)
	require.Equal(t, "plugin_steps_unavailable", env.Diagnostics[0].Code)
}

func TestCatalogOperationDefaultPresence(t *testing.T) {
	inputs := map[string]pluginmodel.InputSchema{"missing": {}, "null": {ExplicitNullDefault: true}, "zero": {Default: 0}, "false": {Default: false}}
	got := renderOperationSchemas([]pluginmodel.OperationSchema{{Inputs: inputs}}, true)[0]
	for name, input := range inputs {
		require.Equal(t, name != "missing", *got.Inputs[name].HasDefault)
		require.Equal(t, input.Default, got.Inputs[name].Default)
	}
}

func TestCatalogRulesAndDefaults(t *testing.T) {
	response, err := loadCatalog(context.Background(), "1.2.0")
	require.NoError(t, err)
	core := response.Core
	require.Equal(t, false, core.Refinements["continue_on_error"]["default"])
	require.Equal(t, 0, core.Refinements["timeout"]["default"])
	require.NotContains(t, core.Refinements["provider"], "default")
	for i := range core.Steps {
		step := &core.Steps[i]
		switch step.Type {
		case "agent":
			require.Equal(t, []string{"prompt", "prompt_file"}, step.ExactlyOne)
			require.Equal(t, "conversation", step.Rules[0].When["mode"])
			require.Contains(t, step.Rules[0].Forbid, "prompt_file")
		case "command":
			require.Equal(t, []string{"command", "script_file"}, step.ExactlyOne)
			require.Equal(t, "first_match", step.Routes[0].Shape)
			require.Equal(t, "parallel_branch", step.RouteRequiredExcept)
		case "terminal":
			require.True(t, step.Terminal)
			require.Empty(t, step.Routes)
		case "while", "for_each":
			require.True(t, step.Routes[0].Required)
			require.Equal(t, "on_complete", step.Routes[1].Field)
		case "operation":
			require.False(t, step.LoopBody)
			require.Equal(t, "operation_inputs", step.InputField)
			require.Equal(t, "inputs", step.InputAlias)
		}
	}
	wf, err := decodeCatalogStep(t, "type: command\ncommand: echo\non_failure: {message: failed}\nretry: {max_attempts: 2}")
	require.NoError(t, err)
	require.Equal(t, workflow.TerminalFailure, wf.Steps[wf.Steps["start"].OnFailure].Status)
	require.InDelta(t, core.Refinements["retry.multiplier"]["default"], wf.Steps["start"].Retry.Multiplier, 0)
}
