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
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

func claimReplacementAfterReapedNormalModelCall(
	t *testing.T,
	ctx context.Context,
	fixtureName string,
) (
	processDaemonFixture,
	executionstore.ClaimedAgentWork,
	executionstore.ModelCallClaim,
	executionstore.ModelCallClaim,
) {
	t.Helper()
	fixture, oldWork, oldClaim, _ :=
		claimReplacementAfterReapedNormalModelCallSetup(t, ctx, fixtureName)
	recoveryAt := reapRuntimeLockForReplacementTest(t, ctx, fixture, oldWork, oldClaim.Context.ID)
	_, replacementClaim := claimReplacementModelCallContext(t, ctx, fixture, oldClaim.Context.ID, recoveryAt)
	return fixture, oldWork, oldClaim, replacementClaim
}

func claimReplacementAfterReapedNormalModelCallSetup(
	t *testing.T,
	ctx context.Context,
	fixtureName string,
) (processDaemonFixture, executionstore.ClaimedAgentWork, executionstore.ModelCallClaim, time.Time) {
	t.Helper()
	fixture := newProcessDaemonFixture(t, ctx, fixtureName)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release initial runtime lock")
	now := fixture.Now.Add(time.Minute)
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"exercise stale worker fencing"}]`),
		IdempotencyKey: fixtureName,
	})
	require.NoError(t, err, "create stale-worker input")
	oldWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	if err != nil || !found || oldWork.Kind != executionstore.AgentWorkModel ||
		!claimedOpeningInputIDsEqual(oldWork, input.ID) {
		t.Fatalf("claim stale-worker input = %+v found=%v err=%v", oldWork, found, err)
	}
	oldClaim := claimTestNormalModelCallForWork(t, ctx, fixture, oldWork, now.Add(2*time.Second))
	return fixture, oldWork, oldClaim, now
}

func claimReplacementAfterReapedCompaction(
	t *testing.T,
	ctx context.Context,
	fixtureName string,
) (
	processDaemonFixture,
	executionstore.ClaimedAgentWork,
	executionstore.ModelCallClaim,
	executionstore.ClaimedAgentWork,
	executionstore.ModelCallClaim,
) {
	t.Helper()
	fixture, oldWork, parentClaim, _ :=
		claimReplacementAfterReapedNormalModelCallSetup(t, ctx, fixtureName)
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parentClaim.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: parentClaim.Context.ID,
				RuntimeLockID:      oldWork.RuntimeLock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "context_window",
				ErrorMessage:       "The model context exceeds the configured input budget.",
				ErrorDetails:       json.RawMessage(`{"test":"stale_checkpoint"}`),
			},
			SourceEventSequenceEnd: oldWork.Model.OpeningEventSequence,
		},
	)
	require.NoError(t, err, "record compaction-triggering failure")
	oldClaim := handoff.CompactionCall
	recoveryAt := reapRuntimeLockForReplacementTest(t, ctx, fixture, oldWork, oldClaim.Context.ID)
	replacementWork, replacementClaim :=
		claimReplacementModelCallContext(t, ctx, fixture, oldClaim.Context.ID, recoveryAt)
	return fixture, oldWork, oldClaim, replacementWork, replacementClaim
}

func reapRuntimeLockForReplacementTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	work executionstore.ClaimedAgentWork,
	modelCallContextID uuid.UUID,
) time.Time {
	t.Helper()
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, work.RuntimeLock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap stale-worker runtime")
	require.Equal(t, int64(1), reaped, "reap stale-worker runtime")
	modelContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelCallContextID)
	if err != nil || !found || modelContext.RetryAt == nil {
		t.Fatalf("load stale-worker retry schedule: context=%+v found=%v err=%v", modelContext, found, err)
	}
	return modelContext.RetryAt.Add(time.Millisecond)
}

func claimReplacementModelCallContext(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	predecessorContextID uuid.UUID,
	now time.Time,
) (executionstore.ClaimedAgentWork, executionstore.ModelCallClaim) {
	t.Helper()
	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	if err != nil || !found || work.Kind != executionstore.AgentWorkModel ||
		work.Model.ModelCallContextID != predecessorContextID {
		t.Fatalf("claim replacement model work = %+v found=%v err=%v", work, found, err)
	}
	claim, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     testProjectID,
		AgentID:                       fixture.AgentID,
		PredecessorModelCallContextID: predecessorContextID,
		RuntimeLockID:                 work.RuntimeLock.ID,
	})
	require.NoError(t, err, "claim replacement model context")
	if !claim.Created || !claim.Claimed || claim.Context.AttemptNumber != 2 ||
		claim.Context.ID == predecessorContextID {
		t.Fatalf("replacement model context = %+v, want a new claimed attempt 2 after %s", claim, predecessorContextID)
	}
	return work, claim
}

func assertModelCallContextState(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	modelCallContextID uuid.UUID,
	want executionstore.ModelCallState,
) {
	t.Helper()
	modelContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelCallContextID)
	require.NoError(t, err, "model context %s = %+v", modelCallContextID, modelContext)
	require.True(t, found, "model context %s = %+v", modelCallContextID, modelContext)
	require.Equal(t, want, modelContext.State, "model context %s = %+v", modelCallContextID, modelContext)
}

func assertReplacementModelCallContextUnchanged(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	claim executionstore.ModelCallClaim,
) {
	t.Helper()
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		claim.Context.ID)
	if err != nil || !found || contextRecord.State != executionstore.ModelCallContextStarted ||
		contextRecord.CompletedAt != nil {
		t.Fatalf("replacement context = %+v found=%v err=%v, want unchanged started context", contextRecord, found, err)
	}
}

func claimExhaustedCompactionModelContext(
	t *testing.T,
	ctx context.Context,
	fixtureName string,
) (
	processDaemonFixture,
	executionstore.ClaimedAgentWork,
	executionstore.ModelCallClaim,
	executionstore.ModelCallClaim,
) {
	t.Helper()
	fixture := newProcessDaemonFixture(t, ctx, fixtureName)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release compaction fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"exercise compaction retry limit"}]`),
		IdempotencyKey: fixtureName,
	})
	require.NoError(t, err, "create compaction content input")
	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	if err != nil || !found || work.Kind != executionstore.AgentWorkModel ||
		!claimedOpeningInputIDsEqual(work, input.ID) {
		t.Fatalf("compaction fixture work = %+v found=%v err=%v", work, found, err)
	}
	parentClaim := claimTestNormalModelCallForWork(t, ctx, fixture, work, time.Now().UTC())
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parentClaim.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: parentClaim.Context.ID,
				RuntimeLockID:      work.RuntimeLock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "context_window",
				ErrorMessage:       "The model context exceeds the configured input budget.",
				ErrorDetails:       json.RawMessage(`{"code":"context_window"}`),
			},
			SourceEventSequenceEnd: work.Model.OpeningEventSequence,
		},
	)
	require.NoError(t, err, "record compaction-triggering failure")
	compactionClaim := handoff.CompactionCall
	for attempt := 1; attempt <= executionpolicy.MaxModelCallRetriesPerOperation; attempt++ {
		require.Equal(t, attempt, compactionClaim.Context.AttemptNumber, "compaction attempt")
		if _, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
			ctx,
			executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: compactionClaim.Context.ID,
				RuntimeLockID:      work.RuntimeLock.ID,
				ErrorKind:          "transient",
				ErrorCode:          "provider_unavailable",
				ErrorMessage:       "The model provider was temporarily unavailable.",
				RetryDelay:         0,
			},
		); err != nil {
			t.Fatalf("record compaction retry failure %d: %v", attempt, err)
		}
		require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
			work.RuntimeLock.ID), "release compaction runtime after failure %d", attempt)
		work, found, err = fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
		if err != nil || !found || work.Kind != executionstore.AgentWorkModel ||
			work.Model.ModelCallContextID != compactionClaim.Context.ID {
			t.Fatalf("compaction retry work %d = %+v found=%v err=%v", attempt+1, work, found, err)
		}
		predecessorID := compactionClaim.Context.ID
		compactionClaim, err = fixture.Store.Execution().ClaimNextModelCallContext(
			ctx,
			executionstore.ClaimNextModelCallContextInput{
				ProjectID:                     testProjectID,
				AgentID:                       fixture.AgentID,
				PredecessorModelCallContextID: predecessorID,
				RuntimeLockID:                 work.RuntimeLock.ID,
			},
		)
		if err != nil || !compactionClaim.Created || !compactionClaim.Claimed ||
			compactionClaim.Context.ID == predecessorID ||
			compactionClaim.Context.AttemptNumber != attempt+1 {
			t.Fatalf("compaction retry context %d = %+v err=%v", attempt+1, compactionClaim, err)
		}
	}
	return fixture, work, parentClaim, compactionClaim
}

