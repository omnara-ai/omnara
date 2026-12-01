package daemonprotocol

import (
	"maps"
	"testing"
)

func TestProviderEnvRoundTrips(t *testing.T) {
	sources := map[string]string{"http_proxy": "HTTP_PROXY", "HTTP_PROXY": "HTTP_PROXY", "SSL_CERT_FILE": "SSL_CERT_FILE"}
	formatted := FormatProviderEnv(sources)
	if formatted != "HTTP_PROXY=HTTP_PROXY,SSL_CERT_FILE=SSL_CERT_FILE,http_proxy=HTTP_PROXY" {
		t.Fatalf("formatted provider env = %q", formatted)
	}
	if parsed := ParseProviderEnv(formatted + ",,MISSING_SOURCE=,=NO_NAME,NO_SEPARATOR"); !maps.Equal(parsed, sources) {
		t.Fatalf("parsed provider env = %+v, want %+v", parsed, sources)
	}
}
