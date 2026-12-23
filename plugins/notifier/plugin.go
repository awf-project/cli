package main

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifier "github.com/awf-project/cli/plugins/notifier/contract"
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

func (p *NotifierPlugin) Init(_ context.Context, config map[string]any) error {
	var defaults notifier.Defaults
	for _, field := range []struct {
		key    string
		target *string
	}{
		{key: "backend", target: &defaults.Backend},
		{key: "default_channel", target: &defaults.Channel},
	} {
		value, exists := config[field.key]
		if !exists {
			continue
		}
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("notifier config %q must be a string", field.key)
		}
		*field.target = text
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.defaults = defaults
	return nil
}

func (p *NotifierPlugin) Operations() []string {
	return []string{"send", "update", "react", "upload"}
}

func (p *NotifierPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	p.mu.RLock()
	defaults := p.defaults
	p.mu.RUnlock()

	for _, contract := range notifier.Contracts(defaults) {
		if contract.Name == "notifier."+name {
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

	request, err := notifier.Normalize("notifier."+name, inputs, defaults)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the canonical notifier validation sentinel and stable message.
	}
	if client == nil {
		return nil, &sdk.DelegationError{
			Code:    sdk.DelegationErrorCodeTargetUnavailable,
			Message: "delegation target is unavailable",
		}
	}

	result, err := client.DelegateOperation(
		ctx,
		request.QualifiedOperation,
		request.Inputs,
	)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the SDK's typed delegation error.
	}
	if !result.Success {
		return sdk.NewErrorResult("notification adapter operation failed"), nil
	}
	// The Slack adapter also serves direct calls with native metadata.
	if request.QualifiedOperation == "notifier-slack.upload" && result.Data != nil {
		portable := make(map[string]any, 2)
		for _, field := range []string{"file_id", "permalink"} {
			if value, ok := result.Data[field]; ok {
				portable[field] = value
			}
		}
		result.Data = portable
	}
	return result, nil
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
		outputType := sdk.InputTypeString
		if name == "ok" {
			outputType = sdk.InputTypeBoolean
		}
		outputs[i] = sdk.OutputMeta{
			Name: name,
			Type: outputType,
		}
	}

	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

var (
	_ sdk.Plugin                  = (*NotifierPlugin)(nil)
	_ sdk.OperationProvider       = (*NotifierPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*NotifierPlugin)(nil)
	_ sdk.BrokerAwarePlugin       = (*NotifierPlugin)(nil)
)
