//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestResolveAgentConfigTools(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, context.Background())
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "resolve-tools")
	other := bootstrapPublicHTTPProject(t, handler, "resolve-tools-other")
	request := func(body map[string]any, token string, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		return requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agent-configs/tools",
			string(raw), "", status, authHeaders(token))
	}
	yaml := "machine_sources: [{machine_pool_name: not-created-yet}]\n" +
		"subagents: {worker: {type: profile, profile: not-created-yet}}\n" +
		"tools: {run_command: {type: custom, description: External, " +
		"input_schema: {type: object}, enabled: false, permission: {mode: always_ask}}}\n"
	jsonSource := `{"machine_sources":[{"machine_pool_name":"not-created-yet"}],` +
		`"subagents":{"worker":{"type":"profile","profile":"not-created-yet"}},` +
		`"tools":{"run_command":{"type":"custom","description":"External",` +
		`"input_schema":{"type":"object"},"enabled":false,"permission":{"mode":"always_ask"}}}}`
	preview := request(map[string]any{"source": yaml, "source_format": "yaml"}, project.AdminToken, http.StatusOK)
	for _, source := range []any{jsonSource, json.RawMessage(jsonSource)} {
		jsonPreview := request(map[string]any{"source": source, "source_format": "json"}, project.AdminToken,
			http.StatusOK)
		require.Empty(t, cmp.Diff(preview, jsonPreview))
	}
	tools := previewToolsByName(t, preview)
	require.Len(t, tools, 20, "expected 12 pool tools, 5 subagent tools, and 3 retrieval tools")
	require.NotContains(t, tools, toolcatalog.ToolNameListInteractionHandlers, "interaction tools are explicit")
	require.NotContains(t, tools, toolcatalog.ToolNameSetInteractionHandler, "interaction tools are explicit")
	for name, tool := range tools {
		if name != toolcatalog.ToolNameRunCommand {
			require.Equal(t, toolcatalog.ToolTypeBuiltIn, tool["type"], "%s type", name)
		}
	}
	runCommand, ok := tools[toolcatalog.ToolNameRunCommand]
	require.True(t, ok, "preview is missing run_command: %v", tools)
	require.Equal(t, toolcatalog.ToolTypeCustom, runCommand["type"], "run_command type")
	require.Equal(t, false, runCommand["enabled"], "run_command enabled override")
	require.Equal(t, "always_ask", testutil.RequireType[map[string]any](t, runCommand["permission"])["mode"],
		"run_command permission override")
	empty := map[string]any{
		"source":        map[string]any{"instruction": "", "model": map[string]any{}},
		"source_format": "json",
	}
	response := request(empty, project.AdminToken, http.StatusOK)
	require.Empty(t, testutil.RequireType[[]any](t, response["tools"]), "ordinary configs grant no interaction tools")
	mcp := request(map[string]any{
		"source":        json.RawMessage(`{"mcp":{"docs":{"url":"https://example.com/mcp","default_enabled":false}}}`),
		"source_format": "json",
	}, project.AdminToken, http.StatusOK)
	var mcpToolNames []string
	for _, item := range testutil.RequireType[[]any](t, mcp["tools"]) {
		tool := testutil.RequireType[map[string]any](t, item)
		mcpToolNames = append(mcpToolNames, testutil.RequireType[string](t, tool["name"]))
	}
	require.ElementsMatch(t, []string{
		toolcatalog.ToolNameStorageList, toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch,
	}, mcpToolNames)
	for _, body := range []map[string]any{
		{}, {"source": "{}"}, {"source_format": "json"},
		{"source": "tools: {run_command: {enabled: nope}}", "source_format": "yaml"},
		{"source": "{}", "source_format": "xml"},
		{"source": map[string]any{}, "source_format": "yaml"},
		{"source": []any{}, "source_format": "json"},
		{"source": map[string]any{}, "source_format": "json", "config_id": "unused"},
		{"source": map[string]any{}, "source_format": "json", "agent_id": "unused"},
	} {
		request(body, project.AdminToken, http.StatusBadRequest)
	}
	request(empty, "", http.StatusUnauthorized)
	request(empty, other.AdminToken, http.StatusNotFound)
}

func TestResolveAgentConfigToolsWithIntegration(t *testing.T) {
	t.Parallel()
	handler := newIntegrationServer(openIntegrationDB(t, t.Context()))
	project := bootstrapPublicHTTPProject(t, handler, "preview-integration")
	integration := createSlackHTTPIntegration(t, t.Context(), project, "A123", "T123", "Support")
	name := "int__" + integration.Name + "__read"
	entry := map[string]any{}
	source := map[string]any{"tools": map[string]any{name: entry}}
	preview := func(scope publicHTTPProject, status int) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, http.MethodPost, scope.ProjectPath+"/agent-configs/tools",
			integrationHTTPJSON(t, map[string]any{"source_format": "json", "source": integrationHTTPJSON(t, source)}),
			"", status, authHeaders(scope.AdminToken))
	}
	tools := previewToolsByName(t, preview(project, http.StatusOK))
	require.Equal(t, true, tools[name]["enabled"])
	require.NotContains(t, tools, "int__"+integration.Name+"__post_message")
	entry["enabled"] = false
	entry["permission"] = map[string]any{"mode": "always_deny"}
	tools = previewToolsByName(t, preview(project, http.StatusOK))
	require.Equal(t, false, tools[name]["enabled"])
	require.Equal(t, "always_deny", testutil.RequireType[map[string]any](t, tools[name]["permission"])["mode"])
	other := integrationHTTPSecondProject(t, handler, project)
	rejected := preview(other, http.StatusBadRequest)
	require.Contains(t, integrationHTTPJSON(t, rejected), "/tools/"+name)
}

func previewToolsByName(t *testing.T, response map[string]any) map[string]map[string]any {
	t.Helper()
	result := map[string]map[string]any{}
	for _, item := range testutil.RequireType[[]any](t, response["tools"]) {
		tool := testutil.RequireType[map[string]any](t, item)
		name := testutil.RequireType[string](t, tool["name"])
		require.NotContains(t, result, name, "preview listed %s twice", name)
		result[name] = tool
	}
	return result
}
