//go:build live

package livetunnel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveTunnelRestrictsProxySecrets(t *testing.T) {
	t.Setenv("CI_TUNNEL_URL", "https://machines.example")
	t.Setenv("CI_TUNNEL_SECRET_PREFIX", "run")
	t.Setenv("CF_ACCESS_CLIENT_ID", "client")
	t.Setenv("CF_ACCESS_CLIENT_SECRET", "runner-only-secret")
	require.Empty(t, Secrets("machines.example.org"))
	require.Empty(t, Secrets("other.example"))
	require.Equal(t, []Secret{
		{"run-id", "OMNARA_PROXY_ID", ClientID, "client"},
		{"run-key", "OMNARA_PROXY_KEY", ClientSecret, "runner-only-secret"},
	}, Secrets("machines.example"))
	require.NotContains(t, Bootstrap(), "runner-only-secret")
}

func TestLiveTunnelGuestTransport(t *testing.T) {
	t.Setenv("OMNARA_PROXY_ID", "stand-in-id")
	t.Setenv("OMNARA_PROXY_KEY", "stand-in-key")
	// Exercise the same serialization as the file transfer subprocess.
	raw, err := json.Marshal(GuestHeaders())
	require.NoError(t, err)
	var p Placeholders
	require.NoError(t, json.Unmarshal(raw, &p))
	transport := p.Transport("https://machines.example/api/v1", captureTransport{})
	for _, test := range []struct{ url, want string }{
		{"https://machines.example/api/v1/daemon/bootstrap", p.Key},
		{"https://machines.example/api/v1/daemon/socket", p.Key},
		{"https://other.example/api/v1/daemon/socket", ""},
		{"http://machines.example/api/v1/daemon/bootstrap", ""},
	} {
		req := httptest.NewRequest(http.MethodGet, test.url, nil)
		req.Header.Set("Authorization", "Bearer machine")
		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, test.want, resp.Request.Header.Get(ClientSecret), test.url)
		require.Equal(t, "Bearer machine", resp.Request.Header.Get("Authorization"))
		require.Empty(t, req.Header.Get(ClientSecret))
	}
}

type captureTransport struct{}

func (captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: http.StatusOK, Body: http.NoBody}, nil
}
