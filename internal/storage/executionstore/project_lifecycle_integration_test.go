//go:build integration

package executionstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestProjectChildAdmissionSerializesWithDeletion(t *testing.T) {
	t.Parallel()
	t.Run("creation wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-child-create-wins")
		actor := scopeDeletionActor(t, fixture)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		require.NoError(t, dbsqlc.New(controlTx).LockResourceCreation(
			ctx,
			dbsqlc.LockResourceCreationParams{ResourceKind: "agent_profiles", Scope: testProjectID.String()},
		), "lock project profile creation")

		profileDone := integrationdb.RunAsync(func() (executionstore.AgentProfileRecord, error) {
			return fixture.store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
				ProjectID:       testProjectID,
				Name:            "Concurrent Project Child",
				CurrentConfigID: fixture.agent.CurrentConfigID,
				IdempotencyKey:  "concurrent-project-child",
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockResourceCreation", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
				actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleExclusive", 1)
		require.NoError(t, controlTx.Commit(ctx), "release project child control transaction")

		profileOutcome := integrationdb.Await(t, profileDone, "project child creation")
		require.NoError(t, profileOutcome.Err, "create profile before project deletion")
		created := profileOutcome.Value
		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project after child creation")
		var activeProfileCount, deletedProfileCount int
		require.NoError(t, fixture.pool.QueryRow(
			ctx,
			`SELECT
			   count(*) FILTER (WHERE deleted_at IS NULL)::integer,
			   count(*) FILTER (WHERE deleted_at IS NOT NULL)::integer
			 FROM agent_profiles
			 WHERE id = $1`,
			created.ID,
		).Scan(&activeProfileCount, &deletedProfileCount), "count profile after project deletion")
		require.Equal(t, 0, activeProfileCount, "profile rows after project deletion")
		require.Equal(t, 1, deletedProfileCount, "profile rows after project deletion")
	})

	t.Run("deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-delete-child")
		actor := scopeDeletionActor(t, fixture)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
			dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
		require.NoError(t, err, "lock project agent")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
				actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

		profileDone := integrationdb.RunAsyncError(func() error {
			_, createErr := fixture.store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
				ProjectID:       testProjectID,
				Name:            "Rejected Project Child",
				CurrentConfigID: fixture.agent.CurrentConfigID,
				IdempotencyKey:  "rejected-project-child",
			})
			return createErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 1)
		require.NoError(t, controlTx.Commit(ctx), "release project deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project before child creation")
		require.ErrorIs(t, integrationdb.Await(t, profileDone,
			"rejected project child creation"), storeerr.ErrNotFound, "profile creation after project deletion error")
		var profileCount int
		require.NoError(t, fixture.pool.QueryRow(ctx,
			`SELECT count(*)::integer FROM agent_profiles WHERE project_id = $1 AND name = $2`, testProjectID,
			"Rejected Project Child").Scan(&profileCount), "count rejected project child")
		require.Equal(t, 0, profileCount, "rejected project child rows")
	})
}

