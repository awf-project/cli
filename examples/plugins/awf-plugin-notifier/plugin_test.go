package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/awf-project/cli/pkg/plugin/notifier"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestNotifierPluginExposesCanonicalSchemas(t *testing.T) {
	plugin := NewNotifierPlugin()
	contracts := notifier.Contracts(notifier.Defaults{})
	wantOperations := make([]string, len(contracts))

	for i, contract := range contracts {
		wantOperations[i] = contract.Name
		meta, ok := plugin.GetOperationSchema(contract.Name)
		require.True(t, ok, "schema missing for %s", contract.Name)
		assert.Equal(t, contractMeta(contract), meta)
	}

	assert.Equal(t, wantOperations, plugin.Operations())
	_, ok := plugin.GetOperationSchema("notifier.unknown")
	assert.False(t, ok)

	var _ sdk.Plugin = plugin
	var _ sdk.OperationProvider = plugin
	var _ sdk.OperationSchemaProvider = plugin
	var _ sdk.BrokerAwarePlugin = plugin
}

func TestNotifierPluginManifestAllowsOnlyDeclaredAdapterOperations(t *testing.T) {
	manifest, err := pluginmgr.NewManifestParser().ParseFile("plugin.yaml")
	require.NoError(t, err)
	assert.True(t, manifest.HasCapability(pluginmodel.CapabilityDelegation))
	assert.Empty(t, manifest.Delegation.Allow)

	fixture := strings.NewReader(`
name: notifier
version: 1.0.0
awf_version: ">=0.4.0"
capabilities: [operations, delegation]
delegation:
  allow:
    - recording.send
    - recording.update
    - recording.react
    - recording.upload
`)
	allowed, err := pluginmgr.NewManifestParser().Parse(fixture)
	require.NoError(t, err)

	for _, operation := range []string{"send", "update", "react", "upload"} {
		qualified, parseErr := pluginmodel.ParseQualifiedOperation("recording." + operation)
		require.NoError(t, parseErr)
		assert.True(t, allowed.AllowsDelegation(qualified))
	}
	undeclared, err := pluginmodel.ParseQualifiedOperation("recording.delete")
	require.NoError(t, err)
	assert.False(t, allowed.AllowsDelegation(undeclared))
}

func TestNotifierPluginDelegatesToExactAdapterOperation(t *testing.T) {
	tests := []struct {
		operation string
		inputs    map[string]any
		want      string
	}{
		{notifier.OperationSend, map[string]any{"backend": "recording", "channel": "alerts;$(must-not-run)", "text": "send"}, "recording.send"},
		{notifier.OperationUpdate, map[string]any{"backend": "recording", "channel": "alerts", "message_id": "m1", "text": "update"}, "recording.update"},
		{notifier.OperationReact, map[string]any{"backend": "recording", "channel": "alerts", "message_id": "m1", "emoji": ":+1:"}, "recording.react"},
		{notifier.OperationUpload, map[string]any{"backend": "recording", "channel": "alerts", "filename": "a;$(no)", "content": "bytes", "title": "title"}, "recording.upload"},
	}
	for _, tt := range tests {
		t.Run(tt.operation, func(t *testing.T) {
			host := &recordingHostOperationService{response: successDelegationResponse()}
			client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
			response, err := client.Execute(context.Background(), executeRequest(t, tt.operation, tt.inputs, "host-issued-scope"))
			require.NoError(t, err)
			require.True(t, response.Success)
			request := host.request()
			require.NotNil(t, request)
			assert.Equal(t, tt.want, request.QualifiedOperation)
			assert.Equal(t, "host-issued-scope", request.DelegationScopeId)
			assert.NotContains(t, request.Inputs, "backend")
			assert.Equal(t, 1, host.callCount())
			assert.Equal(t, "recording", tt.inputs["backend"], "normalization must not mutate caller input")
		})
	}

	t.Run("defaults and explicit overrides", func(t *testing.T) {
		plugin := NewNotifierPlugin()
		plugin.defaults = notifier.Defaults{Backend: "default-adapter", Channel: "default-channel"}
		host := &recordingHostOperationService{response: successDelegationResponse()}
		client := newBrokerBackedOperationClient(t, plugin, host)
		_, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend,
			map[string]any{"text": "defaulted"}, "scope-default"))
		require.NoError(t, err)
		first := host.requestAt(0)
		assert.Equal(t, "default-adapter.send", first.QualifiedOperation)
		assert.JSONEq(t, `"default-channel"`, string(first.Inputs["channel"]))

		_, err = client.Execute(context.Background(), executeRequest(t, notifier.OperationSend,
			map[string]any{"backend": "override", "channel": "override-channel", "text": "overridden"}, "scope-override"))
		require.NoError(t, err)
		second := host.requestAt(1)
		assert.Equal(t, "override.send", second.QualifiedOperation)
		assert.JSONEq(t, `"override-channel"`, string(second.Inputs["channel"]))
	})

	t.Run("caller cancellation and concurrent calls", func(t *testing.T) {
		var observedCancellation atomic.Bool
		cancelStarted := make(chan struct{})
		host := &recordingHostOperationService{delegate: func(ctx context.Context, request *pluginv1.DelegateOperationRequest) (*pluginv1.DelegateOperationResponse, error) {
			if request.DelegationScopeId == "cancel-scope" {
				close(cancelStarted)
				<-ctx.Done()
				observedCancellation.Store(true)
				return nil, status.Error(codes.Canceled, "private")
			}
			return successDelegationResponse(), nil
		}}
		client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, callErr := client.Execute(ctx, executeRequest(t, notifier.OperationSend,
				map[string]any{"backend": "recording", "channel": "alerts", "text": "cancel"}, "cancel-scope"))
			errCh <- callErr
		}()
		<-cancelStarted
		cancel()
		err := <-errCh
		assert.Error(t, err)

		const calls = 16
		var wg sync.WaitGroup
		for i := 0; i < calls; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, callErr := client.Execute(context.Background(), executeRequest(t, notifier.OperationReact,
					map[string]any{"backend": "recording", "channel": "alerts", "message_id": "m", "emoji": "+1"}, "parallel-scope"))
				assert.NoError(t, callErr)
				assert.True(t, response.GetSuccess())
			}()
		}
		wg.Wait()
		assert.True(t, observedCancellation.Load())
		assert.Equal(t, calls+1, host.callCount())
	})
}

