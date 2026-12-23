package notifierslack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	notifier "github.com/awf-project/cli/plugins/notifier/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestSlackPluginHandlesSendThroughPublicOperationEntryPoint(t *testing.T) {
	callerContext := context.WithValue(context.Background(), struct{ name string }{"plugin send"}, "caller") //nolint:staticcheck // controlled context identity test
	var request *http.Request
	plugin := NewPlugin(slackDoerFunc(func(got *http.Request) (*http.Response, error) {
		request = got
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"ok":true,"ts":"171.2","channel":"C123"}`)),
			Header:     make(http.Header),
		}, nil
	}), nil)
	require.NoError(t, plugin.Init(context.Background(), map[string]any{ //nolint:gosec // Controlled fake credential verifies public dispatch authorization.
		"token": "xoxb-public-path",
	}))

	result, err := plugin.HandleOperation(callerContext, "send", map[string]any{
		"channel": "C123",
		"text":    "public operation",
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Empty(t, result.Output)
	assert.Equal(t, map[string]any{"message_id": "171.2", "channel": "C123"}, result.Data)
	require.NotNil(t, request)
	assert.Same(t, callerContext, request.Context())
	assert.Equal(t, "https://slack.com/api/chat.postMessage", request.URL.String())
	assert.Equal(t, "Bearer xoxb-public-path", request.Header.Get("Authorization"))
	assert.JSONEq(t, `{"channel":"C123","text":"public operation"}`, readSlackRequestBody(t, request))
}

func TestSlackPluginRetriesRateLimitsThroughPublicOperationEntryPoint(t *testing.T) {
	attempts := 0
	plugin := NewPlugin(slackDoerFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			response := slackResponse(http.StatusTooManyRequests, `{}`)
			response.Header.Set("Retry-After", "1")
			return response, nil
		}
		return slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`), nil
	}), nil)
	require.NoError(t, plugin.Init(context.Background(), map[string]any{ //nolint:gosec // Controlled fake credential is required to verify public dispatch authorization.
		"token": "xoxb-public-retry",
	}))

	result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{
		"channel": "C123",
		"text":    "public retry operation",
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, map[string]any{"message_id": "171.2", "channel": "C123"}, result.Data)
	assert.Equal(t, 2, attempts)
}

func TestSlackPluginDispatchesDirectOperations(t *testing.T) {
	t.Run("requires successful initialization before dispatch", func(t *testing.T) {
		calls := 0
		plugin := NewPlugin(slackDoerFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return slackResponse(http.StatusOK, `{"ok":true,"ts":"171.2","channel":"C123"}`), nil
		}), nil)

		result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{
			"channel": "C123", "text": "hello",
		})

		assert.Nil(t, result)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.EqualError(t, err, "notifier-slack: invalid configuration: token: is required")
		assert.Equal(t, 0, calls)

		require.NoError(t, plugin.Init(context.Background(), map[string]any{"token": "xoxb-test"}))
		require.Error(t, plugin.Init(context.Background(), nil))
		result, err = plugin.HandleOperation(context.Background(), "send", map[string]any{
			"channel": "C123", "text": "hello",
		})
		assert.Nil(t, result)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		assert.Equal(t, 0, calls)
	})

	t.Run("thread replies", func(t *testing.T) {
		plugin := NewPlugin(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, "https://slack.com/api/conversations.replies?channel=C123&limit=200&ts=171.1", request.URL.String())
			return slackResponse(http.StatusOK, `{"ok":true,"messages":[{"ts":"171.1","text":"parent","user":"U1"},{"ts":"171.2","thread_ts":"171.1","text":"reply","user":"U2"}]}`), nil
		}), nil)
		require.NoError(t, plugin.Init(context.Background(), map[string]any{"token": "xoxb-test"}))

		result, err := plugin.HandleOperation(context.Background(), "thread_replies", map[string]any{
			"channel": "C123", "thread_id": "171.1",
		})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{"replies": []any{map[string]any{
			"message_id": "171.2", "thread_id": "171.1", "text": "reply", "user": "U2",
		}}}, result.Data)
	})

	t.Run("native upload", func(t *testing.T) {
		plugin := newSlackUploadPlugin(t)
		result, err := plugin.HandleOperation(context.Background(), "upload", map[string]any{
			"channel": "C123", "filename": "report.txt", "content": "report",
			"title": "Quarterly report", "thread_id": "171.1",
		})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{
			"file_id": "F123", "permalink": "https://workspace.slack.com/files/F123",
			"name": "report.txt", "title": "Quarterly report",
		}, result.Data)
	})

	t.Run("unknown operation", func(t *testing.T) {
		plugin := NewPlugin(nil, nil)

		result, err := plugin.HandleOperation(context.Background(), "missing", nil)

		assert.Nil(t, result)
		require.Error(t, err)
		assert.True(t, errors.Is(err, sdk.ErrInvalidInput))
		assert.EqualError(t, err, `notifier-slack: invalid input: operation: unknown operation "missing"`)
	})
}

