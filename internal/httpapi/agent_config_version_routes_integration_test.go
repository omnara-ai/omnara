//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func versionTestYAML(instruction string) string {
	return "instruction: " + instruction + "\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n"
}

func TestAgentProfileVersionRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler := newIntegrationServer(openIntegrationDB(t, ctx))
	project := bootstrapPublicHTTPProject(t, handler, "profile-versions")
	headers := authHeaders(project.AdminToken)

	createConfig := func(instruction string) string {
		config := createPublicHTTPAgentConfig(t, handler, project, "profile-versions", "yaml",
			versionTestYAML(instruction), project.AdminToken, http.StatusCreated)
		return testutil.RequireType[string](t, config["id"])
	}
	first := createConfig("Version one.")
	second := createConfig("Version two.")
	profile := createPublicHTTPAgentProfile(t, handler, project, "profile-versions", "Versioned", first,
		project.AdminToken, http.StatusCreated)
	profilePath := project.ProjectPath + "/agent-profiles/" + testutil.RequireType[string](t, profile["id"])
	requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/config",
		`{"config":"`+second+`","expected_current_config_id":"`+first+`"}`, "", http.StatusOK, headers)

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions", "", "", http.StatusOK,
		headers)
	require.Nil(t, listed["next_cursor"], "two versions fit on one page")
	versions := testutil.RequireType[[]any](t, listed["data"])
	require.Len(t, versions, 2)
	newest := testutil.RequireType[map[string]any](t, versions[0])
	oldest := testutil.RequireType[map[string]any](t, versions[1])
	require.EqualValues(t, 2, newest["generation"])
	require.Equal(t, second, newest["config_id"])
	require.Equal(t, "retarget", newest["reason"])
	require.Equal(t, true, newest["current"])
	require.Equal(t, profile["id"], newest["agent_profile_id"])
	require.EqualValues(t, 1, oldest["generation"])
	require.Equal(t, first, oldest["config_id"])
	require.Equal(t, "create", oldest["reason"])
	require.Equal(t, false, oldest["current"])
	oldestConfig := testutil.RequireType[map[string]any](t, oldest["config"])
	require.Equal(t, versionTestYAML("Version one."), oldestConfig["source"])
	require.NotContains(t, oldestConfig, "compiled_definition", "list items carry config summaries")

	detail := requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions/1", "", "", http.StatusOK,
		headers)
	require.EqualValues(t, 1, detail["generation"])
	require.Equal(t, false, detail["current"])
	compiled := testutil.RequireType[map[string]any](t,
		testutil.RequireType[map[string]any](t, detail["config"])["compiled_definition"])
	require.Equal(t, "Version one.", compiled["instruction"])
	requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions/9", "", "", http.StatusNotFound,
		headers)

	// A stale expected config conflicts instead of silently overwriting a newer edit.
	requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/versions/1/restore",
		`{"expected_current_config_id":"`+first+`"}`, "", http.StatusConflict, headers)
	requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/versions/9/restore",
		`{"expected_current_config_id":"`+second+`"}`, "", http.StatusNotFound, headers)
	restored := requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/versions/1/restore",
		`{"expected_current_config_id":"`+second+`"}`, "idem-restore-v1", http.StatusOK, headers)
	require.Equal(t, first, restored["current_config_id"])
	require.EqualValues(t, 3, restored["current_generation"])
	replayed := requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/versions/1/restore",
		`{"expected_current_config_id":"`+second+`"}`, "idem-restore-v1", http.StatusOK, headers)
	require.EqualValues(t, 3, replayed["current_generation"], "an idempotent replay adds no version")
	unchanged := requestJSONWithHeaders(t, handler, http.MethodPost, profilePath+"/versions/1/restore",
		`{"expected_current_config_id":"`+first+`"}`, "", http.StatusOK, headers)
	require.EqualValues(t, 3, unchanged["current_generation"], "restoring the current config is a no-op")

	page := requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions?limit=2", "", "",
		http.StatusOK, headers)
	pageVersions := testutil.RequireType[[]any](t, page["data"])
	require.Len(t, pageVersions, 2)
	restoreVersion := testutil.RequireType[map[string]any](t, pageVersions[0])
	require.EqualValues(t, 3, restoreVersion["generation"])
	require.Equal(t, "restore", restoreVersion["reason"])
	require.Equal(t, true, restoreVersion["current"])
	cursor := testutil.RequireType[string](t, page["next_cursor"])
	rest := requestJSONWithHeaders(t, handler, http.MethodGet,
		profilePath+"/versions?limit=2&cursor="+url.QueryEscape(cursor), "", "", http.StatusOK, headers)
	require.Nil(t, rest["next_cursor"])
	restVersions := testutil.RequireType[[]any](t, rest["data"])
	require.Len(t, restVersions, 1)
	require.EqualValues(t, 1, testutil.RequireType[map[string]any](t, restVersions[0])["generation"])

	otherProfile := createPublicHTTPAgentProfile(t, handler, project, "profile-versions-other", "Other", first,
		project.AdminToken, http.StatusCreated)
	otherPath := project.ProjectPath + "/agent-profiles/" + testutil.RequireType[string](t, otherProfile["id"])
	requestJSONWithHeaders(t, handler, http.MethodGet, otherPath+"/versions?cursor="+url.QueryEscape(cursor), "",
		"", http.StatusBadRequest, headers)

	requestJSONWithHeaders(t, handler, http.MethodDelete, profilePath, "", "", http.StatusNoContent, headers)
	requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions", "", "", http.StatusNotFound,
		headers)
	requestJSONWithHeaders(t, handler, http.MethodGet, profilePath+"/versions/1", "", "", http.StatusNotFound,
		headers)
}

