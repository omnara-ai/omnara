package slack

import (
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/require"
)

func TestDefaultHTTPClientBlocksPrivateDestinations(t *testing.T) {
	_, err := defaultHTTPClient.Get("http://127.0.0.1:1")
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "request error = %v, want ssrf.ErrBlockedAddress", err)
}

func TestReadResponseBodyRejectsOverflow(t *testing.T) {
	_, err := readResponseBody(strings.NewReader("1234"), 3)
	require.Error(t, err, "oversized response accepted")
}
