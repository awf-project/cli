package notifierdiscord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifier "github.com/awf-project/cli/plugins/notifier/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDiscordPluginExposesPortableAndDirectSchemas(t *testing.T) {
	plugin := NewPlugin(nil, nil)
	assert.Equal(t, "notifier-discord", plugin.Name())
	assert.Equal(t, "1.0.0", plugin.Version())

	wantOperations := []string{"send", "update", "react", "upload", "webhook", "thread_create"}
	assert.Equal(t, wantOperations, plugin.Operations())

	var _ sdk.Plugin = plugin
	var _ sdk.OperationProvider = plugin
	var _ sdk.OperationSchemaProvider = plugin

	require.NoError(t, plugin.Init(context.Background(), map[string]any{"bot_token": "bot-secret"}))
	require.NoError(t, plugin.Shutdown(context.Background()))

	for _, portable := range notifier.Contracts(notifier.Defaults{Backend: "notifier-discord"}) {
		name := strings.TrimPrefix(portable.Name, "notifier.")
		got, ok := plugin.GetOperationSchema(name)
		require.True(t, ok, "schema missing for %s", name)
		assert.Equal(t, discordContractMeta(portable), got)
	}

	wantWebhook := sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			discordInputMeta("rich", sdk.InputTypeObject, false, "", ""),
			discordInputMeta("text", sdk.InputTypeString, true, "", ""),
		},
		Outputs: []sdk.OutputMeta{discordOutputMeta("message_id", sdk.InputTypeString)},
	}
	wantThreadCreate := sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			discordInputMeta("channel", sdk.InputTypeString, true, "", ""),
			discordInputMeta("message_id", sdk.InputTypeString, true, "", ""),
			discordInputMeta("name", sdk.InputTypeString, true, "", ""),
		},
		Outputs: []sdk.OutputMeta{discordOutputMeta("thread_id", sdk.InputTypeString)},
	}

	webhook, ok := plugin.GetOperationSchema("webhook")
	require.True(t, ok)
	assert.Equal(t, wantWebhook, webhook)
	threadCreate, ok := plugin.GetOperationSchema("thread_create")
	require.True(t, ok)
	assert.Equal(t, wantThreadCreate, threadCreate)

	webhook.Inputs[0].Description = "mutated"
	webhook.Inputs[0].Examples[0] = map[string]any{"credential": "leaked"}
	webhook.Outputs[0].Description = "mutated"
	webhookAgain, ok := plugin.GetOperationSchema("webhook")
	require.True(t, ok)
	assert.Equal(t, wantWebhook, webhookAgain)

	unknown, ok := plugin.GetOperationSchema("missing")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, unknown)

	t.Run("webhook rich embeds validation", func(t *testing.T) {
		tests := []struct {
			name      string
			inputs    map[string]any
			wantError bool
		}{
			{name: "absent", inputs: map[string]any{"text": "sample"}},
			{name: "valid embeds", inputs: map[string]any{"text": "sample", "rich": map[string]any{"embeds": []any{map[string]any{"description": "unchanged"}}}}},
			{name: "null rich", inputs: map[string]any{"text": "sample", "rich": nil}, wantError: true},
			{name: "wrong rich type", inputs: map[string]any{"text": "sample", "rich": []any{}}, wantError: true},
			{name: "missing embeds", inputs: map[string]any{"text": "sample", "rich": map[string]any{}}, wantError: true},
			{name: "null embeds", inputs: map[string]any{"text": "sample", "rich": map[string]any{"embeds": nil}}, wantError: true},
			{name: "wrong embeds type", inputs: map[string]any{"text": "sample", "rich": map[string]any{"embeds": map[string]any{}}}, wantError: true},
			{name: "null embed", inputs: map[string]any{"text": "sample", "rich": map[string]any{"embeds": []any{nil}}}, wantError: true},
			{name: "non-object embed", inputs: map[string]any{"text": "sample", "rich": map[string]any{"embeds": []any{"not-an-object"}}}, wantError: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				doer := &discordWebhookDoer{}
				webhookPlugin := NewPlugin(doer, nil)
				require.NoError(t, webhookPlugin.Init(context.Background(), map[string]any{"webhook_url": "https://discord.invalid/secret"}))

				result, err := webhookPlugin.HandleOperation(context.Background(), "webhook", tt.inputs)
				if tt.wantError {
					require.Error(t, err)
					assert.ErrorIs(t, err, sdk.ErrInvalidInput)
					assert.Nil(t, result)
					assert.Equal(t, 0, doer.calls)
					return
				}

				require.NoError(t, err)
				require.NotNil(t, result)
				assert.True(t, result.Success)
				assert.Equal(t, "123", result.Data["message_id"])
				assert.Equal(t, 1, doer.calls)
				require.Equal(t, "https://discord.invalid/secret?wait=true", doer.requestURL)

				if rich, hasRich := tt.inputs["rich"]; hasRich {
					richObject := rich.(map[string]any) // controlled valid test input
					var payload map[string]any
					require.NoError(t, json.Unmarshal(doer.requestBody, &payload))
					assert.Equal(t, richObject["embeds"], payload["embeds"])
				}
			})
		}
	})

	for _, operation := range wantOperations {
		meta, found := plugin.GetOperationSchema(operation)
		require.True(t, found, "schema missing for %s", operation)
		assertDiscordExamplesAreSafe(t, meta)
	}

	contents, err := os.ReadFile("plugin.yaml")
	require.NoError(t, err)
	type configField struct {
		Type        string `yaml:"type"`
		Required    bool   `yaml:"required"`
		Description string `yaml:"description"`
	}
	var manifest struct {
		Name         string                 `yaml:"name"`
		Version      string                 `yaml:"version"`
		Description  string                 `yaml:"description"`
		AWFVersion   string                 `yaml:"awf_version"`
		Author       string                 `yaml:"author"`
		License      string                 `yaml:"license"`
		Capabilities []string               `yaml:"capabilities"`
		Config       map[string]configField `yaml:"config"`
	}
	require.NoError(t, yaml.Unmarshal(contents, &manifest))
	assert.Equal(t, "notifier-discord", manifest.Name)
	assert.Equal(t, "1.0.0", manifest.Version)
	assert.Equal(t, "Discord adapter for the AWF notifier port", manifest.Description)
	assert.Equal(t, ">=0.7.0", manifest.AWFVersion)
	assert.Equal(t, "AWF Project", manifest.Author)
	assert.Equal(t, "MIT", manifest.License)
	assert.Equal(t, []string{"operations"}, manifest.Capabilities)
	assert.Equal(t, map[string]configField{
		"bot_token": {
			Type: "string", Required: false,
			Description: "Discord Bot token (pour les operations completes)",
		},
		"webhook_url": {
			Type: "string", Required: false,
			Description: "Discord Webhook URL (pour l'envoi simple sans bot)",
		},
	}, manifest.Config)
}

