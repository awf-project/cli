package cli_test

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
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPluginInitTemplate_ScaffoldCommandCreatesExactlyTheMVPFileSetWithDeterministicRelativePaths(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)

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
	}, generatedFilePaths(t, pluginDir))
}

func TestPluginInitTemplate_ScaffoldedPluginSourceAndTestsUseSDKServeEchoSchemaMetadataAndManifestContracts(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	mainGo := readGeneratedFile(t, pluginDir, "main.go")
	mainTestGo := readGeneratedFile(t, pluginDir, "main_test.go")

	assert.Contains(t, mainGo, `"github.com/awf-project/cli/pkg/plugin/sdk"`)
	assert.Contains(t, mainGo, "sdk.Serve(newPlugin())")
	assert.Contains(t, mainGo, "sdk.BasePlugin")
	assert.Contains(t, mainGo, `operationEcho = "echo"`)
	assert.Contains(t, mainTestGo, "TestEchoOperation")
	assert.Contains(t, mainTestGo, "TestEchoOperationSchemaMetadata")
	assert.Contains(t, mainTestGo, "TestManifestValidation")
}

func TestPluginInitTemplate_ScaffoldedGoModUsesLocalDistributionModulePathWithoutUnpinnedReleaseTimeExecutableDownloads(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	goMod := readGeneratedFile(t, pluginDir, "go.mod")

	modulePath := ""
	for _, line := range strings.Split(goMod, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			modulePath = fields[1]
			break
		}
	}

	assert.Equal(t, "awf-plugin-example", modulePath)
	assert.Contains(t, goMod, "github.com/awf-project/cli v0.0.0")
	assert.Contains(t, goMod, "replace github.com/awf-project/cli => ")
	assert.NotContains(t, goMod, "replace github.com/awf-project/cli => .")
	assert.NotContains(t, goMod, "@latest")
	assert.NotContains(t, goMod, "curl ")
	assert.NotContains(t, goMod, "wget ")
}

func TestPluginInitTemplate_ScaffoldedPluginYamlContainsRuntimeNameVersionDescriptionAWFVersionAuthorLicenseAndOperationsCapability(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	manifestYAML := readGeneratedFile(t, pluginDir, "plugin.yaml")

	manifest, err := pluginmgr.NewManifestParser().Parse(strings.NewReader(manifestYAML))
	require.NoError(t, err)
	require.NoError(t, manifest.Validate())
	assert.Equal(t, "example", manifest.Name)
	assert.Equal(t, "0.1.0", manifest.Version)
	assert.NotEmpty(t, manifest.Description)
	assert.Equal(t, ">=0.6.0", manifest.AWFVersion)
	assert.NotEmpty(t, manifest.Author)
	assert.NotEmpty(t, manifest.License)
	assert.True(t, manifest.HasCapability(pluginmodel.CapabilityOperations))
}

func TestPluginInitTemplate_ManifestPreservesNullRuntimeID(t *testing.T) {
	for _, kind := range []string{"operation", "canonical-port"} {
		t.Run(kind, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "awf-plugin-null")
			out, err := executePluginInitCommand(t, "plugin", "init", "awf-plugin-null", "--kind", kind, "--output", dir)
			require.NoError(t, err, out)

			data := readGeneratedFile(t, dir, "plugin.yaml")
			var document map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(data), &document))
			assert.Equal(t, "null", document["name"])

			manifest, err := pluginmgr.NewManifestParser().Parse(strings.NewReader(data))
			require.NoError(t, err)
			require.NoError(t, manifest.Validate())
			assert.Equal(t, "null", manifest.Name)
		})
	}
}

