//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func acquireCatalogLease(
	t *testing.T,
	ctx context.Context,
	store *Store,
	identity executionstore.MCPServerCatalogIdentity,
	owner uuid.UUID,
) (executionstore.MCPServerCatalogRecord, bool) {
	t.Helper()
	record, acquired, err := store.Execution().AcquireMCPServerCatalogRefreshLease(
		ctx,
		executionstore.AcquireMCPServerCatalogRefreshLeaseInput{Identity: identity, OwnerToken: owner, TTL: time.Minute},
	)
	require.NoError(t, err, "acquire catalog lease")
	return record, acquired
}

func seedCatalogForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	endpoint string,
	tools string,
) executionstore.MCPServerCatalogRecord {
	t.Helper()
	identity := executionstore.MCPServerCatalogIdentity{OrgID: testOrgID, EndpointURL: endpoint}
	owner := uuid.New()
	record, acquired := acquireCatalogLease(t, ctx, store, identity, owner)
	require.True(t, acquired, "seed catalog for %s: lease not acquired", endpoint)
	fetched, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID:           testOrgID,
		ID:              record.ID,
		OwnerToken:      owner,
		ProtocolVersion: "2025-11-25",
		ToolsSnapshot:   json.RawMessage(tools),
		ToolsFreshFor:   time.Minute,
	})
	require.NoError(t, err, "seed catalog for %s", endpoint)
	return fetched
}