func TestDiscordPluginValidatesConfiguration(t *testing.T) {
	tests := []struct {
		name       string
		config     map[string]any
		wantError  string
		secretText string
	}{
		{name: "bot token", config: map[string]any{"bot_token": "bot-secret"}},
		{name: "webhook URL", config: map[string]any{"webhook_url": "https://discord.invalid/webhook-secret"}},
		{name: "both credentials", config: map[string]any{"bot_token": "bot-secret", "webhook_url": "https://discord.invalid/webhook-secret"}},
		{name: "missing credentials", config: nil, wantError: "notifier-discord: invalid configuration: bot_token or webhook_url: at least one is required"},
		{name: "blank credentials", config: map[string]any{"bot_token": " \t ", "webhook_url": "\n"}, wantError: "notifier-discord: invalid configuration: bot_token or webhook_url: at least one is required"},
		{name: "bot token wrong type", config: map[string]any{"bot_token": map[string]any{"value": "bot-canary"}}, secretText: "bot-canary"},
		{name: "webhook URL wrong type", config: map[string]any{"webhook_url": []string{"webhook-canary"}}, secretText: "webhook-canary"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := NewPlugin(nil, nil)
			err := plugin.Init(context.Background(), tt.config)
			if tt.wantError == "" && tt.secretText == "" {
				require.NoError(t, err)
				if tt.name == "webhook URL" {
					result, operationErr := plugin.HandleOperation(context.Background(), "send", map[string]any{"text": "sample"})
					assert.Nil(t, result)
					assert.ErrorIs(t, operationErr, sdk.ErrInvalidInput)
				}
				assert.NoError(t, plugin.Shutdown(context.Background()))
				return
			}

			require.Error(t, err)
			assert.True(t, errors.Is(err, sdk.ErrInvalidInput))
			if tt.wantError != "" {
				assert.EqualError(t, err, tt.wantError)
			}
			if tt.secretText != "" {
				assert.NotContains(t, err.Error(), tt.secretText)
			}
		})
	}
}

