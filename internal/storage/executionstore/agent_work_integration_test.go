//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func ownedInput(
	t *testing.T,
	ctx context.Context,
	f processDaemonFixture,
	mode executionstore.AgentInputDeliveryMode,
	key string,
) executionstore.AgentInputRecord {
	t.Helper()
	input, _, _, err := f.Store.Execution().
		CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: f.AgentID, Actor: mustOmnaraActorParams(t, f.UserID),
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"next input"}]`),
			DeliveryMode:  mode, IdempotencyKey: key,
		})
	require.NoError(t, err)
	return input
}

func ownedCompleteTool(t *testing.T, ctx context.Context, f processDaemonFixture, id uuid.UUID) {
	t.Helper()
	_, err := f.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ID: id, RuntimeLockID: f.Lock.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
	})
	require.NoError(t, err)
}

func ownedModelClaim(
	t *testing.T,
	ctx context.Context,
	f processDaemonFixture,
	work executionstore.ClaimedAgentWork,
) executionstore.ModelCallClaim {
	t.Helper()
	require.NotNil(t, work.Model.Prepared)
	require.True(t, work.Model.Prepared.Claim.Claimed)
	return work.Model.Prepared.Claim
}

func reclaimAgentWork(t *testing.T, ctx context.Context, f *processDaemonFixture) executionstore.ClaimedAgentWork {
	t.Helper()
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	work, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, f.AgentID, work.AgentID)
	f.Lock = work.RuntimeLock
	return work
}

func TestClaimNextAgentWorkPrecedence(t *testing.T) {
	t.Parallel()
	for _, complete := range []bool{false, true} {
		name := "runnable tools before steering"
		if complete {
			name = "steering before model continuation"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newProcessDaemonFixture(t, ctx, "claim_precedence")
			toolID := createToolCallForProcessTest(t, ctx, f, "claim_precedence", "read_process")
			if complete {
				ownedCompleteTool(t, ctx, f, toolID)
			}
			steering := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "steering")
			queued := ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "queued")
			work := reclaimAgentWork(t, ctx, &f)
			require.Zero(t, countAgentWakeups(t, ctx, f.Store, f.AgentID))
			if complete {
				require.Equal(t, executionstore.AgentWorkModel, work.Kind)
				require.Equal(t, executionstore.ModelWorkStart, work.Model.Kind)
				require.Equal(t, []uuid.UUID{steering.ID}, work.Model.InputIDs)
			} else {
				require.Equal(t, executionstore.AgentWorkTool, work.Kind)
			}
			var state string
			require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT state FROM agent_inputs WHERE id=$1`, queued.ID).Scan(&state))
			require.Equal(t, "received", state)
		})
	}
}

func TestClaimNextAgentWorkCrashRecovery(t *testing.T) {
	for _, name := range []string{"before provider request", "after provider request", "release"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newProcessDaemonFixture(t, ctx, "claim_crash")

			if name == "release" {
				ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "initial")
			} else {
				id := createToolCallForProcessTest(t, ctx, f, "tool", "read_process")
				ownedCompleteTool(t, ctx, f, id)
			}
			work := reclaimAgentWork(t, ctx, &f)
			attempt := ownedModelClaim(t, ctx, f, work)
			if name == "release" {
				require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
				requireAgentWakeupCoverage(t, ctx, f.Store, testProjectID, f.AgentID)
				require.Equal(t, 1, countAgentWakeups(t, ctx, f.Store, f.AgentID))
			} else {
				expireAgentRuntimeLockForTest(t, ctx, f.Store, f.Lock.ID)
				n, err := f.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
			}
			replacement, found, err := f.Store.Execution().
				ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			require.NoError(t, err)
			require.True(t, found)
			require.NotEqual(t, f.Lock.ID, replacement.RuntimeLock.ID)
			require.Equal(t, work.Model.TurnID, replacement.Model.TurnID)
			require.Equal(t, work.Model.InputIDs, replacement.Model.InputIDs)
			require.Equal(t, executionstore.ModelWorkResume, replacement.Model.Kind)
			require.Equal(t, attempt.Context.ID, replacement.Model.ModelCallContextID)
		})
	}
}

