//go:build integration

package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func assistantFixture(t *testing.T) (*pgxpool.Pool, http.Handler, publicHTTPProject) {
	t.Helper()
	pool := openIntegrationDB(t, t.Context())
	handler := newIntegrationServer(pool, WithPublicURL("http://example.com"))
	project := bootstrapPublicHTTPProject(t, handler, "assistant")
	return pool, handler, project
}

type assistantResources struct {
	OrgAPIKeys, Secrets, AgentConfigs, Agents, ContentInputs int
}

func assistantCounts(t *testing.T, pool *pgxpool.Pool) assistantResources {
	t.Helper()
	var counts assistantResources
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT
        (SELECT count(*) FROM org_api_keys),
        (SELECT count(*) FROM secrets),
        (SELECT count(*) FROM agent_configs),
        (SELECT count(*) FROM agents),
        (SELECT count(*) FROM agent_inputs WHERE input_kind = 'content')`,
	).Scan(&counts.OrgAPIKeys, &counts.Secrets, &counts.AgentConfigs, &counts.Agents, &counts.ContentInputs))
	return counts
}

func assistantProjectViewer(
	t *testing.T,
	pool *pgxpool.Pool,
	project publicHTTPProject,
) (identitystore.UserRecord, map[string]string) {
	t.Helper()
	user, _ := createOrgRouteUser(t, pool, project.Store, "assistant-viewer")
	_, err := project.Store.Identity().AddOrgMembership(t.Context(), identitystore.AddOrgMembershipInput{
		OrgID: project.OrgUUID, UserID: user.ID, Role: "member",
	})
	require.NoError(t, err)
	_, err = project.Store.Identity().AddProjectMembership(t.Context(), identitystore.AddProjectMembershipInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID, UserID: user.ID, Role: "viewer",
	})
	require.NoError(t, err)
	member := project
	member.AdminSession, member.AdminCSRF = "assistant-viewer-session", "assistant-viewer-csrf"
	_, err = project.Store.Identity().CreateBrowserSession(t.Context(), identitystore.CreateBrowserSessionInput{
		UserID: user.ID, Token: member.AdminSession, CSRFToken: member.AdminCSRF, TTL: time.Hour,
	})
	require.NoError(t, err)
	return user, member.adminBrowserAuthHeaders()
}

func assistantModelID(t *testing.T, pool *pgxpool.Pool, project publicHTTPProject) string {
	t.Helper()
	var model uuid.UUID
	const query = "SELECT configured_model_id FROM project_model_grants WHERE project_id=$1"
	require.NoError(t, pool.QueryRow(t.Context(), query, project.ProjectUUID).Scan(&model))
	return testPublicID(t, publicid.KindConfiguredModel, model)
}

func assistantBody(t *testing.T, pool *pgxpool.Pool, project publicHTTPProject) string {
	t.Helper()
	return fmt.Sprintf(`{"project_id":%q,"model_id":%q}`, project.ProjectID, assistantModelID(t, pool, project))
}

func TestCreateAssistantAgentAndReplay(t *testing.T) {
	t.Parallel()
	pool, handler, p := assistantFixture(t)
	headers := p.adminBrowserAuthHeaders()
	path := "/api/v1/orgs/" + p.OrgID
	membership := path + "/members/me"
	create := path + "/assistant-agents"
	body := assistantBody(t, pool, p)
	empty := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, headers)
	_, err := time.Parse(time.RFC3339Nano, testutil.RequireType[string](t, empty["created_at"]))
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"org_id": p.OrgID, "user_id": p.AdminUserID, "role": "owner", "created_at": empty["created_at"],
		"assistant": nil, "assistant_setup_pending": false, "welcome_pending": true,
	}, empty)
	before := assistantCounts(t, pool)
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	for i := range responses {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, create, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "repeat")
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			responses[i] = performRequest(handler, req)
		})
	}
	wg.Wait()
	var ids []string
	for _, res := range responses {
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var created struct {
			AgentID string `json:"agent_id"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &created))
		ids = append(ids, created.AgentID)
	}
	require.NotEmpty(t, ids[0])
	require.Equal(t, ids[0], ids[1])
	expected := before
	expected.Agents++
	expected.AgentConfigs++
	require.Equal(t, expected, assistantCounts(t, pool))
	second := requestJSONWithHeaders(t, handler, "POST", create, body, "second", 200, headers)["agent_id"]
	require.NotEqual(t, ids[0], second)
	ordinary := launchPublicHTTPAgent(t, handler, p, "ordinary", p.AdminToken, 201)
	ordinaryID := testutil.RequireType[map[string]any](t, ordinary["agent"])["id"]
	requestJSONWithHeaders(t, handler, "PATCH", membership,
		fmt.Sprintf(`{"assistant_agent_id":%q}`, ordinaryID), "", 404, headers)
	for _, listPath := range []string{
		p.ProjectPath + "/agents?omnara_assistants_only=true",
		path + "/agents?omnara_assistants_only=true&sort=-updated_at",
	} {
		list := requestJSONWithHeaders(t, handler, "GET", listPath, "", "", 200, headers)
		require.Len(t, list["data"], 2)
	}
	_, err = pool.Exec(t.Context(), `DELETE FROM project_model_grants WHERE project_id=$1`, p.ProjectUUID)
	require.NoError(t, err)
	replay := requestJSONWithHeaders(t, handler, "POST", create, body, "repeat", 200, headers)
	require.Equal(t, map[string]any{"agent_id": ids[0]}, replay)
	selected := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, headers)
	require.Equal(t, map[string]any{"agent_id": second, "project_id": p.ProjectID}, selected["assistant"])
	disconnected := requestJSONWithHeaders(t, handler, "PATCH", membership,
		`{"assistant_agent_id":null}`, "", 200, headers)
	require.Equal(t, empty, disconnected)
	require.Equal(t, empty, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, headers))
}

