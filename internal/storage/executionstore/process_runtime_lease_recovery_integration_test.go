//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
)

func TestRuntimeLockReaperCrossesBatchBoundary(t *testing.T) {
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "maintenance-cursor@example.com", "Maintenance Cursor")
	configID := mustCreateAgentConfig(t, ctx, store, testProjectID)

	const agentCount, batchSize = 3, 2
	for index := range agentCount {
		agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
			ProjectID:       testProjectID,
			CurrentConfigID: configID,
		})
		require.NoError(t, err, "create maintenance cursor agent %d", index)
		_, _, _, err = store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agent.ID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"maintenance cursor work"}]`),
			IdempotencyKey: fmt.Sprintf("maintenance-cursor-input-%03d", index),
		})
		require.NoError(t, err, "create maintenance cursor input %d", index)
	}
	if tag, err := pool.Exec(ctx,
		`DELETE FROM agent_wakeups wake USING agents agent WHERE agent.id = wake.agent_id AND agent.project_id = $1`,
		testProjectID); err != nil {
		t.Fatalf("delete initial maintenance cursor wakeups: %v", err)
	} else if tag.RowsAffected() != agentCount {
		t.Fatalf("deleted initial wakeups = %d, want %d", tag.RowsAffected(), agentCount)
	}

	staleAt := now.Add(-2 * time.Hour)
	if tag, err := pool.Exec(ctx, `
INSERT INTO agent_runtime_locks(
  agent_id, worker_process_id,
  started_at, renewed_at, lease_expires_at
)
SELECT id,
       $3,
       $2::timestamptz - interval '2 minutes',
       $2::timestamptz - interval '1 minute',
       $2::timestamptz
FROM agents
WHERE project_id = $1
`, testProjectID, staleAt, testWorkerProcessID); err != nil {
		t.Fatalf("seed stale maintenance cursor locks: %v", err)
	} else if tag.RowsAffected() != agentCount {
		t.Fatalf("seeded stale locks = %d, want %d", tag.RowsAffected(), agentCount)
	}

	firstReaped, err := store.Execution().ReapExpiredAgentRuntimeLocks(ctx, batchSize)
	require.NoError(t, err, "reap first expired-lock batch across maintenance cursor")
	secondReaped, err := store.Execution().ReapExpiredAgentRuntimeLocks(ctx, batchSize)
	require.NoError(t, err, "reap second expired-lock batch across maintenance cursor")
	require.Equal(t, int64(batchSize), firstReaped, "first reap batch")
	require.Equal(t, int64(agentCount-batchSize), secondReaped, "second reap batch")
	assertRuntimeLockReapCounts(t, ctx, pool, testProjectID, agentCount, 0)
}

func assertRuntimeLockReapCounts(
	t *testing.T,
	ctx context.Context,
	pool interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	},
	projectID uuid.UUID,
	wantWakeups, wantLocks int,
) {
	t.Helper()
	var wakeups, locks int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*),
       (SELECT count(*) FROM agent_runtime_locks runtime_lock
        JOIN agents lock_agent ON lock_agent.id = runtime_lock.agent_id
        WHERE lock_agent.project_id = $1)
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1
`, projectID).Scan(&wakeups, &locks), "count runtime-lock reap state")
	require.Equal(t, wantWakeups, wakeups, "runtime-lock reap wakeups/locks")
	require.Equal(t, wantLocks, locks, "runtime-lock reap wakeups/locks")
}

