//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorCompactionAbsorbsCompletedHistoricalToolGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgentWithModelOptions(t, ctx, "openai/kernel-tool-history", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(1600), MaxOutputTokens: new(64)}, "run_command")

	const (
		oldInputNeedle = "HISTORICAL_TOOL_INPUT_8A2C"
		commandNeedle  = "COMPACTED_HISTORICAL_TOOL_COMMAND_4D91"
		oldFinalOutput = "historical tool turn finished"
		summaryText    = "The earlier completed tool operation was summarized."
		currentInput   = "continue after compacting the completed historical tool operation"
		finalOutput    = "continued without replaying compacted raw tool history"
	)
	oldInput := oldInputNeedle + " " + strings.Repeat("old compactable detail ", 120)
	oldModel := &sequenceKernelModel{
		providerModelSlug: "kernel-tool-history",
		capabilities:      model.Capabilities{ContextWindowTokens: 10000, MaxOutputTokens: new(64)},
		responses: []model.Response{
			{
				ID:         "resp_historical_tool_call",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{
					ID:    "call_historical_tool_for_compaction",
					Name:  "run_command",
					Input: json.RawMessage(`{"command":"printf '` + commandNeedle + `\n'"}`),
				}}),
			},
			{
				ID:         "resp_historical_tool_complete",
				Content:    []model.ResponsePart{{Type: "text", Text: oldFinalOutput}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	oldTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, oldInput, fixture.Now.Add(time.Second))
	oldExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, oldModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, oldExecutor.ExecuteModelWork(ctx, oldTurn), "execute historical tool call")
	scope := executeNextToolWork(t, ctx, fixture, oldExecutor, oldTurn)
	select {
	case <-scope.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("historical tool execution did not finish")
	}
	require.NoError(t, scope.Err(), "execute historical tool")
	oldContinuation := executeNextModelWork(t, ctx, fixture, oldExecutor, oldTurn)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, oldContinuation.ProjectID,
		oldContinuation.AgentID, oldContinuation.RuntimeLockID), "release historical tool turn runtime")

	compactingModel := &sequenceKernelModel{
		providerModelSlug: "kernel-tool-history",
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if bundle.ContextCheckpoint != nil || isCompactionRequestBundle(bundle) {
				return 500
			}
			return 2_000
		},
		capabilities: model.Capabilities{ContextWindowTokens: 1600, MaxOutputTokens: new(64)},
		responses: []model.Response{
			{
				ID:         "resp_historical_tool_summary",
				Content:    []model.ResponsePart{{Type: "text", Text: summaryText}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_after_historical_tool_summary",
				Content:    []model.ResponsePart{{Type: "text", Text: finalOutput}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	currentTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, currentInput, fixture.Now.Add(8*time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, compactingModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(9 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, currentTurn), "execute historical-tool compaction")
	require.Equal(t, 1, compactingModel.respondedCount(), "historical-tool compaction provider calls")
	finalTurn := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, currentTurn, fixture.Now.Add(10*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute post-compaction historical-tool turn")
	require.Equal(t, 2, compactingModel.respondedCount(), "historical-tool compaction provider calls")

	summaryRequest := string(compactingModel.responded[0].ProviderRequest)
	for _, needle := range []string{oldInputNeedle, commandNeedle, "no_active_agent_machine_binding", oldFinalOutput} {
		require.Contains(t, summaryRequest, needle, "compaction source omitted completed tool history %q: %s",
			needle, summaryRequest)
	}
	require.NotContains(t, summaryRequest, currentInput,
		"compaction source included the still-unanswered current input: %s", summaryRequest)
	retryRequest := string(compactingModel.responded[1].ProviderRequest)
	require.Contains(t, retryRequest, summaryText, "post-compaction request omitted summary or current input")
	require.Contains(t, retryRequest, currentInput, "post-compaction request omitted summary or current input")
	for _, rawNeedle := range []string{
		oldInputNeedle,
		commandNeedle,
		"no_active_agent_machine_binding",
		oldFinalOutput,
	} {
		require.NotContains(t, retryRequest, rawNeedle,
			"post-compaction request duplicated raw historical tool content %q: %s", rawNeedle, retryRequest)
	}

	var summarizedThrough, oldFinalSequence, currentInputSequence int64
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT checkpoint.summarized_through_event_sequence
FROM context_checkpoints checkpoint
JOIN agents agent ON agent.id = checkpoint.agent_id
WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, currentTurn.ProjectID, agentID).Scan(&summarizedThrough), "load historical-tool checkpoint")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT max(event.sequence)
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.turn_id = $3
  AND event.event_kind = 'model_output'
`, oldTurn.ProjectID, agentID, oldTurn.TurnID).Scan(&oldFinalSequence), "load historical tool turn final sequence")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT event.sequence
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.agent_input_id = $3
`, currentTurn.ProjectID, agentID, currentTurn.InputIDs[0]).Scan(&currentInputSequence), "load current input sequence")
	require.Equal(t, oldFinalSequence, summarizedThrough, "checkpoint summarized through")
	require.Less(t, summarizedThrough, currentInputSequence, "checkpoint summarized through")

	var canonicalToolCalls, canonicalToolResults int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_read_projection
WHERE project_id = $1
  AND agent_id = $2
  AND provider_call_id = 'call_historical_tool_for_compaction'
`, currentTurn.ProjectID, agentID).Scan(&canonicalToolCalls), "count canonical historical tool calls")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
JOIN tool_call_results result
  ON result.agent_id = event.agent_id
 AND result.id = event.tool_call_result_id
JOIN tool_calls call
  ON call.agent_id = result.agent_id
 AND call.id = result.tool_call_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'tool_result'
  AND call.provider_call_id = 'call_historical_tool_for_compaction'
`, currentTurn.ProjectID, agentID).Scan(&canonicalToolResults), "count canonical historical tool results")
	require.Equal(t, 1, canonicalToolCalls, "compaction mutated canonical tool history calls")
	require.Equal(t, 1, canonicalToolResults, "compaction mutated canonical tool history calls")
}
