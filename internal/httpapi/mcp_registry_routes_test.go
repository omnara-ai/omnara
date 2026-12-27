package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/mcpregistry"
	"github.com/stretchr/testify/require"
)

func testMCPRegistry(t *testing.T) *mcpregistry.Registry {
	t.Helper()
	updatedAt := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	registry, err := mcpregistry.NewRegistry(mcpregistry.BuildSnapshot([]mcpregistry.Server{
		{
			Name: "com.github/github-mcp-server", Title: "GitHub MCP Server", Description: "Official.",
			Version: "2.1.0", WebsiteURL: "https://github.com", Status: "active", UpdatedAt: updatedAt,
			Icons: []mcpregistry.Icon{{Src: "https://github.com/icon.png", MimeType: "image/png"}},
			Remotes: []mcpregistry.Remote{{
				Type: "streamable-http", URL: "https://api.githubcopilot.com/mcp/",
				Headers: []mcpregistry.Header{{
					Name: "Authorization", Description: "Bearer token", IsRequired: true, IsSecret: true,
				}},
			}},
		},
		{
			Name: "io.github.alice/weather-tools", Title: "Weather Tools", Description: "Forecasts and alerts.",
			Version: "1.0.0", Status: "active", UpdatedAt: updatedAt,
			Remotes: []mcpregistry.Remote{{Type: "streamable-http", URL: "https://weather.example/mcp"}},
		},
	}, updatedAt))
	require.NoError(t, err, "new registry")
	return registry
}

func TestListMCPServersFiltersAndShape(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithMCPRegistry(testMCPRegistry(t)))
	query, remoteURL := "github", "https://api.githubcopilot.com/mcp/"
	limit := openapi.PageLimit(25)
	response, err := strictOpenAPIServer{server: server}.ListMCPServers(
		context.Background(),
		openapi.ListMCPServersRequestObject{
			Params: openapi.ListMCPServersParams{Q: &query, RemoteUrl: &remoteURL, Limit: &limit},
		},
	)
	require.NoError(t, err, "list")
	page, ok := response.(openapi.ListMCPServers200JSONResponse)
	require.True(t, ok, "response type = %T", response)
	require.Len(t, page.Data, 1, "data")
	got := page.Data[0]
	if got.Name != "com.github/github-mcp-server" || got.Title == nil || *got.Title != "GitHub MCP Server" {
		t.Fatalf("server = %+v", got)
	}
	require.NotNil(t, got.WebsiteUrl, "website_url")
	require.Equal(t, "https://github.com", *got.WebsiteUrl, "website_url")
	if len(got.Remotes) != 1 || got.Remotes[0].Headers == nil || (*got.Remotes[0].Headers)[0].Name != "Authorization" {
		t.Fatalf("remotes = %+v", got.Remotes)
	}
	if len(got.Icons) != 1 || got.Icons[0].Src != "https://github.com/icon.png" || got.Icons[0].Theme != nil {
		t.Fatalf("icons = %+v", got.Icons)
	}
	if !page.NextCursor.IsNull() {
		next, _ := page.NextCursor.Get()
		t.Fatalf("next_cursor = %q, want null", next)
	}
}

func TestListMCPServersPaginates(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithMCPRegistry(testMCPRegistry(t)))
	limit := openapi.PageLimit(1)
	first, err := strictOpenAPIServer{server: server}.ListMCPServers(context.Background(),
		openapi.ListMCPServersRequestObject{Params: openapi.ListMCPServersParams{Limit: &limit}})
	require.NoError(t, err, "first page")
	firstPage, ok := first.(openapi.ListMCPServers200JSONResponse)
	require.True(t, ok, "first response type = %T", first)
	cursor, err := firstPage.NextCursor.Get()
	require.NoError(t, err, "next_cursor")
	require.NotEmpty(t, cursor, "next_cursor")
	second, err := strictOpenAPIServer{server: server}.ListMCPServers(context.Background(),
		openapi.ListMCPServersRequestObject{Params: openapi.ListMCPServersParams{Limit: &limit, Cursor: &cursor}})
	require.NoError(t, err, "second page")
	secondPage, ok := second.(openapi.ListMCPServers200JSONResponse)
	require.True(t, ok, "second response type = %T", second)
	if len(firstPage.Data) != 1 || len(secondPage.Data) != 1 || firstPage.Data[0].Name == secondPage.Data[0].Name {
		t.Fatalf("pages = %+v / %+v", firstPage.Data, secondPage.Data)
	}
	require.True(t, secondPage.NextCursor.IsNull(), "second page should be last")
}

func TestListMCPServersWithoutSnapshotIsInternalError(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	_, err := strictOpenAPIServer{server: server}.ListMCPServers(context.Background(),
		openapi.ListMCPServersRequestObject{})
	var responseErr apierror.ResponseError
	require.ErrorAs(t, err, &responseErr, "err")
	require.Equal(t, openapi.ErrorCodeInternalError, responseErr.Code, "err")
}

func TestListMCPServersRejectsInvalidCursor(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithMCPRegistry(testMCPRegistry(t)))
	cursor := openapi.PageCursor("not-a-cursor!")
	_, err := strictOpenAPIServer{server: server}.ListMCPServers(context.Background(),
		openapi.ListMCPServersRequestObject{Params: openapi.ListMCPServersParams{Cursor: &cursor}})
	var responseErr apierror.ResponseError
	require.ErrorAs(t, err, &responseErr, "err")
	require.Equal(t, openapi.ErrorCodeInvalidRequest, responseErr.Code, "err")
}
