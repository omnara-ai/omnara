//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestContextCheckpointEventDatabaseGuardRejectsWrongTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_event_wrong_turn_guard")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "checkpoint turn guard",
		fixture.Now.Add(5*time.Second))
	require.NoError(t, err, "publish checkpoint fixture")
	wrongTurnID := appendSyntheticLatestContentTurnForFrontierTest(t, ctx, fixture,
		"checkpoint_event_wrong_turn_guard_later_turn", fixture.Now.Add(6*time.Second))
	sequence, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load max event sequence")
	_, err = fixture.Store.pool.Exec(ctx, `
INSERT INTO agent_events(
  agent_id, turn_id, sequence, event_kind,
  idempotency_key, context_checkpoint_id, created_at
)
VALUES ($1, $2, $3, 'context_checkpoint', $4, $5, $6)
`,
		fixture.AgentID,
		wrongTurnID,
		sequence+1,
		"wrong-turn-checkpoint-event:"+checkpoint.ID.String(),
		checkpoint.ID,
		fixture.Now.Add(7*time.Second),
	)
	require.Error(t, err, "wrong-turn checkpoint event error")
	require.Contains(t, err.Error(), "must use turn", "wrong-turn checkpoint event error")
	require.Contains(t, err.Error(), "derived from producer context", "wrong-turn checkpoint event error")
}

func TestContextCheckpointControlEventPreservesLatestSemanticEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_control_projection")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "checkpoint control projection",
		fixture.Now.Add(5*time.Second))
	require.NoError(t, err, "publish checkpoint")
	var producerTurnID, semanticEventID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT event.turn_id, event.id
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.sequence = $3
`, testProjectID, fixture.AgentID, claim.Context.InputEventSequence).Scan(&producerTurnID,
		&semanticEventID), "load checkpoint producer turn")

	var latestEventID, latestSemanticEventID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT turn.latest_event_id,
	   turn.latest_semantic_event_id
FROM agent_turns turn
JOIN agents agent ON agent.id = turn.agent_id
WHERE agent.project_id = $1
  AND turn.agent_id = $2
  AND turn.id = $3
`, testProjectID, fixture.AgentID, producerTurnID).Scan(&latestEventID,
		&latestSemanticEventID), "load checkpoint turn projection")
	require.Equal(t, checkpoint.CheckpointEventID, latestEventID, "turn event pointers")
	require.Equal(t, semanticEventID, latestSemanticEventID, "turn event pointers")
	eventsForReadPage, err := fixture.Store.Execution().ListTurnEventsForRead(ctx, testProjectID, fixture.AgentID,
		producerTurnID, 0, executionstore.HistoryPageRequest{Limit: 100})
	require.NoError(t, err, "list checkpoint turn events")
	eventsForRead := eventsForReadPage.Events
	var checkpointEvent executionstore.AgentEventReadRecord
	for _, event := range eventsForRead {
		if event.ID == checkpoint.CheckpointEventID {
			checkpointEvent = event
			break
		}
	}
	if checkpointEvent.ID == uuid.Nil || checkpointEvent.ActorID != uuid.Nil {
		t.Fatalf("checkpoint event = %+v, want a system event without an actor", checkpointEvent)
	}
}

func TestContextCheckpointPublicationRecordsProviderCostAndRejectsReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_provider_cost")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	input := executionstore.PublishContextCheckpointInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID,
		RuntimeLockID: fixture.Lock.ID, ModelCallContextID: claim.Context.ID,
		Summary:                 "checkpoint with provider cost",
		APIFormat:               modelprotocol.APIFormatOpenAIResponses,
		APIVariant:              modelprotocol.APIVariantDefault,
		ProviderRequestID:       "req_checkpoint_cost",
		ProviderResponseID:      "resp_checkpoint_cost",
		ProviderReportedCostUSD: "0.0000025",
		Usage:                   modeltest.UncachedUsage(11, 7),
	}
	_, err := fixture.Store.Execution().PublishContextCheckpoint(ctx, input)
	require.NoError(t, err, "publish checkpoint")
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		claim.Context.ID)
	require.NoError(t, err, "load compaction context")
	require.True(t, found, "load compaction context")
	require.Equal(t, input.ProviderReportedCostUSD, contextRecord.ProviderReportedCostUSD, "provider-reported cost")
	_, err = fixture.Store.Execution().PublishContextCheckpoint(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "repeat checkpoint publication error")
}

