package cli

import (
	"context"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/agents"
	"github.com/awf-project/cli/internal/infrastructure/workflowpkg"
	testmocks "github.com/awf-project/cli/internal/testutil/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type availableHTTPTestProvider struct {
	*agents.MockProvider
}

func (*availableHTTPTestProvider) Preflight(context.Context, map[string]any) error {
	return nil
}

func TestHTTPSessionInputCapabilityRejectsUnboundRead(t *testing.T) {
	type readResult struct {
		value string
		err   error
	}

	capability := &httpSessionInputCapability{}
	resultCh := make(chan readResult, 1)
	go func() {
		value, err := capability.ReadInput(context.Background())
		resultCh <- readResult{value: value, err: err}
	}()

	select {
	case result := <-resultCh:
		assert.Empty(t, result.value)
		assert.ErrorIs(t, result.err, errHTTPSessionInputUnbound)
	case <-time.After(time.Second):
		t.Fatal("unbound HTTP session input read blocked")
	}

	require.NoError(t, capability.PreflightInput(context.Background()))
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := capability.PreflightInput(canceledCtx)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestHTTPFacadeValidatesSessionBackedConversationInput(t *testing.T) {
	const providerName = "http-session-test"
	wf := &workflow.Workflow{
		Name:    "session-backed-conversation",
		Initial: "chat",
		Steps: map[string]*workflow.Step{
			"chat": {
				Name:      "chat",
				Type:      workflow.StepTypeAgent,
				OnSuccess: "done",
				Agent: &workflow.AgentConfig{
					Provider: providerName,
					Mode:     "conversation",
					Prompt:   "hello",
				},
			},
			"done": {
				Name:   "done",
				Type:   workflow.StepTypeTerminal,
				Status: workflow.TerminalSuccess,
			},
		},
	}

	repo := testmocks.NewMockWorkflowRepository()
	repo.AddWorkflow(wf.Name, wf)
	setup := application.NewExecutionSetup(
		repo,
		testmocks.NewMockStateStore(),
		testmocks.NewMockCommandExecutor(),
		testmocks.NewMockLogger(),
	)
	result, err := setup.Build(context.Background())
	require.NoError(t, err)
	t.Cleanup(result.Cleanup)

	providerRegistry := agents.NewAgentRegistry()
	require.NoError(t, providerRegistry.Register(&availableHTTPTestProvider{
		MockProvider: agents.NewMockProvider(providerName),
	}))
	result.WorkflowSvc.SetAgentRegistry(providerRegistry)

	err = result.WorkflowSvc.ValidateLoadedWorkflow(
		context.Background(), wf, wf.Name, ports.ValidateOptions{},
	)
	var missingInput *domainerrors.StructuredError
	require.ErrorAs(t, err, &missingInput)
	assert.Equal(t, "interactive_input_required", missingInput.Details["reason"])

	facade := buildHTTPFacade(
		result,
		repo,
		testmocks.NewMockHistoryStore(),
		t.TempDir(),
		application.NewSessionRegistry(),
		workflowpkg.NewPackDiscovererAdapter(nil),
	)
	report, err := facade.Validate(context.Background(), ports.RunRequest{Identifier: wf.Name})
	require.NoError(t, err)
	assert.True(t, report.Valid)
	assert.Empty(t, report.Errors)
}

var _ ports.AgentPreflighter = (*availableHTTPTestProvider)(nil)
