//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func oauthSecretMaterialForTest(
	accessToken, refreshToken string,
	lifetime secrets.OAuthAccessTokenLifetime,
) secrets.OAuthTokenSetMaterial {
	material := secrets.OAuthTokenSetMaterial{AccessToken: accessToken, AccessTokenLifetime: lifetime}
	if refreshToken != "" {
		material.Refresh = &secrets.OAuthRefreshMaterial{
			RefreshToken:  refreshToken,
			TokenEndpoint: "https://auth.example.com/token",
			ClientID:      "client-id",
			Resource:      "https://example.com/mcp",
		}
	}
	return material
}

func TestUpdateSecretMetadataUsesPostLockDatabaseTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Secret metadata lock", authz.OrgRoleAdmin)
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "metadata-lock",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret")

	lockTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin secret lock")
	defer func() { _ = lockTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID), "get secret lock backend")
	_, err = lockTx.Exec(ctx, `SELECT id FROM secrets WHERE org_id = $1 AND id = $2 FOR UPDATE`, testOrgID, secret.ID)
	require.NoError(t, err, "lock secret")
	type updateResult struct {
		record secretstore.SecretRecord
		err    error
	}
	done := make(chan updateResult, 1)
	go func() {
		record, updateErr := store.Secrets().UpdateSecretMetadata(context.Background(), secretstore.UpdateSecretMetadataInput{
			OrgID:    testOrgID,
			SecretID: secret.ID,
			Name:     "metadata-lock-updated",
			Actor:    userPrincipal(admin.ID),
		})
		done <- updateResult{record: record, err: updateErr}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "FROM secrets", blockingPID)
	var releaseFloor time.Time
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor),
		"read secret lock release floor")
	require.NoError(t, lockTx.Commit(ctx), "release secret lock")
	result := <-done
	require.NoError(t, result.err, "update secret metadata")
	require.False(t, result.record.UpdatedAt.Before(releaseFloor),
		"updated_at = %s, want at or after lock release floor %s", result.record.UpdatedAt, releaseFloor)
}

