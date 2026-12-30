//go:build integration

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/authn"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

const testDeviceOAuthClientID = "test-device-client"

func TestCanonicalBearerCredentialsPersistOnlyFullTokenDigests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	seedDefaultProject(t, ctx, store)

	user := mustCreateIdentityUser(t, ctx, store, "canonical-tokens@example.com", "Canonical Tokens")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "admin"})
	require.NoError(t, err, "add token creator membership")
	pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "canonical PAT"})
	require.NoError(t, err, "create personal access token")
	orgKey, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID:           testOrgID,
		CreatedByUserID: user.ID,
		Name:            "canonical org key",
		OrgRole:         "member",
	})
	require.NoError(t, err, "create organization API key")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Canonical Token Machine",
		IdempotencyKey: "canonical-token-machine",
	})
	require.NoError(t, err, "create BYO machine")
	daemon, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: machine.ID,
		Name:      "canonical daemon token",
	})
	require.NoError(t, err, "create daemon token")

	for _, credential := range []struct {
		name  string
		token string
		kind  bearertoken.Kind
	}{
		{name: "personal", token: pat.Token, kind: bearertoken.KindPersonalAccess},
		{name: "organization", token: orgKey.Token, kind: bearertoken.KindOrganization},
		{name: "daemon", token: daemon.Token, kind: bearertoken.KindDaemon},
	} {
		require.NoError(t, bearertoken.Validate(credential.token, credential.kind), "validate %s token", credential.name)
	}
	for name, managementID := range map[string]string{
		"personal":     pat.Record.TokenID,
		"organization": orgKey.Record.TokenID,
	} {
		require.NotEmpty(t, managementID, "%s", name)
		require.NotContains(t, map[string]string{"personal": pat.Token, "organization": orgKey.Token}[name], managementID,
			"%s", name)
	}

	assertStoredToken := func(table string, id uuid.UUID, token, recordTokenID string) {
		t.Helper()
		var tokenHash string
		if recordTokenID == "" {
			require.NoError(t, pool.QueryRow(ctx, `SELECT token_hash FROM `+table+` WHERE id = $1`, id).Scan(&tokenHash),
				"load %s token hash", table)
		} else {
			var tokenID string
			require.NoError(t, pool.QueryRow(ctx, `SELECT token_id, token_hash FROM `+table+` WHERE id = $1`,
				id).Scan(&tokenID, &tokenHash), "load %s token fields", table)
			require.Equal(t, recordTokenID, tokenID, "%s", table)
		}
		digest := sha256.Sum256([]byte(token))
		wantHash := hex.EncodeToString(digest[:])
		if tokenHash != wantHash || tokenHash == token || len(tokenHash) != 64 {
			t.Fatalf("%s stored token hash = %q, want SHA-256 %q", table, tokenHash, wantHash)
		}
	}
	assertStoredToken("personal_access_tokens", pat.Record.ID, pat.Token, pat.Record.TokenID)
	assertStoredToken("org_api_keys", orgKey.Record.ID, orgKey.Token, orgKey.Record.TokenID)
	assertStoredToken("machine_daemon_tokens", daemon.Record.ID, daemon.Token, "")

	pool.Close()
	if _, err := store.Identity().AuthenticatePersonalAccessToken(ctx,
		pat.Token); err == nil || errors.Is(err, storeerr.ErrUnauthorized) {
		t.Fatalf("valid PAT against closed pool error = %v, want storage error", err)
	}
	for name, authenticate := range map[string]func() error{
		"corrupt PAT checksum": func() error {
			_, err := store.Identity().AuthenticatePersonalAccessToken(ctx, corruptBearerChecksum(pat.Token))
			return err
		},
		"corrupt org checksum": func() error {
			_, err := store.Identity().AuthenticateOrgAPIKey(ctx, corruptBearerChecksum(orgKey.Token))
			return err
		},
		"corrupt daemon checksum": func() error {
			_, err := store.Execution().AuthenticateMachineDaemonToken(ctx, corruptBearerChecksum(daemon.Token))
			return err
		},
	} {
		require.ErrorIs(t, authenticate(), storeerr.ErrUnauthorized, "%s", name)
	}
	for name, authenticate := range map[string]func() error{
		"org token as PAT": func() error {
			_, err := store.Identity().AuthenticatePersonalAccessToken(ctx, orgKey.Token)
			return err
		},
		"daemon token as org key": func() error {
			_, err := store.Identity().AuthenticateOrgAPIKey(ctx, daemon.Token)
			return err
		},
		"PAT as daemon token": func() error {
			_, err := store.Execution().AuthenticateMachineDaemonToken(ctx, pat.Token)
			return err
		},
		"legacy PAT": func() error {
			_, err := store.Identity().AuthenticatePersonalAccessToken(ctx, "omnara_pat_old_secret")
			return err
		},
		"legacy org key": func() error {
			_, err := store.Identity().AuthenticateOrgAPIKey(ctx, "omnara_org_old_secret")
			return err
		},
		"legacy daemon token": func() error {
			_, err := store.Execution().AuthenticateMachineDaemonToken(ctx, "omnara_daemon_old")
			return err
		},
	} {
		require.ErrorIs(t, authenticate(), storeerr.ErrUnauthorized, "%s", name)
	}
}

func corruptBearerChecksum(token string) string {
	replacement := byte('0')
	if token[len(token)-1] == replacement {
		replacement = '1'
	}
	return token[:len(token)-1] + string(replacement)
}

func TestProjectAuthorizationAndPersonalAccessTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	viewer := mustCreateIdentityUser(t, ctx, store, "viewer@example.com", "Viewer")
	developer := mustCreateIdentityUser(t, ctx, store, "developer@example.com", "Developer")
	orgAdmin := mustCreateIdentityUser(t, ctx, store, "org-admin@example.com", "Org Admin")
	orgOwner := mustCreateIdentityUser(t, ctx, store, "org-owner@example.com", "Org Owner")
	operator := mustCreateIdentityUser(t, ctx, store, "operator@example.com", "Operator")
	outsider := mustCreateIdentityUser(t, ctx, store, "outsider@example.com", "Outsider")

	for _, membership := range []identitystore.AddProjectMembershipInput{
		{OrgID: testOrgID, ProjectID: testProjectID, UserID: viewer.ID, Role: "viewer"},
		{OrgID: testOrgID, ProjectID: testProjectID, UserID: developer.ID, Role: "developer"},
		{OrgID: testOrgID, ProjectID: testProjectID, UserID: operator.ID, Role: "operator"},
	} {
		_, err := store.Identity().AddOrgMembership(ctx,
			identitystore.AddOrgMembershipInput{OrgID: membership.OrgID, UserID: membership.UserID, Role: "member"})
		require.NoError(t, err, "add org membership %s", membership.UserID)
		_, err = store.Identity().AddProjectMembership(ctx, membership)
		require.NoError(t, err, "add project membership %s", membership.UserID)
	}
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: orgAdmin.ID, Role: "admin"})
	require.NoError(t, err, "add org membership")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: orgOwner.ID, Role: "owner"})
	require.NoError(t, err, "add org owner membership")
	developerToken, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: developer.ID, Name: "Developer token"})
	require.NoError(t, err, "create pat")
	principal, err := store.Identity().AuthenticatePersonalAccessToken(ctx, developerToken.Token)
	require.NoError(t, err, "authenticate pat")
	require.Equal(t, identitystore.PrincipalTypeUser, principal.Type, "unexpected principal: %+v", principal)
	require.Equal(t, developer.ID, principal.ID, "unexpected principal: %+v", principal)
	require.Equal(t, developerToken.Record.ID, principal.PersonalAccessTokenID, "unexpected principal: %+v", principal)
	require.Equal(t, uuid.Nil, principal.OrgID, "unexpected principal: %+v", principal)
	_, err = store.Identity().AuthenticatePersonalAccessToken(ctx, "missing-token")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected unauthorized for missing token")

	assertProjectAllowed(t, ctx, store, userPrincipal(viewer.ID), identitystore.ProjectActionRead, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(viewer.ID), identitystore.ProjectActionManage, false)
	assertProjectAllowed(t, ctx, store, userPrincipal(developer.ID), identitystore.ProjectActionManage, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(developer.ID), identitystore.AgentActionOperate, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(operator.ID), identitystore.AgentActionOperate, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(operator.ID), identitystore.ProjectActionManage, false)
	assertProjectAllowed(t, ctx, store, userPrincipal(orgAdmin.ID), identitystore.ProjectActionAccessManage, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(orgOwner.ID), identitystore.ProjectActionAccessManage, true)
	assertProjectAllowed(t, ctx, store, userPrincipal(outsider.ID), identitystore.ProjectActionRead, false)
	assertOrgAllowed(t, ctx, store, userPrincipal(orgAdmin.ID), identitystore.OrgActionManage, true)
	assertOrgAllowed(t, ctx, store, userPrincipal(orgOwner.ID), identitystore.OrgActionManage, true)
	assertOrgAllowed(t, ctx, store, userPrincipal(developer.ID), identitystore.OrgActionManage, false)
	assertOrgAllowed(t, ctx, store, userPrincipal(viewer.ID), identitystore.OrgActionManage, false)
	assertOrgAllowed(t, ctx, store, userPrincipal(outsider.ID), identitystore.OrgActionManage, false)
	assertOrgAllowed(t, ctx, store, userPrincipal(orgOwner.ID), identitystore.OrgActionOwn, true)
	assertOrgAllowed(t, ctx, store, userPrincipal(orgAdmin.ID), identitystore.OrgActionOwn, false)
	assertOrgAllowed(t, ctx, store, userPrincipal(developer.ID), identitystore.OrgActionOwn, false)
	allowed, err := store.Identity().AuthorizeProject(ctx, identitystore.AuthorizeProjectInput{
		Principal: userPrincipal(orgAdmin.ID),
		OrgID:     testOrgID,
		ProjectID: testID("missing-project"),
		Action:    identitystore.ProjectActionRead,
	})
	require.NoError(t, err, "authorize missing project")
	require.False(t, allowed, "org admin must not authorize nonexistent project")
	noGrantMember := mustCreateIdentityUser(t, ctx, store, "member-nogrant@example.com", "Member No Grant")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: noGrantMember.ID, Role: "member"})
	require.NoError(t, err, "add no-grant org member")
	assertProjectAllowed(t, ctx, store, userPrincipal(noGrantMember.ID), identitystore.ProjectActionRead, false)
	for _, column := range []string{"id", "org_id"} {
		_, err := pool.Exec(ctx, fmt.Sprintf("UPDATE projects SET %s = $1 WHERE org_id = $2 AND id = $3", column),
			testID("changed-project-"+column), testOrgID, testProjectID)
		require.True(t, isPgCode(err, "25006"), "update project %s error = %v, want SQLSTATE 25006", column, err)
	}
	_, err = pool.Exec(
		ctx,
		`UPDATE projects SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
		 WHERE org_id = $1 AND id = $2`,
		testOrgID,
		testProjectID,
	)
	require.NoError(t, err, "soft-delete project for authorization check")
	assertProjectAllowed(t, ctx, store, userPrincipal(viewer.ID), identitystore.ProjectActionRead, false)
	assertProjectAllowed(t, ctx, store, userPrincipal(orgAdmin.ID), identitystore.ProjectActionRead, false)
	inactiveOrgOwner := mustCreateIdentityUser(t, ctx, store, "inactive-org-owner@example.com", "Inactive Org Owner")
	inactiveOrg, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: inactiveOrgOwner.ID, Name: "Inactive Org", IdempotencyKey: "inactive-org",
	})
	require.NoError(t, err, "create organization for inactive-parent authorization check")
	_, err = pool.Exec(
		ctx,
		`UPDATE orgs SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
		 WHERE id = $1`,
		inactiveOrg.Org.ID,
	)
	require.NoError(t, err, "soft-delete organization for authorization check")
	allowed, err = store.Identity().AuthorizeProject(ctx, identitystore.AuthorizeProjectInput{
		Principal: userPrincipal(inactiveOrgOwner.ID),
		OrgID:     inactiveOrg.Org.ID,
		ProjectID: inactiveOrg.Project.ID,
		Action:    identitystore.ProjectActionRead,
	})
	require.NoError(t, err, "authorize project in deleted organization")
	require.False(t, allowed, "project authorization must not survive organization deletion")
}

func TestCreateOrgForUserCreatesOwnerAndDefaultProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "owner@example.com", "Owner")

	created, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: user.ID, Name: "Owner Org", IdempotencyKey: "owner-org"})
	require.NoError(t, err, "create org for user")
	require.True(t, created.Created, "unexpected created org record: %+v", created)
	require.Equal(t, "owner", created.Membership.Role, "unexpected created org record: %+v", created)
	storedOrg, err := store.Identity().GetOrg(ctx, created.Org.ID)
	require.NoError(t, err, "stored organization = %+v", storedOrg)
	require.Equal(t, created.Org.ID, storedOrg.ID, "stored organization = %+v", storedOrg)
	replayed, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: user.ID, Name: "Owner Org", IdempotencyKey: "owner-org"})
	require.NoError(t, err, "replay org for user")
	if replayed.Created || replayed.Org.ID != created.Org.ID || replayed.Project.ID != created.Project.ID {
		t.Fatalf("unexpected replay: %+v", replayed)
	}
	preflight, found, err := store.Identity().GetOrgCreationReplay(ctx, identitystore.GetOrgCreationReplayInput{
		UserID: user.ID, IdempotencyKey: "owner-org",
	})
	if err != nil || !found || preflight.Org.ID != created.Org.ID {
		t.Fatalf("organization replay preflight = %+v found=%v err=%v", preflight, found, err)
	}
	secondOwner := mustCreateIdentityUser(t, ctx, store, "second-owner@example.com", "Second Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: created.Org.ID, UserID: secondOwner.ID, Role: "owner"})
	require.NoError(t, err, "add second owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: created.Org.ID, UserID: user.ID, Role: "member"})
	require.NoError(t, err, "demote bootstrap owner")
	allowed, err := store.Identity().AuthorizeProject(ctx, identitystore.AuthorizeProjectInput{
		Principal: userPrincipal(user.ID),
		OrgID:     created.Org.ID,
		ProjectID: created.Project.ID,
		Action:    identitystore.ProjectActionAccessManage,
	})
	require.NoError(t, err, "authorize bootstrap project creator")
	require.True(t, allowed, "expected bootstrap project creator to keep explicit project admin after org demotion")
	other := mustCreateIdentityUser(t, ctx, store, "other-owner@example.com", "Other")
	otherCreated, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: other.ID, Name: "Other Org", IdempotencyKey: "owner-org"})
	require.NoError(t, err, "create same idempotency key for different user")
	require.NotEqual(t, created.Org.ID, otherCreated.Org.ID, "expected idempotency keys to be scoped by user")
}

func TestCreateOrgForUserRejectsDefaultPoolSecretEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateIdentityUser(t, ctx, store, "default-pool-secret@example.com", "Cluster Pool Secret")
	missingSecretID := testID("default-pool-missing-secret").String()
	_, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Secret Pool Org",
		IdempotencyKey: "default-pool-secret-org",
		DefaultMachinePools: []executionstore.DefaultMachinePoolTemplate{
			defaultMachinePoolTemplateWithDefaultMachineForTest(executionstore.DefaultMachinePoolTemplate{
				Name:               "hosted-pool-secret",
				Provider:           "unikraft",
				DefaultCwd:         "/workspace",
				ProviderConfig:     json.RawMessage(`{}`),
				ProviderAuthEnvVar: "HOSTED_POOL_SECRET_TOKEN",
				MaxTotalMachines:   1,
				MaxTotalCPU:        new(1),
				MaxTotalMemoryMB:   new(1024),
				MaxMachineCPU:      new(1),
				MaxMachineMemoryMB: new(1024),
			}, storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineSecretEnv:       json.RawMessage(`{"API_TOKEN":"` + missingSecretID + `"}`),
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"registry.example.com/agent:latest","metro":"sfo"}`),
			}),
		},
	})
	require.Error(t, err, "create org with secret_env default pool")
	require.Contains(t, err.Error(), "secret is not found or not org-owned", "create org with secret_env default pool")
}

func TestCreateOrgForUserCreatesDefaultMachinePool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defaultPools := []executionstore.DefaultMachinePoolTemplate{
		defaultMachinePoolTemplateWithDefaultMachineForTest(executionstore.DefaultMachinePoolTemplate{
			Name:                     "hosted-pool",
			Description:              "Cluster pool",
			Provider:                 "unikraft",
			DefaultCwd:               "/workspace",
			ProviderConfig:           json.RawMessage(`{"api_base_url":"https://api.kraft.cloud"}`),
			ProviderAuthEnvVar:       "HOSTED_POOL_TOKEN",
			RuntimeProtectionEnabled: true,
			MaxTotalMachines:         5,
			MaxTotalCPU:              new(5),
			MaxTotalMemoryMB:         new(5120),
			MaxMachineCPU:            new(1),
			MaxMachineMemoryMB:       new(1024),
			Metadata:                 resourcemeta.Metadata{"source": "test"},
		}, storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"registry.example.com/agent:latest","metro":"sfo"}`),
		}),
		defaultMachinePoolTemplateWithDefaultMachineForTest(executionstore.DefaultMachinePoolTemplate{
			Name:               "hosted-pool-large",
			Description:        "Large cluster pool",
			Provider:           "unikraft",
			DefaultCwd:         "/workspace",
			ProviderConfig:     json.RawMessage(`{"api_base_url":"https://api.kraft.cloud"}`),
			ProviderAuthEnvVar: "HOSTED_POOL_LARGE_TOKEN",
			MaxTotalMachines:   3,
			MaxTotalCPU:        new(6),
			MaxTotalMemoryMB:   new(6144),
			MaxMachineCPU:      new(2),
			MaxMachineMemoryMB: new(2048),
			Metadata:           resourcemeta.Metadata{"source": "test"},
		}, storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             2,
			DefaultMachineMemoryMB:        2048,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"registry.example.com/agent:latest","metro":"iad"}`),
		}),
	}
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateIdentityUser(t, ctx, store, "default-pool-owner@example.com", "Cluster Pool Owner")

	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:              user.ID,
		Name:                "Cluster Pool Org",
		IdempotencyKey:      "default-pool-org",
		DefaultMachinePools: defaultPools,
	})
	require.NoError(t, err, "create org for user")
	for _, defaultPool := range defaultPools {
		poolRecord, err := testQueries(store).GetMachinePoolByName(ctx,
			dbsqlc.GetMachinePoolByNameParams{OrgID: created.Org.ID, Name: defaultPool.Name})
		require.NoError(t, err, "get default machine pool %q", defaultPool.Name)
		if poolRecord.Name != defaultPool.Name || poolRecord.ManagementKind != string(management.Cluster) ||
			poolRecord.Provider != "unikraft" ||
			poolRecord.RuntimeProtectionEnabled != defaultPool.RuntimeProtectionEnabled {
			t.Fatalf("unexpected default pool: %+v", poolRecord)
		}
		assertDecodedJSONEqual(t, poolRecord.ProviderConfig, string(defaultPool.ProviderConfig))
		grant, err := testQueries(store).GetActiveProjectMachinePoolGrantForMachinePool(
			ctx,
			dbsqlc.GetActiveProjectMachinePoolGrantForMachinePoolParams{
				ProjectID:     created.Project.ID,
				MachinePoolID: poolRecord.ID,
			},
		)
		require.NoError(t, err, "get default project machine pool grant for %q", defaultPool.Name)
		require.Empty(t, grant.IdempotencyKey, "unexpected default project machine pool grant: %+v", grant)
		assertDecodedJSONEqual(t, grant.Metadata, `{}`)
	}
	createdProject, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          created.Org.ID,
		Creator:        userPrincipal(user.ID),
		Name:           "Manual Project",
		IdempotencyKey: "manual-project",
	})
	require.NoError(t, err, "create manual project")
	var manualProjectGrantCount int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*)::int FROM project_machine_pool_grants pool_grant JOIN machine_pools pool ON pool.org_id = pool_grant.org_id AND pool.id = pool_grant.machine_pool_id WHERE pool_grant.project_id = $1 AND pool.management_kind = 'cluster'`,
		createdProject.ID,
	).
		Scan(&manualProjectGrantCount); err != nil {
		t.Fatalf("count manual project default pool grants: %v", err)
	}
	require.Equal(t, 0, manualProjectGrantCount, "manual project default pool grants")
}

func TestCreateOrgForUserAllowsZeroCapClusterPool(t *testing.T) {
	t.Setenv("TEST_ZERO_CAP_POOL_TOKEN", "blaxel-test-token")
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateIdentityUser(t, ctx, store, "zero-cap-owner@example.com", "Zero Cap Owner")

	memoryFloorMB := 128
	zeroMemoryMB := 0
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Zero Cap Org",
		IdempotencyKey: "zero-cap-org",
		DefaultMachinePools: []executionstore.DefaultMachinePoolTemplate{{
			Name:                          "hosted-default-pool",
			Provider:                      "blaxel",
			ProviderAuthEnvVar:            "TEST_ZERO_CAP_POOL_TOKEN",
			DefaultMachineMemoryMB:        &memoryFloorMB,
			DefaultMachineEnv:             json.RawMessage(`{}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"blaxel/base-image:latest","region":"us-pdx-1"}`),
			ProviderConfig:                json.RawMessage(`{"workspace":"omnara"}`),
			MaxTotalMachines:              0,
			MaxTotalMemoryMB:              &zeroMemoryMB,
			MaxMachineMemoryMB:            &memoryFloorMB,
		}},
	})
	require.NoError(t, err, "create org with zero-cap pool")
	assertClusterPoolCaps(t, ctx, pool, created.Org.ID, 0, 0)

	_, err = pool.Exec(ctx, `
		UPDATE machine_pools
		SET max_total_machines = 8, max_total_memory_mb = 1024, updated_at = now()
		WHERE org_id = $1 AND management_kind = 'cluster' AND deleted_at IS NULL
	`, created.Org.ID)
	require.NoError(t, err, "raise cluster pool caps")
	assertClusterPoolCaps(t, ctx, pool, created.Org.ID, 8, 1024)
}

