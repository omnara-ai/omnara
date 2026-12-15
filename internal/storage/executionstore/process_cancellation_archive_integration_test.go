//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestCancelAgentOrdersCancelBeforeCanceledToolResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_orders_cause_before_effect")

	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_orders_cause_before_effect", "run_command")

	fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)

	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel agent")
	require.True(t, cancelResult.Affected, "cancel should report affected")

	var toolResultSequence int64
	err = fixture.Store.pool.QueryRow(ctx, `
SELECT event.sequence
FROM agent_events event
JOIN tool_call_results result ON result.agent_id = event.agent_id
  AND result.id = event.tool_call_result_id
JOIN tool_call_read_projection tool_call
  ON tool_call.agent_id = result.agent_id
 AND tool_call.id = result.tool_call_id
WHERE tool_call.project_id = $1
  AND event.agent_id = $2
  AND result.tool_call_id = $3
  AND event.event_kind = 'tool_result'
`, testProjectID, fixture.AgentID, toolCallID).Scan(&toolResultSequence)
	require.NoError(t, err, "load canceled tool result event sequence")
	require.Less(t, cancelResult.Event.Sequence, toolResultSequence, "cancel sequence")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	var latestEventID uuid.UUID
	err = fixture.Store.pool.QueryRow(ctx, `
SELECT turn.latest_event_id
FROM agent_turns turn
JOIN agents agent ON agent.id = turn.agent_id
WHERE agent.project_id = $1 AND turn.agent_id = $2 AND turn.id = $3
`, testProjectID, fixture.AgentID, toolCall.TurnID).Scan(&latestEventID)
	require.NoError(t, err, "load latest turn event")
	require.NotEqual(t, cancelResult.Event.ID, latestEventID,
		"latest turn event should track canceled tool fallout, not rely on cancel being last")

	repeatedCancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "repeat cancel after fallout")
	require.Equal(t, uuid.Nil, repeatedCancelResult.Event.ID, "repeat cancel after tool-result fallout = event %+v",
		repeatedCancelResult.Event)
	require.True(t, repeatedCancelResult.RuntimeCancelRequested, "repeat cancel after tool-result fallout = event %+v",
		repeatedCancelResult.Event)
	require.False(t, repeatedCancelResult.Affected, "repeat cancel after tool-result fallout = event %+v",
		repeatedCancelResult.Event)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release canceled runtime lock")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID),
		"wakeups after canceled runtime release")
}

func TestCancelAgentNoOpsTerminalTurnWithUncanceledRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_terminal_turn_live_runtime")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"finish"}]`),
		IdempotencyKey: "cancel-terminal-turn-live-runtime",
	})
	require.NoError(t, err, "create content input")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	require.True(t, found, "expected admitted content input")
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID,
			RuntimeLockID: fixture.Lock.ID, OpeningInputIDs: []uuid.UUID{input.ID},
		})
	modelClaim := prepared1.Claim

	require.NoError(t, err, "claim model context")
	providerResponseID := "resp_cancel_terminal_turn_live_runtime"
	providerResponse := modelenvelope.ResponseEnvelope{
		RequestedProviderModelSlug: modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
			modelClaim.Context.ID),
		APIFormat:  modelprotocol.APIFormatOpenAIResponses,
		APIVariant: modelprotocol.APIVariantDefault,
		Normalized: modelenvelope.ResponseNormalized{
			ID:         providerResponseID,
			Content:    []modelenvelope.ResponsePart{{Type: "text", Text: "done"}},
			StopReason: modelenvelope.StopReasonEndTurn,
			Usage:      modeltest.UncachedUsage(1, 1),
		},
	}
	_, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: modelClaim.Context.ID,
			ProviderResponse:   providerResponse,
		},
	)
	require.NoError(t, err, "record terminal model output")

	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel terminal turn with live runtime")
	require.Equal(t, uuid.Nil, cancelResult.Event.ID, "cancel terminal turn with live runtime = event %+v",
		cancelResult.Event)
	require.False(t, cancelResult.RuntimeCancelRequested, "cancel terminal turn with live runtime = event %+v",
		cancelResult.Event)
	require.False(t, cancelResult.Affected, "cancel terminal turn with live runtime = event %+v", cancelResult.Event)
	var cancelRequestedAt *time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT runtime_lock.cancel_requested_at
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1
  AND runtime_lock.agent_id = $2
  AND runtime_lock.id = $3
