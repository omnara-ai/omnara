//go:build integration

package executionstore_test

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestIntegrationIdentityRotationAndOAuthReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "install-admin@example.com")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "install")
	input := slackIntegrationSetupInput(admin.ID, credentialID, "A_PROFILE", "T_SHARED")
	input.OAuthFlowID = integrationOAuthFlowID(1)
	input = prepareIntegrationSetup(t, ctx, store, input)
	pending, err := store.Integrations().GetIntegration(ctx, input.ProjectID, input.IntegrationID)
	if err != nil || pending.State != integrationstore.IntegrationStateDisconnected ||
		pending.CredentialSecretID != uuid.Nil {
		t.Fatalf("metadata-only integration = %+v, err=%v", pending, err)
	}
	integration, err := store.Integrations().ConfigureIntegration(ctx, input)
	require.NoError(t, err, "configure integration")
	if integration.ID != pending.ID || integration.State != integrationstore.IntegrationStateActive ||
		integration.CredentialSecretID != credentialID || integration.LastOAuthFlowID != input.OAuthFlowID ||
		integration.SetupRevision != pending.SetupRevision+1 {
		t.Fatalf("unexpected configured integration: %+v", integration)
	}
	consumed, err := store.Integrations().IntegrationOAuthFlowConsumed(ctx, input.OAuthFlowID)
	require.NoError(t, err, "OAuth flow consumed")
	require.True(t, consumed, "OAuth flow consumed")
	assertJSONRawEqual(t, integration.ProviderConfig, `{}`)
	assertJSONRawEqual(t, integration.ProviderIdentity, `{"bot_user_id":"B_A_PROFILE"}`)
	fixedInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_FIXED", "T_SHARED")
	fixed := mustCreateIntegration(t, ctx, store, fixedInput)
	require.Equal(t, credentialID, fixed.CredentialSecretID, "unexpected independent integration: %+v", fixed)
	require.NotEqual(t, integration.ID, fixed.ID, "unexpected independent integration: %+v", fixed)
	for _, tc := range []struct {
		name   string
		mutate func(*integrationstore.ConfigureIntegrationInput)
	}{
		{"missing tenant", func(v *integrationstore.ConfigureIntegrationInput) { v.ProviderTenantID = "" }},
		{"missing credential", func(v *integrationstore.ConfigureIntegrationInput) { v.CredentialSecretID = uuid.Nil }},
		{"non-object identity", func(v *integrationstore.ConfigureIntegrationInput) { v.ProviderIdentity = json.RawMessage(`[]`) }},
		{"missing OAuth flow", func(v *integrationstore.ConfigureIntegrationInput) { v.OAuthFlowID = uuid.Nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			invalid := prepareIntegrationSetup(t, ctx, store, fixedInput)
			tc.mutate(&invalid)
			_, err := store.Integrations().ConfigureIntegration(ctx, invalid)
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid setup error")
		})
	}
	rotated := input
	rotated.ExpectedSetupRevision = integration.SetupRevision
	rotated.CredentialSecretID = createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "rotated")
	credential, err := store.Secrets().GetSecret(ctx, testOrgID, rotated.CredentialSecretID)
	require.NoError(t, err)
	rotated.CredentialVersionID = credential.CurrentVersionID
	rotated.ProviderAgentDisplayName = "Omnara Prime"
	rotated.ProviderMetadata = json.RawMessage(`{"team_name":"Renamed"}`)
	rotated.OAuthFlowID = integrationOAuthFlowID(2)
	updated, err := store.Integrations().ConfigureIntegration(ctx, rotated)
	require.NoError(t, err, "rotate integration credentials")
	if updated.ID != integration.ID || updated.CredentialSecretID != rotated.CredentialSecretID ||
		updated.State != integrationstore.IntegrationStateActive ||
		updated.ProviderAccountRef != integration.ProviderAccountRef ||
		updated.ProviderAgentDisplayName != rotated.ProviderAgentDisplayName ||
		updated.LastOAuthFlowID != rotated.OAuthFlowID ||
		updated.SetupRevision != integration.SetupRevision+1 {
		t.Fatalf("unexpected rotated integration: %+v", updated)
	}
	assertJSONRawEqual(t, updated.ProviderMetadata, `{"team_name":"Renamed"}`)
	orgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "integration-org-secret",
		Material: secrets.GenericMaterial{Value: "value"}, Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org secret")
	badCredential := fixedInput
	badCredential.CredentialSecretID = orgSecret.ID
	badCredential = prepareIntegrationSetup(t, ctx, store, badCredential)
	_, err = store.Integrations().ConfigureIntegration(ctx, badCredential)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "ungranted org credential error")
	wrongKind, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerProject, OwnerProjectID: testProjectID,
		Name: "integration-wrong-kind", Material: secrets.GenericMaterial{Value: "value"}, Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create wrong-kind secret")
	badCredential = fixedInput
	badCredential.CredentialSecretID = wrongKind.ID
	badCredential = prepareIntegrationSetup(t, ctx, store, badCredential)
	_, err = store.Integrations().
		ConfigureIntegration(ctx, badCredential)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "wrong-kind credential error")
}

func TestIntegrationAuthorizationAndIndependentIdentityAcrossProjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "install-scope-admin@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "install-scope-profile")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "install-scope")

	outsider, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "install-scope-outsider@example.com",
		DisplayName: "Integration Outsider",
	})
	require.NoError(t, err, "create integration outsider")
	unauthorized := slackIntegrationSetupInput(outsider.ID, credentialID, "A_UNAUTHORIZED", "T_SCOPE")
	unauthorized = prepareIntegrationSetup(t, ctx, store, unauthorized)
	_, err = store.Integrations().ConfigureIntegration(ctx, unauthorized)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "unauthorized installer error")

	identity := slackIntegrationSetupInput(admin.ID, credentialID, "A_GLOBAL_IDENTITY", "T_SCOPE")
	mustCreateIntegration(t, ctx, store, identity)
	require.NoError(t, store.Execution().DeleteAgentProfile(ctx, testProjectID, profile.ID, true),
		"integration setup should not own a profile")
}

