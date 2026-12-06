package pluginmgr

import (
	"context"
	"encoding/json"
	stderrors "errors"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

const (
	invalidDelegationRequestMessage    = "invalid plugin delegation request"
	delegationTargetUnavailableMessage = "plugin delegation target is unavailable"
)

type hostOperationService struct {
	pluginv1.UnimplementedHostOperationServiceServer

	caller    string
	delegator ports.PluginOperationDelegator
	logger    ports.Logger
}

func newHostOperationService(
	caller string,
	delegator ports.PluginOperationDelegator,
	logger ports.Logger,
) *hostOperationService {
	return &hostOperationService{
		caller:    caller,
		delegator: delegator,
		logger:    logger,
	}
}

// NewHostOperationService exposes the production host adapter to lifecycle
// owners that serve SDK plugins outside RPCPluginManager. The returned service
// keeps caller identity host-bound and delegates through the application port.
func NewHostOperationService(
	caller string,
	delegator ports.PluginOperationDelegator,
	logger ports.Logger,
) pluginv1.HostOperationServiceServer {
	return newHostOperationService(caller, delegator, logger)
}

func (s *hostOperationService) DelegateOperation(
	ctx context.Context,
	request *pluginv1.DelegateOperationRequest,
) (*pluginv1.DelegateOperationResponse, error) {
	delegationRequest, ok := decodeDelegationRequest(request)
	if !ok {
		return invalidDelegationRequestResponse(), nil
	}

	if s.logger != nil {
		s.logger.Debug(
			"delegating plugin operation",
			"caller", s.caller,
			"operation", delegationRequest.Operation.String(),
		)
	}

	if s.delegator == nil {
		return delegationTargetUnavailableResponse(), nil
	}

	result, err := s.delegator.DelegateOperation(ctx, s.caller, delegationRequest)
	return encodeDelegationResponse(result, err), nil
}

func decodeDelegationRequest(
	request *pluginv1.DelegateOperationRequest,
) (ports.PluginOperationDelegationRequest, bool) {
	if request == nil {
		return ports.PluginOperationDelegationRequest{}, false
	}

	operation, err := pluginmodel.ParseQualifiedOperation(request.QualifiedOperation)
	if err != nil {
		return ports.PluginOperationDelegationRequest{}, false
	}

	inputs := make(map[string]any, len(request.Inputs))
	for name, raw := range request.Inputs {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return ports.PluginOperationDelegationRequest{}, false
		}
		inputs[name] = value
	}

	return ports.PluginOperationDelegationRequest{
		ScopeID:   pluginmodel.DelegationScopeID(request.DelegationScopeId),
		Operation: operation,
		Inputs:    inputs,
	}, true
}

func encodeDelegationResponse(
	result *pluginmodel.OperationResult,
	err error,
) *pluginv1.DelegateOperationResponse {
	if err != nil {
		var structured *domainerrors.StructuredError
		if stderrors.As(err, &structured) {
			return &pluginv1.DelegateOperationResponse{
				ErrorCode:    string(structured.Code),
				ErrorMessage: structured.Message,
			}
		}
		return delegationTargetUnavailableResponse()
	}
	if result == nil {
		return delegationTargetUnavailableResponse()
	}

	data := make(map[string][]byte, len(result.Outputs))
	for name, value := range result.Outputs {
		encoded, encodeErr := json.Marshal(value)
		if encodeErr != nil {
			return delegationTargetUnavailableResponse()
		}
		data[name] = encoded
	}

	executeResponse := &pluginv1.ExecuteResponse{
		Success: result.Success,
		Error:   result.Error,
		Data:    data,
	}
	if output, ok := result.Outputs["output"].(string); ok {
		executeResponse.Output = output
	}

	return &pluginv1.DelegateOperationResponse{Result: executeResponse}
}

func invalidDelegationRequestResponse() *pluginv1.DelegateOperationResponse {
	return &pluginv1.DelegateOperationResponse{
		ErrorCode:    string(domainerrors.ErrorCodeExecutionPluginDelegationInvalidRequest),
		ErrorMessage: invalidDelegationRequestMessage,
	}
}

func delegationTargetUnavailableResponse() *pluginv1.DelegateOperationResponse {
	return &pluginv1.DelegateOperationResponse{
		ErrorCode:    string(domainerrors.ErrorCodeExecutionPluginDelegationTargetUnavailable),
		ErrorMessage: delegationTargetUnavailableMessage,
	}
}

var _ pluginv1.HostOperationServiceServer = (*hostOperationService)(nil)
