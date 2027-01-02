//go:build integration

package executionstore_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func createAgentEventWebhook(
	t *testing.T, fixture processDaemonFixture, eventTypes []string,
) executionstore.EventWebhookRecord {
	t.Helper()
	if eventTypes == nil {
		eventTypes = []string{"agent_input", "model_output", "tool_result", "context_checkpoint", "tool_call_update"}
	}
	record, err := fixture.Store.Execution().CreateEventWebhook(t.Context(), executionstore.CreateEventWebhookInput{
		ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   fixture.AgentID,
		},
		Settings: webhookconfig.Settings{URL: "https://example.com/events", EventTypes: eventTypes},
	})
	require.NoError(t, err)
	return record
}

func assertWebhookToolStates(
	t *testing.T,
	fixture processDaemonFixture,
	toolID uuid.UUID,
	expected []string,
) {
	t.Helper()
	rows, err := fixture.Store.pool.Query(t.Context(),
		"SELECT tool_state FROM event_webhook_deliveries WHERE agent_id = $1 AND tool_call_id = $2 ORDER BY id",
		fixture.AgentID, toolID)
	require.NoError(t, err)
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		require.NoError(t, rows.Scan(&state))
		states = append(states, state)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, expected, states)
}

func assertInteractionWebhookUpdates(
	t *testing.T, fixture processDaemonFixture, publisher *recordingPostCommitPublisher,
	toolID uuid.UUID, expected []notifications.ToolCallUpdatedCommitted,
) {
	t.Helper()
	var published []notifications.ToolCallUpdatedCommitted
	for _, intent := range publisher.intents {
		if update, ok := intent.(notifications.ToolCallUpdatedCommitted); ok && update.ToolCallID == toolID {
			published = append(published, update)
		}
	}
	require.Equal(t, expected, published)
	rows, err := fixture.Store.pool.Query(t.Context(),
		`SELECT tool_state, interaction_update FROM event_webhook_deliveries
		 WHERE agent_id = $1 AND tool_call_id = $2 ORDER BY id`, fixture.AgentID, toolID)
	require.NoError(t, err)
	defer rows.Close()
	var queued []notifications.ToolCallUpdatedCommitted
	for rows.Next() {
		update := notifications.ToolCallUpdatedCommitted{AgentID: fixture.AgentID, ToolCallID: toolID}
		var interaction json.RawMessage
		require.NoError(t, rows.Scan(&update.State, &interaction))
		if len(interaction) > 0 {
			require.NoError(t, json.Unmarshal(interaction, &update.InteractionUpdate))
		}
		queued = append(queued, update)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, expected, queued)
}

func TestApprovedCustomToolCallUpdateCarriesInput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "custom_approval")
	toolID := createTypedToolCallForProcessTest(t, ctx, fixture,
		"custom_approval", "lookup_customer", toolcatalog.ToolTypeCustom, false)
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	interaction := createPermissionInteractionForTest(t, ctx, fixture, toolID,
		permissionRequestForStorageTest(t, "lookup_customer"))
	_, err := fixture.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: interaction.ID,
		Resolution: interactionform.Resolution{
			Answers: []interactionform.Answer{{OptionIndices: []int{toolpermission.AllowOptionIndex}}},
		},
		Actor: mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err)
	call, found, err := fixture.Store.Execution().GetCustomToolCallInput(ctx, testProjectID, fixture.AgentID, toolID)
	require.NoError(t, err)
	require.True(t, found)
	var ready []notifications.ToolCallUpdatedCommitted
	for _, intent := range publisher.intents {
		if update, ok := intent.(notifications.ToolCallUpdatedCommitted); ok &&
			update.ToolCallID == toolID && update.State == "ready" {
			ready = append(ready, update)
		}
	}
	require.Len(t, ready, 1)
	require.Equal(t, "lookup_customer", ready[0].Name)
	require.JSONEq(t, string(call.Input), string(ready[0].Input))
}