func TestIntegrationTargetRechecksAgentAfterArchiveWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin, agent, credentialID := createFixedIntegrationFixture(t, ctx, store, "target-agent-archive")
	installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_TARGET_AGENT_ARCHIVE",
		"T_TARGET_AGENT_ARCHIVE")

	install := mustCreateIntegration(t, ctx, store, installInput)
	address := integrationstore.ConversationAddress{Kind: "thread", Ref: "C_ARCHIVE:target"}

	blockingTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(blockingTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agent.ID})
	require.NoError(t, err, "lock integration target agent")
	archiveActor := mustOmnaraActorParams(t, admin.ID)
	archiveDone := integrationdb.RunAsyncError(func() error {
		_, _, archiveErr := store.Execution().IntegrationArchiveAgentOnce(context.Background(), testProjectID, agent.ID,
			archiveActor)
		return archiveErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentExclusiveInProject", 1)
	targetDone := integrationdb.RunAsyncError(func() error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := lifecyclelock.EnterActiveProject(ctx, tx, testOrgID, testProjectID); err != nil {
			return err
		}
		if err := integrationstore.LockIntegrationsTx(ctx, tx, testProjectID, nil, install.ID); err != nil {
			return err
		}
		if err := integrationstore.LockConversationTx(ctx, tx, testProjectID, install.ID, address); err != nil {
			return err
		}
		if err := lifecyclelock.Agents(ctx, tx, []lifecyclelock.AgentRef{{
			ProjectID: testProjectID, AgentID: agent.ID,
		}}); err != nil {
			return err
		}
		_, err = store.Integrations().EnsureConversationTargetTx(ctx, tx, integrationstore.EnsureConversationTargetInput{
			ProjectID: testProjectID, AgentID: agent.ID, IntegrationID: install.ID, Address: address,
		})
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentExclusiveInProject", 2)
	require.NoError(t, blockingTx.Commit(ctx), "release integration target agent blocker")
	require.NoError(t, integrationdb.Await(t, archiveDone, "agent archival"), "archive integration target agent")
	require.ErrorIs(t, integrationdb.Await(t, targetDone,
		"integration target creation"), storeerr.ErrStateTransitionConflict, "target after agent archive error")
	var targetCount int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*) FROM integration_targets
		 WHERE project_id = $1 AND integration_id = $2 AND scope_ref = $3`,
		testProjectID,
		install.ID,
		address.Ref,
	).Scan(&targetCount), "count integration targets after agent archive")
	require.Equal(t, 0, targetCount, "integration targets after agent archive")
}

func TestIntegrationDeletionWaitsForTargetCreation(t *testing.T) {
	t.Parallel()
	const label = "target-wins"
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin, agent, credentialID := createFixedIntegrationFixture(t, ctx, store, "install-delete-"+label)
	installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_TARGET_INSTALL_DELETE_"+label,
		"T_TARGET_INSTALL_DELETE_"+label)

	install := mustCreateIntegration(t, ctx, store, installInput)
	lease := prepareIntegrationOrigin(t, ctx, store, agent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "thread", Ref: "C_DELETE:" + label})

	blockingTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(blockingTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agent.ID})
	require.NoError(t, err, "lock project integration")
	targetDone := integrationdb.RunAsync(func() (executionstore.InboxInputResult, error) {
		return store.Execution().AdmitInboxInputRecipient(ctx, lease, "recipient", nil)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
	deleteDone := integrationdb.RunAsyncError(func() error {
		return store.Integrations().DeleteIntegrationOnceForIntegration(ctx, testProjectID, install.ID)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleExclusive", 1)
	require.NoError(t, blockingTx.Commit(ctx), "release project integration blocker")
	targetOutcome := integrationdb.Await(t, targetDone, "integration target creation")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project integration deletion"), "delete project integration")
	if targetOutcome.Err != nil || !targetOutcome.Value.Created || !targetOutcome.Value.IntegrationTarget.Created {
		t.Fatalf("target creation before deletion = %+v err=%v", targetOutcome.Value, targetOutcome.Err)
	}
	require.Equal(t, targetOutcome.Value.IntegrationTarget.ID, targetOutcome.Value.AgentInput.IntegrationTargetID,
		"admitted input and target were not committed together")
	var activeTargets int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*) FROM integration_targets
		 WHERE project_id = $1 AND integration_id = $2 AND deleted_at IS NULL`,
		testProjectID,
		install.ID,
	).Scan(&activeTargets), "count active targets after install deletion")
	require.Equal(t, 0, activeTargets, "active targets after install deletion")
}

