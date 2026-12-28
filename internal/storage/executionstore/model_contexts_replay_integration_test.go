//go:build integration

package executionstore_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/modelretry"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/stretchr/testify/require"
)

func TestProviderReplaySuppressionCutoffUsesCompatiblePriorFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, agent := newMultiInputContinuationSeedFixture(t, ctx, "provider_replay_cutoff")
	originalRevisionID := currentModelRevisionForConfig(t, ctx, fixture.Store, testProjectID, agent.CurrentConfigID)
	originalRevision, err := fixture.Store.Models().GetConfiguredModelRevisionForUse(ctx, testOrgID, originalRevisionID)
	require.NoError(t, err, "load original model revision")

	insertStarted := func(revisionID uuid.UUID, frontier int64) uuid.UUID {
		t.Helper()
		var contextID uuid.UUID
		require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
INSERT INTO model_call_contexts(
  org_id, project_id, agent_id, operation_kind, attempt_number,
  agent_config_id, configured_model_revision_id, input_event_sequence,
  runtime_lock_id, state, created_at,turn_id,opening_input_ids,opening_event_sequence
)
VALUES ($1, $2, $3, 'normal', 1, $4, $5, $6, $7, 'started', statement_timestamp(),
(SELECT current_turn_id FROM agent_execution_state WHERE agent_id=$3), (SELECT
array_agg(i.id ORDER BY e.sequence) FROM agent_events e
JOIN agent_inputs i ON i.agent_id=e.agent_id AND i.id=e.agent_input_id
WHERE e.agent_id=$3 AND e.is_opening_event AND i.input_kind='content'),
(SELECT min(e.sequence) FROM agent_events e
JOIN agent_inputs i ON i.agent_id=e.agent_id AND i.id=e.agent_input_id
WHERE e.agent_id=$3 AND e.is_opening_event AND i.input_kind='content'))
RETURNING id
`, testOrgID, testProjectID, fixture.AgentID, agent.CurrentConfigID,
			revisionID, frontier, fixture.Lock.ID).Scan(&contextID), "insert model call at frontier %d", frontier)
		return contextID
	}
	insertStartedCompaction := func(revisionID uuid.UUID, frontier int64) uuid.UUID {
		t.Helper()
		parentID := insertStarted(revisionID, frontier)
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts SET state = 'failed', recovery_kind = 'compact',
    error_kind = 'context_window', error_message = 'test parent overflow', completed_at = statement_timestamp()
WHERE id = $1`, parentID)
		require.NoError(t, err, "finish compaction parent")
		var contextID uuid.UUID
		require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
