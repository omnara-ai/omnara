//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestConcurrentRetryClaimsReuseOneDurableContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "concurrent_retry_claim")
	openingInputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, input := range admitted.Inputs {
		openingInputIDs = append(openingInputIDs, input.ID)
	}
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: openingInputIDs,
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim initial model call")
	_, err = fixture.Store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ModelCallContextID: claim.Context.ID,
			RuntimeLockID:      fixture.Lock.ID,
			ErrorKind:          "transient",
			ErrorCode:          "provider_unavailable",
			ErrorMessage:       "provider is temporarily unavailable",
			RetryDelay:         0,
		},
	)
	require.NoError(t, err, "record retryable failure")

	blocker, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin retry-claim blocker")
	defer func() { _ = blocker.Rollback(ctx) }()
	_, err = dbsqlc.New(blocker).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.AgentID})
	require.NoError(t, err, "lock agent before concurrent retry claims")
	var blockerPID int32
	require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID),
		"load retry-claim blocker backend")

	type claimResult struct {
		claim executionstore.ModelCallClaim
		err   error
	}
	start := make(chan struct{})
	results := make(chan claimResult, 2)
	for range 2 {
		go func() {
			<-start
			result, err := fixture.Store.Execution().ClaimNextModelCallContext(
				ctx,
				executionstore.ClaimNextModelCallContextInput{
					ProjectID:                     testProjectID,
					AgentID:                       fixture.AgentID,
					PredecessorModelCallContextID: claim.Context.ID,
					RuntimeLockID:                 fixture.Lock.ID,
				},
			)
			results <- claimResult{claim: result, err: err}
		}()
	}
	close(start)

	integrationdb.WaitForNamedLockWaitersBlockedByChain(t, ctx, fixture.Store.pool, "LockAgentInProject", blockerPID, 2)
	require.NoError(t, blocker.Commit(ctx), "release retry-claim blocker")

	first := <-results
	second := <-results
	require.NoError(t, first.err, "concurrent retry claims errors")
	require.NoError(t, second.err, "concurrent retry claims errors")
	if first.claim.Context.ID != second.claim.Context.ID ||
		first.claim.Context.ID == claim.Context.ID ||
		first.claim.Context.AttemptNumber != 2 || second.claim.Context.AttemptNumber != 2 {
		t.Fatalf("concurrent retry claims = %+v / %+v, want one shared retry context 2", first.claim, second.claim)
	}
	if first.claim.Created == second.claim.Created || first.claim.Claimed == second.claim.Claimed ||
		first.claim.Created != first.claim.Claimed || second.claim.Created != second.claim.Claimed {
		t.Fatalf("concurrent retry claims = %+v / %+v, want exactly one creator and sender", first.claim, second.claim)
	}
	var contextRows, liveRows int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::integer,
       count(*) FILTER (WHERE state = 'started')::integer
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'normal'
  AND input_event_sequence = $3
  AND agent_config_id = $4
  AND attempt_number = 2`,
		testProjectID,
		fixture.AgentID,
		claim.Context.InputEventSequence,
		claim.Context.AgentConfigID,
	).Scan(&contextRows, &liveRows), "count concurrent retry contexts")
	require.Equal(t, 1, contextRows, "concurrent retry context rows")
	require.Equal(t, 1, liveRows, "concurrent retry context rows")
}

func TestRetryClaimRejectedAfterStopEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "retry_claim_after_stop")
	retryAt := fixture.Now.Add(2 * time.Second)
	_, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ModelCallContextID: claim.Context.ID,
			RuntimeLockID:      fixture.Lock.ID,
			ErrorKind:          "transient",
			ErrorCode:          "provider_unavailable",
			ErrorMessage:       "provider is temporarily unavailable",
			RetryDelay:         0,
		},
	)
	require.NoError(t, err, "record retryable failure")
	var turnID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT turn_id
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND id = $3
`, testProjectID, fixture.AgentID, claim.Context.ID).Scan(&turnID), "load failed context turn")
	appendCancelStopEventForContinuationSeedTest(t, ctx, fixture, turnID, retryAt.Add(time.Millisecond))

	next, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     testProjectID,
		AgentID:                       fixture.AgentID,
		PredecessorModelCallContextID: claim.Context.ID,
		RuntimeLockID:                 fixture.Lock.ID,
	})
	require.NoError(t, err, "claim retry after stop")
	if next.Created || next.Claimed || next.Context.ID != claim.Context.ID {
		t.Fatalf("retry after stop = %+v, want existing unclaimed context", next)
	}
}