func TestIntegrationDeletionFreezesTargetAgents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "install-growth@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "install-growth")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "install-growth")
	install := mustCreateIntegration(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID, "A_GROWTH",
		"T_GROWTH"))
	firstAgent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "first-target-agent")
	firstOrigin, err := admitIntegrationOrigin(t, ctx, store, firstAgent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "thread", Ref: "C_FIRST"})
	first := firstOrigin.IntegrationTarget
	require.NoError(t, err, "create first target")
	mustCreateIntegrationInput(t, ctx, store, install, first, "U_GROWTH", "Ev-first", "select first target")
	secondAgent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "install-growth-second")

	lateLease := prepareIntegrationOrigin(t, ctx, store, secondAgent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "thread", Ref: "C_SECOND"})
	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err = dbsqlc.New(controlTx).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: first.AgentID,
	})
	require.NoError(t, err, "block existing target agent")
	deleteDone := integrationdb.RunAsyncError(func() error {
		return store.Integrations().DeleteIntegrationOnceForIntegration(ctx, testProjectID, install.ID)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
	targetDone := integrationdb.RunAsync(func() (executionstore.InboxInputResult, error) {
		return store.Execution().AdmitInboxInputRecipient(ctx, lateLease, "recipient", nil)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleShared", 1)

	otherInstall := mustCreateIntegration(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID, "A_OTHER",
		"T_GROWTH"))
	otherCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	otherTargetOrigin, err := admitIntegrationOrigin(t, otherCtx, store, secondAgent.ID, otherInstall.ID,
		integrationstore.ConversationAddress{Kind: "thread", Ref: "C_OTHER"})
	otherTarget := otherTargetOrigin.IntegrationTarget
	require.NoError(t, err, "create unrelated install target during deletion")
	mustCreateIntegrationInput(t, otherCtx, store, otherInstall, otherTarget, "U_GROWTH", "Ev-other", "other install")
	require.NoError(t, controlTx.Commit(ctx), "release existing target agent")
	require.NoError(t, integrationdb.Await(t, deleteDone, "install deletion"), "delete install in one transaction attempt")
	outcome := integrationdb.Await(t, targetDone, "late target creation")
	require.True(t, storeerr.IsNotFound(outcome.Err), "late target creation error = %v, want not found", outcome.Err)
	var activeTargets, selectedTargets int
	require.NoError(t, pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM integration_targets WHERE integration_id = $1 AND deleted_at IS NULL),
		(SELECT count(*) FROM agents WHERE interaction_target_id = $2)`,
		install.ID, first.ID,
	).Scan(&activeTargets, &selectedTargets), "read deleted install state")
	require.Equal(t, 0, activeTargets, "deleted install retains targets")
	require.Equal(t, 0, selectedTargets, "deleted install retains targets")
	_, err = store.Integrations().GetIntegrationTarget(ctx, testProjectID, otherTarget.ID)
	require.NoError(t, err, "unrelated install target after deletion")
}

func TestIntegrationDeletionSerializesWithScopeDeletion(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"project", "organization"} {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := newSecretIntegrationStore(pool)
			admin, agent, credentialID := createFixedIntegrationFixture(t, ctx, store, "install-scope-delete-"+scope)
			installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_INSTALL_SCOPE_DELETE_"+scope,
				"T_INSTALL_SCOPE_DELETE_"+scope)

			install := mustCreateIntegration(t, ctx, store, installInput)
			targetOrigin, err := admitIntegrationOrigin(t, ctx, store, agent.ID, install.ID,
				integrationstore.ConversationAddress{Kind: "thread", Ref: "C_SCOPE_DELETE:" + scope})
			target := targetOrigin.IntegrationTarget
			require.NoError(t, err, "create unbound integration target")
			var boundTargetID *uuid.UUID
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT interaction_target_id FROM agents WHERE project_id = $1 AND id = $2`, testProjectID,
				agent.ID).Scan(&boundTargetID), "load integration agent binding")
			if boundTargetID != nil {
				t.Fatalf("integration target fixture is bound: %s", *boundTargetID)
			}

			actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(admin.ID))
			require.NoError(t, err, "build scope deletion actor")
			owner := createSecretTestUser(t, ctx, store, "Scope Deletion Owner", "owner")
			controlTx := integrationdb.BeginTx(t, ctx, pool)
			require.NoError(t, dbsqlc.New(controlTx).LockIntegrationLifecycleExclusive(
				ctx,
				dbsqlc.LockIntegrationLifecycleExclusiveParams{IntegrationID: install.ID},
			), "lock project integration for scope contention")

			installDeleteDone := integrationdb.RunAsyncError(func() error {
				return store.Integrations().DeleteIntegrationOnceForIntegration(context.Background(), testProjectID,
					install.ID)
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleExclusive", 1)

			scopeDeleteDone := integrationdb.RunAsyncError(func() error {
				if scope == "project" {
					_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(context.Background(),
						testOrgID, testProjectID, actor)
					return deleteErr
				}
				_, deleteErr := store.Organizations().DeleteOrganizationOnceForIntegration(context.Background(),
					testOrgID, userPrincipal(owner.ID))
				return deleteErr
			})
			gateQuery := "LockProjectLifecycleExclusive"
			if scope == "organization" {
				gateQuery = "LockOrganizationLifecycleExclusive"
			}
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, gateQuery, 1)
			require.NoError(t, controlTx.Commit(ctx), "release project integration control transaction")

			require.NoError(t, integrationdb.Await(t, installDeleteDone, "project integration deletion"),
				"delete project integration before %s deletion", scope)
			require.NoError(t, integrationdb.Await(t, scopeDeleteDone, scope+" deletion"), "delete %s after project integration",
				scope)

			var activeInstallCount, activeTargetCount int
			require.NoError(t, pool.QueryRow(
				ctx,
				`SELECT
				   (SELECT count(*)::integer FROM integrations
				    WHERE project_id = $1 AND id = $2 AND deleted_at IS NULL),
				   (SELECT count(*)::integer FROM integration_targets
				    WHERE project_id = $1 AND id = $3 AND deleted_at IS NULL)`,
				testProjectID,
				install.ID,
				target.ID,
			).Scan(&activeInstallCount, &activeTargetCount), "count active integration state after %s deletion", scope)
			require.Equal(t, 0, activeInstallCount, "active integration state after %s", scope)
			require.Equal(t, 0, activeTargetCount, "active integration state after %s", scope)
		})
	}
}

func TestDisconnectIntegrationRequiresCurrentSetupRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "disconnect-revision@example.com")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "disconnect-revision")
	input := prepareIntegrationSetup(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID,
		"A_DISCONNECT_REVISION", "T_DISCONNECT_REVISION"))
	integration, err := store.Integrations().ConfigureIntegration(ctx, input)
	require.NoError(t, err, "configure integration")
	staleRevision := integration.SetupRevision

	input.ExpectedSetupRevision = integration.SetupRevision
	input.OAuthFlowID = uuid.Must(uuid.NewV7())
	integration, err = store.Integrations().ConfigureIntegration(ctx, input)
	require.NoError(t, err, "reauthorize integration")
	applied, err := store.Integrations().DisconnectIntegration(ctx, integrationstore.DisconnectIntegrationInput{
		ProjectID: integration.ProjectID, IntegrationID: integration.ID, ExpectedSetupRevision: &staleRevision,
	})
	require.NoError(t, err, "stale disconnect applied")
	require.False(t, applied, "stale disconnect applied")
	current, err := store.Integrations().GetIntegration(ctx, integration.ProjectID, integration.ID)
	if err != nil || current.State != integrationstore.IntegrationStateActive ||
		current.SetupRevision != integration.SetupRevision {
		t.Fatalf("stale revocation changed reauthorized integration: %+v, err=%v", current, err)
	}
	applied, err = store.Integrations().DisconnectIntegration(ctx, integrationstore.DisconnectIntegrationInput{
		ProjectID: integration.ProjectID, IntegrationID: integration.ID, ExpectedSetupRevision: &integration.SetupRevision,
	})
	require.NoError(t, err, "current disconnect applied")
	require.True(t, applied, "current disconnect applied")
	current, err = store.Integrations().GetIntegration(ctx, integration.ProjectID, integration.ID)
	if err != nil || current.State != integrationstore.IntegrationStateDisconnected ||
		current.SetupRevision != integration.SetupRevision+1 {
		t.Fatalf("disconnect did not advance setup revision: %+v, err=%v", current, err)
	}
}

