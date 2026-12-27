//go:build integration

package executionstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestModelCallRowConstraintsProtectImmutableEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "model_call_database_guards")
	openingInputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, input := range admitted.Inputs {
		openingInputIDs = append(openingInputIDs, input.ID)
	}
	claimInput := executionstore.PrepareNormalModelCallInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		RuntimeLockID:   fixture.Lock.ID,
		OpeningInputIDs: openingInputIDs,
	}
	prepared1, err := fixture.Store.Execution().PrepareNormalModelCall(ctx, claimInput)
	claim := prepared1.Claim
	require.NoError(t, err, "claim guarded model context")
	prepared2, err := fixture.Store.Execution().PrepareNormalModelCall(ctx, claimInput)
	replayed := prepared2.Claim
	require.NoError(t, err, "re-find normal model context")
	if replayed.Context.ID != claim.Context.ID || replayed.Created || replayed.Claimed {
		t.Fatalf("replayed normal claim = %+v, want existing context without send authority", replayed)
	}
	_, terminalInsertErr := fixture.Store.pool.Exec(ctx, `
INSERT INTO model_call_contexts(
  turn_id, opening_input_ids, opening_event_sequence,
org_id, project_id, agent_id, operation_kind,
  attempt_number, agent_config_id, configured_model_revision_id,
  input_event_sequence, runtime_lock_id, state,
  error_kind, error_message, created_at, completed_at
)
SELECT turn_id, opening_input_ids, opening_event_sequence, org_id, project_id, agent_id, operation_kind,
       attempt_number + 1000, agent_config_id, configured_model_revision_id,
       input_event_sequence, runtime_lock_id,
       'failed', 'invalid_request', 'inserted terminal', created_at, created_at
FROM model_call_contexts
WHERE id = $1`, claim.Context.ID)
	assertPgErrorMessage(t, terminalInsertErr, "23514", "model_call_contexts must be inserted in started state")

	nullRangeTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin NULL compaction range test")
	_, nullRangeErr := nullRangeTx.Exec(ctx, `
INSERT INTO model_call_contexts(
  turn_id, opening_input_ids, opening_event_sequence,
org_id, project_id, agent_id, operation_kind,
  attempt_number,
  agent_config_id, configured_model_revision_id,
  input_event_sequence, source_event_sequence_end,
  runtime_lock_id, state, created_at
)
SELECT turn_id, opening_input_ids, opening_event_sequence, org_id, project_id, agent_id, 'compaction',
       attempt_number + 1001,
       agent_config_id, configured_model_revision_id,
       input_event_sequence, NULL, runtime_lock_id, 'started', created_at
FROM model_call_contexts
WHERE id = $1`, claim.Context.ID)
	_ = nullRangeTx.Rollback(ctx)
	require.True(t, isPgCheckViolation(nullRangeErr), "NULL compaction range error = %v, want check violation",
		nullRangeErr)

	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin terminal context mutation test")
	_, err = tx.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'canceled', error_kind = 'canceled', error_code = 'test_canceled',
    error_message = 'test cancellation', completed_at = now()
WHERE id = $1`, claim.Context.ID)
	require.NoError(t, err, "perform legal context transition")
	_, terminalContextErr := tx.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded'
WHERE id = $1`, claim.Context.ID)
	assertPgErrorMessage(t, terminalContextErr, "25006", "terminal model_call_contexts are immutable")
	_ = tx.Rollback(ctx)

	tx, err = fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin terminal failed-context mutation test")
	_, err = tx.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'failed', error_kind = 'invalid_request',
    error_message = 'test terminal transition', completed_at = created_at
WHERE id = $1`, claim.Context.ID)
	require.NoError(t, err, "perform legal failed-context transition")
	_, terminalFailedContextErr := tx.Exec(ctx, `
