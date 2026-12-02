package agentconfig

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestToolConfigurationValidation(t *testing.T) {
	id := mustToolConfigPublicID(t, uuid.New())
	opts, _ := integrationTestOptions(t)
	for _, test := range []struct {
		name, tools, failure string
	}{
		{"valid", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s]}}`, id), ""},
		{"missing", `message_agent: {}`, "tools.message_agent.config"},
		{"empty", `message_agent: {config: {agent_ids: []}}`, "tools.message_agent.config"},
		{"duplicate", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s, %s]}}`, id, id), "tools.message_agent.config"},
		{"nil id", `message_agent: {config: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaaa]}}`, "tools.message_agent.config"},
		{"noncanonical id",
			`message_agent: {config: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaaf]}}`, "tools.message_agent.config"},
		{"invalid id", `message_agent: {config: {agent_ids: [bad]}}`, "tools.message_agent.config"},
		{"unknown setting", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s], all: true}}`, id),
			"tools.message_agent.config"},
		{"unsupported", `web_fetch: {config: {}}`, "tools.web_fetch.config"},
		{"integration", `int__engineering-team__read: {config: {}}`, "tools.int__engineering-team__read.config"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := Compile(SourceFormatYAML, []byte(validAgentSource("tools:\n  "+test.tools)), opts)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"agent_ids":[%q]}`, id), string(result.Compiled.Tools["message_agent"].Config))
			contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
			require.NoError(t, err)
			ids, err := ResolveAgentToolPolicy(contract, contract, "message_agent")
			require.NoError(t, err)
			require.True(t, ids.Allows(uuid.Must(publicid.Decode(publicid.KindAgent, id)), uuid.Nil))
		})
	}
}

func TestConfiguredAgentIDSchemaMatchesPublicIDs(t *testing.T) {
	catalog, err := toolcatalog.Default()
	require.NoError(t, err)
	entry, ok := catalog.Lookup(toolcatalog.ToolNameMessageAgent)
	require.True(t, ok)
	for field, kind := range map[string]publicid.Kind{
		"agent_ids": publicid.KindAgent, "agent_profile_ids": publicid.KindAgentProfile,
	} {
		for tail := range 8 {
			id := uuid.New()
			id[15] = byte(tail)
			value, err := publicid.Encode(kind, id)
			require.NoError(t, err)
			for _, last := range "abcdefghijklmnopqrstuvwxyz234567" {
				candidate := value[:len(value)-1] + string(last)
				raw, err := json.Marshal(map[string][]string{field: {candidate}})
				require.NoError(t, err)
				_, decoded := publicid.Decode(kind, candidate)
				_, validated := compileToolConfig(raw, entry.Name, entry.ConfigSchema)
				require.Equal(t, decoded == nil, validated == nil, candidate)
			}
		}
	}
}

func TestIntegrationDefinitionOwnsItsToolConfig(t *testing.T) {
	definition, ok := toolcatalog.LookupIntegrationTool(
		integrationdefinition.SlackThread, toolcatalog.IntegrationOperationRead,
	)
	require.True(t, ok)
	name := toolcatalog.IntegrationToolName("engineering-team", definition.Operation)
	ordinary, err := definition.Prepare(name)
	require.NoError(t, err)
	definition.ConfigSchema = json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"}},"additionalProperties":false}`)
	entry, err := definition.Prepare(name)
	require.NoError(t, err)
	for _, tc := range []struct{ source, canonical json.RawMessage }{
		{nil, nil},
		{json.RawMessage(`{}`), json.RawMessage(`{}`)},
		{json.RawMessage(`{ "channel": "support" }`), json.RawMessage(`{"channel":"support"}`)},
	} {
		tool, err := compileCatalogTool(entry, AgentConfigToolSource{Config: tc.source})
		require.NoError(t, err)
		require.Equal(t, tc.canonical, tool.Config)
		runtime := runtimeCatalogTool(entry, tool, nil)
		require.Equal(t, tc.canonical, runtime.Config)
		require.JSONEq(t, string(ordinary.InputSchema), string(runtime.InputSchema))
	}
}

func TestAgentToolTargetsRequireOriginalAndCurrentAccess(t *testing.T) {
	a, b, profile := uuid.New(), uuid.New(), uuid.New()
	profileID, err := publicid.Encode(publicid.KindAgentProfile, profile)
	require.NoError(t, err)
	makeContract := func(config AgentToolConfig) RuntimeContract {
		raw, err := json.Marshal(config)
		require.NoError(t, err)
		return RuntimeContract{Tools: []RuntimeTool{{Name: "message_agent", Type: toolcatalog.ToolTypeBuiltIn, Config: raw,
			Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}}}
	}
	aID, bID := mustToolConfigPublicID(t, a), mustToolConfigPublicID(t, b)
	original := makeContract(AgentToolConfig{AgentIDs: []string{aID, bID}})
	current := makeContract(AgentToolConfig{AgentIDs: []string{bID}, AgentProfileIDs: []string{profileID}})
	for _, order := range [][2]RuntimeContract{{original, current}, {current, original}} {
		policy, err := ResolveAgentToolPolicy(order[0], order[1], "message_agent")
		require.NoError(t, err)
		require.True(t, policy.Allows(a, profile))
		require.True(t, policy.Allows(b, uuid.Nil))
		require.False(t, policy.Allows(a, uuid.Nil))
		require.False(t, policy.Allows(uuid.New(), profile))
	}
	_, err = ResolveAgentToolPolicy(original, RuntimeContract{}, "message_agent")
	require.Error(t, err)
	current.Tools[0].Permission = toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	_, err = ResolveAgentToolPolicy(original, current, "message_agent")
	require.ErrorContains(t, err, "permissions changed")
}

func mustToolConfigPublicID(t *testing.T, id uuid.UUID) string {
	t.Helper()
	value, err := publicid.Encode(publicid.KindAgent, id)
	require.NoError(t, err)
	return value
}

func TestOrdinaryToolNamesAllowExplicitCustomDefinitions(t *testing.T) {
	for _, name := range []string{"run_command", "web_search", "skill", "spawn_agent", "storage_read", "list_agents",
		"set_interaction_handler", "get_current_time", "message_agent", "read_agent_events", "list_project_agents"} {
		for _, enabled := range []bool{true, false} {
			src := validAgentSource(fmt.Sprintf(
				"tools:\n  %s: {type: custom, enabled: %t, description: External, "+
					"input_schema: {type: object}, config: {handler: external}}", name, enabled,
			))
			result, err := Compile(SourceFormatYAML, []byte(src), CompileOptions{})
			require.NoError(t, err)
			require.Equal(t, toolcatalog.ToolTypeCustom, result.Compiled.Tools[name].Type)
			require.JSONEq(t, `{"handler":"external"}`, string(result.Compiled.Tools[name].Config))
			preview, err := ToolsFromSource(SourceFormatYAML, []byte(src), CompileOptions{})
			require.NoError(t, err)
			index := slices.IndexFunc(preview, func(tool ResolvedTool) bool { return tool.Name == name })
			require.NotEqual(t, -1, index)
			require.Equal(t, toolcatalog.ToolTypeCustom, preview[index].Type)
			require.Equal(t, enabled, preview[index].Enabled)
			runtime, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
			require.NoError(t, err)
			tool, found := runtimeToolByName(runtime, name)
			require.Equal(t, enabled, found)
			if found {
				require.Equal(t, toolcatalog.ToolTypeCustom, tool.Type)
				require.Equal(t, result.Compiled.Tools[name].Config, tool.Config)
				require.JSONEq(t, `{"type":"object"}`, string(tool.InputSchema))
			}
		}
	}
}