func TestStartedModelContextOnLiveLeaseIsNotSchedulerResumable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "claim_keeps_active_context_claimable")
	now := fixture.Now.Add(time.Minute)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"active context"}]`),
		IdempotencyKey: "claim-keeps-active-context-claimable",
	})
	require.NoError(t, err, "create content input")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim input work")
	if !found || claim.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(claim, input.ID) {
		t.Fatalf("claim = %+v found=%v, want executable input %s", claim, found, input.ID)
	}
	claimTestNormalModelCallForWork(t, ctx, fixture, claim, now.Add(2*time.Second))
	if seed, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID,
		fixture.AgentID); err != nil || found {
		t.Fatalf("live-lease started context model work = %+v found=%v error=%v, want none", seed, found, err)
	}
}

func TestClaimNextAgentWorkRecoversFailedAbandonedContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "claim_recovers_failed_abandoned_context")
	fixture.Store = newIntegrationStore(fixture.Store.pool,
		storage.WithModelCallRetryBackoff(modelprotocol.RetryBackoff))
	now := fixture.Now.Add(time.Minute)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"retry abandoned"}]`),
		IdempotencyKey: "claim-recovers-failed-abandoned-context",
	})
	require.NoError(t, err, "create content input")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim input work")
	if !found || claim.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(claim, input.ID) {
		t.Fatalf("claim = %+v found=%v, want executable input %s", claim, found, input.ID)
	}
	modelClaim := claimTestNormalModelCallForWork(t, ctx, fixture, claim, now.Add(2*time.Second))
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		claim.RuntimeLock.ID), "release runtime before provider response")
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID)
	require.NoError(t, err, "load interrupted context")
	require.True(t, found, "load interrupted context")
	var errorDetails map[string]any
	require.NoError(t, json.Unmarshal(contextRecord.ErrorDetails, &errorDetails), "decode interrupted context details")
	if contextRecord.State != executionstore.ModelCallContextFailed ||
		contextRecord.RecoveryKind != executionstore.ModelCallRecoveryRetry ||
		contextRecord.ErrorKind != "runtime" ||
		contextRecord.ErrorCode != "runtime_released_before_model_result_acceptance" ||
		contextRecord.RetryAt == nil || contextRecord.CompletedAt == nil ||
		!contextRecord.RetryAt.After(*contextRecord.CompletedAt) ||
		errorDetails["outcome_ambiguous"] != true {
		t.Fatalf("interrupted context = %+v, want ambiguous failed/retry runtime interruption with delayed retry",
			contextRecord)
	}
	wantRetryAt := contextRecord.CompletedAt.Add(modelprotocol.RetryBackoff(contextRecord.AttemptNumber,
		contextRecord.ID.String()))
	require.True(t, contextRecord.RetryAt.Equal(wantRetryAt), "interrupted retry_at = %s, want exact durable backoff %s",
		contextRecord.RetryAt, wantRetryAt)
	var wakeupAt time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, testProjectID, fixture.AgentID).Scan(&wakeupAt), "load interrupted-context wakeup")
	require.True(t, wakeupAt.Equal(*contextRecord.RetryAt), "interrupted wakeup = %s, want retry_at %s", wakeupAt,
		contextRecord.RetryAt)
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	if turn,
		err := currentContinuableTurnForTest(ctx, fixture.Store, testProjectID, fixture.AgentID); err != nil {
		t.Fatalf("load current continuable turn for recoverable failed context: %v", err)
	} else if turn.ID != claim.Model.TurnID {
		t.Fatalf("recoverable failed context current turn = %+v, want turn %s", turn, claim.Model.TurnID)
	}
	require.Equal(t, 1, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "recoverable-context wakeups")
	_, err = fixture.Store.pool.Exec(ctx,
		`ALTER TABLE model_call_contexts DISABLE TRIGGER model_call_contexts_transition_guard`)
	require.NoError(t, err, "disable model context transition guard")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET retry_at = statement_timestamp() - interval '1 millisecond'
WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID,
		fixture.AgentID,
		modelClaim.Context.ID,
	)
	require.NoError(t, err, "mature failed-context retry deadline")
	_, err = fixture.Store.pool.Exec(ctx,
		`ALTER TABLE model_call_contexts ENABLE TRIGGER model_call_contexts_transition_guard`)
	require.NoError(t, err, "enable model context transition guard")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE agent_wakeups wake