func TestNotifierPluginPreservesBusinessFailure(t *testing.T) {
	want := &pluginv1.ExecuteResponse{
		Success: false,
		Output:  "adapter-output",
		Data: map[string][]byte{
			"message_id": []byte(`"message-1"`),
		},
		Error: "business-error-canary",
	}
	host := &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{Result: want}}
	client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)

	response, err := client.Execute(context.Background(), &pluginv1.ExecuteRequest{
		Operation: notifier.OperationSend,
		Inputs: map[string][]byte{
			"backend": encodeInput(t, "recording"),
			"channel": encodeInput(t, "alerts"),
			"text":    encodeInput(t, "notification-canary"),
		},
		DelegationScopeId: "host-issued-scope",
	})

	require.NoError(t, err)
	require.NotNil(t, response)
	assert.False(t, response.Success)
	assert.Equal(t, want.Output, response.Output)
	assert.Equal(t, want.Data, response.Data)
	assert.Equal(t, want.Error, response.Error)
	request := host.request()
	require.NotNil(t, request)
	assert.Equal(t, "recording.send", request.QualifiedOperation)
	assert.Equal(t, "host-issued-scope", request.DelegationScopeId)
	assert.NotContains(t, request.Inputs, "backend")
	assert.Equal(t, 1, host.callCount())
}

