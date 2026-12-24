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
	session, csrf, err := sCreateBrowserSessionForTest(t.Context(), project.Store, user.ID)
	require.NoError(t, err)
	return user, browserAuthHeaders(session, csrf)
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

func TestCreateAssistantAgentConcurrently(t *testing.T) {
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
	_, err = pool.Exec(t.Context(), `DELETE FROM project_model_grants WHERE project_id=$1`, p.ProjectUUID)
	require.NoError(t, err)
	repeated := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, headers)
	require.Equal(t, ids[0], repeated["agent_id"])
	member := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, headers)
	require.Equal(t, map[string]any{"agent_id": ids[0], "project_id": p.ProjectID}, member["assistant"])
	require.Equal(t, expected, assistantCounts(t, pool))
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
	const dismiss = `{"welcome_pending":false}`
	user, member := assistantProjectViewer(t, pool, p)
	userID := testPublicID(t, publicid.KindUser, user.ID)
	empty := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member)
	require.Equal(t, userID, empty["user_id"])
	require.Equal(t, "member", empty["role"])
	require.Equal(t, true, empty["welcome_pending"])
	require.Nil(t, empty["assistant"])
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, member)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, authHeaders(p.AdminToken))
	requestJSONWithHeaders(t, handler, "GET", membership, "", "", 403, authHeaders(p.AdminToken))
	requestJSONWithHeaders(t, handler, "PATCH", membership, dismiss, "", 403, authHeaders(p.AdminToken))
	withoutCSRF := map[string]string{"Cookie": member["Cookie"], "Origin": member["Origin"]}
	requestJSONWithHeaders(t, handler, "PATCH", membership, dismiss, "", 403, withoutCSRF)
	requestJSONWithHeaders(t, handler, "PATCH", membership,
		`{"welcome_pending":false,"assistant_agent_id":null}`, "", 400, member)
	other := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"member-owned"}`, "", 201, member)
	org := testutil.RequireType[map[string]any](t, other["org"])
	otherMembership := fmt.Sprintf("/api/v1/orgs/%s/members/me", org["id"])
	secondOrg := requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 200, member)
	require.Equal(t, org["id"], secondOrg["org_id"])
	require.Equal(t, userID, secondOrg["user_id"])
	require.Equal(t, "owner", secondOrg["role"])
	require.Nil(t, secondOrg["assistant"])
	require.Equal(t, true, secondOrg["welcome_pending"])
	dismissed := requestJSONWithHeaders(t, handler, "PATCH", otherMembership, dismiss, "", 200, member)
	require.Equal(t, false, dismissed["welcome_pending"])
	require.Equal(t, dismissed, requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 200, member))
	require.Equal(t, empty, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	requestJSONWithHeaders(t, handler, "PATCH", otherMembership, `{"welcome_pending":true}`, "", 400, member)
	ownerMember := requestJSONWithHeaders(t, handler, "PATCH", membership, dismiss, "", 200, owner)
	require.Equal(t, map[string]any{"agent_id": id, "project_id": p.ProjectID}, ownerMember["assistant"])
	requestJSONWithHeaders(t, handler, "GET", otherMembership, "", "", 404, owner)
	grant := path + "/members/" + userID + "/projects/" + p.ProjectID
	requestJSONWithHeaders(t, handler, "PUT", grant, `{"role":"operator"}`, "", 200, owner)
	created := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, member)
	require.NotEqual(t, id, created["agent_id"])
	assigned := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member)
	require.Equal(t, map[string]any{"agent_id": created["agent_id"], "project_id": p.ProjectID}, assigned["assistant"])
	hidden := requestJSONWithHeaders(t, handler, "POST", path+"/projects", `{"name":"Hidden"}`, "", 201, owner)
	hiddenID := testutil.RequireType[string](t, hidden["id"])
	hiddenBody := strings.Replace(body, p.ProjectID, hiddenID, 1)
	requestJSONWithHeaders(t, handler, "POST", create, hiddenBody, "", 404, member)
	otherGrant := path + "/members/" + userID + "/projects/" + hiddenID
	requestJSONWithHeaders(t, handler, "PUT", otherGrant, `{"role":"operator"}`, "", 200, owner)
	reused := requestJSONWithHeaders(t, handler, "POST", create, hiddenBody, "", 200, member)
	require.Equal(t, assigned["assistant"], reused)
	requestJSONWithHeaders(t, handler, "PUT", grant, `{"role":"viewer"}`, "", 200, owner)
	require.Equal(t, assigned, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, member)
	requestJSONWithHeaders(t, handler, "DELETE", grant, "", "", 204, owner)
	require.Equal(t, empty, requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, member))
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 404, member)
	requestJSONWithHeaders(t, handler, "POST", fmt.Sprintf("%s/agents/%s/archive", p.ProjectPath, id), "", "", 200, owner)
	archived := requestJSONWithHeaders(t, handler, "GET", membership, "", "", 200, owner)
	require.Nil(t, archived["assistant"])
	replacement := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, owner)
	require.NotEqual(t, id, replacement["agent_id"])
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
