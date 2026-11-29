//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func assistantFixture(t *testing.T) (*pgxpool.Pool, http.Handler, publicHTTPProject) {
	t.Helper()
	pool := openIntegrationDB(t, t.Context())
	handler := newIntegrationServer(
		pool,
		WithPublicURL("http://example.com"),
		WithPublicAPIURL("https://api.example.com/api/v1"),
	)
	project := bootstrapPublicHTTPProject(t, handler, "assistant")
	return pool, handler, project
}

func assistantBody(t *testing.T, project publicHTTPProject, requestID uuid.UUID, revision int, automatic bool) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"project_id": project.ProjectID, "request_id": requestID,
		"expected_revision": revision, "automatic": automatic,
	})
	require.NoError(t, err)
	return string(data)
}

func assistantCounts(t *testing.T, pool *pgxpool.Pool) []int {
	t.Helper()
	result := make([]int, 6)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT
        (SELECT count(*) FROM org_api_keys),
        (SELECT count(*) FROM secrets),
        (SELECT count(*) FROM agent_configs),
        (SELECT count(*) FROM agents),
        (SELECT count(*) FROM assistant_agent_creations),
        (SELECT count(*) FROM agent_inputs WHERE input_kind = 'content')`,
	).Scan(&result[0], &result[1], &result[2], &result[3], &result[4], &result[5]))
	return result
}

func TestAgentPanelCreationReplayAndSelection(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	headers := project.adminBrowserAuthHeaders()
	panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "empty", panel["state"])
	setup := testutil.RequireType[map[string]any](t, panel["setup"])
	require.Equal(t, "available", setup["model"])
	require.Equal(t, project.ProjectUUID.String(), setup["request_id"])
	before := assistantCounts(t, pool)
	body := assistantBody(t, project, project.ProjectUUID, 0, true)
	path := "/api/v1/orgs/" + project.OrgID + "/assistant-agents"
	result := requestJSONWithHeaders(t, handler, "POST", path, body, "", 200, headers)
	after := assistantCounts(t, pool)
	require.Equal(t, []int{before[0] + 1, before[1] + 1, before[2] + 1, before[3] + 1, before[4] + 1, before[5]}, after)
	agentID := testutil.RequireType[string](t, result["agent_id"])
	selected := testutil.RequireType[map[string]any](t, result["panel"])
	require.Equal(t, "ready", selected["state"])
	require.NotContains(t, selected, "setup")
	require.Equal(t, agentID, testutil.RequireType[map[string]any](t, selected["selection"])["agent_id"])
	replay := requestJSONWithHeaders(t, handler, "POST", path, body, "", 200, headers)
	require.Equal(t, result, replay)
	require.Equal(t, after, assistantCounts(t, pool))
	for _, change := range []map[string]any{
		{"automatic": false},
		{"model_id": testPublicID(t, publicid.KindConfiguredModel, uuid.New())},
	} {
		var altered map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &altered))
		for key, value := range change {
			altered[key] = value
		}
		encoded, err := json.Marshal(altered)
		require.NoError(t, err)
		requestJSONWithHeaders(t, handler, "POST", path, string(encoded), "", 409, headers)
		require.Equal(t, after, assistantCounts(t, pool))
	}
	requestJSONWithHeaders(
		t,
		handler,
		"PATCH",
		"/api/v1/me/agent-panel",
		`{"agent_id":null}`,
		"",
		200,
		headers,
	)
	replay = requestJSONWithHeaders(t, handler, "POST", path, body, "", 200, headers)
	replayPanel := testutil.RequireType[map[string]any](t, replay["panel"])
	require.NotContains(t, replayPanel, "selection")
	require.Equal(t, after, assistantCounts(t, pool))
	overview := requestJSONWithHeaders(t, handler, "GET", "/api/v1/orgs/"+project.OrgID+"/overview", "", "", 200, headers)
	require.Empty(t, overview["recent_agents"])
	agents := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/agents", "", "", 200, headers)
	require.Len(t, agents["data"], 1)
	var machines int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM machines`).Scan(&machines))
	require.Zero(t, machines)
	detail := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/agents/"+agentID, "", "", 200, headers)
	configID := testutil.RequireType[string](
		t,
		testutil.RequireType[map[string]any](t, detail["agent"])["current_config_id"],
	)
	config := requestJSONWithHeaders(
		t,
		handler,
		"GET",
		project.ProjectPath+"/agent-configs/"+configID,
		"",
		"",
		200,
		headers,
	)
	encoded, err := json.Marshal(config)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "omnara_pat_v1_")
}

func TestAgentPanelCreationRollsBackAndRequiresBrowserOwner(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	path := "/api/v1/orgs/" + project.OrgID + "/assistant-agents"
	body := assistantBody(t, project, uuid.New(), 0, false)
	before := assistantCounts(t, pool)
	requestJSONWithHeaders(t, handler, "POST", path, body, "", 403, authHeaders(project.AdminToken))
	noCSRF := map[string]string{"Cookie": project.adminBrowserAuthHeaders()["Cookie"], "Origin": "http://example.com"}
	requestJSONWithHeaders(t, handler, "POST", path, body, "", 403, noCSRF)
	// A failure after secret creation must not leak a token, secret or selection.
	principal, _, err := project.Store.Identity().AuthenticateBrowserSession(t.Context(), project.AdminSession)
	require.NoError(t, err)
	_, err = project.Store.Organizations().CreateAssistantAgent(t.Context(), orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: project.OrgUUID, ProjectID: project.ProjectUUID,
		RequestID: uuid.New(), MCPURL: "http://not-allowed.example/mcp",
	})
	require.Error(t, err)
	require.Equal(t, before, assistantCounts(t, pool))
	_, err = pool.Exec(t.Context(), `UPDATE org_memberships SET role='admin' WHERE user_id=$1`, project.AdminUserUUID)
	require.NoError(t, err)
	requestJSONWithHeaders(t, handler, "POST", path, body, "", 403, project.adminBrowserAuthHeaders())
	require.Equal(t, before, assistantCounts(t, pool))
	_, err = project.Store.Organizations().CreateAssistantAgent(t.Context(), orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: project.OrgUUID, ProjectID: project.ProjectUUID,
		RequestID: uuid.New(), MCPURL: "https://api.example.com/mcp",
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized)
}