SET ready_at = statement_timestamp() - interval '1 millisecond'
FROM agents agent
WHERE agent.id = wake.agent_id AND agent.project_id = $1 AND wake.agent_id = $2`,
		testProjectID,
		fixture.AgentID,
	)
	require.NoError(t, err, "mature failed-context retry wakeup")
	recovered, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim failed abandoned context recovery")
	require.True(t, found, "failed abandoned context recovery claim = %+v", recovered)
	require.Equal(t, executionstore.AgentWorkModel, recovered.Kind, "failed abandoned context recovery claim = %+v",
		recovered)
	require.Equal(t, claim.Model.TurnID, recovered.Model.TurnID, "failed abandoned context recovery claim = %+v",
		recovered)
	require.True(t, claimedOpeningInputIDsEqual(recovered, input.ID), "failed abandoned context recovery claim = %+v",
		recovered)
	retryClaim, err := fixture.Store.Execution().ClaimNextModelCallContext(
		ctx,
		executionstore.ClaimNextModelCallContextInput{
			ProjectID:                     testProjectID,
			AgentID:                       fixture.AgentID,
			PredecessorModelCallContextID: modelClaim.Context.ID,
			RuntimeLockID:                 recovered.RuntimeLock.ID,
		},
	)
	require.NoError(t, err, "claim second durable model context")
	if !retryClaim.Created || !retryClaim.Claimed ||
		retryClaim.Context.AttemptNumber != 2 ||
		retryClaim.Context.ID == modelClaim.Context.ID {
		t.Fatalf("retry claim = %+v, want a new context at attempt 2", retryClaim)
	}
	cancelResult, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel failed abandoned context")
	require.NotEqual(t, uuid.Nil, cancelResult.Event.ID, "cancel failed abandoned context = event %+v", cancelResult.Event)
	require.True(t, cancelResult.Affected, "cancel failed abandoned context = event %+v", cancelResult.Event)
}

func TestReapExhaustedModelContextIsTerminal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, work, modelClaim := claimExhaustedNormalModelContext(t, ctx, "reap_exhausted_model_context")
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, work.RuntimeLock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap exhausted runtime")
	require.Equal(t, int64(1), reaped, "reap exhausted runtime")
	assertExhaustedNormalModelContextTerminalized(t, ctx, fixture, modelClaim,
		"runtime_lease_expired_before_model_result_acceptance")
}

func TestReapExhaustedCompactionContextIsTerminal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, work, parentClaim, compactionClaim := claimExhaustedCompactionModelContext(t, ctx,
		"reap_exhausted_compaction_context")
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, work.RuntimeLock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap exhausted compaction runtime")
	require.Equal(t, int64(1), reaped, "reap exhausted compaction runtime")
	assertExhaustedCompactionContextTerminalized(t, ctx, fixture, parentClaim, compactionClaim,
		"runtime_lease_expired_before_model_result_acceptance")
}

func TestReapedModelCallWorkerCannotPublishAfterReplacementClaim(t *testing.T) {
	t.Parallel()
	t.Run("model output", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture, oldWork, oldClaim, replacementClaim :=
			claimReplacementAfterReapedNormalModelCall(t, ctx, "stale_worker_model_output")
		_, err := fixture.Store.Execution().RecordModelOutputAndCompleteContext(
			ctx,
			executionstore.RecordModelOutputAndCompleteContextInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				RuntimeLockID:      oldWork.RuntimeLock.ID,
				ModelCallContextID: oldClaim.Context.ID,
				ProviderResponse: modelenvelope.ResponseEnvelope{
					RequestedProviderModelSlug: modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID,
						fixture.AgentID, oldClaim.Context.ID),
					APIFormat:  modelprotocol.APIFormatOpenAIResponses,
					APIVariant: modelprotocol.APIVariantDefault,
					Normalized: modelenvelope.ResponseNormalized{
						ID:         "resp_stale_worker",
						Content:    []modelenvelope.ResponsePart{{Type: "text", Text: "late output"}},
						StopReason: modelenvelope.StopReasonEndTurn,
					},
				},
			},
		)
		require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "stale worker publication error = %v, want %v", err,
			storeerr.ErrRuntimeLockInactive)
		if _, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
			oldClaim.Context.ID); err != nil || found {
			t.Fatalf("stale worker output found=%v err=%v, want none", found, err)
		}
		assertModelCallContextState(t, ctx, fixture, oldClaim.Context.ID, executionstore.ModelCallContextFailed)
		assertReplacementModelCallContextUnchanged(t, ctx, fixture, replacementClaim)
	})

	t.Run("context checkpoint", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture, oldWork, oldClaim, replacementWork, replacementClaim :=
			claimReplacementAfterReapedCompaction(t, ctx, "stale_worker_checkpoint")
		_, err := fixture.Store.Execution().PublishContextCheckpoint(ctx, executionstore.PublishContextCheckpointInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      oldWork.RuntimeLock.ID,
			ModelCallContextID: oldClaim.Context.ID,
			Summary:            "late checkpoint",
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			APIVariant:         modelprotocol.APIVariantDefault,
			ProviderResponseID: "resp_stale_checkpoint",
		})
		require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "stale checkpoint publication error = %v, want %v", err,
			storeerr.ErrRuntimeLockInactive)
		if _, found, err := fixture.Store.Execution().GetContextCheckpointByProducerContext(ctx, testProjectID,
			fixture.AgentID, oldClaim.Context.ID); err != nil || found {
			t.Fatalf("stale worker checkpoint found=%v err=%v, want none", found, err)
		}
		assertModelCallContextState(t, ctx, fixture, oldClaim.Context.ID, executionstore.ModelCallContextFailed)
		assertReplacementModelCallContextUnchanged(t, ctx, fixture, replacementClaim)
		checkpoint, err := fixture.Store.Execution().PublishContextCheckpoint(
			ctx,
			executionstore.PublishContextCheckpointInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				RuntimeLockID:      replacementWork.RuntimeLock.ID,
				ModelCallContextID: replacementClaim.Context.ID,
				Summary:            "replacement checkpoint",
				APIFormat:          modelprotocol.APIFormatOpenAIResponses,
				APIVariant:         modelprotocol.APIVariantDefault,
				ProviderResponseID: "resp_replacement_checkpoint",
			},
		)
		require.NoError(t, err, "replacement checkpoint publication")
		require.Equal(t, replacementClaim.Context.ID, checkpoint.ProducerModelCallContextID,
			"replacement checkpoint producer")
		assertModelCallContextState(t, ctx, fixture, oldClaim.Context.ID, executionstore.ModelCallContextFailed)
		assertModelCallContextState(t, ctx, fixture, replacementClaim.Context.ID,
			executionstore.ModelCallContextSucceeded)
		contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
			replacementClaim.Context.ID)
		require.NoError(t, err, "load replacement checkpoint context")
		require.True(t, found, "load replacement checkpoint context")
		require.Equal(t, executionstore.ModelCallContextSucceeded, contextRecord.State,
			"replacement checkpoint context state")
	})
}

func TestCompleteRuntimeToolCallReplayChecksOwnershipOnlyForDifferentOutcomes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "runtime_tool_replay")
	id := createToolCallForProcessTest(t, ctx, f, "runtime_tool_replay", "run_command")
	_, err := startAsyncToolCallForTest(ctx, f.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ToolCallID: id, RuntimeLockID: f.Lock.ID,
	})
	require.NoError(t, err)
	parts, err := executionstore.ToolResultContentParts(json.RawMessage(`{"ok":true}`))
	require.NoError(t, err)
	in := executionstore.CompleteRuntimeToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ID: id, RuntimeLockID: f.Lock.ID,
		Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: parts,
	}
	complete := f.Store.Execution().CompleteRuntimeToolCall
	first, err := complete(ctx, in)
	require.NoError(t, err)
	in.Outcome = executionstore.ToolResultOutcomeFailed
	_, err = complete(ctx, in)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict)

	_, err = requestAgentRuntimeCancelForTest(ctx, f.Store, testProjectID, f.AgentID, f.Now.Add(time.Second))
	require.NoError(t, err)
	_, err = complete(ctx, in)
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)
	in.Outcome = executionstore.ToolResultOutcomeSucceeded
	in.ResultContentParts, err = executionstore.ToolResultContentParts(json.RawMessage(`{"ok":false}`))
	require.NoError(t, err)
	replay, err := complete(ctx, in)
	require.NoError(t, err)
	require.Equal(t, in.Outcome, replay.Outcome)
	require.JSONEq(t, string(first.ResultContentParts), string(replay.ResultContentParts))

	in.ID = uuid.New()
	_, err = complete(ctx, in)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
}

func TestCompleteRuntimeToolCallRejectsCanceledRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_tool_canceled_runtime")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "runtime_tool_canceled_runtime", "run_command")
	now := fixture.Now.Add(time.Minute)
	_, err := startAsyncToolCallForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	})
	require.NoError(t, err, "start runtime tool call")
	_, err = requestAgentRuntimeCancelForTest(ctx, fixture.Store, testProjectID, fixture.AgentID, now.Add(time.Second))
	require.NoError(t, err, "cancel runtime")
	contentParts, err := executionstore.ToolResultContentParts(
		json.RawMessage(`{"ok":false,"error":"runtime canceled"}`),
	)
	require.NoError(t, err, "build runtime failure content parts")
	_, err = fixture.Store.Execution().CompleteRuntimeToolCall(ctx, executionstore.CompleteRuntimeToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		RuntimeLockID:      fixture.Lock.ID,
		Outcome:            executionstore.ToolResultOutcomeFailed,
		ResultContentParts: contentParts,
	})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "complete runtime tool call after cancel error")
	var wakeups int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1
  AND wake.agent_id = $2

`, testProjectID, fixture.AgentID).Scan(&wakeups), "count runtime completion wakeups")
	require.Equal(t, 0, wakeups, "runtime tool completion wakeups")
}

