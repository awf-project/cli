package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

// HostEventServiceID is the well-known broker service ID shared between host and plugin.
const HostEventServiceID = uint32(1)

// EventEmitter is implemented by types that can emit events to the host.
type EventEmitter interface {
	Emit(ctx context.Context, eventType string, payload []byte, metadata map[string]string) error
}

// BrokerAwarePlugin is an optional interface for plugins that use host services.
// Plugins implementing this interface receive a HostClient before their Init callback.
type BrokerAwarePlugin interface {
	SetHostClient(client *HostClient)
}

// HostClient wraps the shared gRPC connection to the host services available to plugins.
type HostClient struct {
	client          pluginv1.HostEventServiceClient
	operationClient pluginv1.HostOperationServiceClient
	agentClient     pluginv1.HostAgentServiceClient
	pluginName      string
}

type AgentEvaluationRequest struct {
	Prompt  string
	Options map[string]any
}

type AgentEvaluationResult struct {
	Output          string
	Response        map[string]any
	Provider        string
	Model           string
	Tokens          int
	TokensEstimated bool
}

type AgentEvaluationErrorCode string

const (
	AgentEvaluationErrorCodeScopeInvalid     AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_SCOPE_INVALID"
	AgentEvaluationErrorCodeInvalidRequest   AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_INVALID_REQUEST"
	AgentEvaluationErrorCodeProviderNotFound AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_PROVIDER_NOT_FOUND"
	AgentEvaluationErrorCodeProviderFailed   AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_PROVIDER_FAILED"
	AgentEvaluationErrorCodeCanceled         AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_CANCELED"
	AgentEvaluationErrorCodeDeadlineExceeded AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_DEADLINE_EXCEEDED"
	AgentEvaluationErrorCodeUnavailable      AgentEvaluationErrorCode = "EXECUTION.PLUGIN.AGENT_EVALUATION_UNAVAILABLE"
)

type AgentEvaluationError struct {
	Code    AgentEvaluationErrorCode
	Message string
	cause   error
}

func (e *AgentEvaluationError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.Code) + ": " + e.Message
}

func (e *AgentEvaluationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// DelegationErrorCode identifies a safe, stable operation-delegation failure category.
type DelegationErrorCode string

const (
	DelegationErrorCodeInvalidRequest    DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_INVALID_REQUEST"
	DelegationErrorCodeScopeInvalid      DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_SCOPE_INVALID"
	DelegationErrorCodeTargetMissing     DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_TARGET_MISSING"
	DelegationErrorCodeDisabled          DelegationErrorCode = "EXECUTION.PLUGIN.DISABLED"
	DelegationErrorCodeOperationUnknown  DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_OPERATION_UNKNOWN"
	DelegationErrorCodeDenied            DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_DENIED"
	DelegationErrorCodeCycle             DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_CYCLE"
	DelegationErrorCodeCanceled          DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_CANCELED"
	DelegationErrorCodeDeadlineExceeded  DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_DEADLINE_EXCEEDED"
	DelegationErrorCodeTargetUnavailable DelegationErrorCode = "EXECUTION.PLUGIN.DELEGATION_TARGET_UNAVAILABLE"
)

// DelegationError reports a host-routing failure without exposing private transport details.
type DelegationError struct {
	Code    DelegationErrorCode
	Message string
	cause   error
}

func (e *DelegationError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.Code) + ": " + e.Message
}

