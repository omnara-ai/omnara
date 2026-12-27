//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestReplaceCompactionSourceRejectsLargerRange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "compaction_source_monotone_shrink")
	inputs := make([]executionstore.AgentInputRecord, 0, 2)
	for index, text := range []string{"first opening input", "second opening input"} {
		input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
			ctx,
			executionstore.CreateAgentContentInputInput{
				ProjectID:      testProjectID,
				AgentID:        fixture.AgentID,
				Actor:          mustOmnaraActorParams(t, fixture.UserID),
				ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + text + `"}]`),
				DeliveryMode:   executionstore.DeliveryModeSteering,
				IdempotencyKey: fmt.Sprintf("compaction-source-monotone-%d", index),
			},
		)
		require.NoError(t, err, "create steering input %d", index)
		inputs = append(inputs, input)
	}
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	require.True(t, found, "admitted opening events")
	require.Len(t, admitted.Events, 2, "admitted opening events")
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: []uuid.UUID{inputs[0].ID, inputs[1].ID},
		})
	parent := prepared1.Claim

	require.NoError(t, err, "claim blocked normal context")
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parent.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: parent.Context.ID,
				RuntimeLockID:      fixture.Lock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "context_window",
				ErrorMessage:       "model context exceeded",
			},
			SourceEventSequenceEnd: admitted.Events[0].Sequence,
		},
	)
	require.NoError(t, err, "record compaction recovery")
	compactionClaim := handoff.CompactionCall
	_, err = fixture.Store.Execution().ReplaceCompactionSource(ctx, executionstore.ReplaceCompactionSourceInput{
		ProjectID:                  testProjectID,
		AgentID:                    fixture.AgentID,
		RuntimeLockID:              fixture.Lock.ID,
		ModelCallContextID:         compactionClaim.Context.ID,
		ErrorKind:                  "context_window",
		ErrorCode:                  "candidate_projection_over_budget",
		ErrorMessage:               "candidate checkpoint did not fit",
		NextSourceEventSequenceEnd: admitted.Events[1].Sequence,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "larger source replacement err = %v, want %v", err,
		storeerr.ErrStateTransitionConflict)
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		compactionClaim.Context.ID)
	require.NoError(t, err, "load compaction context after rejected expansion")
	require.True(t, found, "load compaction context after rejected expansion")
	require.Equal(t, executionstore.ModelCallContextStarted, contextRecord.State,
		"rejected expansion mutated context: %+v", contextRecord)
}

func TestSucceededCompactionCannotStartAnotherBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "succeeded_compaction_single_branch")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	if _, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "completed compaction",
		fixture.Now.Add(5*time.Second)); err != nil {
		t.Fatalf("publish successful checkpoint: %v", err)
	}

	parentID := blockedNormalContextIDForRangeTest(t, ctx, fixture, claim.Context)
	_, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx, executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID:        parentID,
			SourceEventSequenceEnd: *claim.Context.SourceEventSequenceEnd - 1,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, RuntimeLockID: fixture.Lock.ID,
				ModelCallContextID: parentID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          modelprotocol.ErrorKindContextWindow, ErrorMessage: "second compaction branch",
			},
		},
	)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"second compaction branch error = %v, want state transition conflict", err)
}

func TestCompactionSourceAdjustmentFollowsRetryHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "compaction_adjustment_after_retry")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	first := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	_, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ModelCallContextID: first.Context.ID,
			RuntimeLockID:      fixture.Lock.ID,
			ErrorKind:          "transient",
			ErrorCode:          "provider_unavailable",
			ErrorMessage:       "provider is temporarily unavailable",
			RetryDelay:         0,
		},
	)
	require.NoError(t, err, "record compaction retry")
	retry, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     testProjectID,
		AgentID:                       fixture.AgentID,
		PredecessorModelCallContextID: first.Context.ID,
		RuntimeLockID:                 fixture.Lock.ID,
	})
	require.NoError(t, err, "claim compaction retry")
	if !retry.Created || !retry.Claimed || retry.Context.AttemptNumber != 2 {
		t.Fatalf("compaction retry = %+v, want claimed attempt 2", retry)
	}

	replacementEnd := *retry.Context.SourceEventSequenceEnd - 1
	replacement, err := fixture.Store.Execution().ReplaceCompactionSource(ctx, executionstore.ReplaceCompactionSourceInput{
		ProjectID:                  testProjectID,
		AgentID:                    fixture.AgentID,
		RuntimeLockID:              fixture.Lock.ID,
		ModelCallContextID:         retry.Context.ID,
		ErrorKind:                  "context_window",
		ErrorCode:                  "candidate_projection_over_budget",
		ErrorMessage:               "candidate checkpoint did not fit",
		NextSourceEventSequenceEnd: replacementEnd,
	})
	require.NoError(t, err, "replace compaction source after retry: result=%+v", replacement)
	require.False(t, replacement.BoundaryPreempted, "replace compaction source after retry: result=%+v", replacement)

	var replacementCount int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
  AND input_event_sequence = $3
  AND source_event_sequence_end = $4
  AND attempt_number = 1
  AND state = 'started'
`, testProjectID, fixture.AgentID, retry.Context.InputEventSequence, replacementEnd).Scan(
		&replacementCount,
	), "count replacement compaction context")
	require.Equal(t, 1, replacementCount, "replacement compaction contexts")
	retries, err := fixture.Store.Execution().CountModelCallRetries(ctx, testProjectID, fixture.AgentID,
		replacement.CompactionCall.Context.ID)
	require.NoError(t, err, "replacement retry budget")
	require.Equal(t, 1, retries, "replacement retry budget")
}
