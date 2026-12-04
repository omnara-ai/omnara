package auth

import (
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClientBucketUsesForwardedHeadersOnlyFromTrustedProxy(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "/api/auth/login", nil)
	require.NoError(t, err, "new request")
	req.RemoteAddr = "10.0.0.12:4321"
	req.Host = "api.example.com"
	req.Header.Set("X-Forwarded-For", "198.51.100.44, 10.0.0.12")
	req.Header.Set("X-Real-IP", "198.51.100.45")

	for _, host := range []string{"10.0.0.12", "127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			direct := req.Clone(t.Context())
			direct.RemoteAddr = net.JoinHostPort(host, "4321")
			require.Equal(t, host, (&Handler{}).clientBucket(direct), "untrusted proxy client bucket")
			direct.Header.Del("X-Forwarded-For")
			require.Equal(t, host, (&Handler{}).clientBucket(direct), "untrusted proxy x-real-ip bucket")
		})
	}
	_, trustedProxy, err := net.ParseCIDR("10.0.0.0/24")
	require.NoError(t, err, "parse CIDR")
	handler := &Handler{trustedProxyNets: []*net.IPNet{trustedProxy}}
	require.Equal(t, "198.51.100.44", handler.clientBucket(req), "trusted proxy client bucket")

	req.Header.Set("X-Forwarded-For", "198.51.100.44, 203.0.113.9, 10.0.0.12")
	require.Equal(t, "203.0.113.9", handler.clientBucket(req), "trusted proxy client bucket")

	req.Header.Del("X-Forwarded-For")
	require.Equal(t, "198.51.100.45", handler.clientBucket(req), "trusted proxy x-real-ip bucket")
}
