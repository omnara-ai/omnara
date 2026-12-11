//go:build integration

package executionstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestConcurrentNormalModelCallClaimsHaveOneSender(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "normal_creator_authority")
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

	type result struct {
		claim executionstore.ModelCallClaim
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	for range 2 {
		go func() {
			defer workers.Done()
			<-start
			prepared1, err := fixture.Store.Execution().PrepareNormalModelCall(ctx, claimInput)
			claim := prepared1.Claim
			results <- result{claim: claim, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	claims := make([]executionstore.ModelCallClaim, 0, 2)
	for result := range results {
		require.NoError(t, result.err, "concurrent normal model call claim")
		claims = append(claims, result.claim)
	}
	if len(claims) != 2 || claims[0].Context.ID != claims[1].Context.ID ||
		claims[0].Created == claims[1].Created || claims[0].Claimed == claims[1].Claimed ||
		claims[0].Created != claims[0].Claimed || claims[1].Created != claims[1].Claimed {
		t.Fatalf("concurrent normal claims = %+v, want exactly one creator and sender", claims)
	}
}

func TestModelCallOpeningInputsRejectWrongProject(t *testing.T) {
	ctx := t.Context()
	f, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "opening-project-scope")
	var opening []uuid.UUID
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		`SELECT opening_input_ids FROM model_call_contexts WHERE id=$1`, claim.Context.ID).Scan(&opening))
	_, found, err := f.Store.Execution().GetModelCallContext(ctx, uuid.New(), f.AgentID, claim.Context.ID)
	require.NoError(t, err)
	require.False(t, found)
	_, err = f.Store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{ProjectID: uuid.New(),
			AgentID:         f.AgentID,
			RuntimeLockID:   f.Lock.ID,
			OpeningInputIDs: opening})
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)
}

func TestModelCallContextDatabaseGuardsRejectRebinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "attempt_transition_guards")
	rebindTests := []struct {
		name      string
		query     string
		secondArg bool
	}{
		{
			name:  "attempt number",
			query: `UPDATE model_call_contexts SET attempt_number = attempt_number + 1 WHERE id = $1`,
		},
		{
			name:      "runtime lock",
			query:     `UPDATE model_call_contexts SET runtime_lock_id = $2 WHERE id = $1`,
			secondArg: true,
		},
		{
			name:  "event frontier",
			query: `UPDATE model_call_contexts SET input_event_sequence = input_event_sequence + 1 WHERE id = $1`,
		},
	}
	for _, test := range rebindTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			args := []any{claim.Context.ID}
			if test.secondArg {
				args = append(args, fixture.AgentID)
			}
			_, err := fixture.Store.pool.Exec(ctx, test.query, args...)
			assertPgErrorMessage(t, err, "25006", "model_call_context identity and runtime ownership are immutable")
		})
	}
}

func TestModelCallContextDatabaseGuardsRejectInvalidProviderCost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "provider_cost_guard")
	for _, invalidCost := range []string{"NaN", "-0.000001"} {
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded',
    api_format = 'openai-chat-completions',
    api_variant = 'openrouter',
    provider_reported_cost_usd = $2::numeric,
    completed_at = statement_timestamp()
WHERE id = $1
`, claim.Context.ID, invalidCost)
		assertPgConstraint(t, err, "23514", "model_call_contexts_cost_valid")
	}

	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'failed',
    error_kind = 'provider_unavailable',
    provider_reported_cost_usd = 1,
    completed_at = statement_timestamp()
WHERE id = $1
`, claim.Context.ID)
	assertPgConstraint(t, err, "23514", "model_call_contexts_cost_has_api")

	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded',
    api_format = 'openai-chat-completions',
    api_variant = 'openrouter',
    input_tokens_total = 10,
    uncached_input_tokens = 10,
    effective_cost_usd = 1,
    effective_cost_kind = 'provider_reported',
    completed_at = statement_timestamp()
WHERE id = $1
`, claim.Context.ID)
	assertPgConstraint(t, err, "23514", "model_call_contexts_effective_cost_valid")
}

func TestModelCallContextDatabaseGuardsRejectInconsistentInputSplit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "input_split_guard")
	for _, split := range [][3]*int32{
		{new(int32(4)), new(int32(7)), nil},
		{new(int32(4)), new(int32(0)), new(int32(0))},
	} {
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'succeeded',
    api_format = 'openai-chat-completions',
    api_variant = 'openrouter',
    input_tokens_total = 10,
    uncached_input_tokens = $2,
    cache_read_input_tokens = $3,
    cache_write_input_tokens = $4,
    completed_at = statement_timestamp()
WHERE id = $1
`, claim.Context.ID, split[0], split[1], split[2])
		assertPgConstraint(t, err, "23514", "model_call_contexts_input_split")
	}
}

