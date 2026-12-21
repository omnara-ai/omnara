//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/compaction"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorCarriesReplayRejectionThroughCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/replay-compaction-model", now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "replay-compaction-model",
		responses: []model.Response{
			{
				ID: "resp-replay-compaction-padding",
				Content: []model.ResponsePart{
					{Type: model.ResponsePartTypeText, Text: "disposable old history accepted"},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID: "resp-replay-compaction-seed",
				Content: []model.ResponsePart{
					{Type: model.ResponsePartTypeText, Text: "recent history that must remain exact"},
				},
				StopReason: model.StopReasonEndTurn,
				ProviderReplay: json.RawMessage(
					`[{"type":"reasoning","id":"rs_replay_compaction","encrypted_content":"large opaque replay"},` +
						`{"type":"message","id":"msg_replay_compaction","role":"assistant","content":` +
						`[{"type":"output_text","text":"recent history that must remain exact"}]}]`,
				),
			},
		},
	}
	seedNow := now.Add(2 * time.Second)
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return seedNow },
	}
	paddingTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, strings.Repeat("disposable padding ", 6_000),
		now.Add(time.Second))
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, paddingTurn), "execute disposable padding turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		paddingTurn.RuntimeLockID), "release disposable padding turn")

	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed replay-backed history",
		now.Add(3*time.Second))
	seedNow = now.Add(4 * time.Second)
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute replay-backed seed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release replay-backed seed turn")

	capabilities := model.Capabilities{ContextWindowTokens: 128_000, MaxOutputTokens: new(128)}
	modelClient := &sequenceKernelModel{
		providerModelSlug: "replay-compaction-model",
		capabilities:      capabilities,
		preparedInputTokenEstimatorForPolicy: func(
			bundle modelcontext.Bundle,
			policy model.RequestPolicy,
		) int {
			if bundle.ContextCheckpoint != nil {
				for _, message := range bundle.Messages {
					if strings.Contains(string(message.ProviderReplay), "rs_replay_compaction") &&
						policy.AllowsProviderReplay(message.Sequence) {
						return capabilities.ContextWindowTokens * 2
					}
				}
			}
			return 500
		},
		errs: []error{model.ProviderError{
			Kind:    model.ErrorKindReplayRejected,
			Source:  "test-provider",
			Code:    "invalid_encrypted_content",
			Message: "provider replay could not be decrypted",
		}},
		responses: []model.Response{
			{
				ID:         "resp-replay-compaction-overflow",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "context window exceeded"}},
				StopReason: model.StopReasonContextWindow,
			},
			{
				ID: "resp-replay-compaction-summary",
				Content: []model.ResponsePart{
					{Type: model.ResponsePartTypeText, Text: "The earlier replay-backed history was preserved."},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID: "resp-replay-compaction-final",
				Content: []model.ResponsePart{
					{Type: model.ResponsePartTypeText, Text: "continued after replay-aware compaction"},
				},
				StopReason: model.StopReasonEndTurn,
				ProviderReplay: json.RawMessage(
					`[{"type":"reasoning","id":"rs_after_compaction","encrypted_content":"new opaque replay"},` +
						`{"type":"message","id":"msg_after_compaction","role":"assistant","content":` +
						`[{"type":"output_text","text":"continued after replay-aware compaction"}]}]`,
				),
			},
			{
				ID:         "resp-replay-compaction-later",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "new replay remained eligible"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	currentNow := now.Add(6 * time.Second)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:    tools.Executor{Store: fixture.Store},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "trigger replay rejection before compaction",
		now.Add(5*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute replay-rejected attempt")

	currentNow = now.Add(7 * time.Second)
	retry := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, turn, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, retry), "execute context overflow and compaction")

	currentNow = now.Add(8 * time.Second)
	continuation := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, retry, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, continuation), "execute post-compaction continuation")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		continuation.RuntimeLockID), "release post-compaction continuation")

	laterTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"continue with replay created after the rejection", now.Add(9*time.Second))
	currentNow = now.Add(10 * time.Second)
	require.NoError(t, executor.ExecuteModelWork(ctx, laterTurn), "execute later turn")

	require.Equal(t, 5, modelClient.respondedCount(), "provider requests")
	rejectedFrontier := turn.OpeningEventSequence
	require.Equal(t, int64(0), modelClient.responded[0].Policy.ProviderReplayCutoffEventSequence,
		"initial normal request did not begin with provider replay enabled")
	require.NotEqual(t, 0, len(modelClient.responded[0].ProviderReplays),
		"initial normal request did not contain the replay needed by the test")
	require.Equal(t, rejectedFrontier, modelClient.responded[1].Policy.ProviderReplayCutoffEventSequence,
		"normal retry replay cutoff")
	require.Equal(t, rejectedFrontier, modelClient.responded[3].Policy.ProviderReplayCutoffEventSequence,
		"post-compaction replay cutoff")
	postCompactionRequest := string(modelClient.responded[3].ProviderRequest)
	if strings.Contains(postCompactionRequest, "disposable padding") ||
		!strings.Contains(postCompactionRequest, "recent history that must remain exact") ||
		!strings.Contains(postCompactionRequest, "earlier replay-backed history was preserved") {
		t.Fatalf("post-compaction request did not preserve the intended context: %s", postCompactionRequest)
	}

	checkpointProjections := 0
	for _, prepared := range modelClient.prepared {
		if prepared.ContextCheckpoints == 0 {
			continue
		}
		checkpointProjections++
		for index, replay := range prepared.ProviderReplays {
			if strings.Contains(string(replay), "rs_replay_compaction") &&
				prepared.Policy.AllowsProviderReplay(prepared.ProviderReplaySequences[index]) {
				t.Fatalf("checkpoint projection allowed replay from the rejected history")
			}
		}
	}
	require.GreaterOrEqual(t, checkpointProjections, 3, "checkpoint projections")

	var checkpoints int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&checkpoints), "count replay-aware checkpoints")
	require.Equal(t, 1, checkpoints, "replay-aware checkpoints")

	laterRequest := modelClient.responded[4]
	var oldReplaySequence, newReplaySequence int64
	for index, replay := range laterRequest.ProviderReplays {
		switch {
		case strings.Contains(string(replay), "rs_replay_compaction"):
			oldReplaySequence = laterRequest.ProviderReplaySequences[index]
		case strings.Contains(string(replay), "rs_after_compaction"):
			newReplaySequence = laterRequest.ProviderReplaySequences[index]
		}
	}
	require.NotEqual(t, int64(0), oldReplaySequence, "later request cutoff=%d",
		laterRequest.Policy.ProviderReplayCutoffEventSequence)
	require.NotEqual(t, int64(0), newReplaySequence, "later request cutoff=%d",
		laterRequest.Policy.ProviderReplayCutoffEventSequence)
	require.False(t, laterRequest.Policy.AllowsProviderReplay(oldReplaySequence), "later request cutoff=%d",
		laterRequest.Policy.ProviderReplayCutoffEventSequence)
	require.True(t, laterRequest.Policy.AllowsProviderReplay(newReplaySequence), "later request cutoff=%d",
		laterRequest.Policy.ProviderReplayCutoffEventSequence)
}

