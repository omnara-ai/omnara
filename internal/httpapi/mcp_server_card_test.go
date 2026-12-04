package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
)

const serverCardTestPublicURL = "https://omnara.test"

func serveServerCardRequest(
	t *testing.T, server *Server, method, target string, headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, serverCardTestPublicURL+target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}

func assertServerCardCORS(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	want := map[string]string{
		"Access-Control-Allow-Origin":   "*",
		"Access-Control-Allow-Methods":  "GET",
		"Access-Control-Allow-Headers":  "Content-Type, If-None-Match",
		"Access-Control-Expose-Headers": "ETag",
	}
	for k, v := range want {
		assert.Equal(t, v, rec.Header().Get(k), "%s", k)
	}
}

func TestMCPServerCardRoute(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithPublicURL(serverCardTestPublicURL))
	rec := serveServerCardRequest(t, server, http.MethodGet, mcpServerCardPath, nil)

	require.Equal(t, http.StatusOK, rec.Code, "status body=%s", rec.Body.String())
	require.Equal(t, mcpServerCardMediaType, rec.Header().Get("Content-Type"), "Content-Type")
	require.Equal(t, "public, max-age=3600", rec.Header().Get("Cache-Control"), "Cache-Control")
	assertServerCardCORS(t, rec)

	var card apimcp.ServerCard
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card), "decode card")
	require.Equal(t, "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json", card.Schema, "$schema")
	require.True(t, regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`).MatchString(card.Name),
		"name %q does not match the server card name pattern", card.Name)
	if n := len(card.Description); n < 1 || n > 100 {
		t.Fatalf("description length = %d, want 1..100", n)
	}
	require.NotEmpty(t, card.Version, "version is empty")
	require.Len(t, card.Remotes, 1, "remotes")
	remote := card.Remotes[0]
	if remote.Type != "streamable-http" || remote.URL != serverCardTestPublicURL+"/mcp" {
		t.Fatalf("remote = %+v", remote)
	}
	require.True(t, slices.Equal(remote.SupportedProtocolVersions, mcp.SupportedProtocolVersions()),
		"supportedProtocolVersions = %v", remote.SupportedProtocolVersions)

	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag, "missing ETag")
	conditional := map[string]string{"If-None-Match": etag}
	cached := serveServerCardRequest(t, server, http.MethodGet, mcpServerCardPath, conditional)
	require.Equal(t, http.StatusNotModified, cached.Code, "conditional GET status body=%q", cached.Body.String())
	require.Equal(t, 0, cached.Body.Len(), "conditional GET status body=%q", cached.Body.String())
}

func TestMCPServerCardMatchesRegistryServerJSON(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../server.json")
	require.NoError(t, err, "read server.json")
	var registry struct {
		Name        string                      `json:"name"`
		Title       string                      `json:"title"`
		Description string                      `json:"description"`
		Version     string                      `json:"version"`
		WebsiteURL  string                      `json:"websiteUrl"`
		Repository  apimcp.ServerCardRepository `json:"repository"`
		Icons       []mcp.Icon                  `json:"icons"`
	}
	require.NoError(t, json.Unmarshal(raw, &registry), "decode server.json")
	server := mustNewUnitServer(t, WithPublicURL(serverCardTestPublicURL))
	card, ok := server.mcpServerCard(httptest.NewRequest(http.MethodGet, serverCardTestPublicURL+mcpServerCardPath, nil))
	require.True(t, ok, "card unavailable")
	if card.Name != registry.Name || card.Title != registry.Title || card.Description != registry.Description ||
		card.Version != registry.Version || card.WebsiteURL != registry.WebsiteURL ||
		*card.Repository != registry.Repository || len(card.Icons) != len(registry.Icons) ||
		card.Icons[0].Source != registry.Icons[0].Source {
		t.Fatalf("card identity %+v differs from server.json %+v", card, registry)
	}
}

func TestMCPServerCardPreflight(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithPublicURL(serverCardTestPublicURL))
	rec := serveServerCardRequest(t, server, http.MethodOptions, mcpServerCardPath, map[string]string{
		"Origin":                         "https://client.example",
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "if-none-match",
	})
	require.Equal(t, http.StatusNoContent, rec.Code, "preflight status body=%s", rec.Body.String())
	assertServerCardCORS(t, rec)
}