func TestPluginInitTemplate_ScaffoldedMakefileExposesBuildTestLintInstallLocalUninstallLocalPackageAndChecksumsTargets(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	makefile := readGeneratedFile(t, pluginDir, "Makefile")

	targets := parseMakeTargets(makefile)
	for _, target := range []string{"build", "test", "lint", "install-local", "uninstall-local", "package", "checksums"} {
		assert.Contains(t, targets, target)
	}
	assert.Contains(t, makefile, `GOFLAGS ?= -mod=mod`)
	assert.Contains(t, makefile, `mkdir -p "$(DIST_DIR)"`)
	assert.Contains(t, makefile, `go build $(GOFLAGS)`)
	assert.Contains(t, makefile, `go test $(GOFLAGS) .`)
}

func TestPluginInitTemplate_ScaffoldedExamplesDemoYamlCallsRuntimePluginIDEchoThroughNormalTypeOperationSyntaxAndEndsInTerminalSuccess(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	demo := readGeneratedFile(t, pluginDir, "examples/demo.yaml")

	var parsed struct {
		States struct {
			Initial string `yaml:"initial"`
			Echo    struct {
				Type      string `yaml:"type"`
				Operation string `yaml:"operation"`
			} `yaml:"echo"`
			Done struct {
				Type   string `yaml:"type"`
				Status string `yaml:"status"`
			} `yaml:"done"`
		} `yaml:"states"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(demo), &parsed))

	assert.Equal(t, "echo", parsed.States.Initial)
	assert.Equal(t, "operation", parsed.States.Echo.Type)
	assert.Equal(t, "example.echo", parsed.States.Echo.Operation)
	assert.Equal(t, "terminal", parsed.States.Done.Type)
	assert.Equal(t, "success", parsed.States.Done.Status)
}

func TestPluginInitTemplate_ScaffoldedAgentsInstructionsDefineActionableAWFPluginRules(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	agents := readGeneratedFile(t, pluginDir, "AGENTS.md")

	for _, marker := range []string{
		"# Agent Instructions",
		"load and use the `awf-knowledge` skill",
		"https://github.com/awf-project/awf-marketplace",
		"Do not invent AWF plugin SDK APIs from memory",
		"runtime plugin id is `example`",
		"generated distribution name is `awf-plugin-example`",
		"only implemented manifest capability in this scaffold is `operations`",
		"sdk.Serve(newPlugin())",
		"OperationProvider",
		"OperationSchemaProvider",
		"sdk.NewErrorResult",
		"sdk.NewSuccessResult",
		"No operation may be a no-op",
		"make test",
		"make lint",
		"make build",
		"awf plugin list --operations",
		"awf run examples/demo.yaml",
	} {
		assert.Contains(t, agents, marker)
	}

	for _, marker := range []string{
		"for people",
		"optional guidance",
		"validators are supported",
		"custom step types are supported",
		"event listeners are supported",
	} {
		assert.NotContains(t, strings.ToLower(agents), marker)
	}
}

func TestPluginInitTemplate_ScaffoldedReadmeDocumentsImplementedOperationPluginWorkflow(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	readme := strings.ToLower(readGeneratedFile(t, pluginDir, "README.md"))

	for _, marker := range []string{
		"first plugin",
		"manifest",
		"sdk",
		"testing",
		"install",
		"enable",
		"list",
		"run",
		"package",
		"checksum",
		"release",
		"capabilities",
	} {
		assert.Contains(t, readme, marker)
	}

	for _, marker := range []string{
		"future",
		"planned",
		"canonical-port",
		"adapter",
		"direct-integration",
		"hybrid",
		"validator",
		"step-type",
		"event-listener",
		"full",
	} {
		assert.NotContains(t, readme, marker)
	}
}

func TestPluginInitTemplate_ScaffoldedGithubWorkflowsReleaseYmlPackagesBinaryPlusPluginYamlGeneratesSHA256ChecksumsAndUsesInstallerCompatibleArchiveNames(t *testing.T) {
	pluginDir := scaffoldPluginWithCLI(t)
	release := readGeneratedFile(t, pluginDir, ".github/workflows/release.yml")

	assert.Contains(t, release, "plugin.yaml")
	assert.Contains(t, strings.ToLower(release), "sha256")
	assert.Contains(t, release, ".tar.gz")
	assert.Contains(t, release, "awf-plugin-example_0.1.0_")
	assert.Contains(t, release, "GOOS")
	assert.Contains(t, release, "GOARCH")
}

func TestPluginInitTemplate_CanonicalPortUsesStrippedRuntimeIdentityAndBackendNeutralDocumentation(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	readme := readGeneratedFile(t, pluginDir, "README.md")
	agents := readGeneratedFile(t, pluginDir, "AGENTS.md")

	for _, marker := range []string{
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
		"runtime adapter discovery is not provided",
	} {
		assert.Contains(t, strings.ToLower(readme), strings.ToLower(marker))
	}
	assert.Contains(t, agents, "runtime plugin id is `notifier`")
	assert.Contains(t, agents, "generated distribution name is `awf-plugin-notifier`")
	assert.Contains(t, agents, "AWF canonical-port plugin scaffold generated by `awf plugin init --kind canonical-port`")
	assert.Contains(t, agents, "sdk.Serve(NewCanonicalPortPlugin(NewMockNotifierAdapter()))")
	assert.NotContains(t, agents, "--kind operation")
	for _, forbidden := range []string{"slack", "discord", "api_key", "/home/", "lorelei", "runtime discovers adapters"} {
		assert.NotContains(t, strings.ToLower(readme), forbidden)
	}
}

func TestPluginInitTemplate_CanonicalPortKeepsManifestSchemaAndDemoOperationAligned(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	manifestYAML := readGeneratedFile(t, pluginDir, "plugin.yaml")
	mainGo := readGeneratedFile(t, pluginDir, "main.go")
	demo := readGeneratedFile(t, pluginDir, "examples/demo.yaml")

	manifest, err := pluginmgr.NewManifestParser().Parse(strings.NewReader(manifestYAML))
	require.NoError(t, err)
	require.NoError(t, manifest.Validate())
	assert.Equal(t, "notifier", manifest.Name)

	var document struct {
		Authoring string `yaml:"authoring"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(manifestYAML), &document))
	authoring, err := sdk.ParseAuthoringMetadata([]byte(document.Authoring))
	require.NoError(t, err)
	forms, err := authoring.Forms("operations")
	require.NoError(t, err)
	require.Len(t, forms, 1)
	assert.Equal(t, "send", forms[0].Name)

	assert.Contains(t, mainGo, `operationSend = "send"`)
	assert.Contains(t, demo, "operation: notifier.send")
	assert.Contains(t, demo, "channel: general")
	assert.Contains(t, demo, "text: Hello from AWF")
	for _, content := range []string{manifestYAML, mainGo, demo} {
		assert.NotContains(t, content, "notifier.notifier.send")
		assert.NotContains(t, content, "notifier.send.send")
	}
	assert.NotContains(t, demo, "rich:")
}