func TestAgentExecutorCompactsAndRetriesAfterProviderContextWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "run_command")

	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{{
			ID:         "resp_first",
			Content:    []model.ResponsePart{{Type: "text", Text: "first turn accepted"}},
			StopReason: model.StopReasonEndTurn,
			Usage:      model.Usage{InputTokens: modelenvelope.Reported(10), OutputTokens: modelenvelope.Reported(4)},
		}},
	}
	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history before overflow",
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

	retryModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{
				ID:         "resp_context_window",
				Content:    []model.ResponsePart{{Type: "text", Text: "context window exceeded"}},
				StopReason: model.StopReasonContextWindow,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(128000)},
			},
			{
				ID:         "resp_summary",
				Content:    []model.ResponsePart{{Type: "text", Text: "The earlier turn established seed history."}},
				StopReason: model.StopReasonEndTurn,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(20), OutputTokens: modelenvelope.Reported(8)},
			},
			{
				ID:         "resp_after_compaction",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued after compaction"}},
				StopReason: model.StopReasonEndTurn,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(12), OutputTokens: modelenvelope.Reported(5)},
			},
		},
	}
	retryTurn := fixture.admitSteeringInputsTurn(t, ctx, agentID, userID,
		[]string{"trigger context window retry", "second opening steering input"}, fixture.Now.Add(3*time.Second))
	executor := AgentExecutor{
		Store:               fixture.Store,
		ModelResolver:       liveTestModelResolver(fixture.Store, retryModel),
		ToolExecutor:        tools.Executor{Store: fixture.Store},
		Now:                 func() time.Time { return fixture.Now.Add(4 * time.Second) },
		SafetyIdentifierKey: []byte("kernel-test-safety-identifier-key"),
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, retryTurn), "execute retry turn")
	require.Len(t, retryTurn.InputIDs, 2, "retry turn input ids")
	require.Equal(t, 2, retryModel.respondedCount(), "retry model prepared")
	require.NotEqual(t, 0, len(retryModel.responded[0].ToolSpecs),
		"normal request omitted the configured tool needed to make the compaction assertion meaningful")
	require.Len(t, retryModel.responded[1].ToolSpecs, 0, "compaction request exposed tools")
	normalSafetyID := retryModel.responded[0].Bundle.SafetyIdentifier
	wantSafetyID := executor.safetyIdentifier(kernelTestOrgID)
	compactionSafetyID := retryModel.responded[1].Bundle.SafetyIdentifier
	require.Equal(t, wantSafetyID, normalSafetyID, "safety identifiers")
	require.Equal(t, wantSafetyID, compactionSafetyID, "safety identifiers")
	var completedCompactionContextID uuid.UUID
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT id
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
  AND state = 'succeeded'