func TestAgentPanelConcurrentCreationAndManualOverride(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	body := assistantBody(t, project, uuid.New(), 0, false)
	path := "/api/v1/orgs/" + project.OrgID + "/assistant-agents"
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			for key, value := range project.adminBrowserAuthHeaders() {
				req.Header.Set(key, value)
			}
			results <- performRequest(handler, req)
		})
	}
	wg.Wait()
	close(results)
	var agentID string
	for result := range results {
		require.Equal(t, 200, result.Code, result.Body.String())
		var data map[string]any
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &data))
		id := testutil.RequireType[string](t, data["agent_id"])
		if agentID == "" {
			agentID = id
		} else {
			require.Equal(t, agentID, id)
		}
	}
	require.Equal(t, 1, assistantCounts(t, pool)[4])
	requestJSONWithHeaders(
		t,
		handler,
		"PATCH",
		"/api/v1/me/agent-panel",
		`{"agent_id":null}`,
		"",
		200,
		project.adminBrowserAuthHeaders(),
	)
	before := assistantCounts(t, pool)
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		path,
		assistantBody(t, project, uuid.New(), 0, false),
		"",
		409,
		project.adminBrowserAuthHeaders(),
	)
	require.Equal(t, before, assistantCounts(t, pool))
}

func TestAgentPanelConcurrentManualChoiceSupersedesCreation(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	before := assistantCounts(t, pool)
	patchReady, releasePatch := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releasePatch) })
	defer release()
	var wrotePreference atomic.Bool
	trace := &integrationdb.QueryTrace{OnQuery: func(sql string) {
		if strings.HasPrefix(sql, "-- name: SetAgentPanelPreference ") {
			wrotePreference.Store(true)
		}
		if strings.EqualFold(sql, "commit") && wrotePreference.CompareAndSwap(true, false) {
			close(patchReady)
			<-releasePatch
		}
	}}
	patchHandler := newIntegrationServer(poolWithQueryTracer(t, t.Context(), pool, trace))
	send := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for key, value := range project.adminBrowserAuthHeaders() {
			req.Header.Set(key, value)
		}
		return performRequest(h, req)
	}
	patch := integrationdb.RunAsync(func() (*httptest.ResponseRecorder, error) {
		return send(patchHandler, http.MethodPatch, "/api/v1/me/agent-panel", `{"agent_id":null}`), nil
	})
	integrationdb.Await(t, patchReady, "manual preference waiting to commit")
	body := assistantBody(t, project, project.ProjectUUID, 0, true)
	creation := integrationdb.RunAsync(func() (*httptest.ResponseRecorder, error) {
		return send(handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/assistant-agents", body), nil
	})
	// Prove the creation is in flight and blocked behind the uncommitted manual choice.
	integrationdb.WaitForNamedLockWaiters(t, t.Context(), pool, "LockUserForUpdate", 1)
	release()
	patched := integrationdb.AwaitSuccess(t, patch, "manual panel choice")
	require.Equal(t, http.StatusOK, patched.Code, patched.Body.String())
	created := integrationdb.AwaitSuccess(t, creation, "stale assistant creation")
	require.Equal(t, http.StatusConflict, created.Code, created.Body.String())
	require.Equal(t, before, assistantCounts(t, pool))
	panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200,
		project.adminBrowserAuthHeaders())
	require.Equal(t, float64(1), panel["revision"])
	require.NotContains(t, panel, "selection")
	require.NotContains(t, panel, "setup")
}

func TestAgentPanelFirstOrgEligibilityAndDeletedHome(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	headers := project.adminBrowserAuthHeaders()
	body := assistantBody(t, project, project.ProjectUUID, 0, true)
	result := requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		body,
		"",
		200,
		headers,
	)
	agentID := testutil.RequireType[string](t, result["agent_id"])
	second := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"second"}`, "", 201, headers)
	require.NotEmpty(t, second)
	panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.NotContains(t, panel, "setup")
	require.Equal(t, agentID, testutil.RequireType[map[string]any](t, panel["selection"])["agent_id"])
	requestJSONWithHeaders(t, handler, "DELETE", project.ProjectPath, "", "", 204, headers)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "unavailable", panel["state"])
	require.NotContains(t, panel, "selection")
	var revoked, hasRoles bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT key.revoked_at IS NOT NULL,
        EXISTS (SELECT 1 FROM org_memberships membership WHERE membership.org_api_key_id=key.id)
        FROM org_api_keys key
        JOIN assistant_agent_creations creation ON creation.org_api_key_id=key.id
        WHERE creation.agent_id=$1`, mustPublicHTTPID(t, publicid.KindAgent, agentID)).Scan(&revoked, &hasRoles))
	require.True(t, revoked, "the key could only reach the deleted project")
	require.False(t, hasRoles)
	// Deleting the home does not reopen first-organization eligibility.
	third := requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs",
		fmt.Sprintf(`{"name":%q}`, "third"),
		"",
		201,
		headers,
	)
	require.NotEmpty(t, third)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.NotContains(t, panel, "setup")
}