func TestPluginInitTemplate_CanonicalPortExposesExactProviderAndAdapterAPIs(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
)
func TestExactProviderAndAdapterAPIs(t *testing.T) {
 var _ func(NotifierAdapter) *CanonicalPortPlugin = NewCanonicalPortPlugin
 var _ func() NotifierAdapter = NewMockNotifierAdapter
 var _ func(*CanonicalPortPlugin) []string = (*CanonicalPortPlugin).Operations
 var _ func(*CanonicalPortPlugin, string) (sdk.OperationMeta, bool) = (*CanonicalPortPlugin).GetOperationSchema
 var _ func(*CanonicalPortPlugin, context.Context, string, map[string]any) (*sdk.OperationResult, error) = (*CanonicalPortPlugin).HandleOperation
 plugin := NewCanonicalPortPlugin(NewMockNotifierAdapter())
 assert.Equal(t, []string{"send"}, plugin.Operations())
 meta, ok := plugin.GetOperationSchema("notifier.send")
 assert.False(t, ok)
 assert.Equal(t, sdk.OperationMeta{}, meta)
}`)
}

func TestPluginInitTemplate_CanonicalPortPublishesExactMutationIndependentSchema(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "encoding/json"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
func TestExactMutationIndependentSchema(t *testing.T) {
 plugin := NewCanonicalPortPlugin(NewMockNotifierAdapter())
 meta, ok := plugin.GetOperationSchema("send"); require.True(t, ok)
 assert.Equal(t, "Send a text notification through the injected adapter; unexpected adapter failures return a stable sanitized operation error.", meta.Description)
 assert.Equal(t, []sdk.InputMeta{
  {Name:"channel", Type:sdk.InputTypeString, Required:true, Description:"Destination channel for the notification.", ConstraintsAvailable:true, Constraints:[]sdk.ConstraintMeta{{Name:"minLength", Value:1}}, ExamplesAvailable:true, Examples:[]any{"general"}},
  {Name:"text", Type:sdk.InputTypeString, Required:true, Description:"Notification text to send.", ConstraintsAvailable:true, Constraints:[]sdk.ConstraintMeta{{Name:"minLength", Value:1}}, ExamplesAvailable:true, Examples:[]any{"hello"}},
  {Name:"rich", Type:sdk.InputTypeObject, Description:"Optional backend-neutral rich content.", ConstraintsAvailable:true, Constraints:[]sdk.ConstraintMeta{{Name:"maxProperties", Value:32}}, ExamplesAvailable:true, Examples:[]any{map[string]any{}}},
 }, meta.Inputs)
 assert.Equal(t, []sdk.OutputMeta{
  {Name:"message_id", Type:sdk.InputTypeString, Description:"Identifier assigned to the sent message.", ConstraintsAvailable:true, Constraints:[]sdk.ConstraintMeta{{Name:"minLength", Value:1}}, ExamplesAvailable:true, Examples:[]any{"mock-message-id"}},
  {Name:"channel", Type:sdk.InputTypeString, Description:"Channel that received the message.", ConstraintsAvailable:true, Constraints:[]sdk.ConstraintMeta{{Name:"minLength", Value:1}}, ExamplesAvailable:true, Examples:[]any{"general"}},
 }, meta.Outputs)
 assert.True(t, meta.MetadataAvailable); assert.True(t, meta.ExamplesAvailable)
 assert.Equal(t, []map[string]any{{"channel":"general", "text":"hello"}}, meta.Examples)
 baseline, err := json.Marshal(meta); require.NoError(t, err)
 meta.Inputs[2].Examples[0].(map[string]any)["changed"] = true
	for i := range meta.Inputs { meta.Inputs[i].Name="changed"; meta.Inputs[i].Constraints[0].Name="changed"; meta.Inputs[i].Examples[0]="changed" }
 for i := range meta.Outputs { meta.Outputs[i].Name="changed"; meta.Outputs[i].Constraints[0].Name="changed"; meta.Outputs[i].Examples[0]="changed" }
 meta.Examples[0]["channel"]="changed"
 again, ok := plugin.GetOperationSchema("send"); require.True(t, ok)
 got, err := json.Marshal(again); require.NoError(t, err)
 assert.JSONEq(t, string(baseline), string(got))
}`)
}