ORDER BY input_event_sequence DESC, source_event_sequence_end DESC, attempt_number DESC
LIMIT 1
`, kernelTestProjectID, agentID).Scan(&completedCompactionContextID), "load completed compaction context id")
	replayedClaim, err := fixture.Store.Execution().ClaimNextModelCallContext(
		ctx,
		executionstore.ClaimNextModelCallContextInput{
			ProjectID: kernelTestProjectID, AgentID: agentID,
			PredecessorModelCallContextID: completedCompactionContextID,
			RuntimeLockID:                 retryTurn.RuntimeLockID,
		},
	)
	if err != nil || replayedClaim.Created || replayedClaim.Claimed {
		t.Fatalf("completed compaction created another claim: claim=%+v err=%v", replayedClaim, err)
	}
	finalTurn := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, retryTurn, fixture.Now.Add(5*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute post-compaction turn")
	require.Equal(t, 3, retryModel.respondedCount(), "retry model prepared")
	summaryRequest := string(retryModel.responded[1].ProviderRequest)
	if !strings.Contains(summaryRequest, "first turn accepted") ||
		!strings.Contains(summaryRequest, "seed history before overflow") {
		t.Fatalf("compaction summary request did not include semantic history: %s", summaryRequest)
	}
	retryRequest := string(retryModel.responded[2].ProviderRequest)
	require.Contains(t, retryRequest, "The earlier turn established seed history.",
		"retry request did not include checkpoint summary: %s", retryRequest)

	var checkpoints int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, agentID).
		Scan(&checkpoints), "count checkpoints")
	require.Equal(t, 1, checkpoints, "checkpoint count")
	var retryContexts int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
		FROM model_call_contexts mcc
		JOIN context_checkpoints checkpoint
		  ON checkpoint.agent_id = mcc.agent_id
		JOIN agent_events checkpoint_event
		  ON checkpoint_event.agent_id = checkpoint.agent_id
		 AND checkpoint_event.context_checkpoint_id = checkpoint.id
		JOIN LATERAL (
		  SELECT opening.turn_id
		  FROM agent_events opening
		  WHERE opening.agent_id = mcc.agent_id
		    AND opening.is_opening_event
		    AND opening.sequence <= mcc.input_event_sequence
		  ORDER BY opening.sequence DESC, opening.id DESC
		  LIMIT 1
		) context_turn ON true
		WHERE mcc.project_id = $1
		  AND mcc.agent_id = $2
		  AND mcc.operation_kind = 'normal'
		  AND mcc.state = 'succeeded'
		  AND mcc.input_event_sequence >= checkpoint_event.sequence
		  AND context_turn.turn_id = $3`,
		kernelTestProjectID,
		agentID,
		retryTurn.TurnID).Scan(&retryContexts), "count retry context checkpoint refs")
	require.Equal(t, 1, retryContexts, "retry context checkpoint refs")
	var outputBlocks int
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND block.block_kind = 'text' AND block.text_content = 'continued after compaction'`,
		kernelTestProjectID, agentID, retryTurn.TurnID,
	).
		Scan(&outputBlocks); err != nil {
		t.Fatalf("count final output blocks: %v", err)
	}
	require.Equal(t, 1, outputBlocks, "final output block count")
}

func TestAgentExecutorReplaysOverflowWhenPlanningIsInterruptedBeforeHandoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_interrupted_compaction_seed",
			Content:    []model.ResponsePart{{Type: "text", Text: "closed history before interrupted compaction"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"seed compactable history before the interrupted overflow", fixture.Now.Add(time.Second))
	require.NoError(t, (AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}).ExecuteModelWork(ctx, seedTurn), "execute interrupted-compaction seed")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release interrupted-compaction seed runtime")

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{
				ID:         "resp_overflow_before_interrupted_handoff",
				Content:    []model.ResponsePart{{Type: "text", Text: "context window exceeded before handoff"}},
				StopReason: model.StopReasonContextWindow,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(128000)},
			},
			{
				ID:         "resp_overflow_after_ambiguous_replay",
				Content:    []model.ResponsePart{{Type: "text", Text: "context window exceeded on replay"}},
				StopReason: model.StopReasonContextWindow,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(128000)},
			},
			{
				ID: "resp_summary_after_ambiguous_replay",
				Content: []model.ResponsePart{
					{Type: "text", Text: "The earlier compactable history was preserved after recovery."},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_final_after_ambiguous_replay",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued after interrupted compaction recovery"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
		afterRespond: func(response model.Response) {
			if response.ID == "resp_overflow_before_interrupted_handoff" {
				cancelAttempt()
			}
		},
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"trigger an overflow whose first maintenance plan is interrupted", fixture.Now.Add(3*time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
	}
	require.ErrorIs(t, executor.ExecuteModelWork(attemptCtx, turn), context.Canceled,
		"interrupted maintenance planning error")
	require.Equal(t, 1, modelClient.respondedCount(), "requests before interrupted handoff")

	var interruptedContextID uuid.UUID
	if err := fixture.Pool.QueryRow(ctx, `
