package executionstore

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/omnara-ai/omnara/internal/agentconfig"
)

func MCPServerConfigHash(server agentconfig.RuntimeMCPServer) (string, error) {
	tools := make(map[string]map[string]any, len(server.Tools))
	for remoteName, tool := range server.Tools {
		tools[remoteName] = map[string]any{
			"enabled":    tool.Enabled,
			"permission": tool.Permission,
		}
	}
	body := map[string]any{
		"server_key":      server.ServerKey,
		"url":             server.URL,
		"auth":            server.Auth,
		"default_enabled": server.DefaultEnabled,
		"permission":      server.Permission,
		"tools":           tools,
	}
	raw, err := marshalJSON(body)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(normalizedJSON(raw))
	return hex.EncodeToString(sum[:]), nil
}
