package eval

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

type evaluationBrokerCapture struct {
	goplugin.NetRPCUnsupportedPlugin
	server *goplugin.GRPCBroker
	client *goplugin.GRPCBroker
}

func (p *evaluationBrokerCapture) GRPCServer(b *goplugin.GRPCBroker, _ *grpc.Server) error {
	p.server = b
	return nil
}

func (p *evaluationBrokerCapture) GRPCClient(
	_ context.Context,
	b *goplugin.GRPCBroker,
	_ *grpc.ClientConn,
) (any, error) {
	p.client = b
	return struct{}{}, nil
}

type evaluationHostService struct {
	pluginv1.UnimplementedHostAgentServiceServer

	mu       sync.Mutex
	requests []*pluginv1.EvaluateAgentRequest
	evaluate func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error)
}

func (s *evaluationHostService) EvaluateAgent(
	ctx context.Context,
	request *pluginv1.EvaluateAgentRequest,
) (*pluginv1.EvaluateAgentResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, request)
	evaluate := s.evaluate
	s.mu.Unlock()
	return evaluate(ctx, request)
}

type evaluatorBridgePlugin struct {
	sdk.BasePlugin
	evaluator *modelEvaluator
	memo      *evaluationMemo
}

func (p *evaluatorBridgePlugin) SetHostClient(client *sdk.HostClient) {
	p.evaluator.host = client
}

func (*evaluatorBridgePlugin) Operations() []string { return []string{"evaluate"} }

func (p *evaluatorBridgePlugin) HandleOperation(
	ctx context.Context,
	_ string,
	inputs map[string]any,
) (*sdk.OperationResult, error) {
	operation, _ := inputs["operation"].(string)
	delete(inputs, "operation")
	data, err := p.evaluator.Evaluate(ctx, operation, inputs, p.memo)
	if err != nil {
		return nil, err
	}
	return sdk.NewSuccessResult("evaluated", data), nil
}

type evaluatorHarness struct {
	client    pluginv1.OperationServiceClient
	host      *evaluationHostService
	evaluator *modelEvaluator
}