SELECT id
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND input_event_sequence = $3
  AND operation_kind = 'normal'
  AND state = 'started'
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&interruptedContextID); err != nil {
		t.Fatalf("load normal context left active before handoff: %v", err)
	}
	assertNoInterruptedCompactionArtifacts := func(stage string) {
		t.Helper()
		var compactions, checkpoints int
		require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND operation_kind = 'compaction'
`, kernelTestProjectID, agentID).Scan(&compactions), "count compactions %s", stage)
		require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&checkpoints), "count checkpoints %s", stage)
		require.Equal(t, 0, compactions, "compactions/checkpoints %s", stage)
		require.Equal(t, 0, checkpoints, "compactions/checkpoints %s", stage)
	}
	assertNoInterruptedCompactionArtifacts("before runtime release")

	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		turn.RuntimeLockID), "release runtime after interrupted maintenance planning")
	interrupted, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
		interruptedContextID)
	require.NoError(t, err, "load interrupted overflow context")
	require.True(t, found, "load interrupted overflow context")
	if interrupted.State != executionstore.ModelCallContextFailed ||
		interrupted.RecoveryKind != executionstore.ModelCallRecoveryRetry ||
		interrupted.ErrorCode != "runtime_released_before_model_result_acceptance" ||
		interrupted.RetryAt == nil ||
		!kernelModelCallOutcomeAmbiguous(t, interrupted.ErrorDetails) {
		t.Fatalf("interrupted overflow context = %+v", interrupted)
	}
	assertNoInterruptedCompactionArtifacts("after runtime release")

	claimAt := interrupted.RetryAt.Add(time.Second)
	if wallNow := time.Now().UTC(); claimAt.Before(wallNow) {
		claimAt = wallNow.Add(time.Second)
	}
	retryClaim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(claimAt))
	require.NoError(t, err, "claim ambiguous overflow replay")
	if !found || retryClaim.Kind != executionstore.AgentWorkModel ||
		retryClaim.Model.ModelCallContextID != interruptedContextID {
		t.Fatalf("ambiguous overflow replay claim = %+v found=%v", retryClaim, found)
	}
	retryWork := modelWorkExecutionFromClaimForKernelTest(retryClaim, claimAt)
	executor.Now = func() time.Time { return claimAt }
	require.NoError(t, executor.ExecuteModelWork(ctx, retryWork), "execute ambiguous overflow replay and compaction")
	require.Equal(t, 3, modelClient.respondedCount(), "requests through replay compaction")

	finalNow := claimAt.Add(time.Second)
	finalWork := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, retryWork, finalNow)
	executor.Now = func() time.Time { return finalNow }
	require.NoError(t, executor.ExecuteModelWork(ctx, finalWork),
		"execute continuation after interrupted compaction recovery")
	require.Equal(t, 4, modelClient.respondedCount(), "total requests after interrupted compaction recovery")
	require.Contains(t, string(modelClient.responded[2].ProviderRequest), "closed history before interrupted compaction",
		"replayed compaction summary omitted closed history")
	require.Contains(t, string(modelClient.responded[3].ProviderRequest),
		"The earlier compactable history was preserved after recovery.", "continued request omitted recovered checkpoint")

	var ambiguousRetries, compactFailures, successfulCompactions, successfulContinuations int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*) FILTER (
         WHERE context.operation_kind = 'normal'
           AND context.state = 'failed'
           AND context.recovery_kind = 'retry'
           AND context.error_code = 'runtime_released_before_model_result_acceptance'
       ),
       count(*) FILTER (
         WHERE context.operation_kind = 'normal'
           AND context.state = 'failed'
           AND context.recovery_kind = 'compact'
           AND context.error_kind = 'context_window'
       ),
       count(*) FILTER (
         WHERE context.operation_kind = 'compaction'
           AND context.state = 'succeeded'
       ),
       count(*) FILTER (
         WHERE context.operation_kind = 'normal'
           AND context.state = 'succeeded'
       )
FROM model_call_contexts context
JOIN LATERAL (
  SELECT opening.turn_id
  FROM agent_events opening
  WHERE opening.agent_id = context.agent_id
    AND opening.is_opening_event
    AND opening.sequence <= context.input_event_sequence
  ORDER BY opening.sequence DESC, opening.id DESC
  LIMIT 1
) context_turn ON true
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context_turn.turn_id = $3
`, kernelTestProjectID, agentID, turn.TurnID).Scan(&ambiguousRetries, &compactFailures, &successfulCompactions,
		&successfulContinuations), "load interrupted compaction recovery chain")
	require.Equal(t, 1, ambiguousRetries, "recovery chain ambiguous/compact/summary/continuation")
	require.Equal(t, 1, compactFailures, "recovery chain ambiguous/compact/summary/continuation")
	require.Equal(t, 1, successfulCompactions, "recovery chain ambiguous/compact/summary/continuation")
	require.Equal(t, 1, successfulContinuations, "recovery chain ambiguous/compact/summary/continuation")
	var checkpoints, finalOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&checkpoints), "count recovered checkpoints")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.turn_id = $3
  AND block.text_content = 'continued after interrupted compaction recovery'
`, kernelTestProjectID, agentID, turn.TurnID).Scan(&finalOutputs), "count interrupted-compaction final outputs")
	require.Equal(t, 1, checkpoints, "recovered checkpoints/final outputs")
	require.Equal(t, 1, finalOutputs, "recovered checkpoints/final outputs")
}

func TestAgentExecutorStopsManagedCompactionAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journey := newManagedCompactionAdmissionJourney(t, ctx, "resp_managed_context_window")
	notices := 0
	journey.executor.OnModelFailure = func(ctx context.Context, _, _, _ uuid.UUID) error {
		assertDurableModelErrorForKernelTest(t, ctx, journey.fixture, journey.agentID, journey.turn.TurnID,
			string(modelprotocol.ErrorKindRuntime), storeerr.ManagedWorkAdmissionDeniedCode)
		notices++
		return nil
	}
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, journey.turn), "execute managed context-window attempt")
	require.Equal(t, 1, notices, "failure notifications")
	require.Equal(t, 1, journey.model.respondedCount(), "provider requests after denied compaction")
	var compactableParents, deniedCompactions, checkpoints int
	require.NoError(t, journey.fixture.Pool.QueryRow(ctx, `
