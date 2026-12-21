package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// StepTypeInfo describes a custom step type registered by a plugin.
type StepTypeInfo struct {
	Name        string
	Description string
}

// StepExecuteRequest carries the execution context for a custom step type.
type StepExecuteRequest struct {
	StepName string
	StepType string
	Config   map[string]any
	Inputs   map[string]any
}

// StepExecuteResult holds the result of a custom step type execution.
type StepExecuteResult struct {
	Output   string
	Data     map[string]any
	ExitCode int32
}

// StepTypeHandler is the plugin-author interface for custom step types.
// Implement this interface to add new step types available in workflow YAML via `type:`.
//
// StepTypes is called once after Init() to register available types.
// ExecuteStep is called each time a workflow step with a matching type runs.
type StepTypeHandler interface {
	StepTypes() []StepTypeInfo
	ExecuteStep(ctx context.Context, req StepExecuteRequest) (StepExecuteResult, error)
}

// stepTypeServiceServer implements pluginv1.StepTypeServiceServer.
// Delegates to the plugin if it implements StepTypeHandler; otherwise returns empty results.
type stepTypeServiceServer struct {
	pluginv1.UnimplementedStepTypeServiceServer
	impl Plugin
}

func (s *stepTypeServiceServer) ListStepTypes(ctx context.Context, _ *pluginv1.ListStepTypesRequest) (*pluginv1.ListStepTypesResponse, error) {
	handler, ok := s.impl.(StepTypeHandler)
	if !ok {
		return &pluginv1.ListStepTypesResponse{}, nil
	}

	types := handler.StepTypes()
	infos := make([]*pluginv1.StepTypeInfo, len(types))
	for i, t := range types {
		infos[i] = &pluginv1.StepTypeInfo{
			Name:        t.Name,
			Description: t.Description,
		}
	}
	return &pluginv1.ListStepTypesResponse{StepTypes: infos}, nil
}

func (s *stepTypeServiceServer) ExecuteStep(ctx context.Context, req *pluginv1.ExecuteStepRequest) (*pluginv1.ExecuteStepResponse, error) {
	handler, ok := s.impl.(StepTypeHandler)
	if !ok {
		return nil, fmt.Errorf("plugin does not implement step types")
	}

	var config map[string]any
	if len(req.Config) > 0 {
		if err := json.Unmarshal(req.Config, &config); err != nil {
			return nil, fmt.Errorf("unmarshal config: %w", err)
		}
	}

	var inputs map[string]any
	if len(req.Inputs) > 0 {
		if err := json.Unmarshal(req.Inputs, &inputs); err != nil {
			return nil, fmt.Errorf("unmarshal inputs: %w", err)
		}
	}

	result, err := handler.ExecuteStep(ctx, StepExecuteRequest{
		StepName: req.StepName,
		StepType: req.StepType,
		Config:   config,
		Inputs:   inputs,
	})
	if err != nil {
		return nil, fmt.Errorf("execute step: %w", err)
	}

	var dataBytes []byte
	if result.Data != nil {
		encoded, encErr := json.Marshal(result.Data)
		if encErr != nil {
			return nil, fmt.Errorf("marshal result data: %w", encErr)
		}
		dataBytes = encoded
	}

	return &pluginv1.ExecuteStepResponse{
		Output:   result.Output,
		Data:     dataBytes,
		ExitCode: result.ExitCode,
	}, nil
}

func (s *stepTypeServiceServer) ExecuteStepStream(req *pluginv1.ExecuteStepRequest, stream pluginv1.ExecutionStreamService_ExecuteStepStreamServer) (returnErr error) {
	handler, ok := s.impl.(StreamingStepTypeHandler)
	if !ok {
		return fmt.Errorf("execute step stream: %w", status.Error(codes.Unimplemented, "plugin does not implement streaming step types"))
	}
	var sendMu sync.Mutex
	var sendErr error
	send := func(response *pluginv1.ExecuteStepStreamResponse) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		if sendErr == nil {
			if err := stream.Send(response); err != nil {
				sendErr = fmt.Errorf("send stream response: %w", err)
			}
		}
		return sendErr
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			response := &pluginv1.ExecuteStepResponse{Output: fmt.Sprintf("plugin panic: %v", recovered), ExitCode: 1}
			if err := send(&pluginv1.ExecuteStepStreamResponse{Payload: &pluginv1.ExecuteStepStreamResponse_Result{Result: response}}); err != nil {
				returnErr = fmt.Errorf("send execution result: %w", err)
			}
		}
	}()
	decoded, err := decodeStepExecuteRequest(req)
	if err != nil {
		return err
	}
	write := func(output ExecutionOutput) {
		for offset := 0; offset < len(output.Data); offset += MaxExecutionOutputChunkSize {
			end := min(offset+MaxExecutionOutputChunkSize, len(output.Data))
			if outputErr := send(&pluginv1.ExecuteStepStreamResponse{Payload: &pluginv1.ExecuteStepStreamResponse_Output{Output: encodeExecutionOutput(output.Stream, output.Data[offset:end])}}); outputErr != nil {
				return
			}
		}
	}
	result, executeErr := handler.ExecuteStepStream(stream.Context(), decoded, write)
	sendMu.Lock()
	outputErr := sendErr
	sendMu.Unlock()
	if outputErr != nil {
		return fmt.Errorf("send execution output: %w", outputErr)
	}
	if executeErr != nil {
		if status.Code(executeErr) == codes.Unimplemented {
			protocolErr := status.Error(codes.Unknown, executeErr.Error())
			return fmt.Errorf("streaming step handler returned Unimplemented after dispatch: %w", protocolErr)
		}
		return fmt.Errorf("execute step: %w", executeErr)
	}
	response, err := encodeStepExecuteResult(result)
	if err != nil {
		return err
	}
	if err := send(&pluginv1.ExecuteStepStreamResponse{Payload: &pluginv1.ExecuteStepStreamResponse_Result{Result: response}}); err != nil {
		return fmt.Errorf("send execution result: %w", err)
	}
	return nil
}

func decodeStepExecuteRequest(req *pluginv1.ExecuteStepRequest) (StepExecuteRequest, error) {
	var config, inputs map[string]any
	if len(req.Config) > 0 {
		if err := json.Unmarshal(req.Config, &config); err != nil {
			return StepExecuteRequest{}, fmt.Errorf("unmarshal config: %w", err)
		}
	}
	if len(req.Inputs) > 0 {
		if err := json.Unmarshal(req.Inputs, &inputs); err != nil {
			return StepExecuteRequest{}, fmt.Errorf("unmarshal inputs: %w", err)
		}
	}
	return StepExecuteRequest{StepName: req.StepName, StepType: req.StepType, Config: config, Inputs: inputs}, nil
}

func encodeStepExecuteResult(result StepExecuteResult) (*pluginv1.ExecuteStepResponse, error) {
	var data []byte
	if result.Data != nil {
		encoded, err := json.Marshal(result.Data)
		if err != nil {
			return nil, fmt.Errorf("marshal result data: %w", err)
		}
		data = encoded
	}
	return &pluginv1.ExecuteStepResponse{Output: result.Output, Data: data, ExitCode: result.ExitCode}, nil
}

func encodeExecutionOutput(stream ExecutionOutputStream, data []byte) *pluginv1.ExecutionOutputChunk {
	protoStream := pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT
	if stream == ExecutionOutputStreamStderr {
		protoStream = pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDERR
	}
	return &pluginv1.ExecutionOutputChunk{Stream: protoStream, Data: data}
}
