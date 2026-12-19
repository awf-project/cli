package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"

	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ExecutionClient combines the optional streaming RPCs with the legacy
// operation and custom-step clients on the same connection.
type ExecutionClient struct {
	pluginv1.OperationServiceClient
	pluginv1.StepTypeServiceClient
	pluginv1.ExecutionStreamServiceClient
}

// NewExecutionClient binds the execution services to a plugin connection.
func NewExecutionClient(conn grpc.ClientConnInterface) *ExecutionClient {
	return &ExecutionClient{
		OperationServiceClient:       pluginv1.NewOperationServiceClient(conn),
		StepTypeServiceClient:        pluginv1.NewStepTypeServiceClient(conn),
		ExecutionStreamServiceClient: pluginv1.NewExecutionStreamServiceClient(conn),
	}
}

// ExecuteOperation runs a remote operation, requesting live output when a writer is supplied.
func ExecuteOperation(ctx context.Context, client pluginv1.OperationServiceClient, req *pluginv1.ExecuteRequest, stdout, stderr io.Writer) (*pluginv1.ExecuteResponse, error) {
	streaming, ok := client.(interface {
		ExecuteStream(context.Context, *pluginv1.ExecuteRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStreamResponse], error)
	})
	if !ok {
		result, err := client.Execute(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("execute operation: %w", err)
		}
		return result, nil
	}
	return executeWithOutput(ctx, stdout, stderr, func(ctx context.Context) (grpc.ServerStreamingClient[pluginv1.ExecuteStreamResponse], error) {
		return streaming.ExecuteStream(ctx, req)
	}, func() (*pluginv1.ExecuteResponse, error) { return client.Execute(ctx, req) })
}

// ExecuteStepType runs a remote custom step, requesting live output when a writer is supplied.
func ExecuteStepType(ctx context.Context, client pluginv1.StepTypeServiceClient, req *pluginv1.ExecuteStepRequest, stdout, stderr io.Writer) (*pluginv1.ExecuteStepResponse, error) {
	streaming, ok := client.(interface {
		ExecuteStepStream(context.Context, *pluginv1.ExecuteStepRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pluginv1.ExecuteStepStreamResponse], error)
	})
	if !ok {
		result, err := client.ExecuteStep(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("execute custom step: %w", err)
		}
		return result, nil
	}
	return executeWithOutput(ctx, stdout, stderr, func(ctx context.Context) (grpc.ServerStreamingClient[pluginv1.ExecuteStepStreamResponse], error) {
		return streaming.ExecuteStepStream(ctx, req)
	}, func() (*pluginv1.ExecuteStepResponse, error) { return client.ExecuteStep(ctx, req) })
}

type executionStreamMessage[R any] interface {
	GetOutput() *pluginv1.ExecutionOutputChunk
	GetResult() *R
}

func executeWithOutput[R any, M any, P interface {
	*M
	executionStreamMessage[R]
}](ctx context.Context, stdout, stderr io.Writer, open func(context.Context) (grpc.ServerStreamingClient[M], error), unary func() (*R, error)) (*R, error) {
	if stdout == nil && stderr == nil {
		return unary()
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := open(streamCtx)
	if err != nil {
		return nil, fmt.Errorf("start execution stream: %w", err)
	}
	for first := true; ; first = false {
		message, err := stream.Recv()
		if err != nil {
			if first && status.Code(err) == codes.Unimplemented {
				cancel()
				return unary()
			}
			if errors.Is(err, io.EOF) {
				return nil, errors.New("execution stream ended without a result")
			}
			return nil, fmt.Errorf("receive execution stream: %w", err)
		}
		if output := P(message).GetOutput(); output != nil {
			if err := writeExecutionOutput(stdout, stderr, output); err != nil {
				return nil, fmt.Errorf("write execution output: %w", err)
			}
			continue
		}
		if result := P(message).GetResult(); result != nil {
			return result, nil
		}
		return nil, errors.New("execution stream returned an empty message")
	}
}

func writeExecutionOutput(stdout, stderr io.Writer, output *pluginv1.ExecutionOutputChunk) error {
	if output == nil {
		return nil
	}
	if len(output.Data) > MaxExecutionOutputChunkSize {
		return fmt.Errorf("execution output chunk exceeds %d bytes", MaxExecutionOutputChunkSize)
	}
	var writer io.Writer
	switch output.Stream {
	case pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDOUT:
		writer = stdout
	case pluginv1.ExecutionOutputStream_EXECUTION_OUTPUT_STREAM_STDERR:
		writer = stderr
	default:
		return fmt.Errorf("unknown execution output stream %d", output.Stream)
	}
	if writer == nil {
		return nil
	}
	n, err := writer.Write(output.Data)
	if err != nil {
		return fmt.Errorf("write output chunk: %w", err)
	}
	if n != len(output.Data) {
		return io.ErrShortWrite
	}
	return nil
}
