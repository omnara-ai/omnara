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

func TestGetOrgOverview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)

	project := bootstrapPublicHTTPProject(t, handler, "org-overview")
	overviewPath := "/api/v1/orgs/" + project.OrgID + "/overview"

	overview := requestJSONWithHeaders(t, handler, http.MethodGet, overviewPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	projects := testutil.RequireType[[]any](t, overview["projects"])
	require.Len(t, projects, 1, "projects")
	bootstrapRow := testutil.RequireType[map[string]any](t, projects[0])
	if bootstrapRow["id"] != project.ProjectID {
		t.Fatalf("project id = %v, want %s", bootstrapRow["id"], project.ProjectID)
	}
	if access := testutil.RequireType[map[string]any](t, bootstrapRow["access"]); access["can_manage"] != true {
		t.Fatalf("bootstrap project access = %+v, want can_manage", access)
	}
	require.Len(t, testutil.RequireType[[]any](t, overview["recent_agents"]), 0, "fresh org recent_agents")
	require.Len(t, testutil.RequireType[[]any](t, overview["recent_agent_profiles"]), 0, "fresh org recent_agent_profiles")
	assertReferencedProfiles(t, overview, map[string]float64{})
	require.Len(t, testutil.RequireType[[]any](t, overview["project_activity"]), 0, "fresh org project_activity")

	configSource := "instruction: Help.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n"
	config := createPublicHTTPAgentConfig(t, handler, project, "org-overview", "yaml", configSource, project.AdminToken,
		http.StatusCreated)
	configID := testutil.RequireType[string](t, config["id"])
	firstProfile := createPublicHTTPAgentProfile(t, handler, project, "org-overview-first", "First Profile", configID,
		project.AdminToken, http.StatusCreated)
	firstProfileID := testutil.RequireType[string](t, firstProfile["id"])

	secondCreated := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/projects",
		`{"name":"Overview Second"}`, "idem-org-overview-second-project", http.StatusCreated,
		authHeaders(project.AdminToken))
	secondProject := project
	secondProject.ProjectID = testutil.RequireType[string](t, secondCreated["id"])
	secondProject.ProjectUUID = mustPublicHTTPID(t, publicid.KindProject, secondProject.ProjectID)
	secondProject.ProjectPath = "/api/v1/orgs/" + project.OrgID + "/projects/" + secondProject.ProjectID
	grantDefaultPublicHTTPModelToProject(t, handler, project, secondProject.ProjectID, project.AdminToken)
	secondConfig := createPublicHTTPAgentConfig(t, handler, secondProject, "org-overview-second", "yaml", configSource,
		project.AdminToken, http.StatusCreated)
	secondConfigID := testutil.RequireType[string](t, secondConfig["id"])
	secondProfile := createPublicHTTPAgentProfile(t, handler, secondProject, "org-overview-second", "Second Profile",
		secondConfigID, project.AdminToken, http.StatusCreated)
	secondProfileID := testutil.RequireType[string](t, secondProfile["id"])
	launch := requestJSONWithHeaders(t, handler, http.MethodPost, secondProject.ProjectPath+"/agents",
		`{"profile":"`+secondProfileID+`","config":"`+secondConfigID+`"}`, "idem-org-overview-agent",
		http.StatusCreated, authHeaders(project.AdminToken))
	launchedAgentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])

	overview = requestJSONWithHeaders(t, handler, http.MethodGet, overviewPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Len(t, testutil.RequireType[[]any](t, overview["projects"]), 2, "projects")
	agents := testutil.RequireType[[]any](t, overview["recent_agents"])
	require.Len(t, agents, 1, "recent_agents")
	agentRow := testutil.RequireType[map[string]any](t, agents[0])
	if agentRow["id"] != launchedAgentID {
		t.Fatalf("recent agent id = %v, want %s", agentRow["id"], launchedAgentID)
	}
	if agentRow["project_id"] != secondProject.ProjectID {
		t.Fatalf("recent agent project_id = %v, want %s", agentRow["project_id"], secondProject.ProjectID)
	}
	assertReferencedProfiles(t, overview, map[string]float64{secondProfileID: 1, firstProfileID: 0})
	// Both projects have a profile, and the second project's launched agent is
	// its latest activity.
	activity := map[string]time.Time{}
	for _, raw := range testutil.RequireType[[]any](t, overview["project_activity"]) {
		row := testutil.RequireType[map[string]any](t, raw)
		activity[testutil.RequireType[string](t, row["project_id"])] = parseOverviewUsageTime(t, row["last_active_at"])
	}
	if len(activity) != 2 || activity[project.ProjectID].IsZero() ||
		!activity[secondProject.ProjectID].Equal(parseOverviewUsageTime(t, agentRow["updated_at"])) {
		t.Fatalf("project_activity = %+v, want both projects, the second at agent updated_at %v",
			activity, agentRow["updated_at"])
	}
	if model := testutil.RequireType[map[string]any](t,
		agentRow["model"]); model["provider_config"] != "openai-prod" || model["name"] != "gpt-test" {
		t.Fatalf("recent agent model = %+v, want openai-prod/gpt-test", model)
	}
	profileRows := testutil.RequireType[[]any](t, overview["recent_agent_profiles"])
	require.Len(t, profileRows, 2, "recent_agent_profiles")
	for _, raw := range profileRows {
		profile := testutil.RequireType[map[string]any](t, raw)
		config := testutil.RequireType[map[string]any](t, profile["current_config"])
		_, included := config["compiled_definition"]
		require.False(t, included, "org overview should omit compiled_definition")
	}
	if got := testutil.RequireType[map[string]any](t, profileRows[0])["id"]; got != secondProfileID {
		t.Fatalf("recent profile order[0] = %v, want %s (newest first)", got, secondProfileID)
	}
	if got := testutil.RequireType[map[string]any](t, profileRows[1])["id"]; got != firstProfileID {
		t.Fatalf("recent profile order[1] = %v, want %s", got, firstProfileID)
	}
	if got := testutil.RequireType[map[string]any](t,
		testutil.RequireType[map[string]any](t, profileRows[0])["current_config"])["id"]; got != secondConfigID {
		t.Fatalf("recent profile current_config id = %v, want %s", got, secondConfigID)
	}

	extraProfileIDs := make([]string, 0, 4)
	for _, seed := range []string{"extra-a", "extra-b", "extra-c", "extra-d"} {
		extra := createPublicHTTPAgentProfile(t, handler, project, "org-overview-"+seed, "Profile "+seed, configID,
			project.AdminToken, http.StatusCreated)
		extraProfileIDs = append(extraProfileIDs, testutil.RequireType[string](t, extra["id"]))
	}
	overview = requestJSONWithHeaders(t, handler, http.MethodGet, overviewPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	assertReferencedProfiles(t, overview, map[string]float64{
		secondProfileID:    1,
		extraProfileIDs[0]: 0,
		extraProfileIDs[1]: 0,
		extraProfileIDs[2]: 0,
		extraProfileIDs[3]: 0,
	})
	profileRows = testutil.RequireType[[]any](t, overview["recent_agent_profiles"])
	require.Equal(t, 5, len(profileRows), "recent_agent_profiles returned")
	gotProfileIDs := map[string]bool{}
	for _, raw := range profileRows {
		gotProfileIDs[testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, raw)["id"])] = true
	}
	if gotProfileIDs[firstProfileID] {
		t.Fatalf("oldest profile %s should fall outside the recents cap: %v", firstProfileID, gotProfileIDs)
	}
	if got := testutil.RequireType[map[string]any](t, profileRows[0])["id"]; got != extraProfileIDs[3] {
		t.Fatalf("recent profile order[0] = %v, want most recent %s", got, extraProfileIDs[3])
	}

	viewer, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "org-overview-viewer@example.com",
		DisplayName: "Overview Viewer",
	})
	require.NoError(t, err, "create viewer")
	viewerPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: viewer.ID, Name: "viewer"})
	require.NoError(t, err, "create viewer token")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  project.OrgUUID,
		UserID: viewer.ID,
		Role:   "member",
	})
	require.NoError(t, err, "add viewer org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     project.OrgUUID,
		ProjectID: secondProject.ProjectUUID,
		UserID:    viewer.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add viewer project membership")
	viewerOverview := requestJSONWithHeaders(t, handler, http.MethodGet, overviewPath, "", "", http.StatusOK,
		authHeaders(viewerPAT.Token))
	viewerProjects := testutil.RequireType[[]any](t, viewerOverview["projects"])
	require.Len(t, viewerProjects, 1, "viewer projects")
	viewerProject := testutil.RequireType[map[string]any](t, viewerProjects[0])
	if viewerProject["id"] != secondProject.ProjectID {
		t.Fatalf("viewer project id = %v, want %s", viewerProject["id"], secondProject.ProjectID)
	}
	if access := testutil.RequireType[map[string]any](t,
		viewerProject["access"]); access["can_manage"] != false || access["can_read"] != true {
		t.Fatalf("viewer project access = %+v, want read-only", access)
	}
	viewerAgents := testutil.RequireType[[]any](t, viewerOverview["recent_agents"])
	if len(viewerAgents) != 1 || testutil.RequireType[map[string]any](t, viewerAgents[0])["id"] != launchedAgentID {
		t.Fatalf("viewer recent_agents = %+v, want the second project's agent", viewerAgents)
	}
	assertReferencedProfiles(t, viewerOverview, map[string]float64{secondProfileID: 1})
	viewerProfiles := testutil.RequireType[[]any](t, viewerOverview["recent_agent_profiles"])
	if len(viewerProfiles) != 1 || testutil.RequireType[map[string]any](t, viewerProfiles[0])["id"] != secondProfileID {
		t.Fatalf("viewer recent_agent_profiles = %+v, want the second project's profile", viewerProfiles)
	}

	otherOrg := bootstrapPublicHTTPProject(t, handler, "org-overview-other")
	requestJSONWithHeaders(t, handler, http.MethodGet, overviewPath, "", "", http.StatusNotFound,
		authHeaders(otherOrg.AdminToken))
}

func assertReferencedProfiles(t *testing.T, overview map[string]any, want map[string]float64) {
	t.Helper()
	rows := testutil.RequireType[[]any](t, overview["referenced_agent_profiles"])
	got := make(map[string]float64, len(rows))
	for _, raw := range rows {
		row := testutil.RequireType[map[string]any](t, raw)
		if row["name"] == "" {
			t.Fatalf("referenced profile %+v has no name", row)
		}
		got[testutil.RequireType[string](t, row["id"])] = testutil.RequireType[float64](t, row["agent_count"])
	}
	require.Len(t, got, len(want), "referenced_agent_profiles want %+v", want)
	for id, count := range want {
		if agentCount, ok := got[id]; !ok || agentCount != count {
			t.Fatalf("referenced_agent_profiles[%s] = %v (present %v), want %v", id, agentCount, ok, count)
		}
	}
}