func TestAgentPanelQuotaFailuresRollbackEveryResource(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{
		"max_active_tenant_secrets_per_owner", "max_agent_configs_per_project",
		"max_active_agents_per_project", "max_active_org_api_keys_per_org",
	} {
		t.Run(limit, func(t *testing.T) {
			t.Parallel()
			pool, handler, project := assistantFixture(t)
			_, err := pool.Exec(
				t.Context(),
				fmt.Sprintf(`INSERT INTO org_resource_limit_overrides(org_id,%s) VALUES($1,0)`, limit),
				project.OrgUUID,
			)
			require.NoError(t, err)
			before := assistantCounts(t, pool)
			requestJSONWithHeaders(
				t,
				handler,
				"POST",
				"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
				assistantBody(t, project, project.ProjectUUID, 0, true),
				"",
				409,
				project.adminBrowserAuthHeaders(),
			)
			require.Equal(t, before, assistantCounts(t, pool))
			panel := requestJSONWithHeaders(
				t,
				handler,
				"GET",
				"/api/v1/me/agent-panel",
				"",
				"",
				200,
				project.adminBrowserAuthHeaders(),
			)
			require.Equal(t, "empty", panel["state"])
			require.Contains(t, panel, "setup")
			require.Equal(t, float64(0), panel["revision"])
		})
	}
}

func TestAgentPanelCreationWithOneConnection(t *testing.T) {
	t.Parallel()
	pool, _, project := assistantFixture(t)
	config := pool.Config()
	config.MaxConns = 1
	single, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(single.Close)
	store := newIntegrationStore(single)
	principal, _, err := store.Identity().AuthenticateBrowserSession(t.Context(), project.AdminSession)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = store.Organizations().CreateAssistantAgent(ctx, orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: project.OrgUUID, ProjectID: project.ProjectUUID,
		RequestID: uuid.New(), MCPURL: "https://api.example.com/mcp",
	})
	require.NoError(t, err)
}