func TestIntegrationSetupRechecksRevisionAfterLifecycleLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "integration-update-lock@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "integration-update-lock")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "integration-update-lock")
	input := prepareIntegrationSetup(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID,
		"A_UPDATE_LOCK", "T_UPDATE_LOCK"))
	integration, err := store.Integrations().ConfigureIntegration(ctx, input)
	require.NoError(t, err, "configure integration")
	input.ExpectedSetupRevision = integration.SetupRevision
	input.OAuthFlowID = uuid.Must(uuid.NewV7())
	input.ProviderMetadata = json.RawMessage(`{"version":"updated"}`)

	blockingTx := integrationdb.BeginTx(t, ctx, pool)
	q := dbsqlc.New(blockingTx)
	require.NoError(t, q.LockIntegrationLifecycleExclusive(
		ctx,
		dbsqlc.LockIntegrationLifecycleExclusiveParams{IntegrationID: integration.ID},
	), "lock integration lifecycle")
	done := integrationdb.RunAsync(func() (integrationstore.IntegrationRecord, error) {
		return store.Integrations().ConfigureIntegration(ctx, input)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleExclusive", 1)

	settings := json.RawMessage(fmt.Sprintf(`{"launcher":{"profiles":[%q]}}`, profile.ID.String()))
	edited, err := q.UpdateIntegrationSettings(ctx, dbsqlc.UpdateIntegrationSettingsParams{
		ProjectID: integration.ProjectID, ID: integration.ID, Settings: settings,
	})
	require.NoError(t, err, "edit integration settings")
	if !edited.UpdatedAt.After(integration.UpdatedAt) || edited.SetupRevision != integration.SetupRevision {
		t.Fatalf("settings edit changed setup or failed to advance updated_at: %+v", edited)
	}
	var releaseFloor time.Time
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor))
	require.NoError(t, blockingTx.Commit(ctx), "release integration lifecycle")

	result := integrationdb.Await(t, done, "integration setup")
	require.NoError(t, result.Err, "configure after settings edit")
	if result.Value.SetupRevision != integration.SetupRevision+1 || result.Value.LastOAuthFlowID != input.OAuthFlowID ||
		result.Value.State != integrationstore.IntegrationStateActive || result.Value.UpdatedAt.Before(
		releaseFloor,
	) {
		t.Fatalf("unexpected setup after lifecycle wait: %+v", result.Value)
	}
	gotSettings, err := json.Marshal(result.Value.Settings)
	require.NoError(t, err)
	assertJSONRawEqual(t, gotSettings, string(settings))
}

func TestIntegrationTargetScopeRefReusableAfterTargetDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "target-reuse-admin@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "target-reuse-profile")
	fixedAgent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "target-reuse-agent")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "target-reuse")
	input := slackIntegrationSetupInput(admin.ID, credentialID, "A_TARGET_REUSE", "T_TARGET_REUSE")

	install := mustCreateIntegration(t, ctx, store, input)

	firstOrigin, err := admitIntegrationOrigin(t, ctx, store, fixedAgent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "channel", Ref: "C900:reuse"})
	first := firstOrigin.IntegrationTarget
	require.NoError(t, err, "create target")
	_, err = pool.Exec(
		ctx,
		`UPDATE integration_targets
		 SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
		 WHERE project_id = $1 AND id = $2`,
		testProjectID,
		first.ID,
	)
	require.NoError(t, err, "soft-delete target")

	recreatedOrigin, err := admitIntegrationOrigin(t, ctx, store, fixedAgent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "channel", Ref: "C900:reuse"})
	recreated := recreatedOrigin.IntegrationTarget
	require.NoError(t, err, "recreate target after deletion")
	require.True(t, recreated.Created, "expected a fresh target for the freed provider ref, got %+v", recreated)
	require.NotEqual(t, first.ID, recreated.ID, "expected a fresh target for the freed provider ref, got %+v", recreated)
}

