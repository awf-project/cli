package notifierslack

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
	notifier "github.com/awf-project/cli/plugins/notifier/contract"
)

type SlackConfig struct {
	Token          string
	DefaultChannel string
}

type Plugin struct {
	mu          sync.RWMutex
	client      *Client
	config      SlackConfig
	initialized bool
	schemas     map[string]sdk.OperationMeta
}

func NewPlugin(doer httpx.HTTPDoer, logger retry.Logger) *Plugin {
	return &Plugin{
		client:  NewClient(doer, logger),
		schemas: slackOperationSchemas(""),
	}
}

func (p *Plugin) Name() string {
	return "notifier-slack"
}

func (p *Plugin) Version() string {
	return "1.0.0"
}

func (p *Plugin) Init(_ context.Context, config map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.config = SlackConfig{}
	p.initialized = false
	p.schemas = slackOperationSchemas("")

	token, ok := config["token"]
	if !ok {
		return invalidConfigurationError("token", "is required")
	}
	tokenText, ok := token.(string)
	if !ok {
		return invalidConfigurationError("token", "must be a string")
	}
	if strings.TrimSpace(tokenText) == "" {
		return invalidConfigurationError("token", "must be nonblank")
	}

	defaultChannel := ""
	if value, exists := config["default_channel"]; exists {
		channel, channelOK := value.(string)
		if !channelOK {
			return invalidConfigurationError("default_channel", "must be a string")
		}
		if strings.TrimSpace(channel) == "" {
			return invalidConfigurationError("default_channel", "must be nonblank")
		}
		defaultChannel = channel
	}

	p.config = SlackConfig{Token: tokenText, DefaultChannel: defaultChannel}
	p.initialized = true
	p.schemas = slackOperationSchemas(defaultChannel)
	return nil
}

func (p *Plugin) Shutdown(_ context.Context) error {
	return nil
}

func (p *Plugin) Operations() []string {
	return []string{"send", "update", "react", "upload", "thread_replies"}
}

func (p *Plugin) HandleOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	switch name {
	case "send", "update", "react", "upload", "thread_replies":
	default:
		return nil, &unknownOperationError{name: name}
	}

	p.mu.RLock()
	config := p.config
	initialized := p.initialized
	p.mu.RUnlock()
	if !initialized {
		return nil, invalidConfigurationError("token", "is required")
	}
	resolvedInputs := inputsWithDefaultChannel(inputs, config.DefaultChannel)

	var (
		data map[string]any
		err  error
	)
	switch name {
	case "send":
		data, err = p.client.send(ctx, config, resolvedInputs)
	case "update":
		data, err = p.client.update(ctx, config, resolvedInputs)
	case "react":
		data, err = p.client.react(ctx, config, resolvedInputs)
	case "upload":
		data, err = p.client.upload(ctx, config, resolvedInputs)
	case "thread_replies":
		data, err = p.client.threadReplies(ctx, config, resolvedInputs)
	}
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("", data), nil
}

func inputsWithDefaultChannel(inputs map[string]any, defaultChannel string) map[string]any {
	if defaultChannel == "" {
		return inputs
	}
	if channel, exists := inputs["channel"]; exists {
		channelText, ok := channel.(string)
		if !ok || strings.TrimSpace(channelText) != "" {
			return inputs
		}
	}

	resolved := make(map[string]any, len(inputs)+1)
	for name, value := range inputs {
		resolved[name] = value
	}
	resolved["channel"] = defaultChannel
	return resolved
}

type unknownOperationError struct {
	name string
}

func (e *unknownOperationError) Error() string {
	return fmt.Sprintf("notifier-slack: invalid input: operation: unknown operation %q", e.name)
}

func (*unknownOperationError) Unwrap() error {
	return sdk.ErrInvalidInput
}

func (p *Plugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	metadata, ok := p.schemas[name]
	if !ok {
		return sdk.OperationMeta{}, false
	}
	return cloneOperationMeta(&metadata), true
}

type configurationError struct {
	field  string
	reason string
}

func (e *configurationError) Error() string {
	return fmt.Sprintf("notifier-slack: invalid configuration: %s: %s", e.field, e.reason)
}

func (*configurationError) Unwrap() error {
	return sdk.ErrInvalidInput
}

func invalidConfigurationError(field, reason string) error {
	return &configurationError{field: field, reason: reason}
}

