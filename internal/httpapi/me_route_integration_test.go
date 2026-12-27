//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestGetCurrentUserReturnsIdentityAndOrgs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool)

	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "me@example.com", DisplayName: "Me Myself"})
	require.NoError(t, err, "create user")
	pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "me"})
	require.NoError(t, err, "create pat")
	token := pat.Token
	wantUserID, err := publicid.Encode(publicid.KindUser, user.ID)
	require.NoError(t, err, "encode user id")

	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/me", "", "", http.StatusUnauthorized, nil)

	me := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/me", "", "", http.StatusOK, authHeaders(token))
	identity := testutil.RequireType[map[string]any](t, me["user"])
	if identity["id"] != wantUserID {
		t.Fatalf("user id = %v, want %v", identity["id"], wantUserID)
	}
	if identity["email"] != "me@example.com" {
		t.Fatalf("email = %v, want me@example.com", identity["email"])
	}
	if identity["display_name"] != "Me Myself" {
		t.Fatalf("display_name = %v, want Me Myself", identity["display_name"])
	}
	require.Len(t, testutil.RequireType[[]any](t, me["orgs"]), 0, "expected no orgs before joining")

	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"Beta Org"}`, "idem-beta",
		http.StatusCreated, authHeaders(token))
	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"Alpha Org"}`, "idem-alpha",
		http.StatusCreated, authHeaders(token))

	other, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "other@example.com", DisplayName: "Other"})
	require.NoError(t, err, "create other user")
	otherPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: other.ID, Name: "other"})
	require.NoError(t, err, "create other pat")
	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"Other Org"}`, "idem-other",
		http.StatusCreated, authHeaders(otherPAT.Token))

	me = requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/me", "", "", http.StatusOK, authHeaders(token))
	orgs := testutil.RequireType[[]any](t, me["orgs"])
	require.Len(t, orgs, 2, "expected exactly the caller's 2 orgs")
	first := testutil.RequireType[map[string]any](t, orgs[0])
	second := testutil.RequireType[map[string]any](t, orgs[1])
	if first["name"] != "Alpha Org" || second["name"] != "Beta Org" {
		t.Fatalf("orgs not sorted by name: %+v", orgs)
	}
	for _, raw := range orgs {
		org := testutil.RequireType[map[string]any](t, raw)
		if org["role"] != "owner" {
			t.Fatalf("expected owner role on created org, got %+v", org)
		}
		if org["id"] == "" || org["created_at"] == "" {
			t.Fatalf("org missing id/created_at: %+v", org)
		}
	}
}
