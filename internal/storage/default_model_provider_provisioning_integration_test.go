//go:build integration

package storage

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func mustCompleteDefaultModelProviderProvisioning(
	t *testing.T,
	ctx context.Context,
	store *Store,
	orgID uuid.UUID,
	template modelstore.DefaultModelProviderTemplate,
	credentialValue string,
) {
	t.Helper()
	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioningForOrganization(ctx, orgID)
	require.NoError(t, err, "claim default model provider provisioning")
	require.True(t, found, "claim default model provider provisioning")
	require.Equal(t, orgID, claim.OrgID, "claimed provisioning = %+v", claim)
	require.NoError(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           claim,
			Template:        template,
			CredentialValue: credentialValue,
		},
	), "complete default model provider provisioning")
}

func TestDefaultModelProviderProvisioningClaimsAreFenced(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "provider-claim@example.com", "Provider Claim Owner")
	template := testProvisioningTemplate()
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "Provider Claim Org", IdempotencyKey: "provider-claim-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create organization")
	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioningForOrganization(ctx, created.Org.ID)
	require.NoError(t, err, "claim provisioning")
	require.True(t, found, "claim provisioning")
	if claim.OrgID != created.Org.ID || claim.CreatorUserID != user.ID || claim.Attempt != 1 {
		t.Fatalf("unexpected claim: %+v", claim)
	}
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("concurrent claim: found=%t err=%v", found, err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE default_model_provider_provisioning_jobs
		SET claim_expires_at = statement_timestamp() - interval '1 second'
		WHERE organization_id = $1
	`, created.Org.ID)
	require.NoError(t, err, "expire provisioning claim")
	expiredClaim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
	require.NoError(t, err, "reclaim expired provisioning")
	require.True(t, found, "reclaim expired provisioning")
	if expiredClaim.Attempt != 2 || expiredClaim.ClaimToken == claim.ClaimToken {
		t.Fatalf("expired claim = %+v, want attempt 2 with a new token", expiredClaim)
	}
	require.ErrorIs(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           claim,
			Template:        template,
			CredentialValue: "stale-credential",
		},
	), storeerr.ErrStateTransitionConflict, "expired claim completion error")
	require.NoError(t, store.Organizations().RetryDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.RetryDefaultModelProviderProvisioningInput{Claim: expiredClaim, Delay: time.Second},
	), "schedule retry")
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("claim before retry is due: found=%t err=%v", found, err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE default_model_provider_provisioning_jobs
		SET next_attempt_at = statement_timestamp()
		WHERE organization_id = $1
	`, created.Org.ID)
	require.NoError(t, err, "make retry due")
	retryClaim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
	require.NoError(t, err, "claim retry")
	require.True(t, found, "claim retry")
	if retryClaim.Attempt != 3 || retryClaim.ClaimToken == expiredClaim.ClaimToken {
		t.Fatalf("retry claim = %+v, want attempt 3 with a new token", retryClaim)
	}
	require.ErrorIs(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           expiredClaim,
			Template:        template,
			CredentialValue: "stale-credential",
		},
	), storeerr.ErrStateTransitionConflict, "stale claim completion error")
	require.NoError(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           retryClaim,
			Template:        template,
			CredentialValue: "current-credential",
		},
	), "complete current claim")
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("claim completed job: found=%t err=%v", found, err)
	}
}

func TestDefaultModelProviderProvisioningDoesNotClaimConfiguredSecretName(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "provider-secret-name@example.com", "Provider Secret Owner")
	template := testProvisioningTemplate()
	template.CredentialSecretName = strings.Repeat("界", 64)
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "Provider Secret Org", IdempotencyKey: "provider-secret-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create organization")
	_, _, err = store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: created.Org.ID, OwnerKind: secretstore.SecretOwnerOrg,
		Name: template.CredentialSecretName, Material: secrets.GenericMaterial{Value: "tenant-value"},
		Actor: identitystore.NewUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create tenant secret")
	mustCompleteDefaultModelProviderProvisioning(t, ctx, store, created.Org.ID, template, "cluster-value")
	provider, err := store.Models().GetModelProviderConfigByName(ctx, created.Org.ID, template.Name)
	require.NoError(t, err, "get default provider")
	credential, err := store.Secrets().GetSecret(ctx, created.Org.ID, provider.CredentialSecretID)
	require.NoError(t, err, "get default provider credential")
	require.True(t, strings.HasPrefix(credential.Name, strings.Repeat("界", 41)+"-"),
		"credential name = %q, want generated suffix", credential.Name)
	require.Len(t, []rune(credential.Name), 64, "credential name = %q, want generated suffix", credential.Name)
}

