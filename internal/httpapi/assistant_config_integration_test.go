//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/maintenance"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestAssistantConfigEditsAndUpgrade(t *testing.T) {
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
	providerID := testutil.RequireType[string](t, model["model_provider_config_id"])
	modelsPath := orgPath + "/model-provider-configs/" + providerID + "/models"
	other := requestJSONWithHeaders(t, handler, "POST", modelsPath,
		`{"name":"other","provider_model_slug":"other","context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":4096}`,
		"", 201, headers)
	grantedOther := requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/model-grants",
		fmt.Sprintf(`{"configured_model_id":%q}`, other["id"]), "", 201, headers)
	created := requestJSONWithHeaders(t, handler, "POST", orgPath+"/assistant-agents",
		fmt.Sprintf(`{"project_id":%q,"model_id":%q}`, project.ProjectID, model["id"]), "", 200, headers)
	agentID := testutil.RequireType[string](t, created["agent_id"])
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, agentID)
	current := func() (string, agentconfig.Compiled, int32) {
		t.Helper()
		var source string
		var compiled agentconfig.Compiled
		var version int32
		require.NoError(t, pool.QueryRow(ctx, `SELECT c.source,d.compiled_definition,a.omnara_assistant_definition_version
			FROM agents a JOIN agent_configs c ON c.id=a.current_config_id
			JOIN agent_config_definitions d ON d.id=c.definition_id WHERE a.id=$1`, agentUUID).
			Scan(&source, &compiled, &version))
		return source, compiled, version
	}

	member, memberHeaders := assistantProjectViewer(t, pool, project)
	setRole := func(role string) {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE project_memberships SET role=$3 WHERE project_id=$1
			AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`, project.ProjectUUID, member.ID, role)
		require.NoError(t, err)
	}
	save := func(source string, status int) {
		t.Helper()
		requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agents/"+agentID+"/config",
			`{"source_format":"yaml","source":`+quotedJSONString(source)+`}`, "", status, memberHeaders)
	}
	edit := func(edits ...agentconfig.Edit) map[string]any {
		t.Helper()
		data, err := json.Marshal(edits)
		require.NoError(t, err)
		body := fmt.Sprintf(`{"targets":[{"type":"agent","agent_id":%q}],"edits":%s}`, agentID, data)
		res := requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agent-configs/edit",
			body, "", http.StatusOK, memberHeaders)
		return testutil.RequireType[map[string]any](t, testutil.RequireType[[]any](t, res["data"])[0])
	}
	editSource := func(source string, edits ...agentconfig.Edit) string {
		t.Helper()
		result, err := agentconfig.ApplyEdits(agentconfig.SourceFormatYAML, source, edits)
		require.NoError(t, err)
		require.True(t, result.Changed)
		return result.Source
	}
	source, compiled, version := current()
	requested := testutil.RequireType[string](t, model["id"])
	require.Equal(t, mustPublicHTTPID(t, publicid.KindConfiguredModel, requested), compiled.Model.ConfiguredModelID)
	require.Equal(t, orglifecycle.AssistantDefinitionVersion, version)
	require.NotContains(t, compiled.Tools, "run_command")
	setRole("operator")
	save(source, http.StatusForbidden)
	setRole("developer")

	machine := requestJSONWithHeaders(t, handler, "POST", orgPath+"/machines",
		`{"display_name":"assistant-machine"}`, "", http.StatusCreated, headers)
	requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/machine-grants",
		fmt.Sprintf(`{"machine_id":%q}`, machine["id"]), "", http.StatusCreated, headers)
	result := edit(
		agentconfig.Edit{Type: "set", Path: "/model/name", Value: []byte(`"other"`)},
		agentconfig.Edit{Type: "set", Path: "/mcp/docs", Value: []byte(`{"url":"https://docs.example.com/mcp"}`)},
	)
	require.Equal(t, "updated", result["status"], result)
	source, _, _ = current()
	wantSource := editSource(source,
		agentconfig.Edit{Type: "set", Path: "/machine_sources",
			Value: []byte(`[{"machine_name":"assistant-machine","cwd":"/workspace"}]`)},
		agentconfig.Edit{Type: "set", Path: "/model/default_max_output_tokens", Value: []byte(`2048`)},
		agentconfig.Edit{Type: "set", Path: "/code_mode", Value: []byte(`{"enabled":true}`)},
	)
	save(wantSource, http.StatusOK)
	_, wantCompiled, _ := current()
	otherID := testutil.RequireType[string](t, other["id"])
	require.Equal(t, mustPublicHTTPID(t, publicid.KindConfiguredModel, otherID), wantCompiled.Model.ConfiguredModelID)
	require.Equal(t, "https://docs.example.com/mcp", wantCompiled.MCP["docs"].URL)
	require.True(t, wantCompiled.Tools["run_command"].Enabled)
	require.Equal(t, new(2048), wantCompiled.Model.DefaultMaxOutputTokens)
	require.Equal(t, &agentconfig.CodeModeCompiled{Enabled: true}, wantCompiled.CodeMode)

	for _, change := range []agentconfig.Edit{
		{Type: "set", Path: "/instruction", Value: []byte(`"different"`)},
		{Type: "set", Path: "/tools/dashboard_click/description", Value: []byte(`"different"`)},
		{Type: "remove", Path: "/tools/dashboard_point_at"},
		{Type: "set", Path: "/tools/run_command", Value: []byte(`{}`)},
		{Type: "set", Path: "/tools/lookup",
			Value: []byte(`{"type":"custom","description":"Look up a record","input_schema":{"type":"object"}}`)},
	} {
		result := edit(change)
		require.Equal(t, "failed", result["status"], change.Path)
		require.Equal(t, "conflict", result["code"], change.Path)
		save(editSource(wantSource, change), http.StatusConflict)
	}

	oldSource := editSource(wantSource,
		agentconfig.Edit{Type: "set", Path: "/instruction", Value: []byte(`"Prior instruction"`)},
		agentconfig.Edit{Type: "remove", Path: "/tools/dashboard_click"},
		agentconfig.Edit{Type: "set", Path: "/tools/web_search", Value: []byte(`{}`)},
	)
	old := createPublicHTTPAgentConfig(t, handler, project, "", "yaml", oldSource, project.AdminToken, http.StatusCreated)
	_, err := pool.Exec(ctx, `UPDATE agents SET omnara_assistant_definition_version=$3, current_config_id=$2 WHERE id=$1`,
		agentUUID, mustPublicHTTPID(t, publicid.KindAgentConfig, testutil.RequireType[string](t, old["id"])), version-1)
	require.NoError(t, err)
	userEdit := agentconfig.Edit{Type: "set", Path: "/model/default_max_output_tokens", Value: []byte(`3072`)}
	var previousConfigID string
	pass, err := project.Store.Organizations().UpdateAssistants(ctx, 100, uuid.Nil, func(
		ctx context.Context, orgID, projectID uuid.UUID, format agentconfig.SourceFormat, source string,
	) (executionstore.CreateAgentConfigInput, error) {
		result := edit(userEdit)
		require.Equal(t, "updated", result["status"], result)
		previousConfigID = testutil.RequireType[string](t, result["current_config_id"])
		compiled, err := agentconfigcompile.Compile(ctx, project.Store, orgID, projectID,
			agentconfig.CompileOptions{}, format, source)
		require.NoError(t, err)
		return compiled.CreateInput(projectID), nil
	})
	require.NoError(t, err)
	require.Zero(t, pass.Updated)
	pending, _, pendingVersion := current()
	require.YAMLEq(t, editSource(oldSource, userEdit), pending)
	require.Equal(t, version-1, pendingVersion)

	upgrade := func() (orglifecycle.AssistantUpdateResult, error) {
		return maintenance.UpdateAssistants(ctx, project.Store, agentconfig.CompileOptions{}, 100, uuid.Nil)
	}
	requestJSONWithHeaders(t, handler, "PUT", modelsPath+"/"+otherID,
		`{"name":"renamed"}`, "", http.StatusOK, headers)
	requestJSONWithHeaders(t, handler, "PUT", modelsPath+"/"+testutil.RequireType[string](t, model["id"]),
		`{"name":"other"}`, "", http.StatusOK, headers)
	pass, err = upgrade()
	require.NoError(t, err)
	require.EqualValues(t, 1, pass.Updated)
	upgraded, compiled, version := current()
	rename := agentconfig.Edit{Type: "set", Path: "/model/name", Value: []byte(`"renamed"`)}
	require.YAMLEq(t, editSource(wantSource, userEdit, rename), upgraded)
	wantCompiled.Model.DefaultMaxOutputTokens = new(3072)
	require.Equal(t, wantCompiled, compiled)
	require.Equal(t, orglifecycle.AssistantDefinitionVersion, version)
	staleSave := requestJSONWithHeaders(t, handler, "POST", project.ProjectPath+"/agents/"+agentID+"/config",
		fmt.Sprintf(`{"source_format":"yaml","source":%s,"expected_current_config_id":%q}`,
			quotedJSONString(oldSource), previousConfigID),
		"", http.StatusConflict, memberHeaders)
	require.Equal(t, "state_transition_conflict", staleSave["code"])

	pass, err = upgrade()
	require.NoError(t, err)
	require.Zero(t, pass.Updated)

	grant := testutil.RequireType[map[string]any](t, grantedOther["grant"])
	requestJSONWithHeaders(t, handler, "DELETE", project.ProjectPath+"/model-grants/"+
		testutil.RequireType[string](t, grant["id"]), "", "", http.StatusNoContent, headers)
	_, err = pool.Exec(ctx, `UPDATE agents SET omnara_assistant_definition_version=$2 WHERE id=$1`, agentUUID, version-1)
	require.NoError(t, err)
	pass, err = upgrade()
	require.NoError(t, err)
	require.Zero(t, pass.Updated)
	stored, compiled, storedVersion := current()
	require.Equal(t, upgraded, stored)
	require.Equal(t, wantCompiled, compiled)
	require.Equal(t, version-1, storedVersion)
	bindings, err := project.Store.Execution().ListAgentMachineBindings(ctx, project.ProjectUUID, agentUUID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Equal(t, executionstore.AgentMachineBindingStateAttached, bindings[0].State)
	machineID := testutil.RequireType[string](t, machine["id"])
	require.Equal(t, mustPublicHTTPID(t, publicid.KindMachine, machineID), bindings[0].MachineID)
	membership := requestJSONWithHeaders(t, handler, "GET", orgPath+"/members/me", "", "", http.StatusOK, headers)
	require.Equal(t, map[string]any{"agent_id": agentID, "project_id": project.ProjectID}, membership["assistant"])
}
