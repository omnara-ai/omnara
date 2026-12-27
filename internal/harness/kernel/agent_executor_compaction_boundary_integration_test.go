//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/compaction"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorRecoversInterruptedRetryCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_before_interrupted_compaction",
			Content:    []model.ResponsePart{{Type: "text", Text: "history before interrupted compaction"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history for interrupted compaction",
		fixture.Now.Add(time.Second))
	firstExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, firstModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, firstExecutor.ExecuteModelWork(ctx, firstTurn), "execute first turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		firstTurn.RuntimeLockID), "release first runtime lock")

	retryTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "continue after interrupted compaction",
		fixture.Now.Add(3*time.Second))
	watermark, err := fixture.Store.Execution().MaxEventSequence(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err, "max event sequence before interrupted compaction")

	recoveryModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{
				ID:         "resp_recovered_compaction_summary",
				Content:    []model.ResponsePart{{Type: "text", Text: "Recovered summary for interrupted compaction."}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID: "resp_after_recovered_compaction",
				Content: []model.ResponsePart{
					{Type: "text", Text: "continued after recovering interrupted compaction"},
				},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       kernelTestProjectID,
			AgentID:         agentID,
			RuntimeLockID:   retryTurn.RuntimeLockID,
			OpeningInputIDs: retryTurn.InputIDs,
		})
	failedClaim := prepared1.Claim

	require.NoError(t, err, "claim context-window model call")
	plan, ok, err := compaction.PlanCheckpoint(compaction.PlanInput{
		ProjectID:               kernelTestProjectID,
		AgentID:                 agentID,
		InputEventSequence:      watermark,
		RetainFromEventSequence: watermark,
	})
	require.NoError(t, err, "plan interrupted compaction")
	require.True(t, ok, "plan interrupted compaction")
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: failedClaim.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          kernelTestProjectID,
				AgentID:            agentID,
				ModelCallContextID: failedClaim.Context.ID,
				RuntimeLockID:      retryTurn.RuntimeLockID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          model.ErrorKindContextWindow,
				ErrorCode:          "context_window",
				ErrorMessage:       "The model context exceeds the configured input budget.",
				ErrorDetails:       json.RawMessage(`{"code":"context_window"}`),
				RetryDelay:         0,
			},
			SourceEventSequenceEnd: plan.EventSequenceEnd,
		},
	)
	require.NoError(t, err, "atomically hand off interrupted compaction")
	require.Equal(t, 1, handoff.ParentContext.AttemptNumber, "unexpected atomic compaction handoff: %+v", handoff)
	require.Equal(t, 1, handoff.CompactionCall.Context.AttemptNumber, "unexpected atomic compaction handoff: %+v", handoff)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		retryTurn.RuntimeLockID), "release interrupted compaction runtime")
	interrupted, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
		handoff.CompactionCall.Context.ID)
	if err != nil || !found || interrupted.RetryAt == nil {
		t.Fatalf("load interrupted compaction retry: attempt=%+v found=%v err=%v", interrupted, found, err)
	}
	recoveryNow := interrupted.RetryAt.Add(time.Second)
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(recoveryNow))
	require.NoError(t, err, "claim interrupted compaction work")
	require.True(t, found, "claim interrupted compaction found claim=%+v", claim)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "claim interrupted compaction found claim=%+v", claim)
	require.Equal(t, retryTurn.TurnID, claim.Model.TurnID, "claim interrupted compaction found claim=%+v", claim)
	require.Equal(t, handoff.CompactionCall.Context.ID, claim.Model.ModelCallContextID,
		"claim interrupted compaction found claim=%+v", claim)

	recoveryTurn := modelWorkExecutionFromClaimForKernelTest(claim, recoveryNow)
	require.NoError(t, fixture.Store.Execution().EnsureRuntimeLockActive(ctx, recoveryTurn.ProjectID,
		recoveryTurn.AgentID, recoveryTurn.RuntimeLockID), "claimed recovery runtime is inactive before execution")
	recoveryExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, recoveryModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return recoveryNow },
	}
	require.NoError(t, recoveryExecutor.ExecuteModelWork(ctx, recoveryTurn), "execute recovered interrupted compaction")
	require.Equal(t, 1, recoveryModel.respondedCount(), "recovery model prepared")
	parentContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
		failedClaim.Context.ID)
	require.NoError(t, err, "reload overflowing parent attempt")
	require.True(t, found, "reload overflowing parent attempt")
	require.Equal(t, 1, parentContext.AttemptNumber, "overflowing parent attempt number")
	var recoveredCompactionContextID uuid.UUID
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT id
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
  AND input_event_sequence = $3
