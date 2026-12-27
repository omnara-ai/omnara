//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestListOrgMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool)

	project := bootstrapPublicHTTPProject(t, handler, "members")

	member, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: "members-second@example.com", DisplayName: "Second"})
	require.NoError(t, err, "create member")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: project.OrgUUID, UserID: member.ID, Role: "member"})
	require.NoError(t, err, "add member")
	memberPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: member.ID, Name: "member"})
	require.NoError(t, err, "create member pat")

	split, err := store.Identity().CreateUser(ctx, identitystore.CreateUserInput{DisplayName: "Split"})
	require.NoError(t, err, "create split member")
	_, err = store.Identity().CreateUserEmail(ctx, identitystore.CreateUserEmailInput{
		UserID:    split.ID,
		Email:     "members-split-primary@example.com",
		IsPrimary: true,
	})
	require.NoError(t, err, "create split unverified primary email")
	_, err = store.Identity().CreateUserEmail(ctx, identitystore.CreateUserEmailInput{
		UserID:    split.ID,
		Email:     "members-split-secondary@example.com",
		Verified:  true,
		IsPrimary: false,
	})
	require.NoError(t, err, "create split verified secondary email")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: project.OrgUUID, UserID: split.ID, Role: "member"})
	require.NoError(t, err, "add split member")

	membersPath := "/api/v1/orgs/" + project.OrgID + "/members"

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, membersPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	data := testutil.RequireType[[]any](t, listed["data"])
	require.Len(t, data, 3, "expected 3 members")
	_, ok := listed["next_cursor"]
	require.True(t, ok, "response missing next_cursor: %+v", listed)
	if listed["next_cursor"] != nil {
		t.Fatalf("single full page should have null next_cursor, got %v", listed["next_cursor"])
	}
	byName := map[string]map[string]any{}
	for _, raw := range data {
		row := testutil.RequireType[map[string]any](t, raw)
		byName[testutil.RequireType[string](t, row["display_name"])] = row
	}
	owner, ok := byName["Owner"]
	require.True(t, ok, "missing owner in roster: %+v", data)
	if owner["user_id"] != project.AdminUserID || owner["email"] != "members-owner@example.com" ||
		owner["role"] != "owner" {
		t.Fatalf("unexpected owner row: %+v", owner)
	}
	second, ok := byName["Second"]
	require.True(t, ok, "missing member in roster: %+v", data)
	if second["email"] != "members-second@example.com" || second["role"] != "member" {
		t.Fatalf("unexpected member row: %+v", second)
	}
	splitRow, ok := byName["Split"]
	require.True(t, ok, "missing split member in roster: %+v", data)
	if splitRow["email"] != "" || splitRow["role"] != "member" {
		t.Fatalf("split member should report empty email, got: %+v", splitRow)
	}

	gotOrder := orderedMemberNames(t, data)
	assertMembersNewestFirst(t, data)
	require.LessOrEqual(t, posOf(gotOrder, "Split"), posOf(gotOrder, "Second"),
		"expected Split before Second (Split added later), got %v", gotOrder)

	nameSorted := requestJSONWithHeaders(t, handler, http.MethodGet, membersPath+"?sort=name", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	nameSortedRows := orderedMemberNames(t, testutil.RequireType[[]any](t, nameSorted["data"]))
	if len(nameSortedRows) != 3 || nameSortedRows[0] != "Owner" ||
		nameSortedRows[1] != "Second" || nameSortedRows[2] != "Split" {
		t.Fatalf("name-sorted members = %v, want Owner, Second, Split", nameSortedRows)
	}

	filtered := requestJSONWithHeaders(t, handler, http.MethodGet, membersPath+"?name=*eco*&sort=-name", "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	filteredRows := orderedMemberNames(t, testutil.RequireType[[]any](t, filtered["data"]))
	require.Len(t, filteredRows, 1, "filtered members")
	require.Equal(t, "Second", filteredRows[0], "filtered members")

	paged := pageThroughMembers(t, handler, membersPath, project.AdminToken)
	require.Len(t, paged, 3, "paged")
	for i := range gotOrder {
		require.Equal(t, gotOrder[i], paged[i], "paged order %v does not match single-page order %v", paged, gotOrder)
	}

	requestJSONWithHeaders(t, handler, http.MethodGet, membersPath+"?cursor=not-a-valid-cursor", "", "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, membersPath+"?limit=0", "", "", http.StatusBadRequest,
		authHeaders(project.AdminToken))

	requestJSONWithHeaders(t, handler, http.MethodGet, membersPath, "", "", http.StatusOK, authHeaders(memberPAT.Token))

	other := bootstrapPublicHTTPProject(t, handler, "members-other")
	requestJSONWithHeaders(t, handler, http.MethodGet, membersPath, "", "", http.StatusNotFound,
		authHeaders(other.AdminToken))
}

func TestOrgOwnerRoleManagement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool)

	project := bootstrapPublicHTTPProject(t, handler, "owner-roles")

	newUser := func(email, role string) (string, string) {
		t.Helper()
		user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{Email: email})
		require.NoError(t, err, "create %s", email)
		if role != "" {
			_, err := store.Identity().AddOrgMembership(ctx,
				identitystore.AddOrgMembershipInput{OrgID: project.OrgUUID, UserID: user.ID, Role: role})
			require.NoError(t, err, "add %s", email)
		}
		pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
			identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: email})
		require.NoError(t, err, "create pat for %s", email)
		userID, err := publicid.Encode(publicid.KindUser, user.ID)
		require.NoError(t, err, "encode %s", email)
		return userID, pat.Token
	}
	adminID, adminToken := newUser("owner-roles-admin@example.com", "admin")
	memberID, memberToken := newUser("owner-roles-member@example.com", "member")
	inviteeID, inviteeToken := newUser("owner-roles-invitee@example.com", "")

	membersPath := "/api/v1/orgs/" + project.OrgID + "/members/"
	request := func(method, path, body, token string, want int) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, method, path, body, "", want, authHeaders(token))
	}
	request(http.MethodPatch, membersPath+memberID, `{"role":"owner"}`, adminToken, http.StatusForbidden)
	request(http.MethodPatch, membersPath+memberID, `{"role":"owner"}`, project.AdminToken, http.StatusOK)
	request(http.MethodPatch, membersPath+memberID, `{"role":"admin"}`, adminToken, http.StatusForbidden)
	request(http.MethodDelete, membersPath+memberID, "", adminToken, http.StatusForbidden)
	request(http.MethodPatch, membersPath+project.AdminUserID, `{"role":"admin"}`, memberToken, http.StatusOK)
	request(http.MethodPatch, membersPath+memberID, `{"role":"admin"}`, memberToken, http.StatusConflict)
	request(http.MethodDelete, membersPath+memberID, "", memberToken, http.StatusConflict)

	invitationsPath := "/api/v1/orgs/" + project.OrgID + "/invitations"
	inviteBody := `{"email":"owner-roles-invitee@example.com","role":"owner"}`
	request(http.MethodPost, invitationsPath, inviteBody, adminToken, http.StatusForbidden)
	invite := request(http.MethodPost, invitationsPath, inviteBody, memberToken, http.StatusCreated)
	acceptPath := "/api/v1/invitations/" + testutil.RequireType[string](t, invite["id"]) + "/accept"
	request(http.MethodPost, acceptPath, "", inviteeToken, http.StatusOK)

	listed := request(http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/members", "", adminToken, http.StatusOK)
	roles := map[any]any{}
	for _, raw := range testutil.RequireType[[]any](t, listed["data"]) {
		row := testutil.RequireType[map[string]any](t, raw)
		roles[row["user_id"]] = row["role"]
	}
	want := map[any]any{
		project.AdminUserID: "admin", adminID: "admin", memberID: "owner", inviteeID: "owner",
	}
	for userID, role := range want {
		if roles[userID] != role {
			t.Fatalf("roles = %v, want %v", roles, want)
		}
	}
}