func assertClusterPoolCaps(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	orgID uuid.UUID,
	wantMachines, wantMemoryMB int32,
) {
	t.Helper()
	var maxMachines int32
	var maxMemoryMB *int32
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT max_total_machines, max_total_memory_mb
		FROM machine_pools
		WHERE org_id = $1
		  AND management_kind = 'cluster'
		  AND deleted_at IS NULL
	`, orgID).Scan(&maxMachines, &maxMemoryMB), "read cluster pool caps")
	require.Equal(t, wantMachines, maxMachines, "cluster pool caps machines")
	require.NotNil(t, maxMemoryMB, "cluster pool caps machines")
	require.Equal(t, wantMemoryMB, *maxMemoryMB, "cluster pool caps machines")
}

func TestDefaultModelProviderProvisioningCreatesClusterManagedResourcesAtomically(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()

	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "default-model-provider-owner@example.com",
		"Default Model Provider Owner")
	template := modelstore.DefaultModelProviderTemplate{
		Provisioner:          "openrouter",
		Name:                 "omnara-openrouter",
		CredentialSecretName: "omnara-openrouter-key",
		APIFormat:            modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:           modelprotocol.APIVariantOpenRouter,
		BaseURL:              "https://openrouter.ai/api/v1",
		EndpointPath:         "/chat/completions",
		AuthKind:             modelstore.ModelProviderAuthKindBearerToken,
		Models: []modelstore.DefaultConfiguredModelTemplate{{
			Name:                "claude-sonnet-4.5",
			ProviderModelSlug:   "anthropic/claude-sonnet-4.5",
			ContextWindowTokens: 200000,
			MaxOutputTokens:     new(64000),
			SupportsReasoning:   true,
			InputModalities:     []string{"text", "image"},
			OutputModalities:    []string{"text"},
		}},
	}
	orgID := uuid.New()
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		OrgID:                         orgID,
		UserID:                        user.ID,
		Name:                          "Cluster Model Provider Org",
		IdempotencyKey:                "cluster-model-provider-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create org for user")
	if _, err := store.Models().GetModelProviderConfigByName(ctx, created.Org.ID,
		template.Name); !storeerr.IsNotFound(err) {
		t.Fatalf("get provider before post-commit provisioning error = %v, want not found", err)
	}
	mustCompleteDefaultModelProviderProvisioning(t, ctx, store, created.Org.ID, template, "sk-openrouter-org")
	provider, err := store.Models().GetModelProviderConfigByName(ctx, created.Org.ID, template.Name)
	require.NoError(t, err, "get default model provider")
	require.Equal(t, management.Cluster, provider.ManagementKind, "unexpected default model provider: %+v", provider)
	credential, err := store.Secrets().GetSecret(ctx, created.Org.ID, provider.CredentialSecretID)
	require.NoError(t, err, "get default model provider credential")
	if credential.ManagementKind != management.Cluster || credential.OwnerKind != secretstore.SecretOwnerOrg {
		t.Fatalf("unexpected default model provider credential: %+v", credential)
	}
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "tenant-provider-with-cluster-secret",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "tenant provider with cluster credential error")
	_, err = store.Execution().CreateMachinePool(
		ctx,
		storagefixture.CompleteMachinePoolInput(executionstore.CreateMachinePoolInput{
			OrgID:                created.Org.ID,
			Name:                 "tenant-pool-with-cluster-secret",
			Provider:             "unikraft",
			ProviderAuthSecretID: credential.ID,
			MaxTotalMachines:     1,
		}),
	)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "tenant machine pool with cluster credential error")
	tenantCredential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     created.Org.ID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "tenant-machine-provider-auth",
		Material:  secrets.GenericMaterial{Value: "tenant-token"},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create tenant machine provider credential")
	_, err = store.Execution().CreateMachinePool(
		ctx,
		storagefixture.CompleteMachinePoolInput(executionstore.CreateMachinePoolInput{
			OrgID:                   created.Org.ID,
			Name:                    "tenant-pool-with-cluster-env-secret",
			Provider:                "unikraft",
			ProviderAuthSecretID:    tenantCredential.ID,
			DefaultMachineSecretEnv: mustTestRawJSON(t, map[string]string{"OPENROUTER_API_KEY": credential.ID.String()}),
			MaxTotalMachines:        1,
		}),
	)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "tenant machine environment with cluster credential error")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "tenant-provider-with-cluster-header-secret",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: tenantCredential.ID,
		SecretHeaders:      mustTestRawJSON(t, map[string]string{"X-Gateway-Key": credential.ID.String()}),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "tenant provider with cluster header secret error")
	payload, err := store.Secrets().ReadOrgOwnedSecretPayload(ctx, secretstore.ReadOrgOwnedSecretPayloadInput{
		OrgID:          created.Org.ID,
		SecretID:       credential.ID,
		ManagementKind: management.Cluster,
		Kind:           secretstore.SecretKindGeneric,
	})
	require.NoError(t, err, "read default model provider credential")
	require.Equal(t, "sk-openrouter-org", payload.Payload[secrets.KeyValue], "credential value")
	models, err := store.Models().ListConfiguredModels(ctx, modelstore.ListConfiguredModelsInput{
		OrgID: created.Org.ID, ProviderConfigID: provider.ID, Limit: 10,
	})
	require.NoError(t, err, "list default configured models")
	require.Len(t, models.Models, 1, "unexpected default configured models")
	require.Equal(t, template.Models[0].Name, models.Models[0].Name, "unexpected default configured models")
	require.Equal(t, management.Cluster, models.Models[0].ManagementKind, "unexpected default configured models")
	_, err = store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, created.Org.ID, created.Project.ID,
		models.Models[0].ID)
	require.NoError(t, err, "get default project model grant")
	_, err = store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
		OrgID: created.Org.ID, ID: provider.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "patch cluster-managed provider error")
	_, err = store.Models().DeleteModelProviderConfig(ctx, created.Org.ID, provider.ID)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "archive cluster-managed provider error")
	tenantModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: provider.ID,
		Name:                  "tenant-added-model",
		ProviderModelSlug:     "example/model",
		ContextWindowTokens:   8192,
		MaxOutputTokens:       new(1024),
	})
	require.NoError(t, err, "create tenant model under cluster-managed provider")
	require.Equal(t, management.Tenant, tenantModel.ManagementKind, "tenant model management kind")
	tenantModelName := "tenant-renamed-model"
	tenantModel, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID: created.Org.ID, ModelProviderConfigID: provider.ID, ID: tenantModel.ID, Name: &tenantModelName,
	})
	if err != nil || tenantModel.Name != tenantModelName {
		t.Fatalf("patch tenant model under cluster-managed provider = %+v, %v", tenantModel, err)
	}
	_, err = store.Models().DeleteConfiguredModel(ctx, created.Org.ID, tenantModel.ID)
	require.NoError(t, err, "delete tenant model under cluster-managed provider")
	_, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID: created.Org.ID, ModelProviderConfigID: provider.ID, ID: models.Models[0].ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "patch cluster-managed configured model error")
	_, err = store.Models().DeleteConfiguredModel(ctx, created.Org.ID, models.Models[0].ID)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "archive cluster-managed configured model error")
	_, err = store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID: created.Org.ID, SecretID: credential.ID, Name: credential.Name,
		Metadata: resourcemeta.Metadata{}, Actor: userPrincipal(user.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "update cluster-managed secret error")
	_, _, err = store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID: created.Org.ID, SecretID: credential.ID,
		Material: secrets.GenericMaterial{Value: "sk-replacement"}, Actor: userPrincipal(user.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "rotate cluster-managed secret error")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID: created.Org.ID, SecretID: credential.ID, TargetProjectID: created.Project.ID,
		Actor: userPrincipal(user.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "grant cluster-managed secret error")
	_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
		OrgID: created.Org.ID, SecretID: credential.ID, Actor: userPrincipal(user.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "delete cluster-managed secret error")

	replayed, found, err := store.Identity().GetOrgCreationReplay(ctx, identitystore.GetOrgCreationReplayInput{
		UserID:         user.ID,
		IdempotencyKey: "cluster-model-provider-org",
	})
	require.NoError(t, err, "load completed org replay")
	require.True(t, found, "completed cluster model-provider org was not replayable")
	require.Equal(t, created.Org.ID, replayed.Org.ID, "replayed org id")
	var providerCount int
	require.NoError(t, pool.QueryRow(ctx, `
			SELECT count(*)::int
			FROM model_provider_configs
			WHERE org_id = $1 AND management_kind = 'cluster' AND name = $2
		`, created.Org.ID, template.Name).Scan(&providerCount), "count default model providers")
	require.Equal(t, 1, providerCount, "default model provider count after replay")
}

func TestConflictingProviderSupersedesDefaultProviderProvisioning(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	store := newSecretIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "default-model-provider-rollback@example.com", "Rollback Owner")
	orgID, err := uuid.NewV7()
	require.NoError(t, err, "generate org id")
	baseTemplate := modelstore.DefaultModelProviderTemplate{
		Provisioner:          "openrouter",
		Name:                 "provider-one",
		CredentialSecretName: "shared-cluster-credential",
		APIFormat:            modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:           modelprotocol.APIVariantOpenRouter,
		BaseURL:              "https://openrouter.ai/api/v1",
		AuthKind:             modelstore.ModelProviderAuthKindBearerToken,
		Models: []modelstore.DefaultConfiguredModelTemplate{{
			Name: "model-one", ProviderModelSlug: "example/model-one",
			ContextWindowTokens: 8192, MaxOutputTokens: new(1024),
		}},
	}
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		OrgID:                         orgID,
		UserID:                        user.ID,
		Name:                          "Durable Provider Org",
		IdempotencyKey:                "durable-default-provider",
		ProvisionDefaultModelProvider: true,
		DefaultMachinePools: []executionstore.DefaultMachinePoolTemplate{
			defaultMachinePoolTemplateWithDefaultMachineForTest(executionstore.DefaultMachinePoolTemplate{
				Name:               "rollback-cluster-pool",
				Provider:           "unikraft",
				ProviderAuthEnvVar: "ROLLBACK_CLUSTER_POOL_TOKEN",
				MaxTotalMachines:   1,
				MaxTotalCPU:        new(1),
				MaxTotalMemoryMB:   new(1024),
				MaxMachineCPU:      new(1),
				MaxMachineMemoryMB: new(1024),
			}, storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			}),
		},
	})
	require.NoError(t, err, "create organization")
	tenantCredential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: created.Org.ID, OwnerKind: secretstore.SecretOwnerOrg, Name: "tenant-provider-credential",
		Material: secrets.GenericMaterial{Value: "tenant-value"}, Actor: userPrincipal(user.ID),
	})
	require.NoError(t, err, "create tenant credential")
	tenantProvider, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID: created.Org.ID, Name: baseTemplate.Name, APIFormat: baseTemplate.APIFormat,
		BaseURL: baseTemplate.BaseURL, CredentialSecretID: tenantCredential.ID,
	})
	require.NoError(t, err, "create conflicting tenant provider")
	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
	require.NoError(t, err, "claim provisioning")
	require.True(t, found, "claim provisioning")
	require.ErrorIs(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           claim,
			Template:        baseTemplate,
			CredentialValue: "sk-one",
		},
	), orglifecycle.ErrDefaultModelProviderProvisioningSuperseded, "complete conflicting default provider error")
	if persisted, err := store.Identity().GetOrg(ctx, orgID); err != nil || persisted.ID != created.Org.ID {
		t.Fatalf("get preserved organization = %+v err=%v", persisted, err)
	}
	persistedProvider, err := store.Models().GetModelProviderConfigByName(ctx, orgID, baseTemplate.Name)
	require.NoError(t, err, "get preserved tenant provider = %+v", persistedProvider)
	require.Equal(t, tenantProvider.ID, persistedProvider.ID, "get preserved tenant provider = %+v", persistedProvider)
	var jobCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM default_model_provider_provisioning_jobs
		WHERE organization_id = $1
	`, orgID).Scan(&jobCount), "count provisioning jobs")
	require.Equal(t, 0, jobCount, "provisioning jobs after provider conflict")
}

func TestCreateOrgForUserRejectsDefaultMachinePoolNULDefaultCwd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "default-pool-nul@example.com", "Cluster Pool NUL")
	defaultPools := []executionstore.DefaultMachinePoolTemplate{
		defaultMachinePoolTemplateWithDefaultMachineForTest(executionstore.DefaultMachinePoolTemplate{
			Name:               "nul-default-pool",
			Provider:           "unikraft",
			DefaultCwd:         "/workspace\x00bad",
			ProviderConfig:     json.RawMessage(`{"api_base_url":"https://api.kraft.cloud"}`),
			MaxTotalMachines:   5,
			MaxTotalCPU:        new(5),
			MaxTotalMemoryMB:   new(5120),
			MaxMachineCPU:      new(1),
			MaxMachineMemoryMB: new(1024),
		}, storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"registry.example.com/agent:latest","metro":"sfo"}`),
		}),
	}

	_, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:              user.ID,
		Name:                "Cluster Pool NUL Org",
		IdempotencyKey:      "default-pool-nul-org",
		DefaultMachinePools: defaultPools,
	})
	require.Error(t, err, "create org for user error")
	require.Contains(t, err.Error(), "default_cwd cannot contain NUL", "create org for user error")
}

func TestUserOrgMembershipRowReusedAcrossMembershipWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	user := mustCreateIdentityUser(t, ctx, store, "membership-reuse@example.com", "Membership Reuse")
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")

	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "membership-reuse@example.com", Role: "member", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create invitation")
	_, err = store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: user.ID})
	require.NoError(t, err, "accept invitation")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "admin"})
	require.NoError(t, err, "update org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    user.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add project membership")

	var membershipID uuid.UUID
	var membershipCount int
	var role string
	require.NoError(t, pool.QueryRow(ctx, `
SELECT id, role, count(*) OVER ()
FROM org_memberships
WHERE org_id = $1 AND user_id = $2
`, testOrgID, user.ID).
		Scan(&membershipID, &role, &membershipCount), "load org membership")
	require.Equal(t, 1, membershipCount, "expected one org membership row")
	require.Equal(t, "admin", role, "org membership role")
	var projectMembershipID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT org_membership_id
FROM project_memberships
WHERE org_id = $1 AND project_id = $2 AND role = 'developer'
`, testOrgID, testProjectID).
		Scan(&projectMembershipID), "load project membership")
	require.Equal(t, membershipID, projectMembershipID, "project membership used org membership")
}

func TestCreateProjectForPrincipalRejectsNonOrgMemberCreator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	now := time.Date(2026, 4, 29, 13, 42, 0, 0, time.UTC)
	orgID := testID("project_creator_org")
	user := mustCreateIdentityUser(t, ctx, store, "non-member-creator@example.com", "Non Member")
	if _, err := pool.Exec(ctx,
		`INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Project Creator Org', $2, $2)`, orgID,
		now); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	_, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          orgID,
		Creator:        userPrincipal(user.ID),
		Name:           "Rejected Project",
		IdempotencyKey: "rejected-project",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected unauthorized for non-org-member creator, got %v", err)
	var projectCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM projects WHERE org_id = $1 AND idempotency_key = 'rejected-project'`, orgID).
		Scan(&projectCount), "count rejected projects")
	require.Equal(t, 0, projectCount, "expected rejected project insert to roll back")
}

func TestAuthorizeMachineRequiresAdminOrProjectVisibility(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	admin := mustCreateIdentityUser(t, ctx, store, "machine-admin@example.com", "Machine Admin")
	creator := mustCreateIdentityUser(t, ctx, store, "machine-current-creator@example.com", "Machine Creator")
	member := mustCreateIdentityUser(t, ctx, store, "machine-member@example.com", "Machine Member")
	removedCreator := mustCreateIdentityUser(t, ctx, store, "machine-removed-creator@example.com", "Removed Creator")
	for _, membership := range []identitystore.AddOrgMembershipInput{
		{OrgID: testOrgID, UserID: admin.ID, Role: "admin"},
		{OrgID: testOrgID, UserID: creator.ID, Role: "member"},
		{OrgID: testOrgID, UserID: member.ID, Role: "member"},
		{OrgID: testOrgID, UserID: removedCreator.ID, Role: "member"},
	} {
		_, err := store.Identity().AddOrgMembership(ctx, membership)
		require.NoError(t, err, "add machine auth org membership %s", membership.UserID)
	}
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Creator Machine",
		IdempotencyKey: "machine-auth-creator",
	})
	require.NoError(t, err, "create creator machine")
	removedMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Removed Creator Machine",
		IdempotencyKey: "machine-auth-removed",
	})
	require.NoError(t, err, "create removed creator machine")
	_, err = pool.Exec(ctx, `
		DELETE FROM org_memberships
		WHERE org_id = $1
		  AND user_id = $2
	`, testOrgID, removedCreator.ID)
	require.NoError(t, err, "remove creator org membership")

	assertMachineAllowed(t, ctx, store, userPrincipal(admin.ID), machine.ID, executionstore.MachineActionManage, true)
	assertMachineAllowed(t, ctx, store, userPrincipal(member.ID), machine.ID, executionstore.MachineActionManage, false)
	assertMachineAllowed(t, ctx, store, userPrincipal(creator.ID), machine.ID, executionstore.MachineActionManage,
		false)
	assertMachineAllowed(t, ctx, store, userPrincipal(removedCreator.ID), removedMachine.ID,
		executionstore.MachineActionRead, false)
	assertMachineAllowed(t, ctx, store, userPrincipal(admin.ID), testID("missing-machine"),
		executionstore.MachineActionRead, false)
}

func TestVisibleProjectsForUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	admin := mustCreateIdentityUser(t, ctx, store, "visible-projects-admin@example.com", "Admin")
	viewer := mustCreateIdentityUser(t, ctx, store, "visible-projects-viewer@example.com", "Viewer")
	operator := mustCreateIdentityUser(t, ctx, store, "visible-projects-operator@example.com", "Operator")
	member := mustCreateIdentityUser(t, ctx, store, "visible-projects-member@example.com", "Member")
	for _, membership := range []identitystore.AddOrgMembershipInput{
		{OrgID: testOrgID, UserID: admin.ID, Role: "admin"},
		{OrgID: testOrgID, UserID: viewer.ID, Role: "member"},
		{OrgID: testOrgID, UserID: operator.ID, Role: "member"},
		{OrgID: testOrgID, UserID: member.ID, Role: "member"},
	} {
		_, err := store.Identity().AddOrgMembership(ctx, membership)
		require.NoError(t, err, "add org membership")
	}
	privateProject, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(admin.ID),
		Name:           "Private Project",
		IdempotencyKey: "visible-private",
	})
	require.NoError(t, err, "create private project")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: privateProject.ID,
		UserID:    viewer.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add viewer project membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: privateProject.ID,
		UserID:    operator.ID,
		Role:      "operator",
	})
	require.NoError(t, err, "add operator project membership")
	adminPage, err := store.Identity().ListVisibleProjectsForPrincipal(
		ctx,
		identitystore.ListVisibleProjectsForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(admin.ID), Limit: 10},
	)
	require.NoError(t, err, "list admin visible projects")
	adminProjects := adminPage.Projects
	require.Len(t, adminProjects, 2, "admin should see every project")
	viewerPage, err := store.Identity().ListVisibleProjectsForPrincipal(
		ctx,
		identitystore.ListVisibleProjectsForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(viewer.ID), Limit: 10},
	)
	require.NoError(t, err, "list viewer visible projects")
	viewerProjects := viewerPage.Projects
	if len(viewerProjects) != 1 || viewerProjects[0].Project.ID != privateProject.ID ||
		!identitystore.ProjectRolesAllow(viewerProjects[0].Roles, identitystore.ProjectActionRead) ||
		identitystore.ProjectRolesAllow(viewerProjects[0].Roles, identitystore.ProjectActionManage) ||
		identitystore.ProjectRolesAllow(viewerProjects[0].Roles, identitystore.AgentActionOperate) {
		t.Fatalf("unexpected viewer projects: %+v", viewerProjects)
	}
	operatorPage, err := store.Identity().ListVisibleProjectsForPrincipal(
		ctx,
		identitystore.ListVisibleProjectsForPrincipalInput{
			OrgID:     testOrgID,
			Principal: userPrincipal(operator.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list operator visible projects")
	operatorProjects := operatorPage.Projects
	if len(operatorProjects) != 1 || operatorProjects[0].Project.ID != privateProject.ID ||
		!identitystore.ProjectRolesAllow(operatorProjects[0].Roles, identitystore.AgentActionOperate) ||
		identitystore.ProjectRolesAllow(operatorProjects[0].Roles, identitystore.ProjectActionAccessManage) {
		t.Fatalf("unexpected operator projects: %+v", operatorProjects)
	}
	memberPage, err := store.Identity().ListVisibleProjectsForPrincipal(
		ctx,
		identitystore.ListVisibleProjectsForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(member.ID), Limit: 10},
	)
	require.NoError(t, err, "list member visible projects")
	memberProjects := memberPage.Projects
	require.Len(t, memberProjects, 0, "member without project grant should see no projects")
}

func TestVisibleMachinesForUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 4, 29, 14, 10, 0, 0, time.UTC)
	admin := mustCreateIdentityUser(t, ctx, store, "visible-machines-admin@example.com", "Admin")
	viewer := mustCreateIdentityUser(t, ctx, store, "visible-machines-viewer@example.com", "Viewer")
	creator := mustCreateIdentityUser(t, ctx, store, "visible-machines-creator@example.com", "Creator")
	removedCreator := mustCreateIdentityUser(t, ctx, store, "visible-machines-removed@example.com", "Removed")
	noProjectAccess := mustCreateIdentityUser(t, ctx, store, "visible-machines-no-project@example.com", "No Project")
	for _, membership := range []identitystore.AddOrgMembershipInput{
		{OrgID: testOrgID, UserID: admin.ID, Role: "admin"},
		{OrgID: testOrgID, UserID: viewer.ID, Role: "member"},
		{OrgID: testOrgID, UserID: creator.ID, Role: "member"},
		{OrgID: testOrgID, UserID: removedCreator.ID, Role: "member"},
		{OrgID: testOrgID, UserID: noProjectAccess.ID, Role: "member"},
	} {
		_, err := store.Identity().AddOrgMembership(ctx, membership)
		require.NoError(t, err, "add org membership")
	}
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    viewer.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add viewer project membership")
	grantedMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Granted Machine",
		IdempotencyKey: "visible-granted",
	})
	require.NoError(t, err, "create granted machine")
	creatorMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Creator Machine",
		IdempotencyKey: "visible-creator",
	})
	require.NoError(t, err, "create creator machine")
	creatorOverlapProject, err := store.Identity().CreateProjectForPrincipal(
		ctx,
		identitystore.CreateProjectForPrincipalInput{
			OrgID:          testOrgID,
			Creator:        userPrincipal(admin.ID),
			Name:           "Creator Overlap",
			IdempotencyKey: "visible-creator-overlap",
		},
	)
	require.NoError(t, err, "create creator overlap project")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: creatorOverlapProject.ID,
		UserID:    creator.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add creator overlap project membership")
	creatorOverlapGrant, _, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      creatorOverlapProject.ID,
			MachineID:      creatorMachine.ID,
			IdempotencyKey: "visible-creator-overlap-grant",
		},
	)
	require.NoError(t, err, "create creator overlap machine grant")
	_, err = store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Removed Machine",
		IdempotencyKey: "visible-removed",
	})
	require.NoError(t, err, "create removed machine")
	grant, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      grantedMachine.ID,
		IdempotencyKey: "visible-grant",
	})
	require.NoError(t, err, "create machine grant")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Visible Pool",
				Provider:         "test.provider",
				MaxTotalMachines: 1,
			},
			storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)},
		),
	))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "visible-pool-grant",
		})

	require.NoError(t, err, "create machine pool grant")
	var poolMachineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO machines(
				org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
				lifecycle_changed_at, active_started_at,
				provider_resource_id, provider_provision_attempted_at,
				cpu, memory_mb, cwd, env, secret_env, provider_options, metadata, created_at, updated_at
			)
			VALUES ($1, $2, 'pool', 'Pool Allocation', $3, 'active',
				$4, $4,
				'pool-allocation-resource', $4,
				1, 1024, '', '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, $4, $4)
			RETURNING id
		`, testOrgID, machinePool.ID, machinePool.Provider, now).Scan(&poolMachineID), "insert pool allocation machine")
	_, err = pool.Exec(ctx, `
		INSERT INTO project_machine_grants(
			org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id,
			metadata, created_at, updated_at
		)
		VALUES ($1, $2, $3, 'pool', $4, '{}'::jsonb, $5, $5)
	`, testOrgID, testProjectID, poolMachineID, poolGrant.ID, now)
	require.NoError(t, err, "insert pool allocation grant")
	_, err = pool.Exec(ctx, `
		DELETE FROM org_memberships
		WHERE org_id = $1
		  AND user_id = $2
	`, testOrgID, removedCreator.ID)
	require.NoError(t, err, "remove creator org membership")

	adminPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(admin.ID), Limit: 10},
	)
	require.NoError(t, err, "list admin visible machines")
	adminMachines := adminPage.Machines
	require.Len(t, adminMachines, 4, "admin should see every active machine")
	adminBYOPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{
			OrgID: testOrgID, Principal: userPrincipal(admin.ID),
			Filters: executionstore.MachineListFilters{
				SourceKinds: []executionstore.MachineSourceKind{executionstore.MachineSourceKindBYO},
			}, Limit: 10,
		},
	)
	require.NoError(t, err, "list admin visible BYO machines")
	adminBYOMachines := adminBYOPage.Machines
	require.Len(t, adminBYOMachines, 3, "admin should be able to filter to BYO machines")
	adminPoolPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{
			OrgID: testOrgID, Principal: userPrincipal(admin.ID),
			Filters: executionstore.MachineListFilters{
				SourceKinds: []executionstore.MachineSourceKind{executionstore.MachineSourceKindPool},
			}, Limit: 10,
		},
	)
	require.NoError(t, err, "list admin visible pool machines")
	adminPoolMachines := adminPoolPage.Machines
	require.Len(t, adminPoolMachines, 1, "admin should be able to filter to pool machines")
	require.Equal(t, poolMachineID, adminPoolMachines[0].Machine.ID, "admin should be able to filter to pool machines")
	viewerPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(viewer.ID), Limit: 10},
	)
	require.NoError(t, err, "list viewer visible machines")
	viewerMachines := viewerPage.Machines
	if len(viewerMachines) != 2 || viewerMachines[0].CanManage || viewerMachines[1].CanManage {
		t.Fatalf("unexpected viewer machines: %+v", viewerMachines)
	}
	var viewerGranted, viewerPool bool
	for _, visible := range viewerMachines {
		switch visible.Machine.ID {
		case grantedMachine.ID:
			viewerGranted = true
			if len(visible.Sources) != 1 || visible.Sources[0].Kind != "project_machine_grant" ||
				visible.Sources[0].ProjectID != testProjectID ||
				visible.Sources[0].GrantID != grant.ID ||
				visible.Sources[0].GrantSourceKind != "explicit" {
				t.Fatalf("unexpected viewer granted machine sources: %+v", visible.Sources)
			}
		case poolMachineID:
			viewerPool = true
			if len(visible.Sources) != 1 || visible.Sources[0].Kind != "project_machine_grant" ||
				visible.Sources[0].ProjectID != testProjectID ||
				visible.Sources[0].GrantSourceKind != "pool" {
				t.Fatalf("unexpected viewer pool machine sources: %+v", visible.Sources)
			}
		default:
			t.Fatalf("unexpected viewer machine: %+v", visible)
		}
	}
	require.True(t, viewerGranted, "viewer should see explicit BYO and pool machines, got %+v", viewerMachines)
	require.True(t, viewerPool, "viewer should see explicit BYO and pool machines, got %+v", viewerMachines)
	assertVisibleMachineManageMatchesAuthorize(t, ctx, store, viewer.ID, viewerMachines)

	fullViewerMachines := make(map[uuid.UUID]executionstore.VisibleMachineRecord, len(viewerMachines))
	for _, machine := range viewerMachines {
		fullViewerMachines[machine.Machine.ID] = machine
	}
	pagedViewerMachines := make(map[uuid.UUID]bool, len(viewerMachines))
	afterMachine := listing.Cursor{}
	for {
		page, err := store.Execution().ListVisibleMachinesForPrincipal(
			ctx,
			executionstore.ListVisibleMachinesForPrincipalInput{
				OrgID: testOrgID, Principal: userPrincipal(viewer.ID), Limit: 1,
				List: listing.Options{After: afterMachine},
			},
		)
		require.NoError(t, err, "list paged viewer visible machines")
		require.Equal(t, 1, len(page.Machines), "paged viewer visible machines returned")
		machine := page.Machines[0]
		full, ok := fullViewerMachines[machine.Machine.ID]
		require.True(t, ok, "paged viewer visible machine not present in full list: %+v", machine)
		if pagedViewerMachines[machine.Machine.ID] {
			t.Fatalf("paged viewer visible machine repeated: %+v", machine)
		}
		require.Len(t, machine.Sources, len(full.Sources), "paged viewer visible machine %s want %+v", machine.Machine.ID,
			full.Sources)
		pagedViewerMachines[machine.Machine.ID] = true
		if !page.HasMore {
			break
		}
		afterMachine = page.Next
	}
	require.Equal(t, len(fullViewerMachines), len(pagedViewerMachines), "paged viewer visible machines covered")

	fullAdminMachines := make(map[uuid.UUID]executionstore.VisibleMachineRecord, len(adminMachines))
	for _, machine := range adminMachines {
		fullAdminMachines[machine.Machine.ID] = machine
	}
	pagedAdminMachines := make(map[uuid.UUID]bool, len(adminMachines))
	afterMachine = listing.Cursor{}
	for {
		page, err := store.Execution().ListVisibleMachinesForPrincipal(
			ctx,
			executionstore.ListVisibleMachinesForPrincipalInput{
				OrgID: testOrgID, Principal: userPrincipal(admin.ID), Limit: 1,
				List: listing.Options{After: afterMachine},
			},
		)
		require.NoError(t, err, "list paged admin visible machines")
		require.Equal(t, 1, len(page.Machines), "paged admin visible machines returned")
		machine := page.Machines[0]
		full, ok := fullAdminMachines[machine.Machine.ID]
		require.True(t, ok, "paged admin visible machine not present in full list: %+v", machine)
		if pagedAdminMachines[machine.Machine.ID] {
			t.Fatalf("paged admin visible machine repeated: %+v", machine)
		}
		require.Len(t, machine.Sources, len(full.Sources), "paged admin visible machine %s want %+v", machine.Machine.ID,
			full.Sources)
		pagedAdminMachines[machine.Machine.ID] = true
		if !page.HasMore {
			break
		}
		afterMachine = page.Next
	}
	require.Equal(t, len(fullAdminMachines), len(pagedAdminMachines), "paged admin visible machines covered")

	creatorPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			Principal: userPrincipal(creator.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list creator visible machines")
	creatorMachines := creatorPage.Machines
	if len(creatorMachines) != 1 || creatorMachines[0].Machine.ID != creatorMachine.ID || creatorMachines[0].CanManage {
		t.Fatalf("unexpected creator machines: %+v", creatorMachines)
	}
	if len(creatorMachines[0].Sources) != 1 ||
		creatorMachines[0].Sources[0].Kind != "project_machine_grant" ||
		creatorMachines[0].Sources[0].ProjectID != creatorOverlapProject.ID ||
		creatorMachines[0].Sources[0].GrantID != creatorOverlapGrant.ID {
		t.Fatalf("unexpected creator machine sources: %+v", creatorMachines[0].Sources)
	}
	assertVisibleMachineManageMatchesAuthorize(t, ctx, store, creator.ID, creatorMachines)
	removedPage, err := store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			Principal: userPrincipal(removedCreator.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list removed creator visible machines")
	removedMachines := removedPage.Machines
	require.Len(t, removedMachines, 0, "removed creator should not see old machine")
	projectPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list project visible machines")
	projectMachines := projectPage.Machines
	if len(projectMachines) != 2 || projectMachines[0].CanManage || projectMachines[1].CanManage {
		t.Fatalf("unexpected project visible machines: %+v", projectMachines)
	}
	var provisioningMachineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		WITH machine AS (
			INSERT INTO machines(
				org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state, lifecycle_changed_at,
				memory_mb, cwd, env, secret_env, provider_options, metadata, next_reconcile_after, provision_attempts,
				created_at, updated_at
			)
			VALUES ($1, $2, 'pool', 'Pool Provisioning', $3, 'provisioning', $5, 1024, '', '{}'::jsonb, '{}'::jsonb,
				'{}'::jsonb, '{}'::jsonb, $5, 1, $5, $5)
			RETURNING org_id, id
		)
		INSERT INTO project_machine_grants(
			org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, metadata, created_at, updated_at
		)
		SELECT machine.org_id, $4, machine.id, 'pool', $6, '{}'::jsonb, $5, $5 FROM machine
		RETURNING machine_id
	`, testOrgID, machinePool.ID, machinePool.Provider, testProjectID, now, poolGrant.ID).Scan(&provisioningMachineID),
		"insert non-active project-granted machine")
	nonActiveProjectPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list project visible machines with non-active grant")
	require.Len(t, nonActiveProjectPage.Machines, 2, "non-active granted machine should not be project-visible")
	for _, machine := range nonActiveProjectPage.Machines {
		require.NotEqual(t, provisioningMachineID, machine.Machine.ID,
			"non-active granted machine should not be project-visible")
	}
	_, err = pool.Exec(ctx, `
		WITH grant_row AS (DELETE FROM project_machine_grants WHERE machine_id = $1)
		DELETE FROM machines WHERE id = $1
	`, provisioningMachineID)
	require.NoError(t, err, "remove non-active project-granted machine")
	projectBYOPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Filters: executionstore.MachineListFilters{
				SourceKinds: []executionstore.MachineSourceKind{executionstore.MachineSourceKindBYO},
			},
			Limit: 10,
		},
	)
	require.NoError(t, err, "list project visible BYO machines")
	projectBYOMachines := projectBYOPage.Machines
	require.Len(t, projectBYOMachines, 1, "unexpected project visible BYO machines")
	require.Equal(t, grantedMachine.ID, projectBYOMachines[0].Machine.ID, "unexpected project visible BYO machines")
	projectPoolPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Filters: executionstore.MachineListFilters{
				SourceKinds: []executionstore.MachineSourceKind{executionstore.MachineSourceKindPool},
			},
			Limit: 10,
		},
	)
	require.NoError(t, err, "list project visible pool machines")
	projectPoolMachines := projectPoolPage.Machines
	require.Len(t, projectPoolMachines, 1, "unexpected project visible pool machines")
	require.Equal(t, poolMachineID, projectPoolMachines[0].Machine.ID, "unexpected project visible pool machines")
	_, err = store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Filters:   executionstore.MachineListFilters{SourceKinds: []executionstore.MachineSourceKind{"bad"}},
			Limit:     10,
		},
	)
	require.Error(t, err, "list project visible machines with invalid source kind succeeded")
	noProjectPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(noProjectAccess.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list project visible machines without project access")
	noProjectMachines := noProjectPage.Machines
	require.Len(t, noProjectMachines, 0, "member without project access should not see project machines")
	adminProjectPage, err := store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(admin.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list admin project visible machines")
	adminProjectMachines := adminProjectPage.Machines
	if len(adminProjectMachines) != 2 || !adminProjectMachines[0].CanManage || !adminProjectMachines[1].CanManage {
		t.Fatalf("admin project visible machine should report manage access: %+v", adminProjectMachines)
	}
	assertVisibleMachineManageMatchesAuthorize(t, ctx, store, admin.ID, adminMachines)

	_, err = store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: grantedMachine.ID})
	require.NoError(t, err, "delete granted machine")
	viewerPage, err = store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(viewer.ID), Limit: 10},
	)
	require.NoError(t, err, "list viewer visible machines after delete")
	viewerMachines = viewerPage.Machines
	if len(viewerMachines) != 1 || viewerMachines[0].Machine.ID != poolMachineID {
		t.Fatalf("deleted granted machine should not remain visible through project grant, got %+v", viewerMachines)
	}
	projectPage, err = store.Execution().ListProjectVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListProjectVisibleMachinesForPrincipalInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Principal: userPrincipal(viewer.ID),
			Limit:     10,
		},
	)
	require.NoError(t, err, "list project visible machines after delete")
	projectMachines = projectPage.Machines
	if len(projectMachines) != 1 || projectMachines[0].Machine.ID != poolMachineID {
		t.Fatalf("deleted granted machine should not remain project-visible, got %+v", projectMachines)
	}
	adminPage, err = store.Execution().ListVisibleMachinesForPrincipal(
		ctx,
		executionstore.ListVisibleMachinesForPrincipalInput{OrgID: testOrgID, Principal: userPrincipal(admin.ID), Limit: 10},
	)
	require.NoError(t, err, "list admin visible machines after delete")
	adminMachines = adminPage.Machines
	require.Len(t, adminMachines, 3, "admin should not see deleted machines in default visible machine list")
}

func assertVisibleMachineManageMatchesAuthorize(
	t *testing.T,
	ctx context.Context,
	store *Store,
	userID uuid.UUID,
	records []executionstore.VisibleMachineRecord,
) {
	t.Helper()
	for _, record := range records {
		allowed, err := store.Execution().AuthorizeMachine(ctx, executionstore.AuthorizeMachineInput{
			Principal: userPrincipal(userID),
			OrgID:     testOrgID,
			MachineID: record.Machine.ID,
			Action:    executionstore.MachineActionManage,
		})
		require.NoError(t, err, "authorize visible machine manage")
		require.Equal(t, record.CanManage, allowed, "visible machine %s", record.Machine.ID)
	}
}

func TestCreateOrgForUserReplayBypassesCurrentOwnerLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "limit-replay@example.com", "Limit Replay")
	first, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: user.ID, Name: "Replay Org", IdempotencyKey: "replay-org"})
	require.NoError(t, err, "create first org")
	for i := 1; i < identitystore.MaxOwnedOrgsPerUser; i++ {
		_, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
			UserID:         user.ID,
			Name:           fmt.Sprintf("Limit Org %03d", i),
			IdempotencyKey: fmt.Sprintf("limit-org-%03d", i),
		})
		require.NoError(t, err, "create org %d", i)
	}
	_, err = store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Over Limit Org",
		IdempotencyKey: "over-limit-org",
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected new org over limit to fail")
	replayed, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: user.ID, Name: "Replay Org", IdempotencyKey: "replay-org"})
	require.NoError(t, err, "replay first org at limit")
	require.False(t, replayed.Created, "unexpected replay at limit: %+v", replayed)
	require.Equal(t, first.Org.ID, replayed.Org.ID, "unexpected replay at limit: %+v", replayed)
}

func TestCreateProjectForPrincipalIdempotencyAndRestrictedCreatorGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	creator := mustCreateIdentityUser(t, ctx, store, "project-creator@example.com", "Project Creator")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: creator.ID, Role: "member"})
	require.NoError(t, err, "add creator org membership")

	project, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(creator.ID),
		Name:           "Restricted",
		IdempotencyKey: "restricted",
	})
	require.NoError(t, err, "create restricted project")
	require.True(t, project.Created, "unexpected created restricted project: %+v", project)
	allowed, err := store.Identity().AuthorizeProject(ctx, identitystore.AuthorizeProjectInput{
		Principal: userPrincipal(creator.ID),
		OrgID:     testOrgID,
		ProjectID: project.ID,
		Action:    identitystore.ProjectActionAccessManage,
	})
	require.NoError(t, err, "authorize creator for restricted project")
	require.True(t, allowed, "expected restricted project creator to receive project admin permission")

	replayed, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(creator.ID),
		Name:           "Restricted",
		IdempotencyKey: "restricted",
	})
	require.NoError(t, err, "replay restricted project")
	require.False(t, replayed.Created, "unexpected replayed project: %+v", replayed)
	require.Equal(t, project.ID, replayed.ID, "unexpected replayed project: %+v", replayed)

	_, err = pool.Exec(ctx, `
		DELETE FROM project_memberships pm
		USING org_memberships om
		WHERE om.org_id = pm.org_id
		  AND om.id = pm.org_membership_id
		  AND pm.org_id = $1
		  AND pm.project_id = $2
		  AND om.user_id = $3
	`, testOrgID, project.ID, creator.ID)
	require.NoError(t, err, "remove creator project membership")
	_, err = pool.Exec(ctx, `
		DELETE FROM org_memberships
		WHERE org_id = $1
		  AND user_id = $2
	`, testOrgID, creator.ID)
	require.NoError(t, err, "remove creator org membership")
	_, err = store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(creator.ID),
		Name:           "Restricted",
		IdempotencyKey: "restricted",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected replay by removed creator to fail")
}

func TestDeleteOrganizationDeletesInvitationsAndSecrets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedDefaultProject(t, ctx, newIntegrationStore(pool))
	keyWrapper, err := secrets.NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := newIntegrationStore(pool, WithSecretKeyWrapper(keyWrapper))
	owner := mustCreateIdentityUser(t, ctx, store, "org-delete-owner@example.com", "Org Delete Owner")
	invitee := mustCreateIdentityUser(t, ctx, store, "org-delete-invitee@example.com", "Org Delete Invitee")
	created, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: owner.ID, Name: "Doomed Org", IdempotencyKey: "doomed-org"})
	require.NoError(t, err, "create org for user")
	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: created.Org.ID, Email: "org-delete-invitee@example.com", Role: "admin",
		ActorPrincipal: userPrincipal(owner.ID),
	})
	require.NoError(t, err, "create invitation")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     created.Org.ID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "doomed-org-secret",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(owner.ID),
	})
	require.NoError(t, err, "create org secret")

	_, err = store.Organizations().DeleteOrganization(ctx, created.Org.ID, userPrincipal(owner.ID))
	require.NoError(t, err, "delete organization")

	var inviteRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM org_invitations WHERE id = $1`,
		invite.ID).Scan(&inviteRows), "count invitation after org deletion")
	require.Equal(t, 0, inviteRows, "invitation after org deletion")
	_, err = store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: invitee.ID})
	require.True(t, storeerr.IsNotFound(err), "accept invitation to deleted org error = %v, want not found", err)
	var liveSecrets, versionRows int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*) FILTER (WHERE deleted_at IS NULL), (SELECT count(*) FROM secret_versions WHERE secret_id = $2) FROM secrets WHERE org_id = $1`,
		created.Org.ID,
		secret.ID,
	).Scan(&liveSecrets, &versionRows); err != nil {
		t.Fatalf("count secrets after org deletion: %v", err)
	}
	require.Equal(t, 0, liveSecrets, "org secrets after deletion")
	require.Equal(t, 0, versionRows, "org secrets after deletion")
}

func TestInvitationAcceptRequiresLiveOrganization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 4, 29, 16, 10, 0, 0, time.UTC)
	invitee := mustCreateIdentityUser(t, ctx, store, "race-invitee@example.com", "Race Invitee")
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")
	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "race-invitee@example.com", Role: "member", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create invitation")
	// Soft delete the org directly, bypassing the deletion flow's invitation
	// revocation, to exercise the accept path's own liveness guard.
	_, err = pool.Exec(ctx, `UPDATE orgs SET deleted_at = $2, updated_at = $2 WHERE id = $1`, testOrgID,
		now.Add(time.Minute))
	require.NoError(t, err, "soft delete org")
	_, err = store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: invitee.ID})
	require.True(t, storeerr.IsNotFound(err), "accept invitation to soft-deleted org error = %v, want not found", err)
	var membershipCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM org_memberships WHERE org_id = $1 AND user_id = $2`,
		testOrgID, invitee.ID).Scan(&membershipCount), "count memberships")
	require.Equal(t, 0, membershipCount, "accepting an invitation to a deleted org must not create a membership")
}