ORDER BY attempt_number DESC
LIMIT 1
`,
		kernelTestProjectID,
		agentID,
		failedClaim.Context.InputEventSequence).Scan(&recoveredCompactionContextID), "load recovered compaction context id")
	reloadedCompaction, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
		recoveredCompactionContextID)
	require.NoError(t, err, "reload interrupted compaction context")
	require.True(t, found, "reload interrupted compaction context")
	require.Equal(t, executionstore.ModelCallContextSucceeded, reloadedCompaction.State,
		"interrupted compaction context state")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		recoveryTurn.RuntimeLockID), "release recovered compaction runtime")
	finalClaim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx,
		kernelTestClaimInput(recoveryNow.Add(2*time.Second)))
	require.NoError(t, err, "claim normal work after recovered compaction")
	if !found || finalClaim.Kind != executionstore.AgentWorkModel || finalClaim.Model.ModelCallContextID != uuid.Nil {
		t.Fatalf("post-compaction work = %+v found=%v, want a fresh normal call", finalClaim, found)
	}
	finalTurn := modelWorkExecutionFromClaimForKernelTest(finalClaim, recoveryNow.Add(2*time.Second))
	require.NoError(t, recoveryExecutor.ExecuteModelWork(ctx, finalTurn), "execute normal call after recovered compaction")
	require.Equal(t, 2, recoveryModel.respondedCount(), "recovery model prepared")
	var finalOutputs int
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND block.block_kind = 'text' AND block.text_content = 'continued after recovering interrupted compaction'`,
		kernelTestProjectID, agentID, retryTurn.TurnID,
	).
		Scan(&finalOutputs); err != nil {
		t.Fatalf("count recovered interrupted compaction output: %v", err)
	}
	require.Equal(t, 1, finalOutputs, "recovered interrupted compaction final outputs")
}

func TestAgentExecutorSteeringPreemptsCompactionCreatedFromInFlightOverflow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/overflow-steering-boundary", now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "overflow-steering-boundary",
		responses: []model.Response{{
			ID:         "resp_before_overflow_steering",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "settled history"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history", now.Add(time.Second))
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute seed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release seed runtime")

	var steeringInput executionstore.AgentInputRecord
	var steeringErr error
	modelClient := &sequenceKernelModel{
		providerModelSlug: "overflow-steering-boundary",
		responses: []model.Response{
			{ID: "resp_overflow_before_steering", StopReason: model.StopReasonContextWindow},
			{
				ID:         "resp_after_inflight_steering",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "used the steered request"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
		afterRespond: func(response model.Response) {
			if response.ID != "resp_overflow_before_steering" {
				return
			}
			steeringInput, _, _, steeringErr = fixture.Store.Execution().CreateAgentContentInput(
				ctx,
				executionstore.CreateAgentContentInputInput{
					ProjectID: kernelTestProjectID,
					AgentID:   agentID,
					Actor:     kernelTestOmnaraActorParams(t, userID),
					ContentBlocks: mustKernelJSON(
						[]map[string]string{{"type": "text", "text": "use the newer request"}},
					),
					DeliveryMode:   executionstore.DeliveryModeSteering,
					IdempotencyKey: "steering-during-overflow",
				},
			)
		},
	}
	overflowTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "request that overflows",
		now.Add(3*time.Second))
	currentNow := now.Add(5 * time.Second)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return currentNow },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, overflowTurn), "execute overflowing turn")
	require.NoError(t, steeringErr, "create in-flight steering input")
	require.NotEqual(t, uuid.Nil, steeringInput.ID, "in-flight steering id")
	require.Equal(t, 1, modelClient.respondedCount(), "model responses before steering")
	var compactionContexts int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
		FROM model_call_contexts
		WHERE project_id = $1 AND agent_id = $2 AND operation_kind = 'compaction'`,
		kernelTestProjectID,
		agentID,
	).Scan(&compactionContexts), "count stale compaction contexts")
	require.Equal(t, 0, compactionContexts, "compaction contexts")
	require.ErrorIs(t, fixture.Store.Execution().DemoteSteeringInputToQueued(
		ctx,
		executionstore.DemoteSteeringInputToQueuedInput{
			ProjectID: kernelTestProjectID,
			AgentID:   agentID,
			InputID:   steeringInput.ID,
		},
	), storeerr.ErrStateTransitionConflict, "demote admitted steering error")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		overflowTurn.RuntimeLockID), "release overflowing runtime")

	currentNow = now.Add(6 * time.Second)
	claimAt := currentNow
	if wallNow := time.Now().UTC(); claimAt.Before(wallNow) {
		claimAt = wallNow.Add(time.Second)
	}
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(claimAt))
	require.NoError(t, err, "claim in-flight steering continuation")
	if !found || claim.Kind != executionstore.AgentWorkModel || claim.Model.ModelCallContextID != uuid.Nil ||
		len(claim.Model.InputIDs) != 2 || claim.Model.InputIDs[0] != overflowTurn.InputIDs[0] ||
		claim.Model.InputIDs[1] != steeringInput.ID {
		t.Fatalf("steering continuation = %+v found=%v, want unanswered overflow plus steering", claim, found)
	}
	steeredTurn := modelWorkExecutionFromClaimForKernelTest(claim, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, steeredTurn), "execute steered continuation")
	if modelClient.respondedCount() != 2 ||
		!strings.Contains(string(modelClient.responded[1].ProviderRequest), "use the newer request") {
		t.Fatalf("steered provider requests = %+v, want only the fresh request after overflow", modelClient.responded)
	}
	var oldState, freshState executionstore.ModelCallState
	var freshAttempt int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT old_context.state, fresh_context.state, fresh_context.attempt_number
		FROM model_call_contexts old_context
		JOIN model_call_contexts fresh_context
		  ON fresh_context.project_id = old_context.project_id
		 AND fresh_context.agent_id = old_context.agent_id
		 AND fresh_context.input_event_sequence > old_context.input_event_sequence
		WHERE old_context.project_id = $1
		  AND old_context.agent_id = $2
		  AND old_context.operation_kind = 'normal'
		  AND old_context.input_event_sequence = $3
		  AND fresh_context.operation_kind = 'normal'`,
		kernelTestProjectID,
		agentID,
		overflowTurn.OpeningEventSequence,
	).Scan(&oldState, &freshState, &freshAttempt), "load overflow steering lineage")
	require.Equal(t, executionstore.ModelCallContextFailed, oldState, "overflow steering lineage old")
	require.Equal(t, executionstore.ModelCallContextSucceeded, freshState, "overflow steering lineage old")
	require.Equal(t, 1, freshAttempt, "overflow steering lineage old")
}

