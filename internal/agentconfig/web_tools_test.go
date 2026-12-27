package agentconfig

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestDefaultCatalogWebToolSchemas(t *testing.T) {
	catalog, err := toolcatalog.Default()
	require.NoError(t, err, "default tool catalog")
	search, ok := catalog.Lookup("web_search")
	require.True(t, ok, "web_search catalog entry missing")
	require.Equal(t, toolpermission.ModeAlwaysAllow, search.DefaultPermission.Mode, "web_search default permission")
	assertObjectSchema(t, "web_search", search.InputSchema, []string{"query"},
		[]string{"query", "num_results", "recency", "domains"})

	fetch, ok := catalog.Lookup("web_fetch")
	require.True(t, ok, "web_fetch catalog entry missing")
	require.Equal(t, toolpermission.ModeAlwaysAllow, fetch.DefaultPermission.Mode, "web_fetch default permission")
	assertObjectSchema(t, "web_fetch", fetch.InputSchema, []string{"url"}, []string{"url", "format", "timeout_seconds"})
}

func assertObjectSchema(t *testing.T, name string, raw json.RawMessage, required []string, properties []string) {
	t.Helper()
	var schema struct {
		Type                 string                     `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties bool                       `json:"additionalProperties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema), "%s schema decode", name)
	require.Equal(t, "object", schema.Type, "%s schema must be a closed object: %s", name, raw)
	require.False(t, schema.AdditionalProperties, "%s schema must be a closed object: %s", name, raw)
	require.Len(t, schema.Required, len(required), "%s want %v", name, required)
	for index, field := range required {
		require.Equal(t, field, schema.Required[index], "%s required = %v, want %v", name, schema.Required, required)
	}
	require.Len(t, schema.Properties, len(properties), "%s (%s)", name, raw)
	for _, field := range properties {
		_, ok := schema.Properties[field]
		require.True(t, ok, "%s schema missing property %q", name, field)
	}
}

func TestCompileAgentConfigWithWebTools(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  web_search: {}
  web_fetch: {}
`)), CompileOptions{})
	require.NoError(t, err, "compile web tools")
	contract, err := RuntimeContractFromCompiled(json.RawMessage(compiled.CanonicalJSON), compiled.Hash)
	require.NoError(t, err, "runtime contract")
	byName := map[string]RuntimeTool{}
	for _, tool := range contract.Tools {
		byName[tool.Name] = tool
	}
	search, ok := byName["web_search"]
	require.True(t, ok, "web_search runtime tool = %+v", search)
	require.Equal(t, toolcatalog.ToolTypeBuiltIn, search.Type, "web_search runtime tool = %+v", search)
	require.Equal(t, toolpermission.ModeAlwaysAllow, search.Permission.Mode, "web_search runtime tool = %+v", search)
	fetch, ok := byName["web_fetch"]
	require.True(t, ok, "web_fetch runtime tool = %+v", fetch)
	require.Equal(t, toolcatalog.ToolTypeBuiltIn, fetch.Type, "web_fetch runtime tool = %+v", fetch)
	require.Equal(t, toolpermission.ModeAlwaysAllow, fetch.Permission.Mode, "web_fetch runtime tool = %+v", fetch)
	require.NotEqual(t, 0, len(search.InputSchema), "web tool runtime contracts must carry the registry input schemas")
	require.NotEqual(t, 0, len(fetch.InputSchema), "web tool runtime contracts must carry the registry input schemas")
}
