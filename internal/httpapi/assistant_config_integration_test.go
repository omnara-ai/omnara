//go:build integration

package httpapi

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestAssistantModelEditsAndUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "assistant-model-update")
	headers := project.adminBrowserAuthHeaders()
	grants := requestJSONWithHeaders(t, handler, "GET", project.ProjectPath+"/model-grants", "", "", 200, headers)
	granted := testutil.RequireType[map[string]any](t, testutil.RequireType[[]any](t, grants["data"])[0])
	model := testutil.RequireType[map[string]any](t, granted["model"])
	orgPath := "/api/v1/orgs/" + project.OrgID
	other := requestJSONWithHeaders(t, handler, "POST", orgPath+"/model-provider-configs/"+
		testutil.RequireType[string](t, model["model_provider_config_id"])+"/models",
		`{"name":"other","provider_model_slug":"other","context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":4096}`,
		"", 201, headers)
	requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/model-grants",
		fmt.Sprintf(`{"configured_model_id":%q}`, other["id"]), "", 201, headers)
	created := requestJSONWithHeaders(t, handler, "POST", orgPath+"/assistant-agents",
		fmt.Sprintf(`{"project_id":%q,"model_id":%q}`, project.ProjectID, model["id"]), "", 200, headers)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, agentID)
	current := func() (string, uuid.UUID, int32) {
		t.Helper()
		var source string
		var modelID uuid.UUID
		var version int32
		require.NoError(t, pool.QueryRow(ctx, `SELECT c.source,d.configured_model_id,a.omnara_assistant_definition_version
			FROM agents a JOIN agent_configs c ON c.id=a.current_config_id
			JOIN agent_config_definitions d ON d.id=c.definition_id WHERE a.id=$1`, agentUUID).
			Scan(&source, &modelID, &version))
		return source, modelID, version
	}
	fieldEdit := func(path, value string) map[string]any {
		t.Helper()
		body := fmt.Sprintf(`{"targets":[{"type":"agent","agent_id":%q}],
 "edits":[{"type":"set","path":%q,"value":%s}]}`, agentID, path, value)
		return editAgentConfigs(t, handler, project, body, "", http.StatusOK)[0]
	}
	source, originalModel, _ := current()
	operator, operatorHeaders := assistantProjectViewer(t, pool, project)
	_, err := pool.Exec(ctx, `UPDATE project_memberships SET role='operator'
 WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		project.ProjectUUID, operator.ID)
	require.NoError(t, err)
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents/"+agentID+"/config",
		`{"source_format":"yaml","source":`+quotedJSONString(source)+`}`, "", http.StatusForbidden, operatorHeaders)
	otherModel := mustPublicHTTPID(t, publicid.KindConfiguredModel, testutil.RequireType[string](t, other["id"]))
	require.Equal(t, "updated", fieldEdit("/model/name", `"other"`)["status"])
	_, selected, _ := current()
	require.Equal(t, otherModel, selected)
	full := func(source string, status int) {
		t.Helper()
		requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agents/"+agentID+"/config",
			`{"source_format":"yaml","source":`+quotedJSONString(source)+`}`, "", status, headers)
	}
	full(source, http.StatusOK)
	_, selected, _ = current()
	require.Equal(t, originalModel, selected)
	for _, edit := range []agentconfig.Edit{
		{Type: "set", Path: "/instruction", Value: []byte(`"different"`)},
		{Type: "set", Path: "/tools/dashboard_click/description", Value: []byte(`"different"`)},
		{Type: "set", Path: "/model/cache_retention", Value: []byte(`"short"`)},
	} {
		require.Equal(t, "failed", fieldEdit(edit.Path, string(edit.Value))["status"], edit.Path)
		edited, err := agentconfig.ApplyEdits(agentconfig.SourceFormatYAML, source, []agentconfig.Edit{edit})
		require.NoError(t, err)
		full(edited.Source, http.StatusConflict)
	}
	secret := requestJSONWithHeaders(t, handler, "POST", orgPath+"/secrets",
		fmt.Sprintf(`{"owner":{"kind":"project","project_id":%q},"name":"legacy-assistant-key",
 "material":{"kind":"generic","value":"fixture-key"}}`, project.ProjectID),
		"", http.StatusCreated, headers)
	secretID := testutil.RequireType[string](t, secret["id"])
	old := createPublicHTTPAgentConfig(t, handler, project, "", "yaml", fmt.Sprintf(`instruction: Earlier release
model: {provider_config: openai-prod, name: other}
mcp:
  omnara:
    url: https://api.example.com/mcp
    auth: {type: bearer, secret_id: %s}
    deferred: true
    permission: {mode: always_allow}
`, secretID), project.AdminToken, http.StatusCreated)
	_, err = pool.Exec(ctx, `UPDATE agents SET omnara_assistant_definition_version=1, current_config_id=$2 WHERE id=$1`,
		agentUUID, mustPublicHTTPID(t, publicid.KindAgentConfig, testutil.RequireType[string](t, old["id"])))
	require.NoError(t, err)
	panel := func() map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, "GET", orgPath+"/me/agent-panel", "", "", http.StatusOK, headers)
	}
	require.Equal(t, map[string]any{"state": "unavailable"}, panel())
	pass, err := project.Store.Organizations().UpdateAssistants(ctx, 100, uuid.Nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, pass.Updated)
	upgraded, selected, version := current()
	require.Equal(t, otherModel, selected)
	require.Equal(t, orglifecycle.AssistantDefinitionVersion, version)
	ready := panel()
	require.Equal(t, "ready", ready["state"])
	require.Equal(t, agentID, testutil.RequireType[map[string]any](t, ready["selection"])["agent_id"])
	var mcpPresent bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT d.compiled_definition ? 'mcp' FROM agents a
		JOIN agent_configs c ON c.id=a.current_config_id JOIN agent_config_definitions d ON d.id=c.definition_id
		WHERE a.id=$1`, agentUUID).Scan(&mcpPresent))
	require.False(t, mcpPresent)
	require.NotContains(t, upgraded, secretID)
	want, err := agentconfig.ApplyEdits(agentconfig.SourceFormatYAML, source, []agentconfig.Edit{
		{Type: "set", Path: "/model/name", Value: []byte(`"other"`)},
	})
	require.NoError(t, err)
	require.YAMLEq(t, want.Source, upgraded)
	pass, err = project.Store.Organizations().UpdateAssistants(ctx, 100, uuid.Nil)
	require.NoError(t, err)
	require.Zero(t, pass.Updated)
}