func (e *DelegationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NewHostClient dials the host services via the broker and returns a HostClient.
// Returns nil when broker is nil (backward compatibility).
func NewHostClient(broker *goplugin.GRPCBroker, pluginName string) *HostClient {
	if broker == nil {
		return nil
	}
	conn, err := broker.Dial(HostEventServiceID)
	if err != nil {
		return nil
	}
	return &HostClient{
		client:          pluginv1.NewHostEventServiceClient(conn),
		operationClient: pluginv1.NewHostOperationServiceClient(conn),
		agentClient:     pluginv1.NewHostAgentServiceClient(conn),
		pluginName:      pluginName,
	}
}

func (h *HostClient) EvaluateAgent(ctx context.Context, req AgentEvaluationRequest) (*AgentEvaluationResult, error) {
	scope, ok := delegationScopeFromContext(ctx)
	if !ok || scope == "" {
		return nil, newAgentEvaluationError(AgentEvaluationErrorCodeScopeInvalid, nil)
	}
	if h == nil || h.agentClient == nil {
		return nil, newAgentEvaluationError(AgentEvaluationErrorCodeUnavailable, nil)
	}

	optionsJSON, err := json.Marshal(req.Options)
	if err != nil {
		return nil, newAgentEvaluationError(AgentEvaluationErrorCodeInvalidRequest, nil)
	}

	response, err := h.agentClient.EvaluateAgent(ctx, &pluginv1.EvaluateAgentRequest{
		Prompt:            req.Prompt,
		OptionsJson:       optionsJSON,
		DelegationScopeId: scope,
	})
	if err != nil {
		return nil, mapAgentEvaluationTransportError(err)
	}
	if response == nil {
		return nil, newAgentEvaluationError(AgentEvaluationErrorCodeUnavailable, nil)
	}
	if response.GetErrorCode() != "" {
		return nil, mapAgentEvaluationHostError(response.GetErrorCode())
	}

	var decodedResponse map[string]any
	if encoded := response.GetResponseJson(); len(encoded) != 0 {
		if err := json.Unmarshal(encoded, &decodedResponse); err != nil {
			return nil, newAgentEvaluationError(AgentEvaluationErrorCodeUnavailable, nil)
		}
	}

	return &AgentEvaluationResult{
		Output:          response.GetOutput(),
		Response:        decodedResponse,
		Provider:        response.GetProvider(),
		Model:           response.GetModel(),
		Tokens:          int(response.GetTokens()), //nolint:gosec // Protocol token counts are bounded by practical agent responses.
		TokensEstimated: response.GetTokensEstimated(),
	}, nil
}

func mapAgentEvaluationTransportError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), status.Code(err) == codes.Canceled:
		return newAgentEvaluationError(AgentEvaluationErrorCodeCanceled, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return newAgentEvaluationError(AgentEvaluationErrorCodeDeadlineExceeded, context.DeadlineExceeded)
	default:
		return newAgentEvaluationError(AgentEvaluationErrorCodeUnavailable, err)
	}
}

func mapAgentEvaluationHostError(wireCode string) error {
	code := AgentEvaluationErrorCode(wireCode)
	if !isKnownAgentEvaluationErrorCode(code) {
		code = AgentEvaluationErrorCodeUnavailable
	}

	var cause error
	if code == AgentEvaluationErrorCodeCanceled {
		cause = context.Canceled
	}
	if code == AgentEvaluationErrorCodeDeadlineExceeded {
		cause = context.DeadlineExceeded
	}
	return newAgentEvaluationError(code, cause)
}

func isKnownAgentEvaluationErrorCode(code AgentEvaluationErrorCode) bool {
	switch code {
	case AgentEvaluationErrorCodeScopeInvalid,
		AgentEvaluationErrorCodeInvalidRequest,
		AgentEvaluationErrorCodeProviderNotFound,
		AgentEvaluationErrorCodeProviderFailed,
		AgentEvaluationErrorCodeCanceled,
		AgentEvaluationErrorCodeDeadlineExceeded,
		AgentEvaluationErrorCodeUnavailable:
		return true
	default:
		return false
	}
}

func newAgentEvaluationError(code AgentEvaluationErrorCode, cause error) error {
	messages := map[AgentEvaluationErrorCode]string{
		AgentEvaluationErrorCodeScopeInvalid:     "agent evaluation scope is unavailable",
		AgentEvaluationErrorCodeInvalidRequest:   "agent evaluation request is invalid",
		AgentEvaluationErrorCodeProviderNotFound: "agent evaluation provider was not found",
		AgentEvaluationErrorCodeProviderFailed:   "agent evaluation provider failed",
		AgentEvaluationErrorCodeCanceled:         "agent evaluation was canceled",
		AgentEvaluationErrorCodeDeadlineExceeded: "agent evaluation deadline was exceeded",
		AgentEvaluationErrorCodeUnavailable:      "agent evaluation is unavailable",
	}
	message, ok := messages[code]
	if !ok {
		code = AgentEvaluationErrorCodeUnavailable
		message = messages[code]
	}
	return &AgentEvaluationError{Code: code, Message: message, cause: cause}
}

