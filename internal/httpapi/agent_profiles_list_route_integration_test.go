//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestListAgentProfiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)

	project := bootstrapPublicHTTPProject(t, handler, "list-profiles")

	configB := createPublicHTTPAgentConfig(t, handler, project, "list-profiles-b", "yaml",
		"instruction: Help with B.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", project.AdminToken,
		http.StatusCreated)
	configA := createPublicHTTPAgentConfig(t, handler, project, "list-profiles-a", "yaml",
		"instruction: Help with A.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", project.AdminToken,
		http.StatusCreated)

	profileB := createPublicHTTPAgentProfile(t, handler, project, "list-profiles-b", "Beta",
		testutil.RequireType[string](t, configB["id"]), project.AdminToken, http.StatusCreated)
	profileA := createPublicHTTPAgentProfile(t, handler, project, "list-profiles-a", "Alpha",
		testutil.RequireType[string](t, configA["id"]), project.AdminToken, http.StatusCreated)

	profilesPath := project.ProjectPath + "/agent-profiles"

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, profilesPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	data := testutil.RequireType[[]any](t, listed["data"])
	require.Len(t, data, 2, "expected 2 agent profiles")
	for _, raw := range data {
		profile := testutil.RequireType[map[string]any](t, raw)
		config := testutil.RequireType[map[string]any](t, profile["current_config"])
		_, included := config["compiled_definition"]
		require.False(t, included, "profile list should omit compiled_definition")
	}
	_, ok := listed["next_cursor"]
	require.True(t, ok, "response missing next_cursor: %+v", listed)
	if listed["next_cursor"] != nil {
		t.Fatalf("single full page should have null next_cursor, got %v", listed["next_cursor"])
	}

	first := testutil.RequireType[map[string]any](t, data[0])
	second := testutil.RequireType[map[string]any](t, data[1])
	if first["name"] != "Alpha" || second["name"] != "Beta" {
		t.Fatalf("expected newest-first ordering Alpha, Beta, got %q, %q", first["name"], second["name"])
	}
	if first["id"] != profileA["id"] || second["id"] != profileB["id"] {
		t.Fatalf("unexpected profile ids: %+v", data)
	}
	assertProfilesNewestFirst(t, data)

	firstConfig, ok := first["current_config"].(map[string]any)
	require.True(t, ok, "expected embedded current_config on profile: %+v", first)
	if firstConfig["id"] != configA["id"] {
		t.Fatalf("expected Alpha current_config %v, got %v", configA["id"], firstConfig["id"])
	}
	firstConfigModel := testutil.RequireType[map[string]any](t, firstConfig["model"])
	configAModel := testutil.RequireType[map[string]any](t, configA["model"])
	if firstConfigModel["configured_model_id"] != configAModel["configured_model_id"] {
		t.Fatalf("expected Alpha current_config configured_model_id %v, got %v", configAModel["configured_model_id"],
			firstConfigModel["configured_model_id"])
	}
	if first["current_config_id"] != configA["id"] {
		t.Fatalf("expected Alpha current_config_id %v, got %v", configA["id"], first["current_config_id"])
	}
	if secondConfig, ok := second["current_config"].(map[string]any); !ok || secondConfig["id"] != configB["id"] {
		t.Fatalf("expected Beta current_config %v, got %+v", configB["id"], second["current_config"])
	}

	const extraProfiles = 4
	for i := range extraProfiles {
		seed := "list-profiles-page-" + string(rune('a'+i))
		cfg := createPublicHTTPAgentConfig(t, handler, project, seed, "yaml",
			"instruction: Help with page "+seed+".\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n",
			project.AdminToken, http.StatusCreated)
		createPublicHTTPAgentProfile(t, handler, project, seed, "Page"+string(rune('A'+i)),
			testutil.RequireType[string](t, cfg["id"]), project.AdminToken, http.StatusCreated)
	}
	wantTotal := 2 + extraProfiles
	pagedIDs := make([]string, 0, wantTotal)
	pagedCreatedAt := make([]time.Time, 0, wantTotal)
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		path := profilesPath + "?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		page := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK,
			authHeaders(project.AdminToken))
		rows := testutil.RequireType[[]any](t, page["data"])
		require.LessOrEqual(t, len(rows), 2, "page returned")
		for _, raw := range rows {
			row := testutil.RequireType[map[string]any](t, raw)
			id := testutil.RequireType[string](t, row["id"])
			if seen[id] {
				t.Fatalf("cursor paging returned duplicate profile %s", id)
			}
			seen[id] = true
			pagedIDs = append(pagedIDs, id)
			_, ok := row["current_config"].(map[string]any)
			require.True(t, ok, "paged profile missing embedded current_config: %+v", row)
			ts, err := time.Parse(time.RFC3339Nano, testutil.RequireType[string](t, row["created_at"]))
			require.NoError(t, err, "parse profile created_at")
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
			t.Fatalf("profile %d created_at %s newer than predecessor %s; want newest-first", i, pagedCreatedAt[i],
				pagedCreatedAt[i-1])
		}
	}

	requestJSONWithHeaders(t, handler, http.MethodGet, profilesPath+"?cursor=not-a-valid-cursor", "", "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, profilesPath+"?limit=0", "", "", http.StatusBadRequest,
		authHeaders(project.AdminToken))

	otherProjectCreated := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/projects", `{"name":"List Profiles Other Project"}`,
		"idem-list-profiles-other-project", http.StatusCreated, authHeaders(project.AdminToken))
	otherProjectID := testutil.RequireType[string](t, otherProjectCreated["id"])
	otherProjectPath := "/api/v1/orgs/" + project.OrgID + "/projects/" + otherProjectID
	otherList := requestJSONWithHeaders(t, handler, http.MethodGet, otherProjectPath+"/agent-profiles", "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	require.Len(t, testutil.RequireType[[]any](t, otherList["data"]), 0, "expected sibling project to have no profiles")
	if otherList["next_cursor"] != nil {
		t.Fatalf("empty page should have null next_cursor, got %v", otherList["next_cursor"])
	}

	otherOrg := bootstrapPublicHTTPProject(t, handler, "list-profiles-other-org")
	requestJSONWithHeaders(t, handler, http.MethodGet, profilesPath, "", "", http.StatusNotFound,
		authHeaders(otherOrg.AdminToken))
}

func assertProfilesNewestFirst(t *testing.T, data []any) {
	t.Helper()
	var prev time.Time
	for i, raw := range data {
		ts, err := time.Parse(time.RFC3339Nano,
			testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, raw)["created_at"]))
		require.NoError(t, err, "parse created_at for profile %d", i)
		if i > 0 && ts.After(prev) {
			t.Fatalf("profile %d created_at %s is newer than predecessor %s; want newest-first", i, ts, prev)
		}
		prev = ts
	}
}
