//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestPersonalAccessTokenListAndRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)

	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "pat@example.com", DisplayName: "Pat"})
	require.NoError(t, err, "create user")
	bootstrap, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "bootstrap"})
	require.NoError(t, err, "create bootstrap pat")
	token := bootstrap.Token
	_, err = store.Identity().CreateBrowserSession(ctx, identitystore.CreateBrowserSessionInput{
		UserID:    user.ID,
		Token:     "pat-browser-session",
		CSRFToken: "pat-browser-csrf",
		TTL:       time.Hour,
	})
	require.NoError(t, err, "create browser session")
	browserHeaders := browserAuthHeaders("pat-browser-session", "pat-browser-csrf")

	list := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "", http.StatusOK,
		authHeaders(token))
	if data := testutil.RequireType[[]any](t,
		list["data"]); len(data) != 1 || testutil.RequireType[map[string]any](t, data[0])["name"] != "bootstrap" {
		t.Fatalf("unexpected initial token list: %+v", list)
	}
	_, ok := list["next_cursor"]
	require.True(t, ok, "response missing next_cursor: %+v", list)
	if list["next_cursor"] != nil {
		t.Fatalf("single full page should have null next_cursor, got %v", list["next_cursor"])
	}

	first := testutil.RequireType[map[string]any](t, testutil.RequireType[[]any](t, list["data"])[0])
	_, leaked := first["token"]
	require.False(t, leaked, "list leaked token plaintext: %+v", first)
	_, leaked = first["token_hash"]
	require.False(t, leaked, "list leaked token hash: %+v", first)

	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/personal-access-tokens", `{"name":"pat cannot mint"}`,
		"", http.StatusForbidden, authHeaders(token))

	created := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/personal-access-tokens", `{"name":"ci"}`,
		"", http.StatusCreated, browserHeaders)
	ciTokenID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, created["token_record"])["id"])
	ciToken := testutil.RequireType[string](t, created["token"])

	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "", http.StatusOK,
		authHeaders(ciToken))

	list = requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "", http.StatusOK,
		authHeaders(token))
	data := testutil.RequireType[[]any](t, list["data"])
	require.Len(t, data, 2, "expected 2 tokens")
	if testutil.RequireType[map[string]any](t, data[0])["id"] != ciTokenID {
		t.Fatalf("expected newest token first, got %+v", data)
	}
	for _, raw := range data {
		if testutil.RequireType[map[string]any](t, raw)["revoked_at"] != nil {
			t.Fatalf("expected active tokens, got %+v", raw)
		}
	}

	const extraTokens = 4
	for i := range extraTokens {
		_, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
			identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "page-" + string(rune('a'+i))})
		require.NoError(t, err, "seed paging token %d", i)
	}
	wantTotal := 2 + extraTokens
	pagedIDs := make([]string, 0, wantTotal)
	pagedCreatedAt := make([]time.Time, 0, wantTotal)
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		path := "/api/v1/personal-access-tokens?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		page := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK, authHeaders(token))
		rows := testutil.RequireType[[]any](t, page["data"])
		require.LessOrEqual(t, len(rows), 2, "page returned")
		for _, raw := range rows {
			row := testutil.RequireType[map[string]any](t, raw)
			id := testutil.RequireType[string](t, row["id"])
			if seen[id] {
				t.Fatalf("cursor paging returned duplicate token %s", id)
			}
			seen[id] = true
			pagedIDs = append(pagedIDs, id)
			ts, err := time.Parse(time.RFC3339Nano, testutil.RequireType[string](t, row["created_at"]))
			require.NoError(t, err, "parse token created_at")
			pagedCreatedAt = append(pagedCreatedAt, ts)
		}
		require.LessOrEqual(t, pages, wantTotal+2, "pagination did not terminate; got=%v", pagedIDs)
		next, ok := page["next_cursor"]
		require.True(t, ok, "response missing next_cursor: %+v", page)
		if next == nil {
			break
		}
		cursor = testutil.RequireType[string](t, next)
	}
	require.Len(t, pagedIDs, wantTotal, "paged")
	for i := 1; i < len(pagedCreatedAt); i++ {
		if pagedCreatedAt[i].After(pagedCreatedAt[i-1]) {
			t.Fatalf("token %d created_at %s newer than predecessor %s; want newest-first", i, pagedCreatedAt[i],
				pagedCreatedAt[i-1])
		}
	}

	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens?cursor=not-a-valid-cursor", "",
		"", http.StatusBadRequest, authHeaders(token))
	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens?limit=101", "", "",
		http.StatusBadRequest, authHeaders(token))

	other, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "other-pat@example.com", DisplayName: "Other"})
	require.NoError(t, err, "create other user")
	otherPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: other.ID, Name: "other"})
	require.NoError(t, err, "create other pat")
	otherList := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "",
		http.StatusOK, authHeaders(otherPAT.Token))
	if d := testutil.RequireType[[]any](t,
		otherList["data"]); len(d) != 1 || testutil.RequireType[map[string]any](t, d[0])["name"] != "other" {
		t.Fatalf("token list leaked across users: %+v", otherList)
	}

	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/personal-access-tokens/"+ciTokenID+"/revoke", "", "",
		http.StatusNotFound, authHeaders(otherPAT.Token))

	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/personal-access-tokens/"+ciTokenID+"/revoke",
		`{"unexpected":true}`, "", http.StatusBadRequest, authHeaders(token))

	revoked := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/personal-access-tokens/"+ciTokenID+"/revoke", "", "", http.StatusOK, authHeaders(token))
	if revoked["id"] != ciTokenID || revoked["revoked_at"] == nil {
		t.Fatalf("expected revoked token with revoked_at, got %+v", revoked)
	}
	firstRevokedAt := revoked["revoked_at"]

	revokedAgain := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/personal-access-tokens/"+ciTokenID+"/revoke", "", "", http.StatusOK, authHeaders(token))
	if revokedAgain["revoked_at"] != firstRevokedAt {
		t.Fatalf("revoke not idempotent: %v vs %v", revokedAgain["revoked_at"], firstRevokedAt)
	}

	missing, err := publicid.Encode(publicid.KindPersonalAccessToken, httpTestID("missing-pat"))
	require.NoError(t, err, "encode missing id")
	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/personal-access-tokens/"+missing+"/revoke", "", "",
		http.StatusNotFound, authHeaders(token))

	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "",
		http.StatusUnauthorized, authHeaders(ciToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/personal-access-tokens", "", "", http.StatusOK,
		authHeaders(token))
}
