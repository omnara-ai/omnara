package agentconfig

import (
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type AgentAccess[ID string | uuid.UUID] struct {
	AllProjectAgents    bool  `json:"all_project_agents,omitempty"`
	IncludeOwnSubagents *bool `json:"include_own_subagents,omitempty"`
	AgentIDs            []ID  `json:"agent_ids,omitempty"`
	AgentProfileIDs     []ID  `json:"agent_profile_ids,omitempty"`
}

func (a AgentAccess[ID]) HasPeers() bool {
	return a.AllProjectAgents || len(a.AgentIDs) > 0 || len(a.AgentProfileIDs) > 0
}

func (a AgentAccess[ID]) AllowsOwnSubagents() bool {
	return a.IncludeOwnSubagents == nil || *a.IncludeOwnSubagents
}

func (a AgentAccess[ID]) ownSubagentsOnly() AgentAccess[ID] {
	return AgentAccess[ID]{IncludeOwnSubagents: a.IncludeOwnSubagents}
}

type AgentToolPolicy struct{ Original, Current AgentAccess[uuid.UUID] }

func (policy AgentToolPolicy) Allows(caller, id, parent, profile uuid.UUID) bool {
	if id == caller {
		return false
	}
	if parent != uuid.Nil {
		return parent == caller && policy.Original.AllowsOwnSubagents() && policy.Current.AllowsOwnSubagents()
	}
	matches := func(s AgentAccess[uuid.UUID]) bool {
		return s.AllProjectAgents || slices.Contains(s.AgentIDs, id) ||
			(profile != uuid.Nil && slices.Contains(s.AgentProfileIDs, profile))
	}
	return matches(policy.Original) && matches(policy.Current)
}

func ResolveAgentToolPolicy(
	original, current RuntimeContract, name string, callerParentID uuid.UUID,
) (AgentToolPolicy, error) {
	if name != toolcatalog.ToolNameListAgents && name != toolcatalog.ToolNameSendAgentMessage &&
		name != toolcatalog.ToolNameReadAgent {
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
	policy := AgentToolPolicy{Original: original.Agents, Current: current.Agents}
	if callerParentID != uuid.Nil {
		policy.Original = policy.Original.ownSubagentsOnly()
		policy.Current = policy.Current.ownSubagentsOnly()
	}
	return policy, nil
}

func PublicAgentAccess(access *AgentAccess[uuid.UUID]) (*AgentAccess[string], error) {
	return convertAgentAccess(access, publicid.Encode)
}

func convertAgentAccess[From, To string | uuid.UUID](
	access *AgentAccess[From], convert func(publicid.Kind, From) (To, error),
) (*AgentAccess[To], error) {
	if access == nil {
		return nil, nil //nolint:nilnil // A missing agents section stays omitted.
	}
	result := &AgentAccess[To]{AllProjectAgents: access.AllProjectAgents, IncludeOwnSubagents: access.IncludeOwnSubagents}
	for i, id := range access.AgentIDs {
		value, err := convert(publicid.KindAgent, id)
		if err != nil {
			return nil, issueAt(jsonPointer("agents", "agent_ids", i), err)
		}
		result.AgentIDs = append(result.AgentIDs, value)
	}
	for i, id := range access.AgentProfileIDs {
		value, err := convert(publicid.KindAgentProfile, id)
		if err != nil {
			return nil, issueAt(jsonPointer("agents", "agent_profile_ids", i), err)
		}
		result.AgentProfileIDs = append(result.AgentProfileIDs, value)
	}
	return result, nil
}