func TestPoolTeardownCompletionDestroysDeletedOrgSecretVersions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedDefaultProject(t, ctx, newIntegrationStore(pool))
	keyWrapper, err := secrets.NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := newIntegrationStore(pool, WithSecretKeyWrapper(keyWrapper))
	now := time.Date(2026, 4, 29, 16, 20, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Teardown Admin", "admin")
	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "teardown-pool-credential",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create pool credential secret")
	// A deleted pool still holding its credential, with one machine whose
	// provider teardown is in flight: the state organization deletion leaves
	// behind when it cannot destroy the credential ciphertext yet.
	poolID := testID("teardown-destroy-pool")
	machineID := testID("teardown-destroy-machine")
	_, err = pool.Exec(ctx, `
		INSERT INTO machine_pools(
			id, org_id, name, management_kind, provider, default_machine_memory_mb,
			max_total_machines, max_total_memory_mb, max_machine_memory_mb,
			provider_auth_secret_id, deleted_at, created_at, updated_at
		)
		VALUES ($1, $2, 'teardown-destroy-pool', 'tenant', 'test', 1024, 1, 1024, 1024, $3, $4, $4, $4)
	`, poolID, testOrgID, credential.ID, now)
	require.NoError(t, err, "insert deleted machine pool")
	_, err = pool.Exec(ctx, `
		INSERT INTO machines(
			id, org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
			lifecycle_changed_at,
			memory_mb, provider_options, next_reconcile_after, delete_attempts,
			created_at, updated_at, delete_reason_code
		)
		VALUES (
			$1, $2, $3, 'pool', 'Teardown Machine', 'test', 'deleting', $4, 1024, '{}'::jsonb, $4, 1, $4, $4,
			'test_cleanup'
		)
	`, machineID, testOrgID, poolID, now)
	require.NoError(t, err, "insert deleting pool machine")
	_, err = pool.Exec(ctx, `UPDATE orgs SET deleted_at = $2, updated_at = $2 WHERE id = $1`, testOrgID,
		now.Add(time.Minute))
	require.NoError(t, err, "soft delete org")
	_, err = pool.Exec(ctx,
		`UPDATE secrets SET deleted_at = $2, current_version_id = NULL, updated_at = $2 WHERE id = $1`, credential.ID,
		now.Add(time.Minute))
	require.NoError(t, err, "soft delete secret")

	require.NoError(t, store.Execution().CompletePoolMachineDeletion(ctx, testOrgID, machineID, 1),
		"complete pool machine deletion")

	var credentialCleared bool
	var versionRows int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT provider_auth_secret_id IS NULL,
		       (SELECT count(*) FROM secret_versions WHERE secret_id = $2)
		FROM machine_pools WHERE id = $1
	`, poolID, credential.ID).Scan(&credentialCleared, &versionRows), "load pool credential state")
	require.True(t, credentialCleared, "teardown completion should release the credential and destroy its ciphertext")
	require.Equal(t, 0, versionRows, "teardown completion should release the credential and destroy its ciphertext")
}
func TestIdempotencyKeysStayConsumedAfterDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	creator := mustCreateIdentityUser(t, ctx, store, "consumed-key@example.com", "Consumed Key")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: creator.ID, Role: "admin"})
	require.NoError(t, err, "add creator org membership")

	project, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(creator.ID),
		Name:           "Consumed",
		IdempotencyKey: "consumed",
	})
	require.NoError(t, err, "create project")
	_, err = store.Organizations().DeleteProject(ctx, testOrgID, project.ID, userPrincipal(creator.ID))
	require.NoError(t, err, "delete project")
	_, err = store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:          testOrgID,
		Creator:        userPrincipal(creator.ID),
		Name:           "Consumed",
		IdempotencyKey: "consumed",
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "recreate project with deleted key error")

	created, err := store.Organizations().CreateOrgForUser(ctx,
		orglifecycle.CreateOrgForUserInput{UserID: creator.ID, Name: "Consumed Org", IdempotencyKey: "consumed-org"})
	require.NoError(t, err, "create org for user")
	_, err = store.Organizations().DeleteOrganization(ctx, created.Org.ID, userPrincipal(creator.ID))
	require.NoError(t, err, "delete organization")
	_, err = store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         creator.ID,
		Name:           "Consumed Org",
		IdempotencyKey: "consumed-org",
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "recreate org with deleted key error")
}

func TestDeleteUserAccountReleasesEmailForReregistration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	first := mustCreateIdentityUser(t, ctx, store, "rejoin@example.com", "Rejoin")

	require.NoError(t, store.Identity().DeleteUserAccount(ctx, first.ID), "delete user account")
	var emailCount, identityCount, credentialCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM user_emails WHERE user_id = $1),
       (SELECT count(*) FROM user_auth_identities WHERE user_id = $1),
       (SELECT count(*) FROM user_credentials WHERE user_id = $1)
`, first.ID).Scan(&emailCount, &identityCount, &credentialCount), "count identity rows")
	require.Equal(t, 0, emailCount, "identity rows should be released on account deletion")
	require.Equal(t, 0, identityCount, "identity rows should be released on account deletion")
	require.Equal(t, 0, credentialCount, "identity rows should be released on account deletion")

	second, err := store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "rejoin@example.com", DisplayName: "Rejoin Again"})
	require.NoError(t, err, "re-register with released email")
	require.NotEqual(t, first.ID, second.ID, "re-registration should create a fresh account, not revive the deleted one")
}

func TestDeleteUserAccountDeletesOwnedSkillsAndSecrets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	keyWrapper, err := secrets.NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)), WithSecretKeyWrapper(keyWrapper))
	member := createSecretTestUser(t, ctx, store, "Account Deleter", "member")

	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerUser, OwnerUserID: member.ID,
		Name: "account-skill", Actor: userPrincipal(member.ID),
	})
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: member.ID,
		Name:        "account-secret",
		Material:    secrets.GenericMaterial{Value: "secret"},
		Actor:       userPrincipal(member.ID),
	})
	require.NoError(t, err, "create owned secret")
	require.NoError(t, store.Identity().DeleteUserAccount(ctx, member.ID), "delete account")
	assertSkillRevisionSetDeleted(t, ctx, store, skill.ID)
	var secretSoftDeleted bool
	var secretVersions int
	if err := pool.QueryRow(
		ctx,
		`SELECT deleted_at IS NOT NULL, (SELECT count(*) FROM secret_versions WHERE secret_id = secrets.id) FROM secrets WHERE org_id = $1 AND id = $2`,
		testOrgID,
		secret.ID,
	).Scan(&secretSoftDeleted, &secretVersions); err != nil {
		t.Fatalf("load owned secret after account deletion: %v", err)
	}
	require.True(t, secretSoftDeleted, "user-owned secret after account deletion")
	require.Equal(t, 0, secretVersions, "user-owned secret after account deletion")
}

func TestDeleteProjectArchivesActiveAgents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "delete-project-agent@example.com", "Delete Project")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "delete-project-agent", "Delete Project Agent", `
instruction: Deletable project agent.
model:
  provider_config: openai-prod
  name: delete-project-agent
`)
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-delete-project-launch",
	})
	require.NoError(t, err, "launch agent")

	_, err = store.Organizations().DeleteProject(ctx, testOrgID, testProjectID, userPrincipal(user.ID))
	require.NoError(t, err, "delete project with active agent")

	var agentState string
	var agentArchivedAt bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT state, archived_at IS NOT NULL FROM agents WHERE project_id = $1 AND id = $2`, testProjectID,
		launch.Agent.ID).Scan(&agentState, &agentArchivedAt), "load agent after project deletion")
	require.Equal(t, "archived", agentState, "agent after project deletion")
	require.True(t, agentArchivedAt, "agent after project deletion")
	_, err = store.Identity().GetProject(ctx, testOrgID, testProjectID)
	require.True(t, storeerr.IsNotFound(err), "deleted project lookup error = %v, want not found", err)
	_, err = store.Organizations().DeleteProject(ctx, testOrgID, testProjectID, userPrincipal(user.ID))
	require.ErrorIs(t, err, storeerr.ErrNotFound, "second delete project error")
}

func TestDeleteProjectDestroysOutstandingOAuthRefreshLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "delete-project-oauth-lease@example.com",
		"Delete Project OAuth Lease")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "project-oauth-lease",
		Material: oauthSecretMaterialForTest("access-token", "refresh-token",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(user.ID),
	})
	require.NoError(t, err, "create project oauth secret")
	if _, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  secret.ID,
			TTL:       time.Minute,
		},
	); err != nil {
		t.Fatalf("acquire project oauth refresh lease: %v", err)
	} else if !acquired {
		t.Fatal("project oauth refresh lease was not acquired")
	}

	_, err = store.Organizations().DeleteProject(ctx, testOrgID, testProjectID, userPrincipal(user.ID))
	require.NoError(t, err, "delete project with outstanding oauth refresh lease")
	var leases int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM secret_oauth_refresh_leases WHERE secret_id = $1",
		secret.ID).Scan(&leases), "count project oauth refresh leases after deletion")
	require.Equal(t, 0, leases, "project oauth refresh leases after deletion")
}

func TestBrowserSessionIdleLifetime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	now := time.Date(2026, 4, 29, 13, 45, 0, 0, time.UTC)
	user := mustCreateIdentityUser(t, ctx, store, "browser-idle@example.com", "Browser Idle")
	_, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "idle-session",
		CSRFToken: "idle-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	_, err = pool.Exec(ctx, `UPDATE browser_sessions SET created_at = $1, last_seen_at = $1 WHERE user_id = $2`,
		now.Add(-8*24*time.Hour), user.ID)
	require.NoError(t, err, "age browser session")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "idle-session")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected idle browser session to be unauthorized, got %v", err)
}

func TestBrowserSessionAuthenticationDoesNotWaitForTouchLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "browser-touch-lock@example.com", "Browser Touch Lock")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID: user.ID, Token: "touch-lock-session", CSRFToken: "touch-lock-csrf", TTL: time.Hour,
	})
	require.NoError(t, err, "create browser session")
	var staleLastSeen time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		UPDATE browser_sessions
		SET created_at = statement_timestamp() - interval '10 minutes',
		    last_seen_at = statement_timestamp() - interval '6 minutes'
		WHERE id = $1
		RETURNING last_seen_at
	`, session.ID).Scan(&staleLastSeen), "age browser session")

	blocker, err := pool.Begin(ctx)
	require.NoError(t, err, "begin browser session blocker")
	defer func() { _ = blocker.Rollback(ctx) }()
	var lockedID uuid.UUID
	require.NoError(t, blocker.QueryRow(ctx, `SELECT id FROM browser_sessions WHERE id = $1 FOR UPDATE`,
		session.ID).Scan(&lockedID), "lock browser session")

	authenticated := make(chan error, 1)
	go func() {
		_, _, authErr := store.Identity().AuthenticateBrowserSession(ctx, "touch-lock-session")
		authenticated <- authErr
	}()
	select {
	case err := <-authenticated:
		require.NoError(t, err, "authenticate browser session")
	case <-time.After(2 * time.Second):
		_ = blocker.Rollback(ctx)
		<-authenticated
		t.Fatal("browser session authentication waited for the best-effort touch lock")
	}
	require.NoError(t, blocker.Rollback(ctx), "release browser session blocker")

	var lastSeen time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_seen_at FROM browser_sessions WHERE id = $1`, session.ID).
		Scan(&lastSeen), "load browser session after skipped touch")
	require.True(t, lastSeen.Equal(staleLastSeen), "last_seen_at = %s, want skipped touch to preserve %s", lastSeen,
		staleLastSeen)
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "touch-lock-session")
	require.NoError(t, err, "authenticate browser session after releasing lock")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_seen_at FROM browser_sessions WHERE id = $1`, session.ID).
		Scan(&lastSeen), "load browser session after touch")
	require.True(t, lastSeen.After(staleLastSeen), "last_seen_at = %s, want after %s", lastSeen, staleLastSeen)
}

