//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func listTypedToolResultEventsForToolCall(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, toolCallID uuid.UUID,
) []events.Event {
	t.Helper()
	rows, err := store.pool.Query(ctx, `
SELECT event.id, event.agent_id, event.sequence, event.event_kind, event.created_at, coalesce(event.idempotency_key, '')
FROM agent_events event
JOIN tool_call_results result ON result.agent_id = event.agent_id
  AND result.id = event.tool_call_result_id
JOIN tool_call_read_projection tool_call
  ON tool_call.agent_id = result.agent_id
 AND tool_call.id = result.tool_call_id
WHERE tool_call.project_id = $1
  AND event.agent_id = $2
  AND result.tool_call_id = $3
  AND event.event_kind = 'tool_result'
ORDER BY event.sequence`, testProjectID, agentID, toolCallID)
	require.NoError(t, err, "list typed tool result events")
	defer rows.Close()
	out := []events.Event{}
	for rows.Next() {
		var id, rowAgentID uuid.UUID
		var sequence int64
		var kind, key string
		var at time.Time
		require.NoError(t, rows.Scan(&id, &rowAgentID, &sequence, &kind, &at, &key), "scan typed tool result event")
		event, err := events.New(events.NewInput{
			ID:             id,
			AgentID:        rowAgentID,
			Sequence:       sequence,
			Kind:           events.Kind(kind),
			At:             at,
			IdempotencyKey: key,
		})
		require.NoError(t, err, "construct typed tool result event")
		out = append(out, event)
	}
	require.NoError(t, rows.Err(), "iterate typed tool result events")
	return out
}

func modelOutputIDForToolCall(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, toolCallID uuid.UUID,
) uuid.UUID {
	t.Helper()
	var modelOutputID uuid.UUID
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT model_output_id
FROM tool_call_read_projection
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, testProjectID, agentID, toolCallID).Scan(&modelOutputID), "load tool call model output")
	return modelOutputID
}

func modelOutputContextForTurnTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	turnID uuid.UUID,
	testName string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	var openingInputID uuid.UUID
	var inputSequence int64
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT event.agent_input_id, event.sequence
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.turn_id = $3
  AND event.is_opening_event
ORDER BY event.sequence
LIMIT 1
`, testProjectID, fixture.AgentID, turnID).Scan(&openingInputID, &inputSequence), "load opening event for model output")
	var toolCallID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT tool_call.id
		FROM tool_call_read_projection tool_call
		WHERE tool_call.project_id = $1
		  AND tool_call.agent_id = $2
		  AND tool_call.turn_id = $3
		  AND tool_call.state = 'ready'
		ORDER BY tool_call.created_at, tool_call.id
		LIMIT 1`, testProjectID, fixture.AgentID, turnID).Scan(&toolCallID), "load pending tool call for model continuation")
	_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCallID,
		RuntimeLockID:      fixture.Lock.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[]`),
	})
	require.NoError(t, err, "complete tool call for model continuation")
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT max(event.sequence)
		FROM agent_events event
		JOIN agents agent ON agent.id = event.agent_id
		WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3`,
		testProjectID, fixture.AgentID, turnID).Scan(&inputSequence), "load continuation event sequence for model output")
	work, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "select model work for bare model output")
	require.True(t, found, "select model work for bare model output: no work found")
	prepared1, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:                testProjectID,
			AgentID:                  fixture.AgentID,
			RuntimeLockID:            fixture.Lock.ID,
			OpeningInputIDs:          []uuid.UUID{openingInputID},
			SourceModelCallContextID: work.ModelCallContextID,
			SourceModelOutputID:      work.SourceModelOutputID,
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim bare model output context")
	return claim.Context.ID
}

func createModelOutputEventForTurnTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	turnID, contextID uuid.UUID,
	testName, stopReason, providerResponseID string,
	now time.Time,
) (executionstore.ModelOutputAuthorityRecord, executionstore.TypedAgentEventRecord) {
	t.Helper()
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		contextID)
	require.NoError(t, err, "load model context for output found")
	require.True(t, found, "load model context for output found")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID, contextID)
	require.Equal(t, executionstore.ModelCallContextStarted, contextRecord.State, "model context state")
	responseID := providerResponseID
	if responseID == "" {
		responseID = "resp_" + testName
	}
	envelope := modelenvelope.ResponseEnvelope{
		RequestedProviderModelSlug: providerModelSlug,
		ServedProviderModelSlug:    providerModelSlug,
		APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
		APIVariant:                 "default",
		Normalized: modelenvelope.ResponseNormalized{
			ID:         responseID,
			StopReason: modelenvelope.StopReason(stopReason),
		},
	}
	event, err := fixture.Store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: contextID,
			ProviderResponse:   envelope,
		},
	)
	require.NoError(t, err, "record model output and complete context")
	modelOutput, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID, fixture.AgentID,
		contextID)
	require.NoError(t, err, "load recorded model output")
	require.True(t, found, "load recorded model output")
	return modelOutput, executionstore.TypedAgentEventRecord{
		Event:         event,
		TurnID:        turnID,
		ModelOutputID: modelOutput.ID,
	}
}

func recordToolCallBatchForContextTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	contextID uuid.UUID,
	testName string,
	calls []toolCallForContextTest,
	now time.Time,
) (events.Event, []executionstore.ToolCallRecord) {
	t.Helper()
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		contextID)
	require.NoError(t, err, "load model context for tool batch")
	require.True(t, found, "load model context for tool batch")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID, contextID)
	require.Equal(t, executionstore.ModelCallContextStarted, contextRecord.State, "model context state")
	parts := make([]modelenvelope.ResponsePart, 0, len(calls))
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(calls))
	for index := range calls {
		if calls[index].Type == "" {
			calls[index].Type = toolcatalog.ToolTypeBuiltIn
		}
		parts = append(parts, modelenvelope.ResponsePart{
			Type:           "tool_call",
			ProviderCallID: calls[index].ProviderCallID,
			ToolName:       calls[index].Name,
			ToolInput:      calls[index].Input,
		})
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ID:             calls[index].ID,
			ProviderCallID: calls[index].ProviderCallID,
			Type:           calls[index].Type,
		})
	}
	event, toolCalls, err := storagetest.RecordToolCallSourceAndCompleteContext(
		ctx, fixture.Store.Execution(),
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: contextID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID:         "resp_" + testName,
					Content:    parts,
					StopReason: modelenvelope.StopReasonToolUse,
				},
			},
			ToolCallBindings: bindings,
		},
	)
	require.NoError(t, err, "record tool call batch")
	return event, toolCalls
}

type toolCallForContextTest struct {
	ID             uuid.UUID
	ProviderCallID string
	Name           string
	Input          json.RawMessage
	Type           string
}

func markToolCallReadyForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
	now time.Time,
) {
	t.Helper()
	_, err := fixture.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	})
	require.NoError(t, err, "mark tool call ready")
}

func createContextForAdmittedTurnTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	admitted executionstore.AdmittedAgentInputTurn,
	agent executionstore.AgentRecord,
	testName string,
	now time.Time,
) executionstore.ModelCallContextRecord {
	t.Helper()
	inputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, input := range admitted.Inputs {
		inputIDs = append(inputIDs, input.ID)
	}
	return claimNormalContextAtFrontierTest(t, ctx, fixture, inputIDs, agent.CurrentConfigID,
		admitted.Events[len(admitted.Events)-1].Sequence, now)
}

func claimNormalContextAtFrontierTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	openingInputIDs []uuid.UUID,
	agentConfigID uuid.UUID,
	inputEventSequence int64,
	now time.Time,
) executionstore.ModelCallContextRecord {
	t.Helper()
	work, found, err := fixture.Store.Execution().NextAgentModelWork(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "select model work for context claim")
	require.True(t, found, "select model work for context claim: no work found")
	prepared2, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:                testProjectID,
			AgentID:                  fixture.AgentID,
			RuntimeLockID:            fixture.Lock.ID,
			OpeningInputIDs:          openingInputIDs,
			SourceModelCallContextID: work.ModelCallContextID,
			SourceModelOutputID:      work.SourceModelOutputID,
		})
	claim := prepared2.Claim

	require.NoError(t, err, "claim model context")
	return claim.Context
}

