//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
)

func TestUsageRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "usage-routes")

	parentLaunch := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"usage-parent")
	parent := parentLaunch.Agent
	recordHTTPModelUsageForAgent(
		t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID, parent,
		modelenvelope.Usage{
			InputTokens:         modelenvelope.Reported(100),
			UncachedInputTokens: modelenvelope.Reported(60),
			CacheReadTokens:     modelenvelope.Reported(30),
			CacheWriteTokens:    modelenvelope.Reported(10),
			OutputTokens:        modelenvelope.Reported(20), ReasoningTokens: modelenvelope.Reported(5),
		},
		"0.0125",
	)
	child := spawnHTTPProfiledSubagentForTest(t, ctx, store, parentLaunch, "usage-child")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID, child,
		modeltest.UncachedUsage(50, 10), "")
	grandchild := spawnHTTPSubagentForTest(t, ctx, store, child, parentLaunch.AgentConfig.ID, "usage-grandchild", "helper")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID, grandchild,
		modeltest.UncachedUsage(7, 3), "0.0005")

	machinePool := createHTTPUsageMachinePool(t, ctx, store, project.OrgUUID, project.AdminUserUUID)
	usageStarted := time.Date(2026, time.January, 1, 10, 0, 0, 0, time.UTC)
	seedHTTPMachineUsageForAgent(t, ctx, pool, machinePool, parent, usageStarted, 40*time.Minute, 10*time.Minute)
	seedHTTPMachineUsageForAgent(t, ctx, pool, machinePool, child, usageStarted.Add(time.Hour), 25*time.Minute,
		5*time.Minute)

	parentOnly := expectedUsage{
		modelCalls: 1, withCost: 1, cost: "0.0125",
		input: 100, uncached: 60, cacheRead: 30, cacheWrite: 10, output: 20, reasoning: 5,
		awakeMs: 30 * 60_000, asleepMs: 10 * 60_000, machinePoolID: machinePool.ID,
	}
	wholeTree := expectedUsage{
		modelCalls: 3, withCost: 2, cost: "0.013",
		input: 157, uncached: 117, cacheRead: 30, cacheWrite: 10, output: 33, reasoning: 5,
		awakeMs: 50 * 60_000, asleepMs: 15 * 60_000, machinePoolID: machinePool.ID,
	}
	parentPath := project.ProjectPath + "/agents/" + testPublicID(t, publicid.KindAgent, parent.ID)
	profilePath := project.ProjectPath + "/agent-profiles/" +
		testPublicID(t, publicid.KindAgentProfile, parent.AgentProfileID)
	childProfileID := testPublicID(t, publicid.KindAgentProfile, child.AgentProfileID)

	get := func(path string) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK,
			authHeaders(project.AdminToken))
	}
	check := func(token, path string, want expectedUsage) {
		t.Helper()
		fetch := func(path string) map[string]any {
			t.Helper()
			return requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK, authHeaders(token))
		}
		assertUsageReport(t, fetch(path), want)
		path = strings.Replace(path, "/usage", "/machine-usage", 1)
		totals := fetch(path)
		require.NotContains(t, totals, "by_machine_pool")
		assertMachineUsageTotals(t, path, totals["totals"], want)
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		grouped := fetch(path + separator + "group_by=machine_pool")
		require.Equal(t, totals["totals"], grouped["totals"], path)
		assertPoolBreakdown(t, grouped, want)
	}
	check(project.AdminToken, parentPath+"/usage", parentOnly)
	check(project.AdminToken, parentPath+"/usage?include_subagents=false", parentOnly)
	check(project.AdminToken, parentPath+"/usage?include_subagents=true", wholeTree)
	check(project.AdminToken, profilePath+"/usage", parentOnly)
	check(project.AdminToken, profilePath+"/usage?include_subagents=false", parentOnly)
	check(project.AdminToken, profilePath+"/usage?include_subagents=true", wholeTree)
	check(project.AdminToken, project.ProjectPath+"/usage", wholeTree)
	orgUsagePath := "/api/v1/orgs/" + project.OrgID + "/usage"
	check(project.AdminToken, orgUsagePath, wholeTree)

	nothing := expectedUsage{cost: "0"}
	window := "since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z"
	childProfilePath := project.ProjectPath + "/agent-profiles/" + childProfileID
	check(project.AdminToken, childProfilePath+"/usage?include_subagents=true", nothing)

	// Profile lists carry each profile's stats on request, matching its usage
	// report with subagents.
	profileID := testPublicID(t, publicid.KindAgentProfile, parent.AgentProfileID)
	profileStats := func(path, id string) map[string]any {
		t.Helper()
		for _, raw := range testutil.RequireType[[]any](t, get(path)["data"]) {
			row := testutil.RequireType[map[string]any](t, raw)
			if row["id"] != id {
				continue
			}
			stats, ok := row["stats"]
			if !ok {
				return nil
			}
			return testutil.RequireType[map[string]any](t, stats)
		}
		t.Fatalf("%s did not list profile %s", path, id)
		return nil
	}
	require.Nil(t, profileStats(project.ProjectPath+"/agent-profiles", profileID), "stats without include_stats")
	for _, path := range []string{
		project.ProjectPath + "/agent-profiles?include_stats=true",
		"/api/v1/orgs/" + project.OrgID + "/agent-profiles?include_stats=true&stats_since=2000-01-01T00:00:00Z",
	} {
		stats := profileStats(path, profileID)
		if stats["agent_count"] != float64(1) {
			t.Fatalf("%s agent_count = %v, want 1", path, stats["agent_count"])
		}
		assertUsageTotals(t, path, testutil.RequireType[map[string]any](t, stats["usage"]), wholeTree)
		childStats := profileStats(path, childProfileID)
		if childStats["agent_count"] != float64(0) {
			t.Fatalf("%s child profile agent_count = %v, want 0", path, childStats["agent_count"])
		}
		assertUsageTotals(t, path+" child profile", testutil.RequireType[map[string]any](t, childStats["usage"]),
			nothing)
	}
	future := profileStats(project.ProjectPath+"/agent-profiles?include_stats=true&stats_since=2100-01-01T00:00:00Z",
		profileID)
	assertUsageTotals(t, "future stats", testutil.RequireType[map[string]any](t, future["usage"]), nothing)

	// Agent lists carry each agent's usage with its subagents on request.
	agentUsage := func(path string) map[string]map[string]any {
		t.Helper()
		usage := map[string]map[string]any{}
		for _, raw := range testutil.RequireType[[]any](t, get(path)["data"]) {
			row := testutil.RequireType[map[string]any](t, raw)
			if totals, ok := row["usage"]; ok {
				usage[testutil.RequireType[string](t, row["id"])] = testutil.RequireType[map[string]any](t, totals)
			}
		}
		return usage
	}
	require.Len(t, agentUsage(project.ProjectPath+"/agents?include_subagents=true"), 0, "usage without include_usage")
	parentID := testPublicID(t, publicid.KindAgent, parent.ID)
	childID := testPublicID(t, publicid.KindAgent, child.ID)
	childTree := expectedUsage{
		modelCalls: 2, withCost: 1, cost: "0.0005", input: 57, uncached: 57, output: 13,
		awakeMs: 20 * 60_000, asleepMs: 5 * 60_000,
	}
	for _, path := range []string{
		project.ProjectPath + "/agents?include_subagents=true&include_usage=true",
		"/api/v1/orgs/" + project.OrgID + "/agents?include_subagents=true&include_usage=true",
	} {
		usage := agentUsage(path)
		assertUsageTotals(t, path+" parent", usage[parentID], wholeTree)
		assertUsageTotals(t, path+" child", usage[childID], childTree)
	}

	merged, err := store.Identity().MergeHourlyModelCosts(ctx, 10_000)
	require.NoError(t, err)
	require.Equal(t, int64(3), merged)
	merged, err = store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	require.Equal(t, int64(4), merged)
	check(project.AdminToken, parentPath+"/usage?include_subagents=true", wholeTree)
	check(project.AdminToken, profilePath+"/usage?include_subagents=true", wholeTree)
	check(project.AdminToken, childProfilePath+"/usage?include_subagents=true", nothing)
	check(project.AdminToken, orgUsagePath, wholeTree)
	mergedStats := profileStats(project.ProjectPath+"/agent-profiles?include_stats=true", profileID)
	assertUsageTotals(t, "merged profile stats", testutil.RequireType[map[string]any](t, mergedStats["usage"]),
		wholeTree)
	mergedChildStats := profileStats(project.ProjectPath+"/agent-profiles?include_stats=true", childProfileID)
	assertUsageTotals(t, "merged child profile stats",
		testutil.RequireType[map[string]any](t, mergedChildStats["usage"]), nothing)
	assertUsageTotals(t, "merged agent list",
		agentUsage(project.ProjectPath + "/agents?include_subagents=true&include_usage=true")[parentID], wholeTree)
	for _, scope := range []struct {
		path string
		want expectedUsage
	}{
		{parentPath + "/usage", parentOnly},
		{profilePath + "/usage", parentOnly},
		{project.ProjectPath + "/usage", wholeTree},
		{orgUsagePath, wholeTree},
	} {
		path := scope.path
		check(project.AdminToken, path+"?"+window, scope.want)
		check(project.AdminToken, path+"?since=2100-01-01T00:00:00Z", nothing)
		check(project.AdminToken, path+"?until=2000-01-01T00:00:00Z", nothing)
		requestJSONWithHeaders(t, handler, http.MethodGet,
			path+"?since=2100-01-01T00:00:00Z&until=2000-01-01T00:00:00Z", "", "", http.StatusBadRequest,
			authHeaders(project.AdminToken))
	}

	fresh := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/projects",
		`{"name":"Usage Empty"}`, "idem-usage-empty-project", http.StatusCreated, authHeaders(project.AdminToken))
	emptyProjectID := testutil.RequireType[string](t, fresh["id"])
	emptyPath := "/api/v1/orgs/" + project.OrgID + "/projects/" + emptyProjectID + "/usage"
	check(project.AdminToken, emptyPath, nothing)

	check(project.AdminToken, orgUsagePath+"?include_project_ids="+project.ProjectID, wholeTree)
	check(project.AdminToken, orgUsagePath+"?include_project_ids="+emptyProjectID, nothing)
	check(project.AdminToken,
		orgUsagePath+"?include_project_ids="+project.ProjectID+"&include_project_ids="+emptyProjectID, wholeTree)
	check(project.AdminToken, orgUsagePath+"?exclude_project_ids="+project.ProjectID, nothing)
	check(project.AdminToken, orgUsagePath+"?exclude_project_ids="+emptyProjectID, wholeTree)
	for _, query := range []string{
		"include_project_ids=" + project.ProjectID + "&exclude_project_ids=" + emptyProjectID,
		"include_project_ids=not-a-project",
		"exclude_project_ids=not-a-project",
	} {
		requestJSONWithHeaders(t, handler, http.MethodGet, orgUsagePath+"?"+query, "", "", http.StatusBadRequest,
			authHeaders(project.AdminToken))
	}

	// Members see org usage only from the projects they can read.
	memberToken := func(email string, projectID uuid.UUID) string {
		t.Helper()
		user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
			Email: email, DisplayName: email,
		})
		require.NoError(t, err, "create %s", email)
		_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
			OrgID: project.OrgUUID, UserID: user.ID, Role: "member",
		})
		require.NoError(t, err, "add %s", email)
		if projectID != uuid.Nil {
			_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
				OrgID: project.OrgUUID, ProjectID: projectID, UserID: user.ID, Role: "viewer",
			})
			require.NoError(t, err, "add %s", email)
		}
		pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
			identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: email})
		require.NoError(t, err, "create %s token", email)
		return pat.Token
	}
	getAs := func(token, path string, status int) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", status, authHeaders(token))
	}
	viewer := memberToken("usage-viewer@example.com", project.ProjectUUID)
	check(viewer, orgUsagePath, wholeTree)
	check(viewer, orgUsagePath+"?exclude_project_ids="+project.ProjectID, nothing)
	emptyViewer := memberToken("usage-empty-viewer@example.com", mustPublicHTTPID(t, publicid.KindProject, emptyProjectID))
	check(emptyViewer, orgUsagePath, nothing)
	getAs(emptyViewer, "/api/v1/orgs/"+project.OrgID+"/machine-usage?include_project_ids="+project.ProjectID,
		http.StatusNotFound)
	getAs(emptyViewer, orgUsagePath+"?include_project_ids="+project.ProjectID, http.StatusNotFound)
	noProjects := memberToken("usage-no-projects@example.com", uuid.Nil)
	check(noProjects, orgUsagePath, nothing)

	missingProfilePath := project.ProjectPath + "/agent-profiles/" +
		testPublicID(t, publicid.KindAgentProfile, httpTestID("usage-missing-profile")) + "/usage"
	getAs(project.AdminToken, strings.Replace(missingProfilePath, "/usage", "/machine-usage", 1), http.StatusNotFound)
	getAs(project.AdminToken, project.ProjectPath+"/machine-usage?group_by=model", http.StatusBadRequest)
	requestJSONWithHeaders(t, handler, http.MethodGet, missingProfilePath, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))

	// A deleted project's past usage still counts for org admins, who see the
	// whole org, but no longer for members who could read it.
	_, err = store.Organizations().DeleteProject(ctx, project.OrgUUID, project.ProjectUUID,
		httpUserPrincipal(project.AdminUserUUID))
	require.NoError(t, err, "delete project")
	check(project.AdminToken, orgUsagePath, wholeTree)
	check(project.AdminToken, orgUsagePath+"?exclude_project_ids="+emptyProjectID, wholeTree)
	check(viewer, orgUsagePath, nothing)
}