func TestIntegrationActorIdentityAcrossIntegrationsAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "identity-admin@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "identity-profile")
	agent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "identity-agent")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "identity")
	_, err := executionstore.IntegrationUpsertActorIdentityTx(ctx, store.q, executionstore.UpsertActorIdentityInput{
		ProjectID:      testProjectID,
		Provider:       executionstore.ActorProviderIntegration,
		ProviderUserID: "U_MISSING_TENANT",
	})
	require.Error(t, err, "integration actor without a platform namespace succeeded")

	testCases := []struct {
		providerAccountRef string
		providerTenantID   string
		targetRef          string
	}{
		{providerAccountRef: "A_IDENTITY_ONE", providerTenantID: "T_SHARED", targetRef: "D_IDENTITY_ONE"},
		{providerAccountRef: "A_IDENTITY_TWO", providerTenantID: "T_SHARED", targetRef: "D_IDENTITY_TWO"},
		{providerAccountRef: "A_IDENTITY_OTHER", providerTenantID: "T_OTHER", targetRef: "D_IDENTITY_OTHER"},
	}
	producerIDs := make([]uuid.UUID, 0, len(testCases))
	integrationIDs := make([]uuid.UUID, 0, len(testCases))
	for index, testCase := range testCases {
		install := mustCreateIntegration(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID,
			testCase.providerAccountRef, testCase.providerTenantID))
		targetOrigin, err := admitIntegrationOrigin(t, ctx, store, agent.ID, install.ID,
			integrationstore.ConversationAddress{Kind: "dm", Ref: testCase.targetRef})
		target := targetOrigin.IntegrationTarget
		require.NoError(t, err, "create identity target %d", index)
		input := mustCreateIntegrationInput(t, ctx, store, install, target, "U_SHARED",
			fmt.Sprintf("Ev-identity-%d", index), "hello")
		producerIDs = append(producerIDs, input.ActorID)
		integrationIDs = append(integrationIDs, install.ID)
		actor, err := store.Execution().GetActor(ctx, testProjectID, input.ActorID)
		require.NoError(t, err)
		require.Equal(t, executionstore.ActorProviderIntegration, actor.Provider)
		require.Equal(t, "slack:"+testCase.providerTenantID, actor.ProviderTenantID)
		require.Equal(t, "U_SHARED", actor.ProviderUserID)
		require.JSONEq(t, `{"source_label":"Slack"}`, string(actor.Metadata))
	}
	require.Equal(t, producerIDs[0], producerIDs[1], "the same workspace/user shares attribution across configured bots")
	require.NotEqual(t, producerIDs[2], producerIDs[0], "same textual Slack user id collided across workspaces")

	const concurrentTenant = "slack:T_SHARED"
	const concurrentCalls = 8
	ids := make(chan uuid.UUID, concurrentCalls)
	errs := make(chan error, concurrentCalls)
	var wg sync.WaitGroup
	for range concurrentCalls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			actor, err := executionstore.IntegrationUpsertActorIdentityTx(
				ctx,
				store.q,
				executionstore.UpsertActorIdentityInput{
					ProjectID:        testProjectID,
					Provider:         executionstore.ActorProviderIntegration,
					ProviderTenantID: concurrentTenant,
					ProviderUserID:   "U_CONCURRENT",
					DisplayName:      "Concurrent User",
				},
			)
			if err != nil {
				errs <- err
				return
			}
			ids <- actor.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent actor upsert: %v", err)
	}
	var concurrentID uuid.UUID
	for id := range ids {
		if concurrentID == uuid.Nil {
			concurrentID = id
		}
		require.Equal(t, concurrentID, id, "concurrent actor ids diverged")
	}
	var concurrentRows int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*) FROM actors WHERE project_id = $1 AND provider = 'integration' AND provider_tenant_id = $2 AND provider_user_id = 'U_CONCURRENT'`,
		testProjectID, concurrentTenant,
	).Scan(&concurrentRows); err != nil {
		t.Fatalf("count concurrent actors: %v", err)
	}
	require.Equal(t, 1, concurrentRows, "concurrent actor rows")

	settled, err := executionstore.IntegrationUpsertActorIdentityTx(
		ctx,
		store.q,
		executionstore.UpsertActorIdentityInput{
			ProjectID:        testProjectID,
			Provider:         executionstore.ActorProviderIntegration,
			ProviderTenantID: concurrentTenant,
			ProviderUserID:   "U_CONCURRENT",
			DisplayName:      "Concurrent User",
		},
	)
	require.NoError(t, err, "repeat identical actor upsert")
	repeated, err := executionstore.IntegrationUpsertActorIdentityTx(
		ctx,
		store.q,
		executionstore.UpsertActorIdentityInput{
			ProjectID:        testProjectID,
			Provider:         executionstore.ActorProviderIntegration,
			ProviderTenantID: concurrentTenant,
			ProviderUserID:   "U_CONCURRENT",
			DisplayName:      "Concurrent User",
		},
	)
	require.NoError(t, err, "repeat identical actor upsert")
	require.Equal(t, settled.ID, repeated.ID,
		"unchanged actor upsert should not rewrite the row, got updated_at %v want %v", repeated.UpdatedAt, settled.UpdatedAt)
	require.True(t, repeated.UpdatedAt.Equal(settled.UpdatedAt),
		"unchanged actor upsert should not rewrite the row, got updated_at %v want %v", repeated.UpdatedAt, settled.UpdatedAt)

	require.NoError(t, store.Integrations().DeleteIntegration(ctx, testOrgID, testProjectID, integrationIDs[0]))
	actor, err := store.Execution().GetActor(ctx, testProjectID, producerIDs[0])
	require.NoError(t, err)
	require.Equal(t, "U_SHARED", actor.ProviderUserID)
	require.Equal(t, concurrentTenant, actor.ProviderTenantID)
	require.JSONEq(t, `{"source_label":"Slack"}`, string(actor.Metadata))

	recreated := mustCreateIntegration(t, ctx, store, slackIntegrationSetupInput(admin.ID, credentialID,
		testCases[0].providerAccountRef, testCases[0].providerTenantID))
	require.NotEqual(t, integrationIDs[0], recreated.ID)
	origin, err := admitIntegrationOrigin(t, ctx, store, agent.ID, recreated.ID,
		integrationstore.ConversationAddress{Kind: "dm", Ref: "D_IDENTITY_RECREATED"})
	require.NoError(t, err)
	input := mustCreateIntegrationInput(t, ctx, store, recreated, origin.IntegrationTarget,
		"U_SHARED", "Ev-identity-recreated", "hello again")
	require.Equal(t, producerIDs[0], input.ActorID, "integration recreation retains the historical actor")
}

func TestIntegrationInputDedupeTargetProgressionAndDisconnect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "input-admin@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "input-profile")
	agent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "input-fixed-agent")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "input")
	installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_INPUT", "T_INPUT")

	install := mustCreateIntegration(t, ctx, store, installInput)
	recipient := inboxInputPlan(t, agent.ID, install, "Ev-first")
	recipient.Input.Origin.Address = integrationstore.ConversationAddress{Kind: "dm", Ref: "D_FIRST"}
	recipient.Input.Actor.ProviderUserID = "U_SHARED"
	recipient.Input.ContentBlocks = json.RawMessage(`[{"type":"text","text":"first"}]`)
	recipient.Input.Metadata = nil
	recipient.Input.DeliveryMode, recipient.Input.CancelOpenInteractions = executionstore.DeliveryModeQueued, false
	fixture := integrationActivationFixture{ctx: ctx, store: store}
	receipt := freezeInboxInput(t, fixture, recipient, "first", time.Minute)
	first, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err, "admit first input and target")
	firstTarget, firstInput := first.IntegrationTarget, first.AgentInput
	wrongTenant := inboxInputPlan(t, agent.ID, install, "Ev-wrong-tenant")
	wrongTenant.Input.Origin.Address = recipient.Input.Origin.Address
	wrongTenant.Input.Actor.ProviderTenantID = "T_WRONG"
	wrongReceipt := freezeInboxInput(t, fixture, wrongTenant, "wrong-tenant", time.Minute)
	_, err = store.Execution().AdmitInboxInputRecipient(ctx, wrongReceipt.Lease(), "recipient", nil)
	require.Error(t, err, "integration input with the wrong provider tenant succeeded")
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err, "claim integration input")
	if !found || claim.Kind != executionstore.AgentWorkModel || len(claim.Model.AdmittedInputTurn.Inputs) != 1 {
		t.Fatalf("claim integration input found=%v executable=%v inputs=%+v", found,
			claim.Kind == executionstore.AgentWorkModel, claim.Model.AdmittedInputTurn.Inputs)
	}
	admittedInput := claim.Model.AdmittedInputTurn.Inputs[0]
	require.Equal(t, firstInput.ID, admittedInput.ID, "admitted input = %+v", admittedInput)
	require.Equal(t, firstTarget.ID, admittedInput.IntegrationTargetID, "admitted input = %+v", admittedInput)
	recipient.Input.Origin.Address.Ref = "D_SECOND"
	recipient.Input.IdempotencyKey = "Ev-second"
	recipient.Input.ContentBlocks = json.RawMessage(`[{"type":"text","text":"second"}]`)
	secondReceipt := freezeInboxInput(t, fixture, recipient, "second", time.Minute)
	second, err := store.Execution().AdmitInboxInputRecipient(ctx, secondReceipt.Lease(), "recipient", nil)
	require.NoError(t, err, "admit second input and target")
	secondTarget, secondInput := second.IntegrationTarget, second.AgentInput
	if firstTarget.AgentID != agent.ID || secondTarget.AgentID != agent.ID {
		t.Fatalf("fixed-agent targets diverged: first=%+v second=%+v", firstTarget, secondTarget)
	}
	require.NotEqual(t, firstInput.ID, secondInput.ID, "distinct provider events produced one input")
	secondAgent, err := store.Execution().GetAgentInProject(ctx, testProjectID, agent.ID)
	require.NoError(t, err, "load second target agent")
	require.Equal(t, uuid.Nil, secondAgent.InteractionTargetID, "origin without an authorized handler selected target")
	replayed, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err, "replayed input = %+v", replayed)
	require.Equal(t, firstInput.ID, replayed.AgentInput.ID, "replayed input = %+v", replayed)
	afterReplay, err := store.Execution().GetAgentInProject(ctx, testProjectID, agent.ID)
	require.NoError(t, err, "load agent after input replay")
	require.Equal(t, secondAgent.InteractionTargetID, afterReplay.InteractionTargetID,
		"replay changed interaction destination to")

	lateRecipient := inboxInputPlan(t, agent.ID, install, "Ev-disabled-new")
	lateRecipient.Input.Origin.Address = recipient.Input.Origin.Address
	lateReceipt := freezeInboxInput(t, fixture, lateRecipient, "disabled-new", time.Minute)
	_, err = store.Integrations().DisconnectIntegration(ctx, integrationstore.DisconnectIntegrationInput{
		ProjectID:             install.ProjectID,
		IntegrationID:         install.ID,
		ExpectedSetupRevision: &install.SetupRevision,
	})
	require.NoError(t, err, "disable input install")
	disabledReplay, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err, "disabled replay = %+v", disabledReplay)
	require.Equal(t, firstInput.ID, disabledReplay.AgentInput.ID, "disabled replay = %+v", disabledReplay)
	_, err = store.Execution().AdmitInboxInputRecipient(ctx, lateReceipt.Lease(), "recipient", nil)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "new input on disabled install error = %v, want ErrUnauthorized",
		err)
}

func TestIntegrationInputAdmissionSerializesWithIntegrationDisconnectAndDeletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		deleteInstall bool
		inputWins     bool
		wantErr       error
	}{
		{"disable wins", false, false, storeerr.ErrUnauthorized},
		{"deletion wins", true, false, storeerr.ErrNotFound},
		{"input wins", true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := newSecretIntegrationStore(pool)
			admin := createIntegrationProjectAdmin(t, ctx, store, "input-disable-race@example.com")
			profile := createIntegrationTestProfile(t, ctx, store, "input-disable-race-profile")
			agent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "input-disable-race-agent")
			credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "input-disable-race")
			installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_INPUT_DISABLE_RACE",
				"T_INPUT_DISABLE_RACE")

			install := mustCreateIntegration(t, ctx, store, installInput)
			targetOrigin, err := admitIntegrationOrigin(t, ctx, store, agent.ID, install.ID,
				integrationstore.ConversationAddress{Kind: "dm", Ref: "D_INPUT_DISABLE_RACE"})
			target := targetOrigin.IntegrationTarget
			require.NoError(t, err, "create integration target")
			mustCreateIntegrationInput(t, ctx, store, install, target, "U_INPUT_DISABLE_RACE", "Ev-input-disable-seed",
				"seed")

			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err = dbsqlc.New(controlTx).LockAgentInProject(ctx,
				dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agent.ID})
			require.NoError(t, err, "lock integration target agent")

			idempotencyKey := "Ev-input-install-race"
			recipient := inboxInputPlan(t, agent.ID, install, idempotencyKey)
			recipient.Input.Origin.Address = integrationstore.ConversationAddress{
				Kind: target.ScopeKind,
				Ref:  target.ScopeRef,
			}
			recipient.Input.DeliveryMode, recipient.Input.CancelOpenInteractions = executionstore.DeliveryModeQueued, false
			receipt := freezeInboxInput(t, integrationActivationFixture{ctx: ctx, store: store}, recipient,
				"input-race", time.Minute)
			createInput := func() (executionstore.AgentInputRecord, error) {
				result, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
				return result.AgentInput, err
			}
			changeInstall := func() error {
				if tc.deleteInstall {
					return store.Integrations().DeleteIntegrationOnceForIntegration(ctx, testProjectID, install.ID)
				}
				applied, err := store.Integrations().DisconnectIntegration(
					ctx,
					integrationstore.DisconnectIntegrationInput{
						ProjectID:             install.ProjectID,
						IntegrationID:         install.ID,
						ExpectedSetupRevision: &install.SetupRevision,
					},
				)
				if err == nil && !applied {
					return errors.New("project integration disable was not applied")
				}
				return err
			}
			var inputDone <-chan integrationdb.AsyncResult[executionstore.AgentInputRecord]
			var changeDone <-chan error
			if tc.inputWins {
				inputDone = integrationdb.RunAsync(createInput)
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
				changeDone = integrationdb.RunAsyncError(changeInstall)
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleExclusive", 1)
			} else if tc.deleteInstall {
				changeDone = integrationdb.RunAsyncError(changeInstall)
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
				inputDone = integrationdb.RunAsync(createInput)
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockIntegrationLifecycleShared", 1)
			} else {
				require.NoError(t, changeInstall(), "disconnect integration")
				inputDone = integrationdb.RunAsync(createInput)
			}
			require.NoError(t, controlTx.Commit(ctx), "release integration input control transaction")
			outcome := integrationdb.Await(t, inputDone, "integration input admission")
			require.ErrorIs(t, outcome.Err, tc.wantErr, "input admission error = %v, want %v", outcome.Err, tc.wantErr)
			if tc.inputWins && outcome.Value.ID == uuid.Nil {
				t.Fatal("successful input admission returned no input")
			}
			if changeDone != nil {
				require.NoError(t, integrationdb.Await(t, changeDone, "install deletion"), "delete install")
			}

			var inputCount int
			var targetCleared, installDeleted, targetDeleted bool
			require.NoError(t, pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM agent_inputs WHERE agent_id = $1 AND input_idempotency_key = $2),
       agent.interaction_target_id IS NULL, install.deleted_at IS NOT NULL, target.deleted_at IS NOT NULL
FROM agents agent
JOIN integration_targets target ON target.agent_id = agent.id AND target.id = $3
JOIN integrations install ON install.id = target.integration_id
WHERE agent.id = $1`, agent.ID, idempotencyKey, target.ID).Scan(&inputCount, &targetCleared, &installDeleted,
				&targetDeleted), "read input and install effects")
			wantInputs := 0
			if tc.inputWins {
				wantInputs = 1
			}
			require.Equal(t, wantInputs, inputCount, "inputs %t", true)
			require.True(t, targetCleared, "inputs %t", true)
			require.Equal(t, tc.deleteInstall, installDeleted, "inputs %t", true)
			require.Equal(t, tc.deleteInstall, targetDeleted, "inputs %t", true)
		})
	}
}