func TestAuthUsageTimestampTouchesAreThrottled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)
	user := mustCreateIdentityUser(t, ctx, store, "auth-touch@example.com", "Auth Touch")

	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "touch-session",
		CSRFToken: "touch-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "touch-session")
	require.NoError(t, err, "authenticate fresh browser session")
	var browserLastSeen time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_seen_at FROM browser_sessions WHERE id = $1`, session.ID).
		Scan(&browserLastSeen), "load fresh browser session last_seen_at")
	require.True(t, browserLastSeen.Equal(session.LastSeenAt),
		"fresh browser session last_seen_at = %s, want unchanged %s", browserLastSeen, session.LastSeenAt)
	var staleBrowserLastSeen time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		UPDATE browser_sessions
		SET created_at = transaction_timestamp() - interval '10 minutes',
		    last_seen_at = transaction_timestamp() - interval '6 minutes'
		WHERE id = $1
		RETURNING last_seen_at
	`, session.ID).Scan(&staleBrowserLastSeen), "age browser session")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "touch-session")
	require.NoError(t, err, "authenticate stale browser session")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_seen_at FROM browser_sessions WHERE id = $1`, session.ID).
		Scan(&browserLastSeen), "load stale browser session last_seen_at")
	require.True(t, browserLastSeen.After(staleBrowserLastSeen), "stale browser session last_seen_at = %s, want after %s",
		browserLastSeen, staleBrowserLastSeen)

	pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "Touch PAT"})
	require.NoError(t, err, "create personal access token")
	_, err = store.Identity().AuthenticatePersonalAccessToken(ctx, pat.Token)
	require.NoError(t, err, "authenticate unused PAT")
	var patLastUsed *time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM personal_access_tokens WHERE id = $1`, pat.Record.ID).
		Scan(&patLastUsed), "load PAT last_used_at")
	require.NotNil(t, patLastUsed, "first PAT authentication did not set last_used_at")
	firstPATAuthAt := *patLastUsed
	_, err = store.Identity().AuthenticatePersonalAccessToken(ctx, pat.Token)
	require.NoError(t, err, "authenticate fresh PAT")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM personal_access_tokens WHERE id = $1`, pat.Record.ID).
		Scan(&patLastUsed), "load fresh PAT last_used_at")
	require.NotNil(t, patLastUsed, "fresh PAT last_used_at want %s", firstPATAuthAt)
	require.True(t, patLastUsed.Equal(firstPATAuthAt), "fresh PAT last_used_at want %s", firstPATAuthAt)
	var stalePATLastUsed time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		UPDATE personal_access_tokens
		SET last_used_at = transaction_timestamp() - interval '61 minutes'
		WHERE id = $1
		RETURNING last_used_at
	`, pat.Record.ID).Scan(&stalePATLastUsed), "age PAT last_used_at")
	_, err = store.Identity().AuthenticatePersonalAccessToken(ctx, pat.Token)
	require.NoError(t, err, "authenticate stale PAT")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM personal_access_tokens WHERE id = $1`, pat.Record.ID).
		Scan(&patLastUsed), "load stale PAT last_used_at")
	require.NotNil(t, patLastUsed, "stale PAT last_used_at %s", stalePATLastUsed)
	require.True(t, patLastUsed.After(stalePATLastUsed), "stale PAT last_used_at %s", stalePATLastUsed)

	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Touch Pool",
			Provider:         "test.provider",
			MaxTotalMachines: 1,
		},
	))

	require.NoError(t, err, "create machine pool")
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
			    lifecycle_changed_at, cpu, memory_mb, cwd, env, secret_env, provider_options, metadata, next_reconcile_after,
			    provision_attempts, created_at, updated_at)
			VALUES ($1, $2, 'pool', 'Touch Machine', $3, 'provisioning', $4, 1, 1024, '', '{}'::jsonb, '{}'::jsonb, '{}'
			    ::jsonb, '{}'::jsonb, $4, 1, $4, $4)
			RETURNING id
		`, testOrgID, machinePool.ID, machinePool.Provider, now).Scan(&machineID), "insert machine")
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        machineID,
			ProvisionAttempt: 1,
			TokenName:        "touch daemon",
		},
	)
	require.NoError(t, err, "create daemon token")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate unused daemon token")
	var daemonLastUsed *time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM machine_daemon_tokens WHERE id = $1`,
		providerProvisioning.DaemonToken.Record.ID).
		Scan(&daemonLastUsed), "load daemon token last_used_at")
	require.NotNil(t, daemonLastUsed, "first daemon token authentication did not set last_used_at")
	firstDaemonAuthAt := *daemonLastUsed
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate fresh daemon token")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM machine_daemon_tokens WHERE id = $1`,
		providerProvisioning.DaemonToken.Record.ID).
		Scan(&daemonLastUsed), "load fresh daemon token last_used_at")
	require.NotNil(t, daemonLastUsed, "fresh daemon token last_used_at want %s", firstDaemonAuthAt)
	require.True(t, daemonLastUsed.Equal(firstDaemonAuthAt), "fresh daemon token last_used_at want %s", firstDaemonAuthAt)
	var staleDaemonLastUsed time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		UPDATE machine_daemon_tokens
		SET last_used_at = transaction_timestamp() - interval '61 minutes'
		WHERE id = $1
		RETURNING last_used_at
	`, providerProvisioning.DaemonToken.Record.ID).Scan(&staleDaemonLastUsed), "age daemon token last_used_at")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate stale daemon token")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_used_at FROM machine_daemon_tokens WHERE id = $1`,
		providerProvisioning.DaemonToken.Record.ID).
		Scan(&daemonLastUsed), "load stale daemon token last_used_at")
	require.NotNil(t, daemonLastUsed, "stale daemon token last_used_at %s", staleDaemonLastUsed)
	require.True(t, daemonLastUsed.After(staleDaemonLastUsed), "stale daemon token last_used_at %s", staleDaemonLastUsed)
}

func TestOrgInvitationAcceptDoesNotChangeExistingMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 4, 29, 14, 0, 0, 0, time.UTC)
	user := mustCreateIdentityUser(t, ctx, store, "invitee@example.com", "Invitee")
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")

	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "Invitee@Example.com ", Role: "admin", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create invitation")
	replayed, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "invitee@example.com", Role: "admin", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "replay invitation")
	require.Equal(t, invite.ID, replayed.ID, "expected same pending invite, got %+v", replayed)
	_, err = store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "invitee@example.com", Role: "member", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected pending invitation role conflict")
	if _, err := store.Identity().CreateOrgInvitation(
		ctx,
		identitystore.CreateOrgInvitationInput{OrgID: testOrgID, Email: "invalid-invite@example.com", Role: "superuser"},
	); err == nil ||
		err.Error() != "role must be owner, admin, or member" {
		t.Fatalf("expected invalid invitation role to be rejected, got %v", err)
	}

	secondOrgID := testID("invite_page_org_2")
	thirdOrgID := testID("invite_page_org_3")
	_, err = pool.Exec(
		ctx,
		`INSERT INTO orgs(id, name, created_at, updated_at)
		 VALUES ($1, 'Invite Page Org 2', $2, $2), ($3, 'Invite Page Org 3', $4, $4)`,
		secondOrgID,
		now.Add(time.Minute),
		thirdOrgID,
		now.Add(2*time.Minute),
	)
	require.NoError(t, err, "seed pagination invitation orgs")
	for _, orgID := range []uuid.UUID{secondOrgID, thirdOrgID} {
		_, err := store.Identity().AddOrgMembership(ctx,
			identitystore.AddOrgMembershipInput{OrgID: orgID, UserID: inviter.ID, Role: "admin"})
		require.NoError(t, err, "add inviter to %s", orgID)
	}
	secondInvite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: secondOrgID, Email: "invitee@example.com", Role: "member", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create second invitation")
	thirdInvite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID:          thirdOrgID,
		Email:          "invitee@example.com",
		Role:           "member",
		ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create third invitation")
	wantPendingPages := []uuid.UUID{invite.ID, secondInvite.ID, thirdInvite.ID}
	var gotPendingPages []uuid.UUID
	var afterInvitation listing.KeysetCursor
	for {
		page, err := store.Identity().ListPendingOrgInvitationsForUser(ctx,
			identitystore.ListPendingOrgInvitationsForUserInput{UserID: user.ID, Limit: 1, After: afterInvitation})
		require.NoError(t, err, "list paged pending invitations")
		require.Equal(t, 1, len(page.Invitations), "paged pending invitations returned")
		invitation := page.Invitations[0]
		gotPendingPages = append(gotPendingPages, invitation.ID)
		if !page.HasMore {
			break
		}
		afterInvitation = listing.KeysetCursor{Set: true, CreatedAt: invitation.CreatedAt, ID: invitation.ID}
	}
	require.True(t, slices.Equal(gotPendingPages, wantPendingPages), "paged pending invitations = %v, want %v",
		gotPendingPages, wantPendingPages)

	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "member"})
	require.NoError(t, err, "add existing membership")
	accepted, err := store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: user.ID})
	require.NoError(t, err, "accept invitation")
	require.Equal(t, invite.ID, accepted.ID, "expected consumed invite got %+v", accepted)
	var inviteRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM org_invitations WHERE id = $1`, invite.ID).Scan(
		&inviteRows,
	), "count invitation after accept")
	require.Equal(t, 0, inviteRows, "accepted invitation should be consumed")
	role, err := testQueries(store).GetOrgAuthorizationRole(ctx,
		dbsqlc.GetOrgAuthorizationRoleParams{OrgID: testOrgID, UserID: user.ID})
	require.NoError(t, err, "load role")
	require.Equal(t, "member", role, "accepting invite should not change existing role")
}

func TestOrgInvitationCanonicalizesInternationalizedDomain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)

	user := mustCreateIdentityUser(t, ctx, store, "Invitee@BÜCHER.example", "Invitee")
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")
	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID:          testOrgID,
		Email:          "invitee@xn--bcher-kva.example",
		Role:           "member",
		ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create invitation")
	require.Equal(t, "invitee@xn--bcher-kva.example", invite.NormalizedEmail, "invitation normalized email")
	accepted, err := store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: user.ID})
	require.NoError(t, err, "accept invitation with unicode spelling: record=%+v", accepted)
	require.Equal(t, invite.ID, accepted.ID, "accept invitation with unicode spelling: record=%+v", accepted)
}

func TestListOrgInvitationsPaginatesConsumedInvitesAway(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")

	older, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID:          testOrgID,
		Email:          "older-pending@example.com",
		Role:           "member",
		ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create older pending invitation")
	consumed, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID:          testOrgID,
		Email:          "consumed@example.com",
		Role:           "member",
		ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create consumed invitation")
	_, err = store.Identity().DeleteOrgInvitation(ctx, testOrgID, consumed.ID)
	require.NoError(t, err, "delete consumed invitation")
	newer, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID:          testOrgID,
		Email:          "newer-pending@example.com",
		Role:           "admin",
		ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create newer pending invitation")
	_, err = pool.Exec(ctx, `
		UPDATE org_invitations
		SET created_at = CASE id
			WHEN $1 THEN $4::timestamptz
			WHEN $2 THEN $4::timestamptz + interval '1 minute'
			WHEN $3 THEN $4::timestamptz + interval '2 minutes'
		END
		WHERE id IN ($1, $2, $3)
	`, older.ID, consumed.ID, newer.ID, now)
	require.NoError(t, err, "set invitation fixture order")

	first, err := store.Identity().ListOrgInvitations(ctx, identitystore.ListOrgInvitationsInput{
		OrgID: testOrgID,
		Limit: 1,
	})
	require.NoError(t, err, "list first pending invitation page")
	if len(first.Invitations) != 1 || first.Invitations[0].ID != newer.ID || !first.HasMore {
		t.Fatalf("first pending invitation page = %+v, want newer invitation with more", first)
	}
	second, err := store.Identity().ListOrgInvitations(ctx, identitystore.ListOrgInvitationsInput{
		OrgID: testOrgID,
		Limit: 1,
		After: listing.KeysetCursor{
			Set:       true,
			CreatedAt: first.Invitations[0].CreatedAt,
			ID:        first.Invitations[0].ID,
		},
	})
	require.NoError(t, err, "list second pending invitation page")
	if len(second.Invitations) != 1 || second.Invitations[0].ID != older.ID || second.HasMore {
		t.Fatalf("second pending invitation page = %+v, want only older invitation", second)
	}
}

func TestOrgInvitationRejectsExistingMemberAndPreservesMembershipLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 4, 29, 14, 30, 0, 0, time.UTC)
	member := mustCreateIdentityUser(t, ctx, store, "member@example.com", "Member")
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "admin")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add existing member")
	_, err = store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "member@example.com", Role: "admin", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected existing member invite conflict, got %v", err)

	fullUser := mustCreateIdentityUser(t, ctx, store, "full@example.com", "Full")
	for i := range identitystore.MaxOrgMembershipsPerUser {
		orgID := testID(fmt.Sprintf("limit-org-%d", i))
		_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, $2, $3, $3)`, orgID,
			"Limit Org", now)
		require.NoError(t, err, "seed limit org %d", i)
		_, err = store.Identity().AddOrgMembership(ctx,
			identitystore.AddOrgMembershipInput{OrgID: orgID, UserID: fullUser.ID, Role: "member"})
		require.NoError(t, err, "seed limit membership %d", i)
	}
	invite, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "full@example.com", Role: "member", ActorPrincipal: userPrincipal(inviter.ID),
	})
	require.NoError(t, err, "create full-user invitation")
	_, err = store.Identity().AcceptOrgInvitation(ctx,
		identitystore.AcceptOrgInvitationInput{ID: invite.ID, UserID: fullUser.ID})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected membership limit on invite accept")
}

func TestAddOrgMembershipPreservesLastOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	owner := mustCreateIdentityUser(t, ctx, store, "owner-only@example.com", "Owner")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: owner.ID, Role: "owner"})
	require.NoError(t, err, "add owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: owner.ID, Role: "admin"})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected last owner demotion to fail, got %v", err)
	otherOwner := mustCreateIdentityUser(t, ctx, store, "owner-other@example.com", "Other Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: otherOwner.ID, Role: "owner"})
	require.NoError(t, err, "add other owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: owner.ID, Role: "admin"})
	require.NoError(t, err, "demote owner with another owner")
}

func TestUpdateOrgMemberRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	member := mustCreateIdentityUser(t, ctx, store, "role-update-member@example.com", "Member")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add org membership")

	updated, err := store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: member.ID, Role: "admin",
	})
	require.NoError(t, err, "update org member role")
	require.Equal(t, "admin", updated.Role, "updated membership = %+v", updated)
	require.Equal(t, member.ID, updated.UserID, "updated membership = %+v", updated)

	_, err = store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: member.ID, Role: "owner", ActorPrincipal: userPrincipal(member.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expected non-owner grant of owner to fail")

	stranger := mustCreateIdentityUser(t, ctx, store, "role-update-stranger@example.com", "Stranger")
	_, err = store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: stranger.ID, Role: "admin",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "expected not found for non-member")

	owner := mustCreateIdentityUser(t, ctx, store, "role-update-owner@example.com", "Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: owner.ID, Role: "owner"})
	require.NoError(t, err, "add owner")
	_, err = store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: owner.ID, Role: "admin", ActorPrincipal: userPrincipal(owner.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "expected sole owner demotion to fail")

	otherOwner := mustCreateIdentityUser(t, ctx, store, "role-update-other-owner@example.com", "Other Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: otherOwner.ID, Role: "owner"})
	require.NoError(t, err, "add other owner")
	_, err = store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: owner.ID, Role: "admin", ActorPrincipal: userPrincipal(otherOwner.ID),
	})
	require.NoError(t, err, "demote owner with another owner present")
}

func TestRemoveOrgMemberCascadesAccessGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	seedDefaultProject(t, ctx, store)
	member := mustCreateIdentityUser(t, ctx, store, "remove-member@example.com", "Member")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "developer",
	})
	require.NoError(t, err, "add project membership")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerUser, OwnerUserID: member.ID,
		Name: "removed-member-skill", Actor: userPrincipal(member.ID),
	})
	userSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: member.ID,
		Name:        "removed-member-secret",
		Material:    secrets.GenericMaterial{Value: "secret"},
		Actor:       userPrincipal(member.ID),
	})
	require.NoError(t, err, "create member-owned secret")

	require.NoError(t, store.Identity().RemoveOrgMember(ctx,
		identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: member.ID}), "remove org member")
	assertSkillRevisionSetDeleted(t, ctx, store, skill.ID)

	_, err = store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: member.ID, Role: "admin",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "expected removed member to be gone")
	grants, err := store.Identity().ListProjectMembershipGrantsForUser(ctx, testOrgID, member.ID)
	require.NoError(t, err, "list project membership grants")
	require.Len(t, grants, 0, "expected no project grants after removal")
	var memberSecretSoftDeleted bool
	var memberSecretVersions int
	if err := pool.QueryRow(
		ctx,
		`SELECT deleted_at IS NOT NULL, (SELECT count(*) FROM secret_versions WHERE secret_id = secrets.id) FROM secrets WHERE org_id = $1 AND id = $2`,
		testOrgID,
		userSecret.ID,
	).Scan(&memberSecretSoftDeleted, &memberSecretVersions); err != nil {
		t.Fatalf("load member-owned secret: %v", err)
	}
	require.True(t, memberSecretSoftDeleted, "member-owned secret should leave with the member")
	require.Equal(t, 0, memberSecretVersions, "member-owned secret should leave with the member")

	require.ErrorIs(t, store.Identity().RemoveOrgMember(
		ctx,
		identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: member.ID},
	), storeerr.ErrNotFound, "expected not found removing already-removed member")

	owner := mustCreateIdentityUser(t, ctx, store, "remove-sole-owner@example.com", "Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: owner.ID, Role: "owner"})
	require.NoError(t, err, "add owner")
	require.ErrorIs(t, store.Identity().RemoveOrgMember(
		ctx,
		identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: owner.ID, ActorPrincipal: userPrincipal(owner.ID)},
	), storeerr.ErrConflict, "expected sole owner removal to fail")

	otherOwner := mustCreateIdentityUser(t, ctx, store, "remove-other-owner@example.com", "Other Owner")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: otherOwner.ID, Role: "owner"})
	require.NoError(t, err, "add other owner")
	require.NoError(t, store.Identity().RemoveOrgMember(
		ctx,
		identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: owner.ID, ActorPrincipal: userPrincipal(otherOwner.ID)},
	), "remove non-sole owner")
}

func TestProjectMembershipGrantLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	member := mustCreateIdentityUser(t, ctx, store, "grant-member@example.com", "Member")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add org membership")

	grants, err := store.Identity().ListProjectMembershipGrantsForUser(ctx, testOrgID, member.ID)
	require.NoError(t, err, "list project membership grants")
	require.Len(t, grants, 0, "expected no grants before any are set")

	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "viewer",
	})
	require.NoError(t, err, "add project membership")
	grants, err = store.Identity().ListProjectMembershipGrantsForUser(ctx, testOrgID, member.ID)
	require.NoError(t, err, "list project membership grants")
	if len(grants) != 1 || grants[0].ProjectID != testProjectID || grants[0].Role != "viewer" {
		t.Fatalf("grants = %+v", grants)
	}

	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "developer",
	})
	require.NoError(t, err, "update project membership")
	grants, err = store.Identity().ListProjectMembershipGrantsForUser(ctx, testOrgID, member.ID)
	require.NoError(t, err, "list project membership grants")
	require.Len(t, grants, 1, "grants after re-grant")
	require.Equal(t, "developer", grants[0].Role, "grants after re-grant")

	require.NoError(t, store.Identity().RemoveProjectMembership(ctx, identitystore.RemoveProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID,
	}), "remove project membership")
	grants, err = store.Identity().ListProjectMembershipGrantsForUser(ctx, testOrgID, member.ID)
	require.NoError(t, err, "list project membership grants")
	require.Len(t, grants, 0, "expected no grants after removal")

	require.ErrorIs(t, store.Identity().RemoveProjectMembership(ctx, identitystore.RemoveProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID,
	}), storeerr.ErrNotFound, "expected not found removing already-removed grant")

	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "not-a-real-role",
	})
	require.Error(t, err, "expected invalid project role to be rejected")
}

func TestProjectMembershipSchemaEnforcesOrganizationIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	seedDefaultProject(t, ctx, store)
	now := time.Date(2026, 5, 1, 12, 30, 0, 0, time.UTC)

	otherOrgID := testID("project_membership_schema_other_org")
	otherProjectID := testID("project_membership_schema_other_project")
	_, err := pool.Exec(ctx, `
		INSERT INTO orgs(id, name, created_at, updated_at)
		VALUES ($1, 'Project Membership Schema Other Org', $2, $2)
	`, otherOrgID, now)
	require.NoError(t, err, "create other org")
	_, err = pool.Exec(ctx, `
		INSERT INTO projects(id, org_id, name, created_at, updated_at)
		VALUES ($1, $2, 'Other Project', $3, $3)
	`, otherProjectID, otherOrgID, now)
	require.NoError(t, err, "create other project")

	member := mustCreateIdentityUser(t, ctx, store, "project-membership-schema-member@example.com", "Member")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: testOrgID, UserID: member.ID, Role: "member",
	})
	require.NoError(t, err, "add member to default org")
	var memberOrgMembershipID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM org_memberships WHERE org_id = $1 AND user_id = $2`,
		testOrgID, member.ID).Scan(&memberOrgMembershipID), "load member org membership")
	if _, err := pool.Exec(ctx, `
		INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
		VALUES ($1, $2, $3, 'viewer', $4)
	`, testOrgID, otherProjectID, memberOrgMembershipID, now); !storeutil.IsForeignKeyViolation(err) {
		t.Fatalf("cross-org project membership error = %v, want foreign key violation", err)
	}

	otherOrgMember := mustCreateIdentityUser(t, ctx, store, "project-membership-schema-other-org@example.com",
		"Other Org Member")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: otherOrgID, UserID: otherOrgMember.ID, Role: "member",
	})
	require.NoError(t, err, "add member to other org")
	var otherOrgMembershipID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM org_memberships WHERE org_id = $1 AND user_id = $2`,
		otherOrgID, otherOrgMember.ID).Scan(&otherOrgMembershipID), "load other-org member org membership")
	_, err = pool.Exec(ctx, `
		INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
		VALUES ($1, $2, $3, 'viewer', $4)
	`, testOrgID, testProjectID, otherOrgMembershipID, now)
	require.True(t, storeutil.IsForeignKeyViolation(err), "non-member grant error = %v, want foreign key violation", err)

	_, err = pool.Exec(ctx, `
		INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
		VALUES ($1, $2, $3, 'billing-admin', $4)
	`, testOrgID, testProjectID, memberOrgMembershipID, now)
	require.True(t, isCheckViolation(err), "invalid project membership role error = %v, want check violation", err)
}

func TestResolveTrustedAuthIdentityLinksExistingVerifiedEmail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	const (
		unicodeEmail   = "same-email@bücher.example"
		canonicalEmail = "same-email@xn--bcher-kva.example"
	)
	existing := mustCreateIdentityUser(t, ctx, store, unicodeEmail, "Existing")
	connector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "oidc-test",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "OIDC Test",
		Issuer:           "https://idp.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create auth connector")

	resolved, err := resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
		AuthConnectorID: connector.ID,
		Issuer:          "https://idp.example.com",
		Subject:         "subject-1",
		Email:           canonicalEmail,
		EmailVerified:   true,
		DisplayName:     "OIDC User",
	})
	require.NoError(t, err, "resolve auth identity user")
	require.Equal(t, existing.ID, resolved.ID, "resolved user")
	emails, err := testQueries(store).ListVerifiedUserEmailsByUser(ctx,
		dbsqlc.ListVerifiedUserEmailsByUserParams{UserID: resolved.ID})
	require.NoError(t, err, "list resolved user emails")
	require.Len(t, emails, 1, "resolved user emails")
	require.Equal(t, unicodeEmail, emails[0].Email, "resolved user emails")
	replayed, err := resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
		AuthConnectorID: connector.ID,
		Issuer:          "https://idp.example.com",
		Subject:         "subject-1",
	})
	require.NoError(t, err, "replay auth identity without email")
	require.Equal(t, resolved.ID, replayed.ID, "expected same issuer/subject replay to return linked user, got first")
	_, err = resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
		AuthConnectorID: connector.ID,
		Issuer:          "https://other-idp.example.com",
		Subject:         "subject-1",
		Email:           unicodeEmail,
		EmailVerified:   true,
		DisplayName:     "OIDC User",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "issuer mismatch replay error")
	_, err = resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
		AuthConnectorID: connector.ID,
		Issuer:          "https://idp.example.com",
		Subject:         "subject-2",
		Email:           canonicalEmail,
		EmailVerified:   true,
		DisplayName:     "Second OIDC User",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "same connector second subject error")
}

func TestResolveAuthIdentityRequiresTrustedVerifiedEmailForFirstLink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	existing := mustCreateIdentityUser(t, ctx, store, "claimed@example.com", "Existing")
	untrusted, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "untrusted-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Untrusted SSO",
		Issuer:       "https://untrusted.example.com",
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "create untrusted connector")
	trusted, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "trusted-sso",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Trusted SSO",
		Issuer:           "https://trusted.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create trusted connector")
	cases := []identitystore.ResolveAuthIdentityInput{
		{
			AuthConnectorID: untrusted.ID,
			Issuer:          untrusted.Issuer,
			Subject:         "claimed-subject",
			Email:           "claimed@example.com",
			EmailVerified:   true,
		},
		{
			AuthConnectorID: untrusted.ID,
			Issuer:          untrusted.Issuer,
			Subject:         "unclaimed-subject",
			Email:           "unclaimed@example.com",
			EmailVerified:   true,
		},
		{
			AuthConnectorID: trusted.ID,
			Issuer:          trusted.Issuer,
			Subject:         "missing-email-subject",
			EmailVerified:   true,
		},
		{
			AuthConnectorID: trusted.ID,
			Issuer:          trusted.Issuer,
			Subject:         "unverified-subject",
			Email:           "unverified@example.com",
			EmailVerified:   false,
		},
	}
	for _, tc := range cases {
		_, err := resolveAuthIdentitySessionForTest(ctx, store, tc)
		require.ErrorIs(t, err, storeerr.ErrUnauthorized, "resolve %+v", tc)
	}
	var userCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&userCount), "count users")
	require.Equal(t, 1, userCount, "user count existing user %s", existing.ID)
}