type expectedUsage struct {
	modelCalls, withCost                                      int
	cost                                                      string
	input, uncached, cacheRead, cacheWrite, output, reasoning int
	awakeMs, asleepMs                                         int
	machinePoolID                                             uuid.UUID
}

func assertUsageReport(t *testing.T, report map[string]any, want expectedUsage) {
	t.Helper()
	totals := testutil.RequireType[map[string]any](t, report["totals"])
	assertUsageTotals(t, "totals", totals, want)
	require.NotContains(t, report, "by_machine_pool")
	byModel := testutil.RequireType[[]any](t, report["by_model"])
	if want.modelCalls == 0 {
		require.Len(t, byModel, 0, "by_model")
		return
	}
	require.Len(t, byModel, 1, "by_model")
	row := testutil.RequireType[map[string]any](t, byModel[0])
	assertUsageTotals(t, "by_model[0]", row, want)
	modelInfo := testutil.RequireType[map[string]any](t, row["model"])
	if modelInfo["name"] != "http-test" || modelInfo["provider_model_slug"] != "http-test" ||
		modelInfo["model_provider_config_name"] != "openai-prod" {
		t.Fatalf("by_model[0].model = %+v", modelInfo)
	}
	configuredModelID := testutil.RequireType[string](t, modelInfo["configured_model_id"])
	_, err := publicid.Decode(publicid.KindConfiguredModel, configuredModelID)
	require.NoError(t, err, "configured_model_id")
	providerConfigID := testutil.RequireType[string](t, modelInfo["model_provider_config_id"])
	_, err = publicid.Decode(publicid.KindModelProviderConfig, providerConfigID)
	require.NoError(t, err, "model_provider_config_id")
}