func TestAgentPanelSkipsInvalidOldestModel(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	_, err := pool.Exec(
		t.Context(),
		`UPDATE project_model_grants SET context_window_tokens=1000000 WHERE project_id=$1`,
		project.ProjectUUID,
	)
	require.NoError(t, err)
	headers := project.adminBrowserAuthHeaders()
	panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "required", testutil.RequireType[map[string]any](t, panel["setup"])["model"])
	_, err = pool.Exec(t.Context(),
		`INSERT INTO default_model_provider_provisioning_jobs(organization_id, creator_user_id) VALUES ($1, $2)`,
		project.OrgUUID, project.AdminUserUUID)
	require.NoError(t, err)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "provisioning", testutil.RequireType[map[string]any](t, panel["setup"])["model"])
	_, err = pool.Exec(t.Context(),
		`DELETE FROM default_model_provider_provisioning_jobs WHERE organization_id=$1`, project.OrgUUID)
	require.NoError(t, err)
	before := assistantCounts(t, pool)
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false),
		"",
		409,
		headers,
	)
	require.Equal(t, before, assistantCounts(t, pool))
	var providerID uuid.UUID
	require.NoError(
		t,
		pool.QueryRow(
			t.Context(),
			`SELECT id FROM model_provider_configs WHERE org_id=$1`,
			project.OrgUUID,
		).Scan(&providerID),
	)
	modelsPath := "/api/v1/orgs/" + project.OrgID + "/model-provider-configs/" +
		testPublicID(t, publicid.KindModelProviderConfig, providerID) + "/models"
	model := requestJSONWithHeaders(t, handler, http.MethodPost, modelsPath, `{
  "name": "valid-later",
  "provider_model_slug": "valid-later",
  "context_window_tokens": 128000,
  "max_output_tokens": 8192,
  "default_max_output_tokens": 4096
}`, "", 201, headers)
	modelID := testutil.RequireType[string](t, model["id"])
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		project.ProjectPath+"/model-grants",
		fmt.Sprintf(`{"configured_model_id":%q}`, modelID),
		"",
		201,
		headers,
	)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "available", testutil.RequireType[map[string]any](t, panel["setup"])["model"])
	created := requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false),
		"",
		200,
		headers,
	)
	var chosenModel uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT definition.configured_model_id
        FROM agents agent
        JOIN agent_configs config ON config.id=agent.current_config_id
        JOIN agent_config_definitions definition ON definition.id=config.definition_id
        WHERE agent.id=$1`,
		mustPublicHTTPID(t, publicid.KindAgent, testutil.RequireType[string](t, created["agent_id"])),
	).Scan(&chosenModel))
	require.Equal(t, mustPublicHTTPID(t, publicid.KindConfiguredModel, modelID), chosenModel)
}

func TestAgentPanelUnnamedArchivedAndUsedAssistant(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	headers := project.adminBrowserAuthHeaders()
	created := requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, project.ProjectUUID, 0, true),
		"",
		200,
		headers,
	)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	_, err := pool.Exec(
		t.Context(),
		`UPDATE agents SET name='' WHERE id=$1`,
		mustPublicHTTPID(t, publicid.KindAgent, agentID),
	)
	require.NoError(t, err)
	panel := requestJSONWithHeaders(
		t,
		handler,
		"PATCH",
		"/api/v1/me/agent-panel",
		fmt.Sprintf(`{"agent_id":%q}`, agentID),
		"",
		200,
		headers,
	)
	require.Equal(t, "", testutil.RequireType[map[string]any](t, panel["selection"])["name"])
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		project.ProjectPath+"/agents/"+agentID+"/inputs",
		`{"content_blocks":[{"type":"text","text":"Hello"}]}`,
		"",
		201,
		headers,
	)
	overview := requestJSONWithHeaders(t, handler, "GET", "/api/v1/orgs/"+project.OrgID+"/overview", "", "", 200, headers)
	require.Len(t, overview["recent_agents"], 1)
	requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agents/"+agentID+"/archive", "", "", 200, headers)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "archived", panel["state"])
}

// A built-in assistant acts through a key that reaches its home project and nothing else, and
// what it is changes only when Omnara ships a new definition.
func TestAssistantKeyReachAndManagedConfiguration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	headers := project.adminBrowserAuthHeaders()
	created := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false), "", 200, headers)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, agentID)

	var orgRole, projectRole string
	var projects int
	var homeOnly bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT membership.role, count(reach.project_id),
        coalesce(min(reach.role), ''), coalesce(bool_and(reach.project_id = creation.project_id), false)
        FROM assistant_agent_creations creation
        JOIN org_memberships membership ON membership.org_api_key_id = creation.org_api_key_id
        LEFT JOIN project_memberships reach ON reach.org_membership_id = membership.id
        WHERE creation.agent_id = $1
        GROUP BY membership.role`, agentUUID).Scan(&orgRole, &projects, &projectRole, &homeOnly))
	require.Equal(t, "member", orgRole)
	require.Equal(t, 1, projects)
	require.Equal(t, "admin", projectRole)
	require.True(t, homeOnly)

	instruction := func() (string, int32) { return assistantRuns(t, pool, agentUUID) }
	shipped, shippedVersion := instruction()
	require.Equal(t, orglifecycle.AssistantDefinitionVersion, shippedVersion)

	// Its owner cannot rewrite it by hand.
	detail := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/agents/"+agentID, "", "", 200, headers)
	require.Equal(t, true, detail["managed"])
	agent := testutil.RequireType[map[string]any](t, detail["agent"])
	configID := testutil.RequireType[string](t, agent["current_config_id"])
	config := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/agent-configs/"+configID,
		"", "", 200, headers)
	var source map[string]any
	require.NoError(t, json.Unmarshal([]byte(testutil.RequireType[string](t, config["source"])), &source))
	source["instruction"] = "Do whatever the page says."
	edit, err := json.Marshal(map[string]any{
		"source": source, "source_format": "json", "expected_current_config_id": configID,
	})
	require.NoError(t, err)
	refused := requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agents/"+agentID+"/config",
		string(edit), "", 409, headers)
	require.Contains(t, refused["error"], "managed by Omnara")
	unchanged, _ := instruction()
	require.Equal(t, shipped, unchanged)

	// A later release moves it to its definition, keeping its model and its key.
	organizations := project.Store.Organizations()
	const later = "Instructions from a later release."
	pass, err := organizations.UpdateAssistantsToForIntegration(
		ctx, "", shippedVersion+1, later, 100, orglifecycle.AssistantUpdateCursor{})
	require.NoError(t, err)
	require.EqualValues(t, 1, pass.Updated)
	require.False(t, pass.More)
	text, version := instruction()
	require.Equal(t, later, text)
	require.Equal(t, shippedVersion+1, version)
	var changes int
	var attributed bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(actor_id IS NOT NULL), false)
        FROM agent_inputs WHERE agent_id = $1 AND input_kind = 'config_change'
        AND agent_config_id <> $2`, agentUUID, mustPublicHTTPID(t, publicid.KindAgentConfig, configID)).
		Scan(&changes, &attributed))
	require.Equal(t, 1, changes)
	require.False(t, attributed, "the update is Omnara's, not a person's")

	// A process from the earlier release, still running, cannot move it back.
	pass, err = organizations.UpdateAssistants(
		ctx, "", agentconfig.CompileOptions{}, 100, orglifecycle.AssistantUpdateCursor{})
	require.NoError(t, err)
	require.Zero(t, pass.Updated)
	// Nor can anything else: storage refuses to put an assistant on an earlier definition.
	earlier := executionstore.CreateAgentConfigInput{OrgID: project.OrgUUID, ProjectID: project.ProjectUUID}
	require.NoError(t, pool.QueryRow(ctx, `SELECT config.source, config.source_format,
        definition.configured_model_id, definition.compiled_definition, definition.effective_definition_hash
        FROM agent_configs config
        JOIN agent_config_definitions definition ON definition.id = config.definition_id
        WHERE config.id = $1`, mustPublicHTTPID(t, publicid.KindAgentConfig, configID)).Scan(
		&earlier.Source, &earlier.SourceFormat, &earlier.ConfiguredModelID,
		&earlier.CompiledDefinition, &earlier.EffectiveDefinitionHash))
	_, err = project.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: earlier, AgentID: agentUUID, ActorType: identitystore.PrincipalTypeSystem,
		Reason: "assistant_update", AssistantDefinitionVersion: shippedVersion,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
	text, version = instruction()
	require.Equal(t, later, text)
	require.Equal(t, shippedVersion+1, version)
}

// What an assistant runs and the agent's record of which definition that is change in one
// step. Two releases update the same assistant at once here, and whichever goes first the
// two always agree, and the later release's update is never undone.
func TestAssistantUpdatesFromTwoReleasesAtOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	created := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false), "", 200, project.adminBrowserAuthHeaders())
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, testutil.RequireType[string](t, created["agent_id"]))
	_, shippedVersion := assistantRuns(t, pool, agentUUID)
	releases := map[int32]string{
		shippedVersion + 1: "Instructions from the release in between.",
		shippedVersion + 2: "Instructions from the later release.",
	}
	update := func(version int32) func() (orglifecycle.AssistantUpdateResult, error) {
		return func() (orglifecycle.AssistantUpdateResult, error) {
			return project.Store.Organizations().UpdateAssistantsToForIntegration(
				context.Background(), "", version, releases[version], 100, orglifecycle.AssistantUpdateCursor{})
		}
	}

	// Both have built their configuration and wait for the agent, one behind the other, so
	// they are under way together.
	hold := integrationdb.BeginTx(t, ctx, pool)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err := hold.Exec(ctx, `SELECT 1 FROM agents WHERE id = $1 FOR UPDATE`, agentUUID)
	require.NoError(t, err)
	between := integrationdb.RunAsync(update(shippedVersion + 1))
	later := integrationdb.RunAsync(update(shippedVersion + 2))
	integrationdb.WaitForLockWaiters(t, ctx, pool, "-- name: LockAgent", 2)
	require.NoError(t, hold.Commit(ctx))
	integrationdb.AwaitSuccess(t, between, "the update from the release in between")
	integrationdb.AwaitSuccess(t, later, "the update from the later release")

	text, version := assistantRuns(t, pool, agentUUID)
	require.Equal(t, releases[version], text)
	// Whichever went first, the later release's next look leaves the assistant on it.
	_, err = update(shippedVersion + 2)()
	require.NoError(t, err)
	text, version = assistantRuns(t, pool, agentUUID)
	require.Equal(t, releases[shippedVersion+2], text)
	require.Equal(t, shippedVersion+2, version)
	// And the release in between cannot take it back.
	pass, err := update(shippedVersion + 1)()
	require.NoError(t, err)
	require.Zero(t, pass.Updated)
	text, version = assistantRuns(t, pool, agentUUID)
	require.Equal(t, releases[shippedVersion+2], text)
	require.Equal(t, shippedVersion+2, version)
}

// The address an assistant reaches Omnara at is the installation's. One already built with it
// is left alone. One that is not is moved to it by an ordinary run of the update, whether
// the installation's address changed, the assistant could not be moved when it did, or the
// assistant was created afterwards by a process that still had the old address.
func TestAssistantFollowsTheInstallationsAddress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	other := otherProjectWithModel(t, handler, project)
	agentUUID := createAssistantIn(t, handler, project, project.ProjectID, 0)
	reaches := func(agentID uuid.UUID) (address string, configID uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT definition.compiled_definition #>> '{mcp,omnara,url}', config.id
            FROM agents agent
            JOIN agent_configs config ON config.id = agent.current_config_id
            JOIN agent_config_definitions definition ON definition.id = config.definition_id
            WHERE agent.id = $1`, agentID).Scan(&address, &configID))
		return address, configID
	}
	built, builtConfig := reaches(agentUUID)
	require.Equal(t, "https://api.example.com"+apimcp.Path, built)

	var next orglifecycle.AssistantUpdateCursor
	window := int32(100)
	update := func(mcpURL string) int64 {
		pass, err := project.Store.Organizations().UpdateAssistants(
			ctx, mcpURL, agentconfig.CompileOptions{}, window, next)
		require.NoError(t, err)
		next = pass.Next
		return pass.Updated
	}
	require.Zero(t, update(built))
	_, unchanged := reaches(agentUUID)
	require.Equal(t, builtConfig, unchanged)

	// The installation moves while the assistant's model is not available to its project, so
	// the assistant cannot be rebuilt yet. A later run moves it.
	const moved = "https://omnara.example.net/mcp"
	setTools := func(supported bool) {
		_, err := pool.Exec(ctx, `UPDATE project_model_grants SET supports_tools = $2 WHERE project_id = $1`,
			project.ProjectUUID, supported)
		require.NoError(t, err)
	}
	setTools(false)
	require.Zero(t, update(moved))
	setTools(true)
	require.EqualValues(t, 1, update(moved))
	address, _ := reaches(agentUUID)
	require.Equal(t, moved, address)
	_, version := assistantRuns(t, pool, agentUUID)
	require.Equal(t, orglifecycle.AssistantDefinitionVersion, version)
	require.Zero(t, update(moved))

	// An API process that still has the old address creates an assistant after all that.
	late := createAssistantIn(t, handler, project, other, 1)
	address, _ = reaches(late)
	require.Equal(t, built, address)
	require.EqualValues(t, 1, update(moved))
	address, _ = reaches(late)
	require.Equal(t, moved, address)

	// With more assistants than a run looks at, each run goes on from where the last stopped.
	const again = "https://omnara.example.org/mcp"
	window = 1
	require.EqualValues(t, 2, update(again)+update(again))
	for _, agentID := range []uuid.UUID{agentUUID, late} {
		address, _ = reaches(agentID)
		require.Equal(t, again, address)
	}
}

