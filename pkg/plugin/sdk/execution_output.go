package sdk

import "context"

// ExecutionOutputStream identifies stdout or stderr for an execution chunk.
type ExecutionOutputStream uint8

const (
	ExecutionOutputStreamStdout ExecutionOutputStream = iota + 1
	ExecutionOutputStreamStderr
)

// ExecutionOutput carries a fragment of stdout or stderr. Data is borrowed
// for the duration of the writer call and can be reused after it returns.
type ExecutionOutput struct {
	Stream ExecutionOutputStream
	Data   []byte
}

// ExecutionOutputWriter sends output synchronously. Finish all calls before
// returning from the streaming handler. Transport failures are reported by
// the streaming RPC.
type ExecutionOutputWriter func(ExecutionOutput)

// MaxExecutionOutputChunkSize limits each output message on the plugin transport.
const MaxExecutionOutputChunkSize = 64 * 1024

// StreamingOperationProvider optionally adds live output to an operation
// provider. The unary operation handler remains available to older hosts.
type StreamingOperationProvider interface {
	HandleOperationStream(context.Context, string, map[string]any, ExecutionOutputWriter) (*OperationResult, error)
}

// StreamingStepTypeHandler optionally adds live output to a custom step
// handler. The unary step handler remains available to older hosts.
type StreamingStepTypeHandler interface {
	ExecuteStepStream(context.Context, StepExecuteRequest, ExecutionOutputWriter) (StepExecuteResult, error)
}