func assertUsageTotals(t *testing.T, label string, row map[string]any, want expectedUsage) {
	t.Helper()
	calls := testutil.RequireType[float64](t, row["model_calls"])
	require.Equal(t, want.modelCalls, int(calls), "%s.model_calls = %v", label, calls)
	tokens := testutil.RequireType[map[string]any](t, row["tokens"])
	wantTokens := map[string]int{
		"input_tokens_total":       want.input,
		"uncached_input_tokens":    want.uncached,
		"cache_read_input_tokens":  want.cacheRead,
		"cache_write_input_tokens": want.cacheWrite,
		"output_tokens_total":      want.output,
		"reasoning_output_tokens":  want.reasoning,
	}
	for field, wantValue := range wantTokens {
		got := testutil.RequireType[float64](t, tokens[field])
		require.Equal(t, wantValue, int(got), "%s.tokens.%s = %v", label, field, got)
	}
	cost := testutil.RequireType[map[string]any](t, row["cost"])
	if cost["provider_reported_usd"] != want.cost {
		t.Fatalf("%s.cost.provider_reported_usd = %v, want %s", label, cost["provider_reported_usd"], want.cost)
	}
	withCost := testutil.RequireType[float64](t, cost["model_calls_with_reported_cost"])
	require.Equal(t, want.withCost, int(withCost), "%s.cost.model_calls_with_reported_cost = %v", label, withCost)
	require.NotContains(t, row, "machines")
}