func assertExhaustedCompactionContextTerminalized(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	parentClaim, compactionClaim executionstore.ModelCallClaim,
	wantErrorCode string,
) {
	t.Helper()
	terminalContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		compactionClaim.Context.ID)
	if err != nil || !found ||
		terminalContext.AttemptNumber != executionpolicy.MaxModelCallRetriesPerOperation+1 ||
		terminalContext.State != executionstore.ModelCallContextFailed ||
		terminalContext.RecoveryKind != "" ||
		terminalContext.ErrorKind != "runtime" ||
		terminalContext.ErrorCode != wantErrorCode {
		t.Fatalf("exhausted compaction context = %+v found=%v err=%v", terminalContext, found, err)
	}
	parentContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		parentClaim.Context.ID)
	if err != nil || !found || parentContext.State != executionstore.ModelCallContextFailed ||
		parentContext.RecoveryKind != executionstore.ModelCallRecoveryCompact {
		t.Fatalf("compaction parent context = %+v found=%v err=%v", parentContext, found, err)
	}
	output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		compactionClaim.Context.ID)
	if err != nil || !found || output.StopReason != "error" ||
		output.ModelCallContextID != compactionClaim.Context.ID {
		t.Fatalf("terminal compaction output = %+v found=%v err=%v", output, found, err)
	}
	assertModelCallContextRetryHistory(t, ctx, fixture, compactionClaim.Context,
		executionpolicy.MaxModelCallRetriesPerOperation+1)
}

