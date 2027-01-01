package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/sql/contract"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

const privateSQL = "private-sql-canary"

func configuredSQL(t *testing.T) *SQLPlugin {
	t.Helper()
	p := NewSQLPlugin()
	require.NoError(t, p.Init(t.Context(), map[string]any{"backend": "postgres", "default_limit": 10}))
	return p
}

func sqlJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestSQLDelegatesOperations(t *testing.T) {
	t.Run("initialization", func(t *testing.T) {
		p := NewSQLPlugin()
		p.SetHostClient(nil)
		p.delegate = func(context.Context, string, map[string]any) (*sdk.OperationResult, error) {
			err := errors.New("request without valid defaults reached host")
			t.Error(err)
			return nil, err
		}
		assert.Error(t, p.Init(t.Context(), nil))
		result, err := p.HandleOperation(t.Context(), "tables", map[string]any{"backend": "mysql"})
		assert.Nil(t, result)
		assert.ErrorContains(t, err, "config")
		require.NoError(t, p.Init(t.Context(), map[string]any{"backend": "postgres", "default_limit": 10}))
		for _, config := range []map[string]any{{"backend": "other"}, {"backend": "mysql", "default_limit": 0}, {"backend": "mysql", "default_limit": 1001}} {
			assert.Error(t, p.Init(t.Context(), config))
		}
		defaults := contract.Defaults{Backend: "postgres", DefaultLimit: 10}
		names := operationNames(defaults)
		require.Len(t, names, 6)
		assert.ElementsMatch(t, names, p.Operations())
		outputTypes := map[string][]string{
			"query": {"array", "array", "integer"}, "execute": {"integer", "string"},
			"transaction": {"array", "boolean"}, "schema": {"array", "array", "array"},
			"tables": {"array"}, "explain": {"string", "number", "integer"},
		}
		for _, name := range append(names, "unknown") {
			want, known := operationSchema(name, defaults)
			for i := range want.Inputs {
				field := &want.Inputs[i]
				switch field.Validation {
				case "backend", "params", "timeout", "statements", "limit":
					field.ConstraintsAvailable = true
					field.Constraints = []sdk.ConstraintMeta{{Name: "sql.validation", Value: field.Validation}}
					field.Validation = ""
				}
			}
			require.Len(t, want.Outputs, len(outputTypes[name]))
			for i := range want.Outputs {
				want.Outputs[i].Type = outputTypes[name][i]
			}
			got, ok := p.GetOperationSchema(name)
			assert.Equal(t, known, ok, name)
			assert.Equal(t, want, got, name)
		}
	})
	query := map[string]any{"columns": []any{"value"}, "rows": []any{map[string]any{"value": "O'Reilly"}}, "count": 1}
	affected := map[string]any{"rows_affected": 1}
	statements := []any{map[string]any{"sql": "UPDATE items SET value=$1", "params": []any{"first"}}, map[string]any{"sql": "SELECT $1 AS value", "params": []any{"O'Reilly"}}}
	cases := []struct {
		name, verb, backend string
		payload, data       map[string]any
	}{
		{"query", "query", "mysql", map[string]any{"sql": " SELECT ? AS value, ? AS other \n", "params": []any{"O'Reilly", false}, "limit": 1}, query},
		{"insert", "execute", "postgres", map[string]any{"sql": "INSERT INTO items VALUES ($1)", "params": []any{"abc"}}, map[string]any{"rows_affected": 1, "last_id": "7"}},
		{"update", "execute", "postgres", statements[0].(map[string]any), affected},
		{"delete", "execute", "postgres", map[string]any{"sql": "DELETE FROM items WHERE id=$1", "params": []any{7}}, affected},
		{"ordered_transaction", "transaction", "postgres", map[string]any{"statements": statements}, map[string]any{"committed": true, "results": []any{affected, query}}},
		{"schema", "schema", "postgres", map[string]any{"table": "items"}, map[string]any{"columns": []any{}, "constraints": []any{}, "indexes": []any{}}},
		{"tables", "tables", "postgres", map[string]any{"pattern": "item%"}, map[string]any{"tables": []any{}}},
		{"explain", "explain", "postgres", map[string]any{"sql": "SELECT $1", "params": []any{1}, "analyze": true}, map[string]any{"plan": "scan"}},
		{"filters_adapter_output", "query", "postgres", map[string]any{"sql": "SELECT 1", "limit": 10}, query},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := configuredSQL(t)
			inputs := maps.Clone(tc.payload)
			if tc.backend != "postgres" {
				inputs["backend"] = tc.backend
			}
			if tc.name == "filters_adapter_output" {
				delete(inputs, "limit")
			}
			before := sqlJSON(t, inputs)
			wantPayload := sqlJSON(t, tc.payload)
			calls := 0
			p.delegate = func(_ context.Context, name string, in map[string]any) (*sdk.OperationResult, error) {
				calls++
				assert.Equal(t, "sql-"+tc.backend+"."+tc.verb, name)
				assert.JSONEq(t, wantPayload, sqlJSON(t, in))
				assert.NotContains(t, in, "backend")
				data := maps.Clone(tc.data)
				data["private"] = privateSQL
				data["output"] = privateSQL
				return sdk.NewSuccessResult(privateSQL, data), nil
			}
			got, err := p.HandleOperation(t.Context(), tc.verb, inputs)
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.Equal(t, before, sqlJSON(t, inputs))
			require.NotNil(t, got)
			assert.True(t, got.Success)
			assert.Equal(t, "SQL operation succeeded", got.Output)
			assert.JSONEq(t, sqlJSON(t, tc.data), sqlJSON(t, got.Data))
		})
	}
	t.Run("invalid_input", func(t *testing.T) {
		p := configuredSQL(t)
		p.delegate = func(context.Context, string, map[string]any) (*sdk.OperationResult, error) {
			err := errors.New("invalid input reached host")
			t.Error(err)
			return nil, err
		}
		got, err := p.HandleOperation(t.Context(), "query", map[string]any{"sql": privateSQL, "limit": 0})
		assert.Nil(t, got)
		require.ErrorContains(t, err, "invalid")
		assert.NotContains(t, err.Error(), privateSQL)
	})
}

