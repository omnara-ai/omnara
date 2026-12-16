package modelcontext

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func RuntimeContractToolSpecs(
	ctx context.Context,
	store Store,
	projectID, agentID uuid.UUID,
	contract agentconfig.RuntimeContract,
	now time.Time,
) ([]ToolSpec, error) {
	specs, _, err := runtimeContractToolSpecs(ctx, store, projectID, agentID, contract, now, "")
	return specs, err
}

func RuntimeContractToolSpec(
	ctx context.Context,
	store Store,
	projectID, agentID uuid.UUID,
	contract agentconfig.RuntimeContract,
	now time.Time,
	name string,
) (ToolSpec, bool, error) {
	tool, found, err := ResolveRuntimeContractTool(ctx, store, projectID, agentID, contract, now, name)
	return tool.Spec, found, err
}

// ResolvedTool is one tool of a runtime contract. An MCP tool carries the ready connection
// its spec was read from, so the caller need not load it again.
type ResolvedTool struct {
	Spec          ToolSpec
	MCPConnection *executionstore.MCPConnectionRecord
}

// ResolveRuntimeContractTool resolves a single tool by name, reading only the stores that
// tool needs: an MCP tool reads its own server's connection and no other.
func ResolveRuntimeContractTool(
	ctx context.Context,
	store Store,
	projectID, agentID uuid.UUID,
	contract agentconfig.RuntimeContract,
	now time.Time,
	name string,
) (ResolvedTool, bool, error) {
	if name == "" {
		return ResolvedTool{}, false, nil
	}
	specs, conn, err := runtimeContractToolSpecs(ctx, store, projectID, agentID, contract, now, name)
	if err != nil {
		return ResolvedTool{}, false, err
	}
	spec, found := ToolSpecByName(specs, name)
	if !found {
		return ResolvedTool{}, false, nil
	}
	tool := ResolvedTool{Spec: spec}
	if spec.Type == toolcatalog.ToolTypeMCP {
		tool.MCPConnection = conn
	}
	return tool, true, nil
}

func runtimeContractToolSpecs(
	ctx context.Context,
	store Store,
	projectID, agentID uuid.UUID,
	contract agentconfig.RuntimeContract,
	now time.Time,
	only string,
) ([]ToolSpec, *executionstore.MCPConnectionRecord, error) {
	out := make([]ToolSpec, 0, len(contract.Tools))
	catalog, err := toolcatalog.Default()
	if err != nil {
		return nil, nil, err
	}
	runtimeTools := append([]agentconfig.RuntimeTool(nil), contract.Tools...)
	if _, _, integration := toolcatalog.SplitIntegrationToolName(only); only == "" || integration {
		integrations, err := store.ResolveIntegrationDefinitions(ctx, projectID, contract.ReferencedIntegrationIDs())
		if err != nil {
			return nil, nil, err
		}
		prepared, err := agentconfig.PrepareIntegrationTools(
			agentconfig.Compiled{
				Tools:               contract.IntegrationTools,
				InteractionHandlers: contract.InteractionHandlers,
				CodeMode:            contract.CodeMode,
			},
			integrations,
		)
		if err != nil {
			return nil, nil, err
		}
		if err := describeIntegrationToolConversations(
			ctx, store, projectID, agentID, contract, integrations, prepared,
		); err != nil {
			return nil, nil, err
		}
		runtimeTools = append(runtimeTools, prepared...)
	}
	for _, tool := range runtimeTools {
		if tool.Name == "" {
			return nil, nil, fmt.Errorf(
				"agent config for agent %s/%s has unnamed tool",
				projectID,
				agentID,
			)
		}
		description := tool.Description
		if description == "" && tool.Type == toolcatalog.ToolTypeBuiltIn {
			if entry, ok := catalog.Lookup(tool.Name); ok {
				description = entry.Description
			}
		}
		if tool.Type == toolcatalog.ToolTypeBuiltIn && tool.Name == toolcatalog.ToolNameWebSearch && !now.IsZero() {
			description = fmt.Sprintf(
				"%s The current year is %d - include it when searching for recent information.",
				description,
				now.UTC().Year(),
			)
		}
		if tool.Type == toolcatalog.ToolTypeBuiltIn {
			switch tool.Name {
			case toolcatalog.ToolNameListAgents, toolcatalog.ToolNameReadAgent, toolcatalog.ToolNameSendAgentMessage:
				if len(contract.Subagents) > 0 {
					if tool.Name == toolcatalog.ToolNameSendAgentMessage {
						description += " Your direct subagents automatically send you their final answers."
					} else {
						description += " The subagent relation identifies your own direct subagents."
					}
				}
				if contract.Agents.HasPeers() {
					description += " Only top-level agents can use peer access."
					if tool.Name == toolcatalog.ToolNameSendAgentMessage {
						description += " Don't expect an automatic reply from another agent in your project." +
							" It can reply by calling send_agent_message if it has permission to message you."
					} else {
						description += " The peer relation identifies permitted top-level agents in your project."
					}
				}
			}
		}
		inputSchema := tool.InputSchema
		if tool.Type == toolcatalog.ToolTypeBuiltIn && tool.Name == toolcatalog.ToolNameSpawnAgent &&
			len(contract.Subagents) > 0 {
			var err error
			description, inputSchema, err = spawnAgentToolSpec(description, inputSchema, contract)
			if err != nil {
				return nil, nil, err
			}
		}
		outputSchema := tool.OutputSchema
		if tool.Type == toolcatalog.ToolTypeCustom && len(outputSchema) == 0 {
			outputSchema = json.RawMessage(unknownCustomOutputSchema)
		}
		out = append(out, ToolSpec{
			Name:         tool.Name,
			Description:  description,
			InputSchema:  inputSchema,
			OutputSchema: outputSchema,
			Deferred:     tool.Deferred,
			Type:         tool.Type,
			Permission:   tool.Permission,
			CodeMode:     tool.CodeMode,
		})
	}
	var mcpConn *executionstore.MCPConnectionRecord
	if only == "" || toolcatalog.IsMCPRuntimeToolName(only) {
		var mcpSpecs []ToolSpec
		mcpSpecs, mcpConn, err = runtimeMCPToolSpecs(ctx, store, projectID, agentID, contract, only)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, mcpSpecs...)
	}
	if only == "" && contract.CodeModeEnabled() {
		if index := slices.IndexFunc(out, func(spec ToolSpec) bool {
			return spec.Type == toolcatalog.ToolTypeBuiltIn && spec.Name == toolcatalog.ToolNameRunCommand
		}); index >= 0 {
			description, err := programmaticToolCallsDescription(out)
			if err != nil {
				return nil, nil, err
			}
			out[index].Description += description
		}
	}
	seen := make(map[string]struct{}, len(out))
	for _, spec := range out {
		if _, duplicate := seen[spec.Name]; duplicate {
			return nil, nil, fmt.Errorf(
				"agent %s/%s exposes duplicate model-facing tool name %q",
				projectID,
				agentID,
				spec.Name,
			)
		}
		seen[spec.Name] = struct{}{}
	}
	return out, mcpConn, nil
}