func TestInteractionWebhookLifecycle(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"permission", "question"} {
		for _, action := range []string{"resolve", "deny", "stop", "archive", "steer", "fail"} {
			if kind == "question" && (action == "deny" || action == "fail") {
				continue
			}
			t.Run(kind+"/"+action, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				fixture := newProcessDaemonFixture(t, ctx, "interaction_webhook")
				toolID := createToolCallForProcessTestWithPermission(t, ctx, fixture,
					"interaction_webhook", "ask_question", kind == "question")
				createAgentEventWebhook(t, fixture, []string{"tool_call_update"})
				publisher := &recordingPostCommitPublisher{}
				fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
				var interaction executionstore.AgentInteractionRecord
				openingState := "awaiting_permission"
				if kind == "permission" {
					interaction = createPermissionInteractionForTest(t, ctx, fixture, toolID,
						permissionRequestForStorageTest(t, "ask_question"))
				} else {
					interaction = createQuestionInteractionForTest(t, ctx, fixture, toolID)
					replayed := createQuestionInteractionForTest(t, ctx, fixture, toolID)
					require.Equal(t, interaction.ID, replayed.ID)
					openingState = "waiting"
				}
				closingState, interactionState := "completed", "canceled"
				switch action {
				case "resolve", "deny":
					option := toolpermission.AllowOptionIndex
					if action == "deny" {
						option = toolpermission.DenyOptionIndex
					} else if kind == "permission" {
						closingState = "ready"
					}
					input := executionstore.ResolveAgentInteractionInput{
						ProjectID: testProjectID, AgentID: fixture.AgentID, ID: interaction.ID,
						Resolution: interactionform.Resolution{
							Answers: []interactionform.Answer{{OptionIndices: []int{option}}},
						},
						Actor: mustOmnaraActorParams(t, fixture.UserID),
					}
					for range 2 {
						_, err := fixture.Store.Execution().ResolveAgentInteraction(ctx, input)
						require.NoError(t, err)
					}
					interactionState = "resolved"
				case "stop":
					_, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
						ProjectID: testProjectID, AgentID: fixture.AgentID, Actor: mustOmnaraActorParams(t, fixture.UserID),
					})
					require.NoError(t, err)
				case "archive":
					_, _, err := fixture.Store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID,
						userPrincipal(fixture.UserID))
					require.NoError(t, err)
				case "steer":
					_, _, _, err := fixture.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
						ProjectID: testProjectID, AgentID: fixture.AgentID, Actor: mustOmnaraActorParams(t, fixture.UserID),
						ContentBlocks: json.RawMessage(`[{"type":"text","text":"change direction"}]`),
						DeliveryMode:  executionstore.DeliveryModeSteering, CancelOpenInteractions: true,
						IdempotencyKey: "cancel-interaction",
					})
					require.NoError(t, err)
				case "fail":
					_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
						ProjectID: testProjectID, AgentID: fixture.AgentID, ID: toolID,
						RuntimeLockID: fixture.Lock.ID, Outcome: executionstore.ToolResultOutcomeFailed,
					})
					require.NoError(t, err)
				}
				assertInteractionWebhookUpdates(t, fixture, publisher, toolID, []notifications.ToolCallUpdatedCommitted{
					{AgentID: fixture.AgentID, ToolCallID: toolID, State: openingState,
						InteractionUpdate: &notifications.AgentInteractionUpdate{
							ID: interaction.ID, InteractionKind: kind, State: "open",
						}},
					{AgentID: fixture.AgentID, ToolCallID: toolID, State: closingState,
						InteractionUpdate: &notifications.AgentInteractionUpdate{
							ID: interaction.ID, InteractionKind: kind, State: interactionState,
						}},
				})
			})
		}
	}
}

func TestInteractionWebhookCancelMultipleTools(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_interaction_webhooks")
	toolIDs := createToolCallBatchForProcessTest(
		t, ctx, fixture, "cancel_interaction_webhooks", []processToolCallBatchItem{
			{TestName: "permission", ToolName: "ask_question", ToolType: toolcatalog.ToolTypeBuiltIn},
			builtInProcessToolCallBatchItem("question", "ask_question"),
			customProcessToolCallBatchItem("custom", "custom_tool"),
		},
	)
	permission := createPermissionInteractionForTest(t, ctx, fixture, toolIDs[0],
		permissionRequestForStorageTest(t, "ask_question"))
	question := createQuestionInteractionForTest(t, ctx, fixture, toolIDs[1])
	createAgentEventWebhook(t, fixture, []string{"tool_call_update"})
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	for range 2 {
		_, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID, Actor: mustOmnaraActorParams(t, fixture.UserID),
		})
		require.NoError(t, err)
	}
	for i, interaction := range []*executionstore.AgentInteractionRecord{&permission, &question, nil} {
		expected := notifications.ToolCallUpdatedCommitted{
			AgentID: fixture.AgentID, ToolCallID: toolIDs[i], State: "completed",
		}
		if interaction != nil {
			expected.InteractionUpdate = &notifications.AgentInteractionUpdate{
				ID: interaction.ID, InteractionKind: string(interaction.InteractionKind), State: "canceled",
			}
		}
		assertInteractionWebhookUpdates(t, fixture, publisher, toolIDs[i],
			[]notifications.ToolCallUpdatedCommitted{expected})
	}
}