func TestDeleteOrganizationDeletesDefaultModelProviderProvisioning(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "provider-delete@example.com", "Provider Delete Owner")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "Provider Delete Org", IdempotencyKey: "provider-delete-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create organization")
	_, err = store.Organizations().DeleteOrganization(ctx, created.Org.ID, identitystore.NewUserPrincipal(user.ID))
	require.NoError(t, err, "delete organization")
	var jobCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM default_model_provider_provisioning_jobs
		WHERE organization_id = $1
	`, created.Org.ID).Scan(&jobCount), "count provisioning jobs")
	require.Equal(t, 0, jobCount, "provisioning jobs after organization deletion")
}

func TestDefaultModelProviderProvisioningWaitingBehindProjectDeletionCreatesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "provider-project-delete@example.com", "Provider Project Owner")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "Provider Project Delete", IdempotencyKey: "provider-project-delete",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create organization")
	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioningForOrganization(ctx, created.Org.ID)
	require.NoError(t, err, "claim provisioning")
	require.True(t, found, "claim provisioning")
	actor, err := executionstore.OmnaraActorParams(created.Org.ID, userPrincipal(user.ID))
	require.NoError(t, err, "build project deletion actor")
	controlTx := integrationdb.BeginTx(t, ctx, pool)
	var membershipProjectID uuid.UUID
	require.NoError(t, controlTx.QueryRow(ctx, `
		SELECT project_id
		FROM project_memberships
		WHERE org_id = $1 AND project_id = $2
		LIMIT 1
		FOR UPDATE
	`, created.Org.ID, created.Project.ID).Scan(&membershipProjectID), "lock default project membership")
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(ctx, created.Org.ID, created.Project.ID,
			actor)
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteProjectMemberships", 1)
	completeDone := integrationdb.RunAsyncError(func() error {
		return store.Organizations().CompleteDefaultModelProviderProvisioning(
			ctx,
			orglifecycle.CompleteDefaultModelProviderProvisioningInput{
				Claim:           claim,
				Template:        testProvisioningTemplate(),
				CredentialValue: "must-not-be-stored",
			},
		)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockProjectLifecycleShared", 1)
	require.NoError(t, controlTx.Commit(ctx), "release project deletion control transaction")
	require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project")
	require.ErrorIs(t, integrationdb.Await(t, completeDone, "provider provisioning"),
		orglifecycle.ErrDefaultModelProviderProvisioningSuperseded, "complete provisioning after project deletion error")
	var providerCount, secretCount, jobCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*)::integer FROM model_provider_configs WHERE org_id = $1),
			(SELECT count(*)::integer FROM secrets WHERE org_id = $1),
			(SELECT count(*)::integer FROM default_model_provider_provisioning_jobs WHERE organization_id = $1)
	`, created.Org.ID).Scan(&providerCount, &secretCount, &jobCount), "load provisioning state after project deletion")
	require.Equal(t, 0, providerCount, "provisioning state after project deletion")
	require.Equal(t, 0, secretCount, "provisioning state after project deletion")
	require.Equal(t, 0, jobCount, "provisioning state after project deletion")
}