func TestResolveTrustedAuthIdentityCreatesVerifiedEmailOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	connector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "trusted-create",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Trusted Create",
		Issuer:           "https://trusted-create.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create trusted connector")
	resolved, err := resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
		AuthConnectorID: connector.ID,
		Issuer:          connector.Issuer,
		Subject:         "subject-1",
		Email:           "new-user@example.com",
		EmailVerified:   true,
		DisplayName:     "New User",
	})
	require.NoError(t, err, "resolve trusted auth identity user")
	emails, err := testQueries(store).ListVerifiedUserEmailsByUser(ctx,
		dbsqlc.ListVerifiedUserEmailsByUserParams{UserID: resolved.ID})
	require.NoError(t, err, "list resolved emails")
	require.Len(t, emails, 1, "resolved emails")
	require.Equal(t, "new-user@example.com", emails[0].Email, "resolved emails")
	signup, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "new-user@example.com"})
	require.NoError(t, err, "start password signup for social-owned email")
	if !signup.EmailAlreadyVerified || signup.User.ID != uuid.Nil {
		t.Fatalf("password signup for social-owned email = %+v, want already verified without new user", signup)
	}
}

func TestResolveTrustedAuthIdentityConcurrentFirstLinkSerializesEmailOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	firstConnector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "trusted-race-a",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Trusted Race A",
		Issuer:           "https://trusted-race-a.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create first connector")
	secondConnector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "trusted-race-b",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Trusted Race B",
		Issuer:           "https://trusted-race-b.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create second connector")
	type result struct {
		user identitystore.UserRecord
		err  error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, input := range []identitystore.ResolveAuthIdentityInput{
		{
			AuthConnectorID: firstConnector.ID,
			Issuer:          firstConnector.Issuer,
			Subject:         "race-a",
			Email:           "race@bücher.example",
			EmailVerified:   true,
			DisplayName:     "Race A",
		},
		{
			AuthConnectorID: secondConnector.ID,
			Issuer:          secondConnector.Issuer,
			Subject:         "race-b",
			Email:           "race@xn--bcher-kva.example",
			EmailVerified:   true,
			DisplayName:     "Race B",
		},
	} {

		go func() {
			<-start
			user, err := resolveAuthIdentitySessionForTest(ctx, store, input)
			results <- result{user: user, err: err}
		}()
	}
	close(start)
	first := <-results
	second := <-results
	require.NoError(t, first.err, "concurrent resolve errors")
	require.NoError(t, second.err, "concurrent resolve errors")
	require.Equal(t, second.user.ID, first.user.ID, "concurrent resolve users differ: first")
	var userCount, emailCount, identityCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&userCount), "count users")
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*) FROM user_emails WHERE normalized_email = 'race@xn--bcher-kva.example' AND verified_at IS NOT NULL`,
	).
		Scan(&emailCount), "count verified race emails")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM user_auth_identities WHERE user_id = $1`, first.user.ID).
		Scan(&identityCount), "count linked identities")
	if userCount != 1 || emailCount != 1 || identityCount != 2 {
		t.Fatalf("counts users=%d emails=%d identities=%d, want 1/1/2", userCount, emailCount, identityCount)
	}
}

func TestResolveTrustedAuthIdentityConcurrentSameSubjectIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	connector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "trusted-same-subject-race",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Trusted Same Subject Race",
		Issuer:           "https://trusted-same-subject.example.com",
		ClientID:         "client-id",
		ClientSecret:     "client-secret",
		EmailTrustPolicy: identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail,
		Enabled:          true,
	})
	require.NoError(t, err, "create connector")
	type result struct {
		user identitystore.UserRecord
		err  error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			user, err := resolveAuthIdentitySessionForTest(ctx, store, identitystore.ResolveAuthIdentityInput{
				AuthConnectorID: connector.ID,
				Issuer:          connector.Issuer,
				Subject:         "same-subject",
				Email:           "same-subject@example.com",
				EmailVerified:   true,
				DisplayName:     "Same Subject",
			})
			results <- result{user: user, err: err}
		}()
	}
	close(start)
	first := <-results
	second := <-results
	require.NoError(t, first.err, "concurrent same-subject errors")
	require.NoError(t, second.err, "concurrent same-subject errors")
	require.Equal(t, second.user.ID, first.user.ID, "concurrent same-subject users differ: first")
	var userCount, emailCount, identityCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&userCount), "count users")
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*) FROM user_emails WHERE normalized_email = 'same-subject@example.com' AND verified_at IS NOT NULL`,
	).
		Scan(&emailCount), "count same-subject emails")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM user_auth_identities WHERE auth_connector_id = $1 AND subject = 'same-subject'`,
		connector.ID).
		Scan(&identityCount), "count same-subject identities")
	if userCount != 1 || emailCount != 1 || identityCount != 1 {
		t.Fatalf("counts users=%d emails=%d identities=%d, want 1/1/1", userCount, emailCount, identityCount)
	}
}

func TestAuthConnectorDisableUnlistedTreatsConfigAsSourceOfTruth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	if _, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "manual-oidc",
		Kind:             identitystore.AuthConnectorKindOIDC,
		DisplayName:      "Manual OIDC",
		Issuer:           "https://manual.example.com",
		AuthorizationURL: "https://manual.example.com/auth",
		ClientID:         "manual-client",
		ClientSecret:     "manual-secret",
		Enabled:          true,
	}); err == nil || !strings.Contains(err.Error(), "issuer discovery") {
		t.Fatalf("manual oidc endpoint error=%v, want issuer discovery validation", err)
	}
	_, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "keep-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Keep SSO",
		Issuer:       "https://keep.example.com",
		ClientID:     "keep-client",
		ClientSecret: "keep-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "create kept connector")
	_, err = store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "stale-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Stale SSO",
		Issuer:       "https://stale.example.com",
		ClientID:     "stale-client",
		ClientSecret: "stale-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "create stale connector")
	disabled, err := store.Identity().DisableUnlistedAuthConnectors(ctx, []string{"keep-sso"})
	require.NoError(t, err, "disable unlisted connectors")
	require.Equal(t, int64(1), disabled, "disabled connectors")
	summaries, err := store.Identity().ListEnabledAuthConnectorSummaries(ctx)
	require.NoError(t, err, "list enabled connectors")
	require.Len(t, summaries, 1, "enabled connector summaries")
	require.Equal(t, "keep-sso", summaries[0].Slug, "enabled connector summaries")
	var staleEnabled bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT enabled FROM auth_connectors WHERE slug = 'stale-sso'`).
		Scan(&staleEnabled), "load stale connector enabled flag")
	require.False(t, staleEnabled, "stale connector remained enabled")
}

func TestUpsertAuthConnectorUpdatesConfigButKeepsIdentityNamespaceImmutable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	first, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "corp-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Corp SSO",
		Issuer:       "https://idp.example.com",
		ClientID:     "client-id",
		ClientSecret: "first-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "first upsert connector")
	updated, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "corp-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Corp SSO Updated",
		Issuer:       "https://idp.example.com",
		ClientID:     "updated-client-id",
		ClientSecret: "updated-secret",
		Scopes:       []string{"openid", "profile"},
		Enabled:      false,
	})
	require.NoError(t, err, "update connector")
	require.Equal(t, first.ID, updated.ID, "upsert changed connector id: first")
	require.Equal(t, "Corp SSO Updated", updated.DisplayName, "updated connector = %+v", updated)
	require.Equal(t, "updated-client-id", updated.ClientID, "updated connector = %+v", updated)
	require.Equal(t, "updated-secret", updated.ClientSecret, "updated connector = %+v", updated)
	require.False(t, updated.Enabled, "updated connector = %+v", updated)
	require.True(t, slices.Equal(updated.Scopes, []string{"openid", "profile"}), "updated scopes = %v", updated.Scopes)
	_, err = store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "corp-sso",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Corp SSO Moved",
		Issuer:       "https://other-idp.example.com",
		ClientID:     "client-id",
		ClientSecret: "secret",
		Enabled:      true,
	})
	require.ErrorIs(t, err, storeerr.ErrAuthConnectorImmutable, "issuer mutation error")
	_, err = store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "corp-sso-copy",
		Kind:             identitystore.AuthConnectorKindGitHub,
		DisplayName:      "Corp SSO Copy",
		Issuer:           "https://idp.example.com",
		AuthorizationURL: "https://github.example.com/login/oauth/authorize",
		TokenURL:         "https://github.example.com/login/oauth/access_token",
		UserinfoURL:      "https://github.example.com/api/user",
		ClientID:         "copy-client-id",
		ClientSecret:     "copy-secret",
		Enabled:          true,
	})
	require.ErrorIs(t, err, storeerr.ErrAuthConnectorIdentityConflict, "duplicate connector issuer error")
	if _, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "github-missing-issuer",
		Kind:             identitystore.AuthConnectorKindGitHub,
		DisplayName:      "GitHub Missing Issuer",
		AuthorizationURL: "https://github.com/login/oauth/authorize",
		TokenURL:         "https://github.com/login/oauth/access_token",
		UserinfoURL:      "https://api.github.com/user",
		ClientID:         "client-id",
		ClientSecret:     "secret",
		Enabled:          true,
	}); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("missing issuer error = %v, want issuer validation error", err)
	}
	_, err = store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:             "corp-sso",
		Kind:             identitystore.AuthConnectorKindGitHub,
		DisplayName:      "Corp GitHub",
		Issuer:           "https://idp.example.com",
		AuthorizationURL: "https://github.com/login/oauth/authorize",
		TokenURL:         "https://github.com/login/oauth/access_token",
		UserinfoURL:      "https://api.github.com/user",
		ClientID:         "client-id",
		ClientSecret:     "secret",
		Enabled:          true,
	})
	require.ErrorIs(t, err, storeerr.ErrAuthConnectorImmutable, "kind mutation error")
}

func TestConcurrentAuthConnectorIssuerConflictIsClassified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, slug := range []string{"concurrent-sso-a", "concurrent-sso-b"} {

		go func() {
			<-start
			_, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
				Slug:         slug,
				Kind:         identitystore.AuthConnectorKindOIDC,
				DisplayName:  slug,
				Issuer:       "https://concurrent-idp.example.com",
				ClientID:     slug,
				ClientSecret: "secret",
				Enabled:      true,
			})
			results <- err
		}()
	}
	close(start)

	var succeeded, conflicted int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, storeerr.ErrAuthConnectorIdentityConflict):
			conflicted++
		default:
			t.Fatalf("concurrent auth connector error = %v", err)
		}
	}
	require.Equal(t, 1, succeeded, "concurrent auth connector results")
	require.Equal(t, 1, conflicted, "concurrent auth connector results")
}

func TestAuthConnectorSchemaEnforcesIdentityNamespace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 25, 9, 0, 0, 0, time.UTC)
	connector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "schema-oidc",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Schema OIDC",
		Issuer:       "https://schema-idp.example.com",
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "create connector")
	for _, test := range []struct {
		name  string
		query string
		value any
	}{
		{name: "id", query: `UPDATE auth_connectors SET id = $1 WHERE id = $2`, value: testID("changed-auth-connector-id")},
		{name: "slug", query: `UPDATE auth_connectors SET slug = $1 WHERE id = $2`, value: "changed-schema-oidc"},
		{name: "kind", query: `UPDATE auth_connectors SET kind = $1 WHERE id = $2`, value: "github"},
		{
			name:  "issuer",
			query: `UPDATE auth_connectors SET issuer = $1 WHERE id = $2`,
			value: "https://changed-idp.example.com",
		},
	} {
		_, err := pool.Exec(ctx, test.query, test.value, connector.ID)
		require.True(t, isPgCode(err, "25006"), "update auth connector %s error = %v, want SQLSTATE 25006", test.name, err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_connectors(slug, kind, display_name, issuer, authorization_url, token_url, userinfo_url,
		    client_id, encrypted_client_secret, created_at, updated_at)
		VALUES ('invalid-oidc', 'oidc', 'Invalid OIDC', 'https://invalid-oidc.example.com',
		    'https://invalid-oidc.example.com/auth', '', '', 'client', '{}'::jsonb, $1, $1)
	`, now)
	require.True(t, isCheckViolation(err), "invalid oidc connector error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_connectors(slug, kind, display_name, issuer, authorization_url, token_url, userinfo_url,
		    client_id, encrypted_client_secret, created_at, updated_at)
		VALUES ('invalid-github', 'github', 'Invalid GitHub', 'https://github.com',
		    'https://github.com/login/oauth/authorize', '', 'https://api.github.com/user', 'client', '{}'::jsonb, $1, $1)
	`, now)
	require.True(t, isCheckViolation(err), "invalid github connector error = %v, want check violation", err)
	user := mustCreateIdentityUser(t, ctx, store, "schema-identity@example.com", "Schema Identity")
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_auth_identities(user_id, auth_connector_id, issuer, subject, created_at)
		VALUES ($1, $2, 'https://other-idp.example.com', 'subject', $3)
	`, user.ID, connector.ID, now); !storeutil.IsForeignKeyViolation(err) {
		t.Fatalf("mismatched identity issuer error = %v, want foreign key violation", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO personal_access_tokens(user_id, name, token_id, token_hash, created_at)
		VALUES ($1, '', 'empty-name-token-id', 'empty-name-token-hash', $2)
	`, user.ID, now)
	require.True(t, isCheckViolation(err), "empty personal access token name error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO browser_sessions(user_id, token_hash, csrf_token_hash, created_at, last_seen_at, expires_at)
		VALUES ($1, 'invalid-session-token', 'invalid-session-csrf', $2, $2, $2)
	`, user.ID, now)
	require.True(t, isCheckViolation(err), "invalid browser session expiry error = %v, want check violation", err)
}

func TestDeviceAuthFlowSchemaEnforcesApprovalIntegrity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	now := time.Date(2026, 6, 25, 9, 30, 0, 0, time.UTC)
	user := mustCreateIdentityUser(t, ctx, store, "device-schema@example.com", "Device Schema")
	otherUser := mustCreateIdentityUser(t, ctx, store, "device-schema-other@example.com", "Device Schema Other")
	otherSession, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    otherUser.ID,
		Token:     "device-schema-other-session",
		CSRFToken: "device-schema-other-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create other session")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-schema-session",
		CSRFToken: "device-schema-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create session")
	if _, err := pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at, approved_by_user_id, approved_browser_session_id, approved_at)
		VALUES ('device-schema-wrong-session', 'device-schema-wrong-user', 'test-client', 'client', 'token', $1, $2, $3,
		    $4, $1)
	`, now, now.Add(time.Hour), user.ID, otherSession.ID); !storeutil.IsForeignKeyViolation(err) {
		t.Fatalf("cross-user approved session error = %v, want foreign key violation", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at, consumed_at)
		VALUES ('device-schema-consumed-unapproved', 'device-schema-consumed-user', 'test-client', 'client', 'token', $1,
		    $2, $1)
	`, now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "consumed unapproved flow error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at, approved_by_user_id, approved_browser_session_id, approved_at, denied_at, consumed_at)
		VALUES ('device-schema-denied-consumed', 'device-schema-denied-consumed-user', 'test-client', 'client', 'token',
		    $1, $2, $3, $4, $1, $1, $1)
	`, now, now.Add(time.Hour), user.ID, session.ID)
	require.True(t, isCheckViolation(err), "denied consumed flow error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at)
		VALUES ('device-schema-long-client', 'device-schema-long-client-user', 'test-client', $1, 'token', $2, $3)
	`, strings.Repeat("a", resourcename.MaxCodePoints+1), now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "long client name error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at)
		VALUES ('device-schema-long-token', 'device-schema-long-token-user', 'test-client', 'client', $1, $2, $3)
	`, strings.Repeat("a", resourcename.MaxCodePoints+1), now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "long token name error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at)
		VALUES ('device-schema-control-client', 'device-schema-control-client-user', 'test-client', $1, 'token', $2, $3)
	`, "bad\nclient", now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "control character client name error = %v, want check violation", err)
	_, err = pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at)
		VALUES ('device-schema-control-client-id', 'device-schema-control-client-id-user', $1, 'client', 'token', $2, $3)
	`, "bad\nclient", now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "control character client id error = %v, want check violation", err)
}

func TestDeviceAuthClientIDValidationMatchesSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	clientID := strings.Repeat("é", 129)
	if _, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: clientID, ClientName: "CLI", TokenName: "CLI token",
	}); !errors.Is(err, storeerr.ErrInvalidDeviceAuthFlow) {
		t.Fatalf("long device client id error = %v, want ErrInvalidDeviceAuthFlow", err)
	}
	now := time.Date(2026, 6, 25, 9, 30, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
		INSERT INTO auth_device_flows(device_code_hash, user_code_hash, client_id, client_name, token_name, created_at,
		    expires_at)
		VALUES ('device-schema-long-client-id', 'device-schema-long-client-id-user', $1, 'client', 'token', $2, $3)
	`, clientID, now, now.Add(time.Hour))
	require.True(t, isCheckViolation(err), "long client id error = %v, want check violation", err)
}

func TestDeviceAuthFlowMintsSingleUsePersonalAccessToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "device@example.com", "Device User")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-session",
		CSRFToken: "device-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	_, err = store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID:   testDeviceOAuthClientID,
		ClientName: strings.Repeat("a", resourcename.MaxCodePoints+1),
		TokenName:  "CLI token",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidDeviceAuthFlow, "long device client name error")
	_, err = store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI", TokenName: "bad\ntoken",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidDeviceAuthFlow, "control character token name error")
	flow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI", TokenName: "CLI token",
	})
	require.NoError(t, err, "start device auth flow")
	mismatchedClient, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: "other-client"})
	require.NoError(t, err, "poll device auth flow with mismatched client")
	if mismatchedClient.Status != identitystore.DeviceAuthFlowStatusInvalid || mismatchedClient.Token != "" {
		t.Fatalf("mismatched client poll = %+v, want invalid grant without token", mismatchedClient)
	}
	pendingFlow, err := store.Identity().PendingDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPendingInput{UserCode: flow.UserCode})
	require.NoError(t, err, "load pending device auth flow")
	if pendingFlow.ClientName != "CLI" || pendingFlow.TokenName != "CLI token" ||
		pendingFlow.ExpiresAt.Sub(pendingFlow.CreatedAt) != identitystore.DeviceAuthFlowTTL {
		t.Fatalf("pending device auth flow = %+v", pendingFlow)
	}
	pending, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll pending device auth flow")
	if pending.Status != identitystore.DeviceAuthFlowStatusPending || pending.Token != "" {
		t.Fatalf("pending poll = %+v, want pending without token", pending)
	}
	var lastPolledAt *time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_polled_at FROM auth_device_flows WHERE device_code_hash = $1`,
		identitystore.HashBearerToken(flow.DeviceCode)).
		Scan(&lastPolledAt), "load pending device poll timestamp")
	require.NotNil(t, lastPolledAt, "pending device poll did not set last_polled_at")
	firstPollAt := *lastPolledAt
	slow, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll slow device auth flow")
	require.Equal(t, identitystore.DeviceAuthFlowStatusSlowDown, slow.Status, "second poll status")
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_polled_at FROM auth_device_flows WHERE device_code_hash = $1`,
		identitystore.HashBearerToken(flow.DeviceCode)).
		Scan(&lastPolledAt), "load slow device poll timestamp")
	require.NotNil(t, lastPolledAt, "slow device poll last_polled_at %s", firstPollAt)
	require.True(t, lastPolledAt.Equal(firstPollAt), "slow device poll last_polled_at %s", firstPollAt)
	_, err = pool.Exec(ctx, `
		UPDATE auth_device_flows
		SET last_polled_at = transaction_timestamp() - ($2::bigint * interval '1 second')
		WHERE device_code_hash = $1
	`, identitystore.HashBearerToken(flow.DeviceCode), int64(identitystore.DeviceAuthPollInterval/time.Second)+1)
	require.NoError(t, err, "age device poll timestamp")
	boundaryPending, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll boundary device auth flow")
	if boundaryPending.Status != identitystore.DeviceAuthFlowStatusPending || boundaryPending.Token != "" {
		t.Fatalf("boundary poll = %+v, want pending without token", boundaryPending)
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_polled_at FROM auth_device_flows WHERE device_code_hash = $1`,
		identitystore.HashBearerToken(flow.DeviceCode)).
		Scan(&lastPolledAt), "load boundary device poll timestamp")
	require.NotNil(t, lastPolledAt, "boundary device poll last_polled_at %s", firstPollAt)
	require.True(t, lastPolledAt.After(firstPollAt), "boundary device poll last_polled_at %s", firstPollAt)
	boundaryPollAt := *lastPolledAt
	nextPending, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll next device auth flow")
	if nextPending.Status != identitystore.DeviceAuthFlowStatusSlowDown || nextPending.Token != "" {
		t.Fatalf("next poll = %+v, want slow_down without token", nextPending)
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_polled_at FROM auth_device_flows WHERE device_code_hash = $1`,
		identitystore.HashBearerToken(flow.DeviceCode)).
		Scan(&lastPolledAt), "load next device poll timestamp")
	require.NotNil(t, lastPolledAt, "next device poll last_polled_at %s", boundaryPollAt)
	require.True(t, lastPolledAt.Equal(boundaryPollAt), "next device poll last_polled_at %s", boundaryPollAt)
	revokedSession, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-revoked-session",
		CSRFToken: "device-revoked-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create revoked browser session")
	require.NoError(t, store.Identity().RevokeBrowserSession(ctx, "device-revoked-session"), "revoke browser session")
	revokedFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI revoked",
	})
	require.NoError(t, err, "start revoked-session device auth flow")
	require.ErrorIs(t, store.Identity().ApproveDeviceAuthFlow(ctx, identitystore.ApproveDeviceAuthFlowInput{
		UserCode:                 revokedFlow.UserCode,
		UserID:                   user.ID,
		ApprovedBrowserSessionID: revokedSession.ID,
	}), storeerr.ErrUnauthorized, "approve with revoked session error")
	approvalRevokedSession, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-approval-revoked-session",
		CSRFToken: "device-approval-revoked-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create approval-revoked browser session")
	approvalRevokedFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI approval revoked",
	})
	require.NoError(t, err, "start approval-revoked device auth flow")
	require.NoError(t, store.Identity().ApproveDeviceAuthFlow(ctx, identitystore.ApproveDeviceAuthFlowInput{
		UserCode:                 approvalRevokedFlow.UserCode,
		UserID:                   user.ID,
		ApprovedBrowserSessionID: approvalRevokedSession.ID,
	}), "approve approval-revoked device auth flow")
	require.NoError(t, store.Identity().RevokeBrowserSession(ctx, "device-approval-revoked-session"),
		"revoke approval browser session")
	invalidated, err := store.Identity().PollDeviceAuthFlow(ctx, identitystore.DeviceAuthFlowPollInput{
		DeviceCode: approvalRevokedFlow.DeviceCode, ClientID: testDeviceOAuthClientID,
	})
	require.NoError(t, err, "poll invalidated device auth flow")
	if invalidated.Status != identitystore.DeviceAuthFlowStatusDenied || invalidated.Token != "" {
		t.Fatalf("invalidated poll = %+v, want denied without token", invalidated)
	}
	require.NoError(t, store.Identity().ApproveDeviceAuthFlow(ctx, identitystore.ApproveDeviceAuthFlowInput{
		UserCode:                 flow.UserCode,
		UserID:                   user.ID,
		ApprovedBrowserSessionID: session.ID,
	}), "approve device auth flow")
	_, err = store.Identity().PendingDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPendingInput{UserCode: flow.UserCode})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "pending approved device flow error")
	approved, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll approved device auth flow")
	if approved.Status != identitystore.DeviceAuthFlowStatusApproved || approved.Token == "" {
		t.Fatalf("approved poll = %+v, want approved token", approved)
	}
	require.NoError(t, bearertoken.Validate(approved.Token, bearertoken.KindPersonalAccess), "validate device-flow PAT")
	principal, err := store.Identity().AuthenticatePersonalAccessToken(ctx, approved.Token)
	require.NoError(t, err, "authenticate minted device token")
	if principal.Type != identitystore.PrincipalTypeUser || principal.ID != user.ID ||
		principal.PersonalAccessTokenID == uuid.Nil {
		t.Fatalf("minted token principal = %+v, want user PAT principal", principal)
	}
	var deviceTokenHash string
	require.NoError(t, pool.QueryRow(ctx, `SELECT token_hash FROM personal_access_tokens WHERE id = $1`,
		principal.PersonalAccessTokenID).Scan(&deviceTokenHash), "load device-flow PAT hash")
	require.Equal(t, identitystore.HashBearerToken(approved.Token), deviceTokenHash, "device-flow PAT hash")
	replay, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll consumed device auth flow")
	if replay.Status != identitystore.DeviceAuthFlowStatusExpired || replay.Token != "" {
		t.Fatalf("consumed poll = %+v, want expired without token", replay)
	}
}

func TestDeviceAuthFlowPollSerializesWithCompromiseRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateIdentityUser(t, ctx, store, "device-compromise@example.com", "Device Compromise")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-compromise-session",
		CSRFToken: "device-compromise-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	flow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI compromise",
	})
	require.NoError(t, err, "start device auth flow")
	require.NoError(t, store.Identity().ApproveDeviceAuthFlow(ctx, identitystore.ApproveDeviceAuthFlowInput{
		UserCode:                 flow.UserCode,
		UserID:                   user.ID,
		ApprovedBrowserSessionID: session.ID,
	}), "approve device auth flow")

	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin user lock")
	if _, err := lockTx.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, user.ID); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatalf("lock user: %v", err)
	}
	var blockingPID int32
	if err := lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatalf("get user lock backend: %v", err)
	}
	revokeCh := make(chan error, 1)
	go func() {
		revokeCh <- store.AccountSecurity().RevokeUserTokensForCompromiseWithPasswordIfPresent(ctx, user.ID, "")
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "FROM users", blockingPID)

	type pollResult struct {
		record identitystore.DeviceAuthFlowPollRecord
		err    error
	}
	pollCh := make(chan pollResult, 1)
	go func() {
		record, err := store.Identity().PollDeviceAuthFlow(ctx, identitystore.DeviceAuthFlowPollInput{
			DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID,
		})
		pollCh <- pollResult{record: record, err: err}
	}()
	integrationdb.WaitForLockWaiters(t, ctx, pool, "FROM users", 2)
	require.NoError(t, lockTx.Commit(ctx), "release user lock")
	require.NoError(t, <-revokeCh, "compromise revocation")
	result := <-pollCh
	require.NoError(t, result.err, "poll approved device auth flow")
	if result.record.Status != identitystore.DeviceAuthFlowStatusDenied || result.record.Token != "" {
		t.Fatalf("poll after compromise = %+v, want denied without token", result.record)
	}
}

