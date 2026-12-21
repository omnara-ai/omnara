//go:build integration

package storage

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

const (
	oauthTestClientID    = "https://client.example/oauth/client.json"
	oauthTestRedirectURI = "http://127.0.0.1:3000/callback"
	oauthTestResource    = "https://omnara.test/mcp"
	oauthTestVerifier    = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

type oauthGrantFixture struct {
	user    identitystore.UserRecord
	session identitystore.BrowserSessionRecord
}

func newOAuthGrantFixture(t *testing.T, ctx context.Context, store *Store, slug string) oauthGrantFixture {
	t.Helper()
	user := mustCreateIdentityUser(t, ctx, store, slug+"@example.com", "OAuth "+slug)
	session, err := store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "session-" + slug,
		CSRFToken: "csrf-" + slug,
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	return oauthGrantFixture{user: user, session: session}
}

func (f oauthGrantFixture) approvalInput() identitystore.CreateOAuthAuthorizationCodeInput {
	return identitystore.CreateOAuthAuthorizationCodeInput{
		UserID:           f.user.ID,
		BrowserSessionID: f.session.ID,
		ClientID:         oauthTestClientID,
		ClientName:       "Example MCP Client",
		RedirectURI:      oauthTestRedirectURI,
		CodeChallenge:    identitystore.PKCES256Challenge(oauthTestVerifier),
		Resource:         oauthTestResource,
	}
}

func (f oauthGrantFixture) approve(t *testing.T, ctx context.Context, store *Store) string {
	t.Helper()
	code, err := store.Identity().CreateOAuthAuthorizationCode(ctx, f.approvalInput())
	require.NoError(t, err, "create authorization code")
	return code
}

func oauthExchangeInput(code string) identitystore.ExchangeOAuthAuthorizationCodeInput {
	return identitystore.ExchangeOAuthAuthorizationCodeInput{
		Code:         code,
		ClientID:     oauthTestClientID,
		RedirectURI:  oauthTestRedirectURI,
		CodeVerifier: oauthTestVerifier,
		Resource:     oauthTestResource,
	}
}

func oauthRefreshInput(refreshToken string) identitystore.RefreshOAuthAccessTokenInput {
	return identitystore.RefreshOAuthAccessTokenInput{
		RefreshToken: refreshToken,
		ClientID:     oauthTestClientID,
		Resource:     oauthTestResource,
	}
}

func (f oauthGrantFixture) issueTokens(
	t *testing.T,
	ctx context.Context,
	store *Store,
) identitystore.OAuthTokenSetRecord {
	t.Helper()
	tokens, err := store.Identity().ExchangeOAuthAuthorizationCode(ctx, oauthExchangeInput(f.approve(t, ctx, store)))
	require.NoError(t, err, "exchange authorization code")
	return tokens
}

func lockUserForOAuthContention(t *testing.T, ctx context.Context, tx pgx.Tx, userID uuid.UUID) {
	t.Helper()
	_, err := dbsqlc.New(tx).LockUserForUpdate(ctx, dbsqlc.LockUserForUpdateParams{ID: userID})
	require.NoError(t, err, "lock user for contention")
}

func TestOAuthRefreshLocksUserBeforeTokenAndObservesRevokeAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-refresh-lock-order")
	tokens := fixture.issueTokens(t, ctx, store)

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	lockUserForOAuthContention(t, ctx, controlTx, fixture.user.ID)
	refreshDone := integrationdb.RunAsync(func() (identitystore.OAuthTokenSetRecord, error) {
		return store.Identity().RefreshOAuthAccessToken(context.Background(), oauthRefreshInput(tokens.RefreshToken))
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)

	if _, err := controlTx.Exec(ctx,
		`SELECT id FROM oauth_access_tokens WHERE refresh_token_hash = $1 FOR UPDATE NOWAIT`,
		identitystore.HashBearerToken(tokens.RefreshToken)); err != nil {
		t.Fatalf("token row locked before the blocked user lock: %v", err)
	}
	require.NoError(t, store.Identity().RevokeUserAuthTokensTx(ctx, controlTx, fixture.user.ID), "revoke user auth tokens")
	require.NoError(t, controlTx.Commit(ctx), "commit revoke-all")
	result := integrationdb.Await(t, refreshDone, "blocked oauth refresh")
	require.ErrorIs(t, result.Err, storeerr.ErrUnauthorized, "refresh after revoke-all error = %v, want ErrUnauthorized",
		result.Err)
	_, err := store.Identity().AuthenticateOAuthAccessToken(ctx, tokens.AccessToken)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "revoked access token authenticate error = %v, want ErrUnauthorized",
		err)
}