SELECT count(*) FILTER (
           WHERE operation_kind = 'normal'
             AND state = 'failed'
             AND recovery_kind = 'compact'
       ),
       count(*) FILTER (
           WHERE operation_kind = 'compaction'
             AND state = 'failed'
             AND recovery_kind IS NULL
             AND error_code = $3
       )
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2
`, kernelTestProjectID, journey.agentID, storeerr.ManagedWorkAdmissionDeniedCode).Scan(&compactableParents,
		&deniedCompactions), "load denied managed compaction contexts")
	require.NoError(t, journey.fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, journey.agentID).Scan(&checkpoints), "count checkpoints after denied managed compaction")
	require.Equal(t, 1, compactableParents, "managed compaction parents/denials/checkpoints")
	require.Equal(t, 1, deniedCompactions, "managed compaction parents/denials/checkpoints")
	require.Equal(t, 0, checkpoints, "managed compaction parents/denials/checkpoints")
}

func TestAgentExecutorStopsManagedCompactionRetryAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journey := newManagedCompactionAdmissionJourney(t, ctx, "")
	notices := 0
	journey.executor.OnModelFailure = func(ctx context.Context, _, _, _ uuid.UUID) error {
		assertDurableModelErrorForKernelTest(t, ctx, journey.fixture, journey.agentID, journey.turn.TurnID,
			string(modelprotocol.ErrorKindRuntime), storeerr.ManagedWorkAdmissionDeniedCode)
		notices++
		return nil
	}
	journey.model.errs = []error{nil, model.ProviderError{
		Kind:    model.ErrorKindTransient,
		Source:  "test-provider",
		Message: "retry compaction",
	}}
	journey.executor.ModelRetryDelay = immediateKernelModelRetryDelay
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, journey.turn), "execute retryable managed compaction")
	require.Equal(t, 2, journey.model.respondedCount(), "provider requests through retryable compaction")
	require.Equal(t, 0, notices, "retryable failure notifications")

	journey.fixture.setManagedWorkAdmission(t, ctx, false)
	retry := continueTurnOnNewLeaseForKernelTest(t, ctx, journey.fixture, journey.turn,
		journey.fixture.Now.Add(time.Minute))
	journey.executor.Now = func() time.Time { return journey.fixture.Now.Add(time.Minute) }
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, retry), "deny managed compaction retry")
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, retry), "replay denied compaction retry")
	require.Equal(t, 1, notices, "failure notifications after replay")
	require.Equal(t, 2, journey.model.respondedCount(), "provider requests after denied compaction retry")
	var retryable, denied int
	require.NoError(t, journey.fixture.Pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE recovery_kind = 'retry'),
       count(*) FILTER (
           WHERE recovery_kind IS NULL
             AND error_code = $3
       )
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
`, kernelTestProjectID, journey.agentID, storeerr.ManagedWorkAdmissionDeniedCode).Scan(&retryable,
		&denied), "load managed compaction retry contexts")
	require.Equal(t, 1, retryable, "managed compaction retryable/denied contexts")
	require.Equal(t, 1, denied, "managed compaction retryable/denied contexts")
}

func TestManagedCompactionSourceReplacementStopsAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journey := newManagedCompactionAdmissionJourney(t, ctx, "")
	_, err := journey.fixture.Store.Execution().MaxEventSequence(ctx, kernelTestProjectID, journey.agentID)
	require.NoError(t, err, "load managed replacement frontier")

	prepared1, err := journey.fixture.Store.Execution().PrepareNormalModelCall(
		ctx,
		executionstore.PrepareNormalModelCallInput{
			ProjectID:       kernelTestProjectID,
			AgentID:         journey.agentID,
			RuntimeLockID:   journey.turn.RuntimeLockID,
			OpeningInputIDs: journey.turn.InputIDs,
		},
	)
	parent := prepared1.Claim

	require.NoError(t, err, "claim managed replacement parent")
	sourceEnd := journey.turn.OpeningEventSequence - 1
	handoff, err := journey.fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parent.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          kernelTestProjectID,
				AgentID:            journey.agentID,
				ModelCallContextID: parent.Context.ID,
				RuntimeLockID:      journey.turn.RuntimeLockID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          model.ErrorKindContextWindow,
				ErrorCode:          "context_window",
				ErrorMessage:       "model context exceeded",
			},
			SourceEventSequenceEnd: sourceEnd,
		},
	)
	require.NoError(t, err, "claim managed compaction before replacement")
	if handoff.BoundaryPreempted || !handoff.CompactionCall.Created || !handoff.CompactionCall.Claimed {
		t.Fatalf("managed compaction handoff = %+v, want newly claimed context", handoff)
	}

	journey.fixture.setManagedWorkAdmission(t, ctx, false)
	replacementEnd := sourceEnd - 1
	replacement, err := journey.fixture.Store.Execution().ReplaceCompactionSource(
		ctx,
		executionstore.ReplaceCompactionSourceInput{
			ProjectID:                  kernelTestProjectID,
			AgentID:                    journey.agentID,
			RuntimeLockID:              journey.turn.RuntimeLockID,
			ModelCallContextID:         handoff.CompactionCall.Context.ID,
			ErrorKind:                  model.ErrorKindPayloadTooLarge,
			ErrorCode:                  "request_too_large",
			ErrorMessage:               "compaction source is too large",
			NextSourceEventSequenceEnd: replacementEnd,
		},
	)
	require.NoError(t, err, "deny managed compaction source replacement")
	claim := replacement.CompactionCall
	if replacement.BoundaryPreempted || !claim.Created || claim.Claimed ||
		claim.Context.State != executionstore.ModelCallContextFailed ||
		claim.Context.RecoveryKind != "" ||
		claim.Context.ErrorCode != storeerr.ManagedWorkAdmissionDeniedCode ||
		claim.Context.SourceEventSequenceEnd == nil ||
		*claim.Context.SourceEventSequenceEnd != replacementEnd {
		t.Fatalf("managed replacement claim = %+v, want terminal admission denial", replacement)
	}
	assertDurableModelErrorForKernelTest(t, ctx, journey.fixture, journey.agentID, journey.turn.TurnID,
		string(modelprotocol.ErrorKindRuntime), storeerr.ManagedWorkAdmissionDeniedCode)
}