func TestSecretsStorageEncryptsVersionsAndListsProjectAvailability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Secrets Admin", "admin")
	developer := createSecretTestUser(t, ctx, store, "Secrets Developer", "member")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    developer.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add project membership")

	orgSecret, version, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "openai",
		Metadata:  resourcemeta.Metadata{"label": "OpenAI", "suite": "availability"},
		Material:  secrets.GenericMaterial{Value: "sk-secret-openai"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org secret")
	if orgSecret.ID == uuid.Nil || orgSecret.CurrentVersionID != version.ID || orgSecret.CurrentVersionNumber != 1 ||
		version.VersionNumber != 1 {
		t.Fatalf("unexpected org secret/version: secret=%+v version=%+v", orgSecret, version)
	}
	assertNoPlaintextInSecretVersions(t, ctx, store, "sk-secret-openai")
	assertDecryptsCurrentSecretVersion(t, ctx, store, newSecretIntegrationKeyWrapper(), orgSecret,
		secrets.Payload{secrets.KeyValue: "sk-secret-openai"})

	projectSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "project-openai",
		Metadata:       resourcemeta.Metadata{"label": "Project OpenAI", "suite": "availability"},
		Material:       secrets.GenericMaterial{Value: "sk-secret-project"},
		Actor:          userPrincipal(developer.ID),
	})
	require.NoError(t, err, "create project secret")
	for _, role := range []string{authz.OrgRoleOwner, authz.OrgRoleAdmin, authz.OrgRoleMember} {
		roleUser := createSecretTestUser(t, ctx, store, "Org visibility "+role, role)
		page, err := store.Secrets().ListSecrets(ctx,
			secretstore.ListSecretsInput{OrgID: testOrgID, Actor: userPrincipal(roleUser.ID), Limit: 10})
		require.NoError(t, err, "list canonical secrets for org role %s", role)
		if got, want := containsSecret(page.Secrets,
			orgSecret.ID), authz.OrgRoleAllows(role, authz.OrgSecretsList); got != want {
			t.Fatalf("org role %s SQL visibility = %v, authz allows = %v", role, got, want)
		}
	}
	for _, role := range []string{
		authz.ProjectRoleAdmin,
		authz.ProjectRoleDeveloper,
		authz.ProjectRoleOperator,
		authz.ProjectRoleViewer,
	} {
		roleUser := createSecretTestUser(t, ctx, store, "Project visibility "+role, authz.OrgRoleMember)
		_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
			OrgID: testOrgID, ProjectID: testProjectID, UserID: roleUser.ID, Role: role,
		})
		require.NoError(t, err, "add project role %s", role)
		page, err := store.Secrets().ListSecrets(ctx,
			secretstore.ListSecretsInput{OrgID: testOrgID, Actor: userPrincipal(roleUser.ID), Limit: 10})
		require.NoError(t, err, "list canonical secrets for project role %s", role)
		if got, want := containsSecret(page.Secrets,
			projectSecret.ID), authz.ProjectRoleAllows(role, authz.ProjectSecretsList); got != want {
			t.Fatalf("project role %s SQL visibility = %v, authz allows = %v", role, got, want)
		}
	}
	assertNoPlaintextInSecretVersions(t, ctx, store, "sk-secret-project")
	adminVisible, err := store.Secrets().ListSecrets(ctx,
		secretstore.ListSecretsInput{OrgID: testOrgID, Actor: userPrincipal(admin.ID), Limit: 10})
	require.NoError(t, err, "list canonical secrets as admin")
	if !containsSecret(adminVisible.Secrets, orgSecret.ID) || !containsSecret(adminVisible.Secrets, projectSecret.ID) {
		t.Fatalf("admin canonical list missing owners: %+v", adminVisible.Secrets)
	}
	developerVisible, err := store.Secrets().ListSecrets(ctx,
		secretstore.ListSecretsInput{OrgID: testOrgID, Actor: userPrincipal(developer.ID), Limit: 10})
	require.NoError(t, err, "list canonical secrets as developer")
	if containsSecret(developerVisible.Secrets, orgSecret.ID) ||
		!containsSecret(developerVisible.Secrets, projectSecret.ID) {
		t.Fatalf("developer canonical visibility mismatch: %+v", developerVisible.Secrets)
	}
	_, err = store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
		OrgID: testOrgID, Actor: userPrincipal(developer.ID),
		Filters: secretstore.SecretListFilters{OwnerKind: secretstore.SecretOwnerOrg}, Limit: 10,
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "explicit org-owner list as developer error")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        projectSecret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "self-grant project secret error")
	if _, err := pool.Exec(ctx, `
		INSERT INTO secret_grants(id, org_id, secret_id, target_project_id, created_at)
		VALUES ($1, $2, $3, $4, $5)
	`, uuid.New(), testOrgID, projectSecret.ID, testProjectID, now.Add(1500*time.Millisecond)); err == nil {
		t.Fatal("direct self-grant project secret succeeded")
	} else {
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "direct self-grant error")
		require.Equal(t, "23514", pgErr.Code, "direct self-grant error")
	}

	available, err := store.Secrets().AuthorizeSecretForProjectReference(
		ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  orgSecret.ID,
		},
	)
	require.NoError(t, err, "authorize org secret before grant")
	require.False(t, available, "org-owned secret should not be project-available before explicit grant")
	grant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        orgSecret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret grant")
	require.NotEqual(t, uuid.Nil, grant.ID, "unexpected grant: %+v", grant)
	require.Equal(t, testProjectID, grant.TargetProjectID, "unexpected grant: %+v", grant)
	available, err = store.Secrets().AuthorizeSecretForProjectReference(
		ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  orgSecret.ID,
		},
	)
	require.NoError(t, err, "authorize org secret after grant")
	require.True(t, available, "org-owned secret should be project-available after explicit grant")
	newestOrgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "anthropic",
		Metadata:  resourcemeta.Metadata{"label": "Anthropic", "suite": "availability"},
		Material:  secrets.GenericMaterial{Value: "sk-secret-anthropic"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create newest org secret")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        newestOrgSecret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "grant newest org secret")
	developerPage, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
		OrgID: testOrgID, Actor: userPrincipal(developer.ID),
		Filters: secretstore.SecretListFilters{Metadata: map[string]string{"suite": "availability"}}, Limit: 1,
	})
	require.NoError(t, err, "list developer canonical page")
	if len(developerPage.Secrets) != 1 || developerPage.Secrets[0].ID != projectSecret.ID || developerPage.HasMore {
		t.Fatalf("authorization-before-limit mismatch: %+v", developerPage)
	}
	wantCanonicalPages := []uuid.UUID{newestOrgSecret.ID, projectSecret.ID, orgSecret.ID}
	var gotCanonicalPages []uuid.UUID
	var canonicalAfter listing.Cursor
	for {
		page, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
			OrgID: testOrgID, Actor: userPrincipal(admin.ID),
			Filters: secretstore.SecretListFilters{Metadata: map[string]string{"suite": "availability"}},
			Limit:   1, List: listing.Options{After: canonicalAfter},
		})
		require.NoError(t, err, "list paged canonical secrets")
		require.Equal(t, 1, len(page.Secrets), "canonical page returned")
		secret := page.Secrets[0]
		gotCanonicalPages = append(gotCanonicalPages, secret.ID)
		if !page.HasMore {
			break
		}
		canonicalAfter = page.Next
	}
	require.True(t, reflect.DeepEqual(gotCanonicalPages, wantCanonicalPages), "canonical pages = %v, want %v",
		gotCanonicalPages, wantCanonicalPages)

	projectSecretPage, err := store.Secrets().ListProjectAvailableSecrets(ctx,
		secretstore.ListProjectAvailableSecretsInput{OrgID: testOrgID, ProjectID: testProjectID, Limit: 10})
	require.NoError(t, err, "list project available secrets")
	outsider, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "Availability Outsider"})
	require.NoError(t, err, "create availability outsider")
	_, err = store.Secrets().ListProjectAvailableSecretsForPrincipal(
		ctx,
		secretstore.ListProjectAvailableSecretsForPrincipalInput{
			ListProjectAvailableSecretsInput: secretstore.ListProjectAvailableSecretsInput{
				OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
			},
			Actor: userPrincipal(outsider.ID),
		},
	)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "list project availability as outsider error")
	_, err = store.Secrets().GetProjectAvailableSecretForPrincipal(ctx, testOrgID, testProjectID, projectSecret.ID,
		userPrincipal(outsider.ID))
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "get project availability as outsider error")
	projectSecrets := secretsFromAccesses(projectSecretPage.Accesses)
	require.Len(t, projectSecrets, 3, "project available secret count")
	if !containsSecret(projectSecrets, orgSecret.ID) || !containsSecret(projectSecrets, projectSecret.ID) ||
		!containsSecret(projectSecrets, newestOrgSecret.ID) {
		t.Fatalf("project list missing expected secrets: %+v", projectSecrets)
	}
	for _, projectListed := range projectSecrets {
		if projectListed.ID == orgSecret.ID {
			assertDecodedJSONEqual(t, projectListed.Metadata, `{"label":"OpenAI","suite":"availability"}`)
		}
	}
	for _, access := range projectSecretPage.Accesses {
		if access.Secret.ID == projectSecret.ID && access.Availability.Source != secretstore.SecretAvailabilityDirect {
			t.Fatalf("project-owned secret availability = %+v", access.Availability)
		}
		if access.Secret.ID == orgSecret.ID && access.Availability.Source != secretstore.SecretAvailabilityGrant {
			t.Fatalf("granted org secret availability = %+v", access.Availability)
		}
	}
	wantProjectPages := []uuid.UUID{newestOrgSecret.ID, projectSecret.ID, orgSecret.ID}
	var gotProjectPages []uuid.UUID
	var afterSecret listing.Cursor
	for {
		page, err := store.Secrets().ListProjectAvailableSecrets(ctx, secretstore.ListProjectAvailableSecretsInput{
			OrgID: testOrgID, ProjectID: testProjectID, Limit: 1,
			List: listing.Options{After: afterSecret},
		})
		require.NoError(t, err, "list paged project available secrets")
		require.Equal(t, 1, len(page.Accesses), "paged project available secrets returned")
		secret := page.Accesses[0].Secret
		gotProjectPages = append(gotProjectPages, secret.ID)
		if !page.HasMore {
			break
		}
		afterSecret = page.Next
	}
	require.True(t, reflect.DeepEqual(gotProjectPages, wantProjectPages), "paged project available secrets = %v, want %v",
		gotProjectPages, wantProjectPages)
	filteredProjectSecretPage, err := store.Secrets().ListProjectAvailableSecrets(
		ctx,
		secretstore.ListProjectAvailableSecretsInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			Filters:   secretstore.SecretListFilters{Metadata: map[string]string{"label": "OpenAI"}},
			Limit:     10,
		},
	)
	require.NoError(t, err, "list project secrets by metadata")
	filteredProjectSecrets := secretsFromAccesses(filteredProjectSecretPage.Accesses)
	require.Len(t, filteredProjectSecrets, 1, "project metadata filter mismatch")
	require.Equal(t, orgSecret.ID, filteredProjectSecrets[0].ID, "project metadata filter mismatch")
	orgSecretPage, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
		OrgID:   testOrgID,
		Actor:   userPrincipal(admin.ID),
		Filters: secretstore.SecretListFilters{OwnerKind: secretstore.SecretOwnerOrg},
		Limit:   10,
	})
	require.NoError(t, err, "list org secrets")
	orgSecrets := orgSecretPage.Secrets
	require.True(t, containsSecret(orgSecrets, orgSecret.ID), "org owner list mismatch: %+v", orgSecrets)
	require.False(t, containsSecret(orgSecrets, projectSecret.ID), "org owner list mismatch: %+v", orgSecrets)
	for _, listed := range orgSecrets {
		if listed.ID == orgSecret.ID {
			assertDecodedJSONEqual(t, listed.Metadata, `{"label":"OpenAI","suite":"availability"}`)
		}
	}
	filteredOrgSecretPage, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
		OrgID: testOrgID, Actor: userPrincipal(admin.ID),
		Filters: secretstore.SecretListFilters{
			OwnerKind: secretstore.SecretOwnerOrg,
			Metadata:  map[string]string{"label": "OpenAI"},
		},
		Limit: 10,
	})
	require.NoError(t, err, "list org secrets by metadata")
	filteredOrgSecrets := filteredOrgSecretPage.Secrets
	require.Len(t, filteredOrgSecrets, 1, "org metadata filter mismatch")
	require.Equal(t, orgSecret.ID, filteredOrgSecrets[0].ID, "org metadata filter mismatch")

	updated, replacement, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: orgSecret.ID,
		Material: secrets.GenericMaterial{Value: "sk-secret-openai-2"},
		Actor:    userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create replacement version")
	if replacement.VersionNumber != 2 || updated.CurrentVersionID != replacement.ID || updated.CurrentVersionNumber != 2 {
		t.Fatalf("replacement version not current: secret=%+v version=%+v", updated, replacement)
	}
	assertNoPlaintextInSecretVersions(t, ctx, store, "sk-secret-openai-2")
	assertDecryptsCurrentSecretVersion(t, ctx, store, newSecretIntegrationKeyWrapper(), updated,
		secrets.Payload{secrets.KeyValue: "sk-secret-openai-2"})
	payload, err := store.Secrets().ReadProjectAvailableSecretPayload(
		ctx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  orgSecret.ID,
			Kind:      secretstore.SecretKindGeneric,
		},
	)
	require.NoError(t, err, "read project available secret payload")
	require.True(t, reflect.DeepEqual(payload.Payload, secrets.Payload{secrets.KeyValue: "sk-secret-openai-2"}),
		"project available payload = %+v, want current secret payload", payload)
	require.Equal(t, updated.CurrentVersionID, payload.CurrentVersionID, "project available payload version")
	_, err = store.Secrets().ReadProjectAvailableSecretPayload(ctx, secretstore.ReadProjectAvailableSecretPayloadInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		SecretID:  orgSecret.ID,
		Kind:      secretstore.SecretKindOAuthTokenSet,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "read project available secret with wrong kind error")
	oauthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "project-oauth",
		Material: oauthSecretMaterialForTest("access-old", "refresh-old",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(developer.ID),
	})
	require.NoError(t, err, "create project oauth secret")
	_, err = pool.Exec(ctx, `
		UPDATE secret_versions
		SET created_at = transaction_timestamp() - interval '2 hours',
		    oauth_access_token_expires_at = transaction_timestamp() - interval '1 hour'
			WHERE org_id = $1 AND secret_id = $2
	`, testOrgID, oauthSecret.CurrentVersionID)
	require.NoError(t, err, "expire project oauth access token")
	refreshLease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  oauthSecret.ID,
			TTL:       30 * time.Second,
		},
	)
	require.NoError(t, err, "acquire oauth rotation lease acquired")
	require.True(t, acquired, "acquire oauth rotation lease acquired")
	manualOAuth, _, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: oauthSecret.ID,
		Material: oauthSecretMaterialForTest("access-manual", "refresh-manual",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(developer.ID),
	})
	require.NoError(t, err, "manual OAuth version during refresh lease")
	require.Equal(t, oauthSecret.CurrentVersionNumber+1, manualOAuth.CurrentVersionNumber, "manual OAuth version")
	staleLease := refreshLease
	staleLease.ExpectedCurrentVersionID = uuid.New()
	_, err = store.Secrets().RotateProjectAvailableOAuthSecret(ctx, secretstore.RotateProjectAvailableOAuthSecretInput{
		ProjectID: testProjectID,
		Lease:     staleLease,
		Material: oauthSecretMaterialForTest("access-mismatch", "refresh-mismatch",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "rotate oauth secret with stale version expected ErrConflict")
	_, err = store.Secrets().RotateProjectAvailableOAuthSecret(ctx, secretstore.RotateProjectAvailableOAuthSecretInput{
		ProjectID: testProjectID,
		Lease:     refreshLease,
		Material: oauthSecretMaterialForTest("access-new", "refresh-new",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "rotate OAuth secret after manual replacement error")
	require.NoError(t, store.Secrets().ReleaseProjectOAuthRefreshLease(ctx, refreshLease), "release oauth rotation lease")
	_, _, err = store.Secrets().AcquireProjectOAuthRefreshLease(ctx, secretstore.AcquireProjectOAuthRefreshLeaseInput{
		OrgID: testOrgID, ProjectID: testProjectID, SecretID: oauthSecret.ID, TTL: time.Nanosecond,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "sub-millisecond oauth refresh lease error")
	maximumTTL := time.Duration(math.MaxInt64)
	maximumLease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID: testOrgID, ProjectID: testProjectID, SecretID: oauthSecret.ID, TTL: maximumTTL,
		},
	)
	require.NoError(t, err, "acquire maximum oauth refresh lease acquired")
	require.True(t, acquired, "acquire maximum oauth refresh lease acquired")
	require.Equal(t, manualOAuth.CurrentVersionID, maximumLease.ExpectedCurrentVersionID,
		"maximum oauth refresh lease version")
	require.NoError(t, store.Secrets().ReleaseProjectOAuthRefreshLease(ctx, maximumLease),
		"release maximum oauth refresh lease")
	oauthPayloadRecord, err := store.Secrets().ReadProjectAvailableSecretPayload(
		ctx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  oauthSecret.ID,
			Kind:      secretstore.SecretKindOAuthTokenSet,
		},
	)
	require.NoError(t, err, "read rotated oauth payload")
	oauthPayload := oauthPayloadRecord.Payload
	require.Equal(t, manualOAuth.CurrentVersionID, oauthPayloadRecord.CurrentVersionID, "manual oauth payload version")
	if oauthPayload[secrets.KeyAccessToken] != "access-manual" ||
		oauthPayload[secrets.KeyRefreshToken] != "refresh-manual" {
		t.Fatalf("manual oauth payload = %+v, want replacement token material", oauthPayload)
	}
	firstLease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  oauthSecret.ID,
			TTL:       30 * time.Second,
		},
	)
	require.NoError(t, err, "acquire first oauth refresh lease")
	if !acquired || firstLease.OwnerToken == uuid.Nil {
		t.Fatalf("first oauth refresh lease acquired=%v lease=%+v, want owner", acquired, firstLease)
	}
	_, acquired, err = store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  oauthSecret.ID,
			TTL:       30 * time.Second,
		},
	)
	require.NoError(t, err, "second oauth refresh lease acquired")
	require.False(t, acquired, "second oauth refresh lease acquired")
	_, err = pool.Exec(ctx, `
		UPDATE secret_oauth_refresh_leases
		SET updated_at = statement_timestamp() - interval '2 seconds',
		    expires_at = statement_timestamp() - interval '1 second'
		WHERE org_id = $1 AND secret_id = $2
	`, testOrgID, oauthSecret.ID)
	require.NoError(t, err, "expire first oauth refresh lease")
	takeoverLease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  oauthSecret.ID,
			TTL:       30 * time.Second,
		},
	)
	require.NoError(t, err, "take over expired oauth refresh lease acquired")
	require.True(t, acquired, "take over expired oauth refresh lease acquired")
	rotationInput := secretstore.RotateProjectAvailableOAuthSecretInput{
		ProjectID: testProjectID,
		Material: oauthSecretMaterialForTest("access-takeover", "refresh-takeover",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
	}
	rotationInput.Lease = firstLease
	_, err = store.Secrets().RotateProjectAvailableOAuthSecret(ctx, rotationInput)
	require.ErrorIs(t, err, storeerr.ErrConflict, "rotate with superseded oauth refresh lease error")
	rotationInput.Lease = takeoverLease
	takeoverOAuth, err := store.Secrets().RotateProjectAvailableOAuthSecret(ctx, rotationInput)
	require.NoError(t, err, "rotate with takeover oauth refresh lease")
	require.NoError(t, store.Secrets().ReleaseProjectOAuthRefreshLease(ctx, takeoverLease),
		"release takeover oauth refresh lease")
	manuallyUpdatedOAuth, _, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: oauthSecret.ID,
		Material: oauthSecretMaterialForTest("access-manual", "refresh-manual",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(developer.ID),
	})
	require.NoError(t, err, "manual OAuth version after refresh lease release")
	require.Equal(t, takeoverOAuth.CurrentVersionNumber+1, manuallyUpdatedOAuth.CurrentVersionNumber,
		"manual OAuth version number")

	revoked, err := store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
		OrgID: testOrgID, SecretID: grant.SecretID,
		GrantID: grant.ID, Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "revoke grant")
	require.Equal(t, grant.ID, revoked.ID, "revoked grant = %+v, want %+v", revoked, grant)
	available, err = store.Secrets().AuthorizeSecretForProjectReference(
		ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			SecretID:  orgSecret.ID,
		},
	)
	require.NoError(t, err, "authorize org secret after revoke")
	require.False(t, available, "org-owned secret should not be project-available after grant revoke")

	deleted, err := store.Secrets().DeleteSecret(ctx,
		secretstore.DeleteSecretInput{OrgID: testOrgID, SecretID: orgSecret.ID, Actor: userPrincipal(admin.ID)})
	require.NoError(t, err, "delete org secret")
	require.Equal(t, orgSecret.ID, deleted.ID, "deleted secret = %+v, want %+v", deleted, orgSecret)
	assertSecretRowsDeleted(t, ctx, store, orgSecret.ID)
}

