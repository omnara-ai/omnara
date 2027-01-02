//go:build integration

package executionstore_test

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/google/uuid"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestEventWebhookScopeFanoutAndLifecycle(t *testing.T) {
	t.Parallel()
	f := newIntegrationActivationFixture(t)
	store := f.store.Execution()
	settings := webhookconfig.Settings{URL: "https://example.com/events", EventTypes: []string{"tool_call_update"}}
	otherProject, err := f.store.Identity().CreateProjectForPrincipal(f.ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID: testOrgID, Creator: userPrincipal(f.user.ID), Name: "Other Webhook Project",
	})
	require.NoError(t, err)
	otherWebhook, err := store.CreateEventWebhook(f.ctx, executionstore.CreateEventWebhookInput{
		ProjectID: otherProject.ID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeProject,
		},
		Settings: settings,
	})
	require.NoError(t, err)
	var webhooks []executionstore.EventWebhookRecord
	for _, scope := range []executionstore.EventWebhookScope{
		{Type: executionstore.EventWebhookScopeProject},
		{Type: executionstore.EventWebhookScopeAgentProfile, ID: f.profile.ID},
	} {
		webhook, err := store.CreateEventWebhook(f.ctx, executionstore.CreateEventWebhookInput{
			ProjectID: testProjectID, Scope: scope,
			Settings: settings})
		require.NoError(t, err)
		webhooks = append(webhooks, webhook)
	}
	launch := executionstore.LaunchAgentInput{ProjectID: testProjectID, ProfileID: f.profile.ID,
		AgentConfigID: f.profile.CurrentConfigID, LaunchedBy: userPrincipal(f.user.ID)}
	first, err := store.LaunchAgent(f.ctx, launch)
	require.NoError(t, err)
	for _, url := range []string{settings.URL, "https://example.com/other"} {
		_, err := store.CreateEventWebhook(f.ctx, executionstore.CreateEventWebhookInput{
			ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
				Type: executionstore.EventWebhookScopeAgent,
				ID:   first.Agent.ID,
			},
			Settings: webhookconfig.Settings{URL: url, EventTypes: settings.EventTypes},
		})
		require.NoError(t, err)
	}
	otherEndpoint, err := store.GetEventWebhookEndpoint(f.ctx, testOrgID, otherWebhook.ID, first.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, otherEndpoint.URL)
	ownPage, err := store.ListEventWebhooks(f.ctx, executionstore.ListEventWebhooksInput{
		ProjectID: testProjectID, Limit: 100, Scope: &executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent, ID: first.Agent.ID,
		},
	})
	own := ownPage.Webhooks
	require.NoError(t, err)
	require.Len(t, own, 2)
	second, err := store.LaunchAgent(f.ctx, launch)
	require.NoError(t, err)
	launch.ProfileID = uuid.Nil
	third, err := store.LaunchAgent(f.ctx, launch)
	require.NoError(t, err)

	for _, test := range []struct {
		agentID    uuid.UUID
		webhookIDs []uuid.UUID
	}{
		{first.Agent.ID, []uuid.UUID{webhooks[0].ID, own[1].ID}},
		{second.Agent.ID, []uuid.UUID{webhooks[0].ID}},
		{third.Agent.ID, []uuid.UUID{webhooks[0].ID}},
	} {
		toolID := uuid.New()
		pending := notifications.NewTxNotifications()
		pending.AddToolCallUpdate(test.agentID, toolID, "ready", nil)
		unit, err := store.IntegrationBeginUnit(f.ctx)
		require.NoError(t, err)
		defer func() { _ = unit.Rollback(f.ctx) }()
		*unit.Notifications() = *pending
		require.NoError(t, unit.Commit(f.ctx, "webhook scope"))
		var ids []uuid.UUID
		require.NoError(t, f.store.pool.QueryRow(f.ctx,
			`SELECT array_agg(webhook_id) FROM event_webhook_deliveries WHERE tool_call_id = $1`, toolID).Scan(&ids))
		require.ElementsMatch(t, test.webhookIDs, ids)
	}

	settings.URL = "https://example.com/updated"
	settings.EventTypes = []string{"model_output"}
	updated, err := store.UpdateEventWebhook(f.ctx, executionstore.UpdateEventWebhookInput{
		ProjectID:  testProjectID,
		WebhookID:  webhooks[1].ID,
		URL:        &settings.URL,
		EventTypes: settings.EventTypes,
	})
	require.NoError(t, err)
	require.Equal(t, webhooks[1].Scope, updated.Scope)
	endpoint, err := store.GetEventWebhookEndpoint(f.ctx, testOrgID, webhooks[1].ID, first.Agent.ID)
	require.NoError(t, err)
	require.Equal(t, testProjectID, endpoint.ProjectID)
	require.Equal(t, settings.URL, endpoint.URL)
	pending := notifications.NewTxNotifications()
	filteredToolID := uuid.New()
	pending.AddToolCallUpdate(first.Agent.ID, filteredToolID, "ready", nil)
	unit, err := store.IntegrationBeginUnit(f.ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(f.ctx) }()
	*unit.Notifications() = *pending
	require.NoError(t, unit.Commit(f.ctx, "updated filters"))
	var count int
	require.NoError(t, f.store.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM event_webhook_deliveries WHERE webhook_id = $1 AND tool_call_id = $2`,
		webhooks[1].ID, filteredToolID).Scan(&count))
	require.Zero(t, count)

	require.NoError(t, store.DeleteAgentProfile(f.ctx, testProjectID, f.profile.ID, true))
	endpoint, err = store.GetEventWebhookEndpoint(f.ctx, testOrgID, webhooks[1].ID, first.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, endpoint.URL)
	agent, err := store.GetAgentInProject(f.ctx, testProjectID, first.Agent.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.AgentStateActive, agent.State)
	require.NoError(t, store.DeleteEventWebhook(f.ctx, testProjectID, own[0].ID))
	endpoint, err = store.GetEventWebhookEndpoint(f.ctx, testOrgID, own[0].ID, first.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, endpoint.URL)
	endpoint, err = store.GetEventWebhookEndpoint(f.ctx, testOrgID, own[1].ID, first.Agent.ID)
	require.NoError(t, err)
	require.NotEmpty(t, endpoint.URL)
}

func TestEventWebhookDeduplication(t *testing.T) {
	t.Parallel()
	f := newIntegrationActivationFixture(t)
	store := f.store.Execution()
	launched, err := store.LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: f.profile.ID,
		AgentConfigID: f.profile.CurrentConfigID, LaunchedBy: userPrincipal(f.user.ID),
	})
	require.NoError(t, err)
	agentID := launched.Agent.ID
	var signingKeys [2]uuid.UUID
	for i := range signingKeys {
		secret, _, err := f.store.Secrets().CreateSecret(f.ctx, secretstore.CreateSecretInput{
			OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerProject, OwnerProjectID: testProjectID,
			Name: fmt.Sprintf("webhook-signing-%d", i), Actor: userPrincipal(f.user.ID),
			Material: secrets.GenericMaterial{Value: base64.StdEncoding.EncodeToString(make([]byte, 32))},
		})
		require.NoError(t, err)
		signingKeys[i] = secret.ID
	}
	create := func(scope executionstore.EventWebhookScope, url string, key uuid.UUID, eventTypes ...string) uuid.UUID {
		t.Helper()
		webhook, err := store.CreateEventWebhook(f.ctx, executionstore.CreateEventWebhookInput{
			ProjectID: testProjectID, Scope: scope,
			Settings: webhookconfig.Settings{URL: url, SigningSecretID: key, EventTypes: eventTypes},
		})
		require.NoError(t, err)
		return webhook.ID
	}
	project := executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject}
	profile := executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeAgentProfile, ID: f.profile.ID}
	agent := executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeAgent, ID: agentID}
	const (
		unsignedURL = "https://example.com/unsigned"
		signedURL   = "https://example.com/signed"
		mixedURL    = "https://example.com/mixed"
	)
	inputOwner := create(project, unsignedURL, uuid.Nil, "agent_input")
	updateOwner := create(profile, unsignedURL, uuid.Nil, "agent_input", "tool_call_update")
	create(agent, unsignedURL, uuid.Nil, "agent_input", "tool_call_update")
	signedOwner := create(project, signedURL, signingKeys[0], "agent_input", "tool_call_update")
	create(profile, signedURL, signingKeys[0], "agent_input", "tool_call_update")
	otherSigned := create(agent, signedURL, signingKeys[1], "agent_input", "tool_call_update")
	mixedUnsigned := create(project, mixedURL, uuid.Nil, "agent_input", "tool_call_update")
	mixedSigned := create(profile, mixedURL, signingKeys[0], "agent_input", "tool_call_update")

	toolID := uuid.New()
	pending := notifications.NewTxNotifications()
	pending.AddAgentEvent(agentID, 1, "agent_input")
	pending.AddAgentEvent(agentID, 2, "agent_input")
	pending.AddAgentEvent(agentID, 9, "model_output")
	pending.AddToolCallUpdate(agentID, toolID, "ready", nil)
	pending.AddToolCallUpdate(agentID, toolID, "completed", nil)
	unit, err := store.IntegrationBeginUnit(f.ctx)
	require.NoError(t, err)
	defer func() { _ = unit.Rollback(f.ctx) }()
	*unit.Notifications() = *pending
	require.NoError(t, unit.Commit(f.ctx, "deduplicated webhooks"))

	require.NoError(t, store.DeleteEventWebhook(f.ctx, testProjectID, inputOwner))
	endpoint, err := store.GetEventWebhookEndpoint(f.ctx, testOrgID, inputOwner, agentID)
	require.NoError(t, err)
	require.Empty(t, endpoint.URL)
	nextUnit, err := store.IntegrationBeginUnit(f.ctx)
	require.NoError(t, err)
	defer func() { _ = nextUnit.Rollback(f.ctx) }()
	nextUnit.Notifications().AddAgentEvent(agentID, 3, "agent_input")
	require.NoError(t, nextUnit.Commit(f.ctx, "remaining webhook"))

	for _, sequence := range []int64{1, 2, 3} {
		var ids []uuid.UUID
		require.NoError(t, f.store.pool.QueryRow(f.ctx,
			`SELECT array_agg(webhook_id) FROM event_webhook_deliveries WHERE agent_id=$1 AND event_sequence=$2`,
			agentID, sequence).Scan(&ids))
		owner := inputOwner
		if sequence == 3 {
			owner = updateOwner
		}
		require.ElementsMatch(t, []uuid.UUID{owner, signedOwner, otherSigned, mixedUnsigned, mixedSigned}, ids)
	}
	for _, state := range []string{"ready", "completed"} {
		var ids []uuid.UUID
		require.NoError(t, f.store.pool.QueryRow(f.ctx,
			`SELECT array_agg(webhook_id) FROM event_webhook_deliveries WHERE tool_call_id=$1 AND tool_state=$2`,
			toolID, state).Scan(&ids))
		require.ElementsMatch(t, []uuid.UUID{updateOwner, signedOwner, otherSigned, mixedUnsigned, mixedSigned}, ids)
	}
	var filtered int
	require.NoError(t, f.store.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1 AND event_sequence=9`, agentID).Scan(&filtered))
	require.Zero(t, filtered)
}

