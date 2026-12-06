package notifier

import (
	"fmt"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	notifiercontract "github.com/awf-project/cli/pkg/plugin/notifier"
)

func operationSchemas(defaultBackend, defaultChannel string) []*pluginmodel.OperationSchema {
	contracts := notifiercontract.Contracts(notifiercontract.Defaults{
		Backend: defaultBackend,
		Channel: defaultChannel,
	})
	schemas := make([]*pluginmodel.OperationSchema, 0, len(contracts))
	for _, contract := range contracts {
		inputs := make(map[string]pluginmodel.InputSchema, len(contract.Inputs))
		for name, input := range contract.Inputs {
			inputs[name] = pluginmodel.InputSchema{
				Type:       input.Type,
				Required:   input.Required,
				Default:    input.Default,
				Validation: input.Validation,
			}
		}
		outputs := make([]string, len(contract.Outputs))
		copy(outputs, contract.Outputs)
		schemas = append(schemas, &pluginmodel.OperationSchema{
			Name:       contract.Name,
			PluginName: "notifier",
			Inputs:     inputs,
			Outputs:    outputs,
		})
	}
	return schemas
}

func normalizeRequest(name string, inputs map[string]any, defaults settings) (normalizedRequest, error) {
	required, known := requiredInputs(name)
	if !known {
		return normalizedRequest{}, invalidInput("operation", fmt.Sprintf("unknown operation %q", name))
	}

	backend, err := resolveString(inputs, "backend", defaults.backend, true)
	if err != nil {
		return normalizedRequest{}, err
	}
	if reason := pluginmodel.NotifierBackendNameProblem(backend); reason != "" {
		return normalizedRequest{}, invalidInput("backend", reason)
	}
	channel, err := resolveString(inputs, "channel", defaults.channel, true)
	if err != nil {
		return normalizedRequest{}, err
	}

	for _, field := range required {
		if validationErr := validateString(inputs, field, true); validationErr != nil {
			return normalizedRequest{}, validationErr
		}
	}
	for _, field := range []string{"thread_id", "title"} {
		if validationErr := validateString(inputs, field, false); validationErr != nil {
			return normalizedRequest{}, validationErr
		}
	}
	if rich, exists := inputs["rich"]; exists {
		switch rich.(type) {
		case map[string]any, map[string]string:
		default:
			return normalizedRequest{}, invalidInput("rich", "must be an object")
		}
	}

	adapterInputs := make(map[string]any, len(inputs)+1)
	for key, value := range inputs {
		if key != "backend" {
			adapterInputs[key] = value
		}
	}
	adapterInputs["channel"] = channel
	return normalizedRequest{backend: backend, operation: strings.TrimPrefix(name, "notifier."), inputs: adapterInputs}, nil
}

func requiredInputs(name string) ([]string, bool) {
	switch name {
	case OperationSend:
		return []string{"text"}, true
	case OperationUpdate:
		return []string{"message_id", "text"}, true
	case OperationReact:
		return []string{"message_id", "emoji"}, true
	case OperationUpload:
		return []string{"filename", "content"}, true
	default:
		return nil, false
	}
}

func resolveString(inputs map[string]any, field, fallback string, required bool) (string, error) {
	value, exists := inputs[field]
	if !exists {
		if strings.TrimSpace(fallback) == "" && required {
			return fallback, invalidInput(field, "is required")
		}
		return fallback, nil
	}
	stringValue, ok := value.(string)
	if !ok {
		return stringValue, invalidInput(field, "must be a string")
	}
	if strings.TrimSpace(stringValue) == "" {
		return stringValue, invalidInput(field, "must not be blank")
	}
	return stringValue, nil
}

func validateString(inputs map[string]any, field string, required bool) error {
	_, err := resolveString(inputs, field, "", required)
	return err
}

func invalidInput(field, reason string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidInput, field, reason)
}