func TestSlackPluginResolvesDefaultChannelWithoutMutatingInputs(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		responses []string
	}{
		{name: "send", operation: "send", inputs: map[string]any{"text": "hello"}, responses: []string{`{"ok":true,"ts":"171.2","channel":"CDEFAULT"}`}},
		{name: "update", operation: "update", inputs: map[string]any{"message_id": "171.2", "text": "hello"}, responses: []string{`{"ok":true,"ts":"171.2"}`}},
		{name: "react", operation: "react", inputs: map[string]any{"message_id": "171.2", "emoji": "eyes"}, responses: []string{`{"ok":true}`}},
		{name: "thread replies", operation: "thread_replies", inputs: map[string]any{"thread_id": "171.1"}, responses: []string{`{"ok":true,"messages":[]}`}},
		{name: "upload", operation: "upload", inputs: map[string]any{"filename": "report.txt", "content": "report"}, responses: slackUploadResponses()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			var requests strings.Builder
			plugin := NewPlugin(slackDoerFunc(func(request *http.Request) (*http.Response, error) {
				requests.WriteString(request.URL.String())
				if request.Body != nil {
					body, err := io.ReadAll(request.Body)
					require.NoError(t, err)
					requests.Write(body)
				}
				require.Less(t, calls, len(tt.responses))
				response := slackResponse(http.StatusOK, tt.responses[calls])
				calls++
				return response, nil
			}), nil)
			require.NoError(t, plugin.Init(context.Background(), map[string]any{
				"token": "xoxb-test", "default_channel": "CDEFAULT",
			}))

			result, err := plugin.HandleOperation(context.Background(), tt.operation, tt.inputs)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.NotContains(t, tt.inputs, "channel")
			assert.Contains(t, requests.String(), "CDEFAULT")
			assert.Equal(t, len(tt.responses), calls)
		})
	}
}