`, testProjectID, fixture.AgentID, fixture.Lock.ID).
		Scan(&cancelRequestedAt), "load runtime cancel marker")
	require.Nil(t, cancelRequestedAt, "no-op cancel should not mark runtime canceled")
}

func TestCancelAgentWinsAgainstActiveModelCallAndRejectsLateAcceptance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_active_model_call")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"cancel active model call"}]`),
		IdempotencyKey: "cancel-active-model-call",
	})
	require.NoError(t, err, "create content input")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	require.True(t, found, "expected admitted content input")
	prepared2, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID,
			RuntimeLockID: fixture.Lock.ID, OpeningInputIDs: []uuid.UUID{input.ID},
		})
	modelClaim := prepared2.Claim

	require.NoError(t, err, "claim model context")
	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel active model call")
	if !cancelResult.Affected || !cancelResult.RuntimeCancelRequested || cancelResult.Event.ID == uuid.Nil {
		t.Fatalf("cancel result = %+v, want affected turn and runtime", cancelResult)
	}
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID)
	require.NoError(t, err, "load canceled model context")
	require.True(t, found, "load canceled model context")
	if contextRecord.State != executionstore.ModelCallContextCanceled ||
		contextRecord.RecoveryKind != "" || contextRecord.ErrorKind != "canceled" ||
		contextRecord.ErrorCode != "agent_canceled" || contextRecord.RetryAt != nil {
		t.Fatalf("canceled context = %+v", contextRecord)
	}
	providerResponse := modelenvelope.ResponseEnvelope{
		RequestedProviderModelSlug: modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
			modelClaim.Context.ID),
		APIFormat:  modelprotocol.APIFormatOpenAIResponses,
		APIVariant: modelprotocol.APIVariantDefault,
		Normalized: modelenvelope.ResponseNormalized{
			ID:         "resp_late_after_cancel",
			Content:    []modelenvelope.ResponsePart{{Type: "text", Text: "late"}},
			StopReason: modelenvelope.StopReasonEndTurn,
		},
	}
	_, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID,
			RuntimeLockID: fixture.Lock.ID, ModelCallContextID: modelClaim.Context.ID,
			ProviderResponse: providerResponse,
		},
	)
	require.Error(t, err, "canceled model call accepted a late provider transition")
	if _, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID); err != nil || found {
		t.Fatalf("late canceled output found=%v err=%v, want none", found, err)
	}
}