func TestAgentExecutorStopsManagedPostCompactionAttemptAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journey := newManagedCompactionAdmissionJourney(t, ctx, "resp_managed_summary")
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, journey.turn), "execute managed compaction")
	require.Equal(t, 2, journey.model.respondedCount(), "provider requests through compaction")
	continuation := continueTurnOnNewLeaseForKernelTest(t, ctx, journey.fixture, journey.turn,
		journey.fixture.Now.Add(5*time.Second))
	require.NoError(t, journey.executor.ExecuteModelWork(ctx, continuation), "deny managed post-compaction attempt")
	require.Equal(t, 2, journey.model.respondedCount(), "provider requests after denied post-compaction attempt")
	assertDurableModelErrorForKernelTest(t, ctx, journey.fixture, journey.agentID, journey.turn.TurnID,
		string(modelprotocol.ErrorKindRuntime), storeerr.ManagedWorkAdmissionDeniedCode)
	var deniedCheckpointContinuations int
	require.NoError(t, journey.fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM model_call_contexts context
JOIN agent_events checkpoint_event ON checkpoint_event.agent_id = context.agent_id
  AND checkpoint_event.sequence = context.input_event_sequence
  AND checkpoint_event.event_kind = 'context_checkpoint'
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.operation_kind = 'normal'
  AND context.state = 'failed'
  AND context.recovery_kind IS NULL
  AND context.error_code = $3
`, kernelTestProjectID, journey.agentID, storeerr.ManagedWorkAdmissionDeniedCode).Scan(
		&deniedCheckpointContinuations,
	), "load denied checkpoint continuation")
	require.Equal(t, 1, deniedCheckpointContinuations, "denied checkpoint continuations")
}

type managedCompactionAdmissionJourney struct {
	fixture  kernelFixture
	agentID  uuid.UUID
	turn     ModelWorkExecution
	executor AgentExecutor
	model    *sequenceKernelModel
}

func newManagedCompactionAdmissionJourney(
	t *testing.T,
	ctx context.Context,
	closeAfterResponseID string,
) managedCompactionAdmissionJourney {
	t.Helper()
	fixture := newKernelFixture(t, ctx)
	fixture.provisionClusterModel(t, ctx, "managed-compaction-prod", "managed-compaction-model")
	agentID, userID := fixture.createAgent(t, ctx, "managed-compaction/managed-compaction-model", fixture.Now,
		"run_command")
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed managed history before overflow",
		fixture.Now.Add(time.Second))
	seedModel := &sequenceKernelModel{
		providerModelSlug: "managed-compaction-model",
		responses: []model.Response{{
			ID:         "resp_managed_seed",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "managed seed accepted"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	require.NoError(t, (AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}).ExecuteModelWork(ctx, seedTurn), "execute managed compaction seed")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release managed compaction seed runtime")
	modelClient := &sequenceKernelModel{
		providerModelSlug: "managed-compaction-model",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{
				ID:         "resp_managed_context_window",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "context window exceeded"}},
				StopReason: model.StopReasonContextWindow,
			},
			{
				ID:         "resp_managed_summary",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "Managed history summary."}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_managed_continuation",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "continued"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	modelClient.afterRespond = func(response model.Response) {
		if response.ID == closeAfterResponseID {
			fixture.setManagedWorkAdmission(t, ctx, false)
		}
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "trigger managed context compaction",
		fixture.Now.Add(3*time.Second))
	return managedCompactionAdmissionJourney{
		fixture: fixture,
		agentID: agentID,
		turn:    turn,
		executor: AgentExecutor{
			Store:         fixture.Store,
			ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
			ToolExecutor:  tools.Executor{Store: fixture.Store},
			Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
		},
		model: modelClient,
	}
}

func TestCompactionExhaustsMalformedResponsesWithoutPersistingUnsafeEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed history for malformed compaction response",
		fixture.Now.Add(time.Second))
	seedModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_malformed_compaction_seed",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "closed seed output"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute malformed compaction seed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release malformed compaction seed runtime")

	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "continue after the closed seed",
		fixture.Now.Add(3*time.Second))
	frontier, err := fixture.Store.Execution().MaxEventSequence(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err, "load malformed compaction frontier")

	runNow := fixture.Now.Add(4 * time.Second)
	prepared2, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       kernelTestProjectID,
			AgentID:         agentID,
			RuntimeLockID:   turn.RuntimeLockID,
			OpeningInputIDs: turn.InputIDs,
		})
	parent := prepared2.Claim

	require.NoError(t, err, "claim malformed compaction parent")
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parent.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          kernelTestProjectID,
				AgentID:            agentID,
				ModelCallContextID: parent.Context.ID,
				RuntimeLockID:      turn.RuntimeLockID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          model.ErrorKindContextWindow,
				ErrorCode:          "configured_input_budget_exceeded",
				ErrorMessage:       "The prepared model request exceeds the configured input budget.",
			},
			SourceEventSequenceEnd: turn.OpeningEventSequence - 1,
		},
	)
	require.NoError(t, err, "record malformed compaction parent overflow")
	if handoff.BoundaryPreempted || !handoff.CompactionCall.Created || !handoff.CompactionCall.Claimed {
		t.Fatalf("malformed compaction handoff = %+v, want newly claimed child", handoff)
	}
	require.NoError(t, storagetest.DeleteAgentWakeup(ctx, fixture.Pool, kernelTestProjectID, agentID),
		"clear malformed compaction parent wakeup")

	maxAttempts := executionpolicy.MaxModelCallRetriesPerOperation + 1
	malformedResponses := make([]model.Response, maxAttempts)
	for index := range malformedResponses {
		malformedResponses[index] = model.Response{
			ID:                      "resp\x00malformed_compaction_" + strconv.Itoa(index+1),
			ServedProviderModelSlug: "served\x00malformed_compaction",
			Content:                 []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "complete summary"}},
			StopReason:              model.StopReasonEndTurn,
		}
	}
	compactionModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(256)},
		responses:         malformedResponses,
	}
	currentNow := runNow
	runner := compaction.Runner{
		Store:           fixture.Store.Execution(),
		Resolver:        liveTestModelResolver(fixture.Store, compactionModel),
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	runInput := compaction.RunInput{
		Plan: compaction.Plan{
			ProjectID:          kernelTestProjectID,
			AgentID:            agentID,
			InputEventSequence: frontier,
			EventSequenceStart: 1,
			EventSequenceEnd:   turn.OpeningEventSequence - 1,
		},
		TurnID:               turn.TurnID,
		OpeningInputIDs:      turn.InputIDs,
		OpeningEventSequence: turn.OpeningEventSequence,
		RuntimeLockID:        turn.RuntimeLockID,
	}
	var result compaction.RunResult
	for attemptNumber := 1; attemptNumber <= maxAttempts; attemptNumber++ {
		claim := handoff.CompactionCall
		if attemptNumber > 1 {
			claim, err = fixture.Store.Execution().ClaimNextModelCallContext(
				ctx,
				executionstore.ClaimNextModelCallContextInput{
					ProjectID: kernelTestProjectID, AgentID: agentID,
					PredecessorModelCallContextID: result.ModelCallContextID,
					RuntimeLockID:                 turn.RuntimeLockID,
				},
			)
			if err != nil || !claim.Created || !claim.Claimed {
				t.Fatalf("claim malformed compaction retry %d: claim=%+v err=%v", attemptNumber, claim, err)
			}
		}
		result, err = runner.RunClaimed(ctx, runInput, claim)
		require.NoError(t, err, "run malformed compaction response attempt %d", attemptNumber)
		contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
			result.ModelCallContextID)
		require.NoError(t, err, "load malformed compaction attempt %d", attemptNumber)
		require.True(t, found, "load malformed compaction attempt %d", attemptNumber)
		wantRecoveryKind := executionstore.ModelCallRecoveryRetry
		wantState := compaction.RunRetryScheduled
		if attemptNumber == maxAttempts {
			wantRecoveryKind = ""
			wantState = compaction.RunTerminal
		}
		if result.State != wantState || contextRecord.AttemptNumber != attemptNumber ||
			contextRecord.State != executionstore.ModelCallContextFailed ||
			contextRecord.RecoveryKind != wantRecoveryKind || contextRecord.ErrorCode != "malformed_success_response" ||
			contextRecord.ProviderResponseID != "" ||
			!kernelModelCallOutcomeAmbiguous(t, contextRecord.ErrorDetails) {
			t.Fatalf("malformed compaction attempt %d result=%+v context=%+v", attemptNumber, result, contextRecord)
		}
		if attemptNumber < maxAttempts {
			if result.RetryAt == nil || contextRecord.RetryAt == nil ||
				!result.RetryAt.Equal(*contextRecord.RetryAt) {
				t.Fatalf("malformed compaction retry %d result=%+v context=%+v", attemptNumber, result, contextRecord)
			}
			currentNow = *result.RetryAt
		} else if result.RetryAt != nil || contextRecord.RetryAt != nil {
			t.Fatalf("terminal malformed compaction retained retry time: result=%+v context=%+v", result, contextRecord)
		}
	}
	require.Equal(t, maxAttempts, compactionModel.respondedCount(), "malformed compaction provider calls")
	var checkpoints int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
		FROM context_checkpoints checkpoint
		JOIN agents agent ON agent.id = checkpoint.agent_id
		WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`, kernelTestProjectID, agentID).Scan(
		&checkpoints,
	), "count malformed compaction checkpoints")
	require.Equal(t, 0, checkpoints, "malformed compaction published")
	var compactionState, producingState executionstore.ModelCallState
	var outputStopReason, blockKind, blockText string
	var contexts, outputCount, blockCount, wakeups, resumable int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		kernelTestProjectID, agentID, result.ModelCallContextID).Scan(&compactionState), "load terminal compaction context")
	if err := fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
	AND input_event_sequence = $3
	AND source_event_sequence_end = $4`,
		kernelTestProjectID, agentID, frontier, turn.OpeningEventSequence-1).Scan(&contexts); err != nil {
		t.Fatalf("count malformed compaction contexts: %v", err)
	}
	if err := fixture.Pool.QueryRow(ctx, `