func TestAgentConfigVersionsRoute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler := newIntegrationServer(openIntegrationDB(t, ctx))
	project := bootstrapPublicHTTPProject(t, handler, "agent-config-versions")
	headers := authHeaders(project.AdminToken)

	launched := launchPublicHTTPAgent(t, handler, project, "agent-config-versions", project.AdminToken,
		http.StatusCreated)
	agent := testutil.RequireType[map[string]any](t, launched["agent"])
	agentPath := project.ProjectPath + "/agents/" + testutil.RequireType[string](t, agent["id"])
	launchConfigID := testutil.RequireType[string](t, agent["current_config_id"])

	initial := requestJSONWithHeaders(t, handler, http.MethodGet, agentPath+"/config-versions", "", "",
		http.StatusOK, headers)
	initialVersions := testutil.RequireType[[]any](t, initial["data"])
	require.Len(t, initialVersions, 1)
	launchVersion := testutil.RequireType[map[string]any](t, initialVersions[0])
	require.EqualValues(t, 1, launchVersion["version"])
	require.Equal(t, launchConfigID, launchVersion["config_id"])
	require.Equal(t, "launch", launchVersion["reason"])
	require.Equal(t, true, launchVersion["current"])

	changed := requestJSONWithHeaders(t, handler, http.MethodPost, agentPath+"/config",
		`{"source_format":"yaml","source":`+quotedJSONString(versionTestYAML("Changed."))+
			`,"expected_current_config_id":"`+launchConfigID+`"}`,
		"", http.StatusOK, headers)
	changedConfigID := testutil.RequireType[string](t,
		testutil.RequireType[map[string]any](t, changed["agent_config"])["id"])

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, agentPath+"/config-versions?limit=1", "", "",
		http.StatusOK, headers)
	versions := testutil.RequireType[[]any](t, listed["data"])
	require.Len(t, versions, 1)
	newest := testutil.RequireType[map[string]any](t, versions[0])
	require.EqualValues(t, 2, newest["version"])
	require.Equal(t, changedConfigID, newest["config_id"])
	require.Equal(t, "api", newest["reason"])
	require.Equal(t, true, newest["current"])
	require.NotEmpty(t, newest["actor_id"], "an account's config change records its actor")
	require.Greater(t, testutil.RequireType[float64](t, newest["sequence"]),
		testutil.RequireType[float64](t, launchVersion["sequence"]))
	require.Equal(t, versionTestYAML("Changed."),
		testutil.RequireType[map[string]any](t, newest["config"])["source"])

	cursor := testutil.RequireType[string](t, listed["next_cursor"])
	older := requestJSONWithHeaders(t, handler, http.MethodGet,
		agentPath+"/config-versions?limit=1&cursor="+url.QueryEscape(cursor), "", "", http.StatusOK, headers)
	require.Nil(t, older["next_cursor"])
	olderVersions := testutil.RequireType[[]any](t, older["data"])
	require.Len(t, olderVersions, 1)
	previous := testutil.RequireType[map[string]any](t, olderVersions[0])
	require.EqualValues(t, 1, previous["version"])
	require.Equal(t, false, previous["current"])
	require.Equal(t, launchConfigID, previous["config_id"])
}
