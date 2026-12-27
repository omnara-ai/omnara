package machinedaemon

import (
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/stretchr/testify/require"
)

func TestReadDaemonHTTPResponseEnforcesProtocolLimit(t *testing.T) {
	body := strings.NewReader(strings.Repeat("x", daemonprotocol.MaxMessageBytes+1))
	data, err := readDaemonHTTPResponse(body)
	require.ErrorIs(t, err, errDaemonHTTPResponseTooLarge, "read error = %v, want response limit error", err)
	require.Equal(t, daemonprotocol.MaxMessageBytes, len(data), "retained bytes")
}