func TestPluginInitTemplate_CanonicalPortDelegatesValidSendAndReturnsExactResult(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
type recordingAdapter struct { calls int; request SendRequest }
func (r *recordingAdapter) Send(_ context.Context, request SendRequest) (SendResult, error) { r.calls++; r.request=request; return SendResult{MessageID:"mock-message-id", Channel:request.Channel}, nil }
func TestDelegatesValidSend(t *testing.T) {
 adapter := &recordingAdapter{}
 result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", map[string]any{"channel":"general", "text":"hello"})
 require.NoError(t, err)
 assert.Equal(t, sdk.NewSuccessResult("message sent", map[string]any{"message_id":"mock-message-id", "channel":"general"}), result)
 assert.Equal(t, 1, adapter.calls)
 assert.Equal(t, SendRequest{Channel:"general", Text:"hello"}, adapter.request)
}`)
}

func TestPluginInitTemplate_CanonicalPortRejectsInvalidSendInputs(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "fmt"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
type rejectingInputAdapter struct { calls int }
func (r *rejectingInputAdapter) Send(context.Context, SendRequest) (SendResult, error) { r.calls++; return SendResult{}, nil }
func TestRejectsInvalidSendInputs(t *testing.T) {
 marker := "private-rejected-value"
 tests := []struct{ field string; inputs map[string]any }{
  {"channel", map[string]any{"text":"hello"}}, {"channel", map[string]any{"channel":"", "text":"hello"}}, {"channel", map[string]any{"channel":marker, "text":"hello"}},
  {"text", map[string]any{"channel":"general"}}, {"text", map[string]any{"channel":"general", "text":""}}, {"text", map[string]any{"channel":"general", "text":map[string]any{"value":marker}}},
 }
 tests[2].inputs["channel"] = []string{marker}
 adapter := &rejectingInputAdapter{}; plugin := NewCanonicalPortPlugin(adapter)
 for i, tt := range tests { t.Run(fmt.Sprint(i), func(t *testing.T) { result, err := plugin.HandleOperation(context.Background(), "send", tt.inputs); require.NoError(t, err); assert.Equal(t, sdk.NewErrorResult("invalid send input: "+tt.field+" must be a non-empty string"), result); assert.NotContains(t, result.Error, marker) }) }
 assert.Zero(t, adapter.calls)
}`)
}

