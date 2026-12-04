//go:build integration

package storage

import (
	"context"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestOrgAPIKeyLifecycleAndAuthorization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)

	creator := mustCreateIdentityUser(t, ctx, store, "key-creator@example.com", "Key Creator")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: creator.ID, Role: "admin"})
	require.NoError(t, err, "add creator org membership")

	otherOrgID := testID("org_api_key_other")
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Other Org', $2, $2)`,
		otherOrgID, now)
	require.NoError(t, err, "seed other org")

	_, err = store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: creator.ID,
		Name:            "Owner key",
		OrgRole:         authz.OrgRoleOwner,
	})
	require.Error(t, err, "expected owner role to be rejected")

	created, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: creator.ID,
		Name:            "CI key",
		OrgRole:         authz.OrgRoleMember,
	})
	require.NoError(t, err, "create org api key")
	require.Equal(t, authz.OrgRoleMember, created.Record.OrgRole, "unexpected created record: %+v", created.Record)
	var createdMembershipRole string
	require.NoError(t, pool.QueryRow(ctx, `SELECT role FROM org_memberships WHERE org_id = $1 AND org_api_key_id = $2`,
		testOrgID, created.Record.ID).Scan(&createdMembershipRole), "load key org membership")
	require.Equal(t, authz.OrgRoleMember, createdMembershipRole, "key org membership role")
	require.NoError(t, bearertoken.Validate(created.Token, bearertoken.KindOrganization),
		"created token plaintext invalid")

	_, err = store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: creator.ID,
		Name:            "CI key",
		OrgRole:         authz.OrgRoleMember,
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected active name conflict")

	principal, err := store.Identity().AuthenticateOrgAPIKey(ctx, created.Token)
	require.NoError(t, err, "authenticate org api key")
	require.Equal(t, identitystore.PrincipalTypeOrgAPIKey, principal.Type, "unexpected principal: %+v", principal)
	require.Equal(t, created.Record.ID, principal.ID, "unexpected principal: %+v", principal)
	require.Equal(t, testOrgID, principal.OrgID, "unexpected principal: %+v", principal)
	require.Equal(t, created.Record.ID, principal.OrgAPIKeyID, "unexpected principal: %+v", principal)
	unknownToken, err := bearertoken.Generate(bearertoken.KindOrganization)
	require.NoError(t, err, "generate unknown organization token")
	_, err = store.Identity().AuthenticateOrgAPIKey(ctx, unknownToken)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected unauthorized for unknown token")

	assertOrgAllowed(t, ctx, store, principal, identitystore.OrgActionRead, true)
	assertOrgAllowed(t, ctx, store, principal, identitystore.OrgActionManage, false)
	assertProjectAllowed(t, ctx, store, principal, identitystore.ProjectActionRead, false)

	if allowed, err := store.Identity().AuthorizeOrg(ctx, identitystore.AuthorizeOrgInput{
		Principal: principal,
		OrgID:     otherOrgID,
		Action:    identitystore.OrgActionRead,
	}); err != nil || allowed {
		t.Fatalf("expected cross-org denial, got allowed=%v err=%v", allowed, err)
	}

	_, err = store.Identity().SetOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
		OrgID:     testOrgID,
		KeyID:     created.Record.ID,
		ProjectID: testProjectID,
		Role:      "developer",
	})
	require.NoError(t, err, "set project role")
	assertProjectAllowed(t, ctx, store, principal, identitystore.ProjectActionRead, true)
	assertProjectAllowed(t, ctx, store, principal, identitystore.ProjectActionManage, true)
	assertProjectAllowed(t, ctx, store, principal, identitystore.ProjectActionAccessManage, false)

	require.NoError(t, store.Identity().RemoveOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
		OrgID:     testOrgID,
		KeyID:     created.Record.ID,
		ProjectID: testProjectID,
	}), "remove project role")
	assertProjectAllowed(t, ctx, store, principal, identitystore.ProjectActionRead, false)
	require.ErrorIs(t, store.Identity().RemoveOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
		OrgID:     testOrgID,
		KeyID:     created.Record.ID,
		ProjectID: testProjectID,
	}), storeerr.ErrNotFound, "expected not found removing absent role")

	if _, err := pool.Exec(ctx,
		`INSERT INTO org_memberships(org_id, org_api_key_id, role, created_at) VALUES ($1, $2, 'member', $3)`,
		otherOrgID, created.Record.ID, now); !storeutil.IsForeignKeyViolation(err) {
		t.Fatalf("cross-org membership for key error = %v, want foreign key violation", err)
	}
	_, err = pool.Exec(ctx, `UPDATE org_memberships SET role = 'owner' WHERE org_id = $1 AND org_api_key_id = $2`,
		testOrgID, created.Record.ID)
	require.True(t, isCheckViolation(err), "owner role for key error = %v, want check violation", err)

	_, err = store.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID: testOrgID,
		KeyID: created.Record.ID,
		Name:  " invalid key ",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "update org API key with invalid name error")
	updated, err := store.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID:   testOrgID,
		KeyID:   created.Record.ID,
		Name:    "Deploy key",
		OrgRole: authz.OrgRoleAdmin,
	})
	require.NoError(t, err, "update org api key")
	require.Equal(t, "Deploy key", updated.Name, "unexpected updated record: %+v", updated)
	require.Equal(t, authz.OrgRoleAdmin, updated.OrgRole, "unexpected updated record: %+v", updated)
	assertOrgAllowed(t, ctx, store, principal, identitystore.OrgActionManage, true)
	_, err = store.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID:   testOrgID,
		KeyID:   created.Record.ID,
		OrgRole: authz.OrgRoleOwner,
	})
	require.Error(t, err, "expected owner role update to be rejected")

	fetched, err := store.Identity().GetOrgAPIKey(ctx, testOrgID, created.Record.ID)
	require.NoError(t, err, "get org api key")
	require.Equal(t, "Deploy key", fetched.Name, "unexpected fetched record: %+v", fetched)
	require.Equal(t, authz.OrgRoleAdmin, fetched.OrgRole, "unexpected fetched record: %+v", fetched)

	_, err = store.Identity().SetOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
		OrgID:     testOrgID,
		KeyID:     created.Record.ID,
		ProjectID: testProjectID,
		Role:      "developer",
	})
	require.NoError(t, err, "set project role before revoke")
	revoked, err := store.Identity().RevokeOrgAPIKey(ctx, testOrgID, created.Record.ID, identitystore.PrincipalRecord{})
	require.NoError(t, err, "revoke org api key")
	require.NotNil(t, revoked.RevokedAt, "expected revoked_at, got %+v", revoked)
	var orgMembershipRows, projectMembershipRows int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*) FROM org_memberships WHERE org_id = $1 AND org_api_key_id = $2),
		   (SELECT count(*)
		    FROM project_memberships pm
		    JOIN org_memberships om ON om.org_id = pm.org_id AND om.id = pm.org_membership_id
		    WHERE om.org_id = $1 AND om.org_api_key_id = $2)`,
		testOrgID,
		created.Record.ID,
	).Scan(&orgMembershipRows, &projectMembershipRows), "count key memberships after revoke")
	require.Equal(t, 0, orgMembershipRows, "key memberships after revoke")
	require.Equal(t, 0, projectMembershipRows, "key memberships after revoke")
	_, err = store.Identity().AuthenticateOrgAPIKey(ctx, created.Token)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected revoked key to fail authentication")
	assertOrgAllowed(t, ctx, store, principal, identitystore.OrgActionRead, false)

	again, err := store.Identity().RevokeOrgAPIKey(ctx, testOrgID, created.Record.ID, identitystore.PrincipalRecord{})
	require.NoError(t, err, "revoke org api key again")
	if again.RevokedAt == nil || !again.RevokedAt.Equal(*revoked.RevokedAt) {
		t.Fatalf("expected idempotent revoke to keep original revoked_at, got %+v", again)
	}
	_, err = store.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID: testOrgID,
		KeyID: created.Record.ID,
		Name:  "Zombie key",
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected update of revoked key to conflict")

	reused, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: creator.ID,
		Name:            "Deploy key",
		OrgRole:         authz.OrgRoleMember,
	})
	require.NoError(t, err, "reuse revoked key name")

	page, err := store.Identity().ListOrgAPIKeysForOrg(ctx, identitystore.ListOrgAPIKeysInput{OrgID: testOrgID, Limit: 1})
	require.NoError(t, err, "list org api keys")
	if len(page.Keys) != 1 || !page.HasMore || page.Keys[0].ID != reused.Record.ID {
		t.Fatalf("unexpected first page: %+v", page)
	}
	rest, err := store.Identity().ListOrgAPIKeysForOrg(ctx, identitystore.ListOrgAPIKeysInput{
		OrgID: testOrgID,
		Limit: 10,
		After: listing.KeysetCursor{Set: true, CreatedAt: page.Keys[0].CreatedAt, ID: page.Keys[0].ID},
	})
	require.NoError(t, err, "list org api keys page two")
	if len(rest.Keys) != 1 || rest.HasMore || rest.Keys[0].ID != created.Record.ID ||
		rest.Keys[0].RevokedAt == nil || rest.Keys[0].OrgRole != "" {
		t.Fatalf("unexpected second page: %+v", rest)
	}
}

func TestDeleteOrganizationDeletesOrgAPIKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	seedDefaultProject(t, ctx, store)

	owner := mustCreateIdentityUser(t, ctx, store, "org-key-delete-owner@example.com", "Org Key Delete Owner")
	created, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: owner.ID, Name: "Doomed Key Org", IdempotencyKey: "doomed-key-org"})
	require.NoError(t, err, "create org for user")
	key, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           created.Org.ID,
		CreatedByUserID: owner.ID,
		Name:            "Doomed key",
		OrgRole:         authz.OrgRoleMember,
	})
	require.NoError(t, err, "create org api key")
	_, err = store.Identity().AuthenticateOrgAPIKey(ctx, key.Token)
	require.NoError(t, err, "authenticate org api key before org deletion")

	_, err = store.Organizations().DeleteOrganization(ctx, created.Org.ID, userPrincipal(owner.ID))
	require.NoError(t, err, "delete organization")

	_, err = store.Identity().AuthenticateOrgAPIKey(ctx, key.Token)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "authenticate org api key after org deletion error")
	var keyRows, membershipRows int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT
		   (SELECT count(*) FROM org_api_keys WHERE org_id = $1),
		   (SELECT count(*) FROM org_memberships WHERE org_id = $1 AND org_api_key_id IS NOT NULL)`,
		created.Org.ID,
	).Scan(&keyRows, &membershipRows), "count org api key rows after org deletion")
	require.Equal(t, 0, keyRows, "org api key rows after org deletion")
	require.Equal(t, 0, membershipRows, "org api key rows after org deletion")
}

