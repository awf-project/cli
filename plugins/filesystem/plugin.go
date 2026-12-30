package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/plugins/filesystem/contract"
)

var errFilesystemHostUnavailable = errors.New("filesystem host unavailable")

type operationDelegator interface {
	DelegateOperation(context.Context, string, map[string]any) (*sdk.OperationResult, error)
}

type FilesystemPlugin struct {
	sdk.BasePlugin
	mu       sync.RWMutex
	defaults contract.Defaults
	host     operationDelegator
}

func NewFilesystemPlugin() *FilesystemPlugin {
	return &FilesystemPlugin{BasePlugin: sdk.BasePlugin{PluginName: "filesystem", PluginVersion: "1.0.0"}}
}

func (p *FilesystemPlugin) Init(_ context.Context, config map[string]any) error {
	defaults, err := contract.ParseDefaults(config)
	if err != nil {
		return fmt.Errorf("filesystem configuration: %w", sdk.ErrInvalidInput)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.defaults = defaults
	return nil
}

func (p *FilesystemPlugin) SetHostClient(host *sdk.HostClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if host == nil {
		p.host = nil
		return
	}
	p.host = host
}

func (*FilesystemPlugin) Operations() []string {
	contracts := contract.Contracts()
	names := make([]string, len(contracts))
	for i, c := range contracts {
		names[i] = c.Name
	}
	return names
}

func (*FilesystemPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	for _, c := range contract.Contracts() {
		if c.Name != name {
			continue
		}
		meta := sdk.OperationMeta{
			MetadataAvailable: true,
			Description:       "Perform the " + c.Name + " operation on the selected filesystem backend.",
			Inputs:            make([]sdk.InputMeta, len(c.Inputs)),
			Outputs:           make([]sdk.OutputMeta, len(c.Outputs)),
		}
		for i, field := range c.Inputs {
			meta.Inputs[i] = sdk.InputMeta{Name: field.Name, Type: field.Type, Required: field.Required}
		}
		for i, field := range c.Outputs {
			meta.Outputs[i] = sdk.OutputMeta{Name: field.Name, Type: field.Type}
		}
		return meta, true
	}
	return sdk.OperationMeta{}, false
}

func (p *FilesystemPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	p.mu.RLock()
	defaults, host := p.defaults, p.host
	p.mu.RUnlock()

	request, err := contract.Normalize("filesystem."+name, inputs, defaults)
	if err != nil {
		// Contract errors contain only local reasons and schema field names.
		return nil, fmt.Errorf("filesystem request: %w: %s", sdk.ErrInvalidInput, err.Error())
	}
	if host == nil {
		return nil, errFilesystemHostUnavailable
	}
	result, err := host.DelegateOperation(ctx, request.QualifiedOperation, request.Inputs)
	if err != nil {
		return nil, filesystemDelegationError(request.QualifiedOperation, err)
	}
	if result == nil {
		return nil, fmt.Errorf("malformed filesystem adapter result: %w", sdk.ErrOperationFailed)
	}
	if !result.Success {
		return sdk.NewErrorResult("filesystem adapter reported failure"), nil
	}
	data, err := contract.ProjectResult(request, result.Data)
	if err != nil {
		return nil, fmt.Errorf("malformed filesystem adapter result: %w: %s", sdk.ErrOperationFailed, err.Error())
	}
	return sdk.NewSuccessResult("filesystem operation completed", data), nil
}

// The SDK sends error text verbatim. Only expose validated operation names and safe sentinels.
func filesystemDelegationError(operation string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("filesystem delegation: %w", context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("filesystem delegation: %w", context.DeadlineExceeded)
	}

	var delegation *sdk.DelegationError
	if errors.As(err, &delegation) && delegation != nil {
		target, verb, _ := strings.Cut(operation, ".")
		switch delegation.Code {
		case sdk.DelegationErrorCodeCanceled:
			return fmt.Errorf("filesystem delegation: %w", context.Canceled)
		case sdk.DelegationErrorCodeDeadlineExceeded:
			return fmt.Errorf("filesystem delegation: %w", context.DeadlineExceeded)
		case sdk.DelegationErrorCodeInvalidRequest:
			return fmt.Errorf("filesystem request: %w", sdk.ErrInvalidInput)
		case sdk.DelegationErrorCodeTargetMissing, sdk.DelegationErrorCodeDisabled, sdk.DelegationErrorCodeTargetUnavailable:
			return fmt.Errorf("filesystem adapter unavailable for %s: %w", target, sdk.ErrOperationFailed)
		case sdk.DelegationErrorCodeOperationUnknown:
			if verb == "presign" {
				return fmt.Errorf("filesystem presign unsupported: %w", sdk.ErrOperationFailed)
			}
			return fmt.Errorf("filesystem adapter missing %s: %w", verb, sdk.ErrOperationFailed)
		case sdk.DelegationErrorCodeDenied:
			return fmt.Errorf("filesystem delegation denied: %w", sdk.ErrOperationFailed)
		case sdk.DelegationErrorCodeScopeInvalid:
			return fmt.Errorf("filesystem scope invalid: %w", sdk.ErrOperationFailed)
		case sdk.DelegationErrorCodeCycle:
			return fmt.Errorf("filesystem delegation cycle: %w", sdk.ErrOperationFailed)
		}
	}
	return fmt.Errorf("filesystem adapter execution failed: %w", sdk.ErrOperationFailed)
}