func claimExhaustedNormalModelContext(
	t *testing.T,
	ctx context.Context,
	fixtureName string,
) (processDaemonFixture, executionstore.ClaimedAgentWork, executionstore.ModelCallClaim) {
	t.Helper()
	fixture := newProcessDaemonFixture(t, ctx, fixtureName)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"exercise model call retry limit"}]`),
		IdempotencyKey: fixtureName,
	})
	require.NoError(t, err, "create content input")
	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	if err != nil || !found || work.Kind != executionstore.AgentWorkModel ||
		!claimedOpeningInputIDsEqual(work, input.ID) {
		t.Fatalf("initial work = %+v found=%v err=%v", work, found, err)
	}
	modelClaim := claimTestNormalModelCallForWork(t, ctx, fixture, work, time.Now().UTC())
	for attempt := 1; attempt <= executionpolicy.MaxModelCallRetriesPerOperation; attempt++ {
		require.Equal(t, attempt, modelClaim.Context.AttemptNumber, "model call attempt")
		if _, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
			ctx,
			executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: modelClaim.Context.ID,
				RuntimeLockID:      work.RuntimeLock.ID,
				ErrorKind:          "transient",
				ErrorCode:          "provider_unavailable",
				ErrorMessage:       "The model provider was temporarily unavailable.",
				RetryDelay:         0,
			},
		); err != nil {
			t.Fatalf("record model retry failure %d: %v", attempt, err)
		}
		require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
			work.RuntimeLock.ID), "release model runtime after failure %d", attempt)
		work, found, err = fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
		if err != nil || !found || work.Kind != executionstore.AgentWorkModel ||
			work.Model.ModelCallContextID != modelClaim.Context.ID {
			t.Fatalf("model retry work %d = %+v found=%v err=%v", attempt+1, work, found, err)
		}
		predecessorID := modelClaim.Context.ID
		modelClaim, err = fixture.Store.Execution().ClaimNextModelCallContext(
			ctx,
			executionstore.ClaimNextModelCallContextInput{
				ProjectID:                     testProjectID,
				AgentID:                       fixture.AgentID,
				PredecessorModelCallContextID: predecessorID,
				RuntimeLockID:                 work.RuntimeLock.ID,
			},
		)
		if err != nil || !modelClaim.Created || !modelClaim.Claimed ||
			modelClaim.Context.ID == predecessorID ||
			modelClaim.Context.AttemptNumber != attempt+1 {
			t.Fatalf("model retry context %d = %+v err=%v", attempt+1, modelClaim, err)
		}
	}
	return fixture, work, modelClaim
}

func assertExhaustedNormalModelContextTerminalized(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	modelClaim executionstore.ModelCallClaim,
	wantErrorCode string,
) {
	t.Helper()
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID)
	require.NoError(t, err, "load exhausted context")
	require.True(t, found, "load exhausted context")
	if contextRecord.AttemptNumber != executionpolicy.MaxModelCallRetriesPerOperation+1 ||
		contextRecord.State != executionstore.ModelCallContextFailed ||
		contextRecord.RecoveryKind != "" ||
		contextRecord.ErrorKind != "runtime" ||
		contextRecord.ErrorCode != wantErrorCode {
		t.Fatalf("exhausted context = %+v", contextRecord)
	}
	output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID)
	require.NoError(t, err, "load exhausted output")
	require.True(t, found, "load exhausted output")
	if output.StopReason != "error" ||
		output.ModelCallContextID != modelClaim.Context.ID {
		t.Fatalf("exhausted output = %+v", output)
	}
	assertModelCallContextRetryHistory(t, ctx, fixture, modelClaim.Context,
		executionpolicy.MaxModelCallRetriesPerOperation+1)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "exhausted context wakeups")
}

func injectModelReadyFrontier(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	kind, key string,
) uuid.UUID {
	t.Helper()
	if kind == "steering" {
		input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
			ctx,
			executionstore.CreateAgentContentInputInput{
				ProjectID:      testProjectID,
				AgentID:        fixture.AgentID,
				Actor:          mustOmnaraActorParams(t, fixture.UserID),
				ContentBlocks:  json.RawMessage(`[{"type":"text","text":"use the new direction"}]`),
				DeliveryMode:   executionstore.DeliveryModeSteering,
				IdempotencyKey: key + "-steering",
			},
		)
		require.NoError(t, err, "create steering frontier")
		return input.ID
	}
	config := mustCreateAgentConfigFromYAML(t, ctx, fixture.Store, `