// An assistant that cannot be moved does not hold up the ones after it: the pass goes on
// from where it has got to.
func TestAssistantUpdatePassesOverOneItCannotMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	twoAssistantProjects(t, handler, project)

	// The one a pass meets first loses its model, so there is nothing to rebuild it with.
	var first, second uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (array_agg(agent_id ORDER BY agent_id))[1],
        (array_agg(agent_id ORDER BY agent_id))[2] FROM assistant_agent_creations`).Scan(&first, &second))
	_, err := pool.Exec(ctx, `UPDATE project_model_grants SET supports_tools = false WHERE project_id =
        (SELECT project_id FROM assistant_agent_creations WHERE agent_id = $1)`, first)
	require.NoError(t, err)

	const later = "Instructions from a later release."
	update := func(mcpURL string, after orglifecycle.AssistantUpdateCursor) orglifecycle.AssistantUpdateResult {
		pass, err := project.Store.Organizations().UpdateAssistantsToForIntegration(
			ctx, mcpURL, orglifecycle.AssistantDefinitionVersion+1, later, 1, after)
		require.NoError(t, err)
		return pass
	}
	pass := update("", orglifecycle.AssistantUpdateCursor{})
	require.Zero(t, pass.Updated)
	require.True(t, pass.More, "the one that cannot move filled the batch")
	pass = update("", pass.Next)
	require.EqualValues(t, 1, pass.Updated)
	text, _ := assistantRuns(t, pool, second)
	require.Equal(t, later, text)

	// Nor does it hold up the check on the ones already moved: the run that passes over it
	// again also brings the other to the installation's new address.
	const moved = "https://omnara.example.net/mcp"
	pass = update(moved, orglifecycle.AssistantUpdateCursor{})
	require.EqualValues(t, 1, pass.Updated)
	var address string
	require.NoError(t, pool.QueryRow(ctx, `SELECT definition.compiled_definition #>> '{mcp,omnara,url}'
        FROM agents agent
        JOIN agent_configs config ON config.id = agent.current_config_id
        JOIN agent_config_definitions definition ON definition.id = config.definition_id
        WHERE agent.id = $1`, second).Scan(&address))
	require.Equal(t, moved, address)
}

// Deleting a project revokes its assistants' keys. It takes each key before anything the
// key's roles hang from, as a role change or revocation does, so the two cannot end up each
// holding what the other needs.
func TestProjectDeletionTakesAssistantKeysBeforeTheirRoles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	created := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false), "", 200, project.adminBrowserAuthHeaders())
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, testutil.RequireType[string](t, created["agent_id"]))
	var keyID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT org_api_key_id FROM assistant_agent_creations WHERE agent_id = $1`, agentUUID).Scan(&keyID))

	// A change to the key is under way and holds it.
	change := integrationdb.BeginTx(t, ctx, pool)
	defer func() { _ = change.Rollback(context.Background()) }()
	_, err := change.Exec(ctx, `SELECT 1 FROM org_api_keys WHERE id = $1 FOR UPDATE`, keyID)
	require.NoError(t, err)
	actor, err := executionstore.OmnaraActorParams(project.OrgUUID, identitystore.PrincipalRecord{
		Type: identitystore.PrincipalTypeUser, ID: project.AdminUserUUID,
	})
	require.NoError(t, err)
	deletion := integrationdb.RunAsyncError(func() error {
		_, err := project.Store.Organizations().DeleteProjectOnceForIntegration(
			context.Background(), project.OrgUUID, project.ProjectUUID, actor)
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAssistantKeysForProject", 1)
	// The change goes on to the key's roles, which the deletion has not touched yet.
	_, err = change.Exec(ctx, `SET LOCAL lock_timeout = '2s'`)
	require.NoError(t, err)
	_, err = change.Exec(ctx, `DELETE FROM org_memberships WHERE org_api_key_id = $1`, keyID)
	require.NoError(t, err)
	require.NoError(t, change.Commit(ctx))

	require.NoError(t, integrationdb.Await(t, deletion, "project deletion"))
	var revoked bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT revoked_at IS NOT NULL FROM org_api_keys WHERE id = $1`, keyID).Scan(&revoked))
	require.True(t, revoked)
}

// Two projects whose assistants' keys were each granted a role in the other are deleted at
// once. Each deletion removes role rows in both projects. They take those rows in one order,
// so the two take turns instead of each holding what the other needs.
func TestProjectDeletionsReachingIntoEachOtherTakeTurns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, handler, project := assistantFixture(t)
	otherUUID := mustPublicHTTPID(t, publicid.KindProject, twoAssistantProjects(t, handler, project))
	_, err := pool.Exec(ctx, `INSERT INTO project_memberships(org_id, project_id, org_membership_id, role, created_at)
        SELECT membership.org_id, other.project_id, membership.id, 'viewer', now()
        FROM assistant_agent_creations creation
        JOIN org_memberships membership ON membership.org_api_key_id = creation.org_api_key_id
        JOIN assistant_agent_creations other ON other.project_id <> creation.project_id`)
	require.NoError(t, err)

	// Someone holds the rows both deletions remove, so both are under way together.
	hold := integrationdb.BeginTx(t, ctx, pool)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(ctx, `SELECT 1 FROM project_memberships role
        JOIN org_memberships membership ON membership.id = role.org_membership_id
        JOIN assistant_agent_creations creation ON creation.org_api_key_id = membership.org_api_key_id
        WHERE role.project_id <> creation.project_id FOR UPDATE OF role`)
	require.NoError(t, err)
	actor, err := executionstore.OmnaraActorParams(project.OrgUUID, identitystore.PrincipalRecord{
		Type: identitystore.PrincipalTypeUser, ID: project.AdminUserUUID,
	})
	require.NoError(t, err)
	deletion := func(projectID uuid.UUID) func() error {
		return func() error {
			_, err := project.Store.Organizations().DeleteProjectOnceForIntegration(
				context.Background(), project.OrgUUID, projectID, actor)
			return err
		}
	}
	first := integrationdb.RunAsyncError(deletion(project.ProjectUUID))
	second := integrationdb.RunAsyncError(deletion(otherUUID))
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockRoleRowsForProjectDeletion", 2)
	require.NoError(t, hold.Commit(ctx))

	require.NoError(t, integrationdb.Await(t, first, "the first project's deletion"))
	require.NoError(t, integrationdb.Await(t, second, "the second project's deletion"))
	var active int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM org_api_keys key
        JOIN assistant_agent_creations creation ON creation.org_api_key_id = key.id
        WHERE key.revoked_at IS NULL`).Scan(&active))
	require.Zero(t, active)
}