func TestCreatorAccountDeletionPreservesDefaultModelProviderProvisioning(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	store := newSecretIntegrationStore(pool)
	creator := mustCreateIdentityUser(t, ctx, store, "provider-creator@example.com", "Provider Creator")
	coOwner := mustCreateIdentityUser(t, ctx, store, "provider-co-owner@example.com", "Provider Co-owner")
	template := testProvisioningTemplate()
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: creator.ID, Name: "Provider Creator Org", IdempotencyKey: "provider-creator-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create organization")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: created.Org.ID, UserID: coOwner.ID, Role: "owner",
	})
	require.NoError(t, err, "add co-owner")
	require.NoError(t, store.Identity().DeleteUserAccount(ctx, creator.ID), "delete creator account")
	var jobCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM default_model_provider_provisioning_jobs
		WHERE organization_id = $1 AND creator_user_id = $2
	`, created.Org.ID, creator.ID).Scan(&jobCount), "count provisioning jobs")
	require.Equal(t, 1, jobCount, "provisioning jobs after creator deletion")
	mustCompleteDefaultModelProviderProvisioning(t, ctx, store, created.Org.ID, template, "cluster-value")
}

func TestDefaultAssistantAfterProviderCommit(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"resume", "fallback", "no-template", "selected", "disconnected", "quota", "no-tools",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := openIntegrationDB(t, ctx)
			store := newSecretIntegrationStore(pool)
			creator := mustCreateIdentityUser(t, ctx, store, "assistant@example.com", "Creator")
			created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
				UserID: creator.ID, Name: "Assistant", ProvisionDefaultModelProvider: true,
			})
			require.NoError(t, err)
			claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
			require.NoError(t, err)
			require.True(t, found)
			template := testProvisioningTemplate()
			template.Models[0].SupportsTools = new(scenario != "no-tools")
			var expectedModel string
			switch scenario {
			case "resume":
				expectedModel = "assistant-default"
			case "fallback":
				expectedModel = "fallback-model"
			case "no-template":
				expectedModel = "pinned-model"
			}
			if expectedModel != "" {
				template = testAssistantModelTemplate()
			}
			if scenario == "quota" {
				_, err = pool.Exec(
					ctx,
					`INSERT INTO org_resource_limit_overrides(org_id,max_active_agents_per_project) VALUES($1,0)`,
					created.Org.ID,
				)
				require.NoError(t, err)
			}
			interrupt := expectedModel != "" || scenario == "selected" || scenario == "disconnected"
			if interrupt {
				_, err = pool.Exec(ctx, `CREATE FUNCTION fail_assistant_insert() RETURNS trigger LANGUAGE plpgsql AS $$
     BEGIN RAISE EXCEPTION 'assistant launch interrupted'; END $$;
     CREATE TRIGGER fail_assistant BEFORE INSERT ON agents FOR EACH ROW EXECUTE FUNCTION fail_assistant_insert();`)
				require.NoError(t, err)
			}
			err = store.Organizations().
				CompleteDefaultModelProviderProvisioning(ctx, orglifecycle.CompleteDefaultModelProviderProvisioningInput{
					Claim: claim, Template: template, CredentialValue: "test-credential",
				})
			var selectedBeforeResume uuid.UUID
			if interrupt {
				require.ErrorContains(t, err, "SQLSTATE P0001")
				member, err := store.Organizations().GetCurrentOrgMembership(ctx, userPrincipal(creator.ID), created.Org.ID)
				require.NoError(t, err)
				require.Nil(t, member.Assistant)
				require.True(t, member.AssistantSetupPending)
				stale := orglifecycle.CompleteDefaultModelProviderProvisioningInput{
					Claim: claim, Template: template, CredentialValue: "superseded-credential",
				}
				err = store.Organizations().CompleteDefaultModelProviderProvisioning(ctx, stale)
				require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)

				_, err = pool.Exec(ctx, `DROP TRIGGER fail_assistant ON agents;
     UPDATE default_model_provider_provisioning_jobs SET claim_expires_at=statement_timestamp()-interval '1 second'`)
				require.NoError(t, err)
				if scenario == "selected" || scenario == "disconnected" {
					principal := assistantBrowserPrincipal(t, store, creator.ID)
					var modelID uuid.UUID
					const query = "SELECT configured_model_id FROM project_model_grants WHERE project_id=$1"
					require.NoError(t, pool.QueryRow(ctx, query, created.Project.ID).Scan(&modelID))
					input := orglifecycle.CreateAssistantAgentInput{
						Principal: principal, OrgID: created.Org.ID, ProjectID: created.Project.ID, ModelID: modelID,
					}
					create := func() error {
						var createErr error
						selectedBeforeResume, createErr = store.Organizations().CreateAssistantAgent(ctx, input)
						return createErr
					}
					if scenario == "selected" {
						runAssistantDuringRoleChange(t, store, created.Org.ID, creator.ID, create)
					} else {
						require.NoError(t, create())
						require.NoError(t, store.Organizations().SetMemberAssistant(ctx, orglifecycle.SetMemberAssistantInput{
							Principal: principal, OrgID: created.Org.ID,
						}))
						member, err := store.Organizations().GetCurrentOrgMembership(ctx, principal, created.Org.ID)
						require.NoError(t, err)
						require.Nil(t, member.Assistant)
						require.False(t, member.AssistantSetupPending)
					}
				}
				resumed, found, err := store.Organizations().
					ClaimDefaultModelProviderProvisioningForOrganization(ctx, created.Org.ID)
				require.NoError(t, err)
				require.True(t, found)
				require.NotNil(t, resumed.InstalledProviderID)
				if scenario == "fallback" {
					updated, err := pool.Exec(ctx, `UPDATE project_model_grants g SET supports_tools=false
						FROM configured_models m WHERE m.id=g.configured_model_id AND g.project_id=$1 AND m.name=$2`,
						created.Project.ID, template.AssistantModel)
					require.NoError(t, err)
					require.EqualValues(t, 1, updated.RowsAffected())
					template.Models[0], template.Models[1] = template.Models[1], template.Models[0]
				}
				input := orglifecycle.CompleteDefaultModelProviderProvisioningInput{Claim: resumed, Template: template}
				if scenario == "no-template" {
					input.Template = modelstore.DefaultModelProviderTemplate{}
				}
				complete := func() error { return store.Organizations().CompleteDefaultModelProviderProvisioning(ctx, input) }
				if scenario == "resume" {
					runAssistantDuringRoleChange(t, store, created.Org.ID, creator.ID, complete)
				} else {
					require.NoError(t, complete())
				}
			} else {
				require.NoError(t, err)
			}
			var jobs, providers, grants, agents, keys, inputs int
			row := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM default_model_provider_provisioning_jobs),
  (SELECT count(*) FROM model_provider_configs),
  (SELECT count(*) FROM project_model_grants),
  (SELECT count(*) FROM agents),
  (SELECT count(*) FROM org_api_keys),
  (SELECT count(*) FROM agent_inputs WHERE input_kind='content')`)
			require.NoError(t, row.Scan(&jobs, &providers, &grants, &agents, &keys, &inputs))
			require.Zero(t, jobs)
			require.Equal(t, 1, providers)
			require.Equal(t, len(template.Models), grants)
			require.Zero(t, keys)
			require.Zero(t, inputs)
			member, err := store.Organizations().GetCurrentOrgMembership(
				ctx, identitystore.NewUserPrincipal(creator.ID), created.Org.ID,
			)
			require.NoError(t, err)
			require.False(t, member.AssistantSetupPending)
			if scenario == "disconnected" {
				require.Equal(t, 1, agents)
				require.Nil(t, member.Assistant)
			} else if scenario == "quota" || scenario == "no-tools" {
				require.Zero(t, agents)
				require.Nil(t, member.Assistant)
			} else {
				require.Equal(t, 1, agents)
				require.NotNil(t, member.Assistant)
				require.Equal(t, created.Project.ID, member.Assistant.ProjectID)
				if expectedModel != "" {
					agent, err := store.Execution().GetAgentInProject(ctx, created.Project.ID, member.Assistant.AgentID)
					require.NoError(t, err)
					require.Equal(t, expectedModel, agent.Model.Name)
				}
				if scenario == "selected" {
					require.Equal(t, selectedBeforeResume, member.Assistant.AgentID)
				}
			}
		})
	}
}

