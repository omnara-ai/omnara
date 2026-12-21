package agentconfig

import (
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

func TestMissingDefaultToolNamesDoesNotModifySource(t *testing.T) {
	source, _, err := parseSource(SourceFormatYAML, []byte(validAgentSource(
		"machine_sources: [{machine_pool_name: pool}]\ntools: {run_command: {enabled: false}}\n",
	)))
	require.NoError(t, err)
	names := missingDefaultToolNames(source)
	require.Len(t, names, 14, "expected 14 missing pool and retrieval tools")
	for _, name := range names {
		_, configured := source.Tools[name]
		require.False(t, configured, "returned an already configured tool: %s", name)
	}
	compiled, err := compileTools(source, CompileOptions{})
	if err != nil || len(compiled) != 15 || compiled["run_command"].Enabled {
		t.Fatalf("compile tools: %+v, %v", compiled, err)
	}
	if len(source.Tools) != 1 || *source.Tools["run_command"].Enabled {
		t.Fatal("source tools were modified")
	}
}

func TestResolvedToolsMatchRuntime(t *testing.T) {
	skillID := testMachineSourcePublicID(t, publicid.KindSkill, "preview-skill")
	for _, source := range []string{
		"",
		"memory_stores: [{name: notes, access: read_write}]\n",
		"memory_stores: [{name: notes, access: read}]\n",
		"memory_stores: [{name: notes, access: read}]\ntools: {storage_write: {enabled: false}, storage_list: {permission: {mode: always_ask}}}\n",
		"mcp: {docs: {url: https://example.com/mcp, default_enabled: false}}\n",
		"machine_sources: [{machine_name: build-box}]\n",
		"machine_sources: [{machine_pool_name: build-pool, max_machines: 0, initial_num_machines: 0}]\n",
		"skills: [" + skillID + "]\n",
		"subagents: {worker: {type: self}}\n",
		"subagents: {worker: {type: self}}\nskills: [" + skillID + "]\ntools:\n  spawn_agent: {enabled: false}\n  read_agent: {permission: {mode: always_ask}}\n",
		"machine_sources: [{machine_pool_name: build-pool}]\nskills: [" + skillID + "]\ntools:\n  run_command: {enabled: false}\n  delete_machine: {permission: {mode: always_ask}}\n  skill: {enabled: false}\n  web_search: {enabled: false}\n",
		"tools:\n  web_search: {}\n  custom_tool: {type: custom, description: Test, input_schema: {type: object}, permission: {mode: always_ask}}\n",
		"git_credentials: {integration: reviews}\n",
		"git_credentials: {integration: reviews}\ntools: {list_github_repositories: {permission: {mode: always_ask}}}\n",
	} {
		t.Run(source, func(t *testing.T) {
			opts := testMachineSourceCompileOptions(t)
			opts.ResolveMemoryStoreName = func(_ string) (uuid.UUID, error) {
				return uuid.NewSHA1(uuid.NameSpaceOID, []byte("preview-memory")), nil
			}
			opts.ResolveSkillID = func(id string) (SkillResolution, error) {
				return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: "test-skill"}, nil
			}
			opts.ResolveIntegrationName = gitCredentialsTestOptions(t).ResolveIntegrationName
			raw := []byte(validAgentSource(source))
			result, err := Compile(SourceFormatYAML, raw, opts)
			require.NoError(t, err)
			{
				contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
				require.NoError(t, err)
				entries, err := ToolsFromSource(SourceFormatYAML, []byte(result.Source), CompileOptions{})
				require.NoError(t, err)
				for _, format := range []SourceFormat{SourceFormatYAML, SourceFormatJSON} {
					previewSource := raw
					if format == SourceFormatJSON {
						previewSource, _, err = sourceJSON(SourceFormatYAML, raw)
						require.NoError(t, err)
					}
					preview, err := ToolsFromSource(format, previewSource, CompileOptions{})
					require.NoError(t, err)
					require.Equal(t, "", cmp.Diff(entries, preview), "source/compiled mismatch")
				}
				want := make(map[string]toolpermission.Selection)
				for _, tool := range contract.Tools {
					want[tool.Name] = tool.Permission
				}
				got := make(map[string]toolpermission.Selection)
				for _, entry := range entries {
					if entry.Enabled {
						got[entry.Name] = entry.Permission
					}
					if configured, exists := result.Compiled.Tools[entry.Name]; exists && configured.Enabled != entry.Enabled {
						t.Fatalf("explicit enablement lost: %s", entry.Name)
					}
				}
				require.Equal(t, "", cmp.Diff(want, got), "preview/runtime mismatch")
			}
		})
	}
}

func TestToolPreviewDrafts(t *testing.T) {
	raw := `{"instruction":"", "model":{}, "machine_sources":[{"machine_pool_name":"pool"}], "tools":{"run_command":{"enabled":false,"permission":{"mode":"always_ask"}}}}`
	entries, err := ToolsFromSource(SourceFormatJSON, []byte(raw), CompileOptions{})
	require.NoError(t, err)
	require.Equal(t, 15, len(entries), "got")
	for _, entry := range entries {
		if entry.Name == "run_command" && (entry.Enabled || entry.Permission.Mode != toolpermission.ModeAlwaysAsk) {
			t.Fatalf("lost disabled permission: %+v", entry)
		}
	}
	for _, raw := range []string{
		`{}`, `{"instruction":"", "model":{}, "mcp":{}}`,
		`{"mcp":null, "tools":null, "subagents":null, "memory_stores":null, "skills":null, "machine_sources":null}`,
	} {
		tools, err := ToolsFromSource(SourceFormatJSON, []byte(raw), CompileOptions{})
		require.NoError(t, err, "empty draft")
		require.Len(t, tools, 0, "empty draft")
	}
	for _, raw := range []string{
		`null`, `[]`, `{`, `{} {}`, `{"tools":{"run_command":{"enabled":"false"}}}`,
		`{"tools":{"not_registered":{}}}`, `{"tools":{"run_command":{"permission":{"mode":"bogus"}}}}`,
		`{"memory_stores":[{"name":"notes","access":"invalid"}]}`, `{"machine_sources":[{}]}`, `{"skills":["invalid"]}`, `{"tools":{"run_command":{"typo":true}}}`,
		`{"subagents":{"worker":{"type":"profile"}}}`, `{"subagents":{"worker":{"type":"unknown"}}}`,
	} {
		_, err := ToolsFromSource(SourceFormatJSON, []byte(raw), CompileOptions{})
		require.Error(t, err, "accepted invalid tool source: %s", raw)
	}
	_, err = ToolsFromSource(SourceFormatYAML, []byte("tools: {}\n---\ntools: {}"), CompileOptions{})
	require.Error(t, err, "accepted multiple YAML documents")
}