func TestSlackPluginMapsPortableOutputs(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		responses []string
		want      map[string]any
	}{
		{
			name: "send", operation: "send",
			inputs:    map[string]any{"channel": "C123", "text": "hello"},
			responses: []string{`{"ok":true,"ts":"171.2","channel":"C123","provider_only":"hidden"}`},
			want:      map[string]any{"message_id": "171.2", "channel": "C123"},
		},
		{
			name: "update", operation: "update",
			inputs:    map[string]any{"channel": "C123", "message_id": "171.2", "text": "updated"},
			responses: []string{`{"ok":true,"ts":"171.2","channel":"C123","provider_only":"hidden"}`},
			want:      map[string]any{"message_id": "171.2"},
		},
		{
			name: "react", operation: "react",
			inputs:    map[string]any{"channel": "C123", "message_id": "171.2", "emoji": "eyes"},
			responses: []string{`{"ok":true,"provider_only":"hidden"}`},
			want:      map[string]any{"ok": true},
		},
		{
			name: "direct upload without comment or thread", operation: "upload",
			inputs: map[string]any{
				"channel": "C123", "filename": "report.txt", "content": "report", "title": "Portable title",
			},
			responses: slackUploadResponses(),
			want: map[string]any{
				"file_id": "F123", "permalink": "https://workspace.slack.com/files/F123", "name": "report.txt", "title": "Portable title",
			},
		},
		{
			name: "native upload by initial comment", operation: "upload",
			inputs: map[string]any{
				"channel": "C123", "filename": "report.txt", "content": "report", "title": "Native title",
				"initial_comment": "see attached",
			},
			responses: slackUploadResponses(),
			want: map[string]any{
				"file_id": "F123", "permalink": "https://workspace.slack.com/files/F123",
				"name": "report.txt", "title": "Native title",
			},
		},
		{
			name: "native upload by thread", operation: "upload",
			inputs: map[string]any{
				"channel": "C123", "filename": "report.txt", "content": "report", "thread_id": "171.1",
			},
			responses: []string{slackUploadResponses()[0], "uploaded", `{"ok":true,"files":[{"id":"F123","name":"report-1.txt","title":"Report","permalink":"https://workspace.slack.com/files/F123"}]}`},
			want: map[string]any{
				"file_id": "F123", "permalink": "https://workspace.slack.com/files/F123", "name": "report-1.txt", "title": "Report",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			plugin := NewPlugin(slackDoerFunc(func(*http.Request) (*http.Response, error) {
				require.Less(t, calls, len(tt.responses))
				response := slackResponse(http.StatusOK, tt.responses[calls])
				calls++
				return response, nil
			}), nil)
			require.NoError(t, plugin.Init(context.Background(), map[string]any{"token": "xoxb-test"}))

			result, err := plugin.HandleOperation(context.Background(), tt.operation, tt.inputs)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Empty(t, result.Output)
			assert.Empty(t, result.Error)
			assert.Equal(t, tt.want, result.Data)
			assert.Equal(t, len(tt.responses), calls)
		})
	}
}

func TestSlackPluginSanitizesFailures(t *testing.T) {
	const (
		tokenCanary     = "xoxb-token-canary" //nolint:gosec // Controlled fake credential verifies failure redaction.
		inputCanary     = "request-payload-canary"
		bodyCanary      = "provider-body-canary"
		transportCanary = "transport-detail-canary"
	)
	logger := &slackRecordingLogger{}
	attempts := 0
	plugin := NewPlugin(slackDoerFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts < 3 {
			response := slackResponse(http.StatusTooManyRequests, bodyCanary)
			response.Header.Set("Retry-After", "1")
			return response, nil
		}
		return nil, errors.New(transportCanary)
	}), logger)
	plugin.client.wait = func(context.Context, time.Duration) error { return nil }
	require.NoError(t, plugin.Init(context.Background(), map[string]any{"token": tokenCanary}))

	result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{
		"channel": "C123", "text": inputCanary,
	})

	assert.Nil(t, result)
	require.Error(t, err)
	assert.ErrorIs(t, err, sdk.ErrOperationFailed)
	assert.EqualError(t, err, "notifier-slack: operation failed: send")
	sdkResult := sdk.NewErrorResult(err.Error())
	assert.Equal(t, "notifier-slack: operation failed: send", sdkResult.Error)
	loggerOutput := slackLoggerOutput(logger)
	diagnostics := sdkResult.Error + err.Error() + loggerOutput
	for _, forbidden := range []string{
		tokenCanary, inputCanary, bodyCanary, transportCanary,
		"slack.com", "Authorization", "chat.postMessage",
	} {
		assert.NotContains(t, diagnostics, forbidden)
	}
	assert.Contains(t, loggerOutput, "operation send")
}

