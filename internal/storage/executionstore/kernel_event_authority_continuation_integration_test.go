//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCompletedToolCallsForModelContextSpanTurnsAndRespectWatermark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "completed_tool_calls_at_watermark")
	now := fixture.Now.Add(time.Minute)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "completed_tool_calls_at_watermark", "read_process")
	modelContextID := modelContextIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		modelContextID)
	require.NoError(t, err, "load model context")
	require.True(t, found, "model context %s not found", modelContextID)
	completed, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"late result"}]`),
	})
	require.NoError(t, err, "complete tool call")
	unbounded, err := fixture.Store.Execution().ListCompletedToolCallsForTurn(ctx, testProjectID, fixture.AgentID,
		completed.TurnID)
	require.NoError(t, err, "list unbounded completed tool calls")
	require.Equal(t, 1, len(unbounded), "unbounded completed tool calls")
	bounded, err := fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID, fixture.AgentID, 0,
		contextRecord.InputEventSequence)
	require.NoError(t, err, "list bounded completed tool calls")
	require.Len(t, bounded, 0, "bounded completed tool calls at model context watermark")
	resultEvents := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	require.Len(t, resultEvents, 1, "tool result events")
	boundedAfterResult, err := fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID,
		fixture.AgentID, 0, resultEvents[0].Sequence)
	require.NoError(t, err, "list bounded completed tool calls after result")
	require.Len(t, boundedAfterResult, 1, "bounded completed tool calls after result")
	require.Equal(t, toolCallID, boundedAfterResult[0].ID, "bounded completed tool calls after result")
	if boundedAfterResult[0].SourceEventSequence <= 0 ||
		boundedAfterResult[0].ToolResultEventSequence != resultEvents[0].Sequence ||
		boundedAfterResult[0].SourceEventSequence >= boundedAfterResult[0].ToolResultEventSequence {
		t.Fatalf("tool-call event chronology = %+v", boundedAfterResult[0])
	}
	var sourceContentBlockOrdinal int32
	if err := fixture.Store.pool.QueryRow(ctx, `
SELECT block.ordinal
FROM content_blocks block
JOIN agents agent ON agent.id = block.agent_id
WHERE agent.project_id = $1
  AND block.agent_id = $2
  AND block.tool_call_id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&sourceContentBlockOrdinal); err != nil {
		t.Fatalf("load tool-call source content block ordinal: %v", err)
	}
	require.Equal(t, int32(0), sourceContentBlockOrdinal, "tool-call source ordinal")
	boundedAfterCheckpoint, err := fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID,
		fixture.AgentID, resultEvents[0].Sequence, resultEvents[0].Sequence+1)
	require.NoError(t, err, "list completed tool calls after checkpoint boundary")
	require.Len(t, boundedAfterCheckpoint, 0, "checkpointed tool calls remained in model projection")
	emptySuffix, err := fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID, fixture.AgentID,
		resultEvents[0].Sequence, resultEvents[0].Sequence)
	require.NoError(t, err, "list completed tool calls at an empty checkpoint suffix")
	require.Len(t, emptySuffix, 0, "empty checkpoint suffix contained tool calls")
	_, err = fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID, fixture.AgentID,
		resultEvents[0].Sequence+1, resultEvents[0].Sequence)
	require.Error(t, err, "tool-result projection accepted an event cursor beyond its watermark")

	historicalTurnID := completed.TurnID
	laterTurnID := appendSyntheticLatestContentTurnForFrontierTest(t, ctx, fixture, "completed_tool_calls_later_turn",
		now.Add(time.Second))
	require.NotEqual(t, historicalTurnID, laterTurnID, "later turn = historical tool turn")
	laterWatermark, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load later-turn watermark")
	acrossTurns, err := fixture.Store.Execution().ListCompletedToolCallsAtWatermark(ctx, testProjectID, fixture.AgentID,
		0, laterWatermark)
	require.NoError(t, err, "list completed tool calls from a later turn")
	require.Len(t, acrossTurns, 1, "later-turn model projection")
	require.Equal(t, toolCallID, acrossTurns[0].ID, "later-turn model projection")
	require.Equal(t, historicalTurnID, acrossTurns[0].TurnID, "later-turn model projection")
}

