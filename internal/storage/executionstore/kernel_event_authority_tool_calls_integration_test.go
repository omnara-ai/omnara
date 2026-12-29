//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestToolCallSourceRecordsRejectedCallsAndReplaysSettledBatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                     string
		stopReason                               modelenvelope.StopReason
		acceptedName, rejectedName, rejectedType string
	}{
		{"tool_use", modelenvelope.StopReasonToolUse, "storage_read", "docs__lookup", toolcatalog.ToolTypeMCP},
		{"end_turn with identical names", modelenvelope.StopReasonEndTurn,
			"unparseable_tool_call", "unparseable_tool_call", toolcatalog.ToolTypeBuiltIn},
		{"max_tokens", modelenvelope.StopReasonMaxTokens, "storage_read", "docs__lookup", toolcatalog.ToolTypeMCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "mixed_tool_call_rejections")
			providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
				claim.Context.ID)
			input := executionstore.RecordToolCallSourceAndCompleteContextInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID,
				RuntimeLockID: fixture.Lock.ID, ModelCallContextID: claim.Context.ID,
				ProviderResponse: modelenvelope.ResponseEnvelope{
					RequestedProviderModelSlug: providerModelSlug, ServedProviderModelSlug: providerModelSlug,
					APIFormat: modelprotocol.APIFormatOpenAIResponses, APIVariant: modelprotocol.APIVariantDefault,
					Normalized: modelenvelope.ResponseNormalized{
						ID: "mixed-tool-response", StopReason: tc.stopReason,
						Content: []modelenvelope.ResponsePart{
							{
								Type: modelenvelope.ResponsePartTypeToolCall, ProviderCallID: "accepted-call",
								ToolName: tc.acceptedName, ToolInput: json.RawMessage(`{"path":"README.md"}`),
							},
							{
								Type: modelenvelope.ResponsePartTypeToolCall, ProviderCallID: "rejected-call",
								ToolName: tc.rejectedName, ToolInput: json.RawMessage(`{}`),
								ToolCallError: "tool arguments are incomplete",
							},
						},
					},
				},
				ToolCallBindings: []executionstore.ToolCallBindingInput{
					{ProviderCallID: "accepted-call", Type: toolcatalog.ToolTypeBuiltIn},
					{ProviderCallID: "rejected-call", Type: tc.rejectedType},
				},
			}
			event, calls, err := fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(ctx, input)
			require.NoError(t, err, "record mixed tool batch")
			boundary, err := fixture.Store.Execution().IsOutputLimitBoundary(
				ctx, input.ProjectID, input.AgentID, event.Sequence)
			require.NoError(t, err)
			require.False(t, boundary, "tool-bearing outputs use paired results instead of a cutoff notice")

			require.Equal(t, 2, len(calls), "tool calls")
			accepted, rejected := calls[0], calls[1]
			require.Equal(t, "model", accepted.Caller)
			if accepted.ProviderCallID != "accepted-call" ||
				accepted.State != executionstore.ToolCallStateAwaitingAuthorization {
				t.Fatalf("accepted call = %+v, want awaiting authorization", accepted)
			}
			rejected, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, rejected.ID)
			require.NoError(t, err, "load rejected call immediately after source commit")
			wantError := json.RawMessage(`[{"type":"structured_data","value":{"error":"tool arguments are incomplete","error_code":"malformed"}}]`)
			if rejected.ProviderCallID != "rejected-call" || rejected.State != executionstore.ToolCallStateCompleted ||
				rejected.Outcome != executionstore.ToolResultOutcomeFailed || !sameJSON(rejected.ResultContentParts, wantError) {
				t.Fatalf("rejected call = %+v, want completed failed call with result %s", rejected, wantError)
			}
			resultEvents := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, rejected.ID)
			require.Len(t, resultEvents, 1, "result events")
			require.Greater(t, resultEvents[0].Sequence, event.Sequence, "result events")
			output, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID,
				fixture.AgentID, claim.Context.ID)
			require.NoError(t, err)
			require.True(t, found, "source output found")
			require.Equal(t, tc.stopReason, output.StopReason, "source output found")
			completedContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID,
				fixture.AgentID, claim.Context.ID)
			require.NoError(t, err)
			require.True(t, found, "model context found")
			require.Equal(t, executionstore.ModelCallContextSucceeded, completedContext.State, "model context found")
			next, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID)
			require.NoError(t, err)
			require.False(t, found, "model work = %+v before accepted tool settled, want none", next)
			for _, settled := range []bool{false, true} {
				if settled {
					markToolCallReadyForTest(t, ctx, fixture, accepted.ID, fixture.Now)
					_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
						ProjectID: testProjectID, AgentID: fixture.AgentID, RuntimeLockID: fixture.Lock.ID,
						ID: accepted.ID, Outcome: executionstore.ToolResultOutcomeSucceeded,
						ResultContentParts: json.RawMessage(`[{"type":"text","text":"file contents"}]`),
					})
					require.NoError(t, err, "complete accepted tool")
				}
				replayed, replayCalls, err := fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(ctx, input)
				require.NoError(t, err, "replay source with accepted tool settled=%v", settled)
				require.Equal(t, event.ID, replayed.ID, "replayed event")
				require.Len(t, replayCalls, 2, "replayed event")
			}
			changed := input
			changed.ProviderResponse.Normalized.Content = slices.Clone(input.ProviderResponse.Normalized.Content)
			changed.ProviderResponse.Normalized.Content[1].ToolCallError = "tool arguments must be an object"
			_, _, err = fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(ctx, changed)
			require.NoError(t, err)
			changed.ProviderResponse.Normalized.Content[1].ToolCallError = ""
			_, _, err = fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(ctx, changed)
			require.NoError(t, err, "replay without transient rejection evidence")
			_, err = fixture.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ID: rejected.ID, RuntimeLockID: fixture.Lock.ID,
			})
			require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
				"reopen rejected call error = %v, want state transition conflict", err)
			replayedResults := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, rejected.ID)
			require.Len(t, replayedResults, 1, "replayed rejection events")
			require.Equal(t, resultEvents[0].ID, replayedResults[0].ID, "replayed rejection events")
			next, found, err = fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID)
			require.NoError(t, err)
			if !found || next.Kind != executionstore.ModelWorkContinue || next.SourceModelOutputID != output.ID {
				t.Fatalf("model work found=%v work=%+v, want continuation of output %s", found, next, output.ID)
			}
		})
	}
}

