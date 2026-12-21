package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

var wantSPACSP = strings.Join([]string{
	"default-src 'self'",
	"script-src 'self' 'sha256-4Z+0IbR8cDetVQawCZYyJN7DAZJUmjFGeS+nwKwqD8c='",
	"style-src 'self' 'unsafe-inline'",
	"img-src 'self' data: blob: https:",
	"font-src 'self' data:",
	"frame-src blob:",
	"connect-src 'self'",
	"object-src 'none'",
	"base-uri 'none'",
	"frame-ancestors 'none'",
}, "; ")

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func spaAssets() fstest.MapFS {
	return fstest.MapFS{
		"index.html":           {Data: []byte(`<!doctype html><div id="root"></div>`)},
		"assets/app-abc123.js": {Data: []byte("console.log(1)")},
		".gitkeep":             {Data: []byte("placeholder")},
		"favicon.svg":          {Data: []byte("<svg/>")},
	}
}

func TestServerServesSPA(t *testing.T) {
	t.Parallel()
	srv, err := New(discardLogger(), nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}), WithWebAssets(spaAssets()))
	require.NoError(t, err, "new server")
	handler := srv.Handler()
	get := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	root := get(http.MethodGet, "/")
	require.Equal(t, http.StatusOK, root.Code, "GET / did not serve index.html")
	require.Contains(t, root.Body.String(), `id="root"`, "GET / did not serve index.html")
	require.Equal(t, "no-cache", root.Header().Get("Cache-Control"), "index Cache-Control")
	require.Equal(t, wantSPACSP, root.Header().Get("Content-Security-Policy"), "index Content-Security-Policy")
	require.Equal(t, "nosniff", root.Header().Get("X-Content-Type-Options"), "index X-Content-Type-Options")
	require.Equal(t, "no-referrer", root.Header().Get("Referrer-Policy"), "index Referrer-Policy")

	asset := get(http.MethodGet, "/assets/app-abc123.js")
	require.Equal(t, http.StatusOK, asset.Code, "GET asset status")
	require.Contains(t, asset.Header().Get("Cache-Control"), "immutable", "asset Cache-Control")
	require.Equal(t, "nosniff", asset.Header().Get("X-Content-Type-Options"), "asset X-Content-Type-Options")

	deep := get(http.MethodGet, "/orgs/abc/projects")
	require.Equal(t, http.StatusOK, deep.Code, "deep link did not fall back to index.html")
	require.Contains(t, deep.Body.String(), `id="root"`, "deep link did not fall back to index.html")

	spec := get(http.MethodGet, "/api/openapi.yaml")
	require.Equal(t, http.StatusOK, spec.Code, "GET /api/openapi.yaml")
	require.Contains(t, spec.Header().Get("Content-Type"), "yaml", "GET /api/openapi.yaml")

	post := get(http.MethodPost, "/orgs/abc/projects")
	require.Equal(t, http.StatusNotFound, post.Code, "POST unmatched status")
	require.NotContains(t, post.Body.String(), `id="root"`, "POST unmatched returned the HTML shell")

	for _, path := range []string{"/assets", "/assets/missing.js", "/missing.ico", "/.gitkeep", "/orgs/.hidden/page"} {
		rec := get(http.MethodGet, path)
		require.Equal(t, http.StatusNotFound, rec.Code, "GET %s", path)
		require.NotContains(t, rec.Body.String(), `id="root"`, "GET %s returned the HTML shell", path)
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "GET %s", path)
	}
}

func TestSPAReservedNamespacesReturnJSON404(t *testing.T) {
	t.Parallel()
	srv, err := New(discardLogger(), nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}), WithWebAssets(spaAssets()))
	require.NoError(t, err, "new server")
	handler := srv.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	for _, path := range []string{
		"/api/v1",
		"/api/auth",
		"/api/auth/does-not-exist",
		"/api/mcp-oauth",
		"/api/mcp-oauth/does-not-exist",
		"/install",
		"/install/does-not-exist",
		"/.well-known",
		"/.well-known/does-not-exist",
		"/api/integrations",
		"/api/integrations/does-not-exist",
	} {
		rec := get(path)
		require.Equal(t, http.StatusNotFound, rec.Code, "GET %s", path)
		require.NotContains(t, rec.Body.String(), `id="root"`, "GET %s", path)
		require.Contains(t, rec.Header().Get("Content-Type"), "application/json", "GET %s", path)
	}

	deep := get("/orgs/abc/agents")
	require.Equal(t, http.StatusOK, deep.Code, "non-reserved deep link did not fall back to index.html")
	require.Contains(t, deep.Body.String(), `id="root"`, "non-reserved deep link did not fall back to index.html")
}

func TestConfiguredPublicURLRejectsUnknownHost(t *testing.T) {
	srv, err := New(discardLogger(), nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}), WithPublicURL(" https://omnara.test/ "),
		WithWebAssets(spaAssets()))
	require.NoError(t, err, "new server")
	handler := srv.Handler()

	for _, tc := range []struct {
		name string
		url  string
		want int
	}{
		{name: "configured host", url: "https://omnara.test/", want: http.StatusOK},
		{name: "configured host default port", url: "https://omnara.test:443/", want: http.StatusOK},
		{name: "unknown host", url: "https://unknown.test/", want: http.StatusNotFound},
		{name: "unknown spec host", url: "https://unknown.test/api/openapi.yaml", want: http.StatusNotFound},
		{
			name: "unknown well-known host",
			url:  "https://unknown.test/.well-known/oauth-client.json",
			want: http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			require.Equal(t, tc.want, rec.Code, "GET %s body=%s", tc.url, rec.Body.String())
		})
	}
}

func TestServerWithoutWebIndexKeepsAPIOnlyRoot(t *testing.T) {
	t.Parallel()
	srv, err := New(discardLogger(), nil, WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}),
		WithWebAssets(fstest.MapFS{".gitkeep": {Data: []byte("x")}}))
	require.NoError(t, err, "new server")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusNotFound, rec.Code, "expected API-only blank 404 root")
	require.NotContains(t, rec.Body.String(), `id="root"`, "served SPA shell without an index.html")
}
