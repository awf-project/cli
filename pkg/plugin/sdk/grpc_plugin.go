package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
)

// pluginServiceServer implements pluginv1.PluginServiceServer by delegating to the SDK Plugin.
type pluginServiceServer struct {
	pluginv1.UnimplementedPluginServiceServer
	impl               Plugin
	initializeHostOnce sync.Once
	initializeHost     func()
}

// GetInfo returns information about the plugin.
func (s *pluginServiceServer) GetInfo(ctx context.Context, req *pluginv1.GetInfoRequest) (*pluginv1.GetInfoResponse, error) {
	return &pluginv1.GetInfoResponse{
		Name:         s.impl.Name(),
		Version:      s.impl.Version(),
		Description:  "",
		Capabilities: []string{},
	}, nil
}

// Init initializes the plugin with the provided configuration.
func (s *pluginServiceServer) Init(ctx context.Context, req *pluginv1.InitRequest) (*pluginv1.InitResponse, error) {
	// Decode map[string][]byte to map[string]any using JSON
	config := make(map[string]any)
	for k, v := range req.Config {
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			// If JSON decode fails, store as raw string
			val = string(v)
		}
		config[k] = val
	}
	if s.initializeHost != nil {
		s.initializeHostOnce.Do(s.initializeHost)
	}

	if err := s.impl.Init(ctx, config); err != nil {
		return nil, fmt.Errorf("plugin init failed: %w", err)
	}

	return &pluginv1.InitResponse{}, nil
}

// Shutdown shuts down the plugin.
func (s *pluginServiceServer) Shutdown(ctx context.Context, req *pluginv1.ShutdownRequest) (*pluginv1.ShutdownResponse, error) {
	if err := s.impl.Shutdown(ctx); err != nil {
		return nil, fmt.Errorf("plugin shutdown failed: %w", err)
	}

	return &pluginv1.ShutdownResponse{}, nil
}

// operationServiceServer implements pluginv1.OperationServiceServer.
// Delegates to the plugin if it implements OperationProvider; otherwise returns stubs.
type operationServiceServer struct {
	pluginv1.UnimplementedOperationServiceServer
	impl Plugin
}

type delegationScopeContextKey struct{}

func withDelegationScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, delegationScopeContextKey{}, scope)
}

func delegationScopeFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	scope, ok := ctx.Value(delegationScopeContextKey{}).(string)
	return scope, ok
}

// ListOperations returns the list of operations supported by the plugin.
// When the plugin also implements OperationSchemaProvider, each schema is
// enriched with Description, Inputs, and Outputs; otherwise only Name is set.
func (s *operationServiceServer) ListOperations(ctx context.Context, req *pluginv1.ListOperationsRequest) (*pluginv1.ListOperationsResponse, error) {
	provider, ok := s.impl.(OperationProvider)
	if !ok {
		return &pluginv1.ListOperationsResponse{
			Operations: []*pluginv1.OperationSchema{},
		}, nil
	}

	// Optional: rich schema provider — nil when not implemented.
	// Type assertion second value is bool, not error; errcheck false-positive.
	schemaProvider, _ := s.impl.(OperationSchemaProvider) //nolint:errcheck // type assertion ok-form, not an error return
	opNames := provider.Operations()
	ops := make([]*pluginv1.OperationSchema, len(opNames))
	for i, name := range opNames {
		ops[i] = buildOperationSchema(name, schemaProvider)
	}
	return &pluginv1.ListOperationsResponse{
		Operations: ops,
	}, nil
}

// GetOperation returns information about a specific operation.
// When the plugin also implements OperationSchemaProvider, the returned schema
// is enriched with Description, Inputs, and Outputs.
func (s *operationServiceServer) GetOperation(ctx context.Context, req *pluginv1.GetOperationRequest) (*pluginv1.GetOperationResponse, error) {
	provider, ok := s.impl.(OperationProvider)
	if !ok {
		return &pluginv1.GetOperationResponse{
			Operation: &pluginv1.OperationSchema{
				Name: req.Name,
			},
		}, nil
	}

	// Optional: rich schema provider — nil when not implemented.
	// Type assertion second value is bool, not error; errcheck false-positive.
	schemaProvider, _ := s.impl.(OperationSchemaProvider) //nolint:errcheck // type assertion ok-form, not an error return
	if slices.Contains(provider.Operations(), req.Name) {
		return &pluginv1.GetOperationResponse{
			Operation: buildOperationSchema(req.Name, schemaProvider),
		}, nil
	}

	return nil, fmt.Errorf("operation %q not found", req.Name)
}