func TestPluginInitTemplate_CanonicalPortRejectsUnknownOperation(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
type unknownRecordingAdapter struct { calls int }
func (r *unknownRecordingAdapter) Send(context.Context, SendRequest) (SendResult, error) { r.calls++; return SendResult{}, nil }
func TestRejectsUnknownOperation(t *testing.T) { adapter := &unknownRecordingAdapter{}; result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "other", nil); require.NoError(t, err); assert.Equal(t, sdk.NewErrorResult("unknown operation: other"), result); assert.Zero(t, adapter.calls) }
`)
}

func TestPluginInitTemplate_CanonicalPortReturnsUnsupportedCapabilityResultWithoutDisclosure(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	output := runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "errors"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
func TestUnsupportedCapabilityIsRedacted(t *testing.T) {
 marker := "private-rich-marker"
 request := SendRequest{Channel:"general", Text:"hello", Rich:map[string]any{"marker":marker}}
 _, adapterErr := NewMockNotifierAdapter().Send(context.Background(), request)
 require.True(t, errors.Is(adapterErr, errUnsupportedRich))
 result, err := NewCanonicalPortPlugin(NewMockNotifierAdapter()).HandleOperation(context.Background(), "send", map[string]any{"channel":request.Channel, "text":request.Text, "rich":request.Rich})
 require.NoError(t, err)
 assert.Equal(t, sdk.NewErrorResult("canonical capability \"rich\" is unsupported by the generated mock adapter; implement it in an adapter or omit \"rich\""), result)
 assert.False(t, result.Success); assert.Empty(t, result.Output); assert.Nil(t, result.Data)
 for _, forbidden := range []string{marker, errUnsupportedRich.Error(), "errors.errorString", "/home/"} { assert.NotContains(t, result.Error, forbidden) }
}`)
	for _, forbidden := range []string{"private-rich-marker", "generated mock adapter does not support rich content", "/home/"} {
		assert.NotContains(t, output, forbidden)
	}
}