UPDATE model_call_contexts
SET error_message = 'mutated terminal evidence'
WHERE id = $1`, claim.Context.ID)
	assertPgErrorMessage(t, terminalFailedContextErr, "25006", "terminal model_call_contexts are immutable")
	_ = tx.Rollback(ctx)

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET api_format = 'openai_responses', api_variant = 'default',
    provider_response_id = 'injected-response-id', output_tokens_total = 1
WHERE id = $1`, claim.Context.ID)
	require.True(t, isPgCheckViolation(err), "started provider evidence error = %v, want check violation", err)

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET api_format = 'openai_responses', api_variant = ''
WHERE id = $1`, claim.Context.ID)
	require.True(t, isPgCheckViolation(err), "empty API variant error = %v, want check violation", err)

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded', completed_at = created_at,
    api_format = 'openai_responses', api_variant = 'default',
    error_code = 'stale_error', error_message = 'stale response error',
    error_details = '{"status_code":429}'::jsonb
WHERE id = $1`, claim.Context.ID)
	require.True(t, isPgCheckViolation(err), "succeeded context error evidence error = %v, want check violation", err)
}

func TestKernelRecordModelOutputWritesTypedAuthority(t *testing.T) {
	t.Parallel()
	for _, stopReason := range []modelenvelope.StopReason{
		modelenvelope.StopReasonEndTurn, modelenvelope.StopReasonMaxTokens,
	} {
		t.Run(string(stopReason), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture, _, modelClaim := newStartedNormalModelCallTestFixture(t, ctx, "kernel_model_output_authority")
			now := fixture.Now.Add(time.Minute)
			providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
				modelClaim.Context.ID)
			providerResponse := modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				ProviderReportedCostUSD:    "0.0000125",
				ProviderMetadata: modelenvelope.ProviderMetadata{
					OpenRouter: modelenvelope.OpenRouterMetadata{Provider: "test-provider"},
				},
				Normalized: modelenvelope.ResponseNormalized{
					ID:         "resp_kernel_model_output_authority",
					Content:    []modelenvelope.ResponsePart{{Type: "text", Text: "hello"}},
					StopReason: stopReason,
					Usage:      modeltest.UncachedUsage(1, 1),
				},
			}
			recordInput := executionstore.RecordModelOutputAndCompleteContextInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				RuntimeLockID:      fixture.Lock.ID,
				ModelCallContextID: modelClaim.Context.ID,
				ProviderResponse:   providerResponse,
			}
			event, err := fixture.Store.Execution().RecordModelOutputAndCompleteContext(ctx, recordInput)
			require.NoError(t, err, "record typed model output")
			boundary, err := fixture.Store.Execution().IsOutputLimitBoundary(
				ctx, recordInput.ProjectID, recordInput.AgentID, event.Sequence)
			if err != nil || boundary != (stopReason == modelenvelope.StopReasonMaxTokens) {
				t.Fatalf("output limit boundary = %v, err = %v, stop reason = %s", boundary, err, stopReason)
			}

			require.Equal(t, events.KindModelOutput, event.Kind, "event=%+v, want typed model output projection", event)
			replayed, err := fixture.Store.Execution().RecordModelOutputAndCompleteContext(ctx, recordInput)
			require.NoError(t, err, "replay typed model output")
			require.Equal(t, event.ID, replayed.ID, "replayed event")
			require.Equal(t, event.Sequence, replayed.Sequence, "replayed event")
			changedReason := recordInput
			changedReason.ProviderResponse.Normalized.StopReason = modelenvelope.StopReasonToolUse
			replayed, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(ctx, changedReason)
			require.NoError(t, err)
			require.Equal(t, event.ID, replayed.ID)

			var pending int
			require.NoError(t, fixture.Store.pool.QueryRow(
				ctx,
				`SELECT count(*) FROM agent_execution_state h JOIN agents a ON a.id=h.agent_id WHERE a.project_id=$1 AND h.agent_id=$2 AND h.logical_ready_at IS NOT NULL`,
				testProjectID,
				fixture.AgentID,
			).
				Scan(&pending))
			wantPending := 0
			if stopReason == modelenvelope.StopReasonMaxTokens {
				wantPending = 1
			}
			require.Equal(t, wantPending, pending, "pending work")
			conflictingCostInput := recordInput
			conflictingCostInput.ProviderResponse.ProviderReportedCostUSD = "0.0000126"
			replayed, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(ctx, conflictingCostInput)
			require.NoError(t, err)
			require.Equal(t, event.ID, replayed.ID)

			var modelOutputID uuid.UUID
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, `SELECT event.model_output_id FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.id = $3`,
				testProjectID,
				fixture.AgentID,
				event.ID).
				Scan(&modelOutputID), "load model output event pointer")
			require.NotEqual(t, uuid.Nil, modelOutputID, "model_output event missing model_output_id")
			modelOutput, found, err := fixture.Store.Execution().GetModelOutputForContext(ctx, testProjectID,
				fixture.AgentID, modelClaim.Context.ID)
			require.NoError(t, err, "load model output authority")
			require.True(t, found, "load model output authority")
			require.Equal(t, providerResponse.Normalized.ID, modelOutput.ProviderResponseID, "model output provider response id")
			completedContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID,
				fixture.AgentID, modelClaim.Context.ID)
			require.NoError(t, err, "load completed model call context")
			require.True(t, found, "load completed model call context")
			require.Equal(t, providerResponse.ProviderReportedCostUSD, completedContext.ProviderReportedCostUSD,
				"model call provider-reported cost")
			if completedContext.ProviderMetadata != providerResponse.ProviderMetadata {
				t.Fatalf("model call provider metadata = %+v, want %+v", completedContext.ProviderMetadata,
					providerResponse.ProviderMetadata)
			}
			readEventsPage, err := fixture.Store.Execution().
				ListAgentEventsForRead(ctx, testProjectID, fixture.AgentID, 0, executionstore.HistoryPageRequest{Limit: 100})
			require.NoError(t, err, "list agent events for read")
			readEvents := readEventsPage.Events
			var readModelOutput *executionstore.AgentEventReadRecord
			for index := range readEvents {
				if readEvents[index].ID == event.ID {
					readModelOutput = &readEvents[index]
				}
			}
			require.NotNil(t, readModelOutput, "model output event %s missing from read projection", event.ID)
			require.Equal(t, stopReason, readModelOutput.ModelStopReason, "read stop reason")
			if readModelOutput.ModelUsage != providerResponse.Normalized.Usage ||
				readModelOutput.ProviderMetadata != providerResponse.ProviderMetadata {
				t.Fatalf("read projection usage=%+v metadata=%+v, want %+v and %+v", readModelOutput.ModelUsage,
					readModelOutput.ProviderMetadata, providerResponse.Normalized.Usage,
					providerResponse.ProviderMetadata)
			}
			var inputTokens, outputTokens, contentBlocks int
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT coalesce(context.input_tokens_total, 0),
       coalesce(context.output_tokens_total, 0),
       (SELECT count(*) FROM content_blocks block
        WHERE block.agent_id = output.agent_id
          AND block.owner_model_output_id = output.id)