func TestCurrentOrgMembershipAssistant(t *testing.T) {
	t.Parallel()
	pool, handler, p := assistantFixture(t)
	path := "/api/v1/orgs/" + p.OrgID
	membership := path + "/members/me"
	create := path + "/assistant-agents"
	body := assistantBody(t, pool, p)
	owner := p.adminBrowserAuthHeaders()
	id := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, owner)["agent_id"]
	link := fmt.Sprintf(`{"assistant_agent_id":%q}`, id)
	user, member := assistantProjectViewer(t, pool, p)
	userID := testPublicID(t, publicid.KindUser, user.ID)
	empty := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member)
	require.Equal(t, userID, empty["user_id"])
	require.Equal(t, "member", empty["role"])
	require.Equal(t, false, empty["welcome_pending"])
	require.Nil(t, empty["assistant"])
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, member)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, authHeaders(p.AdminToken))
	requestJSONWithHeaders(t, handler, "GET", membership, "", "", 403, authHeaders(p.AdminToken))
	requestJSONWithHeaders(t, handler, "PATCH", membership, link, "", 403, authHeaders(p.AdminToken))
	withoutCSRF := map[string]string{"Cookie": member["Cookie"], "Origin": member["Origin"]}
	requestJSONWithHeaders(t, handler, "PATCH", membership, link, "", 403, withoutCSRF)
	requestJSONWithHeaders(t, handler, "PATCH", membership, `{"role":"admin","assistant_agent_id":null}`, "", 400, member)
	requestJSONWithHeaders(t, handler, "PATCH", path+"/members/"+userID,
		`{"role":"member","assistant_agent_id":null}`, "", 400, owner)
	requestJSONWithHeaders(t, handler, "PATCH", membership, `{}`, "", 400, member)
	selected := requestJSONWithHeaders(t, handler, "PATCH", membership, link, "", 200, member)
	require.Equal(t, map[string]any{"agent_id": id, "project_id": p.ProjectID}, selected["assistant"])
	require.Equal(t, selected, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	other := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"member-owned"}`, "", 201, member)
	org := testutil.RequireType[map[string]any](t, other["org"])
	otherMembership := fmt.Sprintf("/api/v1/orgs/%s/members/me", org["id"])
	secondOrg := requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 200, member)
	require.Equal(t, org["id"], secondOrg["org_id"])
	require.Equal(t, userID, secondOrg["user_id"])
	require.Equal(t, "owner", secondOrg["role"])
	require.Nil(t, secondOrg["assistant"])
	require.Equal(t, true, secondOrg["welcome_pending"])
	dismissed := requestJSONWithHeaders(t, handler, "PATCH", otherMembership, `{"welcome_pending":false}`, "", 200, member)
	require.Equal(t, false, dismissed["welcome_pending"])
	require.Equal(t, dismissed, requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 200, member))
	require.Equal(t, selected, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	requestJSONWithHeaders(t, handler, "PATCH", otherMembership, `{"welcome_pending":true}`, "", 400, member)
	ownerMember := requestJSONWithHeaders(t, handler, "PATCH", membership, `{"welcome_pending":false}`, "", 200, owner)
	require.Equal(t, map[string]any{"agent_id": id, "project_id": p.ProjectID}, ownerMember["assistant"])
	requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 404, owner)
	requestJSONWithHeaders(t, handler, "PATCH", otherMembership, link, "", 404, member)
	_, err := pool.Exec(
		t.Context(),
		`UPDATE project_memberships SET role='operator' WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		p.ProjectUUID,
		user.ID,
	)
	require.NoError(t, err)
	created := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, member)
	require.NotEqual(t, id, created["agent_id"])
	selected = requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member)
	require.Equal(t, map[string]any{"agent_id": created["agent_id"], "project_id": p.ProjectID}, selected["assistant"])
	_, err = pool.Exec(
		t.Context(),
		`DELETE FROM project_memberships WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		p.ProjectUUID,
		user.ID,
	)
	require.NoError(t, err)
	require.Equal(t, empty, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	requestJSONWithHeaders(t, handler, "PATCH", membership, link, "", 404, member)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 404, member)
	requestJSONWithHeaders(t, handler, "POST", fmt.Sprintf("%s/agents/%s/archive", p.ProjectPath, id), "", "", 200, owner)
	selected = requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, owner)
	require.Equal(t, map[string]any{"agent_id": id, "project_id": p.ProjectID}, selected["assistant"])
	requestJSONWithHeaders(t, handler, "PATCH", membership, link, "", 404, owner)
}

func TestAssistantCreationRejectsUnavailableResources(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, p := assistantFixture(t)
	foreign := bootstrapPublicHTTPProject(t, handler, "foreign-assistant")
	headers := p.adminBrowserAuthHeaders()
	path := "/api/v1/orgs/" + p.OrgID + "/assistant-agents"
	before := assistantCounts(t, pool)
	body := assistantBody(t, pool, p)
	foreignBody := fmt.Sprintf(`{"project_id":%q,"model_id":%q}`, p.ProjectID, assistantModelID(t, pool, foreign))
	requestJSONWithHeaders(t, handler, "POST", path, foreignBody, "", 409, headers)
	_, err := pool.Exec(ctx, `UPDATE project_model_grants SET supports_tools=false WHERE project_id=$1`, p.ProjectUUID)
	require.NoError(t, err)
	requestJSONWithHeaders(t, handler, "POST", path, body, "", 409, headers)
	grants := requestJSONWithHeaders(t, handler, "GET", p.ProjectPath+"/model-grants", "", "", 200, headers)
	grant := testutil.RequireType[map[string]any](t, testutil.RequireType[[]any](t, grants["data"])[0])
	require.Equal(t, false, grant["supports_tools"])
	_, err = pool.Exec(ctx, `UPDATE project_model_grants SET supports_tools=true WHERE project_id=$1`, p.ProjectUUID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO org_resource_limit_overrides(org_id,max_active_agents_per_project) VALUES($1,0)`, p.OrgUUID)
	require.NoError(t, err)
	requestJSONWithHeaders(t, handler, "POST", path, body, "", 409, headers)
	require.Equal(t, before, assistantCounts(t, pool))
}
