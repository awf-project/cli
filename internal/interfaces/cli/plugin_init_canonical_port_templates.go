package cli

var canonicalPortPluginInitTemplates = []pluginInitTemplateDescriptor{
	{path: ".github/workflows/release.yml", template: releaseWorkflowTemplate},
	{path: "AGENTS.md", template: agentsTemplate},
	{path: "Makefile", template: makefileTemplate},
	{path: "README.md", template: canonicalPortReadmeTemplate},
	{path: "examples/demo.yaml", template: canonicalPortDemoWorkflowTemplate},
	{path: "go.mod", template: canonicalPortGoModTemplate},
	{path: "main.go", template: canonicalPortMainGoTemplate},
	{path: "main_test.go", template: canonicalPortMainTestGoTemplate},
	{path: "plugin.yaml", template: canonicalPortPluginYAMLTemplate},
}

func renderCanonicalPortPluginInitTemplate(options pluginInitOptions) ([]pluginInitFile, error) {
	return renderPluginInitTemplateDescriptors(options, canonicalPortPluginInitTemplates)
}

const canonicalPortMainGoTemplate = `package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const operationSend = "send"

const maxRichProperties = 32

const adapterFailureMessage = "notification adapter failed"

var errUnsupportedRich = errors.New("generated mock adapter does not support rich content")

type SendRequest struct {
	Channel string
	Text    string
	Rich    map[string]any
}

type SendResult struct {
	MessageID string
	Channel   string
}

type NotifierAdapter interface {
	Send(context.Context, SendRequest) (SendResult, error)
}

type CanonicalPortPlugin struct {
	sdk.BasePlugin
	adapter NotifierAdapter
}

func NewCanonicalPortPlugin(adapter NotifierAdapter) *CanonicalPortPlugin {
	return &CanonicalPortPlugin{BasePlugin: sdk.BasePlugin{PluginName: "{{.RuntimeID}}", PluginVersion: "0.1.0"}, adapter: adapter}
}

type mockNotifierAdapter struct{}

func NewMockNotifierAdapter() NotifierAdapter { return mockNotifierAdapter{} }

func (mockNotifierAdapter) Send(_ context.Context, request SendRequest) (SendResult, error) {
	if request.Rich != nil {
		return SendResult{}, errUnsupportedRich
	}
	return SendResult{MessageID: "mock-message-id", Channel: request.Channel}, nil
}

func (*CanonicalPortPlugin) Operations() []string { return []string{operationSend} }

func (*CanonicalPortPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	if name != operationSend {
		return sdk.OperationMeta{}, false
	}
	return sdk.OperationMeta{
		MetadataAvailable: true,
		Description:       "Send a text notification through the injected adapter; unexpected adapter failures return a stable sanitized operation error.",
		Inputs: []sdk.InputMeta{
			{Name: "channel", Type: sdk.InputTypeString, Required: true, Description: "Destination channel for the notification.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{"{{"}}Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"general"}},
			{Name: "text", Type: sdk.InputTypeString, Required: true, Description: "Notification text to send.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{"{{"}}Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"hello"}},
			{Name: "rich", Type: sdk.InputTypeObject, Description: "Optional backend-neutral rich content.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{"{{"}}Name: "maxProperties", Value: maxRichProperties}}, ExamplesAvailable: true, Examples: []any{map[string]any{}}},
		},
		Outputs: []sdk.OutputMeta{
			{Name: "message_id", Type: sdk.InputTypeString, Description: "Identifier assigned to the sent message.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{"{{"}}Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"mock-message-id"}},
			{Name: "channel", Type: sdk.InputTypeString, Description: "Channel that received the message.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{"{{"}}Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"general"}},
		},
		ExamplesAvailable: true,
		Examples:          []map[string]any{{"{{"}}"channel": "general", "text": "hello"}},
	}, true
}

func (p *CanonicalPortPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if name != operationSend {
		return sdk.NewErrorResult(fmt.Sprintf("unknown operation: %s", name)), nil
	}
	channel, ok := inputs["channel"].(string)
	if !ok || channel == "" {
		return sdk.NewErrorResult("invalid send input: channel must be a non-empty string"), nil
	}
	text, ok := inputs["text"].(string)
	if !ok || text == "" {
		return sdk.NewErrorResult("invalid send input: text must be a non-empty string"), nil
	}
	request := SendRequest{Channel: channel, Text: text}
	if rich, present := inputs["rich"]; present {
		var valid bool
		request.Rich, valid = rich.(map[string]any)
		if !valid {
			return sdk.NewErrorResult("invalid send input: rich must be an object"), nil
		}
		if len(request.Rich) > maxRichProperties {
			return sdk.NewErrorResult(fmt.Sprintf("invalid send input: rich must have at most %d properties", maxRichProperties)), nil
		}
	}
	if p.adapter == nil {
		return sdk.NewErrorResult(adapterFailureMessage), nil
	}
	result, err := p.adapter.Send(ctx, request)
	if errors.Is(err, errUnsupportedRich) {
		return sdk.NewErrorResult("canonical capability \"rich\" is unsupported by the generated mock adapter; implement it in an adapter or omit \"rich\""), nil
	}
	if err != nil || result.MessageID == "" || result.Channel == "" {
		return sdk.NewErrorResult(adapterFailureMessage), nil
	}
	return sdk.NewSuccessResult("message sent", map[string]any{"message_id": result.MessageID, "channel": result.Channel}), nil
}

func main() { sdk.Serve(NewCanonicalPortPlugin(NewMockNotifierAdapter())) }
`