func TestDatabaseRejectsCompletedToolCallWithoutTypedResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, agent := newMultiInputContinuationSeedFixture(t, ctx, "continuation_seed_missing_sibling_result")
	now := fixture.Now.Add(time.Minute)
	contextRecord := createContextForAdmittedTurnTest(t, ctx, fixture, admitted, agent,
		"continuation-seed-missing-sibling-result", now)
	_, toolCalls := recordToolCallBatchForContextTest(
		t,
		ctx,
		fixture,
		contextRecord.ID,
		"continuation-seed-missing-sibling-result",
		[]toolCallForContextTest{
			{
				ProviderCallID: "call_continuation_seed_missing_sibling_result_1",
				Name:           "read_process",
				Input:          json.RawMessage(`{}`),
			},
			{
				ProviderCallID: "call_continuation_seed_missing_sibling_result_2",
				Name:           "read_process",
				Input:          json.RawMessage(`{}`),
			},
		},
		now.Add(time.Millisecond),
	)
	require.Len(t, toolCalls, 2, "tool call batch")
	firstToolCallID := toolCalls[0].ID
	secondToolCall := toolCalls[1]
	markToolCallReadyForTest(t, ctx, fixture, firstToolCallID, now.Add(2*time.Millisecond))
	_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 firstToolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"first done"}]`),
	})
	require.NoError(t, err, "complete first tool call")
	if _, err := fixture.Store.pool.Exec(ctx, `
UPDATE tool_calls
SET state = 'completed',
    runtime_lock_id = NULL
WHERE agent_id = $1
  AND id = $2
`, fixture.AgentID, secondToolCall.ID); err == nil ||
		!strings.Contains(err.Error(), "completion state must match result existence") {
		t.Fatalf("complete sibling without typed result error = %v", err)
	}
	if seed, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID); err != nil {
		t.Fatalf("next continuation seed: %v", err)
	} else if found {
		t.Fatalf("continuation seed = %+v, want none while sibling tool remains open", seed)
	}
}

func TestKernelContextEventsIncludesCanonicalTranscriptEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_context_events_content_only")
	agent, err := fixture.Store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load agent for transcript config change")
	config, found, err := fixture.Store.Execution().GetAgentConfig(ctx, testProjectID, agent.CurrentConfigID)
	require.NoError(t, err, "load current config for transcript")
	require.True(t, found, "current agent config %s is missing", agent.CurrentConfigID)
	// A later config change is projected into the transcript; the initial activation is omitted.
	_, err = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(config),
		AgentID:                fixture.AgentID,
		ActorType:              identitystore.PrincipalTypeSystem,
		Reason:                 "transcript_history",
		IdempotencyKey:         "transcript-config-change",
	})
	require.NoError(t, err, "record transcript config change")
	historicalToolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_context_events_historical_tool",
		"read_process")
	historicalTurnID := turnIDForProcessToolCallTest(t, ctx, fixture, historicalToolCallID)
	historicalContinuationID := modelOutputContextForTurnTest(t, ctx, fixture, historicalTurnID,
		"kernel_context_events_historical_continuation", fixture.Now.Add(30*time.Second))
	createModelOutputEventForTurnTest(t, ctx, fixture, historicalTurnID, historicalContinuationID,
		"kernel_context_events_historical_end", string(modelenvelope.StopReasonEndTurn), "",
		fixture.Now.Add(31*time.Second))

	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        fixture.AgentID,
		Actor:          mustOmnaraActorParams(t, fixture.UserID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"visible"}]`),
		IdempotencyKey: "kernel-context-visible-input",
	})
	require.NoError(t, err, "create visible agent input")
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	require.True(t, found, "expected admitted visible agent input")
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: []uuid.UUID{input.ID},
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim visible model output context")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		claim.Context.ID)
	providerReplay := json.RawMessage(`[{"type":"message","role":"assistant","content":"assistant visible"}]`)
	_, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: claim.Context.ID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				ProviderReplay:             providerReplay,
				Normalized: modelenvelope.ResponseNormalized{
					ID: "resp_kernel_context_events_content_only",
					Content: []modelenvelope.ResponsePart{
						{Type: "reasoning", Text: "assistant hidden reasoning"},
						{Type: "text", Text: "assistant visible"},
					},
					StopReason: modelenvelope.StopReasonEndTurn,
				},
			},
		},
	)
	require.NoError(t, err, "record visible model output")

	watermark, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "max event sequence")
	contextEvents, err := fixture.Store.Execution().ListContextEvents(ctx, testProjectID, fixture.AgentID, 0, watermark,
		100)
	require.NoError(t, err, "list context events")
	var foundConfigChange, foundVisibleInput, foundHistoricalTool, foundVisibleOutput bool
	for _, event := range contextEvents {
		content := string(event.ContentParts)
		if event.Sequence == 1 && strings.Contains(content, "Agent configuration changed") {
			t.Fatalf("baseline config change should not be projected into model context: %+v", event)
		}
		if event.Role == modelprotocol.RoleUser && strings.Contains(content, "Agent configuration changed") {
			foundConfigChange = true
		}
		if event.SourceEventID == admitted.Events[0].ID &&
			admitted.Inputs[0].ID == input.ID &&
			strings.Contains(content, "visible") {
			foundVisibleInput = true
		}
		if event.Role == modelprotocol.RoleAssistant &&
			strings.Contains(content, historicalToolCallID.String()) {
			foundHistoricalTool = true
		}
		if event.Role == modelprotocol.RoleAssistant &&
			strings.Contains(content, "assistant visible") {
			foundVisibleOutput = sameJSON(event.ProviderReplay, providerReplay) &&
				event.ModelProviderConfigID != (uuid.UUID{}) &&
				event.RequestedModelSlug == providerModelSlug &&
				event.APIFormat == modelprotocol.APIFormatOpenAIResponses &&
				event.APIVariant == modelprotocol.APIVariantDefault
		}
	}
	require.True(t, foundConfigChange, "canonical context events missing required history events=%+v", contextEvents)
	require.True(t, foundVisibleInput, "canonical context events missing required history events=%+v", contextEvents)
	require.True(t, foundHistoricalTool, "canonical context events missing required history events=%+v", contextEvents)
	require.True(t, foundVisibleOutput, "canonical context events missing required history events=%+v", contextEvents)

	compactionEvents, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID, fixture.AgentID,
		0, 100)
	require.NoError(t, err, "list compaction source events")
	for _, event := range compactionEvents {
		if event.Sequence == 1 && strings.Contains(string(event.ContentParts), "Agent configuration changed") {
			t.Fatalf("baseline config change should not be projected into compaction source: %+v", event)
		}
	}
}

