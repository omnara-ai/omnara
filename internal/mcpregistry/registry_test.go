package mcpregistry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fixtureServers() []Server {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	return []Server{
		{
			Name: "io.github.alice/weather-tools", Title: "Weather Tools", Description: "Forecasts and alerts.",
			Version: "1.0.0", Status: "active", UpdatedAt: now,
			Remotes: []Remote{{Type: "streamable-http", URL: "https://weather.example/mcp"}},
		},
		{
			Name: "com.github/github-mcp-server", Title: "GitHub MCP Server", Description: "Official GitHub server.",
			Version: "2.1.0", Status: "active", UpdatedAt: now,
			Icons: []Icon{{Src: "https://github.com/icon.png", MimeType: "image/png", Sizes: []string{"64x64"}}},
			Remotes: []Remote{{
				Type: "streamable-http", URL: "https://api.githubcopilot.com/mcp/",
				Headers: []Header{{Name: "Authorization", Description: "Bearer token", IsRequired: true, IsSecret: true}},
			}},
		},
		{
			Name: "io.github.bob/notes", Title: "Notes", Description: "Local note taking over stdio.",
			Version: "0.3.0", Status: "active", UpdatedAt: now,
		},
	}
}

func fixtureRegistry(t *testing.T) *Registry {
	t.Helper()
	registry, err := NewRegistry(BuildSnapshot(fixtureServers(), time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)))
	require.NoError(t, err, "new registry")
	return registry
}

func names(page SearchPage) []string {
	out := make([]string, 0, len(page.Servers))
	for _, server := range page.Servers {
		out = append(out, server.Name)
	}
	return out
}

func TestSearchRanksTitleMatchesFirst(t *testing.T) {
	page, err := fixtureRegistry(t).Search(SearchParams{Query: "github"})
	require.NoError(t, err, "search")
	got := names(page)
	require.Len(t, got, 3, "names")
	require.Equal(t, "com.github/github-mcp-server", got[0], "names")
}