const canonicalPortMainTestGoTemplate = `package main

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type generatedRecordingNotifier struct {
	calls   int
	request SendRequest
	result  *SendResult
}

type generatedFailingNotifier struct{}

func (generatedFailingNotifier) Send(context.Context, SendRequest) (SendResult, error) {
	return SendResult{}, errors.New("private-adapter-error secret-token=must-not-escape")
}

func (r *generatedRecordingNotifier) Send(_ context.Context, request SendRequest) (SendResult, error) {
	r.calls++
	r.request = request
	if r.result != nil {
		return *r.result, nil
	}
	return SendResult{MessageID: "mock-message-id", Channel: request.Channel}, nil
}

func TestSendDelegatesToAdapter(t *testing.T) {
	adapter := &generatedRecordingNotifier{}
	result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewSuccessResult("message sent", map[string]any{"message_id": "mock-message-id", "channel": "general"}), result)
	assert.Equal(t, 1, adapter.calls)
	assert.Equal(t, SendRequest{Channel: "general", Text: "hello"}, adapter.request)
}

func TestSendSchemaConstraints(t *testing.T) {
	meta, ok := NewCanonicalPortPlugin(NewMockNotifierAdapter()).GetOperationSchema("send")
	require.True(t, ok)
	require.True(t, meta.MetadataAvailable)

	require.Len(t, meta.Inputs, 3)
	rich := meta.Inputs[2]
	require.Equal(t, "rich", rich.Name)
	assert.True(t, rich.ConstraintsAvailable)
	assert.Equal(t, []sdk.ConstraintMeta{{"{{"}}Name: "maxProperties", Value: 32}}, rich.Constraints)

	require.Len(t, meta.Outputs, 2)
	for i, name := range []string{"message_id", "channel"} {
		output := meta.Outputs[i]
		require.Equal(t, name, output.Name)
		assert.True(t, output.ConstraintsAvailable, name)
		assert.Equal(t, []sdk.ConstraintMeta{{"{{"}}Name: "minLength", Value: 1}}, output.Constraints, name)
	}
}

func TestSendRichPropertyLimit(t *testing.T) {
	rich := make(map[string]any)
	for i := 0; i < 32; i++ {
		rich[strconv.Itoa(i)] = true
	}
	inputs := map[string]any{"channel": "general", "text": "hello", "rich": rich}
	adapter := &generatedRecordingNotifier{}
	result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", inputs)
	require.NoError(t, err)
	require.True(t, result.Success)
	assert.Equal(t, 1, adapter.calls)
	assert.Equal(t, rich, adapter.request.Rich)

	rich["32"] = true
	adapter = &generatedRecordingNotifier{}
	for _, notifier := range []NotifierAdapter{adapter, NewMockNotifierAdapter()} {
		result, err = NewCanonicalPortPlugin(notifier).HandleOperation(context.Background(), "send", inputs)
		require.NoError(t, err)
		assert.Equal(t, sdk.NewErrorResult("invalid send input: rich must have at most 32 properties"), result)
	}
	assert.Zero(t, adapter.calls)
}

func TestSendValidatesAdapterResult(t *testing.T) {
	failure := sdk.NewErrorResult(adapterFailureMessage)
	tests := []struct {
		name   string
		result SendResult
		want   *sdk.OperationResult
	}{
		{"missing message ID", SendResult{Channel: "c"}, failure},
		{"missing channel", SendResult{MessageID: "m"}, failure},
		{"missing both", SendResult{}, failure},
		{"valid", SendResult{MessageID: "m", Channel: "c"}, sdk.NewSuccessResult("message sent", map[string]any{"message_id": "m", "channel": "c"})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter := &generatedRecordingNotifier{result: &test.result}
			result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
			require.NoError(t, err)
			assert.Equal(t, 1, adapter.calls)
			assert.Equal(t, test.want, result)
		})
	}
}

func TestSendRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name    string
		inputs  map[string]any
		message string
	}{
		{name: "missing channel", inputs: map[string]any{"text": "hello"}, message: "invalid send input: channel must be a non-empty string"},
		{name: "blank text", inputs: map[string]any{"channel": "general", "text": ""}, message: "invalid send input: text must be a non-empty string"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := NewCanonicalPortPlugin(&generatedRecordingNotifier{}).HandleOperation(context.Background(), "send", test.inputs)
			require.NoError(t, err)
			assert.Equal(t, sdk.NewErrorResult(test.message), result)
		})
	}
}

func TestUnknownOperation(t *testing.T) {
	result, err := NewCanonicalPortPlugin(&generatedRecordingNotifier{}).HandleOperation(context.Background(), "notifier.send", nil)
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("unknown operation: notifier.send"), result)
}

func TestMockRejectsUnsupportedRichContent(t *testing.T) {
	_, err := NewMockNotifierAdapter().Send(context.Background(), SendRequest{Channel: "general", Text: "hello", Rich: map[string]any{}})
	assert.True(t, errors.Is(err, errUnsupportedRich))
	result, handlerErr := NewCanonicalPortPlugin(NewMockNotifierAdapter()).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello", "rich": map[string]any{}})
	require.NoError(t, handlerErr)
	assert.Equal(t, sdk.NewErrorResult("canonical capability \"rich\" is unsupported by the generated mock adapter; implement it in an adapter or omit \"rich\""), result)
}

func TestUnexpectedAdapterFailureIsRedacted(t *testing.T) {
	result, err := NewCanonicalPortPlugin(generatedFailingNotifier{}).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult(adapterFailureMessage), result)
	assert.NotContains(t, result.Error, "private-adapter-error")
	assert.NotContains(t, result.Error, "secret-token")
	assert.NotContains(t, result.Error, "must-not-escape")
}

func TestMissingAdapterIsSafe(t *testing.T) {
	result, err := NewCanonicalPortPlugin(nil).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult(adapterFailureMessage), result)
}
`

