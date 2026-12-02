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
	AgentIDs        []string `json:"agent_ids,omitempty"`
	AgentProfileIDs []string `json:"agent_profile_ids,omitempty"`
}

type AgentSelectors struct {
	AgentIDs   []uuid.UUID
	ProfileIDs []uuid.UUID
}

type AgentToolPolicy struct {
	Original, Current AgentSelectors
}

func (policy AgentToolPolicy) Allows(id, profile uuid.UUID) bool {
	matches := func(s AgentSelectors) bool {
		return slices.Contains(s.AgentIDs, id) || (profile != uuid.Nil && slices.Contains(s.ProfileIDs, profile))
	}
	return matches(policy.Original) && matches(policy.Current)
}

func ResolveAgentToolPolicy(original, current RuntimeContract, name string) (AgentToolPolicy, error) {
	if name != toolcatalog.ToolNameListProjectAgents && name != toolcatalog.ToolNameMessageAgent &&
		name != toolcatalog.ToolNameReadAgentEvents {
		return AgentToolPolicy{}, fmt.Errorf("tool %q does not support agent access", name)
	}
	before := slices.IndexFunc(original.Tools, func(tool RuntimeTool) bool { return tool.Name == name })
	after := slices.IndexFunc(current.Tools, func(tool RuntimeTool) bool { return tool.Name == name })
	if before < 0 || after < 0 {
		return AgentToolPolicy{}, fmt.Errorf("tool %q is no longer available", name)
	}
	oldTool, tool := original.Tools[before], current.Tools[after]
	if oldTool.Type != toolcatalog.ToolTypeBuiltIn || tool.Type != toolcatalog.ToolTypeBuiltIn {
		return AgentToolPolicy{}, fmt.Errorf("tool %q is not a built-in tool", name)
	}
	if tool.Permission.Mode == toolpermission.ModeAlwaysDeny || oldTool.Permission.Mode != tool.Permission.Mode ||
		!jsoncanonical.Equal(oldTool.Permission.Parameters, tool.Permission.Parameters) {
		return AgentToolPolicy{}, fmt.Errorf("tool %q permissions changed; submit a new call", name)
	}
	originalTargets, err := parseAgentSelectors(oldTool.Config)
	if err != nil {
		return AgentToolPolicy{}, err
	}
	policy := AgentToolPolicy{Original: originalTargets, Current: originalTargets}
	if !bytes.Equal(oldTool.Config, tool.Config) {
		policy.Current, err = parseAgentSelectors(tool.Config)
	}
	return policy, err
}

func parseAgentSelectors(raw json.RawMessage) (AgentSelectors, error) {
	var config AgentToolConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return AgentSelectors{}, fmt.Errorf("invalid agent tool config: %w", err)
	}
	if len(config.AgentIDs)+len(config.AgentProfileIDs) == 0 {
		return AgentSelectors{}, fmt.Errorf("agent tool config requires agents or profiles")
	}
	decode := func(kind publicid.Kind, values []string) ([]uuid.UUID, error) {
		if len(values) > toolcatalog.MaxAgentToolTargets {
			return nil, fmt.Errorf("too many %s selectors", kind)
		}
		ids := make([]uuid.UUID, 0, len(values))
		for _, value := range values {
			id, err := publicid.Decode(kind, value)
			if err != nil {
				return nil, fmt.Errorf("invalid %s selector: %w", kind, err)
			}
			ids = append(ids, id)
		}
		return ids, nil
	}
	agents, err := decode(publicid.KindAgent, config.AgentIDs)
	if err != nil {
		return AgentSelectors{}, err
	}
	profiles, err := decode(publicid.KindAgentProfile, config.AgentProfileIDs)
	return AgentSelectors{AgentIDs: agents, ProfileIDs: profiles}, err
}
