package agentconfig

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestConfiguredAgentIDSchemaMatchesPublicIDs(t *testing.T) {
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
				raw := validAgentSource(fmt.Sprintf("agents: {%s: [%s]}", field, candidate))
				_, decoded := publicid.Decode(kind, candidate)
				_, validated := ParseSource(SourceFormatYAML, []byte(raw))
				require.Equal(t, decoded == nil, validated == nil, candidate)
			}
		}
	}
}

func TestAgentToolsIncludeDirectSubagentsWithAnExplicitProjectRecipient(t *testing.T) {
	source := validAgentSource("agents: {agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaae]}")
	result, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err)
	contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
	require.NoError(t, err)

	parent, child := uuid.New(), uuid.New()
	for _, name := range []string{"list_agents", "read_agent", "send_agent_message"} {
		policy, err := ResolveAgentToolPolicy(contract, contract, name, uuid.Nil)
		require.NoError(t, err, name)
		require.True(t, policy.Allows(parent, child, parent, uuid.Nil), name)
	}
}

func TestAgentAccessSuppliesMissingActions(t *testing.T) {
	for _, scope := range []struct {
		source string
		peers  bool
	}{
		{"{}", false}, {"{all_project_agents: true}", true},
		{"{agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaae]}", true},
		{"{agent_profile_ids: [aprf_aaaaaaaaaaaaaaaaaaaaaaaaae]}", true},
	} {
		for _, templates := range []bool{false, true} {
			source := "agents: " + scope.source
			if templates {
				source += "\nsubagents: {helper: {type: self}}"
			}
			src := []byte(validAgentSource(source))
			result, err := Compile(SourceFormatYAML, src, CompileOptions{})
			require.NoError(t, err)
			preview, err := ToolsFromSource(SourceFormatYAML, src, CompileOptions{})
			require.NoError(t, err)
			for _, name := range toolcatalog.SubagentToolNames() {
				want := scope.peers || templates
				if name == "spawn_agent" || name == "stop_agent" {
					want = templates
				}
				_, compiled := result.Compiled.Tools[name]
				require.Equal(t, want, compiled, name)
				enabled := slices.ContainsFunc(preview, func(tool ResolvedTool) bool { return tool.Name == name && tool.Enabled })
				require.Equal(t, want, enabled, name)
			}
		}
	}
	src := validAgentSource(`agents: {all_project_agents: true}
tools:
  list_agents: {enabled: false}
  read_agent: {type: custom, description: External, input_schema: {type: object}}
  send_agent_message: {permission: {mode: always_ask}}`)
	result, err := Compile(SourceFormatYAML, []byte(src), CompileOptions{})
	require.NoError(t, err)
	require.False(t, result.Compiled.Tools["list_agents"].Enabled)
	require.Equal(t, toolcatalog.ToolTypeCustom, result.Compiled.Tools["read_agent"].Type)
	require.Equal(t, toolpermission.ModeAlwaysAsk, result.Compiled.Tools["send_agent_message"].Permission.Mode)
}

func TestAgentToolTargetsRequireOriginalAndCurrentAccess(t *testing.T) {
	caller, a, b, profile := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	makeContract := func(agents AgentAccess[uuid.UUID]) RuntimeContract {
		return RuntimeContract{Agents: agents, Tools: []RuntimeTool{{
			Name: "send_agent_message", Type: toolcatalog.ToolTypeBuiltIn,
			Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow),
		}}}
	}
	original := makeContract(AgentAccess[uuid.UUID]{AgentIDs: []uuid.UUID{a, b}})
	current := makeContract(AgentAccess[uuid.UUID]{AgentIDs: []uuid.UUID{b}, AgentProfileIDs: []uuid.UUID{profile}})
	for _, order := range [][2]RuntimeContract{{original, current}, {current, original}} {
		policy, err := ResolveAgentToolPolicy(order[0], order[1], "send_agent_message", uuid.Nil)
		require.NoError(t, err)
		require.True(t, policy.Allows(caller, a, uuid.Nil, profile))
		require.True(t, policy.Allows(caller, b, uuid.Nil, uuid.Nil))
		require.True(t, policy.Allows(caller, uuid.New(), caller, uuid.Nil))
		require.False(t, policy.Allows(caller, a, b, profile))
		require.False(t, policy.Allows(caller, a, uuid.Nil, uuid.Nil))
		require.False(t, policy.Allows(caller, uuid.New(), uuid.Nil, profile))
	}
	_, err := ResolveAgentToolPolicy(original, RuntimeContract{}, "send_agent_message", uuid.Nil)
	require.Error(t, err)
	current.Tools[0].Permission = toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	_, err = ResolveAgentToolPolicy(original, current, "send_agent_message", uuid.Nil)
	require.ErrorContains(t, err, "permissions changed")
}

func TestOrdinaryToolNamesAllowExplicitCustomDefinitions(t *testing.T) {
	for _, name := range []string{"run_command", "web_search", "skill", "spawn_agent", "storage_read", "list_agents",
		"set_interaction_handler", "get_current_time", "send_agent_message", "read_agent"} {
		for _, enabled := range []bool{true, false} {
			src := validAgentSource(fmt.Sprintf(
				"tools:\n  %s: {type: custom, enabled: %t, description: External, "+
					"input_schema: {type: object}}", name, enabled,
			))
			result, err := Compile(SourceFormatYAML, []byte(src), CompileOptions{})
			require.NoError(t, err)
			require.Equal(t, toolcatalog.ToolTypeCustom, result.Compiled.Tools[name].Type)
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
				require.JSONEq(t, `{"type":"object"}`, string(tool.InputSchema))
			}
		}
	}
}