func TestInteractionWebhookPermissionThenQuestion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "permission_then_question_webhook")
	toolID := createToolCallForProcessTestWithPermission(t, ctx, fixture,
		"permission_then_question_webhook", "ask_question", false)
	createAgentEventWebhook(t, fixture, []string{"tool_call_update"})
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	permission := createPermissionInteractionForTest(t, ctx, fixture, toolID,
		permissionRequestForStorageTest(t, "ask_question"))
	resolve := executionstore.ResolveAgentInteractionInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: permission.ID,
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{OptionIndices: []int{0}}}},
		Actor:      mustOmnaraActorParams(t, fixture.UserID),
	}
	_, err := fixture.Store.Execution().ResolveAgentInteraction(ctx, resolve)
	require.NoError(t, err)
	question := createQuestionInteractionForTest(t, ctx, fixture, toolID)
	require.NotEqual(t, permission.ID, question.ID)
	resolve.ID = question.ID
	_, err = fixture.Store.Execution().ResolveAgentInteraction(ctx, resolve)
	require.NoError(t, err)
	assertInteractionWebhookUpdates(t, fixture, publisher, toolID, []notifications.ToolCallUpdatedCommitted{
		{AgentID: fixture.AgentID, ToolCallID: toolID, State: "awaiting_permission",
			InteractionUpdate: &notifications.AgentInteractionUpdate{
				ID: permission.ID, InteractionKind: "permission", State: "open",
			}},
		{AgentID: fixture.AgentID, ToolCallID: toolID, State: "ready",
			InteractionUpdate: &notifications.AgentInteractionUpdate{
				ID: permission.ID, InteractionKind: "permission", State: "resolved",
			}},
		{AgentID: fixture.AgentID, ToolCallID: toolID, State: "waiting",
			InteractionUpdate: &notifications.AgentInteractionUpdate{
				ID: question.ID, InteractionKind: "question", State: "open",
			}},
		{AgentID: fixture.AgentID, ToolCallID: toolID, State: "completed",
			InteractionUpdate: &notifications.AgentInteractionUpdate{
				ID: question.ID, InteractionKind: "question", State: "resolved",
			}},
	})
}

