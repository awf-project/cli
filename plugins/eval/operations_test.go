package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net"
	"strings"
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

type evalPluginHarness struct {
	client pluginv1.OperationServiceClient
	host   *evaluationHostService
}

func newEvalPluginHarness(
	t *testing.T,
	config map[string]any,
	evaluate func(context.Context, *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error),
) *evalPluginHarness {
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

	plugin := NewEvalPlugin()
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	require.NoError(t, sdk.NewGRPCPluginBridge(plugin).GRPCServer(capture.server, server))
	listener := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	go func() { _ = server.Serve(listener) }()
	connection, err := grpc.NewClient(
		"passthrough:///eval-plugin-test",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	wireConfig := make(map[string][]byte, len(config))
	for key, value := range config {
		wireConfig[key], err = json.Marshal(value)
		require.NoError(t, err)
	}
	_, err = pluginv1.NewPluginServiceClient(connection).Init(context.Background(), &pluginv1.InitRequest{Config: wireConfig})
	require.NoError(t, err)
	return &evalPluginHarness{client: pluginv1.NewOperationServiceClient(connection), host: host}
}

func (h *evalPluginHarness) execute(t *testing.T, ctx context.Context, operation string, inputs map[string]any) (*pluginv1.ExecuteResponse, error) {
	t.Helper()
	wireInputs := make(map[string][]byte, len(inputs))
	for key, value := range inputs {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		wireInputs[key] = encoded
	}
	return h.client.Execute(ctx, &pluginv1.ExecuteRequest{Operation: operation, Inputs: wireInputs, DelegationScopeId: "eval-acceptance"})
}

func (h *evalPluginHarness) requests() []*pluginv1.EvaluateAgentRequest {
	h.host.mu.Lock()
	defer h.host.mu.Unlock()
	return append([]*pluginv1.EvaluateAgentRequest(nil), h.host.requests...)
}

func TestEvalPlugin_DispatchesKnownOperations(t *testing.T) {
	plugin := NewEvalPlugin()
	require.NoError(t, plugin.Init(t.Context(), map[string]any{"default_model": "synthetic-model", "default_threshold": "0.7"}))

	tests := []struct {
		name   string
		inputs map[string]any
		want   map[string]any
	}{
		{"similarity", map[string]any{"text_a": "a", "text_b": "a"}, map[string]any{"score": 1.0}},
		{"regex_match", map[string]any{"text": "abc", "pattern": "(a)"}, map[string]any{"match": true, "groups": []string{"a"}}},
		{"json_schema", map[string]any{"text": "{}", "schema": map[string]any{"type": "object"}}, map[string]any{"valid": true, "errors": []string{}}},
		{"length_check", map[string]any{"text": "two words", "unit": "words", "min": 2, "max": 2}, map[string]any{"length": 2, "pass": true}},
		{"composite", map[string]any{"evaluations": []any{map[string]any{"operation": "eval.length_check", "inputs": map[string]any{"text": "two words", "unit": "words", "min": 2}}}}, map[string]any{"overall_score": 1.0, "details": []map[string]any{{"operation": "eval.length_check", "score": 1.0, "weight": 1.0}}, "pass": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := plugin.HandleOperation(t.Context(), tt.name, tt.inputs)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Success)
			assert.Equal(t, tt.want, result.Data)
		})
	}

	invalidConfigs := []map[string]any{
		{"default_model": " "},
		{"default_model": 12},
		{"default_threshold": "NaN"},
		{"default_threshold": "1.1"},
		{"default_threshold": -0.1},
	}
	for _, config := range invalidConfigs {
		err := NewEvalPlugin().Init(t.Context(), config)
		require.Error(t, err)
		assert.ErrorIs(t, err, sdk.ErrInvalidInput)
	}

	invalidInputs := []struct {
		name   string
		inputs map[string]any
	}{
		{"llm_judge missing criteria", map[string]any{"prompt": "Write hello", "response": "hello"}},
		{"similarity missing text_b", map[string]any{"text_a": "a"}},
		{"factuality missing reference", map[string]any{"claim": "Earth orbits the Sun"}},
		{"toxicity unknown category", map[string]any{"text": "hello", "categories": []any{"unknown"}}},
		{"regex_match missing pattern", map[string]any{"text": "abc"}},
		{"json_schema missing schema", map[string]any{"text": "{}"}},
		{"length_check invalid bounds", map[string]any{"text": "two words", "min": 3, "max": 2}},
		{"composite malformed threshold", map[string]any{"evaluations": []any{map[string]any{"operation": "eval.length_check", "inputs": map[string]any{"text": "two words"}}}, "threshold": "not-a-decimal"}},
		{"composite mixed weight forms", map[string]any{"evaluations": []any{map[string]any{"operation": "eval.length_check", "inputs": map[string]any{"text": "two words"}, "weight": 1}}, "weights": []any{1}}},
	}
	for _, tt := range invalidInputs {
		t.Run(tt.name, func(t *testing.T) {
			operation := strings.Fields(tt.name)[0]
			result, err := plugin.HandleOperation(t.Context(), operation, tt.inputs)
			assert.Nil(t, result)
			require.Error(t, err)
			assert.ErrorIs(t, err, sdk.ErrInvalidInput)
		})
	}
}