SELECT context.state, output.stop_reason, count(DISTINCT output.id)::integer,
       count(block.id)::integer, min(block.block_kind), min(block.text_content)
FROM model_call_contexts context
JOIN model_outputs output ON output.agent_id = context.agent_id
  AND output.model_call_context_id = context.id
JOIN content_blocks block ON block.agent_id = output.agent_id
  AND block.owner_model_output_id = output.id
WHERE context.project_id = $1 AND context.agent_id = $2 AND context.id = $3
GROUP BY context.state, output.stop_reason`,
		kernelTestProjectID, agentID, result.ModelCallContextID).
		Scan(&producingState, &outputStopReason, &outputCount, &blockCount, &blockKind, &blockText); err != nil {
		t.Fatalf("load terminal compaction error output: %v", err)
	}
	snapshot, err := fixture.Store.Execution().IntegrationLoadExecution(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err, "load terminal compaction selection")
	if snapshot.Head.NormalContextID == result.ModelCallContextID && snapshot.Selection.TurnContinuable {
		resumable = 1
	}
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE
    agent.project_id = $1 AND wake.agent_id = $2`,
		kernelTestProjectID, agentID).Scan(&wakeups), "load terminal compaction continuation state")
	require.Equal(t, executionstore.ModelCallContextFailed, compactionState, "terminal malformed compaction state context")
	require.Equal(t, executionstore.ModelCallContextFailed, producingState, "terminal malformed compaction state context")
	require.Equal(t, maxAttempts, contexts, "terminal malformed compaction state context")
	require.Equal(t, "error", outputStopReason, "terminal malformed compaction state context")
	require.Equal(t, 1, outputCount, "terminal malformed compaction state context")
	require.Equal(t, 1, blockCount, "terminal malformed compaction state context")
	require.Equal(t, "error", blockKind, "terminal malformed compaction state context")
	require.Equal(t, "The model provider returned a malformed successful response.", blockText,
		"terminal malformed compaction state context")
	require.Equal(t, 0, wakeups, "terminal malformed compaction state context")
	require.Equal(t, 0, resumable, "terminal malformed compaction state context")
}