func TestOAuthRefreshRotationMirrorsMaterialMCPURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "OAuth mirror admin", authz.OrgRoleAdmin)
	material := oauthSecretMaterialForTest("access", "refresh", secrets.FixedOAuthAccessTokenLifetime(time.Hour))
	material.MCPURL = "https://mcp.example/one"
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "oauth-mirror",
		Material:       material,
		Actor:          userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create oauth secret")
	rotateMetadata := func(mcpURL string) map[string]string {
		t.Helper()
		lease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
			ctx,
			secretstore.AcquireProjectOAuthRefreshLeaseInput{
				OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID, TTL: 30 * time.Second,
			},
		)
		require.NoError(t, err, "acquire oauth refresh lease acquired")
		require.True(t, acquired, "acquire oauth refresh lease acquired")
		material.MCPURL = mcpURL
		rotated, err := store.Secrets().RotateProjectAvailableOAuthSecret(
			ctx,
			secretstore.RotateProjectAvailableOAuthSecretInput{
				ProjectID: testProjectID, Lease: lease, Material: material,
			},
		)
		require.NoError(t, err, "rotate oauth secret")
		require.NoError(t, store.Secrets().ReleaseProjectOAuthRefreshLease(ctx, lease), "release oauth refresh lease")
		metadata := map[string]string{}
		require.NoError(t, json.Unmarshal(rotated.Metadata, &metadata), "decode rotated metadata")
		return metadata
	}

	require.Equal(t, "", cmp.Diff(map[string]string{"mcp_url": "https://mcp.example/two"}, rotateMetadata(
		"https://mcp.example/two",
	)), "rotated metadata mismatch (-want +got)")
	require.Equal(t, "", cmp.Diff(map[string]string{}, rotateMetadata("https://user:secret@mcp.example/mcp")),
		"credential URL published on rotation (-want +got)")
	legacy := map[string]string{}
	for i := range resourcemeta.MaxEntries + 1 {
		legacy[fmt.Sprintf("label-%02d", i)] = "v"
	}
	legacyJSON, err := json.Marshal(legacy)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE secrets SET metadata = $3 WHERE org_id = $1 AND id = $2`,
		testOrgID, secret.ID, legacyJSON)
	require.NoError(t, err, "store metadata from before the current limits")
	require.Equal(t, "", cmp.Diff(legacy, rotateMetadata("https://mcp.example/three")),
		"legacy metadata changed on rotation (-want +got)")
}

func TestOAuthAccessTokenLifetimeAgesUntilSecretVersionPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "OAuth Lifetime Admin", "admin")
	lifetime := secrets.NewOAuthAccessTokenLifetime(10*time.Minute, time.Now().Add(-2*time.Minute))
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "oauth-lifetime-aging",
		Material:       oauthSecretMaterialForTest("access-token", "", lifetime),
		Actor:          userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create oauth secret")
	var remainingSeconds float64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT extract(epoch FROM oauth_access_token_expires_at - statement_timestamp())
		FROM secret_versions
		WHERE org_id = $1 AND secret_id = $2 AND id = $3
	`, testOrgID, secret.ID, secret.CurrentVersionID).Scan(&remainingSeconds), "load oauth access token lifetime")
	remaining := time.Duration(remainingSeconds * float64(time.Second))
	if remaining <= 7*time.Minute || remaining > 8*time.Minute {
		t.Fatalf("persisted oauth lifetime = %s, want aged lifetime between 7m and 8m", remaining)
	}
}

func TestOAuthRefreshLeaseExpiryIsCheckedAfterRowLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "OAuth Lease Lock Admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "oauth-lease-lock",
		Material: oauthSecretMaterialForTest("access-old", "refresh-old",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create oauth secret")
	lease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID, TTL: time.Minute,
		},
	)
	require.NoError(t, err, "acquire oauth refresh lease acquired")
	require.True(t, acquired, "acquire oauth refresh lease acquired")
	_, err = pool.Exec(ctx, `
		UPDATE secret_oauth_refresh_leases
		SET expires_at = statement_timestamp() + interval '250 milliseconds'
		WHERE org_id = $1 AND secret_id = $2 AND owner_token = $3
	`, lease.OrgID, lease.SecretID, lease.OwnerToken)
	require.NoError(t, err, "shorten oauth refresh lease")

	blocker, err := pool.Begin(ctx)
	require.NoError(t, err, "begin oauth refresh lease blocker")
	defer func() { _ = blocker.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"load oauth refresh lease blocker pid")
	require.NoError(t, blocker.QueryRow(ctx, `
		SELECT owner_token
		FROM secret_oauth_refresh_leases
		WHERE org_id = $1 AND secret_id = $2 AND owner_token = $3
		FOR UPDATE
	`, lease.OrgID, lease.SecretID, lease.OwnerToken).Scan(new(uuid.UUID)), "lock oauth refresh lease")

	rotationResult := make(chan error, 1)
	go func() {
		_, rotateErr := store.Secrets().RotateProjectAvailableOAuthSecret(
			ctx,
			secretstore.RotateProjectAvailableOAuthSecretInput{
				ProjectID: testProjectID,
				Lease:     lease,
				Material: oauthSecretMaterialForTest("access-new", "refresh-new",
					secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
			},
		)
		rotationResult <- rotateErr
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "secret_oauth_refresh_leases", blockingPID)
	_, err = pool.Exec(ctx, `SELECT pg_sleep(0.3)`)
	require.NoError(t, err, "wait for oauth refresh lease expiry")
	require.NoError(t, blocker.Rollback(ctx), "release oauth refresh lease blocker")
	require.ErrorIs(t, <-rotationResult, storeerr.ErrConflict, "rotation after lease expiry error")
}