func TestDeviceAuthFlowDenial(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	flow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI",
	})
	require.NoError(t, err, "start device auth flow")
	require.NoError(t, store.Identity().DenyDeviceAuthFlow(ctx,
		identitystore.DenyDeviceAuthFlowInput{UserCode: flow.UserCode}), "deny device auth flow")
	denied, err := store.Identity().PollDeviceAuthFlow(ctx,
		identitystore.DeviceAuthFlowPollInput{DeviceCode: flow.DeviceCode, ClientID: testDeviceOAuthClientID})
	require.NoError(t, err, "poll denied device auth flow")
	if denied.Status != identitystore.DeviceAuthFlowStatusDenied || denied.Token != "" {
		t.Fatalf("denied poll = %+v, want denied without token", denied)
	}
}

func TestDeviceAuthFlowApprovalRejectsExpiryAfterLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "device-lock-expiry@example.com", "Device Lock Expiry")

	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "device-lock-expiry-session",
		CSRFToken: "device-lock-expiry-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	flow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID: testDeviceOAuthClientID, ClientName: "CLI lock expiry",
	})
	require.NoError(t, err, "start device auth flow")
	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin device flow lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID), "get device flow lock backend")
	_, err = lockTx.Exec(ctx, `SELECT id FROM auth_device_flows WHERE user_code_hash = $1 FOR UPDATE`,
		identitystore.HashBearerToken(identitystore.NormalizeDeviceUserCode(flow.UserCode)))
	require.NoError(t, err, "lock device auth flow")
	done := make(chan error, 1)
	go func() {
		done <- store.Identity().ApproveDeviceAuthFlow(context.Background(), identitystore.ApproveDeviceAuthFlowInput{
			UserCode:                 flow.UserCode,
			UserID:                   user.ID,
			ApprovedBrowserSessionID: session.ID,
		})
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "user_code_hash", blockingPID)
	if _, err := lockTx.Exec(
		ctx,
		`UPDATE auth_device_flows SET expires_at = statement_timestamp() - interval '1 millisecond' WHERE user_code_hash = $1`,
		identitystore.HashBearerToken(identitystore.NormalizeDeviceUserCode(flow.UserCode)),
	); err != nil {
		t.Fatalf("expire locked device auth flow: %v", err)
	}
	require.NoError(t, lockTx.Commit(ctx), "release device auth flow lock")
	require.ErrorIs(t, <-done, storeerr.ErrUnauthorized, "device approval after lock-wait expiry error")
	var approvedAt *time.Time
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT approved_at FROM auth_device_flows WHERE user_code_hash = $1`,
		identitystore.HashBearerToken(identitystore.NormalizeDeviceUserCode(flow.UserCode)),
	).Scan(&approvedAt), "load expired device auth flow")
	require.Nil(t, approvedAt, "expired device auth flow approved_at")
}

func TestPasswordSignupAllowsDuplicateUnverifiedAndFirstVerificationWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)

	first, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "Signup@Example.com"})
	require.NoError(t, err, "start first signup")
	second, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "signup@example.com"})
	require.NoError(t, err, "start second signup")
	if first.User.ID == second.User.ID || first.Email.ID == second.Email.ID {
		t.Fatalf("duplicate unverified signups should create separate rows: first=%+v second=%+v", first, second)
	}
	_, err = authenticatePasswordForTest(t, ctx, store, "signup@example.com", "correct horse battery staple")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "unverified signup authenticated with err")

	firstHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash first password")
	completed, err := store.Identity().CompletePasswordSignup(ctx, identitystore.CompletePasswordSignupInput{
		Token:        first.Token,
		PasswordHash: firstHash,
		DisplayName:  "First",
	})
	require.NoError(t, err, "complete first signup")
	require.True(t, completed.Verified, "unexpected first completion: %+v", completed)
	require.Equal(t, first.User.ID, completed.User.ID, "unexpected first completion: %+v", completed)
	_, err = store.CreateVerifiedUser(ctx,
		CreateVerifiedUserInput{Email: "signup@example.com", DisplayName: "Duplicate"})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "duplicate verified email error")

	secondHash, err := authn.HashPassword("another correct horse staple")
	require.NoError(t, err, "hash second password")
	losing, err := store.Identity().CompletePasswordSignup(ctx, identitystore.CompletePasswordSignupInput{
		Token:        second.Token,
		PasswordHash: secondHash,
		DisplayName:  "Second",
	})
	require.NoError(t, err, "complete losing signup")
	require.False(t, losing.Verified, "losing signup should not verify or create a credential: %+v", losing)
	require.Equal(t, uuid.Nil, losing.User.ID, "losing signup should not verify or create a credential: %+v", losing)
	user, err := authenticatePasswordForTest(t, ctx, store, "signup@example.com", "correct horse battery staple")
	require.NoError(t, err, "authenticate winning password")
	require.Equal(t, first.User.ID, user.ID, "authenticated user")
	_, err = authenticatePasswordForTest(t, ctx, store, "signup@example.com", "another correct horse staple")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "losing password auth error")
}

func TestPasswordSignupRejectsExpiryAfterTokenLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	start, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "signup-lock-expiry@example.com"})
	require.NoError(t, err, "start signup")
	passwordHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")
	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin signup token lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID), "get signup token lock backend")
	_, err = lockTx.Exec(ctx, `SELECT id FROM user_auth_tokens WHERE token_hash = $1 FOR UPDATE`,
		identitystore.HashBearerToken(start.Token))
	require.NoError(t, err, "lock signup token")
	done := make(chan error, 1)
	go func() {
		_, err := store.Identity().CompletePasswordSignup(context.Background(), identitystore.CompletePasswordSignupInput{
			Token:        start.Token,
			PasswordHash: passwordHash,
		})
		done <- err
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "FOR UPDATE OF token", blockingPID)
	_, err = lockTx.Exec(
		ctx,
		`UPDATE user_auth_tokens SET expires_at = statement_timestamp() - interval '1 millisecond' WHERE token_hash = $1`,
		identitystore.HashBearerToken(start.Token),
	)
	require.NoError(t, err, "expire locked signup token")
	require.NoError(t, lockTx.Commit(ctx), "release signup token lock")
	require.ErrorIs(t, <-done, storeerr.ErrUnauthorized, "signup after lock-wait expiry error")
	var verifiedEmails, credentials int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM user_emails WHERE user_id = $1 AND verified_at IS NOT NULL`,
		start.User.ID).Scan(&verifiedEmails), "count verified signup emails")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int FROM user_credentials WHERE user_id = $1`, start.User.ID).
		Scan(&credentials), "count signup credentials")
	require.Equal(t, 0, verifiedEmails, "expired signup side effects: verified emails")
	require.Equal(t, 0, credentials, "expired signup side effects: verified emails")
}

func TestUserAuthTokenSchemaEnforcesEmailOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	now := time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)
	owner := mustCreateIdentityUser(t, ctx, store, "token-owner@example.com", "Token Owner")
	other := mustCreateIdentityUser(t, ctx, store, "token-other@example.com", "Token Other")
	emails, err := testQueries(store).ListVerifiedUserEmailsByUser(ctx,
		dbsqlc.ListVerifiedUserEmailsByUserParams{UserID: owner.ID})
	require.NoError(t, err, "list owner email")
	require.Len(t, emails, 1, "owner emails")
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_auth_tokens(user_id, user_email_id, purpose, token_hash, created_at, expires_at)
		VALUES ($1, $2, 'email_verification', 'mismatched-email-token', $3, $4)
	`, other.ID, emails[0].ID, now, now.Add(time.Hour)); !storeutil.IsForeignKeyViolation(err) {
		t.Fatalf("mismatched token email owner error = %v, want foreign key violation", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO user_auth_tokens(user_id, user_email_id, purpose, token_hash, created_at, expires_at)
		VALUES ($1, $2, 'email_verification', 'owned-email-token', $3, $4)
	`, owner.ID, emails[0].ID, now, now.Add(time.Hour))
	require.NoError(t, err, "insert owned email token")
	_, err = pool.Exec(ctx, `DELETE FROM user_emails WHERE id = $1`, emails[0].ID)
	require.NoError(t, err, "delete owner email")
	var tokenCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM user_auth_tokens WHERE token_hash = 'owned-email-token'`).
		Scan(&tokenCount), "count owned email token")
	require.Equal(t, 0, tokenCount, "owned email token count")
}

func TestPasswordSignupCanonicalizesInternationalizedDomain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)

	const (
		unicodeEmail   = "User@BÜCHER.example"
		canonicalEmail = "user@xn--bcher-kva.example"
		password       = "correct horse battery staple"
	)
	start, err := store.Identity().StartPasswordSignup(ctx, identitystore.PasswordSignupStartInput{Email: unicodeEmail})
	require.NoError(t, err, "start signup")
	require.Equal(t, canonicalEmail, start.Email.NormalizedEmail, "normalized email")
	passwordHash, err := authn.HashPassword(password)
	require.NoError(t, err, "hash password")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: passwordHash})
	require.NoError(t, err, "complete signup: record=%+v", completed)
	require.True(t, completed.Verified, "complete signup: record=%+v", completed)
	user, err := authenticatePasswordForTest(t, ctx, store, "user@bu\u0308cher.example", password)
	require.NoError(t, err, "authenticate with decomposed spelling")
	require.Equal(t, completed.User.ID, user.ID, "authenticated user")
	replay, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: canonicalEmail})
	require.NoError(t, err, "repeat signup with punycode spelling")
	require.True(t, replay.EmailAlreadyVerified, "repeat signup = %+v, want existing verified identity", replay)
}

func TestPasswordSignupConcurrentVerificationFirstCommitWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)

	first, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "race-signup@bu\u0308cher.example"})
	require.NoError(t, err, "start first signup")
	second, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "race-signup@xn--bcher-kva.example"})
	require.NoError(t, err, "start second signup")
	firstHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash first password")
	secondHash, err := authn.HashPassword("another correct horse staple")
	require.NoError(t, err, "hash second password")

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin token lock tx")
	if _, err := tx.Exec(ctx, `SELECT id FROM user_auth_tokens WHERE token_hash = ANY($1) FOR UPDATE`,
		[]string{identitystore.HashBearerToken(first.Token), identitystore.HashBearerToken(second.Token)}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock auth tokens: %v", err)
	}
	type signupResult struct {
		name   string
		record identitystore.CompletePasswordSignupRecord
		err    error
	}
	results := make(chan signupResult, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		record, err := store.Identity().CompletePasswordSignup(ctx, identitystore.CompletePasswordSignupInput{
			Token:        first.Token,
			PasswordHash: firstHash,
			DisplayName:  "First",
		})
		results <- signupResult{name: "first", record: record, err: err}
	}()
	go func() {
		defer wg.Done()
		record, err := store.Identity().CompletePasswordSignup(ctx, identitystore.CompletePasswordSignupInput{
			Token:        second.Token,
			PasswordHash: secondHash,
			DisplayName:  "Second",
		})
		results <- signupResult{name: "second", record: record, err: err}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "GetActiveUserAuthTokenByHashForUpdate", 2)
	select {
	case result := <-results:
		t.Fatalf("signup completion finished while auth tokens were locked: %+v", result)
	default:
	}
	require.NoError(t, tx.Commit(ctx), "commit token lock tx")
	wg.Wait()
	close(results)

	var verified, losing int
	var winningPassword string
	for result := range results {
		require.NoError(t, result.err, "%s completion error", result.name)
		if result.record.Verified {
			verified++
			if result.name == "first" {
				winningPassword = "correct horse battery staple"
			} else {
				winningPassword = "another correct horse staple"
			}
			continue
		}
		losing++
		require.Equal(t, uuid.Nil, result.record.User.ID, "%s losing completion returned user: %+v", result.name,
			result.record)
	}
	require.Equal(t, 1, verified, "verified")
	require.Equal(t, 1, losing, "losing")
	_, err = authenticatePasswordForTest(t, ctx, store, "race-signup@bücher.example", winningPassword)
	require.NoError(t, err, "authenticate winning password")
}

func TestPasswordResetConsumesTokenAndRevokesSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	start, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "reset@example.com"})
	require.NoError(t, err, "start signup")
	hash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: hash, DisplayName: "Reset"})
	require.NoError(t, err, "complete signup: record=%+v", completed)
	require.True(t, completed.Verified, "complete signup: record=%+v", completed)
	_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    completed.User.ID,
		Token:     "reset-session",
		CSRFToken: "reset-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")

	reset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "reset@example.com"})
	require.NoError(t, err, "start reset")
	require.True(t, reset.Found, "expected reset token: %+v", reset)
	require.NotEmpty(t, reset.Token, "expected reset token: %+v", reset)
	newHash, err := authn.HashPassword("new correct horse staple")
	require.NoError(t, err, "hash new password")
	user, err := store.Identity().CompletePasswordReset(ctx, identitystore.CompletePasswordResetInput{
		Token:            reset.Token,
		PasswordHash:     newHash,
		SessionToken:     "reset-new-session",
		SessionCSRFToken: "reset-new-csrf",
		SessionTTL:       time.Hour,
	})
	require.NoError(t, err, "complete reset")
	require.Equal(t, completed.User.ID, user.ID, "reset user")
	_, err = store.Identity().CompletePasswordReset(ctx,
		identitystore.CompletePasswordResetInput{Token: reset.Token, PasswordHash: newHash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "reused reset token error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "reset-session")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "old reset session error")
	principal, _, err := store.Identity().AuthenticateBrowserSession(ctx, "reset-new-session")
	require.NoError(t, err, "new reset session")
	require.Equal(t, completed.User.ID, principal.ID, "new reset principal=%+v", principal)
	require.Equal(t, identitystore.PrincipalTypeUser, principal.Type, "new reset principal=%+v", principal)
	require.NotEqual(t, uuid.Nil, principal.BrowserSessionID, "new reset principal=%+v", principal)
	_, err = authenticatePasswordForTest(t, ctx, store, "reset@example.com", "new correct horse staple")
	require.NoError(t, err, "authenticate reset password")
}

func TestConcurrentPasswordResetRequestsLeaveOneUsableToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	user := createPasswordResetUserForTest(t, ctx, store, "concurrent-reset-requests@example.com",
		"correct horse battery staple")

	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin password reset request lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	_, err = dbsqlc.New(lockTx).LockUserForUpdate(ctx, dbsqlc.LockUserForUpdateParams{ID: user.ID})
	require.NoError(t, err, "lock password reset request user")
	const applicationName = "concurrent-password-reset-requests"
	writerConfig := pool.Config()
	writerConfig.MaxConns = 2
	writerConfig.ConnConfig.RuntimeParams["application_name"] = applicationName
	writerPool, err := pgxpool.NewWithConfig(ctx, writerConfig)
	require.NoError(t, err, "open password reset request writers")
	t.Cleanup(writerPool.Close)
	writerStore := newIntegrationStore(writerPool)
	type resetResult struct {
		record identitystore.PasswordResetStartRecord
		err    error
	}
	results := make(chan resetResult, 2)
	for range 2 {
		go func() {
			record, resetErr := writerStore.Identity().StartPasswordReset(context.Background(),
				identitystore.PasswordResetStartInput{Email: "concurrent-reset-requests@example.com"})
			results <- resetResult{record: record, err: resetErr}
		}()
	}
	integrationdb.WaitForApplicationNamedLockWaiters(t, ctx, pool, applicationName, "LockUserForUpdate", 2)
	require.NoError(t, lockTx.Commit(ctx), "release password reset request user")

	records := make([]identitystore.PasswordResetStartRecord, 0, 2)
	for range 2 {
		result := <-results
		require.NoError(t, result.err, "concurrent password reset request")
		require.True(t, result.record.Found, "concurrent password reset record = %+v", result.record)
		require.NotEmpty(t, result.record.Token, "concurrent password reset record = %+v", result.record)
		records = append(records, result.record)
	}
	var activeCount int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*) FROM user_auth_tokens