// DelegateOperation asks the host to route an operation under the caller-owned delegation scope.
func (h *HostClient) DelegateOperation(ctx context.Context, qualifiedOperation string, inputs map[string]any) (*OperationResult, error) {
	scope, ok := delegationScopeFromContext(ctx)
	if !ok || scope == "" {
		return nil, newDelegationError(
			DelegationErrorCodeScopeInvalid,
			"delegation scope is unavailable",
			nil,
		)
	}
	if h == nil || h.operationClient == nil {
		return nil, newDelegationError(
			DelegationErrorCodeTargetUnavailable,
			"delegation target is unavailable",
			nil,
		)
	}

	encodedInputs := make(map[string][]byte, len(inputs))
	for key, value := range inputs {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, newDelegationError(
				DelegationErrorCodeInvalidRequest,
				"delegation inputs are invalid",
				nil,
			)
		}
		encodedInputs[key] = encoded
	}

	response, err := h.operationClient.DelegateOperation(ctx, &pluginv1.DelegateOperationRequest{
		QualifiedOperation: qualifiedOperation,
		Inputs:             encodedInputs,
		DelegationScopeId:  scope,
	})
	if err != nil {
		return nil, mapDelegationTransportError(err)
	}
	result := response.GetResult()
	errorCode := response.GetErrorCode()
	if response == nil ||
		(result == nil && errorCode == "") ||
		(result != nil && (errorCode != "" || response.GetErrorMessage() != "")) {
		return nil, malformedDelegationResponseError()
	}
	if errorCode != "" {
		return nil, mapDelegationHostError(errorCode, response.GetErrorMessage())
	}

	return decodeDelegationResult(result)
}

func decodeDelegationResult(response *pluginv1.ExecuteResponse) (*OperationResult, error) {
	encodedData := response.GetData()
	data := make(map[string]any, len(encodedData))
	for key, encoded := range encodedData {
		var value any
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, malformedDelegationResponseError()
		}
		data[key] = value
	}
	if encodedData == nil {
		data = nil
	}

	return &OperationResult{
		Success: response.GetSuccess(),
		Output:  response.GetOutput(),
		Data:    data,
		Error:   response.GetError(),
	}, nil
}

func mapDelegationTransportError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), status.Code(err) == codes.Canceled:
		return newDelegationError(
			DelegationErrorCodeCanceled,
			"delegation was canceled",
			context.Canceled,
		)
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return newDelegationError(
			DelegationErrorCodeDeadlineExceeded,
			"delegation deadline was exceeded",
			context.DeadlineExceeded,
		)
	default:
		return newDelegationError(
			DelegationErrorCodeTargetUnavailable,
			"delegation target is unavailable",
			err,
		)
	}
}

func mapDelegationHostError(wireCode, message string) error {
	code := DelegationErrorCode(wireCode)
	if !isKnownDelegationErrorCode(code) {
		code = DelegationErrorCodeTargetUnavailable
	}

	var cause error
	if code == DelegationErrorCodeCanceled {
		cause = context.Canceled
	}
	if code == DelegationErrorCodeDeadlineExceeded {
		cause = context.DeadlineExceeded
	}
	return newDelegationError(code, message, cause)
}

func isKnownDelegationErrorCode(code DelegationErrorCode) bool {
	switch code {
	case DelegationErrorCodeInvalidRequest,
		DelegationErrorCodeScopeInvalid,
		DelegationErrorCodeTargetMissing,
		DelegationErrorCodeDisabled,
		DelegationErrorCodeOperationUnknown,
		DelegationErrorCodeDenied,
		DelegationErrorCodeCycle,
		DelegationErrorCodeCanceled,
		DelegationErrorCodeDeadlineExceeded,
		DelegationErrorCodeTargetUnavailable:
		return true
	default:
		return false
	}
}

func malformedDelegationResponseError() error {
	return newDelegationError(
		DelegationErrorCodeTargetUnavailable,
		"invalid delegation response",
		nil,
	)
}

func newDelegationError(code DelegationErrorCode, message string, cause error) error {
	return &DelegationError{Code: code, Message: message, cause: cause}
}

// Emit sends an event to the host.
func (h *HostClient) Emit(ctx context.Context, eventType string, payload []byte, metadata map[string]string) error {
	if h.client == nil {
		return errors.New("host client not initialized")
	}
	resp, err := h.client.Emit(ctx, &pluginv1.EmitRequest{
		EventType:          eventType,
		SourcePlugin:       h.pluginName,
		Payload:            payload,
		Metadata:           metadata,
		TimestampUnixNanos: time.Now().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("emit RPC failed: %w", err)
	}
	if !resp.Success {
		return errors.New(resp.ErrorMessage)
	}
	return nil
}