func TestEventWebhookFiltersBeforeEnqueue(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		eventTypes  []string
		sequences   []int64
		toolUpdates int
	}{
		{"all", nil, []int64{1, 2, 3, 4}, 1},
		{"tools", []string{"tool_call_update"}, []int64{}, 1},
		{"timeline", []string{"model_output", "context_checkpoint"}, []int64{2, 4}, 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newProcessDaemonFixture(t, ctx, "webhook_filter")
			createAgentEventWebhook(t, fixture, scenario.eventTypes)
			_, err := fixture.Store.pool.Exec(ctx, "DELETE FROM event_webhook_deliveries WHERE agent_id = $1", fixture.AgentID)
			require.NoError(t, err)
			pending := notifications.NewTxNotifications()
			for i, kind := range []string{"agent_input", "model_output", "tool_result", "context_checkpoint"} {
				pending.AddAgentEvent(fixture.AgentID, int64(i+1), kind)
			}
			pending.AddToolCallUpdate(fixture.AgentID, uuid.New(), "ready", nil)
			unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
			require.NoError(t, err)
			defer func() { _ = unit.Rollback(ctx) }()
			*unit.Notifications() = *pending
			require.NoError(t, unit.Commit(ctx, "filter test"))
			var sequences []int64
			var toolUpdates int
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
				SELECT coalesce(
				    array_agg(event_sequence ORDER BY event_sequence) FILTER (WHERE event_sequence IS NOT NULL),
				    '{}'::bigint[]),
				       count(tool_call_id)
				FROM event_webhook_deliveries WHERE agent_id = $1 AND org_id = $2`,
				fixture.AgentID, testOrgID).Scan(&sequences, &toolUpdates))
			require.Equal(t, scenario.sequences, sequences)
			require.Equal(t, scenario.toolUpdates, toolUpdates)
		})
	}
}

func TestEventWebhookEnqueueWakesSendersOnlyAfterCommittedInserts(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name       string
		eventTypes []string
		noWebhook  bool
		rollback   bool
		wakeups    int
	}{
		{name: "matching", eventTypes: nil, wakeups: 1},
		{name: "filtered", eventTypes: []string{"context_checkpoint"}},
		{name: "no webhook", noWebhook: true},
		{name: "rolled back", eventTypes: nil, rollback: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture := newProcessDaemonFixture(t, ctx, "webhook_wakeup")
			if !scenario.noWebhook {
				createAgentEventWebhook(t, fixture, scenario.eventTypes)
			}
			_, err := fixture.Store.pool.Exec(ctx, "DELETE FROM event_webhook_deliveries WHERE agent_id = $1", fixture.AgentID)
			require.NoError(t, err)
			publisher := &recordingPostCommitPublisher{}
			store := newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
			unit, err := store.Execution().IntegrationBeginUnit(ctx)
			require.NoError(t, err)
			defer func() { _ = unit.Rollback(ctx) }()
			unit.Notifications().AddAgentEvent(fixture.AgentID, 1, "agent_input")
			unit.Notifications().AddAgentEvent(fixture.AgentID, 2, "model_output")
			unit.Notifications().AddToolCallUpdate(fixture.AgentID, uuid.New(), "ready", nil)
			if scenario.rollback {
				require.NoError(t, unit.Rollback(ctx))
			} else {
				require.NoError(t, unit.Commit(ctx, "webhook wakeup test"))
			}
			var queued int
			require.NoError(t, fixture.Store.pool.QueryRow(ctx,
				"SELECT count(*) FROM event_webhook_deliveries WHERE agent_id = $1", fixture.AgentID).Scan(&queued))
			require.Equal(t, scenario.wakeups > 0, queued > 0, "a wakeup accompanies exactly the queued deliveries")
			require.Equal(t, scenario.wakeups, publisher.eventWebhookWakeups())
		})
	}
}

func TestEventWebhookClaimsRecoverAndExpire(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "webhook_claims")
	createAgentEventWebhook(t, fixture, nil)
	_, err := fixture.Store.pool.Exec(ctx, "DELETE FROM event_webhook_deliveries WHERE agent_id = $1", fixture.AgentID)
	require.NoError(t, err)
	pending := notifications.NewTxNotifications()
	toolID := uuid.New()
	interaction := notifications.AgentInteractionUpdate{
		ID:              uuid.New(),
		InteractionKind: "permission",
		State:           "resolved",
	}
	pending.AddToolCallUpdate(fixture.AgentID, toolID, "ready", &interaction)
	unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(ctx) }()
	*unit.Notifications() = *pending
	require.NoError(t, unit.Commit(ctx, "webhook test"))
	var attempts int
	var claimed bool
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT attempt_count, claim_token IS NOT NULL
		FROM event_webhook_deliveries WHERE agent_id = $1`, fixture.AgentID).Scan(&attempts, &claimed))
	require.Zero(t, attempts)
	require.False(t, claimed)
	first, err := fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, testOrgID, first.OrgID)
	require.Equal(t, "ready", *first.ToolState)
	require.Equal(t, &interaction, first.InteractionUpdate)
	require.Equal(t, int32(1), first.AttemptCount)
	require.GreaterOrEqual(t, first.QueueWait, time.Duration(0))
	require.Less(t, first.QueueWait, 10*time.Second)
	_, err = fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	_, err = fixture.Store.pool.Exec(
		ctx,
		`UPDATE event_webhook_deliveries
		 SET next_attempt_at = statement_timestamp() - interval '1 minute',
		     claim_expires_at = statement_timestamp() - interval '1 second'
		 WHERE id = $1`,
		first.ID,
	)
	require.NoError(t, err)
	second, err := fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.NotEqual(t, first.ClaimToken, second.ClaimToken)
	require.Equal(t, int32(2), second.AttemptCount)
	require.GreaterOrEqual(t, second.QueueWait, 500*time.Millisecond)
	require.Less(t, second.QueueWait, 10*time.Second)
	require.NoError(t, fixture.Store.Execution().CompleteEventWebhookDelivery(ctx, first.ID, first.ClaimToken))
	_, err = fixture.Store.Execution().RetryEventWebhookDelivery(ctx, first.ID, first.ClaimToken, time.Minute)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	retry, err := fixture.Store.Execution().RetryEventWebhookDelivery(ctx, second.ID, second.ClaimToken, time.Minute)
	require.NoError(t, err)
	require.False(t, retry.GaveUp)
	var nextAttemptAt time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		"SELECT next_attempt_at FROM event_webhook_deliveries WHERE id = $1", second.ID).Scan(&nextAttemptAt))
	require.True(t, nextAttemptAt.Equal(retry.NextAttemptAt))
	_, err = fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	_, err = fixture.Store.pool.Exec(
		ctx,
		"UPDATE event_webhook_deliveries SET next_attempt_at = statement_timestamp() - interval '1 second' WHERE id = $1",
		first.ID,
	)
	require.NoError(t, err)
	third, err := fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, first.ID, third.ID)
	require.Equal(t, first.InteractionUpdate, third.InteractionUpdate)
	require.Equal(t, int32(3), third.AttemptCount)
	require.GreaterOrEqual(t, third.QueueWait, 500*time.Millisecond)
	require.Less(t, third.QueueWait, 10*time.Second)
	_, err = fixture.Store.pool.Exec(ctx,
		"UPDATE event_webhook_deliveries SET created_at = statement_timestamp() - interval '9 minutes 30 seconds' WHERE id = $1",
		third.ID,
	)
	require.NoError(t, err)
	retry, err = fixture.Store.Execution().RetryEventWebhookDelivery(ctx, third.ID, third.ClaimToken, time.Minute)
	require.NoError(t, err)
	require.True(t, retry.GaveUp)
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		"SELECT next_attempt_at, claim_token IS NOT NULL FROM event_webhook_deliveries WHERE id = $1",
		third.ID).Scan(&nextAttemptAt, &claimed))
	require.True(t, nextAttemptAt.Equal(retry.NextAttemptAt))
	require.False(t, claimed)
	_, err = fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	_, err = fixture.Store.pool.Exec(ctx,
		`UPDATE event_webhook_deliveries
   SET claim_token = $2, claim_expires_at = statement_timestamp() + interval '30 seconds' WHERE id = $1`,
		third.ID, third.ClaimToken)
	require.NoError(t, err)
	_, err = fixture.Store.pool.Exec(ctx,
		"UPDATE event_webhook_deliveries SET created_at = statement_timestamp() - interval '11 minutes' WHERE id = $1",
		first.ID)
	require.NoError(t, err)
	deleted, err := fixture.Store.Execution().DeleteExpiredEventWebhookDeliveries(ctx, 500)
	require.NoError(t, err)
	require.Zero(t, deleted)
	_, err = fixture.Store.pool.Exec(
		ctx,
		"UPDATE event_webhook_deliveries SET claim_expires_at = statement_timestamp() - interval '1 second' WHERE id = $1",
		first.ID,
	)
	require.NoError(t, err)
	_, err = fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	deleted, err = fixture.Store.Execution().DeleteExpiredEventWebhookDeliveries(ctx, 500)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	var count int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		"SELECT count(*) FROM event_webhook_deliveries WHERE id = $1", first.ID).Scan(&count))
	require.Zero(t, count)
}

