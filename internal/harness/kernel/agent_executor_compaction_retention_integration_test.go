//go:build integration

package kernel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/compaction"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorPreservesCheckpointAcrossTerminalOverflowAndLaterTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture, agentID, userID := seedCompactionHistory(t, ctx)
	summary := "CHECKPOINT_HEAD " + strings.Repeat("Preserve the complete saved context. ", 40) + " CHECKPOINT_TAIL"
	client := compactionRecoveryClient(completeProgressiveSummaryResponse(summary),
		completeProgressiveSummaryResponse("The later turn completed."))
	client.errs = []error{nil, model.ProviderError{
		Kind: model.ErrorKindContextWindow, Source: "test", Code: "context_length", Message: "Request exceeds capacity",
	}}
	executor := AgentExecutor{Store: fixture.Store, ModelResolver: liveTestModelResolver(fixture.Store, client)}
	work := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"Current input that the provider cannot accept.", fixture.Now.Add(time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Len(t, client.responded, 1)
	require.True(t, isCompactionRequestBundle(client.responded[0].Bundle))
	watermark, err := fixture.Store.Execution().MaxEventSequence(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err)
	checkpoint, found, err := fixture.Store.Execution().GetLatestApplicableContextCheckpoint(ctx, kernelTestProjectID,
		agentID, watermark)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, summary, checkpoint.Summary)

	work = continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, work, fixture.Now.Add(2*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Len(t, client.responded, 2)
	require.Zero(t, pendingModelWork(t, ctx, fixture, agentID))
	var terminalOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT count(*) FROM model_outputs WHERE agent_id=$1 AND stop_reason='error'`, agentID).Scan(&terminalOutputs))
	require.Equal(t, 1, terminalOutputs)

	fixture.releaseModelRuntimeLock(t, ctx, work)
	const laterInput = "A later user turn can still complete."
	work = fixture.admitContentInputTurn(t, ctx, agentID, userID, laterInput, fixture.Now.Add(3*time.Second))
	executor = AgentExecutor{Store: fixture.Store, ModelResolver: liveTestModelResolver(fixture.Store, client)}
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Len(t, client.responded, 3)
	require.Contains(t, string(client.responded[2].ProviderRequest), laterInput)
	for _, request := range client.responded[1:] {
		require.False(t, isCompactionRequestBundle(request.Bundle))
		require.NotNil(t, request.Bundle.ContextCheckpoint)
		require.Equal(t, checkpoint.ID.String(), request.Bundle.ContextCheckpoint.ID)
		require.Contains(t, string(request.ProviderRequest), summary)
	}
	var finalStopReason string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT output.stop_reason FROM agent_events event
		JOIN model_outputs output ON output.agent_id=event.agent_id AND output.id=event.model_output_id
		WHERE event.agent_id=$1 AND event.turn_id=$2 ORDER BY event.sequence DESC LIMIT 1`, agentID, work.TurnID,
	).Scan(&finalStopReason))
	require.Equal(t, string(model.StopReasonEndTurn), finalStopReason)
	require.Zero(t, pendingModelWork(t, ctx, fixture, agentID))
}

func TestAgentExecutorClampsPreferredRawTailToSerializedModelBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/retention-clamp-model", now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "retention-clamp-model",
		responses: []model.Response{
			{
				ID:         "resp-retention-old",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "older turn completed"}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID: "resp-retention-recent",
				Content: []model.ResponsePart{{
					Type: model.ResponsePartTypeText,
					Text: "RECENT_COMPLETED_OUTPUT " + strings.Repeat("recent result ", 80),
				}},
				StopReason: model.StopReasonEndTurn,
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
	oldTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "older completed turn", now.Add(time.Second))
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, oldTurn), "execute older turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		oldTurn.RuntimeLockID), "release older turn runtime")

	recentInput := "RECENT_COMPLETED_INPUT " + strings.Repeat("recent detail ", 120)
	recentTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, recentInput, now.Add(3*time.Second))
	seedNow = now.Add(3500 * time.Millisecond)
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, recentTurn), "execute recent completed turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		recentTurn.RuntimeLockID), "release recent turn runtime")

	currentInput := "CURRENT_UNANSWERED_INPUT " + strings.Repeat("current detail ", 30)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, currentInput, now.Add(4*time.Second))
	capabilities := model.Capabilities{
		ContextWindowTokens:    10_000,
		MaxOutputTokens:        new(1_024),
		DefaultMaxOutputTokens: 1_024,
	}
	preferredTailTokens := compaction.RecentTailTargetTokens(model.UsableInputTokensForRequest(capabilities,
		model.RequestPolicyFromCapabilities(capabilities)))
	events, err := loadContextEventsForCompaction(ctx, fixture.Store.Execution(), kernelTestProjectID, agentID, 0,
		turn.OpeningEventSequence)
	require.NoError(t, err, "load retention-clamp events")
	preferred := retainFromForRecentEvents(events, preferredTailTokens)
	preferred, ok, err := compaction.SelectRetainFromEventSequence(compaction.RetainBoundaryInput{
		SourceEventSequenceStart:  1,
		DesiredRetainFromSequence: preferred,
		DesiredRetainTokens:       preferredTailTokens,
		MaximumRetainFromSequence: turn.OpeningEventSequence,
		Events:                    events,
	})
	require.NoError(t, err, "test setup preferred retain boundary")
	require.True(t, ok, "test setup preferred retain boundary")
	require.Less(t, preferred, turn.OpeningEventSequence, "test setup preferred retain boundary")

	modelClient := &sequenceKernelModel{
		providerModelSlug: "retention-clamp-model",
		capabilities:      capabilities,
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if isCompactionRequestBundle(bundle) ||
				(bundle.ContextCheckpoint != nil &&
					bundle.ContextCheckpoint.SummarizedThroughEventSequence >= turn.OpeningEventSequence-1) {
				return 500
			}
			return 9_000
		},
		responses: []model.Response{
			{
				ID:         "resp-retention-summary",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "The completed turns were compacted."}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp-retention-final",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "continued after retention clamp"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	currentNow := now.Add(5 * time.Second)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return currentNow },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute retention-clamp compaction")
	retry := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, turn, now.Add(6*time.Second))
	currentNow = retry.Now
	require.NoError(t, executor.ExecuteModelWork(ctx, retry), "execute retention-clamp retry")
	require.Equal(t, 2, modelClient.respondedCount(), "retention-clamp provider calls")
	summaryRequest := string(modelClient.responded[0].ProviderRequest)
	require.Contains(t, summaryRequest, "RECENT_COMPLETED_INPUT", "clamped summary request omitted completed recent turn")
	require.Contains(t, summaryRequest, "RECENT_COMPLETED_OUTPUT", "clamped summary request omitted completed recent turn")
	finalRequest := string(modelClient.responded[1].ProviderRequest)
	if !strings.Contains(finalRequest, "The completed turns were compacted.") ||
		!strings.Contains(finalRequest, "CURRENT_UNANSWERED_INPUT") ||
		strings.Contains(finalRequest, "RECENT_COMPLETED_INPUT") {
		t.Fatalf("post-compaction request did not contain summary plus unanswered input: %s", finalRequest)
	}

	var summarizedThrough int64
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT checkpoint.summarized_through_event_sequence
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
ORDER BY checkpoint.summarized_through_event_sequence DESC
LIMIT 1
`, kernelTestProjectID, agentID).Scan(&summarizedThrough), "load retention-clamp checkpoint")
	require.Equal(t, turn.OpeningEventSequence-1, summarizedThrough, "checkpoint summarized through")
}
