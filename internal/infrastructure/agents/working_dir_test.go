package agents

import (
	"context"
	"io"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
)

// recordingExecutor keeps the working directory the provider asked for.
type recordingExecutor struct {
	dir string
}

func (r *recordingExecutor) Run(context.Context, string, io.Writer, io.Writer, ...string) ([]byte, []byte, error) {
	return []byte(nil), nil, nil
}

func (r *recordingExecutor) RunWithEnv(_ context.Context, _ string, workingDir string, _ map[string]string, _ io.Writer, _ io.Writer, _ ...string) ([]byte, []byte, error) {
	r.dir = workingDir
	return []byte(nil), nil, nil
}

func (r *recordingExecutor) Start(context.Context, string, ...string) (ports.CLIProcess, error) {
	return nil, nil
}

// The step's resolved working directory reaches the child process, so a provider
// that resolves its project from the working directory (opencode) sees the
// checkout and its skills.
func TestOpenCodeProvider_ExecuteRunsInTheStepWorkingDir(t *testing.T) {
	recorder := &recordingExecutor{}
	provider := NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(recorder))

	options := map[string]any{workflow.WorkingDirKey: "/checkout"}
	if _, err := provider.Execute(context.Background(), "review this", options, io.Discard, io.Discard); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if recorder.dir != "/checkout" {
		t.Fatalf("child working directory %q, want %q", recorder.dir, "/checkout")
	}
}