func TestMCPServerCatalogLeaseAndFreshness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)

	identity := executionstore.MCPServerCatalogIdentity{OrgID: testOrgID, EndpointURL: "https://example.com/catalog-lease"}
	if _, found, err := store.Execution().GetMCPServerCatalog(ctx, identity); err != nil || found {
		t.Fatalf("catalog before lease: found=%t err=%v", found, err)
	}

	owner := uuid.New()
	created, acquired := acquireCatalogLease(t, ctx, store, identity, owner)
	require.True(t, acquired, "first lease was not acquired")
	if created.Fetched() || created.Revision != 0 || created.RefreshOwnerToken == nil ||
		*created.RefreshOwnerToken != owner {
		t.Fatalf("unexpected placeholder catalog: %+v", created)
	}
	competitor := uuid.New()
	busy, acquired := acquireCatalogLease(t, ctx, store, identity, competitor)
	require.False(t, acquired, "competing lease must not be acquired while the first lease is live")
	if busy.ID != created.ID || busy.RefreshOwnerToken == nil || *busy.RefreshOwnerToken != owner {
		t.Fatalf("competing lease returned a different row: %+v", busy)
	}
	if _, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID: testOrgID, ID: created.ID, OwnerToken: competitor, ProtocolVersion: "2026-07-28",
	}); !errors.Is(err, storeerr.ErrStateTransitionConflict) {
		t.Fatalf("mark fetched without lease error = %v, want state transition conflict", err)
	}

	tools := json.RawMessage(`[{"name":"greet","description":"say hi","inputSchema":{"type":"object"}}]`)
	fetched, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID:              testOrgID,
		ID:                 created.ID,
		OwnerToken:         owner,
		ProtocolVersion:    "2026-07-28",
		ServerCapabilities: json.RawMessage(`{"tools":{}}`),
		ServerInfo:         json.RawMessage(`{"name":"catalog-test"}`),
		Instructions:       "use greet",
		Discover:           executionstore.MCPServerCatalogCacheHint{Scope: "public", TTLMs: 3_600_000},
		DiscoverFreshFor:   time.Hour,
		ToolsSnapshot:      tools,
		Tools:              executionstore.MCPServerCatalogCacheHint{Scope: "private", TTLMs: 0},
		ToolsFreshFor:      5 * time.Minute,
	})
	require.NoError(t, err, "mark fetched")
	now := time.Now()
	if !fetched.Fetched() || fetched.Revision != 1 || fetched.RefreshOwnerToken != nil ||
		fetched.RefreshLeaseExpiresAt != nil {
		t.Fatalf("unexpected fetched catalog: %+v", fetched)
	}
	if !fetched.ToolsFreshAt(now) || fetched.DiscoverExpiresAt == nil || !now.Before(*fetched.DiscoverExpiresAt) ||
		fetched.ToolsFreshAt(now.Add(6*time.Minute)) {
		t.Fatalf("unexpected freshness windows: tools=%v discover=%v", fetched.ToolsExpiresAt, fetched.DiscoverExpiresAt)
	}
	if fetched.Tools.Scope != "private" || fetched.Tools.TTLMs != 0 || fetched.Discover.TTLMs != 3_600_000 {
		t.Fatalf("unexpected cache hints: %+v %+v", fetched.Tools, fetched.Discover)
	}
	require.True(t, jsoncanonical.Equal(fetched.ToolsSnapshot, tools), "unexpected catalog contents: %+v", fetched)
	require.Equal(t, "use greet", fetched.Instructions, "unexpected catalog contents: %+v", fetched)

	loaded, found, err := store.Execution().GetMCPServerCatalog(ctx, identity)
	if err != nil || !found || loaded.ID != created.ID || loaded.Revision != 1 {
		t.Fatalf("reload catalog: found=%t err=%v record=%+v", found, err, loaded)
	}

	second := uuid.New()
	relocked, acquired := acquireCatalogLease(t, ctx, store, identity, second)
	if !acquired || relocked.Revision != 1 || !jsoncanonical.Equal(relocked.ToolsSnapshot, tools) {
		t.Fatalf("relock after fetch: acquired=%t record=%+v", acquired, relocked)
	}
	_, err = store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID: testOrgID, ID: created.ID, OwnerToken: second, ProtocolVersion: "2025-11-25",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stateless catalog downgrade error")
	require.ErrorIs(t, store.Execution().MarkMCPServerCatalogRefreshFailed(ctx, testOrgID, created.ID, owner,
		"obsolete failure"), storeerr.ErrStateTransitionConflict, "expired owner must not publish an error")
	require.NoError(t, store.Execution().MarkMCPServerCatalogRefreshFailed(ctx, testOrgID, created.ID, second,
		"newer failure"))
	failed, _, err := store.Execution().GetMCPServerCatalog(ctx, identity)
	if err != nil || failed.RefreshError != "newer failure" || failed.ToolsFreshAt(time.Now()) {
		t.Fatalf("newer error did not invalidate freshness: %+v %v", failed, err)
	}
	recoveryOwner := uuid.New()
	_, acquired = acquireCatalogLease(t, ctx, store, identity, recoveryOwner)
	require.True(t, acquired, "recovery lease busy")
	recovered, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID: testOrgID, ID: created.ID, OwnerToken: recoveryOwner,
		ProtocolVersion: "2026-07-28", ToolsSnapshot: tools, ToolsFreshFor: time.Minute,
	})
	if err != nil || recovered.RefreshError != "" || !recovered.ToolsFreshAt(time.Now()) {
		t.Fatalf("newer success did not clear failure: %+v %v", recovered, err)
	}
	require.NoError(t, store.Execution().ReleaseMCPServerCatalogRefreshLease(ctx, testOrgID, created.ID, second),
		"release lease")
	released, _, err := store.Execution().GetMCPServerCatalog(ctx, identity)
	require.NoError(t, err, "lease not released record=%+v", released)
	require.Nil(t, released.RefreshOwnerToken, "lease not released record=%+v", released)
}

