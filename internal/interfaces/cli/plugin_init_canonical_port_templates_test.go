package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestCanonicalPortTemplateRendersCompleteRepositoryContract(t *testing.T) {
	options := canonicalPortTemplateTestOptions(t)
	first, err := renderCanonicalPortPluginInitTemplate(options)
	require.NoError(t, err)
	second, err := renderCanonicalPortPluginInitTemplate(options)
	require.NoError(t, err)
	require.Equal(t, first, second)

	files := canonicalPortRenderedFiles(first)
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	assert.Equal(t, []string{
		".github/workflows/release.yml",
		"AGENTS.md",
		"Makefile",
		"README.md",
		"examples/demo.yaml",
		"go.mod",
		"main.go",
		"main_test.go",
		"plugin.yaml",
	}, paths)

	manifest := files["plugin.yaml"]
	parsedManifest, err := pluginmgr.NewManifestParser().Parse(strings.NewReader(manifest))
	require.NoError(t, err)
	require.NoError(t, parsedManifest.Validate())
	assert.Equal(t, "notifier", parsedManifest.Name)
	assert.Equal(t, []string{pluginmodel.CapabilityOperations}, parsedManifest.Capabilities)

	var manifestDocument struct {
		Authoring string `yaml:"authoring"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &manifestDocument))
	authoring, err := sdk.ParseAuthoringMetadata([]byte(manifestDocument.Authoring))
	require.NoError(t, err)
	forms, err := authoring.Forms("operations")
	require.NoError(t, err)
	require.Len(t, forms, 1)
	assert.Equal(t, "send", forms[0].Name)
	assert.Equal(t, map[string]sdk.AuthoringField{
		"channel": {Type: sdk.InputTypeString, Required: true},
		"text":    {Type: sdk.InputTypeString, Required: true},
		"rich":    {Type: sdk.InputTypeObject},
	}, authoringFieldsByContract(forms[0].Inputs))
	assert.Equal(t, map[string]sdk.AuthoringField{
		"message_id": {Type: sdk.InputTypeString},
		"channel":    {Type: sdk.InputTypeString},
	}, authoringFieldsByContract(forms[0].Outputs))

	demo := files["examples/demo.yaml"]
	var demoDocument struct {
		States struct {
			Initial string `yaml:"initial"`
			Send    struct {
				Type      string         `yaml:"type"`
				Operation string         `yaml:"operation"`
				Inputs    map[string]any `yaml:"inputs"`
			} `yaml:"send"`
		} `yaml:"states"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(demo), &demoDocument))
	assert.Equal(t, "send", demoDocument.States.Initial)
	assert.Equal(t, "operation", demoDocument.States.Send.Type)
	assert.Equal(t, "notifier.send", demoDocument.States.Send.Operation)
	assert.Equal(t, map[string]any{"channel": "general", "text": "Hello from AWF"}, demoDocument.States.Send.Inputs)

	readme := files["README.md"]
	for _, guidance := range []string{
		"type NotifierAdapter interface",
		"Send(context.Context, SendRequest) (SendResult, error)",
		"implement Send",
		"NewCanonicalPortPlugin(adapter)",
		"local SDK and manifest operation is `send`",
		"only public operation name is `notifier.send`",
		"backend-neutral",
		"SendRequest",
		"SendResult",
		"errUnsupportedRich",
		"sdk.NewErrorResult",
		"runtime adapter discovery is not provided",
		"backend selection is not provided",
		"compatible releases",
		"additive optional fields",
		"must not remove, rename, or change the type or requiredness",
		"| `channel` | string | yes |",
		"| `text` | string | yes |",
		"| `rich` | object | no |",
		"always returns `message_id` (string) and `channel` (string)",
		"missing adapter or any unexpected adapter failure returns the constant `notification adapter failed` operation result with a nil Go error",
	} {
		assert.Contains(t, strings.ToLower(readme), strings.ToLower(guidance))
	}
	for _, forbidden := range []string{"Slack", "Discord", "api_key", "/home/"} {
		assert.NotContains(t, strings.ToLower(readme+demo), strings.ToLower(forbidden))
	}
}