func TestSlackPluginExposesPortableAndDirectSchemas(t *testing.T) {
	plugin := NewPlugin(nil, nil)
	assert.Equal(t, "notifier-slack", plugin.Name())
	assert.Equal(t, "1.0.0", plugin.Version())
	assert.Equal(t, []string{"send", "update", "react", "upload", "thread_replies"}, plugin.Operations())

	var _ sdk.Plugin = plugin
	var _ sdk.OperationProvider = plugin
	var _ sdk.OperationSchemaProvider = plugin

	require.NoError(t, plugin.Init(context.Background(), map[string]any{
		"token":           "xoxb-test-secret",
		"default_channel": "CDEFAULT",
	}))
	require.NoError(t, plugin.Shutdown(context.Background()))

	contracts := notifier.Contracts(notifier.Defaults{
		Backend: "notifier-slack",
		Channel: "CDEFAULT",
	})
	for _, contract := range contracts[:3] {
		name := strings.TrimPrefix(contract.Name, "notifier.")
		got, ok := plugin.GetOperationSchema(name)
		require.True(t, ok, "schema missing for %s", name)
		assert.Equal(t, slackContractMeta(contract), got)
	}

	wantUpload := sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			inputMeta("channel", sdk.InputTypeString, false, "CDEFAULT", "nonblank"),
			inputMeta("content", sdk.InputTypeString, true, "", ""),
			inputMeta("filename", sdk.InputTypeString, true, "", ""),
			inputMeta("initial_comment", sdk.InputTypeString, false, "", ""),
			inputMeta("thread_id", sdk.InputTypeString, false, "", ""),
			inputMeta("title", sdk.InputTypeString, false, "", ""),
		},
		Outputs: []sdk.OutputMeta{
			outputMeta("file_id", sdk.InputTypeString),
			outputMeta("permalink", sdk.InputTypeString),
			outputMeta("name", sdk.InputTypeString),
			outputMeta("title", sdk.InputTypeString),
		},
	}
	upload, ok := plugin.GetOperationSchema("upload")
	require.True(t, ok)
	assert.Equal(t, wantUpload, upload)

	wantReplies := sdk.OperationMeta{
		Inputs: []sdk.InputMeta{
			inputMeta("channel", sdk.InputTypeString, false, "CDEFAULT", "nonblank"),
			inputMeta("thread_id", sdk.InputTypeString, true, "", ""),
		},
		Outputs: []sdk.OutputMeta{outputMeta("replies", sdk.InputTypeArray)},
	}
	replies, ok := plugin.GetOperationSchema("thread_replies")
	require.True(t, ok)
	assert.Equal(t, wantReplies, replies)

	upload.Inputs[0].Description = "mutated"
	upload.Outputs[0].Description = "mutated"
	uploadAgain, ok := plugin.GetOperationSchema("upload")
	require.True(t, ok)
	assert.Equal(t, wantUpload, uploadAgain)

	unknown, ok := plugin.GetOperationSchema("missing")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, unknown)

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
	assert.Equal(t, "notifier-slack", manifest.Name)
	assert.Equal(t, "1.0.0", manifest.Version)
	assert.Equal(t, "Slack adapter for the AWF notifier port", manifest.Description)
	assert.Equal(t, ">=0.7.0", manifest.AWFVersion)
	assert.Equal(t, "AWF Project", manifest.Author)
	assert.Equal(t, "MIT", manifest.License)
	assert.Equal(t, []string{"operations"}, manifest.Capabilities)
	assert.Equal(t, map[string]configField{
		"token": {
			Type: "string", Required: true,
			Description: "Slack Bot OAuth token (xoxb-" + strings.Repeat(".", 3) + ")",
		},
		"default_channel": {
			Type: "string", Required: false,
			Description: "Default channel for messages when not specified in inputs",
		},
	}, manifest.Config)
}