func TestEventWebhookEventTypesConstraint(t *testing.T) {
	t.Parallel()
	fixture := newProcessDaemonFixture(t, t.Context(), "webhook_event_types")
	webhook := createAgentEventWebhook(t, fixture, nil)
	for _, test := range []struct {
		name       string
		eventTypes string
	}{
		{"unknown", "ARRAY['unknown']"},
		{"mixed", "ARRAY['tool_call_update', 'unknown']"},
		{"empty", "ARRAY[]::text[]"},
		{"null_element", "ARRAY['tool_call_update', NULL]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := fixture.Store.pool.Exec(t.Context(),
				"UPDATE event_webhooks SET event_types = "+test.eventTypes+" WHERE id = $1", webhook.ID)
			assertPgConstraint(t, err, "23514", "event_webhooks_event_types_check")
		})
	}
}

func TestEventWebhookScopeValidationAndLimits(t *testing.T) {
	t.Parallel()
	fixture := newProcessDaemonFixture(t, t.Context(), "webhook_scope")
	store := fixture.Store.Execution()
	input := executionstore.CreateEventWebhookInput{
		ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   fixture.AgentID,
		},
		Settings: webhookconfig.Settings{URL: "https://example.com/events",
			EventTypes: []string{"tool_call_update"}},
	}
	first, err := store.CreateEventWebhook(t.Context(), input)
	require.NoError(t, err)
	for i := range executionstore.MaxEventWebhooksPerProject - 2 {
		input.Scope = executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject}
		if i%2 == 0 {
			input.Scope = first.Scope
		}
		input.Settings.URL = fmt.Sprintf("https://example.com/events/%d", i)
		_, err := store.CreateEventWebhook(t.Context(), input)
		require.NoError(t, err)
	}
	gate := integrationdb.BeginTx(t, t.Context(), fixture.Store.pool)
	_, err = gate.Exec(t.Context(), "LOCK TABLE event_webhooks IN SHARE MODE")
	require.NoError(t, err)
	one := input
	one.Scope = first.Scope
	one.Settings.URL = "https://example.com/final/agent"
	firstCreate := integrationdb.RunAsync(func() (executionstore.EventWebhookRecord, error) {
		return store.CreateEventWebhook(t.Context(), one)
	})
	blockingPID := int32(gate.Conn().PgConn().PID())
	integrationdb.WaitForLockWaitBlockedBy(t, t.Context(), fixture.Store.pool,
		"-- name: InsertEventWebhook ", blockingPID)
	two := input
	two.Scope = executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject}
	two.Settings.URL = "https://example.com/final/project"
	secondCreate := integrationdb.RunAsync(func() (executionstore.EventWebhookRecord, error) {
		return store.CreateEventWebhook(t.Context(), two)
	})
	integrationdb.WaitForNamedLockWaitersBlockedByChain(t, t.Context(), fixture.Store.pool,
		"LockResourceCreation", blockingPID, 1)
	require.NoError(t, gate.Commit(t.Context()))
	integrationdb.AwaitSuccess(t, firstCreate, "first webhook create")
	require.ErrorIs(t, integrationdb.Await(t, secondCreate, "competing webhook create").Err, storeerr.ErrConflict)
	var count int
	require.NoError(t, fixture.Store.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM event_webhooks WHERE project_id=$1 AND deleted_at IS NULL", testProjectID).Scan(&count))
	require.Equal(t, executionstore.MaxEventWebhooksPerProject, count)
	projectSelection := executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject}
	updated, err := store.UpdateEventWebhook(t.Context(), executionstore.UpdateEventWebhookInput{
		ProjectID: testProjectID, WebhookID: first.ID, Scope: &projectSelection,
	})
	require.NoError(t, err, "editing does not consume another quota slot")
	require.Equal(t, projectSelection, updated.Scope)
	input.Settings.URL = "https://example.com/over-limit"
	_, err = store.CreateEventWebhook(t.Context(), input)
	require.ErrorIs(t, err, storeerr.ErrConflict)
	require.ErrorContains(t, err, "event webhooks per project")
	require.NoError(t, store.DeleteEventWebhook(t.Context(), testProjectID, first.ID))
	input.Settings.URL = first.Settings.URL
	recreated, err := store.CreateEventWebhook(t.Context(), input)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, recreated.ID)
	_, err = store.GetEventWebhook(t.Context(), uuid.New(), recreated.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	input.ProjectID = uuid.New()
	_, err = store.CreateEventWebhook(t.Context(), input)
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	input.ProjectID = testProjectID
	input.Scope.Type = "org"
	input.Scope.ID = uuid.Nil
	_, err = store.CreateEventWebhook(t.Context(), input)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
	input.Scope = executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject, ID: fixture.AgentID}
	_, err = store.CreateEventWebhook(t.Context(), input)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
}