func TestSecretGrantRevocationWaitsForInFlightOAuthRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "OAuth Grant Revocation Admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "oauth-grant-revocation",
		Material: oauthSecretMaterialForTest("access-old", "refresh-old",
			secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create OAuth secret")
	grant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret grant")
	lease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(
		ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID, TTL: time.Minute,
		},
	)
	require.NoError(t, err, "acquire OAuth refresh lease acquired")
	require.True(t, acquired, "acquire OAuth refresh lease acquired")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	require.NoError(t, controlTx.QueryRow(ctx, `
		SELECT owner_token
		FROM secret_oauth_refresh_leases
		WHERE org_id = $1 AND secret_id = $2 AND owner_token = $3
		FOR UPDATE
	`, lease.OrgID, lease.SecretID, lease.OwnerToken).Scan(new(uuid.UUID)), "lock OAuth refresh lease")

	rotationDone := integrationdb.RunAsyncError(func() error {
		_, rotateErr := store.Secrets().RotateProjectAvailableOAuthSecret(
			context.Background(),
			secretstore.RotateProjectAvailableOAuthSecretInput{
				ProjectID: testProjectID,
				Lease:     lease,
				Material: oauthSecretMaterialForTest("access-new", "refresh-new",
					secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
			},
		)
		return rotateErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockSecretOAuthRefreshLease", 1)

	revocationDone := integrationdb.RunAsyncError(func() error {
		_, revokeErr := store.Secrets().DeleteSecretGrant(context.Background(), secretstore.DeleteSecretGrantInput{
			OrgID: testOrgID, SecretID: secret.ID, GrantID: grant.ID,
			Actor: userPrincipal(admin.ID),
		})
		return revokeErr
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockSecret", 1)
	select {
	case err := <-revocationDone:
		t.Fatalf("secret grant revocation completed before OAuth rotation: %v", err)
	default:
	}

	require.NoError(t, controlTx.Commit(ctx), "release OAuth lease control transaction")
	for operation, done := range map[string]<-chan error{
		"rotate OAuth secret": rotationDone,
		"revoke secret grant": revocationDone,
	} {
		require.NoError(t, integrationdb.Await(t, done, operation), "%s", operation)
	}
	_, err = store.Secrets().GetSecretGrant(ctx, testOrgID, grant.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "secret grant after revocation error")
	rotated, err := store.Secrets().GetSecret(ctx, testOrgID, secret.ID)
	require.NoError(t, err, "load rotated OAuth secret")
	require.NotEqual(t, secret.CurrentVersionID, rotated.CurrentVersionID,
		"OAuth rotation did not persist before grant revocation")
}

func TestProjectOAuthOperationsWaitingBehindGrantRevocationRejectRevokedAccess(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"rotation", "lease acquisition"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := newSecretIntegrationStore(pool)
			admin := createSecretTestUser(t, ctx, store, "OAuth Revocation Winner Admin", "admin")
			secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
				OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "oauth-revocation-winner",
				Material: oauthSecretMaterialForTest("access-old", "refresh-old", secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
				Actor:    userPrincipal(admin.ID),
			})
			require.NoError(t, err, "create OAuth secret")
			grant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
				OrgID: testOrgID, SecretID: secret.ID, TargetProjectID: testProjectID, Actor: userPrincipal(admin.ID),
			})
			require.NoError(t, err, "create secret grant")
			leaseInput := secretstore.AcquireProjectOAuthRefreshLeaseInput{
				OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID, TTL: time.Minute,
			}
			var lease secretstore.OAuthRefreshLeaseRecord
			wantLeases := 0
			if operation == "rotation" {
				var acquired bool
				lease, acquired, err = store.Secrets().AcquireProjectOAuthRefreshLease(ctx, leaseInput)
				require.NoError(t, err, "acquire existing OAuth lease acquired")
				require.True(t, acquired, "acquire existing OAuth lease acquired")
				wantLeases = 1
			}

			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err = controlTx.Exec(ctx, `SELECT id FROM secret_grants WHERE org_id = $1 AND id = $2 FOR UPDATE`,
				testOrgID, grant.ID)
			require.NoError(t, err, "lock secret grant")
			revocationDone := integrationdb.RunAsyncError(func() error {
				_, revokeErr := store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
					OrgID: testOrgID, SecretID: secret.ID, GrantID: grant.ID, Actor: userPrincipal(admin.ID),
				})
				return revokeErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteSecretGrant", 1)
			mutationDone := integrationdb.RunAsync(func() (bool, error) {
				if operation == "rotation" {
					_, rotateErr := store.Secrets().RotateProjectAvailableOAuthSecret(
						ctx,
						secretstore.RotateProjectAvailableOAuthSecretInput{
							ProjectID: testProjectID, Lease: lease,
							Material: oauthSecretMaterialForTest("access-new", "refresh-new",
								secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
						},
					)
					return false, rotateErr
				}
				_, acquired, acquireErr := store.Secrets().AcquireProjectOAuthRefreshLease(ctx, leaseInput)
				return acquired, acquireErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockSecret", 1)
			require.NoError(t, controlTx.Commit(ctx), "release secret grant")
			require.NoError(t, integrationdb.Await(t, revocationDone, "revoke secret grant"), "revoke secret grant")
			outcome := integrationdb.Await(t, mutationDone, operation)
			require.ErrorIs(t, outcome.Err, storeerr.ErrNotFound, "%s", operation)
			require.False(t, outcome.Value, "%s", operation)
			var currentVersionID uuid.UUID
			var versions, leases, grants int
			require.NoError(t, pool.QueryRow(ctx, `
SELECT current_version_id,
  (SELECT count(*) FROM secret_versions WHERE secret_id = secrets.id),
  (SELECT count(*) FROM secret_oauth_refresh_leases WHERE secret_id = secrets.id),
  (SELECT count(*) FROM secret_grants WHERE secret_id = secrets.id)
FROM secrets WHERE org_id = $1 AND id = $2
`, testOrgID, secret.ID).Scan(&currentVersionID, &versions, &leases, &grants), "load OAuth state after revocation")
			if currentVersionID != secret.CurrentVersionID || versions != 1 || leases != wantLeases || grants != 0 {
				t.Fatalf("unexpected OAuth state: version=%s versions=%d leases=%d (want %d) grants=%d",
					currentVersionID, versions, leases, wantLeases, grants)
			}
		})
	}
}

func TestResolveMachineProviderAuthTokenReportsMissingSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	_, err := store.Execution().ResolveMachineProviderAuthToken(ctx, testOrgID, management.Tenant, uuid.New(), "")
	require.Error(t, err, "missing provider auth secret error")
	require.Equal(t, "machine pool provider auth secret is unavailable", err.Error(), "missing provider auth secret error")
	require.NotErrorIs(t, err, storeerr.ErrNotFound, "missing provider auth secret error")
}

func TestResolveMachineProviderConfigSecretReadsTheStoredValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Secret Admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "provider-config-secret",
		Material: secrets.GenericMaterial{Value: " p@ss "}, Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create provider config secret")
	value, err := store.Execution().ResolveMachineProviderConfigSecret(ctx, testOrgID, secret.ID)
	require.NoError(t, err, "read provider config secret")
	require.Equal(t, " p@ss ", value, "read provider config secret")
	_, err = store.Execution().ResolveMachineProviderConfigSecret(ctx, testOrgID, uuid.New())
	require.EqualError(t, err, "secret is unavailable", "missing provider config secret")
	_, err = store.Execution().ResolveMachineProviderConfigSecret(ctx, uuid.New(), secret.ID)
	require.EqualError(t, err, "secret is unavailable", "another org's provider config secret")

	userSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerUser, OwnerUserID: admin.ID,
		Name: "user-provider-config-secret", Material: secrets.GenericMaterial{Value: "user"},
		Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create user-owned secret")
	_, err = store.Execution().ResolveMachineProviderConfigSecret(ctx, testOrgID, userSecret.ID)
	require.EqualError(t, err, "secret is unavailable", "user-owned provider config secret")

	oauthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "oauth-provider-config-secret",
		Material: oauthSecretMaterialForTest("oauth-access", "", secrets.OAuthAccessTokenLifetime{}),
		Actor:    userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create oauth secret")
	_, err = store.Execution().ResolveMachineProviderConfigSecret(ctx, testOrgID, oauthSecret.ID)
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "non-generic provider config secret")
}