func TestOrgAPIKeyLaunchesAgentsAndChangesConfigs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	seedDefaultProject(t, ctx, store)

	creator := mustCreateIdentityUser(t, ctx, store, "key-launch-admin@example.com", "Key Launch Admin")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: creator.ID, Role: "admin"})
	require.NoError(t, err, "add creator org membership")
	key, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: creator.ID,
		Name:            "Launcher key",
		OrgRole:         authz.OrgRoleMember,
	})
	require.NoError(t, err, "create org api key")
	_, err = store.Identity().SetOrgAPIKeyProjectRole(ctx, identitystore.OrgAPIKeyProjectRoleInput{
		OrgID:     testOrgID,
		KeyID:     key.Record.ID,
		ProjectID: testProjectID,
		Role:      "admin",
	})
	require.NoError(t, err, "grant key project role")

	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "org-key-launch", "Org Key Launch Agent", `
instruction: Launched by an org API key.
model:
  provider_config: openai-prod
  name: gpt-test
`)
	keyPrincipal := identitystore.PrincipalRecord{
		Type:        identitystore.PrincipalTypeOrgAPIKey,
		ID:          key.Record.ID,
		OrgID:       testOrgID,
		OrgAPIKeyID: key.Record.ID,
	}
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     keyPrincipal,
		Message:        "start work",
		IdempotencyKey: "idem-org-key-launch",
	})
	require.NoError(t, err, "launch agent as org api key")
	publicKeyID, err := publicid.Encode(publicid.KindOrgAPIKey, key.Record.ID)
	require.NoError(t, err, "encode key actor id")
	var actorDisplayName string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT display_name
		FROM actors
		WHERE project_id = $1 AND provider = 'omnara' AND provider_user_id = $2
	`, testProjectID, publicKeyID).Scan(&actorDisplayName), "load key launch actor")
	require.Equal(t, "Launcher key", actorDisplayName, "key actor display name")

	updated := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Updated by an org API key.
model:
  provider_config: openai-prod
  name: gpt-test
`)
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(updated),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeOrgAPIKey,
		ActorID:                key.Record.ID,
		Reason:                 "api",
		IdempotencyKey:         "idem-org-key-config-change",
	})
	require.NoError(t, err, "change agent config as org api key")
}