func TestEventWebhookUniqueURLsPerScope(t *testing.T) {
	t.Parallel()
	f := newIntegrationActivationFixture(t)
	store := f.store.Execution()
	otherProject, err := f.store.Identity().CreateProjectForPrincipal(f.ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID: testOrgID, Creator: userPrincipal(f.user.ID), Name: "Other Webhook Project",
	})
	require.NoError(t, err)
	otherProfile, err := store.CreateAgentProfile(f.ctx, executionstore.CreateAgentProfileInput{
		ProjectID: testProjectID, Name: "Other Webhook Profile", CurrentConfigID: f.profile.CurrentConfigID,
	})
	require.NoError(t, err)
	launch := executionstore.LaunchAgentInput{ProjectID: testProjectID, ProfileID: f.profile.ID,
		AgentConfigID: f.profile.CurrentConfigID, LaunchedBy: userPrincipal(f.user.ID)}
	firstAgent, err := store.LaunchAgent(f.ctx, launch)
	require.NoError(t, err)
	secondAgent, err := store.LaunchAgent(f.ctx, launch)
	require.NoError(t, err)
	for _, input := range []executionstore.CreateEventWebhookInput{
		{ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeProject,
		}},
		{ProjectID: otherProject.ID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeProject,
		}},
		{ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgentProfile,
			ID:   f.profile.ID,
		}},
		{ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgentProfile,
			ID:   otherProfile.ID,
		}},
		{ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   firstAgent.Agent.ID,
		}},
		{ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   secondAgent.Agent.ID,
		}},
	} {
		input.Settings = webhookconfig.Settings{URL: "https://example.com/events", EventTypes: []string{"tool_call_update"}}
		first, err := store.CreateEventWebhook(f.ctx, input)
		require.NoError(t, err)
		_, err = store.CreateEventWebhook(f.ctx, input)
		require.ErrorIs(t, err, storeerr.ErrConflict)
		input.Settings.EventTypes = []string{"model_output"}
		_, err = store.CreateEventWebhook(f.ctx, input)
		require.ErrorIs(t, err, storeerr.ErrConflict)
		_, err = store.UpdateEventWebhook(f.ctx, executionstore.UpdateEventWebhookInput{
			ProjectID:  input.ProjectID,
			WebhookID:  first.ID,
			EventTypes: input.Settings.EventTypes,
		})
		require.NoError(t, err)
		input.Settings.URL = "https://example.com/other"
		second, err := store.CreateEventWebhook(f.ctx, input)
		require.NoError(t, err)
		_, err = store.UpdateEventWebhook(f.ctx, executionstore.UpdateEventWebhookInput{
			ProjectID: input.ProjectID,
			WebhookID: first.ID,
			URL:       &second.Settings.URL,
		})
		require.ErrorIs(t, err, storeerr.ErrConflict)
		unchanged, err := store.GetEventWebhook(f.ctx, input.ProjectID, first.ID)
		require.NoError(t, err)
		require.Equal(t, first.Settings.URL, unchanged.Settings.URL)
		require.NoError(t, store.DeleteEventWebhook(f.ctx, input.ProjectID, second.ID))
		_, err = store.UpdateEventWebhook(f.ctx, executionstore.UpdateEventWebhookInput{
			ProjectID: input.ProjectID,
			WebhookID: first.ID,
			URL:       &second.Settings.URL,
		})
		require.NoError(t, err)
		input.Settings.URL = first.Settings.URL
		_, err = store.CreateEventWebhook(f.ctx, input)
		require.NoError(t, err)
	}
}