instruction: Follow the newly configured direction.
model:
  provider_config: openai-prod
  name: test
`)
	_, err := fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(config),
		AgentID:                fixture.AgentID,
		ActorType:              identitystore.PrincipalTypeSystem,
		Reason:                 "test_model_ready_boundary",
		IdempotencyKey:         key + "-config-change",
	})
	require.NoError(t, err, "create config frontier")
	return uuid.Nil
}

func claimedOpeningInputIDsEqual(claim executionstore.ClaimedAgentWork, inputIDs ...uuid.UUID) bool {
	if len(claim.Model.InputIDs) != len(inputIDs) {
		return false
	}
	for index := range inputIDs {
		if claim.Model.InputIDs[index] != inputIDs[index] {
			return false
		}
	}
	return true
}

func assertTerminalFailureSettledBeforeModelReadyFrontier(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	parentContextID, compactionContextID, terminalContextID, steeringInputID uuid.UUID,
) {
	t.Helper()
	terminalContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		terminalContextID)
	if err != nil || !found || terminalContext.State != executionstore.ModelCallContextFailed ||
		terminalContext.RecoveryKind != "" {
		t.Fatalf("settled terminal context = %+v found=%v err=%v", terminalContext, found, err)
	}
	parent, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		parentContextID)
	require.NoError(t, err, "load settled parent context = %+v", parent)
	require.True(t, found, "load settled parent context = %+v", parent)
	if compactionContextID == uuid.Nil {
		if parent.ID != terminalContext.ID || parent.State != terminalContext.State {
			t.Fatalf("settled normal context = %+v, want terminal context %+v", parent, terminalContext)
		}
	} else if parent.State != executionstore.ModelCallContextFailed ||
		parent.RecoveryKind != executionstore.ModelCallRecoveryCompact {
		t.Fatalf("settled compaction parent = %+v, want failed compact recovery", parent)
	}
	output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		terminalContextID)
	if err != nil || !found || output.StopReason != "error" ||
		output.ModelCallContextID != terminalContextID {
		t.Fatalf("settled terminal output = %+v found=%v err=%v", output, found, err)
	}
	if compactionContextID != uuid.Nil {
		compactionContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID,
			fixture.AgentID, compactionContextID)
		if err != nil || !found || compactionContext.ID != terminalContext.ID ||
			compactionContext.State != terminalContext.State {
			t.Fatalf("settled compaction context = %+v found=%v err=%v", compactionContext, found, err)
		}
	}
	if steeringInputID == uuid.Nil {
		return
	}
	var state string
	var admitted bool
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT state, admitted_event_id IS NOT NULL
FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID,
		fixture.AgentID,
		steeringInputID,
	).Scan(&state, &admitted), "load steering waiting after terminal output")
	require.Equal(t, "received", state, "steering after terminal output state")
	require.False(t, admitted, "steering after terminal output state")
}

func claimTestNormalModelCallForWork(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	claim executionstore.ClaimedAgentWork,
	now time.Time,
) executionstore.ModelCallClaim {
	t.Helper()
	var openingEventSequence int64
	if err := fixture.Store.pool.QueryRow(
		ctx,
		`SELECT max(event.sequence) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.agent_input_id = ANY($3::uuid[])`,
		testProjectID, fixture.AgentID, claim.Model.InputIDs,
	).
		Scan(&openingEventSequence); err != nil {
		t.Fatalf("load opening event sequence: %v", err)
	}
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   claim.RuntimeLock.ID,
			OpeningInputIDs: claim.Model.InputIDs,
		})
	modelClaim := prepared1.Claim

	require.NoError(t, err, "claim model context")
	return modelClaim
}

func countAgentWakeups(t *testing.T, ctx context.Context, store *Store, agentID uuid.UUID) int {
	t.Helper()
	var wakeups int
	if err := store.pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
		testProjectID, agentID,
	).
		Scan(&wakeups); err != nil {
		t.Fatalf("count agent wakeups: %v", err)
	}
	return wakeups
}

func requireAgentWakeupCoverage(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, agentID uuid.UUID,
) {
	t.Helper()
	var runnable, hasWakeup, hasRuntimeLock bool
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM agent_execution_state h JOIN agents a ON a.id=h.agent_id
WHERE a.project_id=$1 AND a.id=$2 AND h.logical_ready_at IS NOT NULL),
       EXISTS (SELECT 1 FROM agent_wakeups WHERE agent_id = $2),
       EXISTS (SELECT 1 FROM agent_runtime_locks WHERE agent_id = $2)
`, projectID, agentID).Scan(&runnable, &hasWakeup, &hasRuntimeLock), "load agent wakeup coverage")
	if runnable && !hasWakeup && !hasRuntimeLock {
		t.Fatalf("agent %s has runnable work without a wakeup or runtime lock", agentID)
	}
}