const canonicalPortPluginYAMLTemplate = `name: "{{.RuntimeID}}"
version: 0.1.0
description: Backend-neutral notification canonical port generated by awf plugin init.
awf_version: ">=0.6.0"
author: AWF Plugin Author
license: MIT
capabilities:
  - operations
authoring: |
  {
    "protocol": 1,
    "workflow_versions": ["1.2.0"],
    "capabilities": {
      "operations": [{
        "name": "send",
        "description": "Send a text notification through the injected adapter; unexpected adapter failures return a stable sanitized operation error.",
        "inputs": {
          "channel": {"type": "string", "required": true},
          "text": {"type": "string", "required": true},
          "rich": {"type": "object"}
        },
        "outputs": {
          "message_id": {"type": "string"},
          "channel": {"type": "string"}
        },
        "examples": [{"channel": "general", "text": "hello"}]
      }]
    }
  }
`

const canonicalPortDemoWorkflowTemplate = `name: {{.RuntimeID}} demo
version: "1.0"

states:
  initial: send

  send:
    type: operation
    operation: {{.RuntimeID}}.send
    inputs:
      channel: general
      text: Hello from AWF
    on_success: done
    on_failure: failed

  done:
    type: terminal
    status: success

  failed:
    type: terminal
    status: failure
`