func TestModelCallContextIdentityIndexesRejectDuplicateLogicalContexts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	normalFixture, _, normal := newStartedNormalModelCallTestFixture(t, ctx, "normal_identity_guard")
	_, err := normalFixture.Store.pool.Exec(ctx, `
INSERT INTO model_call_contexts(
  turn_id, opening_input_ids, opening_event_sequence,
org_id, project_id, agent_id, operation_kind,
  attempt_number,
  agent_config_id, configured_model_revision_id,
  input_event_sequence, runtime_lock_id, state, created_at
)
SELECT turn_id, opening_input_ids, opening_event_sequence, org_id, project_id, agent_id, operation_kind,
       attempt_number,
       agent_config_id, configured_model_revision_id,
       input_event_sequence, runtime_lock_id, 'started', created_at + interval '1 second'
FROM model_call_contexts
WHERE id = $1`, normal.Context.ID)
	assertPgConstraint(t, err, "23505", "model_call_contexts_normal_identity_idx")

	compactionFixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "compaction_identity_guard")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	compaction := claimSentCompactionForRangeTest(t, ctx, compactionFixture, 1, frontier, frontier,
		compactionFixture.Now.Add(4*time.Second))
	duplicateTx, err := compactionFixture.Store.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = duplicateTx.Exec(ctx, `
UPDATE model_call_contexts
SET state='canceled', error_kind='canceled', error_message='test duplicate identity',
    completed_at=statement_timestamp()
WHERE id=$1`, compaction.Context.ID)
	require.NoError(t, err)
	_, err = duplicateTx.Exec(ctx, `
INSERT INTO model_call_contexts(
  turn_id, opening_input_ids, opening_event_sequence,
org_id, project_id, agent_id, operation_kind,
  attempt_number,
  agent_config_id, configured_model_revision_id,
  input_event_sequence, source_event_sequence_end,
  runtime_lock_id, state, created_at
)
SELECT turn_id, opening_input_ids, opening_event_sequence, org_id, project_id, agent_id, operation_kind,
       attempt_number,
       agent_config_id, configured_model_revision_id,
       input_event_sequence, source_event_sequence_end,
       runtime_lock_id, 'started',
       created_at + interval '1 second'
FROM model_call_contexts
WHERE id = $1`, compaction.Context.ID)
	_ = duplicateTx.Rollback(ctx)
	assertPgConstraint(t, err, "23505", "model_call_contexts_compaction_identity_idx")

	parentID := blockedNormalContextIDForRangeTest(t, ctx, compactionFixture, compaction.Context)
	var before, after int
	require.NoError(t, compactionFixture.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM model_call_contexts WHERE agent_id=$1`, compactionFixture.AgentID).Scan(&before))
	replayed, err := compactionFixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(
		ctx, executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID:        parentID,
			SourceEventSequenceEnd: *compaction.Context.SourceEventSequenceEnd,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID: testProjectID, AgentID: compactionFixture.AgentID, RuntimeLockID: compactionFixture.Lock.ID,
				ModelCallContextID: parentID,
				RecoveryKind:       executionstore.ModelCallRecoveryCompact,
				ErrorKind:          modelprotocol.ErrorKindContextWindow, ErrorMessage: "duplicate handoff",
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, compaction.Context.ID, replayed.CompactionCall.Context.ID)
	require.False(t, replayed.CompactionCall.Created)
	require.False(t, replayed.CompactionCall.Claimed)
	require.NoError(t, compactionFixture.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM model_call_contexts WHERE agent_id=$1`, compactionFixture.AgentID).Scan(&after))
	require.Equal(t, before, after)

	_, err = compactionFixture.Store.Execution().RecordModelCallFailureAndClaimCompaction(ctx,
		executionstore.RecordModelCallFailureAndClaimCompactionInput{
			ParentContextID: parentID, SourceEventSequenceEnd: *compaction.Context.SourceEventSequenceEnd - 1,
			Failure: executionstore.RecordRecoverableModelCallFailureInput{
				ProjectID: testProjectID, AgentID: compactionFixture.AgentID, RuntimeLockID: compactionFixture.Lock.ID,
				ModelCallContextID: parentID, RecoveryKind: executionstore.ModelCallRecoveryCompact,
				ErrorKind: modelprotocol.ErrorKindContextWindow, ErrorMessage: "second compaction branch",
			},
		})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
	require.NoError(t, compactionFixture.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM model_call_contexts WHERE agent_id=$1`, compactionFixture.AgentID).Scan(&after))
	require.Equal(t, before, after)

}

func TestModelCallRecoveryKindMatchesOperation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	normalFixture, _, normal := newStartedNormalModelCallTestFixture(t, ctx, "normal_source_adjustment_guard")
	_, err := normalFixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'failed',
    recovery_kind = 'reduce_compaction_source',
    error_kind = 'context_window',
    error_message = 'invalid normal source adjustment',
    completed_at = created_at
WHERE id = $1
`, normal.Context.ID)
	require.True(t, isPgCheckViolation(err), "normal source adjustment error = %v, want check violation", err)
	compactionFixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "compaction_compact_guard")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	compaction := claimSentCompactionForRangeTest(t, ctx, compactionFixture, admitted.Events[0].Sequence, frontier,
		frontier, compactionFixture.Now.Add(4*time.Second))
	_, err = compactionFixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'failed',
    recovery_kind = 'compact',
    error_kind = 'context_window',
    error_message = 'invalid nested compaction',
    retry_at = created_at + interval '1 second',
    completed_at = created_at + interval '1 second'