func TestMachinePoolProxyPasswordSecretReferences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Proxy Password Admin", "admin")
	createSecret := func(name, ownerKind string, material secrets.Material) uuid.UUID {
		input := secretstore.CreateSecretInput{
			OrgID: testOrgID, OwnerKind: ownerKind, Name: name, Material: material, Actor: userPrincipal(admin.ID),
		}
		if ownerKind == secretstore.SecretOwnerUser {
			input.OwnerUserID = admin.ID
		}
		secret, _, err := store.Secrets().CreateSecret(ctx, input)
		require.NoError(t, err, "create %s", name)
		return secret.ID
	}
	generic := secrets.GenericMaterial{Value: "value"}
	apiKey := createSecret("proxy-pool-api-key", secretstore.SecretOwnerOrg, generic)
	password := createSecret("proxy-pool-password", secretstore.SecretOwnerOrg, generic)
	replacement := createSecret("proxy-pool-replacement", secretstore.SecretOwnerOrg, generic)
	userOwned := createSecret("proxy-pool-user-password", secretstore.SecretOwnerUser, generic)
	oauth := createSecret("proxy-pool-oauth", secretstore.SecretOwnerOrg,
		oauthSecretMaterialForTest("oauth-access", "", secrets.OAuthAccessTokenLifetime{}))
	uppercase := json.RawMessage(strings.Replace(
		string(proxyPasswordConfigForTest(t, password)), "password_secret_id", "PASSWORD_SECRET_ID", 1,
	))

	for _, test := range []struct {
		config json.RawMessage
		want   error
	}{
		{config: proxyPasswordConfigForTest(t, uuid.New()), want: storeerr.ErrNotFound},
		{config: proxyPasswordConfigForTest(t, userOwned), want: storeerr.ErrNotFound},
		{config: proxyPasswordConfigForTest(t, oauth), want: storeerr.ErrInvalidSecretRequest},
		{config: uppercase, want: storeerr.ErrInvalidRequest},
	} {
		_, err := createMachinePoolReferencingSecretForTest(ctx, store, "Unusable Proxy Pool", apiKey, test.config)
		require.ErrorIs(t, err, test.want, "create a pool with an unusable proxy password")
	}

	created, err := createMachinePoolReferencingSecretForTest(
		ctx, store, "Proxy Pool", apiKey, proxyPasswordConfigForTest(t, password),
	)
	require.NoError(t, err, "create a pool with a proxy password")
	updateProxy := func(secretID uuid.UUID) error {
		_, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
			OrgID: testOrgID, ID: created.ID, ProviderConfig: proxyPasswordConfigForTest(t, secretID),
		})
		return err
	}
	deleteSecret := func(secretID uuid.UUID) error {
		_, err := store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
			OrgID: testOrgID, SecretID: secretID, Actor: userPrincipal(admin.ID),
		})
		return err
	}
	require.ErrorIs(t, updateProxy(uuid.New()), storeerr.ErrNotFound, "update a pool to a missing proxy password")
	require.ErrorIs(t, deleteSecret(password), storeerr.ErrConflict, "delete a proxy password in use")
	require.NoError(t, updateProxy(replacement), "replace the proxy password")
	require.NoError(t, deleteSecret(password), "delete the replaced proxy password")
	require.ErrorIs(t, deleteSecret(replacement), storeerr.ErrConflict, "delete the new proxy password")
	_, err = store.Execution().DeleteMachinePool(ctx, testOrgID, created.ID)
	require.NoError(t, err, "delete machine pool")
	require.NoError(t, deleteSecret(replacement), "delete a proxy password after its pool is gone")
}

func TestCanonicalSecretPaginationIsStableForEqualTimestamps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Pagination Admin", "admin")
	want := make([]uuid.UUID, 0, 3)
	for _, name := range []string{"equal-a", "equal-b", "equal-c"} {
		record, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: name,
			Metadata: resourcemeta.Metadata{"pagination": "equal"},
			Material: secrets.GenericMaterial{Value: name}, Actor: userPrincipal(admin.ID),
		})
		require.NoError(t, err, "create %s", name)
		want = append(want, record.ID)
	}
	sort.Slice(want, func(i, j int) bool { return want[i].String() > want[j].String() })
	var got []uuid.UUID
	var after listing.Cursor
	for {
		page, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
			OrgID: testOrgID, Actor: userPrincipal(admin.ID),
			Filters: secretstore.SecretListFilters{
				OwnerKind: secretstore.SecretOwnerOrg,
				Metadata:  map[string]string{"pagination": "equal"},
			},
			Limit: 1, List: listing.Options{After: after},
		})
		require.NoError(t, err, "list canonical page")
		require.Equal(t, 1, len(page.Secrets), "page size")
		record := page.Secrets[0]
		got = append(got, record.ID)
		if !page.HasMore {
			break
		}
		after = page.Next
	}
	require.True(t, reflect.DeepEqual(got, want), "equal-timestamp pages = %v, want %v", got, want)
}

func TestSecretReferenceAdmissionSerializesWithDeletion(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		asProxyPassword bool
	}{{name: "provider auth"}, {name: "proxy password", asProxyPassword: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			testSecretReferenceAdmissionSerializesWithDeletion(t, test.asProxyPassword)
		})
	}
}

func poolSecretReferenceForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	adminID, secretID uuid.UUID,
	asProxyPassword bool,
) (uuid.UUID, json.RawMessage) {
	t.Helper()
	if !asProxyPassword {
		return secretID, json.RawMessage(`{}`)
	}
	apiKey, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID: testOrgID, OwnerKind: secretstore.SecretOwnerOrg, Name: "reference-api-key",
		Material: secrets.GenericMaterial{Value: "provider-token"}, Actor: userPrincipal(adminID),
	})
	require.NoError(t, err, "create provider api key")
	return apiKey.ID, proxyPasswordConfigForTest(t, secretID)
}

func testSecretReferenceAdmissionSerializesWithDeletion(t *testing.T, asProxyPassword bool) {
	t.Run("reference wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pool := openIntegrationDB(t, ctx)
		seedMigratedDB(t, ctx, pool)
		store := newSecretIntegrationStore(pool)
		admin := createSecretTestUser(t, ctx, store, "Secret Reference Winner", "admin")
		secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID:     testOrgID,
			OwnerKind: secretstore.SecretOwnerOrg,
			Name:      "reference-wins",
			Material:  secrets.GenericMaterial{Value: "provider-token"},
			Actor:     userPrincipal(admin.ID),
		})
		require.NoError(t, err, "create secret")
		apiKeyID, providerConfig := poolSecretReferenceForTest(t, ctx, store, admin.ID, secret.ID, asProxyPassword)

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		require.NoError(t, dbsqlc.New(controlTx).LockResourceCreation(ctx, dbsqlc.LockResourceCreationParams{
			ResourceKind: "machine_pools",
			Scope:        testOrgID.String(),
		}), "lock machine pool creation")

		poolName := "Secret Reference Winner Pool"
		createDone := integrationdb.RunAsync(func() (executionstore.MachinePoolRecord, error) {
			return createMachinePoolReferencingSecretForTest(ctx, store, poolName, apiKeyID, providerConfig)
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockResourceCreation", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Secrets().DeleteSecretOnceForIntegration(ctx, secretstore.DeleteSecretInput{
				OrgID: testOrgID, SecretID: secret.ID, Actor: userPrincipal(admin.ID),
			})
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockSecret", 1)
		require.NoError(t, controlTx.Commit(ctx), "release reference control transaction")

		created := integrationdb.AwaitSuccess(t, createDone, "create machine pool before secret deletion")
		require.Equal(t, apiKeyID, created.ProviderAuthSecretID, "machine pool secret")
		require.JSONEq(t, string(providerConfig), string(created.ProviderConfig), "machine pool provider config")
		require.ErrorIs(t, integrationdb.Await(t, deleteDone, "secret deletion"), storeerr.ErrConflict,
			"delete newly referenced secret error")
	})

	t.Run("deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pool := openIntegrationDB(t, ctx)
		seedMigratedDB(t, ctx, pool)
		store := newSecretIntegrationStore(pool)
		admin := createSecretTestUser(t, ctx, store, "Secret Deletion Winner", "admin")
		secret, version, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID:     testOrgID,
			OwnerKind: secretstore.SecretOwnerOrg,
			Name:      "deletion-wins",
			Material:  secrets.GenericMaterial{Value: "provider-token"},
			Actor:     userPrincipal(admin.ID),
		})
		require.NoError(t, err, "create secret")
		apiKeyID, providerConfig := poolSecretReferenceForTest(t, ctx, store, admin.ID, secret.ID, asProxyPassword)

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		_, err = controlTx.Exec(ctx,
			`SELECT id FROM secret_versions WHERE org_id = $1 AND secret_id = $2 AND id = $3 FOR UPDATE`, testOrgID,
			secret.ID, version.ID)
		require.NoError(t, err, "lock secret version")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Secrets().DeleteSecretOnceForIntegration(ctx, secretstore.DeleteSecretInput{
				OrgID: testOrgID, SecretID: secret.ID, Actor: userPrincipal(admin.ID),
			})
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteSecretVersions", 1)

		poolName := "Secret Deletion Winner Pool"
		createDone := integrationdb.RunAsyncError(func() error {
			_, createErr := createMachinePoolReferencingSecretForTest(ctx, store, poolName, apiKeyID, providerConfig)
			return createErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockSecretForReference", 1)
		require.NoError(t, controlTx.Commit(ctx), "release deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "secret deletion"), "delete secret before reference creation")
		require.ErrorIs(t, integrationdb.Await(t, createDone, "machine pool creation"), storeerr.ErrNotFound,
			"create machine pool after secret deletion error")
		var activePoolCount, versionCount int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*)::integer FROM machine_pools WHERE org_id = $1 AND name = $2 AND deleted_at IS NULL`,
			testOrgID, poolName).Scan(&activePoolCount), "count machine pools after secret deletion")
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*)::integer FROM secret_versions WHERE org_id = $1 AND secret_id = $2`, testOrgID,
			secret.ID).Scan(&versionCount), "count secret versions after deletion")
		require.Equal(t, 0, activePoolCount, "rows after secret deletion: active pools")
		require.Equal(t, 0, versionCount, "rows after secret deletion: active pools")
	})
}

