package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestExternalLoginServerErrorRedirectsToLogin(t *testing.T) {
	const login = "/api/auth/connectors/github/login?return_to=/after"
	const loginWant = "/login?auth_connector=github&auth_error=server_error&return_to=%2Fafter"
	for _, tc := range []struct {
		name       string
		config     Config
		path, want string
	}{
		{"login connector lookup", Config{Store: failingConnectorStore{}}, login, loginWant},
		{
			"callback connector lookup",
			Config{Store: failingConnectorStore{}},
			"/api/auth/connectors/github/callback",
			"/login?auth_connector=github&auth_error=server_error",
		},
		{
			"login rate limiter",
			Config{
				Store:       rateLimitConnectorStore{},
				OAuthStates: struct{ OAuthStateStore }{},
				Limiter:     oauthTestLimiter{err: errors.New("redis unavailable")},
			},
			login,
			loginWant,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.config.PublicURL = "https://example.com"
			mux := http.NewServeMux()
			New(tc.config).RegisterRoutes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://example.com"+tc.path, nil))
			require.Equal(t, http.StatusFound, rec.Code, "status")
			require.Equal(t, tc.want, rec.Header().Get("Location"), "location")
		})
	}
}

type failingConnectorStore struct{ Store }

func (failingConnectorStore) GetEnabledAuthConnectorBySlug(
	context.Context, string,
) (identitystore.AuthConnectorRecord, error) {
	return identitystore.AuthConnectorRecord{}, errors.New("database unavailable")
}

func TestHTTPClientWithoutRedirects(t *testing.T) {
	var redirectedRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	response, err := httpClientWithoutRedirects(source.Client()).Get(source.URL)
	require.NoError(t, err, "request")
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusTemporaryRedirect, response.StatusCode, "status")
	require.Equal(t, int32(0), redirectedRequests.Load(), "redirected requests")
}

func TestRedirectAuthOutcome(t *testing.T) {
	cases := []struct {
		name     string
		returnTo string
		values   url.Values
		want     string
	}{
		{name: "success", returnTo: "/device?user_code=ABCD", want: "/device?user_code=ABCD"},
		{
			name:     "error",
			returnTo: "/device?user_code=ABCD",
			values:   url.Values{"auth_error": []string{"identity_failed"}},
			want:     "/login?auth_error=identity_failed&return_to=%2Fdevice%3Fuser_code%3DABCD",
		},
		{
			name:     "error without return target",
			returnTo: "/",
			values:   url.Values{"auth_error": []string{"access_denied"}},
			want:     "/login?auth_error=access_denied",
		},
		{name: "unsafe return target", returnTo: "//evil.example", want: "/"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "http://omnara.test/callback", nil)
			redirectAuthOutcome(rec, req, tc.returnTo, tc.values)
			require.Equal(t, http.StatusFound, rec.Code, "status")
			require.Equal(t, tc.want, rec.Header().Get("Location"), "location")
		})
	}
}
