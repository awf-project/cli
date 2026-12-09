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

func (r *recordingExecutor) RunWithEnv(_ context.Context, _, workingDir string, _ map[string]string, _, _ io.Writer, _ ...string) ([]byte, []byte, error) {
	r.dir = workingDir
	return []byte(nil), nil, nil
}

func (r *recordingExecutor) Start(context.Context, string, ...string) (ports.CLIProcess, error) {
	return nil, nil
}

// The step's resolved working directory reaches the child process of every CLI
// provider, so a tool that resolves its project from the working directory
// (claude, opencode) sees the checkout, its instructions and its skills.
func TestCLIProviders_ExecuteRunInTheStepWorkingDir(t *testing.T) {
	providers := map[string]func(ports.CLIExecutor) ports.AgentProvider{
		"claude": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewClaudeProviderWithOptions(WithClaudeExecutor(e))
		},
		"opencode": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewOpenCodeProviderWithOptions(WithOpenCodeExecutor(e))
		},
		"codex": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewCodexProviderWithOptions(WithCodexExecutor(e))
		},
		"gemini": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewGeminiProviderWithOptions(WithGeminiExecutor(e))
		},
		"copilot": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewCopilotProviderWithOptions(WithCopilotExecutor(e))
		},
		"vibe": func(e ports.CLIExecutor) ports.AgentProvider {
			return NewMistralVibeProviderWithOptions(WithMistralVibeExecutor(e))
		},
	}
	for name, build := range providers {
		t.Run(name, func(t *testing.T) {
			recorder := &recordingExecutor{}
			options := map[string]any{workflow.WorkingDirKey: "/checkout"}
			// The CLI output is empty, so a provider may report an error after the run; only the directory matters.
			_, _ = build(recorder).Execute(context.Background(), "review this", options, io.Discard, io.Discard)
			if recorder.dir != "/checkout" {
				t.Fatalf("child working directory %q, want %q", recorder.dir, "/checkout")
			}
		})
	}
}