func TestUserOwnedSecretIsTenantBoundAndGrantable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	user := createSecretTestUser(t, ctx, store, "OAuth User", "member")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    user.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add project membership")

	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: user.ID,
		Name:        "github-oauth",
		Metadata:    resourcemeta.Metadata{"provider": "github", "external_user_id": "octo"},
		Material:    oauthSecretMaterialForTest("gh-access", "gh-refresh", secrets.OAuthAccessTokenLifetime{}),
		Actor:       userPrincipal(user.ID),
	})
	require.NoError(t, err, "create user-owned secret")
	require.Equal(t, user.ID, secret.OwnerUserID, "unexpected user secret: %+v", secret)
	require.Equal(t, secretstore.SecretKindOAuthTokenSet, secret.Kind, "unexpected user secret: %+v", secret)
	assertNoPlaintextInSecretVersions(t, ctx, store, "gh-access")
	assertNoPlaintextInSecretVersions(t, ctx, store, "gh-refresh")

	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(user.ID),
	})
	require.NoError(t, err, "grant user secret")
	userSecretPage, err := store.Secrets().ListSecrets(ctx, secretstore.ListSecretsInput{
		OrgID: testOrgID, Actor: userPrincipal(user.ID),
		Filters: secretstore.SecretListFilters{
			OwnerKind: secretstore.SecretOwnerUser,
			Metadata:  map[string]string{"external_user_id": "octo"},
		},
		Limit: 10,
	})
	require.NoError(t, err, "list user secrets")
	userSecrets := userSecretPage.Secrets
	require.Len(t, userSecrets, 1, "user owner list %+v", secret)
	require.Equal(t, secret.ID, userSecrets[0].ID, "user owner list %+v", secret)
	available, err := store.Secrets().AuthorizeSecretForProjectReference(
		ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID},
	)
	require.NoError(t, err, "authorize user secret")
	require.True(t, available, "user-owned granted secret should be project-available")
}

func TestSecretVersionKeyRewrapRetiresOldEncryptionKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	oldWrapper, err := secrets.NewLocalKeyWrapper("old-key",
		map[string][]byte{"old-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new old keyWrapper")
	store := newIntegrationStore(pool, WithSecretKeyWrapper(oldWrapper))
	admin := createSecretTestUser(t, ctx, store, "Rotation Admin", "admin")
	secret, firstVersion, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "rotating",
		Material:  secrets.GenericMaterial{Value: "old-key-secret-v1"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret with old key")
	require.Equal(t, "old-key", firstVersion.KeyID, "initial key id")
	updated, secondVersion, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Material: secrets.GenericMaterial{Value: "old-key-secret-v2"},
		Actor:    userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create second old-key version")
	if secondVersion.KeyID != "old-key" || secondVersion.VersionNumber != 2 ||
		updated.CurrentVersionID != secondVersion.ID {
		t.Fatalf("unexpected second version: updated=%+v version=%+v", updated, secondVersion)
	}

	rotatedLocalWrapper, err := secrets.NewLocalKeyWrapper("new-key", map[string][]byte{
		"old-key": []byte("0123456789abcdef0123456789abcdef"),
		"new-key": []byte("abcdef0123456789abcdef0123456789"),
	})
	require.NoError(t, err, "new rotated keyWrapper")
	rotatedWrapper := &testWrappedByKeyWrapper{base: rotatedLocalWrapper, wrappedBy: "external-test"}
	rotatedStore := newIntegrationStore(pool, WithSecretKeyWrapper(rotatedWrapper))
	result, err := rotatedStore.Secrets().RewrapSecretVersionsByKeyID(ctx, "old-key")
	require.NoError(t, err, "rewrap old key")
	if result.Scanned != 2 || result.Rewrapped != 2 || result.Remaining != 0 {
		t.Fatalf("rewrap result = %+v, want scanned=2 rewrapped=2 remaining=0", result)
	}
	_, err = rotatedStore.Secrets().RewrapSecretVersionsByKeyID(ctx, "new-key")
	require.Error(t, err, "expected active-key rewrap to fail")
	for _, version := range []secretstore.SecretVersionRecord{firstVersion, secondVersion} {
		row, err := testQueries(rotatedStore).GetSecretVersion(ctx,
			dbsqlc.GetSecretVersionParams{OrgID: secret.OrgID, SecretID: secret.ID, ID: version.ID})
		require.NoError(t, err, "get rewrapped version %s", version.ID)
		require.Equal(t, "new-key", row.KeyID, "rewrapped key id")
		require.Equal(t, "external-test", row.DekWrappedBy, "rewrapped wrapper")
	}
	oldRows, err := testQueries(rotatedStore).ListSecretVersionsByKeyID(ctx,
		dbsqlc.ListSecretVersionsByKeyIDParams{KeyID: "old-key"})
	require.NoError(t, err, "list old-key versions")
	require.Len(t, oldRows, 0, "old-key versions remain after rewrap")
	newOnlyLocalWrapper, err := secrets.NewLocalKeyWrapper("new-key",
		map[string][]byte{"new-key": []byte("abcdef0123456789abcdef0123456789")})
	require.NoError(t, err, "new-only keyWrapper")
	newOnlyWrapper := &testWrappedByKeyWrapper{base: newOnlyLocalWrapper, wrappedBy: "external-test"}
	newOnlyStore := newIntegrationStore(pool, WithSecretKeyWrapper(newOnlyWrapper))
	assertDecryptsCurrentSecretVersion(t, ctx, newOnlyStore, newOnlyWrapper, updated,
		secrets.Payload{secrets.KeyValue: "old-key-secret-v2"})
	assertDecryptsSecretVersion(t, ctx, newOnlyStore, newOnlyWrapper, updated, firstVersion.ID,
		secrets.Payload{secrets.KeyValue: "old-key-secret-v1"})
}

func TestSecretVersionSchemaRejectsInvalidEncryptionEnvelope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 3, 14, 30, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Envelope Admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "schema-envelope",
		Material:  secrets.GenericMaterial{Value: "schema-secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret")

	cases := []struct {
		name             string
		payloadKeysSQL   string
		encryptionScheme string
		encryptedDEKSQL  string
		ciphertextSQL    string
	}{
		{
			name:             "empty payload keys",
			payloadKeysSQL:   "'{}'::text[]",
			encryptionScheme: secrets.EncryptionSchemeAES256GCMEnvelopeV1,
			encryptedDEKSQL:  "decode(repeat('01', 48), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 17), 'hex')",
		},
		{
			name:             "null payload key",
			payloadKeysSQL:   "ARRAY[NULL]::text[]",
			encryptionScheme: secrets.EncryptionSchemeAES256GCMEnvelopeV1,
			encryptedDEKSQL:  "decode(repeat('01', 48), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 17), 'hex')",
		},
		{
			name:             "empty payload key",
			payloadKeysSQL:   "ARRAY['']::text[]",
			encryptionScheme: secrets.EncryptionSchemeAES256GCMEnvelopeV1,
			encryptedDEKSQL:  "decode(repeat('01', 48), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 17), 'hex')",
		},
		{
			name:             "unsupported encryption scheme",
			payloadKeysSQL:   "ARRAY['value']::text[]",
			encryptionScheme: "future-scheme",
			encryptedDEKSQL:  "decode(repeat('01', 48), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 17), 'hex')",
		},
		{
			name:             "short local encrypted dek",
			payloadKeysSQL:   "ARRAY['value']::text[]",
			encryptionScheme: secrets.EncryptionSchemeAES256GCMEnvelopeV1,
			encryptedDEKSQL:  "decode(repeat('01', 47), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 17), 'hex')",
		},
		{
			name:             "short payload ciphertext",
			payloadKeysSQL:   "ARRAY['value']::text[]",
			encryptionScheme: secrets.EncryptionSchemeAES256GCMEnvelopeV1,
			encryptedDEKSQL:  "decode(repeat('01', 48), 'hex')",
			ciphertextSQL:    "decode(repeat('04', 16), 'hex')",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := store.pool.Exec(ctx, `
				INSERT INTO secret_versions(
				    id, org_id, secret_id, version_number, payload_keys, encryption_scheme, key_id, dek_wrapped_by,
				    encrypted_dek, encrypted_dek_nonce, nonce, ciphertext, created_at
					)
					VALUES (
						uuidv7(), $1, $2, 2, `+tt.payloadKeysSQL+`, $3, 'test-key', 'local',
					    `+tt.encryptedDEKSQL+`, decode(repeat('02', 12), 'hex'), decode(repeat('03', 12), 'hex'), `+tt.ciphertextSQL+`,
					    $4::timestamptz
					)
				`, secret.OrgID, secret.ID, tt.encryptionScheme, now.Add(time.Second))
			require.True(t, isSecretCheckViolation(err), "insert invalid envelope error = %v, want check violation", err)
		})
	}
}

func TestSecretSchemaRequiresCurrentVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 3, 14, 40, 0, 0, time.UTC)
	_ = createSecretTestUser(t, ctx, store, "Current Version Admin", "admin")

	_, err := store.pool.Exec(ctx, `
		INSERT INTO secrets(
			id, org_id, management_kind, owner_kind, name, kind, metadata, current_version_id,
			created_at, updated_at
		)
		VALUES (
			uuidv7(), $1, 'tenant', 'org', 'missing-current-version', 'generic', '{}'::jsonb, NULL,
			$2::timestamptz, $2::timestamptz
		)
	`, testOrgID, now)
	// Live secrets must point at a current version; only soft-deleted secrets
	// may have it cleared.
	require.True(t, isSQLCheckViolation(err), "insert secret without current version error = %v, want check violation",
		err)

	_, err = store.pool.Exec(ctx, `
		INSERT INTO secrets(
			id, org_id, management_kind, owner_kind, name, kind, metadata, current_version_id,
			created_at, updated_at
		)
		VALUES (
			uuidv7(), $1, 'tenant', 'org', 'dangling-current-version', 'generic', '{}'::jsonb, uuidv7(),
			$2::timestamptz, $2::timestamptz
		)
	`, testOrgID, now)
	require.True(t, isSecretForeignKeyViolation(err),
		"insert secret with dangling current version error = %v, want foreign-key violation", err)
}