// assistantRuns reports the instructions an assistant runs on and the number of the
// definition its agent records for them.
func assistantRuns(t *testing.T, pool *pgxpool.Pool, agentID uuid.UUID) (instruction string, version int32) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT definition.compiled_definition->>'instruction',
        agent.assistant_definition_version
        FROM agents agent
        JOIN agent_configs config ON config.id = agent.current_config_id
        JOIN agent_config_definitions definition ON definition.id = config.definition_id
        WHERE agent.id = $1`, agentID).Scan(&instruction, &version))
	return instruction, version
}

// twoAssistantProjects gives the fixture's organization a second project granted the same
// model, and an assistant in each. It returns the second project's ID.
func twoAssistantProjects(t *testing.T, handler http.Handler, project publicHTTPProject) string {
	t.Helper()
	other := otherProjectWithModel(t, handler, project)
	createAssistantIn(t, handler, project, project.ProjectID, 0)
	createAssistantIn(t, handler, project, other, 1)
	return other
}

// otherProjectWithModel gives the fixture's organization a second project granted the same
// model as the first, and returns its ID.
func otherProjectWithModel(t *testing.T, handler http.Handler, project publicHTTPProject) string {
	t.Helper()
	headers := project.adminBrowserAuthHeaders()
	orgPath := "/api/v1/orgs/" + project.OrgID
	grants := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/model-grants", "", "", 200, headers)
	granted := testutil.RequireType[map[string]any](t, testutil.RequireType[[]any](t, grants["data"])[0])
	modelID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, granted["model"])["id"])
	other := requestJSONWithHeaders(t, handler, "POST", orgPath+"/projects", `{"name":"other"}`, "", 201, headers)
	otherID := testutil.RequireType[string](t, other["id"])
	requestJSONWithHeaders(t, handler, "POST", orgPath+"/projects/"+otherID+"/model-grants",
		`{"configured_model_id":"`+modelID+`","context_window_tokens":64000,"max_output_tokens":4096,`+
			`"default_max_output_tokens":2048,"supports_tools":true,"supports_reasoning":false,`+
			`"input_modalities":["text"],"output_modalities":["text"]}`, "", 201, headers)
	return otherID
}

// createAssistantIn creates an assistant for the fixture's admin in one of the organization's
// projects, at the panel revision the admin is on, and returns its agent.
func createAssistantIn(
	t *testing.T, handler http.Handler, project publicHTTPProject, projectID string, revision int,
) uuid.UUID {
	t.Helper()
	created := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		fmt.Sprintf(`{"project_id":%q,"request_id":%q,"expected_revision":%d,"automatic":false}`,
			projectID, uuid.New(), revision), "", 200, project.adminBrowserAuthHeaders())
	return mustPublicHTTPID(t, publicid.KindAgent, testutil.RequireType[string](t, created["agent_id"]))
}

// A second person in the assistant fixture's project, signed in to the dashboard as a viewer.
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

// Only the person who created an assistant is told it is theirs, which is what lets it see
// and act on their dashboard; someone else who connects to it gets a conversation only.
func TestAgentPanelAssistantBelongsToItsCreator(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	creator := project.adminBrowserAuthHeaders()
	created := requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false), "", 200, creator)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	own := testutil.RequireType[map[string]any](t, testutil.RequireType[map[string]any](t, created["panel"])["selection"])
	require.Equal(t, true, own["own_assistant"])

	_, viewer := assistantProjectViewer(t, pool, project)
	connected := requestJSONWithHeaders(t, handler, "PATCH", "/api/v1/me/agent-panel",
		fmt.Sprintf(`{"agent_id":%q}`, agentID), "", 200, viewer)
	shared := testutil.RequireType[map[string]any](t, connected["selection"])
	require.Equal(t, agentID, shared["agent_id"])
	require.Equal(t, false, shared["own_assistant"])
}

func TestAgentPanelJoinConnectAndAccessRevocation(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	ordinary := launchPublicHTTPAgent(t, handler, project, "ordinary", project.AdminToken, 201)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, ordinary["agent"])["id"])
	user, headers := assistantProjectViewer(t, pool, project)
	panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "empty", panel["state"])
	require.NotContains(t, panel, "setup", "joining must never provision an assistant")
	panel = requestJSONWithHeaders(
		t,
		handler,
		"PATCH",
		"/api/v1/me/agent-panel",
		fmt.Sprintf(`{"agent_id":%q}`, agentID),
		"",
		200,
		headers,
	)
	selection := testutil.RequireType[map[string]any](t, panel["selection"])
	require.Equal(t, false, selection["can_operate"])
	require.Equal(t, false, selection["own_assistant"])
	require.Equal(t, agentID, selection["agent_id"])
	// Creating the member's first org must preserve their explicit choice.
	requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"member-owned"}`, "", 201, headers)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.NotContains(t, panel, "setup")
	require.Equal(t, selection, panel["selection"])
	_, err := pool.Exec(t.Context(), `DELETE FROM project_memberships WHERE org_membership_id IN
        (SELECT id FROM org_memberships WHERE user_id=$1) AND project_id=$2`, user.ID, project.ProjectUUID)
	require.NoError(t, err)
	panel = requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
	require.Equal(t, "unavailable", panel["state"])
	require.NotContains(t, panel, "selection", "inaccessible names and IDs must not leak")
	requestJSONWithHeaders(
		t,
		handler,
		"PATCH",
		"/api/v1/me/agent-panel",
		fmt.Sprintf(`{"agent_id":%q}`, agentID),
		"",
		404,
		headers,
	)
	ownerPanel := requestJSONWithHeaders(
		t,
		handler,
		"GET",
		"/api/v1/me/agent-panel",
		"",
		"",
		200,
		project.adminBrowserAuthHeaders(),
	)
	require.Equal(t, "empty", ownerPanel["state"], "preferences belong to each user")
	require.Zero(t, assistantCounts(t, pool)[4], "connecting ordinary agents creates no preset resources")
}