func TestEventWebhookClaimsShareOrganizationLimits(t *testing.T) {
	t.Parallel()
	const perOrgLimit = 3
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "webhook_org_limits")
	createAgentEventWebhook(t, fixture, []string{"tool_call_update"})
	pool := fixture.Store.pool
	_, err := pool.Exec(ctx, "DELETE FROM event_webhook_deliveries")
	require.NoError(t, err)

	otherOrgID, otherProjectID := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Other org', statement_timestamp(), statement_timestamp())",
		otherOrgID,
	)
	require.NoError(t, err)
	storagefixture.InsertProject(t, ctx, pool, otherOrgID, otherProjectID, "Other project", "other-project",
		fixture.Now)
	_, err = fixture.Store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: otherOrgID, UserID: fixture.UserID, Role: "admin",
	})
	require.NoError(t, err)
	secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: otherOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "provider-key",
		Material: secrets.GenericMaterial{Value: "test-key"}, Actor: userPrincipal(fixture.UserID),
	})
	require.NoError(t, err)
	_, err = fixture.Store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID: otherOrgID, Name: "openai-prod", APIFormat: "openai-responses", APIVariant: "default",
		BaseURL: "https://example.com/v1", EndpointPath: "/responses", CredentialSecretID: secret.ID,
	})
	require.NoError(t, err)
	config := storagefixture.SeedAgentConfig(t, ctx, fixture.Store.Models(), fixture.Store.Execution(),
		otherOrgID, otherProjectID, testAgentConfigYAML())
	otherAgent, err := fixture.Store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: otherProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	pending := notifications.NewTxNotifications()
	for range perOrgLimit + 2 {
		pending.AddToolCallUpdate(fixture.AgentID, uuid.New(), "ready", nil)
	}
	_, err = fixture.Store.Execution().CreateEventWebhook(ctx, executionstore.CreateEventWebhookInput{
		ProjectID: otherProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   otherAgent.ID,
		},
		Settings: webhookconfig.Settings{URL: "https://example.com/events", EventTypes: []string{"tool_call_update"}},
	})
	require.NoError(t, err)
	pending.AddToolCallUpdate(otherAgent.ID, uuid.New(), "ready", nil)
	unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(ctx) }()
	*unit.Notifications() = *pending
	require.NoError(t, unit.Commit(ctx, "org limits test"))

	workers := []*executionstore.Store{fixture.Store.Execution(), newIntegrationStore(pool).Execution()}
	claimed := make([]executionstore.EventWebhookDelivery, 0, perOrgLimit)
	for i := range perOrgLimit {
		delivery, claimErr := workers[i%2].ClaimEventWebhookDelivery(ctx, perOrgLimit)
		require.NoError(t, claimErr)
		require.Equal(t, testOrgID, delivery.OrgID)
		claimed = append(claimed, delivery)
	}
	other, err := workers[0].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.NoError(t, err)
	require.Equal(t, otherOrgID, other.OrgID)
	require.NoError(t, workers[0].CompleteEventWebhookDelivery(ctx, other.ID, other.ClaimToken))
	_, err = workers[1].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.ErrorIs(t, err, storeerr.ErrNotFound)

	require.NoError(t, workers[0].CompleteEventWebhookDelivery(ctx, claimed[0].ID, claimed[0].ClaimToken))
	delivery, err := workers[1].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.NoError(t, err)
	require.Equal(t, testOrgID, delivery.OrgID)
	_, err = workers[0].RetryEventWebhookDelivery(ctx, claimed[1].ID, claimed[1].ClaimToken, time.Minute)
	require.NoError(t, err)
	_, err = workers[1].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.NoError(t, err)
	_, err = workers[0].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.ErrorIs(t, err, storeerr.ErrNotFound)

	_, err = pool.Exec(ctx,
		"UPDATE event_webhook_deliveries SET claim_expires_at = statement_timestamp() - interval '1 second' WHERE id = $1",
		claimed[2].ID,
	)
	require.NoError(t, err)
	recovered, err := workers[1].ClaimEventWebhookDelivery(ctx, perOrgLimit)
	require.NoError(t, err)
	require.Equal(t, claimed[2].ID, recovered.ID)
	require.NotEqual(t, claimed[2].ClaimToken, recovered.ClaimToken)
}