func TestPluginInitTemplate_CanonicalPortRedactsUnexpectedAdapterFailures(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	output := runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "context"
 "errors"
 "testing"
 "github.com/awf-project/cli/pkg/plugin/sdk"
 "github.com/stretchr/testify/assert"
 "github.com/stretchr/testify/require"
)
type privateFailingAdapter struct{}
func (privateFailingAdapter) Send(context.Context, SendRequest) (SendResult, error) { return SendResult{}, errors.New("private-adapter-marker token=secret-must-not-escape") }
func TestUnexpectedAdapterFailureIsSafe(t *testing.T) {
 for _, adapter := range []NotifierAdapter{privateFailingAdapter{}, nil} {
  result, err := NewCanonicalPortPlugin(adapter).HandleOperation(context.Background(), "send", map[string]any{"channel":"general", "text":"hello"})
  require.NoError(t, err)
  assert.Equal(t, sdk.NewErrorResult("notification adapter failed"), result)
  assert.NotContains(t, result.Error, "private-adapter-marker")
  assert.NotContains(t, result.Error, "secret-must-not-escape")
 }
}`)
	for _, forbidden := range []string{"private-adapter-marker", "secret-must-not-escape"} {
		assert.NotContains(t, output, forbidden)
	}
}

func TestPluginInitTemplate_GeneratedCanonicalProbeCapturesPassingTestOutput(t *testing.T) {
	pluginDir := scaffoldCanonicalPortPluginWithCLI(t)
	output := runGeneratedCanonicalProbe(t, pluginDir, `package main
import (
 "fmt"
 "testing"
)
func TestPassingProbeOutput(t *testing.T) { fmt.Print("passing-probe-output") }
`)
	assert.Contains(t, output, "passing-probe-output")
}

func scaffoldCanonicalPortPluginWithCLI(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "awf-plugin-notifier")
	cmd := cli.NewRootCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"plugin", "init", "awf-plugin-notifier", "--kind", "canonical-port", "--output", pluginDir, "--force", "--storage", filepath.Join(root, "storage")})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, ".data"))
	require.NoError(t, cmd.Execute(), output.String())
	return pluginDir
}

func runGeneratedCanonicalProbe(t *testing.T, pluginDir, probe string) string {
	t.Helper()
	probePath := filepath.Join(pluginDir, "canonical_port_contract_test.go")
	require.NoError(t, os.WriteFile(probePath, []byte(probe), 0o600))
	t.Cleanup(func() { assert.NoError(t, os.Remove(probePath)) })
	cmd := exec.CommandContext(t.Context(), "go", "test", "-v", "-count=1", ".")
	cmd.Dir = pluginDir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	require.NoError(t, cmd.Run(), output.String())
	return output.String()
}

func scaffoldPluginWithCLI(t *testing.T) string {
	t.Helper()

	tmpDir, err := os.MkdirTemp(".", ".plugin-init-test-*")
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, os.RemoveAll(tmpDir))
	})
	pluginDir := filepath.Join(tmpDir, "awf-plugin-example")

	cmd := cli.NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"plugin",
		"init",
		"awf-plugin-example",
		"--kind",
		"operation",
		"--output",
		pluginDir,
		"--force",
		"--storage",
		filepath.Join(tmpDir, "storage"),
	})

	err = cmd.Execute()
	require.NoError(t, err, "plugin init should scaffold through the public CLI command:\n%s", out.String())

	return pluginDir
}

func generatedFilePaths(t *testing.T, root string) []string {
	t.Helper()

	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(relative))
		return nil
	}))
	sort.Strings(paths)

	return paths
}

func readGeneratedFile(t *testing.T, root, relativePath string) string {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relativePath)))
	require.NoError(t, err)
	require.NotEmpty(t, content, "expected generated file %q to have content", relativePath)

	return string(content)
}

func parseMakeTargets(makefile string) map[string]struct{} {
	targets := make(map[string]struct{})
	for _, line := range strings.Split(makefile, "\n") {
		if line == "" || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		target, _, found := strings.Cut(line, ":")
		if found && target != "" && !strings.ContainsAny(target, " \t") {
			targets[target] = struct{}{}
		}
	}
	return targets
}