func TestMCPServerCatalogIdentityFollowsSecretVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	user := createSecretTestUser(t, ctx, store, "MCP Catalog Secret Admin", "admin")
	secret, version, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "mcp-catalog-bearer",
		Material:  secrets.GenericMaterial{Value: "token-v1"},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create secret")
	endpoint := "https://example.com/catalog-secret"
	anonymous := executionstore.MCPServerCatalogIdentity{OrgID: testOrgID, EndpointURL: endpoint}
	credentialed := executionstore.MCPServerCatalogIdentity{
		OrgID:       testOrgID,
		EndpointURL: endpoint,
		Credential:  &executionstore.MCPServerCatalogCredential{SecretID: secret.ID, SecretVersionID: version.ID},
	}
	fetchCatalog := func(
		identity executionstore.MCPServerCatalogIdentity,
		tools string,
	) executionstore.MCPServerCatalogRecord {
		t.Helper()
		owner := uuid.New()
		record, acquired := acquireCatalogLease(t, ctx, store, identity, owner)
		require.True(t, acquired, "acquire lease for %+v: not acquired", identity.Credential)
		fetched, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
			OrgID:           testOrgID,
			ID:              record.ID,
			OwnerToken:      owner,
			ProtocolVersion: "2026-07-28",
			ToolsSnapshot:   json.RawMessage(tools),
			ToolsFreshFor:   time.Minute,
		})
		require.NoError(t, err, "mark fetched for %+v", identity.Credential)
		return fetched
	}
	anonymousCatalog := fetchCatalog(anonymous, `[{"name":"anonymous"}]`)
	credentialedCatalog := fetchCatalog(credentialed, `[{"name":"credentialed"}]`)
	require.NotEqual(t, credentialedCatalog.ID, anonymousCatalog.ID,
		"anonymous and credentialed identities must not share a catalog row")
	if credentialedCatalog.Credential == nil || credentialedCatalog.Credential.SecretVersionID != version.ID {
		t.Fatalf("credentialed catalog lost its credential: %+v", credentialedCatalog)
	}

	_, rotated, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Material: secrets.GenericMaterial{Value: "token-v2"},
		Actor:    userPrincipal(user.ID),
	})
	require.NoError(t, err, "rotate secret")
	require.NotEqual(t, version.ID, rotated.ID, "expected a new secret version id")
	rotatedIdentity := credentialed
	rotatedIdentity.Credential = &executionstore.MCPServerCatalogCredential{
		SecretID:        secret.ID,
		SecretVersionID: rotated.ID,
	}
	if _, found, err := store.Execution().GetMCPServerCatalog(ctx, rotatedIdentity); err != nil || found {
		t.Fatalf("rotated identity must start without a catalog: found=%t err=%v", found, err)
	}
	stale, found, err := store.Execution().GetMCPServerCatalog(ctx, credentialed)
	if err != nil || !found || stale.ID != credentialedCatalog.ID {
		t.Fatalf("previous version catalog should remain until its version is destroyed: found=%t err=%v", found, err)
	}

	_, err = pool.Exec(ctx, `DELETE FROM secret_versions WHERE secret_id = $1 AND id = $2`, secret.ID, version.ID)
	require.NoError(t, err, "destroy old secret version")
	if _, found, err := store.Execution().GetMCPServerCatalog(ctx, credentialed); err != nil || found {
		t.Fatalf("catalog must cascade with its secret version: found=%t err=%v", found, err)
	}
	if _, found, err := store.Execution().GetMCPServerCatalog(ctx, anonymous); err != nil || !found {
		t.Fatalf("anonymous catalog must survive secret rotation: found=%t err=%v", found, err)
	}
}

