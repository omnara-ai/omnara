//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

func TestConfigOnlyTurnDoesNotBecomeContinuationSeed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "config_only_not_seed")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	_, err := fixture.Store.pool.Exec(ctx,
		`INSERT INTO agent_wakeups(agent_id,ready_at,updated_at) VALUES($1,statement_timestamp(),statement_timestamp())`,
		fixture.AgentID)
	require.NoError(t, err)
	claim, handled, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "reconcile stale config-only wakeup")
	require.True(t, handled, "stale config-only wakeup claim = %+v", claim)
	require.Equal(t, executionstore.AgentWorkNone, claim.Kind, "stale config-only wakeup claim = %+v", claim)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID),
		"config-only wakeups after claim reconciliation")
}

func TestCompletedToolResultWakeupClearsAfterLaterModelOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "completed_tool_result_frontier")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "completed_tool_result_frontier", "read_process")
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	agent, err := fixture.Store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load agent for continuation context")
	var openingInputID uuid.UUID
	if err := fixture.Store.pool.QueryRow(
		ctx,
		`SELECT event.agent_input_id FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND event.is_opening_event ORDER BY event.sequence LIMIT 1`,
		testProjectID, fixture.AgentID, turnID,
	).
		Scan(&openingInputID); err != nil {
		t.Fatalf("load opening input for continuation context: %v", err)
	}
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		RuntimeLockID:      fixture.Lock.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
	})
	require.NoError(t, err, "complete tool call")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release runtime lock")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 1, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "completed-tool-result wakeups")
	require.NoError(t, fixture.Store.Execution().DeleteAgentWakeup(ctx, testProjectID, fixture.AgentID),
		"consume completed-tool-result wakeup")
	recoveryNow := time.Now().UTC().Add(time.Second)
	continuationLock, err := fixture.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime for continuation context")
	continuationFixture := fixture
	continuationFixture.Lock = continuationLock
	continuationWatermark, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load continuation watermark")
	continuationContext := claimNormalContextAtFrontierTest(t, ctx, continuationFixture, []uuid.UUID{openingInputID},
		agent.CurrentConfigID, continuationWatermark, recoveryNow.Add(250*time.Millisecond))
	createModelOutputEventForTurnTest(t, ctx, continuationFixture, turnID, continuationContext.ID,
		"completed_tool_result_continuation", "end_turn", "resp_completed_tool_result_continuation",
		recoveryNow.Add(500*time.Millisecond))
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		continuationLock.ID), "release runtime for continuation context")
	if turn,
		err := currentContinuableTurnForTest(ctx, fixture.Store, testProjectID, fixture.AgentID); err == nil {
		t.Fatalf("current continuable turn after continuation output = %+v, want none", turn)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("load current continuable turn after continuation output: %v", err)
	}
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "wakeups after continuation output")
}

func TestRuntimeReleaseCreatesWakeupForPendingToolPermission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "release_pending_tool_permission")
	toolCallID := createToolCallForProcessTestWithPermission(t, ctx, fixture, "release_pending_tool_permission",
		"read_process", false)
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release runtime lock")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)

	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim pending permission work")
	if !found || claim.Kind != executionstore.AgentWorkTool || claim.Tool.TurnID != turnID {
		t.Fatalf("claim = %+v found=%v, want tool authorization work in turn %s", claim, found, turnID)
	}
}

func TestResolvedInteractionCreatesWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "resolved_interaction_wakeup")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "resolved_interaction_wakeup", "ask_question")
	interaction := createQuestionInteractionForTest(t, ctx, fixture, toolCallID)
	questionToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get question tool call")
	require.Equal(t, executionstore.ToolCallStateWaiting, questionToolCall.State,
		"ask_question tool call state after question interaction")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release runtime lock")
	_, err = fixture.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  testProjectID,
		AgentID:    fixture.AgentID,
		ID:         interaction.ID,
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{OptionIndices: []int{0}}}},
		Actor:      mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "resolve question interaction")
	resolvedToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get resolved question tool call")
	require.Equal(t, executionstore.ToolCallState("completed"), resolvedToolCall.State,
		"ask_question tool call after resolving question = state")
	require.NotNil(t, resolvedToolCall.CompletedAt, "ask_question tool call after resolving question = state")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 1, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "resolved-interaction wakeups")
}

func TestClaimNextAgentWorkStartsNewTurnAfterCanceledInteraction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "claim_ignores_stopped_open_interaction")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "claim_ignores_stopped_open_interaction",
		"ask_question")
	interaction := createQuestionInteractionForTest(t, ctx, fixture, toolCallID)
	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel agent")
	require.NotEqual(t, uuid.Nil, cancelResult.Event.ID, "cancel event = %+v", cancelResult.Event)
	require.True(t, cancelResult.Affected, "cancel event = %+v", cancelResult.Event)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release canceled runtime lock")
	closedInteraction, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
		interaction.ID)
	if err != nil || !found || closedInteraction.State != executionstore.AgentInteractionStateCanceled {
		t.Fatalf("canceled interaction = %+v found=%v err=%v", closedInteraction, found, err)
	}
	if turn,
		err := currentContinuableTurnForTest(ctx, fixture.Store, testProjectID, fixture.AgentID); err == nil {
		t.Fatalf("canceled interaction turn remained continuable: %+v", turn)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("load current continuable turn after cancellation: %v", err)
	}
	_, err = fixture.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID:  testProjectID,
		AgentID:    fixture.AgentID,
		ID:         interaction.ID,
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{OptionIndices: []int{0}}}},
		Actor:      mustOmnaraActorParams(t, fixture.UserID),
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "resolve canceled interaction error")
	var responseInputs int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::int