func orderedMemberNames(t *testing.T, data []any) []string {
	t.Helper()
	names := make([]string, 0, len(data))
	for _, raw := range data {
		names = append(names, testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, raw)["display_name"]))
	}
	return names
}

func assertMembersNewestFirst(t *testing.T, data []any) {
	t.Helper()
	var prev time.Time
	for i, raw := range data {
		ts, err := time.Parse(time.RFC3339Nano,
			testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, raw)["created_at"]))
		require.NoError(t, err, "parse created_at for member %d", i)
		if i > 0 && ts.After(prev) {
			t.Fatalf("member %d created_at %s is newer than predecessor %s; want newest-first", i, ts, prev)
		}
		prev = ts
	}
}

func posOf(names []string, target string) int {
	for i, name := range names {
		if name == target {
			return i
		}
	}
	return -1
}

func pageThroughMembers(t *testing.T, handler http.Handler, membersPath, token string) []string {
	t.Helper()
	got := make([]string, 0)
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		path := membersPath + "?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		page := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK, authHeaders(token))
		rows := testutil.RequireType[[]any](t, page["data"])
		require.LessOrEqual(t, len(rows), 1, "page returned")
		for _, raw := range rows {
			row := testutil.RequireType[map[string]any](t, raw)
			id := testutil.RequireType[string](t, row["user_id"])
			if seen[id] {
				t.Fatalf("cursor paging returned duplicate member %s", id)
			}
			seen[id] = true
			got = append(got, testutil.RequireType[string](t, row["display_name"]))
		}
		require.LessOrEqual(t, pages, 5, "pagination did not terminate; got=%v", got)
		next, ok := page["next_cursor"]
		require.True(t, ok, "response missing next_cursor: %+v", page)
		if next == nil {
			break
		}
		cursor = testutil.RequireType[string](t, next)
	}
	return got
}