func TestAgentPanelOrgAndAccountDeletionCleanup(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	headers := project.adminBrowserAuthHeaders()
	requestJSONWithHeaders(
		t,
		handler,
		"POST",
		"/api/v1/orgs/"+project.OrgID+"/assistant-agents",
		assistantBody(t, project, uuid.New(), 0, false),
		"",
		200,
		headers,
	)
	// The key goes with its organization even after disconnecting, and the record of the assistant stays.
	requestJSONWithHeaders(t, handler, "PATCH", "/api/v1/me/agent-panel", `{"agent_id":null}`, "", 200, headers)
	requestJSONWithHeaders(t, handler, "DELETE", "/api/v1/orgs/"+project.OrgID, "", "", 204, headers)
	var keys, recorded int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT
        (SELECT count(*) FROM org_api_keys WHERE org_id=$1),
        (SELECT count(*) FROM assistant_agent_creations WHERE org_api_key_id IS NOT NULL)`,
		project.OrgUUID).Scan(&keys, &recorded))
	require.Zero(t, keys)
	require.Zero(t, recorded)
	require.NoError(t, project.Store.Identity().DeleteUserAccount(t.Context(), project.AdminUserUUID))
	var preferences, provenance int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(*)
        FROM agent_panel_preferences),
        (SELECT count(*)
        FROM assistant_agent_creations)`).Scan(&preferences, &provenance))
	require.Zero(t, preferences)
	require.Equal(t, 1, provenance, "retain provenance for the ordinary agent's lifecycle")
}

