package urlpolicy

import (
	"net/url"
	"testing"

	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequireHTTPSOrLoopback(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{name: "HTTPS", rawURL: "https://auth.example.com/token"},
		{name: "localhost", rawURL: "http://localhost:8080/token"},
		{name: "absolute localhost", rawURL: "http://localhost.:8080/token"},
		{name: "IPv4 loopback", rawURL: "http://127.0.0.2/token"},
		{name: "IPv6 loopback", rawURL: "http://[::1]:8080/token"},
		{name: "public HTTP", rawURL: "http://auth.example.com/token", wantErr: true},
		{name: "relative", rawURL: "/token", wantErr: true},
		{name: "opaque HTTPS", rawURL: "https:token", wantErr: true},
		{name: "missing hostname", rawURL: "https://:443/token", wantErr: true},
		{name: "user information", rawURL: "https://user:secret@auth.example.com/token", wantErr: true},
		{name: "fragment", rawURL: "https://auth.example.com/token#fragment", wantErr: true},
		{name: "empty port", rawURL: "https://auth.example.com:/token", wantErr: true},
		{name: "out of range port", rawURL: "https://auth.example.com:65536/token", wantErr: true},
		{name: "unsupported scheme", rawURL: "ftp://auth.example.com/token", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := RequireHTTPSOrLoopback(test.rawURL)
			require.Equal(t, test.wantErr, err != nil, "RequireHTTPSOrLoopback(%q) error = %v", test.rawURL, err)
		})
	}
}

func TestRequireHTTPSOrPrivateEndpoint(t *testing.T) {
	t.Parallel()
	endpointAllowlist, err := ssrf.ParseAllowlist([]string{"10.0.0.0/8", "fd00::/8"})
	require.NoError(t, err)

	tests := []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{name: "allowlisted literal http", rawURL: "http://10.0.5.21:8000/v1"},
		{name: "allowlisted bracketed ipv6 literal accepted", rawURL: "http://[fd00::1]:8080/token"},
		{name: "non-allowlisted bracketed ipv6 rejected", rawURL: "http://[2001:db8::1]/token", wantErr: true},
		{name: "non-allowlisted private literal http", rawURL: "http://192.168.1.10:11434/v1", wantErr: true},
		{name: "hostname defers to dial when allowlist configured", rawURL: "http://auth.example.com/token"},
		{name: "https unaffected", rawURL: "https://anything.example.com/token"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := RequireHTTPSOrPrivateEndpoint(test.rawURL, endpointAllowlist)
			require.Equal(t, test.wantErr, err != nil, "RequireHTTPSOrPrivateEndpoint(%q) error = %v", test.rawURL, err)
		})
	}
	require.Error(t, RequireHTTPSOrLoopback("http://10.0.5.21:8000/v1"),
		"RequireHTTPSOrLoopback accepted plain HTTP to an allowed private address")
}

func TestPermitsPlainHTTP(t *testing.T) {
	t.Parallel()
	endpoints, err := ssrf.ParseAllowlist([]string{"10.0.5.0/24", "192.168.1.10:8000", "127.0.0.1:8080"})
	require.NoError(t, err)
	for rawURL, want := range map[string]bool{
		"http://10.0.5.21/":         true,
		"http://10.0.6.1/":          false,
		"http://192.168.1.10:8000/": true,
		"http://192.168.1.10/":      false,
		"http://10.0.5.21:0/":       false,
		"http://10.0.5.21:65536/":   false,
		"http://localhost/":         false,
		"http://localhost:8080/":    true,
		"http://ollama/":            true,
	} {
		parsed, err := url.Parse(rawURL)
		require.NoError(t, err)
		assert.Equal(t, want, PermitsPlainHTTP(parsed, endpoints), "PermitsPlainHTTP(%s)", rawURL)
		if PermitsPlainHTTP(parsed, nil) || PermitsPlainHTTP(parsed, &ssrf.Allowlist{}) {
			t.Errorf("PermitsPlainHTTP(%s) without a list = true", rawURL)
		}
	}
}

func TestParseOAuthEndpoint(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://auth.example.com/token#",
		"https://auth.example.com/token#fragment",
		"https://auth.example.com/token?tenant=one two",
		"https://auth.example.com/one\two",
		`https://auth.example.com/one\two`,
		"https://auth.example.com/token?tenant=\u00a0",
		"https://user@auth.example.com/token",
		"https://169.254.169.254/token",
		"http://auth.example.com/token",
	} {
		_, err := ParseOAuthEndpoint(raw)
		require.Error(t, err, "%s", raw)
	}
	for _, raw := range []string{
		"https://auth.example.com/token?tenant=one%20two&tag=%23test",
		"https://auth.example.com:8443/oauth%2Ftoken",
		"http://[::1]:8080/token",
	} {
		parsed, err := ParseOAuthEndpoint(raw)
		require.NoError(t, err, "%s", raw)
		require.Equal(t, raw, parsed.String())
	}
}