func TestCanonicalPortTemplatePublishesStableSchemaRichOperationMetadata(t *testing.T) {
	runCanonicalPortGeneratedProbe(t, `package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStableSchemaRichOperationMetadata(t *testing.T) {
	plugin := NewCanonicalPortPlugin(NewMockNotifierAdapter())
	var _ sdk.OperationSchemaProvider = plugin

	meta, ok := plugin.GetOperationSchema("send")
	require.True(t, ok)
	require.Equal(t, "Send a text notification through the injected adapter; unexpected adapter failures return a stable sanitized operation error.", meta.Description)
	require.True(t, meta.MetadataAvailable)
	require.True(t, meta.ExamplesAvailable)
	require.Len(t, meta.Inputs, 3)
	require.Len(t, meta.Outputs, 2)
	require.Len(t, meta.Examples, 1)
	assert.Equal(t, []sdk.InputMeta{
		{Name: "channel", Type: sdk.InputTypeString, Required: true, Description: "Destination channel for the notification.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"general"}},
		{Name: "text", Type: sdk.InputTypeString, Required: true, Description: "Notification text to send.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"hello"}},
		{Name: "rich", Type: sdk.InputTypeObject, Required: false, Description: "Optional backend-neutral rich content.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "maxProperties", Value: 32}}, ExamplesAvailable: true, Examples: []any{map[string]any{}}},
	}, meta.Inputs)
	assert.Equal(t, []sdk.OutputMeta{
		{Name: "message_id", Type: sdk.InputTypeString, Description: "Identifier assigned to the sent message.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"mock-message-id"}},
		{Name: "channel", Type: sdk.InputTypeString, Description: "Channel that received the message.", ConstraintsAvailable: true, Constraints: []sdk.ConstraintMeta{{Name: "minLength", Value: 1}}, ExamplesAvailable: true, Examples: []any{"general"}},
	}, meta.Outputs)
	assert.Equal(t, []map[string]any{{"channel": "general", "text": "hello"}}, meta.Examples)

	want, err := json.Marshal(meta)
	require.NoError(t, err)
	for i := range meta.Inputs {
		meta.Inputs[i].Name = fmt.Sprintf("changed-input-%d", i)
		meta.Inputs[i].Constraints[0].Name = "changed"
		meta.Inputs[i].Examples[0] = "changed"
	}
	for i := range meta.Outputs {
		meta.Outputs[i].Name = fmt.Sprintf("changed-output-%d", i)
		meta.Outputs[i].Constraints[0].Name = "changed"
		meta.Outputs[i].Examples[0] = "changed"
	}
	meta.Examples[0]["channel"] = "changed"

	again, ok := plugin.GetOperationSchema("send")
	require.True(t, ok)
	got, err := json.Marshal(again)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(got))

	unknown, ok := plugin.GetOperationSchema("notifier.send")
	assert.False(t, ok)
	assert.Equal(t, sdk.OperationMeta{}, unknown)
}
`)
}