func assertModelCallContextRetryHistory(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	reference executionstore.ModelCallContextRecord,
	want int,
) {
	t.Helper()
	var count, distinctAttemptNumbers, minAttemptNumber, maxAttemptNumber int
	var err error
	if reference.OperationKind == executionstore.ModelCallOperationNormal {
		err = fixture.Store.pool.QueryRow(ctx, `
SELECT count(*), count(DISTINCT attempt_number), min(attempt_number), max(attempt_number)
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'normal'
  AND input_event_sequence = $3
  AND agent_config_id = $4`,
			testProjectID,
			fixture.AgentID,
			reference.InputEventSequence,
			reference.AgentConfigID,
		).Scan(&count, &distinctAttemptNumbers, &minAttemptNumber, &maxAttemptNumber)
	} else {
		err = fixture.Store.pool.QueryRow(ctx, `
SELECT count(*), count(DISTINCT attempt_number), min(attempt_number), max(attempt_number)
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
  AND input_event_sequence = $3
  AND agent_config_id = $4
	AND source_event_sequence_end = $5`,
			testProjectID,
			fixture.AgentID,
			reference.InputEventSequence,
			reference.AgentConfigID,
			reference.SourceEventSequenceEnd,
		).Scan(&count, &distinctAttemptNumbers, &minAttemptNumber, &maxAttemptNumber)
	}
	require.NoError(t, err, "load model call context retry history")
	require.Equal(t, want, count, "model call context retry history count/distinct/min/max")
	require.Equal(t, want, distinctAttemptNumbers, "model call context retry history count/distinct/min/max")
	require.Equal(t, 1, minAttemptNumber, "model call context retry history count/distinct/min/max")
	require.Equal(t, want, maxAttemptNumber, "model call context retry history count/distinct/min/max")
}