WHERE user_id = $1 AND purpose = 'password_reset' AND consumed_at IS NULL`,
		user.ID,
	).Scan(&activeCount), "count active password reset tokens")
	require.Equal(t, 1, activeCount, "active password reset token count")
	usable := 0
	for _, record := range records {
		if _, err := store.Identity().ActiveAuthTokenEmail(ctx, record.Token,
			identitystore.UserAuthTokenPurposePasswordReset); err == nil {
			usable++
		} else if !errors.Is(err, storeerr.ErrUnauthorized) {
			t.Fatalf("validate concurrent password reset token: %v", err)
		}
	}
	require.Equal(t, 1, usable, "usable concurrent password reset tokens")
}

func TestPasswordResetRequestAndCompletionSerialize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	const (
		email       = "reset-request-completion-race@example.com"
		oldPassword = "correct horse battery staple"
		newPassword = "new correct horse battery staple"
	)
	user := createPasswordResetUserForTest(t, ctx, store, email, oldPassword)
	initialReset, err := store.Identity().StartPasswordReset(ctx, identitystore.PasswordResetStartInput{Email: email})
	require.NoError(t, err, "start initial password reset: record=%+v", initialReset)
	require.True(t, initialReset.Found, "start initial password reset: record=%+v", initialReset)
	newHash, err := authn.HashPassword(newPassword)
	require.NoError(t, err, "hash reset password")

	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin password reset race lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	_, err = dbsqlc.New(lockTx).LockUserForUpdate(ctx, dbsqlc.LockUserForUpdateParams{ID: user.ID})
	require.NoError(t, err, "lock password reset race user")
	const applicationName = "password-reset-request-completion-race"
	writerConfig := pool.Config()
	writerConfig.MaxConns = 2
	writerConfig.ConnConfig.RuntimeParams["application_name"] = applicationName
	writerPool, err := pgxpool.NewWithConfig(ctx, writerConfig)
	require.NoError(t, err, "open password reset race writers")
	t.Cleanup(writerPool.Close)
	writerStore := newIntegrationStore(writerPool)
	completionDone := make(chan error, 1)
	go func() {
		_, completeErr := writerStore.Identity().CompletePasswordReset(
			context.Background(),
			identitystore.CompletePasswordResetInput{
				Token:            initialReset.Token,
				PasswordHash:     newHash,
				SessionToken:     "reset-race-session",
				SessionCSRFToken: "reset-race-csrf",
				SessionTTL:       time.Hour,
			},
		)
		completionDone <- completeErr
	}()
	type requestResult struct {
		record identitystore.PasswordResetStartRecord
		err    error
	}
	requestDone := make(chan requestResult, 1)
	go func() {
		record, requestErr := writerStore.Identity().StartPasswordReset(context.Background(),
			identitystore.PasswordResetStartInput{Email: email})
		requestDone <- requestResult{record: record, err: requestErr}
	}()
	integrationdb.WaitForApplicationNamedLockWaiters(t, ctx, pool, applicationName, "LockUserForUpdate", 2)
	require.NoError(t, lockTx.Commit(ctx), "release password reset race user")

	completionErr := <-completionDone
	if completionErr != nil && !errors.Is(completionErr, storeerr.ErrUnauthorized) {
		t.Fatalf("complete password reset during request race: %v", completionErr)
	}
	request := <-requestDone
	require.NoError(t, request.err, "request password reset during completion race")
	require.True(t, request.record.Found, "password reset race request = %+v", request.record)
	require.NotEmpty(t, request.record.Token, "password reset race request = %+v", request.record)
	_, err = store.Identity().ActiveAuthTokenEmail(ctx, request.record.Token,
		identitystore.UserAuthTokenPurposePasswordReset)
	require.NoError(t, err, "new password reset token after request/completion race")
	if completionErr == nil {
		_, err := authenticatePasswordForTest(t, ctx, store, email, newPassword)
		require.NoError(t, err, "authenticate completed reset password")
	} else if _, err := authenticatePasswordForTest(t, ctx, store, email, oldPassword); err != nil {
		t.Fatalf("authenticate unchanged password after losing reset completion: %v", err)
	}
}

func TestPasswordResetRejectsExpiryAfterTokenLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	start, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "reset-lock-expiry@example.com"})
	require.NoError(t, err, "start signup")
	oldHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash old password")
	_, err = store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: oldHash})
	require.NoError(t, err, "complete signup")
	reset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "reset-lock-expiry@example.com"})
	require.NoError(t, err, "start password reset: record=%+v", reset)
	require.True(t, reset.Found, "start password reset: record=%+v", reset)
	newHash, err := authn.HashPassword("new correct horse battery staple")
	require.NoError(t, err, "hash new password")
	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin reset token lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID), "get reset token lock backend")
	_, err = lockTx.Exec(ctx, `SELECT id FROM user_auth_tokens WHERE token_hash = $1 FOR UPDATE`,
		identitystore.HashBearerToken(reset.Token))
	require.NoError(t, err, "lock reset token")
	done := make(chan error, 1)
	go func() {
		_, err := store.Identity().CompletePasswordReset(context.Background(), identitystore.CompletePasswordResetInput{
			Token:            reset.Token,
			PasswordHash:     newHash,
			SessionToken:     "reset-lock-expiry-session",
			SessionCSRFToken: "reset-lock-expiry-csrf",
			SessionTTL:       time.Hour,
		})
		done <- err
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "FOR UPDATE OF token", blockingPID)
	_, err = lockTx.Exec(
		ctx,
		`UPDATE user_auth_tokens SET expires_at = statement_timestamp() - interval '1 millisecond' WHERE token_hash = $1`,
		identitystore.HashBearerToken(reset.Token),
	)
	require.NoError(t, err, "expire locked reset token")
	require.NoError(t, lockTx.Commit(ctx), "release reset token lock")
	require.ErrorIs(t, <-done, storeerr.ErrUnauthorized, "reset after lock-wait expiry error")
	_, err = authenticatePasswordForTest(t, ctx, store, "reset-lock-expiry@example.com", "correct horse battery staple")
	require.NoError(t, err, "authenticate unchanged password")
	_, err = authenticatePasswordForTest(t, ctx, store, "reset-lock-expiry@example.com",
		"new correct horse battery staple")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "authenticate rolled-back password error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "reset-lock-expiry-session")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "rolled-back reset session error")
}

func TestPasswordLoginAndResetSerializeSessionCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)

	start, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "login-reset-race@example.com"})
	require.NoError(t, err, "start signup")
	oldHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash old password")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: oldHash})
	require.NoError(t, err, "complete signup")
	reset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "login-reset-race@example.com"})
	require.NoError(t, err, "start reset")
	newHash, err := authn.HashPassword("new correct horse staple")
	require.NoError(t, err, "hash new password")

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin lock tx")
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, completed.User.ID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock user: %v", err)
	}
	loginCh := make(chan error, 1)
	go func() {
		_, err := store.Identity().AuthenticatePasswordAndCreateSession(ctx, identitystore.PasswordLoginSessionInput{
			Email:            "login-reset-race@example.com",
			Password:         "correct horse battery staple",
			SessionToken:     "race-login-session",
			SessionCSRFToken: "race-login-csrf",
			SessionTTL:       time.Hour,
		})
		loginCh <- err
	}()
	resetCh := make(chan error, 1)
	go func() {
		_, err := store.Identity().CompletePasswordReset(ctx, identitystore.CompletePasswordResetInput{
			Token:            reset.Token,
			PasswordHash:     newHash,
			SessionToken:     "race-reset-session",
			SessionCSRFToken: "race-reset-csrf",
			SessionTTL:       time.Hour,
		})
		resetCh <- err
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 2)
	assertErrorResultBlocked(t, "password login", loginCh)
	assertErrorResultBlocked(t, "password reset", resetCh)
	require.NoError(t, tx.Commit(ctx), "commit lock tx")
	loginErr := <-loginCh
	if loginErr != nil && !errors.Is(loginErr, storeerr.ErrUnauthorized) {
		t.Fatalf("password login error=%v", loginErr)
	}
	require.NoError(t, <-resetCh, "password reset error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "race-login-session")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "stale login session error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "race-reset-session")
	require.NoError(t, err, "reset session auth")
	_, err = authenticatePasswordForTest(t, ctx, store, "login-reset-race@example.com", "correct horse battery staple")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "old password auth error")
	_, err = authenticatePasswordForTest(t, ctx, store, "login-reset-race@example.com", "new correct horse staple")
	require.NoError(t, err, "new password auth")
}

func TestPasswordChangeAndResetSerializePasswordMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)

	start, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "change-reset-race@example.com"})
	require.NoError(t, err, "start signup")
	oldHash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash old password")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: oldHash})
	require.NoError(t, err, "complete signup")
	reset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "change-reset-race@example.com"})
	require.NoError(t, err, "start reset")
	changeHash, err := authn.HashPassword("changed correct horse staple")
	require.NoError(t, err, "hash changed password")
	resetHash, err := authn.HashPassword("reset correct horse staple")
	require.NoError(t, err, "hash reset password")

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin lock tx")
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, completed.User.ID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock user: %v", err)
	}
	changeCh := make(chan error, 1)
	go func() {
		_, err := store.Identity().ChangePassword(ctx, identitystore.ChangePasswordInput{
			UserID:           completed.User.ID,
			CurrentPassword:  "correct horse battery staple",
			PasswordHash:     changeHash,
			SessionToken:     "race-change-session",
			SessionCSRFToken: "race-change-csrf",
			SessionTTL:       time.Hour,
		})
		changeCh <- err
	}()
	resetCh := make(chan error, 1)
	go func() {
		_, err := store.Identity().CompletePasswordReset(ctx, identitystore.CompletePasswordResetInput{
			Token:            reset.Token,
			PasswordHash:     resetHash,
			SessionToken:     "race-change-reset-session",
			SessionCSRFToken: "race-change-reset-csrf",
			SessionTTL:       time.Hour,
		})
		resetCh <- err
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 2)
	assertErrorResultBlocked(t, "password change", changeCh)
	assertErrorResultBlocked(t, "password reset", resetCh)
	require.NoError(t, tx.Commit(ctx), "commit lock tx")
	changeErr := <-changeCh
	if changeErr != nil && !errors.Is(changeErr, storeerr.ErrUnauthorized) {
		t.Fatalf("password change error=%v", changeErr)
	}
	require.NoError(t, <-resetCh, "password reset error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "race-change-session")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "stale change session error")
	_, _, err = store.Identity().AuthenticateBrowserSession(ctx, "race-change-reset-session")
	require.NoError(t, err, "reset session auth")
	_, err = authenticatePasswordForTest(t, ctx, store, "change-reset-race@example.com", "changed correct horse staple")
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "changed password auth error")
	_, err = authenticatePasswordForTest(t, ctx, store, "change-reset-race@example.com", "reset correct horse staple")
	require.NoError(t, err, "reset password auth")
}

func TestPasswordAuthTokenLifecycleRejectsExpiredReusedAndWrongPurpose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	hash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")

	expiredSignup, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "expired-verify@example.com"})
	require.NoError(t, err, "start expired signup")
	_, err = pool.Exec(ctx, `
		UPDATE user_auth_tokens
		SET created_at = transaction_timestamp() - interval '2 minutes',
		    expires_at = transaction_timestamp() - interval '1 minute'
		WHERE token_hash = $1`, identitystore.HashBearerToken(expiredSignup.Token))
	require.NoError(t, err, "expire signup token")
	_, err = store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: expiredSignup.Token, PasswordHash: hash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expired verification token error")

	signup, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "reuse-verify@example.com"})
	require.NoError(t, err, "start signup")
	_, err = store.Identity().CompletePasswordReset(ctx,
		identitystore.CompletePasswordResetInput{Token: signup.Token, PasswordHash: hash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "verification token used for reset error")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: signup.Token, PasswordHash: hash})
	require.NoError(t, err, "complete signup: record=%+v", completed)
	require.True(t, completed.Verified, "complete signup: record=%+v", completed)
	_, err = store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: signup.Token, PasswordHash: hash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "reused verification token error")

	expiredReset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "reuse-verify@example.com"})
	require.NoError(t, err, "start expired reset")
	_, err = pool.Exec(ctx, `
		UPDATE user_auth_tokens
		SET created_at = transaction_timestamp() - interval '2 minutes',
		    expires_at = transaction_timestamp() - interval '1 minute'
		WHERE token_hash = $1`, identitystore.HashBearerToken(expiredReset.Token))
	require.NoError(t, err, "expire reset token")
	require.True(t, expiredReset.Found, "expected reset token for verified password user")
	_, err = store.Identity().CompletePasswordReset(ctx,
		identitystore.CompletePasswordResetInput{Token: expiredReset.Token, PasswordHash: hash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "expired reset token error")
	reset, err := store.Identity().StartPasswordReset(ctx,
		identitystore.PasswordResetStartInput{Email: "reuse-verify@example.com"})
	require.NoError(t, err, "start reset")
	_, err = store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: reset.Token, PasswordHash: hash})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "reset token used for verification error")
}

func TestCleanupInactiveAuthStatePurgesOnlyAbandonedSignupState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	hash, err := authn.HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")

	abandoned, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "abandoned-cleanup@example.com"})
	require.NoError(t, err, "start abandoned signup")
	active, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "active-cleanup@example.com"})
	require.NoError(t, err, "start active signup")
	consumed, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "consumed-cleanup@example.com"})
	require.NoError(t, err, "start consumed signup")
	_, err = store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: consumed.Token, PasswordHash: hash})
	require.NoError(t, err, "complete consumed signup")
	connector, err := store.Identity().UpsertAuthConnector(ctx, identitystore.CreateAuthConnectorInput{
		Slug:         "cleanup-oidc",
		Kind:         identitystore.AuthConnectorKindOIDC,
		DisplayName:  "Cleanup OIDC",
		Issuer:       "https://idp.example.com",
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Enabled:      true,
	})
	require.NoError(t, err, "create auth connector")
	patProtected, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "pat-protected-cleanup@example.com"})
	require.NoError(t, err, "start pat protected signup")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: patProtected.User.ID, Name: "cleanup protected"})
	require.NoError(t, err, "create pat cleanup guard")
	identityProtected, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "identity-protected-cleanup@example.com"})
	require.NoError(t, err, "start identity protected signup")
	_, err = store.Identity().CreateUserAuthIdentity(ctx, identitystore.CreateUserAuthIdentityInput{
		UserID:          identityProtected.User.ID,
		AuthConnectorID: connector.ID,
		Issuer:          "https://idp.example.com",
		Subject:         "cleanup-protected",
		EmailAtLink:     "identity-protected-cleanup@example.com",
		EmailVerified:   true,
	})
	require.NoError(t, err, "create auth identity cleanup guard")
	sessionProtected, err := store.Identity().StartPasswordSignup(ctx,
		identitystore.PasswordSignupStartInput{Email: "session-protected-cleanup@example.com"})
	require.NoError(t, err, "start session protected signup")
	_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    sessionProtected.User.ID,
		Token:     "session-protected-cleanup",
		CSRFToken: "session-protected-cleanup-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session cleanup guard")
	expiredSessionUser := mustCreateIdentityUser(t, ctx, store, "expired-session-cleanup@example.com",
		"Expired Session")

	_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    expiredSessionUser.ID,
		Token:     "expired-session-cleanup",
		CSRFToken: "expired-session-cleanup-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create expired browser session")
	_, err = pool.Exec(ctx, `
		UPDATE browser_sessions
		SET created_at = transaction_timestamp() - interval '2 hours',
		    last_seen_at = transaction_timestamp() - interval '2 hours',
		    expires_at = transaction_timestamp() - interval '1 hour'
		WHERE token_hash = $1`, identitystore.HashBearerToken("expired-session-cleanup"))
	require.NoError(t, err, "expire browser session")
	revokedSessionUser := mustCreateIdentityUser(t, ctx, store, "revoked-session-cleanup@example.com",
		"Revoked Session")

	_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    revokedSessionUser.ID,
		Token:     "revoked-session-cleanup",
		CSRFToken: "revoked-session-cleanup-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create revoked browser session")
	require.NoError(t, store.Identity().RevokeBrowserSession(ctx, "revoked-session-cleanup"), "revoke browser session")
	referencedSessionUser := mustCreateIdentityUser(t, ctx, store, "referenced-session-cleanup@example.com",
		"Referenced Session")

	referencedSession, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    referencedSessionUser.ID,
		Token:     "referenced-session-cleanup",
		CSRFToken: "referenced-session-cleanup-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create referenced browser session")
	referencedDeviceFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID:   testDeviceOAuthClientID,
		ClientName: "Referenced",
		TokenName:  "Referenced",
	})
	require.NoError(t, err, "start referenced device flow")
	require.NoError(t, store.Identity().ApproveDeviceAuthFlow(ctx, identitystore.ApproveDeviceAuthFlowInput{
		UserCode:                 referencedDeviceFlow.UserCode,
		UserID:                   referencedSessionUser.ID,
		ApprovedBrowserSessionID: referencedSession.ID,
	}), "approve referenced device flow")
	require.NoError(t, store.Identity().RevokeBrowserSession(ctx, "referenced-session-cleanup"),
		"revoke referenced browser session")
	expiredDeviceFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID:   testDeviceOAuthClientID,
		ClientName: "Expired",
		TokenName:  "Expired",
	})
	require.NoError(t, err, "start expired device flow")
	_, err = pool.Exec(ctx, `
		UPDATE auth_device_flows
		SET created_at = transaction_timestamp() - interval '2 minutes',
		    expires_at = transaction_timestamp() - interval '1 minute'
		WHERE device_code_hash = $1`, identitystore.HashBearerToken(expiredDeviceFlow.DeviceCode))
	require.NoError(t, err, "expire device flow")
	activeDeviceFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID:   testDeviceOAuthClientID,
		ClientName: "Active",
		TokenName:  "Active",
	})
	require.NoError(t, err, "start active device flow")
	deniedDeviceFlow, err := store.Identity().StartDeviceAuthFlow(ctx, identitystore.StartDeviceAuthFlowInput{
		ClientID:   testDeviceOAuthClientID,
		ClientName: "Denied",
		TokenName:  "Denied",
	})
	require.NoError(t, err, "start denied device flow")
	require.NoError(t, store.Identity().DenyDeviceAuthFlow(ctx,
		identitystore.DenyDeviceAuthFlowInput{UserCode: deniedDeviceFlow.UserCode}), "deny device flow")

	_, err = pool.Exec(ctx, `
		UPDATE users
		SET created_at = transaction_timestamp() - interval '8 days'
		WHERE id IN ($1, $2, $3, $4)`,
		abandoned.User.ID,
		patProtected.User.ID,
		identityProtected.User.ID,
		sessionProtected.User.ID,
	)
	require.NoError(t, err, "age inactive auth users")
	_, err = pool.Exec(ctx, `
		UPDATE user_auth_tokens
		SET created_at = transaction_timestamp() - interval '2 days',
		    expires_at = transaction_timestamp() - interval '1 day'
		WHERE user_id IN ($1, $2, $3, $4)
		  AND consumed_at IS NULL`,
		abandoned.User.ID,
		patProtected.User.ID,
		identityProtected.User.ID,
		sessionProtected.User.ID,
	)
	require.NoError(t, err, "age inactive auth state")

	result, err := store.Identity().CleanupInactiveAuthState(ctx)
	require.NoError(t, err, "cleanup inactive auth state")
	if result.DeletedInactiveTokens != 5 || result.DeletedBrowserSessions != 2 || result.DeletedAbandonedUsers != 1 ||
		result.DeletedDeviceFlows != 1 {
		t.Fatalf(
			"cleanup result = %+v, want 5 inactive tokens, 2 browser sessions, 1 abandoned user, and 1 device flow",
			result,
		)
	}

	assertUserRowCount(t, ctx, pool, abandoned.User.ID, 0)
	assertUserRowCount(t, ctx, pool, active.User.ID, 1)
	assertUserRowCount(t, ctx, pool, consumed.User.ID, 1)
	assertUserRowCount(t, ctx, pool, patProtected.User.ID, 1)
	assertUserRowCount(t, ctx, pool, identityProtected.User.ID, 1)
	assertUserRowCount(t, ctx, pool, sessionProtected.User.ID, 1)
	assertAuthTokenRowCount(t, ctx, pool, abandoned.Token, 0)
	assertAuthTokenRowCount(t, ctx, pool, active.Token, 1)
	assertAuthTokenRowCount(t, ctx, pool, consumed.Token, 0)
	assertBrowserSessionRowCountByToken(t, ctx, pool, "session-protected-cleanup", 1)
	assertBrowserSessionRowCountByToken(t, ctx, pool, "expired-session-cleanup", 0)
	assertBrowserSessionRowCountByToken(t, ctx, pool, "revoked-session-cleanup", 0)
	assertBrowserSessionRowCountByToken(t, ctx, pool, "referenced-session-cleanup", 1)
	assertAuthDeviceFlowRowCountByDeviceCode(t, ctx, pool, expiredDeviceFlow.DeviceCode, 0)
	assertAuthDeviceFlowRowCountByDeviceCode(t, ctx, pool, activeDeviceFlow.DeviceCode, 1)
	assertAuthDeviceFlowRowCountByDeviceCode(t, ctx, pool, deniedDeviceFlow.DeviceCode, 1)
	assertAuthDeviceFlowRowCountByDeviceCode(t, ctx, pool, referencedDeviceFlow.DeviceCode, 1)
}

func TestCompromiseRevocationBlocksStalePersonalAccessTokenCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)

	user := mustCreateProjectOperatorUser(t, ctx, store, "compromise@example.com", "Compromise")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Compromise Machine",
		IdempotencyKey: "idem-compromise-machine",
	})
	require.NoError(t, err, "create machine")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "compromise-session",
		CSRFToken: "compromise-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	idleSession, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "compromise-idle-session",
		CSRFToken: "compromise-idle-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create idle browser session")
	pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "compromise"})
	require.NoError(t, err, "create pat")
	sessionPrincipal := identitystore.PrincipalRecord{
		Type:             identitystore.PrincipalTypeUser,
		ID:               user.ID,
		BrowserSessionID: session.ID,
	}
	idleSessionPrincipal := identitystore.PrincipalRecord{
		Type:             identitystore.PrincipalTypeUser,
		ID:               user.ID,
		BrowserSessionID: idleSession.ID,
	}
	patPrincipal := identitystore.PrincipalRecord{
		Type:                  identitystore.PrincipalTypeUser,
		ID:                    user.ID,
		PersonalAccessTokenID: pat.Record.ID,
	}
	unboundUserPrincipal := userPrincipal(user.ID)
	nonUserPrincipal := identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeMachineDaemon, ID: machine.ID}
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: sessionPrincipal,
		Name:           "active-session-created",
	})
	require.NoError(t, err, "create pat with active session")
	createdDaemonToken, err := store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     testOrgID,
			MachineID: machine.ID,
			Name:      "active",
		},
	)
	require.NoError(t, err, "create daemon token with active session")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: patPrincipal,
		Name:           "pat-created-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "active PAT principal PAT create error")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: unboundUserPrincipal,
		Name:           "unbound-user-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "unbound user principal PAT create error")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: nonUserPrincipal,
		Name:           "non-user-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "non-user principal PAT create error")
	_, err = pool.Exec(ctx, `
		UPDATE browser_sessions
		SET created_at = transaction_timestamp() - interval '8 days',
		    last_seen_at = transaction_timestamp() - interval '8 days'
		WHERE id = $1
	`, idleSession.ID)
	require.NoError(t, err, "age idle browser session")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: idleSessionPrincipal,
		Name:           "idle-session-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "idle browser session PAT create error")

	require.NoError(t, store.AccountSecurity().RevokeUserTokensForCompromiseWithPasswordIfPresent(ctx, user.ID,
		""), "revoke compromised user tokens")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, createdDaemonToken.Token)
	require.NoError(t, err, "daemon token after compromise")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: sessionPrincipal,
		Name:           "stale-session-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "stale browser session PAT create error")
	_, err = store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx, identitystore.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		ActorPrincipal: patPrincipal,
		Name:           "stale-pat-pat",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "stale PAT create error")
}

func TestMachineDaemonTokenRequiresEligibleMachineLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 24, 12, 30, 0, 0, time.UTC)

	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Lifecycle Pool",
				Provider:         "test.provider",
				MaxTotalMachines: 1,
			},
			storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)},
		),
	))

	require.NoError(t, err, "create machine pool")
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
			    lifecycle_changed_at, cpu, memory_mb, cwd, env, secret_env, provider_options, metadata, next_reconcile_after,
			    provision_attempts, created_at, updated_at)
			VALUES ($1, $2, 'pool', 'Lifecycle Machine', $3, 'provisioning', $4, 1, 1024, '', '{}'::jsonb, '{}'::jsonb, '{}'
			    ::jsonb, '{}'::jsonb, $4, 1, $4, $4)
			RETURNING id
		`, testOrgID, machinePool.ID, machinePool.Provider, now).Scan(&machineID), "insert pool machine")
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        machineID,
			ProvisionAttempt: 1,
			TokenName:        "daemon",
		},
	)
	require.NoError(t, err, "create daemon token")
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, machineID, 1, "lifecycle-machine-resource")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate provisioning machine daemon token")
	installationID, err := store.Identity().GetInstallationID(ctx)
	require.NoError(t, err, "get installation id")
	bootstrap, err := store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     machineID,
		DaemonTokenID: providerProvisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap provisioning machine daemon")
	require.Equal(t, bootstrap.InstallationID, installationID, "bootstrap installation id")
	_, err = pool.Exec(ctx, `
		UPDATE machines
		SET lifecycle_state = 'provision_failed', lifecycle_changed_at = statement_timestamp(),
		    next_reconcile_after = statement_timestamp(), updated_at = statement_timestamp()
		WHERE id = $1`, machineID)
	require.NoError(t, err, "mark machine provision failed")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate provision-failed machine daemon token")
	claim, claimed, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, machineID)
	require.NoError(t, err, "claim provisioning retry")
	require.True(t, claimed)
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, machineID,
		claim.Machine.ProviderResourceID, "", claim.Machine.ProvisionAttempts), "complete provisioning retry")
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.NoError(t, err, "authenticate active daemon token")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err)
	_, marked, err := store.Execution().MarkPoolMachineDeleting(ctx, executionstore.MachineDeletingInput{
		OrgID: testOrgID, MachineID: machineID, ExpectedLifecycleVersion: machine.LifecycleVersion,
		LifecycleReasonCode: "test_cleanup", LifecycleReasonMessage: "test cleanup",
	})
	require.NoError(t, err, "mark machine deleting")
	require.True(t, marked)
	_, err = store.Execution().AuthenticateMachineDaemonToken(ctx, providerProvisioning.DaemonToken.Token)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "inactive machine daemon auth error")
}

type tokenCreationRaceResult struct {
	token string
	err   error
}

func TestOrgAPIKeyCreationAndMembershipUsePrincipalBeforeOrganizationOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedDefaultProject(t, ctx, NewStore(pool))
	store := NewStore(pool)
	user := mustCreateIdentityUser(t, ctx, store, "org-key-lock-order@example.com", "Org Key Lock Order")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockUserForUpdate(ctx, dbsqlc.LockUserForUpdateParams{ID: user.ID})
	require.NoError(t, err, "lock principal for contention")

	keyDone := integrationdb.RunAsyncError(func() error {
		_, createErr := store.Identity().CreateOrgAPIKeyWithPlaintext(
			context.Background(),
			identitystore.CreateOrgAPIKeyInput{
				OrgID:           testOrgID,
				CreatedByUserID: user.ID,
				Name:            "lock-order-key",
				OrgRole:         "member",
			},
		)
		return createErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)

	_, err = controlTx.Exec(ctx, `SELECT id FROM orgs WHERE id = $1 FOR UPDATE NOWAIT`, testOrgID)
	require.NoError(t, err, "organization locked before blocked principal")

	membershipDone := integrationdb.RunAsyncError(func() error {
		_, addErr := store.Identity().AddOrgMembership(context.Background(),
			identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: "member"})
		return addErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 2)

	require.NoError(t, controlTx.Commit(ctx), "release principal lock")
	for operation, done := range map[string]<-chan error{
		"create organization API key": keyDone,
		"add organization membership": membershipDone,
	} {
		require.NoError(t, integrationdb.Await(t, done, operation), "%s", operation)
	}
}

func TestRemoveOrgMemberLocksPrincipalBeforeMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedDefaultProject(t, ctx, NewStore(pool))
	store := NewStore(pool)
	member := mustCreateIdentityUser(t, ctx, store, "remove-member-lock-order@example.com", "Remove Member Lock Order")
	_, err := store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add organization member")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	controlQ := dbsqlc.New(controlTx)
	_, err = controlQ.LockUserForUpdate(ctx, dbsqlc.LockUserForUpdateParams{ID: member.ID})
	require.NoError(t, err, "lock member principal")

	removeDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().RemoveOrgMember(context.Background(),
			identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: member.ID})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)

	probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProbe()
	_, err = controlQ.LockUserOrgMembership(probeCtx,
		dbsqlc.LockUserOrgMembershipParams{OrgID: testOrgID, UserID: member.ID})
	require.NoError(t, err, "lock membership while removal waits for principal")
	require.NoError(t, controlTx.Commit(ctx), "release member lock control transaction")
	require.NoError(t, integrationdb.Await(t, removeDone, "member removal"), "remove organization member")
}

func TestMemberRemovalFencesUserOwnedSecretAndSkillCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	member := createSecretTestUser(t, ctx, store, "Admission Race Member", "member")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockUserOrgMembership(ctx,
		dbsqlc.LockUserOrgMembershipParams{OrgID: testOrgID, UserID: member.ID})
	require.NoError(t, err, "lock membership")

	removeDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().RemoveOrgMember(context.Background(),
			identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: member.ID})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserOrgMembership", 1)

	secretDone := integrationdb.RunAsyncError(func() error {
		_, _, createErr := store.Secrets().CreateSecret(context.Background(), secretstore.CreateSecretInput{
			OrgID:       testOrgID,
			OwnerKind:   secretstore.SecretOwnerUser,
			OwnerUserID: member.ID,
			Name:        "concurrent-member-secret",
			Material:    secrets.GenericMaterial{Value: "secret"},
			Actor:       userPrincipal(member.ID),
		})
		return createErr
	})
	skillDone := integrationdb.RunAsyncError(func() error {
		_, createErr := store.Skills().CreateSkillRevision(context.Background(), skillstore.CreateSkillInput{
			OrgID:        testOrgID,
			OwnerKind:    skillstore.SkillOwnerUser,
			OwnerUserID:  member.ID,
			Name:         "concurrent-member-skill",
			Description:  "concurrent member skill",
			SkillMd:      "# Concurrent member skill",
			ArchiveBytes: []byte("concurrent member skill archive"),
			Actor:        userPrincipal(member.ID),
		})
		return createErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 2)

	require.NoError(t, controlTx.Commit(ctx), "release membership control transaction")
	require.NoError(t, integrationdb.Await(t, removeDone, "member removal"), "remove organization member")
	for operation, done := range map[string]<-chan error{
		"create user-owned secret": secretDone,
		"create user-owned skill":  skillDone,
	} {
		require.ErrorIs(t, integrationdb.Await(t, done, operation), storeerr.ErrUnauthorized, "%s", operation)
	}
	var activeSecrets, activeSkills int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM secrets WHERE owner_user_id = $1 AND deleted_at IS NULL),
		  (SELECT count(*) FROM skills WHERE owner_user_id = $1 AND deleted_at IS NULL)
	`, member.ID).Scan(&activeSecrets, &activeSkills), "count user-owned resources")
	require.Equal(t, 0, activeSecrets, "active resources after member removal")
	require.Equal(t, 0, activeSkills, "active resources after member removal")
}

func TestUserTeardownLocksMembershipsBeforeOwnedResources(t *testing.T) {
	t.Parallel()
	for _, deleteAccount := range []bool{false, true} {
		name := "remove member"
		if deleteAccount {
			name = "delete account"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool, store := newSeededIntegrationStore(t, ctx)
			admin := createSecretTestUser(t, ctx, store, "Teardown Order Admin "+name, "admin")
			member := createSecretTestUser(t, ctx, store, "Teardown Order Member "+name, "member")
			_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
				OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "developer",
			})
			require.NoError(t, err, "add project membership")
			secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
				OrgID:       testOrgID,
				OwnerKind:   secretstore.SecretOwnerUser,
				OwnerUserID: member.ID,
				Name:        "teardown-order-secret",
				Material:    secrets.GenericMaterial{Value: "secret"},
				Actor:       userPrincipal(member.ID),
			})
			require.NoError(t, err, "create user-owned secret")
			_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
				OrgID:           testOrgID,
				SecretID:        secret.ID,
				TargetProjectID: testProjectID,
				Actor:           userPrincipal(member.ID),
			})
			require.NoError(t, err, "grant user-owned secret")

			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err = dbsqlc.New(controlTx).LockSecret(ctx, dbsqlc.LockSecretParams{OrgID: testOrgID, ID: secret.ID})
			require.NoError(t, err, "lock user-owned secret")

			var teardownDone <-chan error
			waitQuery := "DeleteUserOwnedSecretsForOrgMember"
			if deleteAccount {
				waitQuery = "DeleteUserOwnedSecretsForUser"
				teardownDone = integrationdb.RunAsyncError(func() error {
					return store.Identity().DeleteUserAccount(context.Background(), member.ID)
				})
			} else {
				teardownDone = integrationdb.RunAsyncError(func() error {
					return store.Identity().RemoveOrgMember(context.Background(),
						identitystore.RemoveOrgMemberInput{OrgID: testOrgID, UserID: member.ID})
				})
			}
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, waitQuery, 1)

			actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(admin.ID))
			require.NoError(t, err, "build project deletion actor")
			projectDone := integrationdb.RunAsyncError(func() error {
				_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(context.Background(), testOrgID,
					testProjectID, actor)
				return deleteErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteProjectMemberships", 1)
			require.NoError(t, controlTx.Commit(ctx), "release teardown order control transaction")
			for operation, done := range map[string]<-chan error{
				name:             teardownDone,
				"delete project": projectDone,
			} {
				require.NoError(t, integrationdb.Await(t, done, operation), "%s", operation)
			}
		})
	}
}

func TestOrganizationDeletionLocksMembershipsBeforeAccountOwnedResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	owner := createSecretTestUser(t, ctx, store, "Organization Deletion Owner", "owner")
	member := createSecretTestUser(t, ctx, store, "Organization Deletion Member", "member")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: member.ID, Role: "developer",
	})
	require.NoError(t, err, "add project membership")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerUser, OwnerUserID: member.ID,
		Name: "organization-deletion-skill", Actor: userPrincipal(member.ID),
	})
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerUser, OwnerUserID: member.ID,
		Name: "organization-deletion-secret", Material: secrets.GenericMaterial{Value: "secret"},
		Actor: userPrincipal(member.ID),
	})
	require.NoError(t, err, "create user-owned secret")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err = controlTx.Exec(ctx, `SELECT id FROM org_memberships WHERE org_id = $1 AND user_id = $2 FOR UPDATE`,
		testOrgID, member.ID)
	require.NoError(t, err, "lock organization membership")
	accountDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().DeleteUserAccount(context.Background(), member.ID)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserOrgMembershipsForDeletion", 1)
	organizationDone := integrationdb.RunAsyncError(func() error {
		_, deleteErr := store.Organizations().DeleteOrganizationOnceForIntegration(context.Background(), testOrgID,
			userPrincipal(owner.ID))
		return deleteErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrganizationMembershipsForDeletion", 1)
	// Account deletion is first in the membership lock queue. Organization
	// deletion must not hold project memberships or owned resources that
	// the account deletion will need after acquiring that membership.
	require.NoError(t, controlTx.Commit(ctx), "release organization membership")
	for operation, done := range map[string]<-chan error{
		"delete account": accountDone, "delete organization": organizationDone,
	} {
		require.NoError(t, integrationdb.Await(t, done, operation), "%s", operation)
	}
	var accountDeleted, organizationDeleted, skillDeleted, secretDeleted bool
	var memberships, projectMemberships, secretVersions int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT
  (SELECT deleted_at IS NOT NULL FROM users WHERE id = $1),
  (SELECT deleted_at IS NOT NULL FROM orgs WHERE id = $2),
  (SELECT deleted_at IS NOT NULL FROM skills WHERE id = $3),
  (SELECT deleted_at IS NOT NULL FROM secrets WHERE id = $4),
  (SELECT count(*) FROM org_memberships WHERE org_id = $2),
  (SELECT count(*) FROM project_memberships WHERE org_id = $2),
  (SELECT count(*) FROM secret_versions WHERE secret_id = $4)
`, member.ID, testOrgID, skill.ID, secret.ID).Scan(&accountDeleted, &organizationDeleted, &skillDeleted, &secretDeleted,
		&memberships, &projectMemberships, &secretVersions), "load account and organization deletion state")
	if !accountDeleted || !organizationDeleted || !skillDeleted || !secretDeleted ||
		memberships != 0 || projectMemberships != 0 || secretVersions != 0 {
		t.Fatalf("incomplete deletion: account=%v org=%v skill=%v secret=%v "+
			"memberships=%d project memberships=%d secret versions=%d",
			accountDeleted, organizationDeleted, skillDeleted, secretDeleted, memberships, projectMemberships, secretVersions)
	}
}

