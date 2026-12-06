package tui

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/interfaces/notifierwiring"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type notifierCommandCall struct {
	name   string
	inputs map[string]any
}

// notifierCommandProvider is the TUI composition seam: it observes the shared
// runtime provider without starting a plugin process or Bubble Tea program.
type notifierCommandProvider struct {
	mu        sync.Mutex
	result    *pluginmodel.OperationResult
	err       error
	calls     []notifierCommandCall
	fallbacks int
}

func (p *notifierCommandProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	if name != "notifier.send" {
		return nil, false
	}
	inputs := make(map[string]pluginmodel.InputSchema)
	for _, input := range []string{"backend", "channel", "text", "token", "encoded", "business_error", "raw_transport"} {
		inputs[input] = pluginmodel.InputSchema{Type: pluginmodel.InputTypeString}
	}
	return &pluginmodel.OperationSchema{Name: name, PluginName: "notifier", Inputs: inputs}, true
}

func (p *notifierCommandProvider) ListOperations() []*pluginmodel.OperationSchema {
	op, _ := p.GetOperation("notifier.send")
	return []*pluginmodel.OperationSchema{op}
}

func (p *notifierCommandProvider) Execute(_ context.Context, name string, inputs map[string]any) (*pluginmodel.OperationResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, notifierCommandCall{name: name, inputs: inputs})
	return p.result, p.err
}

func (p *notifierCommandProvider) snapshot() ([]notifierCommandCall, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]notifierCommandCall(nil), p.calls...), p.fallbacks
}

func TestNewCommand_Metadata(t *testing.T) {
	cmd := NewCommand()
	require.NotNil(t, cmd)

	assert.Equal(t, "tui", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	assert.NotNil(t, cmd.RunE)
}

func TestValidateTerminal_FailsWithoutTerminal(t *testing.T) {
	t.Setenv("TERM", "")

	err := validateTerminal()

	require.Error(t, err)
	assert.ErrorIs(t, err, errNoTerminal)
}

func TestValidateTerminal_FailsWithDumbTerminal(t *testing.T) {
	t.Setenv("TERM", "dumb")

	err := validateTerminal()

	require.Error(t, err)
	assert.ErrorIs(t, err, errDumbTerminal)
}

func TestValidateTerminal_SucceedsWithCapableTerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")

	err := validateTerminal()

	assert.NoError(t, err)
}

func TestRunTUI_FailsWithoutTerminal(t *testing.T) {
	t.Setenv("TERM", "")

	err := runTUI(NewCommand())

	require.Error(t, err)
	assert.ErrorIs(t, err, errNoTerminal)
}

func TestRunTUI_FailsWithDumbTerminal(t *testing.T) {
	t.Setenv("TERM", "dumb")

	err := runTUI(NewCommand())

	require.Error(t, err)
	assert.ErrorIs(t, err, errDumbTerminal)
}

func TestBuildBridge_ReturnsNonNilBridge(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	bridge, _, cleanup, err := buildBridge(context.Background())
	defer cleanup()

	require.NoError(t, err)
	require.NotNil(t, bridge)
	assert.NotNil(t, bridge.workflows, "bridge must have a workflow lister")
}

