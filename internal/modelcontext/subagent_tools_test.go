package modelcontext

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func TestSpawnAgentToolSpecInjectsKeys(t *testing.T) {
	catalog, err := toolcatalog.Default()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := catalog.Lookup(toolcatalog.ToolNameSpawnAgent)
	contract := agentconfig.RuntimeContract{
		Subagents: map[string]agentconfig.SubagentCompiled{
			"researcher": {Type: agentconfig.SubagentTypeProfile, Description: "Investigate."},
			"fork":       {Type: agentconfig.SubagentTypeSelf},
		},
	}
	description, schema, err := spawnAgentToolSpec(entry.Description, entry.InputSchema, contract)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Properties struct {
			Agent struct {
				Enum []string `json:"enum"`
			} `json:"agent"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schema, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(decoded.Properties.Agent.Enum, ","); got != "fork,researcher" {
		t.Fatalf("enum = %q", got)
	}
	if !strings.Contains(description, "researcher (profile): Investigate.") ||
		!strings.Contains(description, "fork (self)") {
		t.Fatalf("description = %q", description)
	}
}

func TestAgentToolDescriptionsReflectAvailableRelationships(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		own, templates, peers bool
	}{
		{"children", true, true, false}, {"peers", false, true, true}, {"both", true, true, true},
		{"no targets", false, false, false}, {"no templates", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contract := agentconfig.RuntimeContract{
				Agents: agentconfig.AgentAccess[uuid.UUID]{IncludeOwnSubagents: &tc.own, AllProjectAgents: tc.peers}}
			if tc.templates {
				contract.Subagents = map[string]agentconfig.SubagentCompiled{"worker": {Type: agentconfig.SubagentTypeSelf}}
			}
			for _, name := range []string{"list_agents", "read_agent", "send_agent_message"} {
				contract.Tools = append(contract.Tools, agentconfig.RuntimeTool{
					Name: name, Type: toolcatalog.ToolTypeBuiltIn, Deferred: true})
			}
			store := &fakeContextStore{}
			specs, err := RuntimeContractToolSpecs(t.Context(), store, uuid.Nil, uuid.Nil, contract, time.Time{})
			require.NoError(t, err)
			for _, spec := range specs {
				got, ok, err := RuntimeContractToolSpec(
					t.Context(), store, uuid.Nil, uuid.Nil, contract, time.Time{}, spec.Name)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, spec, got)
				description := strings.ToLower(spec.Description)
				require.Equal(t, tc.own && tc.templates, strings.Contains(description, "direct subagents"))
				require.Equal(t, tc.peers, strings.Contains(description, "peer"))
			}
			contract.Tools[2] = agentconfig.RuntimeTool{
				Name: "send_agent_message", Type: toolcatalog.ToolTypeCustom, Description: "Deliver an external notification."}
			custom, ok, err := RuntimeContractToolSpec(
				t.Context(), store, uuid.Nil, uuid.Nil, contract, time.Time{}, "send_agent_message")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, contract.Tools[2].Description, custom.Description)
		})
	}
}