func TestEventWebhookConcurrentURLConflict(t *testing.T) {
	t.Parallel()
	f := newProcessDaemonFixture(t, t.Context(), "webhook_concurrent")
	store := f.Store.Execution()
	input := executionstore.CreateEventWebhookInput{
		ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   f.AgentID,
		},
		Settings: webhookconfig.Settings{URL: "https://example.com/original", EventTypes: []string{"tool_call_update"}},
	}
	existing, err := store.CreateEventWebhook(t.Context(), input)
	require.NoError(t, err)
	input.Scope = executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject}
	results := make(chan error, 2)
	start := make(chan struct{})
	go func() {
		<-start
		_, err := store.CreateEventWebhook(t.Context(), input)
		results <- err
	}()
	go func() {
		<-start
		_, err := store.UpdateEventWebhook(t.Context(), executionstore.UpdateEventWebhookInput{
			ProjectID: testProjectID,
			WebhookID: existing.ID,
			Scope:     &input.Scope,
		})
		results <- err
	}()
	close(start)
	first, second := <-results, <-results
	if first == nil {
		require.ErrorIs(t, second, storeerr.ErrConflict)
	} else {
		require.ErrorIs(t, first, storeerr.ErrConflict)
		require.NoError(t, second)
	}
}

func TestEventWebhookConcurrentPartialUpdates(t *testing.T) {
	t.Parallel()
	f := newProcessDaemonFixture(t, t.Context(), "webhook_patch")
	store := f.Store.Execution()
	webhook, err := store.CreateEventWebhook(t.Context(), executionstore.CreateEventWebhookInput{
		ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{
			Type: executionstore.EventWebhookScopeAgent,
			ID:   f.AgentID,
		},
		Settings: webhookconfig.Settings{URL: "https://example.com/events", EventTypes: []string{"tool_call_update"}},
	})
	require.NoError(t, err)
	url := "https://example.com/updated"
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, input := range []executionstore.UpdateEventWebhookInput{
		{ProjectID: testProjectID, WebhookID: webhook.ID, URL: &url},
		{ProjectID: testProjectID, WebhookID: webhook.ID, EventTypes: []string{"model_output"}},
	} {
		go func() {
			<-start
			_, err := store.UpdateEventWebhook(t.Context(), input)
			results <- err
		}()
	}
	close(start)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	updated, err := store.GetEventWebhook(t.Context(), testProjectID, webhook.ID)
	require.NoError(t, err)
	require.Equal(t, url, updated.Settings.URL)
	require.Equal(t, []string{"model_output"}, updated.Settings.EventTypes)
	require.Equal(t, webhook.Scope, updated.Scope)
}