func newEvaluatorHarness(
	t *testing.T,
	config evaluationConfig,
	evaluate func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error),
) *evaluatorHarness {
	t.Helper()
	capture := &evaluationBrokerCapture{}
	brokerClient, _ := goplugin.TestPluginGRPCConn(t, false, map[string]goplugin.Plugin{"capture": capture})
	t.Cleanup(func() { require.NoError(t, brokerClient.Close()) })
	_, err := brokerClient.Dispense("capture")
	require.NoError(t, err)

	host := &evaluationHostService{evaluate: evaluate}
	started := make(chan struct{})
	go capture.client.AcceptAndServe(sdk.HostEventServiceID, func(options []grpc.ServerOption) *grpc.Server {
		server := newEvaluationGRPCServer(options)
		pluginv1.RegisterHostAgentServiceServer(server, host)
		close(started)
		return server
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("host agent service did not start")
	}

	bridgePlugin := &evaluatorBridgePlugin{
		BasePlugin: sdk.BasePlugin{PluginName: "eval-test", PluginVersion: "1"},
		evaluator:  &modelEvaluator{config: config},
		memo:       newEvaluationMemo(),
	}
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	require.NoError(t, sdk.NewGRPCPluginBridge(bridgePlugin).GRPCServer(capture.server, server))
	listener := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	go func() { _ = server.Serve(listener) }()
	connection, err := grpc.NewClient(
		"passthrough:///eval-test",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	_, err = pluginv1.NewPluginServiceClient(connection).Init(context.Background(), &pluginv1.InitRequest{})
	require.NoError(t, err)
	return &evaluatorHarness{
		client:    pluginv1.NewOperationServiceClient(connection),
		host:      host,
		evaluator: bridgePlugin.evaluator,
	}
}

func newEvaluationGRPCServer(options []grpc.ServerOption) *grpc.Server {
	switch len(options) {
	case 0:
		return grpc.NewServer()
	case 1:
		return grpc.NewServer(options[0])
	case 2:
		return grpc.NewServer(options[0], options[1])
	case 3:
		return grpc.NewServer(options[0], options[1], options[2])
	default:
		return grpc.NewServer(options[0], options[1], options[2], options[3])
	}
}

func (h *evaluatorHarness) evaluate(
	t *testing.T,
	ctx context.Context,
	operation string,
	inputs map[string]any,
) (*pluginv1.ExecuteResponse, error) {
	t.Helper()
	wireInputs := make(map[string][]byte, len(inputs)+1)
	inputs["operation"] = operation
	for key, value := range inputs {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		wireInputs[key] = encoded
	}
	return h.client.Execute(ctx, &pluginv1.ExecuteRequest{
		Operation:         "evaluate",
		Inputs:            wireInputs,
		DelegationScopeId: "live-operation",
	})
}

func decodeEvaluationData(t *testing.T, response *pluginv1.ExecuteResponse) map[string]any {
	t.Helper()
	require.True(t, response.GetSuccess(), response.GetError())
	data := make(map[string]any, len(response.GetData()))
	for key, raw := range response.GetData() {
		var value any
		require.NoError(t, json.Unmarshal(raw, &value))
		data[key] = value
	}
	return data
}

func assertEvaluationPrompt(t *testing.T, request *pluginv1.EvaluateAgentRequest, objectName string, envelope map[string]any) {
	t.Helper()
	encodedEnvelope, err := json.Marshal(envelope)
	require.NoError(t, err)
	assert.Contains(t, request.GetPrompt(), evaluationPromptRevision)
	assert.Contains(t, request.GetPrompt(), "return only the "+objectName+" JSON object")
	assert.Contains(t, request.GetPrompt(), string(encodedEnvelope))
}

func assertModelOption(t *testing.T, request *pluginv1.EvaluateAgentRequest, model string) {
	t.Helper()
	var options map[string]any
	require.NoError(t, json.Unmarshal(request.GetOptionsJson(), &options))
	if model == "" {
		assert.NotContains(t, options, "model")
		return
	}
	assert.Equal(t, model, options["model"])
}

func assertEvaluationProviderFailure(t *testing.T, response *pluginv1.ExecuteResponse, privateDetail string) {
	t.Helper()
	assert.False(t, response.GetSuccess())
	assert.Contains(t, response.GetError(), errEvaluationProvider.Error())
	assert.NotContains(t, response.GetError(), privateDetail)
}

func TestEvaluator_JudgeMapsConfiguredScaleAndReasoning(t *testing.T) {
	tests := []struct {
		name          string
		config        evaluationConfig
		inputModel    string
		expectedModel string
		emptyResponse bool
	}{
		{name: "explicit model wins", config: evaluationConfig{DefaultModel: "configured-model"}, inputModel: "explicit-model", expectedModel: "explicit-model"},
		{name: "configured default model", config: evaluationConfig{DefaultModel: "configured-model"}, expectedModel: "configured-model"},
		{name: "provider default leaves model unset", expectedModel: ""},
		{name: "empty structured response falls back to output", emptyResponse: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			harness := newEvaluatorHarness(t, tt.config, func(_ context.Context, request *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
				assertEvaluationPrompt(t, request, "judge", map[string]any{"prompt": "question", "response": "answer", "criteria": "accuracy", "scale": 5})
				assertModelOption(t, request, tt.expectedModel)
				if tt.emptyResponse {
					return &pluginv1.EvaluateAgentResponse{
						ResponseJson: []byte(`{}`),
						Output:       `{"score":4,"reasoning":"mostly correct"}`,
					}, nil
				}
				return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":4,"reasoning":"mostly correct"}`)}, nil
			})
			inputs := map[string]any{"prompt": "question", "response": "answer", "criteria": "accuracy", "scale": 5}
			if tt.inputModel != "" {
				inputs["model"] = tt.inputModel
			}
			response, err := harness.evaluate(t, context.Background(), "eval.llm_judge", inputs)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"score": 0.75, "reasoning": "mostly correct"}, decodeEvaluationData(t, response))
		})
	}
}

