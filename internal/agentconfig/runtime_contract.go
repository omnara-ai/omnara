package agentconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type RuntimeContract struct {
	Instruction         string
	Model               ModelCompiled
	MachineSources      []RuntimeMachine
	Tools               []RuntimeTool
	MCPServers          []RuntimeMCPServer
	IntegrationTools    map[string]ToolCompiled
	InteractionHandlers map[string]IntegrationCapabilityCompiled
	GitCredentials      *GitCredentialsCompiled
	Skills              []SkillCompiled
	Agents              AgentAccess[uuid.UUID]
	Subagents           map[string]SubagentCompiled
	MaxSubagents        *int
	MaxDepth            *int
	CodeMode            *CodeModeCompiled
}

func (contract RuntimeContract) SubagentDepthLimit() int {
	return SubagentDepth{MaxDepth: contract.MaxDepth}.Limit()
}

func (contract RuntimeContract) SubagentKeys() []string {
	return slices.Sorted(maps.Keys(contract.Subagents))
}

func (contract RuntimeContract) RequiresModelToolSupport() bool {
	for _, tool := range contract.IntegrationTools {
		if tool.Enabled {
			return true
		}
	}
	return len(contract.Tools) > 0 || len(contract.MCPServers) > 0
}

type RuntimeTool struct {
	Name           string
	Type           string
	Permission     toolpermission.Selection
	Deferred       bool
	Description    string
	InputSchema    json.RawMessage
	OutputSchema   json.RawMessage
	CodeMode       bool
	TimeoutSeconds *int
}

type RuntimeMachine struct {
	MachineID                     uuid.UUID
	MachinePoolID                 uuid.UUID
	MaxMachines                   int
	InitialNumMachines            int
	DeleteAfterIdleMinutes        *int
	Cwd                           string
	MachineCPU                    *int
	MachineMemoryMB               *int
	EnvOverlay                    map[string]*string
	SecretEnvOverlay              map[string]*uuid.UUID
	MachineProviderOptionsOverlay map[string]json.RawMessage
	Description                   string
}

func VerifiedDefinition(
	compiledJSON json.RawMessage,
	definitionHash string,
) (json.RawMessage, error) {
	if len(compiledJSON) == 0 {
		return nil, errors.New("agent config compiled definition is required")
	}
	canonical, err := jsoncanonical.Canonical(compiledJSON)
	if err != nil {
		return nil, fmt.Errorf("canonicalize compiled agent config: %w", err)
	}
	if got := DefinitionHash(canonical); got != definitionHash {
		return nil, fmt.Errorf("agent config definition hash mismatch: got %s want %s", got, definitionHash)
	}
	return canonical, nil
}

func RuntimeContractFromCompiled(
	compiledJSON json.RawMessage,
	definitionHash string,
) (RuntimeContract, error) {
	canonical, err := VerifiedDefinition(compiledJSON, definitionHash)
	if err != nil {
		return RuntimeContract{}, err
	}
	var compiled Compiled
	decoder := json.NewDecoder(bytes.NewReader(canonical))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&compiled); err != nil {
		return RuntimeContract{}, fmt.Errorf("parse compiled agent config: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return RuntimeContract{}, errors.New("parse compiled agent config: trailing JSON value")
		}
		return RuntimeContract{}, fmt.Errorf("parse compiled agent config: %w", err)
	}
	if err := validateCompiledIntegrations(compiled); err != nil {
		return RuntimeContract{}, fmt.Errorf("compiled integration capabilities: %w", err)
	}
	if err := validateCompiledCodeMode(compiled.CodeMode); err != nil {
		return RuntimeContract{}, err
	}
	tools, err := runtimeTools(compiled.Tools, compiled.CodeMode)
	if err != nil {
		return RuntimeContract{}, err
	}
	mcpServers, err := runtimeMCPServers(compiled.MCP)
	if err != nil {
		return RuntimeContract{}, err
	}
	contract := RuntimeContract{
		Instruction:         compiled.Instruction,
		Model:               compiled.Model,
		MachineSources:      runtimeMachineSources(compiled.MachineSources),
		Tools:               tools,
		MCPServers:          mcpServers,
		IntegrationTools:    integrationToolsFromCompiled(compiled),
		InteractionHandlers: compiled.InteractionHandlers,
		GitCredentials:      compiled.GitCredentials,
		Skills:              compiled.Skills,
		Subagents:           compiled.Subagents,
		MaxSubagents:        compiled.MaxSubagents,
		MaxDepth:            compiled.MaxDepth,
		CodeMode:            compiled.CodeMode,
	}
	if compiled.Agents != nil {
		contract.Agents = *compiled.Agents
	}
	return contract, nil
}