func TestClaimNextAgentWorkReturnsDurablePreparedModel(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "prepared_claim")
	input := ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "prepared")
	work := reclaimAgentWork(t, ctx, &f)
	require.NotNil(t, work.Model.Prepared)
	prepared := work.Model.Prepared
	require.True(t, prepared.Claim.Claimed)
	require.True(t, prepared.Claim.Created)
	require.Equal(t, f.Lock.ID, prepared.Claim.Context.RuntimeLockID)
	require.Equal(t, work.OrgID, prepared.Claim.Context.OrgID)
	require.Equal(t, f.AgentID, work.RootAgentID)
	require.Equal(t, prepared.Snapshot.AgentConfig.ID, prepared.Claim.Context.AgentConfigID)
	require.Equal(t, prepared.Snapshot.InputEventSequence, prepared.Claim.Context.InputEventSequence)
	require.Equal(t, []uuid.UUID{input.ID}, work.Model.InputIDs)
	saved, found, err := f.Store.Execution().GetModelCallContext(ctx, testProjectID, f.AgentID, prepared.Claim.Context.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, prepared.Claim.Context, saved)
	config, found, err := f.Store.Execution().GetAgentConfig(ctx, testProjectID, saved.AgentConfigID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, config, prepared.Snapshot.AgentConfig)
}

func TestClaimedSteeringAdmissionMatchesCommittedInputs(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "steering_admission")
	one := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "first")
	two := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "second")
	work := reclaimAgentWork(t, ctx, &f)
	admitted := work.Model.AdmittedInputTurn
	require.Equal(t, work.Model.TurnID, admitted.Turn.ID)
	require.Positive(t, admitted.Turn.TurnSequence)
	require.Len(t, admitted.Events, 2)
	require.Less(t, admitted.Events[0].Sequence, admitted.Events[1].Sequence)
	require.Equal(t, admitted.Events[1].ID, admitted.Turn.LatestEventID)
	require.Equal(t, admitted.Events[1].ID, admitted.Turn.LatestSemanticEventID)

	// Replaying the idempotency keys reads the committed inputs independently.
	first := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "first")
	second := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "second")
	require.Equal(t, one.ID, first.ID)
	require.Equal(t, two.ID, second.ID)
	require.Equal(t, []executionstore.AgentInputRecord{first, second}, admitted.Inputs)
}