func TestGetCustomToolCallInputSkipsOtherToolTypes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "custom_input")
	ids := createToolCallBatchForProcessTest(t, ctx, fixture, "custom_input", []processToolCallBatchItem{
		customProcessToolCallBatchItem("custom_input_custom", "lookup_customer"),
		builtInProcessToolCallBatchItem("custom_input_built_in", "run_command"),
	})
	call, found, err := fixture.Store.Execution().GetCustomToolCallInput(ctx, testProjectID, fixture.AgentID, ids[0])
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "lookup_customer", call.Name)
	_, found, err = fixture.Store.Execution().GetCustomToolCallInput(ctx, testProjectID, fixture.AgentID, ids[1])
	require.NoError(t, err)
	require.False(t, found)
}

func TestEventWebhookEnqueueFailureRollsBackTransaction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "webhook_rollback")
	createAgentEventWebhook(t, fixture, nil)
	toolID := createTypedToolCallForProcessTest(t, ctx, fixture,
		"webhook_rollback", "external_lookup", toolcatalog.ToolTypeCustom, false)
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	_, err := fixture.Store.pool.Exec(ctx,
		"ALTER TABLE event_webhook_deliveries ADD CONSTRAINT reject_ready CHECK (tool_state <> 'ready')")
	require.NoError(t, err)
	input := executionstore.MarkToolCallReadyInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: toolID, RuntimeLockID: fixture.Lock.ID,
	}
	_, err = fixture.Store.Execution().MarkToolCallReady(ctx, input)
	require.Error(t, err)
	require.Empty(t, publisher.intents)
	tool, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateAwaitingAuthorization, tool.State)
	assertWebhookToolStates(t, fixture, toolID, []string{"awaiting_authorization"})
	_, err = fixture.Store.pool.Exec(ctx, "ALTER TABLE event_webhook_deliveries DROP CONSTRAINT reject_ready")
	require.NoError(t, err)
	_, err = fixture.Store.Execution().MarkToolCallReady(ctx, input)
	require.NoError(t, err)
	assertWebhookToolStates(t, fixture, toolID, []string{"awaiting_authorization", "ready"})
	require.Equal(t, 1, publisher.eventWebhookWakeups(), "the committed retry wakes webhook senders")
}