func (contract RuntimeContract) DefersAnyTool() bool {
	for _, tool := range contract.IntegrationTools {
		if tool.Enabled && tool.Deferred {
			return true
		}
	}
	for _, tool := range contract.Tools {
		if tool.Deferred {
			return true
		}
	}
	for _, server := range contract.MCPServers {
		if server.DefersAnyTool() {
			return true
		}
	}
	return false
}

func runtimeMachineSources(compiled []MachineSourceCompiled) []RuntimeMachine {
	if len(compiled) == 0 {
		return nil
	}
	machines := make([]RuntimeMachine, 0, len(compiled))
	for _, machine := range compiled {
		machines = append(machines, RuntimeMachine(machine))
	}
	return machines
}

func runtimeTools(compiled map[string]ToolCompiled, codeMode *CodeModeCompiled) ([]RuntimeTool, error) {
	if len(compiled) == 0 {
		return nil, nil
	}
	catalog, err := toolcatalog.Default()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(compiled))
	for name := range compiled {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]RuntimeTool, 0, len(names))
	for _, name := range names {
		tool := compiled[name]
		if toolcatalog.UsesIntegrationToolNamespace(name) {
			continue
		}
		entry, builtInName := catalog.Lookup(name)
		if err := validateRuntimeTool(name, tool, entry, builtInName); err != nil {
			return nil, err
		}
		if !tool.Enabled {
			continue
		}
		if tool.Type == toolcatalog.ToolTypeCustom {
			out = append(out, RuntimeTool{
				Name:           name,
				Type:           toolcatalog.ToolTypeCustom,
				Permission:     tool.Permission,
				Deferred:       tool.Deferred,
				Description:    tool.Description,
				InputSchema:    tool.InputSchema,
				CodeMode:       codeMode.allows(tool.CodeMode),
				TimeoutSeconds: tool.TimeoutSeconds,
			})
			continue
		}
		if !builtInName {
			return nil, fmt.Errorf("compiled tool %q is not registered", name)
		}
		out = append(out, runtimeCatalogTool(entry, tool, codeMode))
	}
	return out, nil
}

func runtimeCatalogTool(
	entry toolcatalog.Entry,
	tool ToolCompiled,
	codeMode *CodeModeCompiled,
) RuntimeTool {
	return RuntimeTool{
		Name:         entry.Name,
		Type:         toolcatalog.ToolTypeBuiltIn,
		Permission:   tool.Permission,
		Deferred:     tool.Deferred,
		Description:  entry.Description,
		InputSchema:  entry.InputSchema,
		OutputSchema: entry.OutputSchema,
		CodeMode:     entry.CodeMode && codeMode.allows(tool.CodeMode),
	}
}

func validateRuntimeTool(
	name string,
	tool ToolCompiled,
	entry toolcatalog.Entry,
	builtInName bool,
) error {
	if tool.Type != "" && tool.Type != toolcatalog.ToolTypeBuiltIn && tool.Type != toolcatalog.ToolTypeCustom {
		return fmt.Errorf("compiled tool %q has unsupported type", name)
	}
	if tool.Type == toolcatalog.ToolTypeCustom {
		if toolcatalog.UsesMCPRuntimeNamespace(name) || toolcatalog.UsesIntegrationToolNamespace(name) {
			return fmt.Errorf("compiled custom tool %q uses a reserved integration or MCP tool namespace", name)
		}
		if toolcatalog.IsReservedWireToolName(name) {
			return fmt.Errorf("compiled custom tool %q uses a reserved name", name)
		}
		if _, err := toolpermission.ValidateSelection(
			tool.Permission,
			toolcatalog.CustomToolPermissionModes(),
		); err != nil {
			return fmt.Errorf("compiled custom tool %q permission: %w", name, err)
		}
		if tool.TimeoutSeconds != nil && (*tool.TimeoutSeconds < 0 || *tool.TimeoutSeconds > MaxCustomToolTimeoutSeconds) {
			return fmt.Errorf("compiled custom tool %q timeout_seconds is out of range", name)
		}
		return nil
	}
	if tool.TimeoutSeconds != nil {
		return fmt.Errorf("compiled tool %q cannot set timeout_seconds", name)
	}
	if !builtInName {
		return fmt.Errorf("compiled tool %q is not registered", name)
	}
	if tool.Deferred && name == toolcatalog.ToolNameToolSearch {
		return fmt.Errorf("compiled built-in tool %q cannot be deferred", name)
	}
	if tool.CodeMode != nil && !entry.CodeMode {
		return fmt.Errorf("compiled built-in tool %q cannot set code_mode", name)
	}
	if _, err := toolpermission.ValidateSelection(
		tool.Permission,
		entry.PermissionModes,
	); err != nil {
		return fmt.Errorf("compiled built-in tool %q permission: %w", name, err)
	}
	return nil
}