func assertPoolBreakdown(t *testing.T, report map[string]any, want expectedUsage) {
	t.Helper()
	byPool := testutil.RequireType[[]any](t, report["by_machine_pool"])
	if want.machinePoolID == uuid.Nil {
		require.Len(t, byPool, 0, "by_machine_pool")
	} else {
		require.Len(t, byPool, 1, "by_machine_pool")
		row := testutil.RequireType[map[string]any](t, byPool[0])
		assertMachineUsageTotals(t, "by_machine_pool[0]", row["totals"], want)
		require.Equal(t, map[string]any{
			"machine_pool_id": testPublicID(t, publicid.KindMachinePool, want.machinePoolID), "name": "Usage Pool",
		}, row["machine_pool"], "by_machine_pool[0].machine_pool")
	}
}

func assertMachineUsageTotals(t *testing.T, label string, totals any, want expectedUsage) {
	t.Helper()
	require.Equal(t, map[string]any{"awake_ms": float64(want.awakeMs), "asleep_ms": float64(want.asleepMs)}, totals, label)
}

func TestUsageSourcesAreIndependent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	var models, machines, configs atomic.Int64
	trace := &integrationdb.QueryTrace{OnQuery: func(query string) {
		name, _, _ := strings.Cut(query, "\n")
		if strings.HasPrefix(name, "-- name: GetAgentConfig ") {
			configs.Add(1)
		}
		if strings.Contains(name, "MachineUsage") {
			machines.Add(1)
		}
		if strings.Contains(name, "ModelUsage") || strings.Contains(name, "ModelCallUsage") {
			models.Add(1)
		}
	}}
	handler := newIntegrationServer(poolWithQueryTracer(t, ctx, pool, trace))
	project := bootstrapPublicHTTPProject(t, handler, "usage-sources")
	agent := createHTTPRuntimeAgent(t, ctx, integrationStoreForHandler(t, handler), project.OrgUUID,
		project.ProjectUUID, project.AdminUserUUID, "usage-profile")
	profilePath := project.ProjectPath + "/agent-profiles/" +
		testPublicID(t, publicid.KindAgentProfile, agent.Agent.AgentProfileID)
	configs.Store(0)
	for _, source := range []string{"usage", "machine-usage"} {
		orgPath := "/api/v1/orgs/" + project.OrgID + "/" + source
		for _, path := range []string{orgPath, orgPath + "/timeseries", profilePath + "/" + source} {
			models.Store(0)
			machines.Store(0)
			requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK, authHeaders(project.AdminToken))
			used, other := models.Load(), machines.Load()
			if source == "machine-usage" {
				used, other = other, used
			}
			require.Positive(t, used, path)
			require.Zero(t, other, path)
			require.Zero(t, configs.Load(), path)
		}
	}
}

func spawnHTTPProfiledSubagentForTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	parent executionstore.LaunchAgentResult,
	name string,
) executionstore.AgentRecord {
	t.Helper()
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID: parent.Agent.ProjectID, Name: name, CurrentConfigID: parent.AgentConfig.ID,
	})
	require.NoError(t, err, "create %s profile", name)
	actor, err := executionstore.AgentActorParams(parent.Agent.OrgID, parent.Agent)
	require.NoError(t, err, "subagent actor params")
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: parent.Agent.ProjectID, ProfileID: profile.ID,
		LaunchedBy:   identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeSystem, ID: parent.Agent.ID},
		MessageActor: actor,
		Subagent: &executionstore.SubagentLaunch{
			ParentAgentID: parent.Agent.ID, Key: name, MaxDepth: agentconfig.MaxSubagentDepth,
		},
	})
	require.NoError(t, err, "launch %s", name)
	return launch.Agent
}

func createHTTPUsageMachinePool(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, userID uuid.UUID,
) executionstore.MachinePoolRecord {
	t.Helper()
	providerAuthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     orgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "usage-pool-provider-auth",
		Material:  secrets.GenericMaterial{Value: "test-token"},
		Actor:     httpUserPrincipal(userID),
	})
	require.NoError(t, err, "create provider auth secret")
	machinePool, err := store.Execution().CreateMachinePool(ctx, executionstore.CreateMachinePoolInput{
		OrgID:                         orgID,
		Name:                          "Usage Pool",
		Provider:                      "unikraft",
		DefaultMachineCPU:             new(1),
		DefaultMachineMemoryMB:        new(1024),
		DefaultMachineEnv:             json.RawMessage(`{}`),
		DefaultMachineProviderOptions: json.RawMessage(`{"image":"test","metro":"sfo"}`),
		ProviderAuthSecretID:          providerAuthSecret.ID,
		MaxTotalMachines:              1,
		MaxTotalCPU:                   new(32),
		MaxTotalMemoryMB:              new(65536),
		MaxMachineCPU:                 new(32),
		MaxMachineMemoryMB:            new(65536),
	})
	require.NoError(t, err, "create machine pool")
	return machinePool
}

