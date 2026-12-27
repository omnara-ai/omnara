package mcp

import (
	"encoding/json"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestServerInfoFromMetaRejectsMalformedImplementation(t *testing.T) {
	meta, err := json.Marshal(map[string]any{sdkmcp.MetaKeyServerInfo: map[string]any{"name": 1}})
	require.NoError(t, err, "marshal meta")
	_, err = serverInfoFromMeta(meta)
	require.ErrorIs(t, err, ErrMalformedResponse, "serverInfoFromMeta() error")
}
