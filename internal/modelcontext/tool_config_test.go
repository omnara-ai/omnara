package modelcontext

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestToolConfigRemainsHostOnly(t *testing.T) {
	catalog, err := toolcatalog.Default()
	require.NoError(t, err)
	entry, ok := catalog.Lookup(toolcatalog.ToolNameMessageAgent)
	require.True(t, ok)
	config := json.RawMessage(`{"agent_ids":["agt_aaaaaaaaaaaaaaaaaaaaaaaaae"]}`)
	contract := agentconfig.RuntimeContract{Tools: []agentconfig.RuntimeTool{{
		Name: entry.Name, Type: toolcatalog.ToolTypeBuiltIn, Permission: entry.DefaultPermission,
		InputSchema: entry.InputSchema, Config: config,
	}}}
	specs, err := RuntimeContractToolSpecs(t.Context(), &fakeContextStore{}, uuid.New(), uuid.New(), contract, time.Now())
	require.NoError(t, err)
	require.Len(t, specs, 1)
	require.JSONEq(t, string(config), string(specs[0].Config))
	encoded, err := json.Marshal(specs)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "agt_aaaaaaaaaaaaaaaaaaaaaaaaae")
	require.NotContains(t, string(encoded), "agent_ids")
}

func TestCustomOverridesKeepTheirModelContract(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"ticket":{"type":"integer"}}}`)
	contract := agentconfig.RuntimeContract{
		CodeMode: &agentconfig.CodeModeCompiled{Enabled: true}, GitCredentials: &agentconfig.GitCredentialsCompiled{},
		Subagents: map[string]agentconfig.SubagentCompiled{"worker": {Type: "self"}},
	}
	for _, name := range []string{"web_search", "spawn_agent", "run_command",
		"write_process", "read_process", "stop_process", "watch_process"} {
		contract.Tools = append(contract.Tools, agentconfig.RuntimeTool{Type: toolcatalog.ToolTypeCustom, Name: name,
			Description: "External", InputSchema: schema, CodeMode: true})
	}
	specs, err := RuntimeContractToolSpecs(t.Context(), &fakeContextStore{}, uuid.New(), uuid.New(), contract, time.Now())
	require.NoError(t, err)
	require.Len(t, specs, len(contract.Tools))
	for _, spec := range specs {
		require.Equal(t, toolcatalog.ToolTypeCustom, spec.Type)
		require.Equal(t, "External", spec.Description)
		require.JSONEq(t, string(schema), string(spec.InputSchema))
	}
	require.Empty(t, capabilityGuidance(specs, contract))
}