func TestOAuthRefreshReplayOfOlderRotatedTokenRevokesGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-replay")
	original := fixture.issueTokens(t, ctx, store)
	first, err := store.Identity().RefreshOAuthAccessToken(ctx, oauthRefreshInput(original.RefreshToken))
	require.NoError(t, err, "first refresh")
	second, err := store.Identity().RefreshOAuthAccessToken(ctx, oauthRefreshInput(first.RefreshToken))
	require.NoError(t, err, "second refresh")
	_, err = store.Identity().AuthenticateOAuthAccessToken(ctx, second.AccessToken)
	require.NoError(t, err, "authenticate latest access token before replay")

	_, err = store.Identity().RefreshOAuthAccessToken(ctx, oauthRefreshInput(original.RefreshToken))
	require.ErrorIs(t, err, storeerr.ErrUnauthorized,
		"replay of a twice-rotated refresh token: err = %v, want unauthorized", err)
	_, err = store.Identity().AuthenticateOAuthAccessToken(ctx, second.AccessToken)
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "latest access token after replay: err = %v, want unauthorized", err)
	_, err = store.Identity().RefreshOAuthAccessToken(ctx, oauthRefreshInput(second.RefreshToken))
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "latest refresh token after replay: err = %v, want unauthorized",
		err)

	_, err = store.Identity().CleanupInactiveAuthState(ctx)
	require.NoError(t, err, "cleanup inactive auth state")
	var retired int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM oauth_retired_refresh_tokens`).Scan(&retired),
		"count retired refresh tokens")
	require.Equal(t, 0, retired, "retired refresh tokens after cleanup")
}

func TestOAuthRefreshRejectsScopeBeyondGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-scope-grant")
	approval := fixture.approvalInput()
	approval.Scope = "openid"
	code, err := store.Identity().CreateOAuthAuthorizationCode(ctx, approval)
	require.NoError(t, err, "create authorization code")
	tokens, err := store.Identity().ExchangeOAuthAuthorizationCode(ctx, oauthExchangeInput(code))
	require.NoError(t, err, "exchange authorization code")
	escalation := oauthRefreshInput(tokens.RefreshToken)
	escalation.Scope = "openid email"
	_, err = store.Identity().RefreshOAuthAccessToken(ctx, escalation)
	require.ErrorIs(t, err, storeerr.ErrOAuthScopeExceedsGrant,
		"refresh beyond granted scope: err = %v, want scope exceeds grant", err)
	refreshed, err := store.Identity().RefreshOAuthAccessToken(ctx, oauthRefreshInput(tokens.RefreshToken))
	require.NoError(t, err, "refresh within granted scope")
	require.Equal(t, "openid", refreshed.Scope, "refreshed scope")
}

func TestOAuthExchangeLocksUserBeforeAuthorizationCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-exchange-lock-order")
	code := fixture.approve(t, ctx, store)

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	lockUserForOAuthContention(t, ctx, controlTx, fixture.user.ID)
	exchangeDone := integrationdb.RunAsync(func() (identitystore.OAuthTokenSetRecord, error) {
		return store.Identity().ExchangeOAuthAuthorizationCode(context.Background(), oauthExchangeInput(code))
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)

	_, err := controlTx.Exec(ctx, `SELECT id FROM oauth_authorization_codes WHERE code_hash = $1 FOR UPDATE NOWAIT`,
		identitystore.HashBearerToken(code))
	require.NoError(t, err, "authorization code locked before the blocked user lock")
	require.NoError(t, controlTx.Commit(ctx), "release user lock")
	tokens := integrationdb.AwaitSuccess(t, exchangeDone, "blocked oauth exchange")
	_, err = store.Identity().AuthenticateOAuthAccessToken(ctx, tokens.AccessToken)
	require.NoError(t, err, "authenticate exchanged access token")
}

func TestRevokeAllConsumesOutstandingOAuthAuthorizationCodes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-revoke-all-codes")
	code := fixture.approve(t, ctx, store)

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	lockUserForOAuthContention(t, ctx, controlTx, fixture.user.ID)
	exchangeDone := integrationdb.RunAsync(func() (identitystore.OAuthTokenSetRecord, error) {
		return store.Identity().ExchangeOAuthAuthorizationCode(context.Background(), oauthExchangeInput(code))
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)
	require.NoError(t, store.Identity().RevokeUserAuthTokensTx(ctx, controlTx, fixture.user.ID), "revoke user auth tokens")
	require.NoError(t, controlTx.Commit(ctx), "commit revoke-all")
	result := integrationdb.Await(t, exchangeDone, "blocked oauth exchange")
	require.ErrorIs(t, result.Err, storeerr.ErrUnauthorized, "exchange after revoke-all error = %v, want ErrUnauthorized",
		result.Err)
}

func TestOAuthApprovalWaitsForUserLockAndObservesRevokeAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := NewStore(pool)
	fixture := newOAuthGrantFixture(t, ctx, store, "oauth-approval-lock-order")

	controlTx := integrationdb.BeginTx(t, ctx, pool)
	lockUserForOAuthContention(t, ctx, controlTx, fixture.user.ID)
	approvalDone := integrationdb.RunAsync(func() (string, error) {
		return store.Identity().CreateOAuthAuthorizationCode(context.Background(), fixture.approvalInput())
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockUserForUpdate", 1)
	require.NoError(t, store.Identity().RevokeUserAuthTokensTx(ctx, controlTx, fixture.user.ID), "revoke user auth tokens")
	require.NoError(t, controlTx.Commit(ctx), "commit revoke-all")
	result := integrationdb.Await(t, approvalDone, "blocked oauth approval")
	require.ErrorIs(t, result.Err, storeerr.ErrUnauthorized, "approval after revoke-all error = %v, want ErrUnauthorized",
		result.Err)
	var outstanding int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM oauth_authorization_codes WHERE user_id = $1 AND consumed_at IS NULL`,
		fixture.user.ID).Scan(&outstanding), "count outstanding authorization codes")
	require.Equal(t, 0, outstanding, "outstanding authorization codes after revoke-all")
}
