package notifierwiring

import (
	"context"
	"errors"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type runtimeRecordingProvider struct {
	operation *pluginmodel.OperationSchema
	result    *pluginmodel.OperationResult
	err       error
	calls     []recordedOperationCall
}

func (p *runtimeRecordingProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	return p.operation, p.operation != nil && p.operation.Name == name
}

func (p *runtimeRecordingProvider) ListOperations() []*pluginmodel.OperationSchema {
	if p.operation == nil {
		return nil
	}
	return []*pluginmodel.OperationSchema{p.operation}
}

func (p *runtimeRecordingProvider) Execute(
	_ context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	p.calls = append(p.calls, recordedOperationCall{name: name, inputs: inputs})
	return p.result, p.err
}

func TestNotifierRuntimeProviderInjectsMissingConfigurationWithoutMutatingInputs(t *testing.T) {
	operation := &pluginmodel.OperationSchema{Name: "notifier.send", PluginName: "notifier"}

	t.Run("injects absent defaults", func(t *testing.T) {
		wantResult := &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"id": "message-1"}}
		external := &runtimeRecordingProvider{operation: operation, result: wantResult}
		provider := NewNotifierRuntimeProvider(
			Settings{Backend: "configured-backend", DefaultChannel: "configured-channel"},
			external,
		)
		inputs := map[string]any{"text": "payload"}

		result, err := provider.Execute(context.Background(), operation.Name, inputs)

		require.NoError(t, err)
		assert.Same(t, wantResult, result)
		require.Len(t, external.calls, 1)
		assert.Equal(t, operation.Name, external.calls[0].name)
		assert.Equal(t, "configured-backend", external.calls[0].inputs["backend"])
		assert.Equal(t, "configured-channel", external.calls[0].inputs["channel"])
		external.calls[0].inputs["forwarded-only"] = true
		assert.NotContains(t, inputs, "forwarded-only")
		assert.Equal(t, map[string]any{"text": "payload"}, inputs)
	})

	t.Run("preserves explicit values and external result", func(t *testing.T) {
		wantResult := &pluginmodel.OperationResult{Success: false}
		wantErr := errors.New("external-canary")
		external := &runtimeRecordingProvider{operation: operation, result: wantResult, err: wantErr}
		provider := NewNotifierRuntimeProvider(
			Settings{Backend: "configured-backend", DefaultChannel: "configured-channel"},
			external,
		)
		gotOperation, found := provider.GetOperation(operation.Name)
		require.True(t, found)
		assert.Same(t, operation, gotOperation)
		assert.Equal(t, []*pluginmodel.OperationSchema{operation}, provider.ListOperations())

		nested := map[string]any{"marker": "unchanged"}
		inputs := map[string]any{
			"backend": "{{inputs.backend}}",
			"channel": "explicit-channel",
			"text":    "payload",
			"nested":  nested,
		}
		result, err := provider.Execute(context.Background(), operation.Name, inputs)

		assert.Same(t, wantResult, result)
		assert.Same(t, wantErr, err)
		require.Len(t, external.calls, 1)
		assert.Equal(t, operation.Name, external.calls[0].name)
		assert.Equal(t, "{{inputs.backend}}", external.calls[0].inputs["backend"])
		assert.Equal(t, "explicit-channel", external.calls[0].inputs["channel"])
		forwardedNested, ok := external.calls[0].inputs["nested"].(map[string]any)
		require.True(t, ok)
		forwardedNested["shallow-copy-canary"] = true
		assert.Equal(t, true, nested["shallow-copy-canary"])
		delete(nested, "shallow-copy-canary")
		external.calls[0].inputs["forwarded-only"] = true
		assert.NotContains(t, inputs, "forwarded-only")
		assert.Equal(t, map[string]any{
			"backend": "{{inputs.backend}}",
			"channel": "explicit-channel",
			"text":    "payload",
			"nested":  nested,
		}, inputs)
	})

	t.Run("injects configured blank values when inputs are absent", func(t *testing.T) {
		external := &runtimeRecordingProvider{operation: operation, result: &pluginmodel.OperationResult{Success: true}}
		provider := NewNotifierRuntimeProvider(Settings{Backend: " ", DefaultChannel: ""}, external)

		_, err := provider.Execute(context.Background(), operation.Name, map[string]any{"text": "payload"})

		require.NoError(t, err)
		require.Len(t, external.calls, 1)
		assert.Equal(t, " ", external.calls[0].inputs["backend"])
		assert.Equal(t, "", external.calls[0].inputs["channel"])
	})
}