func TestAgentExecutorConfigChangePreemptsSmallerCompactionCreatedFromTruncatedSummary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/truncated-compaction-config-boundary", now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "truncated-compaction-config-boundary",
		responses: []model.Response{{
			ID:         "resp_before_truncated_compaction_config",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "settled history"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history", now.Add(time.Second))
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute seed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release seed runtime")

	nextConfig := fixture.kernelAgentConfigInput(t, ctx, "Kernel Test", "truncated-compaction-config-next")
	currentConfig := fixture.currentAgentConfig(t, ctx, agentID)
	currentRevisionID := currentRevisionIDForKernelConfig(t, ctx, fixture.Store, currentConfig)
	nextRevisionID := currentRevisionIDForKernelConfiguredModelID(t, ctx, fixture.Store, nextConfig.ConfiguredModelID)

	var changeResult executionstore.ChangeAgentConfigResult
	var changeErr error
	oldModel := &sequenceKernelModel{
		providerModelSlug: "truncated-compaction-config-boundary",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{ID: "resp_overflow_before_truncated_summary", StopReason: model.StopReasonContextWindow},
			{
				ID:         "resp_truncated_summary_before_config",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "partial summary"}},
				StopReason: model.StopReasonMaxTokens,
			},
			{
				ID:         "resp_smaller_compaction_should_not_send",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "stale compaction"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
		afterRespond: func(response model.Response) {
			if response.ID != "resp_truncated_summary_before_config" {
				return
			}
			changeResult, changeErr = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
				CreateAgentConfigInput: nextConfig,
				AgentID:                agentID,
				ActorType:              identitystore.PrincipalTypeSystem,
				Reason:                 "test_inflight_compaction_change",
				IdempotencyKey:         "config-during-truncated-compaction",
			})
		},
	}
	newModel := &sequenceKernelModel{
		providerModelSlug: "truncated-compaction-config-next",
		responses: []model.Response{{
			ID:         "resp_after_truncated_compaction_config",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "used the changed config"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	currentNow := now.Add(5 * time.Second)
	executor := AgentExecutor{
		Store: fixture.Store,
		ModelResolver: staticTestModelResolver{Clients: []model.ResolvedClient{
			{Client: oldModel, ConfiguredModelRevisionID: currentRevisionID.String()},
			{Client: newModel, ConfiguredModelRevisionID: nextRevisionID.String()},
		}},
		ToolExecutor: tools.Executor{Store: fixture.Store},
		Now:          func() time.Time { return currentNow },
		OnModelFailure: func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
			t.Error("compaction preempted by a config change must not notify failure")
			return nil
		},
	}
	overflowTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "overflow before changing config",
		now.Add(3*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, overflowTurn), "execute overflowing turn with truncated compaction")
	require.NoError(t, changeErr, "change config during truncated compaction")
	require.NotEqual(t, uuid.Nil, changeResult.AgentConfig.ID, "changed config")
	require.Equal(t, 2, oldModel.respondedCount(), "changed config")
	oldModel.mu.Lock()
	remainingOldResponses := append([]model.Response(nil), oldModel.responses...)
	oldModel.mu.Unlock()
	if len(remainingOldResponses) != 1 || remainingOldResponses[0].ID != "resp_smaller_compaction_should_not_send" {
		t.Fatalf("smaller stale compaction consumed a provider response: %+v", remainingOldResponses)
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		overflowTurn.RuntimeLockID), "release truncated compaction runtime")

	currentNow = now.Add(6 * time.Second)
	claimAt := currentNow
	if wallNow := time.Now().UTC(); claimAt.Before(wallNow) {
		claimAt = wallNow.Add(time.Second)
	}
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(claimAt))
	require.NoError(t, err, "claim changed-config continuation")
	if !found || claim.Kind != executionstore.AgentWorkModel || claim.Model.ModelCallContextID != uuid.Nil {
		t.Fatalf("changed-config continuation = %+v found=%v, want fresh model work", claim, found)
	}
	changedTurn := modelWorkExecutionFromClaimForKernelTest(claim, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, changedTurn), "execute changed-config continuation")
	require.Equal(t, 2, oldModel.respondedCount(), "provider requests old/new")
	require.Equal(t, 1, newModel.respondedCount(), "provider requests old/new")
	var compactionCount, sourceAdjustedCompactions int
	var freshConfigID uuid.UUID
	var freshAttempt int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (
		         WHERE state = 'failed'
		           AND recovery_kind = 'reduce_compaction_source'
		       )
		FROM model_call_contexts
		WHERE project_id = $1 AND agent_id = $2 AND operation_kind = 'compaction'`,
		kernelTestProjectID,
		agentID,
	).Scan(&compactionCount, &sourceAdjustedCompactions), "load truncated compaction lineage")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT context.agent_config_id, context.attempt_number
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.operation_kind = 'normal'
		  AND context.agent_config_id = $3
		  AND context.state = 'succeeded'`,
		kernelTestProjectID,
		agentID,
		changeResult.AgentConfig.ID,
	).Scan(&freshConfigID, &freshAttempt), "load changed-config model context")
	require.Equal(t, 1, compactionCount, "compactions")
	require.Equal(t, 1, sourceAdjustedCompactions, "source-adjusted compactions")
	require.Equal(t, changeResult.AgentConfig.ID, freshConfigID, "fresh context config")
	require.Equal(t, 1, freshAttempt, "fresh context attempt")
}