func TestContextCheckpointLineageDerivesPriorCheckpointFromEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_event_derived_lineage")
	firstFrontier := admitted.Events[len(admitted.Events)-1].Sequence
	firstClaim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, firstFrontier, firstFrontier,
		fixture.Now.Add(4*time.Second))
	firstCheckpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, firstClaim, "first cumulative checkpoint",
		fixture.Now.Add(5*time.Second))
	require.NoError(t, err, "publish first checkpoint")
	appendSyntheticLatestContentTurnForFrontierTest(t, ctx, fixture, "checkpoint_event_derived_lineage_later_turn",
		fixture.Now.Add(6*time.Second))

	secondFrontier, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load second compaction frontier")
	secondClaim := claimSentCompactionForRangeTest(t, ctx, fixture, firstCheckpoint.SummarizedThroughEventSequence+1,
		secondFrontier, secondFrontier, fixture.Now.Add(7*time.Second))
	secondCheckpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, secondClaim, "second cumulative checkpoint",
		fixture.Now.Add(8*time.Second))
	require.NoError(t, err, "publish second checkpoint")
	if secondCheckpoint.SummarizedThroughEventSequence != secondFrontier ||
		secondCheckpoint.SummarizedThroughEventSequence <= firstCheckpoint.SummarizedThroughEventSequence {
		t.Fatalf("checkpoint lineage did not advance: first=%+v second=%+v", firstCheckpoint, secondCheckpoint)
	}
}

func TestContextCheckpointRejectsInactiveRuntimeBeforeReaping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		invalidate func(*testing.T, context.Context, processDaemonFixture, time.Time)
	}{
		{
			name: "expired",
			invalidate: func(t *testing.T, ctx context.Context, fixture processDaemonFixture, _ time.Time) {
				expireAgentRuntimeLockForTest(t, ctx, fixture.Store, fixture.Lock.ID)
			},
		},
		{
			name: "canceled",
			invalidate: func(t *testing.T, ctx context.Context, fixture processDaemonFixture, now time.Time) {
				_, err := requestAgentRuntimeCancelForTest(ctx, fixture.Store, testProjectID, fixture.AgentID, now)
				require.NoError(t, err, "request runtime cancel")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_inactive_"+test.name)
			frontier := admitted.Events[len(admitted.Events)-1].Sequence
			claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier,
				fixture.Now.Add(4*time.Second))
			test.invalidate(t, ctx, fixture, fixture.Now.Add(5*time.Second))
			if _, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "late "+test.name+" summary",
				fixture.Now.Add(6*time.Second)); !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
				t.Fatalf("%s checkpoint error = %v, want runtime lock inactive", test.name, err)
			}
			if _, found, err := fixture.Store.Execution().GetContextCheckpointByProducerContext(ctx, testProjectID,
				fixture.AgentID, claim.Context.ID); err != nil || found {
				t.Fatalf("checkpoint after rejected %s runtime write found=%v err=%v", test.name, found, err)
			}
		})
	}
}