func testAssistantModelTemplate() modelstore.DefaultModelProviderTemplate {
	template := testProvisioningTemplate()
	template.AssistantModel = "assistant-default"
	pinned := template.Models[0]
	pinned.Name = "pinned-model"
	pinned.SupportsTools = new(true)
	fallback := pinned
	fallback.Name, fallback.ProviderModelSlug = "fallback-model", "example/fallback"
	alias := pinned
	alias.Name = template.AssistantModel
	template.Models = []modelstore.DefaultConfiguredModelTemplate{pinned, fallback, alias}
	return template
}

func TestAssistantModelAliasReconciliation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newSecretIntegrationStore(openIntegrationDB(t, ctx))
	creator := mustCreateIdentityUser(t, ctx, store, "creator@example.com", "Creator")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: creator.ID, Name: "Assistant", ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err)
	orgID, projectID := created.Org.ID, created.Project.ID
	template := testAssistantModelTemplate()
	mustCompleteDefaultModelProviderProvisioning(t, ctx, store, orgID, template, "test-credential")
	principal := assistantBrowserPrincipal(t, store, creator.ID)
	member, err := store.Organizations().GetCurrentOrgMembership(ctx, principal, orgID)
	require.NoError(t, err)
	require.NotNil(t, member.Assistant)
	require.False(t, member.AssistantSetupPending)
	automatic, err := store.Execution().GetAgentInProject(ctx, projectID, member.Assistant.AgentID)
	require.NoError(t, err)
	provider, err := store.Models().GetModelProviderConfigByName(ctx, orgID, template.Name)
	require.NoError(t, err)
	alias, err := store.Models().GetConfiguredModelByName(ctx, orgID, provider.ID, template.AssistantModel)
	require.NoError(t, err)
	pinned, err := store.Models().GetConfiguredModelByName(ctx, orgID, provider.ID, "pinned-model")
	require.NoError(t, err)
	require.Equal(t, pinned.ProviderModelSlug, alias.ProviderModelSlug)
	explicitID, err := store.Organizations().CreateAssistantAgent(ctx, orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: orgID, ProjectID: projectID, ModelID: pinned.ID,
	})
	require.NoError(t, err)
	explicit, err := store.Execution().GetAgentInProject(ctx, projectID, explicitID)
	require.NoError(t, err)

	template.Models[2].ProviderModelSlug = "example/replacement"
	_, err = store.Organizations().ReconcileDefaults(ctx, orglifecycle.ReconcileDefaultsInput{
		Apply: true, DefaultModelProvider: &template,
	})
	require.NoError(t, err)
	actor, err := executionstore.OmnaraActorParams(orgID, principal)
	require.NoError(t, err)
	for _, want := range []struct {
		agent executionstore.AgentRecord
		model modelstore.ConfiguredModelRecord
		slug  string
	}{
		{automatic, alias, "example/replacement"},
		{explicit, pinned, pinned.ProviderModelSlug},
	} {
		_, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: projectID, AgentID: want.agent.ID, Actor: actor,
			ContentBlocks: []byte(`[{"type":"text","text":"Hello"}]`),
		})
		require.NoError(t, err)
		work, found, err := store.Execution().ClaimNextAgentWork(ctx, executionstore.ClaimNextAgentWorkInput{
			WorkerProcessID: uuid.New(), LeaseDuration: time.Minute,
		})
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, want.agent.ID, work.AgentID)
		prepared, err := store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID: projectID, AgentID: work.AgentID,
			RuntimeLockID: work.RuntimeLock.ID, OpeningInputIDs: work.Model.InputIDs,
		})
		require.NoError(t, err)
		require.True(t, prepared.Claim.Claimed)
		call := prepared.Claim.Context
		require.Equal(t, want.agent.CurrentConfigID, call.AgentConfigID)
		revision, err := store.Models().GetConfiguredModelRevisionForUse(ctx, orgID, call.ConfiguredModelRevisionID)
		require.NoError(t, err)
		require.Equal(t, want.model.ID, revision.ConfiguredModelID)
		require.Equal(t, want.slug, revision.ProviderModelSlug)
	}
}