func TestMCPServerCatalogFollowsRefreshedOAuthToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	user := createSecretTestUser(t, ctx, store, "MCP Catalog OAuth Admin", "admin")
	material := oauthSecretMaterialForTest("access-1", "refresh-1", secrets.FixedOAuthAccessTokenLifetime(time.Hour))
	secret, version, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "mcp-catalog-oauth",
		Material:       material,
		Actor:          userPrincipal(user.ID),
	})
	require.NoError(t, err, "create oauth secret")
	identityFor := func(endpoint string, versionID uuid.UUID) executionstore.MCPServerCatalogIdentity {
		return executionstore.MCPServerCatalogIdentity{
			OrgID:       testOrgID,
			EndpointURL: endpoint,
			Credential:  &executionstore.MCPServerCatalogCredential{SecretID: secret.ID, SecretVersionID: versionID},
		}
	}
	fetchCatalog := func(identity executionstore.MCPServerCatalogIdentity) executionstore.MCPServerCatalogRecord {
		t.Helper()
		owner := uuid.New()
		record, acquired := acquireCatalogLease(t, ctx, store, identity, owner)
		require.True(t, acquired, "acquire lease for %s", identity.EndpointURL)
		fetched, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
			OrgID:           testOrgID,
			ID:              record.ID,
			OwnerToken:      owner,
			ProtocolVersion: "2025-11-25",
			ToolsSnapshot:   json.RawMessage(`[{"name":"greet"}]`),
			ToolsFreshFor:   time.Hour,
		})
		require.NoError(t, err, "mark fetched for %s", identity.EndpointURL)
		return fetched
	}
	first := fetchCatalog(identityFor("https://example.com/oauth-one", version.ID))
	second := fetchCatalog(identityFor("https://example.com/oauth-two", version.ID))
	refreshing := uuid.New()
	_, acquired := acquireCatalogLease(t, ctx, store, identityFor("https://example.com/oauth-two", version.ID), refreshing)
	require.True(t, acquired, "hold a refresh lease across the token refresh")

	lease, acquired, err := store.Secrets().AcquireProjectOAuthRefreshLease(ctx,
		secretstore.AcquireProjectOAuthRefreshLeaseInput{
			OrgID: testOrgID, ProjectID: testProjectID, SecretID: secret.ID, TTL: 30 * time.Second,
		})
	require.NoError(t, err, "acquire oauth refresh lease")
	require.True(t, acquired, "acquire oauth refresh lease")
	refreshed, err := store.Secrets().RotateProjectAvailableOAuthSecret(ctx,
		secretstore.RotateProjectAvailableOAuthSecretInput{
			ProjectID: testProjectID,
			Lease:     lease,
			Material: oauthSecretMaterialForTest("access-2", "refresh-2",
				secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		})
	require.NoError(t, err, "refresh oauth token")
	require.NotEqual(t, version.ID, refreshed.CurrentVersionID, "refresh did not store a new version")

	for _, catalog := range []executionstore.MCPServerCatalogRecord{first, second} {
		moved, found, err := store.Execution().GetMCPServerCatalog(ctx,
			identityFor(catalog.EndpointURL, refreshed.CurrentVersionID))
		require.NoError(t, err, "load catalog for the refreshed token")
		require.True(t, found, "catalog for %s did not follow the refreshed token", catalog.EndpointURL)
		require.Equal(t, catalog.ID, moved.ID, "a token refresh must keep the catalog connections are bound to")
		require.Equal(t, catalog.Revision, moved.Revision, "a token refresh must not count as a fetch")
		require.True(t, moved.ToolsFreshAt(time.Now()), "a token refresh must keep the catalog fresh")
		_, found, err = store.Execution().GetMCPServerCatalog(ctx, identityFor(catalog.EndpointURL, version.ID))
		require.NoError(t, err, "load catalog for the replaced token")
		require.False(t, found, "catalog for %s stayed with the replaced token", catalog.EndpointURL)
	}
	_, err = store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID:           testOrgID,
		ID:              second.ID,
		OwnerToken:      refreshing,
		ProtocolVersion: "2025-11-25",
		ToolsSnapshot:   json.RawMessage(`[{"name":"greet"},{"name":"wave"}]`),
		ToolsFreshFor:   time.Hour,
	})
	require.NoError(t, err, "a refresh in flight must still be stored after the token refresh")

	_, reauthorized, err := store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
		OrgID:    testOrgID,
		SecretID: secret.ID,
		Material: oauthSecretMaterialForTest("access-3", "refresh-3", secrets.FixedOAuthAccessTokenLifetime(time.Hour)),
		Actor:    userPrincipal(user.ID),
	})
	require.NoError(t, err, "store a new oauth grant")
	_, found, err := store.Execution().GetMCPServerCatalog(ctx, identityFor(first.EndpointURL, reauthorized.ID))
	require.NoError(t, err, "load catalog for the new grant")
	require.False(t, found, "a credential the user replaced must start without a cached catalog")
}