func TestDiscordPluginMapsPortableOutputs(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		response  string
		want      map[string]any
	}{
		{
			name: "send", operation: "send",
			inputs:   map[string]any{"channel": "C123", "text": "hello", "rich": map[string]any{"embeds": []any{map[string]any{"description": "native"}}}},
			response: `{"id":"M123","channel_id":"C123","embeds":[{"description":"native"}],"webhook_id":"W123","thread":{"id":"T123"}}`,
			want:     map[string]any{"message_id": "M123", "channel": "C123"},
		},
		{
			name: "update", operation: "update",
			inputs:   map[string]any{"channel": "C123", "message_id": "M123", "text": "updated"},
			response: `{"id":"M123","channel_id":"C123","embeds":[],"webhook_id":"W123"}`,
			want:     map[string]any{"message_id": "M123"},
		},
		{
			name: "react", operation: "react",
			inputs:   map[string]any{"channel": "C123", "message_id": "M123", "emoji": "eyes"},
			response: "",
			want:     map[string]any{"ok": true},
		},
		{
			name: "upload", operation: "upload",
			inputs:   map[string]any{"channel": "C123", "filename": "report.txt", "content": "report", "title": "Portable title"},
			response: `{"id":"M123","channel_id":"C123","attachments":[{"id":"F123","url":"https://cdn.discord.invalid/F123","filename":"report.txt"}],"embeds":[],"webhook_id":"W123"}`,
			want:     map[string]any{"file_id": "F123", "permalink": "https://cdn.discord.invalid/F123"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			plugin := NewPlugin(discordDoerFunc(func(*http.Request) (*http.Response, error) {
				calls++
				status := http.StatusOK
				if tt.operation == "react" {
					status = http.StatusNoContent
				}
				return discordResponse(status, tt.response), nil
			}), nil)
			require.NoError(t, plugin.Init(context.Background(), map[string]any{"bot_token": "bot-test"}))

			result, err := plugin.HandleOperation(context.Background(), tt.operation, tt.inputs)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Empty(t, result.Output)
			assert.Empty(t, result.Error)
			assert.Equal(t, tt.want, result.Data)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestDiscordPluginDispatchesDirectOperations(t *testing.T) {
	t.Run("webhook", func(t *testing.T) {
		plugin := NewPlugin(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, "https://discord.invalid/hooks/webhook-canary?wait=true", request.URL.String())
			assert.JSONEq(t, `{"content":"hello"}`, string(mustReadDiscordBody(t, request)))
			return discordResponse(http.StatusOK, `{"id":"M123"}`), nil
		}), nil)
		require.NoError(t, plugin.Init(context.Background(), map[string]any{"webhook_url": "https://discord.invalid/hooks/webhook-canary"}))

		result, err := plugin.HandleOperation(context.Background(), "webhook", map[string]any{"text": "hello"})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{"message_id": "M123"}, result.Data)
	})

	t.Run("thread create", func(t *testing.T) {
		plugin := NewPlugin(discordDoerFunc(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, "https://discord.com/api/v10/channels/C123/messages/M123/threads", request.URL.String())
			assert.Equal(t, "Bot bot-test", request.Header.Get("Authorization"))
			assert.JSONEq(t, `{"name":"incident"}`, string(mustReadDiscordBody(t, request)))
			return discordResponse(http.StatusOK, `{"id":"T123"}`), nil
		}), nil)
		require.NoError(t, plugin.Init(context.Background(), map[string]any{"bot_token": "bot-test"}))

		result, err := plugin.HandleOperation(context.Background(), "thread_create", map[string]any{
			"channel": "C123", "message_id": "M123", "name": "incident",
		})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{"thread_id": "T123"}, result.Data)
	})

	t.Run("webhook credential does not authorize bot operations", func(t *testing.T) {
		calls := 0
		plugin := NewPlugin(discordDoerFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return discordResponse(http.StatusOK, `{}`), nil
		}), nil)
		require.NoError(t, plugin.Init(context.Background(), map[string]any{"webhook_url": "https://discord.invalid/hooks/test"}))

		result, err := plugin.HandleOperation(context.Background(), "thread_create", nil)

		assert.Nil(t, result)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.EqualError(t, err, `notifier-discord: invalid input: operation "thread_create" requires bot_token`)
		assert.Equal(t, 0, calls)
	})

	t.Run("unknown operation", func(t *testing.T) {
		result, err := NewPlugin(nil, nil).HandleOperation(context.Background(), "missing", nil)

		assert.Nil(t, result)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.EqualError(t, err, `notifier-discord: invalid input: operation: unknown operation "missing"`)
	})
}