const canonicalPortReadmeTemplate = `# {{.DistributionName}}

This scaffold is a backend-neutral canonical notification port. Its local SDK and manifest operation is ` + "`send`" + `; the host prefixes the stripped runtime id, so the only public operation name is ` + "`{{.RuntimeID}}.send`" + `. The distribution name remains ` + "`{{.DistributionName}}`" + ` for modules and release artifacts.

## Adapter contract

` + "```go" + `
type NotifierAdapter interface {
	Send(context.Context, SendRequest) (SendResult, error)
}
` + "```" + `

Implement Send by mapping the backend-neutral ` + "`SendRequest`" + ` to the chosen backend and mapping its response into ` + "`SendResult`" + `. Inject it with ` + "`NewCanonicalPortPlugin(adapter)`" + `. Runtime adapter discovery is not provided, and backend selection is not provided.

The generated mock accepts plain text. For unsupported rich content, return ` + "`errUnsupportedRich`" + ` so the provider translates it with ` + "`sdk.NewErrorResult`" + ` into the stable public operation result. Do not expose adapter errors, request values, or credentials.

## Operation contract

` + "`send`" + ` accepts these inputs:

| Field | Type | Required | Meaning |
| --- | --- | --- | --- |
| ` + "`channel`" + ` | string | yes | Non-empty destination channel. |
| ` + "`text`" + ` | string | yes | Non-empty notification text. |
| ` + "`rich`" + ` | object | no | Optional backend-neutral rich content, with at most 32 top-level properties. |

On success, the operation always returns ` + "`message_id`" + ` (string) and ` + "`channel`" + ` (string). Both strings must be non-empty. Invalid or missing required inputs and oversized objects return ` + "`sdk.NewErrorResult`" + ` with an ` + "`invalid send input`" + ` message and do not call the adapter. Unsupported ` + "`rich`" + ` content returns the stable canonical-capability error ` + "`canonical capability \"rich\" is unsupported by the generated mock adapter; implement it in an adapter or omit \"rich\"`" + `. If either output string is empty, the operation treats the result as an unexpected adapter failure and returns no partial data. A missing adapter or any unexpected adapter failure returns the constant ` + "`notification adapter failed`" + ` operation result with a nil Go error. Adapter errors, request values, credentials, and backend details are never exposed to the SDK host.

## Workflow usage

The manifest and SDK declare only local ` + "`send`" + `. Workflows use the host-projected public name ` + "`{{.RuntimeID}}.send`" + `. Adapt the local Send implementation for any requested distribution without inferring a provider or adding a port switch.

## Compatibility

Across compatible releases, existing operation and field names, types, requiredness, semantics, constraints, and error taxonomy remain stable. Additive optional fields and clarifying descriptions or examples are allowed. Compatible releases must not remove, rename, or change the type or requiredness of existing fields; incompatible changes require a new versioned contract.

## Commands

` + "```sh" + `
make test
make lint
make build
make install-local
awf plugin enable {{.DistributionName}}
awf run examples/demo.yaml
` + "```" + `
`

const canonicalPortGoModTemplate = `module {{.DistributionName}}

go 1.26.10

require (
	github.com/awf-project/cli {{.AWFModuleVersion}}
	github.com/stretchr/testify v1.11.1
)

{{- if .HasLocalAWFModule }}

replace github.com/awf-project/cli => {{.LocalAWFModulePath}}
{{- end }}
`