func TestCompactionSourceEventsIncludeToolCallAndResultSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, agent := newMultiInputContinuationSeedFixture(t, ctx, "compaction_source_tool_semantics")
	now := fixture.Now.Add(time.Minute)
	contextRecord := createContextForAdmittedTurnTest(t, ctx, fixture, admitted, agent,
		"compaction-source-tool-semantics", now)
	_, toolCalls := recordToolCallBatchForContextTest(
		t,
		ctx,
		fixture,
		contextRecord.ID,
		"compaction-source-tool-semantics",
		[]toolCallForContextTest{
			{
				ProviderCallID: "call_compaction_source_tool_semantics",
				Name:           "run_command",
				Input:          json.RawMessage(`{}`),
			},
			{
				ProviderCallID: "call_compaction_source_tool_semantics_sibling",
				Name:           "read_process",
				Input:          json.RawMessage(`{}`),
			},
		},
		now.Add(time.Millisecond),
	)
	require.Len(t, toolCalls, 2, "tool call batch")
	toolCallID := toolCalls[0].ID
	siblingToolCall := toolCalls[1]
	markToolCallReadyForTest(t, ctx, fixture, toolCallID, now.Add(2*time.Millisecond))
	markToolCallReadyForTest(t, ctx, fixture, siblingToolCall.ID, now.Add(3*time.Millisecond))
	openRows, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID, fixture.AgentID, 0, 100)
	require.NoError(t, err, "list open tool compaction source events")
	var openToolCallSequence int64
	for _, row := range openRows {
		if row.Kind == string(events.KindModelOutput) && strings.Contains(string(row.ContentParts), `"name": "run_command"`) {
			openToolCallSequence = row.Sequence
		}
	}
	require.NotEqual(t, int64(0), openToolCallSequence, "open tool call source missing from compaction events: %+v",
		openRows)
	openGroups, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID, 0,
		openToolCallSequence)
	require.NoError(t, err, "list open tool compaction atomic groups")
	requireCompactionAtomicGroup(t, openGroups, "tool_call_result", openToolCallSequence, openToolCallSequence+1)
	checkWindow := func(checkpoint, watermark, end int64) {
		t.Helper()
		got, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID,
			checkpoint, watermark)
		require.NoError(t, err)
		require.Equal(t, []executionstore.CompactionAtomicGroupRecord{{
			Kind: "tool_call_result", StartSequence: openToolCallSequence, EndSequence: end,
		}}, got)
	}
	checkWindow(openToolCallSequence, openToolCallSequence, openToolCallSequence+1)
	if _, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"command output visible to model"},{"type":"structured_data","value":{"exit_code":0}}]`),
	}); err != nil {
		t.Fatalf("complete tool call: %v", err)
	}
	partialRows, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID, fixture.AgentID, 0, 100)
	require.NoError(t, err, "list partially completed tool compaction source events")
	partialGroups, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID, 0,
		partialRows[len(partialRows)-1].Sequence)
	require.NoError(t, err, "list partially completed tool compaction atomic groups")
	requireCompactionAtomicGroup(t, partialGroups, "tool_call_result", openToolCallSequence,
		partialRows[len(partialRows)-1].Sequence+1)
	partialEnd := partialRows[len(partialRows)-1].Sequence
	checkWindow(openToolCallSequence, partialEnd, partialEnd+1)
	checkWindow(partialEnd, partialEnd, partialEnd+1)
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 siblingToolCall.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"sibling output visible to model"}]`),
	})
	require.NoError(t, err, "complete sibling tool call")
	rows, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID, fixture.AgentID, 0, 100)
	require.NoError(t, err, "list compaction source events")
	var sawToolCall, sawToolResult bool
	var toolCallSequence, toolResultSequence int64
	for _, row := range rows {
		body := string(row.ContentParts)
		switch row.Kind {
		case string(events.KindModelOutput):
			if strings.Contains(body, `"type": "tool_call"`) &&
				strings.Contains(body, `"name": "run_command"`) &&
				strings.Contains(body, `"input": {}`) {
				sawToolCall = true
				toolCallSequence = row.Sequence
			}
		case string(events.KindToolResult):
			toolResultSequence = max(toolResultSequence, row.Sequence)
			if row.ToolName == "run_command" &&
				strings.Contains(body, "command output visible to model") &&
				strings.Contains(body, `"exit_code": 0`) {
				sawToolResult = true
			}
		}
	}
	require.True(t, sawToolCall, "compaction source rows lost tool semantics saw_call rows=%+v", rows)
	require.True(t, sawToolResult, "compaction source rows lost tool semantics saw_call rows=%+v", rows)
	groups, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID, 0,
		rows[len(rows)-1].Sequence)
	require.NoError(t, err, "list compaction atomic groups")
	requireCompactionAtomicGroup(t, groups, "tool_call_result", toolCallSequence, toolResultSequence)
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, toolCallSequence-1, toolResultSequence,
		now.Add(time.Second))
	checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "before tool batch", now.Add(2*time.Second))
	require.NoError(t, err)
	checkWindow(checkpoint.SummarizedThroughEventSequence, toolResultSequence, toolResultSequence)
	checkWindow(toolCallSequence, toolCallSequence, toolResultSequence)
	checkWindow(partialEnd, toolResultSequence, toolResultSequence)

	covered, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID,
		toolResultSequence, toolResultSequence)
	require.NoError(t, err)
	require.Empty(t, covered)
}

func TestCompactionSkipsCheckpointedToolHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "compaction_tool_history")
	agent, err := f.Store.Execution().GetAgentInProject(ctx, testProjectID, f.AgentID)
	require.NoError(t, err)
	end, _ := createLongTranscriptForTest(t, ctx, longTranscript{
		store: f.Store, agentID: f.AgentID, configIDs: [2]uuid.UUID{agent.CurrentConfigID, agent.CurrentConfigID},
	})
	_, err = f.Store.pool.Exec(ctx, "UPDATE agents SET next_event_sequence=$2 WHERE id=$1", f.AgentID, end+1)
	require.NoError(t, err)
	claim := claimSentCompactionForRangeTest(t, ctx, f, 1, end, end, f.Now.Add(time.Second))
	checkpoint, err := publishCheckpointForRangeTest(t, ctx, f, claim, "tool history", f.Now.Add(2*time.Second))
	require.NoError(t, err)

	work, found, err := f.Store.Execution().NextAgentModelWork(ctx, testProjectID, f.AgentID)
	require.NoError(t, err)
	require.True(t, found)
	next, err := f.Store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, RuntimeLockID: f.Lock.ID,
		OpeningInputIDs: work.InputIDs, SourceModelCallContextID: work.ModelCallContextID,
		SourceModelOutputID: work.SourceModelOutputID,
	})
	require.NoError(t, err)
	completeToolCallForContinuationSeedTest(t, ctx, f, work.TurnID, next.Claim.Context.ID,
		"recent", f.Now.Add(3*time.Second))
	watermark, err := f.Store.Execution().MaxEventSequence(ctx, testProjectID, f.AgentID)
	require.NoError(t, err)
	cutoff := checkpoint.SummarizedThroughEventSequence
	groups, err := f.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, f.AgentID, cutoff, watermark)
	require.NoError(t, err)
	require.Equal(t, []executionstore.CompactionAtomicGroupRecord{{
		Kind: "tool_call_result", StartSequence: watermark - 1, EndSequence: watermark,
	}}, groups)

	noTools := mustCreateAgent(t, ctx, f.Store)
	noToolsWatermark, err := f.Store.Execution().MaxEventSequence(ctx, testProjectID, noTools)
	require.NoError(t, err)
	tx := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err = tx.Exec(ctx, "ANALYZE agent_events; ANALYZE tool_calls; ANALYZE tool_call_results")
	require.NoError(t, err)
	query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/events.sql.go", "ListCompactionAtomicGroups")
	check := func(agentID uuid.UUID, cutoff, watermark int64, want int) {
		t.Helper()
		for mode, raw := range integrationdb.PreparedPlans(t, tx, query, watermark, testProjectID, agentID, cutoff) {
			plan := integrationdb.ReadPlan(t, raw)
			require.Equal(t, float64(want), plan.Rows, "%s: %s", mode, raw)
			require.Less(t, plan.Hit+plan.Read, 100, "%s: %s", mode, raw)
			plan.Walk(func(node integrationdb.PlanNode) {
				work := max(1, node.Rows+node.Removed+node.JoinRemoved) * node.Loops
				require.Less(t, work, float64(100), "%s: %s", mode, raw)
			})
		}
	}
	check(f.AgentID, cutoff, watermark, len(groups))
	check(noTools, 0, noToolsWatermark, 0)
}