func TestExhaustedNormalContextCanHandOffAndTerminalizeCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, work, claim := claimExhaustedNormalModelContext(t, ctx, "exhausted_normal_context_compaction_handoff")
	if claim.Context.AttemptNumber != executionpolicy.MaxModelCallRetriesPerOperation+1 ||
		claim.Context.State != executionstore.ModelCallContextStarted {
		t.Fatalf("exhausted normal context = %+v", claim.Context)
	}

	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: claim.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: claim.Context.ID,
				RuntimeLockID:      work.RuntimeLock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "context_window",
				ErrorMessage:       "The model context exceeds the configured input budget.",
				RetryDelay:         0,
			},
			SourceEventSequenceEnd: claim.Context.InputEventSequence,
		},
	)
	require.NoError(t, err, "handoff exhausted normal context to compaction")
	if handoff.BoundaryPreempted ||
		handoff.ParentContext.AttemptNumber != executionpolicy.MaxModelCallRetriesPerOperation+1 ||
		handoff.ParentContext.RecoveryKind != executionstore.ModelCallRecoveryCompact {
		t.Fatalf("parent handoff = %+v", handoff)
	}
	if !handoff.CompactionCall.Created || !handoff.CompactionCall.Claimed ||
		handoff.CompactionCall.Context.OperationKind != executionstore.ModelCallOperationCompaction ||
		handoff.CompactionCall.Context.AttemptNumber != 1 {
		t.Fatalf("fresh compaction budget = %+v", handoff.CompactionCall)
	}

	require.NoError(t, fixture.Store.Execution().RecordTerminalCompactionFailure(
		ctx,
		executionstore.RecordTerminalCompactionFailureInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      work.RuntimeLock.ID,
			ModelCallContextID: handoff.CompactionCall.Context.ID,
			ErrorKind:          "auth",
			ErrorCode:          "invalid_api_key",
			ErrorMessage:       "The model provider rejected its credentials.",
			ErrorDetails:       json.RawMessage(`{"test":"exhausted_parent"}`),
		},
	), "terminalize failed compaction with exhausted parent")

	parentContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		claim.Context.ID)
	if err != nil || !found || parentContext.State != executionstore.ModelCallContextFailed ||
		parentContext.RecoveryKind != executionstore.ModelCallRecoveryCompact {
		t.Fatalf("terminal parent context = %+v found=%v err=%v", parentContext, found, err)
	}
	output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		handoff.CompactionCall.Context.ID)
	if err != nil || !found || output.StopReason != "error" ||
		output.ModelCallContextID != handoff.CompactionCall.Context.ID {
		t.Fatalf("terminal compaction output = %+v found=%v err=%v", output, found, err)
	}
	terminalContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		output.ModelCallContextID)
	if err != nil || !found || terminalContext.AttemptNumber != 1 ||
		terminalContext.State != executionstore.ModelCallContextFailed ||
		terminalContext.RecoveryKind != "" {
		t.Fatalf("terminal compaction context = %+v found=%v err=%v", terminalContext, found, err)
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		work.RuntimeLock.ID), "release runtime after terminal compaction failure")
}

