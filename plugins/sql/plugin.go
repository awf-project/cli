package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/sql/contract"
)

var ErrInvalidAdapterReply = errors.New("Invalid SQL adapter response") //nolint:staticcheck // Public diagnostic requires this capitalization.

type SQLPlugin struct {
	sdk.BasePlugin

	mu       sync.RWMutex
	defaults contract.Defaults
	delegate func(context.Context, string, map[string]any) (*sdk.OperationResult, error)
}

func NewSQLPlugin() *SQLPlugin {
	return &SQLPlugin{
		BasePlugin: sdk.BasePlugin{
			PluginName:    "sql",
			PluginVersion: "1.0.0",
		},
	}
}

func (p *SQLPlugin) Init(_ context.Context, config map[string]any) error {
	defaults, err := contract.ParseDefaults(config)
	if err != nil {
		return err //nolint:wrapcheck // Preserve the canonical SQL configuration error.
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.defaults = defaults
	return nil
}

func (p *SQLPlugin) SetHostClient(client *sdk.HostClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.delegate = nil
	if client != nil {
		p.delegate = client.DelegateOperation
	}
}

func (p *SQLPlugin) Operations() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return operationNames(p.defaults)
}

func (p *SQLPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	meta, ok := operationSchema(name, p.defaults)
	// The host accepts only built-in validation rules. Advertise SQL-specific
	// rules as constraints and enforce them in contract.Normalize.
	for i := range meta.Inputs {
		input := &meta.Inputs[i]
		if input.Validation != "" && input.Validation != "nonblank" {
			input.ConstraintsAvailable = true
			input.Constraints = []sdk.ConstraintMeta{{Name: "sql.validation", Value: input.Validation}}
			input.Validation = ""
		}
	}
	for i := range meta.Outputs {
		output := &meta.Outputs[i]
		switch output.Name {
		case "count", "rows_affected":
			output.Type = sdk.InputTypeInteger
		case "last_id", "plan":
			output.Type = sdk.InputTypeString
		case "committed":
			output.Type = sdk.InputTypeBoolean
		case "execution_time":
			output.Type = sdk.OutputTypeNumber
		case "rows":
			output.Type = sdk.InputTypeArray
			if name == "explain" {
				output.Type = sdk.InputTypeInteger
			}
		case "columns", "constraints", "indexes", "tables", "results":
			output.Type = sdk.InputTypeArray
		}
	}
	return meta, ok
}

func (p *SQLPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	p.mu.RLock()
	defaults, delegate := p.defaults, p.delegate
	p.mu.RUnlock()

	req, err := contract.Normalize("sql."+name, inputs, defaults)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the canonical SQL input error.
	}
	if delegate == nil {
		return nil, &sdk.DelegationError{Code: sdk.DelegationErrorCodeTargetUnavailable, Message: "SQL adapter unavailable"}
	}
	if seconds, ok := req.Inputs["timeout"].(int64); ok && seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}

	reply, err := delegate(ctx, req.QualifiedOperation, req.Inputs)
	if err != nil {
		return nil, safeDelegationError(err)
	}
	if reply == nil {
		return nil, ErrInvalidAdapterReply
	}
	if !reply.Success {
		return sdk.NewErrorResult("SQL operation failed"), nil
	}
	data, err := contract.ProjectResult(req, reply.Data)
	if err != nil {
		return nil, ErrInvalidAdapterReply
	}
	return sdk.NewSuccessResult("SQL operation succeeded", data), nil
}

// Only the sanitized SDK error may cross the plugin boundary.
type delegationFailure struct {
	safe  sdk.DelegationError
	cause error
}

func (e *delegationFailure) Error() string { return e.safe.Error() }

func (e *delegationFailure) Unwrap() []error { return []error{&e.safe, e.cause} }

func safeDelegationError(err error) error {
	failure := &delegationFailure{cause: err}
	var typed *sdk.DelegationError
	switch {
	case errors.As(err, &typed):
		failure.safe = *typed
	case errors.Is(err, context.Canceled):
		failure.safe.Code = sdk.DelegationErrorCodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		failure.safe.Code = sdk.DelegationErrorCodeDeadlineExceeded
	default:
		failure.safe.Code = sdk.DelegationErrorCodeTargetUnavailable
	}

	switch failure.safe.Code {
	case sdk.DelegationErrorCodeTargetMissing:
		failure.safe.Message = "Install the SQL adapter"
	case sdk.DelegationErrorCodeDisabled:
		failure.safe.Message = "Enable the SQL adapter"
	case sdk.DelegationErrorCodeCanceled:
		failure.safe.Message = "SQL operation canceled"
		failure.cause = errors.Join(err, context.Canceled)
	case sdk.DelegationErrorCodeDeadlineExceeded:
		failure.safe.Message = "SQL operation deadline exceeded"
		failure.cause = errors.Join(err, context.DeadlineExceeded)
	case sdk.DelegationErrorCodeOperationUnknown:
		failure.safe.Message = "SQL adapter does not provide this operation"
	case sdk.DelegationErrorCodeTargetUnavailable:
		failure.safe.Message = "SQL adapter unavailable"
	default:
		failure.safe.Message = "SQL delegation failed"
	}
	return failure
}