func retryBackoffWithQueuedInput(
	t *testing.T,
	ctx context.Context,
	name string,
) (processDaemonFixture, executionstore.AgentInputRecord, time.Time) {
	t.Helper()
	fixture := newProcessDaemonFixture(t, ctx, name)
	openingInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"start backed-off turn"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: name + "-opening",
		},
	)
	require.NoError(t, err, "create retry opening input")
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	require.True(t, found, "admit retry opening input found turn=%+v", admitted)
	require.Len(t, admitted.Events, 1, "admit retry opening input found turn=%+v", admitted)
	prepared2, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: []uuid.UUID{openingInput.ID},
		})
	claim := prepared2.Claim

	require.NoError(t, err, "claim retry model call")
	failed, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ModelCallContextID: claim.Context.ID,
			RuntimeLockID:      fixture.Lock.ID,
			ErrorKind:          "transient",
			ErrorCode:          "overloaded",
			ErrorMessage:       "provider overloaded",
			RetryDelay:         time.Hour,
		},
	)
	require.NoError(t, err, "record retryable failure")
	require.NotNil(t, failed.RetryAt, "retryable failure has no durable retry time")
	retryAt := *failed.RetryAt
	queuedInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"queued behind retry"}]`),
			DeliveryMode:   executionstore.DeliveryModeQueued,
			IdempotencyKey: name + "-queued",
		},
	)
	require.NoError(t, err, "create queued input during retry backoff")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID))
	readyAt := agentWakeupReadyAt(t, ctx, fixture.Store, fixture.AgentID)
	require.True(t, readyAt.Equal(retryAt), "initial retry wakeup = %s, want %s", readyAt, retryAt)
	return fixture, queuedInput, retryAt
}

func agentWakeupReadyAt(t *testing.T, ctx context.Context, store *Store, agentID uuid.UUID) time.Time {
	t.Helper()
	var readyAt time.Time
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, testProjectID, agentID).Scan(&readyAt), "load agent wakeup")
	return readyAt
}

func databaseStatementTime(t *testing.T, ctx context.Context, store *Store) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&now), "load database statement time")
	return now
}

func requestAgentRuntimeCancelForTest(
	ctx context.Context,
	store *Store,
	projectID, agentID uuid.UUID,
	_ time.Time,
) (executionstore.AgentRuntimeLockRecord, error) {
	var r executionstore.AgentRuntimeLockRecord
	err := store.pool.QueryRow(ctx,
		`UPDATE agent_runtime_locks r SET cancel_requested_at=coalesce(cancel_requested_at,statement_timestamp()) FROM agents a WHERE a.id=r.agent_id AND a.project_id=$1 AND a.id=$2 AND r.cancel_requested_at IS NULL RETURNING r.id,r.agent_id,r.worker_process_id,r.started_at,r.renewed_at,r.lease_expires_at,r.cancel_requested_at`,
		projectID,
		agentID).
		Scan(&r.ID, &r.AgentID, &r.WorkerProcessID, &r.StartedAt, &r.RenewedAt, &r.LeaseExpiresAt, &r.CancelRequestedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return executionstore.AgentRuntimeLockRecord{}, nil
	}
	return r, err
}

func currentContinuableTurnForTest(
	ctx context.Context,
	store *Store,
	projectID, agentID uuid.UUID,
) (executionstore.AgentTurnRecord, error) {
	snapshot, err := store.Execution().IntegrationLoadExecution(ctx, projectID, agentID)
	if err != nil {
		return executionstore.AgentTurnRecord{}, err
	}
	if !snapshot.Selection.TurnContinuable {
		return executionstore.AgentTurnRecord{}, pgx.ErrNoRows
	}
	var r executionstore.AgentTurnRecord
	err = store.pool.QueryRow(ctx,
		`SELECT t.id,t.turn_sequence,t.latest_event_id,t.latest_semantic_event_id FROM agent_turns t JOIN agents a ON a.id=t.agent_id WHERE a.project_id=$1 AND t.agent_id=$2 AND t.id=$3`,
		projectID,
		agentID, snapshot.Head.CurrentTurnID).
		Scan(&r.ID, &r.TurnSequence, &r.LatestEventID, &r.LatestSemanticEventID)
	r.ProjectID = projectID
	r.AgentID = agentID
	return r, err
}
