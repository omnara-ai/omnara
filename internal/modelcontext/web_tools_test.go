package modelcontext

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func webToolsContract(t *testing.T) agentconfig.RuntimeContract {
	t.Helper()
	catalog, err := toolcatalog.Default()
	require.NoError(t, err, "registry")
	tools := make([]agentconfig.RuntimeTool, 0, 3)
	for _, name := range []string{"web_search", "web_fetch", "run_command"} {
		entry, ok := catalog.Lookup(name)
		require.True(t, ok, "catalog entry %q missing", name)
		tools = append(tools, agentconfig.RuntimeTool{
			Name:         name,
			Type:         toolcatalog.ToolTypeBuiltIn,
			Permission:   entry.DefaultPermission,
			InputSchema:  entry.InputSchema,
			OutputSchema: entry.OutputSchema,
		})
	}
	return agentconfig.RuntimeContract{Tools: tools}
}

func TestRuntimeContractToolSpecsRenderWebToolDescriptions(t *testing.T) {
	now := time.Date(2026, 6, 12, 10, 0, 0, 0, time.UTC)
	specs, err := RuntimeContractToolSpecs(context.Background(), &fakeContextStore{}, uuid.UUID{}, uuid.UUID{},
		webToolsContract(t), now)
	require.NoError(t, err, "specs")
	var searchDescription string
	var fetchDescription string
	var fetchSchema string
	for _, spec := range specs {
		if spec.Name == "web_search" {
			searchDescription = spec.Description
		}
		if spec.Name == "web_fetch" {
			fetchDescription = spec.Description
			fetchSchema = string(spec.InputSchema)
		}
	}
	require.Contains(t, searchDescription, "2026", "web_search description missing injected year: %q",
		searchDescription)
	require.Contains(t, fetchDescription, "Fetch a public http(s) URL",
		"web_fetch description missing public-fetch guidance")
	require.Contains(t, fetchDescription, "localhost", "web_fetch description missing public-fetch guidance")
	require.Contains(t, fetchSchema, `"url"`, "web_fetch schema missing expected fields")
	require.Contains(t, fetchSchema, `"timeout_seconds"`, "web_fetch schema missing expected fields")
}