func TestSQLPreservesExecutionBudget(t *testing.T) {
	for _, name := range []string{"omitted", "explicit_zero"} {
		t.Run(name, func(t *testing.T) {
			inputs := map[string]any{"sql": "UPDATE items SET value=1"}
			if name == "explicit_zero" {
				inputs["timeout"] = 0
			}
			p := configuredSQL(t)
			p.delegate = func(ctx context.Context, _ string, in map[string]any) (*sdk.OperationResult, error) {
				_, bounded := ctx.Deadline()
				assert.False(t, bounded)
				assert.JSONEq(t, sqlJSON(t, inputs), sqlJSON(t, in))
				return nil, context.Canceled
			}
			_, directErr := p.HandleOperation(t.Context(), "execute", inputs)
			assert.ErrorIs(t, directErr, context.Canceled)
			host := &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{Success: true, Data: map[string][]byte{"rows_affected": []byte("1")}}}}
			client := newBrokerBackedOperationClient(t, NewSQLPlugin(), host)
			req := executeRequest(t, "execute", inputs, "issued-"+name)
			resp, err := client.Execute(t.Context(), req)
			require.NoError(t, err)
			require.True(t, resp.Success, resp.Error)
			require.Equal(t, 1, host.callCount())
			out := host.request()
			assert.Equal(t, req.DelegationScopeId, out.DelegationScopeId)
			assert.Equal(t, "sql-postgres.execute", out.QualifiedOperation)
			assert.Equal(t, req.Inputs, out.Inputs)
			if name == "explicit_zero" {
				assert.Equal(t, "0", string(out.Inputs["timeout"]))
			} else {
				assert.NotContains(t, out.Inputs, "timeout")
			}
		})
	}
	for _, name := range []string{"positive_timeout", "shorter_parent", "parent_cancellation", "deadline_identity"} {
		t.Run(name, func(t *testing.T) {
			p := configuredSQL(t)
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			if name == "shorter_parent" {
				var stop context.CancelFunc
				parent, stop = context.WithTimeout(parent, time.Second)
				defer stop()
			}
			calls := 0
			start := time.Now()
			p.delegate = func(ctx context.Context, _ string, in map[string]any) (*sdk.OperationResult, error) {
				calls++
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				assert.Equal(t, "5", sqlJSON(t, in["timeout"]))
				assert.Len(t, in["statements"], 2)
				switch name {
				case "shorter_parent":
					want, _ := parent.Deadline()
					assert.Equal(t, want, deadline)
				case "parent_cancellation":
					cancel()
					require.Eventually(t, func() bool { return ctx.Err() != nil }, time.Second, time.Millisecond)
					return nil, ctx.Err()
				case "deadline_identity":
					return nil, context.DeadlineExceeded
				default:
					assert.False(t, deadline.Before(start.Add(5*time.Second)))
					assert.False(t, deadline.After(time.Now().Add(5*time.Second)))
				}
				return sdk.NewSuccessResult("", map[string]any{"committed": true, "results": []any{map[string]any{"rows_affected": 1}, map[string]any{"rows_affected": 2}}}), nil
			}
			got, err := p.HandleOperation(parent, "transaction", map[string]any{"timeout": 5, "statements": []any{map[string]any{"sql": "DELETE FROM a"}, map[string]any{"sql": "DELETE FROM b"}}})
			assert.Equal(t, 1, calls)
			switch name {
			case "parent_cancellation":
				checkSQLFailure(t, got, err, sdk.DelegationErrorCodeCanceled, context.Canceled)
			case "deadline_identity":
				checkSQLFailure(t, got, err, sdk.DelegationErrorCodeDeadlineExceeded, context.DeadlineExceeded)
			default:
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.True(t, got.Success)
			}
		})
	}
}

