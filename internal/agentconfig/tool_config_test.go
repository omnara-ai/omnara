package agentconfig

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestToolConfigurationValidation(t *testing.T) {
	id := mustToolConfigPublicID(t, uuid.New())
	for _, test := range []struct {
		name, tools, failure string
	}{
		{"valid", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s]}}`, id), ""},
		{"missing", `message_agent: {}`, "tools.message_agent.config"},
		{"empty", `message_agent: {config: {agent_ids: []}}`, "tools.message_agent.config"},
		{"duplicate", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s, %s]}}`, id, id), "tools.message_agent.config"},
		{"invalid id", `message_agent: {config: {agent_ids: [bad]}}`, "tools.message_agent.config"},
		{"unknown setting", fmt.Sprintf(`message_agent: {config: {agent_ids: [%s], all: true}}`, id),
			"tools.message_agent.config"},
		{"unsupported", `web_fetch: {config: {}}`, "tools.web_fetch.config"},
		{"custom", `lookup: {type: custom, description: Lookup, input_schema: {type: object}, config: {}}`,
			"tools.lookup.config"},
		{"integration", `int__chat__read: {config: {}}`, "tools.int__chat__read.config"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := Compile(SourceFormatYAML, []byte(validAgentSource("tools:\n  "+test.tools)), CompileOptions{})
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"agent_ids":[%q]}`, id), string(result.Compiled.Tools["message_agent"].Config))
			contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
			require.NoError(t, err)
			ids, err := AgentToolTargets(contract, contract, "message_agent")
			require.NoError(t, err)
			require.Equal(t, []uuid.UUID{uuid.Must(publicid.Decode(publicid.KindAgent, id))}, ids)
		})
	}
}

func TestAbsentOptionalToolConfigStaysAbsent(t *testing.T) {
	entry := toolcatalog.Entry{Name: "optional", ConfigSchema: json.RawMessage(`{"type":"object"}`)}
	config, err := compileToolConfig(nil, entry)
	require.NoError(t, err)
	require.Nil(t, config)
	config, err = compileToolConfig(json.RawMessage(`{}`), entry)
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(config))
}

func TestAgentToolTargetsRequireOriginalAndCurrentAccess(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	makeContract := func(ids ...uuid.UUID) RuntimeContract {
		values := make([]string, len(ids))
		for i, id := range ids {
			values[i] = mustToolConfigPublicID(t, id)
		}
		raw, err := json.Marshal(AgentToolConfig{AgentIDs: values})
		require.NoError(t, err)
		return RuntimeContract{Tools: []RuntimeTool{{Name: "message_agent", Config: raw,
			Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}}}
	}
	original := makeContract(a, b)
	current := makeContract(b)
	ids, err := AgentToolTargets(original, current, "message_agent")
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{b}, ids)
	ids, err = AgentToolTargets(current, original, "message_agent")
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{b}, ids)
	_, err = AgentToolTargets(original, RuntimeContract{}, "message_agent")
	require.Error(t, err)
	current.Tools[0].Permission = toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	_, err = AgentToolTargets(original, current, "message_agent")
	require.ErrorContains(t, err, "permissions changed")
}

func mustToolConfigPublicID(t *testing.T, id uuid.UUID) string {
	t.Helper()
	value, err := publicid.Encode(publicid.KindAgent, id)
	require.NoError(t, err)
	return value
}