func TestSecretAuthorityIsImmutable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Kind Admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "kind-immutable",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret")
	for _, test := range []struct {
		name  string
		query string
		value any
	}{
		{name: "id", query: `UPDATE secrets SET id = $1 WHERE org_id = $2 AND id = $3`, value: testID("changed-secret-id")},
		{
			name:  "organization",
			query: `UPDATE secrets SET org_id = $1 WHERE org_id = $2 AND id = $3`,
			value: testID("changed-secret-org"),
		},
		{
			name:  "management kind",
			query: `UPDATE secrets SET management_kind = $1 WHERE org_id = $2 AND id = $3`,
			value: "cluster",
		},
		{name: "kind", query: `UPDATE secrets SET kind = $1 WHERE org_id = $2 AND id = $3`, value: "oauth_token_set"},
		{name: "owner", query: `UPDATE secrets SET owner_kind = $1 WHERE org_id = $2 AND id = $3`, value: "project"},
	} {
		_, err := store.pool.Exec(ctx, test.query, test.value, secret.OrgID, secret.ID)
		require.True(t, isPgCode(err, "25006"), "update secret %s error = %v, want SQLSTATE 25006", test.name, err)
	}
}

func TestSecretNameAndGrantUniqueness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Secrets Admin", "admin")

	input := secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "shared",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(admin.ID),
	}
	tooManyEntries := resourcemeta.Metadata{}
	for i := range resourcemeta.MaxEntries + 1 {
		tooManyEntries[fmt.Sprintf("key-%d", i)] = "value"
	}
	tooManyEntriesInput := input
	tooManyEntriesInput.Name = "too-many-entries-metadata"
	tooManyEntriesInput.Metadata = tooManyEntries
	if _, _, err := store.Secrets().CreateSecret(ctx,
		tooManyEntriesInput); !errors.Is(err, storeerr.ErrInvalidSecretRequest) {
		t.Fatalf("create secret with too many metadata entries error = %v, want ErrInvalidSecretRequest", err)
	}
	oversizedMetadataInput := input
	oversizedMetadataInput.Name = "oversized-metadata"
	oversizedMetadataInput.Metadata = resourcemeta.Metadata{"value": strings.Repeat("x", resourcemeta.MaxValueLength+1)}
	if _, _, err := store.Secrets().CreateSecret(ctx,
		oversizedMetadataInput); !errors.Is(err, storeerr.ErrInvalidSecretRequest) {
		t.Fatalf("create secret with oversized metadata error = %v, want ErrInvalidSecretRequest", err)
	}
	first, _, err := store.Secrets().CreateSecret(ctx, input)
	require.NoError(t, err, "create secret")
	_, _, err = store.Secrets().CreateSecret(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate owner/name error")
	_, err = store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: first.ID,
		Name:     " invalid secret ",
		Actor:    userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretName, "update secret with invalid name error")
	renamed, err := store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: first.ID,
		Name:     "shared-renamed",
		Metadata: resourcemeta.Metadata{"label": "renamed"},
		Actor:    userPrincipal(admin.ID),
	})
	require.NoError(t, err, "update secret metadata")
	require.Equal(t, "shared-renamed", renamed.Name, "updated secret metadata = %+v", renamed)
	assertDecodedJSONEqual(t, renamed.Metadata, `{"label":"renamed"}`)
	_, err = store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: first.ID,
		Name:     "bad-metadata",
		Metadata: resourcemeta.Metadata{"": "value"},
		Actor:    userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretRequest, "update secret with empty metadata key error")
	secondOrgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "other-shared",
		Material:  secrets.GenericMaterial{Value: "second-secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create second org secret")
	if _, err := store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: secondOrgSecret.ID,
		Name:     "shared-renamed",
		Actor:    userPrincipal(admin.ID),
	}); !errors.Is(err, storeerr.ErrConflict) ||
		err.Error() != `a secret named "shared-renamed" already exists; choose a different name` {
		t.Fatalf("duplicate rename error = %v, want a named ErrConflict", err)
	}
	projectOwnedSameName, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "shared",
		Material:       secrets.GenericMaterial{Value: "project-secret"},
		Actor:          userPrincipal(admin.ID),
	})
	require.NoError(t, err, "project-owned same name should be allowed in distinct namespace")
	require.NotEqual(t, first.ID, projectOwnedSameName.ID, "project-owned same name reused org secret id: %+v",
		projectOwnedSameName)

	grant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        first.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create grant")
	loadedGrant, err := store.Secrets().GetSecretGrant(ctx, testOrgID, grant.ID)
	require.NoError(t, err, "get grant")
	if loadedGrant != grant {
		t.Fatalf("loaded grant = %+v, want %+v", loadedGrant, grant)
	}
	loadedForSecret, err := store.Secrets().GetSecretGrantForSourceSecret(ctx, testOrgID, first.ID, grant.ID)
	require.NoError(t, err, "get grant for source secret")
	if loadedForSecret != grant {
		t.Fatalf("loaded grant for source secret = %+v, want %+v", loadedForSecret, grant)
	}
	loadedForProject, err := store.Secrets().GetSecretGrantForTargetProject(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "get grant for target project")
	if loadedForProject != grant {
		t.Fatalf("loaded grant for target project = %+v, want %+v", loadedForProject, grant)
	}
	_, err = store.Secrets().GetSecretGrantForSourceSecret(ctx, testOrgID, projectOwnedSameName.ID, grant.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "get grant for wrong secret error")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        first.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate grant error")
	otherProject := testID("secret_other_project")
	_, err = store.pool.Exec(
		ctx,
		`
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Other Project', 'idem-secret-other-project', $3, $3)
`,
		otherProject,
		testOrgID,
		now,
	)
	require.NoError(t, err, "seed other project")
	_, err = store.Secrets().GetSecretGrantForTargetProject(ctx, testOrgID, otherProject, grant.ID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "get grant for wrong target project error")
	otherGrant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        first.ID,
		TargetProjectID: otherProject,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "same secret should be grantable to another project")
	require.NotEqual(t, grant.ID, otherGrant.ID, "grant to another project reused original grant id: %+v", otherGrant)
}

func TestSecretTenantBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 3, 15, 0, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Boundary Admin", "admin")
	member := createSecretTestUser(t, ctx, store, "Boundary Member", "member")

	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "boundary",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create secret")
	_, _, err = store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "member-org",
		Material:  secrets.GenericMaterial{Value: "secret"},
		Actor:     userPrincipal(member.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "create org secret as member error")
	_, _, err = store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "member-project",
		Material:       secrets.GenericMaterial{Value: "secret"},
		Actor:          userPrincipal(member.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "create project secret without project manage error")
	_, err = store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Name:     "member-rename",
		Actor:    userPrincipal(member.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "update org secret as member error")
	_, _, err = store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Material: secrets.GenericMaterial{Value: "new-secret"},
		Actor:    userPrincipal(member.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "rotate org secret as member error")
	_, err = store.Secrets().DeleteSecret(ctx,
		secretstore.DeleteSecretInput{OrgID: testOrgID, SecretID: secret.ID, Actor: userPrincipal(member.ID)})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "delete org secret as member error")
	otherOrgID := testID("secret_boundary_other_org")
	otherUser, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "Other Project Creator"})
	require.NoError(t, err, "create other project creator")
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id, name, created_at, updated_at) VALUES ($1, 'Other Org', $2, $2)`,
		otherOrgID, now)
	require.NoError(t, err, "seed other org")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: otherOrgID, UserID: otherUser.ID, Role: "owner"})
	require.NoError(t, err, "add other org membership")
	otherProject, err := store.Identity().CreateProjectForPrincipal(ctx, identitystore.CreateProjectForPrincipalInput{
		OrgID:   otherOrgID,
		Creator: userPrincipal(otherUser.ID),
		Name:    "Other Project",
	})
	require.NoError(t, err, "create other project")

	_, err = store.Secrets().GetSecret(ctx, otherOrgID, secret.ID)
	require.Error(t, err, "expected wrong-org get secret to fail")
	available, err := store.Secrets().AuthorizeSecretForProjectReference(
		ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{
			OrgID:     otherOrgID,
			ProjectID: otherProject.ID,
			SecretID:  secret.ID,
		},
	)
	require.NoError(t, err, "authorize wrong org")
	require.False(t, available, "secret should not be available through a different org")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: otherProject.ID,
		Actor:           userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "grant to cross-org project error")

	projectA := testProjectID
	projectB := testID("secret_boundary_project_b")
	_, err = store.pool.Exec(
		ctx,
		`
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Boundary Project B', 'idem-boundary-project-b', $3, $3)
`,
		projectB,
		testOrgID,
		now,
	)
	require.NoError(t, err, "seed project b")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: projectA,
		Actor:           userPrincipal(admin.ID),
	})
	require.NoError(t, err, "grant to project a")
	available, err = store.Secrets().AuthorizeSecretForProjectReference(ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{OrgID: testOrgID, ProjectID: projectA, SecretID: secret.ID})
	require.NoError(t, err, "authorize project a")
	require.True(t, available, "secret should be available to granted project")
	available, err = store.Secrets().AuthorizeSecretForProjectReference(ctx,
		secretstore.AuthorizeSecretForProjectReferenceInput{OrgID: testOrgID, ProjectID: projectB, SecretID: secret.ID})
	require.NoError(t, err, "authorize project b")
	require.False(t, available, "secret should not be available to an ungranted project")
}

func TestUserOwnedSecretRequiresOwnerActorAndMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	owner := createSecretTestUser(t, ctx, store, "Secret Owner", "member")
	other := createSecretTestUser(t, ctx, store, "Other User", "member")
	viewer := createSecretTestUser(t, ctx, store, "Viewer User", "member")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    owner.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add owner project membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    other.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add other project membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    viewer.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add viewer project membership")
	outsider, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "Outside User"})
	require.NoError(t, err, "create outsider")

	_, _, err = store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: owner.ID,
		Name:        "not-yours",
		Material:    secrets.GenericMaterial{Value: "secret"},
		Actor:       userPrincipal(other.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "create user secret as different user error")
	_, _, err = store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: outsider.ID,
		Name:        "outsider",
		Material:    secrets.GenericMaterial{Value: "secret"},
		Actor:       userPrincipal(outsider.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "create user secret for non-member error")

	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:       testOrgID,
		OwnerKind:   secretstore.SecretOwnerUser,
		OwnerUserID: owner.ID,
		Name:        "owned-oauth",
		Material:    oauthSecretMaterialForTest("access", "", secrets.OAuthAccessTokenLifetime{}),
		Actor:       userPrincipal(owner.ID),
	})
	require.NoError(t, err, "create owner secret")
	_, err = store.Secrets().UpdateSecretMetadata(ctx, secretstore.UpdateSecretMetadataInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Name:     "stolen",
		Actor:    userPrincipal(other.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "update user secret as other user error")
	_, _, err = store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Material: oauthSecretMaterialForTest("new-access", "", secrets.OAuthAccessTokenLifetime{}),
		Actor:    userPrincipal(other.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "rotate user secret as other user error")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(other.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "grant user secret as other user error")
	grant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        secret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(owner.ID),
	})
	require.NoError(t, err, "grant user secret as owner")
	_, err = store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
		OrgID: testOrgID, SecretID: grant.SecretID,
		GrantID: grant.ID, Actor: userPrincipal(viewer.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "revoke user secret grant as viewer error")
	_, err = store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
		OrgID: testOrgID, SecretID: grant.SecretID,
		GrantID: grant.ID, Actor: userPrincipal(other.ID),
	})
	require.NoError(t, err, "project manager should be able to revoke project grant")
	_, err = store.Secrets().DeleteSecret(ctx,
		secretstore.DeleteSecretInput{OrgID: testOrgID, SecretID: secret.ID, Actor: userPrincipal(other.ID)})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "delete user secret as other user error")
}

func newSecretIntegrationKeyWrapper() secrets.KeyWrapper {
	keyWrapper, err := secrets.NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		panic(err)
	}
	return keyWrapper
}

func newSecretIntegrationStore(pool *pgxpool.Pool, opts ...Option) *Store {
	allOpts := []Option{
		WithSecretKeyWrapper(newSecretIntegrationKeyWrapper()),
		WithMachinePoolProviders(mergingMachinePoolProviders{}),
	}
	allOpts = append(allOpts, opts...)
	return newIntegrationStore(pool, allOpts...)
}

func proxyPasswordConfigForTest(t *testing.T, secretID uuid.UUID) json.RawMessage {
	t.Helper()
	publicID, err := publicid.Encode(publicid.KindSecret, secretID)
	require.NoError(t, err)
	return json.RawMessage(`{"outbound_proxy":{"url":"https://proxy.example.com",` +
		`"username":"omnara","password_secret_id":"` + publicID + `"}}`)
}

func createMachinePoolReferencingSecretForTest(
	ctx context.Context,
	store *Store,
	name string,
	secretID uuid.UUID,
	providerConfig json.RawMessage,
) (executionstore.MachinePoolRecord, error) {
	return store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 name,
			Provider:             "test.provider",
			ProviderConfig:       providerConfig,
			ProviderAuthSecretID: secretID,
			MaxTotalMachines:     1,
			MaxTotalCPU:          new(1),
			MaxTotalMemoryMB:     new(1024),
			MaxMachineCPU:        new(1),
			MaxMachineMemoryMB:   new(1024),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`),
		},
	))
}