func requireCompactionAtomicGroup(
	t *testing.T,
	groups []executionstore.CompactionAtomicGroupRecord,
	kind string,
	startSequence, endSequence int64,
) {
	t.Helper()
	for _, group := range groups {
		if group.Kind == kind &&
			group.StartSequence == startSequence &&
			group.EndSequence == endSequence {
			return
		}
	}
	t.Fatalf("compaction atomic groups = %+v, want %s range %d..%d", groups, kind, startSequence, endSequence)
}

func TestCompactionAtomicGroupsKeepMultiInputTurnOpeningTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "compaction_multi_input_opening_group")
	require.Len(t, admitted.Events, 2, "opening events")
	rows, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID, fixture.AgentID, 0, 100)
	require.NoError(t, err, "list compaction source events")
	openingRows := make([]executionstore.CompactionSourceEventRecord, 0, 2)
	for _, row := range rows {
		if row.TurnID == admitted.Turn.ID && row.IsOpeningEvent {
			openingRows = append(openingRows, row)
		}
	}
	if len(openingRows) != 2 || openingRows[0].Sequence != admitted.Events[0].Sequence ||
		openingRows[1].Sequence != admitted.Events[1].Sequence {
		t.Fatalf("projected opening rows = %+v, admitted=%+v", openingRows, admitted.Events)
	}

	start, end := admitted.Events[0].Sequence, admitted.Events[1].Sequence
	for _, checkpoint := range []int64{0, start} {
		groups, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, testProjectID, fixture.AgentID,
			checkpoint, end)
		require.NoError(t, err)
		require.Equal(t, []executionstore.CompactionAtomicGroupRecord{{
			Kind: "turn_opening", StartSequence: start, EndSequence: end,
		}}, groups)
	}
	otherProject, err := fixture.Store.Execution().ListCompactionAtomicGroups(ctx, uuid.New(), fixture.AgentID, start, end)
	require.NoError(t, err)
	require.Empty(t, otherProject)
}