func TestProjectGrantUpdatesSerializeWithDeletion(t *testing.T) {
	t.Parallel()
	for _, updateWins := range []bool{true, false} {
		name := "deletion wins"
		slug := "deletion-wins"
		if updateWins {
			name = "updates win"
			slug = "updates-win"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newMachineLifecycleLockOrderFixture(t, ctx, "grant-update-"+slug)
			actor := scopeDeletionActor(t, fixture)

			var modelGrantID, configuredModelID uuid.UUID
			require.NoError(t, fixture.pool.QueryRow(
				ctx,
				`SELECT id, configured_model_id
				 FROM project_model_grants
				 WHERE org_id = $1 AND project_id = $2
				 ORDER BY id
				 LIMIT 1`,
				testOrgID,
				testProjectID,
			).Scan(&modelGrantID, &configuredModelID), "load model grant for contention")

			controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
			controlQ := dbsqlc.New(controlTx)
			if updateWins {
				_, err := controlQ.LockMachinePoolForLifecycle(ctx,
					dbsqlc.LockMachinePoolForLifecycleParams{OrgID: testOrgID, ID: fixture.machinePool.ID})
				require.NoError(t, err, "lock machine pool for grant update contention")
				_, err = controlQ.LockConfiguredModelForMutation(ctx,
					dbsqlc.LockConfiguredModelForMutationParams{OrgID: testOrgID, ID: configuredModelID})
				require.NoError(t, err, "lock configured model for grant update contention")
			} else if _, err := controlQ.LockAgentInProject(ctx,
				dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID}); err != nil {
				t.Fatalf("lock agent for project deletion contention: %v", err)
			}

			var poolUpdateDone, modelUpdateDone <-chan error
			startUpdates := func() {
				description := "updated before deletion"
				poolUpdateDone = integrationdb.RunAsyncError(func() error {
					_, updateErr := fixture.store.Execution().UpdateProjectMachinePoolGrant(
						context.Background(),
						executionstore.UpdateProjectMachinePoolGrantInput{
							OrgID:       testOrgID,
							ProjectID:   testProjectID,
							ID:          fixture.poolGrant.ID,
							Description: &description,
						},
					)
					return updateErr
				})
				modelUpdateDone = integrationdb.RunAsyncError(func() error {
					supportsTools := false
					_, updateErr := fixture.store.Models().UpdateProjectModelGrant(
						context.Background(),
						modelstore.UpdateProjectModelGrantInput{
							OrgID:         testOrgID,
							ProjectID:     testProjectID,
							ID:            modelGrantID,
							SupportsTools: patch.NullableBool{Set: true, Value: &supportsTools},
						},
					)
					return updateErr
				})
			}

			var deleteDone <-chan error
			startDelete := func() {
				deleteDone = integrationdb.RunAsyncError(func() error {
					_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(),
						testOrgID, testProjectID, actor)
					return deleteErr
				})
			}

			if updateWins {
				startUpdates()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockMachinePoolForUpdate", 1)
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockConfiguredModelForUse", 1)
				startDelete()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleExclusive", 1)
			} else {
				startDelete()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)
				startUpdates()
				integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 2)
			}

			require.NoError(t, controlTx.Commit(ctx), "release grant update control transaction")
			for label, done := range map[string]<-chan error{
				"machine-pool grant update": poolUpdateDone,
				"model grant update":        modelUpdateDone,
			} {
				err := integrationdb.Await(t, done, label)
				if updateWins && err != nil {
					t.Fatalf("%s before deletion: %v", label, err)
				}
				if !updateWins && !errors.Is(err, storeerr.ErrNotFound) {
					t.Fatalf("%s after deletion error = %v, want not found", label, err)
				}
			}
			require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project during grant updates")

			var poolGrantCount, modelGrantCount int
			require.NoError(t, fixture.pool.QueryRow(
				ctx,
				`SELECT
				   (SELECT count(*)::integer FROM project_machine_pool_grants WHERE project_id = $1),
				   (SELECT count(*)::integer FROM project_model_grants WHERE project_id = $1)`,
				testProjectID,
			).Scan(&poolGrantCount, &modelGrantCount), "count grants after project deletion")
			require.Equal(t, 0, poolGrantCount, "grants after project deletion")
			require.Equal(t, 0, modelGrantCount, "grants after project deletion")
		})
	}
}