func TestAgentMCPConnectionReadsToolsFromCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user, err := store.CreateVerifiedUser(
		ctx,
		CreateVerifiedUserInput{Email: "mcp-catalog-connection@example.com", DisplayName: "MCP Catalog Connection User"},
	)
	require.NoError(t, err, "create user")
	agent := createLaunchTestAgent(t, ctx, store, "idem-mcp-catalog-agent", `
instruction: Use MCP later.
model:
  provider_config: openai-prod
  name: gpt-test
mcp:
  docs:
    url: https://example.com/catalog-connection
    permission:
      mode: always_ask
      parameters: {}
`)
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-mcp-catalog-agent",
	})
	require.NoError(t, err, "launch agent")
	conn := launch.MCPConnections[0]
	identity := executionstore.MCPServerCatalogIdentity{
		OrgID:       testOrgID,
		EndpointURL: "https://example.com/catalog-connection",
	}
	owner := uuid.New()
	placeholder, acquired := acquireCatalogLease(t, ctx, store, identity, owner)
	require.True(t, acquired, "acquire lease: not acquired")
	catalog, err := store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID:              testOrgID,
		ID:                 placeholder.ID,
		OwnerToken:         owner,
		ProtocolVersion:    "2026-07-28",
		ServerCapabilities: json.RawMessage(`{"tools":{}}`),
		ServerInfo:         json.RawMessage(`{"name":"catalog"}`),
		Instructions:       "cached instructions",
		ToolsSnapshot:      json.RawMessage(`[{"name":"greet"}]`),
		ToolsFreshFor:      time.Minute,
	})
	require.NoError(t, err, "mark fetched")

	ready, err := store.Execution().MarkMCPConnectionReady(ctx, executionstore.MarkMCPConnectionReadyInput{
		ProjectID:          testProjectID,
		AgentID:            launch.Agent.ID,
		ID:                 conn.ID,
		GenerationObserved: conn.Generation,
		ProtocolVersion:    "2026-07-28",
		CatalogID:          catalog.ID,
	})
	require.NoError(t, err, "mark ready with catalog")
	if !ready.UsesCatalog() || *ready.CatalogID != catalog.ID || ready.CatalogRevision != 1 ||
		!jsoncanonical.Equal(ready.ToolsSnapshot, json.RawMessage(`[{"name":"greet"}]`)) ||
		ready.Instructions != "cached instructions" ||
		!jsoncanonical.Equal(ready.ServerInfo, json.RawMessage(`{"name":"catalog"}`)) {
		t.Fatalf("ready connection did not read through the catalog: %+v", ready)
	}
	listed, err := store.Execution().ListAgentMCPConnections(ctx, testProjectID, launch.Agent.ID)
	if err != nil || len(listed) != 1 ||
		!jsoncanonical.Equal(listed[0].ToolsSnapshot, json.RawMessage(`[{"name":"greet"}]`)) {
		t.Fatalf("list connections through catalog: err=%v listed=%+v", err, listed)
	}

	owner = uuid.New()
	_, acquired = acquireCatalogLease(t, ctx, store, identity, owner)
	require.True(t, acquired, "acquire refresh lease: not acquired")
	_, err = store.Execution().MarkMCPServerCatalogFetched(ctx, executionstore.MarkMCPServerCatalogFetchedInput{
		OrgID:           testOrgID,
		ID:              catalog.ID,
		OwnerToken:      owner,
		ProtocolVersion: "2026-07-28",
		ToolsSnapshot:   json.RawMessage(`[{"name":"greet"},{"name":"wave"}]`),
		ToolsFreshFor:   time.Minute,
	})
	require.NoError(t, err, "refresh catalog")
	refreshed, found, err := store.Execution().GetMCPConnection(ctx, testProjectID, launch.Agent.ID, "docs")
	if err != nil || !found || refreshed.CatalogRevision != 2 ||
		!jsoncanonical.Equal(refreshed.ToolsSnapshot, json.RawMessage(`[{"name":"greet"},{"name":"wave"}]`)) {
		t.Fatalf("connection did not observe refreshed catalog: found=%t err=%v record=%+v", found, err, refreshed)
	}

	_, err = store.Execution().SetMCPConnectionCatalog(ctx, executionstore.SetMCPConnectionCatalogInput{
		ProjectID:              testProjectID,
		AgentID:                launch.Agent.ID,
		ID:                     conn.ID,
		GenerationObserved:     conn.Generation + 1,
		CatalogProtocolVersion: "2026-07-28",
		CatalogID:              catalog.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale generation rebind error")

	expired, changed, err := store.Execution().MarkMCPConnectionExpired(ctx, testProjectID, launch.Agent.ID, conn.ID,
		conn.Generation)
	require.NoError(t, err, "expire connection")
	require.True(t, changed, "expire connection")
	if expired.UsesCatalog() || string(expired.ToolsSnapshot) != "[]" || expired.CatalogRevision != 0 {
		t.Fatalf("expired connection kept its catalog: %+v", expired)
	}
	if _, found, err := store.Execution().GetMCPServerCatalog(ctx, identity); err != nil || !found {
		t.Fatalf("expiring a connection must not delete the shared catalog: found=%t err=%v", found, err)
	}
}
