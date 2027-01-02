package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/omnara-ai/omnara/internal/jsonschema"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type semanticToolInputValidator func(json.RawMessage) error

type toolImplementation struct {
	toolRegistration
	inputSchemaValidator  *jsonschema.Validator
	permissionDescriptors []toolpermission.ModeDescriptor
}

type toolCompletionCapability uint8

const (
	completionUnspecified toolCompletionCapability = iota
	completionBoundedDatabase
	completionDatabaseWithBackground
)

type toolLockRequirements uint8

const (
	locksUnspecified toolLockRequirements = iota
	locksCallingAgent
	locksAgentFamily
	locksResourcesBeforeAgents
)

type toolRegistration struct {
	completion             toolCompletionCapability
	locks                  toolLockRequirements
	name                   string
	semanticInputValidator semanticToolInputValidator
	handler                toolHandler
	permissionModes        map[string]permissionModeHandler
}

type toolImplementationRegistry struct {
	tools map[string]toolImplementation
}

var loadBuiltInToolImplementations = sync.OnceValues(buildToolImplementationRegistry)

func buildToolImplementationRegistry() (toolImplementationRegistry, error) {
	catalog, err := toolcatalog.Default()
	if err != nil {
		return toolImplementationRegistry{}, err
	}
	for name, descriptors := range map[string][]toolpermission.ModeDescriptor{
		"custom tools": toolcatalog.CustomToolPermissionModes(),
		"MCP tools":    toolcatalog.MCPToolPermissionModes(),
	} {
		if err := validatePermissionModeHandlers(
			commonPermissionModeHandlers(genericPermissionChallenge),
			descriptors,
		); err != nil {
			return toolImplementationRegistry{}, fmt.Errorf("%s permission modes: %w", name, err)
		}
	}
	return newToolImplementationRegistry(catalog, builtInToolRegistrations())
}

// ValidateToolImplementationRegistry builds and validates every tool implementation contract.
func ValidateToolImplementationRegistry() error {
	_, err := loadBuiltInToolImplementations()
	return err
}

func newToolImplementationRegistry(
	catalog toolcatalog.Catalog,
	registrations []toolRegistration,
) (toolImplementationRegistry, error) {
	catalogEntries := catalog.Entries()
	tools := make(map[string]toolImplementation, len(registrations))
	for _, registration := range registrations {
		if registration.name == "" {
			return toolImplementationRegistry{}, errors.New("tool implementation name is required")
		}
		if _, exists := tools[registration.name]; exists {
			return toolImplementationRegistry{}, fmt.Errorf(
				"tool implementation %q is registered more than once",
				registration.name,
			)
		}
		definition, exists := catalog.Lookup(registration.name)
		if !exists {
			return toolImplementationRegistry{}, fmt.Errorf(
				"tool implementation %q is missing from the public catalog",
				registration.name,
			)
		}
		inputSchema, err := jsonschema.Compile(definition.InputSchema)
		if err != nil {
			return toolImplementationRegistry{}, fmt.Errorf(
				"tool implementation %q input schema: %w",
				registration.name,
				err,
			)
		}
		if registration.handler.Transactional == nil && registration.handler.Async == nil {
			return toolImplementationRegistry{}, fmt.Errorf(
				"tool implementation %q requires a transactional or async phase",
				registration.name,
			)
		}
		if err := validateCompletionCapability(registration); err != nil {
			return toolImplementationRegistry{}, fmt.Errorf("tool implementation %q completion: %w", registration.name, err)
		}
		registration.handler.completion = registration.completion
		if err := validatePermissionModeHandlers(
			registration.permissionModes,
			definition.PermissionModes,
		); err != nil {
			return toolImplementationRegistry{}, fmt.Errorf(
				"tool implementation %q permission modes: %w",
				registration.name,
				err,
			)
		}
		tools[registration.name] = toolImplementation{
			toolRegistration:      registration,
			inputSchemaValidator:  inputSchema,
			permissionDescriptors: definition.PermissionModes,
		}
	}
	for _, definition := range catalogEntries {
		if _, exists := tools[definition.Name]; !exists {
			return toolImplementationRegistry{}, fmt.Errorf(
				"public tool %q has no implementation",
				definition.Name,
			)
		}
	}
	return toolImplementationRegistry{tools: tools}, nil
}