func TestDiscordPluginSanitizesFailures(t *testing.T) {
	const (
		botTokenCanary  = "bot-token-canary" //nolint:gosec // Controlled test credential used to verify redaction.
		webhookCanary   = "https://discord.invalid/hooks/webhook-path-canary"
		payloadCanary   = "payload-canary"
		bodyCanary      = "raw-body-canary"
		transportCanary = "transport-canary"
	)
	logger := &discordRecordingLogger{}
	attempts := 0
	plugin := NewPlugin(discordDoerFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts < 3 {
			response := discordResponse(http.StatusTooManyRequests, bodyCanary)
			response.Header.Set("Retry-After", "0.001")
			return response, nil
		}
		return nil, errors.New(transportCanary)
	}), logger)
	require.NoError(t, plugin.Init(context.Background(), map[string]any{
		"bot_token": botTokenCanary, "webhook_url": webhookCanary,
	}))

	result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{
		"channel": "C123", "text": payloadCanary,
	})

	assert.Nil(t, result)
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.EqualError(t, err, "notifier-discord: operation failed: send")
	sdkResult := sdk.NewErrorResult(err.Error())
	assert.Equal(t, "notifier-discord: operation failed: send", sdkResult.Error)

	var logs strings.Builder
	for _, entry := range logger.entries {
		logs.WriteString(entry.message)
		for _, field := range entry.fields {
			fmt.Fprint(&logs, field)
		}
	}
	assert.Contains(t, logs.String(), "send")

	var examples strings.Builder
	for _, operation := range plugin.Operations() {
		meta, ok := plugin.GetOperationSchema(operation)
		require.True(t, ok)
		fmt.Fprint(&examples, meta)
	}
	diagnostics := err.Error() + sdkResult.Error + logs.String() + examples.String()
	for _, forbidden := range []string{
		botTokenCanary, webhookCanary, "webhook-path-canary", payloadCanary,
		bodyCanary, transportCanary, "Authorization", "discord.com/api", "hooks/",
	} {
		assert.NotContains(t, diagnostics, forbidden)
	}
	assert.Equal(t, 3, attempts)
}

