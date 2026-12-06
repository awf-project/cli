package notifierwiring

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/notifier"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingOperationProvider struct {
	operations         map[string]*pluginmodel.OperationSchema
	calls              []recordedOperationCall
	executeErr         error
	autonomousNotifier bool
}

type recordedOperationCall struct {
	name   string
	inputs map[string]any
}

func (p *recordingOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	if p.autonomousNotifier && name == notifier.OperationSend {
		return &pluginmodel.OperationSchema{Name: name, PluginName: "notifier"}, true
	}
	operation, found := p.operations[name]
	return operation, found
}

func (p *recordingOperationProvider) ListOperations() []*pluginmodel.OperationSchema {
	operations := make([]*pluginmodel.OperationSchema, 0, len(p.operations))
	for _, operation := range p.operations {
		operations = append(operations, operation)
	}
	return operations
}

func (p *recordingOperationProvider) Execute(
	_ context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	p.calls = append(p.calls, recordedOperationCall{name: name, inputs: inputs})
	if p.executeErr != nil {
		return nil, p.executeErr
	}
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"operation": name}}, nil
}

func (p *recordingOperationProvider) PreflightDelegation(
	_ context.Context,
	_ string,
	operation pluginmodel.QualifiedOperation,
) error {
	if p.executeErr != nil {
		return p.executeErr
	}
	if schema, found := p.operations[operation.String()]; !found || schema == nil {
		return &sdk.DelegationError{Code: sdk.DelegationErrorCodeOperationUnknown, Message: "plugin delegation operation is unknown"}
	}
	return nil
}

func TestNotifierProviderCompositionPreservesExternalOperations(t *testing.T) {
	external := &recordingOperationProvider{operations: map[string]*pluginmodel.OperationSchema{
		"canary.send":        {Name: "canary.send", PluginName: "canary"},
		"external.operation": {Name: "external.operation", PluginName: "external"},
	}}

	disabled := ComposeOperationProvider(Settings{Backend: "canary", DefaultChannel: "alerts"}, false, external)
	assert.Same(t, external, disabled)

	var enabled any
	stdout, stderr := captureOutput(t, func() {
		enabled = ComposeOperationProvider(
			Settings{Backend: "backend-output-canary", DefaultChannel: "channel-output-canary"},
			true,
			external,
		)
	})
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)

	provider, ok := enabled.(interface {
		ListOperations() []*pluginmodel.OperationSchema
		GetOperation(string) (*pluginmodel.OperationSchema, bool)
	})
	require.True(t, ok)
	names := operationNames(provider.ListOperations())
	assert.Len(t, names, 6, "enabled composition must expose exactly the external and four notifier operations")
	assert.ElementsMatch(t, []string{
		"canary.send",
		"external.operation",
		notifier.OperationSend,
		notifier.OperationUpdate,
		notifier.OperationReact,
		notifier.OperationUpload,
	}, names)
	for _, notifierOperation := range []string{
		notifier.OperationSend,
		notifier.OperationUpdate,
		notifier.OperationReact,
		notifier.OperationUpload,
	} {
		assert.Equal(t, 1, operationNameCount(names, notifierOperation), "notifier operation %q must be exposed exactly once", notifierOperation)
	}
	_, found := provider.GetOperation("external.operation")
	assert.True(t, found)

	withoutExternal := ComposeOperationProvider(Settings{}, true, nil)
	require.NotNil(t, withoutExternal)
	nilNames := operationNames(withoutExternal.ListOperations())
	assert.Len(t, nilNames, 4, "enabled nil-external composition must expose exactly the four notifier operations")
	assert.ElementsMatch(t, []string{
		notifier.OperationSend,
		notifier.OperationUpdate,
		notifier.OperationReact,
		notifier.OperationUpload,
	}, nilNames)
	_, err := withoutExternal.Execute(context.Background(), notifier.OperationSend, map[string]any{
		"backend": "missing",
		"channel": "alerts",
		"text":    "payload-canary",
	})
	assert.ErrorIs(t, err, pluginmodel.ErrNotImplemented)
	assert.ErrorContains(t, err, "install and enable the Notifier plugin")
}