WHERE id = $1
`, compaction.Context.ID)
	require.True(t, isPgCheckViolation(err), "compaction compact recovery error = %v, want check violation", err)
}

func TestModelCallOperationRejectsSecondSemanticOutcome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, first := newStartedNormalModelCallTestFixture(t, ctx, "operation_outcome_guard")

	var turnID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT turn_id
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, testProjectID, fixture.AgentID, first.Context.ID).Scan(&turnID), "load model call turn")
	createModelOutputEventForTurnTest(t, ctx, fixture, turnID, first.Context.ID, "operation_outcome_guard_first",
		string(modelenvelope.StopReasonEndTurn), "resp_operation_outcome_guard_first", fixture.Now.Add(2*time.Second))

	var secondContextID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
INSERT INTO model_call_contexts(
  turn_id, opening_input_ids, opening_event_sequence,
org_id, project_id, agent_id, operation_kind,
  attempt_number, agent_config_id,
  configured_model_revision_id, input_event_sequence, runtime_lock_id,
  state, created_at
)
SELECT turn_id, opening_input_ids, opening_event_sequence, org_id, project_id, agent_id, operation_kind,
       attempt_number + 1, agent_config_id,
       configured_model_revision_id, input_event_sequence, runtime_lock_id,
       'started', statement_timestamp()
FROM model_call_contexts
WHERE id = $1
RETURNING id
`, first.Context.ID).Scan(&secondContextID), "insert second operation context")
	_, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID, fixture.AgentID, secondContextID)
	require.NoError(t, err, "load second operation context")
	require.True(t, found, "load second operation context")
	providerModelSlug := modelProviderSlugForContext(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		secondContextID)
	_, err = fixture.Store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			RuntimeLockID:      fixture.Lock.ID,
			ModelCallContextID: secondContextID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: providerModelSlug,
				ServedProviderModelSlug:    providerModelSlug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID:         "resp_operation_outcome_guard_second",
					StopReason: modelenvelope.StopReasonEndTurn,
				},
			},
		},
	)
	assertPgConstraint(t, err, "23505", "model_call_contexts_one_normal_outcome_idx")
}

func TestContextCheckpointDatabaseGuardsRejectMutationAndDuplicateEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_mutation_guards")
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	checkpoint, err := publishCheckpointForRangeTest(t, ctx, fixture, claim, "immutable checkpoint",
		fixture.Now.Add(5*time.Second))
	require.NoError(t, err, "publish checkpoint fixture")

	_, err = fixture.Store.pool.Exec(ctx, `UPDATE context_checkpoints SET summary = 'rewritten' WHERE id = $1`,
		checkpoint.ID)
	assertPgErrorMessage(t, err, "25006", "context_checkpoints are immutable")
	_, err = fixture.Store.pool.Exec(ctx, `DELETE FROM context_checkpoints WHERE id = $1`, checkpoint.ID)
	assertPgErrorMessage(t, err, "25006", "context_checkpoints are immutable")

	var turnID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT event.turn_id
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.id = $3
`, testProjectID, fixture.AgentID, checkpoint.CheckpointEventID).Scan(&turnID), "load checkpoint event turn")
	sequence, err := fixture.Store.Execution().MaxEventSequence(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "load checkpoint event sequence")
	_, err = fixture.Store.pool.Exec(ctx, `
INSERT INTO agent_events(
  agent_id, turn_id, sequence, event_kind,
  idempotency_key, context_checkpoint_id, created_at
)
VALUES ($1, $2, $3, 'context_checkpoint', $4, $5, $6)
`,
		fixture.AgentID,
		turnID,
		sequence+1,
		"duplicate-checkpoint-event:"+checkpoint.ID.String(),
		checkpoint.ID,
		fixture.Now.Add(6*time.Second),
	)
	assertPgConstraint(t, err, "23505", "agent_events_context_checkpoint_idx")
}

func assertPgConstraint(t *testing.T, err error, code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code || pgErr.ConstraintName != constraint {
		t.Fatalf("database error = %v, want SQLSTATE %s from %s", err, code, constraint)
	}
}
