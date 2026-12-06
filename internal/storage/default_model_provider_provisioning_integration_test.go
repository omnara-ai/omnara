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
	for _, scenario := range []string{"resume", "selected", "quota", "no-tools"} {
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
			if scenario == "resume" {
				template.Name = "omnara-openrouter"
				preferred := template.Models[0]
				preferred.Name = "openai/gpt-6.2-sol"
				preferred.ProviderModelSlug = preferred.Name
				template.Models = append(template.Models, preferred)
			}
			if scenario == "quota" {
				_, err = pool.Exec(
					ctx,
					`INSERT INTO org_resource_limit_overrides(org_id,max_active_agents_per_project) VALUES($1,0)`,
					created.Org.ID,
				)
				require.NoError(t, err)
			}
			if scenario == "resume" || scenario == "selected" {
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
			if scenario == "resume" || scenario == "selected" {
				require.ErrorContains(t, err, "SQLSTATE P0001")
				stale := orglifecycle.CompleteDefaultModelProviderProvisioningInput{
					Claim: claim, Template: template, CredentialValue: "superseded-credential",
				}
				err = store.Organizations().CompleteDefaultModelProviderProvisioning(ctx, stale)
				require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)

				_, err = pool.Exec(ctx, `DROP TRIGGER fail_assistant ON agents;
     UPDATE default_model_provider_provisioning_jobs SET claim_expires_at=statement_timestamp()-interval '1 second'`)
				require.NoError(t, err)
				if scenario == "selected" {
					token := uuid.NewString()
					_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
						UserID: creator.ID, Token: token, CSRFToken: uuid.NewString(), TTL: time.Hour,
					})
					require.NoError(t, err)
					principal, _, err := store.Identity().AuthenticateBrowserSession(ctx, token)
					require.NoError(t, err)
					var modelID uuid.UUID
					const query = "SELECT configured_model_id FROM project_model_grants WHERE project_id=$1"
					require.NoError(t, pool.QueryRow(ctx, query, created.Project.ID).Scan(&modelID))
					selectedBeforeResume, err = store.Organizations().CreateAssistantAgent(ctx, orglifecycle.CreateAssistantAgentInput{
						Principal: principal, OrgID: created.Org.ID, ProjectID: created.Project.ID, ModelID: modelID,
					})
					require.NoError(t, err)
				}
				resumed, found, err := store.Organizations().
					ClaimDefaultModelProviderProvisioningForOrganization(ctx, created.Org.ID)
				require.NoError(t, err)
				require.True(t, found)
				require.NotNil(t, resumed.InstalledProviderID)
				input := orglifecycle.CompleteDefaultModelProviderProvisioningInput{Claim: resumed}
				require.NoError(t, store.Organizations().CompleteDefaultModelProviderProvisioning(ctx, input))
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
			panel, err := store.Organizations().GetAgentPanel(ctx, identitystore.NewUserPrincipal(creator.ID), created.Org.ID)
			require.NoError(t, err)
			if scenario == "quota" || scenario == "no-tools" {
				require.Zero(t, agents)
				require.Equal(t, "empty", panel.State)
			} else {
				require.Equal(t, 1, agents)
				require.Equal(t, "ready", panel.State)
				require.Equal(t, created.Project.ID, panel.Selection.ProjectID)
				if scenario == "resume" {
					agent, err := store.Execution().GetAgentInProject(ctx, created.Project.ID, panel.Selection.AgentID)
					require.NoError(t, err)
					require.Equal(t, "openai/gpt-6.2-sol", agent.Model.Name)
				}
				if scenario == "selected" {
					require.Equal(t, selectedBeforeResume, panel.Selection.AgentID)
				}
			}
		})
	}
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