// buildOperationSchema constructs a proto OperationSchema for the given name.
// If schemaProvider is non-nil and returns metadata for the name, the schema is
// enriched with Description, Inputs, and Outputs; otherwise only Name is set.
func buildOperationSchema(name string, sp OperationSchemaProvider) *pluginv1.OperationSchema {
	schema := &pluginv1.OperationSchema{Name: name}
	if sp == nil {
		return schema
	}
	meta, ok := sp.GetOperationSchema(name)
	if !ok {
		return schema
	}
	schema.Description = meta.Description
	schema.Inputs = metaInputsToProto(meta.Inputs)
	schema.Outputs = metaOutputsToProto(meta.Outputs)
	return schema
}

// metaInputsToProto converts []InputMeta to the repeated InputSchema proto type.
func metaInputsToProto(inputs []InputMeta) []*pluginv1.InputSchema {
	result := make([]*pluginv1.InputSchema, len(inputs))
	for i, m := range inputs {
		result[i] = &pluginv1.InputSchema{
			Name:        m.Name,
			Type:        m.Type,
			Required:    m.Required,
			Default:     m.Default,
			Description: m.Description,
			Validation:  m.Validation,
		}
	}
	return result
}

// metaOutputsToProto converts []OutputMeta to the repeated OutputSchema proto type.
func metaOutputsToProto(outputs []OutputMeta) []*pluginv1.OutputSchema {
	result := make([]*pluginv1.OutputSchema, len(outputs))
	for i, m := range outputs {
		result[i] = &pluginv1.OutputSchema{
			Name:        m.Name,
			Type:        m.Type,
			Description: m.Description,
		}
	}
	return result
}

// Execute executes an operation on the plugin.
func (s *operationServiceServer) Execute(ctx context.Context, req *pluginv1.ExecuteRequest) (resp *pluginv1.ExecuteResponse, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp = &pluginv1.ExecuteResponse{
				Success: false,
				Error:   fmt.Sprintf("plugin panic: %v", r),
			}
			err = nil
		}
	}()

	provider, ok := s.impl.(OperationProvider)
	if !ok {
		return &pluginv1.ExecuteResponse{
			Success: false,
			Error:   "plugin does not implement operations",
		}, nil
	}

	// Convert inputs from map[string][]byte to map[string]any
	inputs := make(map[string]any)
	for key, data := range req.Inputs {
		var val any
		if err := json.Unmarshal(data, &val); err != nil {
			// If JSON decode fails, store as raw bytes string
			val = string(data)
		}
		inputs[key] = val
	}

	operationCtx := withDelegationScope(ctx, req.GetDelegationScopeId())
	result, opErr := provider.HandleOperation(operationCtx, req.Operation, inputs)
	if opErr != nil {
		return &pluginv1.ExecuteResponse{
			Success: false,
			Error:   opErr.Error(),
		}, nil
	}

	// Convert result back to protobuf format
	// Initialize Data map upfront to avoid potential issues with nil maps
	data := make(map[string][]byte)
	if result.Data != nil {
		for key, val := range result.Data {
			encoded, encErr := json.Marshal(val)
			if encErr == nil {
				data[key] = encoded
			}
		}
	}

	response := &pluginv1.ExecuteResponse{
		Success: result.Success,
		Output:  result.Output,
		Error:   result.Error,
		Data:    data,
	}

	return response, nil
}

// GRPCServer implements the go-plugin GRPCPlugin interface by registering
// the PluginService and OperationService gRPC servers.
func (b *GRPCPluginBridge) GRPCServer(broker *goplugin.GRPCBroker, s *grpc.Server) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// Recover from panic if gRPC server is uninitialized (e.g., created with struct literal).
			// This handles edge cases where server.services map is nil. In normal operation,
			// grpc.NewServer() initializes the server properly and registration succeeds.
			err = fmt.Errorf("panic during gRPC server setup: %v", r)
		}
	}()

	if b == nil || b.impl == nil {
		return fmt.Errorf("gRPC bridge not properly initialized")
	}

	pluginServer := &pluginServiceServer{impl: b.impl}
	if brokerAware, ok := b.impl.(BrokerAwarePlugin); ok {
		if broker == nil {
			brokerAware.SetHostClient(nil)
		} else {
			pluginServer.initializeHost = func() {
				brokerAware.SetHostClient(NewHostClient(broker, b.impl.Name()))
			}
		}
	}

	pluginv1.RegisterPluginServiceServer(s, pluginServer)
	pluginv1.RegisterOperationServiceServer(s, &operationServiceServer{impl: b.impl})
	pluginv1.RegisterValidatorServiceServer(s, &validatorServiceServer{impl: b.impl})
	pluginv1.RegisterStepTypeServiceServer(s, &stepTypeServiceServer{impl: b.impl})
	pluginv1.RegisterEventServiceServer(s, &eventServiceServer{impl: b.impl})

	return nil
}

// GRPCClient is required by the go-plugin GRPCPlugin interface but is never
// called on the plugin side. The host uses its own client implementation.
func (b *GRPCPluginBridge) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, _ *grpc.ClientConn) (any, error) {
	return nil, fmt.Errorf("GRPCClient called on plugin side — this is a host-only method")
}
