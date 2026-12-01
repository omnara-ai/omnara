package agentconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type AgentToolConfig struct {
	AgentIDs []string `json:"agent_ids"`
}

func AgentToolTargets(original, current RuntimeContract, name string) ([]uuid.UUID, error) {
	if name != toolcatalog.ToolNameListProjectAgents && name != toolcatalog.ToolNameMessageAgent &&
		name != toolcatalog.ToolNameReadAgentEvents {
		return nil, fmt.Errorf("tool %q does not support agent access", name)
	}
	before := slices.IndexFunc(original.Tools, func(tool RuntimeTool) bool { return tool.Name == name })
	after := slices.IndexFunc(current.Tools, func(tool RuntimeTool) bool { return tool.Name == name })
	if before < 0 || after < 0 {
		return nil, fmt.Errorf("tool %q is no longer available", name)
	}
	oldTool, tool := original.Tools[before], current.Tools[after]
	if oldTool.Type != toolcatalog.ToolTypeBuiltIn || tool.Type != toolcatalog.ToolTypeBuiltIn {
		return nil, fmt.Errorf("tool %q is not a built-in tool", name)
	}
	if tool.Permission.Mode == toolpermission.ModeAlwaysDeny || oldTool.Permission.Mode != tool.Permission.Mode ||
		!jsoncanonical.Equal(oldTool.Permission.Parameters, tool.Permission.Parameters) {
		return nil, fmt.Errorf("tool %q permissions changed; submit a new call", name)
	}
	originalIDs, err := AgentToolTargetIDs(oldTool.Config)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(oldTool.Config, tool.Config) {
		return originalIDs, nil
	}
	currentIDs, err := AgentToolTargetIDs(tool.Config)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(originalIDs, func(id uuid.UUID) bool { return !slices.Contains(currentIDs, id) }), nil
}

func AgentToolTargetIDs(raw json.RawMessage) ([]uuid.UUID, error) {
	var config AgentToolConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("invalid agent tool config: %w", err)
	}
	if len(config.AgentIDs) == 0 || len(config.AgentIDs) > toolcatalog.MaxAgentToolTargets {
		return nil, fmt.Errorf("agent tool config requires between 1 and %d agent_ids", toolcatalog.MaxAgentToolTargets)
	}
	ids := make([]uuid.UUID, 0, len(config.AgentIDs))
	for _, value := range config.AgentIDs {
		id, err := publicid.Decode(publicid.KindAgent, value)
		if err != nil {
			return nil, fmt.Errorf("invalid agent_id in tool config: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}
