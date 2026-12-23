package notifierdiscord

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/retry"
	notifier "github.com/awf-project/cli/plugins/notifier/contract"
)

const maxDiscordResponseBytes = 1 << 20

type discordConfig struct {
	botToken   string
	webhookURL string
}

type Plugin struct {
	mu      sync.RWMutex
	client  *Client
	config  discordConfig
	schemas map[string]sdk.OperationMeta
}

func NewPlugin(doer httpx.HTTPDoer, logger retry.Logger) *Plugin {
	return &Plugin{
		client:  NewClient(doer, logger),
		schemas: discordOperationSchemas(),
	}
}

func (*Plugin) Name() string {
	return "notifier-discord"
}

func (*Plugin) Version() string {
	return discordPluginVersion
}

func (p *Plugin) Init(_ context.Context, config map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.config = discordConfig{}
	botToken, err := discordOptionalCredential(config, "bot_token")
	if err != nil {
		return err
	}
	webhookURL, err := discordOptionalCredential(config, "webhook_url")
	if err != nil {
		return err
	}
	if strings.TrimSpace(botToken) == "" && strings.TrimSpace(webhookURL) == "" {
		return discordInvalidConfigurationError("bot_token or webhook_url", "at least one is required")
	}
	p.config = discordConfig{botToken: botToken, webhookURL: webhookURL}
	return nil
}

func (*Plugin) Shutdown(context.Context) error {
	return nil
}

func (*Plugin) Operations() []string {
	return []string{"send", "update", "react", "upload", "webhook", "thread_create"}
}

func (p *Plugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if _, ok := p.GetOperationSchema(name); !ok {
		return nil, discordInvalidOperationError(fmt.Sprintf(`operation: unknown operation %q`, name))
	}
	p.mu.RLock()
	config := p.config
	p.mu.RUnlock()
	if name == "webhook" && strings.TrimSpace(config.webhookURL) == "" {
		return nil, discordInvalidOperationError(`operation "webhook" requires webhook_url`)
	}
	if name != "webhook" {
		if strings.TrimSpace(config.botToken) == "" {
			return nil, discordInvalidOperationError(fmt.Sprintf(`operation %q requires bot_token`, name))
		}
	}

	var (
		data map[string]any
		err  error
	)
	switch name {
	case "send":
		data, err = p.client.send(ctx, config, inputs)
	case "update":
		data, err = p.client.update(ctx, config, inputs)
	case "react":
		data, err = p.client.react(ctx, config, inputs)
	case "upload":
		data, err = p.client.upload(ctx, config, inputs)
	case "webhook":
		if rich, exists := inputs["rich"]; exists {
			if _, richErr := discordWebhookEmbeds(rich); richErr != nil {
				return nil, richErr
			}
		}
		data, err = p.client.webhook(ctx, config, inputs)
	case "thread_create":
		data, err = p.client.threadCreate(ctx, config, inputs)
	}
	if err != nil {
		return nil, err
	}
	return &sdk.OperationResult{Success: true, Data: data}, nil
}

type discordInvalidOperationError string

func (e discordInvalidOperationError) Error() string {
	return "notifier-discord: invalid input: " + string(e)
}

func (discordInvalidOperationError) Unwrap() error { return sdk.ErrInvalidInput }

func (p *Plugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	metadata, ok := p.schemas[name]
	if !ok {
		return sdk.OperationMeta{}, false
	}
	return discordCloneOperationMeta(&metadata), true
}

func discordWebhookEmbeds(rich any) ([]any, error) {
	richObject, ok := rich.(map[string]any)
	if !ok || richObject == nil {
		return nil, fmt.Errorf("%w: notifier-discord webhook rich must be an object", sdk.ErrInvalidInput)
	}
	embeds, ok := richObject["embeds"].([]any)
	if !ok || embeds == nil {
		return nil, fmt.Errorf("%w: notifier-discord webhook rich.embeds must be an array", sdk.ErrInvalidInput)
	}
	for _, embed := range embeds {
		object, objectOK := embed.(map[string]any)
		if !objectOK || object == nil {
			return nil, fmt.Errorf("%w: notifier-discord webhook rich.embeds entries must be objects", sdk.ErrInvalidInput)
		}
	}
	return embeds, nil
}

func discordOptionalCredential(config map[string]any, name string) (string, error) {
	value, exists := config[name]
	if !exists {
		var credential string
		return credential, nil
	}
	credential, ok := value.(string)
	if !ok {
		var emptyCredential string
		return emptyCredential, discordInvalidConfigurationError(name, "must be a string")
	}
	return credential, nil
}

type discordConfigurationError struct {
	field  string
	reason string
}

func (e *discordConfigurationError) Error() string {
	return fmt.Sprintf("notifier-discord: invalid configuration: %s: %s", e.field, e.reason)
}