func slackOperationSchemas(defaultChannel string) map[string]sdk.OperationMeta {
	contracts := notifier.Contracts(notifier.Defaults{
		Backend: "notifier-slack",
		Channel: defaultChannel,
	})
	schemas := make(map[string]sdk.OperationMeta, len(contracts)+1)
	for _, operationContract := range contracts[:3] {
		name := strings.TrimPrefix(operationContract.Name, "notifier.")
		schemas[name] = operationMeta(operationContract)
	}

	upload := operationMeta(contracts[3])
	upload.Inputs = append(upload.Inputs,
		newInputMeta("initial_comment", sdk.InputTypeString, false, "", "", false),
		newInputMeta("thread_id", sdk.InputTypeString, false, "", "", false),
	)
	sort.Slice(upload.Inputs, func(i, j int) bool { return upload.Inputs[i].Name < upload.Inputs[j].Name })
	upload.Outputs = append(upload.Outputs,
		newOutputMeta("name", sdk.InputTypeString),
		newOutputMeta("title", sdk.InputTypeString),
	)
	schemas["upload"] = upload

	channelRequired := defaultChannel == ""
	channelValidation := ""
	if !channelRequired {
		channelValidation = "nonblank"
	}
	schemas["thread_replies"] = sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			newInputMeta("channel", sdk.InputTypeString, channelRequired, defaultChannel, channelValidation, !channelRequired),
			newInputMeta("thread_id", sdk.InputTypeString, true, "", "", false),
		},
		Outputs: []sdk.OutputMeta{newOutputMeta("replies", sdk.InputTypeArray)},
	}
	return schemas
}

func operationMeta(operationContract notifier.Contract) sdk.OperationMeta {
	names := make([]string, 0, len(operationContract.Inputs))
	for name := range operationContract.Inputs {
		// Only the portable notifier router selects a backend.
		if name == "backend" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	inputs := make([]sdk.InputMeta, 0, len(names))
	for _, name := range names {
		input := operationContract.Inputs[name]
		defaultValue, hasDefault := input.Default.(string)
		inputs = append(inputs, newInputMeta(
			name, input.Type, input.Required, defaultValue, input.Validation, hasDefault,
		))
	}

	outputs := make([]sdk.OutputMeta, 0, len(operationContract.Outputs))
	for _, name := range operationContract.Outputs {
		outputType := sdk.InputTypeString
		if name == "ok" {
			outputType = sdk.InputTypeBoolean
		}
		outputs = append(outputs, newOutputMeta(name, outputType))
	}
	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

func newInputMeta(name, inputType string, required bool, defaultValue, validation string, hasDefault bool) sdk.InputMeta {
	if hasDefault {
		// The SDK requires JSON for explicit defaults. Strings always marshal.
		b, _ := json.Marshal(defaultValue)
		defaultValue = string(b)
	}
	return sdk.InputMeta{
		Name: name, Type: inputType, Required: required,
		Default: defaultValue, Description: strings.ReplaceAll(name, "_", " "),
		Validation: validation, HasDefault: hasDefault,
		ExamplesAvailable: true, Examples: []any{schemaExample(name, inputType)},
	}
}

func newOutputMeta(name, outputType string) sdk.OutputMeta {
	return sdk.OutputMeta{
		Name: name, Type: outputType,
		Description:       strings.ReplaceAll(name, "_", " "),
		ExamplesAvailable: true, Examples: []any{schemaExample(name, outputType)},
	}
}

func schemaExample(name, valueType string) any {
	switch {
	case valueType == sdk.InputTypeObject:
		return map[string]any{}
	case valueType == sdk.InputTypeBoolean:
		return true
	case valueType == sdk.InputTypeArray:
		return []any{map[string]any{
			"message_id": "123", "text": "sample", "thread_id": "123", "user": "sample",
		}}
	case name == "channel":
		return "C123"
	case strings.HasSuffix(name, "_id"):
		return "123"
	default:
		return "sample"
	}
}

func cloneOperationMeta(source *sdk.OperationMeta) sdk.OperationMeta {
	metadata := *source
	metadata.Inputs = make([]sdk.InputMeta, len(source.Inputs))
	copy(metadata.Inputs, source.Inputs)
	for index := range metadata.Inputs {
		metadata.Inputs[index].Examples = cloneExamples(metadata.Inputs[index].Examples)
	}
	metadata.Outputs = make([]sdk.OutputMeta, len(source.Outputs))
	copy(metadata.Outputs, source.Outputs)
	for index := range metadata.Outputs {
		metadata.Outputs[index].Examples = cloneExamples(metadata.Outputs[index].Examples)
	}
	return metadata
}

func cloneExamples(examples []any) []any {
	cloned := make([]any, len(examples))
	for index, example := range examples {
		switch value := example.(type) {
		case map[string]any:
			cloned[index] = maps.Clone(value)
		case []any:
			items := make([]any, len(value))
			for itemIndex, item := range value {
				if fields, ok := item.(map[string]any); ok {
					fieldCopy := make(map[string]any, len(fields))
					for key, fieldValue := range fields {
						fieldCopy[key] = fieldValue
					}
					items[itemIndex] = fieldCopy
					continue
				}
				items[itemIndex] = item
			}
			cloned[index] = items
		default:
			cloned[index] = example
		}
	}
	return cloned
}

var (
	_ sdk.Plugin                  = (*Plugin)(nil)
	_ sdk.OperationProvider       = (*Plugin)(nil)
	_ sdk.OperationSchemaProvider = (*Plugin)(nil)
)