INSERT INTO model_call_contexts(
  org_id, project_id, agent_id, operation_kind, attempt_number,
  agent_config_id, configured_model_revision_id, input_event_sequence,
  source_event_sequence_end, runtime_lock_id, state, created_at,turn_id,opening_input_ids,opening_event_sequence
)
VALUES ($1, $2, $3, 'compaction', 1, $4, $5, $6, 1, $7, 'started', statement_timestamp(),
(SELECT current_turn_id FROM agent_execution_state WHERE agent_id=$3), (SELECT
array_agg(i.id ORDER BY e.sequence) FROM agent_events e
JOIN agent_inputs i ON i.agent_id=e.agent_id AND i.id=e.agent_input_id
WHERE e.agent_id=$3 AND e.is_opening_event AND i.input_kind='content'),
(SELECT min(e.sequence) FROM agent_events e
JOIN agent_inputs i ON i.agent_id=e.agent_id AND i.id=e.agent_input_id
WHERE e.agent_id=$3 AND e.is_opening_event AND i.input_kind='content'))
RETURNING id
`, testOrgID, testProjectID, fixture.AgentID, agent.CurrentConfigID,
			revisionID, frontier, fixture.Lock.ID).Scan(&contextID), "insert compaction call at frontier %d", frontier)
		return contextID
	}
	finishFailure := func(
		contextID uuid.UUID,
		apiFormat modelprotocol.APIFormat,
		apiVariant modelprotocol.APIVariant,
		errorKind modelprotocol.ErrorKind,
	) {
		t.Helper()
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'failed', recovery_kind = 'retry',
    api_format = $2, api_variant = $3,
    error_kind = $4, error_code = 'test_provider_failure',
    error_message = 'test provider failure',
    retry_at = statement_timestamp(), completed_at = statement_timestamp()
WHERE id = $1
`, contextID, apiFormat, apiVariant, errorKind)
		require.NoError(t, err, "finish provider failure %s", contextID)
	}
	recordReplayRejection := func(
		revisionID uuid.UUID,
		frontier int64,
		apiFormat modelprotocol.APIFormat,
		apiVariant modelprotocol.APIVariant,
	) {
		t.Helper()
		finishFailure(insertStarted(revisionID, frontier), apiFormat, apiVariant, modelprotocol.ErrorKindReplayRejected)
	}
	cutoff := func(contextID uuid.UUID) int64 {
		t.Helper()
		policy, err := modelretry.RequestPolicyForModelCall(ctx, fixture.Store.Execution(), testProjectID,
			fixture.AgentID, contextID, model.RequestPolicy{})
		require.NoError(t, err, "get provider replay suppression cutoff")
		return policy.ProviderReplayCutoffEventSequence
	}
	finishCurrent := func(contextID uuid.UUID) {
		t.Helper()
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE model_call_contexts
SET state = 'canceled', error_kind = 'canceled', error_code = 'test_complete',
    error_message = 'test setup complete', completed_at = statement_timestamp()
WHERE id = $1
`, contextID)
		require.NoError(t, err, "finish current model call")
	}

	hasRejections := func(contextID uuid.UUID) bool {
		t.Helper()
		entry, err := fixture.Store.Execution().CheckPreparedModelCall(
			ctx, testProjectID, fixture.AgentID, contextID, fixture.Lock.ID,
		)
		require.NoError(t, err)
		return entry.HasReplayRejections
	}
	currentContextID := insertStarted(originalRevisionID, 500)
	require.False(t, hasRejections(currentContextID))
	require.Equal(t, int64(0), cutoff(currentContextID), "cutoff without a replay rejection")
	finishCurrent(currentContextID)

	recordReplayRejection(originalRevisionID, 100, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault)
	recordReplayRejection(originalRevisionID, 300, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault)

	differentSlug := originalRevision.ProviderModelSlug + "-different"
	patchedModel, err := fixture.Store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: originalRevision.ModelProviderConfigID,
		ID:                    originalRevision.ConfiguredModelID,
		ProviderModelSlug:     &differentSlug,
	})
	require.NoError(t, err, "create different-slug revision")
	recordReplayRejection(patchedModel.CurrentRevisionID, 420, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault)

	differentProvider, err := fixture.Store.Models().CreateModelProviderConfig(
		ctx,
		modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               "replay-cutoff-other-provider",
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			APIVariant:         modelprotocol.APIVariantDefault,
			BaseURL:            "https://other.example.com/v1",
			EndpointPath:       "/responses",
			CredentialSecretID: testDefaultProviderCredentialSecretID,
		},
	)
	require.NoError(t, err, "create different provider config")
	differentProviderModel, err := fixture.Store.Models().CreateConfiguredModel(
		ctx,
		modelstore.CreateConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: differentProvider.ID,
			Name:                  "replay-cutoff-other-model",
			ProviderModelSlug:     originalRevision.ProviderModelSlug,
			ContextWindowTokens:   128_000,
			MaxOutputTokens:       new(8_192),
		},
	)
	require.NoError(t, err, "create model under different provider config")
	recordReplayRejection(differentProviderModel.CurrentRevisionID, 410, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault)

	recordReplayRejection(originalRevisionID, 430, modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault)
	recordReplayRejection(originalRevisionID, 440, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantOpenRouter)
	finishFailure(insertStarted(originalRevisionID, 450), modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault, modelprotocol.ErrorKindProviderUnavailable)
	finishFailure(insertStartedCompaction(originalRevisionID, 460), modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault, modelprotocol.ErrorKindReplayRejected)
	recordReplayRejection(originalRevisionID, 600, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault)

	require.Equal(t, int64(300), cutoff(currentContextID), "compatible prior replay cutoff")

	changedContextWindow := originalRevision.ContextWindowTokens - 1
	sameRouteModel, err := fixture.Store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: originalRevision.ModelProviderConfigID,
		ID:                    originalRevision.ConfiguredModelID,
		ProviderModelSlug:     &originalRevision.ProviderModelSlug,
		ContextWindowTokens:   &changedContextWindow,
	})
	require.NoError(t, err, "create compatible new revision")
	sameRouteContextID := insertStarted(sameRouteModel.CurrentRevisionID, 501)
	require.True(t, hasRejections(sameRouteContextID))
	require.Equal(t, int64(300), cutoff(sameRouteContextID), "compatible new revision replay cutoff")
	finishCurrent(sameRouteContextID)

	anthropicProvider, err := fixture.Store.Models().CreateModelProviderConfig(
		ctx,
		modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               "replay-cutoff-anthropic",
			APIFormat:          modelprotocol.APIFormatAnthropicMessages,
			BaseURL:            "https://api.anthropic.com/v1",
			CredentialSecretID: testDefaultProviderCredentialSecretID,
		},
	)
	require.NoError(t, err, "create anthropic provider config")
	anthropicRevision := func(slug string) uuid.UUID {
		t.Helper()
		created, err := fixture.Store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: anthropicProvider.ID,
			Name:                  "replay-cutoff-" + slug,
			ProviderModelSlug:     slug,
			ContextWindowTokens:   200_000,
			MaxOutputTokens:       new(8_192),
		})
		require.NoError(t, err, "create anthropic model %s", slug)
		return created.CurrentRevisionID
	}
	recordReplayRejection(anthropicRevision("claude-sonnet-5-5"), 200, modelprotocol.APIFormatAnthropicMessages,
		modelprotocol.APIVariantDefault)
	recordReplayRejection(anthropicRevision("minimax-m3"), 350, modelprotocol.APIFormatAnthropicMessages,
		modelprotocol.APIVariantDefault)
	switchedContextID := insertStarted(anthropicRevision("claude-opus-5-5"), 502)
	require.Equal(t, int64(200), cutoff(switchedContextID), "claude model switch replay cutoff")
}
