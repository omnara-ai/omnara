package agentconfig

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestRuntimeDoesNotAddSourceDefaultTools(t *testing.T) {
	for _, test := range []struct {
		name     string
		compiled Compiled
		want     int
	}{
		{"no runtime skill defaults", Compiled{Skills: []SkillCompiled{{ID: uuid.New()}}}, 0},
		{"no runtime subagent defaults", Compiled{
			Skills:    []SkillCompiled{{ID: uuid.New()}},
			Subagents: map[string]SubagentCompiled{"worker": {Type: SubagentTypeSelf}},
		}, 0},
		{"disabled skill", Compiled{
			Skills: []SkillCompiled{{ID: uuid.New()}},
			Tools: map[string]ToolCompiled{"skill": {
				Enabled: false,
				Permission: toolpermission.Selection{
					Mode: toolpermission.ModeAlwaysAllow, Parameters: json.RawMessage(`{}`),
				},
			}},
		}, 0},
		{"no runtime machine defaults", Compiled{MachineSources: []MachineSourceCompiled{{MachinePoolID: uuid.New()}}}, 0},
		{"no runtime retrieval defaults", Compiled{Tools: map[string]ToolCompiled{"web_fetch": {
			Enabled:    true,
			Permission: toolpermission.Selection{Mode: toolpermission.ModeAlwaysAllow, Parameters: json.RawMessage(`{}`)},
		}}}, 1},
		{"no runtime tool_search default", Compiled{Tools: map[string]ToolCompiled{"web_fetch": {
			Enabled:    true,
			Deferred:   true,
			Permission: toolpermission.Selection{Mode: toolpermission.ModeAlwaysAllow, Parameters: json.RawMessage(`{}`)},
		}}}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := EncodeCompiled(test.compiled)
			require.NoError(t, err)
			contract, err := RuntimeContractFromCompiled(encoded.CanonicalJSON, encoded.Hash)
			require.NoError(t, err, "runtime tools")
			require.Len(t, contract.Tools, test.want, "runtime tools")
		})
	}
}

func TestMachineAndPoolIdentitiesAreDistinct(t *testing.T) {
	id := uuid.New()
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: byo
  - machine_pool_name: pool
`)), CompileOptions{
		ResolveMachineName:     func(string) (uuid.UUID, error) { return id, nil },
		ResolveMachinePoolName: func(string) (uuid.UUID, error) { return id, nil },
	})
	require.NoError(t, err)
}

func TestCompilePreservesSourceWithDefaultTools(t *testing.T) {
	for _, format := range []SourceFormat{SourceFormatYAML, SourceFormatJSON} {
		source := []byte(validAgentSource("machine_sources: [{machine_pool_name: build-pool}]\n" +
			"tools: {run_command: {enabled: false, permission: {mode: always_ask}}}\n"))
		if format == SourceFormatJSON {
			var err error
			source, _, err = sourceJSON(SourceFormatYAML, source)
			require.NoError(t, err)
		}
		result, err := Compile(format, source, testMachineSourceCompileOptions(t))
		require.NoError(t, err)
		parsed, _, err := parseSource(format, []byte(result.Source))
		require.NoError(t, err)
		if result.Source != string(source) || len(parsed.Tools) != 1 || len(result.Compiled.Tools) != 15 {
			t.Fatalf("source changed or compiled defaults missing: %s", result.Source)
		}
		if *parsed.Tools["run_command"].Enabled || parsed.Tools["run_command"].Permission.Mode != "always_ask" {
			t.Fatal("explicit override lost")
		}
	}
}