func TestNotifierPluginReportsUnavailableHostAndTarget(t *testing.T) {
	plugin := NewNotifierPlugin()
	inputs := map[string]any{
		"backend": "recording",
		"channel": "alerts",
		"text":    "notification-canary",
	}

	result, err := plugin.HandleOperation(context.Background(), notifier.OperationSend, inputs)
	assert.Nil(t, result)
	assertDelegationError(t, err, sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable")

	plugin.SetHostClient((*sdk.HostClient)(nil))
	result, err = plugin.HandleOperation(context.Background(), notifier.OperationSend, inputs)
	assert.Nil(t, result)
	assertDelegationError(t, err, sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable")
	assert.NotContains(t, errorText(err), "notification-canary")
}

func TestNotifierPluginMapsEveryHostFailure(t *testing.T) {
	inputs := map[string]any{"backend": "recording", "channel": "alerts", "text": "notification-canary"}

	t.Run("missing host scope", func(t *testing.T) {
		host := &recordingHostOperationService{response: successDelegationResponse()}
		client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
		response, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend, inputs, ""))
		assertWireDelegationError(t, response, err, sdk.DelegationErrorCodeScopeInvalid, "delegation scope is unavailable")
		assert.Zero(t, host.callCount())
	})

	tests := []struct {
		name     string
		code     sdk.DelegationErrorCode
		message  string
		sentinel error
	}{
		{"target missing", sdk.DelegationErrorCodeTargetMissing, "plugin delegation target is unavailable", nil},
		{"disabled", sdk.DelegationErrorCodeDisabled, "plugin delegation target is disabled", nil},
		{"operation unknown", sdk.DelegationErrorCodeOperationUnknown, "plugin delegation operation is unknown", nil},
		{"denied", sdk.DelegationErrorCodeDenied, "plugin delegation is denied", nil},
		{"canceled", sdk.DelegationErrorCodeCanceled, "delegation was canceled", context.Canceled},
		{"deadline", sdk.DelegationErrorCodeDeadlineExceeded, "delegation deadline was exceeded", context.DeadlineExceeded},
		{"unavailable", sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{
				ErrorCode: string(tt.code), ErrorMessage: tt.message,
			}}
			client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
			response, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend, inputs, "scope"))
			assertWireDelegationError(t, response, err, tt.code, tt.message)
			if tt.sentinel != nil {
				assert.Contains(t, response.Error, string(tt.code))
			}
			assert.Equal(t, 1, host.callCount())
		})
	}

	t.Run("malformed response", func(t *testing.T) {
		host := &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{}}
		client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
		response, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend, inputs, "scope"))
		assertWireDelegationError(t, response, err, sdk.DelegationErrorCodeTargetUnavailable, "invalid delegation response")
	})

	t.Run("transport failure", func(t *testing.T) {
		host := &recordingHostOperationService{delegate: func(context.Context, *pluginv1.DelegateOperationRequest) (*pluginv1.DelegateOperationResponse, error) {
			return nil, status.Error(codes.Unavailable, "raw-transport-status-canary")
		}}
		client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
		response, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend, inputs, "scope"))
		assertWireDelegationError(t, response, err, sdk.DelegationErrorCodeTargetUnavailable, "delegation target is unavailable")
		assert.NotContains(t, response.Error, "raw-transport-status-canary")
	})
}

func TestNotifierPluginDiagnosticsRemainConfidential(t *testing.T) {
	canaries := []string{
		"notification-text-canary", "token-config-canary", "encoded-input-canary",
		"business-error-canary", "raw-transport-status-canary",
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	tests := []struct {
		name     string
		response *pluginv1.DelegateOperationResponse
		rpcError error
	}{
		{name: "success", response: successDelegationResponse()},
		{name: "business failure", response: &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{Error: canaries[3]}}},
		{name: "host failure", response: &pluginv1.DelegateOperationResponse{ErrorCode: string(sdk.DelegationErrorCodeDenied), ErrorMessage: "plugin delegation is denied"}},
		{name: "transport failure", rpcError: status.Error(codes.Unavailable, canaries[4])},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &recordingHostOperationService{response: tt.response, delegate: func(context.Context, *pluginv1.DelegateOperationRequest) (*pluginv1.DelegateOperationResponse, error) {
				return tt.response, tt.rpcError
			}}
			client := newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)
			response, err := client.Execute(context.Background(), executeRequest(t, notifier.OperationSend, map[string]any{
				"backend": "recording", "channel": canaries[1], "text": canaries[0], "thread_id": canaries[2],
			}, "scope"))
			diagnostic := errorText(err)
			if response != nil && !response.Success {
				// Business error data is an intentional structured result, not a diagnostic.
				diagnostic = ""
			}
			for _, canary := range canaries {
				assert.NotContains(t, diagnostic, canary)
				assert.NotContains(t, logs.String(), canary)
			}
		})
	}
}

func TestNotifierPluginAutonomousBoundaryUsesApplicationDelegator(t *testing.T) {
	provider := &integrationOperationProvider{}
	plugins := mocks.NewMockPluginManager()
	notifierInfo := plugins.AddPlugin("notifier", pluginmodel.StatusRunning)
	notifierInfo.Type = pluginmodel.PluginTypeExternal
	notifierInfo.Manifest.Capabilities = []string{pluginmodel.CapabilityDelegation}
	notifierInfo.Manifest.Delegation.Allow = []pluginmodel.QualifiedOperation{
		{Plugin: "recording", Operation: "send"},
	}
	recordingInfo := plugins.AddPlugin("recording", pluginmodel.StatusRunning)
	recordingInfo.Type = pluginmodel.PluginTypeExternal

	delegator := application.NewPluginOperationDelegator(
		provider,
		integrationOperationLookup{},
		plugins,
		integrationPluginState{},
		ports.NopLogger{},
	)
	host := pluginmgr.NewHostOperationService("notifier", delegator, ports.NopLogger{})
	provider.client = newBrokerBackedOperationClient(t, NewNotifierPlugin(), host)

	inputs := map[string]any{
		"backend": "recording", "channel": "alerts", "text": "autonomous-boundary-canary",
	}
	result, err := delegator.Execute(context.Background(), notifier.OperationSend, inputs)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Success)
	assert.Equal(t, "adapter-result", result.Outputs["output"])
	assert.Equal(t, 1, provider.adapterCallCount())
	assert.Equal(t, "recording.send", provider.adapterOperation())
	assert.NotContains(t, provider.adapterInputs(), "backend")

	// The same public boundary must authorize before invoking an undeclared target.
	inputs["backend"] = "undeclared"
	undeclaredInfo := plugins.AddPlugin("undeclared", pluginmodel.StatusRunning)
	undeclaredInfo.Type = pluginmodel.PluginTypeExternal
	result, err = delegator.Execute(context.Background(), notifier.OperationSend, inputs)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Success)
	assert.Equal(t, string(sdk.DelegationErrorCodeDenied)+": plugin delegation is denied", result.Error)
	assert.Equal(t, 1, provider.adapterCallCount(), "denied target must not reach the adapter")
}