func TestAgentExecutorSteeringStartsFreshFrontierDuringCompactionRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/compaction-retry-supersession", now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "compaction-retry-supersession",
		responses: []model.Response{{
			ID:         "resp_before_compaction_retry_supersession",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "settled history"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history", now.Add(time.Second))
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Second) },
	}
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute seed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release seed runtime")

	retryAfterSeconds := int64(3600)
	retryModel := &sequenceKernelModel{
		providerModelSlug: "compaction-retry-supersession",
		errs: []error{
			nil,
			model.ProviderError{
				Kind:       model.ErrorKindRateLimit,
				Source:     "test-provider",
				Code:       "rate_limited",
				Message:    "retry compaction later",
				RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
			},
		},
		responses: []model.Response{
			{
				ID:         "resp_context_window_before_new_input",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "context window exceeded"}},
				StopReason: model.StopReasonContextWindow,
			},
			{
				ID:         "resp_after_compaction_retry_supersession",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "handled the newer input"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	currentNow := now.Add(4 * time.Second)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, retryModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return currentNow },
	}
	overflowTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "trigger compaction retry",
		now.Add(3*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, overflowTurn), "execute overflow and retrying compaction")
	require.Equal(t, 2, retryModel.respondedCount(), "prepared requests")
	var blockedContextID, compactionContextID uuid.UUID
	var compactionRetryAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT parent.id, compaction.id, compaction.retry_at
		FROM model_call_contexts parent
		JOIN model_call_contexts compaction
		  ON compaction.project_id = parent.project_id
		 AND compaction.agent_id = parent.agent_id
		 AND compaction.input_event_sequence = parent.input_event_sequence
		WHERE parent.project_id = $1
		  AND parent.agent_id = $2
		  AND parent.input_event_sequence = $3
		  AND parent.state = 'failed'
		  AND parent.recovery_kind = 'compact'
		  AND compaction.state = 'failed'
		  AND compaction.recovery_kind = 'retry'`,
		kernelTestProjectID,
		agentID,
		overflowTurn.OpeningEventSequence,
	).Scan(&blockedContextID, &compactionContextID, &compactionRetryAt), "load retrying compaction lineage")
	require.True(t, compactionRetryAt.After(now.Add(30*time.Minute)),
		"compaction retry_at = %s, want provider backoff well after new input", compactionRetryAt)
	replayedRetry, err := fixture.Store.Execution().ClaimNextModelCallContext(
		ctx,
		executionstore.ClaimNextModelCallContextInput{
			ProjectID: kernelTestProjectID, AgentID: agentID,
			PredecessorModelCallContextID: compactionContextID,
			RuntimeLockID:                 overflowTurn.RuntimeLockID,
		},
	)
	require.NoError(t, err, "claim compaction before retry deadline")
	if replayedRetry.Created || replayedRetry.Claimed || replayedRetry.Context.ID != compactionContextID ||
		replayedRetry.Context.RetryAt == nil || !replayedRetry.Context.RetryAt.Equal(compactionRetryAt) {
		t.Fatalf("early compaction claim = %+v, want existing deadline %s", replayedRetry, compactionRetryAt)
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		overflowTurn.RuntimeLockID), "release compaction retry runtime")

	newInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      kernelTestProjectID,
			AgentID:        agentID,
			Actor:          kernelTestOmnaraActorParams(t, userID),
			ContentBlocks:  mustKernelJSON([]map[string]string{{"type": "text", "text": "newer input"}}),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "steering-supersedes-compaction-retry",
		},
	)
	require.NoError(t, err, "create steering input during compaction retry")
	currentNow = now.Add(6 * time.Second)
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim steering input during compaction retry")
	if !found || claim.Kind != executionstore.AgentWorkModel || claim.Model.ModelCallContextID != uuid.Nil ||
		len(claim.Model.InputIDs) != 2 || claim.Model.InputIDs[0] != overflowTurn.InputIDs[0] ||
		claim.Model.InputIDs[1] != newInput.ID {
		t.Fatalf("steering input claim = %+v found=%v, want unanswered overflow plus steering", claim, found)
	}
	freshTurn := modelWorkExecutionFromClaimForKernelTest(claim, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, freshTurn), "execute fresh input after compaction retry")

	var blockedState, compactionState executionstore.ModelCallState
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT
		  (SELECT state FROM model_call_contexts
		   WHERE project_id = $1 AND agent_id = $2 AND id = $3),
		  (SELECT state FROM model_call_contexts
		   WHERE project_id = $1 AND agent_id = $2 AND id = $4)`,
		kernelTestProjectID,
		agentID,
		blockedContextID,
		compactionContextID,
	).Scan(&blockedState, &compactionState), "load prior compaction lineage")
	var freshState executionstore.ModelCallState
	var freshAttemptNumber int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT context.state, context.attempt_number
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.operation_kind = 'normal'
		  AND context.input_event_sequence = (
			    SELECT event.sequence
			    FROM agent_events event
			    JOIN agents event_agent ON event_agent.id = event.agent_id
			    WHERE event_agent.project_id = $1
			      AND event.agent_id = $2
		      AND event.agent_input_id = $3
		  )`,
		kernelTestProjectID,
		agentID,
		newInput.ID,
	).Scan(&freshState, &freshAttemptNumber), "load fresh context after compaction retry")
	require.Equal(t, executionstore.ModelCallContextFailed, blockedState, "contexts blocked")
	require.Equal(t, executionstore.ModelCallContextFailed, compactionState, "contexts blocked")
	require.Equal(t, executionstore.ModelCallContextSucceeded, freshState, "contexts blocked")
	require.Equal(t, 1, freshAttemptNumber, "contexts blocked")
}