FROM agent_inputs
WHERE project_id = $1
  AND agent_id = $2
  AND input_kind = 'interaction_response'
  AND target_interaction_id = $3
`, testProjectID, fixture.AgentID, interaction.ID).Scan(&responseInputs), "count stopped interaction response inputs")
	require.Equal(t, 0, responseInputs, "stopped interaction response inputs")
	var responseEvents int
	if err := fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::int
FROM agent_events event
JOIN agent_inputs input ON input.agent_id = event.agent_id
  AND input.id = event.agent_input_id
WHERE input.project_id = $1
  AND event.agent_id = $2
  AND event.turn_id = $3
  AND input.input_kind = 'interaction_response'
  AND input.target_interaction_id = $4
`, testProjectID, fixture.AgentID, interaction.TurnID, interaction.ID).Scan(&responseEvents); err != nil {
		t.Fatalf("count stopped interaction response events: %v", err)
	}
	require.Equal(t, 0, responseEvents, "stopped interaction response events")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"next queued input"}]`),
		DeliveryMode:   "queued",
		IdempotencyKey: "claim-ignores-stopped-open-interaction-input",
	})
	require.NoError(t, err, "create next queued input")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim next work")
	require.True(t, found, "claim found claim=%+v, want new executable turn for input %s", claim, input.ID)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind,
		"claim found claim=%+v, want new executable turn for input %s", claim, input.ID)
	require.True(t, claimedOpeningInputIDsEqual(claim, input.ID),
		"claim found claim=%+v, want new executable turn for input %s", claim, input.ID)
	require.NotEqual(t, interaction.TurnID, claim.Model.TurnID,
		"claim found claim=%+v, want new executable turn for input %s", claim, input.ID)
}

func TestPermissionApprovalReturnsToolCallToPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "permission_approval_pending")
	createAgentEventWebhook(t, fixture, nil)
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	toolCallID := createToolCallForProcessTestWithPermission(t, ctx, fixture, "permission_approval_pending",
		"run_command", false)
	interaction := createPermissionInteractionForTest(t, ctx, fixture, toolCallID,
		permissionRequestForStorageTest(t, "run_command"))
	waiting, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get waiting tool call")
	require.Equal(t, executionstore.ToolCallStateAwaitingPermission, waiting.State,
		"tool execution after permission prompt state")
	_, err = fixture.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ID:        interaction.ID,
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{
			OptionIndices: []int{toolpermission.AllowOptionIndex},
		}}},
		Actor: mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "resolve permission interaction")
	allowed, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get allowed tool call")
	require.Equal(t, executionstore.ToolCallStateReady, allowed.State, "tool execution after permission allow state")
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "owned agent has")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID))
	require.Equal(t, 1, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "permission approval wakeups")
	states := publisher.toolCallStates(toolCallID)
	assertWebhookToolStates(t, fixture, toolCallID, states)
	if len(states) != 3 ||
		states[0] != string(executionstore.ToolCallStateAwaitingAuthorization) ||
		states[1] != string(executionstore.ToolCallStateAwaitingPermission) ||
		states[2] != string(executionstore.ToolCallStateReady) {
		t.Fatalf("permission tool call update states = %v, want authorization, permission, then ready", states)
	}
}

func TestPromotingQueuedInputDuringRetryBackoffAdvancesWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, queuedInput, retryAt := retryBackoffWithQueuedInput(t, ctx, "promote_queued_during_retry")
	promotionStartedAt := databaseStatementTime(t, ctx, fixture.Store)
	require.NoError(t, fixture.Store.Execution().PromoteQueuedInputToSteering(
		ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			InputID:   queuedInput.ID,
		},
	), "promote queued input during retry backoff")
	promotionFinishedAt := databaseStatementTime(t, ctx, fixture.Store)
	if readyAt := agentWakeupReadyAt(
		t, ctx, fixture.Store, fixture.AgentID,
	); readyAt.Before(promotionStartedAt) || readyAt.After(promotionFinishedAt) || !readyAt.Before(retryAt) {
		t.Fatalf("promoted steering wakeup = %s, want database time in [%s, %s] before retry %s", readyAt,
			promotionStartedAt, promotionFinishedAt, retryAt)
	}
}

func TestCancelQueuedInputDuringRetryBackoffPreservesWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, queuedInput, retryAt := retryBackoffWithQueuedInput(t, ctx, "cancel_queued_during_retry")
	require.NoError(t, fixture.Store.Execution().CancelQueuedBacklogInput(
		ctx,
		executionstore.CancelQueuedBacklogInputInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			InputID:   queuedInput.ID,
		},
	), "cancel queued input during retry backoff")
	readyAt := agentWakeupReadyAt(t, ctx, fixture.Store, fixture.AgentID)
	require.True(t, readyAt.Equal(retryAt), "retry wakeup after queued input cancel = %s, want %s", readyAt, retryAt)
}

func TestCancelDuringRetryBackoffAdvancesQueuedBacklogWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, _ := retryBackoffWithQueuedInput(t, ctx, "cancel_retry_with_backlog")
	result, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel backed-off turn with queued backlog")
	require.True(t, result.Affected, "cancel result = %+v, want affected turn", result)
	cancelFinishedAt := databaseStatementTime(t, ctx, fixture.Store)
	readyAt := agentWakeupReadyAt(t, ctx, fixture.Store, fixture.AgentID)
	require.False(t, readyAt.Before(result.Event.At),
		"queued backlog wakeup after cancel = %s, want database time in [%s, %s]", readyAt, result.Event.At, cancelFinishedAt)
	require.False(t, readyAt.After(cancelFinishedAt),
		"queued backlog wakeup after cancel = %s, want database time in [%s, %s]", readyAt, result.Event.At, cancelFinishedAt)
}