func TestArchiveAgentAtomicallyStopsDurableModelCallWork(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name             string
		recordRetry      bool
		wantContextState executionstore.ModelCallState
		wantRecoveryKind executionstore.ModelCallRecoveryKind
		wantErrorCode    string
	}{
		{
			name:             "started",
			wantContextState: executionstore.ModelCallContextCanceled,
			wantErrorCode:    "agent_archived",
		},
		{
			name:             "retry_without_runtime",
			recordRetry:      true,
			wantContextState: executionstore.ModelCallContextFailed,
			wantRecoveryKind: executionstore.ModelCallRecoveryRetry,
			wantErrorCode:    "provider_unavailable",
		},
	} {

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "archive_model_call_"+test.name)

			now := fixture.Now.Add(time.Minute)
			input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
				ctx,
				executionstore.CreateAgentContentInputInput{
					ProjectID:      testProjectID,
					AgentID:        fixture.AgentID,
					Actor:          mustOmnaraActorParams(t, fixture.UserID),
					ContentBlocks:  json.RawMessage(`[{"type":"text","text":"archive durable model work"}]`),
					IdempotencyKey: "archive-model-call-" + test.name,
				},
			)
			require.NoError(t, err, "create content input")
			_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
				fixture.Lock.ID)
			require.True(t, found, "expected admitted content input")
			prepared3, err := fixture.Store.Execution().
				PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
					ProjectID:       testProjectID,
					AgentID:         fixture.AgentID,
					RuntimeLockID:   fixture.Lock.ID,
					OpeningInputIDs: []uuid.UUID{input.ID},
				})
			claim := prepared3.Claim

			require.NoError(t, err, "claim model context")
			if test.recordRetry {
				failedAt := now.Add(3 * time.Second)
				claim.Context, err = fixture.Store.Execution().RecordRetryableModelCallFailure(
					ctx,
					executionstore.RecordRecoverableModelCallFailureInput{
						ProjectID:          testProjectID,
						AgentID:            fixture.AgentID,
						ModelCallContextID: claim.Context.ID,
						RuntimeLockID:      fixture.Lock.ID,
						ErrorKind:          "transient",
						ErrorCode:          "provider_unavailable",
						ErrorMessage:       "provider is temporarily unavailable",
						ErrorDetails:       json.RawMessage(`{"test":"archive_retry"}`),
						RetryDelay:         now.Add(time.Hour).Sub(failedAt),
					},
				)
				require.NoError(t, err, "record retryable failure")
				require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID,
					fixture.AgentID, fixture.Lock.ID), "release retry runtime")
			}

			_, _, err = fixture.Store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID,
				userPrincipal(fixture.UserID))
			require.NoError(t, err, "archive agent")
			archived, err := fixture.Store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
			require.NoError(t, err, "archived agent = %+v", archived)
			require.Equal(t, executionstore.AgentStateArchived, archived.State, "archived agent = %+v", archived)
			contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID,
				fixture.AgentID, claim.Context.ID)
			require.NoError(t, err, "archived context = %+v", contextRecord)
			require.True(t, found, "archived context = %+v", contextRecord)
			if contextRecord.State != test.wantContextState ||
				contextRecord.RecoveryKind != test.wantRecoveryKind ||
				contextRecord.ErrorCode != test.wantErrorCode ||
				contextRecord.RetryAt != nil && !test.recordRetry {
				t.Fatalf("archived context = %+v", contextRecord)
			}
			require.NotNil(t, archived.ArchivedAt, "archived model context has invalid timestamps: agent=%+v context=%+v",
				archived, contextRecord)
			require.NotNil(t, contextRecord.CompletedAt, "archived model context has invalid timestamps: agent=%+v context=%+v",
				archived, contextRecord)
			require.False(t, contextRecord.CompletedAt.Before(contextRecord.CreatedAt),
				"archived model context has invalid timestamps: agent=%+v context=%+v", archived, contextRecord)
			if test.recordRetry && archived.ArchivedAt.Before(*contextRecord.CompletedAt) {
				t.Fatalf("agent archive predates the existing retry outcome: agent=%+v context=%+v", archived,
					contextRecord)
			}
			if !test.recordRetry && contextRecord.CompletedAt.After(*archived.ArchivedAt) {
				t.Fatalf("archive-triggered model cancellation follows the agent archive: agent=%+v context=%+v",
					archived, contextRecord)
			}
			var activeContexts, wakeups int
			require.NoError(t, fixture.Store.pool.QueryRow(
				ctx,
				`SELECT count(*)::integer FROM model_call_contexts WHERE project_id = $1 AND agent_id = $2 AND state = 'started'`,
				testProjectID, fixture.AgentID,
			).
				Scan(&activeContexts), "count active contexts")
			if err := fixture.Store.pool.QueryRow(
				ctx,
				`SELECT count(*)::integer FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
				testProjectID, fixture.AgentID,
			).
				Scan(&wakeups); err != nil {
				t.Fatalf("count wakeups: %v", err)
			}
			require.Equal(t, 0, activeContexts, "archived agent active contexts")
			require.Equal(t, 0, wakeups, "archived agent active contexts")
		})
	}
}

func TestCancelAgentStopsUnstartedTurnWithoutLiveRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_unstarted_turn_without_runtime")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"cancel me"}]`),
		IdempotencyKey: "cancel-unstarted-turn",
	})
	require.NoError(t, err, "create content input")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim input work")
	if !found || claim.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(claim, input.ID) {
		t.Fatalf("claim = %+v found=%v, want executable input %s", claim, found, input.ID)
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		claim.RuntimeLock.ID), "release runtime before cancel")
	steeringInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"steer"}]`),
			DeliveryMode:   "steering",
			IdempotencyKey: "cancel-unstarted-turn-steering",
		},
	)
	require.NoError(t, err, "create steering input")
	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel unstarted turn")
	require.NotEqual(t, uuid.Nil, cancelResult.Event.ID, "cancel unstarted turn = event %+v", cancelResult.Event)
	require.False(t, cancelResult.RuntimeCancelRequested, "cancel unstarted turn = event %+v", cancelResult.Event)
	require.True(t, cancelResult.Affected, "cancel unstarted turn = event %+v", cancelResult.Event)
	var steeringState string
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		`SELECT state FROM agent_inputs WHERE project_id = $1 AND agent_id = $2 AND id = $3`, testProjectID,
		fixture.AgentID, steeringInput.ID).
		Scan(&steeringState), "load steering state")
	require.Equal(t, "canceled", steeringState, "steering state")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID),
		"wakeups after canceling unstarted turn")
	if seed, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID); err != nil {
		t.Fatalf("load continuation seed after cancel: %v", err)
	} else if found {
		t.Fatalf("continuation seed after cancel = %+v, want none", seed)
	}
}

func TestCancelAgentReportsAlreadyPendingRuntimeCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_already_canceled_runtime")
	_, err := requestAgentRuntimeCancelForTest(ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Now.Add(time.Second))
	require.NoError(t, err, "request runtime cancel")
	repeatedRuntimeCancel, err := requestAgentRuntimeCancelForTest(ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Now.Add(2*time.Second))
	require.NoError(t, err, "repeat runtime cancel request")
	require.Equal(t, uuid.Nil, repeatedRuntimeCancel.ID, "repeat runtime cancel = %+v, want no-op", repeatedRuntimeCancel)
	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel already canceled runtime")
	require.Equal(t, uuid.Nil, cancelResult.Event.ID, "cancel already canceled runtime = event %+v", cancelResult.Event)
	require.True(t, cancelResult.RuntimeCancelRequested, "cancel already canceled runtime = event %+v", cancelResult.Event)
	require.False(t, cancelResult.Affected, "cancel already canceled runtime = event %+v", cancelResult.Event)
}

func TestCancelAgentCanCancelLaterFrontierAfterPriorCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_later_frontier_after_prior_cancel")
	firstToolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_later_frontier_after_prior_cancel_first",
		"run_command")
	fixture.mustStartShellProcess(t, ctx, firstToolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	firstCancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "first cancel")
	firstToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, firstToolCallID)
	require.NoError(t, err, "load first tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, firstToolCall, "canceled")

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release canceled runtime lock")
	nextLock, err := fixture.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire post-cancel runtime lock")
	fixture.Lock = nextLock
	secondToolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_later_frontier_after_prior_cancel_second",
		"run_command")
	fixture.mustStartShellProcess(t, ctx, secondToolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	secondCancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "second cancel")
	require.NotEqual(t, firstCancelResult.Event.ID, secondCancelResult.Event.ID,
		"second cancel = %+v, first = %+v; want new later cancel event", secondCancelResult.Event, firstCancelResult.Event)
	require.Greater(t, secondCancelResult.Event.Sequence, firstCancelResult.Event.Sequence,
		"second cancel = %+v, first = %+v; want new later cancel event", secondCancelResult.Event, firstCancelResult.Event)
	secondToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, secondToolCallID)
	require.NoError(t, err, "load second tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, secondToolCall, "canceled")
}

func TestCancelSpecificPendingOrActiveInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newProcessDaemonFixture(t, ctx, "conditional_cancel")
	store := f.Store.Execution()
	other := mustCreateProjectOperatorUser(t, ctx, f.Store, "conditional-other@example.com", "Other member")
	send := func(userID uuid.UUID, mode executionstore.AgentInputDeliveryMode) executionstore.AgentInputRecord {
		t.Helper()
		input, _, _, err := store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, userID),
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`), DeliveryMode: mode,
			IdempotencyKey: uuid.NewString(),
		})
		require.NoError(t, err)
		return input
	}
	cancel := func(userID uuid.UUID, key string) executionstore.CancelAgentResult {
		t.Helper()
		result, err := store.CancelAgent(ctx, executionstore.CancelAgentInput{
			ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, userID),
			ForInputIdempotencyKey: &key,
		})
		require.NoError(t, err)
		return result
	}

	pending := send(f.UserID, executionstore.DeliveryModeQueued)
	require.False(t, cancel(other.ID, pending.InputIdempotencyKey).Affected)
	require.True(t, cancel(f.UserID, pending.InputIdempotencyKey).Affected)
	require.False(t, cancel(f.UserID, pending.InputIdempotencyKey).Affected)
	var pendingState string
	err := f.Store.pool.QueryRow(ctx, "SELECT state FROM agent_inputs WHERE id=$1", pending.ID).Scan(&pendingState)
	require.NoError(t, err)
	require.Equal(t, "canceled", pendingState)

	current := send(f.UserID, executionstore.DeliveryModeQueued)
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, f.Store, testProjectID, f.AgentID, f.Lock.ID)
	require.True(t, found)
	queued := send(other.ID, executionstore.DeliveryModeQueued)
	steering := send(other.ID, executionstore.DeliveryModeSteering)

	require.False(t, cancel(other.ID, current.InputIdempotencyKey).Affected)
	require.False(t, cancel(f.UserID, uuid.NewString()).Affected)
	require.False(t, cancel(f.UserID, queued.InputIdempotencyKey).Affected)
	result := cancel(f.UserID, current.InputIdempotencyKey)
	require.True(t, result.Affected)
	require.True(t, result.RuntimeCancelRequested)
	repeated := cancel(f.UserID, current.InputIdempotencyKey)
	require.False(t, repeated.Affected)
	require.False(t, repeated.RuntimeCancelRequested)

	for _, id := range []uuid.UUID{queued.ID, steering.ID} {
		var state string
		require.NoError(t, f.Store.pool.QueryRow(ctx, "SELECT state FROM agent_inputs WHERE id=$1", id).Scan(&state))
		require.Equal(t, "received", state)
	}

	require.NoError(t, store.ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	requireAgentWakeupCoverage(t, ctx, f.Store, testProjectID, f.AgentID)
	next, err := store.AcquireAgentRuntimeLock(ctx, testProjectID, f.AgentID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err)
	_, found = admitNextAgentInputAndOpenTurnForTest(t, ctx, f.Store, testProjectID, f.AgentID, next.ID)
	require.True(t, found)
	stale := cancel(f.UserID, current.InputIdempotencyKey)
	require.False(t, stale.Affected)
	require.False(t, stale.RuntimeCancelRequested)
}

func TestConditionalCancelSkipsMixedActorTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newProcessDaemonFixture(t, ctx, "conditional_cancel_shared")
	store := f.Store.Execution()
	other := mustCreateProjectOperatorUser(t, ctx, f.Store, "conditional-shared@example.com", "Other member")
	var inputs []executionstore.AgentInputRecord
	for _, userID := range []uuid.UUID{f.UserID, other.ID} {
		input, _, _, err := store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, userID),
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`), DeliveryMode: executionstore.DeliveryModeSteering,
			IdempotencyKey: uuid.NewString(),
		})
		require.NoError(t, err)
		inputs = append(inputs, input)
	}
	turn, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, f.Store, testProjectID, f.AgentID, f.Lock.ID)
	require.True(t, found)
	require.Len(t, turn.Inputs, 2)
	require.Equal(t, inputs[1].ID, turn.Inputs[1].ID)
	result, err := store.CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, other.ID),
		ForInputIdempotencyKey: &inputs[1].InputIdempotencyKey,
	})
	require.NoError(t, err)
	require.False(t, result.Affected)
	require.False(t, result.RuntimeCancelRequested)
}
