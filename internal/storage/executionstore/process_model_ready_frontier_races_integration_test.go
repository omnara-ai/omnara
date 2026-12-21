//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestQueuedInputWaitsForAmbiguousCompactionRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, compaction := sentCompactionFrontierFixture(t, ctx, "queued_waits_compaction")
	queued := createFrontierRaceInput(t, ctx, fixture, executionstore.DeliveryModeQueued, "queued-waits-compaction",
		fixture.Now.Add(20*time.Second))

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release ambiguous compaction runtime")
	modelContext := mustLoadModelCallContextForFrontierRace(t, ctx, fixture, compaction.Context.ID)
	if modelContext.State != executionstore.ModelCallContextFailed ||
		modelContext.RecoveryKind != executionstore.ModelCallRecoveryRetry ||
		modelContext.RetryAt == nil {
		t.Fatalf("released compaction context = %+v, want failed retry", modelContext)
	}
	assertAmbiguousRuntimeRecoveryForFrontierRace(t, modelContext)

	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim ambiguous compaction retry")
	require.True(t, found, "claimed work = %+v", work)
	require.Equal(t, executionstore.AgentWorkModel, work.Kind, "claimed work = %+v", work)
	require.Equal(t, executionstore.ModelWorkResume, work.Model.Kind, "claimed work = %+v", work)
	require.Equal(t, compaction.Context.ID, work.Model.ModelCallContextID, "claimed work = %+v", work)
	assertAgentInputWaitingForFrontierRace(t, ctx, fixture, queued.ID)
}

func TestSteeringStartsNewFrontierAfterAmbiguousNormalSendWithCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, normal := newStartedNormalModelCallTestFixture(t, ctx, "steering_supersedes_ambiguous_normal")
	steering := createFrontierRaceInput(t, ctx, fixture, executionstore.DeliveryModeSteering,
		"steering-supersedes-ambiguous-normal", fixture.Now.Add(20*time.Second))

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release ambiguous normal runtime")
	modelContext := mustLoadModelCallContextForFrontierRace(t, ctx, fixture, normal.Context.ID)
	if modelContext.State != executionstore.ModelCallContextFailed ||
		modelContext.RecoveryKind != executionstore.ModelCallRecoveryRetry ||
		modelContext.RetryAt == nil {
		t.Fatalf("released normal context = %+v, want failed retry with capacity", modelContext)
	}
	assertAmbiguousRuntimeRecoveryForFrontierRace(t, modelContext)

	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim steering after ambiguous normal send")
	if !found || work.Kind != executionstore.AgentWorkModel || work.Model.Kind != executionstore.ModelWorkStart ||
		work.Model.AdmittedInputTurn.Turn.ID == uuid.Nil ||
		len(work.Model.InputIDs) == 0 ||
		work.Model.InputIDs[len(work.Model.InputIDs)-1] != steering.ID {
		t.Fatalf("steering work = %+v found=%v, want fresh admitted turn", work, found)
	}
	fresh := claimTestNormalModelCallForWork(t, ctx, fixture, work, time.Now().UTC())
	assertFrontierRaceContextState(t, ctx, fixture, normal.Context.ID, executionstore.ModelCallContextFailed)
	if fresh.Context.ID == normal.Context.ID || fresh.Context.AttemptNumber != 1 {
		t.Fatalf("fresh steering claim = %+v, want a new context at attempt 1", fresh)
	}
	assertModelCallContextRetryHistory(t, ctx, fixture, normal.Context, 1)
}

func TestSteeringStartsNewFrontierAfterAmbiguousCompactionSendWithCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, compaction := sentCompactionFrontierFixture(t, ctx, "steering_ambiguous_compaction")

	steering := createFrontierRaceInput(t, ctx, fixture, executionstore.DeliveryModeSteering,
		"steering-supersedes-ambiguous-compaction", fixture.Now.Add(20*time.Second))

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release ambiguous compaction runtime")
	modelContext := mustLoadModelCallContextForFrontierRace(t, ctx, fixture, compaction.Context.ID)
	if modelContext.State != executionstore.ModelCallContextFailed ||
		modelContext.RecoveryKind != executionstore.ModelCallRecoveryRetry ||
		modelContext.RetryAt == nil {
		t.Fatalf("released compaction context = %+v, want failed retry with capacity", modelContext)
	}
	assertAmbiguousRuntimeRecoveryForFrontierRace(t, modelContext)

	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim steering after ambiguous compaction send")
	if !found || work.Kind != executionstore.AgentWorkModel || work.Model.Kind != executionstore.ModelWorkStart ||
		work.Model.AdmittedInputTurn.Turn.ID == uuid.Nil ||
		len(work.Model.InputIDs) == 0 ||
		work.Model.InputIDs[len(work.Model.InputIDs)-1] != steering.ID {
		t.Fatalf("steering work = %+v found=%v, want fresh admitted turn", work, found)
	}
	fresh := claimTestNormalModelCallForWork(t, ctx, fixture, work, time.Now().UTC())
	assertFrontierRaceContextState(t, ctx, fixture, compaction.Context.ID, executionstore.ModelCallContextFailed)
	assertFrontierRaceContextState(t, ctx, fixture,
		blockedNormalContextIDForRangeTest(t, ctx, fixture, compaction.Context), executionstore.ModelCallContextFailed)
	require.Equal(t, 1, fresh.Context.AttemptNumber, "fresh post-compaction steering attempt")
	assertModelCallContextRetryHistory(t, ctx, fixture, compaction.Context, 1)
}

