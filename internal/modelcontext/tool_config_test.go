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