FROM model_outputs output
JOIN model_call_contexts context
  ON context.agent_id = output.agent_id
 AND context.id = output.model_call_context_id
WHERE context.project_id = $1 AND output.agent_id = $2 AND output.id = $3
	`,
				testProjectID,
				fixture.AgentID,
				modelOutputID).Scan(&inputTokens, &outputTokens, &contentBlocks), "load model output usage")
			require.Equal(t, 1, inputTokens, "model output usage/content input")
			require.Equal(t, 1, outputTokens, "model output usage/content input")
			require.Equal(t, 1, contentBlocks, "model output usage/content input")
			appendTx, err := fixture.Store.pool.Begin(ctx)
			require.NoError(t, err, "begin late model output append")
			_, err = appendTx.Exec(ctx, `
INSERT INTO content_blocks(
  agent_id, owner_kind, owner_model_output_id,
  ordinal, block_kind, text_content, created_at
)
VALUES ($1, 'model_output', $2, 1, 'text', 'late append', $3)
`, fixture.AgentID, modelOutputID, now.Add(2*time.Second))
			_ = appendTx.Rollback(ctx)
			require.True(t, isPgCheckViolation(err), "late model output block error = %v, want check violation", err)
			var matchingLineage int
			if err := fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)
FROM model_outputs output
JOIN model_call_contexts context
  ON context.agent_id = output.agent_id
 AND context.id = output.model_call_context_id
WHERE context.project_id = $1
  AND output.agent_id = $2
  AND output.id = $3
  AND output.model_call_context_id = $4
  AND context.state = 'succeeded'
`, testProjectID, fixture.AgentID, modelOutputID, modelClaim.Context.ID).Scan(&matchingLineage); err != nil {
				t.Fatalf("load model output context lineage: %v", err)
			}
			require.Equal(t, 1, matchingLineage, "model output lineage rows")
		})
	}
}