func TestNotifierPluginRejectsMalformedRequests(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
	}{
		{name: "unknown operation", operation: "notifier.delete", inputs: map[string]any{"backend": "recording"}},
		{name: "missing backend", operation: notifier.OperationSend, inputs: map[string]any{"channel": "alerts", "text": "hello"}},
		{name: "missing text", operation: notifier.OperationSend, inputs: map[string]any{"backend": "recording", "channel": "alerts"}},
		{name: "malformed rich payload", operation: notifier.OperationSend, inputs: map[string]any{"backend": "recording", "channel": "alerts", "text": "hello", "rich": "invalid"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := NewNotifierPlugin().HandleOperation(context.Background(), tt.operation, tt.inputs)
			assert.Nil(t, result)
			assert.ErrorIs(t, err, notifier.ErrInvalidInput)
		})
	}
}

func contractMeta(contract notifier.Contract) sdk.OperationMeta {
	inputNames := make([]string, 0, len(contract.Inputs))
	for name := range contract.Inputs {
		inputNames = append(inputNames, name)
	}
	sort.Strings(inputNames)

	inputs := make([]sdk.InputMeta, 0, len(inputNames))
	for _, name := range inputNames {
		input := contract.Inputs[name]
		defaultValue, _ := input.Default.(string)
		inputs = append(inputs, sdk.InputMeta{
			Name: name, Type: input.Type, Required: input.Required,
			Default: defaultValue, Validation: input.Validation,
		})
	}
	outputs := make([]sdk.OutputMeta, len(contract.Outputs))
	for i, name := range contract.Outputs {
		outputs[i] = sdk.OutputMeta{Name: name}
	}

	return sdk.OperationMeta{Inputs: inputs, Outputs: outputs}
}

func assertDelegationError(
	t *testing.T,
	err error,
	wantCode sdk.DelegationErrorCode,
	wantMessage string,
) {
	t.Helper()
	var delegationErr *sdk.DelegationError
	require.ErrorAs(t, err, &delegationErr)
	assert.Equal(t, wantCode, delegationErr.Code)
	assert.Equal(t, wantMessage, delegationErr.Message)
}

func errorText(err error) string {
	if err == nil {
		return strings.Repeat("", 0)
	}
	return err.Error()
}

type brokerCapturePlugin struct {
	goplugin.NetRPCUnsupportedPlugin
	serverBroker *goplugin.GRPCBroker
	clientBroker *goplugin.GRPCBroker
}

func (p *brokerCapturePlugin) GRPCServer(broker *goplugin.GRPCBroker, _ *grpc.Server) error {
	p.serverBroker = broker
	return nil
}

func (p *brokerCapturePlugin) GRPCClient(
	_ context.Context,
	broker *goplugin.GRPCBroker,
	_ *grpc.ClientConn,
) (any, error) {
	p.clientBroker = broker
	return struct{}{}, nil
}

type recordingHostOperationService struct {
	pluginv1.UnimplementedHostOperationServiceServer

	mu       sync.Mutex
	requests []*pluginv1.DelegateOperationRequest
	response *pluginv1.DelegateOperationResponse
	delegate func(context.Context, *pluginv1.DelegateOperationRequest) (*pluginv1.DelegateOperationResponse, error)
}

func (s *recordingHostOperationService) DelegateOperation(
	ctx context.Context,
	request *pluginv1.DelegateOperationRequest,
) (*pluginv1.DelegateOperationResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, request)
	delegate := s.delegate
	response := s.response
	s.mu.Unlock()
	if delegate != nil {
		return delegate(ctx, request)
	}
	return response, nil
}