func TestCanonicalPortTemplateGeneratedTestsCoverContractAndAdapterBoundaries(t *testing.T) {
	files := canonicalPortRenderForTest(t)
	generatedTests := files["main_test.go"]
	for _, marker := range []string{
		"type generatedRecordingNotifier struct",
		"func (r *generatedRecordingNotifier) Send",
		`HandleOperation(context.Background(), "send"`,
		"assert.Equal(t, 1, adapter.calls)",
		`SendRequest{Channel: "general", Text: "hello"}`,
		"TestUnexpectedAdapterFailureIsRedacted",
		"TestMissingAdapterIsSafe",
		"sdk.NewErrorResult(adapterFailureMessage)",
	} {
		assert.Contains(t, generatedTests, marker)
	}
	assert.NotContains(t, generatedTests, "type recordingNotifier struct")
	for _, forbidden := range []string{"log.", "fmt.Print", "os.Stdout", "os.Stderr", "println("} {
		assert.NotContains(t, files["main.go"]+generatedTests, forbidden)
	}

	runCanonicalPortGeneratedProbeWithFiles(t, files, `package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingNotifier struct { calls int; request SendRequest }
func (r *recordingNotifier) Send(_ context.Context, request SendRequest) (SendResult, error) {
	r.calls++
	r.request = request
	return SendResult{MessageID: "mock-message-id", Channel: request.Channel}, nil
}

func TestProviderAndAdapterBoundaries(t *testing.T) {
	var _ func(NotifierAdapter) *CanonicalPortPlugin = NewCanonicalPortPlugin
	var _ func() NotifierAdapter = NewMockNotifierAdapter
	var _ sdk.OperationProvider = NewCanonicalPortPlugin(NewMockNotifierAdapter())
	var _ sdk.OperationSchemaProvider = NewCanonicalPortPlugin(NewMockNotifierAdapter())
	var _ func(*CanonicalPortPlugin) []string = (*CanonicalPortPlugin).Operations
	var _ func(*CanonicalPortPlugin, string) (sdk.OperationMeta, bool) = (*CanonicalPortPlugin).GetOperationSchema
	var _ func(*CanonicalPortPlugin, context.Context, string, map[string]any) (*sdk.OperationResult, error) = (*CanonicalPortPlugin).HandleOperation

	assertExactStruct(t, reflect.TypeOf(SendRequest{}), []field{{"Channel", reflect.TypeOf("")}, {"Text", reflect.TypeOf("")}, {"Rich", reflect.TypeOf(map[string]any{})}})
	assertExactStruct(t, reflect.TypeOf(SendResult{}), []field{{"MessageID", reflect.TypeOf("")}, {"Channel", reflect.TypeOf("")}})

	adapter := &recordingNotifier{}
	plugin := NewCanonicalPortPlugin(adapter)
	assert.Equal(t, []string{"send"}, plugin.Operations())

	result, err := plugin.HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, sdk.NewSuccessResult("message sent", map[string]any{"message_id": "mock-message-id", "channel": "general"}), result)
	assert.Equal(t, 1, adapter.calls)
	assert.Equal(t, SendRequest{Channel: "general", Text: "hello"}, adapter.request)

	tests := []struct { name string; inputs map[string]any; message string }{
		{"missing channel", map[string]any{"text": "hello"}, "invalid send input: channel must be a non-empty string"},
		{"blank channel", map[string]any{"channel": "", "text": "hello"}, "invalid send input: channel must be a non-empty string"},
		{"wrong channel type", map[string]any{"channel": 1, "text": "hello"}, "invalid send input: channel must be a non-empty string"},
		{"missing text", map[string]any{"channel": "general"}, "invalid send input: text must be a non-empty string"},
		{"blank text", map[string]any{"channel": "general", "text": ""}, "invalid send input: text must be a non-empty string"},
		{"wrong text type", map[string]any{"channel": "general", "text": true}, "invalid send input: text must be a non-empty string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := adapter.calls
			got, err := plugin.HandleOperation(context.Background(), "send", tt.inputs)
			require.NoError(t, err)
			assert.Equal(t, sdk.NewErrorResult(tt.message), got)
			assert.Equal(t, before, adapter.calls)
		})
	}

	unknown, err := plugin.HandleOperation(context.Background(), "notifier.send", nil)
	require.NoError(t, err)
	assert.Equal(t, sdk.NewErrorResult("unknown operation: notifier.send"), unknown)
}

type field struct { name string; typ reflect.Type }

func assertExactStruct(t *testing.T, got reflect.Type, want []field) {
	t.Helper()
	require.Equal(t, len(want), got.NumField())
	for i, expected := range want {
		field := got.Field(i)
		assert.Equal(t, expected.name, field.Name)
		assert.Equal(t, expected.typ, field.Type)
	}
}
`)
}

func TestCanonicalPortTemplateRedactsUnexpectedAdapterFailures(t *testing.T) {
	output := runCanonicalPortGeneratedProbe(t, `package main

import (
	"context"
	"errors"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type privateFailingAdapter struct{}

func (privateFailingAdapter) Send(context.Context, SendRequest) (SendResult, error) {
	return SendResult{}, errors.New("private-adapter-marker token=secret-must-not-escape")
}

func TestUnexpectedFailureContract(t *testing.T) {
	for _, adapter := range []NotifierAdapter{privateFailingAdapter{}, nil} {
		result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", map[string]any{"channel": "general", "text": "hello"})
		require.NoError(t, err)
		assert.Equal(t, sdk.NewErrorResult("notification adapter failed"), result)
		assert.NotContains(t, result.Error, "private-adapter-marker")
		assert.NotContains(t, result.Error, "secret-must-not-escape")
	}
}
`)
	for _, forbidden := range []string{"private-adapter-marker", "secret-must-not-escape"} {
		assert.NotContains(t, output, forbidden)
	}
}

