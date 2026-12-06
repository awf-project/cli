package notifierwiring

import (
	"context"
	"fmt"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/infrastructure/notifier"
	"github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type Settings struct {
	Backend        string
	DefaultChannel string
}

func ComposeOperationProvider(
	settings Settings,
	notifierEnabled bool,
	external ports.OperationProvider,
) ports.OperationProvider {
	if !notifierEnabled {
		return external
	}

	notifierProvider := NewNotifierRuntimeProvider(settings, &validationAdapterProvider{
		schema:   notifier.NewSchemaProvider(settings.Backend, settings.DefaultChannel),
		external: external,
	})
	return pluginmgr.NewCompositeOperationProvider(notifierProvider, external)
}

// validationAdapterProvider distinguishes an absent advertised operation from a
// transport or authorization failure returned by the selected external facade.
type validationAdapterProvider struct {
	schema   ports.OperationProvider
	external ports.OperationProvider
}

func (p *validationAdapterProvider) ValidateOperation(
	ctx context.Context,
	name string,
	inputs map[string]any,
) error {
	if !strings.HasPrefix(name, "notifier.") {
		return nil
	}
	backendValue, exists := inputs["backend"]
	backend, valid := backendValue.(string)
	if exists && !valid {
		return nil
	}
	if backend == "" || strings.Contains(backend, "{{") {
		return nil
	}
	operation := strings.TrimPrefix(name, "notifier.")
	qualified, err := pluginmodel.ParseQualifiedOperation(backend + "." + operation)
	if err != nil {
		return err
	}
	if p.external == nil {
		return nil
	}
	preflighter, ok := p.external.(ports.PluginOperationDelegationPreflighter)
	if !ok {
		return &sdk.DelegationError{
			Code:    sdk.DelegationErrorCodeTargetUnavailable,
			Message: "delegation target is unavailable",
		}
	}
	return preflighter.PreflightDelegation(ctx, "notifier", qualified)
}

func (p *validationAdapterProvider) GetOperation(name string) (*pluginmodel.OperationSchema, bool) {
	return p.schema.GetOperation(name)
}

func (p *validationAdapterProvider) ListOperations() []*pluginmodel.OperationSchema {
	return p.schema.ListOperations()
}

func (p *validationAdapterProvider) Execute(
	ctx context.Context,
	name string,
	inputs map[string]any,
) (*pluginmodel.OperationResult, error) {
	if p.external != nil {
		if _, found := p.external.GetOperation(name); found {
			return p.external.Execute(ctx, name, inputs)
		}
		autonomousName := "notifier." + name
		if _, found := p.external.GetOperation(autonomousName); found {
			return p.external.Execute(ctx, autonomousName, withoutEmptyNotifierDefaults(inputs))
		}
	}
	return nil, fmt.Errorf("install and enable the Notifier plugin to run notifier operations: %w", pluginmodel.ErrNotImplemented)
}

func withoutEmptyNotifierDefaults(inputs map[string]any) map[string]any {
	forwarded := make(map[string]any, len(inputs))
	for key, value := range inputs {
		if (key == "backend" || key == "channel") && value == "" {
			continue
		}
		forwarded[key] = value
	}
	return forwarded
}