func (s *recordingHostOperationService) request() *pluginv1.DelegateOperationRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return nil
	}
	return s.requests[0]
}

func (s *recordingHostOperationService) requestAt(index int) *pluginv1.DelegateOperationRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.requests) {
		return nil
	}
	return s.requests[index]
}

func (s *recordingHostOperationService) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func newBrokerBackedOperationClient(
	t *testing.T,
	plugin *NotifierPlugin,
	host pluginv1.HostOperationServiceServer,
) pluginv1.OperationServiceClient {
	t.Helper()
	capture := &brokerCapturePlugin{}
	brokerClient, _ := goplugin.TestPluginGRPCConn(
		t,
		false,
		map[string]goplugin.Plugin{"capture": capture},
	)
	t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })
	_, err := brokerClient.Dispense("capture")
	require.NoError(t, err)

	hostStarted := make(chan struct{})
	go capture.clientBroker.AcceptAndServe(sdk.HostEventServiceID, func(_ []grpc.ServerOption) *grpc.Server {
		server := grpc.NewServer()
		pluginv1.RegisterHostOperationServiceServer(server, host)
		close(hostStarted)
		return server
	})
	select {
	case <-hostStarted:
	case <-time.After(time.Second):
		t.Fatal("host operation service did not start")
	}

	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	require.NoError(t, sdk.NewGRPCPluginBridge(plugin).GRPCServer(capture.serverBroker, server))
	listener := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	go func() { _ = server.Serve(listener) }()
	connection, err := grpc.NewClient(
		"passthrough:///notifier",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	_, err = pluginv1.NewPluginServiceClient(connection).Init(context.Background(), &pluginv1.InitRequest{})
	require.NoError(t, err)

	return pluginv1.NewOperationServiceClient(connection)
}

func encodeInput(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}

func executeRequest(
	t *testing.T,
	operation string,
	inputs map[string]any,
	scope string,
) *pluginv1.ExecuteRequest {
	t.Helper()
	encoded := make(map[string][]byte, len(inputs))
	for name, value := range inputs {
		encoded[name] = encodeInput(t, value)
	}
	return &pluginv1.ExecuteRequest{Operation: operation, Inputs: encoded, DelegationScopeId: scope}
}

func successDelegationResponse() *pluginv1.DelegateOperationResponse {
	return &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{Success: true}}
}

func assertWireDelegationError(
	t *testing.T,
	response *pluginv1.ExecuteResponse,
	err error,
	code sdk.DelegationErrorCode,
	message string,
) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, response)
	assert.False(t, response.Success)
	assert.Equal(t, string(code)+": "+message, response.Error)
}

type integrationOperationProvider struct {
	mu               sync.Mutex
	client           pluginv1.OperationServiceClient
	adapterCalls     int
	adapterName      string
	adapterArguments map[string]any
}

func (p *integrationOperationProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	return &pluginmodel.OperationSchema{Name: name}, true
}

func (p *integrationOperationProvider) ListOperations() []*pluginmodel.OperationSchema { return nil }

func (p *integrationOperationProvider) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	if name == notifier.OperationSend {
		scope, ok := pluginmodel.DelegationScopeFromContext(ctx)
		if !ok {
			return nil, errors.New("integration scope unavailable")
		}
		response, err := p.client.Execute(ctx, executeRequestNoTest(name, inputs, string(scope)))
		if err != nil {
			return nil, err
		}
		outputs := map[string]any{"output": response.Output}
		return &pluginmodel.OperationResult{Success: response.Success, Outputs: outputs, Error: response.Error}, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.adapterCalls++
	p.adapterName = name
	p.adapterArguments = inputs
	return &pluginmodel.OperationResult{Success: true, Outputs: map[string]any{"output": "adapter-result"}}, nil
}

func (p *integrationOperationProvider) adapterCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.adapterCalls
}

func (p *integrationOperationProvider) adapterOperation() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.adapterName
}

func (p *integrationOperationProvider) adapterInputs() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.adapterArguments
}

type integrationOperationLookup struct{}

func (integrationOperationLookup) HasOperation(context.Context, pluginmodel.QualifiedOperation) (bool, error) {
	return true, nil
}

type integrationPluginState struct{}

func (integrationPluginState) IsPluginEnabled(string) bool { return true }

func executeRequestNoTest(operation string, inputs map[string]any, scope string) *pluginv1.ExecuteRequest {
	encoded := make(map[string][]byte, len(inputs))
	for name, value := range inputs {
		data, _ := json.Marshal(value)
		encoded[name] = data
	}
	return &pluginv1.ExecuteRequest{Operation: operation, Inputs: encoded, DelegationScopeId: scope}
}