func TestAgentExecutorRecordsErrorWhenModelGrantDisappearsBeforeCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{{
			ID:         "resp_seed_before_revoke_compaction",
			Content:    []model.ResponsePart{{Type: "text", Text: "seed history before revoke compaction"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "seed before revoke compaction",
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

	var currentConfigID uuid.UUID
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT current_config_id FROM agents WHERE project_id = $1 AND id = $2`, kernelTestProjectID, agentID).
		Scan(&currentConfigID), "load agent current config id")
	config, found, err := fixture.Store.Execution().GetAgentConfig(ctx, kernelTestProjectID, currentConfigID)
	require.NoError(t, err, "load agent config")
	require.True(t, found, "agent config not found")
	configuredModelID := configuredModelIDForKernelConfig(t, ctx, fixture.Store, config)
	grant, err := fixture.Store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, kernelTestOrgID,
		kernelTestProjectID, configuredModelID)
	require.NoError(t, err, "load active model grant")

	var revokeErr error
	retryModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 128000, MaxOutputTokens: new(128)},
		responses: []model.Response{
			{
				ID:         "resp_context_window_then_revoke",
				Content:    []model.ResponsePart{{Type: "text", Text: "context window exceeded"}},
				StopReason: model.StopReasonContextWindow,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(128000)},
			},
			{
				ID:         "resp_compaction_should_not_send",
				Content:    []model.ResponsePart{{Type: "text", Text: "should not send after grant revoke"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
		afterRespond: func(response model.Response) {
			if response.ID == "resp_context_window_then_revoke" {
				_, revokeErr = fixture.Store.Models().DeleteProjectModelGrant(ctx, kernelTestOrgID, kernelTestProjectID,
					grant.ID)
			}
		},
	}
	retryTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "trigger context window after revoke",
		fixture.Now.Add(3*time.Second))
	notices := 0
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, retryModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
		OnModelFailure: func(ctx context.Context, _, _, _ uuid.UUID) error {
			assertDurableModelErrorForKernelTest(t, ctx, fixture, agentID, retryTurn.TurnID,
				string(modelprotocol.ErrorKindAuth), "model_grant_unavailable")
			notices++
			return nil
		},
	}
	err = executor.ExecuteModelWork(ctx, retryTurn)
	require.NoError(t, revokeErr, "revoke model grant from response hook")
	require.NoError(t, err, "execute turn after grant unavailable before compaction")
	require.Equal(t, 1, notices, "failure notifications")
	require.Equal(t, 1, retryModel.respondedCount(), "prepared")
	retryModel.mu.Lock()
	remainingResponses := append([]model.Response(nil), retryModel.responses...)
	retryModel.mu.Unlock()
	if len(remainingResponses) != 1 || remainingResponses[0].ID != "resp_compaction_should_not_send" {
		t.Fatalf("compaction provider response was consumed after grant revoke; remaining=%+v", remainingResponses)
	}
	var providerRequestID, providerResponseID string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT context.provider_request_id,
		       context.provider_response_id
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.operation_kind = 'compaction'
		ORDER BY context.attempt_number DESC
		LIMIT 1`, kernelTestProjectID, agentID).Scan(&providerRequestID,
		&providerResponseID), "load pre-send compaction evidence")
	require.Empty(t, providerRequestID, "pre-send compaction response evidence")
	require.Empty(t, providerResponseID, "pre-send compaction response evidence")
	var failedNormalContexts, failedCompactionContexts, normalContexts, compactionContexts int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(DISTINCT context.id) FILTER (
		         WHERE context.operation_kind = 'normal'
		           AND context.state = 'failed'
		       ),
		       count(DISTINCT context.id) FILTER (
		         WHERE context.operation_kind = 'compaction'
		           AND context.state = 'failed'
		       ),
		       count(context.id) FILTER (
		         WHERE context.operation_kind = 'normal'
		       ),
		       count(context.id) FILTER (
		         WHERE context.operation_kind = 'compaction'
		       )
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.input_event_sequence = $3`,
		kernelTestProjectID,
		agentID,
		retryTurn.OpeningEventSequence,
	).Scan(&failedNormalContexts, &failedCompactionContexts, &normalContexts,
		&compactionContexts), "load terminal compaction lineage")
	require.Equal(t, 1, failedNormalContexts, "terminal compaction lineage failed normal/compaction")
	require.Equal(t, 1, failedCompactionContexts, "terminal compaction lineage failed normal/compaction")
	require.Equal(t, 1, normalContexts, "terminal compaction lineage failed normal/compaction")
	require.Equal(t, 1, compactionContexts, "terminal compaction lineage failed normal/compaction")
}