func mustReadDiscordBody(t *testing.T, request *http.Request) []byte {
	t.Helper()
	body, err := io.ReadAll(request.Body)
	require.NoError(t, err)
	return body
}

func discordContractMeta(contract notifier.Contract) sdk.OperationMeta {
	names := make([]string, 0, len(contract.Inputs))
	for name := range contract.Inputs {
		if name == "backend" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	inputs := make([]sdk.InputMeta, 0, len(names))
	for _, name := range names {
		input := contract.Inputs[name]
		defaultValue, hasDefault := input.Default.(string)
		meta := discordInputMeta(name, input.Type, input.Required, defaultValue, input.Validation)
		meta.HasDefault = hasDefault
		inputs = append(inputs, meta)
	}

	outputs := make([]sdk.OutputMeta, 0, len(contract.Outputs))
	for _, name := range contract.Outputs {
		outputType := sdk.InputTypeString
		if name == "ok" {
			outputType = sdk.InputTypeBoolean
		}
		outputs = append(outputs, discordOutputMeta(name, outputType))
	}
	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

func discordInputMeta(name, inputType string, required bool, defaultValue, validation string) sdk.InputMeta {
	return sdk.InputMeta{
		Name: name, Type: inputType, Required: required,
		Default: defaultValue, Description: strings.ReplaceAll(name, "_", " "),
		Validation: validation, HasDefault: defaultValue != "",
		ExamplesAvailable: true, Examples: []any{discordExampleValue(name, inputType)},
	}
}

func discordOutputMeta(name, outputType string) sdk.OutputMeta {
	return sdk.OutputMeta{
		Name: name, Type: outputType,
		Description:       strings.ReplaceAll(name, "_", " "),
		ExamplesAvailable: true, Examples: []any{discordExampleValue(name, outputType)},
	}
}

func discordExampleValue(name, valueType string) any {
	if valueType == sdk.InputTypeBoolean {
		return true
	}
	if valueType == sdk.InputTypeObject {
		return map[string]any{"embeds": []any{map[string]any{"description": "sample"}}}
	}
	if name == "channel" {
		return "123456789012345678"
	}
	if strings.HasSuffix(name, "_id") {
		return "123"
	}
	return "sample"
}

func assertDiscordExamplesAreSafe(t *testing.T, meta sdk.OperationMeta) {
	t.Helper()
	for i := range meta.Inputs {
		input := &meta.Inputs[i]
		encoded := strings.ToLower(fmt.Sprint(input.Examples))
		assert.NotContains(t, encoded, "token")
		assert.NotContains(t, encoded, "webhook")
		assert.NotContains(t, encoded, "payload")
		assert.NotContains(t, encoded, "response")
		assert.NotContains(t, encoded, "transport")
	}
}

type discordWebhookDoer struct {
	calls       int
	requestURL  string
	requestBody []byte
}

func (d *discordWebhookDoer) Do(request *http.Request) (*http.Response, error) {
	d.calls++
	d.requestURL = request.URL.String()
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		d.requestBody = body
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"id":"123"}`)),
	}, nil
}

func TestDiscordFailedReinitializationClearsPreviousCredentials(t *testing.T) {
	doer := &discordWebhookDoer{}
	plugin := NewPlugin(doer, nil)
	require.NoError(t, plugin.Init(t.Context(), map[string]any{"webhook_url": "https://discord.invalid/hook"}))
	require.ErrorIs(t, plugin.Init(t.Context(), nil), sdk.ErrInvalidInput)
	result, err := plugin.HandleOperation(t.Context(), "webhook", map[string]any{"text": "sample"})
	assert.Nil(t, result)
	assert.ErrorIs(t, err, sdk.ErrInvalidInput)
	assert.Zero(t, doer.calls)
}