func checkSQLFailure(t *testing.T, got *sdk.OperationResult, err error, code sdk.DelegationErrorCode, cause error) {
	t.Helper()
	assert.Nil(t, got)
	var typed *sdk.DelegationError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, code, typed.Code)
	assert.NotEmpty(t, typed.Message)
	assert.NotContains(t, err.Error(), privateSQL)
	assert.NotContains(t, typed.Message, privateSQL)
	if cause != nil {
		assert.ErrorIs(t, err, cause)
	}
}

func TestSQLReportsSafeFailures(t *testing.T) {
	inputs := map[string]any{"sql": privateSQL}
	invoke := func(t *testing.T, reply *sdk.OperationResult, failure error) (*sdk.OperationResult, error) {
		t.Helper()
		p := configuredSQL(t)
		calls := 0
		p.delegate = func(context.Context, string, map[string]any) (*sdk.OperationResult, error) {
			calls++
			return reply, failure
		}
		got, err := p.HandleOperation(t.Context(), "query", inputs)
		assert.Equal(t, 1, calls)
		return got, err
	}
	t.Run("nil_host", func(t *testing.T) {
		p := configuredSQL(t)
		p.SetHostClient(nil)
		got, err := p.HandleOperation(t.Context(), "query", inputs)
		checkSQLFailure(t, got, err, sdk.DelegationErrorCodeTargetUnavailable, nil)
	})
	t.Run("routing_errors", func(t *testing.T) {
		for _, tc := range []struct {
			code  sdk.DelegationErrorCode
			hint  string
			cause error
		}{
			{sdk.DelegationErrorCodeTargetMissing, "install", nil},
			{sdk.DelegationErrorCodeDisabled, "enable", nil},
			{sdk.DelegationErrorCodeTargetUnavailable, "", nil},
			{sdk.DelegationErrorCodeDenied, "", nil},
			{sdk.DelegationErrorCodeScopeInvalid, "", nil},
			{sdk.DelegationErrorCodeCycle, "", nil},
			{sdk.DelegationErrorCodeInvalidRequest, "", nil},
			{sdk.DelegationErrorCodeOperationUnknown, "", nil},
			{sdk.DelegationErrorCodeCanceled, "", context.Canceled},
			{sdk.DelegationErrorCodeDeadlineExceeded, "", context.DeadlineExceeded},
		} {
			t.Run(string(tc.code), func(t *testing.T) {
				host := &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{ErrorCode: string(tc.code), ErrorMessage: privateSQL}}
				checkSQLWireFailure(t, host, tc.code)
				original := &sdk.DelegationError{Code: tc.code, Message: privateSQL}
				got, err := invoke(t, nil, original)
				checkSQLFailure(t, got, err, tc.code, tc.cause)
				assert.Equal(t, privateSQL, original.Message)
				if tc.hint != "" {
					assert.Contains(t, strings.ToLower(err.Error()), tc.hint)
				}
			})
		}
	})
	for _, name := range []string{"lookup_failure", "transport_failure"} {
		t.Run(name, func(t *testing.T) {
			cause := errors.New(name + privateSQL)
			got, err := invoke(t, nil, cause)
			if name == "transport_failure" {
				checkSQLWireFailure(t, &recordingHostOperationService{delegate: func(context.Context, *pluginv1.DelegateOperationRequest) (*pluginv1.DelegateOperationResponse, error) {
					return nil, cause
				}}, sdk.DelegationErrorCodeTargetUnavailable)
				checkSQLWireFailure(t, &recordingHostOperationService{response: &pluginv1.DelegateOperationResponse{Result: &pluginv1.ExecuteResponse{Success: true, Data: map[string][]byte{"rows": []byte(privateSQL)}}}}, sdk.DelegationErrorCodeTargetUnavailable)
			}
			checkSQLFailure(t, got, err, sdk.DelegationErrorCodeTargetUnavailable, cause)
		})
	}
	for _, tc := range []struct {
		name  string
		reply *sdk.OperationResult
	}{
		{"nil_reply", nil},
		{"malformed_success", sdk.NewSuccessResult(privateSQL, map[string]any{"columns": []any{}, "rows": []any{}, "count": 1})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := invoke(t, tc.reply, nil)
			assert.Nil(t, got)
			assert.ErrorIs(t, err, ErrInvalidAdapterReply)
			assert.EqualError(t, err, "Invalid SQL adapter response")
		})
	}
	t.Run("business_failure", func(t *testing.T) {
		got, err := invoke(t, &sdk.OperationResult{Error: privateSQL, Output: privateSQL, Data: inputs}, nil)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.False(t, got.Success)
		assert.Empty(t, got.Output)
		assert.Empty(t, got.Data)
		assert.NotEmpty(t, got.Error)
		assert.NotContains(t, got.Error, privateSQL)
	})
	t.Run("no_transaction_replay", func(t *testing.T) {
		p := configuredSQL(t)
		calls := 0
		cause := errors.New("lost acknowledgement " + privateSQL)
		p.delegate = func(context.Context, string, map[string]any) (*sdk.OperationResult, error) {
			calls++
			return sdk.NewSuccessResult(privateSQL, nil), cause
		}
		got, err := p.HandleOperation(t.Context(), "transaction", map[string]any{"statements": []any{inputs}})
		assert.Equal(t, 1, calls)
		checkSQLFailure(t, got, err, sdk.DelegationErrorCodeTargetUnavailable, cause)
		assert.NotRegexp(t, "(?i)roll(ed)? *back", err.Error())
	})
}

func checkSQLWireFailure(t *testing.T, host *recordingHostOperationService, code sdk.DelegationErrorCode) {
	t.Helper()
	client := newBrokerBackedOperationClient(t, NewSQLPlugin(), host)
	resp, err := client.Execute(t.Context(), executeRequest(t, "query", map[string]any{"sql": privateSQL}, "issued-scope"))
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.Contains(t, resp.Error, string(code))
	assert.NotContains(t, resp.Error, privateSQL)
	assert.Empty(t, resp.Output)
	assert.Empty(t, resp.Data)
	assert.Equal(t, 1, host.callCount())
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

func (s *recordingHostOperationService) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func newBrokerBackedOperationClient(
	t *testing.T,
	plugin *SQLPlugin,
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
		"passthrough:///sql",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	_, err = pluginv1.NewPluginServiceClient(connection).Init(context.Background(), &pluginv1.InitRequest{Config: map[string][]byte{"backend": []byte(`"postgres"`)}})
	require.NoError(t, err)

	return pluginv1.NewOperationServiceClient(connection)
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
		encoded[name] = []byte(sqlJSON(t, value))
	}
	return &pluginv1.ExecuteRequest{Operation: operation, Inputs: encoded, DelegationScopeId: scope}
}