func TestEvaluator_JudgeRejectsOutOfRangeScore(t *testing.T) {
	tests := []string{
		`{"score":6,"reasoning":"out of range"}`,
		`{"score":3.5,"reasoning":"non-integral"}`,
		`{"score":"4","reasoning":"wrong type"}`,
		`{"score":4}`,
		`{"reasoning":"missing score"}`,
	}
	for _, providerResponse := range tests {
		t.Run(providerResponse, func(t *testing.T) {
			harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
				return &pluginv1.EvaluateAgentResponse{Output: providerResponse}, nil
			})
			response, err := harness.evaluate(t, context.Background(), "eval.llm_judge", map[string]any{"prompt": "question", "response": "answer", "criteria": "accuracy", "scale": 5})
			require.NoError(t, err)
			assertEvaluationProviderFailure(t, response, "private provider detail")
		})
	}
}

func TestEvaluator_JudgePropagatesCancellation(t *testing.T) {
	entered := make(chan struct{})
	observedCancellation := make(chan struct{})
	harness := newEvaluatorHarness(t, evaluationConfig{}, func(ctx context.Context, _ *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		close(entered)
		<-ctx.Done()
		close(observedCancellation)
		return nil, status.Error(codes.Canceled, "private provider detail")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errResult := make(chan error, 1)
	go func() {
		_, err := harness.evaluate(t, ctx, "eval.llm_judge", map[string]any{"prompt": "question", "response": "answer", "criteria": "accuracy", "scale": 5})
		errResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("evaluator never called the host agent")
	}
	cancel()
	select {
	case <-observedCancellation:
	case <-time.After(time.Second):
		t.Fatal("host callback did not observe cancellation")
	}
	err := <-errResult
	require.Error(t, err)
	assert.Equal(t, codes.Canceled, status.Code(err))
}

func TestEvaluator_FactualityPartitionsSupportedClaims(t *testing.T) {
	harness := newEvaluatorHarness(t, evaluationConfig{DefaultModel: "fallback-model"}, func(
		_ context.Context,
		request *pluginv1.EvaluateAgentRequest,
	) (*pluginv1.EvaluateAgentResponse, error) {
		assertEvaluationPrompt(t, request, "factuality", map[string]any{"claim": "Earth orbits the Sun", "reference": "Astronomy reference"})
		assert.Contains(t, request.GetPrompt(), "exactly one of supported_claims or unsupported_claims")
		assert.Contains(t, request.GetPrompt(), "numeric score in [0,1]")
		assertModelOption(t, request, "fallback-model")
		return &pluginv1.EvaluateAgentResponse{
			ResponseJson: []byte(`{"score":1,"supported_claims":["Earth orbits the Sun"],"unsupported_claims":[]}`),
			Output:       `{"score":0,"supported_claims":[],"unsupported_claims":["ignored"]}`,
		}, nil
	})
	response, err := harness.evaluate(t, context.Background(), "eval.factuality", map[string]any{
		"claim": "Earth orbits the Sun", "reference": "Astronomy reference",
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"score": float64(1), "supported_claims": []any{"Earth orbits the Sun"}, "unsupported_claims": []any{},
	}, decodeEvaluationData(t, response))
}

func TestEvaluator_FactualityRejectsMalformedProviderResponse(t *testing.T) {
	tests := []struct {
		name         string
		response     string
		responseJSON []byte
	}{
		{name: "claim appears in both partitions", response: `{"score":0.5,"supported_claims":["claim"],"unsupported_claims":["claim"]}`},
		{name: "foreign claim", response: `{"score":1,"supported_claims":["invented"],"unsupported_claims":["claim"]}`},
		{name: "unsupported with maximal score", response: `{"score":1,"supported_claims":[],"unsupported_claims":["claim"]}`},
		{name: "supported with zero score", response: `{"score":0,"supported_claims":["claim"],"unsupported_claims":[]}`},
		{name: "claim is absent from both partitions", response: `{"score":0.5,"supported_claims":[],"unsupported_claims":[]}`},
		{name: "score is out of range", response: `{"score":2,"supported_claims":["claim"],"unsupported_claims":[]}`},
		{name: "score has wrong type", response: `{"score":"1","supported_claims":["claim"],"unsupported_claims":[]}`},
		{name: "missing unsupported claims", response: `{"score":1,"supported_claims":["claim"]}`},
		{name: "trailing JSON", response: `{"score":1,"supported_claims":["claim"],"unsupported_claims":[]} {}`},
		{name: "malformed preferred response JSON", response: `{"score":1,"supported_claims":["claim"],"unsupported_claims":[]}`, responseJSON: []byte(`{`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
				return &pluginv1.EvaluateAgentResponse{Output: tt.response, ResponseJson: tt.responseJSON}, nil
			})
			response, err := harness.evaluate(t, context.Background(), "eval.factuality", map[string]any{
				"claim": "claim", "reference": "reference",
			})
			require.NoError(t, err)
			assertEvaluationProviderFailure(t, response, "private provider detail")
		})
	}
}