func TestDatabaseRejectsResultForIncompleteToolCall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "result_for_incomplete_call")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "result_for_incomplete_call", "read_process")
	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
INSERT INTO tool_call_results(agent_id, tool_call_id, outcome, completed_at)
VALUES ($1, $2, 'failed', now())`, fixture.AgentID, toolCallID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET CONSTRAINTS tool_result_completed_call_required IMMEDIATE`)
	if !isPgCheckViolation(err) || !strings.Contains(err.Error(), "requires a completed tool call") {
		t.Fatalf("result for incomplete call error = %v, want completed-call constraint violation", err)
	}
}

func TestToolCallLifecyclePublishesCommittedUpdatesOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "tool_call_updates")
	createAgentEventWebhook(t, fixture, nil)
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))

	sourceEvent, toolCalls := recordToolCallBatchForContextTest(
		t,
		ctx,
		fixture,
		claim.Context.ID,
		"tool_call_updates",
		[]toolCallForContextTest{{
			ProviderCallID: "call_tool_call_updates",
			Name:           "storage_read",
			Input:          json.RawMessage(`{"path":"README.md"}`),
			Type:           toolcatalog.ToolTypeBuiltIn,
		}},
		fixture.Now,
	)
	require.Equal(t, 1, len(toolCalls), "tool calls")
	toolCall := toolCalls[0]

	readyInput := executionstore.MarkToolCallReadyInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            toolCall.ID,
		RuntimeLockID: fixture.Lock.ID,
	}
	_, err := fixture.Store.Execution().MarkToolCallReady(ctx, readyInput)
	require.NoError(t, err, "mark tool call ready")
	_, err = fixture.Store.Execution().MarkToolCallReady(ctx, readyInput)
	require.NoError(t, err, "replay mark tool call ready")

	completion := executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCall.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
	}
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, completion)
	require.NoError(t, err, "complete tool call")
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, completion)
	require.NoError(t, err, "replay complete tool call")

	want := []string{
		string(executionstore.ToolCallStateAwaitingAuthorization),
		string(executionstore.ToolCallStateReady),
		string(executionstore.ToolCallStateCompleted),
	}
	assertWebhookToolStates(t, fixture, toolCall.ID, want)
	got := publisher.toolCallStates(toolCall.ID)
	require.True(t, slices.Equal(got, want), "tool call update states = %v, want %v", got, want)
	var sequences []int64
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT array_agg(event_sequence ORDER BY event_sequence)
		FROM event_webhook_deliveries
		WHERE agent_id = $1 AND event_sequence >= $2`,
		fixture.AgentID, sourceEvent.Sequence).Scan(&sequences))
	require.Equal(t, []int64{sourceEvent.Sequence, sourceEvent.Sequence + 1}, sequences)

	webhookEvent, err := fixture.Store.Execution().GetAgentEventForRead(ctx, testProjectID, fixture.AgentID,
		sourceEvent.Sequence)
	require.NoError(t, err)
	timelinePage, err := fixture.Store.Execution().ListAgentEventsForRead(ctx, testProjectID, fixture.AgentID,
		sourceEvent.Sequence-1, executionstore.HistoryPageRequest{Limit: 1})
	require.NoError(t, err)
	timeline := timelinePage.Events
	require.Len(t, timeline, 1)
	require.Equal(t, timeline[0], webhookEvent)
	_, err = fixture.Store.Execution().GetAgentEventForRead(ctx, uuid.New(), fixture.AgentID, sourceEvent.Sequence)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	_, err = fixture.Store.Execution().GetAgentEventForRead(ctx, testProjectID, uuid.New(), sourceEvent.Sequence)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	_, err = fixture.Store.Execution().GetAgentEventForRead(ctx, testProjectID, fixture.AgentID, sourceEvent.Sequence+2)
	require.ErrorIs(t, err, storeerr.ErrNotFound)

}

func TestToolCallBindingBatchRejectsEnvelopeMismatchWithoutPartialState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "tool_proposal_envelope_mismatch")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		claim.Context.ID)
	_, _, err := fixture.Store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: claim.Context.ID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID: "resp_tool_proposal_envelope_mismatch",
					Content: []modelenvelope.ResponsePart{{
						Type:           modelenvelope.ResponsePartTypeToolCall,
						ProviderCallID: "call_from_envelope",
						ToolName:       "storage_read",
						ToolInput:      json.RawMessage(`{"path":"README.md"}`),
					}},
					StopReason: modelenvelope.StopReasonToolUse,
				},
			},
			ToolCallBindings: []executionstore.ToolCallBindingInput{{
				ProviderCallID: "call_from_binding",
				Type:           toolcatalog.ToolTypeBuiltIn,
			}},
		},
	)
	require.Error(t, err, "record mismatched tool binding error")
	require.Contains(t, err.Error(), "has no tool call binding", "record mismatched tool binding error")

	var modelOutputs, contentBlocks, toolCalls int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT
  (SELECT count(*) FROM model_outputs WHERE model_call_context_id = $1),
  (SELECT count(*)
     FROM content_blocks block
     JOIN model_outputs output
       ON output.agent_id = block.agent_id
      AND output.id = block.owner_model_output_id
    WHERE output.model_call_context_id = $1),
  (SELECT count(*) FROM tool_call_read_projection WHERE model_call_context_id = $1)`,
		claim.Context.ID,
	).Scan(&modelOutputs, &contentBlocks, &toolCalls), "count partially published tool proposal state")
	require.Equal(t, 0, modelOutputs, "partial tool proposal state outputs")
	require.Equal(t, 0, contentBlocks, "partial tool proposal state outputs")
	require.Equal(t, 0, toolCalls, "partial tool proposal state outputs")
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		claim.Context.ID)
	require.NoError(t, err, "load model context after rejected proposal found")
	require.True(t, found, "load model context after rejected proposal found")
	require.Equal(t, executionstore.ModelCallContextStarted, contextRecord.State, "rejected proposal context state")
}

func TestKernelTypedFrontierToolResultAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_tool_result_authority")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_tool_result_authority", "read_process")
	domainContentParts := json.RawMessage(
		`[{"type":"text","text":"ok"},{"type":"structured_data","value":{"ok":true}}]`,
	)

	completion := executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: domainContentParts,
	}
	toolCall, err := fixture.Store.Execution().CompleteToolCall(ctx, completion)
	require.NoError(t, err, "complete tool call with result authority")
	result, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID)
	require.NoError(t, err, "load tool result authority found")
	require.True(t, found, "load tool result authority found")
	resultEvents := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	require.Len(t, resultEvents, 1, "typed tool result events")
	require.Equal(t, events.KindToolResult, resultEvents[0].Kind, "typed tool result events")
	require.Equal(t, executionstore.ToolCallStateCompleted, toolCall.State, "tool call terminal state")
	require.NotNil(t, toolCall.CompletedAt, "tool call terminal state")
	storedToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "load completed tool call")
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, storedToolCall.Outcome, "tool result outcome")
	require.True(t, sameJSON(storedToolCall.ResultContentParts, domainContentParts),
		"tool result domain content = %s, want %s", storedToolCall.ResultContentParts, domainContentParts)

	replayed, err := fixture.Store.Execution().CompleteToolCall(ctx, completion)
	require.NoError(t, err, "replay atomic tool completion")
	require.Equal(t, toolCall.ID, replayed.ID, "replayed tool call id")
	replayedResult, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID)
	require.NoError(t, err, "load replayed tool result authority found")
	require.True(t, found, "load replayed tool result authority found")
	replayedEvents := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	require.Equal(t, result.ID, replayedResult.ID, "replayed result/event result /%+v", resultEvents)
	require.Len(t, replayedEvents, 1, "replayed result/event result /%+v", resultEvents)
	require.Equal(t, resultEvents[0].ID, replayedEvents[0].ID, "replayed result/event result /%+v", resultEvents)
	var blockCount int
	if err := fixture.Store.pool.QueryRow(
		ctx,
		`SELECT count(*) FROM content_blocks block JOIN agents agent ON agent.id = block.agent_id WHERE agent.project_id = $1 AND block.agent_id = $2 AND block.owner_tool_call_result_id = $3`,
		testProjectID,
		fixture.AgentID,
		result.ID,
	).Scan(&blockCount); err != nil {
		t.Fatalf("count tool result content blocks: %v", err)
	}
	require.Equal(t, 2, blockCount, "tool result domain content block count")

	replay := completion
	replay.ResultContentParts = json.RawMessage(`[{"type":"structured_data","value":{"ok":false}}]`)
	replayedTool, err := fixture.Store.Execution().CompleteToolCall(ctx, replay)
	require.NoError(t, err)
	require.Equal(t, toolCall.ToolCallResultID, replayedTool.ToolCallResultID)
	require.JSONEq(t, string(toolCall.ResultContentParts), string(replayedTool.ResultContentParts))

	pendingToolCallID := createToolCallForProcessTestWithPermission(t, ctx, fixture,
		"kernel_tool_result_authority_pending", "read_process", false)
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 pendingToolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"ok"}]`),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "pending tool result admission error = %v, want %v", err,
		storeerr.ErrStateTransitionConflict)
	interaction := createPermissionInteractionForTest(t, ctx, fixture, pendingToolCallID,
		permissionRequestForStorageTest(t, "read_process"))
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 pendingToolCallID,
		Outcome:            executionstore.ToolResultOutcomeDenied,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"permission denied"}]`),
	})
	require.NoError(t, err, "complete denied tool call")
	closed, found, err := fixture.Store.Execution().GetAgentInteraction(ctx, testProjectID, fixture.AgentID,
		interaction.ID)
	require.NoError(t, err, "load closed interaction found")
	require.True(t, found, "load closed interaction found")
	require.Equal(t, executionstore.AgentInteractionStateCanceled, closed.State,
		"closed interaction state resolved_at=%v resolution=%s", closed.ResolvedAt, closed.Resolution)
	require.False(t, closed.ResolvedAt.IsZero(), "closed interaction state resolved_at=%v resolution=%s",
		closed.ResolvedAt, closed.Resolution)
	require.True(t, sameJSON(
		closed.Resolution,
		json.RawMessage(`{"reason":"tool_call_completed"}`),
	), "closed interaction state resolved_at=%v resolution=%s", closed.ResolvedAt, closed.Resolution)
}

