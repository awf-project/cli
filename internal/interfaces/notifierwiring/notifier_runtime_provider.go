package notifierwiring

import (
	"context"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
)

type notifierRuntimeProvider struct {
	settings Settings
	external ports.OperationProvider
}

func NewNotifierRuntimeProvider(
	settings Settings,
	external ports.OperationProvider,
) ports.OperationProvider {
	return &notifierRuntimeProvider{settings: settings, external: external}
}

func (p *notifierRuntimeProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	return p.external.GetOperation(name)
}

func (p *notifierRuntimeProvider) ListOperations() []*pluginmodel.OperationSchema {
	return p.external.ListOperations()
}

func (p *notifierRuntimeProvider) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	return p.external.Execute(ctx, name, p.overlay(inputs))
}

func (p *notifierRuntimeProvider) ValidateOperation(ctx context.Context, name string, inputs map[string]any) error {
	validator, ok := p.external.(ports.OperationValidator)
	if !ok {
		return nil
	}
	return validator.ValidateOperation(ctx, name, p.overlay(inputs))
}

func (p *notifierRuntimeProvider) overlay(inputs map[string]any) map[string]any {
	overlay := make(map[string]any, len(inputs)+2)
	for key, value := range inputs {
		overlay[key] = value
	}
	if _, exists := overlay["backend"]; !exists {
		overlay["backend"] = p.settings.Backend
	}
	if _, exists := overlay["channel"]; !exists {
		overlay["channel"] = p.settings.DefaultChannel
	}

	return overlay
}
