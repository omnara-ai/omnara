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
	user, _ := createOrgRouteUser(t, pool, project.Store, "panel-member")
	_, err := project.Store.Identity().AddOrgMembership(t.Context(), identitystore.AddOrgMembershipInput{
		OrgID: project.OrgUUID, UserID: user.ID, Role: "member",
	})
	require.NoError(t, err)
	_, err = project.Store.Identity().AddProjectMembership(t.Context(), identitystore.AddProjectMembershipInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID, UserID: user.ID, Role: "viewer",
	})
	require.NoError(t, err)
	member := project
	member.AdminSession, member.AdminCSRF = "panel-member-session", "panel-member-csrf"
	_, err = project.Store.Identity().CreateBrowserSession(t.Context(), identitystore.CreateBrowserSessionInput{
		UserID: user.ID, Token: member.AdminSession, CSRFToken: member.AdminCSRF, TTL: time.Hour,
	})
	require.NoError(t, err)
	return user, member.adminBrowserAuthHeaders()
}

func assistantBody(t *testing.T, pool *pgxpool.Pool, project publicHTTPProject) string {
	t.Helper()
	var model uuid.UUID
	const query = "SELECT configured_model_id FROM project_model_grants WHERE project_id=$1"
	require.NoError(t, pool.QueryRow(t.Context(), query, project.ProjectUUID).Scan(&model))
	return fmt.Sprintf(
		`{"project_id":%q,"model_id":%q}`,
		project.ProjectID,
		testPublicID(t, publicid.KindConfiguredModel, model),
	)
}

func TestAgentPanelCreateAndReplay(t *testing.T) {
	t.Parallel()
	pool, handler, p := assistantFixture(t)
	headers := p.adminBrowserAuthHeaders()
	path := "/api/v1/orgs/" + p.OrgID
	panel := path + "/me/agent-panel"
	create := path + "/assistant-agents"
	body := assistantBody(t, pool, p)
	require.Equal(
		t,
		map[string]any{"state": "empty"},
		requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, headers),
	)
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
	requestJSONWithHeaders(t, handler, "PATCH", panel, fmt.Sprintf(`{"agent_id":%q}`, ordinaryID), "", 404, headers)
	for _, listPath := range []string{p.ProjectPath + "/agents", path + "/agents"} {
		list := requestJSONWithHeaders(t, handler, "GET", listPath+"?omnara_assistants_only=true", "", "", 200, headers)
		require.Len(t, list["data"], 2)
	}
	_, err := pool.Exec(t.Context(), `DELETE FROM project_model_grants WHERE project_id=$1`, p.ProjectUUID)
	require.NoError(t, err)
	replay := requestJSONWithHeaders(t, handler, "POST", create, body, "repeat", 200, headers)
	require.Equal(t, ids[0], replay["agent_id"])
	selection := testutil.RequireType[map[string]any](
		t,
		testutil.RequireType[map[string]any](t, replay["panel"])["selection"],
	)
	require.Equal(t, second, selection["agent_id"])
	requestJSONWithHeaders(t, handler, "PATCH", panel, `{"agent_id":null}`, "", 200, headers)
	require.Equal(
		t,
		map[string]any{"state": "empty"},
		requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, headers),
	)
}

func TestAgentPanelMemberSelection(t *testing.T) {
	t.Parallel()
	pool, handler, p := assistantFixture(t)
	path := "/api/v1/orgs/" + p.OrgID
	panel := path + "/me/agent-panel"
	create := path + "/assistant-agents"
	body := assistantBody(t, pool, p)
	owner := p.adminBrowserAuthHeaders()
	id := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, owner)["agent_id"]
	link := fmt.Sprintf(`{"agent_id":%q}`, id)
	user, member := assistantProjectViewer(t, pool, p)
	require.Equal(
		t,
		map[string]any{"state": "empty"},
		requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, member),
	)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, member)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 403, authHeaders(p.AdminToken))
	requestJSONWithHeaders(t, handler, "PATCH", panel, link, "", 200, member)
	selected := requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, member)
	require.Equal(t, false, testutil.RequireType[map[string]any](t, selected["selection"])["can_operate"])
	other := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"member-owned"}`, "", 201, member)
	org := testutil.RequireType[map[string]any](t, other["org"])
	otherPanel := fmt.Sprintf("/api/v1/orgs/%s/me/agent-panel", org["id"])
	require.Equal(
		t,
		map[string]any{"state": "empty"},
		requestJSONWithHeaders(t, handler, "GET", otherPanel, "", "", 200, member),
	)
	requestJSONWithHeaders(t, handler, "PATCH", otherPanel, link, "", 404, member)
	_, err := pool.Exec(
		t.Context(),
		`UPDATE project_memberships SET role='operator' WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		p.ProjectUUID,
		user.ID,
	)
	require.NoError(t, err)
	created := requestJSONWithHeaders(t, handler, "POST", create, body, "", 200, member)
	require.NotEqual(t, id, created["agent_id"])
	selected = requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, owner)
	require.Equal(t, id, testutil.RequireType[map[string]any](t, selected["selection"])["agent_id"])
	_, err = pool.Exec(
		t.Context(),
		`DELETE FROM project_memberships WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		p.ProjectUUID,
		user.ID,
	)
	require.NoError(t, err)
	require.Equal(
		t,
		map[string]any{"state": "unavailable"},
		requestJSONWithHeaders(t, handler, "GET", panel, "", "", 200, member),
	)
	requestJSONWithHeaders(t, handler, "PATCH", panel, link, "", 404, member)
	requestJSONWithHeaders(t, handler, "POST", create, body, "", 404, member)
}

func TestAgentPanelCreationQuotaRollback(t *testing.T) {
	t.Parallel()
	pool, handler, p := assistantFixture(t)
	before := assistantCounts(t, pool)
	_, err := pool.Exec(
		t.Context(),
		`INSERT INTO org_resource_limit_overrides(org_id,max_active_agents_per_project) VALUES($1,0)`,
		p.OrgUUID,
	)
	require.NoError(t, err)
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+p.OrgID+"/assistant-agents",
		assistantBody(t, pool, p),
		"",
		409,
		p.adminBrowserAuthHeaders(),
	)
	require.Equal(t, before, assistantCounts(t, pool))
}