func TestRuntimeOwnedWriteRechecksLeaseAfterAgentLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "runtime_write_lock_wait")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "runtime_write_lock_wait", "web_search")

	lockTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin agent lock holder")
	defer func() { _ = lockTx.Rollback(ctx) }()
	_, err = lockTx.Exec(ctx, `SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		fixture.AgentID)
	require.NoError(t, err, "lock agent row")

	applicationName := "runtime-owned-write-lock-wait"
	writerConfig := fixture.Store.pool.Config()
	writerConfig.MaxConns = 1
	writerConfig.ConnConfig.RuntimeParams["application_name"] = applicationName
	writerPool, err := pgxpool.NewWithConfig(ctx, writerConfig)
	require.NoError(t, err, "open writer pool")
	t.Cleanup(writerPool.Close)
	writerStore := newIntegrationStore(writerPool)

	started := make(chan error, 1)
	go func() {
		_, startErr := startAsyncToolCallForTest(context.Background(), writerStore, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		})
		started <- startErr
	}()
	integrationdb.WaitForApplicationLockWaiter(t, ctx, fixture.Store.pool, applicationName)

	commandTag, err := lockTx.Exec(
		ctx,
		`UPDATE agent_runtime_locks
SET renewed_at = started_at,
    lease_expires_at = statement_timestamp() - interval '1 microsecond'
WHERE id = $1
  AND started_at < statement_timestamp() - interval '1 microsecond'`,
		fixture.Lock.ID,
	)
	require.NoError(t, err, "expire runtime while owned write waits")
	require.Equal(t, int64(1), commandTag.RowsAffected(), "expired runtime rows")
	require.NoError(t, lockTx.Commit(ctx), "release agent row")

	require.ErrorIs(t, <-started, storeerr.ErrRuntimeLockInactive, "runtime-owned write after lock wait error")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load tool call after rejected start")
	require.Equal(t, executionstore.ToolCallStateReady, toolCall.State, "tool call state after rejected start")
}

func TestExpiredRuntimeFailsOwnedToolAndFencesLateCompletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_tool")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_tool", "web_search")
	_, err := startAsyncToolCallForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	})
	require.NoError(t, err, "start runtime tool call")
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, fixture.Lock.ID)
	reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap expired runtime tool owner")
	require.Equal(t, int64(1), reaped, "reaped runtime locks")
	record, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load reaped runtime tool call")
	wantResult := json.RawMessage(`[{"type":"structured_data","value":{"error_code":"runtime_lock_stale",` +
		`"message":"` + executionpolicy.InterruptedToolMessage + `"}}]`)
	require.Equal(t, executionstore.ToolCallState("completed"), record.State, "reaped runtime tool call = %+v", record)
	require.True(t, sameJSON(record.ResultContentParts, wantResult), "reaped runtime tool call = %+v", record)
	lateParts, err := executionstore.ToolResultContentParts(json.RawMessage(`{"ok":true}`))
	require.NoError(t, err, "build late runtime tool result")
	_, err = fixture.Store.Execution().CompleteRuntimeToolCall(ctx, executionstore.CompleteRuntimeToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		RuntimeLockID:      fixture.Lock.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: lateParts,
	})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive, "late runtime tool completion error")
	replacement, err := fixture.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		testID("expired_runtime_tool_replacement"), time.Minute)
	require.NoError(t, err, "acquire replacement runtime")
	require.NotEqual(t, fixture.Lock.ID, replacement.ID, "replacement reused expired runtime id")
}

func TestExpiredRuntimePreservesDurablyWaitingQuestionInteraction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "expired_runtime_question")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "expired_runtime_question", "ask_question")
	execution, err := fixture.Store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID,
			ToolCallID: toolCallID, RuntimeLockID: fixture.Lock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(executionstore.CreateQuestionInteractionInput{
				Form: questionInteractionFormForTest(t),
			}), nil
		},
	)
	require.NoError(t, err, "create question interaction")
	if execution.Disposition != executionstore.ToolCallDispositionWaiting || !execution.Applied {
		t.Fatalf("question creation = %+v, want committed durable wait", execution)
	}
	interaction, ok := execution.CommandResult.(executionstore.AgentInteractionRecord)
	require.True(t, ok, "question command result = %T", execution.CommandResult)
	expireAgentRuntimeLockForTest(t, ctx, fixture.Store, fixture.Lock.ID)
	if reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100); err != nil {
		t.Fatalf("reap expired question runtime: %v", err)
	} else if reaped != 1 {
		t.Fatalf("reaped runtime locks = %d, want 1", reaped)
	}
	waitingTool, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load reaped question tool call")
	if waitingTool.State != executionstore.ToolCallStateWaiting ||
		waitingTool.Outcome != "" ||
		waitingTool.RuntimeLockID != uuid.Nil ||
		waitingTool.CompletedAt != nil {
		t.Fatalf("reaped question tool call = %+v, want unowned waiting work", waitingTool)
	}
	storedInteraction, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
		interaction.ID)
	require.NoError(t, err, "load reaped question interaction")
	require.True(t, found, "reaped question interaction = %+v", storedInteraction)
	require.Equal(t, executionstore.AgentInteractionStateOpen, storedInteraction.State,
		"reaped question interaction = %+v", storedInteraction)
	require.True(t, storedInteraction.ResolvedAt.IsZero(), "reaped question interaction = %+v", storedInteraction)
	_, err = fixture.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: interaction.ID,
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{OptionIndices: []int{0}}}},
		Actor:      mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "answer question after worker interruption")
	completed, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load answered question")
	if completed.State != executionstore.ToolCallStateCompleted ||
		completed.Outcome != executionstore.ToolResultOutcomeSucceeded {
		t.Fatalf("answered question = %+v, want successful completion", completed)
	}
}