func TestKernelToolCallBlockLinkageConstraints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_tool_call_block_linkage")
	now := fixture.Now.Add(time.Minute)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_tool_call_block_linkage", "read_process")
	modelOutputID := modelOutputIDForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
	})
	require.NoError(t, err, "complete first tool call")
	openingInputID, resultWatermark := openingInputAndWatermarkForProcessToolCallTest(t, ctx, fixture, toolCallID)
	agent, err := fixture.Store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load agent")
	otherContext := claimNormalContextAtFrontierTest(t, ctx, fixture, []uuid.UUID{openingInputID},
		agent.CurrentConfigID, resultWatermark, now.Add(time.Second))
	_, otherToolCalls := recordToolCallBatchForContextTest(
		t,
		ctx,
		fixture,
		otherContext.ID,
		"kernel_tool_call_block_linkage_other",
		[]toolCallForContextTest{{
			ProviderCallID: "call_kernel_tool_call_block_linkage_other",
			Name:           "read_process",
			Input:          json.RawMessage(`{}`),
		}},
		now.Add(2*time.Second),
	)
	require.Len(t, otherToolCalls, 1, "other tool batch")
	otherToolCallID := otherToolCalls[0].ID
	otherModelOutputID := modelOutputIDForToolCall(t, ctx, fixture.Store, fixture.AgentID, otherToolCallID)
	if _, err := executionstore.IntegrationCreateContentBlockTx(
		ctx,
		fixture.Store.pool,
		executionstore.IntegrationContentBlockInput{
			OwnerKind:          executionstore.ContentBlockOwnerModelOutput,
			OwnerModelOutputID: otherModelOutputID,
			CreateContentBlockInput: executionstore.CreateContentBlockInput{
				ProjectID:  testProjectID,
				AgentID:    fixture.AgentID,
				Ordinal:    1,
				BlockKind:  executionstore.ContentBlockKindToolCall,
				ToolCallID: toolCallID},
		},
	); !isPgConstraintViolation(err) {
		t.Fatalf("mismatched tool call block model output error = %v, want constraint violation", err)
	}
	var blockID, linkedToolCallID uuid.UUID
	if err := fixture.Store.pool.QueryRow(ctx, `
SELECT block.id, block.tool_call_id
FROM content_blocks AS block
JOIN tool_calls AS call
  ON call.agent_id = block.agent_id
 AND call.id = block.tool_call_id
JOIN agents agent ON agent.id = block.agent_id
WHERE agent.project_id = $1
  AND block.agent_id = $2
  AND block.owner_model_output_id = $3
  AND block.ordinal = 0
  AND block.block_kind = 'tool_call'
  AND call.id = $4
`, testProjectID, fixture.AgentID, modelOutputID, toolCallID).Scan(&blockID, &linkedToolCallID); err != nil {
		t.Fatalf("load matching tool call block linkage: %v", err)
	}
	require.Equal(t, toolCallID, linkedToolCallID, "content block tool call link")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE tool_calls