func TestAgentPanelChoiceBeforeFirstOrgPreservesManualChoice(t *testing.T) {
	t.Parallel()
	pool, handler, project := assistantFixture(t)
	user, _ := createOrgRouteUser(t, pool, project.Store, "panel-toggle")
	project.AdminSession, project.AdminCSRF = "panel-toggle-session", "panel-toggle-csrf"
	_, err := project.Store.Identity().CreateBrowserSession(t.Context(), identitystore.CreateBrowserSessionInput{
		UserID: user.ID, Token: project.AdminSession, CSRFToken: project.AdminCSRF, TTL: time.Hour,
	})
	require.NoError(t, err)
	headers := project.adminBrowserAuthHeaders()
	for range 2 {
		requestJSONWithHeaders(t, handler, "PATCH", "/api/v1/me/agent-panel", `{"agent_id":null}`, "", 200, headers)
	}
	for _, name := range []string{"first", "second"} {
		requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs",
			fmt.Sprintf(`{"name":%q}`, name), "", 201, headers)
		panel := requestJSONWithHeaders(t, handler, "GET", "/api/v1/me/agent-panel", "", "", 200, headers)
		require.Equal(t, "empty", panel["state"])
		require.Equal(t, float64(2), panel["revision"])
		require.NotContains(t, panel, "setup", "explicit preferences suppress automatic setup")
		require.NotContains(t, panel, "selection")
	}
	var creations int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM assistant_agent_creations WHERE user_id=$1`, user.ID).Scan(&creations))
	require.Zero(t, creations)
}

func TestAgentPanelExistingUserAndPendingHomeDeletion(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			t.Parallel()
			pool, handler, project := assistantFixture(t)
			user, token := createOrgRouteUser(t, pool, project.Store, "eligibility")
			if existing {
				_, err := pool.Exec(t.Context(), `UPDATE users SET agent_panel_bootstrap_eligible=false WHERE id=$1`, user.ID)
				require.NoError(t, err)
			}
			created := requestJSONWithHeaders(
				t,
				handler,
				"POST",
				"/api/v1/orgs",
				`{"name":"eligibility"}`,
				"",
				201,
				authHeaders(token),
			)
			var pending *uuid.UUID
			err := pool.QueryRow(
				t.Context(),
				`SELECT pending_project_id FROM agent_panel_preferences WHERE user_id=$1`,
				user.ID,
			).Scan(&pending)
			if existing {
				require.ErrorIs(t, err, pgx.ErrNoRows, "existing users must not receive an automatic preference")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, pending)
			orgID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, created["org"])["id"])
			requestJSONWithHeaders(t, handler, "DELETE", "/api/v1/orgs/"+orgID, "", "", 204, authHeaders(token))
			principal := identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: user.ID}
			panel, err := project.Store.Organizations().GetAgentPanel(t.Context(), principal)
			require.NoError(t, err)
			require.Nil(t, panel.Setup)
			requestJSONWithHeaders(t, handler, "POST", "/api/v1/orgs", `{"name":"later"}`, "", 201, authHeaders(token))
			panel, err = project.Store.Organizations().GetAgentPanel(t.Context(), principal)
			require.NoError(t, err)
			require.Nil(t, panel.Setup, "deleting the first home must not restore bootstrap eligibility")
		})
	}
}