func TestParentRetryWaitsWhileCompactionContextIsLive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "one_live_model_context_per_agent")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release one-live fixture runtime")
	now := time.Now().UTC()
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"exercise runtime context uniqueness"}]`),
		IdempotencyKey: "one-live-model-context-per-runtime",
	})
	require.NoError(t, err, "create one-live input")
	work, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	if err != nil || !found || work.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(work, input.ID) {
		t.Fatalf("claim one-live work = %+v found=%v err=%v", work, found, err)
	}
	parent := claimTestNormalModelCallForWork(t, ctx, fixture, work, now.Add(2*time.Second))
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parent.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: parent.Context.ID,
				RuntimeLockID:      work.RuntimeLock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "context_window",
				ErrorMessage:       "The model context exceeds the configured input budget.",
			},
			SourceEventSequenceEnd: work.Model.OpeningEventSequence,
		},
	)
	require.NoError(t, err, "record one-live compaction handoff")
	require.True(t, handoff.CompactionCall.Created, "one-live compaction handoff = %+v", handoff)
	require.True(t, handoff.CompactionCall.Claimed, "one-live compaction handoff = %+v", handoff)

	retry, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     testProjectID,
		AgentID:                       fixture.AgentID,
		PredecessorModelCallContextID: parent.Context.ID,
		RuntimeLockID:                 work.RuntimeLock.ID,
	})
	require.NoError(t, err, "claim parent retry during live compaction")
	if retry.Created || retry.Claimed || retry.Context.ID != parent.Context.ID {
		t.Fatalf("parent retry during live compaction = %+v, want existing unclaimed parent", retry)
	}
}

func TestTerminalModelCallFailureSettlesBeforeNewModelReadyFrontier(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{
		string(executionstore.ModelCallOperationNormal),
		string(executionstore.ModelCallOperationCompaction),
	} {
		for _, frontier := range []string{"steering", "config"} {
			t.Run(operation+"_"+frontier, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				name := "direct_terminal_" + operation + "_" + frontier
				if operation == string(executionstore.ModelCallOperationNormal) {
					fixture, work, claim := claimExhaustedNormalModelContext(t, ctx, name)
					steeringID := injectModelReadyFrontier(t, ctx, fixture, frontier, name)
					result, err := fixture.Store.Execution().RecordModelCallErrorAndCompleteContext(
						ctx,
						executionstore.RecordModelCallErrorAndCompleteContextInput{
							ProjectID:          testProjectID,
							AgentID:            fixture.AgentID,
							RuntimeLockID:      work.RuntimeLock.ID,
							ModelCallContextID: claim.Context.ID,
							ErrorKind:          "auth",
							ErrorCode:          "invalid_api_key",
							ErrorMessage:       "The model provider rejected its credentials.",
							ErrorDetails:       json.RawMessage(`{"test":"boundary"}`),
						},
					)
					require.NoError(t, err, "record normal terminal failure before frontier")
					require.NotEqual(t, uuid.Nil, result.ID, "terminal result = %+v, want a durable error output", result)
					assertTerminalFailureSettledBeforeModelReadyFrontier(t, ctx, fixture, claim.Context.ID, uuid.Nil,
						claim.Context.ID, steeringID)
					return
				}

				fixture, work, parent, claim := claimExhaustedCompactionModelContext(t, ctx, name)
				steeringID := injectModelReadyFrontier(t, ctx, fixture, frontier, name)
				err := fixture.Store.Execution().RecordTerminalCompactionFailure(
					ctx,
					executionstore.RecordTerminalCompactionFailureInput{
						ProjectID:          testProjectID,
						AgentID:            fixture.AgentID,
						RuntimeLockID:      work.RuntimeLock.ID,
						ModelCallContextID: claim.Context.ID,
						ErrorKind:          "auth",
						ErrorCode:          "invalid_api_key",
						ErrorMessage:       "The model provider rejected its credentials.",
						ErrorDetails:       json.RawMessage(`{"test":"boundary"}`),
					},
				)
				require.NoError(t, err, "record compaction terminal failure before frontier")
				assertTerminalFailureSettledBeforeModelReadyFrontier(t, ctx, fixture, parent.Context.ID,
					claim.Context.ID, claim.Context.ID, steeringID)
			})
		}
	}
}

func TestExhaustedRuntimeRecoverySettlesBeforeNewModelReadyFrontier(t *testing.T) {
	t.Parallel()
	for _, recovery := range []string{"release", "reap"} {
		for _, operation := range []string{
			string(executionstore.ModelCallOperationNormal),
			string(executionstore.ModelCallOperationCompaction),
		} {
			for _, frontier := range []string{"steering", "config"} {
				t.Run(recovery+"_"+operation+"_"+frontier, func(t *testing.T) {
					t.Parallel()
					ctx := context.Background()
					name := "recovery_" + recovery + "_" + operation + "_" + frontier
					var fixture processDaemonFixture
					var work executionstore.ClaimedAgentWork
					var parentContextID, compactionContextID, terminalContextID uuid.UUID
					if operation == string(executionstore.ModelCallOperationNormal) {
						var claim executionstore.ModelCallClaim
						fixture, work, claim = claimExhaustedNormalModelContext(t, ctx, name)
						parentContextID = claim.Context.ID
						terminalContextID = claim.Context.ID
					} else {
						var parent, claim executionstore.ModelCallClaim
						fixture, work, parent, claim = claimExhaustedCompactionModelContext(t, ctx, name)
						parentContextID = parent.Context.ID
						compactionContextID = claim.Context.ID
						terminalContextID = claim.Context.ID
					}
					steeringID := injectModelReadyFrontier(t, ctx, fixture, frontier, name)
					if recovery == "release" {
						require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID,
							fixture.AgentID, work.RuntimeLock.ID), "release exhausted runtime before frontier")
					} else {
						expireAgentRuntimeLockForTest(t, ctx, fixture.Store, work.RuntimeLock.ID)
						reaped, err := fixture.Store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
						require.NoError(t, err, "reap exhausted runtime before frontier")
						require.Equal(t, int64(1), reaped, "reap exhausted runtime before frontier")
					}
					assertTerminalFailureSettledBeforeModelReadyFrontier(t, ctx, fixture, parentContextID,
						compactionContextID, terminalContextID, steeringID)
				})
			}
		}
	}
}

func TestTerminalModelCallErrorStopsUntilNewInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_model_error_then_new_input")
	now := fixture.Now.Add(time.Minute)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		fixture.Lock.ID), "release fixture runtime lock")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"try the provider"}]`),
		IdempotencyKey: "terminal-model-error",
	})
	require.NoError(t, err, "create content input")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim input work")
	if !found || claim.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(claim, input.ID) {
		t.Fatalf("claim = %+v found=%v, want executable input %s", claim, found, input.ID)
	}
	modelClaim := claimTestNormalModelCallForWork(t, ctx, fixture, claim, now.Add(2*time.Second))
	terminalErrorInput := executionstore.RecordModelCallErrorAndCompleteContextInput{
		ProjectID:               testProjectID,
		AgentID:                 fixture.AgentID,
		RuntimeLockID:           claim.RuntimeLock.ID,
		ModelCallContextID:      modelClaim.Context.ID,
		APIFormat:               modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:              modelprotocol.APIVariantOpenRouter,
		ProviderRequestID:       "req_terminal_model_error",
		ProviderResponseID:      "resp_terminal_model_error",
		ErrorKind:               modelprotocol.ErrorKindAuth,
		ErrorCode:               "invalid_api_key",
		ErrorMessage:            "The model provider rejected its credentials.",
		ErrorDetails:            json.RawMessage(`{"retryable":false}`),
		ProviderReportedCostUSD: "0.0000015",
	}
	errorEvent, err := fixture.Store.Execution().RecordModelCallErrorAndCompleteContext(ctx, terminalErrorInput)
	require.NoError(t, err, "record terminal model error")
	if errorEvent.Kind != "model_output" {
		t.Fatalf("terminal error event = %+v, want model_output", errorEvent)
	}
	replayedErrorEvent, err := fixture.Store.Execution().RecordModelCallErrorAndCompleteContext(ctx, terminalErrorInput)
	require.NoError(t, err, "replay terminal model error after ambiguous commit")
	require.Equal(t, errorEvent.ID, replayedErrorEvent.ID, "replayed terminal error = %+v", replayedErrorEvent)
	changedErrorInput := terminalErrorInput
	changedErrorInput.ErrorMessage = "different terminal error"
	replayedErrorEvent, err = fixture.Store.Execution().RecordModelCallErrorAndCompleteContext(ctx, changedErrorInput)
	require.NoError(t, err)
	require.Equal(t, errorEvent.ID, replayedErrorEvent.ID)

	output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		modelClaim.Context.ID)
	require.NoError(t, err, "load terminal error output")
	require.True(t, found, "load terminal error output")
	if output.StopReason != "error" || output.ModelCallContextID != modelClaim.Context.ID {
		t.Fatalf("terminal error output = %+v, want error from the failed context", output)
	}
	var blockKind, blockText string
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT block_kind, text_content
		FROM content_blocks block
		JOIN agents agent ON agent.id = block.agent_id
		WHERE agent.project_id = $1 AND block.agent_id = $2 AND block.owner_model_output_id = $3`,
		testProjectID, fixture.AgentID, output.ID,
	).Scan(&blockKind, &blockText), "load terminal error content block")
	require.Equal(t, "error", blockKind, "terminal error block")
	require.Equal(t, "The model provider rejected its credentials.", blockText, "terminal error block")
	forwardEventsPage, err := fixture.Store.Execution().ListAgentEventsForRead(ctx, testProjectID, fixture.AgentID,
		errorEvent.Sequence-1, executionstore.HistoryPageRequest{Limit: 1})
	require.NoError(t, err, "read terminal error forward")
	forwardEvents := forwardEventsPage.Events
	require.Len(t, forwardEvents, 1, "read terminal error forward")
	backwardEventsPage, err := fixture.Store.Execution().ListAgentEventsBeforeForRead(ctx, testProjectID, fixture.AgentID,
		errorEvent.Sequence+1, executionstore.HistoryPageRequest{Limit: 1})
	require.NoError(t, err, "read terminal error backward")
	backwardEvents := backwardEventsPage.Events
	require.Len(t, backwardEvents, 1, "read terminal error backward")
	const publicErrorBlock = `[{"text":"The model provider rejected its credentials.","type":"error"}]`
	assertJSONRawEqual(t, forwardEvents[0].ContentBlocks, publicErrorBlock)
	assertJSONRawEqual(t, backwardEvents[0].ContentBlocks, publicErrorBlock)
	var contextErrorDetails json.RawMessage
	var hasProviderReportedCost bool
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT error_details, provider_reported_cost_usd = 0.0000015
		FROM model_call_contexts
		WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID, fixture.AgentID, modelClaim.Context.ID,
	).Scan(&contextErrorDetails, &hasProviderReportedCost), "load terminal context error details")
	assertJSONRawEqual(t, contextErrorDetails, `{"retryable":false}`)
	require.True(t, hasProviderReportedCost, "terminal context did not retain provider-reported cost")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
		claim.RuntimeLock.ID), "release runtime after terminal model error")
	requireAgentWakeupCoverage(t, ctx, fixture.Store, testProjectID, fixture.AgentID)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "terminal-model-error wakeups")
	if seed, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID); err != nil {
		t.Fatalf("load seed after terminal model error: %v", err)
	} else if found {
		t.Fatalf("terminal model error continuation seed = %+v, want none", seed)
	}
	newInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"try again now"}]`),
			IdempotencyKey: "after-terminal-model-error",
		},
	)
	require.NoError(t, err, "create input after terminal model error")
	newWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim input after terminal model error")
	if !found || newWork.Kind != executionstore.AgentWorkModel || !claimedOpeningInputIDsEqual(newWork, newInput.ID) ||
		newWork.Model.TurnID == claim.Model.TurnID {
		t.Fatalf("new work after terminal model error = %+v found=%v, want a fresh turn", newWork, found)
	}
	newModelClaim := claimTestNormalModelCallForWork(t, ctx, fixture, newWork, now.Add(7*time.Second))
	if newModelClaim.Context.ID == modelClaim.Context.ID ||
		newModelClaim.Context.AttemptNumber != 1 {
		t.Fatalf("new input model claim = %+v, want a fresh context at attempt 1", newModelClaim)
	}
}