func TestCompletedCompactionPublicationWinsBeforeWaitingSteering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, compaction := sentCompactionFrontierFixture(t, ctx, "completed_compaction_wins")

	steering := createFrontierRaceInput(t, ctx, fixture, executionstore.DeliveryModeSteering,
		"steering-after-completed-compaction", fixture.Now.Add(20*time.Second))

	checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, compaction, "accepted summary before steering",
		fixture.Now.Add(21*time.Second))
	require.NoError(t, err, "publish complete compaction with waiting steering")
	if checkpoint.ID == uuid.Nil || checkpoint.CheckpointEventID == uuid.Nil {
		t.Fatalf("published checkpoint = %+v, want durable checkpoint and event", checkpoint)
	}
	assertFrontierRaceContextState(t, ctx, fixture, compaction.Context.ID, executionstore.ModelCallContextSucceeded)
	assertFrontierRaceContextState(t, ctx, fixture,
		blockedNormalContextIDForRangeTest(t, ctx, fixture, compaction.Context), executionstore.ModelCallContextFailed)
	assertAgentInputWaitingForFrontierRace(t, ctx, fixture, steering.ID)

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release runtime after checkpoint publication")
	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim steering after accepted checkpoint")
	if !found || work.Kind != executionstore.AgentWorkModel || work.Model.Kind != executionstore.ModelWorkStart ||
		work.Model.AdmittedInputTurn.Turn.ID == uuid.Nil ||
		len(work.Model.InputIDs) == 0 ||
		work.Model.InputIDs[len(work.Model.InputIDs)-1] != steering.ID {
		t.Fatalf("post-checkpoint steering work = %+v found=%v", work, found)
	}
}

func sentCompactionFrontierFixture(
	t *testing.T,
	ctx context.Context,
	name string,
) (processDaemonFixture, executionstore.ModelCallClaim) {
	t.Helper()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, name)
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(10*time.Second))
	return fixture, claim
}

func createFrontierRaceInput(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	deliveryMode executionstore.AgentInputDeliveryMode,
	idempotencyKey string,
	now time.Time,
) executionstore.AgentInputRecord {
	t.Helper()
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"new frontier input"}]`),
		DeliveryMode:   deliveryMode,
		IdempotencyKey: idempotencyKey,
	})
	require.NoError(t, err, "create %s input", deliveryMode)
	return input
}

func mustLoadModelCallContextForFrontierRace(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	modelCallContextID uuid.UUID,
) executionstore.ModelCallContextRecord {
	t.Helper()
	modelContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelCallContextID)
	require.NoError(t, err, "load model call context %s", modelCallContextID)
	require.True(t, found, "load model call context %s", modelCallContextID)
	return modelContext
}

func assertAgentInputWaitingForFrontierRace(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	inputID uuid.UUID,
) {
	t.Helper()
	var waiting int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::int
FROM agent_inputs input
WHERE input.project_id = $1
  AND input.agent_id = $2
  AND input.id = $3
  AND input.state = 'received'
  AND input.admitted_event_id IS NULL
`, testProjectID, fixture.AgentID, inputID).Scan(&waiting), "read waiting input %s", inputID)
	require.Equal(t, 1, waiting, "waiting input %s", inputID)
}

func assertFrontierRaceContextState(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	contextID uuid.UUID,
	want executionstore.ModelCallState,
) {
	t.Helper()
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		contextID)
	require.NoError(t, err, "model call context %s = %+v", contextID, contextRecord)
	require.True(t, found, "model call context %s = %+v", contextID, contextRecord)
	require.Equal(t, want, contextRecord.State, "model call context %s = %+v", contextID, contextRecord)
}

func assertAmbiguousRuntimeRecoveryForFrontierRace(
	t *testing.T,
	contextRecord executionstore.ModelCallContextRecord,
) {
	t.Helper()
	var details map[string]any
	require.NoError(t, json.Unmarshal(contextRecord.ErrorDetails, &details), "decode runtime recovery details")
	if ambiguous, ok := details["outcome_ambiguous"].(bool); !ok || !ambiguous {
		t.Fatalf("runtime recovery details = %s, want outcome_ambiguous=true", contextRecord.ErrorDetails)
	}
}