func TestEventWebhookDatabaseRejectsMultipleScopes(t *testing.T) {
	t.Parallel()
	f := newIntegrationActivationFixture(t)
	agent, err := f.store.Execution().LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: f.profile.ID, AgentConfigID: f.profile.CurrentConfigID,
		LaunchedBy: userPrincipal(f.user.ID),
	})
	require.NoError(t, err)
	_, err = f.store.pool.Exec(f.ctx,
		`INSERT INTO event_webhooks (org_id, project_id, agent_profile_id, agent_id, url, event_types)
		VALUES ($1, $2, $3, $4, 'https://example.com/events', ARRAY['tool_call_update'])`,
		testOrgID, testProjectID, f.profile.ID, agent.Agent.ID)
	require.ErrorContains(t, err, "event_webhooks_scope_check")
}

func TestEventWebhookMatchingPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	tx := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := tx.Exec(ctx, `
WITH other AS (
    INSERT INTO projects(org_id, name, created_at, updated_at)
    SELECT $1, 'Other ' || i, now(), now() FROM generate_series(1, 1000) i
    RETURNING id, org_id
)
INSERT INTO event_webhooks(org_id, project_id, url, event_types)
SELECT org_id, id, 'https://example.com/' || n, ARRAY['agent_input','model_output']
FROM other CROSS JOIN generate_series(1, 5) n`, testOrgID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "ANALYZE agents, projects, orgs, event_webhooks")
	require.NoError(t, err)
	query := integrationdb.GeneratedQuery(
		t, "../internal/agentexecution/internal/executiondb/batch.go", "EnqueueMatchingEventWebhooks",
	)
	payload := fmt.Sprintf(`[{"agent_id":"%s","event_type":"agent_input","event_sequence":1}]`, f.AgentID)
	for mode, raw := range integrationdb.PreparedPlans(t, tx, query, payload) {
		var indexed bool
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "event_webhooks" {
				require.Zero(t, node.Rows)
			}
			if node.Index == "event_webhooks_project_created_idx" || node.Index == "event_webhooks_active_scope_url_idx" {
				indexed = node.Loops == 1
			}
		})
		require.True(t, indexed, "%s: %s", mode, raw)
		require.LessOrEqual(t, integrationdb.PlanBuffers(t, raw), 32, "%s: %s", mode, raw)
	}

	_, err = tx.Exec(ctx, `
INSERT INTO event_webhooks(org_id, project_id, url, event_types)
SELECT $1, $2, 'https://example.com/' || n, ARRAY['tool_result','model_output','tool_call_update']
FROM generate_series(1, 100) n`, testOrgID, testProjectID)
	require.NoError(t, err)
	for mode, raw := range integrationdb.PreparedPlans(t, tx, query, payload) {
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Type == "Sort" || node.Type == "Incremental Sort" {
				require.LessOrEqual(t, node.Rows*node.Loops, 1.0, "%s: %s", mode, raw)
			}
		})
	}

	_, err = tx.Exec(ctx, `
INSERT INTO agents
SELECT (jsonb_populate_record(agent, jsonb_build_object(
    'id', copy.id, 'root_agent_id', copy.id, 'idempotency_key', NULL
))).*
FROM agents agent
CROSS JOIN LATERAL (SELECT uuidv7() AS id FROM generate_series(1, 1000) WHERE agent.id IS NOT NULL) copy
WHERE agent.id = $1`, f.AgentID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "ANALYZE agents")
	require.NoError(t, err)
	for mode, raw := range integrationdb.PreparedPlans(t, tx, query, payload) {
		var scanned bool
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "agents" {
				scanned = true
				require.NotEqual(t, "Seq Scan", node.Type, "%s: %s", mode, raw)
				require.LessOrEqual(t, (node.Rows+node.Removed)*node.Loops, 1.0, "%s: %s", mode, raw)
			}
		})
		require.True(t, scanned, "%s: %s", mode, raw)
	}
}