func TestIntegrationTargetHostedOriginRequiresInbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createIntegrationProjectAdmin(t, ctx, store, "producer-admin@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, "producer-profile")
	agent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, "producer-agent")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, "producer")
	installInput := slackIntegrationSetupInput(admin.ID, credentialID, "A_PRODUCER", "T_PRODUCER")

	install := mustCreateIntegration(t, ctx, store, installInput)
	targetOrigin, err := admitIntegrationOrigin(t, ctx, store, agent.ID, install.ID,
		integrationstore.ConversationAddress{Kind: "dm", Ref: "D_PRODUCER"})
	target := targetOrigin.IntegrationTarget
	require.NoError(t, err, "create producer target")
	for _, actor := range []*executionstore.ActorParams{
		mustIntegrationActorParams(t, install, "U_PRODUCER"),
		{Provider: executionstore.ActorProviderIntegration, ProviderTenantID: "slack:T_OTHER", ProviderUserID: "U_OTHER"},
		{Provider: executionstore.ActorProviderExternal, ProviderUserID: "external-producer"},
		mustOmnaraActorParams(t, admin.ID),
	} {
		_, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:           testProjectID,
			AgentID:             agent.ID,
			Actor:               actor,
			IntegrationTargetID: target.ID,
			ContentBlocks:       json.RawMessage(`[{"type":"text","text":"from integration"}]`),
			IdempotencyKey:      "Ev-producer",
		})
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "public hosted origin: %v", err)
	}
	recipient := inboxInputPlan(t, agent.ID, install, "Ev-verified")
	recipient.Input.Origin.Address = integrationstore.ConversationAddress{Kind: target.ScopeKind, Ref: target.ScopeRef}
	fixture := integrationActivationFixture{ctx: ctx, store: store}
	receipt := freezeInboxInput(t, fixture, recipient, "verified", time.Minute)
	created, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err, "verified provider input: %+v", created)
	require.Equal(t, target.ID, created.AgentInput.IntegrationTargetID, "verified provider input: %+v", created)
	recipient.Input.Actor.ProviderTenantID, recipient.Input.IdempotencyKey = "T_OTHER", "Ev-wrong-tenant"
	wrong := freezeInboxInput(t, fixture, recipient, "wrong-tenant", time.Minute)
	_, err = store.Execution().AdmitInboxInputRecipient(ctx, wrong.Lease(), "recipient", nil)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "wrong-tenant verified input")

}