type mcpToolSnapshot struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

func runtimeMCPToolSpecs(
	ctx context.Context,
	store Store,
	projectID, agentID uuid.UUID,
	contract agentconfig.RuntimeContract,
	only string,
) ([]ToolSpec, *executionstore.MCPConnectionRecord, error) {
	servers := contract.MCPServers
	if len(servers) == 0 {
		return nil, nil, nil
	}
	var connections []executionstore.MCPConnectionRecord
	if only == "" {
		var err error
		if connections, err = store.ListAgentMCPConnections(ctx, projectID, agentID); err != nil {
			return nil, nil, err
		}
	} else {
		// One tool needs only its own server's connection.
		serverKey, _, ok := toolcatalog.SplitMCPRuntimeToolName(only)
		index := slices.IndexFunc(servers, func(server agentconfig.RuntimeMCPServer) bool {
			return server.ServerKey == serverKey
		})
		if !ok || index < 0 {
			return nil, nil, nil
		}
		servers = servers[index : index+1]
		conn, found, err := store.GetMCPConnection(ctx, projectID, agentID, serverKey)
		if err != nil {
			return nil, nil, err
		}
		if found {
			connections = append(connections, conn)
		}
	}
	connByServerKey := make(map[string]executionstore.MCPConnectionRecord, len(connections))
	for _, conn := range connections {
		connByServerKey[conn.ServerKey] = conn
	}
	var out []ToolSpec
	var resolved *executionstore.MCPConnectionRecord
	for _, server := range servers {
		conn, found := connByServerKey[server.ServerKey]
		if !found || conn.State != executionstore.MCPConnectionStateReady {
			continue
		}
		if only != "" {
			resolved = &conn
		}
		var tools []mcpToolSnapshot
		if err := json.Unmarshal(conn.ToolsSnapshot, &tools); err != nil {
			return nil, nil, fmt.Errorf(
				"decode mcp tools snapshot for server %q: %w",
				server.ServerKey,
				err,
			)
		}
		for _, tool := range tools {
			resolution, ok := server.ResolveTool(tool.Name)
			if !ok {
				continue
			}
			schema := tool.InputSchema
			if len(schema) == 0 || string(schema) == "null" {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			name := toolcatalog.MCPRuntimeToolName(server.ServerKey, tool.Name)
			if !toolcatalog.IsMCPRuntimeToolName(name) {
				continue
			}
			outputSchema := tool.OutputSchema
			if len(outputSchema) == 0 || string(outputSchema) == "null" {
				outputSchema = json.RawMessage(unknownMCPOutputSchema)
			}
			description := fmt.Sprintf("MCP tool %q from server %q.", tool.Name, server.ServerKey)
			if tool.Description != "" {
				description = fmt.Sprintf("%s %s", description, tool.Description)
			}
			out = append(
				out,
				ToolSpec{
					Name:         name,
					Description:  description,
					InputSchema:  schema,
					OutputSchema: outputSchema,
					Deferred:     resolution.Deferred,
					Type:         toolcatalog.ToolTypeMCP,
					Permission:   resolution.Permission,
					CodeMode:     contract.CodeModeAllows(resolution.CodeMode),
				},
			)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, resolved, nil
}

func spawnAgentToolSpec(
	description string,
	inputSchema json.RawMessage,
	contract agentconfig.RuntimeContract,
) (string, json.RawMessage, error) {
	var schema map[string]any
	if err := json.Unmarshal(inputSchema, &schema); err != nil {
		return "", nil, fmt.Errorf("decode spawn_agent schema: %w", err)
	}
	properties, _ := schema["properties"].(map[string]any)
	agentProperty, _ := properties["agent"].(map[string]any)
	if agentProperty == nil {
		return "", nil, fmt.Errorf("spawn_agent schema has no agent property")
	}
	keys := contract.SubagentKeys()
	agentProperty["enum"] = keys
	encoded, err := json.Marshal(schema)
	if err != nil {
		return "", nil, fmt.Errorf("encode spawn_agent schema: %w", err)
	}
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		entry := contract.Subagents[key]
		line := fmt.Sprintf("- %s (%s)", key, entry.Type)
		if entry.Description != "" {
			line += ": " + entry.Description
		}
		lines = append(lines, line)
	}
	description = description + " Available subagents:\n" + strings.Join(lines, "\n")
	return description, encoded, nil
}