func TestSearchRequiresEveryTermAsTokenPrefix(t *testing.T) {
	registry := fixtureRegistry(t)
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{query: "weath", want: []string{"io.github.alice/weather-tools"}},
		{query: "weather alerts", want: []string{"io.github.alice/weather-tools"}},
		{query: "ather", want: nil},
		{query: "weather.example", want: []string{"io.github.alice/weather-tools"}},
		{query: "weather notes", want: nil},
		{
			query: "",
			want:  []string{"com.github/github-mcp-server", "io.github.alice/weather-tools", "io.github.bob/notes"},
		},
	} {
		page, err := registry.Search(SearchParams{Query: tc.query})
		require.NoError(t, err, "%q", tc.query)
		got := names(page)
		require.Len(t, got, len(tc.want), "%q want %v", tc.query, tc.want)
		for i := range got {
			require.Equal(t, tc.want[i], got[i], "%q: names = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func TestSearchMatchesRemoteURLQueries(t *testing.T) {
	registry := fixtureRegistry(t)
	queries := []string{"https://api.githubcopilot.com/mcp/", "API.githubcopilot.com/mcp", "githubcopilot.com"}
	for _, query := range queries {
		page, err := registry.Search(SearchParams{Query: query})
		require.NoError(t, err, "%q", query)
		got := names(page)
		require.NotEqual(t, 0, len(got), "%q: names = %v", query, got)
		require.Equal(t, "com.github/github-mcp-server", got[0], "%q: names = %v", query, got)
	}
}

func TestSearchFiltersByExactRemoteURL(t *testing.T) {
	registry := fixtureRegistry(t)
	page, err := registry.Search(SearchParams{RemoteURL: "HTTP://weather.example/mcp/"})
	require.NoError(t, err, "search")
	if got := names(page); len(got) != 1 || got[0] != "io.github.alice/weather-tools" {
		t.Fatalf("names = %v", got)
	}
	page, err = registry.Search(SearchParams{RemoteURL: "weather.example/mcp", Query: "notes"})
	require.NoError(t, err, "search")
	if len(page.Servers) != 0 {
		t.Fatalf("names = %v, want none", names(page))
	}
	page, err = registry.Search(SearchParams{RemoteURL: "missing.example/mcp"})
	require.NoError(t, err, "search")
	if len(page.Servers) != 0 {
		t.Fatalf("names = %v, want none", names(page))
	}
}

func TestSearchPaginatesWithCursor(t *testing.T) {
	registry := fixtureRegistry(t)
	first, err := registry.Search(SearchParams{Limit: 2})
	require.NoError(t, err, "first")
	if len(first.Servers) != 2 || first.NextCursor == nil {
		t.Fatalf("first = %v cursor %v", names(first), first.NextCursor)
	}
	second, err := registry.Search(SearchParams{Limit: 2, Cursor: *first.NextCursor})
	require.NoError(t, err, "second")
	if len(second.Servers) != 1 || second.NextCursor != nil || second.Servers[0].Name != "io.github.bob/notes" {
		t.Fatalf("second = %v cursor %v", names(second), second.NextCursor)
	}
	_, err = registry.Search(SearchParams{Cursor: "%%%"})
	require.ErrorIs(t, err, ErrInvalidCursor, "err")
	_, err = registry.Search(SearchParams{Cursor: encodeCursor(-1)})
	require.ErrorIs(t, err, ErrInvalidCursor, "err")
}

func TestSearchClampsLimit(t *testing.T) {
	registry := fixtureRegistry(t)
	require.Equal(t, DefaultSearchLimit, normalizeLimit(0), "limit 0")
	require.Equal(t, MaxSearchLimit, normalizeLimit(MaxSearchLimit+1), "limit over max")
	page, err := registry.Search(SearchParams{Limit: MaxSearchLimit + 1})
	if err != nil || len(page.Servers) != 3 {
		t.Fatalf("page = %v err = %v", names(page), err)
	}
}

func TestSnapshotRoundTripsThroughFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "mcp-registry.json")
	generatedAt := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	require.NoError(t, WriteSnapshot(path, BuildSnapshot(fixtureServers(), generatedAt)), "write")
	registry, err := LoadSnapshot(path)
	require.NoError(t, err, "load")
	if registry.Len() != 3 || !registry.GeneratedAt().Equal(generatedAt) {
		t.Fatalf("len = %d generated_at = %v", registry.Len(), registry.GeneratedAt())
	}
	page, err := registry.Search(SearchParams{Query: "github"})
	require.NoError(t, err, "search")
	got := page.Servers[0]
	if got.Name != "com.github/github-mcp-server" || len(got.Remotes) != 1 ||
		len(got.Remotes[0].Headers) != 1 || len(got.Icons) != 1 {
		t.Fatalf("server = %+v", got)
	}
	if notes := page.Servers[2]; notes.Remotes == nil || notes.Icons == nil {
		t.Fatalf("expected empty slices, got %+v", notes)
	}
	_, err = os.Stat(path + ".staging")
	require.ErrorIs(t, err, os.ErrNotExist, "staging file left behind")
}

func TestCIFixtureSnapshotMatchesBuildSnapshot(t *testing.T) {
	registry, err := LoadSnapshot(filepath.Join("..", "..", "testdata", "mcp-registry.json"))
	require.NoError(t, err, "load fixture")
	servers := make([]Server, 0, len(registry.snapshot.Servers))
	for _, server := range registry.snapshot.Servers {
		servers = append(servers, server.Server)
	}
	require.Equal(t, BuildSnapshot(servers, registry.snapshot.GeneratedAt), registry.snapshot, "fixture snapshot")
}

func TestLoadSnapshotErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadSnapshot(filepath.Join(dir, "missing.json"))
	require.ErrorIs(t, err, os.ErrNotExist, "missing: %v", err)
	corrupt := filepath.Join(dir, "corrupt.json")
	require.NoError(t, os.WriteFile(corrupt, []byte("{"), 0o644))
	_, err = LoadSnapshot(corrupt)
	require.Error(t, err, "corrupt snapshot loaded")
	empty := filepath.Join(dir, "empty.json")
	require.NoError(t, os.WriteFile(empty, []byte(`{"servers":[]}`), 0o644))
	_, err = LoadSnapshot(empty)
	require.ErrorIs(t, err, errEmptySnapshot, "empty: %v", err)
	_, err = NewRegistry(Snapshot{Servers: []SnapshotServer{{}}, RemoteURLIndex: map[string][]int{"x": {5}}})
	require.Error(t, err, "out of range index accepted")
}

func TestNormalizeRemoteURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://MCP.Linear.app/mcp/": "mcp.linear.app/mcp",
		"  http://a.example//  ":      "a.example",
		"a.example/mcp":               "a.example/mcp",
		"":                            "",
	} {
		require.Equal(t, want, normalizeRemoteURL(raw), "normalizeRemoteURL(%q)", raw)
	}
}
