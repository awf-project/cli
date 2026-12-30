package workflow

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPersistenceSnapshotRetainsResumeDataWithoutMutatingLiveContext(t *testing.T) {
	const canary = "PRIVATE_BUSINESS_DATA"
	const modelCanary = "claude-sonnet-4-5"
	live := NewExecutionContext("run-id", "workflow-name")
	live.PackName = "pack-name"
	live.Inputs["ordinary-key"] = canary
	live.Env["ordinary-key"] = canary
	live.CurrentLoop = &LoopContext{Item: canary, Parent: &LoopContext{Item: canary}}
	live.CallStack = []string{"parent", "workflow-name"}
	live.SetStepState("work", StepState{Name: "work", Status: StatusCompleted, Error: canary, Output: canary, Stderr: canary, Response: map[string]any{"value": canary}, JSON: canary, Data: map[string]any{"value": canary}, Conversation: &ConversationState{SessionID: canary}, Model: modelCanary, DisplayOutput: canary, OutputPath: canary, StderrPath: canary})
	require.NoError(t, live.BeginInitialHistoryAttempt("attempt-id"))
	snapshot := live.PersistenceSnapshot()
	data, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.Contains(t, string(data), canary)
	var restored ExecutionContext
	require.NoError(t, json.Unmarshal(data, &restored))
	require.Equal(t, live.Inputs, restored.Inputs)
	require.Equal(t, live.Env, restored.Env)
	require.Equal(t, live.CurrentLoop, restored.CurrentLoop)
	require.Equal(t, live.CallStack, restored.CallStack)
	require.Equal(t, "pack-name", restored.PackName)
	state := restored.States["work"]
	require.Equal(t, canary, state.Output)
	require.Equal(t, canary, state.Stderr)
	require.Equal(t, live.States["work"].Response, state.Response)
	require.Equal(t, live.States["work"].JSON, state.JSON)
	require.Equal(t, live.States["work"].Data, state.Data)
	require.Equal(t, live.States["work"].Conversation, state.Conversation)
	require.Equal(t, modelCanary, state.Model)
	require.Equal(t, canary, state.OutputPath)
	require.Equal(t, canary, state.StderrPath)
	require.Empty(t, state.DisplayOutput)
	require.Equal(t, "step execution failed", state.Error)
	require.Equal(t, canary, live.States["work"].Error)
	require.Equal(t, "attempt-id", snapshot.HistoryRecordID)
	require.Equal(t, StatusCompleted, snapshot.States["work"].Status)
	require.Equal(t, canary, live.Inputs["ordinary-key"])
	require.Equal(t, canary, live.States["work"].Output)
	snapshot.Inputs["ordinary-key"] = "changed"
	snapshot.Env["ordinary-key"] = "changed"
	snapshot.CallStack[0] = "changed"
	snapshotState := snapshot.States["work"]
	snapshotState.Model = "changed"
	snapshot.States["work"] = snapshotState
	require.Equal(t, canary, live.Inputs["ordinary-key"])
	require.Equal(t, canary, live.Env["ordinary-key"])
	require.Equal(t, "parent", live.CallStack[0])
	require.Equal(t, modelCanary, live.States["work"].Model)
	snapshot.States["other"] = StepState{}
	require.NotContains(t, live.States, "other")

	var legacy ExecutionContext
	require.NoError(t, json.Unmarshal([]byte(`{"States":{"work":{"Name":"work"}}}`), &legacy))
	require.Empty(t, legacy.States["work"].Model)
}

func TestPersistenceSnapshotAllowsOnlyExactGitHubReadDiagnostics(t *testing.T) {
	for _, operation := range []string{"github.get_issue", "github.get_pr", "github.list_comments"} {
		t.Run(operation, func(t *testing.T) {
			message := operation + ": failed to decode gh response"
			live := NewExecutionContext("run", "reads")
			live.SetStepState("read", StepState{Status: StatusFailed, Error: message})
			live.SetStepState("payload", StepState{Status: StatusFailed, Error: message + ": PRIVATE"})
			live.SetStepState("argument", StepState{Status: StatusFailed, Error: "PRIVATE " + message})

			snapshot := live.PersistenceSnapshot().PersistenceSnapshot()
			require.Equal(t, message, snapshot.States["read"].Error)
			require.Equal(t, "step execution failed", snapshot.States["payload"].Error)
			require.Equal(t, "step execution failed", snapshot.States["argument"].Error)
		})
	}
}

func TestPersistenceSnapshotRedactsUncertainWriteErrors(t *testing.T) {
	live := NewExecutionContext("run", "writes")
	for name, marker := range map[string]any{"uncertain": true, "confirmed": false, "text": "true", "null": nil} {
		live.SetStepState(name, StepState{
			Status: StatusFailed, Error: "PRIVATE",
			Response: map[string]any{"write_outcome_unknown": marker},
		})
	}
	saved := live.PersistenceSnapshot().PersistenceSnapshot()
	require.Equal(t, "verify the write outcome before retrying", saved.States["uncertain"].Error)
	require.Equal(t, true, saved.States["uncertain"].Response["write_outcome_unknown"])
	for _, name := range []string{"confirmed", "text", "null"} {
		require.Equal(t, "step execution failed", saved.States[name].Error)
	}
	require.Equal(t, "PRIVATE", live.States["uncertain"].Error)
}
