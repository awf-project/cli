package main

import (
	"context"
	"sort"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/notifier"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type NotifierPlugin struct {
	sdk.BasePlugin

	mu         sync.RWMutex
	hostClient *sdk.HostClient
	defaults   notifier.Defaults
}

func NewNotifierPlugin() *NotifierPlugin {
	return &NotifierPlugin{
		BasePlugin: sdk.BasePlugin{
			PluginName:    "notifier",
			PluginVersion: "1.0.0",
		},
	}
}

func (p *NotifierPlugin) Operations() []string {
	return []string{
		notifier.OperationSend,
		notifier.OperationUpdate,
		notifier.OperationReact,
		notifier.OperationUpload,
	}
}

func (p *NotifierPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	p.mu.RLock()
	defaults := p.defaults
	p.mu.RUnlock()

	for _, contract := range notifier.Contracts(defaults) {
		if contract.Name == name {
			return operationMeta(contract), true
		}
	}

	return sdk.OperationMeta{}, false
}

func (p *NotifierPlugin) HandleOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	p.mu.RLock()
	client := p.hostClient
	defaults := p.defaults
	p.mu.RUnlock()

	request, err := notifier.Normalize(name, inputs, defaults)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the canonical notifier validation sentinel and stable message.
	}
	if client == nil {
		return nil, &sdk.DelegationError{
			Code:    sdk.DelegationErrorCodeTargetUnavailable,
			Message: "delegation target is unavailable",
		}
	}

	return client.DelegateOperation( //nolint:wrapcheck // Preserve the SDK's typed error and exact business result.
		ctx,
		request.QualifiedOperation,
		request.Inputs,
	)
}

func (p *NotifierPlugin) SetHostClient(client *sdk.HostClient) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.hostClient = client
}

func operationMeta(contract notifier.Contract) sdk.OperationMeta {
	inputNames := make([]string, 0, len(contract.Inputs))
	for name := range contract.Inputs {
		inputNames = append(inputNames, name)
	}
	sort.Strings(inputNames)

	inputs := make([]sdk.InputMeta, 0, len(inputNames))
	for _, name := range inputNames {
		input := contract.Inputs[name]
		defaultValue := ""
		if value, ok := input.Default.(string); ok {
			defaultValue = value
		}
		inputs = append(inputs, sdk.InputMeta{
			Name:       name,
			Type:       input.Type,
			Required:   input.Required,
			Default:    defaultValue,
			Validation: input.Validation,
		})
	}

	outputs := make([]sdk.OutputMeta, len(contract.Outputs))
	for i, name := range contract.Outputs {
		outputs[i] = sdk.OutputMeta{Name: name}
	}

	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

var (
	_ sdk.Plugin                  = (*NotifierPlugin)(nil)
	_ sdk.OperationProvider       = (*NotifierPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*NotifierPlugin)(nil)
	_ sdk.BrokerAwarePlugin       = (*NotifierPlugin)(nil)
)