SET name = 'mutated_tool'
WHERE agent_id = $1 AND id = $2
`, fixture.AgentID, toolCallID)
	require.True(t, isPgReadOnlySQLTransaction(err), "mutate tool call proposal error = %v, want SQLSTATE 25006", err)
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE content_blocks
SET tool_call_id = NULL
WHERE agent_id = $1 AND id = $2
`, fixture.AgentID, blockID)
	require.True(t, isPgReadOnlySQLTransaction(err), "unlink tool call content block error = %v, want SQLSTATE 25006", err)
	_, err = fixture.Store.pool.Exec(ctx, `
DELETE FROM tool_calls
WHERE agent_id = $1 AND id = $2
`, fixture.AgentID, toolCallID)
	require.True(t, isPgReadOnlySQLTransaction(err), "delete tool call error = %v, want SQLSTATE 25006", err)
}

func TestToolCallInputRequiresJSONObject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "tool_call_input_requires_object")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "tool_call_input_requires_object", "read_process")
	_, err := fixture.Store.pool.Exec(ctx, `
INSERT INTO tool_calls (
    id,
    project_id,
    agent_id,
    model_output_id,
    provider_call_id,
    name,
    input,
    type,
    state,
    runtime_lock_id,
    created_at
)
SELECT
    uuidv7(),
    project_id,
    agent_id,
    model_output_id,
    provider_call_id || '_invalid_input',
    name,
    '[]'::jsonb,
    type,
    state,
    runtime_lock_id,
    created_at
FROM tool_calls
WHERE agent_id = $1
  AND id = $2
`, fixture.AgentID, toolCallID)
	require.True(t, isPgCheckViolation(err), "insert tool call with array input error = %v, want check violation", err)
}