func TestNotifierValidationCompositionChecksConcreteAuthorizedTargets(t *testing.T) {
	tests := []struct {
		name        string
		operations  map[string]*pluginmodel.OperationSchema
		externalErr error
		autonomous  bool
		wantCode    sdk.DelegationErrorCode
		wantMessage string
	}{
		{
			name:       "authorized target",
			autonomous: true,
			operations: map[string]*pluginmodel.OperationSchema{
				"configured.send": {Name: "configured.send", PluginName: "configured"},
			},
		},
		{
			name:       "target missing",
			autonomous: true,
			operations: map[string]*pluginmodel.OperationSchema{
				"configured.send": {Name: "configured.send", PluginName: "configured"},
			},
			externalErr: &sdk.DelegationError{
				Code: sdk.DelegationErrorCodeTargetMissing, Message: "plugin delegation target is unavailable",
			},
			wantCode: sdk.DelegationErrorCodeTargetMissing, wantMessage: "plugin delegation target is unavailable",
		},
		{
			name:        "operation not advertised",
			autonomous:  true,
			operations:  map[string]*pluginmodel.OperationSchema{},
			wantCode:    sdk.DelegationErrorCodeOperationUnknown,
			wantMessage: "plugin delegation operation is unknown",
		},
		{
			name: "permission denied",
			operations: map[string]*pluginmodel.OperationSchema{
				"configured.send": {Name: "configured.send", PluginName: "configured"},
			},
			externalErr: &sdk.DelegationError{
				Code: sdk.DelegationErrorCodeDenied, Message: "plugin delegation is denied",
			},
			wantCode: sdk.DelegationErrorCodeDenied, wantMessage: "plugin delegation is denied",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			external := &recordingOperationProvider{
				operations: tt.operations, executeErr: tt.externalErr, autonomousNotifier: tt.autonomous,
			}
			provider := ComposeOperationProvider(Settings{Backend: "configured", DefaultChannel: "alerts"}, true, external)

			service := application.NewWorkflowService(nil, nil, nil, ports.NopLogger{}, nil)
			service.SetPluginOperationProvider(provider)
			wf := &workflow.Workflow{
				Name: "notifier-validation", Version: "1.0", Initial: "send",
				Steps: map[string]*workflow.Step{
					"send": {
						Name: "send", Type: workflow.StepTypeOperation, Operation: notifier.OperationSend,
						OperationInputs: map[string]any{"text": "payload"}, OnSuccess: "done",
					},
					"done": {Name: "done", Type: workflow.StepTypeTerminal, Status: workflow.TerminalSuccess},
				},
			}
			err := service.ValidateLoadedWorkflow(context.Background(), wf, wf.Name, ports.ValidateOptions{})
			if tt.wantCode == "" {
				require.NoError(t, err)
				assert.Empty(t, external.calls, "validation must not execute the adapter")
				return
			}

			require.Error(t, err)
			var delegationErr *sdk.DelegationError
			require.ErrorAs(t, err, &delegationErr)
			assert.Equal(t, tt.wantCode, delegationErr.Code)
			assert.Equal(t, tt.wantMessage, delegationErr.Message)
			assert.Empty(t, external.calls, "validation failures must not invoke a target")
		})
	}

	deferred := ComposeOperationProvider(Settings{Backend: "{{inputs.backend}}"}, true, nil)
	for _, operation := range []string{notifier.OperationSend, notifier.OperationUpdate, notifier.OperationReact, notifier.OperationUpload} {
		_, found := deferred.GetOperation(operation)
		assert.True(t, found, "interpolated targets must retain schema validation for %q", operation)
	}

	skipped := ComposeOperationProvider(Settings{Backend: "configured"}, true, nil)
	assert.ElementsMatch(t, operationNames(deferred.ListOperations()), operationNames(skipped.ListOperations()))
}

func operationNames(operations []*pluginmodel.OperationSchema) []string {
	names := make([]string, 0, len(operations))
	for _, operation := range operations {
		if operation != nil {
			names = append(names, operation.Name)
		}
	}
	return names
}

func operationNameCount(names []string, target string) int {
	count := 0
	for _, name := range names {
		if name == target {
			count++
		}
	}
	return count
}

func captureOutput(t *testing.T, run func()) (string, string) {
	t.Helper()
	stdoutReader, stdoutWriter, err := os.Pipe()
	require.NoError(t, err)
	stderrReader, stderrWriter, err := os.Pipe()
	require.NoError(t, err)
	originalStdout, originalStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdoutWriter, stderrWriter
	t.Cleanup(func() {
		os.Stdout, os.Stderr = originalStdout, originalStderr
	})

	run()
	require.NoError(t, stdoutWriter.Close())
	require.NoError(t, stderrWriter.Close())
	os.Stdout, os.Stderr = originalStdout, originalStderr
	stdout, err := io.ReadAll(stdoutReader)
	require.NoError(t, err)
	stderr, err := io.ReadAll(stderrReader)
	require.NoError(t, err)
	require.NoError(t, stdoutReader.Close())
	require.NoError(t, stderrReader.Close())
	return string(stdout), string(stderr)
}