func TestDatabaseToolClaimUncertainCommit(t *testing.T) {
	for _, mode := range []string{
		"before commit", "resolved", "newer claim", "resolution unavailable", "resolution timeout",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newProcessDaemonFixture(t, ctx, "database_claim_ack")
			calls := createToolCallBatchForProcessTest(t, ctx, f, "database_claim", []processToolCallBatchItem{
				builtInProcessToolCallBatchItem("first", "list_agents"), builtInProcessToolCallBatchItem("second", "list_agents"),
			})
			require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
			// Steering takes precedence over the continuation. This exercises
			// resolution of a completed tool claim with no retained lease.
			ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "steer")
			input := testClaimNextAgentWorkInput()
			input.DatabaseTools = func(
				_ executionstore.ClaimedAgentWork, _ executionstore.ToolCallRecord,
			) (executionstore.DatabaseToolPlan, bool, error) {
				return func(context.Context, *executionstore.ToolCallReader) (executionstore.ToolCallCompletionInput, bool, error) {
					return executionstore.ToolCallCompletionInput{Outcome: executionstore.ToolResultOutcomeSucceeded,
						ResultContentParts: json.RawMessage(`[{"type":"text","text":"database result"}]`)}, true, nil
				}, true, nil
			}
			claimCtx, stopClaiming := context.WithCancel(ctx)
			defer stopClaiming()
			armed := &atomic.Bool{}
			armed.Store(true)
			var newer executionstore.ClaimedAgentWork
			f.Store.Execution().IntegrationWrapTransactions(func(tx pgx.Tx) pgx.Tx {
				return stepFaultTx{Tx: tx, armed: armed, committed: mode != "before commit", after: func() {
					stopClaiming()
					if mode == "newer claim" {
						var found bool
						var err error
						newer, found, err = f.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
						require.NoError(t, err)
						require.True(t, found)
					}
				}}
			})
			resolving := make(chan context.Context, len(calls))
			f.Store.Execution().IntegrationWrapQueries(func(db dbsqlc.DBTX) dbsqlc.DBTX {
				return stepResolutionQuery{DBTX: db, resolve: func(ctx context.Context) error {
					resolving <- ctx
					if mode == "resolution unavailable" {
						return io.ErrClosedPipe
					}
					if mode == "resolution timeout" {
						<-ctx.Done()
					}
					return ctx.Err()
				}}
			})
			type result struct {
				claim executionstore.ClaimedAgentWork
				found bool
			}
			done := integrationdb.RunAsync(func() (result, error) {
				claim, found, err := f.Store.Execution().ClaimNextAgentWork(claimCtx, input)
				return result{claim, found}, err
			})
			select {
			case resolveCtx := <-resolving:
				require.ErrorIs(t, claimCtx.Err(), context.Canceled)
				deadline, bounded := resolveCtx.Deadline()
				require.True(t, bounded)
				require.WithinDuration(t, time.Now().Add(10*time.Second), deadline, time.Second)
				if mode == "resolution timeout" {
					select {
					case <-resolveCtx.Done():
					case <-time.After(15 * time.Second):
						t.Fatal("claim resolution exceeded its cleanup timeout")
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("claim did not resolve the tool result")
			}
			outcome := integrationdb.Await(t, done, "database claim resolution")
			if mode == "resolved" || mode == "newer claim" {
				require.NoError(t, outcome.Err)
				require.True(t, outcome.Value.found)
				require.Equal(t, executionstore.StepFinished, outcome.Value.claim.StepDisposition)
			} else {
				require.ErrorIs(t, outcome.Err, storeerr.ErrCommitOutcomeUnknown)
				require.False(t, outcome.Value.found)
				require.Equal(t, executionstore.ClaimedAgentWork{}, outcome.Value.claim)
			}
			if mode == "resolution timeout" {
				require.ErrorIs(t, outcome.Err, context.DeadlineExceeded)
			}
			var results, leases, wakes int
			require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT
    (SELECT count(*) FROM tool_call_results WHERE tool_call_id=ANY($1)),
    (SELECT count(*) FROM agent_runtime_locks WHERE agent_id=$2),
    (SELECT count(*) FROM agent_wakeups WHERE agent_id=$2)`, calls, f.AgentID).Scan(&results, &leases, &wakes))
			if mode == "before commit" {
				require.Zero(t, results)
				require.Zero(t, leases)
				require.Equal(t, 1, wakes)
			} else {
				require.Len(t, calls, results)
				if mode == "newer claim" {
					require.Equal(t, 1, leases)
					var exists bool
					require.NoError(t, f.Store.pool.QueryRow(ctx,
						`SELECT EXISTS(SELECT 1 FROM agent_runtime_locks WHERE id=$1)`, newer.RuntimeLock.ID).Scan(&exists))
					require.True(t, exists)
				} else {
					require.Zero(t, leases)
					require.Equal(t, 1, wakes)
				}
			}
		})
	}
}

func TestDatabaseToolContinuationUncertainCommit(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "continuation_ack")
	toolID := createToolCallForProcessTest(t, ctx, f, "continuation", "list_agents")
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	input := testClaimNextAgentWorkInput()
	input.DatabaseTools = func(
		_ executionstore.ClaimedAgentWork, _ executionstore.ToolCallRecord,
	) (executionstore.DatabaseToolPlan, bool, error) {
		return func(context.Context, *executionstore.ToolCallReader) (executionstore.ToolCallCompletionInput, bool, error) {
			return executionstore.ToolCallCompletionInput{Outcome: executionstore.ToolResultOutcomeSucceeded,
				ResultContentParts: json.RawMessage(`[{"type":"text","text":"ok"}]`)}, true, nil
		}, true, nil
	}
	armed := &atomic.Bool{}
	armed.Store(true)
	f.Store.Execution().IntegrationWrapTransactions(func(tx pgx.Tx) pgx.Tx {
		return stepFaultTx{Tx: tx, armed: armed, committed: true, after: func() {}}
	})
	work, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrCommitOutcomeUnknown)
	require.False(t, found)
	require.Empty(t, work)
	var lease, attempt uuid.UUID
	require.NoError(t, f.Store.pool.QueryRow(ctx, `
SELECT r.id, c.id FROM agent_runtime_locks r
JOIN model_call_contexts c ON c.agent_id=r.agent_id AND c.runtime_lock_id=r.id
WHERE r.agent_id=$1 AND c.state='started'`, f.AgentID).Scan(&lease, &attempt))
	expireAgentRuntimeLockForTest(t, ctx, f.Store, lease)
	n, err := f.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	replacement, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, input)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.ModelWorkResume, replacement.Model.Kind)
	require.Equal(t, attempt, replacement.Model.ModelCallContextID)
	require.NotEqual(t, lease, replacement.RuntimeLock.ID)
	var results int
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM tool_call_results WHERE tool_call_id=$1`, toolID).Scan(&results))
	require.Equal(t, 1, results)
}