func TestKernelProviderModelOutputRequiresSucceededNormalContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_model_output_context_boundary")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_model_output_context_boundary", "read_process")
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	firstContextID := modelOutputContextForTurnTest(t, ctx, fixture, turnID,
		"kernel_model_output_context_boundary_first", fixture.Now.Add(time.Minute))
	firstContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		firstContextID)
	require.NoError(t, err, "load first model context found")
	require.True(t, found, "load first model context found")
	failedAt := fixture.Now.Add(time.Minute + time.Second)
	handoff, err := fixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: firstContextID,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ModelCallContextID: firstContextID,
				RuntimeLockID:      fixture.Lock.ID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          "context_window",
				ErrorCode:          "test_cross_context_output",
				ErrorMessage:       "model context exceeded",
			},
			SourceEventSequenceEnd: firstContext.InputEventSequence,
		},
	)
	require.NoError(t, err, "fail first model context for compaction")
	secondClaim := handoff.CompactionCall
	_, err = fixture.Store.pool.Exec(ctx, `
INSERT INTO model_outputs(
  agent_id, model_call_context_id,
  served_provider_model_slug,
  stop_reason, created_at
)
VALUES ($1, $2, 'test-model', 'end_turn', $3)
`, fixture.AgentID, secondClaim.Context.ID, failedAt)
	require.True(t, isPgCheckViolation(err), "non-normal producer context error = %v, want check violation", err)
}

func TestKernelModelOutputRequiresTypedEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_model_output_typed_event_required")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "kernel_model_output_typed_event_required",
		"read_process")
	turnID := turnIDForProcessToolCallTest(t, ctx, fixture, toolCallID)
	contextID := modelOutputContextForTurnTest(t, ctx, fixture, turnID, "kernel_model_output_typed_event_required",
		fixture.Now.Add(2*time.Minute))
	contextRecord, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID,
		contextID)
	require.NoError(t, err, "load typed-event model context")
	require.True(t, found, "load typed-event model context")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID, contextID)
	tx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin orphan model output tx")
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded', completed_at = created_at,
    api_format = 'openai_responses', api_variant = 'default'
WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID,
		fixture.AgentID,
		contextRecord.ID,
	)
	require.NoError(t, err, "stage succeeded typed-event context")
	_, err = executionstore.IntegrationCreateModelOutputAuthorityTx(
		ctx,
		tx,
		executionstore.CreateModelOutputAuthorityInput{
			ProjectID:               testProjectID,
			AgentID:                 fixture.AgentID,
			ModelCallContextID:      contextID,
			ServedProviderModelSlug: providerModelSlug,
			StopReason:              "end_turn",
		},
	)
	require.NoError(t, err, "create orphan model output fixture")
	err = tx.Commit(ctx)
	require.True(t, isPgCheckViolation(err), "commit orphan model output error = %v, want check violation", err)
}