func TestProjectSecretDeletionSerializesWithProjectDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "project-secret-delete")
	actor := scopeDeletionActor(t, fixture)
	secretID := createIntegrationCredential(t, ctx, fixture.store, testProjectID, fixture.userID,
		"project-secret-delete")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err := dbsqlc.New(controlTx).LockSecret(ctx, dbsqlc.LockSecretParams{OrgID: testOrgID, ID: secretID})
	require.NoError(t, err, "lock project secret")

	secretDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Secrets().DeleteSecretOnceForIntegration(
			context.Background(),
			secretstore.DeleteSecretInput{
				OrgID:    testOrgID,
				SecretID: secretID,
				Actor:    userPrincipal(fixture.userID),
			},
		)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockSecret", 1)

	projectDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(), testOrgID,
			testProjectID, actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleExclusive", 1)
	require.NoError(t, controlTx.Commit(ctx), "release project secret control transaction")

	require.NoError(t, integrationdb.Await(t, secretDone, "secret deletion"), "delete secret before project deletion")
	require.NoError(t, integrationdb.Await(t, projectDone, "project deletion"), "delete project after secret deletion")

	var activeSecretCount, versionCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT
		   count(*) FILTER (WHERE deleted_at IS NULL)::integer,
		   (SELECT count(*)::integer FROM secret_versions WHERE secret_id = $1)
		 FROM secrets
		 WHERE id = $1`,
		secretID,
	).Scan(&activeSecretCount, &versionCount), "count project secret rows after deletion")
	require.Equal(t, 0, activeSecretCount, "project secret rows after deletion")
	require.Equal(t, 0, versionCount, "project secret rows after deletion")
}

func TestStandaloneActorWritesRejectDeletedProjectAfterWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "actor-project-delete")
	actor := scopeDeletionActor(t, fixture)
	before := "Before deletion"
	existing, err := fixture.store.Execution().PutActor(ctx, executionstore.PutActorInput{
		ProjectID:        testProjectID,
		ProviderTenantID: "actor-tenant",
		ProviderUserID:   "existing-user",
		DisplayName:      &before,
	})
	require.NoError(t, err, "create existing actor")
	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	_, err = dbsqlc.New(controlTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock project agent")
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(), testOrgID,
			testProjectID, actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)
	putDone := integrationdb.RunAsyncError(func() error {
		displayName := "Created too late"
		_, putErr := fixture.store.Execution().PutActor(context.Background(), executionstore.PutActorInput{
			ProjectID:        testProjectID,
			ProviderTenantID: "actor-tenant",
			ProviderUserID:   "new-user",
			DisplayName:      &displayName,
		})
		return putErr
	})
	updateDone := integrationdb.RunAsyncError(func() error {
		return fixture.store.Execution().UpdateActorDisplayName(
			context.Background(),
			executionstore.UpdateActorDisplayNameInput{
				ProjectID:        testProjectID,
				Provider:         executionstore.ActorProviderExternal,
				ProviderTenantID: "actor-tenant",
				ProviderUserID:   "existing-user",
				DisplayName:      "Updated too late",
			},
		)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 2)
	require.NoError(t, controlTx.Commit(ctx), "release actor lifecycle control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project before actor writes")
	require.ErrorIs(t, integrationdb.Await(t, putDone, "actor creation"), storeerr.ErrNotFound,
		"put actor after project deletion error")
	require.ErrorIs(t, integrationdb.Await(t, updateDone, "actor update"), storeerr.ErrNotFound,
		"update actor after project deletion error")
	var existingName string
	require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT display_name FROM actors WHERE id = $1`,
		existing.ID).Scan(&existingName), "load existing actor after project deletion")
	require.Equal(t, before, existingName, "existing actor display name")
	var newActorCount int
	require.NoError(t, fixture.pool.QueryRow(ctx,
		`SELECT count(*) FROM actors WHERE project_id = $1 AND provider_user_id = 'new-user'`,
		testProjectID).Scan(&newActorCount), "count actor created after project deletion")
	require.Equal(t, 0, newActorCount, "actors created after project deletion")
}