func TestKernelToolCallProviderIdentityBound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_tool_call_provider_identity_bound")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_tool_call_provider_identity_bound",
		"read_process")
	_, err := fixture.Store.pool.Exec(ctx, `
INSERT INTO tool_calls(
  project_id, agent_id, model_output_id,
  provider_call_id, name, input, type, state, created_at
)
SELECT project_id, agent_id, model_output_id,
	       $3, name, input, type, state, created_at
FROM tool_calls
WHERE agent_id = $1 AND id = $2
`, fixture.AgentID, toolCallID, strings.Repeat("x", 2_001))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "oversized provider call id error")
	require.Equal(t, "23514", pgErr.Code, "oversized provider call id error")
}

func TestKernelAppendCompletedToolResultWritesTypedAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_append_completed_tool_result_authority")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_append_completed_tool_result_authority",
		"read_process")

	completed, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
	})
	require.NoError(t, err, "complete tool call")
	require.Equal(t, "model", completed.Caller)
	appended := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	require.Len(t, appended, 1, "events")
	require.Equal(t, events.KindToolResult, appended[0].Kind, "events")
	var resultID uuid.UUID
	if err := fixture.Store.pool.QueryRow(
		ctx,
		`SELECT event.tool_call_result_id FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.id = $3`,
		testProjectID,
		fixture.AgentID,
		appended[0].ID,
	).Scan(&resultID); err != nil {
		t.Fatalf("load typed event result pointer: %v", err)
	}
	require.NotEqual(t, uuid.Nil, resultID, "tool_result event has nil tool_call_result_id")
	result, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call result authority")
	require.True(t, found, "tool call result = %+v", result)
	require.Equal(t, resultID, result.ID, "tool call result = %+v", result)
	seed, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "next continuation seed after typed tool result")
	require.True(t, found, "continuation seed after typed tool result found seed=%+v", seed)
	require.Equal(t, completed.TurnID, seed.TurnID, "continuation seed after typed tool result found seed=%+v", seed)
	require.Len(t, seed.InputIDs, 1, "continuation seed after typed tool result found seed=%+v", seed)
}

