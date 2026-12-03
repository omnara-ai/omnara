//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestRunnableToolWinsOverBlockedSibling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runnable_tool_with_blocked_sibling")
	blockedSibling := builtInProcessToolCallBatchItem("blocked_sibling", "run_command")
	blockedSibling.Allowed = false
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "runnable_tool_with_blocked_sibling",
		[]processToolCallBatchItem{builtInProcessToolCallBatchItem("runnable_sibling", "read_process"), blockedSibling})
	createPermissionInteractionForTest(t, ctx, fixture, toolCallIDs[1],
		permissionRequestForStorageTest(t, "run_command"))
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release tool-producing runtime")

	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim runnable sibling")
	require.True(t, found, "claimed work = %+v", work)
	require.Equal(t, executionstore.AgentWorkTool, work.Kind, "claimed work = %+v", work)
	blocked, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallIDs[1])
	require.NoError(t, err, "load blocked sibling")
	require.Equal(t, executionstore.ToolCallStateAwaitingPermission, blocked.State, "blocked sibling state")
}

func TestSteeringWaitsForPendingToolObligation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "steering_waits_for_pending_tool")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "steering_waits_for_pending_tool", "read_process")
	modelContextID := modelContextIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release tool-producing runtime")

	steering, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"use the new destination next"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "steering-waits-for-pending-tool",
		},
	)
	require.NoError(t, err, "create steering input")

	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim pending tool obligation")
	require.True(t, found, "claimed work = %+v", work)
	require.Equal(t, executionstore.AgentWorkTool, work.Kind, "claimed work = %+v", work)
	require.Equal(t, turnID, work.Tool.TurnID, "claimed work = %+v", work)
	require.Equal(t, modelContextID, work.Tool.ModelCallContextID, "claimed work = %+v", work)
	require.Equal(t, uuid.Nil, work.Model.AdmittedInputTurn.Turn.ID, "claimed work = %+v", work)

	var pendingTool, waitingSteering int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT
  count(*) FILTER (
    WHERE tool_call.id = $3
      AND tool_call.state = 'ready'
  )::int,
  (SELECT count(*)::int
   FROM agent_inputs input
   WHERE input.project_id = $1
     AND input.agent_id = $2
     AND input.id = $4
     AND input.state = 'received'
     AND input.admitted_event_id IS NULL)
FROM tool_call_read_projection tool_call
WHERE tool_call.project_id = $1
  AND tool_call.agent_id = $2
`, testProjectID, fixture.AgentID, toolCallID, steering.ID).Scan(&pendingTool,
		&waitingSteering), "read pending obligation and waiting steering")
	require.Equal(t, 1, pendingTool, "pending tool")
	require.Equal(t, 1, waitingSteering, "pending tool")
}

func TestIdempotentSteeringReplayDoesNotCancelOpenInteraction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "idempotent_steering_preserves_interaction")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "idempotent_steering_preserves_interaction",
		"ask_question")
	interaction := createQuestionInteractionForTest(t, ctx, fixture, toolCallID)
	create := executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"wait for the answer"}]`),
		DeliveryMode:   executionstore.DeliveryModeSteering,
		IdempotencyKey: "idempotent-steering-preserves-interaction",
	}
	first, _, created, err := fixture.Store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "create steering input")
	require.True(t, created, "create steering input")
	create.CancelOpenInteractions = true
	replayed, _, created, err := fixture.Store.Execution().CreateAgentContentInput(ctx, create)
	if err != nil || created || replayed.ID != first.ID {
		t.Fatalf("replay steering input = %+v created=%v err=%v", replayed, created, err)
	}
	preserved, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
		interaction.ID)
	require.NoError(t, err, "load interaction after replay")
	if !found || preserved.State != executionstore.AgentInteractionStateOpen || preserved.ResolvedByInputID != uuid.Nil {
		t.Fatalf("interaction after replay = %+v found=%v, want open", preserved, found)
	}
}

func TestPromoteQueuedInputPreservesOpenInteractionsByDefault(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "promotion_preserves_interaction")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "promotion_preserves_interaction", "ask_question")
	interaction := createQuestionInteractionForTest(t, ctx, fixture, toolCallID)
	queued, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"steer after the answer"}]`),
			IdempotencyKey: "promotion-preserves-interaction",
		},
	)
	require.NoError(t, err, "create queued input")
	require.NoError(t, fixture.Store.Execution().PromoteQueuedInputToSteering(
		ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			InputID:   queued.ID,
		},
	), "promote queued input")
	preserved, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
		interaction.ID)
	require.NoError(t, err, "load interaction after promotion")
	if !found || preserved.State != executionstore.AgentInteractionStateOpen || preserved.ResolvedByInputID != uuid.Nil {
		t.Fatalf("interaction after promotion = %+v found=%v, want open", preserved, found)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load question tool call after promotion")
	require.Equal(t, executionstore.ToolCallStateWaiting, toolCall.State, "question tool call after promotion")
}

func TestPromoteQueuedInputCanCancelCurrentTurnInteractions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "promotion_cancels_interactions")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"promotion_cancels_interactions",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("promotion_question_one", "ask_question"),
			builtInProcessToolCallBatchItem("promotion_question_two", "ask_question"),
			builtInProcessToolCallBatchItem("promotion_unrelated_tool", "read_process"),
		},
	)
	interactions := []executionstore.AgentInteractionRecord{
		createQuestionInteractionForTest(t, ctx, fixture, toolCallIDs[0]),
		createQuestionInteractionForTest(t, ctx, fixture, toolCallIDs[1]),
	}
	queued, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"continue without the questions"}]`),
			IdempotencyKey: "promotion-cancels-interactions",
		},
	)
	require.NoError(t, err, "create queued input")
	require.NoError(t, fixture.Store.Execution().PromoteQueuedInputToSteering(
		ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID:              testProjectID,
			AgentID:                fixture.AgentID,
			InputID:                queued.ID,
			CancelOpenInteractions: true,
		},
	), "promote queued input with interaction cancellation")
	for _, interaction := range interactions {
		canceled, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
			interaction.ID)
		require.NoError(t, err, "load canceled interaction %s", interaction.ID)
		require.True(t, found, "interaction %s after promotion = %+v", interaction.ID, canceled)
		require.Equal(t, executionstore.AgentInteractionStateCanceled, canceled.State, "interaction %s after promotion = %+v",
			interaction.ID, canceled)
		require.Equal(t, queued.ID, canceled.ResolvedByInputID, "interaction %s after promotion = %+v", interaction.ID,
			canceled)
		toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID,
			interaction.ToolCallID)
		require.NoError(t, err, "load canceled interaction tool call %s", interaction.ToolCallID)
		require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "tool call %s", toolCall.ID)
		require.Equal(t, executionstore.ToolResultOutcomeCanceled, toolCall.Outcome, "tool call %s", toolCall.ID)
	}
	unrelated, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallIDs[2])
	require.NoError(t, err, "load unrelated sibling tool call")
	require.Equal(t, executionstore.ToolCallStateReady, unrelated.State, "unrelated sibling after promotion = state")
	require.Empty(t, unrelated.Outcome, "unrelated sibling after promotion = state")
}