func prepareIntegrationOrigin(
	t *testing.T, ctx context.Context, store *Store, agentID, integrationID uuid.UUID,
	address integrationstore.ConversationAddress,
) integrationstore.IntegrationInboxLease {
	t.Helper()
	integration, err := store.Integrations().GetIntegration(ctx, testProjectID, integrationID)
	require.NoError(t, err, "load origin integration")
	recipient := inboxInputPlan(t, agentID, integration, uuid.NewString())
	recipient.Input.Origin.Address = address
	recipient.Input.DeliveryMode, recipient.Input.CancelOpenInteractions = executionstore.DeliveryModeQueued, false
	receipt := freezeInboxInput(t, integrationActivationFixture{ctx: ctx, store: store}, recipient, uuid.NewString(),
		time.Minute)
	return receipt.Lease()
}

func admitIntegrationOrigin(
	t *testing.T, ctx context.Context, store *Store, agentID, integrationID uuid.UUID,
	address integrationstore.ConversationAddress,
) (executionstore.InboxInputResult, error) {
	t.Helper()
	lease := prepareIntegrationOrigin(t, ctx, store, agentID, integrationID, address)
	return store.Execution().AdmitInboxInputRecipient(ctx, lease, "recipient", nil)
}

func createIntegrationProjectAdmin(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email string,
) identitystore.UserRecord {
	t.Helper()
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       email,
		DisplayName: "Integration Admin",
	})
	require.NoError(t, err, "create integration admin user")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "admin"})
	require.NoError(t, err, "add integration admin org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    user.ID,
		Role:      "admin",
	})
	require.NoError(t, err, "add integration admin project membership")
	return user
}

