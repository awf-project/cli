package contract

import (
	"errors"
	"fmt"
	"strings"
)

var ErrInvalidInput = errors.New("notifier: invalid input")

const emptyString = ""

type NormalizedRequest struct {
	QualifiedOperation string
	Inputs             map[string]any
}

func Normalize(operation string, inputs map[string]any, defaults Defaults) (NormalizedRequest, error) {
	required, known := requiredInputs(operation)
	if !known {
		return NormalizedRequest{}, invalidInput("operation", fmt.Sprintf("unknown operation %q", operation))
	}

	backend, err := resolveString(inputs, "backend", defaults.Backend, true)
	if err != nil {
		return NormalizedRequest{}, err
	}
	if reason := backendNameProblem(backend); reason != "" {
		return NormalizedRequest{}, invalidInput("backend", reason)
	}

	channel, err := resolveString(inputs, "channel", defaults.Channel, true)
	if err != nil {
		return NormalizedRequest{}, err
	}

	for _, field := range required {
		if validationErr := validateString(inputs, field, true); validationErr != nil {
			return NormalizedRequest{}, validationErr
		}
	}
	for _, field := range []string{"thread_id", "title"} {
		if validationErr := validateString(inputs, field, false); validationErr != nil {
			return NormalizedRequest{}, validationErr
		}
	}
	if rich, exists := inputs["rich"]; exists {
		switch rich.(type) {
		case map[string]any, map[string]string:
		default:
			return NormalizedRequest{}, invalidInput("rich", "must be an object")
		}
	}

	normalizedInputs := make(map[string]any, len(inputs)+1)
	for key, value := range inputs {
		if key != "backend" {
			normalizedInputs[key] = value
		}
	}
	normalizedInputs["channel"] = channel

	return NormalizedRequest{
		QualifiedOperation: backend + "." + strings.TrimPrefix(operation, "notifier."),
		Inputs:             normalizedInputs,
	}, nil
}

func requiredInputs(operation string) ([]string, bool) {
	switch operation {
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
			return emptyString, invalidInput(field, "is required")
		}
		return fallback, nil
	}

	stringValue, ok := value.(string)
	if !ok {
		return emptyString, invalidInput(field, "must be a string")
	}
	if strings.TrimSpace(stringValue) == "" {
		return emptyString, invalidInput(field, "must not be blank")
	}
	return stringValue, nil
}

func validateString(inputs map[string]any, field string, required bool) error {
	_, err := resolveString(inputs, field, "", required)
	return err
}

func backendNameProblem(name string) string {
	switch {
	case strings.TrimSpace(name) == "":
		return "must not be blank"
	case strings.Contains(name, "."):
		return "must not contain dots"
	case name == "notifier":
		return "is reserved"
	default:
		return emptyString
	}
}

func invalidInput(field, reason string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidInput, field, reason)
}