func TestAccountAndOrganizationDeletionLockMembershipsInStableOrder(t *testing.T) {
	t.Parallel()
	for _, deleteAccount := range []bool{false, true} {
		name := "organization deletion"
		waitQuery := "LockOrganizationMembershipsForDeletion"
		if deleteAccount {
			name = "account deletion"
			waitQuery = "LockUserOrgMembershipsForDeletion"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool, store := newSeededIntegrationStore(t, ctx)
			owner := createSecretTestUser(t, ctx, store, "Membership Order Owner", "owner")
			member := createSecretTestUser(t, ctx, store, "Membership Order First", "member")
			secondOrgID, secondUserID := testOrgID, member.ID
			if deleteAccount {
				other, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
					UserID: owner.ID, Name: "Membership Order Other",
				})
				require.NoError(t, err, "create second organization")
				secondOrgID = other.Org.ID
				_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
					OrgID: secondOrgID, UserID: member.ID, Role: "member",
				})
				require.NoError(t, err, "add second organization membership")
			} else {
				secondUserID = createSecretTestUser(t, ctx, store, "Membership Order Second", "member").ID
			}
			// Put the older membership first in heap order but last in UUID order.
			// Production IDs are immutable; these fixture rows have no children yet.
			lowerID := uuid.MustParse("00000000-0000-7000-8000-000000000001")
			higherID := uuid.MustParse("00000000-0000-7000-8000-000000000002")
			for _, membership := range []struct{ orgID, userID, id uuid.UUID }{
				{testOrgID, member.ID, higherID},
				{secondOrgID, secondUserID, lowerID},
			} {
				_, err := pool.Exec(ctx, `UPDATE org_memberships SET id = $3 WHERE org_id = $1 AND user_id = $2`,
					membership.orgID, membership.userID, membership.id)
				require.NoError(t, err, "assign ordered membership ID")
			}
			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err := controlTx.Exec(ctx, `SELECT id FROM org_memberships WHERE id = $1 FOR UPDATE`, lowerID)
			require.NoError(t, err, "lock lower membership")
			deleteDone := integrationdb.RunAsyncError(func() error {
				if deleteAccount {
					return store.Identity().DeleteUserAccount(context.Background(), member.ID)
				}
				_, deleteErr := store.Organizations().DeleteOrganizationOnceForIntegration(context.Background(),
					testOrgID, userPrincipal(owner.ID))
				return deleteErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, waitQuery, 1)
			probeCtx, cancelProbe := context.WithTimeout(ctx, time.Second)
			defer cancelProbe()
			_, err = controlTx.Exec(probeCtx, `SELECT id FROM org_memberships WHERE id = $1 FOR UPDATE`, higherID)
			require.NoError(t, err, "lock higher membership while deletion waits on lower membership")
			require.NoError(t, controlTx.Commit(ctx), "release membership-order control transaction")
			require.NoError(t, integrationdb.Await(t, deleteDone, name), "%s in one transaction attempt", name)
			var memberships int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM org_memberships WHERE id IN ($1, $2)`, lowerID,
				higherID).Scan(&memberships), "count remaining memberships")
			require.Equal(t, 0, memberships, "remaining memberships")
		})
	}
}

func TestConcurrentOwnerExitPreservesAnOrganizationOwner(t *testing.T) {
	t.Parallel()
	for _, accountWins := range []bool{true, false} {
		name := "role update wins"
		if accountWins {
			name = "account deletion wins"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := NewStore(pool)
			first := mustCreateIdentityUser(t, ctx, store, "owner-exit-first-"+fmt.Sprint(accountWins)+"@example.com",
				"First Owner")
			second := mustCreateIdentityUser(t, ctx, store, "owner-exit-second-"+fmt.Sprint(accountWins)+"@example.com",
				"Second Owner")
			for _, userID := range []uuid.UUID{first.ID, second.ID} {
				_, err := store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
					OrgID: testOrgID, UserID: userID, Role: "owner",
				})
				require.NoError(t, err, "add organization owner")
			}

			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
			require.NoError(t, err, "lock organization")

			var accountDone, roleDone <-chan error
			startAccountDelete := func() {
				accountDone = integrationdb.RunAsyncError(func() error {
					return store.Identity().DeleteUserAccount(context.Background(), first.ID)
				})
			}
			startRoleUpdate := func() {
				roleDone = integrationdb.RunAsyncError(func() error {
					_, updateErr := store.Identity().UpdateOrgMemberRole(
						context.Background(),
						identitystore.UpdateOrgMemberRoleInput{
							OrgID: testOrgID, UserID: second.ID, Role: "member", ActorPrincipal: userPrincipal(second.ID),
						},
					)
					return updateErr
				})
			}
			if accountWins {
				startAccountDelete()
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockActiveOwnedOrganizationsForUser", 1)
				startRoleUpdate()
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
			} else {
				startRoleUpdate()
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
				startAccountDelete()
				integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockActiveOwnedOrganizationsForUser", 1)
			}
			require.NoError(t, controlTx.Commit(ctx), "release owner exit control transaction")
			accountErr := integrationdb.Await(t, accountDone, "account deletion")
			roleErr := integrationdb.Await(t, roleDone, "organization role update")
			if accountWins {
				require.NoError(t, accountErr, "account-first outcome account")
				require.ErrorIs(t, roleErr, storeerr.ErrConflict, "account-first outcome account")
			} else if roleErr != nil || !errors.Is(accountErr, storeerr.ErrConflict) {
				t.Fatalf("role-first outcome account=%v role=%v", accountErr, roleErr)
			}
			var owners int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*)::integer FROM org_memberships WHERE org_id = $1 AND role = 'owner'`,
				testOrgID).Scan(&owners), "count organization owners")
			require.Equal(t, 1, owners, "organization owners")
		})
	}
}

func TestOrgAPIKeyMutationWaitingBehindDeletionRejectsInactiveOrganization(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"update", "revoke"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := NewStore(pool)
			owner := mustCreateIdentityUser(t, ctx, store, operation+"-key-delete@example.com", "Key Deletion Owner")
			_, err := store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
				OrgID: testOrgID, UserID: owner.ID, Role: "owner",
			})
			require.NoError(t, err, "add key owner")
			key, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
				OrgID: testOrgID, CreatedByUserID: owner.ID, Name: "Deletion key", OrgRole: "member",
			})
			require.NoError(t, err, "create organization API key")

			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err = dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
			require.NoError(t, err, "lock organization")
			deleteDone := integrationdb.RunAsyncError(func() error {
				_, deleteErr := store.Organizations().DeleteOrganizationOnceForIntegration(context.Background(),
					testOrgID, userPrincipal(owner.ID))
				return deleteErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteOrganization", 1)

			mutationDone := integrationdb.RunAsyncError(func() error {
				if operation == "update" {
					_, updateErr := store.Identity().UpdateOrgAPIKey(
						context.Background(),
						identitystore.UpdateOrgAPIKeyInput{
							OrgID: testOrgID, KeyID: key.Record.ID,
							ActorPrincipal: userPrincipal(owner.ID), Name: "Too late",
						},
					)
					return updateErr
				}
				_, revokeErr := store.Identity().RevokeOrgAPIKey(context.Background(), testOrgID, key.Record.ID,
					userPrincipal(owner.ID))
				return revokeErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrganizationLifecycleShared", 1)
			require.NoError(t, controlTx.Commit(ctx), "release organization deletion control transaction")
			require.NoError(t, integrationdb.Await(t, deleteDone, "organization deletion"), "delete organization")
			require.ErrorIs(t, integrationdb.Await(t, mutationDone,
				operation+" organization API key"), storeerr.ErrNotFound, "%s", operation)
		})
	}
}

func TestAccountDeletionWaitingBehindOwnerPromotionKeepsAnOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	owner := createSecretTestUser(t, ctx, store, "Promoting Owner", "owner")
	recipient := createSecretTestUser(t, ctx, store, "Promoted Recipient", "member")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	promoteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().UpdateOrgMemberRole(context.Background(), identitystore.UpdateOrgMemberRoleInput{
			OrgID: testOrgID, UserID: recipient.ID, Role: "owner", ActorPrincipal: userPrincipal(owner.ID),
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	deleteDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().DeleteUserAccount(context.Background(), recipient.ID)
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)
	require.NoError(t, controlTx.Commit(ctx), "release owner promotion control transaction")
	require.NoError(t, integrationdb.Await(t, promoteDone, "owner promotion"), "promote recipient")
	require.NoError(t, integrationdb.Await(t, deleteDone, "recipient account deletion"), "delete recipient account")
	var owners int
	var ownerKept bool
	if err := pool.QueryRow(ctx,
		`SELECT count(*)::integer, coalesce(bool_and(user_id = $2), false) FROM org_memberships WHERE org_id = $1 AND role = 'owner'`,
		testOrgID, owner.ID,
	).Scan(&owners, &ownerKept); err != nil {
		t.Fatalf("load organization owners: %v", err)
	}
	require.Equal(t, 1, owners, "owners")
	require.True(t, ownerKept, "owners")
}

func TestOwnerInvitationWaitingBehindOwnerDemotionIsRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	inviter := createSecretTestUser(t, ctx, store, "Demoted Inviter", "owner")
	coOwner := createSecretTestUser(t, ctx, store, "Co-owner", "owner")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	demoteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().UpdateOrgMemberRole(context.Background(), identitystore.UpdateOrgMemberRoleInput{
			OrgID: testOrgID, UserID: inviter.ID, Role: "admin", ActorPrincipal: userPrincipal(coOwner.ID),
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	inviteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().CreateOrgInvitation(context.Background(), identitystore.CreateOrgInvitationInput{
			OrgID: testOrgID, Email: "late-owner@example.com", Role: "owner", ActorPrincipal: userPrincipal(inviter.ID),
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 2)
	require.NoError(t, controlTx.Commit(ctx), "release owner demotion control transaction")
	require.NoError(t, integrationdb.Await(t, demoteDone, "owner demotion"), "demote inviter")
	require.ErrorIs(t, integrationdb.Await(t, inviteDone, "owner invitation"), storeerr.ErrUnauthorized,
		"owner invitation by demoted owner error")
}

func TestConcurrentMemberAndOwnerInvitationsForSameEmailConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	inviter := createSecretTestUser(t, ctx, store, "Inviter", "owner")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	invite := func(role string) <-chan error {
		return integrationdb.RunAsyncError(func() error {
			_, err := store.Identity().CreateOrgInvitation(context.Background(), identitystore.CreateOrgInvitationInput{
				OrgID: testOrgID, Email: "same-invitee@example.com", Role: role, ActorPrincipal: userPrincipal(inviter.ID),
			})
			return err
		})
	}
	memberDone := invite("member")
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	ownerDone := invite("owner")
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 2)
	require.NoError(t, controlTx.Commit(ctx), "release invitation control transaction")
	require.NoError(t, integrationdb.Await(t, memberDone, "member invitation"), "member invitation")
	require.ErrorIs(t, integrationdb.Await(t, ownerDone, "owner invitation"), storeerr.ErrConflict,
		"owner invitation for same email error")
}

func TestRemovingInvitationSenderCancelsTheirPendingInvitations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	owner := createSecretTestUser(t, ctx, store, "Owner", "owner")
	sender := createSecretTestUser(t, ctx, store, "Sender", "admin")
	invitee := mustCreateIdentityUser(t, ctx, store, "from-sender@example.com", "Invitee")
	invite := func(email string, actorID uuid.UUID) identitystore.OrgInvitationRecord {
		t.Helper()
		invitation, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
			OrgID: testOrgID, Email: email, Role: "member", ActorPrincipal: userPrincipal(actorID),
		})
		require.NoError(t, err, "invite %s", email)
		return invitation
	}
	canceled := invite("from-sender@example.com", sender.ID)
	kept := invite("from-owner@example.com", owner.ID)

	require.NoError(t, store.Identity().RemoveOrgMember(ctx, identitystore.RemoveOrgMemberInput{
		OrgID: testOrgID, UserID: sender.ID, ActorPrincipal: userPrincipal(owner.ID),
	}), "remove sender")
	page, err := store.Identity().ListOrgInvitations(ctx,
		identitystore.ListOrgInvitationsInput{OrgID: testOrgID, Limit: 10})
	require.NoError(t, err, "list invitations")
	require.Len(t, page.Invitations, 1, "invitations after removing sender")
	require.Equal(t, kept.ID, page.Invitations[0].ID, "invitations after removing sender")
	_, err = store.Identity().AcceptOrgInvitation(ctx, identitystore.AcceptOrgInvitationInput{
		ID: canceled.ID, UserID: invitee.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "accept canceled invitation error")
	require.Equal(t, "invitation is no longer available", err.Error(), "accept canceled invitation error")
}

func TestDemotingOwnerCancelsTheirOwnerInvitations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	sender := createSecretTestUser(t, ctx, store, "Sender", "owner")
	coOwner := createSecretTestUser(t, ctx, store, "Co-owner", "owner")
	invite := func(email, role string) identitystore.OrgInvitationRecord {
		t.Helper()
		invitation, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
			OrgID: testOrgID, Email: email, Role: role, ActorPrincipal: userPrincipal(sender.ID),
		})
		require.NoError(t, err, "invite %s as %s", email, role)
		return invitation
	}
	invite("future-owner@example.com", "owner")
	kept := invite("future-admin@example.com", "admin")

	_, err := store.Identity().UpdateOrgMemberRole(ctx, identitystore.UpdateOrgMemberRoleInput{
		OrgID: testOrgID, UserID: sender.ID, Role: "admin", ActorPrincipal: userPrincipal(coOwner.ID),
	})
	require.NoError(t, err, "demote sender")
	page, err := store.Identity().ListOrgInvitations(ctx,
		identitystore.ListOrgInvitationsInput{OrgID: testOrgID, Limit: 10})
	require.NoError(t, err, "list invitations")
	require.Len(t, page.Invitations, 1, "invitations after demoting sender")
	require.Equal(t, kept.ID, page.Invitations[0].ID, "invitations after demoting sender")
}

func TestInvitationAcceptAndSenderRemovalDoNotDeadlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	owner := createSecretTestUser(t, ctx, store, "Owner", "owner")
	sender := createSecretTestUser(t, ctx, store, "Sender", "admin")
	invitee := mustCreateIdentityUser(t, ctx, store, "racing-invitee@example.com", "Invitee")
	invitation, err := store.Identity().CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
		OrgID: testOrgID, Email: "racing-invitee@example.com", Role: "member", ActorPrincipal: userPrincipal(sender.ID),
	})
	require.NoError(t, err, "create invitation")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err = dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	acceptDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().AcceptOrgInvitation(context.Background(), identitystore.AcceptOrgInvitationInput{
			ID: invitation.ID, UserID: invitee.ID,
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	removeDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().RemoveOrgMember(context.Background(), identitystore.RemoveOrgMemberInput{
			OrgID: testOrgID, UserID: sender.ID, ActorPrincipal: userPrincipal(owner.ID),
		})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 2)
	require.NoError(t, controlTx.Commit(ctx), "release invitation control transaction")
	require.NoError(t, integrationdb.Await(t, acceptDone, "invitation accept"), "accept invitation")
	require.NoError(t, integrationdb.Await(t, removeDone, "sender removal"), "remove sender")
}

func TestInvitationWaitingBehindSenderRemovalIsRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	owner := createSecretTestUser(t, ctx, store, "Owner", "owner")
	sender := createSecretTestUser(t, ctx, store, "Sender", "admin")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	removeDone := integrationdb.RunAsyncError(func() error {
		return store.Identity().RemoveOrgMember(context.Background(), identitystore.RemoveOrgMemberInput{
			OrgID: testOrgID, UserID: sender.ID, ActorPrincipal: userPrincipal(owner.ID),
		})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	inviteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().CreateOrgInvitation(context.Background(), identitystore.CreateOrgInvitationInput{
			OrgID: testOrgID, Email: "late-invite@example.com", Role: "member", ActorPrincipal: userPrincipal(sender.ID),
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 2)
	require.NoError(t, controlTx.Commit(ctx), "release invitation control transaction")
	require.NoError(t, integrationdb.Await(t, removeDone, "sender removal"), "remove sender")
	require.ErrorIs(t, integrationdb.Await(t, inviteDone, "invitation"), storeerr.ErrUnauthorized,
		"invitation by removed sender error")
}

func TestOrganizationDeletionWaitingBehindOwnerDemotionRejectsFormerOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	deleter := createSecretTestUser(t, ctx, store, "Demoted Owner", "owner")
	coOwner := createSecretTestUser(t, ctx, store, "Co-owner", "owner")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(controlTx).LockOrg(ctx, dbsqlc.LockOrgParams{ID: testOrgID})
	require.NoError(t, err, "lock organization")
	demoteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Identity().UpdateOrgMemberRole(context.Background(), identitystore.UpdateOrgMemberRoleInput{
			OrgID: testOrgID, UserID: deleter.ID, Role: "admin", ActorPrincipal: userPrincipal(coOwner.ID),
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrg", 1)
	deleteDone := integrationdb.RunAsyncError(func() error {
		_, err := store.Organizations().DeleteOrganization(context.Background(), testOrgID, userPrincipal(deleter.ID))
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrganizationLifecycleExclusive", 1)
	require.NoError(t, controlTx.Commit(ctx), "release owner demotion control transaction")
	require.NoError(t, integrationdb.Await(t, demoteDone, "owner demotion"), "demote owner")
	require.ErrorIs(t, integrationdb.Await(t, deleteDone, "organization deletion"), storeerr.ErrUnauthorized,
		"organization deletion by demoted owner error")
	_, err = store.Identity().GetOrg(ctx, testOrgID)
	require.NoError(t, err, "organization after rejected deletion")
}
func TestCompromiseRevocationSerializesConcurrentTokenCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)

	user := mustCreateProjectOperatorUser(t, ctx, store, "compromise-race@example.com", "Compromise Race")
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "compromise-race-session",
		CSRFToken: "compromise-race-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	principal := identitystore.PrincipalRecord{
		Type:             identitystore.PrincipalTypeUser,
		ID:               user.ID,
		BrowserSessionID: session.ID,
	}

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin lock tx")
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, user.ID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock user: %v", err)
	}
	patCh := make(chan tokenCreationRaceResult, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		created, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(
			ctx,
			identitystore.CreatePersonalAccessTokenInput{
				UserID:         user.ID,
				ActorPrincipal: principal,
				Name:           "race pat",
			},
		)
		if err != nil {
			patCh <- tokenCreationRaceResult{err: err}
			return
		}
		patCh <- tokenCreationRaceResult{token: created.Token}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)
	assertRaceResultBlocked(t, "PAT creation", patCh)
	revokeCh := make(chan error, 1)
	go func() {
		revokeCh <- store.AccountSecurity().RevokeUserTokensForCompromiseWithPasswordIfPresent(ctx, user.ID, "")
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 2)
	assertRaceResultBlocked(t, "PAT creation", patCh)
	assertErrorResultBlocked(t, "compromise revocation", revokeCh)
	require.NoError(t, tx.Commit(ctx), "commit lock tx")
	wg.Wait()
	patResult := <-patCh
	if patResult.err != nil && !errors.Is(patResult.err, storeerr.ErrUnauthorized) {
		t.Fatalf("concurrent PAT creation: %v", patResult.err)
	}
	require.NoError(t, <-revokeCh, "concurrent revoke")
	if patResult.err == nil {
		_, err := store.Identity().AuthenticatePersonalAccessToken(ctx, patResult.token)
		require.ErrorIs(t, err, storeerr.ErrUnauthorized, "concurrent PAT after revoke error")
	}
}

func mustCreateIdentityUser(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, displayName string,
) identitystore.UserRecord {
	t.Helper()
	user, err := store.CreateVerifiedUser(ctx, CreateVerifiedUserInput{Email: email, DisplayName: displayName})
	require.NoError(t, err, "create user %s", email)
	return user
}

func resolveAuthIdentitySessionForTest(
	ctx context.Context,
	store *Store,
	input identitystore.ResolveAuthIdentityInput,
) (identitystore.UserRecord, error) {
	sessionToken, err := randomTokenPart(16)
	if err != nil {
		return identitystore.UserRecord{}, err
	}
	csrfToken, err := randomTokenPart(16)
	if err != nil {
		return identitystore.UserRecord{}, err
	}
	return store.Identity().ResolveAuthIdentityUserAndCreateSession(ctx, identitystore.ResolveAuthIdentitySessionInput{
		ResolveAuthIdentityInput: input,
		SessionToken:             "auth-session-" + sessionToken,
		SessionCSRFToken:         "auth-csrf-" + csrfToken,
		SessionTTL:               time.Hour,
	})
}

func createPasswordResetUserForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, password string,
) identitystore.UserRecord {
	t.Helper()
	start, err := store.Identity().StartPasswordSignup(ctx, identitystore.PasswordSignupStartInput{Email: email})
	require.NoError(t, err, "start password user signup")
	passwordHash, err := authn.HashPassword(password)
	require.NoError(t, err, "hash password user password")
	completed, err := store.Identity().CompletePasswordSignup(ctx,
		identitystore.CompletePasswordSignupInput{Token: start.Token, PasswordHash: passwordHash})
	require.NoError(t, err, "complete password user signup: record=%+v", completed)
	require.True(t, completed.Verified, "complete password user signup: record=%+v", completed)
	return completed.User
}

func authenticatePasswordForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	email, password string,
) (identitystore.UserRecord, error) {
	t.Helper()
	sessionToken, err := randomTokenPart(16)
	require.NoError(t, err, "generate test session token")
	csrfToken, err := randomTokenPart(16)
	require.NoError(t, err, "generate test csrf token")
	return store.Identity().AuthenticatePasswordAndCreateSession(ctx, identitystore.PasswordLoginSessionInput{
		Email:            email,
		Password:         password,
		SessionToken:     sessionToken,
		SessionCSRFToken: csrfToken,
		SessionTTL:       time.Hour,
	})
}

func assertUserRowCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID uuid.UUID, want int64) {
	t.Helper()
	var got int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE id = $1`, userID).Scan(&got), "count users")
	require.Equal(t, want, got, "user row count for %s", userID)
}

func assertAuthTokenRowCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, token string, want int64) {
	t.Helper()
	var got int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM user_auth_tokens WHERE token_hash = $1`,
		identitystore.HashBearerToken(token)).
		Scan(&got), "count auth tokens")
	require.Equal(t, want, got, "auth token row count")
}

func assertBrowserSessionRowCountByToken(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	token string,
	want int64,
) {
	t.Helper()
	var got int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM browser_sessions WHERE token_hash = $1`,
		identitystore.HashBearerToken(token)).
		Scan(&got), "count browser sessions")
	require.Equal(t, want, got, "browser session row count")
}

func assertAuthDeviceFlowRowCountByDeviceCode(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	deviceCode string,
	want int64,
) {
	t.Helper()
	var got int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM auth_device_flows WHERE device_code_hash = $1`,
		identitystore.HashBearerToken(deviceCode)).
		Scan(&got), "count device flows")
	require.Equal(t, want, got, "auth device flow row count")
}

func isCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

func assertRaceResultBlocked(t *testing.T, name string, ch <-chan tokenCreationRaceResult) {
	t.Helper()
	select {
	case result := <-ch:
		t.Fatalf("%s completed while user row lock was held: %+v", name, result)
	default:
	}
}

func assertErrorResultBlocked(t *testing.T, name string, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("%s completed while user row lock was held: %v", name, err)
	default:
	}
}

func TestStorageQueryErrorPreservesPostgresCause(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	_, err := pool.Exec(ctx, "CREATE UNIQUE INDEX test_users_display_name_key ON users (display_name)")
	require.NoError(t, err)
	store := NewStore(pool)
	input := identitystore.CreateUserInput{DisplayName: "customer_content"}
	_, err = store.Identity().CreateUser(ctx, input)
	require.NoError(t, err)
	_, err = store.Identity().CreateUser(ctx, input)
	var queryErr *storeerr.QueryError
	require.ErrorAs(t, err, &queryErr)
	require.Equal(t, "CreateUser", queryErr.Query)
	require.Equal(t, "23505", queryErr.SQLState)
	require.Equal(t, "test_users_display_name_key", queryErr.Constraint)
	require.True(t, storeutil.IsUniqueViolationOnConstraint(err, queryErr.Constraint))
	require.NotContains(t, err.Error(), "customer_content")
	require.NotContains(t, err.Error(), "duplicate key")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Contains(t, pgErr.Detail, "customer_content")
}