func TestSlackPluginValidatesConfiguration(t *testing.T) {
	tests := []struct {
		name       string
		config     map[string]any
		wantError  string
		secretText string
	}{
		{name: "token only", config: map[string]any{"token": "xoxb-secret"}},
		{name: "token and default channel", config: map[string]any{"token": "xoxb-secret", "default_channel": "C123"}},
		{name: "missing token", config: nil, wantError: "notifier-slack: invalid configuration: token: is required"},
		{name: "blank token", config: map[string]any{"token": " \t "}, wantError: "notifier-slack: invalid configuration: token: must be nonblank"},
		{name: "token wrong type", config: map[string]any{"token": map[string]any{"secret": "token-canary"}}, wantError: "notifier-slack: invalid configuration: token: must be a string", secretText: "token-canary"},
		{name: "blank default channel", config: map[string]any{"token": "xoxb-secret", "default_channel": " \t "}, wantError: "notifier-slack: invalid configuration: default_channel: must be nonblank"},
		{name: "default channel wrong type", config: map[string]any{"token": "xoxb-secret", "default_channel": []string{"channel-canary"}}, wantError: "notifier-slack: invalid configuration: default_channel: must be a string", secretText: "channel-canary"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := NewPlugin(nil, nil)
			err := plugin.Init(context.Background(), tt.config)
			if tt.wantError == "" {
				require.NoError(t, err)
				assert.NoError(t, plugin.Shutdown(context.Background()))
				return
			}

			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrInvalidInput)
			assert.EqualError(t, err, tt.wantError)
			if tt.secretText != "" {
				assert.NotContains(t, err.Error(), tt.secretText)
			}
		})
	}
}

func slackContractMeta(contract notifier.Contract) sdk.OperationMeta {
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
		meta := inputMeta(name, input.Type, input.Required, defaultValue, input.Validation)
		meta.HasDefault = hasDefault
		inputs = append(inputs, meta)
	}

	outputs := make([]sdk.OutputMeta, 0, len(contract.Outputs))
	for _, name := range contract.Outputs {
		outputType := sdk.InputTypeString
		if name == "ok" {
			outputType = sdk.InputTypeBoolean
		}
		outputs = append(outputs, outputMeta(name, outputType))
	}
	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

func inputMeta(name, inputType string, required bool, defaultValue, validation string) sdk.InputMeta {
	if defaultValue != "" {
		defaultValue = strconv.Quote(defaultValue)
	}
	return sdk.InputMeta{
		Name: name, Type: inputType, Required: required,
		Default: defaultValue, Description: strings.ReplaceAll(name, "_", " "),
		Validation: validation, HasDefault: defaultValue != "",
		ExamplesAvailable: true, Examples: []any{exampleValue(name, inputType)},
	}
}

func outputMeta(name, outputType string) sdk.OutputMeta {
	return sdk.OutputMeta{
		Name: name, Type: outputType,
		Description:       strings.ReplaceAll(name, "_", " "),
		ExamplesAvailable: true, Examples: []any{exampleValue(name, outputType)},
	}
}

func exampleValue(name, valueType string) any {
	if valueType == sdk.InputTypeObject {
		return map[string]any{}
	}
	if valueType == sdk.InputTypeBoolean {
		return true
	}
	if valueType == sdk.InputTypeArray {
		return []any{map[string]any{"message_id": "123", "text": "sample", "thread_id": "123", "user": "sample"}}
	}
	if name == "channel" {
		return "C123"
	}
	if strings.HasSuffix(name, "_id") {
		return "123"
	}
	return "sample"
}

func slackUploadResponses() []string {
	return []string{
		`{"ok":true,"upload_url":"https://uploads.slack.test/v1/file","file_id":"F123"}`,
		"uploaded",
		`{"ok":true,"files":[{"id":"F123","permalink":"https://workspace.slack.com/files/F123"}]}`,
	}
}

func newSlackUploadPlugin(t *testing.T) *Plugin {
	t.Helper()
	responses := slackUploadResponses()
	calls := 0
	plugin := NewPlugin(slackDoerFunc(func(*http.Request) (*http.Response, error) {
		require.Less(t, calls, len(responses))
		response := slackResponse(http.StatusOK, responses[calls])
		calls++
		return response, nil
	}), nil)
	require.NoError(t, plugin.Init(context.Background(), map[string]any{"token": "xoxb-test"}))
	t.Cleanup(func() { assert.Equal(t, len(responses), calls) })
	return plugin
}

func slackLoggerOutput(logger *slackRecordingLogger) string {
	var output strings.Builder
	for _, entry := range logger.entries {
		output.WriteString(entry.message)
		for _, field := range entry.fields {
			output.WriteByte(' ')
			fmt.Fprint(&output, field)
		}
	}
	return output.String()
}