func createIntegrationTestProfile(
	t *testing.T,
	ctx context.Context,
	store *Store,
	key string,
) executionstore.AgentProfileRecord {
	t.Helper()
	return mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, key, "Integration Test Agent "+key, `
instruction: Reply to users.
model:
  provider_config: openai-prod
  name: gpt-test
tools:
  run_command: {}
`)
}

func createIntegrationBoundAgent(
	t *testing.T,
	ctx context.Context,
	store *Store,
	profile executionstore.AgentProfileRecord,
	userID uuid.UUID,
	key string,
) executionstore.AgentRecord {
	t.Helper()
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, userID, key)
	return launch.Agent
}

func createFixedIntegrationFixture(
	t *testing.T,
	ctx context.Context,
	store *Store,
	label string,
) (identitystore.UserRecord, executionstore.AgentRecord, uuid.UUID) {
	t.Helper()
	admin := createIntegrationProjectAdmin(t, ctx, store, label+"@example.com")
	profile := createIntegrationTestProfile(t, ctx, store, label+"-profile")
	agent := createIntegrationBoundAgent(t, ctx, store, profile, admin.ID, label+"-agent")
	credentialID := createIntegrationCredential(t, ctx, store, testProjectID, admin.ID, label)
	return admin, agent, credentialID
}

func createIntegrationCredential(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, createdByUserID uuid.UUID,
	label string,
) uuid.UUID {
	t.Helper()
	payload, err := slack.CredentialPayload(slack.AppCredentials{
		BotToken:      "xoxb-" + label,
		ClientID:      "client-id-" + label,
		ClientSecret:  "client-" + label,
		SigningSecret: "signing-" + label,
	})
	require.NoError(t, err, "build integration credential payload")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: projectID,
		Name:           "integration-" + label,
		Material:       secrets.SlackAppCredentialsMaterialFromPayload(payload),
		Actor:          userPrincipal(createdByUserID),
	})
	require.NoError(t, err, "create integration credential")
	return secret.ID
}

func slackIntegrationSetupInput(
	installedByUserID, credentialSecretID uuid.UUID,
	providerAccountRef, providerTenantID string,
) integrationstore.ConfigureIntegrationInput {
	return integrationstore.ConfigureIntegrationInput{
		OrgID:                    testOrgID,
		ProjectID:                testProjectID,
		InstalledByUserID:        installedByUserID,
		Provider:                 integrationdefinition.ProviderSlack,
		ProviderTenantID:         providerTenantID,
		ProviderAccountRef:       providerAccountRef,
		ProviderAgentDisplayName: "Omnara",
		CredentialSecretID:       credentialSecretID,
		ProviderIdentity:         json.RawMessage(fmt.Sprintf(`{"bot_user_id":%q}`, "B_"+providerAccountRef)),
		ProviderMetadata:         json.RawMessage(`{"team_name":"Acme"}`),
	}
}

func integrationOAuthFlowID(sequence int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("018f0000-0000-7000-8000-%012x", sequence))
}

func prepareIntegrationSetup(t *testing.T, ctx context.Context, store *Store,
	input integrationstore.ConfigureIntegrationInput,
) integrationstore.ConfigureIntegrationInput {
	t.Helper()
	nameID := uuid.New()
	integration, err := store.Integrations().CreateIntegration(ctx, integrationstore.SaveIntegrationInput{
		OrgID: input.OrgID, ProjectID: input.ProjectID, IntegrationKind: integrationdefinition.SlackThread,
		Name: "int-" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(nameID[:]),
	})
	require.NoError(t, err, "create project integration metadata")
	input.IntegrationID, input.ExpectedSetupRevision = integration.ID, integration.SetupRevision
	if input.CredentialSecretID != uuid.Nil {
		secret, err := store.Secrets().GetSecret(ctx, input.OrgID, input.CredentialSecretID)
		require.NoError(t, err, "read fixture credential version")
		input.CredentialVersionID = secret.CurrentVersionID
	}
	if input.OAuthFlowID == uuid.Nil {
		input.OAuthFlowID = uuid.Must(uuid.NewV7())
	}
	return input
}

func mustCreateIntegration(
	t *testing.T, ctx context.Context, store *Store, input integrationstore.ConfigureIntegrationInput,
) integrationstore.IntegrationRecord {
	t.Helper()
	input = prepareIntegrationSetup(t, ctx, store, input)
	integration, err := store.Integrations().ConfigureIntegration(ctx, input)
	require.NoError(t, err, "configure project integration")
	return integration
}

func mustCreateIntegrationInput(
	t *testing.T,
	ctx context.Context,
	store *Store,
	install integrationstore.IntegrationRecord,
	target integrationstore.IntegrationTargetRecord,
	providerUserID, idempotencyKey, text string,
) executionstore.AgentInputRecord {
	t.Helper()
	recipient := inboxInputPlan(t, target.AgentID, install, idempotencyKey)
	recipient.Input.Origin.Address = integrationstore.ConversationAddress{Kind: target.ScopeKind, Ref: target.ScopeRef}
	recipient.Input.Actor.ProviderUserID = providerUserID
	recipient.Input.ContentBlocks = json.RawMessage(fmt.Sprintf(`[{"type":"text","text":%q}]`, text))
	recipient.Input.DeliveryMode, recipient.Input.CancelOpenInteractions = executionstore.DeliveryModeQueued, false
	receipt := freezeInboxInput(t, integrationActivationFixture{ctx: ctx, store: store}, recipient, uuid.NewString(),
		time.Minute)
	result, err := store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err, "admit integration input")
	return result.AgentInput

}