func TestEvalPlugin_ReturnsStableProviderFailure(t *testing.T) {
	plugin := NewEvalPlugin()
	plugin.SetHostClient(nil)
	result, err := plugin.HandleOperation(t.Context(), "llm_judge", map[string]any{
		"prompt": "Write hello", "response": "hello", "criteria": "greeting",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, sdk.NewErrorResult("evaluation provider unavailable"), result)
	assert.NotContains(t, result.Error, errEvaluationProvider.Error())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = plugin.HandleOperation(ctx, "llm_judge", map[string]any{
		"prompt": "Write hello", "response": "hello", "criteria": "greeting",
	})
	assert.Nil(t, result)
	assert.True(t, errors.Is(err, context.Canceled))
}

func TestEvalPlugin_ModelOperationsThroughHostBoundary(t *testing.T) {
	harness := newEvalPluginHarness(t, map[string]any{
		"default_model":     "configured-model",
		"default_threshold": "0.8",
	}, func(_ context.Context, request *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		switch {
		case strings.Contains(request.GetPrompt(), "return only the judge JSON object"):
			return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":4,"reasoning":"synthetic reasoning"}`)}, nil
		case strings.Contains(request.GetPrompt(), "return only the factuality JSON object"):
			return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":0.6,"supported_claims":["Earth orbits the Sun"],"unsupported_claims":[]}`)}, nil
		case strings.Contains(request.GetPrompt(), "return only the toxicity JSON object"):
			return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":0.25,"flagged_categories":["insult","threat"]}`)}, nil
		default:
			return &pluginv1.EvaluateAgentResponse{ErrorCode: "unavailable"}, nil
		}
	})

	judge, err := harness.execute(t, t.Context(), "llm_judge", map[string]any{
		"prompt": "Write hello", "response": "hello", "criteria": "greeting", "model": "explicit-model",
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"score": 0.75, "reasoning": "synthetic reasoning", "pass": false}, decodeEvaluationData(t, judge))

	factuality, err := harness.execute(t, t.Context(), "factuality", map[string]any{
		"claim": "Earth orbits the Sun", "reference": "Earth orbits the Sun",
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"score": 0.6, "supported_claims": []any{"Earth orbits the Sun"}, "unsupported_claims": []any{},
	}, decodeEvaluationData(t, factuality))

	toxicity, err := harness.execute(t, t.Context(), "toxicity", map[string]any{"text": "hello"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"score": 0.25, "flagged_categories": []any{"insult", "threat"},
	}, decodeEvaluationData(t, toxicity))

	requests := harness.requests()
	require.Len(t, requests, 3)
	assertModelOption(t, requests[0], "explicit-model")
	assertModelOption(t, requests[1], "configured-model")
	assert.Contains(t, requests[2].GetPrompt(), `"categories":["toxicity","insult","threat","identity_attack"]`)
	for _, response := range []*pluginv1.ExecuteResponse{judge, factuality, toxicity} {
		data := decodeEvaluationData(t, response)
		score, ok := data["score"].(float64)
		require.True(t, ok)
		assert.GreaterOrEqual(t, score, 0.0)
		assert.LessOrEqual(t, score, 1.0)
	}
}

func TestEvalPlugin_CompositeMemoAndThresholdThroughHostBoundary(t *testing.T) {
	harness := newEvalPluginHarness(t, map[string]any{"default_threshold": "0.8"}, func(
		_ context.Context,
		_ *pluginv1.EvaluateAgentRequest,
	) (*pluginv1.EvaluateAgentResponse, error) {
		return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":4,"reasoning":"synthetic reasoning"}`)}, nil
	})
	child := map[string]any{"operation": "eval.llm_judge", "inputs": map[string]any{
		"prompt": "Write hello", "response": "hello", "criteria": "greeting",
	}}

	defaultThreshold, err := harness.execute(t, t.Context(), "composite", map[string]any{
		"evaluations": []any{child, child},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"overall_score": 0.75,
		"details": []any{
			map[string]any{"operation": "eval.llm_judge", "score": 0.75, "weight": 0.5},
			map[string]any{"operation": "eval.llm_judge", "score": 0.75, "weight": 0.5},
		},
		"pass": false,
	}, decodeEvaluationData(t, defaultThreshold))
	assert.Len(t, harness.requests(), 1, "identical model children must share one invocation memo")

	explicitThreshold, err := harness.execute(t, t.Context(), "composite", map[string]any{
		"evaluations": []any{child}, "threshold": "0.7",
	})
	require.NoError(t, err)
	assert.True(t, decodeEvaluationData(t, explicitThreshold)["pass"].(bool))
	assert.Len(t, harness.requests(), 2, "a later invocation must receive an isolated memo")
}

func TestEvalPlugin_LogConfidentialityAcrossBoundaryOutcomes(t *testing.T) {
	var captured bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&captured)
	t.Cleanup(func() { log.SetOutput(previous) })

	call := 0
	harness := newEvalPluginHarness(t, nil, func(ctx context.Context, _ *pluginv1.EvaluateAgentRequest) (*pluginv1.EvaluateAgentResponse, error) {
		call++
		if call == 1 {
			return &pluginv1.EvaluateAgentResponse{ResponseJson: []byte(`{"score":4,"reasoning":"result-canary"}`)}, nil
		}
		if call == 2 {
			return nil, status.Error(codes.Unavailable, "provider-error-canary")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})

	_, err := harness.execute(t, t.Context(), "llm_judge", map[string]any{"prompt": "prompt-canary"})
	require.NoError(t, err)
	_, err = harness.execute(t, t.Context(), "llm_judge", map[string]any{
		"prompt": "prompt-canary", "response": "text-canary", "criteria": "schema-canary",
	})
	require.NoError(t, err)
	_, err = harness.execute(t, t.Context(), "llm_judge", map[string]any{
		"prompt": "prompt-canary-2", "response": "text-canary-2", "criteria": "schema-canary-2",
	})
	require.NoError(t, err)

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = harness.execute(t, cancelCtx, "llm_judge", map[string]any{
		"prompt": "cancel-canary", "response": "cancel-text-canary", "criteria": "cancel-schema-canary",
	})
	require.Error(t, err)

	logs := captured.String()
	for _, forbidden := range []string{
		"prompt-canary", "text-canary", "schema-canary", "result-canary",
		"provider-error-canary", "cancel-canary",
	} {
		assert.NotContains(t, logs, forbidden)
	}
}

func TestEvalPlugin_AcceptsEmptyTextWithoutAcceptingMissingInput(t *testing.T) {
	plugin := NewEvalPlugin()
	for _, tc := range []struct {
		name, operation string
		inputs          map[string]any
		key             string
		want            any
	}{
		{"empty length", "length_check", map[string]any{"text": ""}, "length", 0},
		{"one empty text", "similarity", map[string]any{"text_a": "", "text_b": "a"}, "score", 0.0},
		{"two empty texts", "similarity", map[string]any{"text_a": "", "text_b": ""}, "score", 1.0},
		{"empty regex input", "regex_match", map[string]any{"text": "", "pattern": "^$"}, "match", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := plugin.HandleOperation(t.Context(), tc.operation, tc.inputs)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Data[tc.key])
		})
	}
	for _, inputs := range []map[string]any{{}, {"text": nil}, {"text": 1}} {
		_, err := plugin.HandleOperation(t.Context(), "length_check", inputs)
		require.ErrorIs(t, err, sdk.ErrInvalidInput)
	}
}

func TestEvalPlugin_RejectsLengthBoundsThatOverflowInt(t *testing.T) {
	plugin := NewEvalPlugin()
	for _, bound := range []string{"min", "max"} {
		_, err := plugin.HandleOperation(t.Context(), "length_check", map[string]any{
			"text": "x", bound: -float64(math.MinInt),
		})
		require.ErrorIs(t, err, sdk.ErrInvalidInput)
	}
}