func appendSyntheticLatestContentTurnForFrontierTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	testName string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	inputID := testID("input_" + testName)
	turnID := testID("turn_" + testName)
	actorID := fixture.omnaraActorID(t, ctx)
	_, err := fixture.Store.pool.Exec(ctx, `
		INSERT INTO agent_inputs(id, project_id, agent_id, state, delivery_mode, actor_id, input_kind, queued_at, metadata)
		VALUES ($1, $2, $3, 'received', 'queued', $4, 'content', $5, '{}'::jsonb)
	`, inputID, testProjectID, fixture.AgentID, actorID, now)
	require.NoError(t, err, "insert synthetic latest input")
	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin synthetic latest turn")
	defer func() { _ = tx.Rollback(ctx) }()
	event, err := executionstore.IntegrationAppendTypedAgentEventTx(
		ctx,
		notifications.NewTxNotifications(),
		tx,
		executionstore.AppendTypedAgentEventInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			TurnID:         turnID,
			IsOpeningEvent: true,
			Kind:           events.KindAgentInput,
			IdempotencyKey: "agent_input:" + inputID.String(),
			AgentInputID:   inputID,
		},
	)
	require.NoError(t, err, "append synthetic latest input event")
	_, err = tx.Exec(ctx, `
		UPDATE agent_inputs
		SET state = 'resolved',
		    admitted_event_id = $4,
		    admitted_at = $5,
		    resolved_at = $5
		WHERE id = $1 AND project_id = $2 AND agent_id = $3
	`, inputID, testProjectID, fixture.AgentID, event.Event.ID, now)
	require.NoError(t, err, "resolve synthetic latest input")
	var turnSequence int64
	if err := tx.QueryRow(
		ctx,
		`SELECT coalesce(max(turn.turn_sequence), 0) + 1 FROM agent_turns turn JOIN agents agent ON agent.id = turn.agent_id WHERE agent.project_id = $1 AND turn.agent_id = $2`,
		testProjectID,
		fixture.AgentID,
	).Scan(&turnSequence); err != nil {
		t.Fatalf("load next turn sequence: %v", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_turns(id, agent_id, turn_sequence, latest_event_id, latest_semantic_event_id)
		VALUES ($1, $2, $4, $3, $3)
	`, turnID, fixture.AgentID, event.Event.ID, turnSequence)
	require.NoError(t, err, "insert synthetic latest turn")
	require.NoError(t, tx.Commit(ctx), "commit synthetic latest turn")
	require.NoError(t, fixture.Store.Execution().RepairExecutionForTest(ctx, testProjectID, fixture.AgentID))
	return turnID
}

func newStartedNormalModelCallTestFixture(
	t *testing.T,
	ctx context.Context,
	testName string,
) (processDaemonFixture, executionstore.AgentRecord, executionstore.ModelCallClaim) {
	t.Helper()
	fixture, admitted, agent := newMultiInputContinuationSeedFixture(t, ctx, testName)
	openingInputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, input := range admitted.Inputs {
		openingInputIDs = append(openingInputIDs, input.ID)
	}
	prepared3, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: openingInputIDs,
		})
	claim := prepared3.Claim

	require.NoError(t, err, "claim started normal model call")
	return fixture, agent, claim
}

func newMultiInputContinuationSeedFixture(
	t *testing.T,
	ctx context.Context,
	testName string,
) (processDaemonFixture, executionstore.AdmittedAgentInputTurn, executionstore.AgentRecord) {
	t.Helper()
	fixture := newProcessDaemonFixture(t, ctx, testName)
	firstInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"first"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "idem-" + testName + "-first",
		},
	)
	require.NoError(t, err, "create first steering input")
	secondInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"second"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "idem-" + testName + "-second",
		},
	)
	require.NoError(t, err, "create second steering input")
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	if !found || len(admitted.Inputs) != 2 || admitted.Inputs[0].ID != firstInput.ID ||
		admitted.Inputs[1].ID != secondInput.ID ||
		len(admitted.Events) != 2 {
		t.Fatalf("expected two opening steering inputs, found=%v admitted=%+v", found, admitted)
	}
	agent, err := fixture.Store.Execution().GetAgentInProject(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load agent")
	return fixture, admitted, agent
}

func completeToolCallForContinuationSeedTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	turnID, contextID uuid.UUID,
	testName string,
	now time.Time,
) executionstore.ToolCallRecord {
	t.Helper()
	_, toolCalls := recordToolCallBatchForContextTest(
		t,
		ctx,
		fixture,
		contextID,
		testName,
		[]toolCallForContextTest{{
			ProviderCallID: "call_" + testName,
			Name:           "read_process",
			Input:          json.RawMessage(`{}`),
			Type:           toolcatalog.ToolTypeBuiltIn,
		}},
		now,
	)
	require.Len(t, toolCalls, 1, "recorded tool calls")
	require.Equal(t, turnID, toolCalls[0].TurnID, "recorded tool calls")
	toolCall := toolCalls[0]
	_, err := fixture.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            toolCall.ID,
		RuntimeLockID: fixture.Lock.ID,
	})
	require.NoError(t, err, "mark tool call ready")
	completed, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 toolCall.ID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`),
	})
	require.NoError(t, err, "complete tool call")
	return completed
}

func toolCallSourceSequenceForCheckpointTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
) int64 {
	t.Helper()
	var sequence int64
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT source_event_sequence
FROM tool_call_read_projection tool_call
WHERE tool_call.project_id = $1 AND tool_call.agent_id = $2 AND tool_call.id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&sequence), "load tool call source sequence")
	return sequence
}

func claimSentCompactionForRangeTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	start, end, frontier int64,
	now time.Time,
) executionstore.ModelCallClaim {
	t.Helper()
	latestSequence, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load compaction source frontier")
	require.Equal(t, frontier, latestSequence, "compaction source frontier")
	overflowInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"trigger checkpoint overflow"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: fmt.Sprintf("checkpoint-overflow-%d-%d-%d", start, end, now.UnixNano()),
		},
	)
	require.NoError(t, err, "create checkpoint overflow input")
	unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(ctx) }()
	_, err = agentexecution.LockTestAgent(ctx, unit, testProjectID, fixture.AgentID, nil)
	require.NoError(t, err)
	admitted, err := executionstore.IntegrationAdmitInputs(ctx, unit, testProjectID, fixture.AgentID)
	require.NoError(t, err)
	if len(admitted.Events) == 0 {
		require.NoError(t, unit.Rollback(ctx))
		id := uuid.New()
		_, err = fixture.Store.pool.Exec(
			ctx,
			`INSERT INTO model_call_contexts(id,org_id,project_id,agent_id,turn_id,operation_kind,attempt_number,agent_config_id,configured_model_revision_id,input_event_sequence,source_event_sequence_end,runtime_lock_id,opening_input_ids,opening_event_sequence,state,created_at)
SELECT $1,c.org_id,c.project_id,c.agent_id,c.turn_id,'compaction',1,c.agent_config_id,
c.configured_model_revision_id,$3,$3,$4,c.opening_input_ids,c.opening_event_sequence,
'started',statement_timestamp()
FROM agent_execution_state s JOIN model_call_contexts c ON c.agent_id=s.agent_id AND
c.id=s.normal_context_id WHERE s.agent_id=$2`,
			id,
			fixture.AgentID,
			end,
			fixture.Lock.ID,
		)
		require.NoError(t, err)
		record, found, err := fixture.Store.Execution().
			GetModelCallContext(ctx, testProjectID, fixture.AgentID, id)
		require.NoError(t, err)
		require.True(t, found)
		return executionstore.ModelCallClaim{Context: record, Created: true, Claimed: true}
	}
	overflowFrontier := admitted.Events[len(admitted.Events)-1].Sequence
	h, err := unit.Handle(testProjectID, fixture.AgentID)
	require.NoError(t, err)
	loaded, err := h.LoadExecution(ctx)
	require.NoError(t, err)
	openingInputIDs := loaded.Selection.Model.Opening.InputIDs
	require.NoError(t, unit.Commit(ctx, "fixture compaction admission"))
	require.Len(t, admitted.Inputs, 1, "admitted checkpoint overflow input = %+v", admitted)
	require.Equal(t, overflowInput.ID, admitted.Inputs[0].ID, "admitted checkpoint overflow input = %+v", admitted)
	_, err = fixture.Store.Execution().CaptureAgentConfigForEventWatermark(ctx, testProjectID, fixture.AgentID,
		overflowFrontier)
	require.NoError(t, err, "capture checkpoint overflow config")
	prepared4, err := fixture.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			RuntimeLockID:   fixture.Lock.ID,
			OpeningInputIDs: openingInputIDs,
		})
	parent := prepared4.Claim

	require.NoError(t, err, "claim checkpoint overflow parent")
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parent.Context.ID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: parent.Context.ID,
				RuntimeLockID:      fixture.Lock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "test_checkpoint_overflow",
				ErrorMessage:       "model context exceeded",
			},
			SourceEventSequenceEnd: end,
		},
	)
	require.NoError(t, err, "record checkpoint overflow parent failure")
	return handoff.CompactionCall
}