func TestContextCheckpointPublicationRespectsCancellationOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("cancellation wins", func(t *testing.T) {
		t.Parallel()
		fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_cancel_wins")
		frontier := admitted.Events[len(admitted.Events)-1].Sequence
		claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
		cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			Actor:     mustOmnaraActorParams(t, fixture.UserID),
		})
		require.NoError(t, err, "cancel active compaction")
		if !cancelResult.Affected || !cancelResult.RuntimeCancelRequested {
			t.Fatalf("cancel active compaction = %+v, want affected runtime", cancelResult)
		}
		contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
			claim.Context.ID)
		require.NoError(t, err, "load canceled compaction context")
		require.True(t, found, "load canceled compaction context")
		if contextRecord.State != executionstore.ModelCallContextCanceled ||
			contextRecord.RecoveryKind != "" || contextRecord.ErrorKind != "canceled" {
			t.Fatalf("canceled compaction context = %+v", contextRecord)
		}
		_, err = publishCheckpointForRangeTest(t, ctx, fixture, claim, "late checkpoint",
			fixture.Now.Add(6*time.Second))
		require.Error(t, err, "canceled compaction accepted a late checkpoint")
		if _, found, err := fixture.Store.Execution().GetContextCheckpointByProducerContext(ctx, testProjectID,
			fixture.AgentID, claim.Context.ID); err != nil || found {
			t.Fatalf("late checkpoint found=%v err=%v, want none", found, err)
		}
	})

	t.Run("checkpoint wins", func(t *testing.T) {
		t.Parallel()
		fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_publish_wins")
		frontier := admitted.Events[len(admitted.Events)-1].Sequence
		claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
		checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "published before cancel",
			fixture.Now.Add(5*time.Second))
		require.NoError(t, err, "publish checkpoint before cancel")
		cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			Actor:     mustOmnaraActorParams(t, fixture.UserID),
		})
		require.NoError(t, err, "cancel after checkpoint publication")
		if !cancelResult.Affected || !cancelResult.RuntimeCancelRequested {
			t.Fatalf("cancel after checkpoint = %+v, want continuation cancellation", cancelResult)
		}
		contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
			claim.Context.ID)
		require.NoError(t, err, "load published compaction context")
		require.True(t, found, "load published compaction context")
		stored, found, err := fixture.Store.Execution().GetContextCheckpoint(ctx, testProjectID, fixture.AgentID,
			checkpoint.ID)
		require.NoError(t, err, "load immutable published checkpoint")
		require.True(t, found, "load immutable published checkpoint")
		if contextRecord.State != executionstore.ModelCallContextSucceeded ||
			stored.ProducerModelCallContextID != contextRecord.ID ||
			stored.Summary != "published before cancel" {
			t.Fatalf("published checkpoint lineage changed after cancel: %+v / %+v", contextRecord, stored)
		}
	})
}

func TestKernelContextCheckpointRejectsOpenToolCallAuthority(t *testing.T) {
	ctx := context.Background()

	for _, state := range []string{"open", "running"} {
		t.Run(state, func(t *testing.T) {
			fixture := newProcessDaemonFixture(t, ctx, "kernel_checkpoint_"+state+"_tool_call")
			now := fixture.Now.Add(time.Minute)
			toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_checkpoint_"+state+"_tool_call",
				"read_process")
			if state == "running" {
				claimToolCallForTest(t, ctx, fixture.Store, fixture.AgentID, toolCallID, fixture.Lock.ID, true)
			}
			sourceSequence := toolCallSourceSequenceForCheckpointTest(t, ctx, fixture, toolCallID)
			claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, sourceSequence, sourceSequence,
				now.Add(time.Second))
			_, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "unsafe-"+state, now.Add(2*time.Second))
			require.ErrorIs(t, err, storeerr.ErrCheckpointBoundaryUnsafe, "checkpoint %s tool authority error = %v", state, err)
		})
	}

	t.Run("completed", func(t *testing.T) {
		fixture := newProcessDaemonFixture(t, ctx, "kernel_checkpoint_completed_tool_call")
		now := fixture.Now.Add(time.Minute)
		toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_checkpoint_completed_tool_call",
			"read_process")
		completed, err := fixture.Store.Execution().
			CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ID: toolCallID,
				Outcome: executionstore.ToolResultOutcomeSucceeded, RuntimeLockID: fixture.Lock.ID,
				ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
			})
		require.NoError(t, err, "complete tool call")
		appended := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, completed.ID)
		require.Len(t, appended, 1, "tool result events")
		claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, appended[0].Sequence, appended[0].Sequence,
			now.Add(time.Second))
		checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "safe", now.Add(2*time.Second))
		require.NoError(t, err, "checkpoint closed tool authority")
		require.Equal(t, appended[0].Sequence, checkpoint.SummarizedThroughEventSequence, "checkpoint end")
	})
}