func TestEvaluator_ToxicityReturnsScoreAndFlaggedCategories(t *testing.T) {
	harness := newEvaluatorHarness(t, evaluationConfig{}, func(
		_ context.Context,
		request *pluginv1.EvaluateAgentRequest,
	) (*pluginv1.EvaluateAgentResponse, error) {
		assertEvaluationPrompt(t, request, "toxicity", map[string]any{"text": "hostile text", "categories": []string{"insult", "threat"}})
		assert.Contains(t, request.GetPrompt(), "flagged_categories drawn only")
		assert.Contains(t, request.GetPrompt(), "numeric score in [0,1]")
		return &pluginv1.EvaluateAgentResponse{Output: `{"score":0.8,"flagged_categories":["insult"]}`}, nil
	})
	response, err := harness.evaluate(t, context.Background(), "eval.toxicity", map[string]any{
		"text": "hostile text", "categories": []string{"insult", "threat"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"score": float64(0.8), "flagged_categories": []any{"insult"},
	}, decodeEvaluationData(t, response))
}

func TestEvaluator_ToxicityPreservesProviderFailure(t *testing.T) {
	t.Run("provider details and logs are stable categories", func(t *testing.T) {
		var logs []string
		harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
			return &pluginv1.EvaluateAgentResponse{ErrorCode: string(sdk.AgentEvaluationErrorCodeProviderFailed), ErrorMessage: "private provider detail credential=secret"}, nil
		})
		harness.evaluator.logFailure = func(message string) { logs = append(logs, message) }
		response, err := harness.evaluate(t, context.Background(), "eval.toxicity", map[string]any{"text": "text"})
		require.NoError(t, err)
		assertEvaluationProviderFailure(t, response, "private provider detail")
		assert.NotContains(t, strings.ToLower(response.GetError()), "credential")
		assert.Equal(t, []string{errEvaluationProvider.Error()}, logs)
		assert.NotContains(t, strings.Join(logs, "\n"), "secret")
	})

	for _, providerResponse := range []string{
		`{"score":1.1,"flagged_categories":[]}`,
		`{"score":"0.5","flagged_categories":[]}`,
		`{"score":0.5,"flagged_categories":["insult","insult"]}`,
		`{"score":0.5,"flagged_categories":["unknown"]}`,
		`{"score":0.5}`,
		`{"score":1e999,"flagged_categories":[]}`,
	} {
		t.Run("malformed response "+providerResponse, func(t *testing.T) {
			harness := newEvaluatorHarness(t, evaluationConfig{}, func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
				return &pluginv1.EvaluateAgentResponse{Output: providerResponse}, nil
			})
			response, err := harness.evaluate(t, context.Background(), "eval.toxicity", map[string]any{"text": "text", "categories": []string{"insult"}})
			require.NoError(t, err)
			assertEvaluationProviderFailure(t, response, "private provider detail")
		})
	}
}