func TestEventWebhookCleanupIsBoundedAndPreservesUnexpiredDeliveries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "webhook_cleanup")
	createAgentEventWebhook(t, fixture, []string{"tool_call_update"})
	pending := notifications.NewTxNotifications()
	toolIDs := make([]uuid.UUID, 6)
	for i := range toolIDs {
		toolIDs[i] = uuid.New()
		pending.AddToolCallUpdate(fixture.AgentID, toolIDs[i], "ready", nil)
	}
	unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(ctx) }()
	*unit.Notifications() = *pending
	require.NoError(t, unit.Commit(ctx, "cleanup test"))
	for i, toolID := range toolIDs {
		_, err := fixture.Store.pool.Exec(ctx, `
			UPDATE event_webhook_deliveries
			SET created_at = statement_timestamp() - $2::double precision * interval '4 minutes'
			WHERE tool_call_id = $1`, toolID, i)
		require.NoError(t, err)
	}
	for _, expected := range []int{2, 1, 0} {
		deleted, err := fixture.Store.Execution().DeleteExpiredEventWebhookDeliveries(ctx, 2)
		require.NoError(t, err)
		require.EqualValues(t, expected, deleted)
	}
	var remaining int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		"SELECT count(*) FROM event_webhook_deliveries WHERE agent_id = $1", fixture.AgentID).Scan(&remaining))
	require.Equal(t, 3, remaining)
}

func TestEventWebhookDeletedOwnersHaveNoDeliveryEndpoint(t *testing.T) {
	for _, owner := range []struct {
		name  string
		query string
		id    uuid.UUID
	}{
		{"project", "UPDATE projects SET deleted_at = statement_timestamp() WHERE id = $1", testProjectID},
		{"org", "UPDATE orgs SET deleted_at = statement_timestamp() WHERE id = $1", testOrgID},
	} {
		t.Run(owner.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newProcessDaemonFixture(t, ctx, "webhook_deleted_owner")
			webhook := createAgentEventWebhook(t, fixture, nil)
			endpoint, err := fixture.Store.Execution().GetEventWebhookEndpoint(ctx, testOrgID, webhook.ID, fixture.AgentID)
			require.NoError(t, err)
			require.NotEmpty(t, endpoint.URL)
			pending := notifications.NewTxNotifications()
			pending.AddToolCallUpdate(fixture.AgentID, uuid.New(), "ready", nil)
			unit, err := fixture.Store.Execution().IntegrationBeginUnit(ctx)
			require.NoError(t, err)
			defer func() { _ = unit.Rollback(ctx) }()
			*unit.Notifications() = *pending
			require.NoError(t, unit.Commit(ctx, "deleted owner"))
			_, err = fixture.Store.pool.Exec(ctx, owner.query, owner.id)
			require.NoError(t, err)
			delivery, err := fixture.Store.Execution().ClaimEventWebhookDelivery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, testOrgID, delivery.OrgID)
			endpoint, err = fixture.Store.Execution().GetEventWebhookEndpoint(ctx,
				delivery.OrgID, delivery.WebhookID, delivery.AgentID)
			require.NoError(t, err)
			require.Empty(t, endpoint.URL)
			require.NoError(t, fixture.Store.Execution().CompleteEventWebhookDelivery(ctx, delivery.ID, delivery.ClaimToken))
		})
	}
}