func assistantBrowserPrincipal(t *testing.T, store *Store, userID uuid.UUID) identitystore.PrincipalRecord {
	t.Helper()
	ctx := t.Context()
	token := uuid.NewString()
	_, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID: userID, Token: token, CSRFToken: uuid.NewString(), TTL: time.Hour,
	})
	require.NoError(t, err)
	principal, _, err := store.Identity().AuthenticateBrowserSession(ctx, token)
	require.NoError(t, err)
	return principal
}

func runAssistantDuringRoleChange(t *testing.T, store *Store, orgID, userID uuid.UUID, run func() error) {
	t.Helper()
	ctx := t.Context()
	coOwner := mustCreateIdentityUser(t, ctx, store, "co-owner@example.com", "Co-owner")
	_, err := store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: orgID, UserID: coOwner.ID, Role: "owner",
	})
	require.NoError(t, err)
	control := integrationdb.BeginTx(t, ctx, store.pool)
	_, err = control.Exec(ctx, "SELECT id FROM orgs WHERE id=$1 FOR UPDATE", orgID)
	require.NoError(t, err)
	role := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
			OrgID: orgID, UserID: userID, ActorPrincipal: userPrincipal(coOwner.ID), Role: "admin",
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, store.pool, "LockOrg", 1)
	assistant := integrationdb.RunAsyncError(run)
	integrationdb.WaitForNamedLockWaiters(t, ctx, store.pool, "LockUserForKeyShare", 1)
	_, err = control.Exec(ctx, `SELECT user_id FROM org_memberships
		WHERE org_id=$1 AND user_id=$2 FOR UPDATE NOWAIT`, orgID, userID)
	require.NoError(t, err, "the assistant must wait for the user before locking their membership")
	require.NoError(t, control.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, role, "change member role"))
	require.NoError(t, integrationdb.Await(t, assistant, "create assistant"))
}