func publishCheckpointForRangeTest(
	_ *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	claim executionstore.ModelCallClaim,
	summary string,
	now time.Time,
) (executionstore.ContextCheckpointRecord, error) {
	return fixture.Store.Execution().PublishContextCheckpoint(ctx, executionstore.PublishContextCheckpointInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID,
		RuntimeLockID: fixture.Lock.ID, ModelCallContextID: claim.Context.ID,
		Summary:            summary,
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		APIVariant:         modelprotocol.APIVariantDefault,
		ProviderResponseID: "resp_" + summary,
	})
}

func appendCancelStopEventForContinuationSeedTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	turnID uuid.UUID,
	now time.Time,
) events.Event {
	t.Helper()
	actorID := fixture.omnaraActorID(t, ctx)
	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin cancel stop event fixture")
	defer func() { _ = tx.Rollback(ctx) }()
	controlInput := executionstore.AgentInputRecord{ID: uuid.New()}
	_, err = tx.Exec(
		ctx,
		`INSERT INTO agent_inputs(id,project_id,agent_id,actor_id,input_kind,delivery_mode,control_type,state,queued_at,metadata) VALUES($1,$2,$3,$4,'control','immediate','cancel_current','received',statement_timestamp(),'{}')`,
		controlInput.ID,
		testProjectID,
		fixture.AgentID,
		actorID,
	)
	require.NoError(t, err)
	eventRecord, err := executionstore.IntegrationAppendTypedAgentEventTx(
		ctx,
		notifications.NewTxNotifications(),
		tx,
		executionstore.AppendTypedAgentEventInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			TurnID:         turnID,
			Kind:           events.KindAgentInput,
			IdempotencyKey: "agent_input:" + controlInput.ID.String(),
			AgentInputID:   controlInput.ID,
		},
	)
	require.NoError(t, err, "append cancel stop event")
	require.NoError(t, executionstore.IntegrationUpdateAgentTurnLatestEventQuery(ctx, tx, testProjectID,
		fixture.AgentID, turnID, eventRecord.Event.ID, uuid.Nil), "update turn latest cancel event")
	_, err = tx.Exec(ctx,
		`UPDATE agent_inputs SET state='resolved',admitted_event_id=$2,admitted_at=$3,resolved_at=$3 WHERE id=$1`,
		controlInput.ID, eventRecord.Event.ID, eventRecord.Event.At)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx), "commit cancel stop event fixture")
	require.NoError(t, fixture.Store.Execution().RepairExecutionForTest(ctx, testProjectID, fixture.AgentID))
	return eventRecord.Event
}

func isPgConstraintViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) &&
		(pgErr.Code == "23502" || pgErr.Code == "23505" || pgErr.Code == "23514" || pgErr.Code == "23503")
}

func assertPgErrorMessage(t *testing.T, err error, code, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code || pgErr.Message != message {
		t.Fatalf("database error = %v, want %s %q", err, code, message)
	}
}

func isPgCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func isPgForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

func isPgReadOnlySQLTransaction(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "25006"
}

func blockedNormalContextIDForRangeTest(
	t *testing.T, ctx context.Context, fixture processDaemonFixture, compaction executionstore.ModelCallContextRecord,
) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `SELECT id FROM model_call_contexts
		WHERE agent_id=$1 AND input_event_sequence=$2 AND operation_kind='normal' AND recovery_kind='compact'`,
		compaction.AgentID, compaction.InputEventSequence).Scan(&id), "load blocked normal context")
	return id
}
