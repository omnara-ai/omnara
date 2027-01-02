//go:build integration

package executionstore_test

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCanceledToolReplayTracksRuntimeRelease(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "cancel-tool-replay")
	ids := createToolCallBatchForProcessTest(t, ctx, f, "cancel-tool-replay", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("last", "list_processes"),
	})
	input := executionstore.ExecuteToolCallInput{ProjectID: testProjectID, AgentID: f.AgentID,
		RootAgentID: f.AgentID, RuntimeLockID: f.Lock.ID, ToolCallID: ids[0]}
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		`SELECT model_output_id FROM tool_calls WHERE id=$1`, input.ToolCallID).Scan(&input.BatchOutputID))

	// Cancellation wins after dispatch planning but before the async start.
	_, err := f.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, f.UserID),
	})
	require.NoError(t, err)
	// A racing synchronous dispatch has a different outcome. A canceled
	// worker should stop normally, without backing off unrelated claims.
	input.ResolveRecorded = true
	input.ObservedState = executionstore.ToolCallStateReady
	_, err = f.Store.Execution().ExecuteToolCall(ctx, input,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
				Outcome:            executionstore.ToolResultOutcomeSucceeded,
				ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
			}), nil
		})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)

	checkReplay := func(want executionstore.StepDisposition) {
		t.Helper()
		result, err := f.Store.Execution().ExecuteToolCall(ctx, input,
			func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				return executionstore.StartToolCallAsync(), nil
			})
		require.NoError(t, err)
		require.False(t, result.Applied)
		require.Equal(t, executionstore.ToolCallDispositionCompleted, result.Disposition)
		require.Equal(t, want, result.StepDisposition)
	}
	checkReplay(executionstore.StepRetained)
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	checkReplay(executionstore.StepFinished)
}