func TestCanonicalPortTemplateReturnsUnsupportedAdapterCapabilityAsOperationResult(t *testing.T) {
	output := runCanonicalPortGeneratedProbe(t, `package main

import (
	"context"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnsupportedAdapterCapabilityIsRedacted(t *testing.T) {
	for _, rich := range []map[string]any{{}, {"secret-marker": "must-not-escape"}} {
		request := SendRequest{Channel: "general", Text: "hello", Rich: rich}
		_, adapterErr := NewMockNotifierAdapter().Send(context.Background(), request)
		require.Error(t, adapterErr)
		assert.ErrorIs(t, adapterErr, errUnsupportedRich)

		result, handlerErr := NewCanonicalPortPlugin(NewMockNotifierAdapter()).HandleOperation(context.Background(), "send", map[string]any{
			"channel": request.Channel,
			"text": request.Text,
			"rich": request.Rich,
		})
		require.NoError(t, handlerErr)
		expected := sdk.NewErrorResult("canonical capability \"rich\" is unsupported by the generated mock adapter; implement it in an adapter or omit \"rich\"")
		assert.Equal(t, expected, result)
		assert.NotNil(t, result)
		assert.False(t, result.Success)
		assert.Empty(t, result.Output)
		assert.Nil(t, result.Data)
		assert.NotContains(t, result.Error, errUnsupportedRich.Error())
		assert.NotContains(t, result.Error, "mockNotifierAdapter")
		assert.NotContains(t, result.Error, "secret-marker")
		assert.NotContains(t, result.Error, "must-not-escape")
	}
}
`)
	for _, forbidden := range []string{
		"secret-marker",
		"must-not-escape",
		"generated mock adapter does not support rich content",
	} {
		assert.NotContains(t, output, forbidden)
	}
}

func authoringFieldsByContract(fields map[string]sdk.AuthoringField) map[string]sdk.AuthoringField {
	contract := make(map[string]sdk.AuthoringField, len(fields))
	for name := range fields {
		contract[name] = sdk.AuthoringField{Type: fields[name].Type, Required: fields[name].Required}
	}
	return contract
}

func canonicalPortTemplateTestOptions(t *testing.T) pluginInitOptions {
	t.Helper()
	return pluginInitOptions{
		distributionName: "awf-plugin-notifier",
		runtimeID:        "notifier",
		kind:             "canonical-port",
		outputDir:        t.TempDir(),
	}
}

func canonicalPortRenderForTest(t *testing.T) map[string]string {
	t.Helper()
	files, err := renderCanonicalPortPluginInitTemplate(canonicalPortTemplateTestOptions(t))
	require.NoError(t, err)
	return canonicalPortRenderedFiles(files)
}

func canonicalPortRenderedFiles(files []pluginInitFile) map[string]string {
	rendered := make(map[string]string, len(files))
	for _, file := range files {
		rendered[file.path] = string(file.content)
	}
	return rendered
}

func runCanonicalPortGeneratedProbe(t *testing.T, probe string) string {
	t.Helper()
	return runCanonicalPortGeneratedProbeWithFiles(t, canonicalPortRenderForTest(t), probe)
}

func runCanonicalPortGeneratedProbeWithFiles(t *testing.T, files map[string]string, probe string) string {
	t.Helper()
	root := t.TempDir()
	for path, content := range files {
		target := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o750))
		require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "canonical_port_contract_test.go"), []byte(probe), 0o600))

	cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", ".")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GOFLAGS=-mod=mod",
		"XDG_CONFIG_HOME="+filepath.Join(root, ".config"),
		"XDG_DATA_HOME="+filepath.Join(root, ".data"),
	)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	require.NoError(t, cmd.Run(), output.String())
	return output.String()
}
