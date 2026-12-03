package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfiguredOriginMatchesCanonicalHosts(t *testing.T) {
	origin, err := parseConfiguredOrigin(" https://Example.COM./ ")
	require.NoError(t, err, "parse configured origin")
	for _, host := range []string{"example.com", "example.com:443", "EXAMPLE.COM."} {
		require.True(t, origin.matchesHost(host), "expected configured origin to match host %q", host)
	}
	for _, host := range []string{"", "example.com:444", "other.example.com"} {
		require.False(t, origin.matchesHost(host), "expected configured origin not to match host %q", host)
	}
}

func TestConfiguredOriginMatchesIPv6Hosts(t *testing.T) {
	origin, err := parseConfiguredOrigin("https://[2001:db8::1]:8443")
	require.NoError(t, err, "parse configured origin")
	for _, host := range []string{"[2001:db8::1]:8443", "[2001:DB8::1]:8443"} {
		require.True(t, origin.matchesHost(host), "expected configured origin to match host %q", host)
	}
	for _, host := range []string{"[2001:db8::1]", "[2001:db8::1]:443", "[2001:db8::2]:8443"} {
		require.False(t, origin.matchesHost(host), "expected configured origin not to match host %q", host)
	}
}

func TestIsLocalOnlyHost(t *testing.T) {
	for _, host := range []string{
		"localhost",
		"localhost:5173",
		"127.0.0.1:8080",
		"[::1]:8080",
		"Localhost.",
		"host.docker.internal",
		"host.docker.internal:8080",
	} {
		require.True(t, isLocalOnlyHost(host), "expected %q to be a local-only host", host)
	}
	for _, host := range []string{
		"",
		"example.com",
		"example.com:8080",
		"10.0.0.1:8080",
		"localhost.example.com",
		"evil-host.docker.internal.example.com",
	} {
		require.False(t, isLocalOnlyHost(host), "expected %q not to be a local-only host", host)
	}
}

func TestConfiguredOriginRejectsMalformedPublicURL(t *testing.T) {
	t.Parallel()
	_, err := New(discardLogger(), nil, WithPublicURL("not-a-url"))
	require.Error(t, err, "New error")
	require.Contains(t, err.Error(), "invalid public URL", "New error")
}

func TestPublicHostGuardAcceptsConfiguredAppAndAPIHosts(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t, WithPublicURL("https://app.omnara.test"),
		WithPublicAPIURL("https://api.omnara.test/v1"))
	handler := server.publicHostGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, host := range []string{"app.omnara.test", "api.omnara.test"} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://"+host+"/healthz", nil)
		handler.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusNoContent, recorder.Code, "host %q", host)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://other.omnara.test/healthz", nil)
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusNotFound, recorder.Code, "unconfigured host status")
}