func TestKernelCompletedToolResultReadUsesTypedAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_tool_result_content_authority")
	textToolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_tool_result_content_authority_text",
		"read_process")

	textCompleted, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 textToolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"from content block authority"}]`),
	})
	require.NoError(t, err, "complete text tool call")
	textRows, err := fixture.Store.Execution().ListCompletedToolCallsForTurn(ctx, testProjectID, fixture.AgentID,
		textCompleted.TurnID)
	require.NoError(t, err, "list completed text tool calls")
	require.Equal(t, 1, len(textRows), "text tool calls")
	if !strings.Contains(string(textRows[0].ResultContentParts), "from content block authority") {
		t.Fatalf("text result content parts = %s, want content_blocks authority only", textRows[0].ResultContentParts)
	}

	structuredToolCallID := createToolCallForProcessTest(t, ctx, fixture,
		"kernel_tool_result_content_authority_structured", "read_process")
	structuredCompleted, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 structuredToolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true,"source":"typed-result"}}]`),
	})
	require.NoError(t, err, "complete structured tool call")
	structuredRows, err := fixture.Store.Execution().ListCompletedToolCallsForTurn(ctx, testProjectID, fixture.AgentID,
		structuredCompleted.TurnID)
	require.NoError(t, err, "list completed structured tool calls")
	require.Equal(t, 1, len(structuredRows), "structured tool calls")
	if !strings.Contains(string(structuredRows[0].ResultContentParts), "typed-result") {
		t.Fatalf("structured result content parts = %s, want tool_call_results authority",
			structuredRows[0].ResultContentParts)
	}
}

func TestKernelZeroVisibleOutputToolResultIsTerminalAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_zero_visible_tool_result")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_zero_visible_tool_result", "read_process")

	completed, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[]`),
	})
	require.NoError(t, err, "complete zero-output tool call")
	result, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID)
	require.NoError(t, err, "get zero-output tool result authority")
	require.True(t, found, "zero-output result authority found result=%+v", result)
	rows, err := fixture.Store.Execution().ListCompletedToolCallsForTurn(ctx, testProjectID, fixture.AgentID,
		completed.TurnID)
	require.NoError(t, err, "list zero-output completed tool calls")
	if len(rows) != 1 || rows[0].ID != toolCallID || string(rows[0].ResultContentParts) != "[]" {
		t.Fatalf("zero-output completed rows = %+v", rows)
	}
}

func TestKernelCompletedToolResultRejectsUntypedMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_append_completed_tool_result_untyped")
	now := fixture.Now.Add(time.Minute)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_append_completed_tool_result_untyped",
		"read_process")

	completed, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
	})
	require.NoError(t, err, "complete tool call")
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	_, err = fixture.Store.pool.Exec(ctx, `
		INSERT INTO agent_events(agent_id, turn_id, sequence, event_kind, idempotency_key, created_at)
		VALUES ($1, $2, 999, 'tool_result', $3, $4)
	`, fixture.AgentID, turnID, "untyped-tool-call-completed:"+completed.ID.String(), now.Add(time.Second))
	require.Error(t, err, "untyped tool result marker unexpectedly appended")
	appended := listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID, toolCallID)
	require.Len(t, appended, 1, "typed events")
}

func TestKernelInvalidToolResultRollsBackCompletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_invalid_tool_result_rollback")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_invalid_tool_result_rollback", "read_process")

	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))

	_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            toolCallID,
		Outcome:       executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID: fixture.Lock.ID,
		ResultContentParts: json.RawMessage(
			`[{"type":"structured_data","value":{"ok":true},"transport_metadata":"discarded"}]`,
		),
	})
	require.Empty(t, publisher.intents)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "complete tool call error = %v, want invalid request", err)

	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call after rejected completion")
	require.Equal(t, executionstore.ToolCallStateReady, toolCall.State, "tool call changed after rejected completion: %+v",
		toolCall)
	require.Empty(t, toolCall.Outcome, "tool call changed after rejected completion: %+v", toolCall)
	require.Nil(t, toolCall.CompletedAt, "tool call changed after rejected completion: %+v", toolCall)
	if _, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID); err != nil {
		t.Fatalf("get result after rejected completion: %v", err)
	} else if found {
		t.Fatal("rejected completion persisted a tool result")
	}
	require.Len(t, listTypedToolResultEventsForToolCall(t, ctx, fixture.Store, fixture.AgentID,
		toolCallID), 0, "rejected completion persisted result events")
}