func (r toolImplementationRegistry) Lookup(name string) (toolImplementation, bool) {
	implementation, ok := r.tools[name]
	return implementation, ok
}

func toolImplementationFor(toolType, name string) (toolImplementation, bool, error) {
	if toolType == toolcatalog.ToolTypeMCP {
		implementation, ok := mcpToolImplementation(name)
		return implementation, ok, nil
	}
	if toolType != toolcatalog.ToolTypeBuiltIn {
		return toolImplementation{}, false, nil
	}
	registry, err := loadBuiltInToolImplementations()
	if err != nil {
		return toolImplementation{}, false, err
	}
	if implementation, ok := integrationToolImplementation(name); ok {
		return implementation, true, nil
	}
	implementation, ok := registry.Lookup(name)
	return implementation, ok, nil
}

func mcpToolImplementation(name string) (toolImplementation, bool) {
	if !toolcatalog.IsMCPRuntimeToolName(name) {
		return toolImplementation{}, false
	}
	return toolImplementation{
		toolRegistration: toolRegistration{
			name:            name,
			handler:         toolHandler{Async: runMCPToolAsync},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		permissionDescriptors: toolcatalog.MCPToolPermissionModes(),
	}, true
}

func (tool toolImplementation) validateInput(input json.RawMessage) error {
	if tool.inputSchemaValidator != nil {
		if err := tool.inputSchemaValidator.Validate(input); err != nil {
			if tool.semanticInputValidator != nil {
				if semanticErr := tool.semanticInputValidator(input); semanticErr != nil {
					return fmt.Errorf("tool %q input: %w\n%w", tool.name, semanticErr, err)
				}
			}
			return fmt.Errorf("tool %q input: %w", tool.name, err)
		}
	}
	if tool.semanticInputValidator != nil {
		return tool.semanticInputValidator(input)
	}
	return nil
}

func builtInToolRegistrations() []toolRegistration {
	registrations := interactionToolRegistrations()
	return append(registrations, []toolRegistration{
		{
			name:                   toolcatalog.ToolNameStorageRead,
			semanticInputValidator: validateStorageReadInput,
			handler:                toolHandler{Async: runStorageReadAsync},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStorageWrite,
			semanticInputValidator: validateStorageWriteInput,
			handler:                toolHandler{Async: runStorageWriteAsync},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStorageSearch,
			semanticInputValidator: validateStorageSearchInput,
			handler:                toolHandler{Async: runStorageSearchAsync},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameRunCommand,
			semanticInputValidator: validateRunCommandInput,
			handler:                toolHandler{Transactional: runCommand, Background: wakeProcessTool},
			permissionModes:        commonPermissionModeHandlers(runCommandPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStorageUpload,
			semanticInputValidator: validateStorageUploadInput,
			handler:                toolHandler{Transactional: runStorageUpload, Background: wakeProcessTool},
			permissionModes:        commonPermissionModeHandlers(storageUploadPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStorageDownload,
			semanticInputValidator: validateStorageDownloadInput,
			handler:                toolHandler{Transactional: runStorageDownload, Background: wakeProcessTool},
			permissionModes:        commonPermissionModeHandlers(storageDownloadPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameWriteProcess,
			semanticInputValidator: validateWriteProcessInput,
			handler:                toolHandler{Transactional: writeProcess},
			permissionModes:        commonPermissionModeHandlers(writeProcessPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameReadProcess,
			semanticInputValidator: processObservationInputValidator(processObservationRead),
			handler: toolHandler{
				Transactional: processObservation(processObservationRead),
				Background:    wakeReadProcess,
			},
			permissionModes: commonPermissionModeHandlers(
				processObservationPermissionChallenge(processObservationRead),
			),
		},
		{
			name:                   toolcatalog.ToolNameWatchProcess,
			semanticInputValidator: validateWatchProcessInput,
			handler:                toolHandler{Transactional: watchProcess},
			permissionModes:        commonPermissionModeHandlers(watchProcessPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStopProcess,
			semanticInputValidator: validateStopProcessInput,
			handler:                toolHandler{Transactional: stopProcess},
			permissionModes:        commonPermissionModeHandlers(stopProcessPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameListProcesses,
			completion:             completionBoundedDatabase,
			locks:                  locksCallingAgent,
			semanticInputValidator: processObservationInputValidator(processObservationList),
			handler:                toolHandler{Transactional: processObservation(processObservationList)},
			permissionModes: commonPermissionModeHandlers(
				processObservationPermissionChallenge(processObservationList),
			),
		},
		{
			name:                   toolcatalog.ToolNameCreateMachine,
			completion:             completionDatabaseWithBackground,
			locks:                  locksResourcesBeforeAgents,
			semanticInputValidator: validateCreateMachineInput,
			handler: toolHandler{
				Transactional: createMachine,
				Background:    provisionMachineInBackground,
			},
			permissionModes: commonPermissionModeHandlers(createMachinePermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameDeleteMachine,
			completion:             completionDatabaseWithBackground,
			locks:                  locksResourcesBeforeAgents,
			semanticInputValidator: validateDeleteMachineInput,
			handler: toolHandler{
				Transactional: deleteMachine,
				Background:    deleteMachineInBackground,
			},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStorageList,
			semanticInputValidator: validateStorageList,
			handler:                toolHandler{Async: runStorageList},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameListMachines,
			completion:             completionBoundedDatabase,
			locks:                  locksCallingAgent,
			semanticInputValidator: validateListMachinesInput,
			handler:                toolHandler{Transactional: listMachines},
			permissionModes:        commonPermissionModeHandlers(listMachinesPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameInspectMachine,
			completion:             completionBoundedDatabase,
			locks:                  locksCallingAgent,
			semanticInputValidator: validateInspectMachineInput,
			handler:                toolHandler{Transactional: inspectMachine},
			permissionModes:        commonPermissionModeHandlers(inspectMachinePermissionChallenge),
		},
		{
			name:            toolcatalog.ToolNameListGitHubRepositories,
			handler:         toolHandler{Async: runListGitHubRepositories},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameSpawnAgent,
			completion:             completionDatabaseWithBackground,
			locks:                  locksResourcesBeforeAgents,
			semanticInputValidator: validateSpawnAgentInput,
			handler: toolHandler{
				Transactional: spawnAgent,
				Background:    provisionSubagentMachinesInBackground,
			},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameReadAgent,
			completion:             completionBoundedDatabase,
			locks:                  locksCallingAgent,
			semanticInputValidator: validateReadAgentInput,
			handler:                toolHandler{Transactional: readAgent},
			permissionModes:        commonPermissionModeHandlers(agentTargetPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameSendAgentMessage,
			completion:             completionBoundedDatabase,
			locks:                  locksAgentFamily,
			semanticInputValidator: validateSendAgentMessageInput,
			handler:                toolHandler{Transactional: sendAgentMessage},
			permissionModes:        commonPermissionModeHandlers(agentTargetPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameStopAgent,
			completion:             completionDatabaseWithBackground,
			locks:                  locksResourcesBeforeAgents,
			semanticInputValidator: validateStopAgentInput,
			handler: toolHandler{
				Transactional: stopAgent,
				Background:    stopAgentInBackground,
			},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:            toolcatalog.ToolNameListAgents,
			completion:      completionBoundedDatabase,
			locks:           locksCallingAgent,
			handler:         toolHandler{Transactional: listAgents},
			permissionModes: commonPermissionModeHandlers(listAgentsPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameGetCurrentTime,
			semanticInputValidator: validateGetCurrentTimeInput,
			handler:                toolHandler{Transactional: getCurrentTime},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameListScheduledMessages,
			semanticInputValidator: validateListScheduledMessagesInput,
			handler:                toolHandler{Transactional: listScheduledMessages},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameCreateScheduledMessage,
			semanticInputValidator: validateCreateScheduledMessageInput,
			handler:                toolHandler{Transactional: createScheduledMessage},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameDeleteScheduledMessage,
			semanticInputValidator: validateDeleteScheduledMessageInput,
			handler:                toolHandler{Transactional: deleteScheduledMessage},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameToolSearch,
			completion:             completionBoundedDatabase,
			locks:                  locksCallingAgent,
			semanticInputValidator: validateToolSearchInput,
			handler:                toolHandler{Transactional: runToolSearch},
			permissionModes:        alwaysAllowPermissionModeHandlers(),
		},
		{
			name:                   toolcatalog.ToolNameAskQuestion,
			semanticInputValidator: validateQuestionInput,
			handler: toolHandler{
				Transactional: prepareStructuredQuestion,
				Background:    presentStructuredQuestion,
			},
			permissionModes: commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameWebSearch,
			semanticInputValidator: validateWebSearchInput,
			handler:                toolHandler{Async: runWebSearch},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameWebFetch,
			semanticInputValidator: validateWebFetchInput,
			handler:                toolHandler{Async: runWebFetch},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
		{
			name:                   toolcatalog.ToolNameSkill,
			semanticInputValidator: validateSkillInput,
			handler:                toolHandler{Async: runSkillTool},
			permissionModes:        commonPermissionModeHandlers(genericPermissionChallenge),
		},
	}...)
}

func validateWriteProcessInput(input json.RawMessage) error {
	_, _, err := writeProcessPayload(input)
	return err
}

func processObservationInputValidator(
	mode processObservationMode,
) semanticToolInputValidator {
	return func(input json.RawMessage) error {
		_, err := resolveProcessObservationRequest(input, mode)
		return err
	}
}

func validateWatchProcessInput(input json.RawMessage) error {
	_, _, err := watchProcessPayload(input)
	return err
}

func validateStopProcessInput(input json.RawMessage) error {
	_, _, err := resolveStopProcessRequest(input)
	return err
}

func validatePermissionModeHandlers(
	handlers map[string]permissionModeHandler,
	descriptors []toolpermission.ModeDescriptor,
) error {
	if len(handlers) != len(descriptors) {
		return fmt.Errorf(
			"handler count %d does not match catalog mode count %d",
			len(handlers),
			len(descriptors),
		)
	}
	for _, descriptor := range descriptors {
		if handlers[descriptor.Name] == nil {
			return fmt.Errorf("mode %q has no handler", descriptor.Name)
		}
	}
	return nil
}

func validateCompletionCapability(registration toolRegistration) error {
	if registration.completion == completionUnspecified {
		return nil
	}
	if registration.handler.Transactional == nil || registration.handler.Async != nil {
		return errors.New("database completion requires only a transactional execution phase")
	}
	switch registration.locks {
	case locksCallingAgent, locksAgentFamily, locksResourcesBeforeAgents:
	default:
		return errors.New("database completion requires verified command lock requirements")
	}
	switch registration.completion {
	case completionBoundedDatabase:
		if registration.handler.Background != nil {
			return errors.New("bounded database completion cannot schedule background effects")
		}
	case completionDatabaseWithBackground:
		if registration.handler.Background == nil {
			return errors.New("background completion requires a background phase")
		}
	default:
		return errors.New("unknown completion capability")
	}
	return nil
}