func seedHTTPMachineUsageForAgent(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machinePool executionstore.MachinePoolRecord,
	agent executionstore.AgentRecord,
	started time.Time,
	active, asleep time.Duration,
) {
	t.Helper()
	ended, fellAsleep := started.Add(active), started.Add(10*time.Minute)
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		WITH machine AS (
			INSERT INTO machines(org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
				lifecycle_changed_at, provider_resource_id, provider_provision_attempted_at, cpu, memory_mb,
				provider_options, active_started_at, active_ended_at, deleted_at, created_at, updated_at)
			VALUES ($1, $2, 'pool', 'usage machine', $3, 'deleted', $7, 'usage-' || $5::uuid::text, $6, 1, 1024,
				'{}'::jsonb, $6, $7, $7, $6, $7)
			RETURNING org_id, id
		)
		INSERT INTO agent_machine_bindings(org_id, project_id, agent_id, machine_id, binding_kind, state, created_at,
			updated_at)
		SELECT machine.org_id, $4, $5, machine.id, 'pool', 'released', $6, $7 FROM machine
		RETURNING machine_id
	`, machinePool.OrgID, machinePool.ID, machinePool.Provider, agent.ProjectID, agent.ID, started, ended,
	).Scan(&machineID), "seed released pool machine")
	_, err := pool.Exec(ctx, `
		INSERT INTO machine_usage_periods(
		    machine_id, period_kind, started_at, ended_at, org_id, project_id,
		    machine_pool_id, agent_id, agent_profile_id, merged_until
		)
		SELECT * FROM machine_usage_rows($1, $2, $3, $4, $5, $6, $7)
	`, machinePool.OrgID, machineID, machinePool.ID, started, ended, fellAsleep, fellAsleep.Add(asleep))
	require.NoError(t, err, "queue finished machine usage")
}

func recordHTTPModelUsageForAgent(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, projectID, userID uuid.UUID,
	agent executionstore.AgentRecord,
	usage modelenvelope.Usage,
	cost modelenvelope.ProviderReportedCostUSD,
) {
	t.Helper()
	runtime, modelCall := claimHTTPModelCallForAgent(t, ctx, store, orgID, projectID, userID, agent)
	identity := loadModelCallProviderIdentityForHTTPTest(t, ctx, store, projectID, modelCall.Context)
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		identity.Slug,
		identity.APIFormat,
		identity.APIVariant,
		model.Response{
			ID:                      "resp_usage_" + agent.ID.String(),
			StopReason:              model.StopReasonEndTurn,
			Content:                 []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done"}},
			Usage:                   usage,
			ProviderReportedCostUSD: cost,
		},
	)
	require.NoError(t, err, "build usage provider response")
	_, err = store.Execution().RecordModelOutputAndCompleteContext(
		ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID:          projectID,
			AgentID:            agent.ID,
			RuntimeLockID:      runtime.ID,
			ModelCallContextID: modelCall.Context.ID,
			ProviderResponse:   providerResponse,
		},
	)
	require.NoError(t, err, "record usage model output")
}

func claimHTTPModelCallForAgent(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, projectID, userID uuid.UUID,
	agent executionstore.AgentRecord,
) (executionstore.AgentRuntimeLockRecord, executionstore.ModelCallClaim) {
	t.Helper()
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      projectID,
		AgentID:        agent.ID,
		Actor:          httpOmnaraActorParams(t, orgID, userID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"tally me"}]`),
		IdempotencyKey: "usage-msg-" + agent.ID.String(),
	})
	require.NoError(t, err, "create usage input")
	var claim executionstore.ClaimedAgentWork
	for attempt := 0; ; attempt++ {
		var found bool
		claim, found, err = store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
		require.NoError(t, err, "claim usage input")
		if found && claim.Kind == executionstore.AgentWorkModel && len(claim.Model.AdmittedInputTurn.Inputs) == 1 &&
			claim.Model.AdmittedInputTurn.Inputs[0].ID == input.ID {
			break
		}
		require.True(t, found, "claim usage input found kind=%v want input %s", claim.Kind, input.ID)
		require.Less(t, attempt, 4, "claim usage input found kind=%v want input %s", claim.Kind, input.ID)
	}
	runtime := claim.RuntimeLock
	admitted := claim.Model.AdmittedInputTurn
	snapshot, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, projectID, agent.ID,
		admitted.Events[0].Sequence)
	require.NoError(t, err, "capture config snapshot")
	return runtime, claimNormalModelCallForHTTPTest(t, ctx, store, projectID, agent.ID, runtime, []uuid.UUID{input.ID},
		snapshot.AgentConfig.ID, admitted.Events[0].Sequence)
}