func (*discordConfigurationError) Unwrap() error { return sdk.ErrInvalidInput }

func discordInvalidConfigurationError(field, reason string) error {
	return &discordConfigurationError{field: field, reason: reason}
}

func discordOperationSchemas() map[string]sdk.OperationMeta {
	contracts := notifier.Contracts(notifier.Defaults{Backend: "notifier-discord"})
	schemas := make(map[string]sdk.OperationMeta, len(contracts)+2)
	for _, operationContract := range contracts {
		name := strings.TrimPrefix(operationContract.Name, "notifier.")
		schemas[name] = discordOperationMeta(operationContract)
	}
	schemas["webhook"] = sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			newDiscordInputMeta("rich", sdk.InputTypeObject, false, "", "", false),
			newDiscordInputMeta("text", sdk.InputTypeString, true, "", "", false),
		},
		Outputs: []sdk.OutputMeta{newDiscordOutputMeta("message_id", sdk.InputTypeString)},
	}
	schemas["thread_create"] = sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			newDiscordInputMeta("channel", sdk.InputTypeString, true, "", "", false),
			newDiscordInputMeta("message_id", sdk.InputTypeString, true, "", "", false),
			newDiscordInputMeta("name", sdk.InputTypeString, true, "", "", false),
		},
		Outputs: []sdk.OutputMeta{newDiscordOutputMeta("thread_id", sdk.InputTypeString)},
	}
	return schemas
}

func discordOperationMeta(operationContract notifier.Contract) sdk.OperationMeta {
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
		inputs = append(inputs, newDiscordInputMeta(name, input.Type, input.Required, defaultValue, input.Validation, hasDefault))
	}
	outputs := make([]sdk.OutputMeta, 0, len(operationContract.Outputs))
	for _, name := range operationContract.Outputs {
		outputType := sdk.InputTypeString
		if name == "ok" {
			outputType = sdk.InputTypeBoolean
		}
		outputs = append(outputs, newDiscordOutputMeta(name, outputType))
	}
	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

func newDiscordInputMeta(name, inputType string, required bool, defaultValue, validation string, hasDefault bool) sdk.InputMeta {
	if hasDefault {
		// The SDK requires JSON for explicit defaults. Strings always marshal.
		b, _ := json.Marshal(defaultValue)
		defaultValue = string(b)
	}
	return sdk.InputMeta{
		Name: name, Type: inputType, Required: required,
		Default: defaultValue, Description: strings.ReplaceAll(name, "_", " "),
		Validation: validation, HasDefault: hasDefault,
		ExamplesAvailable: true, Examples: []any{discordSchemaExample(name, inputType)},
	}
}

func newDiscordOutputMeta(name, outputType string) sdk.OutputMeta {
	return sdk.OutputMeta{
		Name: name, Type: outputType, Description: strings.ReplaceAll(name, "_", " "),
		ExamplesAvailable: true, Examples: []any{discordSchemaExample(name, outputType)},
	}
}

func discordSchemaExample(name, valueType string) any {
	switch {
	case valueType == sdk.InputTypeBoolean:
		return true
	case valueType == sdk.InputTypeObject:
		return map[string]any{"embeds": []any{map[string]any{"description": "sample"}}}
	case name == "channel":
		return "123456789012345678"
	case strings.HasSuffix(name, "_id"):
		return "123"
	default:
		return "sample"
	}
}

func discordCloneOperationMeta(source *sdk.OperationMeta) sdk.OperationMeta {
	metadata := *source
	metadata.Inputs = make([]sdk.InputMeta, len(source.Inputs))
	copy(metadata.Inputs, source.Inputs)
	for index := range metadata.Inputs {
		metadata.Inputs[index].Examples = discordCloneExamples(metadata.Inputs[index].Examples)
	}
	metadata.Outputs = make([]sdk.OutputMeta, len(source.Outputs))
	copy(metadata.Outputs, source.Outputs)
	for index := range metadata.Outputs {
		metadata.Outputs[index].Examples = discordCloneExamples(metadata.Outputs[index].Examples)
	}
	return metadata
}

func discordCloneExamples(examples []any) []any {
	encoded, err := json.Marshal(examples)
	if err != nil {
		return discordShallowCloneExamples(examples)
	}
	var cloned []any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return discordShallowCloneExamples(examples)
	}
	return cloned
}

func discordShallowCloneExamples(examples []any) []any {
	cloned := make([]any, len(examples))
	copy(cloned, examples)
	return cloned
}

var (
	_ sdk.Plugin                  = (*Plugin)(nil)
	_ sdk.OperationProvider       = (*Plugin)(nil)
	_ sdk.OperationSchemaProvider = (*Plugin)(nil)
)
