package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBrowserSessionCookieRejectsNonHostFallbackForHTTPS(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://omnara.test/api/v1/orgs", nil)
	req.AddCookie(&http.Cookie{Name: BrowserSessionCookieName, Value: "session-token"})
	_, err := BrowserSessionCookie(req, "https://omnara.test")
	require.ErrorIs(t, err, http.ErrNoCookie, "non-host HTTPS cookie error=%v, want ErrNoCookie", err)

	req.AddCookie(&http.Cookie{Name: BrowserSessionHostCookieName, Value: "host-session-token"})
	cookie, err := BrowserSessionCookie(req, "https://omnara.test")
	require.NoError(t, err, "host HTTPS cookie")
	require.Equal(t, "host-session-token", cookie.Value, "host HTTPS cookie value")
}

func TestBrowserSessionCookieAllowsDevFallbackForHTTP(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://omnara.test/api/v1/orgs", nil)
	req.AddCookie(&http.Cookie{Name: BrowserSessionCookieName, Value: "session-token"})
	cookie, err := BrowserSessionCookie(req, "http://omnara.test")
	require.NoError(t, err, "HTTP fallback cookie")
	require.Equal(t, "session-token", cookie.Value, "HTTP fallback cookie value")
}

func TestSetLastLoginMethodCookie(t *testing.T) {
	now := time.Date(2026, time.July, 23, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		publicURL string
		secure    bool
	}{
		{name: "http", publicURL: "http://omnara.test", secure: false},
		{name: "https", publicURL: "https://omnara.test", secure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "http://internal/api/auth/login", nil)
			setLastLoginMethodCookie(rec, req, test.publicURL, "connector:github", now)

			cookies := rec.Result().Cookies()
			require.Equal(t, 1, len(cookies), "cookie count")
			cookie := cookies[0]
			require.Equal(t, lastLoginMethodCookieName, cookie.Name, "cookie=%+v", cookie)
			require.Equal(t, "connector:github", cookie.Value, "cookie=%+v", cookie)
			if cookie.Path != "/" || cookie.HttpOnly || cookie.Secure != test.secure ||
				cookie.SameSite != http.SameSiteLaxMode {
				t.Fatalf("cookie attributes=%+v", cookie)
			}
			require.True(t, cookie.Expires.Equal(now.Add(lastLoginMethodCookieTTL)), "cookie expiry=%v", cookie.Expires)
		})
	}
}

func TestOAuthFlowCookieRejectsNonHostFallbackForHTTPS(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://omnara.test/api/auth/connectors/github/callback", nil)
	req.AddCookie(&http.Cookie{Name: oauthFlowCookieName, Value: "binding-token"})
	_, err := oauthFlowCookie(req, "https://omnara.test")
	require.ErrorIs(t, err, http.ErrNoCookie, "non-host HTTPS oauth cookie error=%v, want ErrNoCookie", err)

	req.AddCookie(&http.Cookie{Name: oauthFlowHostCookieName, Value: "host-binding-token"})
	cookie, err := oauthFlowCookie(req, "https://omnara.test")
	require.NoError(t, err, "host HTTPS oauth cookie")
	require.Equal(t, "host-binding-token", cookie.Value, "host HTTPS oauth cookie value")
}

func TestSameOriginUsesPublicURLHostWhenConfigured(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://internal:8080/api/auth/login", nil)
	req.Host = "internal:8080"
	req.Header.Set("Origin", "https://omnara.example")

	require.True(t, SameOrigin("https://omnara.example", req),
		"expected public URL origin to match despite internal request host")

	req.Header.Set("Origin", "https://evil.example")
	require.False(t, SameOrigin("https://omnara.example", req), "expected different origin host to fail")
}

func TestSameOriginCanonicalizesHosts(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://internal:8080/api/auth/login", nil)
	req.Host = "internal:8080"
	for _, tc := range []struct {
		name      string
		publicURL string
		origin    string
	}{
		{name: "https default port", publicURL: "https://omnara.example", origin: "https://omnara.example:443"},
		{name: "http default port", publicURL: "http://omnara.example", origin: "http://omnara.example:80"},
		{name: "trailing dot", publicURL: "https://omnara.example.", origin: "https://omnara.example"},
		{name: "case", publicURL: "https://Omnara.Example", origin: "https://omnara.example"},
		{name: "ipv6 default port", publicURL: "https://[::1]", origin: "https://[::1]:443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.Header.Set("Origin", tc.origin)
			require.True(t, SameOrigin(tc.publicURL, req), "expected %q to match %q", tc.origin, tc.publicURL)
		})
	}
}

func TestSameOriginFallsBackToRequestHostWithoutPublicURL(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://omnara.test/api/auth/login", nil)
	req.Header.Set("Referer", "http://omnara.test/settings")

	require.True(t, SameOrigin("", req), "expected request host referer to match without public URL")
}