func TestDisconnectBeforeDefaultProviderInstallation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newSecretIntegrationStore(openIntegrationDB(t, ctx))
	creator := mustCreateIdentityUser(t, ctx, store, "creator@example.com", "Creator")
	other := mustCreateIdentityUser(t, ctx, store, "member@example.com", "Member")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: creator.ID, Name: "Assistant", ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err)
	orgID := created.Org.ID
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: orgID, UserID: other.ID, Role: "member",
	})
	require.NoError(t, err)
	otherPrincipal := assistantBrowserPrincipal(t, store, other.ID)
	member, err := store.Organizations().GetCurrentOrgMembership(ctx, otherPrincipal, orgID)
	require.NoError(t, err)
	require.Nil(t, member.Assistant)
	require.False(t, member.AssistantSetupPending)
	require.NoError(t, store.Organizations().SetMemberAssistant(ctx, orglifecycle.SetMemberAssistantInput{
		Principal: otherPrincipal, OrgID: orgID,
	}))
	principal := assistantBrowserPrincipal(t, store, creator.ID)
	_, err = store.Organizations().CreateAssistantAgent(ctx, orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: orgID, ProjectID: created.Project.ID, ModelID: uuid.New(),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict)
	member, err = store.Organizations().GetCurrentOrgMembership(ctx, principal, orgID)
	require.NoError(t, err)
	require.Nil(t, member.Assistant)
	require.True(t, member.AssistantSetupPending)
	require.NoError(t, store.Organizations().SetMemberAssistant(ctx, orglifecycle.SetMemberAssistantInput{
		Principal: principal, OrgID: orgID,
	}))
	template := testProvisioningTemplate()
	template.Models[0].SupportsTools = new(true)
	mustCompleteDefaultModelProviderProvisioning(t, ctx, store, orgID, template, "test-credential")
	_, err = store.Models().GetModelProviderConfigByName(ctx, orgID, template.Name)
	require.NoError(t, err)
	var grants, agents int
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM project_model_grants WHERE org_id=$1),
	    (SELECT count(*) FROM agents WHERE org_id=$1)`, orgID).Scan(&grants, &agents))
	require.Equal(t, 1, grants)
	require.Zero(t, agents)
	member, err = store.Organizations().GetCurrentOrgMembership(ctx, principal, orgID)
	require.NoError(t, err)
	require.Nil(t, member.Assistant)
	require.False(t, member.AssistantSetupPending)
}

func testProvisioningTemplate() modelstore.DefaultModelProviderTemplate {
	return modelstore.DefaultModelProviderTemplate{
		Provisioner:          "test",
		Name:                 "default-provider",
		CredentialSecretName: "default-provider-key",
		APIFormat:            "openai-chat-completions",
		BaseURL:              "https://models.example.test/v1",
		Models: []modelstore.DefaultConfiguredModelTemplate{{
			Name: "default-model", ProviderModelSlug: "example/default",
			ContextWindowTokens: 8192, MaxOutputTokens: new(1024),
		}},
	}
}