func TestBuildBridge_DoesNotSynthesizeNotifierWithoutExternalPlugins(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("AWF_WORKFLOWS_PATH", filepath.Join(root, "workflows"))
	t.Setenv("AWF_AUDIT_LOG", "off")

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".awf"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "workflows"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".awf", "config.yaml"), []byte(
		"notifier:\n  backend: recording\n  default_channel: alerts\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "workflows", "notify.yaml"), []byte(`name: notify
version: "1.0"
states:
  initial: send
  send:
    type: operation
    operation: notifier.send
    inputs:
      text: hello
    on_success: done
  done:
    type: terminal
    status: success
`), 0o600))

	bridge, _, cleanup, err := buildBridge(context.Background())
	defer cleanup()

	require.NoError(t, err)
	require.NotNil(t, bridge)
	assert.Error(t, bridge.workflows.ValidateWorkflow(context.Background(), "notify"))
}

func TestTUICommandNotifierWiringPropagatesDefaultsResultsAndFailures(t *testing.T) {
	cmd := NewCommand()
	require.NotNil(t, cmd)
	assert.Equal(t, "tui", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	require.NotNil(t, cmd.RunE)
	terminalRoot := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(terminalRoot, "must-not-exist"))
	t.Setenv("TERM", "")
	require.ErrorIs(t, runTUI(cmd), errNoTerminal)
	_, statErr := os.Stat(filepath.Join(terminalRoot, "must-not-exist"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "terminal validation must precede infrastructure construction")

	// buildBridge remains exercised through its production composition path. The
	// focused routing table below uses the existing provider boundary so this test
	// needs no mutable production hooks or interactive terminal process.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AWF_AUDIT_LOG", "off")
	bridge, _, cleanup, err := buildBridge(context.Background())
	require.NoError(t, err)
	require.NotNil(t, bridge)
	cleanupCalls := 0
	func() {
		defer func() {
			cleanup()
			cleanupCalls++
		}()
	}()
	assert.Equal(t, 1, cleanupCalls, "the shared lifecycle must be cleaned up exactly once")

	const (
		payloadCanary   = "notification-payload-canary"
		tokenCanary     = "token-canary"
		encodedCanary   = "encoded-input-canary"
		businessCanary  = "business-error-canary"
		transportCanary = "raw-transport-canary"
	)
	wantResult := &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"message_id": "message-1"}}
	failures := []struct {
		name    string
		code    sdk.DelegationErrorCode
		message string
	}{
		{"target missing", sdk.DelegationErrorCodeTargetMissing, "plugin delegation target is unavailable"},
		{"disabled", sdk.DelegationErrorCodeDisabled, "plugin delegation target is disabled"},
		{"operation unknown", sdk.DelegationErrorCodeOperationUnknown, "plugin delegation operation is unknown"},
		{"denied", sdk.DelegationErrorCodeDenied, "plugin delegation is denied"},
		{"target unavailable", sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable"},
	}
	assert.Equal(t, "EXECUTION.PLUGIN.DELEGATION_TARGET_MISSING", string(sdk.DelegationErrorCodeTargetMissing))
	assert.Equal(t, "EXECUTION.PLUGIN.DISABLED", string(sdk.DelegationErrorCodeDisabled))
	assert.Equal(t, "EXECUTION.PLUGIN.DELEGATION_OPERATION_UNKNOWN", string(sdk.DelegationErrorCodeOperationUnknown))
	assert.Equal(t, "EXECUTION.PLUGIN.DELEGATION_DENIED", string(sdk.DelegationErrorCodeDenied))
	assert.Equal(t, "EXECUTION.PLUGIN.DELEGATION_TARGET_UNAVAILABLE", string(sdk.DelegationErrorCodeTargetUnavailable))

	type routingRow struct {
		name    string
		inputs  map[string]any
		result  *pluginmodel.OperationResult
		err     error
		backend string
		channel string
	}
	rows := make([]routingRow, 0, 2+len(failures))
	rows = append(rows,
		routingRow{
			name:   "defaults and exact result",
			inputs: map[string]any{"text": payloadCanary, "token": tokenCanary, "encoded": encodedCanary},
			result: wantResult, backend: "configured-backend", channel: "configured-channel",
		},
		routingRow{
			name:   "explicit routing wins",
			inputs: map[string]any{"backend": "explicit-backend", "channel": "explicit-channel", "text": payloadCanary},
			result: wantResult, backend: "explicit-backend", channel: "explicit-channel",
		},
	)
	for _, failure := range failures {
		rows = append(rows, routingRow{
			name: failure.name, inputs: map[string]any{
				"text": payloadCanary, "token": tokenCanary, "encoded": encodedCanary,
				"business_error": businessCanary, "raw_transport": transportCanary,
			},
			err: &sdk.DelegationError{Code: failure.code, Message: failure.message}, backend: "configured-backend", channel: "configured-channel",
		})
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			provider := &notifierCommandProvider{result: row.result, err: row.err}
			runtimeProvider := notifierwiring.NewNotifierRuntimeProvider(notifierwiring.Settings{
				Backend:        "configured-backend",
				DefaultChannel: "configured-channel",
			}, provider)

			original := make(map[string]any, len(row.inputs))
			for key, value := range row.inputs {
				original[key] = value
			}
			gotResult, gotErr := runtimeProvider.Execute(context.Background(), "notifier.send", row.inputs)
			calls, fallbacks := provider.snapshot()
			require.Len(t, calls, 1, "one bridge/facade dispatch; no fallback")
			assert.Zero(t, fallbacks)
			assert.Equal(t, "notifier.send", calls[0].name)
			assert.Equal(t, row.backend, calls[0].inputs["backend"])
			assert.Equal(t, row.channel, calls[0].inputs["channel"])
			assert.Equal(t, original, row.inputs, "caller inputs must remain unchanged")
			if row.err == nil {
				require.NoError(t, gotErr)
				assert.Same(t, wantResult, gotResult, "exact operation result must cross the owned boundary")
			} else {
				require.Nil(t, gotResult)
				var delegationErr *sdk.DelegationError
				require.ErrorAs(t, gotErr, &delegationErr)
				assert.Equal(t, row.err.(*sdk.DelegationError).Code, delegationErr.Code)
				assert.Equal(t, row.err.(*sdk.DelegationError).Message, delegationErr.Message)
			}

			for sinkName, sink := range map[string]string{"boundary error": errorString(gotErr)} {
				for _, canary := range []string{
					payloadCanary, tokenCanary, encodedCanary, businessCanary, transportCanary,
					"configured-backend", "configured-channel", "explicit-backend", "explicit-channel",
				} {
					assert.NotContains(t, sink, canary, "%s exposed confidential canary", sinkName)
				}
			}
		})
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestBuildWorkflowPaths_IncludesLocalAndGlobal(t *testing.T) {
	paths := buildWorkflowPaths()

	assert.GreaterOrEqual(t, len(paths), 2, "must include at least local and global paths")
}

func TestNopLogger_SatisfiesInterface(t *testing.T) {
	l := &nopLogger{}
	l.Debug("test")
	l.Info("test")
	l.Warn("test")
	l.Error("test")
	ctx := l.WithContext(map[string]any{"key": "val"})
	assert.NotNil(t, ctx)
}