func TestOrganizationChildAdmissionSerializesWithDeletion(t *testing.T) {
	t.Parallel()
	t.Run("creation wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "org-child-create-wins")
		owner := createSecretTestUser(t, ctx, fixture.store, "Organization Child Owner", "owner")

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		require.NoError(t, dbsqlc.New(controlTx).LockResourceCreation(
			ctx,
			dbsqlc.LockResourceCreationParams{ResourceKind: "org_invitations", Scope: testOrgID.String()},
		), "lock organization invitation creation")

		invitationDone := integrationdb.RunAsync(func() (identitystore.OrgInvitationRecord, error) {
			return fixture.store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
				OrgID:          testOrgID,
				Email:          "concurrent-org-child@example.com",
				Role:           "member",
				ActorPrincipal: userPrincipal(owner.ID),
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockResourceCreation", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := fixture.store.Organizations().DeleteOrganizationOnceForIntegration(ctx, testOrgID,
				userPrincipal(owner.ID))
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockOrganizationLifecycleExclusive", 1)
		require.NoError(t, controlTx.Commit(ctx), "release organization child control transaction")

		invitationOutcome := integrationdb.Await(t, invitationDone, "organization child creation")
		require.NoError(t, invitationOutcome.Err, "create invitation before organization deletion")
		created := invitationOutcome.Value
		require.NoError(t, integrationdb.Await(t, deleteDone, "organization deletion"),
			"delete organization after child creation")
		var invitationCount int
		require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT count(*)::integer FROM org_invitations WHERE id = $1`,
			created.ID).Scan(&invitationCount), "count invitation after organization deletion")
		require.Equal(t, 0, invitationCount, "invitation rows after organization deletion")
	})

	t.Run("deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "org-delete-child")
		owner := createSecretTestUser(t, ctx, fixture.store, "Organization Child Owner", "owner")

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
			dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
		require.NoError(t, err, "lock organization agent")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := fixture.store.Organizations().DeleteOrganizationOnceForIntegration(ctx, testOrgID,
				userPrincipal(owner.ID))
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

		invitationDone := integrationdb.RunAsyncError(func() error {
			_, createErr := fixture.store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
				OrgID:          testOrgID,
				Email:          "rejected-org-child@example.com",
				Role:           "member",
				ActorPrincipal: userPrincipal(owner.ID),
			})
			return createErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockOrganizationLifecycleShared", 1)
		require.NoError(t, controlTx.Commit(ctx), "release organization deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "organization deletion"),
			"delete organization before child creation")
		require.ErrorIs(t, integrationdb.Await(
			t, invitationDone, "rejected organization child creation",
		), storeerr.ErrNotFound, "invitation creation after organization deletion error")
		var invitationCount int
		require.NoError(t, fixture.pool.QueryRow(ctx,
			`SELECT count(*)::integer FROM org_invitations WHERE org_id = $1 AND normalized_email = $2`, testOrgID,
			"rejected-org-child@example.com").Scan(&invitationCount), "count rejected organization child")
		require.Equal(t, 0, invitationCount, "rejected organization child rows")
	})
}

func scopeDeletionActor(
	t *testing.T,
	fixture machineLifecycleLockOrderFixture,
) *executionstore.ActorParams {
	t.Helper()
	actor, err := executionstore.OmnaraActorParams(testOrgID,
		identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: fixture.userID})
	require.NoError(t, err, "build scope deletion actor")
	return actor
}

func TestProjectMembershipAdmissionWaitingBehindDeletionRejectsInactiveProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newMachineLifecycleLockOrderFixture(t, ctx, "membership-admission")

	targetUser, err := fixture.store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "project-membership-admission@example.com",
		DisplayName: "Project Membership Admission",
	})
	require.NoError(t, err, "create target user")
	_, err = fixture.store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  testOrgID,
		UserID: targetUser.ID,
		Role:   "member",
	})
	require.NoError(t, err, "create target user organization membership")
	targetKey, err := fixture.store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: fixture.userID,
		Name:            "Project membership admission",
		OrgRole:         "member",
	})
	require.NoError(t, err, "create target organization API key")

	controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
	require.NoError(t, err, "lock agent for project deletion")

	actor := scopeDeletionActor(t, fixture)
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID,
			actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

	userRoleDone := integrationdb.RunAsyncError(func() error {
		_, addErr := fixture.store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			UserID:    targetUser.ID,
			Role:      "viewer",
		})
		return addErr
	})
	keyRoleDone := integrationdb.RunAsyncError(func() error {
		_, addErr := fixture.store.Identity().SetOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
			OrgID:     testOrgID,
			KeyID:     targetKey.Record.ID,
			ProjectID: testProjectID,
			Role:      "developer",
		})
		return addErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 2)

	require.NoError(t, controlTx.Commit(ctx), "release source lock control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project")
	for label, done := range map[string]<-chan error{
		"user project role":         userRoleDone,
		"organization API key role": keyRoleDone,
	} {
		require.ErrorIs(t, integrationdb.Await(t, done, label), storeerr.ErrNotFound, "%s", label)
	}

	var relationshipCount int
	require.NoError(t, fixture.pool.QueryRow(
		ctx,
		`SELECT count(*)::integer
		 FROM project_memberships membership
		 JOIN org_memberships organization_membership
		   ON organization_membership.org_id = membership.org_id
		  AND organization_membership.id = membership.org_membership_id
		 WHERE membership.project_id = $1
		   AND (organization_membership.user_id = $2
		        OR organization_membership.org_api_key_id = $3)`,
		testProjectID,
		targetUser.ID,
		targetKey.Record.ID,
	).Scan(&relationshipCount), "count project roles beneath deleted project")
	require.Equal(t, 0, relationshipCount, "project roles beneath deleted project")
}