type testWrappedByKeyWrapper struct {
	base      secrets.KeyWrapper
	wrappedBy string
}

func (w *testWrappedByKeyWrapper) ActiveKeyID(ctx context.Context) (string, error) {
	return w.base.ActiveKeyID(ctx)
}

func (w *testWrappedByKeyWrapper) WrapDataKey(
	ctx context.Context,
	dataKey []byte,
	associatedData []byte,
) (secrets.WrappedDataKey, error) {
	wrapped, err := w.base.WrapDataKey(ctx, dataKey, associatedData)
	if err != nil {
		return secrets.WrappedDataKey{}, err
	}
	wrapped.WrappedBy = w.wrappedBy
	return wrapped, nil
}

func (w *testWrappedByKeyWrapper) UnwrapDataKey(
	ctx context.Context,
	wrapped secrets.WrappedDataKey,
	associatedData []byte,
) ([]byte, error) {
	wrapped.WrappedBy = secrets.DEKWrappedByLocal
	return w.base.UnwrapDataKey(ctx, wrapped, associatedData)
}

func createSecretTestUser(
	t *testing.T,
	ctx context.Context,
	store *Store,
	name, orgRole string,
) identitystore.UserRecord {
	t.Helper()
	user, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: name})
	require.NoError(t, err, "create user")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: testOrgID, UserID: user.ID, Role: orgRole})
	require.NoError(t, err, "add org membership")
	return user
}

func assertNoPlaintextInSecretVersions(t *testing.T, ctx context.Context, store *Store, plaintext string) {
	t.Helper()
	var found bool
	require.NoError(t, store.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM secret_versions
			WHERE convert_to($1::text, 'UTF8') = ciphertext
			   OR position(convert_to($1::text, 'UTF8') in ciphertext) > 0
			   OR position(convert_to($1::text, 'UTF8') in encrypted_dek) > 0
		 )
	`, plaintext).Scan(&found), "scan secret version plaintext check")
	require.False(t, found, "secret_versions contains plaintext %q", plaintext)
}

func assertDecryptsCurrentSecretVersion(
	t *testing.T,
	ctx context.Context,
	store *Store,
	keyWrapper secrets.KeyWrapper,
	secret secretstore.SecretRecord,
	want secrets.Payload,
) {
	t.Helper()
	assertDecryptsSecretVersion(t, ctx, store, keyWrapper, secret, secret.CurrentVersionID, want)
}

func assertDecryptsSecretVersion(
	t *testing.T,
	ctx context.Context,
	store *Store,
	keyWrapper secrets.KeyWrapper,
	secret secretstore.SecretRecord,
	versionID uuid.UUID,
	want secrets.Payload,
) {
	t.Helper()
	row, err := testQueries(store).GetSecretVersion(ctx,
		dbsqlc.GetSecretVersionParams{OrgID: secret.OrgID, SecretID: secret.ID, ID: versionID})
	require.NoError(t, err, "get secret version")
	got, err := secrets.DecryptPayload(
		ctx,
		keyWrapper,
		secrets.EncryptedPayload{
			EncryptionScheme:  row.EncryptionScheme,
			KeyID:             row.KeyID,
			DEKWrappedBy:      row.DekWrappedBy,
			EncryptedDEK:      row.EncryptedDek,
			EncryptedDEKNonce: row.EncryptedDekNonce,
			Nonce:             row.Nonce,
			Ciphertext:        row.Ciphertext,
			PayloadKeys:       row.PayloadKeys,
		},
		secrets.AssociatedData{
			OrgID:         row.OrgID.String(),
			SecretID:      row.SecretID.String(),
			VersionID:     row.ID.String(),
			VersionNumber: row.VersionNumber,
			Kind:          secret.Kind,
		},
	)
	require.NoError(t, err, "decrypt persisted secret version %s", versionID)
	for key, value := range want {
		require.Equal(t, value, got[key], "decrypted key %q", key)
	}
}

func assertSecretRowsDeleted(t *testing.T, ctx context.Context, store *Store, secretID uuid.UUID) {
	t.Helper()
	var softDeleted bool
	var versionsCount, grantsCount, leasesCount int
	require.NoError(t, store.pool.QueryRow(ctx,
		`SELECT deleted_at IS NOT NULL AND current_version_id IS NULL FROM secrets WHERE id = $1`,
		secretID).Scan(&softDeleted), "load secret deleted_at")
	if err := store.pool.QueryRow(ctx, `SELECT count(*)::int FROM secret_versions WHERE secret_id = $1`, secretID).
		Scan(&versionsCount); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT count(*)::int FROM secret_grants WHERE secret_id = $1`, secretID).
		Scan(&grantsCount), "count grants")
	require.NoError(t, store.pool.QueryRow(ctx,
		`SELECT count(*)::int FROM secret_oauth_refresh_leases WHERE secret_id = $1`, secretID).
		Scan(&leasesCount), "count leases")
	require.True(t, softDeleted, "secret should be softDeleted with ciphertext destroyed")
	require.Equal(t, 0, versionsCount, "secret should be softDeleted with ciphertext destroyed")
	require.Equal(t, 0, grantsCount, "secret should be softDeleted with ciphertext destroyed")
	require.Equal(t, 0, leasesCount, "secret should be softDeleted with ciphertext destroyed")
}

func assertDecodedJSONEqual(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var gotValue any
	require.NoError(t, json.Unmarshal(got, &gotValue), "unmarshal got json %q", string(got))
	var wantValue any
	require.NoError(t, json.Unmarshal([]byte(want), &wantValue), "unmarshal want json %q", want)
	require.Equal(t, "", cmp.Diff(wantValue, gotValue), "JSON value mismatch (-want +got)")
}

func containsSecret(records []secretstore.SecretRecord, id uuid.UUID) bool {
	for _, record := range records {
		if record.ID == id {
			return true
		}
	}
	return false
}

func secretsFromAccesses(accesses []secretstore.ProjectSecretAccessRecord) []secretstore.SecretRecord {
	records := make([]secretstore.SecretRecord, 0, len(accesses))
	for _, access := range accesses {
		records = append(records, access.Secret)
	}
	return records
}

func isSecretCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func isSecretForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}
